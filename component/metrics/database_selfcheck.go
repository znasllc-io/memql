package metrics

import (
	"sort"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

// database_selfcheck.go -- the database self-check's latest reading, on
// /metrics (component/database/selfcheck; design record
// docs/superpowers/specs/2026-11-29-database-self-check-design.md).
//
// EXPORTED, NOT MEASURED HERE. The check runs on its own schedule on the
// identity node and hands each reading to the source registered here; a scrape
// reads that reading from memory and touches no database. A process that has
// taken no reading yet -- every node type but identity, and identity for its
// first ten minutes -- exports none of these series, which is the honest answer:
// a zero would read as a planning time of nothing.
//
// The installation's monitor (memql-znas database-health) reads these series
// from identity's /metrics, as it reads memql_database_migration_lock_held_seconds,
// keeps the reading of each engine version, and tells the owner in Discord when
// a value warns or an install made one worse. The series names, the check
// labels and the version label are that monitor's contract; change them with it.

// DatabaseSelfCheck is one reading as /metrics exports it.
type DatabaseSelfCheck struct {
	// Version is the engine version that took the reading.
	Version string
	// Reason is "start" (once after the process starts: the reading after an
	// install) or "daily".
	Reason    string
	CheckedAt time.Time
	Values    []DatabaseSelfCheckValue
	// Unused names the indexes judged unused.
	Unused []string
	// Statements is the pg_stat_statements state.
	Statements string
	// NotMeasured names the measurements that failed (planning, shape,
	// index_usage, statements, new_connections, session, migrations).
	NotMeasured []string
}

// DatabaseSelfCheckValue is one value of a reading and its line.
type DatabaseSelfCheckValue struct {
	Check     string
	Value     float64
	Threshold float64
	Warning   bool
}

var (
	databaseSelfCheckMu     sync.RWMutex
	databaseSelfCheckSource func() (DatabaseSelfCheck, bool)
)

// RegisterDatabaseSelfCheckSource wires the latest reading into the scrape.
// fn is called on every scrape and must read no database. A nil fn
// unregisters (tests).
func RegisterDatabaseSelfCheckSource(fn func() (DatabaseSelfCheck, bool)) {
	databaseSelfCheckMu.Lock()
	databaseSelfCheckSource = fn
	databaseSelfCheckMu.Unlock()
}

const databaseSelfCheckScope = `Only the identity node runs the database self-check (app="identity"), once ten minutes after it starts and daily at 05:10 UTC; no other node, and identity before its first reading, exports this series. `

var (
	databaseSelfCheckLastRun = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "database", "selfcheck_last_run_timestamp_seconds"),
		databaseSelfCheckScope+"When this process's latest database self-check finished, in Unix seconds, labelled by the engine version that took it and why it ran: start (the reading after this process started, which after an install is the reading of the new version) or daily. A reading older than a day means the check has stopped. docs/public/operate/database-self-check.md.",
		[]string{"version", "reason"}, nil)
	databaseSelfCheckValue = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "database", "selfcheck_value"),
		databaseSelfCheckScope+`One value of the latest reading, by check: planning_warm_ms and planning_first_ms (planning the yardstick read, a latest-row read by id over "MemoryNodes", on a warm connection and as a new connection's first plan), planning_buffers (shared buffers that warm plan touched), chunks, indexes_per_chunk, unused_indexes, new_connections_per_minute, and planning_share_percent (pg_stat_statements' planning time as a share of planning and execution, present only when it records planning). A check that could not be measured is absent; memql_database_selfcheck_not_measured says why.`,
		[]string{"check"}, nil)
	databaseSelfCheckThreshold = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "database", "selfcheck_threshold"),
		databaseSelfCheckScope+"The line each value of the latest reading was judged against: a value strictly above it warns. The lines and their measured basis are in component/database/selfcheck/thresholds.go.",
		[]string{"check"}, nil)
	databaseSelfCheckWarning = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "database", "selfcheck_warning"),
		databaseSelfCheckScope+"1 when that value of the latest reading is past its threshold, else 0. Alert on 1 from an identity pod.",
		[]string{"check"}, nil)
	databaseSelfCheckUnusedIndex = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "database", "selfcheck_unused_index"),
		databaseSelfCheckScope+`1 for each index of "MemoryNodes" the latest reading judged unused: no scan on any chunk while it and the statistics were at least seven days old, enforcing no constraint and not rare by design. Reported, never dropped by the engine.`,
		[]string{"index"}, nil)
	databaseSelfCheckStatements = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "database", "selfcheck_statements"),
		databaseSelfCheckScope+"1, labelled by what pg_stat_statements was at the latest reading: available, not_created (no extension in this database), not_loaded (not in shared_preload_libraries) or unreadable. The check never creates it.",
		[]string{"state"}, nil)
	databaseSelfCheckNotMeasured = prometheus.NewDesc(
		prometheus.BuildFQName(namespace, "database", "selfcheck_not_measured"),
		databaseSelfCheckScope+"1 for each measurement the latest reading could not take (session, planning, shape, index_usage, statements, new_connections), or migrations when this node's migrations had not finished. The engine log line \"database self-check\" carries the error.",
		[]string{"measurement"}, nil)
)

type databaseSelfCheckCollector struct{}

func (databaseSelfCheckCollector) Describe(ch chan<- *prometheus.Desc) {
	for _, d := range []*prometheus.Desc{databaseSelfCheckLastRun, databaseSelfCheckValue, databaseSelfCheckThreshold,
		databaseSelfCheckWarning, databaseSelfCheckUnusedIndex, databaseSelfCheckStatements, databaseSelfCheckNotMeasured} {
		ch <- d
	}
}

func (databaseSelfCheckCollector) Collect(ch chan<- prometheus.Metric) {
	databaseSelfCheckMu.RLock()
	source := databaseSelfCheckSource
	databaseSelfCheckMu.RUnlock()
	if source == nil {
		return
	}
	r, ok := source()
	if !ok {
		return
	}
	gauge := func(desc *prometheus.Desc, value float64, labels ...string) {
		ch <- prometheus.MustNewConstMetric(desc, prometheus.GaugeValue, value, labels...)
	}
	gauge(databaseSelfCheckLastRun, float64(r.CheckedAt.UnixNano())/1e9, r.Version, r.Reason)
	for _, v := range r.Values {
		gauge(databaseSelfCheckValue, v.Value, v.Check)
		gauge(databaseSelfCheckThreshold, v.Threshold, v.Check)
		warning := 0.0
		if v.Warning {
			warning = 1
		}
		gauge(databaseSelfCheckWarning, warning, v.Check)
	}
	for _, index := range uniqueSorted(r.Unused) {
		gauge(databaseSelfCheckUnusedIndex, 1, index)
	}
	if r.Statements != "" {
		gauge(databaseSelfCheckStatements, 1, r.Statements)
	}
	for _, measurement := range uniqueSorted(r.NotMeasured) {
		gauge(databaseSelfCheckNotMeasured, 1, measurement)
	}
}

// uniqueSorted drops repeats, which a const metric would refuse as a duplicate
// series and fail the whole scrape over.
func uniqueSorted(values []string) []string {
	seen := map[string]bool{}
	out := make([]string, 0, len(values))
	for _, v := range values {
		if v != "" && !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	sort.Strings(out)
	return out
}
