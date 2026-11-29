package memql

// latest_scan_point_db_test.go -- a read whose filter pins ONE row id is
// scanned through public.memql_latest_node, and returns exactly what the
// latest-key enumeration returned for it (latest_scan_point.go).
//
// HOW THE TWO PATHS ARE COMPARED. A read spelled `id == X` takes the function;
// the same read spelled `id in [X]` keeps the latest-key enumeration every
// by-id read took before, because a membership is left on that path on
// purpose. So each case reads both spellings, holds both to rows written out
// by hand, and holds each to its own scan statement. Nothing in production is
// switched off to make the comparison.
//
// HOW A SCAN IS RECOGNISED. The engine sends its statements with their values
// inlined, so the statements of one read that name the row id are, in order,
// the scan and then (only when the scan returned a candidate) the true-latest
// recheck in latestMatchingNodes. A read the filter refuses therefore issues
// ONE such statement: that is what shows the refusal happened in SQL, on the
// row the function returned, and not in a later check.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
	"sync"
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

// statementLog collects the statements issued under the context that carries
// it. It rides the context rather than the hook, so one hook per pool serves
// every test and two reads never share a log.
type statementLog struct {
	mu         sync.Mutex
	statements []string
}

type statementLogKey struct{}

type statementLogHook struct{}

func (statementLogHook) BeforeQuery(ctx context.Context, _ *bun.QueryEvent) context.Context {
	return ctx
}

func (statementLogHook) AfterQuery(ctx context.Context, event *bun.QueryEvent) {
	log, _ := ctx.Value(statementLogKey{}).(*statementLog)
	if log == nil || event.Err != nil {
		return
	}
	log.mu.Lock()
	defer log.mu.Unlock()
	log.statements = append(log.statements, event.Query)
}

var statementLogPools sync.Map // *bun.DB -> struct{}

// logStatements installs the statement log's hook on db, once per pool.
func logStatements(db *bun.DB) {
	if _, installed := statementLogPools.LoadOrStore(db, struct{}{}); !installed {
		db.AddQueryHook(statementLogHook{})
	}
}

// readNaming executes query fresh (no result cache on either side of it) and
// returns its result with the statements that name id, in the order issued.
func readNaming(t *testing.T, eng *MemQLEngine, ctx context.Context, id, query string) (*ExecuteResult, []string) {
	t.Helper()
	log := &statementLog{}
	result, err := eng.Execute(context.WithValue(ContextWithFreshRead(ctx), statementLogKey{}, log), query)
	require.NoError(t, err, "read %s", query)
	log.mu.Lock()
	defer log.mu.Unlock()
	var naming []string
	for _, statement := range log.statements {
		if strings.Contains(statement, "'"+id+"'") {
			naming = append(naming, statement)
		}
	}
	return result, naming
}

// requireFunctionScan holds a read's scan to the function: it reads the one id
// through public.memql_latest_node, at asOf when the read has one, and names
// neither row table itself, which is what leaves the statement nothing to plan
// per chunk.
func requireFunctionScan(t *testing.T, statements []string, id, asOf string) {
	t.Helper()
	require.NotEmpty(t, statements, "the read issued no statement naming %s", id)
	scan := statements[0]
	at := "NULL"
	if asOf != "" {
		at = "'" + asOf + "'"
	}
	require.Contains(t, scan, "FROM public.memql_latest_node('"+id+"'::text, "+at+"::timestamptz) AS mn",
		"a read pinned to one row id must scan through the latest-node function")
	require.NotContains(t, scan, `"MemoryNodes"`, "the scan statement itself must name no hypertable")
	require.NotContains(t, scan, "memory_liveness", "the scan statement itself must name no row table")
}

// requireLatestKeyScan holds a read's scan to the latest-key enumeration.
func requireLatestKeyScan(t *testing.T, statements []string) {
	t.Helper()
	require.NotEmpty(t, statements, "the read issued no statement naming its id")
	require.Contains(t, statements[0], "latest_keys", "this read must keep the latest-key enumeration")
	require.NotContains(t, statements[0], "memql_latest_node", "this read must not scan through the latest-node function")
}

// versionsRead renders the rows a raw read returned as "<id>@<createdAt>
// <payload>", sorted, so a case can state what it expects in full.
func versionsRead(t *testing.T, result *ExecuteResult) []string {
	t.Helper()
	require.NotNil(t, result)
	rows := []string{}
	if result.Bundle == nil {
		return rows
	}
	for _, node := range result.Bundle.Nodes {
		payload, err := json.Marshal(node.GetPayload().AsMap())
		require.NoError(t, err)
		rows = append(rows, fmt.Sprintf("%s@%s %s", node.GetId(), node.GetCreatedAt().AsTime().UTC().Format(time.RFC3339), payload))
	}
	sort.Strings(rows)
	return rows
}

// seedVersion writes one version of a row into table ("MemoryNodes" or
// memory_liveness) at a fixed instant, past the mutation path: these tests are
// about what a READ returns for versions laid out by hand.
func seedVersion(t *testing.T, db *bun.DB, table, id, concept string, at time.Time, marker, payload string) {
	t.Helper()
	_, err := db.ExecContext(context.Background(),
		`INSERT INTO ? (id,concept,"createdAt","createdBy",payload,schema) VALUES (?,?,?,?,?::jsonb,'{}')`,
		bun.Ident(table), id, concept, at.UTC(), marker, payload)
	require.NoError(t, err, "seed %s@%s into %s", id, at, table)
}

// removeSeeded deletes what a test seeded under marker, observations first.
func removeSeeded(t *testing.T, db *bun.DB, marker string) {
	t.Helper()
	t.Cleanup(func() {
		_, _ = db.ExecContext(context.Background(), `DELETE FROM memory_liveness WHERE "createdBy"=?`, marker)
		_, _ = db.ExecContext(context.Background(), `DELETE FROM "MemoryNodes" WHERE "createdBy"=?`, marker)
	})
}

