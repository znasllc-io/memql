package app

import (
	"log/slog"

	"github.com/znasllc-io/memql/component/events"
	"github.com/znasllc-io/memql/component/node"
	workspine "github.com/znasllc-io/memql/integrations/work"
)

// work_recovery_off_mesh.go -- the work sweep's recovery seams on a node
// outside the mesh (the identity node).
//
// WHY THIS EXISTS (2026-11-29). sweepWaitingWorkRuns runs on the CRON LEADER,
// which is whichever node holds the cluster-wide advisory lock -- identity as
// often as any other. A stale run whose owner chose Apps is offered to the
// agents over the durable run delivery and judged by whether one really
// claimed it (integrations/work recoverAppRun), which needs three seams the
// cluster phase installs only inside its mesh block: the run claimer (whose
// claim observation is a database read any node can make), the recovery
// publisher, and a RunDelivery producer to carry the hint durably. Identity is
// not a mesh node type, so it had none of them, and every pass it led answered
// "Apps recovery requires shared claim observation": the run was neither
// recovered nor closed, for as long as identity held the lock (21 WARNs for one
// run in the 40 minutes after the 2026-11-29 rollout).
//
// WHAT IT INSTALLS, AND WHAT IT DOES NOT. The same strict claimer the mesh
// nodes use, the local bus as the publisher, and a PRODUCER-ONLY RunDelivery
// over a durable-only substrate (no mesh fast path: identity sends no hints
// down the bffs' streams, and the agents' durable consumers poll the outbox).
// The producer also durably publishes the run graph events this node writes --
// a sweep's resume or close -- which is strictly additive, exactly as on every
// mesh node: the executing replica claims a run before it runs it, so a second
// delivery collapses at the claim. It installs no dispatcher and no compiler,
// so this node still executes nothing. The substrate is not stored on the App:
// nothing else on a non-mesh node streams through it.
//
// Test: TestWorkRecoveryOffMeshInstallsTheSweepsSeams.

// workRecoverySeams is the slice of the work integration this wiring needs.
type workRecoverySeams interface {
	SetRunClaimer(workspine.RunClaimer)
	SetAppRecoveryPublisher(func(events.Event))
}

// wireWorkRecoveryOffMesh installs the claimer and the recovery publisher and
// returns the producer-only RunDelivery to add to the node's dependencies, or
// nil -- installing nothing -- when any input is missing.
func wireWorkRecoveryOffMesh(work workRecoverySeams, claimer workspine.RunClaimer, bus *events.Bus, self *node.Identity, substrate node.DeliverySubstrate, logger *slog.Logger) *node.RunDelivery {
	if work == nil || claimer == nil || bus == nil || substrate == nil {
		return nil
	}
	rd := node.NewRunDelivery(self, substrate, bus, false, logger)
	if rd == nil {
		return nil
	}
	work.SetRunClaimer(claimer)
	work.SetAppRecoveryPublisher(bus.Publish)
	return rd
}
