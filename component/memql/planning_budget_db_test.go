package memql

// planning_budget_db_test.go -- THE BUILD GATE ON PLANNING COST (2026-11-29).
//
// WHY. On 2026-11-29 production's database was CPU-saturated by PLANNING: a
// read that names "MemoryNodes" is planned over every index of every chunk,
// and engine 0.31.40 had added about 17 lookup indexes four days earlier
// without anyone measuring what that did to every read. This test is that
// measurement, taken before a change lands: it plans the engine's own standard
// reads over a hypertable of the real migrated schema and fails a change that
// pushes one past its budget. The installation-side half, which reads the
// same costs on a live database every day and after every install, is
// component/database/selfcheck.
//
// WHAT IS PLANNED. The engine's SQL, not a copy of it: each read runs through
// a booted engine over the fixture and the statement it scans with is the one
// EXPLAINed, so a change to the engine's read shapes is measured as surely as
// a new index. The four standard reads:
//
//   - a latest-row read by id, as the named by-id queries make it: scanned
//     through memql_latest_node, so it plans no chunk at all (d081bbb7f). Its
//     budget is what holds that routing: a read by id that went back to the
//     hypertable plans every chunk and blows it.
//   - a latest-row read by id as a membership of one id: the latest-key
//     enumeration and payload probe that the relationship lookups and the
//     multi-id reads still make, which name the hypertable twice;
//   - a concept scan, a person's to-dos;
//   - a lookup read, a run's journal by its run id, through the work journal
//     lookup index.
//
// THE FIXTURE is pointPlanFixture (latest_scan_point_db_test.go): a private
// copy of the migrated "MemoryNodes" with every index the migrations build,
// made a hypertable of one-day chunks, sixteen full days and a quiet newest
// one, so seventeen chunks, at production's planner settings.
//
// TWO MEASURES, BECAUSE A MACHINE'S SPEED IS NOT THE SCHEMA'S COST.
//
//   - Planning BUFFERS on a warm connection: every shared buffer the planner
//     touched. For a given schema, data and server it is the same count on
//     every run, idle machine or loaded, so its budget can sit close to the
//     measurement. It grows with chunks and indexes -- about one buffer per
//     index per chunk (an empty index's metapage is read on every plan) -- and
//     it is the measure that catches a migration adding indexes. The case
//     proves its budgets are tight enough by adding seventeen lookup indexes
//     shaped like 0.31.40's to the fixture and requiring every hypertable read
//     to go over (the second half of TestStandardReadsPlanWithinTheirBudgets).
//   - Planning TIME on a warm connection, the best of 21 plans over three new
//     connections: the best plan is the one the machine's load did not slow.
//     It catches what buffers do not, such as a read shape that plans more
//     joins over the same relations, but it is wall clock on whatever machine
//     runs the lane, so its budget is three to four times the measurement and
//     catches a large regression only.
//
// HOW THE BUDGETS WERE MEASURED (2026-11-29, this tree, on an Apple-silicon
// workstation shared with other sessions' test runs, at load averages of 9 to
// 15, two or three runs per database, plus three runs of the membership read
// at 20-27):
//
//	read                          warm buffers       best warm ms       first plan ms
//	                              2.27.1 / 2.29.0                       (logged only)
//	by id, named                  0 / 0              0.013-0.026        0.14-0.24
//	by id, membership of one id   1,626 / 1,438      3.4-4.7 (6.9)      21-92
//	concept scan                  1,626 / 1,438      3.0-4.0            20-78
//	lookup read                   2,437 / 2,156      5.6-7.4            22-73
//	  with 17 more lookups:
//	the two latest-key reads      2,238 / 2,016      7.5-12.6
//	lookup read                   3,355 / 3,023      11.7-14.5
//
// 2.27.1 and 2.29.0 are the TimescaleDB versions of the development test
// database (timescaledb-ha:pg16) and of CI's database image, both PostgreSQL
// 16.14. The first plan on a new connection is logged and not budgeted: it is
// mostly catalog reads, whose count depends on everything else in the
// database, and its time on the image's allocator (Alpine's is three times
// slower). The two latest-key reads name the hypertable twice (the keys and
// the payload probe) and the lookup read three times (the lookup, each id's
// latest version, the payload probe), which is why their counts stand in that
// ratio. Seventeen more empty lookup indexes add one buffer per index per
// chunk per mention: 17 x 18 x 2 = 612 for a latest-key read on 2.27.1.
//
// The buffer budgets (1,800 and 2,700) sit 11% over the higher of the two
// versions' counts (25% over the lower) and under both counts with 17 more
// lookup indexes. The time budgets (16 and 24 ms) are about four times the
// best plan at a load of 10 and twice the worst best plan seen at 20-27; a
// gate that failed on a busy machine would be turned off, and the buffers are
// what make it exact.
//
// WHEN A BUDGET FAILS. A change that adds an index to "MemoryNodes" or makes a
// standard read plan more has raised the planning cost of every read of that
// shape on every installation, and the failure says by how much. Measure the
// change on production's shape before raising a budget; the lookup-table work
// (docs/superpowers/specs/2026-11-29-memory-nodes-lookup-table-design.md) is
// where a new lookup belongs. A change that LOWERS the cost far enough that 17
// more lookup indexes would pass under the budget fails the sensitivity case
// instead, and the budget is lowered to the new measurement plus the same
// headroom: the gate only works while its budget is close to what it guards.

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/database/selfcheck"
	langparser "github.com/znasllc-io/memql/component/language/parser"
)

