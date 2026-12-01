//go:build clustere2e

package clustere2e

// session_revocation_test.go -- the live-cluster half of "a session revoked
// through one replica is refused, and its open streams ended, on every other".
//
// WHAT THE IN-PROCESS GATE CANNOT SAY
// -----------------------------------
// app/session_standing_replicas_db_test.go is the gate: two full nodes over
// one database, each wired by the functions boot calls, with real gRPC
// streams. It proves the decision and the wiring. What it cannot prove is a
// deployment fact: that the bff a client reaches through the real front door
// is running that wiring, behind the real load balancer, against the real
// identity service's tokens. That is asked here, of a running cluster.
//
// IT CANNOT RUN WITHOUT ONE and does not run in CI: the package is behind
// //go:build clustere2e.
//
// IT SPENDS A SESSION, so it does not use MEMQL_E2E_TOKEN. Revoking the token
// every other test in this lane signs in with would fail whichever of them
// ran next, in an order the test binary does not promise. It needs a session
// of its own, in MEMQL_E2E_DISPOSABLE_TOKEN: an access token from a sign-in
// made for this run and for nothing else. It skips, and says so, without one.
//
//	make up SERVERS=2 && make scale N=2
//	MEMQL_E2E_DISPOSABLE_TOKEN=<access token of a throwaway sign-in> \
//	  go test -tags clustere2e -count=1 -timeout 15m \
//	  -run TestARevokedSessionIsEndedOnEveryReplica ./test/clustere2e/
//
// IT TAKES UP TO ONE RE-CHECK INTERVAL. A stream that is already open learns
// of the revocation at its next periodic check
// (component/grpc.DefaultStandingRecheckInterval, five minutes), so the wait
// below is that long plus a margin. The stream the revocation was sent on
// ends at once.

import (
	"context"
	"os"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	memqlgrpc "github.com/znasllc-io/memql/component/grpc"
	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
	memqlclient "github.com/znasllc-io/memql/sdk/go/client"
)

func disposableToken(t *testing.T) string {
	v := os.Getenv("MEMQL_E2E_DISPOSABLE_TOKEN")
	if v == "" {
		t.Skip("MEMQL_E2E_DISPOSABLE_TOKEN not set -- this test REVOKES the session it runs on, so it " +
			"needs the access token of a sign-in made for this run alone, never MEMQL_E2E_TOKEN. " +
			"The in-process gate is app/session_standing_replicas_db_test.go.")
	}
	return v
}

func TestARevokedSessionIsEndedOnEveryReplica(t *testing.T) {
	tok := disposableToken(t)
	wait := memqlgrpc.DefaultStandingRecheckInterval + 90*time.Second
	ctx, cancel := context.WithTimeout(context.Background(), wait+2*time.Minute)
	defer cancel()

	// Enough connections that, through the load balancer, at least one is
	// held by a replica other than the one the revocation is sent to.
	conns := openConnections(ctx, t, tok, connCount)
	defer func() {
		for _, c := range conns {
			c.Close()
		}
	}()

	// Sign out of "this device" on the first connection. Any token of the
	// session will do: the handler names the session by its id.
	reply, err := conns[0].Dispatcher().SendAndWait(ctx, &memqlv1.MemqlClientMessage{
		Payload: &memqlv1.MemqlClientMessage_RevokeCurrentSession{RevokeCurrentSession: &memqlv1.RevokeCurrentSessionMsg{RequestId: "revoke"}},
	})
	if err != nil {
		t.Fatalf("revoke current session: %v", err)
	}
	result := reply.GetRevokeCurrentSessionResult()
	if result == nil || !result.GetSuccess() || result.GetErrorCode() != "" || result.GetSessionId() == "" {
		t.Fatalf("the session was not revoked: %+v -- if errorCode is no_session, the handler looked the "+
			"session up by something other than its id", result)
	}
	revokedAt := time.Now()

	// A NEW stream is refused at once, on whichever replica answers. Dial
	// several times so every replica is asked.
	for i := 0; i < 2*connCount; i++ {
		fresh, err := memqlclient.Connect(ctx, memqlclient.ConnectConfig{Endpoint: endpoint(), Token: tok})
		if err == nil {
			fresh.Close()
			t.Fatalf("dial %d: a new stream opened on a revoked session", i+1)
		}
		if status.Code(err) != codes.Unauthenticated {
			t.Logf("dial %d refused with %v (wanted Unauthenticated; a transport error here is the front door, not the check)", i+1, err)
		}
	}

	// Every stream that was ALREADY open ends, on whichever replica holds it,
	// within one re-check interval.
	for i, c := range conns {
		select {
		case <-c.Dispatcher().Done():
			t.Logf("connection %d ended %s after the revocation: %v", i, time.Since(revokedAt).Round(time.Second), c.Dispatcher().RecvErr())
		case <-time.After(time.Until(revokedAt.Add(wait))):
			t.Fatalf("connection %d was still open %s after its session was revoked: the replica holding it "+
				"never re-checked, or re-checked from something it remembered rather than from the row", i, wait)
		}
	}
}
