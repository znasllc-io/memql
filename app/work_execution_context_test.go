package app

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/automations"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/component/node"
	"github.com/znasllc-io/memql/component/work"
	"github.com/znasllc-io/memql/core/airoute"
	"github.com/znasllc-io/memql/core/common"
	workspine "github.com/znasllc-io/memql/integrations/work"
)

func TestExecutionHopRestoresOwnerGoalAndReplay(t *testing.T) {
	snapshot, err := workspine.CaptureSpine("")
	if err != nil {
		t.Fatal(err)
	}
	j := &automations.RunJournal{RunId: "r", GoalId: "g", OwnerUserId: "u", Mode: "replay", ReplayPolicy: "strict", ForkedFromRunId: "source", Spine: snapshot.Map()}
	source := &automations.RunJournal{RunId: "source", GoalId: "g", OwnerUserId: "u", StepOrder: []string{"draft", "file"}}
	ctx, err := workExecutionContext(context.Background(), j, source, nil)
	if err != nil {
		t.Fatal(err)
	}
	run, ok := common.RunFromContext(ctx)
	if !ok || !reflect.DeepEqual(run.Spine, j.Spine) || run.RunId != "r" || run.GoalId != "g" || run.OwnerUserId != "u" || run.Mode != "replay" || run.SourceRunId != "source" || run.SourceGoalId != "g" || len(run.StepOrder) != 2 {
		t.Fatalf("lost run context: %+v", run)
	}
	ac, _ := auth.AccessFromContext(ctx)
	if ac == nil || ac.UserId != "u" || ac.Synthetic {
		t.Fatalf("lost owner: %+v", ac)
	}
}

func TestExecutionHopRefusesAnotherGoalsJournal(t *testing.T) {
	j := &automations.RunJournal{RunId: "r", GoalId: "g", OwnerUserId: "u", Mode: "replay", ForkedFromRunId: "source"}
	_, err := workExecutionContext(context.Background(), j, &automations.RunJournal{RunId: "source", GoalId: "other", OwnerUserId: "u"}, nil)
	if err == nil {
		t.Fatal("replay accepted a different goal's model journal")
	}
}

func TestExecutionHopBindsOnlyThePersistedOwnersForwardedAuthority(t *testing.T) {
	parent := auth.ContextWithInternalOrigin(auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: "system:maintenance", Role: auth.RoleOwner, Synthetic: true}))
	j := &automations.RunJournal{RunId: "run", GoalId: "goal", OwnerUserId: "v1:identity:user:alice", Mode: "live"}
	ctx, err := workExecutionContext(parent, j, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	assertion, ok := auth.ForwardedAuthorityFromContext(ctx)
	if !ok {
		t.Fatal("execution cannot forward model calls: no forwarded authority for the persisted owner")
	}
	// Exercise the wire conversion and the same verifier as the worker
	// model-call receiver, rather than trusting the producer's local actor.
	wire := node.ForwardedAuthorityToProto(assertion, "agent-origin", "agent")
	verified, err := auth.VerifyForwardedAuthority(node.ForwardedAuthorityFromProto(wire), time.Now())
	if err != nil {
		t.Fatal(err)
	}
	if verified.UserId != "v1:identity:user:alice" || verified.Role != auth.RoleWriter || verified.Synthetic || verified.Unranked || verified.IsClusterOwner() {
		t.Fatalf("execution forwarded authority beyond the persisted owner: %+v", verified)
	}
	if auth.OriginFromContext(ctx) != auth.OriginClient {
		t.Fatal("borrowed owner inherited internal call origin")
	}
	claims := assertion.Principal().Claims
	if claims["sub"] != verified.UserId || claims["role"] != string(verified.Role) {
		t.Fatalf("forwarded attribution differs from authorization: %+v / %+v", claims, verified)
	}
}

func TestExecutionHopRefusesAMissingPersistedOwner(t *testing.T) {
	for _, owner := range []string{"", "  "} {
		_, err := workExecutionContext(context.Background(), &automations.RunJournal{RunId: "run", GoalId: "goal", OwnerUserId: owner}, nil, nil)
		if err == nil {
			t.Fatalf("execution accepted missing persisted owner %q", owner)
		}
	}
}

