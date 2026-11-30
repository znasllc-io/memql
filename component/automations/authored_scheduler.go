package automations

// authored_scheduler.go -- the per-owner scheduler for ACTIVATED authored
// automations (epic memql#954, issue #959, increment 2).
//
// Core automations are loaded once at engine Init and driven by the core
// Scheduler (scheduler.go). Authored automations are different: they are
// registered at RUNTIME when a bundle activates (#955 lifecycle -> active),
// owner-scoped, and must run under the AUTHOR's authz envelope -- never the
// system actor the core scheduler injects. So they get their OWN scheduler,
// running ALONGSIDE the core one, sharing the same event bus + cron primitives
// but with a distinct subscription set and a distinct actor.
//
// Lifecycle, mirroring the core scheduler's event/cron split:
//   - Activate(construct): compile the automation source, then subscribe it to
//     its event topic (event-triggered) or add a cron entry (scheduled). The
//     run executes under an AccessContext stamped with the author's userId and
//     a non-privileged role -- per-row authz then enforces, so an authored
//     automation can only touch what its author could (NO escalation). The
//     row an event carries is bound into its arguments before the run, so it
//     reaches the automation only through the trigger gate (subscribeEvent).
//   - Deactivate(owner, name): tear down the subscription / cron entry.
//
// The actual step execution is delegated to a RunAutomationFunc the app wires
// to the existing Executor; the authored scheduler owns subscription
// management + the author-envelope construction, not step mechanics.

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/robfig/cron/v3"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/events"
	"github.com/znasllc-io/memql/component/memql"
)

// RunAutomationFunc executes one compiled authored automation under the
// already-author-scoped ctx, with the triggering event (nil for a scheduled
// firing). The app wires this to the live Executor; tests supply a recorder.
// It returns an error so the per-automation circuit breaker (increment 3) can
// observe faults.
type RunAutomationFunc func(ctx context.Context, automation *Automation, triggeringEvent *events.Event) error

// AuthoredSchedulerOptions configures the authored scheduler.
type AuthoredSchedulerOptions struct {
	BeforeWriteEngine   *memql.MemQLEngine
	BeforeWriteRegistry StepExecutorRegistry
	Logger              *slog.Logger
	Loader              *Loader
	EventBus            *events.Bus
	// Run executes a compiled authored automation. Required.
	Run RunAutomationFunc
	// Breaker, when set, fault-isolates each authored automation: a run that
	// errors increments that automation's breaker, and on trip the scheduler
	// auto-pauses ONLY that automation (the others, and core, keep running).
	// nil = no breaker (every run fires regardless of prior faults). The app
	// wires a breaker whose onTrip pauses the automation on every replica;
	// tests supply their own.
	Breaker *AuthoredBreaker
	// OwnerGate, when set, leader-gates owner-scoped SCHEDULED authored
	// automations in a cluster: a cron firing for owner O runs only on the
	// node OwnerGate(O) returns true for, so it fires once cluster-wide rather
	// than once per replica whose cron ticked. EVENT triggers never consult it:
	// they fire on the node where their event happened (fireOnEvent). nil =
	// ungated (every node runs every owner's schedules -- the single-node /
	// dev default). Typically AuthoredOwnerGate.OwnsOwner.
	OwnerGate func(ownerUserId string) bool
	// GlobalGate, when set, is the cluster-wide GLOBAL KILL SWITCH for authored
	// automations (epic memql#954, issue #961): it returns false when the
	// v1:identity:clusterSettings.authoredAutomationsEnabled flag is off, and the
	// scheduler then suppresses EVERY firing for EVERY owner -- the governance
	// hard stop. Checked before owner-gating + the breaker so a globally-halted
	// cluster runs nothing. nil = always enabled (no global switch wired).
	GlobalGate func() bool
	// TriggerGate, when set, is asked before an event's fields are bound into
	// an authored automation's arguments, with the construct's owner and
	// bundle id and the event. False means the event is not this automation's
	// to see: nothing is bound, nothing runs and the breaker is not told
	// (subscribeEvent says why it is asked first). nil = ungated, which is
	// every existing test and tool. A node wires AuthoredTriggerGate over its
	// engine (client approval, Task B7).
	TriggerGate func(ownerUserId, bundleId string, event *events.Event) bool
}

