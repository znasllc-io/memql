// Package automations provides an automation engine for MemQL.
// Automations support multi-step processes with conditional branching, iteration,
// parallel execution, and data flow between steps.
package automations

import (
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/znasllc-io/memql/component/language/ast"
	"github.com/znasllc-io/memql/core/common"
	"github.com/znasllc-io/memql/core/env"
	"github.com/znasllc-io/memql/core/id"
	"github.com/znasllc-io/memql/core/logger"
	memqldsl "github.com/znasllc-io/memql/dsl"
)

// ComponentName identifies this package in logs and environment variable lookups.
const ComponentName = common.ComponentName("automations")

// NewLogger creates a logger for the automations component using common.NewLogger.
// This ensures proper color support and component-level enable/disable via environment variables.
func NewLogger() *slog.Logger {
	return logger.New(ComponentName, os.Stdout, resolveLoggerLevel())
}

// resolveLoggerLevel reads the log level from environment variables.
func resolveLoggerLevel() slog.Level {
	reader := env.NewEnvReader("AUTOMATIONS")
	for _, key := range loggerLevelKeys() {
		if value, ok := reader.String(key); ok {
			if strings.TrimSpace(value) == "" {
				continue
			}
			var level slog.Level
			if err := level.UnmarshalText([]byte(strings.ToLower(value))); err == nil {
				return level
			}
		}
	}
	return slog.LevelInfo
}

func loggerLevelKeys() []string {
	return []string{
		"CAPABILITIES_LOGGING_LOG_LEVEL",
		"LOGGER_LEVEL",
		"LOG_LEVEL",
	}
}