// The receiver starts with no browser session; the journal and current identity
// read are the only authority allowed to survive this hop.
func TestExecutionHopCarriesIntakeCeilingToModelReceiver(t *testing.T) {
	for _, ceiling := range []auth.Role{auth.RoleOwner, auth.RoleReader} {
		resolver := auth.NewIdentityResolver(auth.QueryRunnerFunc(func(context.Context, string) (any, error) {
			return map[string]any{"role": "owner"}, nil
		}), nil)
		journal := &automations.RunJournal{RunId: "r", GoalId: "g", OwnerUserId: "v1:identity:user:alice", ExecutionAuthority: map[string]any{"roleCeiling": string(ceiling), "credentialClass": auth.ForwardedClassUser}}
		ctx, err := workExecutionContext(context.Background(), journal, nil, resolver)
		if err != nil {
			t.Fatal(err)
		}
		assertion, _ := auth.ForwardedAuthorityFromContext(ctx)
		wire := node.ForwardedAuthorityToProto(assertion, "receiving-agent", "agent")
		received, err := auth.VerifyForwardedAuthority(node.ForwardedAuthorityFromProto(wire), time.Now())
		if err != nil || received.Role != ceiling || received.UserId != journal.OwnerUserId {
			t.Fatalf("lost or expanded authority: %+v %v", received, err)
		}
	}
}

// A run started inside an installed deployable is executed by a replica that
// never saw the browser session it came from. The destination recorded with
// the run at intake is the only thing that tells this replica which journal
// the run's steps, model calls and observations belong to, and the replica it
// forwards a model call to learns it from the assertion alone.
func TestExecutionHopCarriesTheWorkDestinationToTheModelReceiver(t *testing.T) {
	const owner, destination = "v1:identity:user:alice", "site:6a1f0c:production"
	resolver := auth.NewIdentityResolver(auth.QueryRunnerFunc(func(context.Context, string) (any, error) {
		return map[string]any{"role": "writer"}, nil
	}), nil)
	journal := &automations.RunJournal{RunId: "r", GoalId: "g", OwnerUserId: owner, ExecutionAuthority: map[string]any{
		"roleCeiling": string(auth.RoleWriter), "credentialClass": auth.ForwardedClassUser, "workScope": destination,
	}}
	// The executing replica's own context names no person and no destination.
	ctx, err := workExecutionContext(context.Background(), journal, nil, resolver)
	if err != nil {
		t.Fatal(err)
	}
	if ac, _ := auth.AccessFromContext(ctx); ac == nil || ac.UserId != owner || ac.WorkScope != destination {
		t.Fatalf("the executing replica restored %+v; want the run's owner in %q", ac, destination)
	}
	assertion, ok := auth.ForwardedAuthorityFromContext(ctx)
	if !ok {
		t.Fatal("the restored run carries no assertion to forward a model call under")
	}
	wire := node.ForwardedAuthorityToProto(assertion, "executing-agent", "agent")
	received, err := auth.VerifyForwardedAuthority(node.ForwardedAuthorityFromProto(wire), time.Now())
	if err != nil || received.UserId != owner || received.WorkScope != destination {
		t.Fatalf("the model receiver resolved %+v, %v; want the run's owner in %q", received, err, destination)
	}

	// A run recorded with no destination is an OS run, and stays one whichever
	// replica restores it.
	journal.ExecutionAuthority = map[string]any{"roleCeiling": string(auth.RoleWriter), "credentialClass": auth.ForwardedClassUser}
	ctx, err = workExecutionContext(context.Background(), journal, nil, resolver)
	if err != nil {
		t.Fatal(err)
	}
	if ac, _ := auth.AccessFromContext(ctx); ac == nil || ac.WorkScope != "" {
		t.Fatalf("an OS run was restored into %+v", ac)
	}
}

// rerunDispatchTemplate is a three-step statement template, compiled the way
// the dispatcher's loader compiles one.
func rerunDispatchTemplate(t *testing.T) *automations.Automation {
	t.Helper()
	a, err := automations.NewLoader(automations.LoaderOptions{}).CompileSource(`@trigger(event="probe.fired")
automation drafts {
  a := builtin fetch()
  b := builtin draft(from: a)
  builtin publish(text: b)
}`, "drafts.memql")
	if err != nil {
		t.Fatal(err)
	}
	return a
}

