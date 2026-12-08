package memql

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/database/dbtest"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	langparser "github.com/znasllc-io/memql/component/language/parser"
)

// The lookup table's database half, against the database TestMain migrated:
// the keys the migration inserts, what the triggers write for every kind of
// change, and what a lookup reads on each side of the switch. The job that
// fills the table and drops the indexes runs against a scratch database of its
// own (component/database lookup_table_job_db_test.go), because its drops would
// change the plans of every other test sharing this one.

// THE MIGRATED KEYS ARE memorynodes.LookupKeys, IN BOTH DIRECTIONS. The
// triggers read the table's list and the read path reads the Go list, so a key
// in one and not the other is a lookup whose entries nobody writes, or entries
// nobody reads.
func TestLookupKeysAreTheMigratedKeys(t *testing.T) {
	_, db, _ := sharedReadMergeEngine(t)
	rows, err := db.QueryContext(context.Background(), `SELECT key, name, concept, field, partial::text FROM memory_lookup_keys ORDER BY key`)
	require.NoError(t, err)
	defer rows.Close()
	migrated := map[int16]memorynodes.LookupKey{}
	for rows.Next() {
		var k memorynodes.LookupKey
		var partial string
		require.NoError(t, rows.Scan(&k.Key, &k.Name, &k.Concept, &k.Field, &partial))
		var conditions map[string]string
		require.NoError(t, json.Unmarshal([]byte(partial), &conditions))
		for field, value := range conditions {
			k.Partial = append(k.Partial, memorynodes.LookupEquality{Field: field, Value: value})
		}
		migrated[k.Key] = k
	}
	require.NoError(t, rows.Err())
	require.Len(t, migrated, len(memorynodes.LookupKeys), "the migration and memorynodes.LookupKeys hold different numbers of keys")
	for _, want := range memorynodes.LookupKeys {
		got, ok := migrated[want.Key]
		require.True(t, ok, "key %d (%s) is in memorynodes.LookupKeys but no migration inserted it", want.Key, want.Name)
		require.Equal(t, want.Name, got.Name)
		require.Equal(t, want.Concept, got.Concept, "key %s", want.Name)
		require.Equal(t, want.Field, got.Field, "key %s", want.Name)
		key, ok := memorynodes.LookupKeyFor(got.Concept, got.Field, got.Partial)
		require.True(t, ok && key == want.Key, "key %s's condition in the table is not the one memorynodes.LookupKeys gives it", want.Name)
	}
}

// lookupEntries is what the table holds for one row, as "key|value|createdAt".
func lookupEntries(t *testing.T, db bun.IDB, id string) []string {
	t.Helper()
	rows, err := db.QueryContext(context.Background(), `SELECT key, value, created_at FROM memory_lookup WHERE id = ? ORDER BY created_at, key, value`, id)
	require.NoError(t, err)
	defer rows.Close()
	var out []string
	for rows.Next() {
		var key int16
		var value string
		var at time.Time
		require.NoError(t, rows.Scan(&key, &value, &at))
		out = append(out, fmt.Sprintf("%d|%s|%s", key, value, at.UTC().Format(time.RFC3339)))
	}
	require.NoError(t, rows.Err())
	return out
}

// insertLookupVersion writes one version straight into "MemoryNodes", the way
// a maintenance job, a restore or an older engine would, so the trigger is
// what writes its entries.
func insertLookupVersion(t *testing.T, db bun.IDB, id, concept string, at time.Time, marker string, payload map[string]any) {
	t.Helper()
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	node := memorynodes.MemoryNode{ID: id, Concept: concept, CreatedAt: at, CreatedBy: marker, Payload: raw}
	_, err = db.NewInsert().Model(&node).Exec(context.Background())
	require.NoError(t, err)
}

func removeLookupVersions(db bun.IDB, marker string) {
	_, _ = db.NewDelete().Model((*memorynodes.MemoryNode)(nil)).Where(`"createdBy" = ?`, marker).Exec(context.Background())
}

