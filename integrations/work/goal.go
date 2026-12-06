package work

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/common"
	"github.com/znasllc-io/memql/core/id"
)

// goal.go -- createGoal and cancelGoal (design record section H).

const (
	goalConcept = "v1:work:goal"
	runConcept  = "v1:work:run"

	// runStatusCompiling and friends are v1:work:run.status. Spelled here
	// rather than imported from component/work because they are the
	// CONCEPT's enum, not a decision -- the pure package has no opinion
	// about them.
	runStatusCompiling = "compiling"
	runStatusRunning   = "running"
	runStatusWaiting   = "waiting"
	runStatusFailed    = "failed"
	runStatusAbandoned = "abandoned"

	// terminalStatuses is what "live" is the complement of.
	runStatusSucceeded = "succeeded"
	runStatusCancelled = "cancelled"

	modeLive   = "live"
	modeReplay = "replay"
	modeFork   = "fork"

	// compilingAutomationName is the run's automationName BEFORE compile has
	// chosen a template.
	//
	// It is a SENTINEL rather than an empty string, and the difference is
	// legibility: automationName is what the run rail shows and what
	// workRunsForAutomation groups by, so an empty one renders as a run of
	// nothing and sorts in with every other run that has no name. This says
	// what is true -- the template is not chosen yet.
	//
	// It is a KNOWN RESIDUAL that nothing can replace it once compile
	// decides: updateWorkRun does not accept automationName. See the gaps
	// note at the bottom of this file.
	compilingAutomationName = "work.compile"
)

// isTerminalRunStatus reports whether a run has stopped for good.
func isTerminalRunStatus(s string) bool {
	switch s {
	case runStatusSucceeded, runStatusFailed, runStatusCancelled, runStatusAbandoned:
		return true
	}
	return false
}

// Only the executing run or the internal caller can name the parent. A
// user-supplied argument cannot promote or hide a goal in the work history.
func delegatingRun(ctx context.Context, parent string) string {
	if parent != "" {
		return parent
	}
	if run, ok := common.RunFromContext(ctx); ok && run.IsRun() {
		return run.RunId
	}
	return ""
}

