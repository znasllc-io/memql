package memql

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

// executor_mutation_run3_db_test.go is the real-engine reproduction + fix guard
// for the run-3 UTCP QA write-path failures rolled up under memql#1672:
//
//   - #1686  updateClusterSettings wiped internalDomains when omitted.
//            #1678 was the same defect on touchSession / updateSessionDevices /
//            updateSessionStreams / deleteKnowledgeDomain; all four went with
//            the legacy cognition tree, and #1686 is now this file's read-merge
//            case. The engine-level proof that a partial write onto an existing
//            id merges rather than replaces lives in
//            executor_mutation_readmerge_db_test.go, which asserts it on the
//            raw insert() surface as well as through named mutations.
//   - #1673  calendar create blocked: reserved field createdBy/createdAt in the
//            insert payload.
//   - #1676  createDelegation wrote the literal string 'nil' into the
//            date-time revokedAt field.
//   - #1683  notes/todos create stamped the literal string 'null' into omitted
//            optional fields (now dispatched via typed function handler instead
//            of $args string interpolation -- see dsl/{notes,todos}/tools.memql).
//   - #1677  mutationAttachDocumentToDomain arg type (object) contradicted the
//            concept field type (array).
//
// Postgres-gated, identical harness to executor_mutation_readmerge_db_test.go:
// skips when no DB is reachable.

// runMutationRaw is runMutation without the success assertion -- used by the
// negative-path checks that want to inspect the error.
func runMutationRaw(t *testing.T, ctx context.Context, eng *MemQLEngine, name string, args map[string]any) (string, error) {
	t.Helper()
	body, err := json.Marshal(args)
	require.NoError(t, err)
	res, execErr := eng.Execute(ctx, name+"("+string(body)+")")
	if execErr != nil {
		return "", execErr
	}
	if res == nil || res.Bundle == nil || len(res.Bundle.Nodes) == 0 {
		return "", nil
	}
	return res.Bundle.Nodes[0].Id, nil
}

// TestRun3_CalendarCreate_NoReservedFields covers #1673: a calendar event must
// create without declaring the engine-reserved createdBy / createdAt fields,
// for both a timed event and an all-day event.
func TestRun3_CalendarCreate_NoReservedFields(t *testing.T) {
	eng, db, ctx := sharedReadMergeEngine(t)
	const conceptName = "v1:calendar:calendarEvent"

	// Timed event, allDay omitted entirely (mutation coalesces to false).
	timedId := "cal-" + uniqueSuffix("timed")
	gotTimed := runMutation(t, ctx, eng, "createCalendarEvent", map[string]any{
		"eventId":  timedId,
		"title":    "Dentist",
		"startsAt": "2026-07-01T09:00:00Z",
	})
	pTimed := latestPayload(t, ctx, db, conceptName, gotTimed)
	require.Equal(t, false, pTimed["allDay"], "omitted allDay must coalesce to bool false (#1673)")
	require.Equal(t, "native", pTimed["source"])
	// createdBy is an engine-stamped ROW column, never a payload field -- the
	// whole point of #1673 is that the mutation must NOT declare it in the
	// payload. Its absence from the payload here confirms the fix.
	_, inPayload := pTimed["createdBy"]
	require.False(t, inPayload, "createdBy must not be a payload field (#1673 reserved field)")

	// All-day event, allDay an explicit bool true.
	allDayId := "cal-" + uniqueSuffix("allday")
	gotAllDay := runMutation(t, ctx, eng, "createCalendarEvent", map[string]any{
		"eventId":  allDayId,
		"title":    "Birthday",
		"startsAt": "2026-07-02T00:00:00Z",
		"allDay":   true,
	})
	pAllDay := latestPayload(t, ctx, db, conceptName, gotAllDay)
	require.Equal(t, true, pAllDay["allDay"], "explicit allDay=true must persist as bool true")
}