// planningBudget is one standard read and what planning it may cost.
type planningBudget struct {
	name string
	// read is the read as a caller makes it, and scan picks its scan out of
	// the statements it issues: the first one containing it. A raw read sends
	// its caller's group-membership read first (planCacheSignature), which also
	// names "MemoryNodes", so a needle must name the scan's own shape.
	read func(f pointPlanFixture) string
	scan string
	// plansTheHypertable says the scan names "MemoryNodes", which is what
	// the seventeen extra indexes must push over budget.
	plansTheHypertable bool
	maxBuffers         float64
	maxBestMS          float64
}

const (
	// latestKeyReadBuffers and latestKeyReadBestMS budget a read through the
	// latest-key enumeration (the membership of one id and the concept scan),
	// which names the hypertable twice: the keys and the payload probe.
	latestKeyReadBuffers = 1800
	latestKeyReadBestMS  = 16
	// lookupReadBuffers and lookupReadBestMS budget the lookup read, which
	// names it three times: the lookup, the latest version of each id it
	// finds, and the payload probe.
	lookupReadBuffers = 2700
	lookupReadBestMS  = 24
	// pointReadBuffers and pointReadBestMS budget the read through
	// memql_latest_node, which planned no chunk: 0 buffers and 0.013-0.026
	// ms. A read by id that names the hypertable again costs over 1,400
	// buffers and over 3 ms, which the buffer budget refuses on any machine.
	pointReadBuffers = 20
	pointReadBestMS  = 1
)

// planningBudgetRun is the journal of runs the lookup read's rows belong to.
const planningBudgetRun = "v1:work:run:planning-budget"

var planningBudgets = []planningBudget{
	{
		name: "latest row by id (named read)",
		read: func(f pointPlanFixture) string {
			return fmt.Sprintf(`query todoById(todoId: %s)`, langparser.QuoteString(strings.TrimPrefix(f.busy, todoConcept+":")))
		},
		scan: "memql_latest_node", maxBuffers: pointReadBuffers, maxBestMS: pointReadBestMS,
	},
	{
		name: "latest row by id (membership of one id)",
		read: func(f pointPlanFixture) string { return fmt.Sprintf(`concept==%s && id in [%q]`, todoConcept, f.busy) },
		scan: "AS latest_keys", plansTheHypertable: true, maxBuffers: latestKeyReadBuffers, maxBestMS: latestKeyReadBestMS,
	},
	{
		name: "concept scan",
		read: func(pointPlanFixture) string { return fmt.Sprintf(`concept==%s`, todoConcept) },
		scan: "AS latest_keys", plansTheHypertable: true, maxBuffers: latestKeyReadBuffers, maxBestMS: latestKeyReadBestMS,
	},
	{
		name: "lookup read (a run's journal)",
		read: func(pointPlanFixture) string {
			return fmt.Sprintf(`concept=="v1:work:step" && runId==%q`, planningBudgetRun)
		},
		scan: "AS lookup CROSS JOIN LATERAL", plansTheHypertable: true, maxBuffers: lookupReadBuffers, maxBestMS: lookupReadBestMS,
	},
}

// plannedCost is one read's planning, as the gate measures it.
type plannedCost struct {
	firstMS     float64 // a new connection's first plan, logged only
	bestMS      float64 // the best warm plan of every run
	warmBuffers float64 // the same on every warm plan
}

// scanStatement runs read as the fixture's owner and returns the statement it
// scanned with: the first one naming scan.
func (f pointPlanFixture) scanStatement(t *testing.T, read, scan string) string {
	t.Helper()
	log := &statementLog{}
	_, err := f.eng.Execute(context.WithValue(ContextWithFreshRead(f.reader), statementLogKey{}, log), read)
	require.NoError(t, err, read)
	log.mu.Lock()
	defer log.mu.Unlock()
	for _, statement := range log.statements {
		if strings.Contains(statement, scan) {
			return statement
		}
	}
	t.Fatalf("%s issued no statement naming %s: %v", read, scan, log.statements)
	return ""
}

