package automations

import (
	"context"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/znasllc-io/memql/component/bus"
	"github.com/znasllc-io/memql/component/events"
	"github.com/znasllc-io/memql/component/language/ast"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/component/memql/sense"
	"github.com/znasllc-io/memql/core/common"
)

// Scheduler manages scheduled automation execution.
type Scheduler struct {
	logger       *slog.Logger
	loader       *Loader
	engine       *memql.MemQLEngine
	eventBus     *events.Bus
	stepRegistry StepExecutorRegistry
	cron         *cron.Cron

	// Separate executors for different trigger types:
	// - eventExecutor: has dedup enabled (idempotency for event-triggered runs)
	// - scheduleExecutor: no dedup (scheduled/manual runs should always execute)
	eventExecutor    *Executor
	scheduleExecutor *Executor

	mu          sync.RWMutex
	automations map[string]*Automation
	entryIds    map[string]cron.EntryID
	eventUnsubs []func() // Event subscription cleanup functions
	running     bool
	cancel      context.CancelFunc
	done        chan struct{}
	readyCh     chan struct{}
	wiring      *bus.Wiring

	// leaderGate, when set, gates SCHEDULED (cron) automations: a firing
	// only executes when it returns true (#561). It elects one cluster-wide
	// runner so crons don't fire once-per-node-type / once-per-replica.
	// nil = ungated (every node runs crons -- the pre-#561 behaviour, and
	// the dev/single-node default).
	leaderGate   func() bool
	scheduleGate func(string) bool

	// graphRows is the static loop graph over the registered automations,
	// built on the first automationGraph read and kept until the registered
	// set changes (loop_graph_rows.go, memql#5384).
	graphRows graphRowsCache
}

// SchedulerOptions configures the automation scheduler.
type SchedulerOptions struct {
	Logger       *slog.Logger
	Loader       *Loader
	Engine       *memql.MemQLEngine
	EventBus     *events.Bus
	StepRegistry StepExecutorRegistry

	// LeaderGate, when set, restricts SCHEDULED (cron) automation execution
	// to the one cluster-wide leader node (#561). nil = every node runs
	// crons (pre-#561 / single-node default). Typically CronLeader.IsLeader.
	LeaderGate func() bool

	// ScheduleGate optionally selects leadership per automation. When set it
	// replaces LeaderGate for scheduled firings only; manual and event runs are
	// unchanged. The application supplies placement and lease policy.
	ScheduleGate func(string) bool

	// ClusterGuard, when set, makes EVENT-triggered automations exactly-once
	// across replicas (#561) -- the event executor claims each (automation,
	// event) in the DB so only one replica runs it. nil = single-replica
	// behaviour. Typically a *ClusterExecutionGuard.
	ClusterGuard executionClaimer
}

// NewScheduler creates a new automation scheduler.
// If opts.Logger is nil, a new logger is created using common.NewLogger with the component's
// configured color and level from environment variables.
func NewScheduler(opts SchedulerOptions) (*Scheduler, error) {
	if opts.Loader == nil {
		return nil, fmt.Errorf("automation loader is required")
	}
	if opts.Engine == nil {
		return nil, fmt.Errorf("memory engine is required")
	}
	if opts.StepRegistry == nil {
		return nil, fmt.Errorf("step registry is required")
	}

	// Create logger via common.NewLogger if not provided
	logger := opts.Logger
	if logger == nil {
		logger = NewLogger()
	}

	s := &Scheduler{
		logger:       logger,
		loader:       opts.Loader,
		engine:       opts.Engine,
		eventBus:     opts.EventBus,
		stepRegistry: opts.StepRegistry,
		automations:  make(map[string]*Automation),
		entryIds:     make(map[string]cron.EntryID),
		eventUnsubs:  make([]func(), 0),
		readyCh:      make(chan struct{}),
		leaderGate:   opts.LeaderGate,
		scheduleGate: opts.ScheduleGate,
	}

	// Create executor for event-triggered automations
	// Chain tracking + dedup enabled for idempotent event handling
	// Concurrency limited to 10 to prevent database connection exhaustion during event storms
	s.eventExecutor = NewExecutor(ExecutorOptions{
		Logger:                  logger,
		Engine:                  opts.Engine,
		EventBus:                opts.EventBus,
		StepRegistry:            opts.StepRegistry,
		AutomationTrigger:       s,
		ChainTrackingEnabled:    true,
		DedupEnabled:            true,              // Idempotency for event-triggered runs
		ClusterGuard:            opts.ClusterGuard, // cross-replica idempotency (#561)
		MaxConcurrentExecutions: 10,                // Limit concurrent event-triggered automations
	})

	// Create executor for scheduled/manual automations
	// Chain tracking enabled (for verification), but NO dedup
	// (scheduled runs with same config should always execute)
	// Concurrency limited to 5 (fewer than events since scheduled runs are less bursty)
	s.scheduleExecutor = NewExecutor(ExecutorOptions{
		Logger:                  logger,
		Engine:                  opts.Engine,
		EventBus:                opts.EventBus,
		StepRegistry:            opts.StepRegistry,
		AutomationTrigger:       s,
		ChainTrackingEnabled:    true,
		DedupEnabled:            false, // Scheduled/manual runs always execute
		MaxConcurrentExecutions: 5,     // Limit concurrent scheduled automations
	})

	return s, nil
}

