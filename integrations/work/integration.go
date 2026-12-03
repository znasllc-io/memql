// Package work is the Go half of the work spine (design record
// docs/superpowers/specs/2026-09-05-work-spine-design.md, epic A2). It backs
// the seven builtins declared in dsl/work/builtins.memql:
//
//	integration.work.createGoal      -- open a goal and its first run
//	integration.work.cancelGoal      -- ask every run of a goal to stop
//	integration.work.forkRun         -- derive a run that diverges at a step
//	integration.work.replayRun       -- derive a run served from the journal
//	integration.work.decideApproval  -- decide a human gate and resume
//	integration.work.sweepWaiting    -- resume due timers, close dead runs
//	integration.work.retentionSweep  -- archive then delete journal detail
//
// THE DIVISION OF LABOUR IS THE DESIGN. Every DECISION is a pure function in
// component/work -- the symptom table, the replay verdict,
// the ceilings, the artifact-hash rule -- so the spec's headline claims are
// properties of values and are provable with no engine, no provider and no
// database. This package is only responsible for OBEYING those decisions and
// for the two things a pure package cannot do: reaching the engine, and
// getting the actor right (see store.go's header, which is the file to read
// before changing anything here).
package work

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/uptrace/bun"
	"github.com/znasllc-io/memql/component/automations/workflowhost"

	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/events"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/component/work"
	"github.com/znasllc-io/memql/core/common"
	"github.com/znasllc-io/memql/core/num"
	"github.com/znasllc-io/memql/integrations/azureblob"
)

// integrationName is the plug-in name and the middle segment of every
// capability FQN. Spelled as a STRING LITERAL in RegisterPlugin below as well,
// because the module-taxonomy gate finds registrations by scanning source for
// the literal; TestRegistrationNameIsTheLiteral asserts the two agree.
const integrationName = "work"

// resultConcept is the synthetic concept a capability reply rides on. It is
// never persisted -- the reply is a value the caller reads, the same shape
// every other integration answers with.
const resultConcept = "v1:work:result"

// Integration exposes the work capabilities.
type Integration struct {
	enrollHumanGoal       func(context.Context, string, string) error
	goalTemplateInspector goalTemplateInspector
	goalMachinePreparer   goalMachinePreparer
	engine                Engine

	// decisionGate takes the decision locks for the keys it is given, in the
	// order given, with ONE acquisition: one transaction on one connection of
	// the gate pool (memql.AcquireWriteGates). A flow that needs several names
	// them together rather than taking one inside another (memql#6022).
	decisionGate func(context.Context, ...string) (func(), error)
	// Optional test seam for verified decision holds; production uses GateDB.
	computerDecisionGate   func(context.Context, string) (func(), func(context.Context) error, error)
	reviewValidators       map[string]func(context.Context, map[string]any) error
	reviewAnswerValidators map[string]func(context.Context, map[string]any, map[string]any) error
	logger                 *slog.Logger
	// authNotes remembers which runs' authority failures this process has
	// already reported (authority_notes.go).
	authNotes authorityNotes

	// bunDB is the raw handle the two sweeps need. Both ask questions the
	// work namespace has no query for -- "every run in flight, whoever owns
	// it" and "every journal row past its window" -- and a hand-rolled read
	// is the only way to ask them today (see sweep.go's header, which also
	// records the DSL queries that would replace it).
	bunDB func() *bun.DB

	// gateDB is the pool this integration's write gates run on (memql#6022):
	// connections used for nothing else, never the request pool bunDB hands out.
	// Unset, a gate refuses -- naming the wiring it lacks (gatePool below) -- rather
	// than take a connection the work under it needs.
	gateDB func() *sql.DB

	// admitRow is the per-row authorization gate applied to the rows the
	// sweeps fetch THEMSELVES. A hand-rolled SELECT passes through neither
	// the parser nor the filter path, so nothing is injected into it and
	// this callback is the whole of the enforcement there. Nil is REFUSED at
	// construction rather than treated as "admit everything".
	admitRow func(ctx context.Context, node memorynodes.MemoryNode) bool

	// archiver is object storage for the retention sweep. NIL IS AN ANSWER:
	// no archive means no delete, so a cluster with no archive container
	// keeps its journal and the sweep says so every night.
	archiver Archiver
	// remedy serves the `replan` and `repair` waits a classified failure
	// writes. Nil on every node that cannot replan, which leaves those runs
	// parked rather than abandoned. See failure_waits.go.
	remedy Remedy

	// compiler is the compile seam (design section B, "Compile"). Set by the
	// node that runs compile; nil everywhere else. A nil one is either a
	// forward (EnableCompileViaEvent) or a refuse (hasCompileSurface), never
	// a silent accept that the abandoned sweep later closes as a lost node.
	compiler Compiler

	// compileViaEvent is set on replicas that accept createGoal but do not
	// compile locally: the run row's graph event is the handoff to a planner.
	// See EnableCompileViaEvent.
	compileViaEvent bool

	// dispatcher is the execution seam (memql#5054). Set by the node that
	// runs steps; nil everywhere else, and a nil one means this replica
	// watches run events and acts on none of them.
	dispatcher Dispatcher

	// runClaimer is the cross-replica gate on dispatch. Unlike every other
	// nil seam in this struct, a nil one REFUSES rather than degrades --
	// see SetRunClaimer.
	runClaimer RunClaimer
	// appRecoveryPublisher re-offers an existing stale Apps run over the mesh.
	// It never changes the journal or grants an execution destination.
	appRecoveryPublisher func(events.Event)

	// answerChecks says whether THIS node serves the answer validator's check
	// and, when it does, the claim that makes one answer version one check
	// among the nodes that serve it (validator.go, ServeAnswerChecks). The
	// zero value serves none: a node that was not designated skips.
	answerChecks answerCheckRole

	// rowsInFlight is the source of the abandoned sweep's rows. It is a
	// FIELD rather than a method call so the sweep's per-row decisions --
	// which run is parked, which is dead, whose authority each write borrows
	// -- are testable without a database, while the production path stays the
	// hand-rolled read in sweep.go. Set in New; a nil one is a programmer
	// error the sweep reports rather than reading nothing.
	rowsInFlight func(ctx context.Context) ([]map[string]any, error)

	// runningRuns is the computer-use kill switch's selection: one owner's
	// runs executing right now. A field for rowsInFlight's reason, so the
	// switch's per-run decisions are testable without a database; New sets it
	// to the projection read in recovery_heads.go.
	runningRuns func(ctx context.Context, owner string) ([]map[string]any, error)

	// armedRetries is the automatic retry/inference waits this replica has timers for,
	// keyed by run and wait (failure_waits.go, armRetry): every sighting of a
	// wait's event -- the park, and each nudge the sweep makes -- would
	// otherwise arm another timer for the same attempt.
	armedRetries sync.Map
	// schedule replaces time.AfterFunc for a retry's timer. Tests only.
	schedule func(time.Duration, func())
	// compileTicker replaces only the heartbeat's clock source in tests;
	// admission, the real database pulse and cancellation still run unchanged.
	compileTicker func(time.Duration) (<-chan time.Time, func())

	now func() time.Time

	mu sync.RWMutex
}