// handleCreateGoal opens a goal, opens its first run in `compiling`, and
// dispatches compile.
//
// THE ORDER OF THE THREE WRITES IS NOT INTERCHANGEABLE. The run is created
// the moment the goal is accepted -- in `compiling`, before any template is
// known -- so that the model calls COMPILATION ITSELF makes have a home from
// the first one (design section B, "run"). A run opened after compile would
// leave those calls unjournaled and uncounted, which is precisely the spend
// the ceilings exist to bound.
func (i *Integration) handleCreateGoal(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	ac, err := requirePrincipal(ctx)
	if err != nil {
		return nil, err
	}
	authority, err := auth.CaptureExecutionAuthority(ctx)
	if err != nil {
		return nil, err
	}
	statement := argString(args, "statement")
	if statement == "" {
		return nil, fmt.Errorf("work: createGoal needs a statement")
	}
	requestedVia := argString(args, "requestedVia")
	if err := validRequestedVia(requestedVia); err != nil {
		return nil, err
	}
	if !i.hasCompileSurface() {
		return nil, errNoCompileSurface
	}

	spine, err := CaptureSpine(argString(args, "spine"))
	if err != nil {
		return nil, err
	}
	st := i.store()
	now := i.clock().UTC()
	goalId := newRowId(goalConcept)
	runId := newRowId(runConcept)
	owner := strings.TrimSpace(ac.UserId)
	// API callers have the same explicit route choice as Ask. A model or
	// child run cannot replace its inherited routing authority through args.
	if source, level := argString(args, "source"), argString(args, "level"); source != "" || level != "" || args["noPaidProviders"] == true || args["destination"] != nil {
		if rc, ok := common.RunFromContext(ctx); ok && rc.IsRun() {
			return nil, fmt.Errorf("work: a child goal cannot replace its inherited route")
		}
		choice, err := memql.ParseRouteChoice(source, level)
		if err != nil {
			return nil, err
		}
		choice.By = owner
		choice.Destination, err = memql.ParseExecutionDestination(argString(args, "destination"))
		if err != nil {
			return nil, err
		}
		choice.NoPaidProviders = args["noPaidProviders"] == true
		ctx = memql.ContextWithGoalRouteChoice(ctx, choice)
	}
	input := argMap(args, "input")
	ceilings := argMap(args, "ceilings")
	// The owner's routing choice: the request's own (Ask's route picker) or
	// the run that opened this goal. Checked BEFORE any row exists, and
	// written on the ROWS -- never into the input, which the model reads.
	routing, err := goalRouting(ctx, owner)
	if err != nil {
		return nil, err
	}

	// The goal is written under the CALLER's own actor, unchanged.
	// createWorkGoal stamps ownerUserId from actor.userId (the field is
	// @serverSet), so the owner reaches the row through the actor and
	// through nothing else -- there is no argument to forge.
	if err := i.enrollHumanGoal(ctx, goalId, owner); err != nil {
		return nil, err
	}
	parent := delegatingRun(ctx, "")
	if err := st.createGoalRow(ctx, goalSeed{
		ParentRunID:  parent,
		GoalId:       goalId,
		Statement:    statement,
		Origin:       "user",
		AccountIds:   argStrings(args, "accountIds"),
		Input:        input,
		Ceilings:     ceilings,
		RequestedVia: requestedVia,
		Routing:      routing,
	}); err != nil {
		return nil, err
	}

	// The run is written under the goal owner's BORROWED authority. On this
	// path the owner IS the caller, so the stamp changes nothing today --
	// and it is here anyway, because the value is read off the row the
	// caller just wrote under their own actor and every other run-opening
	// path in this package (fork, replay, and the compiler when it lands)
	// reaches this function's shape from a place where they differ. Making
	// the borrow the rule rather than the exception is what stops the one
	// path that needs it being the one path that forgets.
	runCtx := ownerActor(ctx, owner)
	if err := st.createRunRow(runCtx, runSeed{
		ParentRunID:        parent,
		Spine:              spine.Map(),
		ExecutionAuthority: authority,
		RunId:              runId,
		GoalId:             goalId,
		AutomationName:     compilingAutomationName,
		Input:              input,
		TriggeredBy:        "manual",
		Mode:               modeLive,
		Status:             runStatusCompiling,
		StartedAt:          now,
		OwnerUserId:        owner,
		Routing:            routing,
	}); err != nil {
		return nil, err
	}

	// Local intake and remote graph events share the same compile claim.
	dispatched := i.dispatchCompile(ctx, CompileRequest{
		GoalId:      goalId,
		RunId:       runId,
		OwnerUserId: owner,
		Statement:   statement,
		Input:       input,
		Ceilings:    ceilings,
	})

	return i.resultNode(map[string]any{
		"goalId":            goalId,
		"runId":             runId,
		"status":            runStatusCompiling,
		"compileDispatched": dispatched,
	}), nil
}

// compileBudgetScopes names the two ceilings a compile spends against.
//
// Split out as a value so it is testable: the guard reads its scopes off the
// context through an UNEXPORTED key, so a test can observe THAT a context
// carries scopes but not WHICH. Naming them here makes the second half
// assertable too, and there is exactly one caller.
func compileBudgetScopes(req CompileRequest) []string {
	return []string{
		memql.BudgetScopeId("run", req.RunId),
		memql.BudgetScopeId("goal", req.GoalId),
	}
}