// ComponentName returns the component identifier.
func (s *Scheduler) ComponentName() common.ComponentName {
	return ComponentName
}

// Order returns the startup order (after engine).
func (s *Scheduler) Order() int {
	return 150 // After engine (100)
}

// Ready returns a channel that is closed when the scheduler is ready.
func (s *Scheduler) Ready() <-chan struct{} {
	return s.readyCh
}

// IsRunning reports whether the scheduler is active.
func (s *Scheduler) IsRunning() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.running
}

// Start begins the scheduler.
func (s *Scheduler) Start(ctx context.Context) {
	s.mu.Lock()
	if s.running {
		s.mu.Unlock()
		s.logWarn("scheduler already running")
		return
	}

	runCtx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	s.done = make(chan struct{})
	s.running = true
	s.mu.Unlock()

	// readyCh is deliberately NOT closed here (#2648). It used to be, which
	// made Ready() mean "Start was called" rather than "automations are
	// registered": a caller that waited on Ready() and immediately triggered
	// an automation raced s.run's load, and lost whenever the goroutine had
	// not been scheduled yet. That is exactly the db-tests lane flake --
	// three packages competing for CPU widened the window until
	// `automation "accountDeletionSweep" not found` surfaced on unrelated
	// diffs. run() now signals readiness after registration (and on every
	// exit path, so a waiter can never hang).
	go s.run(runCtx)
}

// markReady closes readyCh exactly once. Called after the initial
// automation registration completes, and from run's deferred cleanup so
// an early return (load failure) still releases every waiter rather
// than hanging them (#2648).
func (s *Scheduler) markReady() {
	s.mu.Lock()
	defer s.mu.Unlock()
	select {
	case <-s.readyCh:
	default:
		close(s.readyCh)
	}
}

// Stop halts the scheduler.
func (s *Scheduler) Stop(ctx context.Context) {
	s.mu.Lock()
	if !s.running {
		s.mu.Unlock()
		return
	}

	cancel := s.cancel
	done := s.done
	s.mu.Unlock()

	s.logInfo("stopping scheduler")

	if cancel != nil {
		cancel()
	}

	if done != nil {
		select {
		case <-done:
		case <-ctx.Done():
			s.logWarn("scheduler stop timed out")
		}
	}
}

// TriggerAutomation manually triggers an automation by name.
func (s *Scheduler) TriggerAutomation(ctx context.Context, name string) (*AutomationExecution, error) {
	s.mu.RLock()
	automation, ok := s.automations[name]
	s.mu.RUnlock()

	if !ok {
		return nil, fmt.Errorf("automation %q not found", name)
	}

	// Manual triggers use scheduleExecutor (no dedup)
	return s.scheduleExecutor.Execute(ctx, automation, "manual")
}