// Compiler is what createGoal dispatches to once the goal and its first run
// exist. It is a SEAM rather than an implementation because compile is the
// other half of epic A2: the catalog lookup, the three prompts and the Gate-1
// sandbox compile-and-bind. The ORDER it must follow is already pure and
// authored in the installed Spine. This interface binds the native runtime
// to that frozen workflow, preserving its run authority and budgets.
type Compiler interface {
	// Compile runs the compile order for one run. It is called on a
	// DETACHED goroutine, so it must not assume the caller's context is
	// still live and must journal its own failures onto the run.
	Compile(ctx context.Context, req CompileRequest)
}

// CompileRequest is reconstructed from the authoritative run and goal on
// the planner. No caller-local run, actor, or budget context is assumed to
// survive the graph event that crosses the node boundary.
type CompileRequest struct {
	Spine              map[string]any
	StartedAt          time.Time
	ExecutionAuthority map[string]any
	GoalId             string
	RunId              string
	OwnerUserId        string
	Statement          string
	Input              map[string]any
	Ceilings           map[string]any
}

// New constructs the integration. Tests call this with a stub engine.
func New(engine Engine, logger *slog.Logger, database ...func() *bun.DB) *Integration {
	if logger == nil {
		logger = slog.Default()
	}
	i := &Integration{engine: engine, logger: logger, now: time.Now}
	if len(database) > 0 {
		i.bunDB = database[0]
	}
	i.enrollHumanGoal = i.registerHumanGoal
	i.decisionGate = func(ctx context.Context, keys ...string) (func(), error) {
		db, err := i.gatePool()
		if err != nil {
			return nil, err
		}
		locks := make([]string, len(keys))
		for n, key := range keys {
			locks[n] = "work-approval-decision:" + memql.BareShortId(key)
		}
		return memql.AcquireWriteGates(ctx, db, locks...)
	}
	i.rowsInFlight = i.runsInFlight
	i.runningRuns = i.runningRunsForOwner
	return i
}

func init() {
	memql.RegisterPlugin("work", func(pctx memql.PluginContext) (memql.IntegrationProvider, error) {
		// REFUSE rather than default. A nil AdmitSourceRow means this node
		// cannot tell whether a caller may see a row, and "cannot tell" must
		// never resolve to "everyone may" -- the sweeps read every owner's
		// runs by construction, which is exactly the read that must not be
		// hand-waved (component/memql/plugins.go states the rule).
		if pctx.AdmitSourceRow == nil {
			return nil, fmt.Errorf("work plug-in: no AdmitSourceRow in plugin context")
		}
		// The same for the gate pool (memql#6022). Every decision this spine
		// makes -- an approval decided, a goal cancelled or re-run, a question
		// parked, a review goal opened -- takes a write gate on it and on nothing
		// else; without it the spine would materialize and refuse each of them.
		if pctx.GateDB == nil {
			return nil, fmt.Errorf("work plug-in: no GateDB in plugin context: its approval decisions, goal lifecycle and review goals take write gates on the gate pool (database.Database.GateDB; a test or a tool opens one with database.NewGatePool)")
		}
		i := New(pctx.Engine, pctx.Logger)
		i.bunDB = pctx.BunDB
		i.SetGateDB(pctx.GateDB)
		i.admitRow = pctx.AdmitSourceRow
		if archiveContainer() != "" {
			uploader, err := azureblob.New(context.Background())
			if err != nil {
				i.log().Warn("work: archive container configured but storage unavailable; retention will preserve records", "component", "work.retention", "error", err)
			} else {
				i.SetArchiver(uploader)
			}
		}
		return i, nil
	})
}

