package app

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	memqlgrpc "github.com/znasllc-io/memql/component/grpc"
	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
)

// session_standing_replicas_db_test.go -- a change made through ONE replica
// holds on ANOTHER: for a stream that opens there, for an HTTP request served
// there, and for a stream that is already open there.
//
// # WHAT IS AT STAKE
//
// A session is revoked, a role changed or a person deactivated through one
// node. The stream that has to notice is held by whichever node the client
// happened to reach, and nothing travels between the two: no event, no
// shared memory. The only thing both hold is the database. A check that
// worked from anything a node remembers -- a cached session, the role the
// stream resolved when it opened -- would look correct on one node and be
// wrong here.
//
// # WHAT THIS PROVES
//
// Two nodes over one Postgres. Each has its own pool, its own engine and
// result cache, its own verifier and its own gRPC server, wired by the
// functions boot calls (adoptVerifier, installVerifiedStreamAuth). A client
// dials replica B over a real connection, on a REFRESHED token (never the
// session's first). Then, through replica A only:
//
//   - the session is revoked: B refuses a new stream and an HTTP request at
//     once, and the stream that was already open on B, with a client that is
//     sending nothing, ends by itself;
//   - the person's role changes: the same, and the client that refreshes and
//     dials again is admitted and is now the new role on B;
//   - the person is deactivated: the same;
//   - a stream on B that tries to rotate onto a token of the revoked session
//     is refused and ended.
//
// # HOW TO CONFIRM IT IS LOAD-BEARING
//
// Each of these failed on the code as it was, for a different reason:
//
//   - Key the lookup by the bearer's hash again and the refreshed token is
//     served everywhere (the row holds the first token's hash).
//   - Install the stream interceptor without the standing check, or stop
//     passing the verifier to the gRPC server, and the role change and the
//     deactivation change nothing on B.
//   - Put the receive back inline in the stream loop and the open stream
//     never ends: the client here sends nothing after its first read.
//   - Serve the two reads from a node's result cache and B keeps the answer
//     it read before A wrote.

// recheckEvery is how often a replica in this test re-checks its open
// streams. A node's default is five minutes; the bound under test is "within
// one interval", whatever the interval is.
const recheckEvery = 60 * time.Millisecond

// patient is how long this test waits for something that takes milliseconds:
// a server to start, a stream to end after its next re-check. The waits
// return as soon as the thing happens, so the bound only matters on a machine
// too busy to run a 60 ms timer on time, where a tight one would fail falsely.
const patient = 20 * time.Second

// replica is a standingNode with its own gRPC server listening.
type replica struct {
	*standingNode
	server *memqlgrpc.Server
	conn   *grpc.ClientConn
}

func newReplica(t *testing.T, cluster *standingCluster) *replica {
	t.Helper()
	t.Setenv("MEMQL_GRPC_TLS_CERT_FILE", "")
	t.Setenv("MEMQL_GRPC_TLS_KEY_FILE", "")
	node := newStandingNode(t, cluster)
	server := memqlgrpc.NewServer(loopbackAddress(t), node.app.Logger)
	server.SetEngine(node.app.engine)
	node.app.grpcServer = server
	// What transportBase does for a node with a verifier.
	node.app.installVerifiedStreamAuth()
	server.SetStandingRecheckInterval(recheckEvery)
	server.Start(context.Background())
	t.Cleanup(func() { server.Stop(context.Background()) })
	select {
	case <-server.Ready():
	case <-time.After(patient):
		t.Fatal("the replica's stream server did not start")
	}
	conn, err := grpc.NewClient(server.Address(), grpc.WithTransportCredentials(insecure.NewCredentials()))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	return &replica{standingNode: node, server: server, conn: conn}
}

// dial opens a real stream to this replica on token and proves it works by
// asking who it is. A refusal at stream open arrives on the first read.
func (r *replica) dial(t *testing.T, token string) (memqlv1.MemqlService_StreamClient, *memqlv1.MyAccessResult, error) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*patient)
	t.Cleanup(cancel)
	ctx = metadata.AppendToOutgoingContext(ctx, "authorization", "Bearer "+token)
	stream, err := memqlv1.NewMemqlServiceClient(r.conn).Stream(ctx)
	if err != nil {
		return nil, nil, err
	}
	who, err := whoAmI(stream)
	return stream, who, err
}

func whoAmI(stream memqlv1.MemqlService_StreamClient) (*memqlv1.MyAccessResult, error) {
	if err := stream.Send(&memqlv1.MemqlClientMessage{MessageId: "who", Payload: &memqlv1.MemqlClientMessage_MyAccess{
		MyAccess: &memqlv1.MyAccessMsg{RequestId: "who"},
	}}); err != nil {
		// The refusal is on the receive side; a failed send only says the
		// stream is gone.
		_, rerr := stream.Recv()
		if rerr != nil {
			return nil, rerr
		}
		return nil, err
	}
	for {
		message, err := stream.Recv()
		if err != nil {
			return nil, err
		}
		if result := message.GetMyAccessResult(); result != nil {
			return result, nil
		}
	}
}