// handleCancelGoal asks every live run of one of the caller's goals to stop.
//
// CANCELLATION IS REQUESTED, NOT DONE (the builtin's own description). The
// flag is set and the run notices at its next step boundary, so a step already
// in flight finishes and is journaled rather than being abandoned mid-effect
// -- which for a step that has already written outside the graph is the
// difference between a receipt and an orphan.
func (i *Integration) handleCancelGoal(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	ac, err := requirePrincipal(ctx)
	if err != nil {
		return nil, err
	}
	if rc, running := common.RunFromContext(ctx); ac.Synthetic || ac.Unranked || (running && rc.IsRun()) {
		return nil, fmt.Errorf("work: closing a goal requires the person's interactive decision")
	}

	goalId := argString(args, "goalId")
	if goalId == "" {
		return nil, fmt.Errorf("work: cancelGoal needs a goalId")
	}
	release, err := i.decisionGate(ctx, "goal-lifecycle-"+memql.BareShortId(goalId))
	if err != nil {
		return nil, err
	}
	defer release()
	ctx = memql.ContextWithFreshRead(ctx)
	st := i.store()

	// Read the goal under the CALLER's own actor. A goal they cannot read is
	// a goal they cannot cancel, and the owned tier is what decides that --
	// there is no second check here, and there must not be one.
	goal, err := st.goalForOwner(ctx, goalId)
	if err != nil {
		return nil, err
	}
	if goal == nil {
		return nil, fmt.Errorf("work: no goal %q is readable by this caller", goalId)
	}
	owner := rowString(goal, "ownerUserId")

	runs, err := st.runsForGoal(ctx, goalId)
	if err != nil {
		return nil, err
	}

	reason := argString(args, "reason")
	asked := 0
	var failed []string
	for _, run := range runs {
		runId := rowString(run, "id")
		if runId == "" || isTerminalRunStatus(rowString(run, "status")) {
			continue
		}
		// Borrowed authority: the write guard ignores the clusterOwner arm,
		// so this write must run AS the owner. The value came off the goal
		// row this caller already read under their own actor, so it can
		// never name a user the caller could not act as.
		fields := map[string]any{
			"cancelRequested": true,
			"cancelledBy":     strings.TrimSpace(ac.UserId),
		}
		if reason != "" {
			fields["errorMessage"] = reason
		}
		if err := st.updateRun(ownerActor(ctx, owner), runId, fields); err != nil {
			// One run that will not take the flag must not stop the rest:
			// the others still deserve to be asked now.
			i.log().Warn("work: could not ask a run to stop",
				"component", "work.goal", "goal", goalId, "run", runId, "err", err)
			failed = append(failed, runId)
			continue
		}
		asked++
	}

	// The goal closes AFTER its runs have been asked to stop, and the order
	// is the guarantee: a goal closed first would be a goal reported finished
	// while its runs were still executing. Cancellation of a run is REQUESTED
	// -- the run notices at its next step boundary -- so "closed" here means
	// the intent is recorded everywhere it needs to be, not that everything
	// has already stopped.
	closed := true
	if err := st.closeGoalRow(ownerActor(ctx, owner), goalId, "closed", workRowVersionAfter(goal["createdAt"], i.clock().UTC()), reason); err != nil {
		// The runs were still asked, which is the half that matters most, so
		// this reports rather than fails: a caller who is told the goal is
		// still open can close it again, and a caller told nothing happened
		// would re-issue a cancellation the runs have already taken.
		i.log().Warn("work: runs were asked to stop but the goal row would not close",
			"component", "work.goal", "goal", goalId, "err", err)
		closed = false
	}

	out := map[string]any{
		"goalId":     goalId,
		"runsAsked":  asked,
		"goalClosed": closed,
	}
	if len(failed) > 0 {
		out["runsRefused"] = failed
	}
	return i.resultNode(out), nil
}

// validRequestedVia checks the closed enum v1:work:goal.requestedVia declares.
//
// Checked HERE rather than left to the concept because the value arrives from
// a caller. A rejected enum on the write path costs a refused mutation whose
// error names the concept; refusing at the door names the argument.
func validRequestedVia(v string) error {
	switch v {
	case "", "api", "ask", "nexus", "responsibility", "library", "materializer", "agent", "email":
		return nil
	}
	return fmt.Errorf("work: requestedVia %q is not one of api, ask, nexus, responsibility, library, materializer, agent, email", v)
}

