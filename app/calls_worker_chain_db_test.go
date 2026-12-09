package app

import (
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/database"
	"github.com/znasllc-io/memql/component/database/dbtest"
	memqlgrpc "github.com/znasllc-io/memql/component/grpc"
	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
	"github.com/znasllc-io/memql/component/identity/verifier"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/component/secret"
	"github.com/znasllc-io/memql/integrations/calls"
	"github.com/znasllc-io/memql/sdk/go/client"
)

// callsWorkerEngine is callsEdgeEngine plus the stored-role read the mint gate asks the engine for.
type callsWorkerEngine struct{ callsEdgeEngine }

func (e callsWorkerEngine) StoredRoleIsOwner(ctx context.Context, userID string) (bool, error) {
	return e.engine.StoredRoleIsOwner(ctx, userID)
}

// workerStreamService is the MemqlService behind the chain: it answers the hello, records the
// worker its context carries, and then holds the stream open until the client or the server ends it.
type workerStreamService struct {
	memqlv1.UnimplementedMemqlServiceServer
	opened  atomic.Int32
	workers chan auth.CallsWorker
}

func (s *workerStreamService) Stream(stream memqlv1.MemqlService_StreamServer) error {
	s.opened.Add(1)
	if w, ok := auth.CallsWorkerFrom(stream.Context()); ok {
		select {
		case s.workers <- w:
		default:
		}
	}
	msg, err := stream.Recv()
	if err != nil {
		return err
	}
	if err := stream.Send(&memqlv1.MemqlServerMessage{CorrelateTo: msg.GetMessageId(),
		Payload: &memqlv1.MemqlServerMessage_ServerHello{ServerHello: &memqlv1.ServerHello{NodeId: "n"}}}); err != nil {
		return err
	}
	<-stream.Context().Done()
	return stream.Context().Err()
}

// idleService holds a stream open without reading or sending anything: a worker stream whose
// client sent no message.
type idleService struct {
	memqlv1.UnimplementedMemqlServiceServer
}

func (idleService) Stream(stream memqlv1.MemqlService_StreamServer) error {
	<-stream.Context().Done()
	return stream.Context().Err()
}

type callsWorkerRig struct {
	eng         *memql.MemQLEngine
	app         *App
	integration *calls.Integration
	addr        string
	service     *workerStreamService
	offset      atomic.Int64 // nanoseconds the integration's clock is ahead
	operator    string
	db          *bun.DB
}

// newCallsWorkerRig builds the calls integration over the real engine and the REAL stream chain
// the app installs (App.verifiedStreamChain), served by a gRPC server carrying MemqlService and
// WorkerService, so a test drives a worker stream through exactly what a node runs.
func newCallsWorkerRig(t *testing.T) *callsWorkerRig {
	t.Helper()
	eng, db := workTemplateDBEngineAndDB(t)
	t.Setenv(secret.EnvMasterKey, strings.Repeat("6c", 32))
	ctx := context.Background()
	wipe := func() {
		_, _ = db.NewDelete().TableExpr(`"MemoryNodes"`).Where("concept = ?", "v1:calls:mediaServer").Exec(ctx)
		_, _ = db.NewDelete().TableExpr(`"MemoryNodes"`).Where("concept = ?", "v1:platform:globalSecret").
			Where("payload->>'name' IN (?)", bun.In([]string{calls.SecretMediaBootstrap, calls.SecretMediaWebhook, calls.SecretKeyPepper})).Exec(ctx)
	}
	wipe()
	t.Cleanup(wipe)
	gates, err := database.NewGatePool(dbtest.DSN(), 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = gates.Close() })
	rig := &callsWorkerRig{}
	integration := calls.New(calls.Deps{
		Engine:              callsWorkerEngine{callsEdgeEngine{eng}},
		GateDB:              func() *sql.DB { return gates },
		ResolveSystemSecret: eng.ResolveSystemSecret,
		Logger:              slog.New(slog.DiscardHandler),
		BunDB:               func() *bun.DB { return db },
		Now:                 func() time.Time { return time.Now().Add(time.Duration(rig.offset.Load())) },
		NewMediaBackend: func(calls.MediaServer, calls.MediaCredential) (calls.MediaBackend, error) {
			return callsEdgeMedia{}, nil
		},
	})
	require.NoError(t, eng.RegisterIntegration(integration))
	_, err = integration.Bootstrap(ctx, calls.MediaConfig{
		Provider: "docker-local", APIURL: "http://m1.media.example.test:7880", PublicURL: "wss://m1.media.example.test",
		Seats: 50, APIKey: "APIedgekey", APISecret: strings.Repeat("k", 40),
		WebhookKey: "APIedgewebhook", WebhookSecret: strings.Repeat("w", 40),
	})
	require.NoError(t, err)
	w := newAccessWorld(t, &accessSurfaceRig{eng: eng, db: db})

	rig.integration, rig.operator, rig.db, rig.eng = integration, w.operator, db, eng
	rig.app = &App{engine: eng, Logger: slog.New(slog.DiscardHandler), identityVerifier: &verifier.Verifier{}}
	rig.service = &workerStreamService{workers: make(chan auth.CallsWorker, 8)}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer(grpc.StreamInterceptor(rig.app.verifiedStreamChain()))
	memqlv1.RegisterMemqlServiceServer(server, rig.service)
	memqlv1.RegisterWorkerServiceServer(server, memqlv1.UnimplementedWorkerServiceServer{})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	rig.addr = listener.Addr().String()
	return rig
}