// Automation represents a complete automation definition.
type Automation struct {
	BeforeWrite *BeforeWriteConfig `json:"beforeWrite,omitempty"`
	// Trusted reports that this automation's SOURCE came from the registered
	// DSL tree rather than from a caller (memql#2800).
	//
	// It gates whether the automation's steps may reach @serverOnly
	// constructs. That trust is a property of WHERE THE BODY CAME FROM, not
	// of the dispatch call: an earlier fix stamped internal origin
	// unconditionally in executeStep, reasoning that "executeStep is
	// reachable only from automation execution". True, and not sufficient --
	// automation execution includes automations whose body the CALLER
	// SUPPLIED. RunBundleDryRun compiles submitted source and drives the real
	// Executor, so UTCP run_inline_automation and the planner's LLM-emitted
	// bundle could each wrap a @serverOnly read in a step and have it run
	// with internal origin.
	//
	// FALSE IS THE ZERO VALUE, deliberately: an automation built by any path
	// that has not explicitly declared its source trusted is treated as
	// caller-supplied. Only the unified tree loader sets it.
	Trusted bool `json:"-"`

	// Source is the layer of the DSL tree the loader read this automation from
	// (dsl.SourceOf): the engine's own tree, a compiled pack, or a runtime
	// domain -- which is what a package staged through Deployables is. Set by
	// the tree loader from the tree that served the file, never from the
	// automation's source, and copied by Snapshot.
	//
	// It decides one thing: only SourceEngine is granted the cluster's
	// maintenance principal (maintenanceOrigin, executor.go). The zero value is
	// SourceUnknown, so an automation built by any other path -- compiled from
	// a caller's source, built in Go, decoded from JSON -- is not the engine's.
	Source memqldsl.Source `json:"-"`

	// Name is the unique identifier for this automation (camelCase).
	Name string `json:"name"`

	// Description provides human-readable context for the automation.
	Description string `json:"description,omitempty"`

	// Schedule is an optional cron expression for scheduled execution.
	// If omitted, the automation must be triggered manually or by events.
	Schedule      string `json:"schedule,omitempty"`
	ScheduleNode  string `json:"scheduleNode,omitempty"`
	ScheduleLease string `json:"scheduleLease,omitempty"`

	// Trigger defines event-based triggers for this automation.
	// When an event matching the pattern is published, this automation runs.
	Trigger *TriggerConfig `json:"trigger,omitempty"`

	// Preconditions are first-class deterministic checks (Epic 4 /
	// memql#2139) evaluated -- in order -- at the START of the run, after the
	// trigger fires but BEFORE any statement runs. Each precondition is a
	// boolean expression over the same deterministic evaluator that decides a
	// statement's condition and a trigger filter (no LLM). A precondition
	// that evaluates false is a MISS: it aborts the run cleanly (no
	// statement runs) and emits the structured
	// healing.precondition.missed signal the self-healing repair loop
	// (E4.4) subscribes to. A miss is BOTH the clean repair trigger and
	// the cross-machine portability mechanism -- a literal asserted by a
	// precondition that does not hold on this machine is a precondition
	// that misses here.
	Preconditions []*Precondition `json:"preconditions,omitempty"`

	// Steps are the ordered list of operations to execute.
	Steps []*Step `json:"steps"`

	// Args is the automation's declared input contract -- the `args { }`
	// block (event-payload-binding ADR Decision 1, memql#2363). When
	// non-nil, the trigger/invoke-by-reference path binds event.payload into
	// these fields and validates them (fire-time validation, Decision 2)
	// BEFORE any step runs; the validated map is exposed to the evaluator as
	// `args`. Nil = untyped event.payload access (backward compatible with
	// every automation that has not yet declared a contract).
	Args *ArgsSchema `json:"args,omitempty"`

	// Enabled controls whether this automation is active. Defaults to true.
	Enabled *bool `json:"enabled,omitempty"`

	// UTCPPromoted is true when the automation carries @utcp: it is promoted into
	// its own first-class UTCP tool rather than only being reachable through the
	// generic run_automation dispatcher (epic memql#1529 Phase 4 #1534).
	UTCPPromoted bool `json:"utcpPromoted,omitempty"`

	// Template is true when the automation carries @template: it is invoked
	// by a v1:work:run that named it, and is never fired by the graph
	// (memql#5048).
	//
	// It is the THIRD way an automation can be reachable. validateTriggerWiring
	// refuses an automation with no event trigger and no schedule, because one
	// that silently never runs is indistinguishable from one that works until
	// the day you need it -- and that reasoning is unchanged. A template is
	// reachable; it is just reachable by being NAMED rather than by being
	// subscribed. The same gate therefore refuses a template that ALSO carries
	// a trigger, so the two classes cannot blur into one.
	Template bool `json:"template,omitempty"`

	// JournalRequired stops execution when an intent, receipt or run write
	// cannot be confirmed. It does not promise exactly-once external effects.
	JournalRequired bool `json:"journalRequired,omitempty"`
	// JournalOnWrite holds a background event journal until a graph write,
	// failure or human wait. Successful no-ops create no work rows.
	JournalOnWrite bool `json:"journalOnWrite,omitempty"`

	// UsesDeployerFleet runs each `builtin ai` call on the fleet of the person who
	// staged this automation's package's DSL (component/memql/deployer_fleet.go).
	UsesDeployerFleet bool `json:"usesDeployerFleet,omitempty"`
	// Domain is the DSL domain this automation was loaded from, read from its path
	// at load and never from its source. Not part of the definition's fingerprint.
	Domain string `json:"-"`

	// Loop is @loop(maxDepth=N, until=row => P): this automation closes a
	// deliberate cycle the load would otherwise refuse, and bounds it (D18,
	// epic memql#5380). Nil when the annotation is absent.
	Loop *LoopConfig `json:"loop,omitempty"`

	// Mode is @mode(<kind>[, max=N]): how concurrent fires of this
	// automation behave in one process (D19). Nil runs every fire in
	// parallel, unbounded -- the behaviour before the annotation existed.
	Mode *ModeConfig `json:"mode,omitempty"`

	// Reads are the payload fields the dedup key keeps for this automation
	// (loop_reads.go): the fields it can read, when everything it reaches
	// reads nothing else. Nil keeps the whole payload but its version clock.
	Reads []string `json:"-"`

	// JournalTriggerReads are the payload keys an event firing of this
	// automation records on its run's triggerEvent (journal_trigger.go): what
	// its statements and the readers of a recorded trigger can read. Nil
	// records the whole payload, which is also the answer for an automation
	// built in Go rather than loaded.
	JournalTriggerReads []string `json:"-"`

	// Origin tracks where this automation was loaded from (file path).
	Origin string `json:"-"`

	// exprsPrepared records that PrepareExpressions parsed this automation's
	// expressions. The executor prepares one that was built in Go before its
	// first run (ensurePrepared).
	exprsPrepared bool
}

// TriggerConfig defines event-based triggers for an automation.
type TriggerConfig struct {
	// Event is the topic pattern to subscribe to.
	// Supports glob patterns: "graph.node.*", "automation.#", etc.
	Event string `json:"event"`

	// Filter is an optional condition that must be true for the trigger to
	// fire: a one-parameter lambda over the triggering row.
	// Example: `row => row.status == "completed"`
	Filter string `json:"filter,omitempty"`

	// FilterLambda is Filter parsed once (PrepareExpressions): the
	// `row => <condition>` lambda whose parameter binds the triggering row.
	FilterLambda *ast.LambdaExpr `json:"-"`
}