// finishedDispatchJournal is a goal run whose three steps finished, carrying
// the request the person's act wrote.
func finishedDispatchJournal(spec *automations.RerunSpec) *automations.RunJournal {
	done := automations.StepState{Status: "done", Attempt: 1, Version: 1}
	return &automations.RunJournal{
		RunId: "r1", GoalId: "v1:work:goal:g1", OwnerUserId: "u1", AutomationName: "drafts", Status: "running", Mode: "live",
		StepOrder: []string{"a", "b", "publish"},
		Steps: map[string]*automations.MinimalStepResult{
			"a": {StepId: "a", Status: "success", Value: "A1"}, "b": {StepId: "b", Status: "success", Value: "B1"}, "publish": {StepId: "publish", Status: "success"},
		},
		StepStates: map[string]automations.StepState{"a": done, "b": done, "publish": done},
		MaxAttempt: map[string]int{"a": 1, "b": 1, "publish": 1},
		Rerun:      spec,
	}
}

// The person's act refuses a nested target before it writes anything; this is
// the same refusal where the request is served, for a request that reached the
// row some other way. The code is the act's own, and nothing is prepared to run.
func TestARerunOfANestedStepIsRefusedAtDispatch(t *testing.T) {
	auto := rerunDispatchTemplate(t)
	for _, key := range []string{"for_x/0/touch", "b/draft"} {
		j := finishedDispatchJournal(&automations.RerunSpec{RequestId: "req-1", Reason: automations.RerunReasonRerun, StepKey: key})
		resume, opts, code, err := workRerunResumption(j, nil, auto)
		if code != workRerunStepNested || err == nil || !strings.Contains(err.Error(), key) {
			t.Fatalf("nested target %q: code %q, err %v -- want %s naming the step", key, code, err, workRerunStepNested)
		}
		if resume != nil || opts != nil {
			t.Fatalf("nested target %q: a refused request was still prepared to run", key)
		}
	}
	j := finishedDispatchJournal(&automations.RerunSpec{RequestId: "req-1", Reason: automations.RerunReasonRerun, StepKey: "nowhere"})
	if _, _, code, _ := workRerunResumption(j, nil, auto); code != workRerunStepNotInRun {
		t.Fatalf("unknown target: code %q, want %s", code, workRerunStepNotInRun)
	}
}

func TestARerunIsPreparedFromTheRowAtDispatch(t *testing.T) {
	auto := rerunDispatchTemplate(t)
	j := finishedDispatchJournal(&automations.RerunSpec{RequestId: "req-1", Reason: automations.RerunReasonRerun, StepKey: "b"})
	resume, opts, code, err := workRerunResumption(j, nil, auto)
	if err != nil || code != "" {
		t.Fatalf("refused: %s %v", code, err)
	}
	if opts.FromStep != "b" || !opts.AllowSideEffects || opts.Rerun == nil || opts.Rerun.RequestId != "req-1" {
		t.Fatalf("options = %+v", opts)
	}
	if !resume.CallerSuppliedPayload {
		t.Fatal("a goal's re-run lost the caller-supplied mark; its steps would reach internal origin on the goal caller's arguments")
	}
	if j.Rerun == nil || resume.RunId != "r1" {
		t.Fatal("the prepared journal is not the run's")
	}
}

func TestAGoallessRerunIsRefusedAtDispatch(t *testing.T) {
	j := finishedDispatchJournal(&automations.RerunSpec{RequestId: "req-1", Reason: automations.RerunReasonRerun, StepKey: "b"})
	j.GoalId, j.OwnerUserId = "", ""
	if _, _, code, err := workRerunResumption(j, nil, rerunDispatchTemplate(t)); code != workRerunNeedsGoal || err == nil {
		t.Fatalf("code %q, err %v, want %s", code, err, workRerunNeedsGoal)
	}
}