// THE TRIGGERS WRITE EXACTLY WHAT EACH VERSION CARRIES, FOR EVERY KIND OF
// CHANGE. A room is the hardest case: five keys, one of them only on the
// versions written while the room was open.
func TestLookupTriggersKeepEveryVersionsEntries(t *testing.T) {
	_, db, _ := sharedReadMergeEngine(t)
	sfx := uniqueSuffix("lookup-triggers")
	marker := "lookup-triggers:" + sfx
	t.Cleanup(func() { removeLookupVersions(db, marker) })
	room := "v1:calls:room:lt-" + sfx
	t0 := time.Date(2026, 4, 1, 10, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Hour)
	stamp := func(at time.Time) string { return at.Format(time.RFC3339) }
	server, other := "v1:calls:mediaServer:a-"+sfx, "v1:calls:mediaServer:b-"+sfx
	key := "v1:calls:key:k-" + sfx

	insertLookupVersion(t, db, room, "v1:calls:room", t0, marker, map[string]any{
		"siteId": "s", "keyId": key, "mediaServerId": server, "guestDigest": "g-" + sfx,
		"hostDigest": "h-" + sfx, "fundingPassId": "", "status": "open"})
	insertLookupVersion(t, db, room, "v1:calls:room", t1, marker, map[string]any{
		"siteId": "s", "keyId": key, "mediaServerId": server, "guestDigest": "g-" + sfx,
		"hostDigest": "h-" + sfx, "status": "ended"})
	open := []string{
		"22|g-" + sfx + "|" + stamp(t0), "24|h-" + sfx + "|" + stamp(t0), "28|" + key + "|" + stamp(t0),
		"30|" + server + "|" + stamp(t0), "31|" + server + "|" + stamp(t0),
	}
	ended := []string{
		"22|g-" + sfx + "|" + stamp(t1), "24|h-" + sfx + "|" + stamp(t1), "28|" + key + "|" + stamp(t1),
		"31|" + server + "|" + stamp(t1),
	}
	require.Equal(t, append(append([]string{}, open...), ended...), lookupEntries(t, db, room),
		"an insert writes one entry per key the version carries: no entry for an empty field, and the open-rooms key only while open")

	ctx := context.Background()
	_, err := db.ExecContext(ctx, `UPDATE "MemoryNodes" SET payload = jsonb_set(payload, '{note}', '"rewritten"') WHERE id = ? AND "createdAt" = ?`, room, t0)
	require.NoError(t, err)
	require.Equal(t, append(append([]string{}, open...), ended...), lookupEntries(t, db, room), "a rewrite in place that touches no key changes no entry")

	_, err = db.ExecContext(ctx, `UPDATE "MemoryNodes" SET payload = jsonb_set(payload, '{mediaServerId}', to_jsonb(?::text)) WHERE id = ? AND "createdAt" = ?`, other, room, t0)
	require.NoError(t, err)
	moved := []string{
		"22|g-" + sfx + "|" + stamp(t0), "24|h-" + sfx + "|" + stamp(t0), "28|" + key + "|" + stamp(t0),
		"30|" + other + "|" + stamp(t0), "31|" + other + "|" + stamp(t0),
	}
	require.Equal(t, append(append([]string{}, moved...), ended...), lookupEntries(t, db, room), "a rewrite in place of a key's field moves its entries")

	// The engine's own write path: an insert that conflicts (ON CONFLICT DO
	// NOTHING) writes no version, so no entry.
	_, err = db.NewInsert().Model(&memorynodes.MemoryNode{ID: room, Concept: "v1:calls:room", CreatedAt: t0, CreatedBy: marker,
		Payload: json.RawMessage(`{"keyId":"v1:calls:key:conflict","status":"open"}`)}).On(`CONFLICT (id, "createdAt") DO NOTHING`).Exec(ctx)
	require.NoError(t, err)
	require.Equal(t, append(append([]string{}, moved...), ended...), lookupEntries(t, db, room), "an insert that conflicted wrote entries")

	// A key's condition that stops holding in place takes that key's entry with
	// it, and one that holds again writes it again.
	_, err = db.ExecContext(ctx, `UPDATE "MemoryNodes" SET payload = jsonb_set(payload, '{status}', '"ended"') WHERE id = ? AND "createdAt" = ?`, room, t0)
	require.NoError(t, err)
	require.NotContains(t, lookupEntries(t, db, room), "30|"+other+"|"+stamp(t0), "the open-rooms entry outlived the room's being open")
	_, err = db.ExecContext(ctx, `UPDATE "MemoryNodes" SET payload = jsonb_set(payload, '{status}', '"open"') WHERE id = ? AND "createdAt" = ?`, room, t0)
	require.NoError(t, err)
	require.Equal(t, append(append([]string{}, moved...), ended...), lookupEntries(t, db, room), "the open-rooms entry did not come back with the room open")

	// A version whose time is rewritten in place keeps its entries, at the new time.
	t0b := t0.Add(time.Minute)
	_, err = db.ExecContext(ctx, `UPDATE "MemoryNodes" SET "createdAt" = ? WHERE id = ? AND "createdAt" = ?`, t0b, room, t0)
	require.NoError(t, err)
	shifted := []string{
		"22|g-" + sfx + "|" + stamp(t0b), "24|h-" + sfx + "|" + stamp(t0b), "28|" + key + "|" + stamp(t0b),
		"30|" + other + "|" + stamp(t0b), "31|" + other + "|" + stamp(t0b),
	}
	require.Equal(t, append(append([]string{}, shifted...), ended...), lookupEntries(t, db, room), "a version moved in time left its entries at the old time")

	_, err = db.ExecContext(ctx, `DELETE FROM "MemoryNodes" WHERE id = ? AND "createdAt" = ?`, room, t1)
	require.NoError(t, err)
	require.Equal(t, shifted, lookupEntries(t, db, room), "a deleted version takes its entries with it")

	// A concept no key serves gets no entry, whatever fields it carries.
	todo := "v1:todos:todo:lt-" + sfx
	insertLookupVersion(t, db, todo, "v1:todos:todo", t0, marker, map[string]any{"keyId": key, "mediaServerId": server, "title": "x"})
	require.Empty(t, lookupEntries(t, db, todo))

	// A session that switches triggers off writes a version and no entry. Only
	// a privileged session can, nothing in the product does it for a keyed
	// concept, and it is what the job's daily check exists to repair.
	conn, err := db.Conn(ctx)
	require.NoError(t, err)
	defer conn.Close()
	var superuser bool
	require.NoError(t, conn.QueryRowContext(ctx, `SELECT rolsuper FROM pg_roles WHERE rolname = current_user`).Scan(&superuser))
	if superuser {
		quiet := "v1:calls:room:lt-quiet-" + sfx
		_, err = conn.ExecContext(ctx, `SET session_replication_role = replica`)
		require.NoError(t, err)
		_, err = conn.NewInsert().Model(&memorynodes.MemoryNode{ID: quiet, Concept: "v1:calls:room", CreatedAt: t0, CreatedBy: marker,
			Payload: json.RawMessage(`{"keyId":"` + key + `","status":"open"}`)}).Exec(ctx)
		require.NoError(t, err)
		_, err = conn.ExecContext(ctx, `SET session_replication_role = DEFAULT`)
		require.NoError(t, err)
		require.Empty(t, lookupEntries(t, db, quiet), "a session with triggers off wrote entries: the daily check's reason to exist is gone, and so is this note")
	}
}

