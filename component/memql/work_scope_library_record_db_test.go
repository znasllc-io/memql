package memql

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/provenance"
	"github.com/znasllc-io/memql/core/id"
)

// work_scope_library_record_db_test.go -- the Library's record of a Work row
// follows the row.
//
// Work is kept apart by destination: MemQL OS, and each installed
// deployable. The Library is not. It is the person's, and a session for a
// deployable reads it like any other. The Library also keeps an index row for
// things that are not files, and one of them is a calendar event: the
// promotion copies the event's title and id into a v1:library:artifact row.
// A calendar event is Work. So the title of an event made in MemQL OS was
// readable from every deployable's session, and the title of an event made in
// a deployable was readable from MemQL OS, with no capability and no special
// path: a Library list.
//
// The rule has two halves, and neither costs MemQL OS a read it did not make
// before:
//
//   - a record whose source is a Work row is MemQL OS's. A deployable's
//     session does not read it, by any path, and its pages are not starved by
//     the ones it cannot read;
//   - the Library keeps no record of a deployable's Work, whoever asks it to.
//     So every record of Work that exists is MemQL OS's, which is what makes
//     the first half true of every row already stored.
//
// What decides is the SOURCE the record names, never its `kind`: a kind is a
// label the writer chose.

const libraryRecordDeployable = "site:canvas:production"

type libraryRecordWorld struct {
	t     *testing.T
	e     *MemQLEngine
	owner string
	// os is the person's MemQL OS session, and deployable is the same
	// person's session for a deployable.
	os         context.Context
	deployable context.Context
	scoped     *auth.AccessContext
}

func newLibraryRecordWorld(t *testing.T, e *MemQLEngine) *libraryRecordWorld {
	t.Helper()
	os := askTestActor()
	ac, _ := auth.AccessFromContext(os)
	scoped := *ac
	scoped.WorkScope = libraryRecordDeployable
	return &libraryRecordWorld{
		t: t, e: e, owner: ac.UserId, os: os, scoped: &scoped,
		deployable: auth.ContextWithAccessAsGiven(os, &scoped),
	}
}

func (w *libraryRecordWorld) mutate(ctx context.Context, name string, args map[string]any) error {
	w.t.Helper()
	call, err := parser.RenderCall(name, args)
	require.NoError(w.t, err)
	_, err = w.e.Execute(ctx, "mutation "+call)
	return err
}

func (w *libraryRecordWorld) rows(ctx context.Context, query string) []map[string]any {
	w.t.Helper()
	res, err := w.e.Execute(ctx, query)
	require.NoError(w.t, err, query)
	return MaterializeRows(res)
}

func (w *libraryRecordWorld) titles(ctx context.Context, query string) []string {
	w.t.Helper()
	var out []string
	for _, row := range w.rows(ctx, query) {
		out = append(out, fmt.Sprint(row["title"]))
	}
	return out
}

// event makes a calendar event in the session's own destination and returns
// its full id, which is what the promotion hands the Library as the source.
func (w *libraryRecordWorld) event(ctx context.Context, title string) string {
	w.t.Helper()
	eventID := "evt-" + id.NewShortId()
	require.NoError(w.t, w.mutate(ctx, "createCalendarEvent", map[string]any{
		"eventId": eventID, "title": title, "startsAt": "2027-01-10T15:00:00Z",
	}))
	return "v1:calendar:calendarEvent:" + eventID
}

// record writes the Library's index row for a source the way the promotion
// does: the engine's own write, on the owner's behalf.
func (w *libraryRecordWorld) record(ctx context.Context, source, lens, kind, title string) error {
	w.t.Helper()
	return w.mutate(auth.ContextWithInternalOrigin(ctx), "createArtifact", map[string]any{
		"sourceConceptRef": source, "ownerUserId": w.owner, "lens": lens, "kind": kind,
		"source": "agent_generated", "title": title,
	})
}

func (w *libraryRecordWorld) note() string { return "v1:notes:note:note-" + id.NewShortId() }