// TriggerAutomationWithArgs runs a sub-automation by name with a
// synthetic event whose payload carries the supplied args. The
// sub-automation's evaluator sees the args under `event.X`
// (because `event` translates to `ctx.input` and the executor
// stamps the event payload as the input envelope).
//
// Used by the automation-within-automation step kind: when a
// parent automation has `step welcome { automation seedX { ... } }`,
// the AutomationExecutor calls this method so the sub-automation
// receives the call's args as its input.
func (s *Scheduler) TriggerAutomationWithArgs(ctx context.Context, name string, args map[string]any) (*AutomationExecution, error) {
	s.mu.RLock()
	automation, ok := s.automations[name]
	s.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("automation %q not found", name)
	}
	// Build a synthetic event from the args. The topic uses a
	// "automation.invocation" prefix so observers can distinguish
	// procedural calls from real bus events; the payload IS the
	// args map.
	syntheticEvent := &events.Event{
		Topic:   "automation.invocation." + name,
		Kind:    events.KindUnspecified,
		Payload: args,
	}
	return s.eventExecutor.ExecuteWithEvent(ctx, automation, "sub-automation", syntheticEvent)
}

// TriggerAutomationWithEvent triggers an automation with a synthetic event.
// This allows HTTP endpoints to invoke event-triggered automations (like bootstrapUser)
// with the same event data structure as if the event had been published via the event bus.
func (s *Scheduler) TriggerAutomationWithEvent(ctx context.Context, name string, event *events.Event) (*AutomationExecution, error) {
	s.mu.RLock()
	automation, ok := s.automations[name]
	s.mu.RUnlock()

	if !ok {
		return nil, fmt.Errorf("automation %q not found", name)
	}

	// Event-based triggers use eventExecutor (with dedup for idempotency)
	return s.eventExecutor.ExecuteWithEvent(ctx, automation, "http-trigger", event)
}

// LookupAutomation returns the automation the scheduler REGISTERED under name,
// or nil. It is the deployed definition -- the same object the bus subscription
// and the cron entry hold -- which is exactly what the run path (memql#3310)
// must report on, since session-define does not cover automations and there is
// therefore never a caller-supplied body to prefer.
//
// Distinct from Loader.LoadByName, which re-reads the tree and can resolve a
// name the scheduler did not register (a disabled automation, a wrapped logic
// construct). Callers that want "what would fire if this event happened" want
// this one.
func (s *Scheduler) LookupAutomation(name string) *Automation {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.automations[name]
}

// TriggerAutomationWithClientEvent runs a named automation with a synthetic
// event whose PAYLOAD CAME FROM A CALLER, and is the entry point the stream's
// run path (memql#3310) uses.
//
// The distinction from TriggerAutomationWithEvent is a security boundary, not
// a naming preference. Trust rides on where the automation's BODY came from
// (memql#2800) AND on whether the caller supplied the trigger payload
// (memql#2888): a trusted body driven by a caller-chosen argument still must
// not reach a @serverOnly construct, because for a @serverOnly construct the
// argument IS the authorization decision. ExecuteWithClientEvent stamps client
// origin for exactly that reason, and persists the fact onto any checkpoint the
// run mints so a later resume cannot promote it back to internal origin.
//
// The UTCP run_automation path made the same choice for the same reason. Any
// new caller-driven invoke path belongs here rather than on
// TriggerAutomationWithEvent -- if you find yourself reaching for that one
// from a request handler, this comment is the reason not to.
//
// Uses the EVENT executor, so a run is subject to the same per-process dedup
// and cross-replica claim a real trigger is. That is deliberate: an operator
// firing the same run twice in a few seconds is far more likely to be a
// double-click than an intentional second execution, and the dedup window
// makes the invoke path behave like the trigger path it is standing in for.
func (s *Scheduler) TriggerAutomationWithClientEvent(ctx context.Context, name string, event *events.Event) (*AutomationExecution, error) {
	s.mu.RLock()
	automation, ok := s.automations[name]
	s.mu.RUnlock()

	if !ok {
		return nil, fmt.Errorf("automation %q not found", name)
	}

	return s.eventExecutor.ExecuteWithClientEvent(ctx, automation, "run:client", event)
}

// GetAutomations returns all loaded automations.
func (s *Scheduler) GetAutomations() []*Automation {
	s.mu.RLock()
	defer s.mu.RUnlock()

	result := make([]*Automation, 0, len(s.automations))
	for _, a := range s.automations {
		result = append(result, a)
	}
	return result
}