func (r *callsWorkerRig) owner() context.Context {
	ctx := auth.ContextWithClaims(context.Background(), map[string]any{"sub": r.operator, "role": string(auth.RoleOwner)})
	return auth.ContextWithAccess(ctx, &auth.AccessContext{UserId: r.operator, Role: auth.RoleOwner, PrimaryEmail: r.operator + "@example.test"})
}

// capability runs one of the integration's builtins as the stored owner.
func (r *callsWorkerRig) capability(t *testing.T, name string, args map[string]any) map[string]any {
	t.Helper()
	for _, c := range r.integration.Capabilities() {
		if c.Name == name {
			nodes, err := c.Handler(r.owner(), args, 0)
			require.NoError(t, err, name)
			var out map[string]any
			require.NoError(t, json.Unmarshal(nodes[0].Payload, &out))
			return out
		}
	}
	t.Fatalf("no capability %s", name)
	return nil
}

func (r *callsWorkerRig) mint(t *testing.T, label string, days int) (credentialID, token string) {
	t.Helper()
	args := map[string]any{"label": label}
	if days > 0 {
		args["expiresInDays"] = days
	}
	out := r.capability(t, "workerCredentialCreate", args)
	credentialID, token = out["credentialId"].(string), out["token"].(string)
	t.Cleanup(func() {
		db := r.db
		_, _ = db.NewDelete().TableExpr(`"MemoryNodes"`).Where("payload->>'label' = ?", label).Where("concept = 'v1:calls:workerCredential'").Exec(context.Background())
		_, _ = db.NewDelete().TableExpr(`"MemoryNodes"`).Where("concept = 'v1:identity:auditEvent'").Where("payload->>'targetId' = ?", credentialID).Exec(context.Background())
	})
	return credentialID, token
}

func (r *callsWorkerRig) dial(t *testing.T) *grpc.ClientConn {
	conn, err := grpc.NewClient(r.addr, grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { _ = conn.Close() })
	return conn
}

func authorized(header string) context.Context {
	return metadata.AppendToOutgoingContext(context.Background(), "authorization", header)
}

// TestWorkerStreamOpensThroughTheRealChain: the chain the app installs admits a CallsWorker
// stream on MemqlService.Stream and hands the handler the worker; the scheme on another method,
// a Bearer carrying mql_cwk_, an unknown credential and a revoked one are all refused (task review
// gap, I1 of the review; wiring in app/transport.go).
func TestWorkerStreamOpensThroughTheRealChain(t *testing.T) {
	r := newCallsWorkerRig(t)
	credentialID, token := r.mint(t, "chain", 0)

	// Through the SDK, the way the bridge dials it.
	conn, err := client.Connect(context.Background(), client.ConnectConfig{Endpoint: "grpc://" + r.addr, Token: token, AuthScheme: "CallsWorker"})
	require.NoError(t, err, "a standing worker credential did not open a stream through the real chain")
	t.Cleanup(conn.Close)
	select {
	case w := <-r.service.workers:
		require.Equal(t, credentialID, w.CredentialID, "the handler's context does not carry the worker")
	case <-time.After(5 * time.Second):
		t.Fatal("the handler never saw the worker")
	}

	open := func(method string, header string) error {
		ctx, cancel := context.WithTimeout(authorized(header), 5*time.Second)
		defer cancel()
		var err error
		if method == "worker" {
			var stream grpc.BidiStreamingClient[memqlv1.WorkerClientMessage, memqlv1.WorkerServerMessage]
			stream, err = memqlv1.NewWorkerServiceClient(r.dial(t)).Stream(ctx)
			if err == nil {
				_, err = stream.Recv()
			}
		} else {
			var stream grpc.BidiStreamingClient[memqlv1.MemqlClientMessage, memqlv1.MemqlServerMessage]
			stream, err = memqlv1.NewMemqlServiceClient(r.dial(t)).Stream(ctx)
			if err == nil {
				_, err = stream.Recv()
			}
		}
		return err
	}
	require.Equal(t, codes.Unauthenticated, status.Code(open("worker", "CallsWorker "+token)), "the scheme reached WorkerService")
	require.Equal(t, codes.Unauthenticated, status.Code(open("memql", "Bearer "+token)), "a Bearer mql_cwk_ was admitted")
	require.Equal(t, codes.Unauthenticated, status.Code(open("memql", "CallsWorker "+auth.CallsWorkerTokenPrefix+strings.Repeat("z", auth.CallsWorkerTokenRandomLen))), "an unknown credential was admitted")

	r.capability(t, "workerCredentialRevoke", map[string]any{"credentialId": credentialID})
	require.Equal(t, codes.Unauthenticated, status.Code(open("memql", "CallsWorker "+token)), "a revoked credential opened a stream")
}