// LoopConfig is @loop(maxDepth=N, until=row => P) (D18; D-H of the loop
// protection plan). The automation closes a deliberate cycle, stops when P
// holds on its triggering row -- which its @filter must say, by holding P's
// negation -- and runs at most MaxDepth times in one causal chain.
type LoopConfig struct {
	MaxDepth    int             `json:"maxDepth"`
	Until       string          `json:"until"`
	UntilLambda *ast.LambdaExpr `json:"-"`
}

// ModeConfig is @mode(<kind>[, max=N]) (D19; D-G of the loop protection
// plan). Max applies to queued (the most fires that may wait) and parallel
// (the most runs at once); 0 takes the default.
type ModeConfig struct {
	Kind string `json:"kind"`
	Max  int    `json:"max,omitempty"`
}

// The four modes.
const (
	ModeSingle   = "single"
	ModeQueued   = "queued"
	ModeRestart  = "restart"
	ModeParallel = "parallel"
)

// ArgsSchema is an automation's declared input contract -- the `args { }`
// block lowered by the compiler (event-payload-binding ADR Decision 1). It
// mirrors the field grammar logic/query already use.
type ArgsSchema struct {
	// Fields declares the expected input fields and their types.
	Fields []*ArgsField `json:"fields,omitempty"`

	// AdditionalProperties controls whether payload keys the schema does not
	// declare are rejected. nil (the default) is tolerant-reader: unknown
	// payload fields are simply not bound (ADR Decision 2).
	AdditionalProperties *bool `json:"additionalProperties,omitempty"`
}

// ArgsField defines a single field's type assertion.
type ArgsField struct {
	// Name is the field name (e.g., "subject", "email")
	Name string `json:"name"`

	// Type is the expected type: "string", "number", "int"/"integer",
	// "bool"/"boolean", "object", "array", "any".
	Type string `json:"type"`

	// Optional indicates if the field can be missing (false means required)
	Optional bool `json:"optional,omitempty"`

	// Enum restricts the value to a fixed set (@enum on the args field).
	Enum []any `json:"enum,omitempty"`

	// MaxLength caps a string field's rune count (@maxLength). Zero =
	// unbounded. Enforced on string-typed fields only.
	MaxLength int `json:"maxLength,omitempty"`

	// Pattern is a regex a string field must match (@pattern). Empty = no
	// constraint. Enforced on string-typed fields only.
	Pattern string `json:"pattern,omitempty"`

	// Secret marks this args field as carrying a value the automation's
	// TRIGGER CONCEPT annotates `@secret`, so a rejected value on it is
	// replaced with redactedArgValue in the validation message instead of
	// being quoted into it -- and therefore out of the WARN log that message
	// lands in (memql#3183, epic memql#3111).
	//
	// NOT a compiler output and deliberately not `json:"secret"`-tagged for
	// input: the automation compiler emits no such field, and the flag is
	// derived, never authored. markSecretArgsFields stamps it at LOAD time
	// from the concept registry (see args_secret.go). The `json:"-"` keeps a
	// caller-supplied automation bundle from setting or CLEARING it by
	// hand -- an authoring-sandbox bundle unmarshals through the same
	// Automation struct, and `"secret": false` in submitted JSON must not be
	// able to un-redact a field the loader stamped.
	Secret bool `json:"-"`

	// Items defines the element schema for array-typed fields.
	Items *ArgsField `json:"items,omitempty"`

	// Nested contains nested field assertions for object types
	Nested []*ArgsField `json:"nested,omitempty"`
}

// IsEventTriggered returns true if this automation has an event trigger.
func (a *Automation) IsEventTriggered() bool {
	return a != nil && a.Trigger != nil && a.Trigger.Event != ""
}

// IsTemplate reports whether this automation is invoked by a run rather than
// fired by the graph.
func (a *Automation) IsTemplate() bool {
	return a != nil && a.Template
}

// IsEnabled returns whether the automation should run.
func (a *Automation) IsEnabled() bool {
	if a == nil {
		return false
	}
	if a.Enabled == nil {
		return true
	}
	return *a.Enabled
}

// IsScheduled returns true if this automation has a cron schedule.
func (a *Automation) IsScheduled() bool {
	return a != nil && a.Schedule != ""
}

