// Package selfcheck measures, read-only, what the installation's database
// spends planning the engine's reads, and says when a value passes its
// threshold.
//
// # Why it exists (2026-11-29)
//
// Production's 2-vCPU database was CPU-saturated that day with almost no user
// traffic, and the cause had to be reconstructed by hand because query
// statistics were off: the engine's own background reads, query PLANNING over
// every chunk (14) times every index (45) of "MemoryNodes", and connection
// churn (182 new connections in 89 s). Engine 0.31.40 had added about 17 lookup
// indexes on 2026-11-25 without anyone measuring what that did, and database
// CPU went from 40-45% to 64-82% from that day. This package is the
// measurement that would have named it, taken by the system itself. The design
// record is docs/superpowers/specs/2026-11-29-database-self-check-design.md.
//
// # Why the measurement is the engine's
//
// The engine knows its schema, the shape of its reads and which of its indexes
// are rare by design, and it holds the database credential already; the
// installation's own monitor (memql-znas database-health) holds none by design
// and exists on one installation. So every installation measures, logs each
// reading and exports it on /metrics (component/metrics, database_selfcheck.go),
// and an installation's monitor only routes what it reads there. What SQL
// cannot see -- the database container's CPU -- is the monitor's to read.
//
// # Read-only, bounded, and nothing else
//
// Check runs on ONE dedicated session (component/database's
// OpenMaintenanceSession, opened per run and closed after it). Every statement
// it sends is in a READ ONLY transaction of its own, with a statement timeout,
// a lock timeout and its application name set for that transaction alone
// (SET LOCAL), so nothing it sets outlives the transaction: on a session
// behind a transaction-mode pooler, a session-level SET would have stayed on
// a backend other clients get next. It changes no schema, no setting and no
// row; it never creates the pg_stat_statements extension it reads. What it finds is reported -- an
// unused index is named, never dropped -- because an index with few scans is
// not an unneeded one (refresh-token reuse detection has none on a healthy
// installation) and the engine's code expects every index it declares.
//
// A measurement that fails is named in Reading.Problems and the rest are still
// taken: a partial reading says more than none.
package selfcheck

import (
	"context"
	"database/sql"
	"fmt"
	"sort"
	"strings"
	"time"
)

// Reasons a check runs.
const (
	// ReasonStart is the reading taken once after the process starts and its
	// migrations settle. A new engine version starts every process, so this is
	// the reading "after an install" the installation's monitor compares.
	ReasonStart = "start"
	// ReasonDaily is the reading taken at the same minute of every UTC day.
	ReasonDaily = "daily"
)

// Options bound one check. DefaultOptions is what the engine runs with; tests
// shorten the churn window and move Now.
type Options struct {
	// WarmRuns is how many times the yardstick is planned after its first plan
	// on the session; the warm reading is their median.
	WarmRuns int
	// ChurnWindow is how long new connections are counted for.
	ChurnWindow time.Duration
	// MinUnusedAge is how long both the statistics and an index must have
	// existed before a zero scan count is read as unused.
	MinUnusedAge time.Duration
	// StatementTimeout and LockTimeout bound every statement the check sends.
	// A measurement that meets either is named in Problems.
	StatementTimeout time.Duration
	LockTimeout      time.Duration
	// TopStatements is how many of pg_stat_statements' most expensive
	// statements a reading carries.
	TopStatements int
	// Now is the instant a reading is stamped with and ages are judged at.
	// Waiting (the churn window) always uses the real clock.
	Now func() time.Time
}

// DefaultOptions is what the engine runs with.
func DefaultOptions() Options {
	return Options{
		WarmRuns:         7,
		ChurnWindow:      time.Minute,
		MinUnusedAge:     7 * 24 * time.Hour,
		StatementTimeout: 5 * time.Second,
		LockTimeout:      2 * time.Second,
		TopStatements:    5,
		Now:              time.Now,
	}
}