// CatalogAutomations reports every loaded automation to the engine's construct
// catalog (memql#3749), satisfying memql.AutomationCataloger.
//
// It reports what this SCHEDULER holds, not what the tree declares. That is the
// point of the seam: an automation the loader skipped is not in the map, and a
// file walk would have listed it as something the cluster runs.
func (s *Scheduler) CatalogAutomations() []memql.AutomationCatalogEntry {
	s.mu.RLock()
	defer s.mu.RUnlock()

	out := make([]memql.AutomationCatalogEntry, 0, len(s.automations))
	for _, a := range s.automations {
		if a == nil {
			continue
		}
		out = append(out, memql.AutomationCatalogEntry{
			Name:        a.Name,
			Description: a.Description,
			Origin:      a.Origin,
			Trigger:     catalogTrigger(a),
		})
	}
	return out
}

// catalogTrigger projects a loaded automation's trigger into the shape the
// language server reports (memql#3805), or nil when it has none.
//
// THE DECOMPOSITION IS THE WHOLE OF IT. An author writes two fields --
// `@trigger(event="node.created", concept=cog.participant)` -- and the loader
// folds them into ONE subscription topic before the scheduler ever sees the
// automation, deleting `concept=` on the way past. Firing wants that one
// string; DESCRIBING wants the pair back, because the run form offers a row
// picker only when it knows which concept's rows to browse. So the topic is put
// back through ast.SplitTriggerTopic, the declared inverse of the function that
// composed it.
//
// A topic the inverse does not recognise -- a raw application topic like
// system.startup, a glob whose action is not one of the three kinds -- keeps
// the whole string as the event and reports no concept. That is exactly what
// the language server reports for the same automation, because in that case the
// author DID write the whole string as `event=`.
//
// One case reads BETTER here than in the language server, and deliberately: an
// automation authored in the legacy pre-structured form
// (`@trigger(event="graph.node.created.v1:x:y")`) is reported by the LSP as one
// opaque event with no concept, because that is literally what the file says.
// The catalog decomposes it, so its run form gets a row picker the file-backed
// one does not. More information about the same automation is not a divergence
// worth suppressing -- and the shapes stay identical, which is what the parity
// gate pins.
//
// SCHEDULE AND EVENT ARE BOTH CARRIED when both are set, rather than one being
// chosen here. The engine asks IsEventTriggered() before IsScheduled(), and
// automationFormPlan mirrors that precedence; making the choice in the reporter
// would move a runtime rule into a description and let the two drift.
func catalogTrigger(a *Automation) *sense.RunnableTrigger {
	if a == nil {
		return nil
	}
	tr := &sense.RunnableTrigger{Schedule: a.Schedule, Node: a.ScheduleNode, Lease: a.ScheduleLease}
	if a.Trigger != nil && a.Trigger.Event != "" {
		if kind, concept, ok := ast.SplitTriggerTopic(a.Trigger.Event); ok {
			tr.Event, tr.Concept = kind, concept
		} else {
			tr.Event = a.Trigger.Event
		}
	}
	if tr.Event == "" && tr.Concept == "" && tr.Schedule == "" {
		// Nothing to say. Nil rather than an empty object, matching
		// triggerFromAttributes: an automation with no trigger at all is
		// manual-run, and the form says so from the ABSENCE.
		return nil
	}
	return tr
}

// ResumeAutomation resumes a failed automation from a checkpoint.
// It loads the checkpoint by executionId, validates it, and resumes execution
// from the specified step (or the failed step if fromStep is empty).
func (s *Scheduler) ResumeAutomation(ctx context.Context, executionId string, fromStep string) (*AutomationExecution, error) {
	// Load the run and its steps. executionId IS the run id: the executor
	// mints one and the journal writes the run row under it, so the HTTP
	// contract (POST /automations/resume) does not change.
	journal, err := LoadRunJournal(ctx, s.engine, executionId)
	if err != nil {
		return nil, err
	}

	// Load the automation by name
	s.mu.RLock()
	automation, ok := s.automations[journal.AutomationName]
	s.mu.RUnlock()

	if !ok {
		// Try loading from disk in case it was added after scheduler started
		automation, err = s.loader.LoadByName(journal.AutomationName)
		if err != nil {
			return nil, fmt.Errorf("automation %q not found: %w", journal.AutomationName, err)
		}
	}

	// Resume using the schedule executor (no dedup for manual resume)
	opts := &ResumeOptions{
		FromStep: fromStep,
	}
	return s.scheduleExecutor.ResumeFrom(ctx, journal, automation, opts)
}