// goalRouting is the routing choice a goal owned by owner, opened on ctx,
// carries (memql.GoalRouteChoice), re-checked against the grammar: the stamp
// is an exported seam and an inherited value came off a row, and neither is
// trusted to be a choice the picker could have made.
func goalRouting(ctx context.Context, owner string) (common.RouteChoice, error) {
	routing := memql.GoalRouteChoice(ctx, owner)
	// A GOAL A VISITOR'S REQUEST OPENS STAYS A VISITOR'S WORK (design record
	// 2026-11-21-vendor-accounts-and-api-keys, K8 line 2). A shopper form or
	// an access-code call runs under the site owner's borrowed authority, so
	// the goal is written as the owner's and its run executes later as the
	// owner's own, on a node that never saw this context. The mark is copied
	// onto the rows here, because nothing else would still say a stranger's
	// click started it, and a person's API key never pays for one. A goal such
	// a run opens inherits it through the run's routing, which is what
	// GoalRouteChoice read above. No argument reaches it.
	if auth.BorrowedForVisitor(ctx) {
		routing.ForVisitor = true
		routing.By = owner
	}
	if routing.IsZero() {
		return common.RouteChoice{}, nil
	}
	parsed, err := memql.ParseRouteChoice(routing.Source, routing.Level)
	if err != nil {
		return common.RouteChoice{}, fmt.Errorf("work: %w", err)
	}
	parsed.By = routing.By
	parsed.NoPaidProviders = routing.NoPaidProviders
	parsed.ForVisitor = routing.ForVisitor
	// Whose credential made the choice is part of the choice, stamped where it
	// was made (memql.ContextWithGoalRouteChoice) or inherited from the run
	// that opened this goal. Re-parsing the grammar must not drop it.
	parsed.ByMachine = routing.ByMachine
	parsed.Destination, err = memql.ParseExecutionDestination(routing.Destination)
	if err != nil {
		return common.RouteChoice{}, err
	}
	return parsed, nil
}

// newRowId mints a canonical row id for a concept.
func newRowId(concept string) string {
	return concept + ":" + id.NewShortId()
}

// selfNodeId names this replica, for the run row and the abandoned sweep's
// message.
func selfNodeId() string {
	if v := strings.TrimSpace(os.Getenv("MEMQL_NODE_ID")); v != "" {
		return v
	}
	if host, err := os.Hostname(); err == nil {
		return strings.TrimSpace(host)
	}
	return ""
}

// trim is the one spelling of whitespace trimming in this package.
func trim(s string) string { return strings.TrimSpace(s) }

// ---------------------------------------------------------------------------
// DSL GAPS THIS PACKAGE CANNOT CLOSE ON ITS OWN
// ---------------------------------------------------------------------------
//
// dsl/work/ is owned elsewhere; these are the writers epic A2 needs and does
// not have. Each is stated where the code hits it, and collected here so the
// list is findable:
//
//  1. CLOSED. closeWorkGoal(goalId, status, closedAt, closeReason) exists
//     and cancelGoal calls it. Compile moving a goal from `open` to `active`
//     still has no caller. Epic A3 lands `updateWorkGoal`, the same write
//     with a wider argument list; this drops and re-points to it then.
//
//  2. updateWorkRun must accept automationName, templateConstructId,
//     templateVersion and variables. Compile chooses a template AFTER the run
//     is open (that ordering is the design), and there is currently no way to
//     record the choice on the run it was made for.
//
//  3. createWorkRun must accept replayPolicy and variables. Without
//     replayPolicy a `permissive` replay is not expressible, so replayRun
//     REFUSES that argument rather than silently making a strict run; without
//     variables a fork cannot carry its overrides, so forkRun refuses those
//     too. Both refusals are in fork.go.
//
//  4. Two @serverOnly reads the sweeps need: `workRunsInFlight` (every run at
//     a non-terminal status, whoever owns it) and an expired-journal read
//     over modelCall / observation. Until they exist sweep.go asks the
//     database directly and applies AdmitSourceRow to every row as fetched --
//     which is correct but is the hand-rolled path the DSL exists to avoid.