// TestOpenWorkerStreamEndsAfterRevocationAndExpiry is the regression of security review I1,
// through the REAL resolver, the real engine and the real chain: a worker stream stays open
// while its credential stands and, with no message sent on it, is ended Unauthenticated within
// the re-check bound after the credential is revoked, and after it expires. On the first
// version the re-check ran under the worker marker, the engine pin refused its reads, and the
// stream stayed open for ever.
func TestOpenWorkerStreamEndsAfterRevocationAndExpiry(t *testing.T) {
	restore := memqlgrpc.SetCallsWorkerRecheckForTest(50*time.Millisecond, 20*time.Millisecond)
	t.Cleanup(restore)
	r := newCallsWorkerRig(t)

	endOf := func(token string) (<-chan error, func()) {
		ctx, cancel := context.WithCancel(authorized("CallsWorker " + token))
		stream, err := memqlv1.NewMemqlServiceClient(r.dial(t)).Stream(ctx)
		require.NoError(t, err)
		ended := make(chan error, 1)
		go func() { _, err := stream.Recv(); ended <- err }()
		return ended, cancel
	}
	standingFor := func(ended <-chan error, why string) {
		select {
		case err := <-ended:
			t.Fatalf("%s: the stream ended while the credential stands: %v", why, err)
		case <-time.After(400 * time.Millisecond): // several re-checks
		}
	}
	mustEnd := func(ended <-chan error, why string) {
		select {
		case err := <-ended:
			require.Equal(t, codes.Unauthenticated, status.Code(err), why)
		case <-time.After(5 * time.Second):
			t.Fatalf("%s: the stream was not ended within the re-check bound", why)
		}
	}

	revokedID, revokedToken := r.mint(t, "to-revoke", 0)
	ended, cancel := endOf(revokedToken)
	defer cancel()
	standingFor(ended, "revocation")
	r.capability(t, "workerCredentialRevoke", map[string]any{"credentialId": revokedID})
	mustEnd(ended, "revoked")

	_, expiringToken := r.mint(t, "to-expire", 1)
	ended, cancel2 := endOf(expiringToken)
	defer cancel2()
	standingFor(ended, "expiry")
	r.offset.Store(int64(48 * time.Hour))
	mustEnd(ended, "expired")
}

// secondReplica is a second calls Integration over the same database and engine: another
// replica's view. It shares no memory with the integration the stream chain is wired to.
func (r *callsWorkerRig) secondReplica(t *testing.T) *calls.Integration {
	t.Helper()
	gates, err := database.NewGatePool(dbtest.DSN(), 0)
	require.NoError(t, err)
	t.Cleanup(func() { _ = gates.Close() })
	return calls.New(calls.Deps{
		Engine:              callsWorkerEngine{callsEdgeEngine{r.eng}},
		GateDB:              func() *sql.DB { return gates },
		ResolveSystemSecret: r.eng.ResolveSystemSecret,
		Logger:              slog.New(slog.DiscardHandler),
		BunDB:               func() *bun.DB { return r.db },
		Now:                 func() time.Time { return time.Now().Add(time.Duration(r.offset.Load())) },
		NewMediaBackend: func(calls.MediaServer, calls.MediaCredential) (calls.MediaBackend, error) {
			return callsEdgeMedia{}, nil
		},
	})
}

// TestWorkerStreamEndsWhenAnotherReplicaRevokes: the credential is revoked through a SECOND
// Integration instance (another replica), and the stream held open on the first, which shares
// no memory with it, ends Unauthenticated within the re-check bound. The re-check reads the
// stored record fresh, so nothing crosses the nodes but the row.
func TestWorkerStreamEndsWhenAnotherReplicaRevokes(t *testing.T) {
	t.Cleanup(memqlgrpc.SetCallsWorkerRecheckForTest(50*time.Millisecond, 20*time.Millisecond))
	r := newCallsWorkerRig(t)
	other := r.secondReplica(t)
	credentialID, token := r.mint(t, "cross-replica", 0)

	ctx, cancel := context.WithCancel(authorized("CallsWorker " + token))
	defer cancel()
	stream, err := memqlv1.NewMemqlServiceClient(r.dial(t)).Stream(ctx)
	require.NoError(t, err)
	ended := make(chan error, 1)
	go func() { _, err := stream.Recv(); ended <- err }()
	select {
	case err := <-ended:
		t.Fatalf("the stream ended while the credential stands: %v", err)
	case <-time.After(300 * time.Millisecond):
	}

	var revoked bool
	for _, c := range other.Capabilities() {
		if c.Name == "workerCredentialRevoke" {
			_, err := c.Handler(r.owner(), map[string]any{"credentialId": credentialID}, 0)
			require.NoError(t, err)
			revoked = true
		}
	}
	require.True(t, revoked)
	select {
	case err := <-ended:
		require.Equal(t, codes.Unauthenticated, status.Code(err))
	case <-time.After(5 * time.Second):
		t.Fatal("a revocation made on another replica did not end the stream")
	}
}
