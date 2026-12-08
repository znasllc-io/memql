package memql

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/lib/pq"
	"github.com/uptrace/bun"
	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

// Work shares one time-series journal across product installations. A missing
// stamp is the original OS scope; it is never widened to a wildcard.
var workScopedConcepts = []string{
	"v1:work:goal", "v1:work:run", "v1:work:step", "v1:work:approval",
	"v1:work:modelCall", "v1:work:observation", "v1:os:askConversation",
	"v1:calendar:calendarEvent", "v1:calendar:accountCalendarEvent",
	conversationEvidenceConcept, workAcknowledgementConcept,
}

func workScopedConcept(concept string) bool {
	for _, scoped := range workScopedConcepts {
		if scoped == concept {
			return true
		}
	}
	return false
}

func currentWorkScope(ctx context.Context) string {
	if ac, ok := auth.AccessFromContext(ctx); ok {
		return ac.WorkScope
	}
	return ""
}

// WorkScopeForConcept gives hand-written readers the same product boundary as
// a DSL scan. An empty string still selects just the legacy OS scope.
func WorkScopeForConcept(ctx context.Context, concept string) (string, bool) {
	return currentWorkScope(ctx), workScopedConcept(concept)
}

func workScopeAdmitsRow(ctx context.Context, concept string, payload []byte) bool {
	if concept == conceptLibraryArtifact {
		return workRecordAdmitsRow(ctx, payload)
	}
	if !workScopedConcept(concept) {
		return true
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(payload, &fields) != nil || fields == nil {
		return false
	}
	if stamp, ok := fields["workScope"]; ok {
		var scope string
		return json.Unmarshal(stamp, &scope) == nil && scope == currentWorkScope(ctx)
	}
	return currentWorkScope(ctx) == ""
}

// WorkDestinationWriteRefusal answers, for a caller that must know before it
// writes, whether the Work destination rules refuse this caller a write onto
// this stored row: a Work row kept in another destination, or the Library's
// record of Work from a session for a deployable. The transfer of a leaver's
// rows asks it (integrations/identity ownership_transfer.go): it lists a
// person's rows from the table, in every destination, and a row the write
// would refuse is left with its reason rather than stopping the transfer half
// way. It asks workScopeAdmitsRow, the function the write's own guard and
// every read ask, so its answer is the write's
// (TestWorkDestinationWriteRefusalIsWhatTheWriteReturns). nil says only that
// these rules do not refuse it: the tier, the client boundary and the rest of
// executeWrite still decide the write.
func (e *MemQLEngine) WorkDestinationWriteRefusal(ctx context.Context, concept string, stored map[string]any) error {
	payload, err := json.Marshal(stored)
	if err != nil {
		return fmt.Errorf("read the stored row's Work destination: %w", err)
	}
	if !workScopeAdmitsRow(ctx, concept, payload) {
		return errWorkScope
	}
	return nil
}

// Scope the candidates before keyset pagination and LIMIT. An unbound filter
// may reach a protected row even when no concept appeared in its syntax.
func workScopeScan(ctx context.Context, q *bun.SelectQuery, concept string) *bun.SelectQuery {
	if concept == "" {
		q = q.Where(`(mn.concept NOT IN (?) OR COALESCE(mn.payload->>'workScope','')=?)`, bun.In(workScopedConcepts), currentWorkScope(ctx))
		if currentWorkScope(ctx) != "" {
			q = q.Where(`(mn.concept <> ? OR NOT (`+workRecordSQL+`))`, conceptLibraryArtifact, workRecordPrefixes())
		}
		return q
	}
	if workScopedConcept(concept) {
		return q.Where(`COALESCE(mn.payload->>'workScope','')=?`, currentWorkScope(ctx))
	}
	return workRecordScan(ctx, q, concept)
}

// workScopeDriver is the session's Work destination as a lookup driver, for
// scanDrivers (latest_scan_lookup.go, which says when and why a read starts
// from it). It answers only for a deployable's session (MemQL OS writes no
// destination, so its rows have no entries to find), on a kind whose
// destination is a lookup (today the run, key 34), and only while this node
// reads that key from the lookup table: past the cluster's switch, with the
// key ready. Anywhere else the read keeps the plan it had, and workScopeScan
// and the row gate decide the destination on the rows it reaches, as before.
func (e *MemQLEngine) workScopeDriver(ctx context.Context, concept string) (lookupDriver, bool) {
	scope := currentWorkScope(ctx)
	if scope == "" || !workScopedConcept(concept) {
		return lookupDriver{}, false
	}
	term := payloadLookupTerm{field: "workScope", values: []string{scope}}
	lookup, ok := payloadLookupFor(concept, term, nil)
	if !ok {
		return lookupDriver{}, false
	}
	driver := lookupDriver{term: term, lookup: lookup}
	if place, _ := e.lookupPlace(concept, []lookupDriver{driver}); place != lookupInTable {
		return lookupDriver{}, false
	}
	return driver, true
}

var errWorkScope = errors.New("work is unavailable in this scope")

func stampWorkScope(ctx context.Context, concept string, delta, prior map[string]any, existed bool) error {
	if !workScopedConcept(concept) {
		return nil
	}
	scope := currentWorkScope(ctx)
	if supplied, ok := delta["workScope"]; ok && supplied != scope {
		return errWorkScope
	}
	if stored, ok := prior["workScope"]; existed && ((ok && stored != scope) || (!ok && scope != "")) {
		return errWorkScope
	}
	if scope != "" {
		delta["workScope"] = scope
	}
	return nil
}

// A child is created under its parent's scope. In particular, a server-only
// mutation invoked on behalf of an end user cannot attach a fresh run, goal or
// journal record to a parent that belongs to another product environment.
var workParentReferences = map[string]map[string]string{
	conversationEvidenceConcept: {"conversationId": "v1:os:askConversation"},
	workAcknowledgementConcept:  {"sourceRunId": "v1:work:run"},
	"v1:work:goal":              {"parentRunId": "v1:work:run"},
	"v1:work:run":               {"goalId": "v1:work:goal", "parentRunId": "v1:work:run", "forkedFromRunId": "v1:work:run"},
	"v1:work:step":              {"runId": "v1:work:run"},
	"v1:work:approval":          {"runId": "v1:work:run"},
	"v1:work:modelCall":         {"runId": "v1:work:run"},
	"v1:work:observation":       {"runId": "v1:work:run"},
}

// staged-data: MUST-NOT-GATE -- this read checks the immutable parent scope
// before writing a child. It never releases the parent to the caller.
//
// The read is spelled as a model read (Model with ModelTableExpr) and not as a
// bare TableExpr, here and in validateWorkRecord and storedWorkDestination. The
// rows are the same. The read-site sweep finds a hand-rolled read by that
// spelling (staged_read_site_classification_test.go, rule B), and a read it
// does not find is held to no verdict: the marker above would then be reported
// as left behind, and the next change to this read would be judged by nobody.
func (e *MemQLEngine) validateWorkParents(ctx context.Context, concept string, prior, final map[string]any) error {
	scope := currentWorkScope(ctx)
	for field, target := range workParentReferences[concept] {
		ref, _ := final[field].(string)
		if ref == "" || ref == prior[field] {
			continue
		}
		id, err := resolveFullId(ref, target)
		if err != nil {
			return errWorkScope
		}
		var parentScope string
		err = e.database().NewSelect().Model((*memorynodes.MemoryNode)(nil)).
			ModelTableExpr("public.memql_latest_node(?::text, NULL::timestamptz) AS mn", id).
			ColumnExpr("COALESCE(mn.payload->>'workScope','')").
			Where("mn.concept = ?", target).Scan(ctx, &parentScope)
		if errors.Is(err, sql.ErrNoRows) {
			// The original OS journal allows a detached or external parent
			// reference. A product child always requires a persisted parent.
			if scope == "" {
				continue
			}
			return errWorkScope
		}
		if err != nil {
			return fmt.Errorf("check Work parent scope: %w", err)
		}
		if parentScope != scope {
			return errWorkScope
		}
	}
	return nil
}

// THE LIBRARY'S RECORD OF A WORK ROW FOLLOWS THE ROW.
//
// The Library is the person's and is read from every destination. It also
// keeps an index row (v1:library:artifact) for things that are not files, and
// the promotion that makes one copies the source's title into it. When the
// source is a Work row (a calendar event today), that title is Work, and
// through the Library it was readable from every destination with no
// capability and no special path.
//
// Two rules, and together they need no stamp on the record and no backfill:
//
//   - a record whose source is a Work row is MemQL OS's. A session for a
//     deployable does not read it or change it: workRecordAdmitsRow in the row
//     gate, which every read, write, subscription and builtin source row
//     passes, and the same test in SQL (workRecordScan, and the Library's own
//     owner walk in latest_library_scan.go), because a page is cut in SQL
//     before the gate runs and a gate-only rule would return short pages that
//     read as the end of the list;
//   - the Library keeps no record of a deployable's Work, whoever asks for
//     one (validateWorkRecord). So every such record that exists is MemQL
//     OS's, which is what makes the first rule true of every row stored
//     before destinations existed.
//
// What decides is the SOURCE the record names, never its `kind`: a kind is a
// label its writer chose. A source is a canonical id, `<concept>:<short id>`,
// so the test is a prefix test, the same one in Go and in SQL.
//
// MemQL OS pays nothing: with no destination the gate returns before it reads
// the payload, and no scan gains a condition
// (TestTheLibraryRuleAddsNothingToAMemQLOSScan).
//
// Known limitation, on purpose: a deployable's calendar events have no
// Library record, in the deployable or in MemQL OS. Showing them in a
// deployable's own Library needs the record to carry a destination, which is
// a field on a concept with stored rows and a rule for every Library reader.
//
// Regressions: work_scope_library_record_db_test.go.
const workRecordSourceField = "sourceConceptRef"

// workRecordSQL is true of a Library record whose source is a Work row. `^@`
// is starts_with as an operator: a byte prefix test with no pattern language.
const workRecordSQL = `COALESCE(mn.payload->>'` + workRecordSourceField + `','') ^@ ANY(?::text[])`

func workRecordPrefixes() any {
	prefixes := make([]string, len(workScopedConcepts))
	for i, scoped := range workScopedConcepts {
		prefixes[i] = scoped + ":"
	}
	return pq.Array(prefixes)
}

// workRecordSource names the Work kind a source reference is a row of, or "".
func workRecordSource(ref string) string {
	for _, scoped := range workScopedConcepts {
		if strings.HasPrefix(ref, scoped+":") {
			return scoped
		}
	}
	return ""
}

func workRecordAdmitsRow(ctx context.Context, payload []byte) bool {
	if currentWorkScope(ctx) == "" {
		return true
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(payload, &fields) != nil || fields == nil {
		return false
	}
	// A source that is not text names no row, of Work or of anything else,
	// and SQL reads it the same way.
	var source string
	_ = json.Unmarshal(fields[workRecordSourceField], &source)
	return workRecordSource(source) == ""
}

// workRecordScan is workRecordAdmitsRow in SQL, for a read bound to the
// Library's index. Only a session with a destination carries it.
func workRecordScan(ctx context.Context, q *bun.SelectQuery, concept string) *bun.SelectQuery {
	if concept != conceptLibraryArtifact || currentWorkScope(ctx) == "" {
		return q
	}
	return q.Where(`NOT (`+workRecordSQL+`)`, workRecordPrefixes())
}

// validateWorkRecord refuses a Library record of a deployable's Work. It
// judges the row about to be stored, on a create and whenever the source
// changes; a write that leaves the source alone reads nothing.
//
// A source row that does not exist is allowed in MemQL OS, as it was before
// destinations existed: no row is no deployable's row. The promotion runs
// after the event is stored, so it always finds one.
//
// staged-data: MUST-NOT-GATE -- this read asks which destination the source
// row is stored in before a record of it is written. It releases nothing of
// the row to the caller.
func (e *MemQLEngine) validateWorkRecord(ctx context.Context, prior, final map[string]any) error {
	ref, _ := final[workRecordSourceField].(string)
	if workRecordSource(ref) == "" || ref == prior[workRecordSourceField] {
		return nil
	}
	if currentWorkScope(ctx) != "" {
		return errWorkScope
	}
	var stamp string
	err := e.database().NewSelect().Model((*memorynodes.MemoryNode)(nil)).
		ModelTableExpr("public.memql_latest_node(?::text, NULL::timestamptz) AS mn", ref).
		ColumnExpr("COALESCE(mn.payload->>'workScope','')").Scan(ctx, &stamp)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("check the destination of a Library record's source: %w", err)
	}
	if stamp != "" {
		return errWorkScope
	}
	return nil
}