// authoredEntry is one live authored automation's subscription bookkeeping:
// the compiled automation, the owner it runs as, and the teardown handle
// (event unsubscribe or cron entry id) so Deactivate can remove exactly it.
type authoredEntry struct {
	owner      string
	automation *Automation
	unsub      func()       // event-triggered teardown; nil for scheduled
	cronEntry  cron.EntryID // scheduled teardown; 0 for event-triggered
	scheduled  bool
}

// AuthoredScheduler subscribes activated authored automations to their
// triggers and runs them under the author's authz envelope. It is thread-safe
// and mutable after startup (activations arrive at runtime).
type AuthoredScheduler struct {
	beforeWriteEngine   *memql.MemQLEngine
	beforeWriteRegistry StepExecutorRegistry
	logger              *slog.Logger
	loader              *Loader
	eventBus            *events.Bus
	run                 RunAutomationFunc
	breaker             *AuthoredBreaker
	ownerGate           func(ownerUserId string) bool
	globalGate          func() bool
	triggerGate         func(ownerUserId, bundleId string, event *events.Event) bool

	activationMu sync.Mutex // Serialize graph check and subscription installation.
	mu           sync.Mutex
	cron         *cron.Cron
	entries      map[string]*authoredEntry // keyed by authoredEntryKey(owner, name)

	// shipped caches the tree's automations the static loop check judges a
	// candidate beside (loop_check.go), loaded on the first activation.
	shippedMu     sync.Mutex
	shipped       []*Automation
	shippedLoaded bool
}

// NewAuthoredScheduler builds the authored scheduler. Loader, EventBus and Run
// are required. A nil logger is tolerated.
func NewAuthoredScheduler(opts AuthoredSchedulerOptions) (*AuthoredScheduler, error) {
	if opts.Loader == nil {
		return nil, fmt.Errorf("authored scheduler: loader is required")
	}
	if opts.EventBus == nil {
		return nil, fmt.Errorf("authored scheduler: event bus is required")
	}
	if opts.Run == nil {
		return nil, fmt.Errorf("authored scheduler: run func is required")
	}
	logger := opts.Logger
	if logger == nil {
		logger = NewLogger()
	}
	c := cron.New(cron.WithSeconds())
	c.Start()
	return &AuthoredScheduler{
		beforeWriteEngine: opts.BeforeWriteEngine, beforeWriteRegistry: opts.BeforeWriteRegistry,
		logger:     logger,
		loader:     opts.Loader,
		eventBus:   opts.EventBus,
		run:        opts.Run,
		breaker:    opts.Breaker,
		ownerGate:  opts.OwnerGate,
		globalGate: opts.GlobalGate,
		cron:       c,
		entries:    make(map[string]*authoredEntry),

		triggerGate: opts.TriggerGate,
	}, nil
}

// SetGlobalGate installs (or replaces) the cluster-wide global kill switch
// after construction -- the app wires it once the engine is live so the gate
// can read v1:identity:clusterSettings.authoredAutomationsEnabled. Safe to call
// against a running scheduler.
func (s *AuthoredScheduler) SetGlobalGate(gate func() bool) {
	s.mu.Lock()
	s.globalGate = gate
	s.mu.Unlock()
}

// SetOwnerGate installs (or replaces) the cluster owner gate after
// construction. The app wires it during the cluster phase once the peer mesh is
// available so an owner's SCHEDULED authored automations fire on exactly one
// node cluster-wide. nil restores the single-node default (this node owns every
// owner). Safe to call against a running scheduler.
func (s *AuthoredScheduler) SetOwnerGate(gate func(ownerUserId string) bool) {
	s.mu.Lock()
	s.ownerGate = gate
	s.mu.Unlock()
}

// authoredEntryKey scopes a live entry by owner + automation name so two
// owners' identically-named authored automations never collide.
func authoredEntryKey(owner, name string) string {
	return owner + "\x00" + name
}

