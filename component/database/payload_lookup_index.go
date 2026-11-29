package database

import (
	"context"
	"log/slog"
	"strings"

	"github.com/uptrace/bun"
)

// A PAYLOAD LOOKUP INDEX is ((payload->>'<field>'), concept, id, "createdAt"
// DESC), partial on the concepts it serves.
//
// The leading key finds the versions carrying one value of the field; the
// latest-row key after it keeps those versions in (concept, id) order, so the
// ids carrying one value are a single index range, read in id order with no
// sort (and skipped across duplicates by TimescaleDB's SkipScan). That order is
// what keeps the planner on this index rather than on the concept's whole
// latest-row range when a reader asks for the DISTINCT ids: measured on
// chunks without statistics, the two older payload indexes that end at the
// field lost exactly that choice.
//
// component/memql's payloadLookups names every index of this shape, and
// TestPayloadLookupsAreTheMigratedLookupIndexes holds the two lists equal: a
// concept read whose filter requires the field to equal a value enumerates only
// the ids this range holds (latestScanKeys) instead of every id of the concept.
//
// Built and verified through ensureNamedWorkIndex: the session build lock, one
// transaction per chunk on a hypertable, and a re-inspection of every chunk
// before the migration reports success.
//
// NO NEW INDEX OF THIS SHAPE (2026-11-29). Twenty-seven of the twenty-nine are
// replaced by keys of the lookup table and dropped by its job once reads have
// moved (memory-nodes/lookup_table.go); the old migrations still build them on
// a new database, which the job then drops. Only the work journal's and the
// sign-in session's stay. A new lookup is a key of the lookup table:
// TestMemoryNodesCarriesOnlyTheReviewedIndexes (component/memql) fails the
// build on a new index on "MemoryNodes".

// lookupEquality is one payload field equal to one string: a further partial
// condition on a lookup index, so it holds a small slice of a large concept
// (component/memql's payloadLookup.partial says when a read may use one).
type lookupEquality struct {
	field, value string
}

// payloadLookupIndexPredicates renders the partial predicate as Postgres
// deparses it on the root, and as TimescaleDB folds it when it copies the index
// onto a chunk. Measured on TimescaleDB 2.27 (PostgreSQL 16): a further
// equality joins the concept list as `((<concepts>) AND ((payload ->>
// '<field>'::text) = '<value>'::text))`, and only the array is folded.
func payloadLookupIndexPredicates(concepts []string, partial ...lookupEquality) (root, folded string) {
	quoted := make([]string, len(concepts))
	for i, concept := range concepts {
		quoted[i] = "'" + concept + "'::text"
	}
	root = "(concept = ANY (ARRAY[" + strings.Join(quoted, ", ") + "]))"
	folded = "(concept = ANY ('{" + strings.Join(concepts, ",") + "}'::text[]))"
	if len(partial) == 0 {
		return root, folded
	}
	conditions := make([]string, len(partial))
	for i, equality := range partial {
		conditions[i] = "((payload ->> '" + equality.field + "'::text) = '" + equality.value + "'::text)"
	}
	rest := " AND " + strings.Join(conditions, " AND ")
	return "(" + root + rest + ")", "(" + folded + rest + ")"
}

// payloadLookupIndexMatches reports whether an index is exactly the lookup
// index for field over concepts, on the root or on a chunk.
func payloadLookupIndexMatches(field string, concepts []string, partial ...lookupEquality) func(indexFacts) bool {
	root, folded := payloadLookupIndexPredicates(concepts, partial...)
	return func(f indexFacts) bool {
		return f.Method == "btree" && f.Partial && f.Expression &&
			(f.Predicate == root || f.Predicate == folded) &&
			f.Expressions == "(payload ->> '"+field+"'::text)" && len(f.KeyColumns) == 4 &&
			f.KeyColumns[0] == "" && f.KeyColumns[1] == "concept" && f.KeyColumns[2] == "id" && f.KeyColumns[3] == "createdAt" &&
			len(f.KeyDescending) == 4 && !f.KeyDescending[0] && !f.KeyDescending[1] && !f.KeyDescending[2] && f.KeyDescending[3]
	}
}

// ensurePayloadLookupIndex builds the lookup index for field over concepts
// under name, or verifies the one already there.
func ensurePayloadLookupIndex(ctx context.Context, db *bun.DB, logger *slog.Logger, table, name, field string, concepts []string, partial ...lookupEquality) error {
	root, _ := payloadLookupIndexPredicates(concepts, partial...)
	return ensureNamedWorkIndex(ctx, db, logger, table, name,
		`((payload->>'`+field+`'),concept,id,"createdAt" DESC)`, root, payloadLookupIndexMatches(field, concepts, partial...))
}
