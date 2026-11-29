package selfcheck

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A value warns only once it is strictly past its threshold: a reading AT the
// line is what the line was set to allow.
func TestAValueWarnsOnlyPastItsThreshold(t *testing.T) {
	values := evaluate([]measured{
		{check: CheckPlanningWarm, value: thresholdFor(t, CheckPlanningWarm)},
		{check: CheckIndexesPerChunk, value: thresholdFor(t, CheckIndexesPerChunk) + 1},
		{check: CheckUnusedIndexes, value: 0},
		{check: CheckNewConnections, value: thresholdFor(t, CheckNewConnections) + 0.5},
	})
	require.Len(t, values, 4)
	byCheck := map[string]Value{}
	for _, v := range values {
		byCheck[v.Check] = v
	}
	require.False(t, byCheck[CheckPlanningWarm].Warning, "a value at its threshold is allowed")
	require.True(t, byCheck[CheckIndexesPerChunk].Warning)
	require.False(t, byCheck[CheckUnusedIndexes].Warning, "no unused index is the healthy reading")
	require.True(t, byCheck[CheckNewConnections].Warning)
	require.Equal(t, thresholdFor(t, CheckIndexesPerChunk), byCheck[CheckIndexesPerChunk].Threshold, "a value carries the line it was judged against")
}

// The values come out in the order Checks names them, whatever order they were
// measured in, so a log line and the metrics read the same way every time.
func TestValuesComeOutInTheirDeclaredOrder(t *testing.T) {
	values := evaluate([]measured{
		{check: CheckNewConnections, value: 1},
		{check: CheckChunks, value: 3},
		{check: CheckPlanningWarm, value: 2},
	})
	var order []string
	for _, v := range values {
		order = append(order, v.Check)
	}
	require.Equal(t, []string{CheckPlanningWarm, CheckChunks, CheckNewConnections}, order)
}

// Every value an operator can be warned about says why its line is where it
// is: the WARN line carries the basis, so the reader of a warning does not have
// to find this file to judge it.
func TestEveryCheckHasAThresholdAndItsBasis(t *testing.T) {
	seen := map[string]bool{}
	for _, check := range Checks() {
		th, ok := thresholds[check]
		require.True(t, ok, "%s has no threshold", check)
		require.NotEmpty(t, strings.TrimSpace(th.basis), "%s states no basis for its threshold", check)
		require.NotEmpty(t, th.unit, "%s names no unit", check)
		if check != CheckUnusedIndexes {
			require.Positive(t, th.warnAbove, "%s: a zero line would warn on every reading", check)
		}
		seen[check] = true
	}
	require.Len(t, thresholds, len(seen), "a threshold for a check Checks does not name is never read")
}

func thresholdFor(t *testing.T, check string) float64 {
	t.Helper()
	th, ok := thresholds[check]
	require.True(t, ok, check)
	return th.warnAbove
}

// The daily reading is taken at the same minute every day, so two days compare
// like with like; a start inside that minute waits a whole day for it.
func TestTheDailyRunIsAtItsMinuteOfTheUTCDay(t *testing.T) {
	at := 5*time.Hour + 10*time.Minute
	for _, tc := range []struct{ now, want string }{
		{"2026-11-29T01:00:00Z", "2026-11-29T05:10:00Z"},
		{"2026-11-29T05:09:59Z", "2026-11-29T05:10:00Z"},
		{"2026-11-29T05:10:00Z", "2026-11-30T05:10:00Z"},
		{"2026-11-29T23:59:00Z", "2026-11-30T05:10:00Z"},
		// A zone other than UTC is read as the instant it is: 07:30 UTC.
		{"2026-11-29T00:30:00-07:00", "2026-11-30T05:10:00Z"},
	} {
		now, err := time.Parse(time.RFC3339, tc.now)
		require.NoError(t, err)
		want, err := time.Parse(time.RFC3339, tc.want)
		require.NoError(t, err)
		require.Equal(t, want, nextDaily(now, at), "from %s", tc.now)
	}
}

