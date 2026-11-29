package database_test

// memory_nodes_chunk_interval_db_test.go -- "MemoryNodes" is kept in four-week
// chunks, on a fresh install and on an install that has been writing weekly
// ones, and an interval an operator chose is left alone (owner decision
// 2026-11-29; the reason is in memory_nodes_chunk_interval.go).
//
// Like the compression cases beside it, each runs on a database of its own
// taken through the real lifecycle: the migration set, then the hook.

import (
	"context"
	"testing"

	"github.com/uptrace/bun"
)

// chunkInterval is the hypertable's time-dimension interval, as text.
func chunkInterval(t *testing.T, db *bun.DB, table string) string {
	t.Helper()
	var interval string
	if err := db.QueryRowContext(context.Background(), `
		SELECT d.time_interval::text
		  FROM timescaledb_information.dimensions AS d
		  JOIN pg_class AS c ON c.oid = to_regclass(?)
		  JOIN pg_namespace AS n ON n.oid = c.relnamespace
		 WHERE d.hypertable_schema = n.nspname AND d.hypertable_name = c.relname
		   AND d.dimension_number = 1`, `"`+table+`"`).Scan(&interval); err != nil {
		t.Fatalf("read the chunk interval of %s: %v", table, err)
	}
	return interval
}

// chunkIntervalOutcome is what the last boot recorded about the interval on the
// hook's status node.
func chunkIntervalOutcome(t *testing.T, db *bun.DB) string {
	t.Helper()
	var outcome string
	if err := db.QueryRowContext(context.Background(), `SELECT COALESCE(payload->'chunkInterval'->>'MemoryNodes', '')
		  FROM "MemoryNodes" WHERE id = 'system.timescaledb.status' ORDER BY "createdAt" DESC LIMIT 1`).Scan(&outcome); err != nil {
		t.Fatalf("read the TimescaleDB status node: %v", err)
	}
	return outcome
}

// chunkSpanDays is the width, in days, of the chunk holding the row with id.
func chunkSpanDays(t *testing.T, db *bun.DB, id string) float64 {
	t.Helper()
	var days float64
	if err := db.QueryRowContext(context.Background(), `
		SELECT extract(epoch FROM (c.range_end - c.range_start)) / 86400
		  FROM "MemoryNodes" AS m
		  JOIN timescaledb_information.chunks AS c
		    ON c.hypertable_name = 'MemoryNodes' AND m."createdAt" >= c.range_start AND m."createdAt" < c.range_end
		 WHERE m.id = ?`, id).Scan(&days); err != nil {
		t.Fatalf("read the chunk of %s: %v", id, err)
	}
	return days
}

func insertNodeAt(t *testing.T, db *bun.DB, id, at string) {
	t.Helper()
	execScratch(t, db, `INSERT INTO "MemoryNodes" (id, "createdAt", "createdBy", concept, type, schema, payload, provenance)
		VALUES (?, ?::timestamptz, 'chunk-interval-test', 'v1:test:chunkInterval', 'object', '{}'::jsonb, '{}'::jsonb, '{"kind":"direct"}'::jsonb)`, id, at)
}

func TestAFreshInstallKeepsMemoryNodesInFourWeekChunks(t *testing.T) {
	dsn := scratchDatabase(t)
	db := openScratch(t, dsn)

	bootScratch(t, dsn)
	if got := chunkInterval(t, db, "MemoryNodes"); got != "28 days" {
		t.Fatalf("a fresh install's MemoryNodes chunk interval is %q, want 28 days", got)
	}
	if got := chunkIntervalOutcome(t, db); got != "set to 28 days" {
		t.Fatalf("the first boot recorded %q, want %q", got, "set to 28 days")
	}
	insertNodeAt(t, db, "v1:test:chunkInterval:fresh", "2027-03-10T00:00:00Z")
	if days := chunkSpanDays(t, db, "v1:test:chunkInterval:fresh"); days != 28 {
		t.Fatalf("a row written after the first boot landed in a %v-day chunk, want 28", days)
	}

	bootScratch(t, dsn)
	if got := chunkInterval(t, db, "MemoryNodes"); got != "28 days" {
		t.Fatalf("a second boot left the interval at %q", got)
	}
	if got := chunkIntervalOutcome(t, db); got != "already 28 days" {
		t.Fatalf("the second boot recorded %q, want %q", got, "already 28 days")
	}
	// The table that holds secrets keeps what it had: no decision was made for it.
	if got := chunkInterval(t, db, "SecretMemoryNodes"); got != "7 days" {
		t.Fatalf("SecretMemoryNodes chunk interval is %q; this hook sets MemoryNodes only", got)
	}
}

// An installation that has been writing weekly chunks moves to four weeks for
// the chunks it creates from now on. The chunks it already has keep their
// ranges and their rows: set_chunk_time_interval rewrites nothing.
func TestAnInstallOnWeeklyChunksMovesToFourWeeksAndKeepsItsChunks(t *testing.T) {
	dsn := scratchDatabase(t)
	db := openScratch(t, dsn)
	bootScratch(t, dsn)

	// What every installation before this had: TimescaleDB's default.
	execScratch(t, db, `SELECT set_chunk_time_interval('"MemoryNodes"', INTERVAL '7 days')`)
	insertNodeAt(t, db, "v1:test:chunkInterval:weekly", "2026-11-20T12:00:00Z")
	if days := chunkSpanDays(t, db, "v1:test:chunkInterval:weekly"); days != 7 {
		t.Fatalf("the fixture's weekly chunk spans %v days", days)
	}

	bootScratch(t, dsn)
	if got := chunkInterval(t, db, "MemoryNodes"); got != "28 days" {
		t.Fatalf("an install on weekly chunks is at %q after a boot, want 28 days", got)
	}
	if got := chunkIntervalOutcome(t, db); got != "set to 28 days" {
		t.Fatalf("the boot recorded %q, want %q", got, "set to 28 days")
	}
	if days := chunkSpanDays(t, db, "v1:test:chunkInterval:weekly"); days != 7 {
		t.Fatalf("the existing chunk now spans %v days; an existing chunk must keep its range", days)
	}
	var kept int
	if err := db.QueryRowContext(context.Background(),
		`SELECT count(*) FROM "MemoryNodes" WHERE id = 'v1:test:chunkInterval:weekly'`).Scan(&kept); err != nil || kept != 1 {
		t.Fatalf("the row in the existing chunk: count=%d err=%v", kept, err)
	}
	insertNodeAt(t, db, "v1:test:chunkInterval:later", "2027-06-15T00:00:00Z")
	if days := chunkSpanDays(t, db, "v1:test:chunkInterval:later"); days != 28 {
		t.Fatalf("a row written after the change landed in a %v-day chunk, want 28", days)
	}
}

// An interval that is neither TimescaleDB's default nor this one is somebody's
// decision about their own installation, and a boot does not undo it.
func TestAnOperatorsOwnChunkIntervalIsLeftAlone(t *testing.T) {
	dsn := scratchDatabase(t)
	db := openScratch(t, dsn)
	bootScratch(t, dsn)

	execScratch(t, db, `SELECT set_chunk_time_interval('"MemoryNodes"', INTERVAL '90 days')`)
	bootScratch(t, dsn)
	if got := chunkInterval(t, db, "MemoryNodes"); got != "90 days" {
		t.Fatalf("an operator's 90-day interval became %q", got)
	}
	if got := chunkIntervalOutcome(t, db); got != "left at 90 days: not the default" {
		t.Fatalf("the boot recorded %q, want %q", got, "left at 90 days: not the default")
	}
}
