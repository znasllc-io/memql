package automations

import (
	"context"
	"database/sql"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/core/common"
	"github.com/znasllc-io/memql/core/component"
)

// ClusterExecutionGuard makes EVENT-triggered automations exactly-once
// across the cluster, and makes any double-fire observable (#561).
//
// When a MemQL node-type runs >=2 replicas, the same triggering event can
// reach more than one replica (the EventBridge dedup is per-process). Each
// replica calls Claim(automation, dedupKey) before executing; the claim
// inserts a row keyed by (automation_name, dedup_key) whose PRIMARY KEY lets
// exactly one replica win -- the others skip. dedupKey is the automation's
// InitialChainHead (a deterministic fingerprint of the triggering event), so
// the same event yields the same key on every replica.
//
// OBSERVABILITY -- the whole point of the safety net:
//   - every cross-replica duplicate that gets PREVENTED is WARN-logged with
//     the automation + key + node, and counted (DuplicatesPrevented). A
//     rising count proves events ARE reaching multiple replicas AND that we
//     are correctly collapsing them to one execution.
//   - a claim that can't reach the DB executes UNGUARDED (fail-open: never
//     drop legitimate work) but is WARN-logged + counted (ClaimErrors) so the
//     double-fire WINDOW is never silent.
//   - the claim rows themselves (claimed_by + claimed_at) are an audit trail:
//     a true double-fire is impossible at the DB (the PK rejects the second
//     insert), so any suspected double-fire is investigable from the table.
//   - a periodic summary line logs the running counts.
//
// Started as a Dependency: a background loop prunes expired claim rows and
// emits the summary.
const (
	ClusterGuardComponentName = common.ComponentName("automationClusterGuard")

	clusterGuardDefaultRetention = time.Hour
	clusterGuardPruneInterval    = 10 * time.Minute

	// Fail-open bound defaults (memql#1142). When the DB is unreachable the
	// guard fails OPEN so it never drops legitimate work -- but unbounded
	// fail-open during a DB outage is itself a double-fire multiplier. Admit
	// at most this many unguarded executions per window, then fail CLOSED.
	defaultUnguardedMaxPerWindow = 50
	defaultUnguardedWindowSecs   = 60
)

// ClusterExecutionGuard implements executionClaimer.
type ClusterExecutionGuard struct {
	*component.Component

	dbGetter  func() *bun.DB
	nodeId    string
	logger    Logger
	retention time.Duration

	claimed   atomic.Int64
	prevented atomic.Int64
	errors    atomic.Int64

	// lastSummary is what logSummary last reported, which decides whether the
	// next summary has anything new to say and at which level.
	summaryMu   sync.Mutex
	lastSummary guardSummary

	// Fail-open bound (memql#1142): a windowed cap on how many unguarded
	// executions the fail-open path admits, so a DB outage degrades to
	// "fail open but BOUNDED" rather than an unbounded double-fire
	// multiplier. unguardedMax of 0 means unlimited (the pre-#1142 pure
	// fail-open behavior). now is injectable for tests.
	unguardedMu     sync.Mutex
	unguarded       windowCount
	unguardedMax    int
	unguardedWindow time.Duration
	now             func() time.Time
}

// Logger is the minimal logging surface the guard needs (satisfied by
// *slog.Logger). Kept as an interface so tests can inject a recorder.
type Logger interface {
	Debug(msg string, args ...any)
	Info(msg string, args ...any)
	Warn(msg string, args ...any)
}

// NewClusterExecutionGuard builds the guard. dbGetter is resolved lazily.
func NewClusterExecutionGuard(dbGetter func() *bun.DB, logger Logger) *ClusterExecutionGuard {
	comp, _ := component.New(ClusterGuardComponentName)
	host, _ := os.Hostname()
	if host == "" {
		host = "unknown"
	}
	g := &ClusterExecutionGuard{
		Component:       comp,
		dbGetter:        dbGetter,
		nodeId:          host,
		logger:          logger,
		retention:       clusterGuardDefaultRetention,
		unguardedMax:    envIntDefault("MEMQL_MAX_UNGUARDED_AUTOMATION_EXECUTIONS_PER_WINDOW", defaultUnguardedMaxPerWindow),
		unguardedWindow: time.Duration(envIntDefault("MEMQL_UNGUARDED_AUTOMATION_WINDOW_SECONDS", defaultUnguardedWindowSecs)) * time.Second,
		now:             time.Now,
	}
	if g.unguardedWindow <= 0 {
		g.unguardedWindow = defaultUnguardedWindowSecs * time.Second
	}
	_ = g.ConfigureLifecycle(component.WithRunHook(g.run))
	return g
}

