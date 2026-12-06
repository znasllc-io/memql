package work

import (
	"context"
	"github.com/znasllc-io/memql/component/automations"
	"github.com/znasllc-io/memql/component/automations/steps"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/identity/goalproof"
	"github.com/znasllc-io/memql/component/memql"
	workstate "github.com/znasllc-io/memql/component/work"
	"github.com/znasllc-io/memql/core/common"
)

func TestGoalPlanPasskeyBoundExecution_DB(t *testing.T) {
	a := openActsDB(t)
	ctx := actorCtx(a.owner)
	runID := a.openRun(t, nil)
	e, err := workstate.GoalOperationEffect("mutation", "todos.remove", map[string]any{"id": "todo-weekly"})
	require.NoError(t, err)
	inspect := func(context.Context, string, string, map[string]any) (string, []workstate.GoalPlanStep, bool, error) {
		return "sourceA", []workstate.GoalPlanStep{{Title: "Remove the scheduled task", Effects: []workstate.GoalPlanEffect{e}}}, false, nil
	}
	a.i.SetGoalTemplateInspector(inspect)
	ok, err := a.i.AdmitGoalDispatch(ctx, a.owner, runID, nil)
	require.NoError(t, err)
	require.False(t, ok)
	db, err := a.i.goalPlanDB()
	require.NoError(t, err)
	review, err := readGoalPlan(ctx, db, a.owner, runID)
	require.NoError(t, err)
	require.NotNil(t, review)
	require.True(t, review.plan.FirstUseAcknowledgementRequired)
	require.True(t, workstate.IsGoalStartApproval(review.id))
	require.True(t, review.plan.Steps[0].Effects[0].Destructive)
	require.NotEmpty(t, review.hash)
	decide := func(id, proof string, ack bool) error {
		_, err := a.i.handleDecideApproval(ctx, map[string]any{"approvalId": id, "decision": "approved", "answer": map[string]any{"proof": proof, "acknowledged": ack}}, 0)
		return err
	}
	require.Error(t, decide(review.id, "not-a-proof", true))
	require.Error(t, decide(review.id, "", false))
	intent, err := goalproof.NewIntent(a.owner, review.id, review.hash, true)
	require.NoError(t, err)
	proof, err := goalproof.Issue(ctx, db, intent)
	require.NoError(t, err)
	require.NoError(t, decide(review.id, proof, true))
	require.NoError(t, decide(review.id, proof, true), "uncertain response is idempotent for this exact decision")
	ok, err = a.i.AdmitGoalDispatch(ctx, a.owner, runID, nil)
	require.NoError(t, err)
	require.True(t, ok)
	pending, err := a.i.ReviewGoalEffect(ctx, a.owner, runID, e)
	require.NoError(t, err)
	require.Empty(t, pending)
	row, err := one(a.i.store().query(memql.ContextWithFreshRead(ctx), "query "+call("workApprovalForOwner", map[string]any{"approvalId": review.id})))
	require.NoError(t, err)
	require.Equal(t, map[string]any{"planDigest": review.hash}, rowMap(row, "answer"))
	changed, err := workstate.GoalOperationEffect("mutation", "todos.remove", map[string]any{"id": "todo-another"})
	require.NoError(t, err)
	stepCtx := common.ContextWithRun(ctx, common.RunContext{OwnerUserId: a.owner, RunId: runID, StepKey: "apply-change"})
	pending, err = a.i.ReviewGoalEffect(workstate.WithGoalPreDispatch(stepCtx, "function:todos.remove"), a.owner, runID, changed)
	require.NoError(t, err)
	require.NotEmpty(t, pending)
	require.NotEqual(t, review.id, pending)
	require.Error(t, decide(pending, proof, true), "old assertion cannot authorize a changed target")
	next, err := readGoalPlan(ctx, db, a.owner, runID)
	require.NoError(t, err)
	require.True(t, next.plan.Covers(changed))
	require.Equal(t, "apply-change", next.plan.StepKey)
	require.Equal(t, workstate.HumanQuestionID(memql.BareShortId(runID), "apply-change", "planReview", next.hash, ""), next.id)
	require.False(t, next.plan.FirstUseAcknowledgementRequired)
	require.NotEqual(t, review.hash, next.hash)
	rows := a.query(t, a.owner, "query "+call("workRunForOwner", map[string]any{"runId": runID}))
	require.Equal(t, runStatusWaiting, rowString(rows[0], "status"))
	assertion, err := goalproof.NewIntent(a.owner, next.id, next.hash, false)
	require.NoError(t, err)
	changedProof, err := goalproof.Issue(ctx, db, assertion)
	require.NoError(t, err)
	require.NoError(t, decide(next.id, changedProof, false))
	admitted, err := a.i.VerifyGoalPreDispatchResume(ctx, a.owner, runID, next.id, "apply-change", "", "function:todos.remove")
	require.NoError(t, err)
	require.True(t, admitted)
	admitted, err = a.i.VerifyGoalPreDispatchResume(ctx, a.owner, runID, next.id, "apply-change", "", "function:todos.assign")
	require.NoError(t, err)
	require.False(t, admitted)
	second := a.openRun(t, nil)
	ok, err = a.i.AdmitGoalDispatch(ctx, a.owner, second, nil)
	require.NoError(t, err)
	require.False(t, ok)
	other, err := readGoalPlan(ctx, db, a.owner, second)
	require.NoError(t, err)
	require.False(t, other.plan.FirstUseAcknowledgementRequired)
	require.Error(t, decide(other.id, proof, true))
	require.NotContains(t, strings.Join([]string{review.hash, review.id}, ":"), proof)
}

