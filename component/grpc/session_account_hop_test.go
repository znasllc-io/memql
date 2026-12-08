package memql

// THE HOP (account switching, Task 1.6): a switch announced through one
// replica closes the session's stream held by another, within two seconds.
//
// WHY THIS LIVES IN A PLAIN TEST AND NOT ONLY IN test/clustere2e. The cluster
// suite needs a live two-replica k3d cluster and skips everywhere one is not
// running; a gate skipped by default cannot stand between this feature and the
// bug it exists to prevent (the argument subscription_rowauthz_mesh_test.go
// makes). So this test stands up the REAL mesh in-process: two nodes, each with
// its own bus, a real node.EventBridge, real NodeService streams over loopback
// gRPC, and the production routing table (the rule is whatever
// component/node/routing_session_account.go registers). Nothing is forwarded by
// hand: remove that rule and the announcement never leaves node A.
//
// Replica A is a real engine publishing through the same PublishSessionAccountChanged
// the accountSwitch builtin calls (component/memql's
// TestASwitchAnnouncesItselfAfterTheRowCommits pins that call over a real
// database). Replica B holds a person's stream, served by the real Stream loop.
//
// NOT VERIFIED HERE: a live k3d cluster with two bff pods.

import (
	"context"
	"io"
	"log/slog"
	"net"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/events"
	"github.com/znasllc-io/memql/component/node"
)

type hopReplica struct {
	identity *node.Identity
	bus      *events.Bus
	pm       *node.PeerManager
	bridge   *node.EventBridge
}

func hopLogger() *slog.Logger { return slog.New(slog.NewTextHandler(io.Discard, nil)) }

func hopAddress(t *testing.T) string {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	_ = l.Close()
	return addr
}

func newHopReplica(t *testing.T, ctx context.Context, id string, nt node.NodeType) *hopReplica {
	t.Helper()
	addr := hopAddress(t)
	t.Setenv("MEMQL_NODE_SERVICE_ADDRESS", addr)
	bus := events.NewBus(events.WithLogger(hopLogger()))
	t.Cleanup(bus.Close)
	ident := &node.Identity{ID: id, Type: nt, Address: addr}
	pm := node.NewPeerManager(ident, hopLogger())
	bridge := node.NewEventBridge(ident, bus, pm, hopLogger())
	server := node.NewNodeServer(ident, pm, hopLogger())
	pm.Start(ctx)
	bridge.Start(ctx)
	server.Start(ctx)
	t.Cleanup(func() {
		server.Stop(context.Background())
		bridge.Stop(context.Background())
		pm.Stop(context.Background())
	})
	select {
	case <-server.Ready():
	case <-time.After(5 * time.Second):
		t.Fatalf("%s: node server never came up on %s", id, addr)
	}
	return &hopReplica{identity: ident, bus: bus, pm: pm, bridge: bridge}
}

func TestASwitchThroughOneReplicaClosesTheSessionsStreamOnAnother(t *testing.T) {
	meshCtx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	a := newHopReplica(t, meshCtx, "bff-a", node.NodeTypeBFF)
	b := newHopReplica(t, meshCtx, "utcp-b", node.NodeTypeUTCP)
	wd := node.NewWorkerDialer(a.identity, a.pm, nil, nil,
		[]node.WorkerTarget{{NodeType: b.identity.Type, Address: b.identity.Address}}, hopLogger())
	wd.Start(meshCtx)
	t.Cleanup(func() { wd.Stop(context.Background()) })
	linked := func(from, to *hopReplica, via ...string) bool {
		for _, l := range from.bridge.MeshReport().Links {
			if l.Node != to.identity.ID {
				continue
			}
			for _, v := range via {
				if l.Via == v {
					return true
				}
			}
		}
		return false
	}
	deadline := time.Now().Add(10 * time.Second)
	for !(linked(a, b, "dialed", "both") && linked(b, a, "accepted", "both")) {
		if time.Now().After(deadline) {
			t.Fatal("the two replicas never linked")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// Replica B: a person's stream on session sess-hop, plus one of another
	// session that must stay open.
	src := &fakeSessionAccounts{answers: map[string]auth.SessionAccount{
		"sess-hop":   {Account: "a", SetBy: auth.SessionAccountChosen},
		"sess-other": {Account: "a", SetBy: auth.SessionAccountChosen},
	}}
	svcB := serviceOverAccounts(t, src, b.bus)
	svcB.startSessionAccountAnnouncements(meshCtx)
	ss, done := openStream(t, svcB, "sess-hop")
	_, doneOther := openStream(t, svcB, "sess-other")

	// Replica A: a real engine on its bus makes the announcement a switch makes.
	engA := newRealDSLEngine(t)
	engA.SetEventBus(a.bus)
	start := time.Now()
	engA.PublishSessionAccountChanged("sess-hop", accountStreamUser)

	err, ended := awaitStreamEnd(t, done, 2*time.Second)
	if !ended {
		t.Fatal("the stream on replica B was still open two seconds after replica A announced the switch: " +
			"the announcement did not cross the mesh (is the routing rule registered?)")
	}
	if st, _ := status.FromError(err); st.Code() != codes.Aborted || st.Message() != "account_switched" {
		t.Fatalf("the stream ended with %v, want Aborted account_switched", err)
	}
	if ss.closeReason() != "account_switched" {
		t.Fatalf("trailer reason %q", ss.closeReason())
	}
	t.Logf("closed on the other replica after %v", time.Since(start))
	if _, still := awaitStreamEnd(t, doneOther, 300*time.Millisecond); still {
		t.Fatal("another session's stream on replica B was closed")
	}
}
