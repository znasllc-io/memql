package node

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/metrics"
)

// What the statements delete is stopped_node_purge_db_test.go's job, against a
// real database. These pin the SWEEP around them: when a round starts, how many
// batches a tick may carry and which tick, what a failure or a busy batch does,
// the window the cutoff comes from, and the bounds that keep a batch safe on
// the leader's tick.

// stoppedNodeCall is one purgeStopped request, as the fake saw it.
type stoppedNodeCall struct {
	olderThan time.Time
	limit     int
	// timeLeft is how long the call's context had left when it was made, and
	// bounded says whether it had a deadline at all.
	timeLeft time.Duration
	bounded  bool
}

// fakeStoppedNodePurger answers each call from a function of its position
// (counted from 1) and records it.
type fakeStoppedNodePurger struct {
	answer func(nth int) (stoppedNodePurgeResult, error)
	calls  []stoppedNodeCall
}

func (f *fakeStoppedNodePurger) purgeStopped(ctx context.Context, olderThan time.Time, limit int) (stoppedNodePurgeResult, error) {
	call := stoppedNodeCall{olderThan: olderThan, limit: limit}
	if deadline, ok := ctx.Deadline(); ok {
		call.bounded, call.timeLeft = true, time.Until(deadline)
	}
	f.calls = append(f.calls, call)
	// A sweep that loops without end must fail the test with a message rather
	// than hang it until the package timeout.
	if len(f.calls) > 100 {
		panic("stopped node sweep made more than 100 calls: it is not stopping")
	}
	if f.answer == nil {
		return stoppedNodePurgeResult{}, nil
	}
	return f.answer(len(f.calls))
}

// full is a batch that found and deleted the whole limit; short one that found
// n < limit and deleted them.
func fullStoppedBatch() stoppedNodePurgeResult {
	return stoppedNodePurgeResult{found: stoppedNodePurgeBatch, nodes: stoppedNodePurgeBatch,
		versions: stoppedNodePurgeBatch, observations: stoppedNodePurgeBatch}
}

func shortStoppedBatch(n int) stoppedNodePurgeResult {
	return stoppedNodePurgeResult{found: n, nodes: int64(n), versions: int64(n), observations: int64(n)}
}

// The sweep is only a feature if the leader's tick calls it, and the tick
// shares ONE purge statement between it and the status-history sweep. This
// holds the lease the way the loop does and lets real ticks run: the history
// sweep takes the ticks it has work for, and the retention takes the first
// tick it leaves free -- never the same tick.
func TestTheLeaderTickGivesTheRetentionTheTicksTheHistorySweepLeavesFree(t *testing.T) {
	clock := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	r := newTestReconciler(&fakeReconcileEngine{}, fakeMesh{}, &clock)
	r.readinessPurger = &fakePurger{}
	// The history sweep has a backlog in its first concept for two batches,
	// then nothing: a round of five statements.
	history := &fakeStatusHistoryPurger{answer: func(concept string, nth int) (int64, error) {
		if concept == statusHistoryConcepts[0] && nth <= 2 {
			return statusHistoryBatch, nil
		}
		return 0, nil
	}}
	stopped := &fakeStoppedNodePurger{}
	r.statusPurger = history
	r.stoppedPurger = stopped

	ctx := context.Background()
	sqlDB := sql.OpenDB(leaderLeaseConnector{})
	conn, err := sqlDB.Conn(ctx)
	if err != nil {
		t.Fatalf("hold a lease connection: %v", err)
	}
	t.Cleanup(func() { _ = conn.Close(); _ = sqlDB.Close() })
	r.conn, r.leader = conn, true

	for tick := 1; tick <= 7; tick++ {
		beforeHistory, beforeStopped := len(history.calls), len(stopped.calls)
		r.tick(ctx)
		h, s := len(history.calls)-beforeHistory, len(stopped.calls)-beforeStopped
		if h+s > 1 {
			t.Fatalf("tick %d carried %d history and %d retention statements: a tick carries one purge statement at the most", tick, h, s)
		}
		switch {
		case tick <= 5 && (h != 1 || s != 0):
			t.Fatalf("tick %d: while the history sweep has work it takes the tick (history %d, retention %d)", tick, h, s)
		case tick == 6 && (h != 0 || s != 1):
			t.Fatalf("tick 6 is the first the history sweep leaves free, and the retention's (history %d, retention %d)", h, s)
		case tick == 7 && h+s != 0:
			t.Fatalf("tick 7: both rounds are over and both sweeps rest (history %d, retention %d)", h, s)
		}
		clock = clock.Add(defaultReconcileInterval)
	}
}