// DefinitionFingerprint computes a content-addressed hash of the automation definition.
// Used to detect if the automation changed between checkpoint creation and resume.
func (a *Automation) DefinitionFingerprint(engine *id.Engine) string {
	if a == nil || engine == nil {
		return ""
	}

	// Fingerprint the complete authored definition, including arguments,
	// nested bodies, input contracts and retry/journal policies. A projection
	// of just names and step kinds lets a changed effect reuse old results.
	// JSON tags omit compiled caches and source provenance; descriptions are
	// prose rather than execution. This version deliberately refuses older
	// incomplete fingerprints instead of guessing whether their body changed.
	definition := *a
	definition.Description = ""
	return string(engine.MustFromMap(map[string]any{
		"schema":     "automation-definition-v2",
		"definition": &definition,
	}))
}

// Precondition is a first-class deterministic check attached to an
// automation (Epic 4 / memql#2139). It is the unit of self-healing
// portability: a precondition asserts that some condition holds before
// the automation's steps run, and a miss is the clean repair trigger.
//
// A precondition is intentionally minimal and DETERMINISTIC -- it never
// calls an LLM. The harness evaluates Check the way it evaluates a
// statement's condition and a trigger filter (EvalCondition over the run),
// over the roots the run binds before its first statement: args, actor,
// event, config, partition and now. The deploy spine stays
// authored/deterministic: preconditions guard it but are never themselves
// LLM-healed.
type Precondition struct {
	// ID is a stable identifier for this precondition within its
	// automation (e.g. "engineImageDigestPinned"). It keys the miss
	// signal so the repair loop (E4.4) and the typed-patch model (E4.3)
	// can target the exact construct to heal. Required.
	ID string `json:"id"`

	// Check is the deterministic boolean expression that must hold for
	// the automation to proceed. Evaluated false => the precondition
	// MISSES. Required. Example: `args.imageDigest != ""`.
	Check string `json:"check"`

	// Literal optionally names the machine-specific literal this
	// precondition asserts (a path, an id, an endpoint). It is the
	// portability hint the repair loop reads when proposing a
	// relativize-literal / rebind-param patch (E4.3): the literal that
	// does not hold here is what must be relativized to travel. Optional;
	// when empty the repair loop infers the literal from Check.
	Literal string `json:"literal,omitempty"`

	// Description is human-readable context surfaced in the miss signal
	// and in the cockpit healed-pack UI (E4.6). Optional.
	Description string `json:"description,omitempty"`

	// checkExpr is Check parsed once (PrepareExpressions). Unexported: it is
	// a load-time cache, not part of
	// the precondition's shape, which healing.PatchPrecondition mirrors field
	// for field (TestPatchPreconditionShapeParity).
	checkExpr ast.ExpressionNode
}

// StepType defines the kind of step operation.
type StepType string

// The step kinds are the ones a statement compiles to (epic memql#5370,
// component/language/compiler/body_compile.go).
const (
	// StepTypeEvent publishes an event to the event bus: `publish`.
	StepTypeEvent StepType = "event"

	// StepTypeFunction calls a query, a mutation, a logic or a builtin.
	StepTypeFunction StepType = "function"

	// StepTypeAction replays an action-library action by reference (#1758).
	StepTypeAction StepType = "action"

	// StepTypeForEach runs its list once per item: `for`.
	StepTypeForEach StepType = "forEach"

	// StepTypeParallel runs its branches at once: `parallel`.
	StepTypeParallel StepType = "parallel"

	// StepTypeAutomation invokes another automation.
	StepTypeAutomation StepType = "automation"

	// StepTypeExpression evaluates one expression in process: `x :=
	// <expression>`.
	StepTypeExpression StepType = "expression"

	// StepTypeReturn ends the sequence it is in with a value: `return
	// <expression>`.
	StepTypeReturn StepType = "return"

	// StepTypeBlock runs a list of steps in order in a scope of its own: a
	// parallel statement's branch.
	StepTypeBlock StepType = "block"
)

// ErrorStrategy defines how to handle step failures.
type ErrorStrategy string

const (
	// ErrorStrategyStop halts the automation on error (default).
	ErrorStrategyStop ErrorStrategy = "stop"

	// ErrorStrategyContinue continues to the next step on error.
	ErrorStrategyContinue ErrorStrategy = "continue"

	// ErrorStrategyRetry retries the step (with optional count).
	ErrorStrategyRetry ErrorStrategy = "retry"
)