// A RE-PLANNED RUN IS SERVED AS ITS INSTALL'S REQUEST (memql#5664). The
// install records the new template and a `replan` request naming its first
// step the run never reached; the dispatcher serves it as a re-run, from that
// step, with the completed prefix served from the run's own rows. Refused as an
// unknown reason, the run would be failed `rerun_reason_invalid` instead.
func TestAReplanIsPreparedFromItsRequestAtDispatch(t *testing.T) {
	auto := rerunDispatchTemplate(t)
	j := finishedDispatchJournal(&automations.RerunSpec{RequestId: "req-replan", Reason: automations.RerunReasonReplan, StepKey: "b"})
	// The old template failed at `broke`, which the new one replaced; the
	// install superseded its row, and `b` and `publish` never ran.
	j.Steps = map[string]*automations.MinimalStepResult{"a": {StepId: "a", Status: "success", Value: "A1"}}
	j.StepStates = map[string]automations.StepState{"a": {Status: "done", Attempt: 1, Version: 1}, "broke": {Status: "skipped", Attempt: 1, Version: 1}}
	j.MaxAttempt = map[string]int{"a": 1, "broke": 1}
	j.StepOrder = []string{"a", "broke"}
	j.StaleSteps = []string{"b", "publish"}
	resume, opts, code, err := workRerunResumption(j, nil, auto)
	if err != nil || code != "" {
		t.Fatalf("a replan request was refused at dispatch: %s %v", code, err)
	}
	if opts.FromStep != "b" || opts.Rerun == nil || opts.Rerun.Reason != automations.RerunReasonReplan {
		t.Fatalf("options = %+v, want the request served from the first new step", opts)
	}
	if resume == nil || resume.FailedStep != "" {
		t.Fatalf("prepared journal = %+v", resume)
	}
}

// A RESUME REFUSED ON ITS ARGS FAILS THE RUN, SAYING SO (memql#5664). It is
// decided before any step runs and binds the same variables to the same
// contract on every attempt; reported and left, the run sat at `running` and
// the abandoned sweep closed it a minute later with a sentence about a node
// going away. Any other refusal is reported as before, and a refusal that came
// with an execution was the executor's to close.
func TestAResumeRefusedOnItsArgsFailsTheRun(t *testing.T) {
	refused := fmt.Errorf("%w: required field is missing", automations.ErrResumeArgsContract)
	if code := workResumeRefusal(nil, refused); code != workResumeArgsRefused {
		t.Fatalf("an args refusal: code %q, want %s", code, workResumeArgsRefused)
	}
	if code := workResumeRefusal(nil, errors.New("the database stopped answering")); code != "" {
		t.Fatalf("a transient refusal was failed as %q", code)
	}
	if code := workResumeRefusal(&automations.AutomationExecution{}, refused); code != "" {
		t.Fatalf("a refusal that came with an execution was failed as %q", code)
	}
	// The agent's dispatcher asks it on its ordinary resume path, compiled
	// only under the agent tag.
	if src := readAppFile(t, "integrations_work_dispatch.go"); !strings.Contains(src, "workResumeRefusal(exec, execErr)") {
		t.Fatal("the agent's dispatcher does not ask workResumeRefusal on its resume path; a run refused on its args is left for the abandoned sweep")
	}
}

func TestAnUncertainEffectHasItsOwnRecoveryFailure(t *testing.T) {
	err := fmt.Errorf("step send: %w", automations.ErrNonRetryableStep)
	if code := workResumeRefusal(nil, err); code != workResumeEffectUncertain {
		t.Fatalf("uncertain effect reported as %q; it must not be mistaken for an abandoned node", code)
	}
	if code := workResumeRefusal(&automations.AutomationExecution{}, err); code != "" {
		t.Fatalf("overwrote an execution's own outcome with %q", code)
	}
	missing := fmt.Errorf("%w: %w", automations.ErrRunJournalInvalid, automations.ErrResumeResultMissing)
	if code := workResumeRefusal(nil, missing); code != workResumeResultMissing {
		t.Fatalf("missing result reported as %q", code)
	}
}

