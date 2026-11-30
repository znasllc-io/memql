package memql

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"
)

// The required accounts runner's loop (account_required_runner.go), with its
// pass replaced and its intervals shortened: what it asks, and when. The pass
// itself is tested against a database in account_required_db_test.go.

// unusedDatabase is a handle the runner is given and never uses: the pass is
// replaced, and the runner only asks whether a database is there. Opening it
// connects to nothing.
func unusedDatabase(t *testing.T) *bun.DB {
	t.Helper()
	db := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN("postgres://nobody@127.0.0.1:1/none?sslmode=disable"))), pgdialect.New())
	t.Cleanup(func() { _ = db.Close() })
	return db
}

func newTestAccountRequiredRunner(t *testing.T, provider func() *bun.DB, pass func(context.Context) (bool, error)) *AccountRequiredRunner {
	t.Helper()
	r := NewAccountRequiredRunner(&MemQLEngine{}, provider, slog.New(slog.NewTextHandler(io.Discard, nil)))
	r.interval = time.Millisecond
	r.backoff = time.Hour
	r.pass = pass
	return r
}

// startAccountRequiredRunner starts the component as the app starts it and
// waits for it as the app waits for every dependency before the node serves.
func startAccountRequiredRunner(t *testing.T, r *AccountRequiredRunner) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	r.Start(ctx)
	t.Cleanup(func() {
		cancel()
		r.Stop(context.Background())
	})
	select {
	case <-r.Ready():
	case <-time.After(10 * time.Second):
		t.Fatal("the runner never reported ready: the app waits on every dependency before the node serves")
	}
}

// The pass runs once per installation, so a node stops asking once it has
// been answered done, and keeps running (doing nothing) until it is stopped.
// Each ask is bounded, so the authority lock the pass takes is never held
// past its deadline.
func TestTheAccountRequiredRunnerAsksUntilThePassIsDoneOnceThenStops(t *testing.T) {
	db := unusedDatabase(t)
	var calls atomic.Int32
	var unbounded atomic.Bool
	r := newTestAccountRequiredRunner(t, func() *bun.DB { return db }, func(ctx context.Context) (bool, error) {
		if _, bounded := ctx.Deadline(); !bounded {
			unbounded.Store(true)
		}
		return calls.Add(1) >= 3, nil
	})
	startAccountRequiredRunner(t, r)

	require.Eventually(t, func() bool { return calls.Load() >= 3 }, 10*time.Second, time.Millisecond)
	time.Sleep(100 * time.Millisecond) // a hundred more intervals
	require.EqualValues(t, 3, calls.Load(), "the runner asked again after the pass answered done")
	require.False(t, unbounded.Load(), "a pass ran with no deadline")
	require.True(t, r.IsRunning(), "a runner whose work is done stopped before the node did")
}

// A tick that fails (a node serving before the migration that creates the
// list's tables has run, or the database blinking) waits the backoff before
// the next, so a failure is said once a minute rather than at every interval.
func TestAFailedAccountRequiredTickWaitsTheBackoff(t *testing.T) {
	db := unusedDatabase(t)
	var mu sync.Mutex
	var asked []time.Time
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return len(asked)
	}
	r := newTestAccountRequiredRunner(t, func() *bun.DB { return db }, func(context.Context) (bool, error) {
		mu.Lock()
		defer mu.Unlock()
		asked = append(asked, time.Now())
		if len(asked) == 1 {
			return false, errors.New("relation \"account_required_state\" does not exist")
		}
		return true, nil
	})
	// Two seconds against an interval of a millisecond: a runner that did not
	// wait would ask again hundreds of times before the first check below, and
	// the margins are wider than any scheduling delay of a loaded machine.
	r.backoff = 2 * time.Second
	startAccountRequiredRunner(t, r)

	require.Eventually(t, func() bool { return count() >= 1 }, 10*time.Second, time.Millisecond)
	time.Sleep(200 * time.Millisecond)
	require.Equal(t, 1, count(), "the runner asked again during the backoff")
	require.Eventually(t, func() bool { return count() >= 2 }, 10*time.Second, 10*time.Millisecond, "the runner never asked again after the backoff")
	mu.Lock()
	gap := asked[1].Sub(asked[0])
	mu.Unlock()
	require.GreaterOrEqual(t, gap, time.Second, "the ask after a failure came before the backoff was over")
}

// A node whose database is not connected yet, or is reconnecting, has nothing
// to ask: the tick is skipped, and nothing is said about it.
func TestTheAccountRequiredRunnerWithoutADatabaseAsksNothing(t *testing.T) {
	for name, provider := range map[string]func() *bun.DB{
		"no database yet": func() *bun.DB { return nil },
		"no provider":     nil,
	} {
		t.Run(name, func(t *testing.T) {
			var calls atomic.Int32
			r := newTestAccountRequiredRunner(t, provider, func(context.Context) (bool, error) {
				calls.Add(1)
				return true, nil
			})
			startAccountRequiredRunner(t, r)
			time.Sleep(50 * time.Millisecond)
			require.Zero(t, calls.Load())
		})
	}
}

// The runner a node builds asks every thirty seconds and waits a minute after
// a failure, and asks the engine's own pass.
func TestTheAccountRequiredRunnerAsksEveryThirtySecondsAndWaitsAMinuteAfterAFailure(t *testing.T) {
	r := NewAccountRequiredRunner(&MemQLEngine{}, func() *bun.DB { return nil }, nil)
	require.Equal(t, 30*time.Second, r.interval)
	require.Equal(t, time.Minute, r.backoff)
	require.NotNil(t, r.pass)
	done, err := r.pass(context.Background())
	require.False(t, done)
	require.Error(t, err, "an engine with no database has no pass to run")
}