// SetGateDB installs the resolver of the pool this integration's write gates run
// on (memql#6022): the gate pool, not the request pool.
func (i *Integration) SetGateDB(gate func() *sql.DB) { i.gateDB = gate }

// gatePool resolves the gate pool, or says which wiring is missing.
func (i *Integration) gatePool() (*sql.DB, error) {
	var resolve func() *sql.DB
	if i != nil {
		resolve = i.gateDB
	}
	return memql.ResolveWriteGatePool(resolve, "work", "give it database.Database.GateDB with Integration.SetGateDB (a node's plug-in takes it from PluginContext.GateDB; a test or a tool opens one with database.NewGatePool)")
}

// SetCompiler installs the compile surface. Called once, from the node that
// runs compile, before the first goal. A later call is ignored for the reason
// packages' SetWorkbench states: two halves of one run must not disagree about
// where the work went.
func (i *Integration) SetCompiler(c Compiler) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.compiler == nil {
		i.compiler = c
	}
}

// SetArchiver installs object storage for the retention sweep.
func (i *Integration) SetArchiver(a Archiver) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.archiver = a
}

// SetNow injects a clock. Tests only.
func (i *Integration) SetNow(f func() time.Time) {
	if f != nil {
		i.now = f
	}
}

func (i *Integration) clock() time.Time {
	if i == nil || i.now == nil {
		return time.Now()
	}
	return i.now()
}

func (i *Integration) log() *slog.Logger {
	if i == nil || i.logger == nil {
		return slog.Default()
	}
	return i.logger
}

func (i *Integration) store() *store {
	return &store{engine: i.engine}
}

func (i *Integration) compilerRef() Compiler {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.compiler
}

func (i *Integration) archiverRef() Archiver {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.archiver
}

// IntegrationName implements memql.IntegrationProvider.
func (i *Integration) IntegrationName() string { return integrationName }

