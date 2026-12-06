package memql

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/work"
	"github.com/znasllc-io/memql/core/airoute"
	"github.com/znasllc-io/memql/core/id"
)

type AskTurn struct {
	ApprovalID       string       `json:"approvalId,omitempty"`
	Advisor          bool         `json:"advisor,omitempty"`
	VoiceInterrupted bool         `json:"voiceInterrupted,omitempty"`
	ID               string       `json:"id"`
	Prompt           string       `json:"prompt"`
	Answer           string       `json:"answer"`
	Context          string       `json:"context,omitempty"`
	State            string       `json:"state"`
	StartedAt        time.Time    `json:"startedAt"`
	EndedAt          *time.Time   `json:"endedAt,omitempty"`
	Activity         []WorkEvent  `json:"activity"`
	Error            string       `json:"error,omitempty"`
	ErrorID          string       `json:"errorId,omitempty"`
	CanRetryPlanning bool         `json:"canRetryPlanning,omitempty"`
	GoalID           string       `json:"goalId,omitempty"`
	RunID            string       `json:"runId,omitempty"`
	Workload         string       `json:"workload,omitempty"`
	Background       bool         `json:"background,omitempty"`
	Acknowledgement  string       `json:"acknowledgement,omitempty"`
	AcknowledgedAt   *time.Time   `json:"acknowledgedAt,omitempty"`
	WorkStatus       string       `json:"workStatus,omitempty"`
	WorkTitle        string       `json:"workTitle,omitempty"`
	Question         *AskQuestion `json:"question,omitempty"`
	AnswerOnly       bool         `json:"answerOnly,omitempty"`
	// Route is the source choice the turn's goal was opened with; absent for
	// Auto. The run row carries the choice every node honours -- this is the
	// conversation's own record of it.
	Route *AskRoute `json:"route,omitempty"`
	// Attachments are the Library files the person attached to this message,
	// resolved under them when the turn opened (ask_attachments.go).
	Attachments []AskAttachment `json:"attachments,omitempty"`
	// Routed is where this message went when it reached goals already running
	// in the conversation (ask_route_turn.go); absent for a turn that only
	// opened its own goal.
	Routed *AskRouting `json:"routed,omitempty"`
}

type AskQuestion struct {
	ChoiceOnly   bool           `json:"choiceOnly,omitempty"`
	ResumeAnswer map[string]any `json:"resumeAnswer,omitempty"`
	Optional     bool           `json:"optional,omitempty"`
	Continued    bool           `json:"continued,omitempty"`
	ID           string         `json:"id"`
	Text         string         `json:"text"`
	Kind         string         `json:"kind"`
	// Presentation is how the question is shown: absent for words, "layouts"
	// for a choice of built-in email layouts (work.FeedbackPresentationLayouts).
	Presentation string `json:"presentation,omitempty"`
	// Options are {label, value}; on a choice of layouts each also carries
	// the wireframe the server drew for it, an SVG document, and on no other
	// question does an option carry one.
	Options []map[string]any `json:"options"`
}

// AskRoute is the conversation's source choice for one turn, as the wire
// carries it (AiChatMsg.provider and AiChatMsg.level): a Source -- empty for
// Auto, a pinned source, or a route `policy:<name>` -- and a Level, empty for
// Auto. ParseRouteChoice is its grammar.
type AskRoute struct {
	Source      string `json:"source,omitempty"`
	Level       string `json:"level,omitempty"`
	Destination string `json:"destination,omitempty"`
}

type askTranscript struct {
	Turns       []AskTurn `json:"turns"`
	ApprovalIDs []string  `json:"approvalIds,omitempty"`
}

