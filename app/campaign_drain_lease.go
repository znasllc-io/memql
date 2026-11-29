package app

import (
	"github.com/znasllc-io/memql/component/automations"
	"github.com/znasllc-io/memql/component/campaigns"
)

// wireCampaignDrainLease puts this node's campaign drain under the cluster's
// drain lease: the scope campaigns.DrainLeaseScope on the node's cron leader,
// so one node drains at a time and the drain's reads and lock waits no longer
// multiply by the pod count. The decision, its failover and what still runs on
// every node are recorded in component/campaigns/drain_lease.go.
//
// Called from engineAndBus, which every node type runs, so every node whose
// drain runs competes for the one lease: the set of nodes that may drain is the
// set that drained before, and only how many drain at once changes.
//
// A node whose worker does not run the loop (MEMQL_CAMPAIGNS_ENABLED=false on
// that node, or no engine) registers nothing. Registering would let it hold the
// lease while draining nothing, and campaign sending would stop everywhere with
// nothing to say why (TestAReplicaWithCampaignsDisabledNeverTakesTheDrainLease).
//
// The scope rides the cron leader's existing session: ScopedGate adds an
// advisory lock to it, not a connection. Registered here, during composition,
// so the leader's first poll (before its Ready) already contends for it.
//
// A NAMED function, for the reason campaignEmailSender is a named method: an
// anonymous function inside engineAndBus would renumber every later
// `engineAndBus$N` in the architecture model. It is also what the replica test
// drives (campaign_drain_lease_db_test.go).
func wireCampaignDrainLease(worker *campaigns.Worker, leader *automations.CronLeader) {
	if !worker.DrainRunsHere() {
		return
	}
	worker.SetDrainGate(leader.ScopedGate(campaigns.DrainLeaseScope))
}