// Step represents a single operation in an automation.
type Step struct {
	FieldWrite *FieldWriteConfig `json:"fieldWrite,omitempty"`
	// ID identifies this step within its list: the key its result and its
	// journal record carry. A statement's value is read by the name it binds
	// (Binds), never by its id.
	ID string `json:"id"`

	// Name is a human-readable description of the step.
	Name string `json:"name,omitempty"`

	// Type determines which executor handles this step.
	Type StepType `json:"type"`

	// OnError defines error handling strategy. Defaults to "stop".
	OnError ErrorStrategy `json:"onError,omitempty"`

	// RetryCount specifies how many times to retry on failure (when onError is "retry").
	RetryCount int `json:"retryCount,omitempty"`

	// Condition is an optional expression that must be true for the step to run.
	// Example: `classify.count() > 0`
	Condition string `json:"condition,omitempty"`

	// Configuration for specific step types (only one should be set):

	// Event configuration (type: "event")
	Event *EventStepConfig `json:"event,omitempty"`

	// Function configuration (type: "function")
	Function *FunctionStepConfig `json:"function,omitempty"`

	// Action configuration (type: "action") -- action-library replay (#1758).
	Action *ActionStepConfig `json:"action,omitempty"`

	// Automation configuration (type: "automation")
	Automation *AutomationStepConfig `json:"automation,omitempty"`

	// ForEach configuration (type: "forEach")
	ForEach *ForEachStepConfig `json:"forEach,omitempty"`

	// Parallel configuration (type: "parallel")
	Parallel *ParallelStepConfig `json:"parallel,omitempty"`

	// Binds is the name a step binds its value under, when its statement
	// has one (`x := ...`). It is separate from ID: the id names the step in
	// the run record and is unique within its list, and two sibling branches
	// may bind the same name.
	Binds string `json:"binds,omitempty"`

	// Returns marks a call step written `return <call>`: the sequence ends
	// after it, with the call's value as the returned value.
	Returns bool `json:"returns,omitempty"`

	// Expression is an expression step's canonical v1 source (type
	// "expression").
	Expression string `json:"expression,omitempty"`

	// Return configures a return step (type "return").
	Return *ReturnStepConfig `json:"return,omitempty"`

	// Block configures a block step (type "block").
	Block *BlockStepConfig `json:"block,omitempty"`

	// Exprs holds this step's expressions parsed once at load
	// (PrepareExpressions): the step executors evaluate them with EvalExpr,
	// and read every string leaf of its value maps as a literal. Nil for a
	// step that was never prepared, which the executors refuse.
	Exprs *StepExprs `json:"-"`
}

// EventStepConfig configures an event publication step.
type EventStepConfig struct {
	// Topic is the event topic: a string literal or an expression leaf.
	Topic string `json:"topic"`

	// Kind is the event kind. Defaults to "message".
	Kind string `json:"kind,omitempty"`

	// Payload is the event payload: each leaf a literal or an expression
	// leaf.
	Payload map[string]any `json:"payload,omitempty"`

	// leaves are the value leaves carried in topic when it is not a string
	// (value_leaves.go).
	leaves leafFields
}

// FunctionStepConfig configures a MemQL function invocation.
type FunctionStepConfig struct {
	// Name is the function identifier (without parentheses).
	Name string `json:"name"`
	// Args are optional function arguments passed at invocation time.
	Args map[string]any `json:"args,omitempty"`
	// Kind is the construct kind the statement wrote before the call --
	// query, mutation, logic or builtin (epic memql#5370). It decides the
	// shape of the value the call binds (statementValue). Empty for a step
	// built in Go without one.
	Kind string `json:"kind,omitempty"`
}

// ReturnStepConfig configures a return step: the canonical v1 source of the
// returned value, empty for a bare `return`.
type ReturnStepConfig struct {
	Value string `json:"value,omitempty"`
}

// BlockStepConfig configures a block step: its own list of steps.
type BlockStepConfig struct {
	Steps []*Step `json:"steps"`
}

// ActionStepConfig configures an action-library replay step (#1758, epic
// #1734).
type ActionStepConfig struct {
	// Ref is the pinned-by-default action reference (id@version, or a bare id
	// to float to the latest version).
	Ref string `json:"ref"`
	// Args bind the action's parameters at invocation time.
	Args map[string]any `json:"args,omitempty"`
	// Surface is an optional explicit surface binding the resolver honors
	// before policy/availability.
	Surface string `json:"surface,omitempty"`
}

