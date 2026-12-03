//go:build agent

package app

// integrations_work_dispatch.go -- the agent node's half of the run
// dispatcher (memql#5054).
//
// integrations/work declares the `Dispatcher` seam and owns the event, the
// filter and the cross-replica claim. This is the other side: given a claimed
// run, resolve the automation it names and execute it ONTO that run row.
//
// It lives here for the reason integrations_work_compile.go lives here -- the
// automation Loader, the step registry and an Executor are assembled in app/
// and nowhere else -- and under the `agent` tag because design-record section
// H says so: "The planner node keeps compile, the reactive loop and the
// sweeps; the agent node runs steps."
//
// The two tags are the whole topology of a goal: a planner node compiles it,
// an agent node runs it, and the run row is what they say to each other.

import (
	"context"
	"errors"
	"fmt"
	"github.com/znasllc-io/memql/component/auth"
	"time"

	"github.com/znasllc-io/memql/component/automations"
	"github.com/znasllc-io/memql/component/events"
	"github.com/znasllc-io/memql/component/memql"
	workstate "github.com/znasllc-io/memql/component/work"
	workspine "github.com/znasllc-io/memql/integrations/work"
)

// workRunDispatcher satisfies workspine.Dispatcher.
type workRunDispatcher struct {
	app *App
	// exec is DEDICATED to run dispatch rather than shared with the
	// scheduler's, matching the UTCP runner's reasoning: it shares the engine,
	// event bus and step registry, so steps behave identically, but it holds
	// no ClusterGuard of its own. The claim for a run is held by
	// integrations/work on the RUN ID; the executor's guard keys on the
	// initial chain head, and two different goals compiling to one template
	// with one input share that key. Installing it here would make the second
	// goal's run look like a duplicate of the first and skip it.
	exec *automations.Executor
}

// wireWorkRunDispatcher installs the execution surface and the claim, and
// subscribes this node to run events.
//
// Without this call a compiled run reaches `running` and stops there -- which
// is precisely the state memql#5054 found, and it is invisible: the run has no
// heartbeat, so the abandoned sweep closes it about a minute later with the
// same message a genuine node loss produces.
func (a *App) wireWorkRunDispatcher() {
	work := a.lookupWorkIntegration()
	if work == nil {
		a.Logger.Warn("work run dispatch not wired: the work integration did not materialize on this agent node; compiled runs will never execute",
			"component", "work.dispatch")
		return
	}
	if a.automationLoader == nil {
		a.Logger.Warn("work run dispatch not wired: no automation loader on this node",
			"component", "work.dispatch")
		return
	}
	if a.clusterGuard == nil {
		// Not wired at all rather than wired without a claim. The seam's own
		// refusal would catch this, but refusing HERE means the log names the
		// missing dependency once at boot instead of once per run.
		a.Logger.Warn("work run dispatch not wired: no cluster execution guard on this node, and an unclaimed dispatch would run each run once per replica",
			"component", "work.dispatch")
		return
	}

	exec := automations.NewExecutor(automations.ExecutorOptions{
		Logger:       a.Logger,
		Engine:       a.engine,
		EventBus:     a.eventBus,
		StepRegistry: a.stepRegistry,
	})

	// THE FAILURE PATH'S ONE MODEL CALL (epic memql#5127, design D12). The
	// executor classifies a failed run with the deterministic rules table
	// first and reaches this only on a miss. Wiring it can only REDUCE the
	// number of times a person is asked: with no classifier installed a table
	// miss falls to ActAsk, which is what a failed run did before any of this
	// existed, so an agent node that cannot reach a model degrades to the
	// previous behaviour rather than to a worse one.
	exec.SetSymptomClassifier(&workSymptomClassifier{engine: a.engine})

	d := &workRunDispatcher{app: a, exec: exec}
	work.SetGoalTemplateInspector(a.inspectGoalTemplate)
	work.SetDispatcher(d)
	work.SetRunClaimer(a.clusterGuard.StrictClaimer())

	// created AND updated. A run is normally created in `compiling` and
	// UPDATED to `running` by compile, so the update carries the dispatch --
	// but the sweep's due-timer release is also an update, and a run opened
	// directly in `running` (a path nothing takes today, and one a future
	// caller might) would arrive as a create. Subscribing to one and not the
	// other is the shape of bug that shows up as "some goals never start".
	for _, topic := range []string{
		"graph.node.created.v1:work:run",
		"graph.node.updated.v1:work:run",
		events.TopicWorkRunRecovery,
	} {
		a.eventBus.Subscribe(topic, work.HandleRunEvent,
			events.WithSubscriberName("work:run-dispatch"))
	}
	// Rebuild timers only after this node's dependencies and subscriptions are
	// ready. An old cron leader in a rolling deployment cannot reannounce waits
	// written before this agent started. This is native timer rehydration, not a
	// new workflow or permission: the ordinary claimed resume still gates work.
	a.eventBus.Subscribe(events.TopicSystemStartup, func(ev events.Event) {
		node, _ := ev.Payload["node"].(map[string]any)
		if a.startupNodeID() == "" || node["id"] != a.startupNodeID() {
			return
		}
		go a.restoreInferenceWaits(work)
	}, events.WithSubscriberName("work:restore-inference-waits"))

	a.Logger.Info("work run dispatch wired: this node executes compiled runs",
		"component", "work.dispatch")
}