func TestGoalPlanAuthoredMutationExecutesOnlyAfterExactReview_DB(t *testing.T) {
	a := openActsDB(t)
	require.NoError(t, a.eng.RegisterIntegration(a.i))
	ctx := actorCtx(a.owner)
	runID := a.openRun(t, nil)
	run, err := a.i.store().runForOwner(ctx, runID)
	require.NoError(t, err)
	a.i.SetGoalTemplateInspector(func(context.Context, string, string, map[string]any) (string, []workstate.GoalPlanStep, bool, error) {
		return "fixture-source", []workstate.GoalPlanStep{{Title: "Store the selected task", Effects: []workstate.GoalPlanEffect{{Operation: "mutation", Target: "todos.createTodo", Description: "The task is selected during execution."}}}}, false, nil
	})
	ready, human, err := a.i.PrepareGoalDispatch(ctx, a.owner, runID, nil)
	require.NoError(t, err)
	require.True(t, human)
	require.False(t, ready)
	db, err := a.i.goalPlanDB()
	require.NoError(t, err)
	approve := func() *goalPlanRecord {
		t.Helper()
		r, err := readGoalPlan(ctx, db, a.owner, runID)
		require.NoError(t, err)
		require.NotNil(t, r)
		ack := r.plan.FirstUseAcknowledgementRequired
		intent, err := goalproof.NewIntent(a.owner, r.id, r.hash, ack)
		require.NoError(t, err)
		proof, err := goalproof.Issue(ctx, db, intent)
		require.NoError(t, err)
		_, err = a.i.handleDecideApproval(ctx, map[string]any{"approvalId": r.id, "decision": "approved", "answer": map[string]any{"proof": proof, "acknowledged": ack}}, 0)
		require.NoError(t, err)
		return r
	}
	approve()
	stepCtx := memql.WithReviewedGoalExecution(common.ContextWithRun(ctx, common.RunContext{OwnerUserId: a.owner, RunId: runID, GoalId: rowString(run, "goalId"), Mode: common.RunModeLive, StepKey: "store"}))
	id := newRowId("v1:todos:todo")
	step := &automations.Step{ID: "store", Type: automations.StepTypeFunction, Function: &automations.FunctionStepConfig{Kind: "mutation", Name: "todos.createTodo", Args: map[string]any{"todoId": id, "title": "Reviewed task"}}}
	execute := func() error {
		_, err := (&steps.FunctionExecutor{}).Execute(stepCtx, step, &automations.StepContext{Engine: a.eng, Evaluator: automations.NewEvaluator()})
		return err
	}
	var wait *workstate.HumanWait
	require.ErrorAs(t, execute(), &wait)
	q := "query " + call("todos.todoById", map[string]any{"todoId": id})
	require.Empty(t, a.query(t, a.owner, q))
	r := approve()
	require.Equal(t, wait.ApprovalID, r.id)
	require.Equal(t, "function:todos.createTodo", r.plan.PreDispatchStep)
	admitted, err := a.eng.GoalPreDispatchResume(stepCtx, "function:todos.createTodo", memql.CheckpointResumeRequest{RunID: runID, StepKey: "store", ApprovalID: r.id})
	require.NoError(t, err)
	require.True(t, admitted)
	require.NoError(t, execute())
	rows := a.query(t, a.owner, q)
	require.Len(t, rows, 1)
	require.Equal(t, "Reviewed task", rowString(rows[0], "title"))
	require.Empty(t, a.query(t, a.owner+"-other", q))
}