func TestAChangedDefinitionFailsResumeWithoutClaimingNodeLoss(t *testing.T) {
	err := fmt.Errorf("resume after deployment: %w", automations.ErrAutomationChanged)
	if code := workResumeRefusal(nil, err); code != workResumeDefinitionChanged {
		t.Fatalf("definition refusal reported as %q; must preserve the deployment mismatch", code)
	}
	if code := workResumeRefusal(&automations.AutomationExecution{}, err); code != "" {
		t.Fatalf("overwrote an execution's own outcome with %q", code)
	}
	if code := workResumeRefusal(nil, errors.New("temporary database connection failure")); code != "" {
		t.Fatalf("transient failure became a permanent refusal: %q", code)
	}
}

func TestARerunWithAnUnknownReasonIsRefusedAtDispatch(t *testing.T) {
	auto := rerunDispatchTemplate(t)
	j := finishedDispatchJournal(&automations.RerunSpec{RequestId: "req-1", Reason: "rewind", StepKey: "b"})
	if _, _, code, _ := workRerunResumption(j, nil, auto); code != workRerunReasonInvalid {
		t.Fatalf("unknown reason: code %q, want %s", code, workRerunReasonInvalid)
	}
	// A branch request on a run that is not a fork is not a branch.
	j = finishedDispatchJournal(&automations.RerunSpec{RequestId: "req-1", Reason: automations.RerunReasonBranch, StepKey: "b"})
	if _, _, code, _ := workRerunResumption(j, nil, auto); code != workRerunReasonInvalid {
		t.Fatalf("branch on a live run: code %q, want %s", code, workRerunReasonInvalid)
	}
}

func TestABranchIsPreparedFromItsSourceAtDispatch(t *testing.T) {
	auto := rerunDispatchTemplate(t)
	source := finishedDispatchJournal(nil)
	source.RunId = "src1"
	fork := &automations.RunJournal{
		RunId: "fork1", GoalId: "v1:work:goal:g1", OwnerUserId: "u1", AutomationName: "drafts", Status: "running",
		Mode: "fork", ForkedFromRunId: "src1", ForkAtStepKey: "b",
		Head:       work.Head{"a": {Version: 1, RunId: "src1"}},
		Steps:      map[string]*automations.MinimalStepResult{},
		StepStates: map[string]automations.StepState{},
		MaxAttempt: map[string]int{},
		Rerun:      &automations.RerunSpec{RequestId: "req-b", Reason: automations.RerunReasonBranch, StepKey: "b"},
	}
	if got := automations.RerunSources(fork, auto); len(got) != 1 || got[0] != "src1" {
		t.Fatalf("RerunSources = %v, want the run the prefix lives in", got)
	}
	resume, opts, code, err := workRerunResumption(fork, []*automations.RunJournal{source}, auto)
	if err != nil {
		t.Fatalf("refused: %s %v", code, err)
	}
	if opts.FromStep != "b" {
		t.Fatalf("the branch resumes at %q, want its fork step", opts.FromStep)
	}
	if m := resume.Steps["a"]; m == nil || m.Value != "A1" {
		t.Fatalf("the prefix was not rehydrated from the source: %+v", resume.Steps["a"])
	}
	if resume.RunId != "fork1" {
		t.Fatalf("the prepared journal is %s's, want the branch's own", resume.RunId)
	}

	// A source of another goal, or another owner, serves no prefix.
	stranger := finishedDispatchJournal(nil)
	stranger.RunId, stranger.GoalId = "src1", "v1:work:goal:other"
	if _, _, code, _ := workRerunResumption(fork, []*automations.RunJournal{stranger}, auto); code != workRerunSourceRefused {
		t.Fatalf("another goal's source: code %q, want %s", code, workRerunSourceRefused)
	}
	// And a prefix the source cannot serve refuses the branch rather than
	// running the prefix in it.
	if _, _, code, _ := workRerunResumption(fork, nil, auto); code != workRerunPrefixUnserved {
		t.Fatalf("no source loaded: code %q, want %s", code, workRerunPrefixUnserved)
	}
}