func TestStoppedNodeSweepRunsAtMostOncePerInterval(t *testing.T) {
	clock := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	started := clock
	r := newTestReconciler(&fakeReconcileEngine{}, fakeMesh{}, &clock)
	purger := &fakeStoppedNodePurger{}
	r.stoppedPurger = purger

	// The fake answers an empty batch, so a round is one statement.
	if !r.sweepStoppedNodes(context.Background()) || len(purger.calls) != 1 {
		t.Fatalf("the first sweep must begin a round with one statement, got %d calls", len(purger.calls))
	}
	// The reconciler ticks every 3 s: a read of the registry on each of those
	// ticks would be twelve hundred reads an hour for a window measured in days.
	for clock = clock.Add(defaultReconcileInterval); clock.Sub(started) < stoppedNodePurgeInterval; clock = clock.Add(time.Minute) {
		if r.sweepStoppedNodes(context.Background()) {
			t.Fatalf("%v into the interval the sweep must rest, got %d calls", clock.Sub(started), len(purger.calls))
		}
	}
	// The interval is counted from when the round BEGAN.
	clock = started.Add(stoppedNodePurgeInterval)
	if !r.sweepStoppedNodes(context.Background()) || len(purger.calls) != 2 {
		t.Fatalf("an interval after the first round began a second must begin, got %d calls", len(purger.calls))
	}
}

func TestStoppedNodeSweepTakesABatchPerTickWhileBatchesComeBackFull(t *testing.T) {
	clock := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	started := clock
	r := newTestReconciler(&fakeReconcileEngine{}, fakeMesh{}, &clock)
	logs := &statusHistoryLog{}
	r.logger = slog.New(logs)
	purger := &fakeStoppedNodePurger{answer: func(nth int) (stoppedNodePurgeResult, error) {
		if nth <= 2 {
			return fullStoppedBatch(), nil
		}
		return shortStoppedBatch(12), nil
	}}
	r.stoppedPurger = purger
	before := metrics.ClusterNodesPurgedValue()

	for i := 1; i <= 3; i++ {
		if !r.sweepStoppedNodes(context.Background()) || len(purger.calls) != i {
			t.Fatalf("call %d of the round must carry exactly one batch, got %d calls", i, len(purger.calls))
		}
		clock = clock.Add(defaultReconcileInterval)
	}
	if r.sweepStoppedNodes(context.Background()) {
		t.Fatalf("a short batch ends the round and the sweep rests, got %d calls", len(purger.calls))
	}

	// Every batch is bounded by the batch size, by one cutoff for the whole round
	// (the window before the round began), and by its own deadline.
	for i, c := range purger.calls {
		if c.limit != stoppedNodePurgeBatch {
			t.Errorf("call %d limit = %d, want %d", i, c.limit, stoppedNodePurgeBatch)
		}
		if want := started.Add(-defaultStoppedNodeRetention); !c.olderThan.Equal(want) {
			t.Errorf("call %d olderThan = %v, want the round's cutoff %v", i, c.olderThan, want)
		}
		if !c.bounded || c.timeLeft <= 0 || c.timeLeft > stoppedNodeStatementTimeout {
			t.Errorf("call %d must carry a deadline of at most %v, got bounded=%v with %v left",
				i, stoppedNodeStatementTimeout, c.bounded, c.timeLeft)
		}
	}
	if got := metrics.ClusterNodesPurgedValue() - before; got != 212 {
		t.Errorf("metric: want 212 nodes counted, got %v", got)
	}

	// One Info line for the whole round, when it ends, with what it took.
	infos := logs.atLevel(slog.LevelInfo)
	if len(infos) != 1 {
		t.Fatalf("want one Info line for the round, got %d: %+v", len(infos), infos)
	}
	for key, want := range map[string]any{"nodes": int64(212), "versions": int64(212), "observations": int64(212), "statements": int64(3)} {
		if got := infos[0].attrs[key]; got != want {
			t.Errorf("Info %s = %v, want %v", key, got, want)
		}
	}
}