// (a) a plain concept, (c) asOf, (d) a latest version the filter refuses, and
// the page forms a one-row result must not break.
func TestSingleIdReadReturnsTheLatestVersionThroughTheFunction(t *testing.T) {
	eng, db, _ := sharedReadMergeEngine(t)
	logStatements(db)
	reader := clusterOwnerCtx("u-point-plain")
	sfx := uniqueSuffix("point-plain")
	marker := "point-plain:" + sfx
	removeSeeded(t, db, marker)

	const concept = keysetConcept
	plain := concept + ":" + sfx + "-plain"
	stale := concept + ":" + sfx + "-stale" // its latest version stopped matching
	moved := concept + ":" + sfx + "-moved" // its latest version left the concept
	t0 := time.Date(2026, 7, 1, 9, 0, 0, 0, time.UTC)
	t1 := t0.Add(time.Minute)
	seedVersion(t, db, "MemoryNodes", plain, concept, t0, marker, `{"rev":1,"available":true}`)
	seedVersion(t, db, "MemoryNodes", plain, concept, t1, marker, `{"rev":2,"available":true}`)
	seedVersion(t, db, "MemoryNodes", stale, concept, t0, marker, `{"rev":1,"available":true}`)
	seedVersion(t, db, "MemoryNodes", stale, concept, t1, marker, `{"rev":2,"available":false}`)
	seedVersion(t, db, "MemoryNodes", moved, concept, t0, marker, `{"rev":1,"available":true}`)
	seedVersion(t, db, "MemoryNodes", moved, stagedDBConceptLive, t1, marker, `{"rev":2,"available":true}`)

	plainLatest := plain + `@2026-07-01T09:01:00Z {"available":true,"rev":2}`
	plainFirst := plain + `@2026-07-01T09:00:00Z {"available":true,"rev":1}`
	staleLatest := stale + `@2026-07-01T09:01:00Z {"available":false,"rev":2}`
	staleFirst := stale + `@2026-07-01T09:00:00Z {"available":true,"rev":1}`
	const between = "2026-07-01T09:00:30Z" // after the first versions, before the second

	for _, tc := range []struct {
		name string
		id   string
		// rest is ANDed after the id term; asOf wraps the read when set.
		rest, asOf string
		want       []string
		// recheck says whether the scan returns a candidate, which the engine
		// then reloads at its true latest version.
		recheck bool
	}{
		{name: "the latest version of the row", id: plain, want: []string{plainLatest}, recheck: true},
		{name: "a payload term the latest version satisfies", id: plain, rest: ` && payload.available==true`, want: []string{plainLatest}, recheck: true},
		{name: "a payload term only an older version satisfied", id: stale, rest: ` && payload.available==true`, want: []string{}},
		{name: "the term the latest version does satisfy", id: stale, rest: ` && payload.available==false`, want: []string{staleLatest}, recheck: true},
		{name: "a row whose latest version left the concept", id: moved, want: []string{}},
		{name: "an id nothing was written under", id: concept + ":" + sfx + "-absent", want: []string{}},
		{name: "asOf between the versions", id: plain, asOf: between, want: []string{plainFirst}, recheck: true},
		{name: "asOf, a term the version of that time satisfied", id: stale, rest: ` && payload.available==true`, asOf: between, want: []string{staleFirst}, recheck: true},
		{name: "asOf before the row existed", id: plain, asOf: "2026-07-01T08:59:59Z", want: []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spell := func(idTerm string) string {
				read := fmt.Sprintf(`concept==%s && %s%s`, concept, idTerm, tc.rest)
				if tc.asOf != "" {
					read = fmt.Sprintf(`asOf(%s, %q)`, read, tc.asOf)
				}
				return read
			}
			pinned, pinnedStatements := readNaming(t, eng, reader, tc.id, spell(fmt.Sprintf(`id==%q`, tc.id)))
			listed, listedStatements := readNaming(t, eng, reader, tc.id, spell(fmt.Sprintf(`id in [%q]`, tc.id)))
			require.Equal(t, tc.want, versionsRead(t, listed), "the latest-key enumeration, the path this read took before")
			require.Equal(t, tc.want, versionsRead(t, pinned), "the read pinned to the id must return the same rows")

			requireLatestKeyScan(t, listedStatements)
			asOf := ""
			if tc.asOf != "" {
				at, err := time.Parse(time.RFC3339, tc.asOf)
				require.NoError(t, err)
				asOf = at.UTC().Format("2006-01-02 15:04:05+00:00")
			}
			requireFunctionScan(t, pinnedStatements, tc.id, asOf)
			if tc.recheck {
				require.Len(t, pinnedStatements, 2, "a returned candidate is reloaded at its true latest version: %v", pinnedStatements)
			} else {
				require.Len(t, pinnedStatements, 1, "a row the filter refuses must be refused by the scan, before any recheck: %v", pinnedStatements)
			}
		})
	}

	// A one-row result under the page forms: the declared order, a page that
	// the row fills (so a cursor is minted and followed) and one it does not.
	for _, tc := range []struct{ name, order string }{
		{"newest first", `"createdAt","desc"`},
		{"a value-key order", `"createdBy","asc"`},
	} {
		t.Run("paged, "+tc.name, func(t *testing.T) {
			for _, size := range []int{1, 5} {
				page := fmt.Sprintf(`sort(paginate(concept==%s && id==%q, %d), %s)`, concept, plain, size, tc.order)
				first, statements := readNaming(t, eng, ContextWithCursor(reader, ""), plain, page)
				require.Equal(t, []string{plainLatest}, versionsRead(t, first), "page of %d", size)
				requireFunctionScan(t, statements, plain, "")
				cursor := first.GetMeta().Cursor
				if size > 1 {
					require.Empty(t, cursor, "a page the row does not fill is the end of the read")
					continue
				}
				require.NotEmpty(t, cursor, "a full page mints a cursor")
				next, statements := readNaming(t, eng, ContextWithCursor(reader, cursor), plain, page)
				require.Empty(t, versionsRead(t, next), "nothing follows the one row")
				requireFunctionScan(t, statements, plain, "")
				require.Empty(t, next.GetMeta().Cursor)
			}
		})
	}

	// The function caches PLANS on its connection, never rows: a version
	// written after a read is what the next read returns.
	t.Run("a version written after a read is returned by the next", func(t *testing.T) {
		read := fmt.Sprintf(`concept==%s && id==%q`, concept, plain)
		for rev := 3; rev <= 5; rev++ {
			at := t1.Add(time.Duration(rev) * time.Minute)
			seedVersion(t, db, "MemoryNodes", plain, concept, at, marker, fmt.Sprintf(`{"rev":%d,"available":true}`, rev))
			result, statements := readNaming(t, eng, reader, plain, read)
			requireFunctionScan(t, statements, plain, "")
			require.Equal(t, []string{fmt.Sprintf(`%s@%s {"available":true,"rev":%d}`, plain, at.Format(time.RFC3339), rev)}, versionsRead(t, result))
		}
	})
}