func (s *Scheduler) run(ctx context.Context) {
	defer func() {
		// Release any Ready() waiter even on the load-failure path, so a
		// broken automation tree cannot hang a caller (#2648).
		s.markReady()
		s.mu.Lock()
		s.running = false
		s.cancel = nil
		close(s.done)
		s.done = nil
		s.mu.Unlock()
	}()

	s.logInfo("starting scheduler")

	// Load all automations
	automations, err := s.loader.LoadAll()
	if err != nil {
		s.logError("failed to load automations", "error", err)
		return
	}

	// Create cron with seconds support
	s.cron = cron.New(cron.WithSeconds())

	// Register all enabled scheduled and event-triggered automations
	scheduled := 0
	eventTriggered := 0
	for _, automation := range automations {
		if !automation.IsEnabled() {
			continue
		}

		s.mu.Lock()
		s.automations[automation.Name] = automation
		s.mu.Unlock()
		if automation.BeforeWrite != nil {
			continue
		}

		if automation.IsScheduled() {
			if err := s.scheduleAutomation(automation); err != nil {
				s.logError("failed to schedule automation", "automation", automation.Name, "error", err)
				continue
			}
			s.logInfo("automation scheduled", "automation", automation.Name, "schedule", automation.Schedule)
			scheduled++
		}

		if automation.IsEventTriggered() {
			if err := s.subscribeToEventTrigger(automation); err != nil {
				s.logError("failed to subscribe to event trigger", "automation", automation.Name, "error", err)
				continue
			}
			s.logInfo("automation event trigger registered", "automation", automation.Name, "event", automation.Trigger.Event)
			eventTriggered++
		}
	}

	// Start the cron scheduler
	s.cron.Start()

	s.logInfo("scheduler started", "automationCount", len(automations), "scheduledCount", scheduled, "eventTriggeredCount", eventTriggered)

	// Every automation is registered and the cron is running: Ready() now
	// means what its callers have always assumed (#2648).
	s.markReady()

	// Wait for shutdown
	<-ctx.Done()

	// Gracefully stop cron
	s.logInfo("stopping cron scheduler")
	cronCtx := s.cron.Stop()
	<-cronCtx.Done()

	// Unsubscribe from all event triggers
	s.mu.Lock()
	for _, unsub := range s.eventUnsubs {
		unsub()
	}
	s.eventUnsubs = nil
	s.mu.Unlock()

	// Close executors to release resources (dedup cleanup goroutines)
	if s.eventExecutor != nil {
		s.eventExecutor.Close()
	}
	if s.scheduleExecutor != nil {
		s.scheduleExecutor.Close()
	}

	s.logInfo("scheduler stopped")
}

// scheduleLeaderOK reports whether this node may execute a SCHEDULED
// automation firing right now. Composition may select a scoped lease by name;
// otherwise the general leader gate applies (nil means single-node / dev).
func (s *Scheduler) scheduleLeaderOK(automationName string) bool {
	if s.scheduleGate != nil {
		return s.scheduleGate(automationName)
	}
	return s.leaderGate == nil || s.leaderGate()
}

func (s *Scheduler) scheduleAutomation(automation *Automation) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	// Capture automation in closure
	a := automation
	entryId, err := s.cron.AddFunc(automation.Schedule, func() {
		// #561: only the elected cron leader runs scheduled automations, so
		// they fire once cluster-wide instead of once per node-type/replica.
		// Event-triggered automations are unaffected (each event reaches one
		// pod via the mesh). nil gate = ungated (single-node/dev).
		if !s.scheduleLeaderOK(a.Name) {
			s.logDebug("skipping scheduled automation -- not the cron leader",
				"automation", a.Name, "schedule", a.Schedule)
			return
		}
		s.executeAutomation(a, TriggeredBySchedule, nil)
	})
	if err != nil {
		return fmt.Errorf("invalid cron schedule %q: %w", automation.Schedule, err)
	}

	s.entryIds[automation.Name] = entryId
	return nil
}

