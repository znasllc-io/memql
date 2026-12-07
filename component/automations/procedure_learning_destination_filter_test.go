package automations

import "testing"

// A procedure, and a section of the catalog, is learned from MemQL OS work
// only.
//
// Work is kept apart by destination: MemQL OS, and each installed deployable.
// What is learned from Work is not Work: a learned procedure and a catalogued
// section are constructs in the person's catalog, they carry no destination,
// and compile serves one to a goal with the same signature wherever that goal
// is. Learned from a deployable's runs, one would carry what those runs repeat
// into MemQL OS and into every other deployable.
//
// The rule itself is the learning pipeline's, which declines for any caller
// acting in a deployable (integrations/procedure/learn_destination_test.go).
// These filters are what keep every run that succeeds in a deployable from
// starting an automation run that can only decline or be refused: both
// triggers fire with no destination, which is MemQL OS, and from there a
// deployable's run reads as a run that does not exist.
func TestProceduresAreLearnedFromMemQLOSRunsOnly(t *testing.T) {
	const run = "v1:work:run"
	for _, name := range []string{"learnFromSucceededRun", "catalogSucceededSections"} {
		a := loadedProcedureAutomation(t, name)
		for _, tc := range []struct {
			name  string
			stamp any
			fires bool
		}{
			{"a run with no destination, which is MemQL OS", nil, true},
			// The stamp is absent on a MemQL OS row. An empty one reads the same.
			{"a run whose destination is empty", "", true},
			{"a run in a deployable", "site:canvas:production", false},
			{"a run in a deployable's sandbox", "site:canvas:sandbox", false},
		} {
			t.Run(name+"/"+tc.name, func(t *testing.T) {
				// Everything else each filter asks for, so the destination is
				// the one thing that decides.
				fields := map[string]any{
					"status": "succeeded", "automationName": "x",
					"ownerUserId":         "v1:identity:user:alice",
					"goalSignature":       "sha256:goal",
					"goalId":              "v1:work:goal:g1",
					"templateConstructId": "v1:authoring:construct:c1",
				}
				if tc.stamp != nil {
					fields["workScope"] = tc.stamp
				}
				ev := graphUpdatedEvent(run, run+":r1", fields, "running")
				if got := filterFires(t, a, ev); got != tc.fires {
					t.Fatalf("%s fired=%v for %s, want %v", name, got, tc.name, tc.fires)
				}
			})
		}
	}
}