// RunAsk is shared by text and live voice. Only the server can append an
// assistant message. Per-turn observation and short write locks span replicas;
// a lost request is never automatically re-executed with its side effects.
//
// route is the turn's source choice. It is checked FIRST -- a word outside the
// picker's vocabulary, or a route this cluster does not have, refuses the turn
// with a *RouteChoiceError before anything is written -- and it reaches the
// goal beside the request (ContextWithGoalRouteChoice), where createGoal
// writes it onto the goal and run rows that every executing node reads.
//
// attachmentIDs are the Library artifacts attached to this message. They are
// resolved under the caller before anything is written (an id the person
// cannot read refuses the turn with an *AskAttachmentError), recorded on the
// transcript turn, and carried to the planner and agent on the goal's
// conversation input.
//
// A new message the goals already running in the conversation may be about is
// ROUTED before intake (ask_route_apply.go): it may update those goals, stop
// them, ask which one was meant, or split off a new request. Routing runs with
// the conversation's write lock released; a message that still needs a goal
// of its own takes the lock again for intake. Whatever it says goes out
// through onText, a reply before a split request's own answer.
func (e *MemQLEngine) RunAsk(ctx context.Context, conversationID, turnID, prompt, pageContext string, route AskRoute, attachmentIDs []string, onText func(string), onEvent func(WorkEvent)) (answer string, err error) {
	if subject, ok := auth.SubjectFromContext(ctx); !ok || !auth.CapableFor(ctx, subject, "read", "app:ask") {
		return "", fmt.Errorf("Ask requires a signed-in person")
	}
	if len(prompt) == 0 || len(prompt) > 32000 || len(pageContext) > 24000 {
		return "", fmt.Errorf("Ask message or context exceeds its limit")
	}
	if err := id.ValidateShortId("v1:os:askConversation", conversationID); err != nil {
		return "", fmt.Errorf("invalid conversation id")
	}
	if turnID == "" || len(turnID) > 160 {
		return "", fmt.Errorf("invalid turn id")
	}
	choice, err := ParseRouteChoice(route.Source, route.Level)
	if err != nil {
		return "", err
	}
	choice.Destination, err = ParseExecutionDestination(route.Destination)
	if err != nil {
		return "", err
	}
	if err = e.CheckRouteChoice(ctx, choice); err != nil {
		return "", err
	}
	attachments, err := e.resolveAskAttachments(ctx, attachmentIDs)
	if err != nil {
		return "", err
	}
	// Who chose is the server's to say: the authenticated caller, the same
	// identity createGoal makes the goal's owner.
	if subject, ok := auth.SubjectFromContext(ctx); ok {
		choice.By = subject.UserId
	}
	// Verify ownership before reserving capacity, then re-read under the lock.
	if _, err = e.askRead(ctx, conversationID); err != nil {
		return "", err
	}
	observer, err := e.holdAskConversation(ctx, conversationID, "observer:"+turnID)
	if err != nil {
		return "", err
	}
	defer observer.release()
	ctx = observer.observationContext(ctx)
	release, err := e.lockAskConversationKind(ctx, conversationID, "write")
	if err != nil {
		return "", err
	}
	locked := true
	defer func() {
		if locked {
			release()
		}
	}()
	ctx = ContextWithFreshRead(ctx)
	row, err := e.askRead(ctx, conversationID)
	if err != nil {
		return "", err
	}
	var transcript askTranscript
	raw, _ := json.Marshal(row["transcript"])
	if err = json.Unmarshal(raw, &transcript); err != nil {
		return "", fmt.Errorf("conversation transcript is unreadable")
	}
	e.reconcileAskRuns(ctx, &transcript)
	resumeIndex := -1
	for index, prior := range transcript.Turns {
		if prior.ID == turnID {
			if prior.State == "done" {
				if onText != nil {
					onText(prior.Answer)
				}
				return prior.Answer, nil
			}
			if prior.RunID != "" {
				resumeIndex = index
				break
			}
			return "", fmt.Errorf("this turn already started; inspect its activity before trying again")
		}
	}
	title, _ := row["title"].(string)
	if len(transcript.Turns) == 0 {
		title = work.DisplayTitle(prompt, "", "")
	}
	history := askConversationMessages(transcript.Turns)
	fresh := resumeIndex < 0
	if fresh {
		turn := AskTurn{ID: turnID, Prompt: prompt, Context: pageContext, State: "streaming", StartedAt: time.Now().UTC(), Activity: []WorkEvent{}}
		if !choice.IsZero() {
			turn.Route = &AskRoute{Source: choice.Source, Level: choice.Level, Destination: choice.Destination}
		}
		turn.Attachments = attachments
		transcript.Turns = append(transcript.Turns, turn)
		resumeIndex = len(transcript.Turns) - 1
	}
	turn := &transcript.Turns[resumeIndex]
	saveTurn := func(saveCtx context.Context) error {
		if locked {
			return e.askSave(saveCtx, conversationID, title, transcript)
		}
		return e.askSaveTurn(saveCtx, conversationID, *turn)
	}
	turn.State, turn.Error, turn.ErrorID, turn.Answer = "streaming", "", "", ""
	if err = e.askSave(ctx, conversationID, title, transcript); err != nil {
		return "", err
	}
	timingHistory := e.askTimingHistory(ctx)
	if len(timingHistory) == 0 {
		timingHistory = transcript.Turns[:len(transcript.Turns)-1]
	}
	var mu sync.Mutex
	emit := func(event WorkEvent) error {
		mu.Lock()
		defer mu.Unlock()
		if event.ID == "" {
			event.ID = id.NewShortId()
		}
		if event.At.IsZero() {
			event.At = time.Now().UTC()
		}
		if event.Kind == "model" && event.Phase == "running" && event.Call != nil {
			event.ExpectedMS, event.EstimateSource = askExpectedFor(timingHistory, *event.Call)
		}
		event = askPublicActivity(event, turn.failureKey(conversationID))
		turn.Activity = append(turn.Activity, event)
		if err := saveTurn(ctx); err != nil {
			return err
		}
		if onEvent != nil {
			onEvent(event)
		}
		return nil
	}
	defer func() {
		if turn.State == "queued" || turn.State == "waiting" {
			return
		}
		ended := time.Now().UTC()
		turn.EndedAt = &ended
		turn.State = "done"
		if err != nil {
			turn.State = "error"
			if ctx.Err() != nil {
				turn.State = "interrupted"
			}
			if turn.State == "interrupted" {
				turn.Error = "Connection interrupted."
			} else {
				failure := askPublicFailure(turn.failureKey(conversationID), "", err)
				e.logAskFailure(ctx, failure, conversationID, turnID, turn.RunID)
				turn.Error, turn.ErrorID, err = failure.Error(), failure.ErrorID, failure
			}
		}
		// Persist cancellation too, but do not give any model/tool a detached context.
		saveCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		if saveErr := saveTurn(saveCtx); saveErr != nil {
			err = fmt.Errorf("conversation could not be saved: %w", saveErr)
		}
	}()

	// A new message may be about the goals already running here: route it
	// first. With no goal active, or a message routing cannot carry, this is
	// today's path untouched and the lock is never released for it.
	statement := prompt
	if fresh && askRouteEligible(prompt, turn.Attachments) {
		if goals, listErr := e.routableAskGoals(ctx, transcript); listErr != nil || len(goals) > 0 {
			// Routing makes a model call and calls work builtins: never under
			// this lock, which is not reentrant.
			release()
			locked = false
			outcome, routeErr := e.routeAskTurn(ctx, conversationID, turnID, prompt, choice, emit)
			if routeErr != nil {
				return "", routeErr
			}
			mu.Lock()
			turn.Routed = outcome.Routed
			if !outcome.Intake {
				turn.Answer = outcome.Answer
			}
			mu.Unlock()
			if !outcome.Intake {
				// The client needs the text of a turn that opened no goal.
				if onText != nil && outcome.Answer != "" {
					onText(outcome.Answer)
				}
				return outcome.Answer, nil
			}
			// A split message's reply comes first; it is never part of the
			// new request's own answer.
			if onText != nil && outcome.Routed != nil && outcome.Routed.Reply != "" {
				onText(outcome.Routed.Reply + "\n\n")
			}
			statement = outcome.Statement
			// Intake takes the lock again and works on the conversation as it
			// is now: other turns were written while routing ran, and what
			// routing recorded on this one is the record.
			if release, err = e.lockAskConversationKind(ctx, conversationID, "write"); err != nil {
				return "", err
			}
			locked = true
			row, err = e.askRead(ctx, conversationID)
			if err != nil {
				return "", err
			}
			latest, readErr := approvalTranscript(row)
			if readErr != nil {
				return "", readErr
			}
			index := askTurnIndex(latest.Turns, turnID)
			if index < 0 {
				return "", fmt.Errorf("the accepted conversation turn is unavailable")
			}
			mu.Lock()
			current := *turn
			if saved := latest.Turns[index].Routed; saved != nil {
				current.Routed = saved
			}
			latest.Turns[index] = current
			transcript, title = latest, stringArg(row, "title")
			turn = &transcript.Turns[index]
			mu.Unlock()
		}
	}

	// Ask is a conversation adapter over the same intake as Nexus/API goals.
	// Time/call defaults are initial progress windows, not a lifetime cutoff;
	// the shared Work coordinator renews them from evidence or human feedback.
	// Context is persisted with the run before the planner/agent replica sees it.
	if turn.RunID == "" {
		conversation := e.askConversationInput(ctx, conversationID, turnID, pageContext, history)
		// The turn's own record, so a resumed turn carries what it opened with.
		if len(turn.Attachments) > 0 {
			conversation["attachments"] = askAttachmentsInput(turn.Attachments)
		}
		call, callErr := parser.RenderCall("work.createGoal", map[string]any{
			"statement": statement, "requestedVia": "ask",
			"ceilings": map[string]any{"wallClockMs": 7200000, "maxModelCalls": 96, "maxRetries": 2},
			"input":    map[string]any{"conversation": conversation},
		})
		if callErr != nil {
			return "", callErr
		}
		// The choice rides BESIDE the request, not in its input: the input
		// is what the model reads.
		result, callErr := e.Execute(ContextWithGoalRouteChoice(ctx, choice), "builtin "+call)
		if callErr != nil {
			return "", callErr
		}
		rows := MaterializeRows(result.OutputPayload())
		if len(rows) != 1 {
			return "", fmt.Errorf("work intake returned no run")
		}
		turn.GoalID, _ = rows[0]["goalId"].(string)
		turn.RunID, _ = rows[0]["runId"].(string)
		if turn.GoalID == "" || turn.RunID == "" {
			return "", fmt.Errorf("work intake returned no run identity")
		}
		turn.WorkTitle = work.DisplayTitle(statement, "", "")
		if err = e.askSave(ctx, conversationID, title, transcript); err != nil {
			return "", err
		}
	}
	if turn.WorkTitle == "" {
		turn.WorkTitle = work.DisplayTitle(askTurnRequest(*turn), "", "")
	}
	release()
	locked = false
	if err = emit(WorkEvent{ID: "work:" + turn.RunID, Kind: "run", Phase: "running", Name: turn.WorkTitle, Arguments: map[string]any{"goalId": turn.GoalID, "runId": turn.RunID, "workTitle": turn.WorkTitle}}); err != nil {
		return "", err
	}
	answer, err = e.followWorkRun(context.WithValue(ctx, workFollowModeKey{}, followBackground), turn.RunID, func(text string) {
		mu.Lock()
		turn.Answer += text
		mu.Unlock()
		if onText != nil {
			onText(text)
		}
	}, emit)
	var pending *workPending
	if errors.As(err, &pending) {
		turn.State, turn.EndedAt, turn.Error = "queued", nil, ""
		turn.Background = true
		if pending.Title != "" {
			turn.WorkTitle = pending.Title
		}
		turn.Workload = pending.Workload
		turn.WorkStatus, turn.AcknowledgedAt = pending.Status, pending.AcknowledgedAt
		if pending.Waiting {
			turn.State = "waiting"
		}
		turn.Answer = pending.Acknowledgement
		turn.Acknowledgement = turn.Answer
		phase := "running"
		if pending.Waiting {
			phase = "waiting"
		}
		// Deliver the model's acknowledgment before exposing its work card.
		if onText != nil && answer == "" && turn.Answer != "" {
			onText(turn.Answer)
		}
		if err = emit(WorkEvent{ID: "work:" + turn.RunID, Kind: "run", Phase: phase, Name: turn.WorkTitle, Arguments: map[string]any{"goalId": turn.GoalID, "runId": turn.RunID, "workload": turn.Workload, "workTitle": turn.WorkTitle, "background": true, "workStatus": turn.WorkStatus, "acknowledgedAt": turn.AcknowledgedAt}}); err != nil {
			return "", err
		}
		return turn.Answer, nil
	}
	if err == nil {
		err = emit(WorkEvent{ID: "work:" + turn.RunID, Kind: "run", Phase: "completed", Name: turn.RunID, Arguments: map[string]any{"goalId": turn.GoalID, "runId": turn.RunID}})
	}
	// A disconnected viewer stops observing; the durable run retains its
	// receipts and is not recreated. Explicit cancellation uses cancelGoal.
	if turn.Answer == "" {
		turn.Answer = answer
	}
	return answer, err
}

