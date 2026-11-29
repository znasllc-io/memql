package selfcheck

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
)

// yardstick.go -- the read whose planning the check times, and how it is
// timed.
//
// THE YARDSTICK IS THE READ THE INVESTIGATION TIMED. On 2026-11-29 the latest
// row of one id was planned on production, read-only, several times on one
// connection: 56.6 ms first, then 11.5, 6.5, 6.2, 7.7 and 4.1 ms. This is that
// statement, byte for byte in what it asks for: the latest-key enumeration of
// one id (a DISTINCT ON over "MemoryNodes") and the payload probe joined to it
// (a LATERAL over "MemoryNodes" and memory_liveness), as the engine sent it for
// every read by id until d081bbb7f, and still sends it for a membership of one
// id and for the relationship lookups. So the first production reading compares
// directly with that day.
//
// It is FIXED TEXT, not the engine's current SQL, on purpose: a before and
// after of an install must compare the same statement, or a change to the
// engine's reads would read as a change to the database. Planning it prices
// what every read naming the hypertable pays -- every chunk and every index of
// every chunk -- which is what grows with chunks and indexes. The engine's
// current SQL is the build gate's to hold
// (component/memql/planning_budget_db_test.go), and the real workload's cost is
// pg_stat_statements' (measureStatements).
//
// It names its tables unqualified, as the engine does, so it reads what the
// session's search_path resolves; TestTheYardstickPlansEveryChunk holds it to
// planning every chunk of the hypertable it names.
//
// staged-data: INDIFFERENT -- the yardstick is only ever planned, by EXPLAIN
// without ANALYZE, and never executed: it returns no row for a gate to
// withhold, and gating it would only change the statement being timed.
const Yardstick = `SELECT "mn"."id" FROM (SELECT "mn".* FROM (SELECT DISTINCT ON (id) "mn"."id", "mn"."createdAt"
  FROM "MemoryNodes" AS "mn"
  WHERE (concept = 'v1:platform:embedderBinding') AND ((id = 'v1:platform:embedderBinding:active'))
  ORDER BY id ASC, "createdAt" DESC) AS latest_keys
  JOIN LATERAL (SELECT * FROM (SELECT * FROM "MemoryNodes" UNION ALL SELECT * FROM memory_liveness) AS observed
    WHERE id=latest_keys.id AND "createdAt"=latest_keys."createdAt" LIMIT 1) AS mn ON true) AS mn
  WHERE (((concept = 'v1:platform:embedderBinding') AND (id = 'v1:platform:embedderBinding:active')))
  ORDER BY "createdAt" DESC, id ASC LIMIT 1`

// Planning is what PostgreSQL reported for planning one statement.
type Planning struct {
	// MS is the planner's own time, from EXPLAIN's SUMMARY.
	MS float64
	// Buffers is every shared buffer planning touched, hit or read. On a
	// warm connection it is a count, not a time: the same schema and data
	// give the same number however busy the machine is.
	Buffers float64
}

// Queryer is what ExplainPlanning plans on: a connection (*sql.Conn) or a
// transaction (*sql.Tx).
type Queryer interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// ExplainPlanning plans statement once on q, without running it, and returns
// what planning cost. EXPLAIN without ANALYZE executes nothing, so it may be
// given any read.
//
// Plan each call in a transaction of its own, as the engine runs each of its
// statements: within one transaction the locks the first plan took on every
// chunk and index are still held, and the later plans skip acquiring them,
// which is part of what a statement pays. The build gate plans on a
// connection, one implicit transaction a statement; the check, through
// readOnly, one explicit read-only transaction a statement.
func ExplainPlanning(ctx context.Context, q Queryer, statement string) (Planning, error) {
	var raw []byte
	if err := q.QueryRowContext(ctx, `EXPLAIN (BUFFERS, SUMMARY ON, FORMAT JSON) `+statement).Scan(&raw); err != nil {
		return Planning{}, err
	}
	return parsePlanning(raw)
}

func parsePlanning(raw []byte) (Planning, error) {
	var plans []struct {
		Planning map[string]float64 `json:"Planning"`
		Time     *float64           `json:"Planning Time"`
	}
	if err := json.Unmarshal(raw, &plans); err != nil {
		return Planning{}, err
	}
	if len(plans) == 0 || plans[0].Time == nil {
		return Planning{}, errors.New("EXPLAIN reported no planning time")
	}
	return Planning{MS: *plans[0].Time, Buffers: plans[0].Planning["Shared Hit Blocks"] + plans[0].Planning["Shared Read Blocks"]}, nil
}

// planningReading is the yardstick's first plan on the session and its warm
// plans after it.
type planningReading struct {
	firstMS     float64
	warmMS      float64
	warmBuffers float64
}

// measurePlanning plans the yardstick on the check's session: once first,
// which on a new session loads the catalog for every chunk and index (what a
// new connection pays), then opts.WarmRuns times. The warm reading is the
// median of those; its buffers are the last run's, which on a warm connection
// is the same count every run.
func measurePlanning(ctx context.Context, conn *sql.Conn, opts Options) (planningReading, error) {
	plan := func() (p Planning, err error) {
		err = readOnly(ctx, conn, opts, func(tx *sql.Tx) error {
			p, err = ExplainPlanning(ctx, tx, Yardstick)
			return err
		})
		return p, err
	}
	first, err := plan()
	if err != nil {
		return planningReading{}, err
	}
	warm := make([]float64, 0, opts.WarmRuns)
	var last Planning
	for i := 0; i < opts.WarmRuns; i++ {
		if last, err = plan(); err != nil {
			return planningReading{}, err
		}
		warm = append(warm, last.MS)
	}
	median, _ := medianAndBest(warm)
	return planningReading{firstMS: first.MS, warmMS: median, warmBuffers: last.Buffers}, nil
}

// statementText shortens a normalized statement for a log line.
func statementText(query string) string {
	text := []rune(strings.Join(strings.Fields(query), " "))
	if len(text) > 160 {
		return string(text[:157]) + "..."
	}
	return string(text)
}
