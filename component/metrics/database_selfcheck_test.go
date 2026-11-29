package metrics

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

// scrape is cache_test.go's.

// No reading, no series: a node that has not run the check (every node type
// but identity, and identity for its first ten minutes) must not export a
// planning time of zero, which a monitor would read as a measurement.
func TestNoSelfCheckReadingExportsNoSeries(t *testing.T) {
	RegisterDatabaseSelfCheckSource(nil)
	if body := scrape(t); strings.Contains(body, "memql_database_selfcheck_") {
		t.Fatalf("a process with no reading exports self-check series:\n%s", body)
	}
	RegisterDatabaseSelfCheckSource(func() (DatabaseSelfCheck, bool) { return DatabaseSelfCheck{}, false })
	defer RegisterDatabaseSelfCheckSource(nil)
	if body := scrape(t); strings.Contains(body, "memql_database_selfcheck_") {
		t.Fatalf("a source with no reading yet exports self-check series:\n%s", body)
	}
}

// The reading's every part reaches the scrape under the names and labels the
// installation's monitor reads (memql-znas database-health): the version and
// reason on the timestamp, each value with its line and whether it warned, each
// unused index, the statements state, and what was not measured. A repeated
// name is exported once: a duplicate series fails the whole scrape.
func TestTheSelfCheckReadingReachesTheScrape(t *testing.T) {
	checked := time.Date(2026, 11, 29, 5, 11, 0, 0, time.UTC)
	RegisterDatabaseSelfCheckSource(func() (DatabaseSelfCheck, bool) {
		return DatabaseSelfCheck{
			Version: "0.33.0", Reason: "daily", CheckedAt: checked,
			Values: []DatabaseSelfCheckValue{
				{Check: "planning_warm_ms", Value: 6.5, Threshold: 4, Warning: true},
				{Check: "chunks", Value: 15, Threshold: 30},
			},
			Unused:      []string{"memory_nodes_metadata_gin_idx", "memory_nodes_metadata_gin_idx"},
			Statements:  "not_loaded",
			NotMeasured: []string{"new_connections"},
		}, true
	})
	defer RegisterDatabaseSelfCheckSource(nil)
	body := scrape(t)
	for _, want := range []string{
		`memql_database_selfcheck_last_run_timestamp_seconds{reason="daily",version="0.33.0"} ` + strconv.FormatFloat(float64(checked.Unix()), 'g', -1, 64),
		`memql_database_selfcheck_value{check="planning_warm_ms"} 6.5`,
		`memql_database_selfcheck_threshold{check="planning_warm_ms"} 4`,
		`memql_database_selfcheck_warning{check="planning_warm_ms"} 1`,
		`memql_database_selfcheck_value{check="chunks"} 15`,
		`memql_database_selfcheck_warning{check="chunks"} 0`,
		`memql_database_selfcheck_unused_index{index="memory_nodes_metadata_gin_idx"} 1`,
		`memql_database_selfcheck_statements{state="not_loaded"} 1`,
		`memql_database_selfcheck_not_measured{measurement="new_connections"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("the scrape lacks %s", want)
		}
	}
	if strings.Count(body, `memql_database_selfcheck_unused_index{`) != 1 {
		t.Errorf("a repeated index name must be one series:\n%s", body)
	}
}

// Every self-check series says, in the scrape, that only identity moves it: a
// rule written from Help without app="identity" would read every other node's
// silence as the check having stopped.
func TestSelfCheckHelpNamesTheIdentityScope(t *testing.T) {
	RegisterDatabaseSelfCheckSource(func() (DatabaseSelfCheck, bool) {
		return DatabaseSelfCheck{Version: "dev", Reason: "start", CheckedAt: time.Now(),
			Values: []DatabaseSelfCheckValue{{Check: "chunks", Value: 1, Threshold: 30}}, Unused: []string{"x"},
			Statements: "available", NotMeasured: []string{"planning"}}, true
	})
	defer RegisterDatabaseSelfCheckSource(nil)
	families, err := registry.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	seen := 0
	for _, mf := range families {
		if !strings.HasPrefix(mf.GetName(), "memql_database_selfcheck_") {
			continue
		}
		seen++
		if !strings.Contains(mf.GetHelp(), `app="identity"`) {
			t.Errorf("%s: Help does not name the identity scope: %s", mf.GetName(), mf.GetHelp())
		}
	}
	if seen != 7 {
		t.Errorf("gathered %d self-check families, want all 7", seen)
	}
}