// Planning time only enters the statement share when PostgreSQL recorded it,
// and only over enough calls for a share to mean anything.
func TestThePlanningShareNeedsTrackedPlanningAndEnoughCalls(t *testing.T) {
	share, ok := planningShare(Statements{State: StatementsAvailable, TrackPlanning: false, Calls: 1e6, PlanMS: 10, ExecMS: 10})
	require.False(t, ok, "with track_planning off every plan time is zero, which is not a share of zero")
	require.Zero(t, share)

	_, ok = planningShare(Statements{State: StatementsAvailable, TrackPlanning: true, Calls: minStatementCalls - 1, PlanMS: 10, ExecMS: 10})
	require.False(t, ok, "a handful of calls since a reset says nothing about the workload")

	share, ok = planningShare(Statements{State: StatementsAvailable, TrackPlanning: true, Calls: minStatementCalls, PlanMS: 300, ExecMS: 100})
	require.True(t, ok)
	require.InDelta(t, 75, share, 1e-9)

	_, ok = planningShare(Statements{State: StatementsNotLoaded, TrackPlanning: true, Calls: 1e6, PlanMS: 300, ExecMS: 100})
	require.False(t, ok, "a view that could not be read has no share")
}

// WHICH INDEXES COUNT AS UNUSED. Only an index whose every copy was counted, on
// statistics and an index both old enough to have seen the workload, that
// enforces no constraint and is not rare by design. The rest of the zero-scan
// indexes are named as not judged, so the report says what it did not decide.
func TestAnIndexIsUnusedOnlyWhenEverythingAboutItCouldBeCounted(t *testing.T) {
	const chunks = 17
	rows := []indexUsage{
		{name: "used", scans: 9, copies: chunks, oldEnough: true},
		{name: "dead", scans: 0, copies: chunks, oldEnough: true},
		{name: "new", scans: 0, copies: chunks, oldEnough: false},
		{name: "half_counted", scans: 0, copies: chunks - 3, oldEnough: true},
		{name: "ambiguous", scans: 0, copies: -1, oldEnough: true},
		{name: "MemoryNodes_pkey", scans: 0, copies: chunks, oldEnough: true, enforcesConstraint: true},
		{name: rareRetiredTokenHash, scans: 0, copies: chunks, oldEnough: true},
	}
	unused, unjudged := judgeUnused(rows, chunks, true)
	require.Equal(t, []string{"dead"}, unused)
	require.Equal(t, []string{"ambiguous", "half_counted", "new"}, unjudged)

	unused, unjudged = judgeUnused(rows, chunks, false)
	require.Empty(t, unused, "statistics younger than the minimum age judge nothing")
	require.Equal(t, []string{"ambiguous", "dead", "half_counted", "new"}, unjudged)
}

// The planning a reading reports is parsed from EXPLAIN's own JSON: the
// planner's time and the shared buffers it touched, hit or read.
func TestPlanningIsReadFromExplainJSON(t *testing.T) {
	p, err := parsePlanning([]byte(`[{"Plan": {"Node Type": "Limit"}, "Planning": {"Shared Hit Blocks": 790, "Shared Read Blocks": 2, "Shared Dirtied Blocks": 0}, "Planning Time": 1.523}]`))
	require.NoError(t, err)
	require.InDelta(t, 1.523, p.MS, 1e-9)
	require.Equal(t, 792.0, p.Buffers)

	_, err = parsePlanning([]byte(`[{"Plan": {"Node Type": "Limit"}}]`))
	require.Error(t, err, "a plan with no planning time was not asked for with SUMMARY")
	_, err = parsePlanning([]byte(`[]`))
	require.Error(t, err)
}

// The median of the warm runs is the reading; the best is kept beside it.
func TestWarmPlanningIsTheMedianAndTheBest(t *testing.T) {
	median, best := medianAndBest([]float64{4.1, 11.5, 6.5, 6.2, 7.7})
	require.InDelta(t, 6.5, median, 1e-9)
	require.InDelta(t, 4.1, best, 1e-9)
	median, best = medianAndBest([]float64{2, 1})
	require.InDelta(t, 1.5, median, 1e-9)
	require.InDelta(t, 1, best, 1e-9)
}