// A full batch that deleted nothing chose only nodes a writer held or that
// changed under it. Asking again on the next tick would choose the same ones,
// so the round ends rather than spinning.
func TestStoppedNodeSweepEndsTheRoundWhenAFullBatchDeletesNothing(t *testing.T) {
	clock := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	r := newTestReconciler(&fakeReconcileEngine{}, fakeMesh{}, &clock)
	purger := &fakeStoppedNodePurger{answer: func(int) (stoppedNodePurgeResult, error) {
		return stoppedNodePurgeResult{found: stoppedNodePurgeBatch}, nil
	}}
	r.stoppedPurger = purger

	r.sweepStoppedNodes(context.Background())
	clock = clock.Add(defaultReconcileInterval)
	if r.sweepStoppedNodes(context.Background()) || len(purger.calls) != 1 {
		t.Fatalf("a full batch that deleted nothing ends the round: want 1 call, got %d", len(purger.calls))
	}
}

func TestStoppedNodeSweepLogsAndWaitsForTheNextIntervalOnError(t *testing.T) {
	clock := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	started := clock
	r := newTestReconciler(&fakeReconcileEngine{}, fakeMesh{}, &clock)
	logs := &statusHistoryLog{}
	r.logger = slog.New(logs)
	boom := errors.New("statement timeout")
	purger := &fakeStoppedNodePurger{answer: func(nth int) (stoppedNodePurgeResult, error) {
		if nth == 2 {
			return stoppedNodePurgeResult{}, boom
		}
		return fullStoppedBatch(), nil
	}}
	r.stoppedPurger = purger
	before := metrics.ClusterNodesPurgedValue()

	r.sweepStoppedNodes(context.Background()) // full: the round goes on
	clock = clock.Add(defaultReconcileInterval)
	r.sweepStoppedNodes(context.Background()) // fails: the round ends
	clock = clock.Add(defaultReconcileInterval)
	if r.sweepStoppedNodes(context.Background()) {
		t.Fatal("a failed batch ends the round; the next tick must not retry it")
	}

	warns := logs.atLevel(slog.LevelWarn)
	if len(warns) != 1 {
		t.Fatalf("want exactly one Warn, got %d: %+v", len(warns), warns)
	}
	if got, ok := warns[0].attrs["error"].(error); !ok || !errors.Is(got, boom) {
		t.Errorf("the Warn must carry the error, got %v", warns[0].attrs["error"])
	}
	// The batch that landed before the failure is gone from the table whatever
	// happens next, so it is counted, and the round still reports it.
	if got := metrics.ClusterNodesPurgedValue() - before; got != stoppedNodePurgeBatch {
		t.Errorf("the batch before the failure must be counted: want %d, got %v", stoppedNodePurgeBatch, got)
	}
	if infos := logs.atLevel(slog.LevelInfo); len(infos) != 1 || infos[0].attrs["nodes"] != int64(stoppedNodePurgeBatch) {
		t.Errorf("the round that failed partway still reports what it removed, got %+v", infos)
	}

	clock = started.Add(stoppedNodePurgeInterval)
	if !r.sweepStoppedNodes(context.Background()) || len(purger.calls) != 3 {
		t.Fatalf("the next interval begins a new round, got %d calls", len(purger.calls))
	}
}

// The cutoff is the configured window before the round began, and it belongs
// to the round: a round that spans minutes of backlog does not chase the clock.
func TestStoppedNodeSweepCutsOffAtTheConfiguredWindow(t *testing.T) {
	clock := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	started := clock
	r := newTestReconciler(&fakeReconcileEngine{}, fakeMesh{}, &clock)
	r.stoppedRetention = 48 * time.Hour
	purger := &fakeStoppedNodePurger{answer: func(nth int) (stoppedNodePurgeResult, error) {
		if nth == 1 {
			return fullStoppedBatch(), nil
		}
		return shortStoppedBatch(0), nil
	}}
	r.stoppedPurger = purger

	r.sweepStoppedNodes(context.Background())
	clock = clock.Add(10 * time.Minute)
	r.sweepStoppedNodes(context.Background())

	if len(purger.calls) != 2 {
		t.Fatalf("want two batches, got %d", len(purger.calls))
	}
	want := started.Add(-48 * time.Hour)
	for i, c := range purger.calls {
		if !c.olderThan.Equal(want) {
			t.Errorf("call %d olderThan = %v, want %v", i, c.olderThan, want)
		}
	}
}