func askExpected(turns []AskTurn, provider, model string) (int64, string) {
	return askExpectedFor(turns, airoute.CallObservation{Provider: provider, Model: model})
}

func askExpectedFor(turns []AskTurn, call airoute.CallObservation) (int64, string) {
	provider, model := call.Provider, call.Model
	var samples []int64
	for _, turn := range turns {
		for _, event := range turn.Activity {
			if event.Kind == "model" && event.Phase == "completed" && event.Provider == provider && event.Model == model && event.ElapsedMS > 0 {
				if call.Modality != "" && (event.Call == nil || event.Call.Modality != call.Modality) {
					continue
				}
				if call.ExecutionSurface != "" && (event.Call == nil || event.Call.ExecutionSurface != call.ExecutionSurface) {
					continue
				}
				samples = append(samples, event.ElapsedMS)
			}
		}
	}
	if len(samples) > 0 {
		samples = samples[max(0, len(samples)-20):]
		sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
		return samples[len(samples)*3/4], "recent calls"
	}
	if strings.HasPrefix(provider, "fleet:") {
		return 60000, "initial estimate"
	}
	return 15000, "initial estimate"
}

// The same actor-scoped graph query runs on every replica. Timing evidence is
// private to the caller and survives a process restart; it never grants access.
func (e *MemQLEngine) askTimingHistory(ctx context.Context) []AskTurn {
	result, err := e.Execute(ctx, "query askRecentTimingHistory()")
	if err != nil {
		return nil
	}
	var turns []AskTurn
	rows := MaterializeRows(result.OutputPayload())
	for i := len(rows) - 1; i >= 0; i-- {
		raw, err := json.Marshal(rows[i]["transcript"])
		if err != nil {
			continue
		}
		var transcript askTranscript
		if json.Unmarshal(raw, &transcript) == nil {
			turns = append(turns, transcript.Turns...)
		}
	}
	return turns
}

