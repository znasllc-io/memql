package memql

// client_boundary_runner.go -- the background component that runs the client
// boundary's one-time pass (client_boundary_pass.go) and retries the account
// owner hand-ons (account_row_pass.go), on every node for the life of the
// node.
//
// # Why every node, and why for the life of the node
//
// The pass runs once per installation, but no node knows in advance which one
// will be up when the migration lands, so every node asks; its own try-lock
// makes one node do the work and the completion record makes the rest answer
// done. The hand-ons have no end: a removal on any replica can leave an open
// intent (a crash or a timeout after its commit), and only a later run works
// it. Nothing is kept in memory but "this node has seen the pass done", which
// only saves a read: the record itself is the row.
//
// # The pace
//
// One tick every 30 seconds. Each tick works the open hand-ons (bounded at 30
// seconds), then asks the pass (bounded at 2 minutes) until it has answered
// done once on this node. The two keep separate schedules, because they wait
// for different things:
//
//   - a step that failed waits a minute. The usual failure is a rollout's
//     own: only the identity node or the migrate job runs migrations, so a node
//     of this release can serve before the tables exist, and asking every 30
//     seconds would only repeat the warning;
//   - a pass that answers "not done" without an error waits five minutes. That
//     is a cluster with no owner yet, or another node holding the pass's lock;
//     neither changes in seconds, and the other node's work shows as done at
//     the next ask. The first is logged at each ask, so an operator can tell
//     why the pass has not run. The hand-ons go on every tick meanwhile: an open intent
//     does not wait for the cluster's owner.
//
// No environment variable and no switch: the pass is a precondition of the
// boundary, not an option of it.
//
// Tests: client_boundary_runner_test.go (the schedule, by calling tickAt with
// a chosen clock), client_boundary_pass_db_test.go (the pass itself), and
// app/client_boundary_runner_wiring_test.go (that the app starts it).

import (
	"context"
	"log/slog"
	"time"

	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/core/common"
	"github.com/znasllc-io/memql/core/component"
)

const (
	clientBoundaryInterval      = 30 * time.Second
	clientBoundaryHandOnTimeout = 30 * time.Second
	clientBoundaryPassTimeout   = 2 * time.Minute
	clientBoundaryBackoff       = time.Minute
	clientBoundaryOwnerWait     = 5 * time.Minute
)

// ClientBoundaryRunner runs the one-time pass and the hand-on retries. One per
// node; see the file header.
//
// The app registers it after the engine (app/engine.go), so at the engine's
// component order it is started after the engine and stopped before it, while
// the database it works on is still up.
type ClientBoundaryRunner struct {
	*component.Component
	provider func() *bun.DB
	logger   *slog.Logger
	// handOns and pass are the engine's RunPendingAccountHandOns and
	// RunClientBoundaryPass. Seams, not configuration: nothing sets them
	// outside a test, which counts calls without a database.
	handOns func(context.Context) (int, error)
	pass    func(context.Context) (clientBoundaryOutcome, error)

	// The schedule. Only the run goroutine touches these after Start.
	passDone     bool
	handOnsAfter time.Time
	passAfter    time.Time
}

// NewClientBoundaryRunner builds the runner for one node. provider is resolved
// on every tick, because the database connects and reconnects after the runner
// is built; a tick with no database does nothing.
func NewClientBoundaryRunner(engine *MemQLEngine, provider func() *bun.DB, logger *slog.Logger) *ClientBoundaryRunner {
	comp, err := component.New(common.ComponentName("clientBoundaryRunner"))
	if err != nil {
		// Unreachable: the name is a non-empty constant.
		panic("client boundary runner: " + err.Error())
	}
	if logger == nil {
		logger = slog.Default()
	}
	r := &ClientBoundaryRunner{
		Component: comp,
		provider:  provider,
		logger:    logger,
		handOns:   engine.RunPendingAccountHandOns,
		pass:      engine.runClientBoundaryPass,
	}
	if err := r.ConfigureLifecycle(component.WithRunHook(r.run)); err != nil {
		// Unreachable: a component that was never started is not running.
		panic("client boundary runner: " + err.Error())
	}
	return r
}

// run reports started at once (nothing waits on this runner before serving)
// and ticks until the node stops. The first tick is one interval after start,
// so a booting node's first half minute goes to its requests.
func (r *ClientBoundaryRunner) run(ctx context.Context, markStarted func()) error {
	markStarted()
	ticker := time.NewTicker(clientBoundaryInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case now := <-ticker.C:
			r.tickAt(ctx, now)
		}
	}
}

// tickAt is one tick at the given time: the hand-ons, then the pass, each when
// its schedule allows. A step cut short because the node is stopping is not a
// failure and sets no backoff.
func (r *ClientBoundaryRunner) tickAt(ctx context.Context, now time.Time) {
	if r.provider == nil || r.provider() == nil {
		return
	}
	if !now.Before(r.handOnsAfter) {
		stepCtx, cancel := context.WithTimeout(ctx, clientBoundaryHandOnTimeout)
		_, err := r.handOns(stepCtx)
		cancel()
		r.handOnsAfter = time.Time{}
		if err != nil && ctx.Err() == nil {
			r.logger.Warn("account owner hand-ons did not all finish; open intents stay open", "error", err, "retryIn", clientBoundaryBackoff.String())
			r.handOnsAfter = now.Add(clientBoundaryBackoff)
		}
	}
	if r.passDone || now.Before(r.passAfter) || ctx.Err() != nil {
		return
	}
	stepCtx, cancel := context.WithTimeout(ctx, clientBoundaryPassTimeout)
	outcome, err := r.pass(stepCtx)
	cancel()
	switch {
	case err != nil && ctx.Err() == nil:
		r.logger.Warn("client boundary pass failed; nothing it would write was written", "error", err, "retryIn", clientBoundaryBackoff.String())
		r.passAfter = now.Add(clientBoundaryBackoff)
	case err != nil:
		// Stopping: no schedule to keep.
	case outcome == clientBoundaryDone:
		r.passDone = true
		r.logger.Info("client boundary pass is done on this installation")
	case outcome == clientBoundaryNoOwner:
		// Logged at each ask, so at most once every five minutes: an operator
		// reading the logs learns why the pass has not run, and how to end it.
		r.logger.Info("client boundary pass is waiting: the cluster has no owner yet (the primary account names nobody and there is no single active owner); asking again", "retryIn", clientBoundaryOwnerWait.String())
		r.passAfter = now.Add(clientBoundaryOwnerWait)
	default:
		// Another node holds the pass's lock; its result shows at the next ask.
		r.passAfter = now.Add(clientBoundaryOwnerWait)
	}
}