func TestTheStoppedNodeWindowComesFromTheKnob(t *testing.T) {
	cases := []struct {
		value string
		want  time.Duration
		warns int
	}{
		{"", defaultStoppedNodeRetention, 0},
		{"48", 48 * time.Hour, 0},
		{" 24 ", 24 * time.Hour, 0},
		// Not a positive whole number of hours: the default, said out loud, as
		// the reconciler's other knobs do. A typo must not become a window of
		// zero, which is a cutoff of now.
		{"0", defaultStoppedNodeRetention, 1},
		{"-6", defaultStoppedNodeRetention, 1},
		{"1.5", defaultStoppedNodeRetention, 1},
		{"a week", defaultStoppedNodeRetention, 1},
		// Past the maximum: clamped, not wrapped into a negative window.
		{"99999999999", maxStoppedNodeRetention, 1},
	}
	for _, tc := range cases {
		t.Run(tc.value, func(t *testing.T) {
			if tc.value == "" {
				t.Setenv(stoppedNodeRetentionEnv, "")
				_ = os.Unsetenv(stoppedNodeRetentionEnv)
			} else {
				t.Setenv(stoppedNodeRetentionEnv, tc.value)
			}
			logs := &statusHistoryLog{}
			r := NewTopologyReconciler(&Identity{ID: "bff-0", Type: NodeTypeBFF}, nil, nil, nil, slog.New(logs))
			if r == nil {
				t.Fatal("a bff builds a reconciler")
			}
			if r.stoppedRetention != tc.want || r.stoppedNodeWindow() != tc.want {
				t.Fatalf("%s=%q: window %v, want %v", stoppedNodeRetentionEnv, tc.value, r.stoppedRetention, tc.want)
			}
			if got := len(logs.atLevel(slog.LevelWarn)); got != tc.warns {
				t.Fatalf("%s=%q: %d warnings, want %d", stoppedNodeRetentionEnv, tc.value, got, tc.warns)
			}
		})
	}
}

func TestStoppedNodeSweepStopsWhenTheContextIsCancelled(t *testing.T) {
	clock := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	r := newTestReconciler(&fakeReconcileEngine{}, fakeMesh{}, &clock)
	logs := &statusHistoryLog{}
	r.logger = slog.New(logs)
	purger := &fakeStoppedNodePurger{}
	r.stoppedPurger = purger
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	// A shutdown must not turn into a "context canceled" Warn, nor start a round.
	if r.sweepStoppedNodes(ctx) || len(purger.calls) != 0 || len(logs.atLevel(slog.LevelWarn)) != 0 || r.stoppedRound.active {
		t.Fatalf("a cancelled context must end the sweep quietly, got %d calls and %d warnings",
			len(purger.calls), len(logs.atLevel(slog.LevelWarn)))
	}
}

func TestStoppedNodeSweepWithNoDatabaseDoesNothing(t *testing.T) {
	clock := time.Date(2026, 11, 29, 12, 0, 0, 0, time.UTC)
	// newTestReconciler leaves dbGetter nil, which is what a DB-less binary and
	// every pre-existing reconciler test look like.
	r := newTestReconciler(&fakeReconcileEngine{}, fakeMesh{}, &clock)
	if p := r.nodePurger(); p != nil {
		t.Fatalf("a reconciler with no db must have no stopped-node purger, got %#v", p)
	}
	if r.sweepStoppedNodes(context.Background()) || !r.lastStoppedNodePurge.IsZero() || r.stoppedRound.active {
		t.Fatal("a sweep that had nothing to run must not start a round or the interval clock")
	}

	r.dbGetter = func() *bun.DB { return nil }
	if p := r.nodePurger(); p != nil {
		t.Fatalf("a dbGetter that has no handle yet means no purger, got %#v", p)
	}
	// The same handle its siblings are built from: the direct, non-pooled one
	// the reconciler holds its lease on.
	db := &bun.DB{}
	r.dbGetter = func() *bun.DB { return db }
	if p, ok := r.nodePurger().(sqlStoppedNodePurger); !ok || p.db != db {
		t.Fatalf("want a sqlStoppedNodePurger over the reconciler's handle, got %#v", r.nodePurger())
	}
}

func TestStoppedNodePurgerRefusesWhatItMustNotRun(t *testing.T) {
	ctx := context.Background()
	cutoff := time.Date(2026, 11, 22, 12, 0, 0, 0, time.UTC)
	// No database: the refusals come BEFORE the nil-db shortcut, so they are
	// refusals on every build rather than only on one with a database.
	p := sqlStoppedNodePurger{}
	for _, limit := range []int{0, -1} {
		if _, err := p.purgeStopped(ctx, cutoff, limit); err == nil {
			t.Errorf("limit %d must be refused, not run", limit)
		}
	}
	// A cutoff nobody computed would read as "stopped before year one" today,
	// and as whatever a later change makes of a zero time tomorrow.
	if _, err := p.purgeStopped(ctx, time.Time{}, stoppedNodePurgeBatch); err == nil {
		t.Error("a zero cutoff must be refused, not run")
	}
	res, err := p.purgeStopped(ctx, cutoff, stoppedNodePurgeBatch)
	if err != nil || res != (stoppedNodePurgeResult{}) {
		t.Fatalf("no database means no work and no error, got %+v %v", res, err)
	}
}