// Capabilities implements memql.IntegrationProvider. Each Name is the last
// segment of the @executor FQN its builtin declares; the registry namespaces
// them as integration.work.<name>. TestCapabilityNamesMatchTheDSL asserts the
// set against dsl/work/builtins.memql, because a capability the DSL names and
// the registry lacks is a BOOT failure on every node type.
func (i *Integration) Capabilities() []memql.IntegrationCapability {
	return append(workflowhost.ScopedCapabilities(evaluationPorts()), []memql.IntegrationCapability{
		{Name: "openModelCatalogResearch", Description: "Open a bounded local-only catalog research run.", Handler: i.handleOpenModelCatalogResearch},
		{Name: "requestWorkbenchUse", Description: "Request permission to use the Workbench for a Computer-selected goal.", Handler: i.handleRequestWorkbenchUse},
		{Name: "skillCatalog", Description: "Inspect skill content and its verified installed-baseline provenance.", Handler: i.handleSkillCatalog},
		{Name: "skillCatalogPage", Description: "Read one recent page of compact skill summaries with verified baseline provenance.", Handler: i.handleSkillCatalogPage},
		{Name: "skillCatalogEntry", Description: "Inspect one skill and its verified installed-baseline provenance.", Handler: i.handleSkillCatalogEntry},
		{Name: "selectSkills", Description: "Bind exact reviewed skill versions to the current owned work step.", Handler: i.handleSelectSkills},
		{Name: "consultKnowledge", Description: "Consult bounded reviewed knowledge for a newly discovered need in owned live work.", Handler: i.handleConsultKnowledge},
		{Name: "recordGoalEvaluation", Description: "Publish owned external-harness evidence after verifying goal and model receipts.", Handler: i.handleRecordGoalEvaluation},
		{Name: "approvalDiscussionState", Description: "Read human-guidance eligibility for one owned approval.", Handler: i.handleApprovalDiscussionState},
		{Name: "openApprovalDiscussion", Description: "Record a human discussion message and open its bounded read-only child run.", Handler: i.handleOpenApprovalDiscussion},
		{
			Name:        "createGoal",
			Description: "Accept a goal and start work on it: opens a v1:work:goal owned by the caller and its first v1:work:run in `compiling`, then dispatches compile (locally or via the run graph event to a planner). Refuses with no compile surface when neither a local compiler nor event forward is available. Returns {goalId, runId, compileDispatched}.",
			Handler:     i.handleCreateGoal,
			ArgsSchema: map[string]string{
				"spine":           "string -- installed Spine template; frozen at admission",
				"statement":       "string (required) -- the goal in the person's own words",
				"input":           "object -- the typed input object the chosen template's args declare",
				"accountIds":      "[]string -- account tags; a record of who the work is for, never a visibility scope",
				"ceilings":        "object -- {tokenBudget, costCeiling, wallClockMs, maxRetries, maxModelCalls, maxEvents}; a zero is 'unset', never 'nothing allowed'",
				"requestedVia":    "string -- api | ask | nexus | responsibility | library | materializer | email; empty when unknown",
				"source":          "string -- human-chosen source or route; child goals inherit their parent's choice",
				"level":           "string -- fast | strong | reasoning",
				"destination":     "string -- auto | workbench | computer; child goals inherit the parent destination",
				"noPaidProviders": "bool -- inherited hard ceiling across every model modality",
			},
		},
		{Name: "retryWorkPlanning", Description: "Retry the owner's failed planning attempt on its existing goal, using the source selected by the person.", Handler: i.handleRetryWorkPlanning},
		{Name: "acceptGoalResults", Description: "Record the owner's acceptance of exact finished goal results and optional feedback, then close the goal. A running job cannot accept itself.", Handler: i.handleAcceptGoalResults},

		{
			Name:        "cancelGoal",
			Description: "Ask every live run of one of the caller's goals to stop. Cancellation is REQUESTED rather than done: a run notices at its next step boundary, so a step already in flight finishes and is journaled. Returns {goalId, runsAsked, goalClosed}.",
			Handler:     i.handleCancelGoal,
			ArgsSchema: map[string]string{
				"goalId": "string (required) -- the v1:work:goal to close",
				"reason": "string -- why it closed, in words a person can read",
			},
		},
		{
			Name:        "retitleRun",
			Description: "Give one of the caller's runs a new title because a person's later message changed what the work is about. Written to v1:work:run.title, never to classification, so a late compile cannot erase it. Refused for a running job, a synthetic actor and a run that is not the caller's; the title is 1 to 80 characters once trimmed. Returns {runId, title}.",
			Handler:     i.handleRetitleRun,
			ArgsSchema: map[string]string{
				"runId": "string (required) -- the caller's v1:work:run to retitle",
				"title": "string (required) -- the new title, 1 to 80 characters once trimmed",
			},
		},
		{
			Name:        "forkRun",
			Description: "Fork one of the caller's runs at a step: a NEW run that serves the shared prefix from the journal and runs live from the fork step on. The source run is untouched. Returns {runId, forkedFromRunId, atStepKey}.",
			Handler:     i.handleForkRun,
			ArgsSchema: map[string]string{
				"runId":     "string (required) -- the run to fork",
				"atStepKey": "string (required) -- the step key to diverge at",
				"variables": "object -- variable overrides for the fork",
			},
		},
		{
			Name:        "replayRun",
			Description: "Replay one of the caller's runs: a NEW run that serves EVERY model call from the journal, so it reaches no provider. Returns {runId, replayOfRunId, policy}.",
			Handler:     i.handleReplayRun,
			ArgsSchema: map[string]string{
				"runId":  "string (required) -- the run to replay",
				"policy": "string -- strict (default) raises a divergence on a journal miss; permissive makes a fresh call and journals it",
			},
		},
		{
			Name:        "continueRun",
			Description: "Continue an open, unaccepted goal from its exact finished result and the owner's feedback; preserve completed work, usage and permissions.",
			Handler:     i.handleContinueRun,
			ArgsSchema:  map[string]string{"runId": "string (required)", "runVersion": "string (required)", "requestId": "string (required)", "feedback": "string (required)"},
		},
		// INTERVENTION AND FEEDBACK (epic memql#5414). Each handler lives in
		// its own file (rerun.go, branch.go, head.go, feedback.go,
		// versions.go, validator.go) and refuses by name until its stream
		// replaces it.
		{
			Name:        "rerunStep",
			Description: "Run one step of one of the caller's finished runs again as a new VERSION, with the level, model, effort, prompt or inputs the person changed on that version only; every later step runs again from the new answer. Returns {runId, stepKey, version, staleSteps}.",
			Handler:     i.handleRerunStep,
			ArgsSchema:  interventionArgsSchema(),
		},
		{
			Name:        "branchRun",
			Description: "Branch one of the caller's finished runs at a step: a NEW fork run whose earlier steps are served by reference from the source and whose branch step runs live with the person's changes. Returns {runId, forkedFromRunId, forkAtStepKey}.",
			Handler:     i.handleBranchRun,
			ArgsSchema:  interventionArgsSchema(),
		},
		{
			Name:        "moveRunHead",
			Description: "Make an earlier version of one step of the caller's finished run current again; later steps with a version computed from the same upstream become current without running, and only the rest run again. Returns {runId, stepKey, version, staleSteps}.",
			Handler:     i.handleMoveRunHead,
			ArgsSchema: map[string]string{
				"runId":   "string (required) -- the caller's finished run",
				"stepKey": "string (required) -- the top-level step whose version to make current",
				"version": "int (required) -- the version to make current",
			},
		},
		{
			Name:        "recordFeedback",
			Description: "Record the caller's verdict on one of their runs or on one version of one of its steps: like, dislike (naming at least one of the product, process and performance axes) or neutral. A later verdict is a new row. Returns {observationId, verdict, validatorDisagrees}.",
			Handler:     i.handleRecordFeedback,
			ArgsSchema: map[string]string{
				"runId":       "string (required) -- the caller's run",
				"stepKey":     "string -- the top-level step judged; omit to judge the run",
				"version":     "int -- the version judged; the current one when omitted",
				"verdict":     "string (required) -- like, dislike or neutral",
				"product":     "bool -- what it produced was wrong or incomplete",
				"process":     "bool -- how it went about the work was wrong",
				"performance": "bool -- how it behaved was wrong",
				"reason":      "string -- why, in the person's own words",
			},
		},
		{
			Name:        "stepVersions",
			Description: "Every version of every step of one of the caller's runs, each folded to its newest row-version and marked current when the run's head names it. Returns one entry per version.",
			Handler:     i.handleStepVersions,
			ArgsSchema: map[string]string{
				"runId": "string (required) -- the caller's run",
			},
		},
		{
			Name:        "validateAnswer",
			Description: "Check one finished goal run's answer against what was asked, at the run's own level, and record a decision observation and the run's validation summary. A pre-filter that never certifies. Internal origin under the validateGoalAnswer automation only. Returns {observationId, verdict} or {skipped}.",
			Handler:     i.handleValidateAnswer,
			ArgsSchema: map[string]string{
				"runId":       "string (required) -- the finished goal run",
				"ownerUserId": "string (required) -- the run's owner as the completion event carried it",
			},
		},
		{
			Name:        "refreshComputerPermission",
			Description: "Review an unchanged pending computer permission again without granting access. Repairs a proven storage fingerprint mismatch and renews its review window.",
			Handler:     i.handleRefreshComputerPermission,
			ArgsSchema:  map[string]string{"approvalId": "string (required) -- the pending approval"},
		},
		{
			Name:        "revokeComputerPermission",
			Description: "Revoke one saved computer permission owned by the signed-in person.",
			Handler:     i.handleRevokeComputerPermission,
			ArgsSchema:  map[string]string{"permissionId": "string (required) -- the approval receipt"},
		},
		{
			Name:        "routingReviews",
			Description: "The nightly routing reviews an owner or developer may decide: the pending ones, oldest first, or one by id whatever its decision. Anyone else gets no rows.",
			Handler:     i.handleRoutingReviews,
			ArgsSchema: map[string]string{
				"approvalId": "string -- one routing review by id, decided or not; omit for every pending one",
			},
		},
		{
			Name:        "decideApproval",
			Description: "Decide one of the caller's pending approvals and resume the run parked on it. Refused when the artifact changed since it was approved. Returns {approvalId, runId, decision, runResumed}.",
			Handler:     i.handleDecideApproval,
			ArgsSchema: map[string]string{
				"approvalId": "string (required) -- the v1:work:approval to decide",
				"decision":   "string (required) -- approved, rejected, or answered (a feedback question); a procedurePromotion takes only approved or rejected",
				"answer":     "object -- the person's answer, for a feedback approval",
			},
		},
		{
			Name:        "sweepWaiting",
			Description: "Resume every run whose timer wait is due and close every run whose node stopped answering. Cluster-owner floored; the scheduled automation runs under the cluster's maintenance principal. Returns {checked, resumed, abandoned}.",
			Handler:     i.handleSweepWaiting,
			ArgsSchema: map[string]string{
				"olderThanSeconds": "int -- how long a run must have been silent before it counts as abandoned; defaults to twice the heartbeat window",
			},
		},
		{
			Name:        "requestSpecialistTraining",
			Description: "Ask for a specialist to be trained, as a decision a person makes. Raises a skillMint approval on one of the caller's runs; approving it opens the trainSpecialist work, and a specialist with no domain-bearing skill escalates for feedback instead of training against nothing. Returns {approvalId, runId, specialistId, mode}.",
			Handler:     i.handleRequestSpecialistTraining,
			ArgsSchema: map[string]string{
				"runId":        "string (required) -- the caller's run the request is raised on",
				"specialistId": "string (required) -- the v1:agents:agent to train",
				"topic":        "string -- what to train on; the resolved domain when empty",
				"mode":         "string -- initial (default) or refresh",
			},
		},
		{
			Name:        "cancelComputerUseRuns",
			Description: "Ask every in-flight run of one owner that has actually dispatched to one of their machines to stop. The selection is the runs named by that owner's v1:worker:invocation rows, so it is no broader than \"runs actually using the worker\". Cluster-owner floored; the kill-switch automation runs under the cluster's maintenance principal. Returns {ownerUserId, runsChecked, runsAsked}.",
			Handler:     i.handleCancelComputerUseRuns,
			ArgsSchema: map[string]string{
				"ownerUserId": "string (required) -- the v1:identity:user whose computer-use runs should stop",
			},
		},
		{
			Name:        "retentionSweep",
			Description: "Archive and verify expired operational history before deletion. Preserves active work and user goals; returns per-concept policies and archive/delete counts alongside journal summaries.",
			Handler:     i.handleRetentionSweep,
			ArgsSchema: map[string]string{
				"dryRun": "boolean -- report what would be archived and deleted without doing either",
			},
		},
	}...)
}

