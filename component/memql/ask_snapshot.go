package memql

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/work"
)

// Merge one observer's receipt under a short database lock. Holding a copy of
// the whole transcript while another request runs must never erase that turn.
// Nor does the observer's copy carry its turn's routing record back over what
// others wrote to it since: an agent's receipt for the message, a person's
// answer to its stop question, a later message settling its question.
func (e *MemQLEngine) askSaveTurn(ctx context.Context, conversationID string, turn AskTurn) error {
	release, err := e.lockAskConversationKind(ctx, conversationID, "write")
	if err != nil {
		return err
	}
	defer release()
	ctx = ContextWithFreshRead(ctx)
	row, err := e.askRead(ctx, conversationID)
	if err != nil {
		return err
	}
	raw, err := json.Marshal(row["transcript"])
	if err != nil {
		return err
	}
	var transcript askTranscript
	if err := json.Unmarshal(raw, &transcript); err != nil {
		return err
	}

	for n := range transcript.Turns {
		if transcript.Turns[n].ID == turn.ID {
			if saved := transcript.Turns[n].Routed; saved != nil {
				turn.Routed = saved
			}
			transcript.Turns[n] = turn
			title, _ := row["title"].(string)
			return e.askSave(ctx, conversationID, title, transcript)
		}
	}
	return fmt.Errorf("the accepted conversation turn is unavailable")
}

// A read projection over durable runs. It does not start work or mutate a
// transcript: reconnecting on any replica reconstructs progress and results.
func (e *MemQLEngine) askConversationSnapshotBuiltin(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	ctx = ContextWithFreshRead(ctx)
	row, err := e.askRead(ctx, stringArg(args, "conversationId"))
	if err != nil {
		return nil, err
	}
	raw, err := json.Marshal(row["transcript"])
	if err != nil {
		return nil, err
	}
	var transcript askTranscript
	if err := json.Unmarshal(raw, &transcript); err != nil {
		return nil, err
	}
	conversationID := stringArg(args, "conversationId")
	for n := range transcript.Turns {
		turn := &transcript.Turns[n]
		key := turn.failureKey(conversationID)
		for idx, event := range turn.Activity {
			turn.Activity[idx] = askPublicActivity(event, key)
		}
		// A turn can fail before it receives a run. Older turns stored the
		// diagnostic as display text; keep it in the logs before projecting it.
		if turn.RunID == "" && turn.Error != "" && turn.State == "error" {
			failure := askPublicFailure(key, "", errors.New(turn.Error))
			if turn.ErrorID == "" {
				e.logAskFailure(ctx, failure, conversationID, turn.ID, "")
			}
			turn.Error, turn.ErrorID = failure.Error(), failure.ErrorID
		}
	}
	if err := e.refreshAskRuns(ctx, &transcript); err != nil {
		return nil, err
	}
	row["transcript"] = transcript
	row["title"] = askConversationTitle(stringArg(row, "title"), transcript)
	raw, err = json.Marshal(row)
	if err != nil {
		return nil, err
	}
	return []memorynodes.MemoryNode{{ID: fmt.Sprint(row["id"]), Payload: raw}}, nil
}

// refreshAskRuns brings every turn's work up to date for a reader, routed
// turns included: each target and stop question as its run is now
// (projectAskRouting).
func (e *MemQLEngine) refreshAskRuns(ctx context.Context, transcript *askTranscript) error {
	return e.refreshAskTranscript(ctx, transcript, true)
}