// Activate compiles the authored construct's automation source and wires its
// trigger (event subscription or cron entry). The construct MUST be an
// `automation` kind carrying its `.memql` source on construct.Source; its
// ownerUserId is the authz envelope the runs execute under. Re-activating the
// same (owner, name) replaces the prior subscription in place (a version bump);
// an Activate that is refused leaves the prior subscription wired.
func (s *AuthoredScheduler) Activate(construct *memql.AuthoredConstruct) error {
	s.activationMu.Lock()
	defer s.activationMu.Unlock()
	if construct == nil {
		return fmt.Errorf("authored scheduler: construct is nil")
	}
	if construct.Kind != "automation" {
		return fmt.Errorf("authored scheduler: construct %q is kind %q, only automation is schedulable", construct.Name, construct.Kind)
	}
	if construct.OwnerUserId == "" {
		return fmt.Errorf("authored scheduler: construct %q has no ownerUserId", construct.Name)
	}

	origin := fmt.Sprintf("authored:%s:%s", construct.OwnerUserId, construct.Name)
	automation, err := s.loader.CompileSource(construct.Source, origin)
	if err != nil {
		return fmt.Errorf("authored scheduler: compile %s: %w", origin, err)
	}
	automation.Origin = origin
	if automation.ScheduleNode != "" || automation.ScheduleLease != "" {
		return fmt.Errorf("authored scheduler: node and lease placement belong to an installed DSL bundle; user automations use owner-scoped scheduling")
	}
	if automation.Name != construct.Name {
		return fmt.Errorf("authored scheduler: construct name %q does not match automation name %q in source", construct.Name, automation.Name)
	}
	// An authored automation that closes a cycle no @loop covers is refused
	// here, as the load refuses one in the tree (memql#5381).
	if err := s.refuseCandidateCycle(automation, origin); err != nil {
		return err
	}

	if err := s.validateBeforeWriteFields(automation); err != nil {
		return err
	}
	// Everything that can refuse this activation is checked BEFORE the prior
	// entry is torn down, so a refused Activate leaves whatever was wired
	// under the name wired. The arming code relies on it (memql#6022): it
	// registers a newer version over the one a node holds, and keeps the held
	// one when the newer one is refused here.
	switch {
	case automation.BeforeWrite != nil:
		if s.beforeWriteEngine == nil {
			return fmt.Errorf("authored scheduler: before-write engine is not wired")
		}
	case automation.IsEventTriggered():
	case automation.IsScheduled():
		if _, err := automationCronParser.Parse(automation.Schedule); err != nil {
			return fmt.Errorf("authored scheduler: schedule %s: %w", origin, err)
		}
	default:
		return fmt.Errorf("authored scheduler: automation %q has neither an event trigger nor a schedule", construct.Name)
	}

	// Replace any prior subscription for this (owner, name) before re-wiring.
	s.Deactivate(construct.OwnerUserId, construct.Name)

	// A (re-)activation is a fresh start: clear any tripped breaker so a
	// just-edited automation runs again instead of staying fault-paused.
	if s.breaker != nil {
		s.breaker.Reset(construct.OwnerUserId, construct.Name)
	}

	entry := &authoredEntry{owner: construct.OwnerUserId, automation: automation}
	run := armedRun{owner: construct.OwnerUserId, bundleId: construct.BundleId, version: construct.Version}

	switch {
	case automation.BeforeWrite != nil:
		entry.unsub = s.subscribeBeforeWrite(run, automation)
	case automation.IsEventTriggered():
		entry.unsub = s.subscribeEvent(run, automation)
	default: // scheduled: the switch above admitted nothing else
		id, err := s.scheduleCron(run, automation)
		if err != nil {
			// Unreachable: the spec parsed above with the cron's own parser.
			return fmt.Errorf("authored scheduler: schedule %s: %w", origin, err)
		}
		entry.cronEntry = id
		entry.scheduled = true
	}

	s.mu.Lock()
	s.entries[authoredEntryKey(construct.OwnerUserId, construct.Name)] = entry
	s.mu.Unlock()

	if s.logger != nil {
		s.logger.Info("authored automation activated",
			"owner", construct.OwnerUserId, "automation", construct.Name,
			"scheduled", entry.scheduled, "version", construct.Version)
	}
	return nil
}

