package memql

import (
	"context"
	"strings"
	"time"

	"github.com/uptrace/bun"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

// payloadLookupTerm is a required equality or membership term on one payload
// field. Every accepted value is a set string.
type payloadLookupTerm struct {
	field  string
	values []string
}

// payloadLookupTermOf reads a comparison as a lookup term when it can narrow
// a lookup (see latestLookupKeys for what is refused, and why).
func payloadLookupTermOf(n *ComparisonExpression) (payloadLookupTerm, bool) {
	if len(n.Field.Parts) != 2 || !strings.EqualFold(strings.TrimSpace(n.Field.Parts[0]), "payload") {
		return payloadLookupTerm{}, false
	}
	field := strings.TrimSpace(n.Field.Parts[1])
	if field == "" {
		return payloadLookupTerm{}, false
	}
	var members []any
	switch n.Operator {
	case OpEq:
		members = []any{n.Value}
	case OpIn:
		var hasUnset bool
		var err error
		members, hasUnset, err = splitUnsetMembers(n.Value)
		if err != nil || hasUnset {
			return payloadLookupTerm{}, false
		}
	default:
		return payloadLookupTerm{}, false
	}
	if len(members) == 0 {
		return payloadLookupTerm{}, false
	}
	values := make([]string, 0, len(members))
	for _, member := range members {
		value, ok := member.(string)
		if !ok || isUnsetValue(value) {
			return payloadLookupTerm{}, false
		}
		values = append(values, value)
	}
	return payloadLookupTerm{field: field, values: values}, true
}

// staged-data: GATE -- the lookup only narrows latestScanKeys' internal
// enumeration of keys. executeCombinedFilterQuery still applies the complete
// compiled predicate, the injected staged-data gate included, to every
// enumerated id's current row, and latestMatchingNodes still rechecks the true
// latest version.
//
// THE LOOKUP: ENUMERATE ONLY THE IDS A LOOKUP FINDS.
//
// latestScanKeys enumerates every id of the concept at its latest version and
// the filter runs on those rows afterwards, so a read that requires
// payload.emailDigest == D still reads every recipient's latest version to keep
// one (measured at 200,000 recipients: 804,053 buffers, about a second per
// read, hit or miss). When the filter REQUIRES a payload field to equal a set
// value or belong to a set-string list, and a lookup serves that field for the
// concept (payloadLookups), the enumeration starts from the ids carrying one of
// the accepted values on some version, each taken at its latest version.
//
// TWO PLACES HOLD A LOOKUP'S VERSIONS (2026-11-29). Two lookups are partial
// indexes on "MemoryNodes" (the work journal and the sign-in session, whose
// readers need exact answers). The other 27 are keys of one shared table,
// memory_lookup, which the database keeps in step through triggers
// (component/database/memory-nodes/lookup_table.go). Every index is copied to
// every chunk and planned by every read of the hypertable, so 27 indexes that
// served one feature each made the planning of every read cost about three
// times what it does without them (2.28 against 0.75 ms locally, at 45 against
// 13 indexes); a lookup through the table is one descent of one ordinary index,
// however many chunks there are. Which place a read uses is lookupPlace's to
// say: the index until the cluster's switch is on, the table after, and the
// whole concept when the switch is on and a key is still being refilled (its
// index may be gone).
//
// IT RETURNS THE SAME ROWS, BY CONSTRUCTION, through either place. A row the
// read returns is an id whose latest version satisfies the whole filter, so
// that version carries an accepted value for every required term -- and it is
// a version of the id, so the lookup finds the id. Dropping ids the lookup does
// not find drops only rows the filter would have dropped: same rows, order,
// page, and cursor. Both places hold every version, so they also find ids by
// values they no longer carry; those are enumerated at their latest version and
// the filter rejects them there, as it did before. Nothing here returns a
// version -- only an id, read again at its latest -- so a stale version can
// never match.
//
// WHAT CANNOT NARROW THE LOOKUP:
//   - a term under OR or NOT, or inside any other wrapper: it is not required.
//     The one wrapper that is looked inside is a spec or trait applied at a
//     top-level AND position, whose body's top-level conjuncts are required as
//     the read's own are (latestScanTerms);
//   - != and exclusion: a lookup finds versions carrying an accepted value;
//   - an UNSET value ("" or nil): every version written before a field was set
//     lacks it, so the ids "lacking" a value are the concept's history -- after
//     a backfill, every id it had;
//   - anything but a string: the lookup compares the TEXT extraction, which
//     agrees with the typed comparison only for strings (5.0 is not the text of
//     5, so an id whose latest version matches could go unfound);
//   - a nested path: no lookup leads with one.
//
// ONLY A SERVED TERM IS READ IN THE LOOKUP, AND ONLY OF THE FINEST GRAIN.
//
// The index form visits every VERSION in its range, and a term in its WHERE
// clause that no index answers is read from each of those versions' payloads:
// a heap fetch and a TOAST read per version. So a term is ANDed into the lookup
// only when a lookup serves it, and every other required term is decided by
// the filter on each found id's latest version -- once per id, not once per
// version. Without a lookup serving at least one term there is no lookup at
// all: reading every version's payload is the cost the latest-key enumeration
// exists to avoid (a heartbeat concept carries hundreds of thousands of
// versions of a few ids).
//
// This used to AND every required term, on the reasoning that each can only
// narrow. That is true of the ids and wrong about the cost. Production's
// cluster owner owns every pipeline run, so the owner index's range for them
// is the run history, and workRunsForGoal read the goalId of every historical
// version in it until the request pool cancelled it at eight seconds
// (2026-10-29, SQLSTATE 57014).
//
// When terms of both grains are served, only the fine ones are ANDed
// (payloadLookup.coarse). The planner cannot choose between two lookup
// indexes: PostgreSQL ignores a partial index's statistics when it estimates
// a payload equality, so both ranges cost the default selectivity and the tie
// goes to whichever index it considers first. Measured after ANALYZE: the
// owner index, with the goal term as a per-version filter. Leaving the coarse
// term to the filter leaves the planner one index to use. A coarse term alone
// still starts a lookup -- one person's runs among many system runs, the read
// its index was built for -- unless the read is a newest-first feed the term
// decides, which latestScanWalk walks to its page instead. Through the table
// the same grains apply, and two fine terms are each one range of its key,
// intersected: an id must carry each value, on any of its versions, which can
// only add candidates the latest version then rejects.
//
// TestWorkRunReadsDoNotScanTheOwnersHistory holds both rules to the real SQL.
//
// The drivers are scanDrivers': the filter's own terms, or for a session in a
// deployable whose read no fine term serves, its Work destination.
//
// The latest version of each found id is a LATERAL probe of the latest-row
// index, so the plan is the matching lookup ranges plus one probe per id
// whatever the statistics say: the same fence the payload probe in
// executeCombinedFilterQuery relies on.
func (e *MemQLEngine) latestLookupKeys(concept string, drivers []lookupDriver, idFilters []compiledExpression, timestamp *time.Time) *bun.SelectQuery {
	if len(drivers) == 0 {
		return nil
	}
	place, keys := e.lookupPlace(concept, drivers)
	db := e.database()
	var lookup *bun.SelectQuery
	switch place {
	case lookupInIndex:
		lookup = db.NewSelect().Model((*memorynodes.MemoryNode)(nil)).Column("id").Distinct().
			Where("concept = ?", concept)
		for _, driver := range drivers {
			term := driver.term
			if len(term.values) == 1 {
				lookup = lookup.Where("(payload->>?) = ?", term.field, term.values[0])
			} else {
				lookup = lookup.Where("(payload->>?) IN (?)", term.field, bun.In(term.values))
			}
			// A partial index is usable only when the query implies its
			// predicate, so its equalities are spelled out. The read requires
			// each of them (payloadLookupFor), and the index answers them for
			// free: none is read from a payload.
			for _, equality := range driver.lookup.partial {
				lookup = lookup.Where("(payload->>?) = ?", equality.field, equality.value)
			}
		}
		// An id never changes across versions, so an id term holds for every
		// version of a row exactly when it holds for the latest.
		for _, filter := range idFilters {
			lookup = lookup.Where(filter.sql, filter.args...)
		}
		if timestamp != nil {
			lookup = lookup.Where(`"createdAt" <= ?`, timestamp.UTC())
		}
	case lookupInTable:
		// One range of the table's primary key per term: (key, value) leads
		// it, and a key's condition (open rooms only, succeeded runs only)
		// is part of the key, so nothing else is spelled out.
		for i, driver := range drivers {
			term := driver.term
			q := db.NewSelect().TableExpr("memory_lookup").Column("id").Where("key = ?", keys[i])
			if len(term.values) == 1 {
				q = q.Where("value = ?", term.values[0])
			} else {
				q = q.Where("value IN (?)", bun.In(term.values))
			}
			for _, filter := range idFilters {
				q = q.Where(filter.sql, filter.args...)
			}
			if timestamp != nil {
				q = q.Where("created_at <= ?", timestamp.UTC())
			}
			if lookup == nil {
				lookup = q
			} else {
				lookup = lookup.Intersect(q)
			}
		}
		if len(drivers) == 1 {
			lookup = lookup.Distinct()
		}
	default:
		return nil
	}
	latest := `CROSS JOIN LATERAL (SELECT id, "createdAt" FROM "MemoryNodes" WHERE concept = ? AND id = lookup.id`
	args := []any{concept}
	if timestamp != nil {
		latest += ` AND "createdAt" <= ?`
		args = append(args, timestamp.UTC())
	}
	latest += ` ORDER BY "createdAt" DESC LIMIT 1) AS latest`
	return db.NewSelect().TableExpr("(?) AS lookup", lookup).
		ColumnExpr(`latest.id, latest."createdAt"`).
		Join(latest, args...)
}

// lookupPlaceKind is where a lookup reads the ids carrying a value.
type lookupPlaceKind int

const (
	// lookupNowhere: no lookup; the read enumerates the whole concept.
	lookupNowhere lookupPlaceKind = iota
	// lookupInIndex: the lookup's partial index on "MemoryNodes".
	lookupInIndex
	// lookupInTable: memory_lookup, one key per driver.
	lookupInTable
)

// lookupPlace says where drivers read for concept, and for the table each
// driver's key.
//
//   - A lookup with no key in memorynodes.LookupKeys is an index, always (the
//     work journal and the sign-in session).
//   - A lookup with keys reads its index until this node has read the cluster's
//     switch as on: before then the index exists and the table may still be
//     filling. The switch turns on only once every key is ready and every
//     running node has said it reads the table, and the indexes are dropped a
//     minute later (memorynodes.EnableLookupTableReadsWhenReady), so a node
//     whose copy of the switch is a few seconds old still finds its index.
//   - With the switch on, a lookup whose key is ready reads the table, and one
//     whose key is being refilled reads nowhere: its index may be gone, and the
//     index form without its index reads every version's payload, where the
//     whole concept costs only its latest versions. Slow, never wrong.
//
// No concept is served both ways (TestEveryLookupIsAnIndexOrKeysForEachConcept),
// so the drivers of one read agree; drivers that did not would read nowhere.
func (e *MemQLEngine) lookupPlace(concept string, drivers []lookupDriver) (lookupPlaceKind, []int16) {
	keys := make([]int16, len(drivers))
	keyed := 0
	for i, driver := range drivers {
		if key, ok := memorynodes.LookupKeyFor(concept, driver.lookup.field, lookupEqualities(driver.lookup.partial)); ok {
			keys[i] = key
			keyed++
		}
	}
	switch {
	case keyed == 0:
		return lookupInIndex, nil
	case keyed != len(drivers):
		return lookupNowhere, nil
	}
	state := e.lookupTable.Load()
	if state == nil || !state.Reads {
		return lookupInIndex, nil
	}
	for _, key := range keys {
		if !state.Ready[key] {
			return lookupNowhere, nil
		}
	}
	return lookupInTable, keys
}

// lookupEqualities is a lookup's partial condition as the key list spells it.
func lookupEqualities(partial []payloadEquality) []memorynodes.LookupEquality {
	out := make([]memorynodes.LookupEquality, len(partial))
	for i, equality := range partial {
		out[i] = memorynodes.LookupEquality{Field: equality.field, Value: equality.value}
	}
	return out
}

// lookupDriver is a required term a lookup reads its range through, with the
// index that serves it.
type lookupDriver struct {
	term   payloadLookupTerm
	lookup payloadLookup
}

// scanDrivers is what a latest-key read of concept starts from: the filter's
// required terms a lookup serves (lookupDrivers), or, for a session in a
// deployable, its Work destination when none of those terms is of the finest
// grain and the lookup table can serve the destination now (workScopeDriver).
// latestScanWalk and latestScanKeys both ask it, so the walk is never taken
// for a read the destination starts.
//
// A DEPLOYABLE'S READ STARTS FROM ITS DESTINATION WHEN NOTHING FINER DOES
// (2026-12-08). Work is kept apart by destination (work_scope.go), and the
// destination was decided only on the rows a read had already reached. A run
// feed is walked through the owner's versions in every destination, so a
// deployable where the owner has few runs cost the owner's whole history: an
// installed deployable's page on production read a cluster owner's run
// history every twenty seconds and hit the eight-second statement timeout
// (8.15 s, against 1.45 s for the same feed in MemQL OS). The fixture of
// TestWorkRunReadsDoNotScanTheOwnersHistory measures about 50,000 buffers for
// that walk through a destination with no runs, and 3 from the key.
//
//   - Why only when no fine term serves the read: a fine term (a goal, a run's
//     journal) already bounds the read to a few ids, and the destination is
//     checked on their latest versions (workScopeScan). Read beside it, the
//     destination's range would be intersected in full, which costs the
//     destination's history. A coarse term (the run owner) is dropped for the
//     destination, as it is for any fine term (latestLookupKeys).
//   - Why only through the table, and only for a ready key: the key has no
//     index (a new lookup never adds one to "MemoryNodes"), so before the
//     cluster's switch its index form would read every version's payload, and
//     a key being filled reads the whole concept. Either way the read keeps
//     the plan it had, which is slow and never wrong.
//   - Why the same rows: the destination cut admits a run only when its
//     latest version carries the destination, and the key holds an entry for
//     every stored version that carries one (the triggers write it with the
//     version), so every run the cut admits is in the key's range. The
//     filter, the destination cut and the row gate still decide each found id
//     at its latest version, which drops another person's run in the same
//     destination and a run found through an older version only.
//   - What it costs: the destination's runs, every owner's, read at their
//     latest versions, then sorted. A deployable whose own history grows
//     large pays that history on every page; MemQL OS never takes this path.
//
// Tests: TestADeployablesWorkReadStartsFromItsDestination (the choice) and
// TestWorkRunReadsDoNotScanTheOwnersHistory (rows, pages and cost).
func (e *MemQLEngine) scanDrivers(ctx context.Context, concept string, terms []payloadLookupTerm) []lookupDriver {
	drivers := lookupDrivers(concept, terms)
	for _, driver := range drivers {
		if !driver.lookup.coarse {
			return drivers
		}
	}
	if destination, ok := e.workScopeDriver(ctx, concept); ok {
		return []lookupDriver{destination}
	}
	return drivers
}

// lookupDrivers is the required terms a lookup reads its range through: the
// ones a lookup index serves, the fine-grained in preference to the coarse
// (see latestLookupKeys). Empty when no index serves any of them.
func lookupDrivers(concept string, terms []payloadLookupTerm) []lookupDriver {
	var fine, coarse []lookupDriver
	for _, term := range terms {
		lookup, served := payloadLookupFor(concept, term, terms)
		switch {
		case !served:
		case lookup.coarse:
			coarse = append(coarse, lookupDriver{term, lookup})
		default:
			fine = append(fine, lookupDriver{term, lookup})
		}
	}
	if len(fine) > 0 {
		return fine
	}
	return coarse
}