// change writes fields onto one stored record, the way any update of it
// arrives at the engine whatever construct carried it.
func (w *libraryRecordWorld) change(ctx context.Context, recordID, fields string) error {
	w.t.Helper()
	ctx = provenance.ContextWithProvenance(ctx, provenance.Direct("rawUpdate:"+conceptLibraryArtifact))
	_, _, err := w.e.executeWrite(ctx, MutationNode{Concept: conceptLibraryArtifact, ID: recordID, PayloadRaw: fields}, true)
	return err
}

func TestADeployablesSessionDoesNotReadTheLibrarysRecordOfMemQLOSWork(t *testing.T) {
	e, _, _ := sharedReadMergeEngine(t)
	w := newLibraryRecordWorld(t, e)

	event := w.event(w.os, "Dentist at three")
	require.NoError(t, w.record(w.os, event, "record", "calendar_event", "Dentist at three"))
	require.NoError(t, w.record(w.os, w.note(), "record", "note", "Shopping list"))
	// The kind is the writer's label. A record that calls itself a note and
	// names a conversation as its source is still a record of Work.
	conversation := "v1:os:askConversation:ask-" + id.NewShortId()
	require.NoError(t, w.record(w.os, conversation, "record", "note", "What we said about the budget"))

	const byLens = `query libraryArtifactsByLens(lens:"record")`
	require.ElementsMatch(t, []string{"Dentist at three", "Shopping list", "What we said about the budget"},
		w.titles(w.os, byLens), "MemQL OS reads its Library as it always has")

	require.Equal(t, []string{"Shopping list"}, w.titles(w.deployable, byLens),
		"a deployable's session reads the Library, and not its records of MemQL OS Work")
	require.Empty(t, w.rows(w.deployable, `query libraryArtifactsByKind(kind:"calendar_event")`))
	require.Empty(t, w.rows(w.deployable, fmt.Sprintf(`query libraryArtifactBySourceConceptRef(sourceConceptRef:%s)`, parser.QuoteString(event))))
	require.Empty(t, w.rows(w.deployable, fmt.Sprintf(`query libraryArtifactBySourceConceptRef(sourceConceptRef:%s)`, parser.QuoteString(conversation))))

	// By its id, which a page could have learned elsewhere.
	stored := w.rows(w.os, fmt.Sprintf(`query libraryArtifactBySourceConceptRef(sourceConceptRef:%s)`, parser.QuoteString(event)))
	require.Len(t, stored, 1)
	recordID := fmt.Sprint(stored[0]["id"])
	require.Len(t, w.rows(w.os, fmt.Sprintf(`query libraryArtifactById(artifactId:%s)`, parser.QuoteString(recordID))), 1)
	require.Empty(t, w.rows(w.deployable, fmt.Sprintf(`query libraryArtifactById(artifactId:%s)`, parser.QuoteString(recordID))))

	// As a live event on an open connection.
	payload := subPayload(t, map[string]any{"ownerUserId": w.owner, "sourceConceptRef": event, "title": "Dentist at three"})
	osAccess, _ := auth.AccessFromContext(w.os)
	require.Equal(t, SubscriptionDeny, AdmitSubscriptionRow(w.deployable, w.scoped, conceptLibraryArtifact, recordID, payload))
	require.NotEqual(t, SubscriptionDeny, AdmitSubscriptionRow(w.os, osAccess, conceptLibraryArtifact, recordID, payload))
	other := subPayload(t, map[string]any{"ownerUserId": w.owner, "sourceConceptRef": w.note(), "title": "Shopping list"})
	require.NotEqual(t, SubscriptionDeny, AdmitSubscriptionRow(w.deployable, w.scoped, conceptLibraryArtifact, "artifact-other", other),
		"a record of something that is not Work reaches a deployable's connection as before")

	// And it cannot change what it cannot read. The refusal is the row's, not
	// a write that found nothing: the same write from MemQL OS goes through.
	err := w.change(w.deployable, recordID, `{"summary":"Seen"}`)
	require.Error(t, err, "a deployable's session changed MemQL OS's record of an event")
	require.NotContains(t, err.Error(), "has no row")
	require.NoError(t, w.change(w.os, recordID, `{"summary":"Seen"}`))
	changed := w.rows(w.os, fmt.Sprintf(`query libraryArtifactById(artifactId:%s)`, parser.QuoteString(recordID)))
	require.Len(t, changed, 1)
	require.Equal(t, "Dentist at three", changed[0]["title"])
}