// What pins a read to one row, and what must not. An id term that is not a
// mandatory equality leaves other rows in the result, so routing it through
// the function for one id would lose them.
func TestOnlyAMandatoryIdEqualityPinsARead(t *testing.T) {
	eng, db, _ := sharedReadMergeEngine(t)
	logStatements(db)
	reader := clusterOwnerCtx("u-point-trigger")
	sfx := uniqueSuffix("point-trigger")
	marker := "point-trigger:" + sfx
	removeSeeded(t, db, marker)

	const concept = keysetConcept
	a, b := concept+":"+sfx+"-a", concept+":"+sfx+"-b"
	at := time.Date(2026, 7, 2, 9, 0, 0, 0, time.UTC)
	seedVersion(t, db, "MemoryNodes", a, concept, at, marker, `{"row":"a"}`)
	seedVersion(t, db, "MemoryNodes", b, concept, at, marker, `{"row":"b"}`)
	rowA := a + `@2026-07-02T09:00:00Z {"row":"a"}`
	rowB := b + `@2026-07-02T09:00:00Z {"row":"b"}`
	mine := fmt.Sprintf(` && createdBy==%q`, marker)

	for _, tc := range []struct {
		name, read string
		want       []string
		pinned     bool
	}{
		{"an equality on the full id", fmt.Sprintf(`concept==%s && id==%q`, concept, a), []string{rowA}, true},
		{"an equality on the bare id", fmt.Sprintf(`concept==%s && id==%q`, concept, sfx+"-a"), []string{rowA}, true},
		{"the equality beside other mandatory terms", fmt.Sprintf(`concept==%s && id==%q && id!=%q%s`, concept, a, b, mine), []string{rowA}, true},
		{"the same equality twice", fmt.Sprintf(`concept==%s && id==%q && id==%q`, concept, a, a), []string{rowA}, true},
		{"two different equalities", fmt.Sprintf(`concept==%s && id==%q && id==%q`, concept, a, b), []string{}, false},
		{"an equality with no mandatory concept", fmt.Sprintf(`id==%q`, a), []string{rowA}, false},
		{"an equality under a disjunction", fmt.Sprintf(`concept==%s && (id==%q || id==%q)`, concept, a, b), []string{rowA, rowB}, false},
		{"an inequality", fmt.Sprintf(`concept==%s && id!=%q%s`, concept, a, mine), []string{rowB}, false},
		{"a membership of one id", fmt.Sprintf(`concept==%s && id in [%q]`, concept, a), []string{rowA}, false},
		{"a membership of two ids", fmt.Sprintf(`concept==%s && id in [%q, %q]`, concept, a, b), []string{rowA, rowB}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, statements := readNaming(t, eng, reader, a, tc.read)
			require.Equal(t, tc.want, versionsRead(t, result))
			require.NotEmpty(t, statements)
			if tc.pinned {
				requireFunctionScan(t, statements, a, "")
				return
			}
			require.NotContains(t, statements[0], "memql_latest_node", "only a mandatory equality on the id pins a read to one row")
		})
	}

	// The query-string form has no negation, so this one is built as the tree a
	// `.memql` filter lowers to and read through the seam every filter reaches.
	t.Run("a negated equality", func(t *testing.T) {
		field := func(name string, value any) *ComparisonExpression {
			return &ComparisonExpression{Field: FieldReference{Raw: name, Parts: []string{name}}, Operator: OpEq, Value: value}
		}
		expr := irAnd(irAnd(irConceptEq(concept), irNot(field("id", a))), field("createdBy", marker))
		log := &statementLog{}
		rows, err := eng.evaluateExpressionSet(context.WithValue(reader, statementLogKey{}, log), expr, nil, 50, nil)
		require.NoError(t, err)
		require.Len(t, rows, 1, "every row of the concept but the negated one")
		require.Contains(t, rows, b)
		require.NotEmpty(t, log.statements)
		require.Contains(t, log.statements[0], "'"+a+"'", "the scan is the statement that names the negated id")
		require.NotContains(t, log.statements[0], "memql_latest_node", "a negated equality pins nothing")
	})
}

// A read that pins one row AND requires a payload term a lookup index serves
// is still one row: it is read through the function, and the term is judged on
// that row's latest version. The same read spelled as a membership starts from
// the lookup index, as it did, and the two agree -- including on a value the
// row carried once and no longer does.
func TestSingleIdReadWithALookupTermIsStillOneRow(t *testing.T) {
	eng, db, _ := sharedReadMergeEngine(t)
	logStatements(db)
	reader := clusterOwnerCtx("u-point-lookup")
	sfx := uniqueSuffix("point-lookup")
	marker := "point-lookup:" + sfx
	removeSeeded(t, db, marker)

	const concept = "v1:campaigns:recipient"
	id := concept + ":" + sfx
	before, after := lookupDigest("before"+sfx), lookupDigest("after"+sfx)
	t0 := time.Date(2026, 7, 5, 9, 0, 0, 0, time.UTC)
	payload := func(digest string) string {
		return fmt.Sprintf(`{"ownerUserId":"v1:identity:user:%s","audienceId":"v1:campaigns:audience:%s","email":"reader@example.test","subscriptionStatus":"subscribed","source":"signup","emailDigest":%q}`, sfx, sfx, digest)
	}
	seedVersion(t, db, "MemoryNodes", id, concept, t0, marker, payload(before))
	seedVersion(t, db, "MemoryNodes", id, concept, t0.Add(time.Minute), marker, payload(after))

	for _, tc := range []struct {
		name, digest string
		found        bool
	}{
		{"the digest the latest version carries", after, true},
		{"a digest the row no longer carries", before, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			term := fmt.Sprintf(` && payload.emailDigest==%q`, tc.digest)
			pinned, pinnedStatements := readNaming(t, eng, reader, id, fmt.Sprintf(`concept==%s && id==%q%s`, concept, id, term))
			listed, listedStatements := readNaming(t, eng, reader, id, fmt.Sprintf(`concept==%s && id in [%q]%s`, concept, id, term))
			want := []string{}
			if tc.found {
				want = []string{id}
			}
			require.Equal(t, want, pageIDs(t, listed), "the lookup, the path this read took before")
			require.Equal(t, want, pageIDs(t, pinned), "the read pinned to the id must return the same rows")
			if tc.found {
				require.Equal(t, "2026-07-05T09:01:00Z", pinned.Bundle.Nodes[0].GetCreatedAt().AsTime().UTC().Format(time.RFC3339), "the latest version")
			}
			requireLatestKeyScan(t, listedStatements)
			require.Contains(t, strings.SplitN(listedStatements[0], "latest_keys", 2)[0], digestLookupSQL, "a membership still starts from the lookup index")
			requireFunctionScan(t, pinnedStatements, id, "")
			require.Contains(t, pinnedStatements[0], tc.digest, "the lookup term must ride the scan statement")
		})
	}
}

