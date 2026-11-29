package app

// campaign_drain_lease_wiring_test.go -- guards the call that gives every node's
// campaigns worker the drain lease.
//
// WHY A SOURCE-LEVEL GUARD, as campaign_digest_sweep_wiring_test.go: nothing in
// the repo calls app.Build(), and standing up a real App needs a database. What
// the lease does across replicas is tested on the wiring function itself
// (campaign_drain_lease_db_test.go); what only this file can lose is the CALL.
// Delete it and every one of those tests still passes while every node goes back
// to draining on every pass, and the drain's reads and lock waits multiply by
// the pod count again.

import (
	"strings"
	"testing"
)

func TestEveryNodeGivesItsCampaignsWorkerTheDrainLease(t *testing.T) {
	src := readAppFile(t, "engine.go")
	build := strings.Index(src, "campaignWorker := campaigns.NewWorker(")
	if build < 0 {
		t.Fatal("could not find the campaigns worker's construction in engine.go; this guard needs updating")
	}
	const wire = "wireCampaignDrainLease(campaignWorker, cronLeader)"
	at := strings.Index(src, wire)
	if at < 0 || at < build {
		t.Fatal("engineAndBus no longer hands the campaigns worker the drain lease. Every node would drain on every pass " +
			"and the drain's cost would multiply by the pod count. Restore " + wire + ".")
	}
	// The scope is registered on the leader during composition, before the
	// dependencies start, so the leader's first poll already contends for it.
	if start := strings.Index(src, "a.Dependencies = append(a.Dependencies, campaignWorker)"); start < 0 || at > start {
		t.Error("the drain lease should be wired before the campaigns worker is registered as a dependency")
	}
}