// endsByItself waits for the server to end a stream the client is only
// listening on, and returns the status it ended with.
func endsByItself(t *testing.T, stream memqlv1.MemqlService_StreamClient, within time.Duration) error {
	t.Helper()
	ended := make(chan error, 1)
	go func() {
		for {
			if _, err := stream.Recv(); err != nil {
				ended <- err
				return
			}
		}
	}()
	select {
	case err := <-ended:
		return err
	case <-time.After(within):
		t.Fatalf("the stream was still open %s after the change, with re-checks every %s", within, recheckEvery)
		return nil
	}
}

func mustBeRefused(t *testing.T, r *replica, token, why string) {
	t.Helper()
	if _, _, err := r.dial(t, token); status.Code(err) != codes.Unauthenticated || !strings.Contains(err.Error(), why) {
		t.Errorf("a new stream on the other replica: err=%v, want Unauthenticated %q", err, why)
	}
	got, reached := r.get("/memql/query", token, nil)
	if got.Code != http.StatusUnauthorized || reached || !strings.Contains(got.Body.String(), why) {
		t.Errorf("an HTTP request on the other replica: status %d body %q, want 401 %q", got.Code, got.Body, why)
	}
}

func TestAChangeMadeThroughOneReplicaHoldsOnAnother(t *testing.T) {
	cluster := newStandingCluster(t)
	a := newReplica(t, cluster)
	b := newReplica(t, cluster)
	if a.app.engine == b.app.engine || a.db == b.db {
		t.Fatal("the two replicas share an engine or a pool, so nothing here crosses anything")
	}

	// The refresh route's half of the same property, on the same two
	// replicas: deactivated through A, refused on B (refresh_deactivated_db_test.go).
	t.Run("a refresh on B for a person deactivated through A", func(t *testing.T) {
		aRefreshDoesNotMintForADeactivatedPerson(t, cluster, a.standingNode, b.standingNode)
	})

	t.Run("a session revoked through A", func(t *testing.T) {
		user := a.person(t, "writer")
		session := a.signIn(t, cluster, user)
		token := b.refresh(t, cluster, session)

		stream, who, err := b.dial(t, token)
		if err != nil {
			t.Fatalf("a live session did not open a stream on B: %v", err)
		}
		if who.GetRole() != "writer" {
			t.Fatalf("B resolved role %q, want writer", who.GetRole())
		}
		if got, reached := b.get("/memql/query", token, nil); got.Code != http.StatusOK || !reached {
			t.Fatalf("a live session over HTTP on B: status %d", got.Code)
		}

		a.revoke(t, session.sid)

		// The client sends nothing more. The stream on B ends anyway.
		err = endsByItself(t, stream, patient)
		if status.Code(err) != codes.Unauthenticated || !strings.Contains(err.Error(), "session revoked") {
			t.Errorf("the open stream on B ended with %v, want Unauthenticated session revoked", err)
		}
		mustBeRefused(t, b, token, "session revoked")
		mustBeRefused(t, b, session.first, "session revoked")
	})

	// The whole path a person takes: the sign-out is a message on a stream to
	// one replica, handled by that replica's own handler, and the same
	// session's other connection is held by the other replica.
	t.Run("signing out on a stream to A ends the session's stream on B", func(t *testing.T) {
		user := a.person(t, "writer")
		session := a.signIn(t, cluster, user)
		onB, _, err := b.dial(t, b.refresh(t, cluster, session))
		if err != nil {
			t.Fatal(err)
		}
		tokenOnA := a.refresh(t, cluster, session)
		onA, _, err := a.dial(t, tokenOnA)
		if err != nil {
			t.Fatal(err)
		}

		if err := onA.Send(&memqlv1.MemqlClientMessage{MessageId: "out", Payload: &memqlv1.MemqlClientMessage_RevokeCurrentSession{
			RevokeCurrentSession: &memqlv1.RevokeCurrentSessionMsg{RequestId: "out"},
		}}); err != nil {
			t.Fatal(err)
		}
		var result *memqlv1.RevokeCurrentSessionResult
		for result == nil {
			message, err := onA.Recv()
			if err != nil {
				t.Fatalf("A's stream ended before answering the sign-out: %v", err)
			}
			result = message.GetRevokeCurrentSessionResult()
		}
		if !result.GetSuccess() || result.GetErrorCode() != "" || !sameTail(result.GetSessionId(), session.sid) {
			t.Fatalf("the sign-out on A: success=%v code=%q session=%q, want the session %s revoked",
				result.GetSuccess(), result.GetErrorCode(), result.GetSessionId(), session.sid)
		}
		// A ends the stream the sign-out arrived on, after its reply.
		if err := endsByItself(t, onA, patient); status.Code(err) != codes.Unauthenticated {
			t.Errorf("A's stream ended with %v, want Unauthenticated", err)
		}
		// B was told nothing. Its stream on the same session ends at its next
		// check, and nothing of the session opens there again.
		err = endsByItself(t, onB, patient)
		if status.Code(err) != codes.Unauthenticated || !strings.Contains(err.Error(), "session revoked") {
			t.Errorf("the open stream on B ended with %v, want Unauthenticated session revoked", err)
		}
		mustBeRefused(t, b, tokenOnA, "session revoked")
		mustBeRefused(t, b, session.first, "session revoked")
	})

	t.Run("a role changed through A", func(t *testing.T) {
		user := a.person(t, "admin")
		session := a.signIn(t, cluster, user)
		asAdmin := b.refresh(t, cluster, session)

		stream, who, err := b.dial(t, asAdmin)
		if err != nil {
			t.Fatal(err)
		}
		if who.GetRole() != "admin" {
			t.Fatalf("B resolved role %q, want admin", who.GetRole())
		}

		a.change(t, user, map[string]any{"role": "reader"})

		// The stream B opened as an admin does not stay an admin's stream.
		err = endsByItself(t, stream, patient)
		if status.Code(err) != codes.Unauthenticated || !strings.Contains(err.Error(), "token revoked") {
			t.Errorf("the open stream on B ended with %v, want Unauthenticated token revoked", err)
		}
		mustBeRefused(t, b, asAdmin, "token revoked")

		// The client refreshes and dials again: admitted, as a reader now.
		_, who, err = b.dial(t, b.refresh(t, cluster, session))
		if err != nil {
			t.Fatalf("after a refresh the person could not reconnect to B: %v -- a role change must end stale tokens, not the session", err)
		}
		if who.GetRole() != "reader" {
			t.Errorf("after the change and a reconnect, B resolved role %q, want reader", who.GetRole())
		}
	})

	t.Run("a person deactivated through A", func(t *testing.T) {
		user := a.person(t, "admin")
		session := a.signIn(t, cluster, user)
		token := b.refresh(t, cluster, session)
		stream, _, err := b.dial(t, token)
		if err != nil {
			t.Fatal(err)
		}

		a.deactivate(t, user)

		err = endsByItself(t, stream, patient)
		if status.Code(err) != codes.Unauthenticated || !strings.Contains(err.Error(), "account not active") {
			t.Errorf("the open stream on B ended with %v, want Unauthenticated account not active", err)
		}
		mustBeRefused(t, b, token, "account not active")
	})

	t.Run("a stream on B cannot rotate onto a session revoked through A", func(t *testing.T) {
		user := a.person(t, "writer")
		// Two sessions of one person: the stream runs on the first, and tries
		// to rotate onto a token of the second after it is revoked.
		running := a.signIn(t, cluster, user)
		other := a.signIn(t, cluster, user)
		otherToken := b.refresh(t, cluster, other)

		stream, _, err := b.dial(t, b.refresh(t, cluster, running))
		if err != nil {
			t.Fatal(err)
		}
		a.revoke(t, other.sid)

		if err := stream.Send(&memqlv1.MemqlClientMessage{MessageId: "rotate", Payload: &memqlv1.MemqlClientMessage_RotateAuth{
			RotateAuth: &memqlv1.RotateAuthMsg{AccessToken: otherToken},
		}}); err != nil {
			t.Fatal(err)
		}
		var result *memqlv1.RotateAuthResult
		for result == nil {
			message, err := stream.Recv()
			if err != nil {
				t.Fatalf("the stream ended before answering the rotation: %v", err)
			}
			result = message.GetRotateAuthResult()
		}
		if result.GetOk() || result.GetError() != "session_revoked" {
			t.Errorf("rotation onto a revoked session: ok=%v error=%q, want refused as session_revoked", result.GetOk(), result.GetError())
		}
		// The stream's OWN session is untouched, so it keeps running.
		if who, err := whoAmI(stream); err != nil || who.GetRole() != "writer" {
			t.Errorf("a refused rotation ended a stream whose own session still stands: %v", err)
		}

		// Now its own session goes, through A, and it rotates again: refused,
		// and this time the stream ends.
		//
		// TWO THINGS END IT AND THIS TEST DOES NOT PICK BETWEEN THEM: the
		// refused rotation, which re-checks the credential in place at once,
		// and B's own timer, which here fires every 60 ms. Whichever comes
		// first, the client sees the same thing, a stream ended as
		// Unauthenticated. So the token is minted before the revocation, and a
		// send that finds the stream already ended is not a failure: the
		// status is on the receive side. That the rotation alone ends it, with
		// no timer running, is pinned in component/grpc
		// (TestARefusedRotationEndsAStreamWhoseOwnCredentialNoLongerStands).
		// This used to fail the test whenever the timer won, which a loaded
		// machine or the race detector made common.
		last := b.refreshUnchecked(t, cluster, running)
		a.revoke(t, running.sid)
		_ = stream.Send(&memqlv1.MemqlClientMessage{MessageId: "rotate-2", Payload: &memqlv1.MemqlClientMessage_RotateAuth{
			RotateAuth: &memqlv1.RotateAuthMsg{AccessToken: last},
		}})
		err = endsByItself(t, stream, patient)
		if status.Code(err) != codes.Unauthenticated {
			t.Errorf("the stream ended with %v, want Unauthenticated", err)
		}
	})
}