func (s *Scheduler) subscribeToEventTrigger(automation *Automation) error {
	if s.eventBus == nil {
		return fmt.Errorf("event bus not configured")
	}

	if automation.Trigger == nil || automation.Trigger.Event == "" {
		return fmt.Errorf("event trigger pattern is required")
	}

	// Capture automation in closure
	a := automation
	pattern := automation.Trigger.Event

	unsub := s.eventBus.Subscribe(pattern, func(event events.Event) {
		// A THINNED COPY NEVER FIRES. It is a row too large to broadcast, heard
		// without its largest fields (component/node/eventbridge_thin.go), and
		// the node that wrote the row fires from the whole event. Firing here
		// as well would run twice, not race: the cluster guard's claim key
		// hashes the event's payload (chainEventData), and the two copies'
		// payloads differ, so neither claim would see the other. It would also
		// bind an arg the copy left out as if the row had no value for it.
		if event.PayloadThinned() {
			s.logDebug("event trigger: a thinned copy does not fire; the node that wrote the row does",
				"automation", a.Name,
				"topic", event.Topic,
			)
			return
		}

		// Fire-time args validation (event-payload-binding ADR Decision 2,
		// memql#2363). When the automation declares an `args { }` contract,
		// bind + validate event.payload BEFORE the @filter and before any
		// step. A violation refuses the fire loudly (Warn + skip counter) and
		// never reaches the filter or the executor. Automations without an
		// args block bind nothing here -- behaviour is unchanged.
		bound, extras, argErr := bindEventArgs(a, &event)
		if argErr != nil {
			refuseFireForArgs(s.logger, a.Name, event.Topic, argErr)
			return
		}
		if len(extras) > 0 {
			s.logDebug("event trigger: undeclared payload fields ignored (tolerant-reader)",
				"automation", a.Name,
				"topic", event.Topic,
				"extraFields", extras,
			)
		}

		// Optionally evaluate filter condition
		if a.Trigger.Filter != "" {
			shouldRun, err := evaluateTriggerFilter(a, &event, bound)
			if err != nil {
				s.logWarn("event trigger filter evaluation failed",
					"automation", a.Name,
					"filter", a.Trigger.Filter,
					"error", err,
				)
				return
			}
			if !shouldRun {
				s.logDebug("event trigger filter not satisfied",
					"automation", a.Name,
					"topic", event.Topic,
				)
				return
			}
		}

		// 2026-10-11 idle-instance log volume (71,105 duplicate-prevented warnings in six hours, about a million log lines a day in total): a per-event fire is Debug.
		s.logDebug("event trigger fired",
			"automation", a.Name,
			"topic", event.Topic,
		)

		s.executeAutomation(a, TriggeredByEventPrefix+event.Topic, &event)
	}, events.WithSubscriberName("automation:"+a.Name))

	s.mu.Lock()
	s.eventUnsubs = append(s.eventUnsubs, unsub)
	s.mu.Unlock()

	return nil
}

// evaluateTriggerFilter evaluates an automation's `@filter(...)` against a
// triggering event, with `bound` being the validated `args` binding
// bindEventArgs already produced (nil when the automation declares no args
// contract).
//
// Extracted from the bus subscriber above so the operator-initiated run path
// (RunRelay, memql#3310) asks the SAME question the bus asks. A run that
// skipped the filter would report "the automation ran" for an event the real
// trigger would have discarded -- the invoke path exists to answer "would this
// event drive this automation, and what would it do", and half of that answer
// is the filter.
func evaluateTriggerFilter(a *Automation, event *events.Event, bound map[string]any) (bool, error) {
	if a == nil || a.Trigger == nil || a.Trigger.Filter == "" {
		return true, nil
	}

	evaluator := NewEvaluator()
	// An event trigger fires from the bus, not from a request --
	// there is provably no caller, so the actor envelope denies
	// (memql#2801). Without it `@filter(actor.isClusterOwner !=
	// false)` read TRUE off the unbound path text.
	bindNoCallerActorEnvelope(evaluator)
	// Shared envelope builder so @filter sees the same event shape
	// as step bodies (incl. event.actor / event.timestamp, G4).
	eventMap := buildEventEnvelope(event, "", "")
	evaluator.SetCustom("event", eventMap)
	// The @filter evaluates with the validated `args` binding
	// available (ADR Decision 2) alongside the existing event root;
	// validation has already run by the time we get here.
	if bound != nil {
		evaluator.SetCustom("args", bound)
	}

	// The filter is a lambda over the triggering ROW (`@filter(row =>
	// row.status == "archived")`), parsed at load -- or, for an automation
	// built in Go, before its first fire (ensurePrepared); the rest of the
	// scope is the state seeded above. A filter that does not parse decides
	// nothing: the fire is refused with the parse error.
	if err := ensurePrepared(a); err != nil {
		return false, err
	}
	if lam := a.Trigger.FilterLambda; lam != nil {
		return evaluateTriggerFilterV1(lam, event, evaluator)
	}
	return false, fmt.Errorf("automation %q: its trigger filter was never prepared (automations.PrepareExpressions)", a.Name)
}