// Deactivate tears down a live authored automation's trigger (event
// unsubscribe or cron-entry removal). A no-op when nothing is registered for
// (owner, name), so it doubles as the idempotent pre-step of Activate.
func (s *AuthoredScheduler) Deactivate(owner, name string) {
	s.mu.Lock()
	key := authoredEntryKey(owner, name)
	entry, ok := s.entries[key]
	if ok {
		delete(s.entries, key)
	}
	s.mu.Unlock()
	if !ok {
		return
	}
	if entry.unsub != nil {
		entry.unsub()
	}
	if entry.scheduled {
		s.cron.Remove(entry.cronEntry)
	}
	if s.logger != nil {
		s.logger.Info("authored automation deactivated", "owner", owner, "automation", name)
	}
}

// ActiveCount returns how many authored automations are currently wired.
func (s *AuthoredScheduler) ActiveCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries)
}

// IsActive reports whether (owner, name) is currently wired.
func (s *AuthoredScheduler) IsActive(owner, name string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	_, ok := s.entries[authoredEntryKey(owner, name)]
	return ok
}

// Stop tears down every subscription + the cron scheduler. After Stop the
// scheduler is unusable.
func (s *AuthoredScheduler) Stop() {
	s.mu.Lock()
	entries := s.entries
	s.entries = make(map[string]*authoredEntry)
	s.mu.Unlock()
	for _, e := range entries {
		if e.unsub != nil {
			e.unsub()
		}
	}
	ctx := s.cron.Stop()
	<-ctx.Done()
}

// subscribeEvent wires an event-triggered authored automation. The handler
// runs under the author's authz envelope.
//
// AN EVENT FIRES ON THE NODE WHERE IT HAPPENED, and only there (memql#6022,
// F2). Trigger events for arbitrary concepts are not forwarded between nodes
// -- forwarding is default-deny -- so the node a write landed on is the only
// node guaranteed to hear its event, and the firing has to run there. The
// owner gate used to decide this too, and it named one node per owner: a rule
// fired only when its write happened to land on that node, which in the
// two-replica cluster was about half of them. A concept the mesh DOES
// broadcast reaches every node, and each node fires for its own writes; the
// forwarded copies are the same events their origin already fired for, so
// they are ignored here, before any work. The runner claims each event run
// across replicas as well (authored_runner.go), so an event observed as local
// on two nodes still runs once.
//
// THE @filter DECIDES WHETHER THE EVENT FIRES THE AUTOMATION AT ALL, and it
// is asked here exactly as the core scheduler's subscriber asks it: the args
// contract is bound first, then the filter -- a `row => ...` lambda --
// through the one evaluateTriggerFilter. This subscriber
// used to run every event matching the trigger pattern with the filter
// unread, so an email rule's "only when" condition changed nothing: a rule
// for the users at one domain mailed on every user change.
//
// THE TRIGGER GATE IS ASKED BEFORE EITHER (client approval, Task B7). Binding
// hands the automation the triggering row's fields, and so does the filter,
// which reads them, before anything runs under the author: a person outside a
// client account would be handed that client's rows by their own automation,
// although their reads of the same rows are refused. So the gate decides first
// whether the event is this automation's to see at all, and a refused event
// binds nothing and runs nothing. It returns with one Debug line, because a
// Warn per event would drown the log, and the breaker is not told, because
// nothing ran. A forwarded copy never reaches it (its origin decides the event
// it copied), and a scheduled firing has no row to ask about. A before-write
// automation is not asked either: it applies only to its author's own writes
// (subscribeBeforeWrite), which the client boundary's write rules judge.
func (s *AuthoredScheduler) subscribeEvent(run armedRun, automation *Automation) func() {
	owner := run.owner
	a := automation
	pattern := automation.Trigger.Event
	return s.eventBus.Subscribe(pattern, func(event events.Event) {
		if event.IsRemote() {
			return
		}
		ev := event
		if s.triggerGate != nil && !s.triggerGate(owner, run.bundleId, &ev) {
			if s.logger != nil {
				s.logger.Debug("authored automation not handed an event its owner may not read",
					"owner", owner, "automation", a.Name, "topic", ev.Topic)
			}
			return
		}
		bound, _, argErr := bindEventArgs(a, &ev)
		if argErr != nil {
			refuseFireForArgs(s.logger, a.Name, ev.Topic, argErr)
			return
		}
		if a.Trigger.Filter != "" {
			shouldRun, err := evaluateTriggerFilter(a, &ev, bound)
			if err != nil {
				if s.logger != nil {
					s.logger.Warn("authored automation trigger filter evaluation failed",
						"owner", owner, "automation", a.Name, "filter", a.Trigger.Filter, "error", err)
				}
				return
			}
			if !shouldRun {
				return
			}
		}
		s.fireOnEvent(run, a, &ev)
	}, events.WithSubscriberName("authored:"+owner+":"+a.Name))
}

