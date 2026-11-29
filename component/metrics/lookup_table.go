package metrics

import "github.com/prometheus/client_golang/prometheus"

// The kinds of a lookup-table repair, the closed label set of
// memql_lookup_table_repairs_total.
const (
	LookupTableMissing = "missing"
	LookupTableExtra   = "extra"
)

var lookupTableRepairs = prometheus.NewCounterVec(prometheus.CounterOpts{
	Namespace: namespace,
	Name:      "lookup_table_repairs_total",
	Help: "Entries of the lookup table (memory_lookup) the lookup job found wrong and repaired, by kind " +
		"(component/database/memory-nodes/lookup_table.go). missing: a stored version called for an entry the table lacked, so a lookup could have missed its row. " +
		"extra: an entry no version stood behind, which changes no answer. Either means a write reached \"MemoryNodes\" without the lookup triggers; " +
		"counted by the node holding the job when its check or its daily check finishes a concept. Any increase deserves a look.",
}, []string{"kind"})

var lookupTableReads = prometheus.NewGauge(prometheus.GaugeOpts{
	Namespace: namespace,
	Name:      "lookup_table_reads",
	Help: "1 when this node reads the 27 table-backed lookups from memory_lookup, 0 while it reads their old indexes " +
		"(the cluster's one-way switch, as this node last read it).",
})

// LookupTableRepaired counts n entries of kind repaired by the lookup job.
func LookupTableRepaired(kind string, n int64) {
	if n > 0 {
		lookupTableRepairs.WithLabelValues(kind).Add(float64(n))
	}
}

// LookupTableRepairsValue reads one kind's counter, for tests.
func LookupTableRepairsValue(kind string) float64 {
	return counterValue(lookupTableRepairs.WithLabelValues(kind))
}

// SetLookupTableReads records whether this node reads lookups from the table.
func SetLookupTableReads(on bool) {
	if on {
		lookupTableReads.Set(1)
		return
	}
	lookupTableReads.Set(0)
}