// Claim returns true when THIS node should execute the automation (it won the
// claim, or the guard is degraded and fails open) and false when another
// replica already claimed it (a prevented cross-replica duplicate). The claim
// row is permanent within the prune retention: once won, no peer can re-take
// it until the retention sweep deletes it. This is what event-triggered
// automations and planner plan-execution need -- exactly-once, never re-run.
func (g *ClusterExecutionGuard) Claim(ctx context.Context, automationName, dedupKey string) bool {
	return g.ClaimWithTTL(ctx, automationName, dedupKey, 0)
}

// StrictClusterClaimer admits work only after PostgreSQL confirms its claim.
// It shares the guard's claims and counters without using the scheduler's
// allowance for unguarded execution during a storage outage.
type StrictClusterClaimer struct{ guard *ClusterExecutionGuard }

// StrictClaimer supplies the fail-closed policy used for work run execution,
// where admitting two replicas can duplicate a file or another side effect.
func (g *ClusterExecutionGuard) StrictClaimer() StrictClusterClaimer {
	return StrictClusterClaimer{guard: g}
}

func (c StrictClusterClaimer) ClaimWithTTL(ctx context.Context, name, key string, ttl time.Duration) bool {
	if c.guard == nil {
		return false
	}
	return c.guard.claimWithTTL(ctx, name, key, ttl, false)
}

// Release gives back a claim this node took, so the same (name, key) can be
// claimed again. See ClusterExecutionGuard.ReleaseClaim.
func (c StrictClusterClaimer) Release(ctx context.Context, name, key string) bool {
	if c.guard == nil {
		return false
	}
	return c.guard.ReleaseClaim(ctx, name, key)
}

// ReleaseClaim gives back a claim THIS node took, so a later delivery of the same
// event can claim it again. It is for work that was claimed and then could not
// begin -- nothing was attempted -- and so must remain possible; work that began
// keeps its claim for the retention window, which is the point of one. Only the
// claimant's own row is removed. It reports whether a claim was removed; a claim
// that cannot be reached is left, and logged, and the work stays claimed (the safe
// side: a duplicate is worse than a delay).
func (g *ClusterExecutionGuard) ReleaseClaim(ctx context.Context, automationName, dedupKey string) bool {
	db := g.dbGetter()
	if db == nil || db.DB == nil {
		return false
	}
	res, err := db.DB.ExecContext(ctx,
		`DELETE FROM automation_execution_claims WHERE automation_name = $1 AND dedup_key = $2 AND claimed_by = $3`,
		automationName, dedupKey, g.nodeId)
	if err != nil {
		g.warn("automation execution claim could not be released; it stays claimed",
			"automation", automationName, "dedupKey", dedupKey, "error", err)
		return false
	}
	n, err := res.RowsAffected()
	return err == nil && n > 0
}

// ClaimWithTTL is Claim with an optional attempt-scoped lease. It is the
// opt-in variant (memql#2548): the default Claim path (ttl <= 0) is unchanged,
// so automation/planner callers keep exactly-once-within-retention semantics.
//
// With ttl > 0 an expired claim is RE-WINNABLE: a
// peer takes it over (a fresh insert and a takeover of a stale row both count
// as "won"), while a claim still within its ttl is honoured (the peer loses,
// exactly as before). This bounds the outbound-delivery claim/stamp wedge: a
// replica that dies after claiming an attempt but before stamping a terminal
// status leaves the row pending with a persisted claim; without a lease every
// peer re-claims-and-loses that key until the 1h retention prune elapses. The
// stored expiry also prevents cleanup, or a caller with a shorter TTL, from
// shortening a live claim. Rows written before expiry support use their age.
//
// The ttl must exceed the longest time a LIVE claimant holds the claim (one
// delivery attempt) or a slow-but-alive node is stolen from, double-running
// the attempt; the outbound worker sets it well above its per-request HTTP
// timeout. Delivery is already at-least-once, so a rare re-take under an
// extreme stall re-delivers rather than corrupts.
func (g *ClusterExecutionGuard) ClaimWithTTL(ctx context.Context, automationName, dedupKey string, ttl time.Duration) bool {
	return g.claimWithTTL(ctx, automationName, dedupKey, ttl, true)
}