// (b) a liveness concept: the observation table holds a newer version than the
// versioned store, and the read must answer with it.
func TestSingleIdReadSeesTheObservationNewerThanTheVersion(t *testing.T) {
	eng, db, _ := sharedReadMergeEngine(t)
	logStatements(db)
	reader := clusterOwnerCtx("u-point-liveness")
	sfx := uniqueSuffix("point-liveness")
	marker := "point-liveness:" + sfx
	removeSeeded(t, db, marker)

	const concept = "v1:worker:registration"
	id := concept + ":" + sfx
	t0 := time.Date(2026, 7, 3, 9, 0, 0, 0, time.UTC)
	seedVersion(t, db, "MemoryNodes", id, concept, t0, marker, `{"status":"versioned"}`)
	seedVersion(t, db, "memory_liveness", id, concept, t0.Add(time.Minute), marker, `{"status":"observed"}`)
	versioned := id + `@2026-07-03T09:00:00Z {"status":"versioned"}`
	observed := id + `@2026-07-03T09:01:00Z {"status":"observed"}`

	for _, tc := range []struct {
		name, rest, asOf string
		want             []string
	}{
		{name: "the observation is the latest version", want: []string{observed}},
		{name: "a term the observation satisfies", rest: ` && payload.status=="observed"`, want: []string{observed}},
		{name: "a term only the superseded version satisfied", rest: ` && payload.status=="versioned"`, want: []string{}},
		{name: "asOf before the observation", asOf: "2026-07-03T09:00:30Z", want: []string{versioned}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			spell := func(idTerm string) string {
				read := fmt.Sprintf(`concept==%s && %s%s`, concept, idTerm, tc.rest)
				if tc.asOf != "" {
					read = fmt.Sprintf(`asOf(%s, %q)`, read, tc.asOf)
				}
				return read
			}
			pinned, pinnedStatements := readNaming(t, eng, reader, id, spell(fmt.Sprintf(`id==%q`, id)))
			listed, listedStatements := readNaming(t, eng, reader, id, spell(fmt.Sprintf(`id in [%q]`, id)))
			require.Equal(t, tc.want, versionsRead(t, listed), "the latest-key enumeration, the path this read took before")
			require.Equal(t, tc.want, versionsRead(t, pinned), "the read pinned to the id must return the same rows")
			requireLatestKeyScan(t, listedStatements)
			asOf := ""
			if tc.asOf != "" {
				asOf = "2026-07-03 09:00:30+00:00"
			}
			requireFunctionScan(t, pinnedStatements, id, asOf)
		})
	}
}

// The by-id queries whose planning the production measurement named, read as
// the engine's own code reads them. Each scans through the function whether or
// not the row exists, which is what an existence probe is.
func TestTheMeasuredByIdQueriesScanThroughTheFunction(t *testing.T) {
	eng, db, _ := sharedReadMergeEngine(t)
	logStatements(db)
	sfx := uniqueSuffix("point-named")
	server := auth.ContextWithInternalOrigin(clusterOwnerCtx("u-point-named"))
	for _, tc := range []struct{ query, id string }{
		{`query emailConnectionStateById(stateId: "absent-` + sfx + `")`, "v1:email:connectionState:absent-" + sfx},
		{`query clientAccountById(accountId: "absent-` + sfx + `")`, "v1:accounts:account:absent-" + sfx},
		{`query workRunById(runId: "absent-` + sfx + `")`, "v1:work:run:absent-" + sfx},
		{`query activeEmbedderBinding()`, "v1:platform:embedderBinding:active"},
	} {
		t.Run(tc.query, func(t *testing.T) {
			_, statements := readNaming(t, eng, server, tc.id, tc.query)
			requireFunctionScan(t, statements, tc.id, "")
		})
	}
}

// (e) row authorization: the owner term rides the scan's WHERE clause, on the
// row the function returns, so a stranger holding the id is refused there.
func TestSingleIdReadRefusesAStrangerInTheScan(t *testing.T) {
	eng, db, _ := sharedReadMergeEngine(t)
	logStatements(db)
	sfx := uniqueSuffix("point-authz")
	ownerID, strangerID := "point-owner-"+sfx, "point-stranger-"+sfx
	owner, stranger := rowAuthzCallerCtx(ownerID), rowAuthzCallerCtx(strangerID)
	todo := "point-" + sfx
	stored := runMutation(t, owner, eng, "createTodo", map[string]any{"todoId": todo, "title": "the owner's"})
	require.Equal(t, todoConcept+":"+todo, stored)
	t.Cleanup(func() {
		_, _ = db.ExecContext(context.Background(), `DELETE FROM "MemoryNodes" WHERE id=?`, stored)
	})
	read := `query todoById(todoId: "` + todo + `")`

	result, statements := readNaming(t, eng, owner, stored, read)
	rows := MaterializeRows(result)
	require.Len(t, rows, 1, "the owner reads their own to-do")
	require.Equal(t, "the owner's", rows[0]["title"])
	requireFunctionScan(t, statements, stored, "")
	require.Contains(t, statements[0], ownerID, "the owner term must ride the scan statement")
	require.Len(t, statements, 2, "the owner's candidate is reloaded at its true latest version: %v", statements)

	result, statements = readNaming(t, eng, stranger, stored, read)
	require.Empty(t, MaterializeRows(result), "a stranger holding the id reads nothing")
	requireFunctionScan(t, statements, stored, "")
	require.Contains(t, statements[0], strangerID, "the owner term must ride the scan statement")
	require.Len(t, statements, 1, "the stranger must be refused by the scan, before any recheck: %v", statements)
}

