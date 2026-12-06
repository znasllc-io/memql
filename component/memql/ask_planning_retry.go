package memql

import (
	"context"

	"github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/work"
)

func (e *MemQLEngine) askQueryRows(ctx context.Context, name string, args map[string]any) ([]map[string]any, error) {
	call, err := parser.RenderCall(name, args)
	if err != nil {
		return nil, err
	}
	result, err := e.Execute(ContextWithFreshRead(ctx), "query "+call)
	if err != nil {
		return nil, err
	}
	return MaterializeRows(result.OutputPayload()), nil
}

func planningConversation(run map[string]any) map[string]any {
	input, _ := run["input"].(map[string]any)
	conversation, _ := input["conversation"].(map[string]any)
	return conversation
}

// The predecessor is immutable audit evidence. Follow only an explicitly
// admitted retry of this exact Ask turn; disconnecting or reading a snapshot
// can never submit more work. This also repairs a lost retry response.
func (e *MemQLEngine) projectAskPlanningRetry(ctx context.Context, turn *AskTurn, run map[string]any, readRun func(string) (map[string]any, error)) (map[string]any, error) {
	conversation := planningConversation(run)
	conversationID := BareShortId(stringArg(conversation, "id"))
	goalID := BareShortId(stringArg(run, "goalId"))
	if conversationID == "" || goalID == "" || BareShortId(turn.GoalID) != goalID || stringArg(conversation, "turnId") != turn.ID {
		return run, nil
	}
	for run["status"] == "failed" && run["errorCode"] == "compile_failed" {
		sourceID := BareShortId(stringArg(run, "id"))
		nextID := work.PlanningRetryRunID(sourceID)
		next, err := readRun(nextID)
		if err != nil {
			return nil, err
		}
		if next == nil {
			break
		}
		origin := planningConversation(next)
		if BareShortId(stringArg(next, "id")) != nextID || stringArg(next, "triggeredBy") != work.PlanningRetryPrefix+sourceID ||
			BareShortId(stringArg(next, "goalId")) != goalID || BareShortId(stringArg(origin, "id")) != conversationID || stringArg(origin, "turnId") != turn.ID ||
			BareShortId(stringArg(next, "ownerUserId")) != BareShortId(stringArg(run, "ownerUserId")) || next["mode"] != "live" {
			return run, nil
		}
		turn.RunID = nextID
		turn.Activity = []WorkEvent{}
		turn.Answer, turn.Error, turn.ErrorID, turn.Acknowledgement, turn.Workload = "", "", "", "", ""
		turn.EndedAt, turn.AcknowledgedAt, turn.Question = nil, nil, nil
		routing, _ := next["routing"].(map[string]any)
		turn.Route = &AskRoute{Source: stringArg(routing, "source"), Level: stringArg(routing, "level"), Destination: stringArg(routing, "destination")}
		run = next
	}
	if run["status"] != "failed" || run["errorCode"] != "compile_failed" {
		return run, nil
	}
	goals, err := e.askQueryRows(ctx, "workGoalForOwner", map[string]any{"goalId": goalID})
	if err != nil {
		return nil, err
	}
	if len(goals) != 1 || !work.CanRetryPlanning(goals[0], run) {
		return run, nil
	}
	steps, err := e.workRows(ctx, "workStepsForOwnerRun", turn.RunID)
	if err != nil {
		return nil, err
	}
	if len(steps) != 0 {
		return run, nil
	}
	conflicts, err := e.askQueryRows(ctx, "workContinuationConflictsForOwnerGoal", map[string]any{"goalId": goalID, "runVersion": askRouteRunVersion(run)})
	if err != nil {
		return nil, err
	}
	turn.CanRetryPlanning = len(conflicts) == 0
	return run, nil
}