// ---------------------------------------------------------------------------
// Replies
// ---------------------------------------------------------------------------

// resultNode wraps a capability's answer as the single node the engine hands
// back to the caller.
func (i *Integration) resultNode(payload map[string]any) []memorynodes.MemoryNode {
	raw, err := json.Marshal(payload)
	if err != nil {
		raw = []byte("{}")
	}
	at := i.clock().UTC()
	return []memorynodes.MemoryNode{{
		ID:        fmt.Sprintf("work:%d", at.UnixNano()),
		Concept:   resultConcept,
		Type:      memorynodes.NodeTypeObject,
		CreatedAt: at,
		Payload:   raw,
	}}
}

// ---------------------------------------------------------------------------
// Argument reading
// ---------------------------------------------------------------------------

func argString(args map[string]any, key string) string {
	if args == nil {
		return ""
	}
	if s, ok := args[key].(string); ok {
		return trim(s)
	}
	return ""
}

func argMap(args map[string]any, key string) map[string]any {
	if args == nil {
		return nil
	}
	if m, ok := args[key].(map[string]any); ok {
		return m
	}
	return nil
}

func argStrings(args map[string]any, key string) []string {
	if args == nil {
		return nil
	}
	switch v := args[key].(type) {
	case []string:
		return v
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok && trim(s) != "" {
				out = append(out, trim(s))
			}
		}
		return out
	}
	return nil
}