// allLookupKeysReady is the state of a node that has read the switch as on,
// with every key complete.
func allLookupKeysReady() *memorynodes.LookupTableState {
	ready := map[int16]bool{}
	for _, k := range memorynodes.LookupKeys {
		ready[k.Key] = true
	}
	return &memorynodes.LookupTableState{Reads: true, Ready: ready, AllReady: true}
}

// lookupTermSQL renders a lookup read's own conjuncts as the raw filter spells
// them: the field and each condition its key carries.
func lookupTermSQL(field, value string, partial []payloadEquality) string {
	terms := []string{fmt.Sprintf("payload.%s==%s", field, langparser.QuoteString(value))}
	for _, e := range partial {
		if e.field != field {
			terms = append(terms, fmt.Sprintf("payload.%s==%s", e.field, langparser.QuoteString(e.value)))
		}
	}
	return strings.Join(terms, " && ")
}

// EVERY TABLE-BACKED LOOKUP ANSWERS FROM THE TABLE EXACTLY AS FROM ITS INDEX.
// For every key: two rows carrying the value X (one of which later moves to Y),
// one carrying X on a version the key's condition excludes, and one lacking the
// field. The read is made three ways -- the concept-wide collapse no lookup
// narrows, through the index, through the table -- latest and as of the moment
// between the versions, and the three must agree, with the table read actually
// reading memory_lookup. The rows are written through a second connection pool:
// the entries are the version's own transaction's, so another pool reads them
// straight after the commit, as another replica would.
func TestLookupsReadTheTableOnceTheSwitchIsOn(t *testing.T) {
	eng, db, _ := sharedReadMergeEngine(t)
	writer := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dbtest.DSN()))), pgdialect.New())
	t.Cleanup(func() { _ = writer.Close() })
	hook := &latestPlanCapture{}
	db.AddQueryHook(hook)
	sfx := uniqueSuffix("lookup-reads")
	marker := "lookup-reads:" + sfx
	t.Cleanup(func() { removeLookupVersions(db, marker) })
	t.Cleanup(func() { eng.SetLookupTableState(nil) })
	// The cluster, with internal origin: half these concepts are
	// @serverWritten, which no client reads outside their builtins.
	reader := auth.ContextWithInternalOrigin(clusterOwnerCtx("u-lookup-reads"))
	ctx := context.Background()
	t0 := time.Date(2026, 4, 2, 9, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Hour)
	between := t0.Add(30 * time.Minute)

	// read makes one read the way the engine makes it, latest or as of a
	// moment, and returns the ids under prefix it answered and the scans it
	// issued. noLookups takes every lookup away: the concept-wide collapse, the
	// reference both lookup places must agree with. scope is the Work
	// destination the reader acts in, "" for MemQL OS.
	read := func(t *testing.T, scope, query, prefix string, asOf *time.Time, state *memorynodes.LookupTableState, noLookups bool) ([]string, []string) {
		t.Helper()
		reader := reader
		if scope != "" {
			reader = withWorkScope(t, reader, scope)
		}
		eng.SetLookupTableState(state)
		if noLookups {
			saved := payloadLookups
			payloadLookups = nil
			defer func() { payloadLookups = saved }()
		}
		hook.mu.Lock()
		hook.queries = nil
		hook.mu.Unlock()
		capture := context.WithValue(ContextWithFreshRead(reader), latestPlanCaptureKey{}, true)
		var ids []string
		if asOf == nil {
			result, err := eng.Execute(capture, query)
			require.NoError(t, err)
			ids = pageIDs(t, result)
		} else {
			plan, err := eng.parseWithFunctions(query, nil, nil, false)
			require.NoError(t, err)
			filter, ok := eng.tryCompileCombinedFilter(capture, plan.Root, "")
			require.True(t, ok, "the read compiles to one filter: %s", query)
			nodes, err := eng.executeCombinedFilterQuery(capture, plan.Root, filter, asOf, 100, nil)
			require.NoError(t, err)
			for _, n := range nodes {
				ids = append(ids, n.ID)
			}
		}
		var mine []string
		for _, id := range ids {
			if strings.HasPrefix(id, prefix) {
				mine = append(mine, id)
			}
		}
		sort.Strings(mine)
		hook.mu.Lock()
		defer hook.mu.Unlock()
		return mine, append([]string(nil), hook.queries...)
	}

	tested := 0
	for _, lookup := range payloadLookups {
		for _, concept := range lookup.concepts {
			key, keyed := memorynodes.LookupKeyFor(concept, lookup.field, lookupEqualities(lookup.partial))
			if !keyed {
				continue
			}
			tested++
			t.Run(fmt.Sprintf("key %d %s.%s", key, concept, lookup.field), func(t *testing.T) {
				canonical := func(v string) string {
					if c, ok := eng.canonicalizeRelationshipFieldValue(ctx, concept, lookup.field, v); ok {
						if s, isString := c.(string); isString {
							return s
						}
					}
					return v
				}
				x, y := canonical("lx-"+sfx), canonical("ly-"+sfx)
				meets := map[string]any{}
				var fails map[string]any
				for _, e := range lookup.partial {
					meets[e.field] = e.value
					fails = map[string]any{e.field: "not-" + e.value}
				}
				if v, ok := meets[lookup.field]; ok {
					// The key's condition is on its own field (failed
					// deliveries, the revision runs): its one value is X.
					x = v.(string)
					y = ""
				}
				fields := func(value string, extra map[string]any) map[string]any {
					p := map[string]any{}
					for f, v := range meets {
						p[f] = v
					}
					for f, v := range extra {
						p[f] = v
					}
					if value != "" {
						p[lookup.field] = value
					} else if _, own := meets[lookup.field]; own {
						p[lookup.field] = "moved-" + sfx
					}
					return p
				}
				base := fmt.Sprintf("%s:lt%d-", concept, key) + sfx
				moved, stays, excluded, lacking := base+"-moved", base+"-stays", base+"-excluded", base+"-lacking"
				insertLookupVersion(t, writer, moved, concept, t0, marker, fields(x, nil))
				insertLookupVersion(t, writer, moved, concept, t1, marker, fields(y, nil))
				insertLookupVersion(t, writer, stays, concept, t0, marker, fields(x, nil))
				if fails != nil && meets[lookup.field] == nil {
					insertLookupVersion(t, writer, excluded, concept, t0, marker, fields(x, fails))
				}
				lack := fields("", nil)
				delete(lack, lookup.field)
				insertLookupVersion(t, writer, lacking, concept, t0, marker, lack)

				query := fmt.Sprintf("concept==%s && %%s", concept)
				if lookup.coarse {
					// A newest-first read the coarse term (a run's owner)
					// decides is walked through the owner walk index, which
					// stays (latestScanWalk). A second term the walk cannot
					// decide sends it to the lookup, the read this checks.
					query += " && payload.goalId != " + langparser.QuoteString("never-"+sfx)
				}
				cases := []struct {
					value string
					asOf  *time.Time
					want  []string
				}{{x, nil, []string{stays}}, {x, &between, []string{moved, stays}}}
				if y != "" {
					cases = append(cases, struct {
						value string
						asOf  *time.Time
						want  []string
					}{y, nil, []string{moved}})
				}
				for _, c := range cases {
					q := fmt.Sprintf(query, lookupTermSQL(lookup.field, c.value, lookup.partial))
					want := append([]string(nil), c.want...)
					sort.Strings(want)
					// A Work destination is read by a session in it: the
					// destination cut and the row gate admit only that
					// destination's rows (work_scope.go), so from anywhere
					// else the read finds none, whatever the lookup.
					scope := ""
					if workScopedConcept(concept) && lookup.field == "workScope" {
						scope = c.value
					}
					reference, _ := read(t, scope, q, base, c.asOf, nil, true)
					require.Equal(t, want, reference, "the concept-wide collapse, the reference: %s (asOf %v)", q, c.asOf)
					throughIndex, scans := read(t, scope, q, base, c.asOf, nil, false)
					require.Equal(t, want, throughIndex, "through the index: %s (asOf %v)", q, c.asOf)
					require.NotEmpty(t, scans)
					require.NotContains(t, scans[0], "memory_lookup", "before the switch a lookup reads its index: %s", q)
					throughTable, scans := read(t, scope, q, base, c.asOf, allLookupKeysReady(), false)
					require.Equal(t, want, throughTable, "through the table: %s (asOf %v)", q, c.asOf)
					require.NotEmpty(t, scans)
					require.Contains(t, scans[0], fmt.Sprintf("FROM memory_lookup WHERE (key = %d)", key), "with the switch on the lookup reads its key: %s", q)
					require.NotContains(t, scans[0], "(payload->>", "with the switch on no lookup reads an index: %s", q)
				}
			})
		}
	}
	require.Equal(t, len(memorynodes.LookupKeys), tested, "every key was read through")

	// TWO KEYS OF ONE CONCEPT, INTERSECTED: a room by its key and its guest. The
	// table intersects the two ranges across all versions, a superset the
	// latest-version read narrows, so a room whose newest version kept the key
	// but changed the guest is answered only as of a moment before.
	t.Run("two keys of one concept, intersected", func(t *testing.T) {
		const concept = "v1:calls:room"
		canonical := func(field, v string) string {
			if c, ok := eng.canonicalizeRelationshipFieldValue(ctx, concept, field, v); ok {
				if s, isString := c.(string); isString {
					return s
				}
			}
			return v
		}
		k, otherK := canonical("keyId", "ik-"+sfx), canonical("keyId", "ik2-"+sfx)
		g, otherG := "ig-"+sfx, "ig2-"+sfx
		base := concept + ":isect-" + sfx
		both, keyOnly, guestOnly, moved := base+"-both", base+"-key", base+"-guest", base+"-moved"
		room := func(key, guest string) map[string]any {
			return map[string]any{"keyId": key, "guestDigest": guest, "status": "open"}
		}
		insertLookupVersion(t, writer, both, concept, t0, marker, room(k, g))
		insertLookupVersion(t, writer, keyOnly, concept, t0, marker, room(k, otherG))
		insertLookupVersion(t, writer, guestOnly, concept, t0, marker, room(otherK, g))
		insertLookupVersion(t, writer, moved, concept, t0, marker, room(k, g))
		insertLookupVersion(t, writer, moved, concept, t1, marker, room(k, otherG))
		q := fmt.Sprintf("concept==%s && %s && %s", concept, lookupTermSQL("keyId", k, nil), lookupTermSQL("guestDigest", g, nil))
		for _, c := range []struct {
			asOf *time.Time
			want []string
		}{{nil, []string{both}}, {&between, []string{both, moved}}} {
			want := append([]string(nil), c.want...)
			sort.Strings(want)
			reference, _ := read(t, "", q, base, c.asOf, nil, true)
			require.Equal(t, want, reference, "the concept-wide collapse, the reference (asOf %v)", c.asOf)
			throughIndex, _ := read(t, "", q, base, c.asOf, nil, false)
			require.Equal(t, want, throughIndex, "through the indexes (asOf %v)", c.asOf)
			throughTable, scans := read(t, "", q, base, c.asOf, allLookupKeysReady(), false)
			require.Equal(t, want, throughTable, "through the table (asOf %v)", c.asOf)
			require.NotEmpty(t, scans)
			require.Contains(t, scans[0], "INTERSECT", "two keys of the finest grain are read as one intersection")
		}
	})
}

