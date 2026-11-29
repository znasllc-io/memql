package database_test

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/uptrace/bun"

	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

// THE LOOKUP JOB, END TO END, ON A DATABASE OF ITS OWN. A scratch database
// boots through the real migrations and hooks, gets rows whose entries are
// missing (as every row written before the lookup table is), and the job runs
// step by step, as the node holding its lease runs it, beside one node's turn of
// the reader handshake. It must drop the five unneeded indexes, fill and check
// every key, let the switch turn on, drop the 27 lookup indexes, leave the 13
// reviewed ones and every row, and then repair what a write without the
// triggers leaves behind. Its own database, because the drops would change the
// plans of every test sharing dbtest's.
func TestTheLookupJobFillsChecksMovesReadsAndDrops(t *testing.T) {
	dsn := scratchDatabase(t)
	if dsn == "" {
		return
	}
	bootScratch(t, dsn)
	db := openScratch(t, dsn)
	ctx := context.Background()
	restore := memorynodes.SetLookupTableTimingForTest(3, 0, 0)
	t.Cleanup(restore)

	if exists(t, db, "MemoryNodes_createdAt_idx") {
		t.Fatal("a new install converted \"MemoryNodes\" with TimescaleDB's default createdAt index")
	}

	// A fleet of one node, healthy.
	const node = "lookup-job-node"
	insert(t, db, "v1:cluster:node:"+node, "v1:cluster:node", time.Now().Add(-time.Hour), map[string]any{"health": "healthy"})

	// Rows of three keyed concepts and one other, several versions each, whose
	// entries are then removed: what the job finds on an installation where the
	// rows were written before the table existed.
	t0 := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	for i := 0; i < 7; i++ {
		room := fmt.Sprintf("v1:calls:room:job-%d", i)
		insert(t, db, room, "v1:calls:room", t0.Add(time.Duration(i)*time.Minute), map[string]any{
			"keyId": "v1:calls:key:k", "mediaServerId": "v1:calls:mediaServer:m", "status": "open", "guestDigest": fmt.Sprintf("g%d", i)})
		insert(t, db, room, "v1:calls:room", t0.Add(time.Hour+time.Duration(i)*time.Minute), map[string]any{
			"keyId": "v1:calls:key:k", "mediaServerId": "v1:calls:mediaServer:m", "status": "ended", "guestDigest": fmt.Sprintf("g%d", i)})
		insert(t, db, fmt.Sprintf("v1:campaigns:recipient:job-%d", i), "v1:campaigns:recipient", t0, map[string]any{"emailDigest": fmt.Sprintf("d%d", i)})
		insert(t, db, fmt.Sprintf("v1:work:run:job-%d", i), "v1:work:run", t0, map[string]any{
			"ownerUserId": "v1:identity:user:o", "goalId": "v1:work:goal:g", "status": "succeeded", "goalSignature": "sig"})
		insert(t, db, fmt.Sprintf("v1:todos:todo:job-%d", i), "v1:todos:todo", t0, map[string]any{"title": "x"})
	}
	expected := expectedEntries(t, db)
	if expected == 0 {
		t.Fatal("the fixture carries no lookup entry")
	}
	execScratch(t, db, `DELETE FROM memory_lookup`)
	rowsBefore := count(t, db, `SELECT count(*) FROM "MemoryNodes"`)

	var job memorynodes.LookupTableJob
	var done []string
	turn := func(t *testing.T, owner string) memorynodes.LookupTableStep {
		t.Helper()
		state, err := memorynodes.ReadLookupTableState(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := memorynodes.EnableLookupTableReadsWhenReady(ctx, db, node, state.AllReady); err != nil {
			t.Fatal(err)
		}
		held, err := memorynodes.ClaimLookupTableJob(ctx, db, owner)
		if err != nil {
			t.Fatal(err)
		}
		if !held {
			return memorynodes.LookupTableStep{Did: "not-held"}
		}
		step, err := job.Step(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		if step.Problem != "" {
			t.Fatalf("the job stopped: %s", step.Problem)
		}
		if step.Did != "" {
			done = append(done, step.Did)
		}
		return step
	}
	runUntilIdle := func(t *testing.T) {
		t.Helper()
		idle := 0
		for i := 0; i < 2000 && idle < 3; i++ {
			// The handshake checks the fleet at most once per five seconds.
			execScratch(t, db, `UPDATE memory_lookup_storage SET next_check_at = clock_timestamp() WHERE singleton`)
			if step := turn(t, node); step.Did == "" {
				idle++
			} else {
				idle = 0
			}
		}
	}
	runUntilIdle(t)

	for _, name := range append(append([]string(nil), memorynodes.UnneededMemoryNodesIndexes...), memorynodes.LookupTableRetiredIndexes...) {
		if exists(t, db, name) {
			t.Errorf("index %s is still on \"MemoryNodes\"", name)
		}
	}
	for _, name := range memorynodes.ReviewedMemoryNodesIndexes {
		if !exists(t, db, name) {
			t.Errorf("reviewed index %s was dropped", name)
		}
	}
	state, err := memorynodes.ReadLookupTableState(ctx, db)
	if err != nil {
		t.Fatal(err)
	}
	if !state.Reads || !state.AllReady {
		t.Fatalf("after the job: switch %v, every key ready %v; want both", state.Reads, state.AllReady)
	}
	if got := count(t, db, `SELECT count(*) FROM memory_lookup`); got != expected {
		t.Fatalf("the table holds %d entries; the versions call for %d", got, expected)
	}
	if got := count(t, db, `SELECT count(*) FROM "MemoryNodes"`); got != rowsBefore {
		t.Fatalf("\"MemoryNodes\" held %d rows before the job and %d after: the job must never delete a row", rowsBefore, got)
	}
	if count(t, db, `SELECT count(*) FROM memory_lookup_storage WHERE checked_at IS NOT NULL`) != 1 {
		t.Fatal("the daily check did not run once the reads moved")
	}
	for _, want := range []string{"drop-unneeded", "fill", "check", "ready", "drop-retired", "window"} {
		if !contains(done, want) {
			t.Errorf("the job never took a %q step; it took %v", want, done)
		}
	}

	t.Run("the daily check repairs a write the triggers did not see", func(t *testing.T) {
		execScratch(t, db, `DELETE FROM memory_lookup WHERE key = 8 AND value = 'd3'`)
		insert(t, db, "v1:campaigns:recipient:job-late", "v1:campaigns:recipient", time.Now(), map[string]any{"emailDigest": "late"})
		execScratch(t, db, `INSERT INTO memory_lookup (key, value, id, created_at) VALUES (8, 'stale', 'v1:campaigns:recipient:job-late', ?)`,
			lastVersion(t, db, "v1:campaigns:recipient:job-late"))
		execScratch(t, db, `UPDATE memory_lookup_storage SET checked_at = clock_timestamp() - interval '25 hours' WHERE singleton`)
		var extra int64
		for i := 0; i < 200; i++ {
			step := turn(t, node)
			extra += step.Extra
			if step.Did == "" && count(t, db, `SELECT count(*) FROM memory_lookup_storage WHERE clock_timestamp() - checked_at < interval '1 hour'`) == 1 {
				break
			}
		}
		if extra != 1 {
			t.Fatalf("the daily check found %d extra entries; want the one planted", extra)
		}
		if count(t, db, `SELECT count(*) FROM memory_lookup WHERE value = 'stale'`) != 0 {
			t.Fatal("the extra entry is still there")
		}
		if count(t, db, `SELECT count(*) FROM memory_lookup WHERE key = 8 AND value = 'late'`) != 1 {
			t.Fatal("the new version's entry is missing")
		}
		// The deleted entry belongs to a version older than the window: the
		// daily check reads the last two days, where a write the triggers did
		// not see would be, and only a refill reads everything.
		if count(t, db, `SELECT count(*) FROM memory_lookup WHERE key = 8 AND value = 'd3'`) != 0 {
			t.Fatal("the daily check read past its two days")
		}
	})

	t.Run("a refill rewrites a key from the rows and empties nothing", func(t *testing.T) {
		// Damage of the two kinds a refill repairs on stored versions: d3's
		// entry is still missing (the daily check above left it, its version
		// being older than two days), and a wrong entry sits on a room version.
		// And an entry of a version that is not stored, which an administrative
		// drop_chunks leaves behind.
		if count(t, db, `SELECT count(*) FROM memory_lookup WHERE key = 8 AND value = 'd3'`) != 0 {
			t.Fatal("the fixture expects d3's entry to be missing still")
		}
		room := "v1:calls:room:job-0"
		execScratch(t, db, `INSERT INTO memory_lookup (key, value, id, created_at) VALUES (28, 'wrong', ?, ?)`, room, lastVersion(t, db, room))
		execScratch(t, db, `INSERT INTO memory_lookup (key, value, id, created_at) VALUES (8, 'gone', 'v1:campaigns:recipient:gone', ?)`, t0)
		entriesBefore := count(t, db, `SELECT count(*) FROM memory_lookup`)

		// The operator page's one statement. Nothing is emptied first: a node
		// still reading a key as ready for the seconds before it re-reads the
		// switch finds every entry it found before.
		execScratch(t, db, `UPDATE memory_lookup_keys SET state = 'filling', generation = generation + 1 WHERE concept IN ('v1:calls:room', 'v1:campaigns:recipient')`)
		state, err := memorynodes.ReadLookupTableState(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		if state.AllReady || state.Ready[28] {
			t.Fatal("a key being refilled reads as ready")
		}
		if got := count(t, db, `SELECT count(*) FROM memory_lookup`); got != entriesBefore {
			t.Fatalf("marking keys for a refill changed the table: %d entries, %d before", got, entriesBefore)
		}
		runUntilIdle(t)
		state, err = memorynodes.ReadLookupTableState(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		if !state.AllReady {
			t.Fatal("the refilled keys were not marked ready")
		}
		if count(t, db, `SELECT count(*) FROM memory_lookup WHERE key = 8 AND value = 'd3'`) != 1 {
			t.Fatal("the refill did not restore the missing entry")
		}
		if count(t, db, `SELECT count(*) FROM memory_lookup WHERE value = 'wrong'`) != 0 {
			t.Fatal("the refill left a wrong entry on a stored version")
		}
		// A refill reads stored versions, so the entry of the version that is
		// gone stays: the one entry above what the versions call for.
		if got, want := count(t, db, `SELECT count(*) FROM memory_lookup`), expectedEntries(t, db)+1; got != want {
			t.Fatalf("after the refill the table holds %d entries; want the versions' %d and the one of a version that is gone", got, want-1)
		}

		// The operator page's statement for entries of versions that are no
		// longer stored removes that one and nothing else.
		execScratch(t, db, `DELETE FROM memory_lookup l WHERE NOT EXISTS (SELECT 1 FROM "MemoryNodes" n WHERE n.id = l.id AND n."createdAt" = l.created_at)`)
		if count(t, db, `SELECT count(*) FROM memory_lookup WHERE value = 'gone'`) != 0 {
			t.Fatal("the entry of a version that is gone is still there")
		}
		if got := count(t, db, `SELECT count(*) FROM memory_lookup`); got != expectedEntries(t, db) {
			t.Fatalf("after removing entries of versions that are gone the table holds %d entries; the versions call for %d", got, expectedEntries(t, db))
		}
	})

	t.Run("the lease is one node's until it lapses", func(t *testing.T) {
		if held, err := memorynodes.ClaimLookupTableJob(ctx, db, "another-node"); err != nil || held {
			t.Fatalf("another node took a lease that is live: %v %v", held, err)
		}
		execScratch(t, db, `UPDATE memory_lookup_storage SET lease_until = clock_timestamp() - interval '1 second' WHERE singleton`)
		if held, err := memorynodes.ClaimLookupTableJob(ctx, db, "another-node"); err != nil || !held {
			t.Fatalf("another node could not take a lapsed lease: %v %v", held, err)
		}
	})

	t.Run("missing triggers pause the job", func(t *testing.T) {
		execScratch(t, db, `ALTER TABLE "MemoryNodes" DISABLE TRIGGER memory_lookup_delete`)
		defer execScratch(t, db, `ALTER TABLE "MemoryNodes" ENABLE TRIGGER memory_lookup_delete`)
		var paused memorynodes.LookupTableJob
		step, err := paused.Step(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		if step.Problem == "" || step.Did != "" {
			t.Fatalf("the job went on without its delete trigger: %+v", step)
		}
	})
}

func insert(t *testing.T, db *bun.DB, id, concept string, at time.Time, payload map[string]any) {
	t.Helper()
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	execScratch(t, db, `INSERT INTO "MemoryNodes" (id, "createdAt", "createdBy", concept, type, schema, payload)
		VALUES (?, ?, 'lookup-job-test', ?, 'object', '{}'::jsonb, ?::jsonb)`, id, at, concept, string(raw))
}

// expectedEntries counts what the stored versions call for, through the same
// SQL function the triggers and the job use.
func expectedEntries(t *testing.T, db *bun.DB) int {
	t.Helper()
	return count(t, db, `SELECT count(*) FROM "MemoryNodes" n JOIN memory_lookup_keys k ON k.concept = n.concept
	 WHERE memory_lookup_value(k.field, k.partial, n.payload) IS NOT NULL`)
}

func count(t *testing.T, db *bun.DB, q string) int {
	t.Helper()
	var n int
	if err := db.QueryRowContext(context.Background(), q).Scan(&n); err != nil {
		t.Fatalf("%s: %v", q, err)
	}
	return n
}

func exists(t *testing.T, db *bun.DB, index string) bool {
	t.Helper()
	var found bool
	if err := db.QueryRowContext(context.Background(), `SELECT to_regclass(quote_ident(?)) IS NOT NULL`, index).Scan(&found); err != nil {
		t.Fatal(err)
	}
	return found
}

func lastVersion(t *testing.T, db *bun.DB, id string) time.Time {
	t.Helper()
	var at time.Time
	if err := db.QueryRowContext(context.Background(), `SELECT max("createdAt") FROM "MemoryNodes" WHERE id = ?`, id).Scan(&at); err != nil {
		t.Fatal(err)
	}
	return at
}

func contains(list []string, s string) bool {
	for _, v := range list {
		if v == s {
			return true
		}
	}
	return false
}
