package memql

// account_required_runner.go -- this node's half of required accounts' day-one
// list (account_required.go): the background component that runs the pass
// until it has answered done once.
//
// # Which node does the work
//
// Every node runs one, on every node type, as the account ownership runner
// is. The pass is once per installation, and whichever node asks first once
// the migration and the role catalog are in place records the list; another
// node asking at the same moment finds the pass's try-lock held and answers
// "not done" at once, and every later ask finds the list recorded. A node
// learns that from the database at its own next tick, up to thirty seconds
// later, and stops asking; a node that restarts asks once, finds the list
// recorded, and stops. Nothing is forwarded between nodes and nothing the pass
// decides is held in memory: the list is rows.
//
// # When it asks
//
// Every thirty seconds from thirty seconds after the node starts, and it
// reports started at once, so it never holds a node back from serving. While
// the role catalog is not installed, or the primary account's row does not
// exist yet (the first moments of a fresh cluster), the pass writes nothing
// and answers "not done", and the next tick asks again. A tick that fails
// waits a minute: the usual failure is a rollout's own, a node of this release
// serving before the migration job has created the list's tables, and asking
// every thirty seconds would only say so twice a minute. Each tick is bounded
// at fifteen seconds, the bound account access gives its own transactions,
// because the pass holds the account authority lock that every identity write
// waits on.
//
// Tests: account_required_runner_test.go (the loop), account_required_db_test.go
// (the pass), app/account_required_runner_wiring_test.go (the registration).

import (
	"context"
	"log/slog"
	"time"

	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/core/common"
	"github.com/znasllc-io/memql/core/component"
)

const (
	// accountRequiredInterval is how often a node asks until the pass is done.
	accountRequiredInterval = 30 * time.Second
	// accountRequiredBackoff is how long a node waits after a tick that failed.
	accountRequiredBackoff = time.Minute
	// accountRequiredDeadline bounds one tick, and so how long the pass can
	// hold the account authority lock: the bound accountAccessOperation and
	// placeAccountCreator give their own transactions under that lock.
	accountRequiredDeadline = 15 * time.Second
)

// AccountRequiredRunner runs RunAccountRequiredPass on this node until it has
// answered done once (the file header). One per node; the app registers it
// after the engine (app/engine.go), so it starts after the engine and, at the
// same order, stops before it.
type AccountRequiredRunner struct {
	*component.Component
	provider func() *bun.DB
	logger   *slog.Logger
	// interval, backoff and pass are accountRequiredInterval,
	// accountRequiredBackoff and the engine's RunAccountRequiredPass. Seams,
	// not configuration: nothing sets them outside a test, where the loop has
	// to turn in milliseconds and the pass has to be counted.
	interval, backoff time.Duration
	pass              func(context.Context) (bool, error)
}

// NewAccountRequiredRunner builds the runner for one node. provider is
// resolved on every tick, because the database connects after the runner is
// built and may reconnect: a tick with no database asks nothing.
//
// It cannot fail, so it returns no error: component.New refuses only an empty
// name and ConfigureLifecycle only a component already running, and neither
// can happen here.
func NewAccountRequiredRunner(engine *MemQLEngine, provider func() *bun.DB, logger *slog.Logger) *AccountRequiredRunner {
	comp, _ := component.New(common.ComponentName("accountRequiredRunner"))
	if logger == nil {
		logger = slog.Default()
	}
	r := &AccountRequiredRunner{
		Component: comp,
		provider:  provider,
		logger:    logger,
		interval:  accountRequiredInterval,
		backoff:   accountRequiredBackoff,
		pass:      engine.RunAccountRequiredPass,
	}
	_ = r.ConfigureLifecycle(component.WithRunHook(r.run))
	return r
}

// run reports started at once, then asks at every tick until the pass has
// answered done, and after that waits, asking nothing, until the node stops
// it. It does not return early: a run hook that returns stops the component,
// which would read as a runner that had died.
func (r *AccountRequiredRunner) run(ctx context.Context, markStarted func()) error {
	markStarted()
	ticker := time.NewTicker(r.interval)
	defer ticker.Stop()
	var retryAfter time.Time
	for {
		select {
		case <-ctx.Done():
			return nil
		case now := <-ticker.C:
			if now.Before(retryAfter) {
				continue
			}
			done, err := r.tick(ctx)
			if err != nil {
				// A tick cut short because the node is stopping is not a failure.
				if ctx.Err() == nil {
					r.logger.Warn("required accounts: the day-one list could not be recorded; asking again after the backoff",
						"error", err, "retryIn", r.backoff.String())
					retryAfter = now.Add(r.backoff)
				}
				continue
			}
			if done {
				ticker.Stop()
				<-ctx.Done()
				return nil
			}
		}
	}
}

// tick asks the pass once, under the tick's deadline. A node with no database
// yet has nothing to ask.
func (r *AccountRequiredRunner) tick(ctx context.Context) (bool, error) {
	if r.provider == nil || r.provider() == nil {
		return false, nil
	}
	stepCtx, cancel := context.WithTimeout(ctx, accountRequiredDeadline)
	defer cancel()
	return r.pass(stepCtx)
}