func TestTheLibraryKeepsNoRecordOfADeployablesWork(t *testing.T) {
	e, _, _ := sharedReadMergeEngine(t)
	w := newLibraryRecordWorld(t, e)

	theirs := w.event(w.deployable, "Launch review")
	ours := w.event(w.os, "Dentist at three")

	// The promotion runs with no destination, as the engine. It is refused
	// for the deployable's event, and so is everybody else who could ask.
	require.ErrorContains(t, w.record(w.os, theirs, "record", "calendar_event", "Launch review"), errWorkScope.Error())
	require.ErrorContains(t, w.record(context.Background(), theirs, "record", "calendar_event", "Launch review"), errWorkScope.Error())
	require.ErrorContains(t, w.record(w.deployable, theirs, "record", "calendar_event", "Launch review"), errWorkScope.Error())
	// A deployable's session does not index MemQL OS Work either: it cannot
	// read the event, so it has nothing true to say about it.
	require.ErrorContains(t, w.record(w.deployable, ours, "record", "calendar_event", "Dentist at three"), errWorkScope.Error())

	// The control: MemQL OS's own event is recorded, as before.
	require.NoError(t, w.record(w.os, ours, "record", "calendar_event", "Dentist at three"))
	// So is a source that names a row which does not exist yet. The Library
	// allowed that before destinations existed, and no row means no
	// deployable's row.
	require.NoError(t, w.record(w.os, "v1:calendar:calendarEvent:evt-"+id.NewShortId(), "record", "calendar_event", "Not made yet"))

	require.Empty(t, w.rows(w.os, fmt.Sprintf(`query libraryArtifactBySourceConceptRef(sourceConceptRef:%s)`, parser.QuoteString(theirs))),
		"MemQL OS's Library holds a record of a deployable's event")

	// A deployable's session still files what is not Work. A note it wrote
	// is recorded, and is the person's in every destination.
	written := w.note()
	require.NoError(t, w.record(w.deployable, written, "record", "note", "Written in the deployable"))
	for _, session := range []context.Context{w.os, w.deployable} {
		require.Len(t, w.rows(session, fmt.Sprintf(`query libraryArtifactBySourceConceptRef(sourceConceptRef:%s)`, parser.QuoteString(written))), 1)
	}

	// An existing record cannot be pointed at a deployable's Work afterwards.
	note := w.note()
	require.NoError(t, w.record(w.os, note, "record", "note", "Shopping list"))
	stored := w.rows(w.os, fmt.Sprintf(`query libraryArtifactBySourceConceptRef(sourceConceptRef:%s)`, parser.QuoteString(note)))
	require.Len(t, stored, 1)
	require.ErrorContains(t, w.change(auth.ContextWithInternalOrigin(w.os), fmt.Sprint(stored[0]["id"]),
		fmt.Sprintf(`{"sourceConceptRef":%q,"title":"Launch review"}`, theirs)), errWorkScope.Error())
}

// Where a record's source lives is read from the database. A read that fails
// has not said MemQL OS: the record is refused and the failure is named,
// never stored on a guess. The rule that every record of Work is MemQL OS's
// rests on this, for every row stored from here on.
func TestARecordWhoseSourceCannotBeCheckedIsRefused(t *testing.T) {
	e, _, _ := sharedReadMergeEngine(t)
	w := newLibraryRecordWorld(t, e)
	ours := w.event(w.os, "Dentist at three")
	record := map[string]any{workRecordSourceField: ours}

	// The control: the same question, answered, admits the record.
	require.NoError(t, e.validateWorkRecord(w.os, nil, record))

	unanswered, cancel := context.WithCancel(w.os)
	cancel()
	err := e.validateWorkRecord(unanswered, nil, record)
	require.ErrorIs(t, err, context.Canceled, "a record was admitted with its source's destination unread")
	require.ErrorContains(t, err, "check the destination of a Library record's source")
}

