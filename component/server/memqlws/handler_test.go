package memqlws

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
	"github.com/znasllc-io/memql/core/grpclimits"
	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/structpb"
	"nhooyr.io/websocket"
	"nhooyr.io/websocket/wsjson"
)

func TestHandlerProxiesWebsocketMessages(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	grpcServer := grpc.NewServer()
	testSvc := &stubMemqlService{}
	memqlv1.RegisterMemqlServiceServer(grpcServer, testSvc)

	go func() {
		_ = grpcServer.Serve(lis)
	}()
	defer grpcServer.Stop()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	handler, err := New(Options{
		Logger:   logger,
		Endpoint: lis.Addr().String(),
	})
	require.NoError(t, err)

	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/memql/ws" {
			http.NotFound(w, r)
			return
		}
		claims := map[string]any{
			"role": "admin",
			"sub":  "tester",
		}
		ctx := auth.ContextWithClaims(r.Context(), claims)
		handler.ServeHTTP(w, r.WithContext(ctx))
	}))
	defer app.Close()

	wsURL := "ws" + strings.TrimPrefix(app.URL, "http")
	conn, _, err := websocket.Dial(ctx, wsURL+"/memql/ws", nil)
	require.NoError(t, err)
	defer conn.Close(websocket.StatusNormalClosure, "done")

	requestId := uuid.NewString()
	execMsg := map[string]any{
		"messageId": requestId,
		"executeQuery": map[string]any{
			"requestId": requestId,
			"query":     "concept==v1:demo",
		},
	}

	require.NoError(t, wsjson.Write(ctx, conn, execMsg))

	require.Eventually(t, func() bool {
		testSvc.mu.Lock()
		defer testSvc.mu.Unlock()
		return len(testSvc.received) >= 2
	}, time.Second, 25*time.Millisecond, "memql service did not receive query")

	var response map[string]any
	require.NoError(t, wsjson.Read(ctx, conn, &response))

	resultPayload, ok := response["queryResult"].(map[string]any)
	require.True(t, ok)
	require.Equal(t, requestId, resultPayload["requestId"])
	require.Equal(t, true, resultPayload["done"])

	testSvc.mu.Lock()
	defer testSvc.mu.Unlock()
	require.GreaterOrEqual(t, len(testSvc.received), 2)
	require.NotNil(t, testSvc.received[0].GetClientHello())
	require.NotNil(t, testSvc.received[1].GetExecuteQuery())
}

func TestHandlerRequiresAuthentication(t *testing.T) {
	handler, err := New(Options{
		Endpoint: "127.0.0.1:9",
	})
	require.NoError(t, err)

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/memql/ws", nil)

	handler.ServeHTTP(rr, req)

	require.Equal(t, http.StatusUnauthorized, rr.Code)
}

func TestHandlerAllowsAnyAuthenticatedUser(t *testing.T) {
	// Any authenticated user should be allowed to connect (not just developers)
	// The handler should attempt WebSocket upgrade (426) not reject with 403
	handler, err := New(Options{
		Endpoint: "127.0.0.1:9",
	})
	require.NoError(t, err)

	claims := map[string]any{
		"role": "user",
		"sub":  "tester",
	}

	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodGet, "/memql/ws", nil)
	req = req.WithContext(auth.ContextWithClaims(req.Context(), claims))

	handler.ServeHTTP(rr, req)

	// Should NOT be forbidden - any authenticated user can connect
	// The 426 (Upgrade Required) means the handler is trying to upgrade to WebSocket
	// which is the expected behavior for authenticated users
	require.NotEqual(t, http.StatusForbidden, rr.Code)
}