func (o Options) withDefaults() Options {
	d := DefaultOptions()
	if o.WarmRuns <= 0 {
		o.WarmRuns = d.WarmRuns
	}
	if o.ChurnWindow <= 0 {
		o.ChurnWindow = d.ChurnWindow
	}
	if o.MinUnusedAge < 0 {
		o.MinUnusedAge = d.MinUnusedAge
	}
	if o.StatementTimeout <= 0 {
		o.StatementTimeout = d.StatementTimeout
	}
	if o.LockTimeout <= 0 {
		o.LockTimeout = d.LockTimeout
	}
	if o.TopStatements <= 0 {
		o.TopStatements = d.TopStatements
	}
	if o.Now == nil {
		o.Now = d.Now
	}
	return o
}

// Reading is one check's result.
type Reading struct {
	Reason               string
	StartedAt, CheckedAt time.Time
	// Values are the measured values, in Checks order, each judged against
	// its threshold. A value that could not be measured is absent and its
	// failure is in Problems.
	Values []Value
	// Unused names the indexes of the hypertable judged unused. Unjudged
	// names those with no scans that could not be judged: too new, on
	// statistics too young, or not every copy counted.
	Unused, Unjudged []string
	// StatisticsSince is when the index statistics began; zero when unknown.
	StatisticsSince time.Time
	Statements      Statements
	// Problems names what could not be measured, "<measurement>: <error>".
	Problems []string
}

// Value is one measured value and the line it was judged against.
type Value struct {
	Check     string
	Value     float64
	Threshold float64
	Warning   bool
}

// Warnings names the values past their thresholds, in Checks order.
func (r Reading) Warnings() []string {
	var names []string
	for _, v := range r.Values {
		if v.Warning {
			names = append(names, v.Check)
		}
	}
	return names
}

// LogArgs renders the reading as slog key-value pairs: every value by its check
// name, then the index names, the statement statistics and what was not
// measured.
func (r Reading) LogArgs() []any {
	args := []any{"reason", r.Reason}
	for _, v := range r.Values {
		args = append(args, v.Check, v.Value)
	}
	if w := r.Warnings(); len(w) > 0 {
		args = append(args, "warnings", strings.Join(w, ","))
	}
	if len(r.Unused) > 0 {
		args = append(args, "unusedIndexes", strings.Join(r.Unused, ","))
	}
	if len(r.Unjudged) > 0 {
		args = append(args, "unjudgedIndexes", strings.Join(r.Unjudged, ","))
	}
	if !r.StatisticsSince.IsZero() {
		args = append(args, "statisticsSince", r.StatisticsSince.UTC().Format(time.RFC3339))
	}
	args = append(args, "statements", r.Statements.State)
	if r.Statements.State == StatementsAvailable && !r.Statements.TrackPlanning {
		args = append(args, "statementPlanning", "not tracked")
	}
	for i, s := range r.Statements.Top {
		args = append(args, fmt.Sprintf("statement%d", i+1),
			fmt.Sprintf("%.0f calls, %.0f ms planning, %.0f ms executing: %s", s.Calls, s.PlanMS, s.ExecMS, s.Query))
	}
	if len(r.Problems) > 0 {
		args = append(args, "notMeasured", strings.Join(r.Problems, "; "))
	}
	return args
}

// WarningArgs renders each warning with its value, its line and the line's
// basis, for the WARN line beside the reading.
func (r Reading) WarningArgs() []any {
	var args []any
	for _, v := range r.Values {
		if !v.Warning {
			continue
		}
		th := thresholds[v.Check]
		args = append(args, v.Check, fmt.Sprintf("%g %s, over %g: %s", v.Value, th.unit, v.Threshold, th.basis))
	}
	if len(r.Unused) > 0 {
		args = append(args, "unusedIndexes", strings.Join(r.Unused, ","))
	}
	return args
}

