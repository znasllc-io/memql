package campaigns

import "context"

// drain_lease.go -- the campaign drain runs on ONE node at a time.
//
// # Why
//
// Every engine node builds this worker (app/engine.go), and until this lease
// every one of them ran the whole drain every MEMQL_CAMPAIGNS_POLL_SECONDS. A
// pass opens with a fixed set of cluster-wide reads -- the send-job queue, the
// due series and schedules, the deferred single sends, the pending welcomes,
// the journeys to run and retire, the provider-counter repair queue -- and the
// journeys' own reads under their locks, so its cost grew with the number of
// pods, not with the campaign work. Measured on a 16-pod cluster (2026-11-29):
// each of those reads ran about once a second and each journey read about
// three times a second, together roughly a tenth of the engine's query time on
// a database already short of CPU, and the pods queued on the same per-journey
// locks until their waits ran out ("shared write coordination is busy"). The
// useful work was the same either way: the per-job claims and per-journey
// locks let one pod act on each item, so the other fifteen paid for the reads
// and the waits and found nothing.
//
// # What decides
//
// A cluster lease: the cron leader's scoped advisory lock for DrainLeaseScope
// (component/automations, CronLeader.ScopedGate), held on the one session that
// leader already keeps on the direct endpoint, so the lease costs no
// connection. The application registers it on every node whose drain runs
// (app/campaign_drain_lease.go). Each pass asks it first: the holder drains,
// and every other node drains nothing and asks the database nothing for the
// drain.
//
// # Who competes
//
// Every node type whose worker runs the drain (DrainRunsHere) -- the set that
// drained before. Each has the email sender, the core campaigns DSL and the
// same egress, and each could already win any job's claim, so no node can take
// the lease that could not drain. A node with MEMQL_CAMPAIGNS_ENABLED=false
// does NOT compete: holding the lease without running the loop would stop the
// drain everywhere. A shorter, named list of node types would be one more list
// to keep in step when a node type is added or retired, and a deployment that
// scaled the listed types to zero would send nothing and say nothing.
//
// # Failover, and with no holder
//
// The lease belongs to the leader's database session. A holder that stops --
// a rolling deploy, a drained machine, a crash its kernel reports -- closes the
// session, PostgreSQL releases the lock, another node's leader takes it on its
// next poll (every 10 s) and that node drains on its next pass. A holder that
// goes silent without closing its connection -- its machine vanishes, or the
// network between it and the database fails -- sends no more statements, and
// PostgreSQL ends its session once it has been idle for 30 s (the lease
// session's idle_session_timeout, cronLeaderIdleSessionTimeout in
// component/automations/cron_leader.go), which releases the lock: the drain
// moves in about half a minute plus one poll. Without that bound the session
// outlived its client for as long as TCP keepalive took, about 2 h 11 min on
// production's defaults (measured 2026-11-29), and no node drained meanwhile;
// a database that refuses the setting still leaves that window, and the cron
// leader logs one warning per session when it does. With the database
// unreachable no node holds the lease and nothing drains, the cron leader's
// fail-closed stance -- a delayed message can be sent later, a duplicate
// cannot be recalled.
//
// # What the lease does not replace
//
// The per-job claims (processJob), the per-journey locks (journeyGate) and the
// receipt locks stay as they were, because a handover can overlap two passes:
// a node that loses the lease finishes the pass it is in, and on shutdown the
// cron leader stops before this worker (its Order is higher), so a successor's
// first pass may run beside the old holder's last. Those locks are what keep
// that overlap correct; the lease only stops the passes multiplying.
//
// # What still runs on every node
//
//   - This process's own send state, every pass (keepLocalSendState). A single
//     send made through a builtin draws on THIS process's token bucket, and
//     provider feedback ingested here, like the sends made here, counts into
//     THIS process's reputation counters. So a node without the lease still
//     holds its bucket to the warming ramp's step and still writes what it
//     counted. Both are cheap: the ramp is off by default and, when on,
//     re-reads its evidence at most every five minutes, and a flush with
//     nothing counted writes nothing.
//   - The recipient digest sweep (digest_sweep.go), on its own hourly schedule
//     and deliberately on every replica, as its header explains.
//   - The DSL-callable builtins, on whichever node a call reaches. Their cost
//     follows the calls, not the pods.
//
// # The send rate
//
// The token bucket is per process (limiter.go). While every node drained,
// each did so with its own bucket, and successive batches of one campaign
// could come from different pods with full buckets, so the drain could send at
// up to the configured rate times the number of pods. One node drains now, so
// MEMQL_CAMPAIGNS_SEND_RATE_PER_MINUTE is the cluster's rate for everything
// the drain sends: campaign batches, journey steps, welcomes and deferred
// single sends. Two things still add to it: a single send made through a
// builtin draws on the bucket of the node it runs on, and a node that takes
// the lease over may start with a full bucket, one minute's allowance.
//
// Tests: drain_lease_test.go (a node without the lease reads and sends
// nothing, the lease is asked on every pass, and the node's own counters and
// ramp are kept), app/campaign_drain_lease_db_test.go (two replicas over one
// database: one drains, a survivor takes over, a node with campaigns disabled
// never takes the lease), and
// component/automations/cron_leader_session_db_test.go (a silent holder's
// session is ended by the server and another leader takes the lease).