// TestHandlerIgnoresUnknownClientMessageFields locks the forward-compatibility
// contract on the JSON half of the bridge: a field this engine's proto does not
// declare is IGNORED, and the session carries on.
//
// The bridge decodes one wire in two encodings, and they disagreed. The binary
// branch calls proto.Unmarshal, which retains an unrecognised field as an
// unknown and returns no error -- protobuf's forward-compat contract, the whole
// reason a new field is an additive change. The JSON branch called protojson
// with default options, which is STRICT, so the same message was a hard error;
// readLoop returned it, and returning from readLoop ends the session.
//
// So the cost of one unrecognised field was not a rejected message but a
// severed stream, taking every in-flight request with it and reaching the
// client as "stream closed" -- naming neither the field nor the version skew
// that produced it. That is how a VS Code plugin built past v0.18.0 disconnected
// on every Run: it sends AuthoringValidateBundleMsg.origin (memql#3800, landed
// six hours after the v0.18.0 tag), and every released engine refuses it.
//
// The assertion is deliberately in two halves -- the odd message is still
// honoured for the fields the engine DOES know, and a later message still
// crosses -- because "did not sever the session" is the half that was broken.
func TestHandlerIgnoresUnknownClientMessageFields(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	grpcServer := grpc.NewServer()
	testSvc := &stubMemqlService{}
	memqlv1.RegisterMemqlServiceServer(grpcServer, testSvc)

	go func() {
		_ = grpcServer.Serve(lis)
	}()
	defer grpcServer.Stop()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	handler, err := New(Options{
		Logger:   logger,
		Endpoint: lis.Addr().String(),
	})
	require.NoError(t, err)

	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims := map[string]any{"role": "admin", "sub": "tester"}
		handler.ServeHTTP(w, r.WithContext(auth.ContextWithClaims(r.Context(), claims)))
	}))
	defer app.Close()

	wsURL := "ws" + strings.TrimPrefix(app.URL, "http")
	conn, _, err := websocket.Dial(ctx, wsURL+"/memql/ws", nil)
	require.NoError(t, err)
	defer conn.Close(websocket.StatusNormalClosure, "done")

	// A field no version of this proto declares -- a stand-in for any field a
	// client newer than this engine sends. A real name (`origin`) would not do:
	// it exists on HEAD, so the test would pass without the fix.
	unknownFieldId := uuid.NewString()
	require.NoError(t, wsjson.Write(ctx, conn, map[string]any{
		"messageId": unknownFieldId,
		"executeQuery": map[string]any{
			"requestId":                           unknownFieldId,
			"query":                               "concept==v1:demo",
			"fieldFromAClientNewerThanThisEngine": "planner/queries.memql",
		},
	}))

	var response map[string]any
	require.NoError(t, wsjson.Read(ctx, conn, &response), "session was severed by an unknown field")
	resultPayload, ok := response["queryResult"].(map[string]any)
	require.True(t, ok, "expected a queryResult, got %v", response)
	require.Equal(t, unknownFieldId, resultPayload["requestId"], "known fields must survive the unknown one")

	// The session must still be usable afterwards.
	secondId := uuid.NewString()
	require.NoError(t, wsjson.Write(ctx, conn, map[string]any{
		"messageId": secondId,
		"executeQuery": map[string]any{
			"requestId": secondId,
			"query":     "concept==v1:demo",
		},
	}))
	require.NoError(t, wsjson.Read(ctx, conn, &response), "session did not survive to the next message")
	resultPayload, ok = response["queryResult"].(map[string]any)
	require.True(t, ok, "expected a queryResult, got %v", response)
	require.Equal(t, secondId, resultPayload["requestId"])
}

