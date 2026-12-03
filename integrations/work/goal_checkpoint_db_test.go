package work

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/identity/goalproof"
	"github.com/znasllc-io/memql/component/memql"
	workstate "github.com/znasllc-io/memql/component/work"
	"github.com/znasllc-io/memql/core/common"
)

func TestSignedGoalCheckpointRestoresCompletedReceiptsAcrossReplicas(t *testing.T) {
	a, b := openActsDB(t), openActsDB(t)
	b.owner = a.owner
	require.NoError(t, b.eng.RegisterIntegration(b.i))
	runID := a.openRun(t, nil)
	person := actorCtx(a.owner)
	baseline, err := workstate.GoalOperationEffect("builtin", "reports.summarize", nil)
	require.NoError(t, err)
	a.i.SetGoalTemplateInspector(func(context.Context, string, string, map[string]any) (string, []workstate.GoalPlanStep, bool, error) {
		return "report-v1", []workstate.GoalPlanStep{{Title: "Summarize report", Effects: []workstate.GoalPlanEffect{baseline}}}, false, nil
	})
	admitted, err := a.i.AdmitGoalDispatch(person, a.owner, runID, nil)
	require.NoError(t, err)
	require.False(t, admitted)
	db, err := a.i.gatePool()
	require.NoError(t, err)
	approve := func() {
		r, err := readGoalPlan(person, db, a.owner, runID)
		require.NoError(t, err)
		require.NotNil(t, r)
		intent, err := goalproof.NewIntent(a.owner, r.id, r.hash, r.plan.FirstUseAcknowledgementRequired)
		require.NoError(t, err)
		token, err := goalproof.Issue(person, db, intent)
		require.NoError(t, err)
		_, err = b.i.handleDecideApproval(person, map[string]any{"approvalId": r.id, "decision": "approved", "answer": map[string]any{"proof": token, "acknowledged": r.plan.FirstUseAcknowledgementRequired}}, 0)
		require.NoError(t, err)
	}
	approve()
	run := common.RunContext{OwnerUserId: a.owner, GoalId: rowString(a.runRow(t, runID), "goalId"), RunId: runID, StepKey: "reason", Mode: common.RunModeLive}
	ctx := common.ContextWithRun(person, run)
	a.writeVersion(t, runID, runID, "reason", 0, 1, nil, "", map[string]any{"status": "waiting"})
	msgs := []common.ChatMessage{{Role: "user", Content: "Summarize the latest report"}, {Role: "assistant", ToolCalls: []common.ToolCall{{ID: "first", Name: "readReport"}, {ID: "second", Name: "publishReport"}}}, {Role: "tool", ToolCallId: "first", Name: "readReport", Content: "Read completed, receipt R1"}}
	saved := common.ClosePendingWorkCalls(msgs)
	require.NoError(t, a.eng.SaveWorkContinuation(ctx, saved))
	effect, err := workstate.GoalOperationEffect("builtin", "reports.publish", map[string]any{"reportId": "monthly"})
	require.NoError(t, err)
	review, err := a.i.ReviewGoalEffect(ctx, a.owner, runID, effect)
	require.NoError(t, err)
	require.NotEmpty(t, review)
	approve()
	prepared, err := b.eng.PrepareWorkContinuation(ctx, memql.CheckpointResumeRequest{RunID: runID, StepKey: "reason", ApprovalID: review})
	require.NoError(t, err)
	restored, err := b.eng.RestoreWorkContinuation(prepared, nil)
	require.NoError(t, err)
	require.Equal(t, saved, restored)
	r, err := readGoalPlan(person, db, a.owner, runID)
	require.NoError(t, err)
	require.Error(t, b.i.VerifyGoalPlanCheckpoint(ctx, a.owner, runID, review, r.hash, "other-step", ""))
	require.Error(t, b.i.VerifyGoalPlanCheckpoint(ctx, a.owner, runID, review, r.hash, run.StepKey, "other-attempt"))
}
