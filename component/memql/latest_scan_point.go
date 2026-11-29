package memql

import (
	"strings"
	"time"

	"github.com/uptrace/bun"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

// staged-data: GATE -- the function returns one row with no admission of its
// own (it filters on the id and an optional instant, nothing else), and that
// row is never handed to a reader as it comes back. executeCombinedFilterQuery
// applies the complete compiled predicate to it in the same statement, the
// injected staged-data gate and row authorization included, and
// latestMatchingNodes still admits and rechecks the version it returns.
//
// latestPointScan builds the scan of a read whose filter pins ONE row id: the
// row's latest version through public.memql_latest_node, or nil when the
// filter pins no row.
//
// WHY (2026-11-29). Production's database was saturated with almost no users,
// and for the reads of one row the cost was planning, not execution. The
// latest-key form names the hypertable twice (the key enumeration and the
// payload probe), and the engine sends each statement with its values
// inlined, so PostgreSQL plans every one from nothing: every chunk, times
// every index of every chunk. Measured there for one
// v1:email:connectionState row over 14 chunks and 45 indexes: 4.1 to 5.5 ms a
// read on a connection that had planned it before, against 1.3 to 2.5 ms
// through the function. A statement that names no table has nothing to plan
// per chunk. Inside the function the key read keeps one generic plan on the
// connection, made again only when the hypertable changes under it (a new
// chunk, an ANALYZE, an index), and the payload read is planned with the row's
// own instant, so TimescaleDB plans the one chunk that holds it (migration
// 20261127020000_latest_node_read).
//
// THE KEY READ SORTS BY THE ID FIRST (migration
// 20261129030000_latest_node_read_by_id). This scan is also how a caller asks
// whether a row exists, so the function answers for ids nothing was written
// under and for rows last written long ago. Its key read was ORDER BY
// "createdAt" DESC LIMIT 1, the shape TimescaleDB plans as an ordered walk of
// the chunks costed by its first chunk alone: on 2026-11-12 that walk read a
// 5.5 GB chunk through its createdAt index for a row about to be created and
// stopped an installation's pipeline runs (versionsOfOneID, executor.go). With
// the id matched by = ANY and sorted first, ordered append is ruled out and
// every chunk is probed through an index the id leads, whatever the statistics
// say. That costs one probe per chunk on every call.
//
// Measured for this change on a hypertable of one-day chunks carrying all 44
// indexes at production's planner settings: todoById for a row with fifty
// versions a day, read by its owner past the result cache, on the tree before
// this change and on this one, one after the other. Each cell is the scan
// statement's planning plus execution on a connection that had run it before,
// then its first run on a new connection, then the whole read (the scan and
// the reload of the row, median of 201 on one connection). The table is that
// measurement's; TestSingleIdReadPlansNoChunkOfTheHypertable logs the same
// read at 21 chunks each time it runs.
//
//	chunks   before                    after
//	16       4.1 / 21 / 5.4 ms         0.3  / 19 / 1.5 ms
//	20       4.8 / 25 / 6.5 ms         0.35 / 23 / 1.5 ms
//	54       26  / 72 / 28  ms         0.5  / 56 / 2.0 ms
//
// The scan read 1,972 buffers at 20 chunks before, nearly all of them the
// planner's, and 181 after. A first run builds the function's plans on
// that connection: locally about what a first plan of the old form cost. The
// figures recorded on production were 86.8 ms against 33 ms, so there a new
// connection's first read of one row may cost more than it did.
//
// WHEN IT IS TAKEN. The filter must REQUIRE a concept and one row id: a
// top-level AND conjunct `concept == C` beside a top-level AND conjunct
// `id == X`, the terms latestScanTerms reads for the key enumeration. Nothing
// else pins a row. An equality under OR or NOT leaves other rows in the
// result, and so does `!=`; an id inside a spec body is not the read's own; a
// membership (`id in [...]`) and a read of several ids keep the latest-key
// enumeration; two equalities naming different ids are left there too (such a
// read returns nothing either way); and a read with no mandatory concept
// keeps the collapse it had. Every one of those reads builds the statement it
// built before, byte for byte.
//
// IT RETURNS THE SAME ROWS. A row this read can return is row X at its latest
// version, when that version satisfies the whole filter. The function yields
// exactly that version, the newest across "MemoryNodes" and memory_liveness
// (at or before asOf when the read has one), for a liveness concept and a
// plain one alike. The whole compiled filter then runs on it in SQL: the
// concept, every payload term, the row-authorization terms and the staged-data
// conjunct. A row whose latest version stopped matching (renamed, archived,
// moved to another concept, staged, another owner's) is refused by that WHERE
// clause, which is where the key enumeration's recheck used to refuse it; the
// recheck still runs on what the scan returns. The declared order, the keyset
// predicate and the limit are applied above the scan as they were, over at
// most one row.
//
// BEFORE THE LOOKUP, BY DESIGN. A read that pins a row and also requires a
// payload term a lookup index serves (latestLookupKeys) is still one row, so
// it is read here and the term is judged on that row. The lookup would find
// the same id from the index and then probe the hypertable twice more. The
// newest-first walk and the Library scan decline every read that carries an id
// term, so their precedence does not meet this one.
//
// ACROSS REPLICAS. The function is STABLE: its two reads share the calling
// statement's snapshot, so a version committed between them cannot be half
// seen. What a connection keeps between calls is PLANS, never row values, and
// nothing is kept in this process: a read made after another replica's write
// committed returns that write, a write into a chunk created after the plan
// was made included (creating a chunk invalidates the plans that name the
// hypertable; TestSingleIdReadSeesAChunkCreatedAfterItsPlanWasCached). The
// result cache sits above this scan and is unchanged, so does
// ContextWithFreshRead, which bypasses it
// (TestFreshReadSeesAnotherReplicasWriteThisNodesCacheHasNotHeardAbout reads
// todoById, which takes this path).
//
// Tests (latest_scan_point_db_test.go): the rows against the latest-key
// enumeration for a plain concept, a liveness concept, asOf, a latest version
// the filter refuses, a stranger, a staged concept and a lookup term; what
// pins a read and what must not; and the plan.
func (e *MemQLEngine) latestPointScan(db *bun.DB, rows *[]memorynodes.MemoryNode, expr ExpressionNode, timestamp *time.Time) *bun.SelectQuery {
	id, pinned := latestPointID(expr, e.specBody)
	if !pinned {
		return nil
	}
	// NULL is the function's "no cutoff".
	var asOf any
	if timestamp != nil {
		asOf = timestamp.UTC()
	}
	return db.NewSelect().Model(rows).
		ModelTableExpr("public.memql_latest_node(?::text, ?::timestamptz) AS mn", id, asOf)
}

// latestPointID is the one row id expr requires, as the stored id the filter
// compares against, when it requires exactly one (see latestPointScan).
func latestPointID(expr ExpressionNode, specBody func(name string) ExpressionNode) (string, bool) {
	concept, _, ids := latestScanTerms(expr, specBody)
	if concept == "" {
		return "", false
	}
	pinned := ""
	for _, term := range ids {
		if term.Operator != OpEq || term.TextConcat != nil {
			continue
		}
		value, isString := term.Value.(string)
		if !isString {
			// An id compared with another field pins nothing. The filter
			// still judges it on the row.
			continue
		}
		// The filter's own resolution of the same term (compileIdComparison),
		// so the function is asked for exactly the id the WHERE clause
		// compares. An id this cannot resolve under the read's concept pins
		// nothing, and the read keeps the statement it built before.
		id, err := resolveFullId(strings.TrimSpace(value), concept)
		if err != nil {
			return "", false
		}
		if pinned != "" && pinned != id {
			return "", false
		}
		pinned = id
	}
	return pinned, pinned != ""
}