// AutomationStepConfig configures invoking another automation.
type AutomationStepConfig struct {
	// Name is the automation identifier to invoke.
	Name string `json:"name"`

	// Async runs the automation without waiting for completion.
	// When true, the step returns immediately after triggering.
	Async bool `json:"async,omitempty"`

	// Args are the arguments passed to the sub-automation. They
	// become the sub-automation's input envelope so the
	// sub-automation's `event.X` references resolve against them
	// (i.e. a procedurally-called automation sees the call args
	// the same way an event-triggered one sees the event payload).
	// Optional; absent for invocations that just pass the parent's
	// envelope through unchanged.
	Args map[string]any `json:"args,omitempty"`
}

// ForEachStepConfig configures iteration over a collection.
type ForEachStepConfig struct {
	// Source is an expression naming the collection.
	// Example: `input`, `classify`
	Source string `json:"source"`

	// Filter is an optional condition to filter items.
	// Example: `item.classification == "hot"`
	// The current item is available as "item".
	Filter string `json:"filter,omitempty"`

	// As defines the variable name for the current item.
	// Defaults to "item". Available under that name in nested steps.
	As string `json:"as,omitempty"`

	// Do contains the steps to execute for each item.
	Do []*Step `json:"do"`

	// Concurrency limits parallel execution. 0 or 1 means sequential.
	Concurrency int `json:"concurrency,omitempty"`
}

// ParallelStepConfig configures concurrent step execution.
type ParallelStepConfig struct {
	// Branches are the steps to execute concurrently.
	Branches []*Step `json:"branches"`

	// Wait strategy: "all" (default), "any", or "none".
	// "all" - wait for all branches to complete
	// "any" - continue when first branch completes
	// "none" - fire and forget
	Wait string `json:"wait,omitempty"`

	// FailFast stops all branches when one fails.
	FailFast bool `json:"failFast,omitempty"`
}

// StepResult contains the outcome of executing a step.
type StepResult struct {
	// StepId identifies which step produced this result.
	StepId string `json:"stepId"`

	// Status is "success", "failed", "skipped", "waiting".
	Status string `json:"status"`

	// Result contains the step's output data.
	Result any `json:"result,omitempty"`

	// Error contains any error message.
	Error string `json:"error,omitempty"`

	// Duration is how long the step took.
	Duration time.Duration `json:"duration"`

	// StartedAt is when the step began.
	StartedAt time.Time `json:"startedAt"`

	// CompletedAt is when the step finished.
	CompletedAt time.Time `json:"completedAt"`

	// Children contains results from nested steps (forEach, parallel, switch).
	Children []*StepResult `json:"children,omitempty"`

	// Metadata contains additional step-specific information.
	Metadata map[string]any `json:"metadata,omitempty"`

	// Chain linkage fields (populated when ChainTrackingEnabled is true)

	// ContentId is the deterministic fingerprint of this step's execution.
	ContentId string `json:"contentId,omitempty"`

	// PreviousChainHead links to the chain state before this step executed.
	PreviousChainHead string `json:"previousChainHead,omitempty"`

	// ChildFingerprints contains ordered fingerprints for ForEach/Parallel children.
	ChildFingerprints []string `json:"childFingerprints,omitempty"`

	// Bound is the value a statement bound its name to, or returned, as its
	// consumers read it (epic memql#5370): what the journal records so a
	// resumed statement body can rebind the name without re-running the
	// statement. Nil outside statement bodies, for a statement that binds
	// nothing, and for a query's rows past maxJournaledRows (resume re-reads
	// those).
	Bound any `json:"-"`
	// BoundRecorded distinguishes a saved nil from a value omitted for size.
	BoundRecorded bool `json:"-"`
}

// The triggeredBy spellings of the core scheduler's own firings, written onto
// every run row its journal opens. Named once because a reader outside this
// package selects runs by them: integrations/work's operational retention
// retires finished, unowned, goalless runs fired by either
// (MEMQL_WORK_SYSTEM_RUN_RETENTION_DAYS), and a run carrying another spelling
// is not a system run to it.
const (
	// TriggeredBySchedule is a cron firing.
	TriggeredBySchedule = "schedule"
	// TriggeredByEventPrefix opens an event firing's triggeredBy,
	// "event:<topic>". It is used inside a SQL LIKE pattern, so it must never
	// hold %, _, a quote or a backslash (TestTheSystemRunPolicySelectsTheSchedulersOwnFirings).
	TriggeredByEventPrefix = "event:"
)

