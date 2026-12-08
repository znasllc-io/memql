package memql

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"regexp"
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
)

// THE OWNER WHO OWNS EVERY RUN (2026-10-29). Production's cluster owner owns
// every pipeline run, and every pipeline run is a v1:work:run that writes a
// new version at each step boundary, so the owner lookup range IS the run
// history. workRunsForGoal ANDed its unindexed goalId term into that range and
// read every historical payload before returning two rows, until the request
// pool cancelled it at eight seconds (SQLSTATE 57014). The owner's feeds and
// the selective reads beside them cost that history too.
//
// The fixture is that shape at small scale: one owner owns 1,208 runs, 1,199
// of them of eight TOASTed versions each, and the rows a read must return are
// a page or a handful. A bound that holds here holds because the read no
// longer depends on the history, not because the history is small: before the
// fix every read below touched every version (27,000 to 39,000 buffers).
func TestWorkRunReadsDoNotScanTheOwnersHistory(t *testing.T) {
	db, eng, hook := runHistoryFixture(t)
	reader := clusterOwnerCtx(runHistoryOwner)

	t.Run("goal read enumerates the goal, not the owner", func(t *testing.T) {
		const query = `query workRunsForGoal(goalId: "v1:work:goal:target")`
		result, scans := capturedScans(t, eng, hook, reader, query)
		require.NotEmpty(t, scans)
		lookup := lookupSubquery(t, scans[0])
		require.Contains(t, lookup, `(payload->>'goalId')`, "the goal's own lookup index must start the read")
		require.NotContains(t, lookup, `(payload->>'ownerUserId')`,
			"the owner term must not ride beside the goal term: PostgreSQL ignores the statistics of partial "+
				"expression indexes, estimates both at the default selectivity and can pick the owner index, "+
				"which is the whole history")
		require.Equal(t, []string{"v1:work:run:target-new", "v1:work:run:target-old"}, pageIDs(t, result),
			"the goal's runs, newest first; a run that left the goal and a stranger's run are not returned")
		requireCollapsedAgrees(t, eng, hook, reader, query, result)
		requireBuffersBelow(t, db, scans[0], 2000, "one goal's runs must not cost the owner's history")
	})

	t.Run("the owner's feed walks to its page", func(t *testing.T) {
		const query = `query workRunSummariesForOwner()`
		seen := map[string]bool{}
		cursor := ""
		for page := 1; ; page++ {
			pageCtx := ContextWithCursor(reader, cursor)
			result, scans := capturedScans(t, eng, hook, pageCtx, query)
			require.NotEmpty(t, scans)
			require.Contains(t, scans[0], "AS later", "an owner-only feed must walk newest first")
			ids := pageIDs(t, result)
			require.LessOrEqual(t, len(ids), 50)
			for _, id := range ids {
				require.False(t, seen[id], "run %s was returned twice across pages", id)
				seen[id] = true
			}
			if page <= 2 || page == 12 {
				requireCollapsedAgrees(t, eng, hook, pageCtx, query, result)
				requireBuffersBelow(t, db, scans[0], 6000, fmt.Sprintf("page %d must cost the page, not the owner's history", page))
				requireNoSort(t, db, scans[0])
				requireWalkKeepsItsPlan(t, db, scans[0])
			}
			next := result.GetMeta().Cursor
			if next == "" {
				break
			}
			require.NotEqual(t, cursor, next, "a nonterminal page must advance")
			cursor = next
		}
		require.Len(t, seen, 1208, "every run the owner owns now, each once: none of the stranger's, and the "+
			"run the owner gave away is gone")
	})

	t.Run("the owner's runs at the default window walk too", func(t *testing.T) {
		const query = `query workRunsForOwner()`
		result, scans := capturedScans(t, eng, hook, reader, query)
		require.NotEmpty(t, scans)
		require.Contains(t, scans[0], "AS later")
		requireCollapsedAgrees(t, eng, hook, reader, query, result)
	})

	// Work is kept apart by destination, and the walk is where the feed's
	// page is cut, so the destination is decided inside it. The owner has 130
	// runs in one deployable, spread through the same ten days as the MemQL OS
	// history: the feed above did not count them, and a session for the
	// deployable reads them and nothing else, a full page at a time.
	t.Run("a deployable's feed holds its own runs, newest first", func(t *testing.T) {
		const query = `query workRunSummariesForOwner()`
		access, ok := auth.AccessFromContext(reader)
		require.True(t, ok)
		scoped := *access
		scoped.WorkScope = runHistoryDeployable
		deployable := auth.ContextWithAccessAsGiven(reader, &scoped)
		var feed []string
		cursor := ""
		for page := 1; ; page++ {
			pageCtx := ContextWithCursor(deployable, cursor)
			result, scans := capturedScans(t, eng, hook, pageCtx, query)
			require.NotEmpty(t, scans)
			require.Contains(t, scans[0], "AS later", "a deployable's feed must walk newest first too")
			ids := pageIDs(t, result)
			feed = append(feed, ids...)
			requireCollapsedAgrees(t, eng, hook, pageCtx, query, result)
			requireNoSort(t, db, scans[0])
			requireWalkKeepsItsPlan(t, db, scans[0])
			if page == 1 {
				// What a page costs a person whose history is mostly in another
				// destination: the walk passes those versions to reach its own
				// (nine MemQL OS runs for each of the deployable's, here).
				requireBuffersBelow(t, db, scans[0], 27000, "a deployable's page must not cost the owner's whole history")
			}
			next := result.GetMeta().Cursor
			if next == "" {
				break
			}
			require.Len(t, ids, 50, "page %d came back short with rows still to come", page)
			require.NotEqual(t, cursor, next, "a nonterminal page must advance")
			cursor = next
		}
		require.Equal(t, runHistoryDeployableFeed(), feed, "the deployable's runs, each once, newest first, and none of MemQL OS's")
	})

	// A DEPLOYABLE'S FEED READS ITS DESTINATION ONCE THE KEY IS READY
	// (2026-12-08). The walk above passes every MemQL OS version newer than the
	// page it fills, so a destination where the owner has few runs costs the
	// owner's whole history: an installed deployable's page on production read
	// a cluster owner's run history every twenty seconds and hit the
	// eight-second statement timeout. Past the cluster's switch, with the
	// destination's key ready, the feed starts from the destination's own
	// versions instead (scanDrivers).
	t.Run("a deployable's feed reads its destination's runs once the key is ready", func(t *testing.T) {
		eng.SetLookupTableState(allLookupKeysReady())
		t.Cleanup(func() { eng.SetLookupTableState(nil) })
		key, ok := memorynodes.LookupKeyFor("v1:work:run", "workScope", nil)
		require.True(t, ok, "a run's destination must be a key of the lookup table")
		const query = `query workRunSummariesForOwner()`
		deployable := withWorkScope(t, reader, runHistoryDeployable)
		var feed []string
		cursor := ""
		for page := 1; ; page++ {
			pageCtx := ContextWithCursor(deployable, cursor)
			result, scans := capturedScans(t, eng, hook, pageCtx, query)
			require.NotEmpty(t, scans)
			require.NotContains(t, scans[0], "AS later", "the feed must not walk the owner's versions in every destination")
			require.Contains(t, scans[0], fmt.Sprintf(`FROM memory_lookup WHERE (key = %d) AND (value = '%s')`, key, runHistoryDeployable),
				"the destination's own versions must start the read")
			ids := pageIDs(t, result)
			feed = append(feed, ids...)
			requireCollapsedAgrees(t, eng, hook, pageCtx, query, result)
			if page == 1 {
				requireBuffersBelow(t, db, scans[0], 6000, "a deployable's page must cost the destination's runs, not the owner's history")
			}
			next := result.GetMeta().Cursor
			if next == "" {
				break
			}
			require.Len(t, ids, 50, "page %d came back short with rows still to come", page)
			require.NotEqual(t, cursor, next, "a nonterminal page must advance")
			cursor = next
		}
		require.Equal(t, runHistoryDeployableFeed(), feed, "the deployable's runs, each once, newest first, and none of MemQL OS's")
	})

	// Production's case on 2026-12-08: a destination where the owner has no
	// run at all. The walk passes every version of the owner's history and
	// keeps none; the destination's key answers with no candidate.
	t.Run("a destination with none of the owner's runs answers from its key", func(t *testing.T) {
		const query = `query workRunSummariesForOwner()`
		empty := withWorkScope(t, reader, "site:empty:production")
		_, walked := capturedScans(t, eng, hook, empty, query)
		require.NotEmpty(t, walked)
		require.Contains(t, walked[0], "AS later", "before the switch the feed walks, as it did")
		requireBuffersBelow(t, db, walked[0], 1e9, "the walk, through a destination with no runs")

		eng.SetLookupTableState(allLookupKeysReady())
		t.Cleanup(func() { eng.SetLookupTableState(nil) })
		result, scans := capturedScans(t, eng, hook, empty, query)
		require.Empty(t, pageIDs(t, result))
		require.Empty(t, result.GetMeta().Cursor)
		require.NotEmpty(t, scans)
		require.NotContains(t, scans[0], "AS later")
		requireBuffersBelow(t, db, scans[0], 100, "a destination with no runs costs one probe of its key")
	})

	t.Run("the corpus reads one signature's succeeded runs", func(t *testing.T) {
		const query = `query workRunsForOwnerGoalSignature(goalSignature: "sig-target")`
		result, scans := capturedScans(t, eng, hook, reader, query)
		require.NotEmpty(t, scans)
		lookup := lookupSubquery(t, scans[0])
		require.Contains(t, lookup, `((payload->>'goalSignature') = 'sig-target')`)
		require.Contains(t, lookup, `((payload->>'status') = 'succeeded')`, "the partial index's own condition, so the planner can use it")
		require.NotContains(t, lookup, `(payload->>'ownerUserId')`)
		require.Equal(t, []string{"v1:work:run:sig-new", "v1:work:run:sig-old"}, pageIDs(t, result))
		requireCollapsedAgrees(t, eng, hook, reader, query, result)
		requireBuffersBelow(t, db, scans[0], 2000, "one signature's runs must not cost the owner's history")
	})

	t.Run("a document's revisions read one automation's runs", func(t *testing.T) {
		const query = `query workDocumentRevisionRequests(artifactId: "doc-target")`
		result, scans := capturedScans(t, eng, hook, reader, query)
		require.NotEmpty(t, scans)
		lookup := lookupSubquery(t, scans[0])
		require.Contains(t, lookup, `((payload->>'automationName') = 'reviseLibraryDocument')`)
		require.NotContains(t, lookup, `(payload->>'ownerUserId')`)
		require.Equal(t, []string{"v1:work:run:rev-new", "v1:work:run:rev-old"}, pageIDs(t, result),
			"the owner's revisions of this document, by admission; another document's and a stranger's are not returned")
		requireCollapsedAgrees(t, eng, hook, reader, query, result)
		requireBuffersBelow(t, db, scans[0], 2000, "one document's revisions must not cost the owner's history")
	})

	t.Run("an unindexed term is decided on the latest version, never per version", func(t *testing.T) {
		const query = `query workSignedRunsForOwner()`
		result, scans := capturedScans(t, eng, hook, reader, query)
		require.NotEmpty(t, scans)
		require.NotContains(t, scans[0], "AS later", "a status can reject what a walk finds, so this read stays on the lookup")
		lookup := lookupSubquery(t, scans[0])
		require.Contains(t, lookup, `(payload->>'ownerUserId')`, "the owner index is the only one serving this read")
		require.NotContains(t, lookup, `(payload->>'status')`, "an unindexed term read in the lookup reads every version's payload")
		requireCollapsedAgrees(t, eng, hook, reader, query, result)

		var raw []byte
		require.NoError(t, db.QueryRowContext(context.Background(), `EXPLAIN (ANALYZE,BUFFERS,FORMAT JSON) `+scans[0]).Scan(&raw))
		var plans []map[string]any
		require.NoError(t, json.Unmarshal(raw, &plans))
		ownerScans := 0
		var inspect func(map[string]any)
		inspect = func(node map[string]any) {
			if condition, _ := node["Index Cond"].(string); strings.Contains(condition, "ownerUserId") {
				ownerScans++
				filter, _ := node["Filter"].(string)
				require.NotContains(t, filter, "payload", "the owner range must be enumerated without reading a payload: %s", raw)
			}
			children, _ := node["Plans"].([]any)
			for _, child := range children {
				inspect(child.(map[string]any))
			}
		}
		inspect(plans[0]["Plan"].(map[string]any))
		require.Positive(t, ownerScans, "the read must enumerate through the owner index: %s", raw)
	})
}