// TestHandlerCarriesAnAnswerLargerThanGRPCsDefault locks the size contract on
// the server-to-browser half of the bridge.
//
// The bridge is one gRPC client dialled on behalf of a browser tab, and gRPC's
// default receive limit is 4 MiB. A query answer is ONE message, so any answer
// past 4 MiB was a read error on the bridge's stream, and the bridge ends the
// whole WebSocket on any read error: not just the request that asked, but every
// request in flight on that tab and every live feed riding the same socket.
// A template list whose rows carry their document and rendered HTML reached
// that size with three rows.
//
// The server is willing to send 32 MiB (grpclimits.MaxMessageBytes), so the
// bridge has to be willing to receive what the server will send. The test
// uses an answer between the two limits and asserts both halves: the large
// answer arrives, and the session is still there for the next request, because
// "did not sever the session" is the half that was broken.
func TestHandlerCarriesAnAnswerLargerThanGRPCsDefault(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	// 6 MiB: over gRPC's 4 MiB default, well under the 32 MiB the server sends.
	const answerBytes = 6 << 20
	large := strings.Repeat("a", answerBytes)
	testSvc := &stubMemqlService{answer: func(exec *memqlv1.ExecuteQueryMsg) *memqlv1.Result {
		if exec.GetQuery() == "large" {
			return &memqlv1.Result{Data: []*structpb.Value{structpb.NewStringValue(large)}}
		}
		return &memqlv1.Result{}
	}}

	// The server's own caps, as component/grpc installs them.
	grpcServer := grpc.NewServer(
		grpc.MaxSendMsgSize(grpclimits.MaxMessageBytes),
		grpc.MaxRecvMsgSize(grpclimits.MaxMessageBytes),
	)
	memqlv1.RegisterMemqlServiceServer(grpcServer, testSvc)
	go func() { _ = grpcServer.Serve(lis) }()
	defer grpcServer.Stop()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	handler, err := New(Options{Logger: logger, Endpoint: lis.Addr().String()})
	require.NoError(t, err)

	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims := map[string]any{"role": "admin", "sub": "tester"}
		handler.ServeHTTP(w, r.WithContext(auth.ContextWithClaims(r.Context(), claims)))
	}))
	defer app.Close()

	wsURL := "ws" + strings.TrimPrefix(app.URL, "http")
	conn, _, err := websocket.Dial(ctx, wsURL+"/memql/ws", nil)
	require.NoError(t, err)
	defer conn.Close(websocket.StatusNormalClosure, "done")
	// This client is the test's, not the bridge under test: lift its own
	// 32 KiB default so the only limit in play is the bridge's.
	conn.SetReadLimit(grpclimits.MaxMessageBytes)

	largeId := uuid.NewString()
	require.NoError(t, wsjson.Write(ctx, conn, map[string]any{
		"messageId": largeId,
		"executeQuery": map[string]any{
			"requestId": largeId,
			"query":     "large",
		},
	}))

	var response map[string]any
	require.NoError(t, wsjson.Read(ctx, conn, &response),
		"an answer past gRPC's default 4 MiB ended the whole session")
	result, ok := response["queryResult"].(map[string]any)
	require.True(t, ok, "expected a queryResult, got keys of %d", len(response))
	require.Equal(t, largeId, result["requestId"])
	body, ok := result["result"].(map[string]any)
	require.True(t, ok, "the queryResult carries no result")
	data, ok := body["data"].([]any)
	require.True(t, ok, "the result carries no data")
	require.Len(t, data, 1)
	require.Len(t, data[0], answerBytes, "the large answer must arrive whole")

	// The session must still be usable afterwards.
	smallId := uuid.NewString()
	require.NoError(t, wsjson.Write(ctx, conn, map[string]any{
		"messageId": smallId,
		"executeQuery": map[string]any{
			"requestId": smallId,
			"query":     "small",
		},
	}))
	response = nil
	require.NoError(t, wsjson.Read(ctx, conn, &response), "the session did not survive the large answer")
	result, ok = response["queryResult"].(map[string]any)
	require.True(t, ok, "expected a queryResult, got %v", response)
	require.Equal(t, smallId, result["requestId"])
}

type stubMemqlService struct {
	memqlv1.UnimplementedMemqlServiceServer
	mu       sync.Mutex
	received []*memqlv1.MemqlClientMessage
	md       metadata.MD

	// answer, when set, builds the result a query is answered with. Nil
	// answers every query with an empty result, which is what the tests that
	// are about something else want.
	answer func(*memqlv1.ExecuteQueryMsg) *memqlv1.Result

	// hold, when set, keeps every answer back until it is closed: the server is
	// busy, and the requests that reached it stay in flight.
	hold <-chan struct{}
}

func (s *stubMemqlService) Stream(stream memqlv1.MemqlService_StreamServer) error {
	if md, ok := metadata.FromIncomingContext(stream.Context()); ok {
		s.mu.Lock()
		s.md = md
		s.mu.Unlock()
	}
	for {
		msg, err := stream.Recv()
		if err != nil {
			return err
		}
		s.mu.Lock()
		s.received = append(s.received, msg)
		s.mu.Unlock()

		if exec := msg.GetExecuteQuery(); exec != nil {
			if s.hold != nil {
				select {
				case <-s.hold:
				case <-stream.Context().Done():
					return stream.Context().Err()
				}
			}
			result := &memqlv1.Result{}
			if s.answer != nil {
				result = s.answer(exec)
			}
			resp := &memqlv1.MemqlServerMessage{
				MessageId: uuid.NewString(),
				// As the real server answers: by the id of the message it answers,
				// which is what a client finds its request by.
				CorrelateTo: msg.GetMessageId(),
				Payload: &memqlv1.MemqlServerMessage_QueryResult{
					QueryResult: &memqlv1.QueryResultChunk{
						RequestId: exec.GetRequestId(),
						Result:    result,
						Done:      true,
					},
				},
			}
			if err := stream.Send(resp); err != nil {
				return err
			}
		}
	}
}