// The numbers are decisions, and the relations between them are what keep a
// batch safe: inside the serving timeouts, inside the liveness grace, and the
// window far outside every interval the other paths need.
func TestStoppedNodeBoundsAreInsideTheServingTimeouts(t *testing.T) {
	if defaultStoppedNodeRetention != 7*24*time.Hour || stoppedNodePurgeInterval != time.Hour ||
		stoppedNodePurgeBatch != 100 || stoppedNodeStatementTimeout != 7*time.Second {
		t.Fatalf("the decided values changed: window %v, interval %v, batch %d, statement %v",
			defaultStoppedNodeRetention, stoppedNodePurgeInterval, stoppedNodePurgeBatch, stoppedNodeStatementTimeout)
	}
	// 8 s is the request pool's statement_timeout (defaultStatementTimeoutMs in
	// component/database), which the reconciler's direct handle shares.
	if stoppedNodeStatementTimeout >= 8*time.Second {
		t.Errorf("a batch's deadline %v must end before the server's 8 s statement_timeout", stoppedNodeStatementTimeout)
	}
	// A batch holds the leader's tick (see "One statement per tick" in
	// status_history_purge.go).
	if stoppedNodeStatementTimeout >= defaultReconcileGrace {
		t.Errorf("a batch (%v) holds the leader's tick, so it must be shorter than the %v liveness grace",
			stoppedNodeStatementTimeout, defaultReconcileGrace)
	}
	// The guards keep the order right at any window; the default still sits far
	// outside what the automated paths take, so a person sees a stopped node.
	for name, interval := range map[string]time.Duration{
		"the status-history grace": statusHistoryGrace,
		"the readiness sweep":      readinessPurgeInterval,
		"the stale-node prune":     30 * time.Minute,
		"a round of this sweep":    stoppedNodePurgeInterval,
	} {
		if defaultStoppedNodeRetention <= 24*interval {
			t.Errorf("the default window %v must be far longer than %s (%v)", defaultStoppedNodeRetention, name, interval)
		}
	}
	if maxStoppedNodeRetention <= 0 || maxStoppedNodeRetention/time.Hour <= 0 {
		t.Errorf("the maximum window %v must be a positive duration that has not overflowed", maxStoppedNodeRetention)
	}
}

// The lock is only a lock if it is the one the writers take. Two places define
// it, the liveness trigger (in every migration that writes the function) and
// the engine's row-version fence, and both are read here rather than trusted.
func TestTheStoppedNodeLockIsTheOneEveryWriterTakes(t *testing.T) {
	lock := regexp.MustCompile(`pg_advisory_xact_lock\(\s*(\d+)`)
	want := strconv.Itoa(observedVersionLockClass)

	root := repoRootForRoles(t)
	migrations, err := filepath.Glob(filepath.Join(root, "component", "database", "memory-nodes", "migrations", "*.up.sql"))
	if err != nil || len(migrations) == 0 {
		t.Fatalf("read the memory-node migrations: %v (%d files)", err, len(migrations))
	}
	triggers := 0
	for _, path := range migrations {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatalf("read %s: %v", path, err)
		}
		text := string(raw)
		if !strings.Contains(text, "FUNCTION memory_node_store_liveness()") {
			continue
		}
		triggers++
		found := lock.FindAllStringSubmatch(text, -1)
		if len(found) == 0 {
			t.Errorf("%s defines the liveness trigger and takes no observed-version lock", filepath.Base(path))
		}
		for _, m := range found {
			if m[1] != want {
				t.Errorf("%s takes lock class %s, want %s", filepath.Base(path), m[1], want)
			}
		}
	}
	if triggers == 0 {
		t.Fatal("no migration defines memory_node_store_liveness: the scan is reading the wrong place")
	}

	fence, err := os.ReadFile(filepath.Join(root, "component", "memql", "row_version_fence.go"))
	if err != nil {
		t.Fatalf("read the row-version fence: %v", err)
	}
	if found := lock.FindStringSubmatch(string(fence)); found == nil || found[1] != want {
		t.Fatalf("the row-version fence takes %v, want lock class %s", found, want)
	}
}