// DrainLeaseScope names the cron leader scope the campaign drain runs under.
// Every node that drains registers the same scope, so they share one lease.
// It is a native lease: an authored schedule may not name it as its own
// (app/automation_schedule_placement.go refuses one that does), because the
// two would share an advisory lock and run only where the other holds it.
const DrainLeaseScope = "campaigns:drain"

// SetDrainGate installs the lease the drain runs under: a pass drains only
// while gate answers true, and the gate is asked at the start of every pass.
// The application installs the node's scoped cron lease for DrainLeaseScope
// (app/campaign_drain_lease.go).
//
// No gate means this process drains on every pass: a single process, a test,
// or a tool driving DrainOnce itself. That default fails toward the old
// behaviour rather than toward silence -- every node draining is costly but
// correct under the claims, while a gate nobody installed that answered false
// would stop campaign sending with nothing to say why.
func (w *Worker) SetDrainGate(gate func() bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.drainGate = gate
}

// DrainRunsHere reports whether this worker runs the drain loop on this node:
// campaigns are enabled (MEMQL_CAMPAIGNS_ENABLED) and an engine is wired. Only
// such a node may compete for the drain lease. It is the condition Start
// decides on, without Start's log lines.
func (w *Worker) DrainRunsHere() bool {
	return w.cfg.Enabled && w.store != nil && w.store.engine != nil
}

// holdsDrainLease asks the gate for this pass, and logs the moment this node
// takes or gives up the lease: which node drains is the first question when
// nothing is sending, and one line at each change answers it without a line
// per tick.
func (w *Worker) holdsDrainLease() bool {
	w.mu.Lock()
	gate := w.drainGate
	w.mu.Unlock()
	if gate == nil {
		return true
	}
	held := gate()
	if was := w.drainLeaseSeen.Swap(held); was != held {
		if held {
			w.logger.Info("campaigns worker: this node holds the campaign drain lease and drains for the cluster", "lease", DrainLeaseScope)
		} else {
			w.logger.Info("campaigns worker: this node no longer holds the campaign drain lease; another node drains", "lease", DrainLeaseScope)
		}
	}
	return held
}

// keepLocalSendState is a pass on a node without the drain lease: it keeps
// what belongs to this PROCESS rather than to the cluster's queue. The
// warming ramp's step goes onto this process's limiter, which a builtin's
// single send here draws on, and the reputation counters this process
// observed are written. On the lease holder both run inside the drain
// workflow instead (campaignDrainWorkflow), in the order it authors.
func (w *Worker) keepLocalSendState(ctx context.Context) {
	systemCtx := w.systemActorContext(ctx)
	w.applyWarmup(systemCtx, w.nowUTC())
	w.flushReputation(systemCtx)
}