// A record of a deployable's Work cannot be made any more. One stored before
// the rule existed (a development database: no installation has run with
// destinations switched on) is still its owner's to put away from MemQL OS.
// A write that leaves the source alone is not asked where the source lives,
// and reads nothing to find out.
func TestARecordStoredBeforeTheRuleIsStillItsOwnersToPutAway(t *testing.T) {
	e, _, _ := sharedReadMergeEngine(t)
	w := newLibraryRecordWorld(t, e)

	theirs := w.event(w.deployable, "Launch review")
	short := "artifact-before-" + id.NewShortId()
	seedAuthorityFixture(t, e, conceptLibraryArtifact, short, map[string]any{
		"ownerUserId": w.owner, "sourceConceptRef": theirs, "title": "Launch review",
		"lens": "record", "kind": "calendar_event", "source": "agent_generated", "archived": false,
	})

	require.NoError(t, w.change(w.os, short, `{"archived":true}`), "MemQL OS could not archive a record stored before the rule")

	// Naming the same source again is not a change of source either.
	require.NoError(t, w.change(w.os, short, fmt.Sprintf(`{"sourceConceptRef":%q,"summary":"Kept"}`, theirs)))

	// Pointing it at another row of a deployable's Work is.
	another := w.event(w.deployable, "Retro")
	require.ErrorContains(t, w.change(auth.ContextWithInternalOrigin(w.os), short, fmt.Sprintf(`{"sourceConceptRef":%q}`, another)), errWorkScope.Error())
}

// A page is cut in SQL, and the row gate runs after it. A read that only the
// gate narrowed would fetch a window of the newest records, lose every one of
// them to the gate, and report an empty page: the end of the list, with the
// person's own records still below it. So the same rule is in the scan.
//
// The two queries take the two scans a Library read has: the general one, and
// the owner walk the Library's own lists use (latest_library_scan.go).
func TestADeployablesLibraryPageIsNotStarvedByRecordsItCannotRead(t *testing.T) {
	e, _, _ := readMergeTestEngine(t)
	e.config.MaxWindow = 3
	w := newLibraryRecordWorld(t, e)

	for _, lens := range []string{"record", "artifact"} {
		for i := 0; i < 2; i++ {
			require.NoError(t, w.record(w.os, w.note(), lens, "note", fmt.Sprintf("%s note %d", lens, i)))
			time.Sleep(2 * time.Millisecond)
		}
		// Newer than the notes, and more of them than the widest window.
		for i := 0; i < 6; i++ {
			require.NoError(t, w.record(w.os, w.event(w.os, "An event"), lens, "calendar_event", "An event"))
			time.Sleep(2 * time.Millisecond)
		}
	}

	for _, tc := range []struct{ name, query, lens string }{
		{"the general scan", `paginate(query libraryArtifactsByLens(lens:"record"), 2)`, "record"},
		{"the Library's owner walk", `paginate(query libraryArtifactsBrowse(), 2)`, "artifact"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.ElementsMatch(t, []string{tc.lens + " note 0", tc.lens + " note 1"}, w.titles(w.deployable, tc.query),
				"the page came back short of the person's own records")
			require.Equal(t, []string{"An event", "An event"}, w.titles(w.os, tc.query),
				"MemQL OS still reads the newest records first, the events among them")
		})
	}
}