// AutomationExecution represents a complete automation run.
type AutomationExecution struct {
	// SourceTrusted mirrors Automation.Trusted onto the run, so the step
	// dispatch can consult it without re-plumbing the automation record
	// through every frame (memql#2800). False is the zero value; see
	// Automation.Trusted for why that direction is deliberate.
	SourceTrusted bool `json:"-"`

	// CallerSuppliedPayload records that this run's TRIGGER PAYLOAD came from a
	// caller, independently of where the automation's body came from.
	//
	// Kept as its own field rather than re-derived from
	// (automation.Trusted && !SourceTrusted) because it has to survive into a
	// CHECKPOINT and back out through resume, and a derived value silently
	// becomes wrong the moment either input is reconstructed differently --
	// which is exactly how memql#2888's first fix was bypassable.
	CallerSuppliedPayload bool `json:"-"`

	// Actor is who this run acted as, recorded by the executor where it
	// installs the run's actor. The zero value means no actor was installed:
	// the run was refused or skipped before it started.
	Actor RunActor `json:"-"`

	// ID is a unique identifier for this execution.
	ID string `json:"id"`

	// AutomationName identifies which automation was run.
	AutomationName string `json:"automationName"`

	// Status is "running", "completed", "failed", "cancelled", "waiting".
	Status string `json:"status"`

	// Input contains the result of the input query.
	Input any `json:"input,omitempty"`

	// Steps contains results for each executed step.
	Steps map[string]*StepResult `json:"steps"`

	// Returned and Output are what a statement body's `return` ended the run
	// with (epic memql#5370): Returned is false when the body ran off its end,
	// and Output is the value (nil for a bare return).
	Returned bool `json:"returned,omitempty"`
	Output   any  `json:"output,omitempty"`

	// Error contains the automation-level error if any.
	Error string `json:"error,omitempty"`

	// FailedStepId, FailedStepType, FailedStepAttempt and FailedStepRetries
	// are what the failure path's symptom table reads (epic memql#5127). They
	// are recorded at the point of failure rather than derived afterwards
	// because the two things the table most needs -- how many attempts were
	// spent and how many were allowed -- exist only inside the executor's
	// retry loop, and "was this tried until it ran out" is the difference
	// between a blip worth retrying and a stall worth escalating.
	FailedStepId      string `json:"-"`
	FailedStepType    string `json:"-"`
	FailedStepAttempt int    `json:"-"`
	FailedStepRetries int    `json:"-"`

	// PreconditionMissed records that a first-class precondition did not hold
	// on this machine, which emitPreconditionMiss already published as an
	// event. It is carried on the execution as well because the symptom table
	// reads a VALUE, and re-deriving "was this a precondition miss" from the
	// error text would be a parser of our own output (epic memql#5127).
	PreconditionMissed bool `json:"-"`

	// ErrorValue is the same failure as a VALUE, kept for the journal
	// (epic memql#5096). It is `json:"-"` and never serialized: a checkpoint
	// carries the string, and an error value that survived a round trip
	// through JSON would be a different error wearing the same words.
	//
	// It exists because one decision needs the error's TYPE rather than its
	// text -- whether a failed run parks on a shut inference door or fails --
	// and the structured door report is on the error the router raised.
	// Reading that report back out of the message would be a parser of our
	// own output.
	ErrorValue error `json:"-"`

	// StartedAt is when the execution began.
	StartedAt time.Time `json:"startedAt"`

	// CompletedAt is when the execution finished.
	CompletedAt time.Time `json:"completedAt"`

	// Duration is the total execution time.
	Duration time.Duration `json:"duration"`

	// TriggeredBy indicates what started this execution.
	// "schedule", "manual", "event:{topic}" (TriggeredBySchedule,
	// TriggeredByEventPrefix)
	TriggeredBy string `json:"triggeredBy,omitempty"`

	// Chain tracking fields (populated when ChainTrackingEnabled is true)

	// StepOrder preserves the declared execution sequence for verification.
	StepOrder []string `json:"stepOrder,omitempty"`

	// ChainHead is the final content-addressed state after all steps.
	ChainHead string `json:"chainHead,omitempty"`

	// InitialChainHead captures the starting state (automation + trigger context).
	InitialChainHead string `json:"initialChainHead,omitempty"`

	// InputFingerprint is the deterministic hash of the input query result.
	InputFingerprint string `json:"inputFingerprint,omitempty"`

	// rerun is the re-run request this execution serves (epic memql#5414),
	// nil for every other. It rides the execution rather than the context so
	// that it reaches this run's steps and journal writes and nothing else: a
	// sub-automation a step starts is an execution of its own, and a context
	// value would follow it there.
	rerun *RerunSpec

	// overrides are the recorded overrides a replay applies, by top-level
	// step key (epic memql#5414), for rerun's reason riding the execution.
	overrides map[string]*common.StepOverride

	// head is the run's head while it executes (rerun.go), advanced at each
	// top-level step's intent and written whole on every receipt. Nil on an
	// execution that journals no run of its own -- a logic's statements inside
	// a caller's run -- and every method on a nil head is a no-op.
	head *runHead

	journalFingerprint string
	cancelRecorded     bool
}