const runHistoryOwner = "v1:identity:user:history-owner"

// The owner's runs in one deployable. Work there is kept apart from MemQL OS
// (work_scope.go), so no read above may count one of them.
const (
	runHistoryDeployable     = "site:canvas:production"
	runHistoryDeployableRuns = 130
)

// runHistoryDeployableFeed is the deployable's feed: its runs, newest first.
func runHistoryDeployableFeed() []string {
	want := make([]string, 0, runHistoryDeployableRuns)
	for n := runHistoryDeployableRuns; n >= 1; n-- {
		want = append(want, fmt.Sprintf("v1:work:run:canvas-%d", n))
	}
	return want
}

// withWorkScope is ctx's actor acting in destination.
func withWorkScope(t *testing.T, ctx context.Context, destination string) context.Context {
	t.Helper()
	access, ok := auth.AccessFromContext(ctx)
	require.True(t, ok)
	scoped := *access
	scoped.WorkScope = destination
	return auth.ContextWithAccessAsGiven(ctx, &scoped)
}

// runHistoryFixture builds the production shape in an isolated schema: 1,200
// runs of one owner, eight versions each (seven running, then succeeded), each
// version carrying an incompressible 3 KB spine so its payload lives out of
// line in TOAST as a real run row's does. Every run has its own goal; 40
// signatures recur across them. The rows the reads must return or refuse are
// written after the history, version by version.
//
// The history spreads over ten chunks and the session plans with production's
// settings, because a plan decided here is otherwise not production's. On the
// timescaledb-ha default of random_page_cost 1.1, and on the three chunks this
// fixture used to have, the planner walked the owner's index. Production, at 4,
// read the owner's whole range and sorted it, and the buffers this test measured
// never happened there.
func runHistoryFixture(t *testing.T) (*bun.DB, *MemQLEngine, *latestPlanCapture) {
	t.Helper()
	ctx := context.Background()
	admin := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dbtest.DSN()))), pgdialect.New())
	t.Cleanup(func() { _ = admin.Close() })
	if err := admin.PingContext(ctx); err != nil {
		dbtest.Unreachable(t, "work run history reads", dbtest.DSN(), err)
	}
	var timescale bool
	require.NoError(t, admin.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_extension WHERE extname='timescaledb')`).Scan(&timescale))
	if !timescale {
		t.Skip("requires TimescaleDB chunk planner")
	}
	schema := fmt.Sprintf("runhistory_%d", time.Now().UnixNano())
	_, err := admin.ExecContext(ctx, `CREATE SCHEMA `+schema)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = admin.ExecContext(ctx, `DROP SCHEMA `+schema+` CASCADE`) })
	db := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dbtest.DSN()),
		pgdriver.WithConnParams(map[string]any{"search_path": schema,
			"random_page_cost": "4", "effective_cache_size": "3GB", "work_mem": "8MB"}))), pgdialect.New())
	t.Cleanup(func() { _ = db.Close() })
	for _, stmt := range []string{
		`CREATE TABLE "MemoryNodes" (LIKE public."MemoryNodes" INCLUDING ALL)`,
		`CREATE TABLE memory_liveness (LIKE public.memory_liveness INCLUDING ALL)`,
		`SELECT public.create_hypertable('"MemoryNodes"','createdAt',chunk_time_interval=>interval '1 day')`,
		`INSERT INTO "MemoryNodes" (id,concept,"createdAt","createdBy",schema,payload)
         SELECT 'v1:work:run:history-'||n,'v1:work:run',TIMESTAMPTZ '2026-01-01'+n*interval '12 minutes'+v*interval '10 seconds','fixture','{}',
           jsonb_build_object('ownerUserId','` + runHistoryOwner + `','goalId','v1:work:goal:history-'||n,
             'goalSignature','sig-history-'||(n%40),'automationName','pipeline','mode','live',
             'status',CASE WHEN v<7 THEN 'running' ELSE 'succeeded' END,
             'spine',jsonb_build_object('closure',(SELECT string_agg(md5(n||'-'||v||'-'||g),'') FROM generate_series(1,96) g)))
         FROM generate_series(1,1200) n CROSS JOIN generate_series(0,7) v`,
	} {
		_, err := db.ExecContext(ctx, stmt)
		require.NoError(t, err)
	}
	const stranger = "v1:identity:user:history-stranger"
	start := time.Date(2026, 1, 11, 12, 0, 0, 0, time.UTC)
	var nodes []memorynodes.MemoryNode
	add := func(id string, at time.Duration, fields map[string]any) {
		if fields["automationName"] == nil {
			fields["automationName"] = "pipeline"
		}
		fields["mode"] = "live"
		payload, err := json.Marshal(fields)
		require.NoError(t, err)
		nodes = append(nodes, memorynodes.MemoryNode{ID: "v1:work:run:" + id, Concept: "v1:work:run",
			CreatedAt: start.Add(at), CreatedBy: "fixture", Payload: payload})
	}
	run := func(owner, goal, signature, status string) map[string]any {
		return map[string]any{"ownerUserId": owner, "goalId": goal, "goalSignature": signature, "status": status}
	}
	revision := func(owner, artifact, status string, started time.Duration) map[string]any {
		fields := run(owner, "v1:work:goal:revise-"+artifact, "sig-revise", status)
		fields["automationName"] = "reviseLibraryDocument"
		fields["startedAt"] = start.Add(started).Format(time.RFC3339Nano)
		fields["input"] = map[string]any{"proposal": map[string]any{"artifactId": artifact}}
		return fields
	}
	target := "v1:work:goal:target"
	add("target-old", 0, run(runHistoryOwner, target, "sig-history-1", "running"))
	add("target-old", time.Minute, run(runHistoryOwner, target, "sig-history-1", "succeeded"))
	add("target-new", 2*time.Minute, run(runHistoryOwner, target, "sig-history-1", "running"))
	add("target-new", 3*time.Minute, run(runHistoryOwner, target, "sig-history-1", "running"))
	// Found by the lookup through an old version, refused on its latest one.
	add("target-moved", 0, run(runHistoryOwner, target, "sig-history-1", "running"))
	add("target-moved", 4*time.Minute, run(runHistoryOwner, "v1:work:goal:elsewhere", "sig-history-1", "succeeded"))
	add("target-stranger", time.Minute, run(stranger, target, "sig-history-1", "running"))
	add("sig-old", 0, run(runHistoryOwner, "v1:work:goal:sig-old", "sig-target", "running"))
	add("sig-old", time.Minute, run(runHistoryOwner, "v1:work:goal:sig-old", "sig-target", "succeeded"))
	add("sig-new", 2*time.Minute, run(runHistoryOwner, "v1:work:goal:sig-new", "sig-target", "succeeded"))
	add("sig-running", 3*time.Minute, run(runHistoryOwner, "v1:work:goal:sig-running", "sig-target", "running"))
	add("sig-stranger", 3*time.Minute, run(stranger, "v1:work:goal:sig-stranger", "sig-target", "succeeded"))
	// Admitted in this order, then written again in the other: a revision read
	// orders by admission, not by its latest write.
	add("rev-old", 0, revision(runHistoryOwner, "doc-target", "running", 0))
	add("rev-new", time.Minute, revision(runHistoryOwner, "doc-target", "running", time.Minute))
	add("rev-new", 2*time.Minute, revision(runHistoryOwner, "doc-target", "succeeded", time.Minute))
	add("rev-old", 3*time.Minute, revision(runHistoryOwner, "doc-target", "succeeded", 0))
	add("rev-other-doc", time.Minute, revision(runHistoryOwner, "doc-other", "succeeded", time.Minute))
	add("rev-stranger", time.Minute, revision(stranger, "doc-target", "succeeded", 2*time.Minute))
	// The owner gives one run of the history away: it leaves the owner's feed.
	add("history-7", 5*time.Minute, map[string]any{"ownerUserId": stranger, "goalId": "v1:work:goal:history-7",
		"goalSignature": "sig-history-7", "status": "succeeded"})
	// The owner's runs in a deployable: one between every nine runs of the
	// history, three versions each, every version stamped with the destination
	// as the engine stamps it.
	history := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Sub(start)
	for n := 1; n <= runHistoryDeployableRuns; n++ {
		at := history + time.Duration(n*108+6)*time.Minute
		for v, status := range []string{"running", "running", "succeeded"} {
			fields := run(runHistoryOwner, fmt.Sprintf("v1:work:goal:canvas-%d", n), "sig-canvas", status)
			fields["workScope"] = runHistoryDeployable
			add(fmt.Sprintf("canvas-%d", n), at+time.Duration(v*10)*time.Second, fields)
		}
	}
	// Another person's run in the same deployable, newer than every run of the
	// owner's: the destination's key finds it, and the owner's feed leaves it
	// out, which holds the filter to every id a destination read finds.
	strangerInDeployable := run(stranger, "v1:work:goal:canvas-stranger", "sig-canvas", "succeeded")
	strangerInDeployable["workScope"] = runHistoryDeployable
	add("canvas-stranger", history+time.Duration((runHistoryDeployableRuns+1)*108)*time.Minute, strangerInDeployable)
	_, err = db.NewInsert().Model(&nodes).Exec(ctx)
	require.NoError(t, err)
	// The lookup table's entries for these versions, every key the migrations
	// insert, as the triggers and the job write them: the reads below use them
	// only where a subtest puts the engine past the cluster's switch.
	for _, stmt := range []string{
		`CREATE TABLE memory_lookup (LIKE public.memory_lookup INCLUDING ALL)`,
		`INSERT INTO memory_lookup (key, value, id, created_at)
         SELECT k.key, public.memory_lookup_value(k.field, k.partial, n.payload), n.id, n."createdAt"
           FROM "MemoryNodes" n JOIN public.memory_lookup_keys k ON k.concept = n.concept
          WHERE public.memory_lookup_value(k.field, k.partial, n.payload) IS NOT NULL`,
		`ANALYZE memory_lookup`,
	} {
		_, err = db.ExecContext(ctx, stmt)
		require.NoError(t, err)
	}
	_, err = db.ExecContext(ctx, `VACUUM ANALYZE "MemoryNodes"`)
	require.NoError(t, err)
	_, err = LoadUnifiedConcepts(nil)
	require.NoError(t, err)
	eng, err := New(db)
	require.NoError(t, err)
	require.NoError(t, bootPrivateEngine(eng, memorynodes.DefaultRegistry()))
	hook := &latestPlanCapture{}
	db.AddQueryHook(hook)
	return db, eng, hook
}

// requireCollapsedAgrees holds a read to the concept-wide collapse it took
// before any lookup or walk existed: the same rows, in the same order.
func requireCollapsedAgrees(t *testing.T, eng *MemQLEngine, hook *latestPlanCapture, ctx context.Context, query string, result *ExecuteResult) {
	t.Helper()
	collapsed, _ := collapsedScans(t, eng, hook, ctx, query)
	require.Equal(t, pageIDs(t, collapsed), pageIDs(t, result), "the read must return what the concept-wide read returns")
	require.Equal(t, collapsed.GetMeta().Cursor, result.GetMeta().Cursor, "and continue from the same row")
}

// requireBuffersBelow runs the captured statement under EXPLAIN ANALYZE and
// holds the buffers it touched, hit or read, under bound.
// requireNoSort fails when the plan sorts anywhere. A walk that sorts has read
// everything it was meant to stop short of, whatever a small fixture's buffers
// say: this is the shape production chose for the owner's feed, at 29.6 seconds.
func requireNoSort(t *testing.T, db *bun.DB, scan string) {
	t.Helper()
	var raw []byte
	require.NoError(t, db.QueryRowContext(context.Background(), `EXPLAIN (FORMAT JSON) `+scan).Scan(&raw))
	var plans []map[string]any
	require.NoError(t, json.Unmarshal(raw, &plans))
	var inspect func(map[string]any)
	inspect = func(node map[string]any) {
		require.NotEqual(t, "Sort", node["Node Type"], "the walk must stop at its page, not read the range and sort it: %s", raw)
		children, _ := node["Plans"].([]any)
		for _, child := range children {
			inspect(child.(map[string]any))
		}
	}
	inspect(plans[0]["Plan"].(map[string]any))
}

// requireWalkKeepsItsPlan holds the two things about the walk's plan that a
// condition added to the walk can undo without a small fixture noticing. Each
// has cost production the owner's whole history once (latest_scan_walk.go):
//
//   - A payload is read only for a version the walk keeps. A condition on the
//     payload beside the probe is cheaper than the probe, so it is evaluated
//     first, on every version the walk passes, and each is a read out of line.
//   - The condition does not change what the planner expects of the walk. An
//     equality on a payload expression is estimated at half a percent, and an
//     estimate that low is what made production read the owner's range and
//     sort it rather than walk to a page.
//
// The walk's Work destination condition is the one that exists: it reads the
// payload, so it is asked through a CASE, after the probe has said the version
// is the latest, and a CASE is estimated as the probe alone is.
func requireWalkKeepsItsPlan(t *testing.T, db *bun.DB, scan string) {
	t.Helper()
	bare := walkDestinationCondition.ReplaceAllString(scan, "$1")
	require.NotEqual(t, scan, bare, "the walk must ask the Work destination through a CASE over its probe: %s", scan)
	require.Equal(t, walkEstimate(t, db, bare, false), walkEstimate(t, db, scan, true),
		"asking the destination changed how many rows the planner expects from the walk")
}

// walkDestinationCondition is the walk's destination condition as the captured
// statement spells it, with the probe it wraps as its first group.
var walkDestinationCondition = regexp.MustCompile(
	`(?s)CASE WHEN (NOT EXISTS \(.*?OFFSET 0\)) THEN COALESCE\(w\.payload->>'workScope',''\) = '[^']*' ELSE false END`)