func (e *MemQLEngine) askRead(ctx context.Context, conversationID string) (map[string]any, error) {
	call, err := parser.RenderCall("askConversationById", map[string]any{"conversationId": conversationID})
	if err != nil {
		return nil, err
	}
	result, err := e.Execute(ctx, call)
	if err != nil {
		return nil, err
	}
	rows := MaterializeRows(result.OutputPayload())
	if len(rows) != 1 {
		return nil, fmt.Errorf("conversation is unavailable")
	}
	return rows[0], nil
}

// The conversation follows its first work item only when its title is one the
// intake produced. Older servers used the first 80 characters of the prompt.
func askConversationTitle(saved string, transcript askTranscript) string {
	if len(transcript.Turns) == 0 || transcript.Turns[0].RunID == "" {
		return saved
	}
	first := transcript.Turns[0]
	prompt := []rune(strings.Join(strings.Fields(first.Prompt), " "))
	legacy := string(prompt[:min(80, len(prompt))])
	defaultTitle := work.DisplayTitle(first.Prompt, "", "")
	if saved == defaultTitle || saved == legacy {
		if first.WorkTitle != "" {
			return first.WorkTitle
		}
		return work.DisplayTitle(askTurnRequest(first), "", "")
	}
	return saved
}

func (e *MemQLEngine) askSave(ctx context.Context, conversationID, title string, transcript askTranscript) error {
	// Writers hold the conversation lock. Read the persisted version freshly:
	// another replica's clock may be ahead, so wall time alone cannot order it.
	row, err := e.askRead(ContextWithFreshRead(ctx), conversationID)
	if err != nil {
		return err
	}
	version := time.Now().UTC()
	if previous, valid := askTimestamp(row["createdAt"]); valid && !version.After(previous) {
		version = previous.Add(time.Microsecond)
	}
	raw, err := json.Marshal(transcript)
	if err != nil {
		return err
	}
	var document map[string]any
	if err = json.Unmarshal(raw, &document); err != nil {
		return err
	}
	call, err := parser.RenderCall("saveAskConversation", map[string]any{"id": conversationID, "title": askConversationTitle(title, transcript), "transcript": document, "versionTime": version.Format(time.RFC3339Nano)})
	if err != nil {
		return err
	}
	// A detached cancellation receipt still carries its observer token. Once
	// another replica owns the observation, the old one cannot save over it.
	if observer, ok := ctx.Value(askObserverContextKey{}).(*askConversationHold); ok {
		if err := observer.verify(ctx); err != nil {
			return err
		}
	}
	_, err = e.Execute(auth.ContextWithInternalOrigin(ctx), "mutation "+call)
	return err
}

func askTimestamp(value any) (time.Time, bool) {
	if at, ok := value.(time.Time); ok {
		return at, !at.IsZero()
	}
	at, err := time.Parse(time.RFC3339Nano, fmt.Sprint(value))
	return at, err == nil
}

func (e *MemQLEngine) lockAskConversation(ctx context.Context, conversationID string) (func(), error) {
	return e.lockAskConversationKind(ctx, conversationID, "turn")
}
func (e *MemQLEngine) lockAskConversationKind(ctx context.Context, conversationID, kind string) (func(), error) {
	hold, err := e.holdAskConversation(ctx, conversationID, kind)
	if err != nil {
		return nil, err
	}
	return hold.release, nil
}
