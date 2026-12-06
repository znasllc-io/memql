package memql

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/work"
	"github.com/znasllc-io/memql/core/common"
)

// Completed receipts and unexecuted IDs must both be visible before a native
// call can publish an approval on another replica.
func (e *MemQLEngine) saveGoalToolCheckpoint(ctx context.Context, prefix, results []common.ChatMessage) error {
	run, ok := common.RunFromContext(ctx)
	if !ok || run.GoalId == "" || run.OwnerUserId == "" || run.StepKey == "" || run.Mode == common.RunModeReplay || e.goalEffectReviewer == nil {
		return nil
	}
	batch := append([]common.ChatMessage(nil), prefix...)
	for _, result := range results {
		if result.Role == "tool" {
			batch = append(batch, result)
		}
	}
	// Journal maintenance is a consequence of running the harness.
	ctx = context.WithValue(ctx, dynamicGoalActionKey{}, false)
	if err := e.SaveWorkContinuation(ctx, common.ClosePendingWorkCalls(batch)); err != nil {
		return fmt.Errorf("%w: saving goal tool receipts: %w", ErrWorkCheckpointRequired, err)
	}
	return nil
}

// SaveWorkContinuation is a barrier before asking a person. It keeps the exact
// completed tool exchanges; resumption does not reconstruct effects from prose.
func (e *MemQLEngine) SaveWorkContinuation(ctx context.Context, messages []common.ChatMessage) error {
	run, ok := common.RunFromContext(ctx)
	ac, _ := auth.AccessFromContext(ctx)
	if !ok || ac == nil || BareShortId(ac.UserId) != BareShortId(run.OwnerUserId) {
		return fmt.Errorf("continuation requires owned work")
	}
	overrideKey, err := common.StepOverrideFingerprint(run.Override)
	if err != nil {
		return fmt.Errorf("invalid checkpoint override: %w", err)
	}
	raw, err := json.Marshal(messages)
	if err != nil {
		return err
	}
	// Append a receipt rather than read-merging the run row. Heartbeats,
	// cancellation and answers can arrive on another replica during this write.
	call, err := parser.RenderCall("createWorkObservation", map[string]any{
		"observationId": continuationID(run, raw),
		"runId":         run.RunId, "stepKey": run.StepKey, "kind": "note", "content": "Saved execution progress",
		// Tool output may contain NUL, which JSON allows but PostgreSQL JSONB
		// cannot represent in a string. Encode the complete exchange rather than
		// strip bytes or change tool arguments/results (and their receipt hash).
		"data": map[string]any{"continuation": true, "rerunRequestId": run.RerunRequestId, "overrideKey": overrideKey, "messagesEncoding": "json-base64-v1", "messages": base64.StdEncoding.EncodeToString(raw)},
	})
	if err != nil {
		return err
	}
	_, err = e.Execute(auth.ContextWithInternalOrigin(ctx), "mutation "+call)
	return err
}

