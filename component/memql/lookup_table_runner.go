package memql

// lookup_table_runner.go -- this node's half of the lookup table
// (component/database/memory-nodes/lookup_table.go, design record
// docs/superpowers/specs/2026-11-29-memory-nodes-lookup-table-design.md).
//
// # What it keeps, and who reads it
//
// Every lookup asks lookupPlace (latest_scan_lookup.go) whether to read the
// table or the old index, and lookupPlace answers from this node's copy of the
// cluster's switch and key states. The copy lives in an atomic pointer on the
// engine, and this runner is the only thing that sets it: every five seconds
// it reads the two from the database. A node that has not read them yet (nil)
// reads the indexes, which exist until a minute after the switch is on. So the
// runner reads once before it reports started (run), and a node restarting into
// a cluster that already reads the table does not send its first lookups to
// indexes that are gone.
//
// # Which node does what
//
// On EVERY node, because every node type runs lookups: the reading, and the
// node's word in the reader handshake (memorynodes.EnableLookupTableReadsWhenReady),
// which says this engine reads the table once the switch is on. The switch
// turns on only when every key is ready and every running node has said so, so
// an older engine still serving during a rollout keeps it off.
//
// On ONE node at a time, the one holding the job's lease: the job itself, one
// step after another, each bounded (memorynodes.LookupTableJob.Step): the five
// unneeded indexes dropped, every concept filled and checked, the keys marked
// ready, the 27 lookup indexes dropped a minute after the switch, and a daily
// check of the last two days' versions. It needs nobody's go-ahead. A node that
// stops lets the lease lapse within two minutes, and the next starts the
// unfinished concept over.
//
// # What it reports
//
// A dropped index, a drop that waits for the table and a concept made ready are
// Info lines; a drop that failed otherwise is an Error line, and the job goes on
// without that index. A check that found entries missing or extra is a Warn line
// and memql_lookup_table_repairs_total: the entries are already repaired;
// repairs on every daily check mean writes reach "MemoryNodes" without the
// triggers, while a few during a fill can be versions deleted or rewritten as it
// read them. Missing triggers are an Error line every minute until they are
// back: every key is back to filling, so lookups read whole concepts, and
// nothing is filled, marked or dropped meanwhile.
//
// A node that has never read the switch retries at every tick after a failed
// reading, not after the backoff (pass): until it reads it, its lookups go to
// the indexes, which may be gone.
//
// Tests: lookup_table_db_test.go (the read path in both places), and
// component/database lookup_table_job_db_test.go (the job end to end).

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/uptrace/bun"

	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/metrics"
	"github.com/znasllc-io/memql/core/common"
	"github.com/znasllc-io/memql/core/component"
)

const (
	// lookupTableInterval is how often a node re-reads the switch. The job
	// waits lookupDropDelay (a minute) after the switch before it drops an
	// index, so every node has re-read it many times by then.
	lookupTableInterval = 5 * time.Second
	// lookupTableDeadline bounds one reading and handshake, and the first
	// reading a node waits for before it serves.
	lookupTableDeadline = 5 * time.Second
	// lookupTableBackoff follows a failed reading or step. The usual cause is a
	// rollout's own: a node of this release serving before the migration that
	// creates the table has run.
	lookupTableBackoff = time.Minute
	// lookupJobIdle is the pause of the job's loop when there is nothing to do
	// or the lease is another node's.
	lookupJobIdle = 5 * time.Second
	// lookupJobStepDeadline bounds one step. A step is one statement or two;
	// the pool's own statement timeout is the tighter bound.
	lookupJobStepDeadline = time.Minute
)

// SetLookupTableState sets this node's copy of the lookup table's switch and
// key states. The runner calls it every few seconds; a test calls it to put an
// engine on either side of the switch without a fleet. It decides nothing for
// the cluster.
func (e *MemQLEngine) SetLookupTableState(state *memorynodes.LookupTableState) {
	e.lookupTable.Store(state)
	metrics.SetLookupTableReads(state != nil && state.Reads)
}