// TestMetadataFromRequest_CredentialPrecedence locks the WS bridge's
// credential-to-metadata mapping (#2511): Authorization header first, then
// the Sec-WebSocket-Protocol pair (bearer / guest), then the deprecated
// query params.
func TestMetadataFromRequest_CredentialPrecedence(t *testing.T) {
	get := func(md map[string][]string) string {
		if v := md["authorization"]; len(v) > 0 {
			return v[0]
		}
		return ""
	}

	// Header wins over everything.
	r := httptest.NewRequest(http.MethodGet, "/memql/ws?bearer_token=fromquery", nil)
	r.Header.Set("Authorization", "Bearer fromheader")
	r.Header.Set("Sec-WebSocket-Protocol", "bearer, fromsubprotocol")
	require.Equal(t, "Bearer fromheader", get(metadataFromRequest(r)))

	// Subprotocol bearer beats the query params.
	r = httptest.NewRequest(http.MethodGet, "/memql/ws?bearer_token=fromquery&token=legacy", nil)
	r.Header.Set("Sec-WebSocket-Protocol", "bearer, fromsubprotocol")
	require.Equal(t, "Bearer fromsubprotocol", get(metadataFromRequest(r)))

	// `guest` was the invitation-token scheme and went with the
	// conversational product (epic memql#4988). An offer naming it is now an
	// unknown scheme, and an unknown scheme carries nothing -- rather than
	// falling through to a header the chain would then have to reject.
	r = httptest.NewRequest(http.MethodGet, "/memql/ws", nil)
	r.Header.Set("Sec-WebSocket-Protocol", "guest, invite-abc")
	require.Equal(t, "", get(metadataFromRequest(r)))

	// Deprecated query params still work when nothing else is present.
	r = httptest.NewRequest(http.MethodGet, "/memql/ws?bearer_token=fromquery", nil)
	require.Equal(t, "Bearer fromquery", get(metadataFromRequest(r)))
	r = httptest.NewRequest(http.MethodGet, "/memql/ws?token=legacy", nil)
	require.Equal(t, "Bearer legacy", get(metadataFromRequest(r)))
	r = httptest.NewRequest(http.MethodGet, "/memql/ws?guest_token=ginvite", nil)
	require.Equal(t, "", get(metadataFromRequest(r)))
}

// TestHandlerNegotiatesBearerSubprotocol dials the bridge the way a browser
// does under #2511 -- new WebSocket(url, ["bearer", token]) -- and asserts
// (a) the 101 negotiates the "bearer" subprotocol back (browsers abort the
// handshake otherwise) and (b) the proxied gRPC stream carries the bearer in
// its authorization metadata.
func TestHandlerNegotiatesBearerSubprotocol(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	grpcServer := grpc.NewServer()
	testSvc := &stubMemqlService{}
	memqlv1.RegisterMemqlServiceServer(grpcServer, testSvc)
	go func() { _ = grpcServer.Serve(lis) }()
	defer grpcServer.Stop()

	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	handler, err := New(Options{Logger: logger, Endpoint: lis.Addr().String()})
	require.NoError(t, err)

	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims := map[string]any{"role": "user", "sub": "tester"}
		ctx := auth.ContextWithClaims(r.Context(), claims)
		handler.ServeHTTP(w, r.WithContext(ctx))
	}))
	defer app.Close()

	wsURL := "ws" + strings.TrimPrefix(app.URL, "http")
	conn, resp, err := websocket.Dial(ctx, wsURL+"/memql/ws", &websocket.DialOptions{
		Subprotocols: []string{"bearer", "test-jwt-123"},
	})
	require.NoError(t, err)
	defer conn.Close(websocket.StatusNormalClosure, "done")

	require.Equal(t, "bearer", resp.Header.Get("Sec-WebSocket-Protocol"),
		"the 101 must echo the scheme subprotocol or browsers abort the handshake")
	require.Equal(t, "bearer", conn.Subprotocol())

	// The bridge opens the gRPC stream during the upgrade; wait for the
	// ClientHello to confirm the stream metadata arrived.
	require.Eventually(t, func() bool {
		testSvc.mu.Lock()
		defer testSvc.mu.Unlock()
		return len(testSvc.received) >= 1
	}, time.Second, 25*time.Millisecond, "memql service did not receive the hello")

	testSvc.mu.Lock()
	md := testSvc.md
	testSvc.mu.Unlock()
	require.NotNil(t, md)
	require.Equal(t, []string{"Bearer test-jwt-123"}, md.Get("authorization"))
}