// The recovery projection can still be catching up at startup. Retry its
// readiness within one bounded operation; do not weaken that check or block
// node readiness. On exhaustion, report the failure and leave the unchanged
// waits to their events or the normal sweep. No provider call runs in this scope.
func (a *App) restoreInferenceWaits(work *workspine.Integration) {
	ctx, cancel := context.WithTimeout(auth.ContextWithAccess(context.Background(), auth.MaintenanceActor(auth.AutomationOriginEngine, "sweepWaitingWorkRuns")), time.Minute)
	defer cancel()
	for {
		count, err := work.RestoreInferenceWaits(ctx)
		if err == nil {
			a.Logger.Info("work: restored inference wait timers after agent startup", "component", "work.inference", "considered", count)
			return
		}
		select {
		case <-ctx.Done():
			a.Logger.Warn("work: inference wait startup recovery did not become ready; waits remain saved", "component", "work.inference", "error", err)
			return
		case <-time.After(time.Second):
		}
	}
}

// Dispatch executes one claimed run.
//
// # The status is re-checked HERE, behind the privileged read
//
// integrations/work claims on what the event said, because it cannot read the
// run row: `workRunById` is @serverOnly and carries `actor.isClusterOwner`.
// LoadRunJournal can -- it reads under the journal's own cluster actor, the
// one that wrote the rows -- so this is where "the event said running" becomes
// "the row says running", and where a stale event is dropped.
func (d *workRunDispatcher) Dispatch(ctx context.Context, req workspine.DispatchRequest) {
	log := d.app.Logger

	journal, err := automations.LoadRunJournal(memql.ContextWithFreshRead(ctx), d.app.engine, req.RunId)
	if err != nil {
		if errors.Is(err, automations.ErrRunNotFound) {
			// Deleted between the event and here. Nothing to do.
			return
		}
		log.Warn("work run dispatch: could not load the run journal; not executing",
			"component", "work.dispatch", "run", req.RunId, "error", err)
		return
	}

	// A delayed running event may now name a terminal run. Ordinary
	// scheduler journals must never be adopted as compiled work either:
	// that duplicates their effects and discards their original event/trust.
	if !workRunCanStart(req, journal, time.Now()) {
		return
	}
	// A re-run is claimed under its own request (epic memql#5414), and served
	// only under that claim: a late event from the run's previous execution,
	// or one for a request since replaced, holds a different claim, and
	// serving the row's request under it would let two replicas run it.
	if !workRerunServable(req, journal) {
		log.Info("work run dispatch: this claim is not for the re-run request the run carries; the claim that is serves it",
			"component", "work.dispatch", "run", req.RunId, "claimedFor", req.RerunRequestId)
		return
	}
	// Event payloads may be stale or contain only an id. Use the current
	// row for ownership, variables, mode and goal on the execution replica.
	req.OwnerUserId, req.GoalId = journal.OwnerUserId, journal.GoalId
	var source *automations.RunJournal
	if journal.ForkedFromRunId != "" {
		source, err = automations.LoadRunJournal(ctx, d.app.engine, journal.ForkedFromRunId)
		if err != nil {
			d.failRun(ctx, req, "source_journal_unavailable", err.Error())
			return
		}
	}
	ctx, err = workExecutionContext(ctx, journal, source, auth.NewIdentityResolver(auth.QueryRunnerFunc(func(ctx context.Context, query string) (any, error) {
		result, err := d.app.engine.Execute(ctx, query)
		if err != nil || result == nil {
			return nil, err
		}
		return result.OutputPayload(), nil
	}), log))
	if err != nil {
		d.failRun(ctx, req, "source_journal_refused", err.Error())
		return
	}
	// Where the goal came from decides a call tag (work_call_tags.go): a
	// pipeline's goals route local first. Read here, on the executing replica.
	if tags, err := goalCallTags(ctx, d.app.engine.Execute, journal.GoalId); err != nil {
		log.Warn("work run dispatch: could not read the run's goal; its model calls route by the ordinary rules",
			"component", "work.dispatch", "run", req.RunId, "goal", journal.GoalId, "error", err)
	} else {
		ctx = withRunCallTags(ctx, tags)
	}

	template, err := loadWorkTemplate(ctx, d.app.engine, d.app.automationLoader, journal)
	if err != nil {
		// A run naming an automation this node cannot resolve is a DEAD run,
		// not a transient one: retrying resolves the same nothing. It is
		// failed with the name in the message, because the alternative is the
		// abandoned sweep closing it a minute later with a sentence about a
		// node going away, which sends the reader at the infrastructure.
		d.failRun(ctx, req, "automation_not_runnable", err.Error())
		return
	}

	// Revalidate this exact in-memory template after the executable is loaded.
	if journal.GoalId != "" {
		work := d.app.lookupWorkIntegration()
		if work == nil {
			return
		}
		ready, human, err := work.PrepareGoalDispatch(ctx, journal.OwnerUserId, journal.RunId, func(ctx context.Context, _, _ string, row map[string]any) (string, []workstate.GoalPlanStep, bool, error) {
			return d.app.describeGoalTemplate(ctx, template, row)
		})
		if err != nil || !ready {
			if err != nil {
				log.Warn("work: goal plan admission refused", "run", journal.RunId, "error", err)
			}
			return
		}
		if human {
			ctx = memql.WithReviewedGoalExecution(ctx)
		}
	}

	auto := template.automation
	executor := d.exec
	if journal.TriggeredBy == "approval-discussion" {
		executor = automations.NewExecutor(automations.ExecutorOptions{Logger: log, Engine: d.app.engine, EventBus: d.app.eventBus, StepRegistry: d.app.stepRegistry, TerminalFailures: true})
		defer executor.Close()
	}
	if template.registry != nil || template.prepared != nil || memql.UnderReviewedGoalExecution(ctx) && journal.TriggeredBy != "approval-discussion" {
		if template.registry != nil {
			ctx = memql.ContextWithAuthoredExecution(ctx, journal.OwnerUserId, template.registry)
		}
		ctx = context.WithValue(ctx, workTemplateStackKey{}, []string{auto.Name})
		trigger := &workTemplateTrigger{app: d.app, template: template}
		executor = trigger.executor()
		executor.SetSymptomClassifier(&workSymptomClassifier{engine: d.app.engine})
		defer executor.Close()
	}

	// A run carrying a re-run request -- a step run again, a head move's
	// re-run, or a branch's first execution -- resumes where the request
	// stands, whatever the journal's own failure point says. Asked before the
	// no-steps branch below, because a fresh branch has no rows of its own and
	// would otherwise be executed from its first step, prefix and all.
	if journal.Rerun != nil {
		d.dispatchRerun(ctx, req, executor, auto, journal, source)
		return
	}

	if journal.FailedStep == "" && len(journal.Steps) == 0 {
		// A run without step intents or receipts starts at the first step.
		// Ordinary recovery restores its saved trigger; goals bind variables.
		exec, execErr := executor.ExecuteAdopted(ctx, auto, automations.RunAdoption{
			RunId:       req.RunId,
			TriggeredBy: "compiled",
			Variables:   d.variables(req, journal),
			Journal:     journal,
			// A replay runs each step with the override its source's head
			// version ran with, or the calls it serves would not match.
			Overrides: workReplayOverrides(journal, source),
		})
		d.report(ctx, req, exec, execErr)
		return
	}

	// A run WITH a journal: it started and stopped. ResumeFrom rehydrates the
	// completed steps and continues from the unfinished one, on the same run
	// id -- which is what keeps a resume from repeating effects that already
	// happened.
	//
	// An unfinished effect is uncertain, not permission to repeat it. The
	// attempt number changes on resume, so an attempt-scoped idempotency key
	// does not deduplicate against the prior attempt. Automatic recovery uses
	// the executor's conservative classification; a person's explicit rerun
	// is served separately above.
	exec, execErr := executor.ResumeFrom(ctx, journal, auto, &automations.ResumeOptions{
		Overrides: workReplayOverrides(journal, source),
	})
	if code := workResumeRefusal(exec, execErr); code != "" {
		d.failRun(ctx, req, code, execErr.Error())
		return
	}
	d.report(ctx, req, exec, execErr)
}