// The scan and the row gate are one rule in two forms. A row the scan keeps
// and the gate refuses is a slot in a page with nothing in it; a row the scan
// drops and the gate would admit is a record its owner never sees. So both are
// asked about the same stored rows, the ones the schema would refuse to store
// among them, through a read bound to the Library and through one that names
// no concept.
func TestTheLibraryScanAndTheRowGateAgreeOnEveryStoredRow(t *testing.T) {
	e, db, _ := sharedReadMergeEngine(t)
	w := newLibraryRecordWorld(t, e)
	suffix := id.NewShortId()

	type stored struct {
		name    string
		concept string
		payload map[string]any
		// deployable: the row is one a deployable's session reads.
		deployable bool
	}
	record := func(name string, source any, deployable bool) stored {
		payload := map[string]any{"ownerUserId": w.owner, "title": name}
		if source != struct{}{} {
			payload["sourceConceptRef"] = source
		}
		return stored{name, conceptLibraryArtifact, payload, deployable}
	}
	rows := []stored{
		record("file", "v1:library:file:f-"+suffix, true),
		record("note", "v1:notes:note:n-"+suffix, true),
		record("no-source", struct{}{}, true),
		record("empty-source", "", true),
		record("event", "v1:calendar:calendarEvent:evt-"+suffix, false),
		record("account-event", "v1:calendar:accountCalendarEvent:evt-"+suffix, false),
		record("goal", "v1:work:goal:g-"+suffix, false),
		record("run", "v1:work:run:r-"+suffix, false),
		record("step", "v1:work:step:s-"+suffix, false),
		record("approval", "v1:work:approval:a-"+suffix, false),
		record("model-call", "v1:work:modelCall:m-"+suffix, false),
		record("observation", "v1:work:observation:o-"+suffix, false),
		record("conversation", "v1:os:askConversation:ask-"+suffix, false),
		record("evidence", conversationEvidenceConcept+":e-"+suffix, false),
		record("acknowledgement", workAcknowledgementConcept+":k-"+suffix, false),
		// Near misses. Each names no Work row.
		record("named-like-a-work-kind", "v1:work:runbook:rb-"+suffix, true),
		record("the-bare-concept", "v1:work:run", true),
		record("another-case", "V1:WORK:RUN:r-"+suffix, true),
		record("a-leading-space", " v1:work:run:r-"+suffix, true),
		record("a-work-kind-further-in", "x:v1:work:run:r-"+suffix, true),
		// What the schema refuses and a row could still hold.
		record("a-number", 7, true),
		record("null", nil, true),
		record("a-list", []string{"v1:work:run:r-" + suffix}, true),
		record("an-object", map[string]any{"v1:work:run:": "v1:work:run:r"}, true),
		// Not a Library record at all: the same field on a row of another
		// kind is nobody's business here.
		{"folder", "v1:library:folder", map[string]any{"ownerUserId": w.owner, "name": "A folder", "sourceConceptRef": "v1:work:run:r-" + suffix}, true},
	}

	var ids, all, want []string
	for _, row := range rows {
		short := "wr-" + row.name + "-" + suffix
		seedAuthorityFixture(t, e, row.concept, short, row.payload)
		full := row.concept + ":" + short
		ids = append(ids, full)
		all = append(all, row.name)
		if row.deployable {
			want = append(want, row.name)
		}
	}
	name := func(full string) string {
		for i, candidate := range ids {
			if candidate == full {
				return rows[i].name
			}
		}
		t.Fatalf("a row nobody stored: %s", full)
		return ""
	}
	bySQL := func(ctx context.Context, concept string) []string {
		t.Helper()
		var found []string
		q := db.NewSelect().TableExpr(`"MemoryNodes" AS mn`).ColumnExpr("mn.id").Where("mn.id IN (?)", bun.In(ids))
		if concept != "" {
			q = q.Where("mn.concept = ?", concept)
		}
		require.NoError(t, workScopeScan(ctx, q, concept).Scan(context.Background(), &found))
		out := make([]string, 0, len(found))
		for _, full := range found {
			out = append(out, name(full))
		}
		return out
	}
	byGate := func(ctx context.Context, concept string) []string {
		t.Helper()
		var nodes []memorynodes.MemoryNode
		q := db.NewSelect().Model(&nodes).Where("id IN (?)", bun.In(ids))
		if concept != "" {
			q = q.Where("concept = ?", concept)
		}
		require.NoError(t, q.Scan(context.Background()))
		var out []string
		for _, node := range nodes {
			if workScopeAdmitsRow(ctx, node.Concept, node.Payload) {
				out = append(out, name(node.ID))
			}
		}
		return out
	}
	without := func(names []string, drop string) []string {
		var out []string
		for _, n := range names {
			if n != drop {
				out = append(out, n)
			}
		}
		return out
	}

	// A read that names no concept.
	require.ElementsMatch(t, want, bySQL(w.deployable, ""), "a deployable's read that names no concept")
	require.ElementsMatch(t, want, byGate(w.deployable, ""), "the row gate, for a deployable's session")
	require.ElementsMatch(t, all, bySQL(w.os, ""), "MemQL OS reads every row here")
	require.ElementsMatch(t, all, byGate(w.os, ""), "the row gate, for MemQL OS")

	// A read bound to the Library's index.
	require.ElementsMatch(t, without(want, "folder"), bySQL(w.deployable, conceptLibraryArtifact), "a deployable's read of the Library")
	require.ElementsMatch(t, without(want, "folder"), byGate(w.deployable, conceptLibraryArtifact))
	require.ElementsMatch(t, without(all, "folder"), bySQL(w.os, conceptLibraryArtifact), "MemQL OS's read of the Library")
}