// refreshAskTranscript brings every turn's work up to date from its run. With
// routing, a routed turn's targets and stop questions are projected over
// their runs too. That projection is a reader's view and never a record: a
// transcript that is saved again is refreshed without it, so what routing
// recorded -- a queued message, an unanswered stop question, the title a
// message was sent under -- stays as it was written.
func (e *MemQLEngine) refreshAskTranscript(ctx context.Context, transcript *askTranscript, routing bool) error {
	ctx = ContextWithFreshRead(ctx)
	// A request a routed message answered already says so on that message
	// ("To {goal} · Answered"). Its projected "Guidance sent" turn would say it
	// twice, so it is not projected, and a copy saved before the message
	// recorded where it went is not shown either.
	routedAnswers := askRoutedApprovals(transcript.Turns)
	if len(routedAnswers) > 0 {
		transcript.Turns = slices.DeleteFunc(transcript.Turns, func(turn AskTurn) bool {
			return turn.AnswerOnly && turn.ID == "guidance-"+BareShortId(turn.ApprovalID) && routedAnswers[BareShortId(turn.ApprovalID)]
		})
	}
	var answers []AskTurn
	seen := map[string]bool{}
	for _, turn := range transcript.Turns {
		seen[turn.ID] = true
	}
	// Discussion links are separate from visible turns: merely opening a
	// request invokes no model and must not manufacture a chat message.
	if len(transcript.ApprovalIDs) > maxAskApprovalLinks {
		return fmt.Errorf("conversation linked requests exceed their limit")
	}
	linked := map[string]bool{}
	for _, approvalID := range transcript.ApprovalIDs {
		approvalID = BareShortId(approvalID)
		if approvalID == "" || linked[approvalID] {
			continue
		}
		linked[approvalID] = true
		approval, _, err := e.approvalRows(ctx, approvalID)
		if err != nil {
			return err
		}
		_, answer := askFeedbackProjection(approval)
		if answer != nil && !seen[answer.ID] && !routedAnswers[BareShortId(answer.ApprovalID)] {
			answers = append(answers, *answer)
			seen[answer.ID] = true
		}
	}
	// One fresh read per run, shared by every turn, target and stop question
	// that names it. A run the caller cannot read is nil.
	runs := map[string]map[string]any{}
	readRun := func(runID string) (map[string]any, error) {
		key := BareShortId(runID)
		if key == "" {
			return nil, nil
		}
		if run, cached := runs[key]; cached {
			return run, nil
		}
		rows, err := e.workRows(ctx, "workRunForOwner", runID)
		if err != nil {
			return nil, err
		}
		var run map[string]any
		if len(rows) == 1 {
			run = rows[0]
		}
		runs[key] = run
		return run, nil
	}
	if routing {
		for n := range transcript.Turns {
			if err := projectAskRouting(transcript.Turns[n].Routed, readRun); err != nil {
				return err
			}
		}
	}
	for n := range transcript.Turns {
		turn := &transcript.Turns[n]
		if turn.RunID == "" {
			continue
		}
		run, err := readRun(turn.RunID)
		if err != nil {
			return err
		}
		if run == nil {
			return fmt.Errorf("conversation work is unavailable")
		}
		turn.CanRetryPlanning = false
		if run["errorCode"] == "compile_failed" && run["status"] == "failed" {
			run, err = e.projectAskPlanningRetry(ctx, turn, run, readRun)
			if err != nil {
				return err
			}
		}
		turn.WorkStatus, _ = run["status"].(string)
		waiting, _ := run["waitingOn"].(map[string]any)
		questions, err := e.workRows(ctx, "workApprovalsForOwnedRun", turn.RunID)
		if err != nil {
			return err
		}
		turn.Question = nil
		for _, row := range questions {
			question, answer := askFeedbackProjection(row)
			if recovery := askProgressRecoveryQuestion(row, run); recovery != nil {
				question = recovery
			}
			contract, _, optional := work.OptionalFeedback(row)
			rerun, _ := run["rerun"].(map[string]any)
			currentOptional := optional && contract["templateFingerprint"] == run["templateFingerprint"] && stringArg(contract, "rerunRequestId") == stringArg(rerun, "requestId")
			if question != nil && ((run["status"] == "waiting" && BareShortId(fmt.Sprint(waiting["subject"])) == question.ID) || (run["status"] == "running" && question.Continued && currentOptional && turn.Question == nil)) {
				turn.Question = question
			}
			if answer != nil && !seen[answer.ID] && !routedAnswers[BareShortId(answer.ApprovalID)] {
				answers = append(answers, *answer)
				seen[answer.ID] = true
			}
		}
		// The journal is authoritative even for a saved completed turn: an
		// earlier observer may have persisted drafts from a superseded attempt.
		outcome, _ := run["classification"].(map[string]any)
		workload, _ := outcome["workload"].(string)
		ack, _ := outcome["acknowledgement"].(string)
		turn.Background = (workload != "" && workload != "quick") || strings.TrimSpace(ack) != "" || turn.Question != nil
		if !turn.Background {
			turn.Acknowledgement, turn.AcknowledgedAt = "", nil
		}
		if ack != "" && turn.Background {
			turn.Acknowledgement = ack
			if at, valid := askTimestamp(outcome["acknowledgedAt"]); valid {
				turn.AcknowledgedAt = &at
			}
		}
		turn.WorkTitle = askTurnWorkTitle(run, *turn)
		if workload, _ := outcome["workload"].(string); workload != "" {
			turn.Workload = workload
		}
		answer, err := e.followWorkRun(context.WithValue(ctx, workFollowModeKey{}, followSnapshot), turn.RunID, nil, func(event WorkEvent) error {
			for index, prior := range turn.Activity {
				if prior.ID == event.ID {
					turn.Activity[index] = event
					return nil
				}
			}
			turn.Activity = append(turn.Activity, event)
			return nil
		})
		var pending *workPending
		switch {
		case errors.As(err, &pending):
			turn.Answer = turn.Acknowledgement
			turn.State, turn.Error, turn.ErrorID, turn.EndedAt = "queued", "", "", nil
			if pending.Waiting {
				turn.State, turn.Background = "waiting", true
			}
		case err != nil:
			if run["status"] != "failed" && run["status"] != "cancelled" && run["status"] != "abandoned" {
				return err
			}
			failure := askPublicFailure(turn.RunID, turn.WorkStatus, err)
			if turn.ErrorID == "" {
				e.logAskFailure(ctx, failure, "", turn.ID, turn.RunID)
			}
			turn.State, turn.Error, turn.ErrorID = "error", failure.Error(), failure.ErrorID
		default:
			turn.State, turn.Error, turn.ErrorID = "done", "", ""
		}
		// A timed optional wait leaves its question answerable while this
		// same run continues. Only a terminal outcome clears that control.
		continued := turn.State == "queued" && turn.Question != nil && turn.Question.Optional && turn.Question.Continued
		if turn.State != "waiting" && !continued {
			turn.Question = nil
		}
		if answer != "" && turn.State == "done" {
			turn.Answer = answer
		}
		if turn.State == "done" || turn.State == "error" {
			if ended, valid := askTimestamp(run["finishedAt"]); valid {
				turn.EndedAt = &ended
			}
		}
	}
	transcript.Turns = append(transcript.Turns, answers...)
	return nil
}