// AuthoredTriggerJudge is the question the node's trigger gate asks about the
// row an event carries: memql.MemQLEngine.AuthoredTriggerAllowed, which says
// what it answers and why.
type AuthoredTriggerJudge interface {
	AuthoredTriggerAllowed(ctx context.Context, owner, bundleID, concept, rowID string, payload map[string]any) bool
}

// authoredTriggerGateTimeout bounds the reads one gate decision may make. The
// gate runs on the event's delivery to this automation, so a read that hung
// would hold that delivery, and the answer is false when it runs out (a read
// that failed). It is the bound the kill switch's read has
// (app/engine_authored.go, authoredAutomationsEnabledFlag).
const authoredTriggerGateTimeout = 5 * time.Second

// AuthoredTriggerGate is the TriggerGate a node wires (app/engine_authored.go):
// it asks judge about the row a graph event carries, on a context of its own.
//
//   - The concept comes off the TOPIC (events.ConceptFromGraphNodeTopic), not
//     the payload's `concept` key: a graph event's payload is the row's fields
//     flattened over the event's own, so a row with a field of that name would
//     answer for it (contextWithTriggerAccount in executor.go reads it the same
//     way, for the same reason). A topic that names no concept is no row's,
//     and passes without a question.
//   - The row's id is the event's `id`, else its `nodeId`.
//   - The row's payload is the copy a write nests under `payload`, else the
//     event's own fields (an event built by hand).
func AuthoredTriggerGate(judge AuthoredTriggerJudge) func(ownerUserId, bundleId string, event *events.Event) bool {
	return func(ownerUserId, bundleId string, event *events.Event) bool {
		if event == nil {
			return true
		}
		concept, ok := events.ConceptFromGraphNodeTopic(event.Topic)
		if !ok {
			return true
		}
		id, _ := event.Payload["id"].(string)
		if strings.TrimSpace(id) == "" {
			id, _ = event.Payload["nodeId"].(string)
		}
		payload := event.Payload
		if nested, isMap := event.Payload["payload"].(map[string]any); isMap && nested != nil {
			payload = nested
		}
		ctx, cancel := context.WithTimeout(context.Background(), authoredTriggerGateTimeout)
		defer cancel()
		return judge.AuthoredTriggerAllowed(ctx, ownerUserId, bundleId, concept, id, payload)
	}
}

// scheduleCron wires a scheduled authored automation.
func (s *AuthoredScheduler) scheduleCron(run armedRun, automation *Automation) (cron.EntryID, error) {
	a := automation
	return s.cron.AddFunc(automation.Schedule, func() {
		s.fireOnSchedule(run, a)
	})
}

// armedRun is what a firing knows of the construct it was armed from: the
// owner it runs as, and the bundle and version, which a failure is recorded
// against so a breaker trip names the version that failed (memql#6022).
type armedRun struct {
	owner    string
	bundleId string
	version  int
}

// subject is the breaker subject for a run of automation.
func (r armedRun) subject(automation string) BreakerSubject {
	return BreakerSubject{Owner: r.owner, Automation: automation, BundleId: r.bundleId, Version: r.version}
}

// fireOnEvent runs one event-triggered firing on THIS node, the node the event
// happened on (subscribeEvent says why). The owner gate is not consulted:
// nothing forwards the event to the owner's node, so a gate that said no here
// would mean the firing never ran anywhere.
func (s *AuthoredScheduler) fireOnEvent(run armedRun, automation *Automation, event *events.Event) {
	if s.globallyHalted(run.owner, automation) {
		return
	}
	s.runUnderAuthor(run, automation, event)
}