// The log line carries every value, its line and whether it warned, the unused
// and unjudged index names, and what could not be measured.
func TestTheLogLineCarriesTheWholeReading(t *testing.T) {
	r := Reading{
		Reason:     ReasonDaily,
		Values:     evaluate([]measured{{check: CheckPlanningWarm, value: 9}, {check: CheckChunks, value: 15}}),
		Unused:     []string{"memory_nodes_metadata_gin_idx"},
		Unjudged:   []string{"new_idx"},
		Problems:   []string{"statements: boom"},
		Statements: Statements{State: StatementsNotCreated},
	}
	attrs := map[string]any{}
	args := r.LogArgs()
	require.Zero(t, len(args)%2)
	for i := 0; i < len(args); i += 2 {
		attrs[args[i].(string)] = args[i+1]
	}
	require.Equal(t, ReasonDaily, attrs["reason"])
	require.Equal(t, 9.0, attrs[CheckPlanningWarm])
	require.Equal(t, 15.0, attrs[CheckChunks])
	require.Equal(t, "memory_nodes_metadata_gin_idx", attrs["unusedIndexes"])
	require.Equal(t, "new_idx", attrs["unjudgedIndexes"])
	require.Equal(t, "statements: boom", attrs["notMeasured"])
	require.Equal(t, StatementsNotCreated, attrs["statements"])
	require.Equal(t, []string{CheckPlanningWarm}, r.Warnings())
}

// A run whose session cannot be opened is still a reading, and says why; a run
// before this node's migrations finished says that too, so a monitor never
// mistakes a reading of a half-migrated schema for the installed one.
func TestARunThatCouldNotMeasureSaysWhy(t *testing.T) {
	var got []Reading
	cfg := DefaultSchedulerConfig()
	cfg.Open = func(context.Context) (*sql.Conn, func(), error) {
		return nil, nil, errors.New("no database\non this node")
	}
	cfg.Settled = func() bool { return false }
	cfg.Report = func(r Reading) { got = append(got, r) }
	s, err := NewScheduler(cfg)
	require.NoError(t, err)
	s.RunOnce(context.Background(), ReasonStart, false)
	require.Len(t, got, 1)
	require.Equal(t, ReasonStart, got[0].Reason)
	require.Equal(t, []string{"session: no database on this node", "migrations: this node's migrations had not finished when the check ran"}, got[0].Problems)
	require.Empty(t, got[0].Values)
}

// The first reading waits for the process to have been up AfterStart and for
// its migrations to settle, and is the "start" reading.
func TestTheFirstReadingWaitsForStartAndSettledMigrations(t *testing.T) {
	saved := settlePoll
	settlePoll = 5 * time.Millisecond
	defer func() { settlePoll = saved }()

	var polls atomic.Int32
	reports := make(chan Reading, 4)
	cfg := DefaultSchedulerConfig()
	cfg.AfterStart = 20 * time.Millisecond
	cfg.Open = func(context.Context) (*sql.Conn, func(), error) { return nil, nil, errors.New("unreachable") }
	cfg.Settled = func() bool { return polls.Add(1) > 3 }
	cfg.Report = func(r Reading) { reports <- r }
	s, err := NewScheduler(cfg)
	require.NoError(t, err)
	started := time.Now()
	ctx, cancel := context.WithCancel(context.Background())
	go s.Start(ctx)
	defer func() { cancel(); s.Stop(context.Background()) }()
	select {
	case r := <-reports:
		require.Equal(t, ReasonStart, r.Reason)
		require.GreaterOrEqual(t, time.Since(started), cfg.AfterStart)
		require.GreaterOrEqual(t, polls.Load(), int32(4), "it waited for the migrations")
		require.NotContains(t, strings.Join(r.Problems, ";"), "migrations:", "they had settled by then")
	case <-time.After(5 * time.Second):
		t.Fatal("no reading after start")
	}
}

func TestTheSchedulerNeedsItsFunctions(t *testing.T) {
	_, err := NewScheduler(DefaultSchedulerConfig())
	require.Error(t, err)
}