func (s *Scheduler) executeAutomation(automation *Automation, triggeredBy string, event *events.Event) {
	ctx := context.Background()

	var execution *AutomationExecution
	var err error

	// Choose executor based on trigger type:
	// - Event-triggered: use eventExecutor (with dedup for idempotency)
	// - Scheduled/manual: use scheduleExecutor (no dedup)
	if event != nil {
		execution, err = s.eventExecutor.ExecuteWithEvent(ctx, automation, triggeredBy, event)
	} else {
		execution, err = s.scheduleExecutor.Execute(ctx, automation, triggeredBy)
	}

	if err != nil {
		s.logError("automation execution failed",
			"automation", automation.Name,
			"executionId", execution.ID,
			"triggeredBy", triggeredBy,
			"error", err,
		)
		return
	}

	logArgs := []any{
		"automation", automation.Name,
		"executionId", execution.ID,
		"status", execution.Status,
		"duration", formatDurationMs(execution.Duration),
		"stepCount", len(execution.Steps),
	}
	if execution.InitialChainHead != "" {
		logArgs = append(logArgs, "initialChainHead", execution.InitialChainHead[:16]+"...")
	}
	if execution.ChainHead != "" {
		logArgs = append(logArgs, "chainHead", execution.ChainHead[:16]+"...")
	}
	// 2026-10-11 idle-instance log volume (71,105 duplicate-prevented warnings in six hours, about a million log lines a day in total): a completed or skipped run is Debug; every other status stays Info.
	if completionLogsAtDebug(execution.Status) {
		s.logDebug("automation execution completed", logArgs...)
	} else {
		s.logInfo("automation execution completed", logArgs...)
	}
}

// completionLogsAtDebug reports whether the completion line of a run that ended
// with status is Debug. Completed is the normal outcome. Skipped is a refusal the
// executor made by design (a duplicate, a mode, budget, args or precondition
// refusal). Every other status, failures and cancellations included, stays Info.
func completionLogsAtDebug(status string) bool {
	return status == "completed" || status == "skipped"
}

// Logging helpers - component is already set by common.NewLogger

func (s *Scheduler) logDebug(msg string, args ...any) {
	if s.logger != nil {
		s.logger.Debug(msg, args...)
	}
}

func (s *Scheduler) logInfo(msg string, args ...any) {
	if s.logger != nil {
		s.logger.Info(msg, args...)
	}
}

func (s *Scheduler) logWarn(msg string, args ...any) {
	if s.logger != nil {
		s.logger.Warn(msg, args...)
	}
}

func (s *Scheduler) logError(msg string, args ...any) {
	if s.logger != nil {
		s.logger.Error(msg, args...)
	}
}

// formatDurationMs returns a human-readable duration string in milliseconds.
// Examples: "1.23ms", "456.78ms"
func formatDurationMs(d time.Duration) string {
	ms := float64(d.Nanoseconds()) / float64(time.Millisecond)
	return fmt.Sprintf("%.3fms", ms)
}

// ResolveAutomation returns only the deployed definition used for invocation.
func (s *Scheduler) ResolveAutomation(_ context.Context, name string) (*Automation, error) {
	a := s.LookupAutomation(name)
	if a == nil {
		return nil, fmt.Errorf("automation %q not found", name)
	}
	return a, nil
}

func (s *Scheduler) EnterAutomationInvocation(ctx context.Context, _ string) (context.Context, error) {
	return ctx, nil
}