func (g *ClusterExecutionGuard) claimWithTTL(ctx context.Context, automationName, dedupKey string, ttl time.Duration, allowUnguarded bool) bool {
	db := g.dbGetter()
	if db == nil || db.DB == nil {
		g.errors.Add(1)
		if !allowUnguarded {
			g.warn("work execution claim refused: no database; a persisted claim is required",
				"automation", automationName, "dedupKey", dedupKey)
			return false
		}
		if !g.allowUnguarded() {
			g.warn("automation execution claim skipped -- no database AND the unguarded-execution budget is exhausted; failing CLOSED (skipping) to bound the double-fire window (memql#1142)",
				"automation", automationName)
			return false
		}
		g.warn("automation execution claim skipped -- no database; executing UNGUARDED (possible double-fire window)",
			"automation", automationName)
		return true // fail-open (bounded): never drop legitimate work
	}

	var res sql.Result
	var err error
	if ttl > 0 {
		// Attempt-scoped lease: on conflict, take the claim over only if the
		// existing lease has expired. RowsAffected is 1 for a fresh insert
		// OR a stale-claim takeover (both "won"), and 0 when a peer still holds
		// a fresh claim (lost). Postgres serialises concurrent upserts on the
		// conflicting row, so at most one peer wins a takeover.
		res, err = db.DB.ExecContext(ctx,
			`INSERT INTO automation_execution_claims (automation_name, dedup_key, claimed_by, expires_at)
			 VALUES ($1, $2, $3, now() + make_interval(secs => $4))
			 ON CONFLICT (automation_name, dedup_key)
			 DO UPDATE SET claimed_by = EXCLUDED.claimed_by, claimed_at = now(), expires_at = EXCLUDED.expires_at
			 WHERE COALESCE(automation_execution_claims.expires_at,
               automation_execution_claims.claimed_at + make_interval(secs => $4)) < now()`,
			automationName, dedupKey, g.nodeId, ttl.Seconds())
	} else {
		res, err = db.DB.ExecContext(ctx,
			`INSERT INTO automation_execution_claims (automation_name, dedup_key, claimed_by)
			 VALUES ($1, $2, $3)
			 ON CONFLICT (automation_name, dedup_key) DO NOTHING`,
			automationName, dedupKey, g.nodeId)
	}
	if err != nil {
		g.errors.Add(1)
		if !allowUnguarded {
			g.warn("work execution claim refused: storage failed; a persisted claim is required",
				"automation", automationName, "dedupKey", dedupKey, "error", err)
			return false
		}
		if !g.allowUnguarded() {
			g.warn("automation execution claim failed AND the unguarded-execution budget is exhausted; failing CLOSED (skipping) to bound the double-fire window (memql#1142)",
				"automation", automationName, "dedupKey", dedupKey, "error", err)
			return false
		}
		g.warn("automation execution claim failed -- executing UNGUARDED (possible double-fire window)",
			"automation", automationName, "dedupKey", dedupKey, "error", err)
		return true // fail-open (bounded)
	}

	n, err := res.RowsAffected()
	if err != nil {
		g.errors.Add(1)
		g.warn("execution claim refused: storage did not confirm the claim result",
			"automation", automationName, "dedupKey", dedupKey, "error", err)
		return false
	}
	if n == 0 {
		// Another replica already owns this (automation, event) -> duplicate.
		g.prevented.Add(1)
		// 2026-10-11 idle-instance log volume: 71,105 of these warnings in six hours, about a million log lines a day in total; Debug, the prevented counter keeps the count.
		g.debug("duplicate automation execution prevented by cluster guard",
			"automation", automationName, "dedupKey", dedupKey, "node", g.nodeId)
		return false
	}

	g.claimed.Add(1)
	g.debug("automation execution claimed", "automation", automationName, "node", g.nodeId)
	return true
}

