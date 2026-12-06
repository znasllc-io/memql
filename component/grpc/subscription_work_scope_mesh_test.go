package memql

// THE CROSS-NODE GATE for Work kept apart by destination.
//
// One person can have MemQL OS and an installed deployable open at once, each
// on its own stream, and both streams can land on one replica. A run written
// on ANOTHER replica reaches this one as a forwarded graph event, and the row
// gate is the only thing between that event and every stream the person has
// open here. Their rows share an owner, so the owner tier admits all of them:
// what keeps a deployable's run out of the OS window, and an OS run out of the
// deployable, is the destination on the stream compared with the destination
// on the row.
//
// No build tag, for the reason subscription_rowauthz_mesh_test.go gives: a
// gate that needs a live cluster is skipped on every lane that does not boot
// one.
//
// HOW TO CONFIRM IT IS LOAD-BEARING. Remove the workScopeAdmitsRow check at
// the top of rowAuthzAdmitsMode (component/memql/rowauthz_enforce.go): the
// first assertion of each case below fails, and the single-node read tests
// stay green because the read path filters in SQL as well.

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/events"
	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
	memqlengine "github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/component/node"
)

const workScopeProbeConcept = "v1:work:run"

// destinationStream is one stream of the same person on the receiving replica,
// opened from the destination named. Empty is MemQL OS.
func destinationStream(t *testing.T, userId, destination string) (*streamSession, *recordingClientStream) {
	t.Helper()
	rec := newRecordingClientStream(context.Background())
	svc := &service{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	s := newTestStreamSession(svc, rec)
	s.subscriptions.Store("sub-"+destination, &subscriptionInfo{
		kind:     memqlv1.SubscriptionKind_SUBSCRIPTION_KIND_GRAPH_EVENTS,
		patterns: []string{"graph.node.*.#"},
	})
	s.accessMu.Lock()
	s.access = &auth.AccessContext{UserId: userId, Role: auth.RoleWriter, WorkScope: destination}
	s.accessLoaded = true
	s.accessMu.Unlock()
	return s, rec
}

// runEventFrom is a run's graph event as the writing replica publishes it. A
// run written in MemQL OS carries no destination at all, which is also what
// every run written before destinations existed looks like.
func runEventFrom(owner, runId, destination string) events.Event {
	row := map[string]any{"ownerUserId": owner, "status": "running"}
	if destination != "" {
		row["workScope"] = destination
	}
	envelope := map[string]any{
		"id": workScopeProbeConcept + ":" + runId, "nodeId": workScopeProbeConcept + ":" + runId,
		"concept": workScopeProbeConcept, "createdAt": time.Now().UTC().Format(time.RFC3339),
		"payload": row,
	}
	for k, v := range row {
		envelope[k] = v
	}
	return events.Event{
		Topic: "graph.node.updated." + workScopeProbeConcept, Kind: events.KindNodeUpdated,
		Timestamp: time.Now(), Payload: envelope,
	}
}

func TestWorkEventsReachOnlyTheirDestinationAfterAMeshForward(t *testing.T) {
	if _, err := memqlengine.LoadUnifiedConcepts(nil); err != nil {
		t.Fatalf("LoadUnifiedConcepts: %v", err)
	}
	// POSITIVE CONTROLS. A run with no tier would admit everyone, and an event
	// the mesh does not forward never reaches the second replica, so either
	// would make the assertions below true of nothing.
	run, err := memorynodes.Get(workScopeProbeConcept)
	require.NoError(t, err)
	require.NotNil(t, run.RowAuthz, "v1:work:run declares no tier; this test would measure an undeclared concept")
	forward, _, _ := node.ForwardDecisionFor("graph.node.updated." + workScopeProbeConcept)
	require.True(t, forward, "a run's update is not forwarded across the mesh, so this test never exercises the hop")

	const (
		alice      = "v1:identity:user:alice"
		production = "site:6a1f0c:production"
		sandbox    = "site:6a1f0c:sandbox"
	)
	destinations := []string{"", production, sandbox}
	name := func(destination string) string {
		if destination == "" {
			return "MemQL OS"
		}
		return destination
	}

	for _, written := range destinations {
		delivered := forwardAcrossMesh(t, runEventFrom(alice, "run-"+name(written), written), "node-1")
		for _, open := range destinations {
			stream, rec := destinationStream(t, alice, open)
			stream.handleBusEvent(delivered)
			got := notificationsOf(t, rec)
			if open != written {
				require.Empty(t, got,
					"a run written in %s reached the same person's stream opened from %s after crossing the mesh",
					name(written), name(open))
				continue
			}
			require.Len(t, got, 1,
				"a run written in %s did not reach its own person's stream there after crossing the mesh; "+
					"the destination on the row or on the stream was lost on the way", name(written))
			require.False(t, got[0].GetPayloadOmitted())
			// Ids are bare at the wire seam.
			require.Equal(t, "alice", got[0].GetPayload().GetFields()["ownerUserId"].GetStringValue())
		}
	}
}