func (e *MemQLEngine) RestoreWorkContinuation(ctx context.Context, messages []common.ChatMessage) ([]common.ChatMessage, error) {
	run, ok := common.RunFromContext(ctx)
	if ok && run.Continuation != nil {
		if run.Continuation.StepKey != run.StepKey || run.Mode == common.RunModeReplay {
			return nil, fmt.Errorf("work continuation does not match this execution")
		}
		if _, err := e.PrepareWorkContinuation(ctx, CheckpointResumeRequest{RunID: run.RunId, StepKey: run.StepKey, ApprovalID: run.Continuation.ApprovalID, RerunRequestID: run.RerunRequestId}); err != nil {
			return nil, err
		}
	}
	if !ok || run.GoalId == "" || run.Mode == common.RunModeReplay {
		return messages, nil
	}
	rows, err := e.workRows(ContextWithFreshRead(ctx), "workRunForOwner", run.RunId)
	if err != nil {
		return nil, err
	}
	if len(rows) != 1 {
		return nil, fmt.Errorf("work continuation is unavailable")
	}
	call, err := parser.RenderCall("workContinuationForOwnerRun", map[string]any{"runId": run.RunId, "stepKey": run.StepKey})
	if err != nil {
		return nil, err
	}
	result, err := e.Execute(ContextWithFreshRead(ctx), "query "+call)
	if err != nil {
		return nil, err
	}
	checkpoints := MaterializeRows(result.OutputPayload())
	if len(checkpoints) == 0 {
		if run.Continuation != nil {
			return nil, fmt.Errorf("the required work checkpoint is missing")
		}
		return messages, nil
	}
	if run.Continuation != nil && BareShortId(stringField(checkpoints[0], "id")) != BareShortId(run.Continuation.ObservationID) {
		return nil, fmt.Errorf("the required work checkpoint changed")
	}
	saved, _ := checkpoints[0]["data"].(map[string]any)
	if !continuationExecutionMatches(run, saved) {
		if run.Continuation != nil {
			return nil, fmt.Errorf("the required work checkpoint belongs to another execution request")
		}
		return messages, nil
	}
	prior, err := decodeWorkContinuation(saved)
	if err != nil {
		return nil, err
	}
	if len(prior) == 0 {
		if run.Continuation != nil {
			return nil, fmt.Errorf("the required work checkpoint is empty")
		}
		return messages, nil
	}
	if run.Continuation != nil {
		canonical, err := json.Marshal(prior)
		if err != nil || BareShortId(run.Continuation.ObservationID) != continuationID(run, canonical) {
			return nil, fmt.Errorf("the required work checkpoint content changed")
		}
	}
	// Refresh instructions/profile context rather than resurrecting the system
	// prompt captured by a previous replica or before a profile change.
	if len(messages) > 0 && messages[0].Role == "system" && prior[0].Role == "system" {
		prior[0] = messages[0]
	}
	// Older checkpoints may have summarized away the section prompt once an
	// approval became the newest human message. Recover the current contract
	// from the executing automation, after checkpoint/lineage validation, rather
	// than asking a model to reconstruct it from evidence or an earlier summary.
	prior, err = restoreWorkInstruction(prior, messages)
	if err != nil {
		return nil, err
	}
	// Keep current instructions and the person's newly recorded answers. The
	// saved tail already contains the original request and completed results.
	for _, m := range messages {
		if m.Role == "user" && strings.HasPrefix(m.Content, "[Recorded answer for this ") {
			found := false
			for _, previous := range prior {
				if previous.Role == m.Role && previous.Content == m.Content {
					found = true
					break
				}
			}
			if !found {
				prior = append(prior, m)
			}
		}
	}
	return prior, nil
}

func restoreWorkInstruction(prior, current []common.ChatMessage) ([]common.ChatMessage, error) {
	var instruction *common.ChatMessage
	for _, message := range current {
		if common.IsWorkInstruction(message) {
			if instruction != nil || strings.TrimSpace(message.Content) == "" {
				return nil, fmt.Errorf("current work instruction is empty or ambiguous")
			}
			copy := message
			instruction = &copy
		}
	}
	if instruction == nil {
		return prior, nil
	}
	// Replace stale markers and upgrade an exact, unmarked legacy copy without
	// duplicating it. Keep all other human corrections and completed exchanges
	// in order. This rebuilds the live context, never the immutable saved receipt.
	refreshed := make([]common.ChatMessage, 0, len(prior)+1)
	for _, message := range prior {
		if common.IsWorkInstruction(message) || (message.Role == "user" && message.Name == "" && message.Content == instruction.Content) {
			continue
		}
		refreshed = append(refreshed, message)
	}
	position := 0
	if len(refreshed) > 0 && refreshed[0].Role == "system" {
		position = 1
	}
	refreshed = append(refreshed, common.ChatMessage{})
	copy(refreshed[position+1:], refreshed[position:])
	refreshed[position] = *instruction
	return refreshed, nil
}

func continuationID(run common.RunContext, raw []byte) string {
	overrideKey, err := common.StepOverrideFingerprint(run.Override)
	if err != nil {
		return ""
	}
	prefix := []byte(run.StepKey)
	if run.RerunRequestId != "" {
		// A fresh rerun cannot overwrite an earlier identical transcript or borrow
		// its approval. Preserve the identity of existing ordinary checkpoints.
		prefix, _ = json.Marshal([]string{"rerun-v1", run.StepKey, run.RerunRequestId})
	}
	if overrideKey != "" {
		prefix, _ = json.Marshal([]string{"override-v1", run.StepKey, run.RerunRequestId, overrideKey})
	}
	return fmt.Sprintf("continuation-%s-%x", BareShortId(run.RunId), sha256.Sum256(append(prefix, raw...)))
}

func decodeWorkContinuation(saved map[string]any) ([]common.ChatMessage, error) {
	var raw []byte
	var err error
	switch saved["messagesEncoding"] {
	case nil:
		// Existing immutable receipts contain the array directly. Keep them
		// resumable without rewriting their content-addressed identity.
		raw, err = json.Marshal(saved["messages"])
	case "json-base64-v1":
		encoded, ok := saved["messages"].(string)
		if !ok {
			return nil, fmt.Errorf("invalid encoded work checkpoint")
		}
		raw, err = base64.StdEncoding.DecodeString(encoded)
	default:
		return nil, fmt.Errorf("unsupported work checkpoint encoding")
	}
	if err != nil {
		return nil, fmt.Errorf("invalid work checkpoint encoding")
	}
	var messages []common.ChatMessage
	if err := json.Unmarshal(raw, &messages); err != nil {
		return nil, fmt.Errorf("invalid work checkpoint messages")
	}
	return messages, nil
}