// Project the durable answer after an interrupted release, never a new draft.
func askProgressRecoveryQuestion(approval, run map[string]any) *AskQuestion {
	subject, _ := approval["subject"].(map[string]any)
	answer, _ := approval["answer"].(map[string]any)
	waiting, _ := run["waitingOn"].(map[string]any)
	if approval["kind"] != "feedback" || approval["decision"] != "answered" || !work.IsProgressFeedback(subject) || len(answer) != 1 ||
		run["status"] != "waiting" || run["cancelRequested"] == true || waiting["kind"] != "approval" ||
		BareShortId(stringArg(waiting, "subject")) != BareShortId(stringArg(approval, "id")) {
		return nil
	}
	stop := answer["value"] == "abandon"
	if !stop && answer["value"] != "retry" && strings.TrimSpace(stringArg(answer, "feedback")) == "" {
		return nil
	}
	text := "Your answer was saved, but work has not resumed."
	if stop {
		text = "Your answer was saved, but work has not stopped."
	}
	return &AskQuestion{ID: BareShortId(stringArg(approval, "id")), Text: text, Kind: "choice", ChoiceOnly: true, ResumeAnswer: answer, Options: []map[string]any{}}
}

// askRoutedApprovals are the requests routed messages delivered to: each one
// took a message as its answer, and the message says so.
func askRoutedApprovals(turns []AskTurn) map[string]bool {
	answered := map[string]bool{}
	for _, turn := range turns {
		if turn.Routed == nil {
			continue
		}
		for _, target := range turn.Routed.Targets {
			if approval := BareShortId(target.ApprovalID); approval != "" && routeDelivered(target.Status) {
				answered[approval] = true
			}
		}
	}
	return answered
}