// TestRun3_CreateDelegation_NoLiteralNil covers #1676: creating a delegation
// without revokedAt must succeed (no literal 'nil' written into the date-time
// field) and leave revokedAt absent.
func TestRun3_CreateDelegation_NoLiteralNil(t *testing.T) {
	eng, db, ctx := sharedReadMergeEngine(t)
	const conceptName = "v1:identity:delegation"

	delegationId := "deleg-" + uniqueSuffix("create")
	got := runMutation(t, ctx, eng, "createDelegation", map[string]any{
		"delegationId":     delegationId,
		"identityId":       "ident-" + uniqueSuffix("d"),
		"identitySubject":  "user:deleg-test",
		"identityType":     "human",
		"agentId":          "agent-deleg-test",
		"roleCeiling":      "writer",
		"scopes":           []string{"read", "write"},
		"createdBySubject": "user:deleg-test",
	})
	p := latestPayload(t, ctx, db, conceptName, got)
	require.Equal(t, true, p["active"], "fresh delegation must be active")
	if v, ok := p["revokedAt"]; ok {
		require.NotEqual(t, "nil", v, "revokedAt must never be the literal string 'nil' (#1676)")
		require.Empty(t, v, "revokedAt should be absent/empty on a fresh delegation")
	}
}

// TestRun3_NotesCreate_OmittedTitle covers #1683: creating a note without a
// title must succeed and must not stamp the literal string "null" into title.
func TestRun3_NotesCreate_OmittedTitle(t *testing.T) {
	eng, db, ctx := sharedReadMergeEngine(t)
	const conceptName = "v1:notes:note"

	noteId := "note-" + uniqueSuffix("notitle")
	got := runMutation(t, ctx, eng, "createNote", map[string]any{
		"noteId": noteId,
		"body":   "remember the milk",
	})
	p := latestPayload(t, ctx, db, conceptName, got)
	if v, ok := p["title"]; ok {
		require.NotEqual(t, "null", v, "omitted title must not become the literal string 'null' (#1683)")
	}
	require.Equal(t, "remember the milk", p["body"])
}

// TestRun3_TodosCreate_OmittedDueAt covers #1683: creating a to-do without a
// dueAt must succeed and must not stamp the literal string "null" into the
// date-time dueAt field.
func TestRun3_TodosCreate_OmittedDueAt(t *testing.T) {
	eng, db, ctx := sharedReadMergeEngine(t)
	const conceptName = "v1:todos:todo"

	todoId := "todo-" + uniqueSuffix("nodue")
	got := runMutation(t, ctx, eng, "createTodo", map[string]any{
		"todoId": todoId,
		"title":  "ship the fix",
	})
	p := latestPayload(t, ctx, db, conceptName, got)
	if v, ok := p["dueAt"]; ok {
		require.NotEqual(t, "null", v, "omitted dueAt must not become the literal string 'null' (#1683)")
	}
	require.Equal(t, false, p["done"])
}

// TestRun3_UpdateClusterSettings_PreservesInternalDomains covers #1686: a
// partial update that omits internalDomains must NOT wipe it.
//
// The id is per-run unique and deliberately NOT the singleton "cluster"
// (memql#3415). This test used to target that singleton, so running the
// component/memql db suite against a real cluster's database appended two
// blank-bootstrappedAt versions of the ONE row the identity service reads to
// decide whether the cluster is bootstrapped -- disabling login for everyone
// and re-opening the unauthenticated /setup ownership wizard. Nothing about
// read-merge needs the singleton; a row of the same concept proves the same
// property with no blast radius.
func TestRun3_UpdateClusterSettings_PreservesInternalDomains(t *testing.T) {
	eng, db, ctx := sharedReadMergeEngine(t)
	const conceptName = "v1:identity:clusterSettings"
	settingsId := "cs1686-" + uniqueSuffix("internaldomains")

	// Seed the singleton with a non-empty internalDomains.
	storedId := runMutation(t, ctx, eng, "createClusterSettings", map[string]any{
		"id":                  settingsId,
		"registrationMode":    "open",
		"internalDefaultRole": "reader",
		"internalDomains":     "example.org,example.com",
	})
	before := latestPayload(t, ctx, db, conceptName, storedId)
	require.Equal(t, "example.org,example.com", before["internalDomains"])

	// Partial update: change brandName ONLY, omit internalDomains.
	runMutation(t, ctx, eng, "updateClusterSettings", map[string]any{
		"id":                  storedId,
		"registrationMode":    "open",
		"internalDefaultRole": "reader",
		"brandName":           "Acme",
	})
	after := latestPayload(t, ctx, db, conceptName, storedId)
	require.Equal(t, "Acme", after["brandName"], "brandName must update")
	require.Equal(t, "example.org,example.com", after["internalDomains"],
		"omitted internalDomains must be preserved, not wiped (#1686)")
}