func argBool(args map[string]any, key string) bool {
	if args == nil {
		return false
	}
	b, _ := args[key].(bool)
	return b
}

// argInt narrows a decoded payload number to an int with the CALLER-DEFAULT
// answer (core/num's third named answer, num.Int64Or / num.Float64Or).
//
// The default is the right answer here rather than saturation or zero, and
// both alternatives are actively wrong for this field. Saturating
// olderThanSeconds at MaxInt would make no run ever old enough to sweep;
// zeroing it would make EVERY run in the cluster read as abandoned on the next
// pass. A bare int(v) is worse than either: out of range it is
// implementation-defined and answers with the integer indefinite value, which
// is hugely negative and inverts the > 0 guard below (memql#4779).
//
// A non-positive value also takes the default: "zero seconds of silence" is
// not a window an operator can have meant.
func argInt(args map[string]any, key string, fallback int) int {
	if args == nil {
		return fallback
	}
	var n int
	switch v := args[key].(type) {
	case int:
		n = v
	case int64:
		n = num.Int64Or(v, fallback)
	case float64:
		n = num.Float64Or(v, fallback)
	case json.Number:
		parsed, err := v.Int64()
		if err != nil {
			return fallback
		}
		n = num.Int64Or(parsed, fallback)
	default:
		return fallback
	}
	if n <= 0 {
		return fallback
	}
	return n
}

// ---------------------------------------------------------------------------
// The compile writer's surface
// ---------------------------------------------------------------------------
//
// Compile runs in integrations/planner, because everything it does the work
// with -- the design pass, the emit-and-repair loop, the triage classifier,
// the catalog read -- is unexported there. But its WRITES land on
// @serverOnly work constructs, and `auth.OriginFromContext` returns
// OriginClient for any context nobody stamped, so an unstamped write is
// REFUSED with one WARN and nothing above it hears: the run never leaves
// `compiling`, which reads as a goal accepted and then ignored.
//
// The stamp cannot simply move to the planner. Stamping is allowlisted per
// package (call_origin_conformance_test.go) and integrations/planner is
// large and request-derived -- admitting it would put every @serverOnly
// construct in the tree behind one of its many request paths. So the write
// stays HERE, where the allowlist entry and the single stamping site already
// are, and the planner delegates through these two methods.

// RecordCompileOutcome advances a run with what compile decided: the
// template it chose, the variables it bound, and the status to move to.
// Fields not named keep their prior value.
func (i *Integration) RecordCompileOutcome(ctx context.Context, ownerUserId, runId string, fields map[string]any) error {
	if i == nil {
		return fmt.Errorf("work: no integration")
	}
	if strings.TrimSpace(runId) == "" {
		return fmt.Errorf("work: RecordCompileOutcome needs a run id")
	}
	if err := i.stopCompileHeartbeat(ctx, runId); err != nil {
		return err
	}
	// The run is the goal owner's, so the write borrows their authority --
	// the owner arrives from a goal row the caller already read under their
	// own actor, so it can never name somebody they could not act as.
	return i.store().updateRun(ownerActor(ctx, ownerUserId), runId, fields)
}

// RaiseApproval writes one human gate and returns its id. Used by the
// healing subscriber, whose typed patches must reach a person as a
// planReview approval rather than being applied (design decision D5: never a
// silent edit, even to the run's own draft template).
func (i *Integration) RaiseApproval(ctx context.Context, ownerUserId string, a ApprovalSeed) (string, error) {
	if i == nil {
		return "", fmt.Errorf("work: no integration")
	}
	if strings.TrimSpace(a.RunId) == "" {
		// An approval with no run is a question nobody can answer.
		return "", fmt.Errorf("work: RaiseApproval needs a run id")
	}
	if strings.TrimSpace(a.ApprovalId) == "" {
		a.ApprovalId = newRowId(approvalConcept)
	}
	if a.RequestedAt.IsZero() {
		a.RequestedAt = i.clock().UTC()
	}
	seed := approvalSeed(a)
	if err := i.store().createApprovalRow(ownerActor(ctx, ownerUserId), seed); err != nil {
		return "", err
	}
	return a.ApprovalId, nil
}

// ApprovalSeed is the exported shape of one human gate. It mirrors the
// unexported seed exactly; the conversion in RaiseApproval is what keeps the
// two from drifting, because a field added to one and not the other will not
// compile.
type ApprovalSeed struct {
	ApprovalId   string
	RunId        string
	StepKey      string
	Kind         string
	Subject      map[string]any
	ArtifactHash string
	Question     string
	Options      []map[string]any
	Evidence     map[string]any
	RequestedAt  time.Time
	ExpiresAt    time.Time
}