// dispatchRerun serves a run carrying a re-run request (epic memql#5414, task
// memql#5415).
//
// EVERYTHING HERE IS READ FROM ROWS. The person's act ran on whichever node
// served it -- a bff, as a rule -- and wrote the request onto the run row; this
// agent holds none of that node's memory. The prefix a branch shares lives in
// the run it forked (a branch of a branch may name that run's source too), so
// every run the head names for a step before the target is loaded here and
// handed to automations.PrepareRerun, which serves those steps from their
// rows and never executes them.
func (d *workRunDispatcher) dispatchRerun(ctx context.Context, req workspine.DispatchRequest, executor *automations.Executor, auto *automations.Automation, journal, source *automations.RunJournal) {
	if code, err := workRerunRefusal(journal); err != nil {
		d.failRun(ctx, req, code, err.Error())
		return
	}
	var sources []*automations.RunJournal
	for _, id := range automations.RerunSources(journal, auto) {
		if source != nil && memql.BareShortId(source.RunId) == memql.BareShortId(id) {
			sources = append(sources, source)
			continue
		}
		s, err := automations.LoadRunJournal(ctx, d.app.engine, id)
		if err != nil {
			d.failRun(ctx, req, workRerunSourceMissing, fmt.Sprintf("run %s, which the re-run's prefix is served from, could not be read: %v", id, err))
			return
		}
		sources = append(sources, s)
	}
	resume, opts, code, err := workRerunResumption(journal, sources, auto)
	if err != nil {
		d.failRun(ctx, req, code, err.Error())
		return
	}
	opts.Overrides = workReplayOverrides(journal, source)
	d.app.Logger.Info("work run dispatch: serving a re-run request",
		"component", "work.dispatch", "run", req.RunId, "reason", opts.Rerun.Reason,
		"request", opts.Rerun.RequestId, "step", opts.Rerun.StepKey, "resumeFrom", opts.FromStep)
	exec, execErr := executor.ResumeFrom(ctx, resume, auto, opts)
	if exec == nil && execErr != nil {
		// Refused before a step ran, so nothing wrote the run's close: the
		// run sits at `running`, and the sweep would call it abandoned with
		// a sentence about a node going away.
		d.failRun(ctx, req, workRerunRefused, execErr.Error())
		return
	}
	d.report(ctx, req, exec, execErr)
}