// PrepareWorkContinuation proves an answered suspension belongs to this owner,
// run and step, then binds the continuation to one content-addressed receipt.
// RestoreWorkContinuation rechecks the proof before a model or tool can run.
func (e *MemQLEngine) PrepareWorkContinuation(ctx context.Context, request CheckpointResumeRequest) (context.Context, error) {
	run, ok := common.RunFromContext(ctx)
	ac, _ := auth.AccessFromContext(ctx)
	if !ok || run.GoalId == "" || run.OwnerUserId == "" || ac == nil ||
		BareShortId(ac.UserId) != BareShortId(run.OwnerUserId) || BareShortId(run.RunId) != BareShortId(request.RunID) ||
		request.StepKey == "" || request.ApprovalID == "" || request.RerunRequestID != run.RerunRequestId || run.Mode == common.RunModeReplay {
		return nil, fmt.Errorf("continuation requires the unchanged owned work execution")
	}
	ctx = ContextWithFreshRead(ctx)
	rows, err := e.workRows(ctx, "workRunForOwner", run.RunId)
	if err != nil {
		return nil, err
	}
	if len(rows) != 1 || rows[0]["cancelRequested"] == true || stringField(rows[0], "status") != "running" ||
		BareShortId(stringField(rows[0], "goalId")) != BareShortId(run.GoalId) ||
		BareShortId(stringField(rows[0], "humanResumeId")) != BareShortId(request.ApprovalID) {
		return nil, fmt.Errorf("the run is not continuing from this human decision")
	}
	storedRerun, _ := rows[0]["rerun"].(map[string]any)
	if stringField(storedRerun, "requestId") != request.RerunRequestID {
		return nil, fmt.Errorf("the execution request changed before continuation")
	}
	if stringField(storedRerun, "stepKey") == request.StepKey {
		recorded, _ := storedRerun["override"].(map[string]any)
		if !common.SameStepOverride(common.StepOverrideFromRecord(recorded), run.Override) {
			return nil, fmt.Errorf("the execution override changed before continuation")
		}
	}
	read := func(name string, args map[string]any) ([]map[string]any, error) {
		call, err := parser.RenderCall(name, args)
		if err != nil {
			return nil, err
		}
		result, err := e.Execute(ctx, "query "+call)
		if err != nil {
			return nil, err
		}
		return MaterializeRows(result.OutputPayload()), nil
	}
	approvals, err := read("workApprovalForOwner", map[string]any{"approvalId": request.ApprovalID})
	if err != nil {
		return nil, err
	}
	if len(approvals) != 1 {
		return nil, fmt.Errorf("the human decision is unavailable")
	}
	a := approvals[0]
	if contract, _, optional := work.OptionalFeedback(a); optional {
		if contract["templateFingerprint"] != rows[0]["templateFingerprint"] || stringField(contract, "rerunRequestId") != run.RerunRequestId {
			return nil, fmt.Errorf("optional clarification belongs to another execution")
		}
	}
	decision, kind := stringField(a, "decision"), stringField(a, "kind")
	subject, _ := a["subject"].(map[string]any)
	answer, _ := a["answer"].(map[string]any)
	permissionGuidance := decision == "answered" &&
		BareShortId(stringField(a, "decidedBy")) == BareShortId(run.OwnerUserId) &&
		WorkPermissionGuidance(kind, subject, answer, stringField(a, "artifactHash"))
	approvedPlan := false
	if kind == work.ApprovalKindPlanReview && decision == "approved" && subject["reviewType"] == work.GoalExecutionReview &&
		stringField(subject, "stepKey") == request.StepKey && stringField(subject, "rerunRequestId") == request.RerunRequestID &&
		BareShortId(stringField(a, "decidedBy")) == BareShortId(run.OwnerUserId) {
		verifier, ok := e.goalEffectReviewer.(interface {
			VerifyGoalPlanCheckpoint(context.Context, string, string, string, string, string, string) error
		})
		hash := stringField(a, "artifactHash")
		if !ok || hash == "" || work.ArtifactHash(subject) != hash {
			return nil, fmt.Errorf("the signed plan checkpoint is unavailable")
		}
		if err := verifier.VerifyGoalPlanCheckpoint(ctx, run.OwnerUserId, run.RunId, request.ApprovalID, hash, request.StepKey, request.RerunRequestID); err != nil {
			return nil, err
		}
		approvedPlan = true
	}
	if BareShortId(stringField(a, "runId")) != BareShortId(run.RunId) || stringField(a, "stepKey") != request.StepKey ||
		!((kind == "feedback" && (decision == "answered" || (decision == "" && work.OptionalFeedbackContinued(a, time.Now())))) || (kind == "scopeElevation" && decision == "approved") || permissionGuidance || approvedPlan) {
		return nil, fmt.Errorf("the human decision does not authorize this continuation")
	}
	checkpoints, err := read("workContinuationForOwnerRun", map[string]any{"runId": run.RunId, "stepKey": request.StepKey})
	if err != nil {
		return nil, err
	}
	if len(checkpoints) != 1 {
		return nil, fmt.Errorf("the saved work checkpoint is unavailable")
	}
	saved, _ := checkpoints[0]["data"].(map[string]any)
	if !continuationExecutionMatches(run, saved) {
		return nil, fmt.Errorf("the saved checkpoint belongs to another execution request")
	}
	messages, err := decodeWorkContinuation(saved)
	if err != nil || len(messages) == 0 {
		return nil, fmt.Errorf("the saved work checkpoint is invalid")
	}
	run.StepKey = request.StepKey
	canonical, err := json.Marshal(messages)
	if err != nil {
		return nil, err
	}
	checkpointID := BareShortId(stringField(checkpoints[0], "id"))
	modelCheckpoint := kind == "feedback" && (work.IsModelCallCheckpoint(subject) || work.IsProgressFeedback(subject))
	if work.IsProgressFeedback(subject) && (subject["continuationAllowed"] == false || work.ArtifactHash(subject) != stringField(a, "artifactHash") || BareShortId(stringField(a, "decidedBy")) != BareShortId(run.OwnerUserId)) {
		return nil, fmt.Errorf("the progress decision changed or cannot continue work")
	}

	if modelCheckpoint {
		answer, _ := a["answer"].(map[string]any)
		feedback, _ := answer["feedback"].(string)
		guided := strings.TrimSpace(feedback) != "" && feedback == strings.TrimSpace(feedback) && utf8.RuneCountInString(feedback) <= 4000
		if len(answer) != 1 || (answer["value"] != "retry" && !guided) {
			return nil, fmt.Errorf("the provider checkpoint has no retry or guidance answer")
		}
	}
	if modelCheckpoint {
		if stringField(subject, "resumeKind") != "checkpoint" || BareShortId(stringField(subject, "continuationId")) != checkpointID {
			return nil, fmt.Errorf("the decision does not name this saved checkpoint")
		}
	}
	if checkpointID != continuationID(run, canonical) {
		return nil, fmt.Errorf("the saved work checkpoint content changed")
	}
	// Approved desktop/file/http sessions carry the same native witness as
	// guidance on them. Approval must not allow a forged or changed pending
	// call to skip the exact binding check merely because it grants a scope.
	approvedScopeCheckpoint := kind == work.ApprovalKindScopeElevation && decision == "approved" && subject["nativeScopeCheckpoint"] != nil
	if (permissionGuidance || approvedScopeCheckpoint) && subject["computerPermission"] == nil {
		if !scopeCheckpointMatches(run, subject, checkpointID, messages) {
			return nil, fmt.Errorf("the computer scope decision does not name this pending call")
		}
	}
	run.Continuation = &common.StepContinuation{StepKey: request.StepKey, ObservationID: checkpointID, ApprovalID: request.ApprovalID, OverrideKey: stringField(saved, "overrideKey")}
	return common.ContextWithRun(ctx, run), nil
}

// PrepareWorkTool revises only a classifier estimate, through the work
// integration's durable writer. It never grants permission or changes a goal.
func (e *MemQLEngine) PrepareWorkTool(ctx context.Context) error {
	run, ok := common.RunFromContext(ctx)
	ac, _ := auth.AccessFromContext(ctx)
	if !ok || ac == nil || BareShortId(ac.UserId) != BareShortId(run.OwnerUserId) {
		return fmt.Errorf("workload transition requires owned work")
	}
	writer, ok := e.IntegrationByName("work").(interface {
		PrepareWorkTool(context.Context) (bool, error)
	})
	if !ok {
		return fmt.Errorf("workload coordination is unavailable")
	}
	_, err := writer.PrepareWorkTool(ctx)
	return err
}

func continuationExecutionMatches(run common.RunContext, saved map[string]any) bool {
	key, err := common.StepOverrideFingerprint(run.Override)
	return err == nil && stringField(saved, "overrideKey") == key && stringField(saved, "rerunRequestId") == run.RerunRequestId
}
