package memql

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/work"
	"github.com/znasllc-io/memql/core/id"
)

func TestAskSnapshotFollowsExplicitPlanningRetriesOfTheSameTurn(t *testing.T) {
	f := newRouteFixture(t)
	goalID, sourceID := id.NewShortId(), id.NewShortId()
	const turnID = "original-turn"
	input := map[string]any{"conversation": map[string]any{"id": f.conversation, "turnId": turnID}}
	f.write("createWorkGoal", map[string]any{"goalId": goalID, "statement": "Inspect a release", "origin": "user", "requestedVia": "ask", "input": input})
	create := func(run, trigger string) {
		f.write("createWorkRun", map[string]any{"runId": run, "goalId": goalID, "automationName": "work.compile", "templateFingerprint": "", "triggeredBy": trigger, "status": "compiling", "mode": "live", "startedAt": time.Now().UTC().Format(time.RFC3339Nano), "input": input, "routing": map[string]any{"source": "app:codex"}})
	}
	fail := func(run string) {
		f.write("updateWorkRun", map[string]any{"runId": run, "status": "failed", "errorCode": "compile_failed", "errorMessage": "private diagnostic"})
	}
	create(sourceID, "manual")
	fail(sourceID)
	f.record(AskTurn{ID: turnID, Prompt: "Inspect a release", GoalID: goalID, RunID: sourceID, State: "error", Activity: []WorkEvent{{ID: "old", Kind: "run", Phase: "failed", Error: "previous failure"}}})
	source := f.snapshot()[turnID]
	require.True(t, source.CanRetryPlanning)
	next := work.PlanningRetryRunID(sourceID)
	create(next, work.PlanningRetryPrefix+sourceID)
	projected := f.snapshot()[turnID]
	require.Equal(t, next, BareShortId(projected.RunID))
	require.Equal(t, "queued", projected.State)
	require.False(t, projected.CanRetryPlanning)
	require.Empty(t, projected.ErrorID)
	require.Empty(t, projected.Activity)
	require.Equal(t, "app:codex", projected.Route.Source)
	require.Equal(t, sourceID, BareShortId(f.turn(turnID).RunID), "a snapshot does not replace the saved submission receipt")
	fail(next)
	require.True(t, f.snapshot()[turnID].CanRetryPlanning)
	last := work.PlanningRetryRunID(next)
	create(last, work.PlanningRetryPrefix+next)
	f.write("updateWorkRun", map[string]any{"runId": last, "status": "succeeded", "outcome": map[string]any{"returned": map[string]any{"reply": "Release checked."}}})
	final := f.snapshot()
	require.Len(t, final, 1)
	require.Equal(t, last, BareShortId(final[turnID].RunID))
	require.Equal(t, goalID, BareShortId(final[turnID].GoalID))
	require.Equal(t, "Release checked.", final[turnID].Answer)
	require.False(t, final[turnID].CanRetryPlanning)
}