// variables prefers the run row's own, falling back to what the event
// carried. The row is the record; the event is a copy of it that was already
// stale when it arrived.
func (d *workRunDispatcher) variables(req workspine.DispatchRequest, journal *automations.RunJournal) map[string]any {
	if journal.Variables != nil {
		return journal.Variables
	}
	if m, ok := journal.Input.(map[string]any); ok && len(m) > 0 {
		return m
	}
	return req.Variables
}

// report records what happened. The journal already wrote the run's terminal
// status from inside the executor, so this only has to say something when the
// executor did NOT get that far, or when it refused before any step ran.
func (d *workRunDispatcher) report(ctx context.Context, req workspine.DispatchRequest, exec *automations.AutomationExecution, err error) {
	log := d.app.Logger
	var waiting *workstate.HumanWait
	if errors.As(err, &waiting) {
		log.Info("work run dispatch: waiting for human input", "component", "work.dispatch", "run", req.RunId, "approval", waiting.ApprovalID)
		d.wakeSettledHumanWait(ctx, req, waiting.ApprovalID)
		return
	}
	if err != nil {
		log.Warn("work run dispatch: execution returned an error",
			"component", "work.dispatch", "run", req.RunId, "error", err)
		return
	}
	if exec == nil {
		return
	}
	if exec.Status == "skipped" {
		// A skip leaves the run at `running` with no journal close, so the
		// abandoned sweep would eventually report a node loss for a run that
		// was refused on its arguments. Said plainly instead.
		d.failRun(ctx, req, "run_refused", exec.Error)
		return
	}
	log.Info("work run dispatch: run finished",
		"component", "work.dispatch", "run", req.RunId,
		"status", exec.Status, "steps", len(exec.Steps))
}

// failRun closes a run the executor never got to, or refused.
func (d *workRunDispatcher) failRun(ctx context.Context, req workspine.DispatchRequest, code, message string) {
	work := d.app.lookupWorkIntegration()
	if work == nil {
		return
	}
	if err := work.FailRun(ctx, req.OwnerUserId, req.RunId, code, message); err != nil {
		if errors.Is(err, workspine.ErrRunAlreadyClosed) {
			// The run's own driver closed it while this dispatch was loading
			// its template. Its close is the truth, and it stands.
			d.app.Logger.Info("work run dispatch: the run finished before its dispatch failure could be written; its own close stands",
				"component", "work.dispatch", "run", req.RunId, "code", code, "error", err)
			return
		}
		d.app.Logger.Warn("work run dispatch: could not record a run's failure; the abandoned sweep will close it instead",
			"component", "work.dispatch", "run", req.RunId, "code", code, "error", err)
		return
	}
	d.app.Logger.Warn("work run dispatch: run failed before executing",
		"component", "work.dispatch", "run", req.RunId, "code", code, "message", message)
}