// RunActor says who a run acted as. The executor records it from the context
// it has just installed the run's actor on (installRunActor), so anything that
// reports on a run states its actor from the run itself and does not derive it
// a second time.
type RunActor struct {
	// UserId is the acting actor's user id.
	UserId string
	// Role is its role.
	Role string
	// Inherited is true when the identity came with the context the run was
	// started under -- a caller's, an author's -- and false when the executor
	// gave the automation its own actor.
	Inherited bool
	// MaintenancePrincipal is true when the run held its own automation's
	// maintenance principal (auth.IsMaintenancePrincipalOf).
	MaintenancePrincipal bool
}

// NewExecution creates a new automation execution.
func NewExecution(automationName, triggeredBy string) *AutomationExecution {
	return &AutomationExecution{
		ID:             generateExecutionId(),
		AutomationName: automationName,
		Status:         "running",
		Steps:          make(map[string]*StepResult),
		StartedAt:      time.Now(),
		TriggeredBy:    triggeredBy,
	}
}

// Complete marks the execution as successfully completed.
func (e *AutomationExecution) Complete() {
	e.Status = "completed"
	e.CompletedAt = time.Now()
	e.Duration = e.CompletedAt.Sub(e.StartedAt)
}

// RecordFailedStep notes which step failed and how hard it was tried. It is
// called at the point of failure, beside Fail, because the attempt count and
// the retry budget exist only inside the executor's retry loop -- and
// re-deriving them afterwards from the error text would be a parser of our own
// output, which is the mistake ErrorValue exists to avoid.
func (e *AutomationExecution) RecordFailedStep(step *Step, attempt int) {
	if e == nil || step == nil {
		return
	}
	e.FailedStepId = step.ID
	e.FailedStepType = string(step.Type)
	e.FailedStepAttempt = attempt
	e.FailedStepRetries = step.RetryCount
}

// Fail marks the execution as failed.
func (e *AutomationExecution) Fail(err error) {
	e.Status = "failed"
	if err != nil {
		e.Error = err.Error()
		e.ErrorValue = err
	}
	e.CompletedAt = time.Now()
	e.Duration = e.CompletedAt.Sub(e.StartedAt)
}

// Cancel marks the execution as cancelled.
func (e *AutomationExecution) Cancel() {
	e.Status = "cancelled"
	e.CompletedAt = time.Now()
	e.Duration = e.CompletedAt.Sub(e.StartedAt)
}

// AddStepResult records a step's result.
func (e *AutomationExecution) AddStepResult(result *StepResult) {
	if e.Steps == nil {
		e.Steps = make(map[string]*StepResult)
	}
	e.Steps[result.StepId] = result
}

// generateExecutionId returns a fresh opaque execution identifier.
// Delegates to core/id.NewShortId so the executionId (which is also
// the v1:memql:checkpoint row's shortId) shares the same UUIDv4
// format every other instance row in the system uses. The previous
// "20060102-150405-XXXXXX" timestamp+suffix shape was the last
// non-UUID instance-id format in memql core; aligning it with the
// rest closes the gap memql#103 tracked.
func generateExecutionId() string {
	return id.NewShortId()
}

// MinimalStepResult stores only the fields the evaluator needs to be
// rehydrated on resume. It is what a v1:work:step row's `result` carries, and
// keeping it minimal is why a run's journal does not grow with the size of
// every query result the run read.
type MinimalStepResult struct {
	StepId    string         `json:"stepId"`
	Status    string         `json:"status"`
	Result    any            `json:"result,omitempty"`
	Error     string         `json:"error,omitempty"`
	Metadata  map[string]any `json:"metadata,omitempty"`
	ContentId string         `json:"contentId,omitempty"`
	// Value is StepResult.Bound: the value a statement bound its name to,
	// which a resumed statement body rebinds the name to.
	Value         any  `json:"value,omitempty"`
	ValueRecorded bool `json:"valueRecorded,omitempty"`
}