// (f) a staged concept: the injected staged-data conjunct rides the scan's
// WHERE clause too, so a staged row is withheld by the scan itself.
func TestSingleIdReadWithholdsAStagedConceptInTheScan(t *testing.T) {
	// The private engine: the staged mark is engine state (staged_enforce_db_test.go).
	eng, db, _ := readMergeTestEngine(t)
	logStatements(db)
	reader := clusterOwnerCtx("u-point-staged")
	sfx := uniqueSuffix("point-staged")
	marker := "point-staged:" + sfx
	removeSeeded(t, db, marker)

	t0 := time.Date(2026, 7, 4, 9, 0, 0, 0, time.UTC)
	staged := stagedDBConceptStaged + ":" + sfx + "-staged"
	live := stagedDBConceptLive + ":" + sfx + "-live"
	// Spelled under the live concept; its newest version is of the staged one.
	swapped := stagedDBConceptLive + ":" + sfx + "-swapped"
	seedVersion(t, db, "MemoryNodes", staged, stagedDBConceptStaged, t0, marker, `{"row":"staged"}`)
	seedVersion(t, db, "MemoryNodes", live, stagedDBConceptLive, t0, marker, `{"row":"live"}`)
	seedVersion(t, db, "MemoryNodes", swapped, stagedDBConceptLive, t0, marker, `{"row":"swapped","rev":1}`)
	seedVersion(t, db, "MemoryNodes", swapped, stagedDBConceptStaged, t0.Add(time.Minute), marker, `{"row":"swapped","rev":2}`)
	stagedRow := staged + `@2026-07-04T09:00:00Z {"row":"staged"}`
	liveRow := live + `@2026-07-04T09:00:00Z {"row":"live"}`

	byID := func(concept, id string) (*ExecuteResult, []string) {
		t.Helper()
		pinned, statements := readNaming(t, eng, reader, id, fmt.Sprintf(`concept==%s && id==%q`, concept, id))
		listed, _ := readNaming(t, eng, reader, id, fmt.Sprintf(`concept==%s && id in [%q]`, concept, id))
		require.Equal(t, versionsRead(t, listed), versionsRead(t, pinned), "both paths must return the same rows")
		requireFunctionScan(t, statements, id, "")
		return pinned, statements
	}

	result, _ := byID(stagedDBConceptStaged, staged)
	require.Equal(t, []string{stagedRow}, versionsRead(t, result), "the row must be readable BEFORE staging, or its absence afterwards proves nothing")

	eng.markConceptDataStaged(stagedDBConceptStaged)
	t.Cleanup(func() { eng.clearConceptDataStaging(stagedDBConceptStaged) })

	result, statements := byID(stagedDBConceptStaged, staged)
	require.Empty(t, versionsRead(t, result), "a staged concept's row is withheld")
	require.Contains(t, statements[0], "IS DISTINCT FROM '"+stagedDBConceptStaged+"'", "the staged-data conjunct must ride the scan statement")
	require.Len(t, statements, 1, "the staged row must be withheld by the scan, before any recheck: %v", statements)

	result, statements = byID(stagedDBConceptLive, swapped)
	require.Empty(t, versionsRead(t, result), "a row whose newest version is staged is withheld")
	require.Len(t, statements, 1, "the newest version is the one the scan judges: %v", statements)

	result, _ = byID(stagedDBConceptLive, live)
	require.Equal(t, []string{liveRow}, versionsRead(t, result), "a live concept's row beside it is not withheld")
}

// pointPlanFixture is an engine over a private schema whose "MemoryNodes" is a
// hypertable of one-day chunks carrying every index the migrations build,
// planned at production's settings. Its rows are one person's to-dos, read by
// that person through todoById: the read a caller really makes.
type pointPlanFixture struct {
	eng    *MemQLEngine
	db     *bun.DB
	reader context.Context
	schema string
	chunks int
	// busy is written fifty times on every full day and once on the newest;
	// old was written once, on the oldest day; absent was never written.
	busy, old, absent string
	busyVersions      int
}

// pointPlanOwner owns every row of the fixture.
const pointPlanOwner = "point-plan-owner"