// A calls worker credential never opens a stream over the WebSocket bridge, even beside a
// person's credential that the HTTP verifier admitted (E10 fix round 2).
func TestServeHTTPRefusesACallsWorkerCredential(t *testing.T) {
	token := auth.CallsWorkerTokenPrefix + strings.Repeat("a", auth.CallsWorkerTokenRandomLen)
	for _, header := range []string{"CallsWorker " + token, "CallsWorker\t" + token, "Bearer " + token} {
		r := httptest.NewRequest(http.MethodGet, "/memql/ws", nil)
		r.Header.Set("Authorization", header)
		// A person's identity, as the HTTP verifier puts it after admitting a cookie. Without
		// it the upgrade is refused 401 anyway (public reads off), which would hide a missing
		// refusal; with it, removing the refusal lets the upgrade proceed (426).
		r = r.WithContext(auth.ContextWithToken(r.Context(), auth.BuildTokenInfo(map[string]any{"sub": "u1", "email": "u1@example.test", "role": "owner"})))
		rec := httptest.NewRecorder()
		(&Handler{}).ServeHTTP(rec, r)
		require.Equal(t, http.StatusUnauthorized, rec.Code, header)
	}
}

// The bridge decides nothing about Work destinations itself. It owes the
// decision three things: the Host the upgrade arrived at, the destination on
// the VERIFIED bearer (none is a MemQL OS session), and obedience. A refusal
// is 403, a catalog that could not be read is 503, and neither upgrades.
func TestASignedInUpgradeIsHeldToTheWorkDestinationDecision(t *testing.T) {
	const dest = "site:registered:sandbox"
	type asked struct{ host, scope string }
	var seen []asked
	unreadable := false
	handler, err := New(Options{Endpoint: "127.0.0.1:9", AdmitsWork: func(_ context.Context, host, scope string) (bool, error) {
		seen = append(seen, asked{host, scope})
		if unreadable {
			return false, errors.New("catalog unavailable")
		}
		return scope == dest, nil
	}})
	require.NoError(t, err)

	upgrade := func(claims map[string]any) int {
		req := httptest.NewRequest(http.MethodGet, "https://test--office.example/memql/ws", nil)
		req = req.WithContext(auth.ContextWithClaims(req.Context(), claims))
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		return rr.Code
	}
	person := func(scope any) map[string]any {
		claims := map[string]any{"sub": "v1:identity:user:user", "role": "writer"}
		if scope != nil {
			claims["work_scope"] = scope
		}
		return claims
	}

	for _, scope := range []string{"", "site:registered:production", "site:another:sandbox"} {
		require.Equal(t, http.StatusForbidden, upgrade(person(scope)), "scope %q", scope)
	}
	// A bearer from before destinations existed carries no claim at all. It
	// is asked about as the OS session it is, not waved through.
	require.Equal(t, http.StatusForbidden, upgrade(person(nil)))
	require.NotEqual(t, http.StatusForbidden, upgrade(person(dest)))
	require.Equal(t, []asked{
		{"test--office.example", ""},
		{"test--office.example", "site:registered:production"},
		{"test--office.example", "site:another:sandbox"},
		{"test--office.example", ""},
		{"test--office.example", dest},
	}, seen)

	unreadable = true
	require.Equal(t, http.StatusServiceUnavailable, upgrade(person(dest)))

	// A connection with no identity has no session to place. It is refused
	// or admitted as a stranger by the rule above this one, and the decision
	// is never asked.
	unreadable = false
	before := len(seen)
	stranger := func() int {
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "https://test--office.example/memql/ws", nil))
		return rr.Code
	}
	require.Equal(t, http.StatusUnauthorized, stranger())
	// With public reads on, the stranger gets as far as the upgrade itself
	// (this request is not one, so it fails there) and is still not asked: a
	// stranger asked about as an OS session would be refused at every
	// deployable, which is exactly where public reads are for.
	t.Setenv(auth.PublicReadsEnabledEnv, "true")
	code := stranger()
	require.NotEqual(t, http.StatusUnauthorized, code)
	require.NotEqual(t, http.StatusForbidden, code)
	require.Len(t, seen, before)
}