// fireOnSchedule runs one cron firing on the node that owns the owner's
// scheduled automations. A cron entry ticks on EVERY node that armed it, so
// without the owner gate a schedule would run once per replica (the cluster
// leader gate, #561, owner-scoped). Checked BEFORE the breaker so a non-owning
// node neither runs nor records faults for an owner it does not own. nil gate
// = ungated (single-node / dev).
func (s *AuthoredScheduler) fireOnSchedule(run armedRun, automation *Automation) {
	if s.globallyHalted(run.owner, automation) {
		return
	}
	s.mu.Lock()
	ownerGate := s.ownerGate
	s.mu.Unlock()
	if ownerGate != nil && !ownerGate(run.owner) {
		return
	}
	s.runUnderAuthor(run, automation, nil)
}

// globallyHalted is the GLOBAL KILL SWITCH (#961): a cluster-wide hard stop.
// When the global gate reports the authored runtime disabled, NO authored
// automation fires for ANY owner -- checked first on every firing, so a halted
// cluster does no owner-gating, breaker work, or run. The flag lives on
// v1:identity:clusterSettings.authoredAutomationsEnabled and is read live, so
// flipping it halts (or resumes) every node without a restart.
func (s *AuthoredScheduler) globallyHalted(owner string, automation *Automation) bool {
	s.mu.Lock()
	gate := s.globalGate
	s.mu.Unlock()
	if gate == nil || gate() {
		return false
	}
	if s.logger != nil {
		s.logger.Debug("authored automation suppressed by global kill switch",
			"owner", owner, "automation", automation.Name)
	}
	return true
}

// runUnderAuthor executes one authored automation firing -- one the caller has
// already decided runs on this node -- under the AUTHOR's authz envelope: a ctx
// carrying an AccessContext + claims stamped with the author's userId and a
// non-privileged WRITER role. This is the no-escalation guarantee -- the
// authored automation runs as its author, so the same per-row authz that gates
// the author's interactive calls gates this run. It can never act as a cluster
// owner or the system actor.
func (s *AuthoredScheduler) runUnderAuthor(run armedRun, automation *Automation, event *events.Event) {
	owner := run.owner
	// Circuit breaker gate: a tripped automation is suppressed (belt-and-
	// suspenders -- the trip already paused its subscription, but a late
	// in-flight firing might still reach here).
	if s.breaker != nil && !s.breaker.Allow(owner, automation.Name) {
		return
	}

	ctx := AuthorContext(context.Background(), owner)
	err := s.run(ctx, automation, event)

	if s.breaker == nil {
		if err != nil && s.logger != nil {
			s.logger.Error("authored automation run failed",
				"owner", owner, "automation", automation.Name, "error", err)
		}
		return
	}

	if err == nil {
		s.breaker.RecordSuccess(owner, automation.Name)
		return
	}

	// A faulting run increments only THIS automation's breaker. On the
	// tripping call the breaker's onTrip fires (the app pauses + surfaces it);
	// other owners' automations and the same owner's other automations are
	// untouched -- fault isolation, no cascade.
	tripped := s.breaker.RecordFailure(run.subject(automation.Name), err.Error())
	if s.logger != nil {
		if tripped {
			s.logger.Warn("authored automation breaker tripped -- auto-pausing",
				"owner", owner, "automation", automation.Name, "error", err)
		} else {
			s.logger.Error("authored automation run failed",
				"owner", owner, "automation", automation.Name, "error", err)
		}
	}
}

// AuthorContext returns a ctx carrying the AUTHOR's authz envelope: an
// AccessContext + JWT-style claims stamped with the author's userId and a
// non-privileged writer role. Per-row authz reads this to confine the run to
// what the author may touch. Exported so the app's RunAutomationFunc wiring and
// tests can build the same envelope.
//
// Deliberately NOT the system actor (role:system) the core scheduler injects:
// authored automations must not get the engine-wide system bypass.
func AuthorContext(ctx context.Context, ownerUserId string) context.Context {
	claims := map[string]any{
		"sub":   ownerUserId,
		"email": ownerUserId,
		"role":  string(auth.RoleWriter),
	}
	ctx = auth.ContextWithClaims(ctx, claims)
	ctx = auth.ContextWithToken(ctx, auth.BuildTokenInfo(claims))
	return auth.ContextWithAccess(ctx, &auth.AccessContext{
		UserId: ownerUserId,
		Role:   auth.RoleWriter,
		// This role is a stand-in, not the author's current organization
		// authority. The receiving engine must resolve the real principal,
		// including revocations, just as it does for campaign workers.
		Unranked:    true,
		RoleStandIn: true,
	})
}