// newPointPlanFixture lays out `days` full days and a quiet newest one. Each
// full day holds the busy row's fifty versions and `rows` other rows written
// `versions` times each. The ids are as long as an installation's, which is
// what makes an index led by the id a taller tree than the createdAt one, and
// the newest day holds a handful of rows: the two things the whole-chunk read
// recorded in newest_version_by_id_plan_db_test.go needed.
func newPointPlanFixture(t *testing.T, days, rows, versions int) pointPlanFixture {
	t.Helper()
	_, admin, ctx := sharedReadMergeEngine(t)
	var timescale bool
	require.NoError(t, admin.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_extension WHERE extname='timescaledb')`).Scan(&timescale))
	if !timescale {
		t.Skip("requires TimescaleDB chunk planning")
	}
	schema := fmt.Sprintf("pointplan_%d", time.Now().UnixNano())
	_, err := admin.ExecContext(ctx, `CREATE SCHEMA ?`, bun.Ident(schema))
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = admin.ExecContext(context.Background(), `DROP SCHEMA ? CASCADE`, bun.Ident(schema)) })
	db := bun.NewDB(pointPlanPool(schema, nil), pgdialect.New())
	t.Cleanup(func() { _ = db.Close() })
	long := strings.Repeat("0123456789abcdef", 6)
	f := pointPlanFixture{db: db, schema: schema, chunks: days + 1, busyVersions: days*50 + 1, reader: rowAuthzCallerCtx(pointPlanOwner),
		busy: todoConcept + ":busy-" + long, old: todoConcept + ":old-" + long, absent: todoConcept + ":absent-" + long}
	const first = `TIMESTAMPTZ '2026-01-01'`
	const owner = `'ownerUserId','v1:identity:user:` + pointPlanOwner + `'`
	for _, statement := range []string{
		`CREATE TABLE "MemoryNodes" (LIKE public."MemoryNodes" INCLUDING ALL)`,
		`CREATE TABLE memory_liveness (LIKE public.memory_liveness INCLUDING ALL)`,
		`SELECT public.create_hypertable('"MemoryNodes"','createdAt',chunk_time_interval=>interval '1 day')`,
		fmt.Sprintf(`INSERT INTO "MemoryNodes" (id,concept,"createdAt","createdBy",schema,payload)
         SELECT '%s:row-'||r||'-%s','%s',%s+d*interval '1 day'+r*interval '5 minutes'+v*interval '1 second','fixture','{}',
           jsonb_build_object(%s,'rev',v,'detail',repeat(md5(v::text),20))
         FROM generate_series(0,%d) d CROSS JOIN generate_series(1,%d) r CROSS JOIN generate_series(1,%d) v`,
			todoConcept, long, todoConcept, first, owner, days-1, rows, versions),
		fmt.Sprintf(`INSERT INTO "MemoryNodes" (id,concept,"createdAt","createdBy",schema,payload)
         SELECT '%s','%s',%s+d*interval '1 day'+interval '20 hours'+v*interval '1 minute','fixture','{}',
           jsonb_build_object(%s,'rev',d*50+v,'detail',repeat(md5(v::text),20))
         FROM generate_series(0,%d) d CROSS JOIN generate_series(1,50) v`, f.busy, todoConcept, first, owner, days-1),
		fmt.Sprintf(`INSERT INTO "MemoryNodes" (id,concept,"createdAt","createdBy",schema,payload)
         VALUES ('%s','%s',%s+interval '1 second','fixture','{}',jsonb_build_object(%s,'rev',1))`, f.old, todoConcept, first, owner),
		fmt.Sprintf(`INSERT INTO "MemoryNodes" (id,concept,"createdAt","createdBy",schema,payload)
         SELECT '%s:quiet-'||r,'%s',%s+%d*interval '1 day'+r*interval '1 minute','fixture','{}',jsonb_build_object(%s)
         FROM generate_series(1,10) r`, todoConcept, todoConcept, first, days, owner),
		fmt.Sprintf(`INSERT INTO "MemoryNodes" (id,concept,"createdAt","createdBy",schema,payload)
         VALUES ('%s','%s',%s+%d*interval '1 day'+interval '1 hour','fixture','{}',jsonb_build_object(%s,'rev',%d))`, f.busy, todoConcept, first, days, owner, f.busyVersions),
		`VACUUM ANALYZE "MemoryNodes"`,
	} {
		_, err := db.ExecContext(ctx, statement)
		require.NoError(t, err, statement)
	}
	var chunks int
	require.NoError(t, db.QueryRowContext(ctx, `SELECT count(*) FROM timescaledb_information.chunks WHERE hypertable_schema=? AND hypertable_name='MemoryNodes'`, schema).Scan(&chunks))
	require.Equal(t, f.chunks, chunks)
	f.eng, err = New(db)
	require.NoError(t, err)
	t.Cleanup(f.eng.cache.close)
	require.NoError(t, bootPrivateEngine(f.eng, memorynodes.DefaultRegistry()))
	logStatements(db)
	return f
}

// pointPlanPool opens a pool on the fixture's schema at production's planner
// settings, with any further session settings a case needs.
func pointPlanPool(schema string, settings map[string]any) *sql.DB {
	params := map[string]any{"search_path": schema, "random_page_cost": "4", "effective_cache_size": "3GB", "work_mem": "8MB"}
	for name, value := range settings {
		params[name] = value
	}
	return sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dbtest.DSN()), pgdriver.WithConnParams(params)))
}

// pointPlanCost is what one statement cost to plan and run, as EXPLAIN reports
// it on one connection.
type pointPlanCost struct {
	planningMS, executionMS float64
	// buffers is every shared buffer the statement touched: while it was
	// planned, and while it ran, whatever it called included.
	buffers float64
	// chunks is how many chunk relations its plan names.
	chunks int
}

func explainPointPlan(t *testing.T, conn *sql.Conn, statement string) pointPlanCost {
	t.Helper()
	var raw []byte
	require.NoError(t, conn.QueryRowContext(context.Background(), "EXPLAIN (ANALYZE, BUFFERS, FORMAT JSON) "+statement).Scan(&raw))
	var results []struct {
		Plan            map[string]any
		PlanningBuffers map[string]float64 `json:"Planning"`
		Planning        float64            `json:"Planning Time"`
		Execution       float64            `json:"Execution Time"`
	}
	require.NoError(t, json.Unmarshal(raw, &results))
	result := results[0]
	cost := pointPlanCost{planningMS: result.Planning, executionMS: result.Execution}
	for _, counter := range []string{"Shared Hit Blocks", "Shared Read Blocks"} {
		cost.buffers += result.PlanningBuffers[counter]
		if blocks, ok := result.Plan[counter].(float64); ok {
			cost.buffers += blocks
		}
	}
	chunks := map[string]bool{}
	var walk func(map[string]any)
	walk = func(plan map[string]any) {
		if relation, _ := plan["Relation Name"].(string); strings.Contains(relation, "_chunk") {
			chunks[relation] = true
		}
		children, _ := plan["Plans"].([]any)
		for _, child := range children {
			walk(child.(map[string]any))
		}
	}
	walk(result.Plan)
	cost.chunks = len(chunks)
	return cost
}

// measurePointPlan explains statement once on a NEW connection (nothing
// cached: what a pool pays each time it opens one) and then repeatedly on that
// connection, returning the first cost and the median of the rest.
func (f pointPlanFixture) measurePointPlan(t *testing.T, statement string, settings map[string]any) (first, reused pointPlanCost) {
	t.Helper()
	// A pool hands back the connection it just released; a pool of its own is
	// the only way to be sure this connection has planned nothing yet.
	pool := pointPlanPool(f.schema, settings)
	defer pool.Close()
	conn, err := pool.Conn(context.Background())
	require.NoError(t, err)
	defer conn.Close()
	first = explainPointPlan(t, conn, statement)
	const runs = 21
	costs := make([]pointPlanCost, 0, runs)
	for n := 0; n < runs; n++ {
		costs = append(costs, explainPointPlan(t, conn, statement))
	}
	sort.Slice(costs, func(i, j int) bool {
		return costs[i].planningMS+costs[i].executionMS < costs[j].planningMS+costs[j].executionMS
	})
	return first, costs[runs/2]
}

// byIDQuery is the read of one to-do by its id: todoById, which pins the read
// to the row, or the one-member list that keeps the latest-key enumeration.
func (f pointPlanFixture) byIDQuery(id string, listed bool) string {
	if listed {
		return fmt.Sprintf(`concept==%s && id in [%q]`, todoConcept, id)
	}
	return fmt.Sprintf(`query todoById(todoId: %s)`, langparser.QuoteString(strings.TrimPrefix(id, todoConcept+":")))
}

// byID makes that read as the rows' owner and returns its scan statement.
func (f pointPlanFixture) byID(t *testing.T, id string, listed bool) (*ExecuteResult, string) {
	t.Helper()
	result, statements := readNaming(t, f.eng, f.reader, id, f.byIDQuery(id, listed))
	if listed {
		requireLatestKeyScan(t, statements)
	} else {
		requireFunctionScan(t, statements, id, "")
	}
	return result, statements[0]
}

// THE COST THIS ROUTE REMOVES IS PLANNING, AND IT GROWS WITH THE CHUNKS. The
// latest-key form names the hypertable twice, so every read of one row plans
// every chunk and every index of every chunk; the function scan names no
// table at all, and what it runs inside plans the one chunk that holds the row.
// The plans are held to that shape; the times are logged, because a time on a
// shared machine is a measurement and not an assertion.
func TestSingleIdReadPlansNoChunkOfTheHypertable(t *testing.T) {
	f := newPointPlanFixture(t, 20, 200, 1)
	var indexes int
	require.NoError(t, f.db.QueryRowContext(context.Background(), `SELECT count(*) FROM pg_indexes WHERE schemaname=? AND tablename='MemoryNodes'`, f.schema).Scan(&indexes))

	pinned, pinnedScan := f.byID(t, f.busy, false)
	listed, listedScan := f.byID(t, f.busy, true)
	require.Equal(t, versionsRead(t, listed), versionsRead(t, pinned))
	require.Len(t, pinned.Bundle.Nodes, 1)
	require.Equal(t, float64(f.busyVersions), pinned.Bundle.Nodes[0].GetPayload().AsMap()["rev"], "the newest of the row's versions")

	keysFirst, keysReused := f.measurePointPlan(t, listedScan, nil)
	pointFirst, pointReused := f.measurePointPlan(t, pinnedScan, nil)
	t.Logf("%d chunks x %d indexes, one row of %d versions", f.chunks, indexes, f.busyVersions)
	for _, m := range []struct {
		name          string
		first, reused pointPlanCost
	}{{"latest keys", keysFirst, keysReused}, {"function   ", pointFirst, pointReused}} {
		t.Logf("%s: new connection %.2f ms planning + %.2f ms execution; reused connection %.2f + %.2f ms, %.0f buffers; plan names %d chunks",
			m.name, m.first.planningMS, m.first.executionMS, m.reused.planningMS, m.reused.executionMS, m.reused.buffers, m.reused.chunks)
	}
	require.GreaterOrEqual(t, keysReused.chunks, f.chunks, "the latest-key form plans every chunk, which is the cost being removed")
	require.Less(t, pointReused.buffers, keysReused.buffers/5, "planning every chunk is most of what the latest-key form reads")

	// The whole read as a caller pays it, past the result cache: the scan and
	// the reload of the row it returned, on one connection so that every read
	// after the first reuses the function's plans.
	f.db.SetMaxOpenConns(1)
	const runs = 101
	took := make([]time.Duration, 0, runs)
	for n := 0; n < runs; n++ {
		start := time.Now()
		_, err := f.eng.Execute(ContextWithFreshRead(f.reader), f.byIDQuery(f.busy, false))
		require.NoError(t, err)
		took = append(took, time.Since(start))
	}
	sort.Slice(took, func(i, j int) bool { return took[i] < took[j] })
	t.Logf("todoById, the whole read, median of %d on one connection: %.2f ms", runs, float64(took[runs/2].Microseconds())/1000)
}

// A READ BY ID IS ALSO HOW A CALLER ASKS WHETHER A ROW EXISTS, so the function
// answers for ids nothing was written under and for rows last written long
// ago: the two reads that cost a whole chunk when a newest-version read is
// planned as TimescaleDB's ordered walk (newest_version_by_id_plan_db_test.go).
// TestTheLatestNodeFunctionProbesEveryChunkByItsId holds the function's key
// read to its plan; this holds the engine's whole scan to what that plan costs,
// whichever way ordered append is set. Measured here: 15 buffers for an id with
// no version anywhere and 120 for a row whose one version is in the oldest
// chunk (about a hundred of them the payload read's own planning), against
// 1,257 heap pages for one full day, every one of which a scan of that day's
// createdAt index would fetch.
func TestSingleIdReadOfAnAbsentOrOldRowProbesEachChunk(t *testing.T) {
	f := newPointPlanFixture(t, 4, 40, 250)
	ctx := context.Background()
	var chunkPages float64
	require.NoError(t, f.db.QueryRowContext(ctx, `SELECT min(pg_relation_size(format('%I.%I', chunk_schema, chunk_name)::regclass))/8192.0
		FROM (SELECT chunk_schema, chunk_name FROM timescaledb_information.chunks WHERE hypertable_schema=? AND hypertable_name='MemoryNodes'
		      ORDER BY range_start LIMIT ?) full_days`, f.schema, f.chunks-1).Scan(&chunkPages))
	require.Greater(t, chunkPages, float64(1000), "a full day must be large enough for a whole-chunk read to show")

	for _, tc := range []struct {
		name, id string
		want     []string
	}{
		{"an id nothing was written under", f.absent, []string{}},
		{"a row written once, on the oldest day", f.old, []string{f.old + `@2026-01-01T00:00:01Z {"ownerUserId":"v1:identity:user:` + pointPlanOwner + `","rev":1}`}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			pinned, scan := f.byID(t, tc.id, false)
			listed, _ := f.byID(t, tc.id, true)
			require.Equal(t, tc.want, versionsRead(t, listed), "the latest-key enumeration, the path this read took before")
			require.Equal(t, tc.want, versionsRead(t, pinned))
			for _, orderedAppend := range []string{"on", "off"} {
				_, reused := f.measurePointPlan(t, scan, map[string]any{"timescaledb.enable_ordered_append": orderedAppend})
				t.Logf("ordered append %s: %.0f buffers, %.2f ms (a full day is %.0f pages)", orderedAppend, reused.buffers, reused.planningMS+reused.executionMS, chunkPages)
				require.Less(t, reused.buffers, chunkPages/4, "ordered append %s: the read must probe each chunk, not read one", orderedAppend)
			}
		})
	}
}

// A PLAN CACHED ON A CONNECTION MUST STILL SEE A CHUNK CREATED AFTER IT. The
// function keeps its key read's plan for the life of the connection, and that
// plan lists the hypertable's chunks as they were when it was made. A new
// chunk is where every new version lands once time moves on, so a plan that
// did not follow it would answer with the row's last version in the old
// chunks, and would say a row first written there does not exist. Creating a
// chunk invalidates the plans that name the hypertable; this holds the read to
// that, on one connection, with the chunk created from another.
func TestSingleIdReadSeesAChunkCreatedAfterItsPlanWasCached(t *testing.T) {
	f := newPointPlanFixture(t, 3, 5, 1)
	f.db.SetMaxOpenConns(1) // every read below reuses one connection's plans
	read := func(id string) []float64 {
		t.Helper()
		result, statements := readNaming(t, f.eng, f.reader, id, f.byIDQuery(id, false))
		requireFunctionScan(t, statements, id, "")
		revs := []float64{}
		for _, node := range result.Bundle.Nodes {
			rev, _ := node.GetPayload().AsMap()["rev"].(float64)
			revs = append(revs, rev)
		}
		return revs
	}
	for n := 0; n < 3; n++ { // the plan is made and reused before anything changes
		require.Equal(t, []float64{float64(f.busyVersions)}, read(f.busy))
		require.Empty(t, read(f.absent))
	}

	writer := pointPlanPool(f.schema, nil)
	defer writer.Close()
	ctx := context.Background()
	write := func(id string, day, rev int) {
		t.Helper()
		_, err := writer.ExecContext(ctx, fmt.Sprintf(`INSERT INTO "MemoryNodes" (id,concept,"createdAt","createdBy",schema,payload)
			VALUES ($1,$2,TIMESTAMPTZ '2026-01-01'+$3*interval '1 day','fixture','{}',jsonb_build_object('ownerUserId','v1:identity:user:%s','rev',$4::int))`, pointPlanOwner),
			id, todoConcept, day, rev)
		require.NoError(t, err)
	}
	chunks := func() int {
		t.Helper()
		var n int
		require.NoError(t, writer.QueryRowContext(ctx, `SELECT count(*) FROM timescaledb_information.chunks WHERE hypertable_schema=$1 AND hypertable_name='MemoryNodes'`, f.schema).Scan(&n))
		return n
	}
	before := chunks()
	write(f.busy, 40, f.busyVersions+1) // a day no chunk covers yet
	write(f.absent, 80, 1)              // and another, for a row that did not exist
	require.Equal(t, before+2, chunks(), "each write must have created its chunk")

	require.Equal(t, []float64{float64(f.busyVersions + 1)}, read(f.busy), "the version in the new chunk is the row's latest")
	require.Equal(t, []float64{1}, read(f.absent), "a row first written in a new chunk exists")
}

// latestNodeKeyRead is the first statement of public.memql_latest_node as the
// database holds it: the read that finds the newest instant of one id, with
// the function's two arguments as $1 and $2. Taken from the installed
// function, so the plan below is the plan of what runs and not of a copy.
func latestNodeKeyRead(t *testing.T, db *bun.DB) string {
	t.Helper()
	var body string
	require.NoError(t, db.QueryRowContext(context.Background(),
		`SELECT prosrc FROM pg_proc WHERE oid='public.memql_latest_node(text,timestamptz)'::regprocedure`).Scan(&body))
	const opens, closes = `SELECT observed."createdAt" INTO newest_at`, `LIMIT 1;`
	start := strings.Index(body, opens)
	require.GreaterOrEqual(t, start, 0, "the function no longer opens with its key read; this test must be taught its new text")
	end := strings.Index(body[start:], closes)
	require.Greater(t, end, 0, "the key read no longer ends at LIMIT 1")
	read := strings.Replace(body[start:start+end+len(closes)-1], " INTO newest_at", "", 1)
	read = regexp.MustCompile(`\bwanted_id\b`).ReplaceAllString(read, "$$1")
	read = regexp.MustCompile(`\bas_of\b`).ReplaceAllString(read, "$$2")
	require.Contains(t, read, "$1")
	require.Contains(t, read, "$2")
	return read
}

// THE FUNCTION'S KEY READ IS A NEWEST-VERSION READ OF ONE ID, AND IS HELD TO
// WHAT THE ENGINE'S OTHER ONES ARE (newest_version_by_id_plan_db_test.go). On
// 2026-11-12 an installation's read of a row about to be created walked a 5.5 GB
// chunk through its createdAt index and timed out, because ORDER BY "createdAt"
// DESC LIMIT 1 becomes TimescaleDB's ordered walk of the chunks, costed by its
// first chunk alone. The function runs for every read of one row, for ids that
// have no version anywhere and for rows last written long ago, with a plan made
// once for every id. So that plan must not depend on ordered append, must probe
// every chunk through an index the id leads, and must read no other row's
// version, whichever way ordered append is set and whatever the newest chunk
// holds.
func TestTheLatestNodeFunctionProbesEveryChunkByItsId(t *testing.T) {
	for _, layout := range []struct {
		name       string
		busyNewest bool
	}{
		{"a quiet newest day", false},
		{"a newest day a few rows dominate, never vacuumed or analyzed", true},
	} {
		t.Run(layout.name, func(t *testing.T) {
			f := newPointPlanFixture(t, 4, 40, 250)
			ctx := context.Background()
			hot := todoConcept + ":hot-" + strings.Repeat("fedcba9876543210", 6)
			if layout.busyNewest {
				// After the fixture's VACUUM ANALYZE, on its newest day: three
				// rows written two thousand times each.
				_, err := f.db.ExecContext(ctx, fmt.Sprintf(`INSERT INTO "MemoryNodes" (id,concept,"createdAt","createdBy",schema,payload)
					SELECT '%s'||'-'||r,'%s',TIMESTAMPTZ '2026-01-01'+4*interval '1 day'+interval '2 hours'+r*interval '1 hour'+v*interval '1 second','fixture','{}',
					  jsonb_build_object('ownerUserId','v1:identity:user:%s','rev',v)
					FROM generate_series(1,3) r CROSS JOIN generate_series(1,2000) v`, hot, todoConcept, pointPlanOwner))
				require.NoError(t, err)
			}
			key := latestNodeKeyRead(t, f.db)
			ids := map[string]string{"an id nothing was written under": f.absent, "a row written once, on the oldest day": f.old, "a row written every day": f.busy}
			if layout.busyNewest {
				ids["a row written two thousand times on the newest day"] = hot + "-1"
			}
			shapes := map[string]string{}
			for _, orderedAppend := range []string{"on", "off"} {
				pool := pointPlanPool(f.schema, map[string]any{"timescaledb.enable_ordered_append": orderedAppend, "plan_cache_mode": "force_generic_plan"})
				conn, err := pool.Conn(ctx)
				require.NoError(t, err)
				_, err = conn.ExecContext(ctx, `PREPARE point_key(text, timestamptz) AS `+key)
				require.NoError(t, err, key)
				for name, id := range ids {
					var raw []byte
					require.NoError(t, conn.QueryRowContext(ctx, fmt.Sprintf(`EXPLAIN (ANALYZE, FORMAT JSON) EXECUTE point_key('%s', NULL)`, id)).Scan(&raw))
					plan := parseNewestByIDPlan(t, raw)
					require.False(t, plan.orderedChunkWalk, "%s, ordered append %s: an ordered chunk walk costs only its first chunk: %s", name, orderedAppend, plan.raw)
					require.Equal(t, f.chunks, plan.chunkScans, "%s, ordered append %s: every chunk is probed once: %s", name, orderedAppend, plan.raw)
					require.Empty(t, plan.unprobed, "%s, ordered append %s: every chunk must be read through an index that finds the id: %s", name, orderedAppend, plan.raw)
					require.Zero(t, plan.discarded, "%s, ordered append %s: no version of another row may be read and thrown away: %s", name, orderedAppend, plan.raw)
				}
				rows, err := conn.QueryContext(ctx, `EXPLAIN (COSTS OFF) EXECUTE point_key('absent', NULL)`)
				require.NoError(t, err)
				var lines []string
				for rows.Next() {
					var line string
					require.NoError(t, rows.Scan(&line))
					lines = append(lines, line)
				}
				require.NoError(t, rows.Err())
				require.NoError(t, rows.Close())
				shapes[orderedAppend] = strings.Join(lines, "\n")
				require.NoError(t, conn.Close())
				require.NoError(t, pool.Close())
			}
			require.Equal(t, shapes["off"], shapes["on"], "the plan must not change with ordered append")
		})
	}
}
