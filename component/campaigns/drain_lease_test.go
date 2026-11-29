package campaigns

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// drain_lease_test.go -- the campaign drain runs only on the node holding the
// cluster drain lease (drain_lease.go), driven through DrainOnce against the
// fake engine like the rest of the worker:
//
//	a node without the lease costs nothing   TestADrainPassWithoutTheLeaseMailsNothingAndReadsNothing
//	the lease is asked on every pass         TestTheDrainFollowsTheLeaseOnEveryPass
//	what this process counted still lands    TestANodeWithoutTheLeaseStillWritesTheCountersItObserved
//	its own sends still obey the ramp        TestANodeWithoutTheLeaseStillHoldsItsSendsToTheWarmingStep
//
// The wiring that hands every node the lease, and two replicas over one real
// database, are tested where the lease is composed: app/campaign_drain_lease*.

// drainReads are the cluster-wide reads one drain pass makes before it finds
// any work: the ones that ran once per pod per pass while every node drained.
var drainReads = []string{
	"query drainableSendJobs", "query scheduledSendJobs", "query activeJourneys", "query journeysToRetire",
	"query dueCampaignSeries", "query deferredSingleSends", "query pendingNewsletterWelcomes", "query providerCountersToRepair",
}

// drainReadsMade names the drain reads the engine was asked for.
func drainReadsMade(engine *fakeEngine) []string {
	engine.mu.Lock()
	defer engine.mu.Unlock()
	var made []string
	for _, c := range engine.calls {
		for _, read := range drainReads {
			if strings.HasPrefix(c.query, read+"(") {
				made = append(made, read)
			}
		}
	}
	return made
}

// leaseFixture is one queued send to one subscribed recipient, so a pass that
// drains mails exactly that address.
func leaseFixture() *fakeEngine {
	return &fakeEngine{
		jobs:     []map[string]any{jobRow()},
		campaign: campaignRow(),
		template: templateRow(),
		roster:   []map[string]any{recipientRow("r-1", "reader@example.test", "subscribed")},
	}
}

// TestADrainPassWithoutTheLeaseMailsNothingAndReadsNothing is the point of the
// lease: a node that does not hold it neither sends nor asks the database for
// work. Any read left on this path is paid once per pod per pass, which is the
// cost the lease exists to stop multiplying.
func TestADrainPassWithoutTheLeaseMailsNothingAndReadsNothing(t *testing.T) {
	engine := leaseFixture()
	sender := &recordingSender{}
	w := newTestWorker(t, engine, sender)
	w.SetDrainGate(func() bool { return false })

	w.DrainOnce(context.Background())

	if got := sender.recipients(); len(got) != 0 {
		t.Fatalf("a node without the drain lease mailed %v; only the lease holder drains", got)
	}
	if n := len(engine.calls); n != 0 {
		t.Fatalf("a node without the drain lease made %d engine call(s), the first %q; its pass must ask the database nothing",
			n, engine.calls[0].query)
	}
}

// TestTheDrainFollowsTheLeaseOnEveryPass: the gate is read per pass, not once
// at start, because the lease moves -- a node that takes it over must start
// draining, and one that loses it must stop, without a restart.
func TestTheDrainFollowsTheLeaseOnEveryPass(t *testing.T) {
	engine := leaseFixture()
	sender := &recordingSender{}
	w := newTestWorker(t, engine, sender)
	var held atomic.Bool
	w.SetDrainGate(held.Load)

	w.DrainOnce(context.Background())
	if got := sender.recipients(); len(got) != 0 {
		t.Fatalf("mailed %v before this node held the lease", got)
	}

	held.Store(true)
	w.DrainOnce(context.Background())
	if got := sender.recipients(); len(got) != 1 || got[0] != "reader@example.test" {
		t.Fatalf("the lease holder mailed %v; want the queued recipient reader@example.test", got)
	}
	if made := drainReadsMade(engine); len(made) == 0 {
		t.Fatal("the lease holder's pass made none of the drain's reads")
	}

	held.Store(false)
	before := len(engine.calls)
	w.DrainOnce(context.Background())
	if after := len(engine.calls); after != before {
		t.Fatalf("a node that lost the lease made %d more engine call(s), the first %q", after-before, engine.calls[before].query)
	}
}

// TestANodeWithoutTheLeaseStillWritesTheCountersItObserved: a single send made
// through a builtin, and provider feedback ingested on this node, count into
// THIS process's reputation collector, and the counters reach the database
// only when the process flushes them. A node without the lease must still
// flush, or every bounce it ingested is lost to the warming ramp and to the
// operator's reputation view.
func TestANodeWithoutTheLeaseStillWritesTheCountersItObserved(t *testing.T) {
	engine := &fakeEngine{}
	w := newTestWorker(t, engine, &recordingSender{})
	w.SetDrainGate(func() bool { return false })
	w.reputation.observe(time.Now().UTC(), "someone@bounced.example", "hard_bounce")

	w.DrainOnce(context.Background())

	writes := engine.mutations("recordReputationWindow")
	if len(writes) != 1 {
		t.Fatalf("a node without the lease wrote %d reputation row(s) for the bounce it counted; want 1", len(writes))
	}
	if q := writes[0].query; argOf(q, "domain") != "bounced.example" || !strings.Contains(q, "hardBounce: 1") || argOf(q, "nodeId") != "n1" {
		t.Errorf("the flushed row does not carry this node's hard bounce at bounced.example: %s", q)
	}
	if made := drainReadsMade(engine); len(made) != 0 {
		t.Errorf("flushing this node's counters also ran the drain's reads %v", made)
	}
}

// TestANodeWithoutTheLeaseStillHoldsItsSendsToTheWarmingStep: the limiter is
// per process, and a builtin's single send on this node draws on this node's
// bucket. The ramp may only ever hold the rate down, so a node without the
// lease must still apply the current step to its own limiter; otherwise every
// node but the holder sends at the full configured rate while the ramp says 5.
func TestANodeWithoutTheLeaseStillHoldsItsSendsToTheWarmingStep(t *testing.T) {
	w := warmupWorker(t)
	engine := w.store.engine.(*fakeEngine)
	w.SetDrainGate(func() bool { return false })
	if got := w.limiter.Rate(); got != 1000 {
		t.Fatalf("fixture limiter starts at %d per minute; want the configured 1000", got)
	}

	w.DrainOnce(context.Background())

	if got := w.limiter.Rate(); got != 5 {
		t.Fatalf("a node without the lease left its limiter at %d per minute; the ramp's first step is 5", got)
	}
	if made := drainReadsMade(engine); len(made) != 0 {
		t.Errorf("applying the ramp on a node without the lease also ran the drain's reads %v", made)
	}
}