// RunBudget reports the ceilings a run inherits from its goal.
//
// WHY THE CEILINGS AND NOT THE SPEND. Run closure and budget pauses persist
// accounting snapshots, including PauseReplanForBudget, but a live run's row
// can lag answered calls and reserved provider attempts. A missing field is
// unknown usage, never zero. Callers must reconcile the native usage receipts
// at admission rather than treating this allowance projection as spend or as
// permission to infer. The run's durable renewals apply on every serving role.
//
// Read under the OWNER's borrowed authority, like every other read here: the
// goal is owner-tiered, and an unstamped read answers zero rows and no error,
// which would present as "this goal has no ceilings" -- unbounded.
func (i *Integration) RunBudget(ctx context.Context, ownerUserId, runId string) (work.Ceilings, error) {
	var out work.Ceilings
	if i == nil {
		return out, fmt.Errorf("work: no integration")
	}
	if strings.TrimSpace(runId) == "" {
		return out, fmt.Errorf("work: RunBudget needs a run id")
	}
	scoped := ownerActor(memql.ContextWithFreshRead(ctx), ownerUserId)
	run, err := i.store().runForOwner(scoped, runId)
	if err != nil {
		return out, err
	}
	if run == nil {
		return out, fmt.Errorf("work: run %s is not readable as %s", runId, ownerUserId)
	}
	goalId := rowString(run, "goalId")
	if goalId == "" {
		return out, nil
	}
	goal, err := i.store().goalForOwner(scoped, goalId)
	if err != nil {
		return out, err
	}
	if goal == nil {
		return out, fmt.Errorf("work: goal %s is not readable as %s", goalId, ownerUserId)
	}
	out, err = ceilingsOf(goal)
	if err != nil {
		return out, fmt.Errorf("work: goal %s ceilings: %w", goalId, err)
	}
	return progressCeilings(goal, run, out)
}

// LimitReplyBudget is the compiler's narrow write seam. The run's ownership
// is read under the caller's authority before any server-only mutation.
func (i *Integration) LimitReplyBudget(ctx context.Context, ownerUserId, runId string) error {
	return i.LimitWorkloadBudget(ctx, ownerUserId, runId, "quick")
}

// LimitWorkloadBudget records an estimate separately from the person's hard
// limits. Discovery may revise that estimate; it can never revise those limits.
func (i *Integration) LimitWorkloadBudget(ctx context.Context, ownerUserId, runId, workload string) error {
	_, err := i.setWorkload(ctx, ownerUserId, runId, workload, false)
	return err
}

// PrepareWorkTool promotes a quick estimate once execution actually needs a
// capability. This is evidence from execution, not a second classifier call.
func (i *Integration) PrepareWorkTool(ctx context.Context) (bool, error) {
	run, ok := common.RunFromContext(ctx)
	if !ok || run.GoalId == "" {
		return false, nil
	}
	return i.setWorkload(ctx, run.OwnerUserId, run.RunId, "lookup", true)
}

func (i *Integration) setWorkload(ctx context.Context, owner, runID, workload string, promoteOnly bool) (bool, error) {
	ctx = memql.ContextWithFreshRead(ownerActor(ctx, owner))
	release, err := i.decisionGate(ctx, "workload:"+memql.BareShortId(runID))
	if err != nil {
		return false, err
	}
	defer release()
	run, err := i.store().runForOwner(ctx, runID)
	if err != nil {
		return false, err
	}
	if run == nil || rowString(run, "goalId") == "" {
		return false, fmt.Errorf("work: workload run is unavailable")
	}
	outcome := rowMap(run, "classification")
	if outcome == nil {
		outcome = map[string]any{}
	}
	if promoteOnly && rowString(outcome, "workload") != "quick" {
		return false, nil
	}
	outcome["workload"] = workload
	if promoteOnly {
		outcome["workloadReason"] = "Execution requires a capability beyond a direct reply."
	}
	err = i.store().updateRun(ctx, runID, map[string]any{"classification": outcome, "versionTime": rfc(workRowVersionAfter(run["createdAt"], i.clock()))})
	return err == nil, err
}

