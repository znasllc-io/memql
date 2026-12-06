package memql

import (
	"context"
	"testing"

	"github.com/znasllc-io/memql/component/auth"
)

// The row gate's half of the Library record rule, on the payloads a stored
// row can have and the ones it cannot. The database half is in
// work_scope_library_record_db_test.go.

func TestWhichLibraryRecordsADestinationAdmits(t *testing.T) {
	os := auth.ContextWithAccessAsGiven(context.Background(), &auth.AccessContext{UserId: "alice", Role: auth.RoleWriter})
	deployable := auth.ContextWithAccessAsGiven(context.Background(), &auth.AccessContext{UserId: "alice", Role: auth.RoleWriter, WorkScope: "site:canvas:production"})

	for _, tc := range []struct {
		name       string
		payload    string
		deployable bool
	}{
		{"a record of a file", `{"sourceConceptRef":"v1:library:file:f1","title":"Q3 plan.pdf"}`, true},
		{"a record of a note", `{"sourceConceptRef":"v1:notes:note:n1"}`, true},
		{"a record that names no source", `{"title":"Loose"}`, true},
		{"an empty row, which is what a may-I-write question asks about", `{}`, true},
		{"a record of a calendar event", `{"sourceConceptRef":"v1:calendar:calendarEvent:evt-1","title":"Dentist"}`, false},
		{"a record of an account's calendar event", `{"sourceConceptRef":"v1:calendar:accountCalendarEvent:evt-1"}`, false},
		{"a record of a run", `{"sourceConceptRef":"v1:work:run:run-1"}`, false},
		{"a record of a conversation", `{"sourceConceptRef":"v1:os:askConversation:ask-1"}`, false},
		// The test is on the concept the id names, to its colon. A kind whose
		// name merely begins like a Work kind's is not Work.
		{"a record of a kind named like a Work kind", `{"sourceConceptRef":"v1:work:runbook:rb-1"}`, true},
		{"a source that is the bare concept name", `{"sourceConceptRef":"v1:work:run"}`, true},
		// SQL reads a source that is not text as text that names no row, and
		// so does the gate: the two must not disagree about any stored row.
		{"a source that is a number", `{"sourceConceptRef":7}`, true},
		{"a source that is null", `{"sourceConceptRef":null}`, true},
		// A row the gate cannot read is not shown to a deployable.
		{"a payload that is not an object", `"v1:library:file:f1"`, false},
		{"a payload that is null", `null`, false},
		{"a payload that does not parse", `{"sourceConceptRef":`, false},
		{"no payload at all", ``, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if !workScopeAdmitsRow(os, conceptLibraryArtifact, []byte(tc.payload)) {
				t.Fatalf("MemQL OS was refused a row of its own Library")
			}
			if !workScopeAdmitsRow(context.Background(), conceptLibraryArtifact, []byte(tc.payload)) {
				t.Fatalf("the engine acting for itself was refused a Library row")
			}
			if got := workScopeAdmitsRow(deployable, conceptLibraryArtifact, []byte(tc.payload)); got != tc.deployable {
				t.Fatalf("a deployable's session: admitted=%v, want %v", got, tc.deployable)
			}
		})
	}

	// The rule is about the Library's index and nothing else. A row of another
	// kind that happens to carry the same field is not judged by it.
	if !workScopeAdmitsRow(deployable, "v1:notes:note", []byte(`{"sourceConceptRef":"v1:work:run:run-1"}`)) {
		t.Fatalf("a row that is not a Library record was judged as one")
	}
}