// A KEY BEING REFILLED IS READ NOWHERE ONCE THE SWITCH IS ON. Its index may be
// gone, and the index form without its index reads every version's payload, so
// the read enumerates the whole concept: slower, and the same rows.
func TestALookupWhoseKeyIsNotReadyReadsTheWholeConcept(t *testing.T) {
	eng, db, _ := sharedReadMergeEngine(t)
	hook := &latestPlanCapture{}
	db.AddQueryHook(hook)
	sfx := uniqueSuffix("lookup-refill")
	marker := "lookup-refill:" + sfx
	t.Cleanup(func() { removeLookupVersions(db, marker) })
	t.Cleanup(func() { eng.SetLookupTableState(nil) })
	digest := "d-" + sfx
	recipient := "v1:campaigns:recipient:lt-" + sfx
	insertLookupVersion(t, db, recipient, "v1:campaigns:recipient", time.Date(2026, 4, 3, 0, 0, 0, 0, time.UTC), marker,
		map[string]any{"emailDigest": digest, "audienceId": "v1:campaigns:audience:a-" + sfx, "subscriptionStatus": "subscribed"})
	state := allLookupKeysReady()
	state.Ready[8] = false
	state.AllReady = false
	eng.SetLookupTableState(state)
	result, scans := capturedScans(t, eng, hook, clusterOwnerCtx("u-lookup-refill"),
		`concept==v1:campaigns:recipient && payload.emailDigest==`+langparser.QuoteString(digest))
	require.Equal(t, []string{recipient}, pageIDs(t, result))
	require.NotEmpty(t, scans)
	require.NotContains(t, scans[0], "memory_lookup", "a key that is not ready must not be read")
	require.NotContains(t, scans[0], "(payload->>'emailDigest')", "with the switch on, a lookup must not read an index that may be gone")
}