// LookupTableRunner mirrors the lookup table's switch into the engine, speaks
// for this node in its handshake, and runs the job while it holds the lease.
// One per node; registered after the engine (app/engine.go), so it starts after
// it and stops before it.
type LookupTableRunner struct {
	*component.Component
	engine   *MemQLEngine
	provider func() *bun.DB
	nodeID   func() string
	logger   *slog.Logger
	// interval and idle are lookupTableInterval and lookupJobIdle: seams for a
	// test whose loop has to turn in milliseconds, not configuration.
	interval time.Duration
	idle     time.Duration
	job      memorynodes.LookupTableJob
	// lastWarn spaces the warnings of failed readings; only run's goroutine
	// touches it.
	lastWarn time.Time
}

// NewLookupTableRunner builds the runner for one node. provider and nodeID are
// resolved on every tick: the database connects late, and a node learns its id
// in the cluster phase. A node with no id does not advertise and never takes
// the job; one with no database skips the tick.
func NewLookupTableRunner(e *MemQLEngine, provider func() *bun.DB, nodeID func() string, logger *slog.Logger) (*LookupTableRunner, error) {
	if e == nil || provider == nil || nodeID == nil {
		return nil, errors.New("lookup table runner: the engine, the database provider and the node id are all required")
	}
	comp, err := component.New(common.ComponentName("lookupTableRunner"))
	if err != nil {
		return nil, err
	}
	if logger == nil {
		logger = slog.Default()
	}
	r := &LookupTableRunner{
		Component: comp,
		engine:    e,
		provider:  provider,
		nodeID:    nodeID,
		logger:    logger,
		interval:  lookupTableInterval,
		idle:      lookupJobIdle,
	}
	if err := r.ConfigureLifecycle(component.WithRunHook(r.run)); err != nil {
		return nil, err
	}
	return r, nil
}

// run reads the switch once before it reports started, then ticks, with the
// job in a loop of its own so a long fill never delays a reading.
func (r *LookupTableRunner) run(ctx context.Context, markStarted func()) error {
	retryAfter := r.pass(ctx, time.Now(), r.readState)
	markStarted()
	jobDone := make(chan struct{})
	go func() {
		defer close(jobDone)
		r.jobLoop(ctx)
	}()
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			<-jobDone
			return nil
		case now := <-ticker.C:
			if now.Before(retryAfter) {
				continue
			}
			retryAfter = r.pass(ctx, now, r.tick)
		}
	}
}

// pass runs step under the tick's deadline and answers when the next may run.
//
// After a failure, a node that has read the switch once waits the backoff:
// what it last read is at most one reading old. A node that has never read it
// tries again at the next tick instead, because until it has, its lookups go
// to the indexes, and once the job has dropped them an index-shaped lookup
// reads every version's payload of its concept. The warning is at most one per
// backoff either way.
func (r *LookupTableRunner) pass(ctx context.Context, now time.Time, step func(context.Context) error) time.Time {
	stepCtx, cancel := context.WithTimeout(ctx, lookupTableDeadline)
	defer cancel()
	err := step(stepCtx)
	if err == nil || ctx.Err() != nil {
		return time.Time{}
	}
	retryAfter := now.Add(lookupTableBackoff)
	if r.engine.lookupTable.Load() == nil {
		retryAfter = time.Time{}
	}
	if r.lastWarn.IsZero() || now.Sub(r.lastWarn) >= lookupTableBackoff {
		r.lastWarn = now
		r.logger.Warn("lookup table: reading the switch failed", "error", err, "neverRead", retryAfter.IsZero())
	}
	return retryAfter
}