// MemQL OS pays nothing for the rule: its scans are the scans it had. A
// deployable's session is the one that carries the extra condition.
func TestTheLibraryRuleAddsNothingToAMemQLOSScan(t *testing.T) {
	e, db, _ := sharedReadMergeEngine(t)
	w := newLibraryRecordWorld(t, e)
	scan := func() *bun.SelectQuery { return db.NewSelect().TableExpr(`"MemoryNodes" AS mn`).ColumnExpr("mn.id") }

	plain := scan().String()
	require.Equal(t, plain, workScopeScan(w.os, scan(), conceptLibraryArtifact).String(),
		"a MemQL OS read of the Library gained a condition")
	require.Equal(t, plain, workScopeScan(context.Background(), scan(), conceptLibraryArtifact).String(),
		"the engine's own read of the Library gained a condition")
	require.NotEqual(t, plain, workScopeScan(w.deployable, scan(), conceptLibraryArtifact).String(),
		"a deployable's read of the Library is not narrowed in SQL")

	// A read that names no concept already carried the Work condition, and
	// for MemQL OS it carries that one and no more.
	unbound := workScopeScan(w.os, scan(), "").String()
	require.NotContains(t, unbound, "sourceConceptRef")
	require.Contains(t, workScopeScan(w.deployable, scan(), "").String(), "sourceConceptRef")

	// And a deployable's read of anything that is not the Library's index
	// carries nothing for it.
	require.Equal(t, plain, workScopeScan(w.deployable, scan(), "v1:notes:note").String(),
		"a deployable's read of another kind gained the Library's condition")
	require.NotContains(t, workScopeScan(w.deployable, scan(), "v1:work:run").String(), "sourceConceptRef")
}

// THE RULE HOLDS FOR EVERY WRITER. The row-authz guard refuses a deployable's
// session a write onto MemQL OS's record of Work, and internal origin skips
// that guard: it is how the engine's own code writes on a caller's behalf (the
// transfer of a leaver's rows is one such writer, and it finds its rows in the
// table, not through a read). Left there, such a write could change the record,
// or point it at something that is not Work, after which the deployable's
// session reads the title it was kept from.
func TestTheEnginesOwnWriteForADeployableDoesNotChangeARecordOfWork(t *testing.T) {
	e, _, _ := sharedReadMergeEngine(t)
	w := newLibraryRecordWorld(t, e)
	event := w.event(w.os, "Dentist at three")
	require.NoError(t, w.record(w.os, event, "record", "calendar_event", "Dentist at three"))
	stored := w.rows(w.os, fmt.Sprintf(`query libraryArtifactBySourceConceptRef(sourceConceptRef:%s)`, parser.QuoteString(event)))
	require.Len(t, stored, 1)
	recordID := fmt.Sprint(stored[0]["id"])
	const byLens = `query libraryArtifactsByLens(lens:"record")`

	engineFor := auth.ContextWithInternalOrigin(w.deployable)
	for name, fields := range map[string]string{
		"a field of it":           `{"summary":"Seen"}`,
		"its owner":               fmt.Sprintf(`{"ownerUserId":%q}`, w.owner),
		"its source, to a note":   fmt.Sprintf(`{"sourceConceptRef":%q}`, w.note()),
		"its source, to no value": `{"sourceConceptRef":""}`,
	} {
		t.Run(name, func(t *testing.T) {
			err := w.change(engineFor, recordID, fields)
			require.ErrorIs(t, err, errWorkScope, "the engine's own write for a deployable's session changed MemQL OS's record of Work")
			require.Empty(t, w.titles(w.deployable, byLens), "the record is readable from the deployable")
		})
	}
	after := w.rows(w.os, fmt.Sprintf(`query libraryArtifactById(artifactId:%s)`, parser.QuoteString(recordID)))
	require.Len(t, after, 1)
	require.Equal(t, event, after[0]["sourceConceptRef"], "the record was changed")

	// MemQL OS's own engine writes go through as before.
	require.NoError(t, w.change(auth.ContextWithInternalOrigin(w.os), recordID, `{"summary":"Seen"}`))
}
