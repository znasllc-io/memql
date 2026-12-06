package automations

import "testing"

// The Library keeps an index row for a calendar event, and the promotion
// copies the event's title into it. A calendar event is Work, kept apart by
// destination (MemQL OS, and each installed deployable); the Library is the
// person's and is read from every destination. So the promotion fires for a
// MemQL OS event only.
//
// The engine refuses the record as well (validateWorkRecord, component/memql),
// which is the rule. This filter is what keeps every event a deployable makes
// from starting a run that can only be refused.

func TestTheLibraryIndexesAMemQLOSCalendarEventOnly(t *testing.T) {
	a := loadedProcedureAutomation(t, "indexCalendarEventOnCreate")
	const concept = "v1:calendar:calendarEvent"
	for _, tc := range []struct {
		name  string
		stamp any
		fires bool
	}{
		{"an event with no destination, which is MemQL OS", nil, true},
		// The stamp is absent on a MemQL OS row. An empty one reads the same.
		{"an event whose destination is empty", "", true},
		{"an event made in a deployable", "site:canvas:production", false},
		{"an event made in a deployable's sandbox", "site:canvas:sandbox", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fields := map[string]any{"ownerUserId": "v1:identity:user:alice", "title": "Dentist at three"}
			if tc.stamp != nil {
				fields["workScope"] = tc.stamp
			}
			ev := graphCreatedEvent(concept, concept+":evt-1", fields)
			if got := filterFires(t, a, ev); got != tc.fires {
				t.Fatalf("indexCalendarEventOnCreate fired=%v for %s, want %v", got, tc.name, tc.fires)
			}
		})
	}
}
