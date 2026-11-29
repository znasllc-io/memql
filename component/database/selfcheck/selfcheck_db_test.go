package selfcheck

// selfcheck_db_test.go -- the check run against a copy of the real migrated
// "MemoryNodes", as a role that is not a superuser, on a session that can write
// nothing.
//
// THE FIXTURE. A private schema whose "MemoryNodes" is CREATE TABLE ... (LIKE
// public."MemoryNodes" INCLUDING ALL), so it carries every index the migrations
// build, made a hypertable of one-day chunks and filled over sixteen days and a
// quiet seventeenth: seventeen chunks, the shape the build gate plans against
// (component/memql/planning_budget_db_test.go). The session's search_path puts
// that schema first, which is how the check, naming "MemoryNodes" unqualified as
// the engine does, reads the copy and never the shared table.
//
// WHY A ROLE THAT IS NOT A SUPERUSER. The test database's user is one; the
// production role (memql, the database's owner) is not, and the check must not
// rely on anything only a superuser may read. Every case runs the check after
// SET ROLE to a role holding SELECT on the fixture and nothing else.

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/database"
	"github.com/znasllc-io/memql/component/database/dbtest"
)

func TestMain(m *testing.M) {
	if _, err := dbtest.EnsureSchema(context.Background()); err != nil {
		fmt.Fprintf(os.Stderr, "dbtest.EnsureSchema: %v\n", err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}

// fixture is one private copy of the hypertable and the role that reads it.
type fixture struct {
	admin  *sql.DB
	schema string
	role   string
	chunks int
}

const fixtureDays = 16

// newFixture builds the copy. extraIndexes are created on it before its first
// chunk, so they are as old as the migrated ones.
func newFixture(t *testing.T, extraIndexes ...string) fixture {
	t.Helper()
	ctx := context.Background()
	admin, err := sql.Open("pg", dbtest.DSN())
	require.NoError(t, err)
	if err := admin.PingContext(ctx); err != nil {
		_ = admin.Close()
		dbtest.Unreachable(t, "database self-check", dbtest.DSN(), err)
		return fixture{}
	}
	t.Cleanup(func() { _ = admin.Close() })
	var timescale bool
	require.NoError(t, admin.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM pg_extension WHERE extname='timescaledb')`).Scan(&timescale))
	if !timescale {
		t.Skip("the self-check reads TimescaleDB chunks")
	}
	stamp := time.Now().UnixNano()
	f := fixture{admin: admin, schema: fmt.Sprintf("selfcheck_%d", stamp), role: fmt.Sprintf("selfcheck_reader_%d", stamp), chunks: fixtureDays + 1}
	t.Cleanup(func() {
		_, _ = admin.ExecContext(context.Background(), `DROP SCHEMA IF EXISTS `+f.schema+` CASCADE`)
		_, _ = admin.ExecContext(context.Background(), `DROP ROLE IF EXISTS `+f.role)
	})
	statements := []string{
		`CREATE SCHEMA ` + f.schema,
		`CREATE TABLE ` + f.schema + `."MemoryNodes" (LIKE public."MemoryNodes" INCLUDING ALL EXCLUDING INDEXES)`,
		`CREATE TABLE ` + f.schema + `.memory_liveness (LIKE public.memory_liveness INCLUDING ALL)`,
	}
	statements = append(statements, sameNamedIndexes(t, admin, f.schema)...)
	for _, index := range extraIndexes {
		statements = append(statements, strings.ReplaceAll(index, "<schema>", f.schema))
	}
	for _, statement := range append(statements,
		`SELECT public.create_hypertable('`+f.schema+`."MemoryNodes"','createdAt',chunk_time_interval=>interval '1 day')`,
		fmt.Sprintf(`INSERT INTO %s."MemoryNodes" (id,concept,"createdAt","createdBy",schema,payload)
		   SELECT 'v1:todos:todo:row-'||d||'-'||r,'v1:todos:todo',TIMESTAMPTZ '2026-01-01'+d*interval '1 day'+r*interval '5 minutes','fixture','{}',
		          jsonb_build_object('ownerUserId','v1:identity:user:fixture','title','t'||r)
		   FROM generate_series(0,%d) d CROSS JOIN generate_series(1,20) r`, f.schema, fixtureDays),
		`ANALYZE `+f.schema+`."MemoryNodes"`,
		`CREATE ROLE `+f.role+` NOLOGIN NOSUPERUSER`,
		`GRANT USAGE ON SCHEMA `+f.schema+` TO `+f.role,
		`GRANT SELECT ON ALL TABLES IN SCHEMA `+f.schema+` TO `+f.role,
	) {
		_, err := admin.ExecContext(ctx, statement)
		require.NoError(t, err, statement)
	}
	var chunks int
	require.NoError(t, admin.QueryRowContext(ctx, `SELECT count(*) FROM pg_inherits WHERE inhparent = $1::regclass`, f.schema+`."MemoryNodes"`).Scan(&chunks))
	require.Equal(t, f.chunks, chunks)
	return f
}

// sameNamedIndexes rebuilds every index of the migrated "MemoryNodes" on the
// copy under its own name. LIKE ... INCLUDING INDEXES would name each copy
// afresh (MemoryNodes_expr_concept_id_createdAt_idx12, ...), and the check
// knows an index by its name: the rare-by-design list does, and so does every
// reader of its report. The primary key is rebuilt as the constraint it is.
func sameNamedIndexes(t *testing.T, admin *sql.DB, schema string) []string {
	t.Helper()
	rows, err := admin.Query(`SELECT c.relname, pg_get_indexdef(i.indexrelid), i.indisprimary
		FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
		WHERE i.indrelid = 'public."MemoryNodes"'::regclass ORDER BY c.relname`)
	require.NoError(t, err)
	defer rows.Close()
	var statements []string
	for rows.Next() {
		var name, definition string
		var primary bool
		require.NoError(t, rows.Scan(&name, &definition, &primary))
		copied := strings.Replace(definition, ` ON public."MemoryNodes" `, ` ON `+schema+`."MemoryNodes" `, 1)
		require.NotEqual(t, definition, copied, "an index definition that names its table some other way: %s", definition)
		statements = append(statements, copied)
		if primary {
			statements = append(statements, `ALTER TABLE `+schema+`."MemoryNodes" ADD CONSTRAINT "`+name+`" PRIMARY KEY USING INDEX "`+name+`"`)
		}
	}
	require.NoError(t, rows.Err())
	require.NotEmpty(t, statements)
	return statements
}

// session opens what production opens, one dedicated maintenance session, and
// points it at the fixture as the fixture's reader.
func (f fixture) session(t *testing.T) *sql.Conn {
	t.Helper()
	conn, closeSession, err := database.OpenMaintenanceSessionDSN(context.Background(), dbtest.DSN())
	require.NoError(t, err)
	t.Cleanup(closeSession)
	for _, statement := range []string{`SET search_path TO ` + f.schema + `, public`, `SET ROLE ` + f.role} {
		_, err := conn.ExecContext(context.Background(), statement)
		require.NoError(t, err, statement)
	}
	return conn
}

func (f fixture) rootIndexes(t *testing.T) int {
	t.Helper()
	var n int
	require.NoError(t, f.admin.QueryRow(`SELECT count(*) FROM pg_index WHERE indrelid = $1::regclass`, f.schema+`."MemoryNodes"`).Scan(&n))
	return n
}

func valueOf(t *testing.T, r Reading, check string) Value {
	t.Helper()
	for _, v := range r.Values {
		if v.Check == check {
			return v
		}
	}
	t.Fatalf("the reading has no %s: %+v (not measured: %v)", check, r.Values, r.Problems)
	return Value{}
}

func testOptions() Options {
	opts := DefaultOptions()
	opts.ChurnWindow = 2 * time.Second
	return opts
}

// THE WHOLE CHECK, as a reader that may only SELECT, each statement in a
// read-only transaction of its own. Every value the database can answer here is
// measured; the one thing it cannot (query statistics, which the test database
// does not load) is said plainly and fails nothing.
func TestTheCheckReadsTheRealSchemaAsANonSuperuserAndWritesNothing(t *testing.T) {
	f := newFixture(t)
	conn := f.session(t)
	before := map[string]string{}
	for _, setting := range []string{"default_transaction_read_only", "statement_timeout", "lock_timeout", "application_name"} {
		var value string
		require.NoError(t, conn.QueryRowContext(context.Background(), `SELECT current_setting($1)`, setting).Scan(&value))
		before[setting] = value
	}
	r := Check(context.Background(), conn, ReasonStart, testOptions())
	for _, problem := range r.Problems {
		require.Truef(t, strings.HasPrefix(problem, "statements: "), "only query statistics may be missing here: %v", r.Problems)
	}
	require.Equal(t, ReasonStart, r.Reason)
	require.False(t, r.CheckedAt.Before(r.StartedAt))

	require.Equal(t, float64(f.chunks), valueOf(t, r, CheckChunks).Value)
	require.Equal(t, float64(f.rootIndexes(t)), valueOf(t, r, CheckIndexesPerChunk).Value, "every chunk carries every index of the hypertable")
	warm, first, buffers := valueOf(t, r, CheckPlanningWarm), valueOf(t, r, CheckPlanningFirst), valueOf(t, r, CheckPlanningBuffers)
	require.Positive(t, warm.Value)
	require.Positive(t, buffers.Value, "a warm plan over seventeen chunks still touches buffers")
	require.Greater(t, first.Value, warm.Value, "a new session's first plan loads the catalog for every chunk and index")
	require.Equal(t, 0.0, valueOf(t, r, CheckUnusedIndexes).Value, "nothing is old enough to judge on a fixture made a moment ago")
	require.GreaterOrEqual(t, valueOf(t, r, CheckNewConnections).Value, 0.0)
	require.Contains(t, []string{StatementsNotCreated, StatementsNotLoaded, StatementsAvailable}, r.Statements.State)
	t.Logf("sample reading: %v", r.LogArgs())

	// Nothing the check set outlived its transactions: behind a transaction
	// pooler, a session-level setting would have stayed on a backend that
	// other clients get next.
	for setting, want := range before {
		var got string
		require.NoError(t, conn.QueryRowContext(context.Background(), `SELECT current_setting($1)`, setting).Scan(&got))
		require.Equal(t, want, got, "the check changed the session's %s", setting)
	}
}

// Every statement the check sends runs inside readOnly, and a write there is
// refused by the server.
func TestAWriteInsideTheChecksTransactionIsRefused(t *testing.T) {
	f := newFixture(t)
	conn := f.session(t)
	err := readOnly(context.Background(), conn, testOptions(), func(tx *sql.Tx) error {
		_, err := tx.ExecContext(context.Background(), `CREATE TEMP TABLE selfcheck_write_probe (x int)`)
		return err
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "read-only transaction")
}

// TWO INDEXES WHOSE NAMES THE 63-BYTE CUT MAKES ONE CANNOT BE COUNTED APART. The
// first index's copies match both names, and PostgreSQL renamed the second's
// (..._1), so without the ambiguity check both would read as fully counted and
// unused. Both are old enough here, built before the first chunk.
func TestIndexesWhoseNamesTheCutMergesAreNotJudged(t *testing.T) {
	const one, two = "selfcheck_ambiguous_index_name_that_runs_far_past_the_cut_one", "selfcheck_ambiguous_index_name_that_runs_far_past_the_cut_two"
	f := newFixture(t,
		`CREATE INDEX `+one+` ON <schema>."MemoryNodes" ((payload->>'ambiguousOne'))`,
		`CREATE INDEX `+two+` ON <schema>."MemoryNodes" ((payload->>'ambiguousTwo'))`)
	opts := testOptions()
	opts.Now = func() time.Time { return time.Now().Add(30 * 24 * time.Hour) }
	r := Check(context.Background(), f.session(t), ReasonDaily, opts)
	require.Contains(t, r.Unused, "memory_nodes_metadata_gin_idx", "the judgement is on: an index that is unused still reads so")
	for _, name := range []string{one, two} {
		require.NotContains(t, r.Unused, name)
		require.Contains(t, r.Unjudged, name)
	}
}

// THE YARDSTICK IS A READ OF EVERY CHUNK. It exists to price planning over the
// hypertable, so a schema or planner change that let it skip the chunks would
// leave a reading that measures nothing; this holds it to naming all of them.
func TestTheYardstickPlansEveryChunk(t *testing.T) {
	f := newFixture(t)
	conn := f.session(t)
	var raw []byte
	require.NoError(t, conn.QueryRowContext(context.Background(), `EXPLAIN (FORMAT JSON) `+Yardstick).Scan(&raw))
	require.Equal(t, f.chunks, strings.Count(string(raw), `"Relation Name": "_hyper_`)/2,
		"the yardstick names the hypertable twice, the latest-key enumeration and the payload probe, and each plans every chunk: %s", raw)
}

// AN INDEX IS JUDGED UNUSED ONLY ONCE IT AND THE STATISTICS ARE OLD ENOUGH.
// Ages are judged at the check's own instant, so the case moves that instant a
// month on instead of waiting: every chunk and every index the migrations built
// is then old enough, and an index built after the last chunk still is not,
// because no chunk created after it proves its age.
func TestAnIndexIsJudgedUnusedOnlyOnceItCouldHaveBeenUsed(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	reader, err := f.admin.Conn(ctx)
	require.NoError(t, err)
	defer reader.Close()

	// Used: a page of one concept's rows, newest first, read through an index
	// on every chunk (each copy is nearly empty here, and an index read of an
	// empty copy is still a scan). Which index the planner picks is its
	// business; the case reads it off the plan.
	page := `SELECT id FROM ` + f.schema + `."MemoryNodes" WHERE concept = 'v1:library:artifact'
	          AND payload->>'ownerUserId' = 'v1:identity:user:fixture' ORDER BY "createdAt" DESC LIMIT 5`
	for _, statement := range []string{`SET enable_seqscan = off`, `SET enable_bitmapscan = off`} {
		_, err := reader.ExecContext(ctx, statement)
		require.NoError(t, err)
	}
	var plan string
	require.NoError(t, reader.QueryRowContext(ctx, `EXPLAIN (FORMAT JSON) `+page).Scan(&plan))
	scannedCopies := regexp.MustCompile(`"Index Name": "_hyper_[0-9]+_[0-9]+_chunk_([^"]+)"`).FindAllStringSubmatch(plan, -1)
	require.Len(t, scannedCopies, f.chunks, "the page must read an index on every chunk for this case to mean anything: %s", plan)
	used := scannedCopies[0][1]
	rows, err := reader.QueryContext(ctx, page)
	require.NoError(t, err)
	require.NoError(t, rows.Close())
	// Statistics reach other sessions when a backend flushes them, at most
	// once a second by default; this makes the next transaction's end flush.
	_, err = reader.ExecContext(ctx, `SELECT pg_stat_force_next_flush()`)
	require.NoError(t, err)
	_, err = reader.ExecContext(ctx, `SELECT 1`)
	require.NoError(t, err)

	// Built after every chunk: nothing can prove it is old.
	_, err = f.admin.ExecContext(ctx, `CREATE INDEX selfcheck_late_idx ON `+f.schema+`."MemoryNodes" ((payload->>'late'))`)
	require.NoError(t, err)

	conn := f.session(t)
	opts := testOptions()
	opts.Now = func() time.Time { return time.Now().Add(30 * 24 * time.Hour) }
	r := Check(ctx, conn, ReasonDaily, opts)

	require.NotContains(t, r.Unused, used, "%s, read on every chunk, is used", used)
	require.NotContains(t, r.Unjudged, used, "%s has scans, so it needs no judgement", used)
	require.Contains(t, r.Unjudged, "selfcheck_late_idx", "an index built after the newest chunk cannot be shown to be old")
	require.NotContains(t, r.Unused, "selfcheck_late_idx")
	require.NotContains(t, r.Unused, "MemoryNodes_pkey", "an index that enforces a constraint is needed whatever its scans")
	require.NotContains(t, r.Unused, rareRetiredTokenHash, "rare by design is excluded")
	require.Contains(t, r.Unused, "memory_nodes_metadata_gin_idx", "nothing reads metadata, so its index has no scan on any chunk")
	require.Equal(t, float64(len(r.Unused)), valueOf(t, r, CheckUnusedIndexes).Value)
	require.True(t, valueOf(t, r, CheckUnusedIndexes).Warning, "an unused index is a warning")
}

// The rare-by-design list names indexes the migrations build. A name that
// stopped existing would exclude nothing and hide that the list is stale.
func TestEveryRareByDesignIndexIsOneTheMigrationsBuild(t *testing.T) {
	f := newFixture(t)
	for name := range rareByDesign {
		var exists bool
		require.NoError(t, f.admin.QueryRow(`SELECT EXISTS(SELECT 1 FROM pg_index i JOIN pg_class c ON c.oid = i.indexrelid
			WHERE i.indrelid = 'public."MemoryNodes"'::regclass AND c.relname = $1)`, name).Scan(&exists))
		require.True(t, exists, "%s is listed as rare by design but no migration builds it", name)
	}
}

// NEW CONNECTIONS ARE COUNTED BY THE DATABASE, whoever opens them: three opened
// during the window are at least three new sessions in it.
func TestNewConnectionsAreCountedOverTheWindow(t *testing.T) {
	f := newFixture(t)
	conn := f.session(t)
	opts := testOptions()
	done := make(chan struct{})
	go func() {
		defer close(done)
		time.Sleep(300 * time.Millisecond)
		for i := 0; i < 3; i++ {
			db, err := sql.Open("pg", dbtest.DSN())
			if err != nil {
				return
			}
			_ = db.Ping()
			_ = db.Close()
		}
	}()
	r := Check(context.Background(), conn, ReasonStart, opts)
	<-done
	perMinute := valueOf(t, r, CheckNewConnections).Value
	require.GreaterOrEqual(t, perMinute, 3/opts.ChurnWindow.Minutes()*0.9, "three new sessions in a %s window", opts.ChurnWindow)
}

// QUERY STATISTICS THAT ARE NOT THERE FAIL NOTHING. The test database neither
// preloads pg_stat_statements nor, unless something else created it, has the
// extension; the check says which, and every other value is still measured.
func TestMissingQueryStatisticsAreSaidPlainly(t *testing.T) {
	f := newFixture(t)
	conn := f.session(t)
	r := Check(context.Background(), conn, ReasonStart, testOptions())
	switch r.Statements.State {
	case StatementsNotCreated, StatementsNotLoaded:
		_, shared := planningShare(r.Statements)
		require.False(t, shared)
		for _, v := range r.Values {
			require.NotEqual(t, CheckPlanningShare, v.Check, "no share without statistics")
		}
	case StatementsAvailable:
		t.Log("this database loads pg_stat_statements; the absent path is covered by the unit cases")
	default:
		t.Fatalf("unexpected statements state %q (%v)", r.Statements.State, r.Problems)
	}
	valueOf(t, r, CheckPlanningWarm)
}
