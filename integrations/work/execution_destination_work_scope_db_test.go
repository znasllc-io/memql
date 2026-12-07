package work

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/znasllc-io/memql/component/memql"
)

// THE EXECUTION-DESTINATION CHECK FINDS A RUN ONLY WHERE IT IS KEPT.
//
// The check reads the run as its caller, and Work is kept apart by destination
// (MemQL OS, and each installed deployable): a run is readable from the one it
// is stored in and from no other. The app gate leans on this for the one way
// into an app session whose context may carry no actor, a routed Task
// (integrations/agent/worker/app_gate.go): a run kept in a deployable is "not
// an accessible work run" to every actor that does not stand there, a context
// with no actor reads no run at all, and an actor that does stand there is
// refused by the gate's own rule first.
func TestTheExecutionDestinationCheckFindsARunOnlyWhereItIsKept(t *testing.T) {
	a := openActsDB(t)
	// The owner's own Apps route under Auto: the one choice that admits an
	// app session with no further approval, so a refusal below is about the
	// run being found and nothing else.
	routing := map[string]any{"routing": map[string]any{"source": "route:apps", "destination": "auto", "by": a.owner}}
	osRun := a.openRun(t, routing)

	inStudio := inWorkDestination(ownerActor(context.Background(), a.owner), studio)
	write := func(name string, args map[string]any) {
		t.Helper()
		if err := a.i.store().writeInternal(inStudio, "mutation "+call(name, args)); err != nil {
			t.Fatalf("%s in the deployable: %v", name, err)
		}
	}
	goal := newRowId(goalConcept)
	write("createWorkGoal", map[string]any{"goalId": goal, "statement": "Draft the weekly report", "origin": "user", "requestedVia": "nexus"})
	studioRun := newRowId(runConcept)
	write("createWorkRun", map[string]any{
		"runId": studioRun, "goalId": goal, "automationName": "weeklyReport", "templateFingerprint": "fp-weekly",
		"mode": modeLive, "status": runStatusRunning, "startedAt": rfc(time.Now()), "routing": routing["routing"],
	})

	person := actorCtx(a.owner)
	const (
		notFound = "requires an accessible work run"
		nobody   = "carries no caller identity"
	)
	for _, tc := range []struct {
		name    string
		reader  context.Context
		run     string
		refusal string // "" when the run is found
	}{
		{"MemQL OS reads its own run", person, osRun, ""},
		{"the deployable reads its own run", inWorkDestination(person, studio), studioRun, ""},
		{"MemQL OS does not find the deployable's run", person, studioRun, notFound},
		{"the deployable does not find the MemQL OS run", inWorkDestination(person, studio), osRun, notFound},
		{"another deployable does not find it either", inWorkDestination(person, "site:other:production"), studioRun, notFound},
		{"a caller with no actor reads no run: MemQL OS's", context.Background(), osRun, nobody},
		{"a caller with no actor reads no run: the deployable's", context.Background(), studioRun, nobody},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := memql.CheckAppExecutionDestination(tc.reader, a.eng, tc.run)
			if tc.refusal == "" {
				if err != nil {
					t.Fatalf("the run was not found where it is kept: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), tc.refusal) {
				t.Fatalf("err = %v, want %q", err, tc.refusal)
			}
		})
	}
}