// A re-run is claimed under its own request id; the dispatch serves the row's
// request only under that claim, or under the sweep's recovery.
func TestADispatchServesOnlyTheRerunItsClaimIsFor(t *testing.T) {
	pending := finishedDispatchJournal(&automations.RerunSpec{RequestId: "req-2", Reason: automations.RerunReasonRerun, StepKey: "b"})
	plain := finishedDispatchJournal(nil)
	for _, tc := range []struct {
		name string
		req  workspine.DispatchRequest
		j    *automations.RunJournal
		want bool
	}{
		{"the request's own claim", workspine.DispatchRequest{RerunRequestId: "req-2"}, pending, true},
		{"a claim for an earlier request", workspine.DispatchRequest{RerunRequestId: "req-1"}, pending, false},
		{"a late event from the run's previous execution", workspine.DispatchRequest{}, pending, false},
		{"the sweep's recovery", workspine.DispatchRequest{Recovery: true}, pending, true},
		{"an ordinary run", workspine.DispatchRequest{}, plain, true},
		{"a claim for a request the row no longer carries", workspine.DispatchRequest{RerunRequestId: "req-2"}, plain, false},
	} {
		if got := workRerunServable(tc.req, tc.j); got != tc.want {
			t.Errorf("%s: servable = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A replay runs each step with the override its source recorded; nothing else
// the dispatcher executes does.
func TestAReplayRunsWithTheOverridesItsSourceRecorded(t *testing.T) {
	source := &automations.RunJournal{RunId: "src1", StepOverrides: map[string]*common.StepOverride{"b": {Prompt: "Name the regions."}}}
	replay := &automations.RunJournal{RunId: "r2", Mode: common.RunModeReplay, ForkedFromRunId: "v1:work:run:src1"}
	if got := workReplayOverrides(replay, source); got["b"] == nil || got["b"].Prompt != "Name the regions." {
		t.Fatalf("a replay's overrides = %+v, want its source's", got)
	}
	for _, j := range []*automations.RunJournal{
		{RunId: "r3", Mode: common.RunModeLive, ForkedFromRunId: "src1"},
		{RunId: "r4", Mode: common.RunModeFork, ForkedFromRunId: "src1"},
		{RunId: "r5", Mode: common.RunModeReplay, ForkedFromRunId: "another"},
	} {
		if got := workReplayOverrides(j, source); got != nil {
			t.Errorf("run %s (mode %s, from %s) took the source's overrides: %+v", j.RunId, j.Mode, j.ForkedFromRunId, got)
		}
	}
}

// The agent builds the reply step's context from the run row alone, and the
// owner's routing choice is part of that row: every model call the run's steps
// make reads it from here.
func TestExecutionHopRestoresTheOwnersRouteChoice(t *testing.T) {
	choice := common.RouteChoice{Source: "policy:localFirst", Level: "reasoning", By: "u", NoPaidProviders: true}
	j := &automations.RunJournal{RunId: "r", GoalId: "g", OwnerUserId: "u", Mode: "live", Routing: choice}
	ctx, err := workExecutionContext(context.Background(), j, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	run, ok := common.RunFromContext(ctx)
	if !ok || run.Routing != choice {
		t.Fatalf("run context routing = %+v, want %+v", run.Routing, choice)
	}
}

// A PERSON'S ROUTE crosses the same hop (design record 2026-10-18-routes): the
// agent running the reply builds its context from the run row alone, and the
// route the person chose in Ask -- on a bff, possibly another replica -- reaches
// every model call the step makes, with the person who chose it, so a personal
// route is read for them and an embedding call is left to the rules.
func TestExecutionHopCarriesAPersonsRouteToEveryCall(t *testing.T) {
	choice := common.RouteChoice{Source: "route:apps", By: "u"}
	j := &automations.RunJournal{RunId: "r", GoalId: "g", OwnerUserId: "u", Mode: "live", Routing: choice}
	ctx, err := workExecutionContext(context.Background(), j, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	reply := common.ContextWithRun(ctx, func() common.RunContext { rc, _ := common.RunFromContext(ctx); rc.StepKey = "reply"; return rc }())
	req, err := memql.ApplyRunRouting(reply, airoute.ResolveRequest{Level: airoute.LevelStrong, Modality: airoute.ModalityStreamingChat})
	if err != nil {
		t.Fatal(err)
	}
	if req.PersonRoute != memql.RouteIdApps || req.PersonRouteOwner != "u" {
		t.Fatalf("the reply's call carries route %q for %q, want apps for u", req.PersonRoute, req.PersonRouteOwner)
	}
	// The planner's compile pass runs outside any step and still goes where
	// the person said.
	compile, err := memql.ApplyRunRouting(ctx, airoute.ResolveRequest{Level: airoute.LevelFast, Modality: airoute.ModalityStructured})
	if err != nil {
		t.Fatal(err)
	}
	if compile.PersonRoute != memql.RouteIdApps {
		t.Fatalf("the compile pass carries route %q, want apps", compile.PersonRoute)
	}
	embed, err := memql.ApplyRunRouting(reply, airoute.ResolveRequest{Level: airoute.LevelEmbeddings, Modality: airoute.ModalityEmbedding})
	if err != nil {
		t.Fatal(err)
	}
	if embed.PersonRoute != "" {
		t.Fatalf("an embedding call took route %q; Search and memory is never a route's", embed.PersonRoute)
	}
}

func TestHumanResumeClaimMustMatchLatestPersistedAnswer(t *testing.T) {
	j := finishedDispatchJournal(nil)
	j.HumanResumeId = "answer-2"
	for _, tc := range []struct {
		id             string
		recovery, want bool
	}{
		{"", false, false}, {"answer-1", false, false}, {"answer-2", false, true}, {"", true, true},
	} {
		if got := workRerunServable(workspine.DispatchRequest{HumanResumeId: tc.id, Recovery: tc.recovery}, j); got != tc.want {
			t.Fatalf("claim %+v = %v", tc, got)
		}
	}
}

func TestLeasedHumanResumeClaimCannotServeANewerAnswerOrRerun(t *testing.T) {
	j := finishedDispatchJournal(nil)
	j.HumanResumeId = "answer-2"
	req := workspine.DispatchRequest{HumanResumeId: "answer-1", Recovery: true, HumanResumeRecovery: true}
	if workRerunServable(req, j) {
		t.Fatal("old answer lease served a newer answer")
	}
	req.HumanResumeId = "answer-2"
	if !workRerunServable(req, j) {
		t.Fatal("exact leased answer refused")
	}
	j.Rerun = &automations.RerunSpec{RequestId: "new-rerun"}
	if workRerunServable(req, j) {
		t.Fatal("answer lease served a new rerun")
	}
}

// A WORK RUN A PIPELINE OPENED CARRIES THE PIPELINE TAG ON THE REPLICA THAT
// EXECUTES IT (spec 2026-10-29, D5). Nothing from the replica that opened the
// goal is on this context: the tag is read off the goal row here.
func TestExecutionHopCarriesTheRunsCallTags(t *testing.T) {
	j := &automations.RunJournal{RunId: "r", GoalId: "g", OwnerUserId: "u", Mode: "live"}
	ctx, err := workExecutionContext(context.Background(), j, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx = withRunCallTags(ctx, workspine.GoalCallTags(map[string]any{"requestedVia": "pipeline"}))
	run, ok := common.RunFromContext(ctx)
	if !ok || !reflect.DeepEqual(run.Tags, []string{airoute.TagPipeline}) || run.RunId != "r" {
		t.Fatalf("run context = %+v, want the pipeline tag beside the run", run)
	}
	for _, via := range []any{"ask", "", nil} {
		if tags := workspine.GoalCallTags(map[string]any{"requestedVia": via}); len(tags) != 0 {
			t.Errorf("requestedVia %v tagged %v", via, tags)
		}
	}
}

// A goal row that cannot be read refuses nothing: the run executes with the
// ordinary rules, and the dispatcher says why.
func TestAGoalThatCannotBeReadLeavesTheRunUntagged(t *testing.T) {
	tags, err := goalCallTags(context.Background(), func(context.Context, string) (*memql.ExecuteResult, error) {
		return nil, errors.New("database unavailable")
	}, "g")
	if err == nil || len(tags) != 0 {
		t.Fatalf("tags=%v err=%v, want no tags and the error", tags, err)
	}
}