// tick reads the switch and gives this node's word in the handshake: it reads
// the table once the switch is on, and, when every key is ready, it may turn
// the switch on itself.
func (r *LookupTableRunner) tick(ctx context.Context) error {
	if err := r.readState(ctx); err != nil {
		return err
	}
	db := r.provider()
	state := r.engine.lookupTable.Load()
	if db == nil || state == nil {
		return nil
	}
	on, err := memorynodes.EnableLookupTableReadsWhenReady(ctx, db, r.nodeID(), state.AllReady)
	if err != nil {
		return err
	}
	if on && !state.Reads {
		return r.readState(ctx)
	}
	return nil
}

// readState copies the switch and the key states into the engine.
func (r *LookupTableRunner) readState(ctx context.Context) error {
	db := r.provider()
	if db == nil {
		return nil
	}
	state, err := memorynodes.ReadLookupTableState(ctx, db)
	if err != nil {
		return err
	}
	before := r.engine.lookupTable.Load()
	r.engine.SetLookupTableState(&state)
	if state.Reads && (before == nil || !before.Reads) {
		r.logger.Info("lookup table: this node reads lookups from memory_lookup", "nodeId", r.nodeID())
	}
	return nil
}

// jobLoop takes the job's steps back to back while there is work and this node
// holds the lease, and idles otherwise.
func (r *LookupTableRunner) jobLoop(ctx context.Context) {
	wait := r.idle
	for {
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}
		wait = r.jobStep(ctx)
	}
}

// jobStep takes one step if this node holds the lease, and says how long to
// wait before the next: none after work, the idle pause after none, the
// backoff after a failure.
func (r *LookupTableRunner) jobStep(ctx context.Context) time.Duration {
	db := r.provider()
	if db == nil {
		return r.idle
	}
	stepCtx, cancel := context.WithTimeout(ctx, lookupJobStepDeadline)
	defer cancel()
	held, err := memorynodes.ClaimLookupTableJob(stepCtx, db, r.nodeID())
	if err == nil && held {
		var step memorynodes.LookupTableStep
		step, err = r.job.Step(stepCtx, db)
		if err == nil {
			r.report(step)
			switch {
			case step.Problem != "":
				return lookupTableBackoff
			case step.Did == "":
				return r.idle
			default:
				return 0
			}
		}
	}
	if err != nil && ctx.Err() == nil {
		r.logger.Warn("lookup table: a job step failed", "error", err, "retryIn", lookupTableBackoff.String())
		return lookupTableBackoff
	}
	return r.idle
}

// report logs what a step did, and counts what a check repaired.
func (r *LookupTableRunner) report(step memorynodes.LookupTableStep) {
	switch step.Did {
	case "drop-unneeded", "drop-retired":
		r.logger.Info("lookup table: dropped an index of \"MemoryNodes\"", "index", step.Index, "why", step.Did)
	case "drop-blocked":
		r.logger.Info("lookup table: an index drop waits for the table, and every drop with it", "index", step.Index, "why", step.Detail)
	case "drop-failed":
		r.logger.Error("lookup table: dropping an index failed; the job goes on without it and tries it again later",
			"index", step.Index, "error", step.Detail)
	case "ready":
		r.logger.Info("lookup table: a concept's lookups are complete", "concept", step.Concept)
	}
	if step.Missing+step.Extra > 0 {
		// Usually a write the triggers did not see; a version deleted or
		// rewritten while the check read it can leave one too
		// (memorynodes.LookupTableStep). Either way the entries are right now.
		metrics.LookupTableRepaired(metrics.LookupTableMissing, step.Missing)
		metrics.LookupTableRepaired(metrics.LookupTableExtra, step.Extra)
		r.logger.Warn("lookup table: a check repaired entries; repairs on every daily check mean writes reach \"MemoryNodes\" "+
			"without the lookup triggers, a few at a fill mean versions changed while it read them",
			"concept", step.Concept, "check", step.Did, "missing", step.Missing, "extra", step.Extra)
	}
	if step.Problem != "" {
		r.logger.Error("lookup table: the job is paused", "problem", step.Problem)
	}
}