// Check takes one reading on conn, a session the caller opened for it and
// closes after it. It never returns an error: what could not be measured is in
// the reading's Problems.
func Check(ctx context.Context, conn *sql.Conn, reason string, opts Options) (r Reading) {
	opts = opts.withDefaults()
	r = Reading{Reason: reason, StartedAt: opts.Now().UTC()}
	defer func() { r.CheckedAt = opts.Now().UTC() }()
	problem := func(what string, err error) {
		r.Problems = append(r.Problems, what+": "+oneLine(err))
	}

	var values []measured
	churnFrom, churnStart, churnErr := sessionsOpened(ctx, conn, opts)

	// The yardstick first: its first plan must be the session's first touch
	// of the hypertable, which is what makes it a new connection's cost.
	if p, err := measurePlanning(ctx, conn, opts); err != nil {
		problem("planning", err)
	} else {
		values = append(values,
			measured{check: CheckPlanningWarm, value: p.warmMS},
			measured{check: CheckPlanningFirst, value: p.firstMS},
			measured{check: CheckPlanningBuffers, value: p.warmBuffers})
	}
	if s, err := measureShape(ctx, conn, opts); err != nil {
		problem("shape", err)
	} else {
		values = append(values,
			measured{check: CheckChunks, value: float64(s.chunks)},
			measured{check: CheckIndexesPerChunk, value: float64(s.indexesPerChunk)})
	}
	if u, err := measureIndexUsage(ctx, conn, opts); err != nil {
		problem("index usage", err)
	} else {
		r.Unused, r.Unjudged, r.StatisticsSince = u.unused, u.unjudged, u.statsSince
		values = append(values, measured{check: CheckUnusedIndexes, value: float64(len(u.unused))})
	}
	var statementsErr error
	r.Statements, statementsErr = measureStatements(ctx, conn, opts)
	if statementsErr != nil {
		problem("statements", statementsErr)
	}
	if share, ok := planningShare(r.Statements); ok {
		values = append(values, measured{check: CheckPlanningShare, value: share})
	}

	// New connections: the second count, once the window has run.
	if churnErr != nil {
		problem("new connections", churnErr)
	} else if perMinute, err := sessionsOpenedSince(ctx, conn, opts, churnFrom, churnStart); err != nil {
		problem("new connections", err)
	} else {
		values = append(values, measured{check: CheckNewConnections, value: perMinute})
	}

	r.Values = evaluate(values)
	return r
}

// readOnly runs fn in one READ ONLY transaction of its own, with the check's
// statement timeout, lock timeout and application name set for that
// transaction only, and rolls it back. Every statement the check sends goes
// through here, one statement or one measurement to a transaction, as the
// engine sends its statements: a plan inside a longer transaction would find
// the locks of the plan before it still held on every chunk and index, and
// skip acquiring them, which is part of what a statement pays.
func readOnly(ctx context.Context, conn *sql.Conn, opts Options, fn func(*sql.Tx) error) error {
	tx, err := conn.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for _, statement := range []string{
		fmt.Sprintf(`SET LOCAL statement_timeout = %d`, opts.StatementTimeout.Milliseconds()),
		fmt.Sprintf(`SET LOCAL lock_timeout = %d`, opts.LockTimeout.Milliseconds()),
		`SET LOCAL application_name = 'memql-database-self-check'`,
	} {
		if _, err := tx.ExecContext(ctx, statement); err != nil {
			return err
		}
	}
	return fn(tx)
}

// medianAndBest is the median and the minimum of runs, which must not be empty.
func medianAndBest(runs []float64) (median, best float64) {
	sorted := append([]float64(nil), runs...)
	sort.Float64s(sorted)
	n := len(sorted)
	if n%2 == 1 {
		median = sorted[n/2]
	} else {
		median = (sorted[n/2-1] + sorted[n/2]) / 2
	}
	return median, sorted[0]
}

func oneLine(err error) string {
	return strings.Join(strings.Fields(err.Error()), " ")
}