// walkEstimate is the rows the planner expects from the owner's range under
// the walk's own LIMIT. With payloads set it also holds every scan of that
// range to reading a payload only in the branch a kept version takes.
func walkEstimate(t *testing.T, db *bun.DB, scan string, payloads bool) float64 {
	t.Helper()
	var raw []byte
	require.NoError(t, db.QueryRowContext(context.Background(), `EXPLAIN (FORMAT JSON) `+scan).Scan(&raw))
	var plans []map[string]any
	require.NoError(t, json.Unmarshal(raw, &plans))
	ranges := 0
	var walk map[string]any // the deepest Limit above the owner's range
	var inspect func(map[string]any) bool
	inspect = func(node map[string]any) bool {
		holds := false
		if condition, _ := node["Index Cond"].(string); strings.Contains(condition, "ownerUserId") {
			ranges++
			holds = true
			filter, _ := node["Filter"].(string)
			if payload := strings.Index(filter, "payload"); payloads && payload >= 0 {
				// The first mention of the payload comes after the THEN of a
				// CASE: nothing reads it before the probe has answered. (A later
				// page's keyset stands in front of the CASE and reads none.)
				kept := -1
				if asked := strings.Index(filter, "CASE WHEN "); asked >= 0 {
					if then := strings.Index(filter[asked:], " THEN "); then >= 0 {
						kept = asked + then
					}
				}
				require.True(t, kept >= 0 && payload > kept,
					"the walk reads a payload before it knows the version is the latest, so of every version it passes: %s", filter)
			}
		}
		children, _ := node["Plans"].([]any)
		for _, child := range children {
			if inspect(child.(map[string]any)) {
				holds = true
			}
		}
		if holds && walk == nil && node["Node Type"] == "Limit" {
			walk = node
		}
		return holds
	}
	inspect(plans[0]["Plan"].(map[string]any))
	require.Positive(t, ranges, "the read must walk the owner's range: %s", raw)
	require.NotNil(t, walk, "the walk must stop at a LIMIT of its own: %s", raw)
	expected, _ := walk["Plans"].([]any)[0].(map[string]any)["Plan Rows"].(float64)
	require.Positive(t, expected, "no estimate for the walk: %s", raw)
	return expected
}

func requireBuffersBelow(t *testing.T, db *bun.DB, scan string, bound float64, why string) {
	t.Helper()
	var raw []byte
	require.NoError(t, db.QueryRowContext(context.Background(), `EXPLAIN (ANALYZE,BUFFERS,FORMAT JSON) `+scan).Scan(&raw))
	var plans []map[string]any
	require.NoError(t, json.Unmarshal(raw, &plans))
	plan := plans[0]["Plan"].(map[string]any)
	hit, _ := plan["Shared Hit Blocks"].(float64)
	read, _ := plan["Shared Read Blocks"].(float64)
	t.Logf("%s: %.0f buffers", why, hit+read)
	require.Less(t, hit+read, bound, "%s: %s", why, raw)
}

// lookupSubquery is the id enumeration of a lookup read: the DISTINCT scan
// whose WHERE clause decides how many versions the read visits.
func lookupSubquery(t *testing.T, scan string) string {
	t.Helper()
	start := strings.Index(scan, `SELECT DISTINCT "mn"."id"`)
	end := strings.Index(scan, `) AS lookup`)
	require.True(t, start >= 0 && end > start, "the read must enumerate through a lookup: %s", scan)
	return scan[start:end]
}