// ceilingsOf decodes one goal row's declared ceilings.
//
// AN ABSENT `ceilings` IS THE ZERO VALUE, and that is the reading
// component/work.CheckCeilings gives every ceiling: a goal declaring none is
// unbounded by this gate rather than dead on arrival. The one thing that must
// never read as absent is a goal nobody could READ, which is why every caller
// checks for a nil row before it reaches here.
func ceilingsOf(goal map[string]any) (work.Ceilings, error) {
	var out work.Ceilings
	raw := rowMap(goal, "ceilings")
	if len(raw) == 0 {
		return out, nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		return out, err
	}
	if err := json.Unmarshal(b, &out); err != nil {
		return out, err
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Responsibilities: the reactive loop's seam (memql#5000)
// ---------------------------------------------------------------------------
//
// WHY THE LOOP CANNOT DO THIS ITSELF. Every work mutation is @serverOnly, and
// integrations/planner is deliberately absent from call_origin_conformance's
// allowlist -- asserted by work_heal_test.go, which pins that the stamping
// belongs here. So the reactive loop asks, and this package writes, exactly as
// the compile pass does through RecordCompileOutcome.
//
// WHOSE GOAL IT IS. The responsibility's OWNER, decided by the repo owner
// 2026-09-06. A responsibility is one person's standing directive, so the goal
// it spawns is that person's work: it appears in their Nexus as theirs, row
// authz needs no special case, and the borrow is the same one every owned
// write in this package already makes. The alternative -- a deployment-owned
// goal with a blank owner, like an automation's run -- would be readable only
// through the cluster-owner queries and would need a second surface to be
// visible to the person whose responsibility it is.

// ResponsibilityGoal is a goal the reactive loop wants opened.
type ResponsibilityGoal struct {
	// OwnerUserId is the responsibility's owner, and becomes the goal's.
	OwnerUserId string
	// ResponsibilityId is v1:planner:responsibility.id, recorded on the goal
	// so the dedup guard below can find it again.
	ResponsibilityId string
	// Statement is the directive in the person's own words.
	Statement string
	// Input is the typed input the compile pass binds.
	Input map[string]any
}

// HasLiveGoalForResponsibility reports whether a non-terminal goal already
// exists for this responsibility -- the C1 dedup guard.
//
// It returns an ERROR rather than a bool on a read failure, and the caller
// decides. The plan version swallowed the error and answered "no live plan",
// on the reasoning that the in-process respawn guard covers the duplicate; the
// error is surfaced here so that reasoning is the CALLER's, stated at the call
// site, rather than buried in a read.
func (i *Integration) HasLiveGoalForResponsibility(ctx context.Context, ownerUserId, responsibilityId string) (bool, error) {
	if i == nil {
		return false, fmt.Errorf("work: no integration")
	}
	owner := strings.TrimSpace(ownerUserId)
	respId := strings.TrimSpace(responsibilityId)
	if owner == "" || respId == "" {
		return false, fmt.Errorf("work: HasLiveGoalForResponsibility needs an owner and a responsibility id")
	}
	rows, err := i.store().query(ownerActor(ctx, owner),
		"query "+call("workGoalsForResponsibility", map[string]any{"responsibilityId": respId}))
	if err != nil {
		return false, err
	}
	for _, row := range rows {
		// "closed" is the only terminal value of v1:work:goal.status; open
		// and active are both live. Spelled out rather than negated against a
		// list, so a new lifecycle value is a compile-time question here
		// rather than silently counted as live.
		if rowString(row, "status") != "closed" {
			return true, nil
		}
	}
	return false, nil
}

// OpenResponsibilityGoal opens a goal for a responsibility, opens its first
// run in `compiling`, and dispatches compile -- the same three writes in the
// same order as handleCreateGoal, and for the same reason: the run exists
// before any template is known so the model calls COMPILATION makes have a
// home from the first one.
//
// The difference from handleCreateGoal is only whose actor writes the goal.
// There the caller IS the owner and the goal is written under their own actor;
// here the caller is the reactive loop running as the cluster, so the owner's
// authority is borrowed for the goal as well as for the run.
func (i *Integration) OpenResponsibilityGoal(ctx context.Context, g ResponsibilityGoal) (string, string, error) {
	if i == nil {
		return "", "", fmt.Errorf("work: no integration")
	}
	owner := strings.TrimSpace(g.OwnerUserId)
	respId := strings.TrimSpace(g.ResponsibilityId)
	statement := strings.TrimSpace(g.Statement)
	if owner == "" || respId == "" || statement == "" {
		return "", "", fmt.Errorf("work: a responsibility goal needs an owner, a responsibility id and a statement")
	}
	if !i.hasCompileSurface() {
		return "", "", errNoCompileSurface
	}

	spine, err := CaptureSpine("")
	if err != nil {
		return "", "", err
	}
	st := i.store()
	now := i.clock().UTC()
	goalId := newRowId(goalConcept)
	runId := newRowId(runConcept)
	scoped := ownerActor(ctx, owner)

	if err := st.createGoalRow(scoped, goalSeed{
		GoalId:           goalId,
		Statement:        statement,
		Origin:           "responsibility",
		ResponsibilityId: respId,
		Input:            g.Input,
		RequestedVia:     "responsibility",
	}); err != nil {
		return "", "", err
	}
	if err := st.createRunRow(scoped, runSeed{
		Spine:          spine.Map(),
		RunId:          runId,
		GoalId:         goalId,
		AutomationName: compilingAutomationName,
		Input:          g.Input,
		TriggeredBy:    "responsibility:" + respId,
		Mode:           modeLive,
		Status:         runStatusCompiling,
		StartedAt:      now,
		OwnerUserId:    owner,
	}); err != nil {
		return "", "", err
	}

	_ = i.dispatchCompile(ctx, CompileRequest{
		GoalId:      goalId,
		RunId:       runId,
		OwnerUserId: owner,
		Statement:   statement,
		Input:       g.Input,
	})
	return goalId, runId, nil
}

// interventionArgsSchema is the argument set rerunStep and branchRun share
// (epic memql#5414): the step, and what a person may change about the version
// it runs as. Declared once because the two acts differ in what they OPEN, not
// in what a person may ask for.
func interventionArgsSchema() map[string]string {
	return map[string]string{
		"runId":   "string (required) -- the caller's finished run",
		"stepKey": "string (required) -- the top-level step",
		"level":   "string -- fast, strong or reasoning; embeddings is never offered",
		"model":   "string -- a policy entry to pin: a provider name, fleet:<modelId>, app:<id> or app:<id>:<model>",
		"effort":  "string -- low, medium, high, xhigh or max, for an app",
		"prompt":  "string -- a session step's whole prompt, or instructions added to any other step's",
		"inputs":  "object -- arguments to use instead of the step's own, by name",
	}
}
