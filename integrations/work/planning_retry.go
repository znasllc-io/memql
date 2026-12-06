package work

import (
	"context"
	"fmt"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/memql"
	workstate "github.com/znasllc-io/memql/component/work"
	"github.com/znasllc-io/memql/core/common"
)

// A planning retry makes one new attempt against the existing goal's budget.
// Deriving its ID from the failed attempt lets another replica return the same
// receipt after a lost reply, even if the original execution has since resumed.
func (i *Integration) handleRetryWorkPlanning(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	ac, err := requirePrincipal(ctx)
	if err != nil {
		return nil, err
	}
	if rc, ok := common.RunFromContext(ctx); (ok && rc.IsRun()) || !auth.ChoiceIsThePersons(ctx) || auth.BorrowedForVisitor(ctx) {
		return nil, fmt.Errorf("work: retrying planning requires the owner's own decision")
	}
	subject, ok := auth.SubjectFromContext(ctx)
	if !ok || !auth.CapableFor(ctx, subject, "read", "app:ask") {
		return nil, fmt.Errorf("work: Ask is unavailable")
	}
	sourceID, source := argString(args, "runId"), argString(args, "source")
	if sourceID == "" || source == "" {
		return nil, fmt.Errorf("work: choose a failed planning attempt and an inference source")
	}
	choice, err := memql.ParseRouteChoice(source, "")
	if err != nil {
		return nil, err
	}
	if checker, ok := i.engine.(interface {
		CheckRouteChoice(context.Context, common.RouteChoice) error
	}); ok {
		if err := checker.CheckRouteChoice(ctx, choice); err != nil {
			return nil, err
		}
	}
	ctx = memql.ContextWithFreshRead(ctx)
	sourceRun, err := i.readOwnRun(ctx, sourceID)
	if err != nil {
		return nil, err
	}
	sourceID = rowString(sourceRun, "id")
	goalID := rowString(sourceRun, "goalId")
	if goalID == "" {
		return nil, fmt.Errorf("work: this attempt has no goal")
	}
	owner := ac.UserId
	retryID := runConcept + ":" + workstate.PlanningRetryRunID(sourceID)
	marker := workstate.PlanningRetryPrefix + memql.BareShortId(sourceID)
	status, err := i.admitPlanningRetry(ctx, goalID, sourceID, retryID, marker, choice.Source, owner)
	if err != nil {
		return nil, err
	}
	if status == runStatusCompiling {
		// Intake and the durable graph event share the same compiler claim.
		// Release the lifecycle lock before dispatch; the planner needs it too.
		i.dispatchCompile(ctx, CompileRequest{GoalId: goalID, RunId: retryID, OwnerUserId: owner})
	}
	return i.resultNode(map[string]any{"goalId": goalID, "runId": retryID, "sourceRunId": sourceID, "status": status, "source": choice.Source}), nil
}

func (i *Integration) admitPlanningRetry(ctx context.Context, goalID, sourceID, retryID, marker, source, owner string) (string, error) {
	release, err := i.decisionGate(ctx, "goal-lifecycle-"+memql.BareShortId(goalID))
	if err != nil {
		return "", err
	}
	defer release()
	st := i.store()
	// Read under the caller's current authority AFTER the same gate that
	// accepts/closes a goal. A closed goal never gains a new attempt.
	prior, err := st.runForOwner(ctx, retryID)
	if err != nil {
		return "", err
	}
	if prior != nil {
		if rowString(prior, "triggeredBy") != marker || memql.BareShortId(rowString(prior, "goalId")) != memql.BareShortId(goalID) ||
			memql.BareShortId(rowString(prior, "ownerUserId")) != memql.BareShortId(owner) || common.RouteChoiceFrom(prior["routing"]).Source != source {
			return "", fmt.Errorf("work: this attempt already has a different planning retry")
		}
		return rowString(prior, "status"), nil
	}
	goal, err := st.goalForOwner(ctx, goalID)
	if err != nil {
		return "", err
	}
	run, err := st.runForOwner(ctx, sourceID)
	if err != nil {
		return "", err
	}
	if !workstate.CanRetryPlanning(goal, run) || memql.BareShortId(rowString(run, "ownerUserId")) != memql.BareShortId(owner) {
		return "", fmt.Errorf("work: only an open work item whose planning failed before execution can be retried")
	}
	version, ok := rowTime(run, "createdAt")
	if !ok {
		return "", fmt.Errorf("work: the original planning attempt has no verifiable version")
	}
	conflicts, err := st.query(ctx, "query "+call("workContinuationConflictsForOwnerGoal", map[string]any{"goalId": goalID, "runVersion": rfc(version)}))
	if err != nil {
		return "", err
	}
	if len(conflicts) != 0 {
		return "", fmt.Errorf("work: another attempt has already started for this work")
	}
	steps, err := st.query(ctx, "query "+call("workStepsForOwnerRun", map[string]any{"runId": sourceID}))
	if err != nil {
		return "", err
	}
	if len(steps) != 0 {
		return "", fmt.Errorf("work: execution has already started for this attempt")
	}
	if !i.hasCompileSurface() {
		return "", errNoCompileSurface
	}
	authority, err := auth.CaptureExecutionAuthority(ctx)
	if err != nil {
		return "", err
	}
	// The person only chose the inference source. Keep the destination, spend
	// restrictions, original input (including Ask linkage) and frozen Spine.
	routing := common.RouteChoiceFrom(run["routing"])
	routing.Source, routing.By, routing.ByMachine = source, owner, false
	err = st.createRunRow(ownerActor(ctx, owner), runSeed{
		RunId: retryID, GoalId: goalID, AutomationName: compilingAutomationName,
		Spine: rowMap(run, "spine"), ExecutionAuthority: authority, Input: rowMap(run, "input"),
		TriggeredBy: marker, Mode: modeLive, Status: runStatusCompiling, OwnerUserId: owner,
		StartedAt: i.clock().UTC(), Routing: routing,
	})
	return runStatusCompiling, err
}
