package selfcheck

import "sort"

// thresholds.go -- every value the check reports and the line past which it
// warns, with the measurement each line was set from.
//
// A line marks where a value has reached what the 2026-11-29 saturation
// looked like, or the shape that caused it; it is not a target. The values were
// measured read-only on production that day (archived with the investigation's
// notes) and locally, on a copy of the migrated "MemoryNodes" of seventeen
// one-day chunks, at production's planner settings, on TimescaleDB 2.27.1 (the
// development test database) and 2.29.0 (CI's database image). Where a line is
// derived rather than read off a production measurement, its basis says so.
//
// Planning time is wall clock, so on a saturated database it rises with the
// CPU contention it is part of; planning buffers are a count and do not, which
// is why both are kept. The installation's monitor compares readings across an
// install (memql-znas database-health); the lines here are what a single
// reading is judged against.

// The checks, in the order a reading lists them. The names are the metric
// label (memql_database_selfcheck_value{check=...}) and the monitor's keys, so
// a rename is a change to both.
const (
	CheckPlanningWarm    = "planning_warm_ms"
	CheckPlanningFirst   = "planning_first_ms"
	CheckPlanningBuffers = "planning_buffers"
	CheckChunks          = "chunks"
	CheckIndexesPerChunk = "indexes_per_chunk"
	CheckUnusedIndexes   = "unused_indexes"
	CheckNewConnections  = "new_connections_per_minute"
	CheckPlanningShare   = "planning_share_percent"
)

// Checks returns every check name, in reading order.
func Checks() []string {
	return []string{
		CheckPlanningWarm, CheckPlanningFirst, CheckPlanningBuffers,
		CheckChunks, CheckIndexesPerChunk, CheckUnusedIndexes,
		CheckNewConnections, CheckPlanningShare,
	}
}

type threshold struct {
	// warnAbove is the line: a value strictly above it warns.
	warnAbove float64
	unit      string
	// basis is the measurement the line was set from, carried on the WARN
	// line so its reader can judge the warning without this file.
	basis string
}

var thresholds = map[string]threshold{
	CheckPlanningWarm: {4, "ms",
		"production planned this read in 4-8 ms on a warm connection during the 2026-11-29 saturation " +
			"(4.1, 6.2, 6.5, 7.7 and 11.5 ms after a first plan of 56.6 ms); a local copy of 17 chunks x 44 indexes " +
			"plans it in 3.2-4.9 ms, and in 1.1-1.5 ms with the 13 indexes the lookup-table work leaves"},
	CheckPlanningFirst: {40, "ms",
		"production's first plan of this read on a new connection took 25-57 ms on 2026-11-29; the local copy of " +
			"17 chunks x 44 indexes 22-26 ms (59-61 ms on CI's Alpine image), and 6.5-19 ms with 13 indexes"},
	CheckPlanningBuffers: {1000, "buffers",
		"a warm plan of this read touches a fixed number of shared buffers for a given schema, about one per index " +
			"per chunk per mention of the table: 1,470-1,658 on a local copy of 17 chunks x 44 indexes, 484-614 with " +
			"the 13 indexes the lookup-table work leaves (TimescaleDB 2.29.0 and 2.27.1). The copy's indexes are mostly " +
			"empty and an empty index is read on every plan, so production's own count may be lower; its first reading is the baseline"},
	CheckChunks: {30, "chunks",
		"planning a read by id over 44 indexes took 1.4 ms at 5 chunks, 3.9 ms at 16 and 49 ms at 54 " +
			"(locally, 2026-11-29): growth past about 20 is steep. Production had 15; chunks are four weeks wide from then on"},
	CheckIndexesPerChunk: {32, "indexes",
		"28 before engine 0.31.40 and 45 after it (2026-11-25), the day database CPU went from 40-45% to 64-82%; " +
			"the lookup-table work takes it to 13"},
	CheckUnusedIndexes: {0, "indexes",
		"every index costs every read's planning and every insert's write: on 2026-11-29 production carried " +
			"the metadata GIN index (134 MB) with no scan on any of its 14 chunks"},
	CheckNewConnections: {30, "per minute",
		"production opened 182 connections in 89 s (123 a minute) while its request pool kept 2 of 4 idle; " +
			"each new connection plans with cold catalog caches"},
	CheckPlanningShare: {50, "percent",
		"planning, not execution, was the cost on 2026-11-29 (a read by id planned in 4-8 ms and ran in 2-3 ms); " +
			"past half, the database spends more deciding how to run statements than running them"},
}

// measured is one value before it is judged.
type measured struct {
	check string
	value float64
}

// evaluate judges each measured value against its line and returns them in
// Checks order. A value with no threshold is a programming error the unit
// tests catch; it is kept, unjudged, rather than dropped.
func evaluate(values []measured) []Value {
	order := map[string]int{}
	for i, check := range Checks() {
		order[check] = i
	}
	out := make([]Value, 0, len(values))
	for _, m := range values {
		th := thresholds[m.check]
		out = append(out, Value{Check: m.check, Value: m.value, Threshold: th.warnAbove, Warning: m.value > th.warnAbove})
	}
	sort.SliceStable(out, func(i, j int) bool { return order[out[i].Check] < order[out[j].Check] })
	return out
}

// minStatementCalls is how many statement calls pg_stat_statements must have
// counted, since its own reset, before their planning share is a reading: a few
// statements after a restart say nothing about the workload.
const minStatementCalls = 10000

// planningShare is the statements' planning time as a percentage of their
// planning and execution time, when PostgreSQL recorded planning time and
// counted enough calls.
func planningShare(s Statements) (float64, bool) {
	if s.State != StatementsAvailable || !s.TrackPlanning || s.Calls < minStatementCalls || s.PlanMS+s.ExecMS <= 0 {
		return 0, false
	}
	return 100 * s.PlanMS / (s.PlanMS + s.ExecMS), true
}
