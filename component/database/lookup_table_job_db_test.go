package database_test

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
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
	// Exactly the reviewed ones: TestMemoryNodesCarriesOnlyTheReviewedIndexes
	// allows the 32 the job drops, because old migrations still build them on a
	// new database; here is where each is gone again.
	if got, want := memoryNodesIndexes(t, db), sortedCopy(memorynodes.ReviewedMemoryNodesIndexes); fmt.Sprint(got) != fmt.Sprint(want) {
		t.Errorf("after the job \"MemoryNodes\" carries %v; want exactly the reviewed %v", got, want)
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
		// What a write the triggers did not see leaves inside the window: the new
		// version's entry missing, and an entry no version stands behind.
		execScratch(t, db, `DELETE FROM memory_lookup WHERE key = 8 AND value = 'late'`)
		execScratch(t, db, `INSERT INTO memory_lookup (key, value, id, created_at) VALUES (8, 'stale', 'v1:campaigns:recipient:job-late', ?)`,
			lastVersion(t, db, "v1:campaigns:recipient:job-late"))
		execScratch(t, db, `UPDATE memory_lookup_storage SET checked_at = clock_timestamp() - interval '25 hours' WHERE singleton`)
		var missing, extra int64
		for i := 0; i < 200; i++ {
			step := turn(t, node)
			missing += step.Missing
			extra += step.Extra
			if step.Did == "" && count(t, db, `SELECT count(*) FROM memory_lookup_storage WHERE clock_timestamp() - checked_at < interval '1 hour'`) == 1 {
				break
			}
		}
		if missing != 1 || extra != 1 {
			t.Fatalf("the daily check found %d missing and %d extra entries; want the one of each planted", missing, extra)
		}
		if count(t, db, `SELECT count(*) FROM memory_lookup WHERE value = 'stale'`) != 0 {
			t.Fatal("the extra entry is still there")
		}
		if count(t, db, `SELECT count(*) FROM memory_lookup WHERE key = 8 AND value = 'late'`) != 1 {
			t.Fatal("the daily check did not restore the new version's entry")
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

	t.Run("a pass that began before a refill cannot mark the key ready", func(t *testing.T) {
		job = memorynodes.LookupTableJob{}
		const room = "v1:calls:room"
		execScratch(t, db, `UPDATE memory_lookup_keys SET state = 'filling', generation = generation + 1 WHERE concept = ?`, room)
		if step := turn(t, node); step.Did != "fill" || step.Concept != room {
			t.Fatalf("the refill did not start with the rooms: %+v", step)
		}
		// While that pass walks the rooms: a version written through the
		// triggers, and a second refill.
		insert(t, db, "v1:calls:room:job-mid", room, time.Now(), map[string]any{
			"keyId": "v1:calls:key:mid", "mediaServerId": "v1:calls:mediaServer:m", "status": "open", "guestDigest": "gmid"})
		execScratch(t, db, `UPDATE memory_lookup_keys SET generation = generation + 1 WHERE concept = ?`, room)
		fills, last, ready := 1, "fill", false
		for i := 0; i < 2000 && !ready; i++ {
			step := turn(t, node)
			if step.Concept != room {
				continue
			}
			if step.Did == "fill" && last != "fill" {
				fills++
			}
			last = step.Did
			ready = step.Did == "ready"
		}
		if !ready {
			t.Fatal("the rooms were never marked ready")
		}
		if fills != 2 {
			t.Fatalf("the rooms were filled %d times before they were ready; the pass that began before the second refill must not mark them, so want 2", fills)
		}
		state, err := memorynodes.ReadLookupTableState(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		if !state.AllReady {
			t.Fatal("a key is still filling")
		}
		if got := count(t, db, `SELECT count(*) FROM memory_lookup`); got != expectedEntries(t, db) {
			t.Fatalf("the table holds %d entries; the versions call for %d", got, expectedEntries(t, db))
		}
	})

	t.Run("a drop that waits for its lock holds every drop", func(t *testing.T) {
		restore := memorynodes.SetLookupTableTimingForTest(3, 0, time.Hour)
		defer restore()
		job = memorynodes.LookupTableJob{}
		execScratch(t, db, `CREATE INDEX memory_nodes_work_recovery_idx ON "MemoryNodes" (id)`)
		execScratch(t, db, `CREATE INDEX memory_nodes_auth_activity_created_at_idx ON "MemoryNodes" ("createdAt")`)
		// Another transaction holds the table, as an export's long read does.
		holder, err := db.BeginTx(ctx, nil)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = holder.Rollback() }()
		if _, err := holder.ExecContext(ctx, `LOCK TABLE "MemoryNodes" IN ACCESS SHARE MODE`); err != nil {
			t.Fatal(err)
		}
		step := turn(t, node)
		if step.Did != "drop-blocked" || step.Index != "memory_nodes_work_recovery_idx" {
			t.Fatalf("the first drop did not report its wait: %+v", step)
		}
		for i := 0; i < 5; i++ {
			if step := turn(t, node); strings.HasPrefix(step.Did, "drop") {
				t.Fatalf("another drop was tried while drops wait, each one stalling every read and write of the table: %+v", step)
			}
		}
		if err := holder.Rollback(); err != nil {
			t.Fatal(err)
		}
		restore()
		job = memorynodes.LookupTableJob{}
		runUntilIdle(t)
		for _, name := range []string{"memory_nodes_work_recovery_idx", "memory_nodes_auth_activity_created_at_idx"} {
			if exists(t, db, name) {
				t.Errorf("index %s was not dropped once the table was free", name)
			}
		}
	})

	t.Run("a drop that fails is set aside and the job goes on", func(t *testing.T) {
		job = memorynodes.LookupTableJob{}
		// An index a constraint needs cannot be dropped on its own, however long
		// the job waits.
		const name = "memory_nodes_library_folder_lookup_idx"
		execScratch(t, db, `ALTER TABLE "MemoryNodes" ADD CONSTRAINT `+name+` UNIQUE (id, "createdAt", concept)`)
		defer execScratch(t, db, `ALTER TABLE "MemoryNodes" DROP CONSTRAINT IF EXISTS `+name)
		execScratch(t, db, `UPDATE memory_lookup_storage SET checked_at = clock_timestamp() - interval '25 hours' WHERE singleton`)
		failed := 0
		for i := 0; i < 200; i++ {
			step := turn(t, node)
			if step.Did == "drop-failed" {
				failed++
				if step.Index != name || step.Detail == "" {
					t.Fatalf("a failed drop did not say which index and why: %+v", step)
				}
			}
			if step.Did == "" && count(t, db, `SELECT count(*) FROM memory_lookup_storage WHERE clock_timestamp() - checked_at < interval '1 hour'`) == 1 {
				break
			}
		}
		if failed != 1 {
			t.Fatalf("the drop that fails was tried %d times; want once, then set aside", failed)
		}
		if count(t, db, `SELECT count(*) FROM memory_lookup_storage WHERE clock_timestamp() - checked_at < interval '1 hour'`) != 1 {
			t.Fatal("the daily check did not run past a drop that fails")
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

	// The lease subtest left the lease with another node.
	takeLease := func(t *testing.T) {
		t.Helper()
		execScratch(t, db, `UPDATE memory_lookup_storage SET lease_until = clock_timestamp() - interval '1 second' WHERE singleton`)
		job = memorynodes.LookupTableJob{}
	}

	t.Run("missing triggers send every key back to filling and pause the job", func(t *testing.T) {
		for _, c := range []struct{ off, on string }{
			{`ALTER TABLE "MemoryNodes" DISABLE TRIGGER memory_lookup_delete`, `ALTER TABLE "MemoryNodes" ENABLE TRIGGER memory_lookup_delete`},
			// A trigger enabled for replica sessions only fires for no ordinary one.
			{`ALTER TABLE "MemoryNodes" ENABLE REPLICA TRIGGER memory_lookup_insert`, `ALTER TABLE "MemoryNodes" ENABLE TRIGGER memory_lookup_insert`},
		} {
			execScratch(t, db, c.off)
			var paused memorynodes.LookupTableJob
			step, err := paused.Step(ctx, db)
			execScratch(t, db, c.on)
			if err != nil {
				t.Fatal(err)
			}
			if step.Problem == "" || step.Did != "" {
				t.Fatalf("after %q the job went on: %+v", c.off, step)
			}
			state, err := memorynodes.ReadLookupTableState(ctx, db)
			if err != nil {
				t.Fatal(err)
			}
			if len(state.Ready) != 0 {
				t.Fatalf("after %q %d keys still read as ready, so lookups would read a table that gets no entries", c.off, len(state.Ready))
			}
			// Back: the job fills and checks every key again by itself.
			takeLease(t)
			runUntilIdle(t)
			if state, err = memorynodes.ReadLookupTableState(ctx, db); err != nil || !state.AllReady {
				t.Fatalf("with the trigger back the keys were not all ready again: %v %v", state.AllReady, err)
			}
			if got := count(t, db, `SELECT count(*) FROM memory_lookup`); got != expectedEntries(t, db) {
				t.Fatalf("the table holds %d entries; the versions call for %d", got, expectedEntries(t, db))
			}
		}
	})

	// Last, because it empties the database.
	t.Run("a truncate empties the table and sends every key back to filling", func(t *testing.T) {
		// Converting a plain table with rows to a hypertable truncates it as well
		// (create_hypertable with migrate_data, measured on TimescaleDB 2.29.0),
		// and its rows survive in the chunks: so every key is refilled, never
		// trusted empty.
		execScratch(t, db, `TRUNCATE "MemoryNodes"`)
		if got := count(t, db, `SELECT count(*) FROM memory_lookup`); got != 0 {
			t.Fatalf("after a truncate the table holds %d entries", got)
		}
		state, err := memorynodes.ReadLookupTableState(ctx, db)
		if err != nil {
			t.Fatal(err)
		}
		if len(state.Ready) != 0 {
			t.Fatalf("after a truncate %d keys still read as ready", len(state.Ready))
		}
		insert(t, db, "v1:campaigns:recipient:after-truncate", "v1:campaigns:recipient", time.Now(), map[string]any{"emailDigest": "after"})
		takeLease(t)
		runUntilIdle(t)
		if state, err = memorynodes.ReadLookupTableState(ctx, db); err != nil || !state.AllReady {
			t.Fatalf("after the truncate the keys were not all ready again: %v %v", state.AllReady, err)
		}
		if got := count(t, db, `SELECT count(*) FROM memory_lookup`); got != expectedEntries(t, db) || got != 1 {
			t.Fatalf("the table holds %d entries; the versions call for %d (one)", got, expectedEntries(t, db))
		}
	})
}

// memoryNodesIndexes names the indexes "MemoryNodes" carries, sorted.
func memoryNodesIndexes(t *testing.T, db *bun.DB) []string {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), `SELECT indexname FROM pg_indexes
	 WHERE schemaname = 'public' AND tablename = 'MemoryNodes' ORDER BY indexname`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			t.Fatal(err)
		}
		out = append(out, name)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func sortedCopy(in []string) []string {
	out := append([]string(nil), in...)
	sort.Strings(out)
	return out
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