// allowUnguarded bounds the fail-open path (memql#1142): it admits up to
// unguardedMax unguarded executions per window and returns false past that,
// so a DB outage degrades to "fail open but bounded" instead of an unbounded
// double-fire multiplier. A cap of 0 means unlimited (pure fail-open).
func (g *ClusterExecutionGuard) allowUnguarded() bool {
	if g.unguardedMax <= 0 {
		return true
	}
	g.unguardedMu.Lock()
	defer g.unguardedMu.Unlock()
	now := time.Now()
	if g.now != nil {
		now = g.now()
	}
	if now.Sub(g.unguarded.windowStart) > g.unguardedWindow {
		g.unguarded = windowCount{windowStart: now}
	}
	if g.unguarded.count >= g.unguardedMax {
		return false
	}
	g.unguarded.count++
	return true
}

// DuplicatesPrevented / ClaimErrors / Claimed expose the running counts for
// tests + health surfaces.
func (g *ClusterExecutionGuard) DuplicatesPrevented() int64 { return g.prevented.Load() }
func (g *ClusterExecutionGuard) ClaimErrors() int64         { return g.errors.Load() }
func (g *ClusterExecutionGuard) Claimed() int64             { return g.claimed.Load() }

func (g *ClusterExecutionGuard) run(ctx context.Context, markStarted func()) error {
	markStarted()
	t := time.NewTicker(clusterGuardPruneInterval)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
			g.prune(ctx)
			g.logSummary()
		}
	}
}

// prune deletes claim rows older than the retention window so the table stays
// small (the dedup window only needs to span concurrent deliveries).
func (g *ClusterExecutionGuard) prune(ctx context.Context) {
	db := g.dbGetter()
	if db == nil || db.DB == nil {
		return
	}
	cutoff := time.Now().Add(-g.retention)
	if _, err := db.DB.ExecContext(ctx,
		`DELETE FROM automation_execution_claims WHERE claimed_at < $1 AND (expires_at IS NULL OR expires_at < now())`, cutoff); err != nil {
		g.warn("automation cluster guard: prune failed", "error", err)
	}
}

// logSummary emits the running counts -- the at-a-glance double-fire signal.
//
// THE LEVEL FOLLOWS THE NEWS (2026-11-29). A prevented duplicate is the guard
// working -- multi-replica delivery is the normal case, so every replica
// prevents some on every interval -- and it used to make this summary a WARN
// every ten minutes on every node: 64 of them in the 40 minutes after a
// rollout, every one with claimErrors=0. A claim the guard could not DECIDE is
// the one thing here an operator acts on, so the summary WARNs when claimErrors
// grew since the previous summary and is INFO otherwise. A summary whose counts
// have not moved since the last one says nothing new and is skipped; the counts
// are cumulative, so the next line that does appear still carries them all.
// Regression test: TestClusterGuardSummary_WarnsOnlyOnNewClaimErrors.
func (g *ClusterExecutionGuard) logSummary() {
	claimed, prevented, claimErrors := g.claimed.Load(), g.prevented.Load(), g.errors.Load()
	g.summaryMu.Lock()
	last := g.lastSummary
	g.lastSummary = guardSummary{claimed: claimed, prevented: prevented, claimErrors: claimErrors, logged: true}
	g.summaryMu.Unlock()
	if last.logged && last.claimed == claimed && last.prevented == prevented && last.claimErrors == claimErrors {
		return
	}
	level := g.info
	if claimErrors > last.claimErrors {
		level = g.warn
	}
	level("automation cluster guard summary",
		"node", g.nodeId,
		"claimed", claimed,
		"duplicatesPrevented", prevented,
		"claimErrors", claimErrors)
}

// guardSummary is the counts the previous summary line carried.
type guardSummary struct {
	claimed, prevented, claimErrors int64
	logged                          bool
}

func (g *ClusterExecutionGuard) debug(msg string, args ...any) {
	if g.logger != nil {
		g.logger.Debug(msg, args...)
	}
}
func (g *ClusterExecutionGuard) info(msg string, args ...any) {
	if g.logger != nil {
		g.logger.Info(msg, args...)
	}
}
func (g *ClusterExecutionGuard) warn(msg string, args ...any) {
	if g.logger != nil {
		g.logger.Warn(msg, args...)
	}
}