// THE BUILD GATE: "MemoryNodes" CARRIES ONLY THE REVIEWED INDEXES.
//
// Every index of the hypertable is copied to every chunk and planned by every
// read of it, whatever the read is for. On 2026-11-29 production's database was
// saturated by exactly that: 45 indexes times 14 chunks, 29 of them single-field
// lookups added one feature at a time. The 13 reviewed indexes are what the
// table keeps once the lookup job has dropped the 27 lookups the lookup table
// replaced and the five nothing needed (component/database/memory-nodes
// lookup_table.go); those 32 are still built by their old migrations on a new
// database, which is why they are allowed here. So one of them re-added under
// its old name passes this gate; the job drops it again wherever it appears,
// and component/database's TestTheLookupJobFillsChecksMovesReadsAndDrops holds
// that end state, exactly the 13, after the job has run.
func TestMemoryNodesCarriesOnlyTheReviewedIndexes(t *testing.T) {
	_, db, _ := sharedReadMergeEngine(t)
	rows, err := db.QueryContext(context.Background(), `SELECT ic.relname, pg_get_indexdef(i.indexrelid)
	  FROM pg_index i JOIN pg_class ic ON ic.oid = i.indexrelid
	 WHERE i.indrelid = 'public."MemoryNodes"'::regclass ORDER BY 1`)
	require.NoError(t, err)
	defer rows.Close()
	allowed := map[string]string{}
	for _, name := range memorynodes.ReviewedMemoryNodesIndexes {
		allowed[name] = "reviewed"
	}
	for _, name := range append(append([]string(nil), memorynodes.LookupTableRetiredIndexes...), memorynodes.UnneededMemoryNodesIndexes...) {
		allowed[name] = "dropped by the lookup job"
	}
	present := map[string]bool{}
	for rows.Next() {
		var name, definition string
		require.NoError(t, rows.Scan(&name, &definition))
		present[name] = true
		if allowed[name] == "" {
			t.Errorf("\"MemoryNodes\" has an index the reviewed set does not name: %s\n"+
				"Every index of the hypertable is copied to every chunk and planned by every read, which is what saturated production's database on 2026-11-29. "+
				"A feature that needs to find rows by a payload field adds a key to the lookup table instead: memorynodes.LookupKeys "+
				"(component/database/memory-nodes/lookup_table.go) and a migration inserting its row into memory_lookup_keys. "+
				"An index every read needs is a design change: add it to memorynodes.ReviewedMemoryNodesIndexes with its evidence.", definition)
		}
	}
	require.NoError(t, rows.Err())
	for _, name := range memorynodes.ReviewedMemoryNodesIndexes {
		require.True(t, present[name], "reviewed index %s is missing from \"MemoryNodes\"", name)
	}
}