// measurePlanning plans statement on three new connections, once cold and
// seven times warm on each, each plan a statement of its own as the engine
// sends it (selfcheck.ExplainPlanning).
func (f pointPlanFixture) measurePlanning(t *testing.T, statement string) plannedCost {
	t.Helper()
	cost := plannedCost{bestMS: -1}
	for connection := 0; connection < 3; connection++ {
		pool := pointPlanPool(f.schema, nil)
		conn, err := pool.Conn(context.Background())
		require.NoError(t, err)
		first, err := selfcheck.ExplainPlanning(context.Background(), conn, statement)
		require.NoError(t, err)
		if connection == 0 || first.MS < cost.firstMS {
			cost.firstMS = first.MS
		}
		for run := 0; run < 7; run++ {
			warm, err := selfcheck.ExplainPlanning(context.Background(), conn, statement)
			require.NoError(t, err)
			if cost.bestMS < 0 || warm.MS < cost.bestMS {
				cost.bestMS = warm.MS
			}
			cost.warmBuffers = warm.Buffers
		}
		require.NoError(t, conn.Close())
		require.NoError(t, pool.Close())
	}
	return cost
}

// newPlanningBudgetFixture is pointPlanFixture's seventeen chunks with a run's
// journal in them, so the lookup read finds the rows it is for.
func newPlanningBudgetFixture(t *testing.T) pointPlanFixture {
	t.Helper()
	f := newPointPlanFixture(t, 16, 20, 1)
	_, err := f.db.ExecContext(context.Background(), fmt.Sprintf(`INSERT INTO "MemoryNodes" (id,concept,"createdAt","createdBy",schema,payload)
		SELECT 'v1:work:step:planning-budget-'||d||'-'||r,'v1:work:step',TIMESTAMPTZ '2026-01-01'+d*interval '1 day'+r*interval '7 minutes','fixture','{}',
		       jsonb_build_object('ownerUserId','v1:identity:user:%s','runId','%s')
		FROM generate_series(0,15) d CROSS JOIN generate_series(1,5) r`, pointPlanOwner, planningBudgetRun))
	require.NoError(t, err)
	_, err = f.db.ExecContext(context.Background(), `ANALYZE "MemoryNodes"`)
	require.NoError(t, err)
	return f
}

// One fixture for both halves, in order: the reads as the tree has them, then
// the same statements with seventeen more lookup indexes on the table. Building
// the fixture is most of the test's time.
func TestStandardReadsPlanWithinTheirBudgets(t *testing.T) {
	f := newPlanningBudgetFixture(t)
	require.GreaterOrEqual(t, f.chunks, 16, "the gate prices planning over at least sixteen chunks")
	statements := map[string]string{}
	for _, budget := range planningBudgets {
		statement := f.scanStatement(t, budget.read(f), budget.scan)
		statements[budget.name] = statement
		cost := f.measurePlanning(t, statement)
		t.Logf("%-40s warm %4.0f buffers (budget %v), best warm %.3f ms (budget %v), first on a new connection %.2f ms",
			budget.name, cost.warmBuffers, budget.maxBuffers, cost.bestMS, budget.maxBestMS, cost.firstMS)
		require.Equal(t, budget.plansTheHypertable, strings.Contains(statement, `"MemoryNodes"`),
			"%s: whether this read names the hypertable is what its budget was set for: %s", budget.name, statement)
		require.LessOrEqualf(t, cost.warmBuffers, budget.maxBuffers,
			"%s: planning touched %.0f buffers on a warm connection, over its budget of %v. A change raised the planning cost "+
				"of every read of this shape; see this file's header before raising the budget. Statement: %s",
			budget.name, cost.warmBuffers, budget.maxBuffers, statement)
		require.LessOrEqualf(t, cost.bestMS, budget.maxBestMS,
			"%s: the best of 21 warm plans took %.3f ms, over its budget of %v ms. Statement: %s",
			budget.name, cost.bestMS, budget.maxBestMS, statement)
	}

	// THE BUDGETS ARE TIGHT ENOUGH TO CATCH 0.31.40. Seventeen more partial
	// lookup indexes, shaped like the calls lookups that release added on
	// 2026-11-25, must push every read that names the hypertable over its
	// buffer budget. A budget that let them through would watch nothing.
	for i := 0; i < 17; i++ {
		_, err := f.db.ExecContext(context.Background(), fmt.Sprintf(`CREATE INDEX planning_budget_extra_%d ON "MemoryNodes"
			((payload->>'field%d'), concept, id, "createdAt" DESC) WHERE concept = ANY (ARRAY['v1:gate:concept%d'])`, i, i, i))
		require.NoError(t, err)
	}
	for _, budget := range planningBudgets {
		if !budget.plansTheHypertable {
			continue
		}
		cost := f.measurePlanning(t, statements[budget.name])
		t.Logf("%-40s with 17 more lookup indexes: warm %4.0f buffers (budget %v), best warm %.3f ms",
			budget.name, cost.warmBuffers, budget.maxBuffers, cost.bestMS)
		require.Greaterf(t, cost.warmBuffers, budget.maxBuffers,
			"%s: with 17 more lookup indexes planning touched %.0f buffers, still within the budget of %v. The budget is "+
				"too loose to catch what 0.31.40 did; lower it to this read's measurement today plus about 15%% (this file's header)",
			budget.name, cost.warmBuffers, budget.maxBuffers)
	}
}
