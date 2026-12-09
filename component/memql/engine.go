package memql

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/core/audio"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/bus"
	concept "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/events"
	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
	"github.com/znasllc-io/memql/component/metrics"
	"github.com/znasllc-io/memql/component/provenance"
	"github.com/znasllc-io/memql/core/common"
	"github.com/znasllc-io/memql/core/component"
)

// MemQLEngine is the default implementation of the MemQLEngine interface.
type MemQLEngine struct {
	askFailureLogs     askFailureLogCache
	goalEffectReviewer goalEffectReviewer
	// accessAppReadsForTest answers desktop access's app reads without a
	// database (desktop_access.go). Nil in production.
	accessAppReadsForTest *accessAppReads
	// storedRoleForTest answers desktop access's stored-role read without a
	// database (desktop_access.go). Nil in production.
	storedRoleForTest func(ctx context.Context, userId string) (auth.Role, bool, error)
	// accessHolds bounds desktop access's hold-line writes per person on this
	// replica (desktop_access_bound.go). Made on first use; a test stores one
	// with its own clock.
	accessHolds atomic.Pointer[accessHoldLimiter]

	// appSignInRelay reaches the replica holding a machine's stream, for Fleet's
	// Sign in action (fleet_app_signin.go). Nil on a node with no route to one.
	appSignInRelay AppSignInRelay

	// liveDoors and boundSessions are account switching's two per-node memos
	// (front_door_account.go, session_account_binding.go). Zero values work.
	liveDoors     liveDoorSet
	boundSessions boundSessionCache
	// accountRecordExecutor is a test seam for activity/audit write failures.
	// Nil in production: recordSwitch and recordRefusedSwitch call Execute.
	accountRecordExecutor func(context.Context, string) (*ExecuteResult, error)

	// vendorSignInWG counts the background sign-ins SignInToConfiguredVendors
	// has started, so a test can wait for one (ai_vendor_signin_boot.go).
	vendorSignInWG sync.WaitGroup
	// vendorSignInAtStartOff is set by a node type that calls no models
	// (DisableVendorSignInAtStart). The zero value signs in.
	vendorSignInAtStartOff atomic.Bool
	// vendorSignInGeneration counts sign-in passes, so a follow-up left waiting
	// by one pass stands down when a later pass (a reload) has replaced it.
	vendorSignInGeneration atomic.Uint64

	beforeWriteMu      sync.RWMutex
	beforeWriteHooks   map[string][]BeforeWriteHook
	beforeWriteSources map[string]map[string][]BeforeWriteHook
	*component.Component
	// relationships + schemaIdx are DERIVED from concepts (see
	// deriveConceptRegistryState) and are guarded by conceptStateMu. Read them
	// through relationshipDefinitionsForConcept / schemaIndex and write them
	// through setConceptRelationships / setSchemaIndex -- never directly, except
	// in a test that has not started any goroutines.
	//
	// The lock exists because these stopped being boot-only state. Init wrote
	// them once, before the node served anything; since memql#3746 a concept
	// promote rewrites them on a RUNNING engine -- from the gRPC handler
	// goroutine that owns the promote, and from the authoring-promote bus
	// subscriber when a peer node broadcasts one -- while request goroutines are
	// reading them.
	conceptStateMu sync.RWMutex
	relationships  relationshipRegistry
	concepts       concept.Registry
	// conceptRegBroadcast fans registry-change deltas (concept add / remove) to
	// connected clients so a promote/demote is visible without a reconnect
	// (memql#4238). Lazily allocated via conceptRegBroadcaster() so a
	// hand-built test engine still broadcasts; see concept_registry_broadcast.go.
	conceptRegBroadcast     *conceptRegistryBroadcaster
	conceptRegBroadcastOnce sync.Once
	specs                   *SpecRegistry
	functions               *FunctionRegistry
	tools                   *ToolRegistry
	prompts                 *PromptRegistry
	agents                  *AgentRegistry
	seeds                   *SeedRegistry
	seedMaterializer        *SeedMaterializer
	providers               *ProviderRegistry
	// indexerOwners caches who the active owners are for the memory-search
	// indexer re-check (IndexerIsActiveOwner), per replica.
	indexerOwners ownerSetCache
	// memorySearchIndexed keeps the count of a memory-search vector table the
	// status reports (memory_search_world.go), per replica.
	memorySearchIndexed vectorCountCache
	// memoryIndexSources, when set, replaces the registered memory sources the
	// index job walks (memory_index_job.go). Nil in production; a db-gated test
	// sets it so its walk covers its own rows and not the shared database's.
	memoryIndexSources func() []MemorySource
	// memoryIndexAfterRunWrite, when set, is called right after the index job
	// writes one of its run rows. Nil in production; a db-gated test uses it to
	// land another replica's write at exactly that moment.
	memoryIndexAfterRunWrite func(MemoryIndexRun)
	voiceTransport           audio.RoomTransport
	askCoordinationPool      func() *sql.DB
	policies                 *PolicyRegistry
	// rules is the routing-rule corpus (epic memql#5127). Unpopulated until
	// the rule loader lands: every reader is nil-safe, and a nil registry
	// reports NOTHING rather than an empty set, so nobody can read "no rules
	// are loaded" off an engine that never had a loader wired.
	rules *RuleRegistry
	// languageLines is the declared language line of every domain of the tree
	// Init loaded (memql#5357), read through LanguageLineFor. Written by Init
	// alone, before any loader runs; nil on an engine that has not run it.
	languageLines LanguageLines

	// aiResolver is the router seam every model call in this package goes
	// through (epic memql#5127). Installed from app/; unwired it REFUSES
	// rather than falling back, because the fallback would be the registry
	// default this epic deletes. See ai_resolver.go.
	aiResolver aiResolverHolder

	// rbacCatalog is the resolved role + capability catalog (epic memql#5166),
	// published through an atomic pointer because every gate on every request
	// reads it without a lock and a reload swaps a fresh snapshot in. Nil until
	// the first successful load, which is exactly the window the compiled
	// mirror in component/auth answers. See rbac_catalog.go.
	rbacCatalog atomic.Pointer[rbacCatalog]
	// configSnapshot is the bus-distributed ConfigSnapshot that
	// backs ctx.config.* inside spec bodies. Optional; nil
	// resolves every allow-listed key to its zero value (sensitive
	// -> false, non-sensitive -> ""). Wired via SetConfigSnapshot
	// from app bootstrap.
	configSnapshot interface{} // *busv1.ConfigSnapshot, kept as interface{} to avoid an import cycle through engine.go itself.
	shapes         *ShapeRegistry
	schemaIdx      *schemaIndex
	db             *bun.DB
	dbGetter       func() *bun.DB // Function that returns current DB (handles reconnection)
	dbMu           sync.RWMutex
	initialized    bool
	config         engineConfig
	aiCacheConfig  aiCacheConfig
	cache          *resultCache
	aiRuntime      *aiRuntime
	// modelSeam records model calls for a work run and serves them back on
	// a replay (memql#4999). Its journal is nil until app/ wires one, and
	// nil is a working configuration: the engine then runs every call live
	// and journals nothing, which is what every binary that does not host
	// the work integration does.
	modelSeam               *modelSeam
	eventBus                *events.Bus
	serviceVersion          string
	builtinExecutorHandlers map[string]builtinExecutorHandler
	// builtinPreserveOrder lists the FQNs (integration.X.Y) whose
	// handlers return pre-ordered slices. Populated alongside
	// builtinExecutorHandlers at registration time; read from the
	// dispatch path to decide whether to stamp monotonic CreatedAt on
	// the returned nodes. See IntegrationCapability.PreserveOrder.
	builtinPreserveOrder map[string]bool
	integrations         *IntegrationRegistry
	// readinessNodeId / readinessNodeType name this node in the readiness
	// rows it writes. Set once by app/run.go from the same values the
	// startup event carries; empty until then, in which case the writer
	// falls back to MEMQL_NODE_ID and the resolved node type.
	readinessNodeId   string
	readinessNodeType string
	// readinessMemory is what THIS PROCESS remembers of the known readiness
	// verdicts it has evaluated, per module: with the standing rows, what
	// keeps a pass that could not evaluate from ever writing `unknown` over a
	// known verdict (D1 of the 2026-09-14 readiness-convergence record,
	// readiness_write.go).
	readinessMemory readinessMemory
	// readinessRecompute is this node's debounced rewriter, wired by
	// StartReadinessRecomputeSubscriber. Nil on a hand-built engine and on any
	// binary that has not started it, and every method on it is nil-safe --
	// a notification with nowhere to go is a no-op, not a panic.
	//
	// ATOMIC BECAUSE THE WRITE AND THE READS ARE ON DIFFERENT GOROUTINES.
	// `StartReadinessRecomputeSubscriber` assigns it during startup while the
	// providers-reload subscriber -- already running, started a few lines
	// earlier -- can call `NotifyReadinessRecompute` from its own goroutine on
	// any broadcast that arrives in that window. A plain field is a data race
	// there, and the race detector only sees it when the timing lines up,
	// which on a boot-ordering window is rarely.
	readinessRecompute atomic.Pointer[ReadinessRecomputeSubscriber]
	wiring             *bus.Wiring
	partition          string // active partition for data isolation
	metadataCollector  metadataCollectorInterface
	// logicRunner wires multi-step Logic dispatch through the
	// automation step runner. Set via SetLogicRunner from app bootstrap;
	// when nil, multi-step Logic invocations fall back to the
	// "function dispatcher does not support multi-step" error path so
	// stripped-down binaries that don't load automations still get an
	// actionable failure mode.
	logicRunner    LogicRunner
	scopedWorkflow ScopedWorkflowRunner
	scopedSnapshot ScopedSnapshotRunner
	// promotedAuthored records the (kind:name) of constructs promoted into the
	// shared registries via PromoteAuthoredConstruct, so re-promotion replaces
	// the prior promotion while a name a SEALED core construct owns is still
	// refused (core-first). Zero-value sync.Map is ready to use.
	//
	// Values are promotedMarker. Presence of the key is the promotion fact --
	// every core-first check reads only that -- and the marker carries the
	// promoted source's hash so the construct catalog can report one for a
	// construct that lives in no file (memql#3749).
	//
	// It also carries the concept RETIRED state, under the reserved
	// "conceptRetired:<canonicalId>" key namespace (memql#3756) -- see
	// authoring_concept_retire.go for why that fact belongs beside the promotion
	// marker rather than in a map of its own -- and the concept STAGED-DATA
	// state, under "conceptDataStaged:<canonicalId>" (epic memql#3974,
	// authoring_concept_staged.go), for the same reason. The two concept
	// namespaces are separate keys rather than two values of one, because a
	// concept can be in both states at once: retired to new writes, with the rows
	// it already holds still staged.
	promotedAuthored sync.Map
	// stagedAuthored holds the STAGED tier (epic memql#3928): durable authored
	// constructs registered OWNER-SCOPED rather than into the shared registries
	// above. A staged construct persists, is reviewable, and comes back at boot
	// -- session-define, minus dying with the connection -- but it resolves for
	// its author alone, because staging is exactly the promote path with the
	// cross-node broadcast omitted.
	//
	// ONE instance serves every owner, and that is not a shortcut:
	// AuthoredRuntimeRegistry is already keyed by (owner, kind, name) and
	// enumerates by owner, so a map of per-owner registries would add a second
	// place for the owner to be wrong without adding any isolation the key does
	// not already give.
	//
	// Nil until the first stage, and every READER must tolerate that -- the
	// overlay builders already short-circuit on a nil registry, which is the
	// same nil the session path passes when a stream has authored nothing.
	// stagedRegistry() is the write-side accessor that creates it.
	stagedAuthored *AuthoredRuntimeRegistry
	// stagedOnce guards the lazy construction of stagedAuthored. A sync.Once
	// rather than construction in New because *MemQLEngine is also built
	// directly as a struct literal (tests, BuildOfflineSense), and a field only
	// New initializes is a field that is nil on half the engines in the tree.
	stagedOnce sync.Once
	// stagedRows is the row store the staged tier's TRANSITIONS write through.
	// Nil means the production store (engineStagedStore over this engine).
	//
	// A seam, not a configuration knob -- the same shape and for the same reason
	// as conceptRowCount above: nothing sets it outside a test. It exists because
	// TRAINING IS A PROMOTE OVER A STAGED CONSTRUCT, so the promote path routes
	// into the staged transition, and that routing has to be exercisable by the
	// promote tests, which run against a fake store and no database at all.
	stagedRows stagedRowStore
	// conceptRowCount counts the rows stored under a concept, which is what
	// chooses between the two outcomes of a concept DEMOTE (memql#3756): rows
	// exist -> retire (still registered, rows readable, new writes refused);
	// zero rows -> remove (name freed). Nil means the production count --
	// countConceptRows, a direct storage read under no actor, for the reasons
	// set out at length in authoring_concept_retire.go.
	//
	// A seam, not a configuration knob: nothing sets it outside a test. It
	// exists because the retire-vs-remove DECISION is pure logic that has to be
	// exercised on every path reaching it (session demote, durable demote,
	// cross-node demote propagation) without each of those tests standing up a
	// database and writing rows into it to be counted.
	conceptRowCount conceptRowCounter
	// automationCataloger supplies the automations this node loaded to the
	// construct catalog. Automations are the one runnable kind the engine holds
	// no registry for; component/automations wires itself in here at bootstrap.
	// Nil on a binary with no scheduler, which then reports no automations.
	automationCataloger AutomationCataloger
	// automationGraphSource supplies the static loop graph over the
	// automations this node's scheduler registered, for the automationGraph
	// builtin (automation_graph_read.go, memql#5384). Wired at bootstrap via
	// SetAutomationGraphSource; nil on a binary with no scheduler, where the
	// builtin REFUSES rather than answering an empty graph.
	automationGraphSource AutomationGraphSource
	// loopStopRows reads the runs the loop protection stopped. Nil means the
	// production read, workRunsStoppedByLoops under the engine's own cluster
	// actor (readLoopStopRows). A seam, not a configuration knob: nothing
	// sets it outside a test, and it exists so the capability gate and the
	// projection can be exercised without a database.
	loopStopRows func(context.Context) ([]map[string]any, error)
	// authoredAudit is the sink authored-lifecycle audit events emitted from
	// INSIDE the engine reach v1:identity:auditEvent through -- currently the
	// breaking concept schema-change override (memql#3757). Wired at bootstrap
	// via SetAuthoredAuditSink; nil on a binary with no identity audit logger,
	// which then leaves only the WARN log. The activation path takes the same
	// sink type per-call on AuthoredRuntimeDeps because it is driven from the
	// app; this one is reached from the engine's own promote path, which has no
	// deps bundle to carry it.
	authoredAudit AuthoredAuditSink
	// arming is this node's half of the authored arm/disarm broadcast
	// (memql#6022, F1): the live authored-runtime deps a peer's activation is
	// armed into, and the lock that applies one broadcast at a time. Wired
	// via SetAuthoredRuntimeDeps; see authoring_arm_propagate.go.
	arming authoredArming
	// loadReport is the structured account of the DSL load pass built by
	// Init (epic #2351 / S2, memql#2357): every unified loader's skipped
	// constructs + the S5 uniqueness-gate duplicates. Init refuses to boot
	// the embedded core tree + registered packs when it has problems,
	// unless MEMQL_DSL_ALLOW_SKIPS is set. The post-Init durable-bundle
	// re-hydration path also records quarantines here (they do NOT fail
	// boot). Fresh per Init; nil before the first Init.
	loadReport *LoadReport
	// accountStamping is this node's copy of the cluster's account-stamping
	// switch: whether the write path records accountId on the rows it writes.
	// Off until AccountOwnershipRunner has read the switch as on, and never
	// cleared by it. Atomic because every write reads it while the runner's
	// goroutine sets it. See account_ownership_runner.go.
	accountStamping atomic.Bool
	// lookupTable is this node's copy of the lookup table's switch and key
	// states: whether a lookup served by memory_lookup reads the table or its
	// old index. Nil, as before the first reading, means the indexes. Set by
	// LookupTableRunner every few seconds; read by every lookup. See
	// lookup_table_runner.go.
	lookupTable atomic.Pointer[concept.LookupTableState]
	// unplacedRows is this node's copy of what the rule for rows with no
	// account decides on: how far the assignment job has judged each kind
	// (account_assignment_progress.verified_through) and who the primary
	// owner is. Nil, as before the first reading, means the rule is in force
	// for no kind. Set by AccountOwnershipRunner every few seconds; read once
	// by each request, at its first use (unplacedStateFor). See
	// unplaced_rows.go.
	unplacedRows atomic.Pointer[unplacedRowState]
	// accountParents remembers the account of rows other rows follow
	// (`@belongsTo(account, via=...)`), so a child write does not read its
	// parent every time. Only parents whose account is fixed once set are
	// remembered: engine-managed ones that carry no list of accounts. See
	// account_stamp.go.
	accountParents accountParentCache
	// authoredTrigger is what the trigger gate of authored automations keeps
	// between events: a memo per owner, renewed every two seconds, and the
	// resolvers integrations register for the automations they generate. See
	// AuthoredTriggerAllowed in client_boundary.go.
	authoredTrigger authoredTriggerState
}

// #250: the useLegacyMemqlParser field + UseLangparserRuntime
// setter + LangparserRuntimeEnabled getter are gone. Langparser is
// the sole runtime parser; there's nothing to toggle. The
// pre-#250 API was a soak-period rollback handle that the legacy
// parser deletion makes meaningless.

// LogicRunner is the cross-package bridge that lets the memql engine run a
// logic call: its statement body, compiled at load into Function.LogicBody
// (epic memql#5370), on the sequence runner an automation's statements run
// on. Implemented in component/automations (logic_runner.go); wired at app
// bootstrap.
type LogicRunner interface {
	RunLogicBody(ctx context.Context, fnName string, body []map[string]any, args map[string]any) (any, error)
}

const ComponentName = common.ComponentName("MemQLEngine")

// New constructs a MemQLEngine instance backed by the default implementation.
func New(db *bun.DB, args ...component.Arg) (*MemQLEngine, error) {
	return newEngine(db, true, args...)
}

// Validation engines allocate no serving cache and publish no metrics sources.
func newEngine(db *bun.DB, serving bool, args ...component.Arg) (*MemQLEngine, error) {
	cfg := loadEngineConfigFromEnv()
	aiCacheCfg := loadAICacheConfigFromEnv()
	cacheSize := cfg.CacheSize
	if !serving {
		cacheSize = 0
	}
	cache, err := newResultCache(cacheSize)
	if err != nil {
		return nil, fmt.Errorf("memory engine cache initialization failed: %w", err)
	}

	base, err := component.New(ComponentName, args...)
	if err != nil {
		return nil, err
	}

	// Export the result cache's counters on /metrics (memql#4532). The
	// cache owns the numbers (Ristretto's own Metrics); this hands the
	// scrape a way to READ them rather than a second place that counts
	// them. Registered here rather than in newResultCache so a nil cache
	// (CacheSize <= 0) registers nothing and contributes no series.
	if cache != nil {
		metrics.RegisterResultCacheStatsSource(func() metrics.CacheStats {
			s := cache.Stats()
			return metrics.CacheStats{
				Hits:        s.Hits,
				Misses:      s.Misses,
				KeysAdded:   s.KeysAdded,
				KeysEvicted: s.KeysEvicted,
				CostAdded:   s.CostAdded,
				CostEvicted: s.CostEvicted,
			}
		})
	}

	memql := &MemQLEngine{
		Component:     base,
		relationships: relationshipRegistry{},
		concepts:      nil,
		specs:         nil,
		schemaIdx:     nil,
		db:            db,
		initialized:   false,
		config:        cfg,
		aiCacheConfig: aiCacheCfg,
		cache:         cache,
		integrations:  newIntegrationRegistry(),
		// Always non-nil, so no call site has to nil-check the seam itself.
		// Its JOURNAL is what stays nil until app/ wires one.
		modelSeam: &modelSeam{},
	}
	memql.modelSeam.logger = memql.Logger

	if err := memql.Component.ConfigureLifecycle(
		component.WithRunHook(memql.run),
		component.WithOnStartedHook(memql.onStarted),
		component.WithOnStopHook(memql.onStop),
	); err != nil {
		return nil, err
	}

	return memql, nil
}

// SetLogicRunner wires the multi-step Logic dispatcher. Called from
// app bootstrap once the automations package's runner is constructed
// against the live step registry + evaluator. Set to nil to revert
// to the "multi-step bodies are not executable" error path.
func (e *MemQLEngine) SetLogicRunner(runner LogicRunner) {
	e.logicRunner = runner
}

// LogicRunner returns the wired runner (may be nil).
func (e *MemQLEngine) LogicRunner() LogicRunner {
	return e.logicRunner
}

// SetEventBus wires the event bus used for publishing events.
func (e *MemQLEngine) SetEventBus(bus *events.Bus) {
	e.eventBus = bus
	if e.aiRuntime != nil {
		e.aiRuntime.SetEventBus(bus)
	}
}

// EventBus returns the event bus used by the engine.
func (e *MemQLEngine) EventBus() *events.Bus {
	return e.eventBus
}

// SetPartition configures the active partition for data isolation.
// All queries and mutations will be scoped to this partition.
func (e *MemQLEngine) SetPartition(partition string) {
	e.partition = strings.TrimSpace(partition)
	if e.partition == "" {
		e.partition = "default"
	}
}

// Partition returns the engine's active partition.
func (e *MemQLEngine) Partition() string {
	if e.partition == "" {
		return "default"
	}
	return e.partition
}

// Tools returns the tool registry.
func (e *MemQLEngine) Tools() *ToolRegistry {
	return e.tools
}

// Functions returns the function registry.
func (e *MemQLEngine) Functions() *FunctionRegistry {
	return e.functions
}

// Concepts returns the concept registry.
func (e *MemQLEngine) Concepts() concept.Registry {
	return e.concepts
}

// Specs returns the spec registry.
func (e *MemQLEngine) Specs() *SpecRegistry {
	return e.specs
}

// Prompts returns the prompt registry.
func (e *MemQLEngine) Prompts() *PromptRegistry {
	return e.prompts
}

// Agents returns the agent registry populated by LoadUnifiedAgents
// at engine startup. Used by the `agent(name, args)` builtin's
// executor to resolve agent names to their compiled AgentDefinition.
func (e *MemQLEngine) Agents() *AgentRegistry {
	return e.agents
}

// Seeds returns the seed registry populated by LoadUnifiedSeeds at
// engine startup. The SeedMaterializer reads from this registry on
// the startup sweep + on v1:identity:user create events.
func (e *MemQLEngine) Seeds() *SeedRegistry {
	return e.seeds
}

// SeedMaterializer returns the materializer that turns registered
// seed declarations into rows. Start() should be invoked once the
// database is up + the engine's Execute path is functional; the
// callback for runtime user-create events is registered as part of
// Start.
func (e *MemQLEngine) SeedMaterializer() *SeedMaterializer {
	return e.seedMaterializer
}

// Shapes returns the shape registry.
func (e *MemQLEngine) Shapes() *ShapeRegistry {
	return e.shapes
}

// metadataCollectorInterface abstracts the metadata collector to avoid circular imports.
type metadataCollectorInterface interface {
	Collect(ctx context.Context) map[string]string
}

// SetMetadataCollector sets the metadata collector for enriching mutations with contextual metadata.
func (e *MemQLEngine) SetMetadataCollector(mc metadataCollectorInterface) {
	e.metadataCollector = mc
}

// resolveNamedShape looks up a named shape definition from the registry and
// converts its template into the compiled shapeTemplate type used at runtime.
// Shape definition templates contain string expressions like "node(\"id\")"
// that need to be parsed into shapeNodeFunc references.
func (e *MemQLEngine) resolveNamedShape(name string) (shapeTemplate, error) {
	if e.shapes == nil {
		return nil, fmt.Errorf("shape registry is not initialized")
	}
	def, ok := e.shapes.Get(name)
	if !ok {
		// Explicit cross-concept reference form `concept.name` (DSL grammar
		// redesign C2/#2043): a query/shape slot can qualify a shape that
		// belongs to ANOTHER concept as `<concept>.<shape>`. Shapes register
		// under their bare name, so strip the concept qualifier and retry.
		if i := strings.LastIndexByte(name, '.'); i >= 0 {
			if d2, ok2 := e.shapes.Get(name[i+1:]); ok2 {
				def, ok = d2, true
			}
		}
		if !ok {
			return nil, fmt.Errorf("shape template %q not found", name)
		}
	}
	if def.Template == nil {
		return nil, fmt.Errorf("shape template %q has no template definition", name)
	}
	return convertShapeDefinitionTemplate(def.Template)
}

// convertShapeDefinitionTemplate converts a ShapeDefinition template
// (map[string]any with string expression values like "node(\"id\")")
// into the compiled shapeTemplate type used at runtime.
func convertShapeDefinitionTemplate(tmpl map[string]any) (shapeTemplate, error) {
	result := &shapeObject{
		Fields: make(map[string]shapeTemplate),
	}
	for key, value := range tmpl {
		switch v := value.(type) {
		case string:
			// Parse string expressions like "node(\"id\")" or "node(\"payload.name\")"
			parsed, err := parseShapeExpressionString(v)
			if err != nil {
				return nil, fmt.Errorf("shape field %q: %w", key, err)
			}
			result.Fields[key] = parsed
		case map[string]any:
			// Nested object template
			nested, err := convertShapeDefinitionTemplate(v)
			if err != nil {
				return nil, fmt.Errorf("shape field %q: %w", key, err)
			}
			result.Fields[key] = nested
		default:
			result.Fields[key] = &shapeLiteral{Value: v}
		}
	}
	return result, nil
}

// parseShapeExpressionString parses a shape template expression string into
// a shapeTemplate. Accepts both forms a loaded ShapeDefinition.Template can
// carry:
//
//   - node("field") -- when the shape file is JSON (values arrive unescaped
//     after json.Unmarshal).
//   - node(\"field\") -- when the shape file is .memql (the relaxed parser
//     in shape_parser.go escapes embedded quotes so the raw slice is safe
//     as a JSON-string value).
//
// The unescape pass below normalizes the two paths to a single form before
// field extraction. Without it, the relaxed-parser form left `\"` in the
// extracted field name and every node() field silently rendered as nil at
// runtime, because names like `\"id\` didn't match any metadata field.
func parseShapeExpressionString(expr string) (shapeTemplate, error) {
	expr = strings.TrimSpace(expr)
	if expr == "" {
		return &shapeLiteral{Value: ""}, nil
	}

	// Normalize relaxed-parser escapes to the canonical form.
	expr = strings.ReplaceAll(expr, `\"`, `"`)

	// Handle node("field") or node("field1", "field2")
	if strings.HasPrefix(expr, "node(") && strings.HasSuffix(expr, ")") {
		inner := expr[5 : len(expr)-1] // strip node( and )
		inner = strings.TrimSpace(inner)
		if inner == "" {
			return &shapeNodeFunc{Fields: nil}, nil
		}
		// Parse comma-separated quoted field references
		var fields []FieldReference
		for _, part := range strings.Split(inner, ",") {
			part = strings.TrimSpace(part)
			// Strip quotes
			part = strings.Trim(part, "\"")
			if part == "" {
				continue
			}
			fields = append(fields, FieldReference{Raw: part, Parts: strings.Split(part, ".")})
		}
		return &shapeNodeFunc{Fields: fields}, nil
	}

	// Default: treat as literal string value
	return &shapeLiteral{Value: expr}, nil
}

// Integrations returns the integration registry.

// publishEvent emits an event to the event bus if configured.
func (e *MemQLEngine) publishEvent(topic string, kind events.Kind, payload map[string]any) {
	if e.eventBus == nil {
		return
	}
	event := events.NewEvent(topic, kind, payload)
	e.eventBus.Publish(event)
}

// publishGraphWriteEvent is publishEvent plus the acting identity stamped on
// the event envelope's Metadata (G4, memql#2366 / event-payload-binding ADR
// Decision 4), plus the run's cause when ctx carries one (component/events/
// cause.go, epic memql#5380). Automations read the actor as `event.actor.id`;
// emitters no longer need to hand-stamp a `triggeredBy` field into payloads
// for the envelope's benefit. Empty actorId degrades to a plain publishEvent.
//
// executeWrite / executeUpdate are the two callers -- every graph.node.created
// / .updated a write produces -- so a write made by an automation step always
// carries the run's cause forward onto what it caused, which is how a later
// automation triggered by that write can be judged against the same chain.
// ctx.Value has no branch here to get wrong either way: CauseFromContext
// answers ok=false for a plain context exactly as it does today, so a
// non-automation write (a person's, a Go-side publish with no run behind it)
// still publishes a root event.
func (e *MemQLEngine) publishGraphWriteEvent(ctx context.Context, topic string, kind events.Kind, payload map[string]any, actorId string) {
	if e.eventBus == nil {
		return
	}
	event := events.NewEvent(topic, kind, payload)
	if actorId != "" {
		event = event.WithMetadata("actor", actorId)
	}
	if cause, ok := events.CauseFromContext(ctx); ok {
		event = event.WithCause(cause)
	}
	e.eventBus.Publish(event)
}

// InvalidateCacheForConcept is the write path's ONE cache-invalidation
// seam (memql#4531): it evicts this node's dependent entries
// SYNCHRONOUSLY and then emits the dedicated cache-invalidation event
// (epic 5, issue 5.6 / memql#1970) on the separate
// cache.invalidate.<concept> channel for every OTHER replica. ONLY the
// result-cache evictor subscribes to that channel, and a single
// broadcast routing rule (cache.invalidate.*) forwards it to every node
// -- so cross-node eviction is decoupled from per-concept graph-write
// forwarding and carries zero side effects (no automations, no other
// consumers). The payload is just the concept; eviction is index-keyed
// off it.
//
// THE LOCAL EVICTION IS SYNCHRONOUS, AND THAT IS THE WHOLE POINT.
// events.Bus.Publish delivers to each subscriber in its OWN GOROUTINE
// (`go b.deliverEvent(...)`, component/events/bus.go), so the local
// subscriber's eviction is a RACE against the client's next read.
// Before memql#4531 that race was invisible because executeWrite also
// called a full cache.Clear() inline; removing the sledgehammer without
// replacing its synchrony would have introduced a read-your-writes
// regression on the writing node -- a client re-reading immediately
// after its own write could be served the pre-write result. Evicting
// here, inline, before executeWrite returns, closes that window: by the
// time the write's response is observable the dependent entries are
// already gone. The local subscriber still fires a moment later and
// finds nothing to do, which is a harmless no-op (evictConcept on an
// already-dropped index entry returns 0).
//
// Exported because the cross-replica invalidation gate lives in
// component/node (the only package that can reach BOTH this seam and
// the real routing rule it must prove), not because a test needs a back
// door: this is the same "invalidate the cache for a concept" capability
// executeWrite itself uses, called through the same function.
func (e *MemQLEngine) InvalidateCacheForConcept(concept string) {
	concept = strings.TrimSpace(concept)
	if concept == "" {
		return
	}

	// Local, synchronous, surgical. Index-keyed off the concept, so a
	// cached read of an UNRELATED concept survives the write -- which is
	// exactly what the removed full clear destroyed.
	if e.cache != nil {
		if evicted := e.cache.evictConcept(concept); evicted > 0 {
			metrics.ResultCacheInvalidationEviction(evicted)
			// e.Component != nil guards the deref: Logger is PROMOTED from
			// the embedded *Component, so reading it on an engine built
			// without one panics rather than yielding nil. Same guard the
			// invalidation subscriber carries, for the same reason.
			if e.Component != nil && e.Logger != nil {
				e.Logger.Debug("resultCache: evicted on local write",
					"concept", concept,
					"keysEvicted", evicted,
				)
			}
		}
	}

	e.publishEvent(
		events.TopicCacheInvalidateForConcept(concept),
		events.KindCacheInvalidate,
		map[string]any{"concept": concept},
	)
}

// emitQueryExecutedEvent emits a query executed event with timing and result info.
func (e *MemQLEngine) emitQueryExecutedEvent(startTime time.Time, result *ExecuteResult, cached bool) {
	if e.eventBus == nil {
		return
	}

	duration := time.Since(startTime)
	resultCount := 0
	if result != nil && result.Bundle != nil {
		resultCount = len(result.Bundle.Nodes)
	}

	e.publishEvent(
		events.TopicQueryExecuted,
		events.KindQueryExecuted,
		map[string]any{
			"durationMs":  duration.Milliseconds(),
			"resultCount": resultCount,
			"cached":      cached,
		},
	)
}

func (e *MemQLEngine) Execute(ctx context.Context, query string) (*ExecuteResult, error) {
	if scope, ok := ctx.Value(authoredExecutionKey{}).(authoredExecution); ok && scope.registry != nil && scope.registry.HasOwner(scope.owner) {
		if access, present := auth.AccessFromContext(ctx); present && access.UserId != "" && access.UserId == scope.owner {
			return e.ExecuteAuthored(ctx, query, scope.owner, scope.registry)
		}
	}
	return e.executeWith(ctx, query, e.functions, nil, false)
}

// executeWith is Execute with the function registry made explicit so the
// authored-overlay path (ExecuteAuthored) can resolve + run session-authored
// constructs by name. fns is used for parse-time classification/inlining and
// for the top-level mutation/logic dispatch; specOverlay (when non-nil) lets the
// same authored path resolve a session-authored spec referenced inside an
// authored query's filter -- core-first, owner-scoped, never-shadow (see
// buildAuthoredSpecOverlay + resolveAuthoredSpecOverlay). Everything else (db,
// cache, shapes, provenance) is unchanged. Execute delegates with e.functions
// and a nil specOverlay, so the default path is byte-for-byte the prior
// behaviour. allowInline (UTCP Tier-3 #1535) relaxes the inline-shape
// pre-rejection; default false everywhere else.
func (e *MemQLEngine) executeWith(ctx context.Context, query string, fns *FunctionRegistry, specOverlay map[string]*Spec, allowInline bool) (out *ExecuteResult, err error) {
	// Remote and authored owned tools reconstruct authority on the serving
	// node. Its provider guard is local; callbacks never travel through RPC.
	ctx = e.modelSeam.withProviderAdmission(ctx)
	startTime := time.Now()
	metricName := ""
	defer func() { metrics.QueryDuration(metricName, time.Since(startTime), err != nil) }()
	if err := auth.ValidateRoleTestContext(ctx); err != nil {
		return nil, err
	}

	// `took` MEANS THIS CALL, ON EVERY RETURN PATH (memql#4860).
	//
	// ExecuteResult stamps its clock in newExecuteResult -- wherever the
	// object is built -- and the gRPC layer turns that into ResultMeta.TookMs
	// after this function has returned. On the query path below the object is
	// built with the bundle already in hand, so the number excluded the
	// parse, the plan and the database round trip; the cache-hit return a
	// little further down handed back a stored answer whose clock was older
	// still. Re-basing here, once, is what makes the field answer one
	// question from all nine returns instead of a different one from each.
	//
	// A DEFER RATHER THAN NINE ASSIGNMENTS, and a named result to reach: the
	// returns are spread across the mutation, logic, builtin, literal, cache
	// and query branches, and a stamp added to eight of them is a stamp
	// somebody forgets on the ninth -- which is how the cache branch came to
	// report an age in the first place.
	defer func() { out.startedAt(startTime) }()

	// ONE MEMBERSHIP READ AND ONE GRANT READ PER REQUEST (epic memql#5295,
	// D9). The requires-capability gates run BEFORE the plan and mutation
	// executors install their scope memos, so without this a gated mutation
	// paid the membership read twice -- once for the gate, once for the
	// account scope. Installing both holders here is idempotent: every later
	// install finds them and hands the same resolution down.
	ctx = contextWithAccountScopeMemo(ctx, e)
	ctx = auth.ContextWithGrantMemo(ctx)

	if !e.canResolve() {
		return nil, ErrEngineNotInitialized
	}
	db := e.database()
	if db == nil {
		return nil, fmt.Errorf("memory engine database not configured")
	}

	// #2800: the origin is read ONCE here, from the context, and handed to
	// the (ctx-free) parse path. auth.OriginFromContext defaults to
	// OriginClient for an unstamped context, so every existing caller keeps
	// the restricted treatment until it explicitly opts in.
	origin := auth.OriginFromContext(ctx)

	// memql#3024: the ambient envelope is read ONCE here too, by the same
	// route and for the same reason as the origin above -- the parse path is
	// ctx-free, so a cond predicate rooted at `actor.` / `config.` /
	// `partition` / `now` can only resolve if the values are handed down.
	// Without it such a predicate falls through to a nil scope and takes the
	// else branch for every input: the silent constant memql#2962 is about,
	// surviving in the namespace that report's own motivation is about.
	//
	// buildAmbientEnvelope is built unconditionally (#2801), so an absent auth
	// context yields the DENYING envelope with every key present rather than
	// absent keys a negated predicate could read as true.
	ambient := buildAmbientEnvelope(ctx, e)

	// memql#4040: the explicitly staged-scoped read. Third value read ONCE here
	// from the context and handed to the ctx-free parse path, by the same route
	// and for the same reason as the origin and the ambient envelope above.
	//
	// The REFUSAL is separate from the RESOLUTION on purpose. stagedScopeFor
	// intersects the caller's declaration with their authorization and is what
	// makes the mechanism safe -- it answers the empty scope to an unauthorized
	// caller no matter which entry point they arrived through, including ones
	// that never call the line below. This call only upgrades that silence into
	// an error, because "you may not" and "nothing is staged" are answers a
	// caller must be able to tell apart.
	if err := e.refuseUnauthorizedStagedScope(ctx); err != nil {
		return nil, err
	}
	stagedScope := e.stagedScopeFor(ctx)

	plan, err := e.parseWithFunctionsAmbient(query, fns, specOverlay, allowInline, origin, ambient, stagedScope)
	if err != nil {
		return nil, err
	}
	metricName = plan.SourceFunction
	// THE SPEECH WORKER'S PIN (calls_worker_pin.go). A worker context may run a top-level
	// BUILTIN call and nothing else here: the builtin itself is then judged by name at
	// refuseBuiltinBelowRequiredCapability, where only the three processing builtins pass. A
	// query (including one that expands other constructs), a mutation, a logic or a literal
	// is refused before any gate a person's role could answer. (A top-level builtin's plan has
	// no SourceFunction, which is why the name is not read here.)
	if _, worker := auth.CallsWorkerFrom(ctx); worker {
		if _, isBuiltin := plan.Root.(*BuiltinFunctionExpression); !isBuiltin {
			return nil, fmt.Errorf("%s: a calls worker credential may run only callsProcessingRooms, callsProcessingLease and callsProcessingPublish", CodeCapabilityNotHeld)
		}
	}

	// SURFACE AUTHORIZATION (epic memql#4832, D6; epic memql#5166, D11).
	// Every construct this call expanded that declares an actor-rank floor
	// or a capability grant is checked against the live caller, HERE rather
	// than at expansion, because the plan is cached and shared and "this
	// caller cleared the floor" is not a property of a plan. Both, because a
	// construct may declare both and they compose; both at the PLAN level,
	// because a query that expands a gated construct must clear its gate
	// exactly as a direct call does.
	//
	// DIRECTLY AFTER THE PARSE, BEFORE ANY EARLY RETURN (epic memql#5296).
	// These two gates used to sit on the query path further down, below
	// seven branches that return without reaching it: a top-level builtin, a
	// literal, a collection method, a dot access, an arithmetic or comparison
	// fold, a date builtin -- so a `@requiresRank` or `@requiresCapability`
	// on a construct that expanded to one of those was recorded on the plan
	// and read by nothing. The grant enforcement probe found it: the
	// plan-expansion path refused and the direct path admitted everybody.
	// The logic and mutation dispatches below carry their own direct-call
	// gates, and record nothing here, so this is a no-op for them rather
	// than a second check.
	//
	// It refuses the call outright rather than narrowing it. A floor is a
	// statement about who may call, not about which rows come back -- and
	// an empty result would be indistinguishable from "there is nothing
	// here", which is exactly the answer a caller who may not reach the
	// surface should not be handed.
	if err := e.refusePlanBelowRequiredRank(ctx, plan); err != nil {
		return nil, err
	}
	if err := e.refusePlanBelowRequiredCapability(ctx, plan); err != nil {
		return nil, err
	}

	// Top-level multi-step Logic call: dispatch through the wired
	// LogicRunner. When no runner is wired (e.g. tests, stripped-down
	// binaries), surface an actionable error pointing at app bootstrap.
	if plan.LogicCall != nil {
		result, err := e.executeLogicFunctionCall(ctx, plan.LogicCall, fns)
		if err != nil {
			return nil, err
		}
		e.emitQueryExecutedEvent(startTime, result, false)
		return result, nil
	}

	// Top-level mutation function call: evaluate template and execute one insert.
	if plan.MutationCall != nil {
		// Disallow any query directives or modifiers around mutation calls.
		if plan.Timestamp != nil || plan.UseLatest || plan.Limit != nil || plan.Depth != nil || len(plan.Sort) > 0 ||
			len(plan.Fields) > 0 || plan.ShapeTemplate != nil || plan.PayloadSelect || (len(plan.Metadata.Fields) > 0 && !plan.Metadata.IncludeAll) {
			return nil, fmt.Errorf("mutation functions cannot be combined with query directives (sort/paginate/select/shape/asOf/withDepth)")
		}
		if len(plan.Mutations) > 0 || plan.Root != nil {
			return nil, fmt.Errorf("mutation function call cannot be combined with other query/mutation expressions")
		}
		result, err := e.executeMutationFunctionCall(ctx, plan.MutationCall, fns)
		if err != nil {
			return nil, err
		}
		e.emitQueryExecutedEvent(startTime, result, false)
		return result, nil
	}

	if len(plan.Mutations) > 0 {
		if plan.Root != nil {
			return nil, fmt.Errorf("MemQL query cannot mix insert() with filter/relationship expressions in this version")
		}
		if len(plan.Mutations) > 1 {
			return nil, fmt.Errorf("multiple insert() / update() mutations in a single MemQL query are not supported yet")
		}
		// Default provenance for raw insert()/update() calls -- not
		// wrapped in a named mutation, so attribute as a direct
		// engine-level insert against the concept. Higher-level
		// callers (e.g. tests that build a plan directly) should
		// stamp provenance themselves before reaching this branch.
		if provenance.FromContext(ctx).IsZero() {
			ctx = provenance.ContextWithProvenance(ctx, provenance.Direct("rawInsert:"+plan.Mutations[0].Concept))
		}
		return e.executeMutation(ctx, plan.Mutations[0])
	}

	// Top-level builtin call: a Logic whose body is a single
	// `return <builtin>({...})` expands at resolve time to a bare
	// BuiltinFunctionExpression at plan.Root. The query path below
	// would treat it as a filter and trip "expected collection
	// literal" at the SQL compile step, so dispatch it to the
	// builtin executor directly here -- same EXECUTOR the inline
	// expression evaluator uses (executor.go's
	// `case *BuiltinFunctionExpression`). The result is wrapped as
	// the function's return value, matching how
	// `executeLogicFunctionCall` packages a multi-step Logic's
	// output.
	//
	// ROW-AUTHZ (memql#3982). "Same executor" is not "same path", and the
	// difference was a live hole. The inline spelling returns its rows up
	// through evaluateExpressionSet, which applies filterRowAuthzSet; this
	// branch returns from executeWith directly and reached NEITHER
	// enforcement mechanism -- not the injection seam (enforceRowAuthzOnPlan
	// resolves the tier from plan.BoundConcept, and a builtin call binds no
	// concept), and not the row gate. So one builtin call was gated and the
	// identical call one syntactic level up was not. Most builtins return a
	// synthetic result envelope under a made-up concept and are unaffected,
	// but an integration capability is a builtin too and several read the
	// node store directly, handing back real graph rows under their real
	// concept. Gated here, before setOutput, with the traversal gate's
	// fail-closed semantics: nothing filtered and nothing was injected, so
	// there is no performed join for an undecidable tier to defer to.
	//
	// refuseRowAuthzWithoutActor (further down, on the query path) is
	// deliberately NOT run here, and the omission is the honest answer
	// rather than an oversight. It refuses a read whose INJECTED term would
	// compare an owner field against an empty caller identity and match
	// every row owned by nobody -- it guards `plan.RowAuthzInjected`, and
	// nothing was injected into this plan because there was no binding to
	// inject from. There is no term here to compare against an empty
	// identity. The anonymous caller is handled where it actually arises:
	// rowAuthzAdmits denies the owned tier outright when the actor is empty
	// (finding 4 on the row side), which is the check this branch now runs.
	if builtinCall, ok := plan.Root.(*BuiltinFunctionExpression); ok {
		nodes, err := e.evaluateBuiltinFunctionExpression(ctx, builtinCall, 0)
		if err != nil {
			return nil, err
		}
		result := newExecuteResult(nil)
		// Staged-DATA enforcement on the top-level builtin's own output
		// (memql#3983), stacked on the row-authz gate memql#3982 put here.
		// This is the seam that covers the 115 constructs memql#3981 measured
		// as binding NO concept: nothing was injected into this plan because
		// there was no binding to inject from, so the row gate is the whole of
		// the enforcement for them.
		result.setOutput(nodesToMap(e.filterStagedNodes(ctx, filterRowAuthzBuiltinNodes(ctx, nodes))))
		e.emitQueryExecutedEvent(startTime, result, false)
		return result, nil
	}

	// Top-level literal value: a Logic whose body returns a bare scalar /
	// arg path (e.g. `return args.event.topic` or `return 1`) resolves --
	// after function-call arg substitution folds the ArgRefExpression into
	// a concrete value, or after the parser reduces a quoted literal -- to a
	// *LiteralValueNode at plan.Root. There is no node-set to evaluate: the
	// scalar IS the result. Wrap it as the function's return value, the same
	// way the BuiltinFunctionExpression branch above and
	// executeLogicFunctionCall package a Logic's output. Without this branch
	// the literal falls through to the node-set evaluator
	// (evaluateExpressionSetWithContext), which has no LiteralValueNode case
	// and fails the whole call with "unsupported expression node
	// *memql.LiteralValueNode" -- the memql#1705 consolidateMemory
	// dry-run failure. (#1090 short-circuits the bare-literal case earlier in
	// the LogicRunner; this is the engine-level backstop that also covers the
	// single-return logic path, which never routes through the LogicRunner.)
	if literal, ok := plan.Root.(*LiteralValueNode); ok {
		result := newExecuteResult(nil)
		result.setOutput(literal.Value)
		e.emitQueryExecutedEvent(startTime, result, false)
		return result, nil
	}

	// Top-level collection-method chain (Story 4 / #2302 / ADR §2.2): a
	// Logic whose body is a single `return args.X.where(...).count()`
	// expands -- after the receiver's ArgRefExpression folds to a concrete
	// collection literal -- to a *CollectionMethodExpression at plan.Root.
	// The chain is evaluated in-memory here and wrapped as the function's
	// return value, the same way the BuiltinFunctionExpression and
	// LiteralValueNode branches above package a Logic's output.
	if collExpr, ok := plan.Root.(*CollectionMethodExpression); ok {
		val, err := evaluateCollectionMethodExpression(collExpr, nil)
		if err != nil {
			return nil, err
		}
		result := newExecuteResult(nil)
		result.setOutput(val)
		e.emitQueryExecutedEvent(startTime, result, false)
		return result, nil
	}

	// Top-level dot access (#2542 item 4): a Logic whose body is a single
	// `return args.rows.first().createdAt` resolves -- after the receiver's
	// ArgRefExpression folds to a concrete collection literal -- to a
	// *DotAccessExpression at plan.Root. Evaluated in-memory (the object is
	// a call result, never a SQL-compilable filter) and wrapped as the
	// function's return value, like the CollectionMethodExpression branch
	// above. An empty collection's .first() yields nil, so the field access
	// returns a clean nil rather than erroring.
	if dotExpr, ok := plan.Root.(*DotAccessExpression); ok {
		val, err := evalCollScalar(dotExpr, nil, nil)
		if err != nil {
			return nil, err
		}
		result := newExecuteResult(nil)
		result.setOutput(val)
		e.emitQueryExecutedEvent(startTime, result, false)
		return result, nil
	}

	// Top-level arithmetic (#2316): a Logic whose body is a single
	// `return args.a + args.b` resolves -- after expandExpressionWithArgs
	// folds the operand ArgRefExpressions into concrete literals -- to a
	// *ArithmeticExpression at plan.Root. There is no node-set to evaluate:
	// the computed scalar IS the result. Evaluated in-memory and wrapped as
	// the function's return value, like the LiteralValueNode and
	// CollectionMethodExpression branches above.
	if arithExpr, ok := plan.Root.(*ArithmeticExpression); ok {
		val, err := evalCollScalar(arithExpr, nil, nil)
		if err != nil {
			return nil, err
		}
		result := newExecuteResult(nil)
		result.setOutput(val)
		e.emitQueryExecutedEvent(startTime, result, false)
		return result, nil
	}

	// Top-level expression-led comparison (#2542 item 5 residual): a Logic
	// whose body is a single `return (args.a - args.b) > 0` resolves -- after
	// expandExpressionWithArgs folds the operand ArgRefExpressions into
	// concrete literals -- to a *BinaryComparisonExpression at plan.Root. The
	// computed boolean IS the result; evaluate it in-memory and wrap it as the
	// function's return value, like the ArithmeticExpression branch above.
	if cmpExpr, ok := plan.Root.(*BinaryComparisonExpression); ok {
		val, err := evalCollScalar(cmpExpr, nil, nil)
		if err != nil {
			return nil, err
		}
		result := newExecuteResult(nil)
		result.setOutput(val)
		e.emitQueryExecutedEvent(startTime, result, false)
		return result, nil
	}

	// Top-level date/duration builtin (#2541): a Logic whose body is a single
	// `return addDuration(args.start, "P1D")` resolves -- after
	// expandExpressionWithArgs folds the operand ArgRefExpressions and
	// short-circuits the builtin call -- to a *FunctionCallExpression naming
	// a date builtin at plan.Root. Evaluated in-memory and wrapped as the
	// function's return value, like the ArithmeticExpression branch above.
	//
	// The same plan-root branch also serves a single-return `return cond(...)`
	// (#2542 item 2): expandExpressionWithArgs short-circuits the cond call and
	// folds its branch operands, so a cond wrapping a collection chain resolves
	// in-memory here.
	// coalesce / concat (#2870) join cond here for the same reason: a logic body
	// whose single statement is `return args.gate.passed ?? false` leaves a
	// coalesce call at plan.Root and evaluates in-memory exactly as cond does.
	if callExpr, ok := plan.Root.(*FunctionCallExpression); ok && (IsDateBuiltin(callExpr.Name) ||
		callExpr.Name == "cond" || callExpr.Name == "coalesce" || callExpr.Name == "concat") {
		val, err := evalCollScalar(callExpr, nil, nil)
		if err != nil {
			return nil, err
		}
		result := newExecuteResult(nil)
		result.setOutput(val)
		e.emitQueryExecutedEvent(startTime, result, false)
		return result, nil
	}

	if plan.Root == nil {
		return nil, fmt.Errorf("query must include at least one filter or relationship expression")
	}

	// Row-authz enforcement, the half that needs the request context
	// (memql#3172 finding 4): an owned tier injected against a caller
	// with no identity would compare `ownerUserId == ''` and MATCH every
	// row stored with an empty owner. Refused here, where the actor is
	// readable, rather than degraded into a filter that quietly returns
	// somebody's rows to nobody in particular.
	// CONNECTOR RELAXATION (epic memql#4378, D4), before the refusal
	// below and before the read runs. enforceRowAuthzOnPlan takes no
	// context (ruled in memql#3976), so it ANDs a mirror's declared tier
	// into the plan even when the caller is the very connector the
	// concept names -- and the connector then reads ZERO ROWS from the
	// mirror it maintains. An empty result, not an error, which reads
	// exactly like "the mirror is empty".
	relaxRowAuthzForConnector(ctx, plan)

	if err := refuseRowAuthzWithoutActor(ctx, plan); err != nil {
		return nil, err
	}

	// The surface floors -- @requiresRank and @requiresCapability -- were
	// checked HERE until memql#5296 and are now checked directly after the
	// parse above, before the seven early-return branches this line sits
	// below. See the comment there for what the old placement missed.

	// ANONYMOUS READS (epic memql#4541, D4). The row gate is what makes the
	// public tier correct -- it denies every row a non-public read could
	// return, including the undeclared concepts that admit everyone else.
	// This is the plan-level half, and it exists so a refused anonymous read
	// is an ERROR rather than a query that runs, scans and comes back empty:
	// empty is indistinguishable from "there is nothing here", and it would
	// make an unauthenticated visitor a free way to drive arbitrary reads.
	if err := refuseNonPublicReadForAnonymous(ctx, plan); err != nil {
		return nil, err
	}

	// Record HOW this read resolved its concept, for the row gate
	// downstream (memql#3350). A plan with no declared binding is a raw
	// client-supplied query string -- the generic concept browse -- and
	// the row gate is the only enforcement it gets, since filter
	// injection above resolves from plan.BoundConcept and therefore does
	// nothing for it.
	//
	// Stamped HERE so "unbound" means exactly what enforceRowAuthzOnPlan
	// means by it: one field, read at one seam, rather than two places
	// re-deriving boundness and drifting.
	ctx = contextWithRowAuthzBinding(ctx, plan.BoundConcept)

	// One rank resolution for this whole read (epic memql#4832, D2).
	//
	// Stamped at the same seam and for the same reason as the binding
	// above: the rank rules have a pushed-down half and a per-row half,
	// and they must answer from ONE resolution or a paginated read drops
	// rows its own WHERE clause selected -- which the cursor logic reads
	// as exhaustion. Installing the memo here, above both, is what makes
	// that structural instead of conventional.
	ctx = contextWithRankScopeMemo(ctx, e)
	// The account grant's own memo, installed here for exactly the reason
	// above: the WHERE clause and the per-row egress gate must answer from
	// ONE resolution, or a paginated read drops rows its own filter
	// selected and the cursor reads that as exhaustion.
	ctx = contextWithAccountScopeMemo(ctx, e)

	effectiveTimestamp := plan.Timestamp

	limit := e.effectiveWindow(plan.Limit, e.defaultListLimit(plan))
	depth := e.effectiveDepth(plan.Depth)
	// fresh_read.go. The depth is part of the cache key, so a shallow bundle cannot answer
	// a read that wants the relationships.
	if RootsOnlyReadFromContext(ctx) {
		depth = 0
	}

	sorter, err := compileSortFields(plan.Sort)
	if err != nil {
		return nil, err
	}
	if sorter.needsFullScan() && plan.BoundConcept != "" {
		concept, err := e.concepts.Get(plan.BoundConcept)
		if err != nil {
			return nil, err
		}
		if err := sorter.enablePayloadKeyset(concept); err != nil {
			return nil, err
		}
	} else if sorter.needsIntrinsicValueKeyset() {
		if err := sorter.enablePayloadKeyset(nil); err != nil {
			return nil, err
		}
	}

	// Keyset cursor (5.12): lift an opaque inbound cursor from the request
	// context onto the plan, decode it against the query's sort signature, and
	// stash the resolved keyset position so the executor pushes a
	// `WHERE (createdAt, id) <keyset> (?, ?)` predicate into SQL. A cursor
	// minted under a different ordering is rejected with a typed error rather
	// than silently returning a wrong page. A continuation supersedes the
	// first-page LIMIT window.
	if plan.After == nil {
		if c := cursorFromContext(ctx); c != "" {
			plan.After = &c
		}
	}
	keysetActive := false
	if plan.After != nil && strings.TrimSpace(*plan.After) != "" {
		pos, decErr := decodePageCursor(*plan.After, sorter)
		if decErr != nil {
			return nil, decErr
		}
		eligible, _ := keysetEligibleSort(sorter)
		if eligible {
			ctx = contextWithKeyset(ctx, pos)
			keysetActive = true
		}
	}

	// #1730: aggregate count directive. The query was authored with a
	// `count` clause (no shape), so return a self-describing {count: N}
	// envelope computed server-side instead of materializing rows. The
	// count reflects the deduped, latest-version, post-filtered set --
	// the same pipeline normal queries use -- because a raw SQL COUNT(*)
	// would over-count under the time-series versioning model (multiple
	// versions per id) and skip the in-process post-filter / actor folds.
	if plan.Count {
		if plan.Refine != nil {
			// count aggregates in SQL and reads no page for refine to run
			// over; the struct-form rewriter refuses the pair, and a raw
			// query string reaching here is refused on the same terms.
			return nil, fmt.Errorf("refine cannot be combined with count: count reads no page for refine to run over")
		}
		return e.executeCountPlan(ctx, plan, effectiveTimestamp, sorter, startTime)
	}

	var cacheKey string
	var cacheEpoch uint64
	// NOT cached when the query refines (memql#5366). The refine lambda reads
	// bindings the plan signature does not carry -- the call's arguments,
	// the actor, the clock -- and its answer changes with them while plan.Root
	// does not, so a cached page would be served to a call it does not answer.
	// A refined query is a bounded page read by construction; the cache buys
	// it little and would cost correctness.
	//
	// NOR when the caller asked for a fresh read (fresh_read.go, memql#5431):
	// a read-modify-write under a cross-replica lock must see what the
	// previous holder committed, and this node's cache hears about that only
	// through an asynchronous broadcast. Neither consulted nor filled.
	useCache := e.cache != nil && len(plan.Mutations) == 0 && plan.Refine == nil && !FreshReadFromContext(ctx)
	signature := e.planCacheSignature(ctx, plan)
	fieldSignature := projectionSignature(plan.Fields, plan.ConceptFields, plan.Metadata)
	// Resolve named shape reference to a compiled template.
	if plan.ShapeTemplateName != "" && plan.ShapeTemplate == nil {
		resolved, resolveErr := e.resolveNamedShapeForContext(ctx, plan.ShapeTemplateName, plan.SourceFunction)
		if resolveErr != nil {
			return nil, resolveErr
		}
		plan.ShapeTemplate = resolved
	}

	shapeSignature := "graph-bundle"
	if plan.ShapeTemplate != nil {
		shapeSignature = shapeTemplateSignature(plan.ShapeTemplate)
	}
	if useCache {
		// Keyset cursor (5.12 / 5.5): the cursor identifies which page of a
		// paginated query this call wants. Two different pages of the same
		// `@cache`'d query share every other key field (query / sort / limit
		// / shape / ...), so without the cursor they collide on a single
		// cache entry and page 2 would be served the cached page-1 rows. Fold
		// the resolved cursor token into the cache key so each page is keyed
		// independently. Non-paginated reads carry an empty token.
		cursorKey := ""
		if plan.After != nil {
			cursorKey = strings.TrimSpace(*plan.After)
		}
		cacheKey = e.cacheKey(signature, effectiveTimestamp, limit, depth, sorter.signatureValue(), fieldSignature, shapeSignature, cursorKey)
		// Per-query hit/miss (memql#4532). Recorded HERE, on both
		// branches of the same lookup, so the two series can never
		// disagree about what counted as a cacheable read -- the
		// question an operator asks ("what is THIS query's hit ratio")
		// is only answerable if the denominator is the reads that were
		// actually eligible for the cache.
		if cached, ok := e.cache.get(cacheKey); ok {
			metrics.ResultCacheQueryRead(plan.SourceFunction, true)
			e.emitQueryExecutedEvent(startTime, cached, true)
			return cached, nil
		}
		metrics.ResultCacheQueryRead(plan.SourceFunction, false)
		cacheEpoch = e.cache.snapshot()
	}

	page, err := e.evaluateExpression(ctx, plan.Root, effectiveTimestamp, limit, sorter)
	if err != nil {
		return nil, err
	}

	// The refine clause (memql#5366): the in-process predicate over the page
	// SQL just read, between the read and the bundle (refine.go). The page
	// itself is kept for the cursor below.
	nodes := page
	if plan.Refine != nil {
		nodes, err = e.applyRefine(ctx, plan.Refine, plan.SourceFunction, page)
		if err != nil {
			return nil, err
		}
	}

	bundle, err := e.buildGraphBundle(ctx, nodes, depth, effectiveTimestamp)
	if err != nil {
		return nil, err
	}

	result := newExecuteResult(bundle)

	// Keyset cursor (5.12): when paginating and the page came back full, mint a
	// nextCursor from the last row's keyset position so the caller can continue.
	// An exhausted set (a short page) leaves the cursor empty. Only emit for
	// keyset-eligible orderings; payload-sorted full-scan queries fall back to
	// the in-memory path and carry no SQL keyset cursor.
	//
	// The SQL PAGE decides, not what refine kept: a page refine thinned (or
	// emptied) still continues from the last row the database returned, so a
	// caller paging through a refined query never skips the rows that follow.
	if limit > 0 && len(page) >= limit {
		// A full bounded page cannot prove exhaustion, even when its sort
		// cannot produce a cursor. Callers requiring a complete traversal
		// must refuse that boundary instead of accepting a truncated set.
		result.SetHasMore(true)
		if eligible, _ := keysetEligibleSort(sorter); eligible && (keysetActive || plan.After != nil || len(plan.Sort) > 0 || plan.Limit != nil) {
			if next, encErr := encodePageCursor(page[len(page)-1], sorter); encErr == nil {
				result.SetCursor(next)
			}
		}
	}

	applyPlanProjection(result.Bundle, plan)
	if plan.ShapeTemplate != nil {
		var specs map[string]*Spec
		if e.specs != nil {
			// LookupIndex, not Snapshot (memql#3897): this map is KEYED into by
			// a bare spec name written in a filter conjunct, which is the
			// documented authoring surface -- so it needs both spellings.
			specs = e.specs.LookupIndex()
		}
		shaped, err := applyShapeTemplate(ctx, result.Bundle, plan.ShapeTemplate, e.aiRuntime, specs)
		if err != nil {
			return nil, err
		}
		result.setOutput(shaped)
		result.setIncludeBundle(plan.IncludeBundle)
	}

	if useCache && result.Bundle != nil {
		if ttl := e.cacheTTLForBundle(result.Bundle, plan.CacheHints); ttl > 0 {
			// Record the concept(s) this result depends on so a write to
			// any of them evicts the key (5.4, via the cache.invalidate.*
			// channel). Only cache when we can name at least one dependency
			// concept -- an un-invalidatable cached result would go stale on
			// the next write with no way to drop it.
			deps := dependencyConceptsForResult(plan, result.Bundle)
			// 5.6 default-on (memql#1970): never default-cache a result that
			// depends on a denylisted concept (auth/identity must read live).
			// An EXPLICIT positive @cache(ttl=N) still wins -- the author
			// opted in knowingly -- so the denylist gates only the no-hint
			// default path. plan.CacheHints is non-empty iff the query
			// carried @cache.
			denylisted := anyConceptCacheDenylisted(deps)
			explicitHint := len(plan.CacheHints) > 0
			// Nor a result decided by the rule for rows with no account on a
			// cut this node has replaced since the request took it: the node
			// evicted the kinds whose cut moved when it read the new state,
			// and this fill would put one back under a key that names no cut
			// (unplacedStateStillCurrent).
			if len(deps) > 0 && (explicitHint || !denylisted) && e.unplacedStateStillCurrent(ctx, deps) {
				e.cache.setAt(cacheKey, result, ttl, deps, cacheEpoch)
			}
		}
	}

	// Emit query executed event
	e.emitQueryExecutedEvent(startTime, result, false)

	return result, nil
}

// planCacheSignature renders the query half of the result-cache key.
//
// CORRECTNESS for default-on caching (epic 5, issue 5.6 / memql#1970):
// the canonical signature renders an actor reference identically for
// every caller (the userId/role resolves later and never reaches the
// signature). An owned query (`payload.ownerUserId == actor.userId`)
// would otherwise collide across users and serve caller B caller A's
// rows. When the plan depends on the actor, the resolved actor identity
// is folded into the signature so each caller keys independently.
// Actor-independent reads keep one shared key across callers.
//
// ROW-AUTHZ (memql#3172 finding 2): an enforced plan is actor-dependent
// BY CONSTRUCTION, so the flag folds the caller in on its own rather
// than relying on the injected node landing somewhere
// planReferencesActor happens to walk. That reliance is what made the
// refused attempt a cross-user leak: caching is default-on with a 60s
// TTL and a `v1:identity:`-only denylist, and on main the same query
// returns every row to everyone -- so it is enforcement that creates the
// divergence a shared key then serves.
func (e *MemQLEngine) planCacheSignature(ctx context.Context, plan *QueryPlan) string {
	if plan == nil || plan.Root == nil {
		return ""
	}
	signature := canonicalExpression(plan.Root)
	if scope := currentWorkScope(ctx); scope != "" {
		signature = "workScope:" + scope + "\x1f" + signature
	}
	if plan.RowAuthzInjected || plan.RowAuthzRelaxedForConnector || e.planReferencesActor(plan.Root) || planIsUnbound(plan) {
		signature = "actor:" + actorCacheKeyComponent(ctx) + "\x1f" + signature
	}
	// An explicitly staged-scoped read must not share a cache entry with an
	// ordinary one (memql#4040), and the reason is narrower and nastier than it
	// looks. staged_enforce.go argues that the injected conjunct is part of
	// plan.Root, so a staged and an unstaged read cannot collide -- true, until
	// a SCOPE covers every staged concept. Then there is nothing left to
	// exclude, the predicate is EMPTY, and plan.Root is byte-identical to what
	// an ordinary caller produces when nothing is staged at all. The operator's
	// staged-inclusive result would be cached under that signature and served to
	// the next caller: every gate correct, rows published anyway.
	//
	// Same reasoning as planIsUnbound above (memql#3350) -- the row gate makes
	// the result caller-dependent, so the key has to be. Appended ONLY for a
	// non-empty scope, so every ordinary read's key is byte-identical to what it
	// was before this term existed.
	if scope := e.stagedScopeFor(ctx); !scope.IsEmpty() {
		signature = "stagedScope:" + scope.signature() + "\x1f" + signature
	}
	// A RANK TERM NEEDS MORE THAN THE ACTOR IN THE KEY (epic memql#4832).
	//
	// Every other caller-dependent term above is a fact about WHO is
	// asking, so keying on the actor identifies the answer. A rank term is
	// not: it is a fact about everybody ELSE's roles. Promoting a
	// colleague changes what this actor may see WITHOUT changing who this
	// actor is, so an actor-only key would serve the pre-promotion answer
	// for the rest of the TTL -- stale in the direction of showing too
	// much, which is the one direction this must never be stale in.
	//
	// Appended only when the plan actually carries a rank term, so every
	// other read's key is byte-identical to what it was before.
	if treeHasRankScope(plan.Root) {
		signature = "rank:" + e.rankScopeFor(ctx).fingerprint + "\x1f" + signature
	}
	// The account grant's fingerprint, on the same terms: adding somebody to
	// a group changes what they may see without changing who they are, so a
	// key built from the actor alone would serve them the plan resolved
	// before they were a member -- for the rest of the TTL, and stale in the
	// direction of showing too little. Appended only when the plan carries
	// an account term, so every other read's key is byte-identical.
	if treeHasAccountScope(plan.Root) {
		signature = "account:" + e.accountScopeFor(ctx).fingerprint + ":" + e.accountAccessFingerprint(ctx) + "\x1f" + signature
		// The account-row arm (InAccount) lowers to the caller's own client
		// accounts. A place given or removed changes that answer without
		// changing who the caller is or writing the account concept, so the
		// key carries a digest of the caller's account=role pairs. Only on a
		// tree carrying that arm (reads of v1:accounts:account), so every other
		// read's key stays byte-identical and pays no extra read; and absent
		// for a caller the arm lowers to false for (clientAccountRolesFingerprint).
		if treeHasAccountInRow(plan.Root) {
			if digest := e.clientAccountRolesFingerprint(ctx); digest != "" {
				signature = "clientAccounts:" + digest + "\x1f" + signature
			}
		}
	}
	if treeHasAccountScope(plan.Root) || planIsUnbound(plan) {
		signature = "organization:" + e.organizationAuthorizationFingerprint(ctx) + "\x1f" + signature
	}
	// THE CLIENT BOUNDARY'S ANSWER (client approval design, step 1;
	// clientBoundaryFingerprint). Last, and on EVERY plan of a caller the
	// boundary judges, bound or not and whatever it reads: an expansion from a
	// kind with no boundary can reach a client's rows, and the row gate drops
	// them per caller, so no plan of theirs can be shared on the strength of
	// its own nodes. The term names the person, each account they may reach
	// with the role it gave them, and the unattended mark: being added to an
	// account or removed from it changes the answer without changing who the
	// caller is or writing the kind read, and the next read must miss
	// (TestBeingAddedOpensTheClientsRowsOnAnotherReplica). It is computed from
	// the actor's one answer for the request, the one its predicates are
	// lowered from (allowedSetFor), so the key always names the set the
	// cached rows were read with. A caller the boundary does not judge gets no
	// `boundary:` term, so their entries are shared exactly as they were
	// before the boundary: the plan text a key is built from does gain the
	// boundary node, lowered to an empty AND child for every such caller, but
	// it gains it for all of them alike and so splits no entry
	// (TestAnUndeclaredKindIsCutForAJudgedReaderOnly).
	//
	// The term also keys the CLUSTER-OWNER ARM INSIDE A CLIENT ACCOUNT
	// (client_boundary_cluster_owner.go), which needs no term of its own: its
	// node lowers by whether the boundary judges the caller, which this term
	// states by being there, by the role on the context, which the actor
	// term carries on every read of a kind with a tier, and, on the owner
	// role's operator records (the owner's decision "Option A"), by whether
	// the caller acts in the owner role by their stored role, which this term
	// names: a demoted owner whose session still says owner keeps his id, his
	// places and the actor term, and must miss
	// (TestTheClusterOwnerArmsKeyMovesWithTheJudgedAnswer,
	// TestADemotedOwnerWhoseSessionStillSaysOwnerGetsNothing).
	//
	// THE RULE FOR ROWS WITH NO ACCOUNT (client approval design, step 3;
	// unplacedFingerprint) comes before it. The rule decides a row by the job's
	// progress, read from this node's copy, and by whether it binds the reader,
	// and the actor says neither: the job's next pass changes what a reader may
	// read without changing who they are, and the primary owner and the cluster
	// read leftovers that a reader the rule binds must not be served under a
	// key they share. So a reader the rule binds gets the term on every plan
	// while the rule is in force for any kind, an expansion reaching kinds the
	// plan does not name, and the term names each ruled kind of the tree with
	// the cut its lowered node compares, so a bound read's key moves with the
	// job's progress (TestTheBoundReadsKeyNamesItsKindsCut). A kind the tree
	// does not name is evicted from this node's cache when its cut moves
	// instead (evictUnplacedKindsThatMoved). A reader the rule exempts, and
	// everybody while it is in force for no kind, gets no term, so their keys
	// are what they were before the rule; two readers it binds share an entry
	// wherever they did before (TestAnUndeclaredKindsLeftoverIsThePrimaryOwnersOnly).
	if fp := e.unplacedFingerprint(ctx, plan.Root); fp != "" {
		signature = "unplaced:" + fp + "\x1f" + signature
	}
	// THE SHARED CALENDAR'S ANSWER (account_calendar.go; calendarFingerprint),
	// on a plan that carries its node: the calendars the reader may read, from
	// the list the node was lowered from. A place in an account, or Calendar
	// in it, given or taken away changes that answer without changing who the
	// reader is or writing the kind, and the terms above do not always move
	// with it: a place in an account's own group, for somebody whose scope
	// already names the account through another of its groups, changes
	// neither their scope nor their app decisions
	// (TestTheCalendarKeyNamesTheCalendarsAPersonMayRead). The cluster's own
	// actors and the operator credential, whom the rule does not bind, get no
	// term.
	//
	// AN UNBOUND READ GETS THE TERM TOO. It carries no node, but the rule still
	// decides its rows: the row gate asks calendarRowAllowed of every event it
	// returns. Keyed without the term, it relied on the organization
	// fingerprint, which does not move when a person whose scope already names
	// an account is given a place in it, so an entry cached without the
	// account's events was served after the place until it expired (review R1,
	// finding F2; TestAnUnboundReadOfTheSharedCalendarMissesOnceAPlaceIsGiven).
	// It costs one memoised calendarReadAccounts per unbound read of a person
	// the rule binds, and nothing for anybody else.
	if treeHasCalendarRule(plan.Root) || planIsUnbound(plan) {
		if fp := e.calendarFingerprint(ctx); fp != "" {
			signature = "calendar:" + fp + "\x1f" + signature
		}
	}
	if fp := e.clientBoundaryFingerprint(ctx); fp != "" {
		signature = "boundary:" + fp + "\x1f" + signature
	}
	return signature
}

// planIsUnbound reports whether the plan resolved no declared concept
// binding -- a raw client-supplied query string.
//
// It is a CACHE-KEY input because such a read is now actor-dependent
// (memql#3350). Neither existing condition catches it: filter injection
// resolves from plan.BoundConcept, so an unbound plan never sets
// RowAuthzInjected, and the raw browse string
// (`sort(paginate(concept==v1:identity:user, 200), ...)`) references no
// actor for planReferencesActor to find. The row gate nonetheless drops
// rows from it per caller, so without this term one caller's result is
// cached and served to the next -- an admin's full user list handed to a
// reader, which is the exact hole the gate exists to close, reopened one
// layer up.
//
// Keyed on boundness rather than on "does this query touch a PII
// concept", deliberately. Answering the narrower question needs
// extractConceptFromExpression, which memql#3172 finding 1 records as
// unreliable by construction -- it answers "" for a top-level `||`, a
// negated concept, or a row named by id, so a cache key resting on it
// would fail OPEN on precisely the spellings that motivated the row gate.
// Boundness is a single field the planner already computed. The cost is
// cache-key granularity on the raw-query surface, which is the operator
// inspector path, not a hot path.
func planIsUnbound(plan *QueryPlan) bool {
	return plan != nil && strings.TrimSpace(plan.BoundConcept) == ""
}

// executeCountPlan computes a numeric {count: N} aggregate for a query
// authored with the `count` directive (#1730). It runs the same
// dedup + latest-version + post-filter pipeline a normal query uses
// (via evaluateExpressionSet), then returns the cardinality of the
// matching set rather than the rows. We fetch up to MaxWindow
// candidates so the count is not silently capped at the smaller
// default page size (MaxResults) the row path uses. A true SQL-pushdown
// COUNT(*) is a future optimization; a source that reaches its window
// is reported as atLeast even when later filtering makes the result short. It cannot be
// a naive COUNT because the versioned hypertable stores multiple rows
// per id and the latest-version re-filter happens in Go.
func (e *MemQLEngine) executeCountPlan(ctx context.Context, plan *QueryPlan, timestamp *time.Time, sorter *compiledSort, startTime time.Time) (*ExecuteResult, error) {
	if plan.Root == nil {
		return nil, ErrEmptyQuery
	}

	completeness := &countCompleteness{}
	ctx = context.WithValue(ctx, countCompletenessKey{}, completeness)
	window := e.config.MaxWindow
	if window <= 0 {
		window = e.config.MaxResults
	}
	// Probe one extra candidate to distinguish an exactly full window from
	// an incomplete scan. Keep source completeness as well: authorization or
	// latest-version filtering may shorten an otherwise truncated source.
	target := window
	if target > 0 && target < int(^uint(0)>>1) {
		target++
	}
	set, err := e.evaluateExpressionSet(ctx, plan.Root, timestamp, target, sorter)
	if err != nil {
		return nil, err
	}

	count := int64(len(set))
	if window > 0 && len(set) > window {
		count = int64(window)
		completeness.truncated.Store(true)
	}
	result := newExecuteResult(nil)
	output := map[string]any{"count": count}
	if completeness.truncated.Load() {
		output["atLeast"] = true
	}
	result.setOutput(output)
	result.setIncludeBundle(false)
	result.SetCount(count)

	e.emitQueryExecutedEvent(startTime, result, false)
	return result, nil
}

// executeLogicFunctionCall dispatches a top-level multi-step Logic
// call through the wired LogicRunner. The runner walks the parsed
// AutomationDef body's intermediate `name := <call>` steps in order
// (via the automation step registry), binds each step's result so
// later steps can reference it, and returns the `_return` step's
// evaluated value as the Logic's return.
//
// When no runner is wired the call surfaces an actionable error
// pointing at the bootstrap wiring; this matches the pre-F.5 path
// so stripped-down binaries that don't load automations still fail
// loudly instead of returning nil silently.
func (e *MemQLEngine) executeLogicFunctionCall(ctx context.Context, call *FunctionCallExpression, fns *FunctionRegistry) (*ExecuteResult, error) {
	if call == nil {
		return nil, fmt.Errorf("logic call is nil")
	}
	if fns == nil {
		return nil, fmt.Errorf("function registry is not initialized")
	}

	fn, err := fns.Get(call.Name)
	if err != nil {
		return nil, err
	}
	if fn == nil {
		return nil, fmt.Errorf("function %q not found", call.Name)
	}
	if !strings.EqualFold(strings.TrimSpace(fn.FunctionKind), "logic") {
		return nil, fmt.Errorf("function %q is not a logic", call.Name)
	}
	if !fn.Enabled {
		return nil, fmt.Errorf("function %q is disabled", call.Name)
	}
	// #2800: @serverOnly bars client-originated calls. Mutations and logic
	// dispatch here rather than through the query expansion path, so the gate
	// is repeated at each entry point the same way @disabled is -- a single
	// check in one of the three would leave the other two open.
	if fn.ServerOnly && !auth.OriginFromContext(ctx).IsInternal() {
		return nil, fmt.Errorf("function %q is server-only and cannot be called by a client", call.Name)
	}
	// The actor-rank floor (epic memql#4832, D6). Repeated at each entry
	// point for the reason @serverOnly is: mutations and logic dispatch
	// here rather than through the query expansion path, so a single check
	// in one of the three would leave the other two open.
	if err := e.refuseBelowRequiredRank(ctx, fn, call.Name); err != nil {
		return nil, err
	}
	// The capability grant, repeated at each entry point for the reason the
	// rank floor is (epic memql#5166, D11).
	if err := e.refuseBelowRequiredCapability(ctx, fn, call.Name, call.Args); err != nil {
		return nil, err
	}
	if fn.LogicBody == nil {
		return nil, fmt.Errorf("function %q has no statement body", call.Name)
	}
	if e.logicRunner == nil {
		return nil, fmt.Errorf("function %q is a logic, and no LogicRunner is wired -- call engine.SetLogicRunner from app bootstrap (the automations package registers one against the live step registry)", call.Name)
	}

	args := call.Args
	if args == nil {
		args = make(map[string]any)
	}

	// Validate args using the function's args-block schema.
	validator := newFunctionValidator(fns.LookupIndex(), nil)
	if err := validator.validateFunctionArgs(fn, args); err != nil {
		return nil, err
	}

	out, err := e.logicRunner.RunLogicBody(ctx, fn.Name, fn.LogicBody, args)
	if err != nil {
		return nil, fmt.Errorf("logic %q: %w", fn.Name, err)
	}

	result := newExecuteResult(nil)
	result.setOutput(out)
	return result, nil
}

func (e *MemQLEngine) executeMutationFunctionCall(ctx context.Context, call *FunctionCallExpression, fns *FunctionRegistry) (*ExecuteResult, error) {
	if call == nil {
		return nil, fmt.Errorf("mutation call is nil")
	}
	if fns == nil {
		return nil, fmt.Errorf("function registry is not initialized")
	}

	fn, err := fns.Get(call.Name)
	if err != nil {
		return nil, err
	}
	if fn == nil {
		return nil, fmt.Errorf("function %q not found", call.Name)
	}
	if !strings.EqualFold(strings.TrimSpace(fn.FunctionKind), "mutation") {
		return nil, fmt.Errorf("function %q is not a mutation", call.Name)
	}
	if !fn.Enabled {
		return nil, fmt.Errorf("function %q is disabled", call.Name)
	}
	// #2800: @serverOnly bars client-originated calls. Mutations and logic
	// dispatch here rather than through the query expansion path, so the gate
	// is repeated at each entry point the same way @disabled is -- a single
	// check in one of the three would leave the other two open.
	if fn.ServerOnly && !auth.OriginFromContext(ctx).IsInternal() {
		return nil, fmt.Errorf("function %q is server-only and cannot be called by a client", call.Name)
	}
	// The actor-rank floor (epic memql#4832, D6). Repeated at each entry
	// point for the reason @serverOnly is: mutations and logic dispatch
	// here rather than through the query expansion path, so a single check
	// in one of the three would leave the other two open.
	if err := e.refuseBelowRequiredRank(ctx, fn, call.Name); err != nil {
		return nil, err
	}
	// The capability grant, repeated at each entry point for the reason the
	// rank floor is (epic memql#5166, D11).
	if err := e.refuseBelowRequiredCapability(ctx, fn, call.Name, call.Args); err != nil {
		return nil, err
	}
	if fn.MutationTemplate == nil {
		return nil, fmt.Errorf("function %q has no mutation template", call.Name)
	}

	args := call.Args
	if args == nil {
		args = make(map[string]any)
	}

	// Strict unknown-arg rejection at the UTCP boundary (memql#1633): a
	// caller-supplied arg the mutation never declares would otherwise be
	// silently dropped on the way into the template -- losing valid data
	// with no signal, and in some cases leaving a @required concept field
	// unsatisfied. Surface it as an error instead, mirroring the unknown-
	// tool rejection from memql#1602. Only active when the caller opted in
	// via WithStrictUnknownArgs (the UTCP run_mutation / @utcp path); internal
	// callers stay lenient.
	if strictUnknownArgs(ctx) {
		if err := rejectUnknownArgs(fn, args); err != nil {
			return nil, err
		}
	}

	// Argument validation reads only this function's schema. Copying the whole
	// registry here adds work proportional to every unrelated loaded function
	// to each mutation, including every workflow journal write.
	validator := &functionValidator{}
	if err := validator.validateFunctionArgs(fn, args); err != nil {
		return nil, err
	}

	if dynamicGoalAction(ctx) {
		effect, err := GoalMutationEffect(fn, args)
		if err != nil {
			return nil, err
		}
		if err = e.reviewResolvedGoalEffect(ctx, effect); err != nil {
			return nil, err
		}
	}

	mutation, err := e.renderMutationTemplate(ctx, fn.MutationTemplate, args)
	if err != nil {
		return nil, fmt.Errorf("function %q: %w", fn.Name, err)
	}

	// Stamp default provenance on ctx if the caller didn't already
	// supply one. The default {kind: "mutation", name: <mutationName>}
	// captures the actual named mutation that executed -- meaningful
	// attribution for direct calls (cockpit, web UI, CLI) without
	// requiring every gRPC handler to thread it explicitly. Higher-
	// level callers (SeedMaterializer, automation step runner) wrap
	// ctx with provenance.Seed / provenance.Automation BEFORE
	// Execute, so their more-specific intent wins here.
	if provenance.FromContext(ctx).IsZero() {
		ctx = provenance.ContextWithProvenance(ctx, provenance.Mutation(fn.Name))
	}

	// Dispatch on Kind: insert appends a fresh full-payload row;
	// update reads the latest existing row, splats the partial
	// payload on top, validates the merged result, and inserts.
	result, err := e.executeMutation(ctx, mutation)
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (e *MemQLEngine) buildConceptPayload(c *concept.Concept) map[string]any {
	if c == nil {
		return nil
	}

	metadata := map[string]any{
		"name":        c.Name,
		"description": c.Description,
		"type":        c.NodeType,
	}
	if len(c.Relationships) > 0 {
		// Convert []RelationshipDefinition to []any for protobuf compatibility
		relationships := make([]any, len(c.Relationships))
		for i, rel := range c.Relationships {
			relationships[i] = map[string]any{
				"type":          rel.Type,
				"field":         rel.Field,
				"fieldSource":   rel.FieldSource,
				"targetConcept": rel.TargetConcept,
				"direction":     rel.Direction,
				"as":            rel.As,
			}
		}
		metadata["relationships"] = relationships
	}

	// Convert map[string]json.RawMessage to map[string]any for protobuf compatibility
	schemas := make(map[string]any, len(c.Schemas))
	for key, raw := range c.Schemas {
		var parsed any
		if err := json.Unmarshal(raw, &parsed); err == nil {
			schemas[key] = parsed
		}
	}

	return map[string]any{
		"concept":  c.Name,
		"metadata": metadata,
		"schemas":  schemas,
	}
}

func (e *MemQLEngine) SetConfigSnapshot(snapshot any) {
	if e == nil {
		return
	}
	e.configSnapshot = snapshot
}

// ConfigSnapshot returns the stashed snapshot as an opaque any.
// Callers (the policy evaluator) cast to the bus-protobuf type.
// nil indicates no snapshot has been wired yet — policy bodies see
// the all-zero ctx.config in that state.
func (e *MemQLEngine) ConfigSnapshot() any {
	if e == nil {
		return nil
	}
	return e.configSnapshot
}

// ResolvePartitionFromContext returns the active partition for the given context.
// Priority: context override > engine default > "default".
func (e *MemQLEngine) ResolvePartitionFromContext(ctx context.Context) string {
	return e.resolvePartition(ctx)
}

func (e *MemQLEngine) resolvePlanSpecs(plan *QueryPlan, inline map[string]*Spec) error {
	if plan == nil {
		return nil
	}
	inlineCount := len(inline)
	if inlineCount > 0 && e.specs != nil {
		for name := range inline {
			if e.specs.Has(name) {
				return fmt.Errorf("inline spec %q conflicts with registered spec", name)
			}
		}
	}

	// Role split (#2034 / C4): an authorization `spec` (IsTrait ==
	// false) may not be referenced by bare name in a query filter --
	// only a `trait` (data/state predicate) belongs in the filter slot.
	if err := rejectAuthzSpecInFilter(plan.Root, e.specs); err != nil {
		return err
	}

	var globalSpecs map[string]*Spec
	if e.specs != nil {
		// The specValidator KEYS INTO this map by the bare name an author wrote
		// as a filter conjunct (`filter ... && isActiveRecord`). A bare spec
		// conjunct is the DOCUMENTED authoring surface, not a fixture
		// convenience, so it has to keep resolving -- namespacing the registry
		// must not quietly make it a language change (memql#3897).
		globalSpecs = e.specs.LookupIndex()
	}
	validator := newSpecValidator(e.schemaIndex(), globalSpecs, inline)

	if inlineCount > 0 {
		for name := range inline {
			if err := validator.validateInlineSpec(name); err != nil {
				return err
			}
		}
	}

	allowInline := inlineCount > 0
	resolvedRoot, err := validator.resolveExpression(plan.Root, allowInline)
	if err != nil {
		return err
	}
	plan.Root = resolvedRoot
	if inlineCount > 0 {
		plan.InlineSpecs = cloneSpecMap(inline)
	}
	return nil
}

func (e *MemQLEngine) cacheTTLForBundle(bundle *memqlv1.GraphBundle, hints map[string]int64) time.Duration {
	if bundle == nil {
		return 0
	}

	globalMax := e.globalCacheMaxTTL()

	// If explicit cache hints are provided, use them directly.
	// The query author knows what they want - if they say @cache(30), cache for 30s.
	// We use the minimum positive hint value. If any hint is 0, caching is disabled.
	if len(hints) > 0 {
		var hintTTL time.Duration
		for _, seconds := range hints {
			// Explicit @cache(0) means "don't cache"
			if seconds == 0 {
				return 0
			}

			// Skip negative values (invalid)
			if seconds < 0 {
				continue
			}

			hint := time.Duration(seconds) * time.Second

			// Clamp to global max if configured
			if globalMax > 0 && hint > globalMax {
				hint = globalMax
			}

			// Use minimum of all hints
			if hintTTL == 0 || hint < hintTTL {
				hintTTL = hint
			}
		}
		return hintTTL
	}

	// No explicit hints: default-on caching (epic 5, issue 5.6 /
	// memql#1970). A pure read (no mutation -- the caller already gated on
	// len(plan.Mutations)==0) caches by default with a conservative
	// backstop TTL, relying on 5.4 invalidation + the cache.invalidate.*
	// broadcast channel for freshness. The two further guards -- the
	// "at least one dependency concept must be named" 5.4 invariant and
	// the staleness denylist -- are enforced at the cache-set call site in
	// execute(), where the dependency concept set is in hand.
	def := time.Duration(defaultResultCacheTTLSeconds) * time.Second
	if globalMax > 0 && def > globalMax {
		def = globalMax
	}
	return def
}

func (e *MemQLEngine) globalCacheMaxTTL() time.Duration {
	if e.config.CacheMaxTTLSeconds <= 0 {
		return 0
	}
	return time.Duration(e.config.CacheMaxTTLSeconds) * time.Second
}

func hasRelationshipOfType(defs []RelationshipDefinition, types ...string) bool {
	if len(defs) == 0 || len(types) == 0 {
		return false
	}

	typeSet := make(map[string]struct{}, len(types))
	for _, t := range types {
		if canonical, ok := canonicalRelationshipType(t); ok {
			typeSet[canonical] = struct{}{}
		}
	}
	if len(typeSet) == 0 {
		return false
	}

	for _, def := range defs {
		if _, ok := typeSet[def.Type]; ok {
			return true
		}
	}

	return false
}

func normalizeRelationshipDefinition(def RelationshipDefinition) (RelationshipDefinition, error) {
	relType, ok := canonicalRelationshipType(def.Type)
	if !ok {
		if strings.TrimSpace(def.Type) == "" {
			return RelationshipDefinition{}, fmt.Errorf("type is required")
		}
		// A spelling that was RENAMED gets its own hint. The generic message
		// below suggests as="<whatever you wrote>", which for a renamed
		// structural type is actively misleading -- it would send the author to
		// write as="interactsWith" on an edge whose structural type is the thing
		// that actually moved (memql#3663).
		if renamed, ok := renamedRelationshipTypes[strings.ToLower(strings.ReplaceAll(strings.TrimSpace(def.Type), "_", ""))]; ok {
			return RelationshipDefinition{}, fmt.Errorf(
				"relationship type %q was renamed to %q. Change type=%q to type=%q; nothing else about the edge changes",
				def.Type, renamed, def.Type, renamed)
		}

		// The error has to name the way OUT, not just the refusal. `type` is a
		// closed structural set and always will be, so an author reaching for a
		// domain verb has to be told where it belongs -- otherwise their only
		// visible options are to guess another type or to patch an engine they
		// may not own, which is exactly what `dependsOn` and `formedFrom` each
		// cost an engine release to discover (memql#3652).
		return RelationshipDefinition{}, fmt.Errorf(
			"relationship type %q is invalid. Structural types are: %s. "+
				"For a domain verb, use: type=\"references\", as=%q",
			def.Type, strings.Join(structuralRelationshipTypes(), ", "), def.Type)
	}

	field := strings.TrimSpace(def.Field)
	if field == "" {
		return RelationshipDefinition{}, fmt.Errorf("field is required")
	}

	fieldSource, err := deriveRelationshipFieldSource(field)
	if err != nil {
		return RelationshipDefinition{}, err
	}

	// `fieldSource` is DERIVED from `field` and is never an input. The refusal
	// below therefore only fires on a value that CONTRADICTS the derivation --
	// which is the only value that was ever dangerous, since one that agrees
	// cannot change the outcome.
	//
	// It used to refuse ANY non-empty fieldSource, and that made this function
	// non-idempotent: the caller writes the normalized definition back onto
	// Concept.Relationships (so `concepts()` metadata reports canonical values),
	// which means a SECOND normalization of the same definition is handed the
	// fieldSource this function itself derived, and refused for it. Nothing
	// noticed while the derivation ran exactly once, at Init. It no longer does:
	// memql#3746 lets a concept be promoted into a running engine, and that
	// re-derives the whole registry. Every core concept with a relationship
	// failed on the second pass.
	//
	// Residual, stated rather than papered over: an author who writes
	// `fieldSource="payload"` on a payload field is no longer told the
	// annotation is redundant, because the engine cannot distinguish that from
	// its own prior output. Nothing in the corpus does, no client reads the
	// field, and the value they wrote is the value that gets used. "Remove the
	// redundant annotation" is a house-style lint, not a load-time refusal.
	if existing := strings.TrimSpace(def.FieldSource); existing != "" && existing != fieldSource {
		return RelationshipDefinition{}, fmt.Errorf(
			"fieldSource is no longer supported and %q contradicts the %q derived from field %q; remove it from concept metadata",
			existing, fieldSource, field)
	}

	if fieldSource == concept.FieldSourceTable && relType != relationshipTypeCreatedBy {
		return RelationshipDefinition{}, fmt.Errorf("relationship type %q does not support metadata field %q", def.Type, field)
	}

	target := strings.TrimSpace(def.TargetConcept)
	if target == "" {
		return RelationshipDefinition{}, fmt.Errorf("targetConcept is required")
	}

	direction := strings.TrimSpace(def.Direction)
	direction = strings.ToLower(direction)
	switch direction {
	case relationshipDirectionOutgoing, relationshipDirectionIncoming:
	default:
		return RelationshipDefinition{}, fmt.Errorf(
			"direction %q is invalid; a relationship is %q (this concept's field holds the target id) "+
				"or %q (the target's field holds this concept's id). An edge carried on both sides is "+
				"two relationships, one declared from each concept",
			def.Direction, relationshipDirectionOutgoing, relationshipDirectionIncoming)
	}

	if relType == relationshipTypeContains && direction == relationshipDirectionIncoming {
		return RelationshipDefinition{}, fmt.Errorf(
			"contains relationships must declare %q direction", relationshipDirectionOutgoing)
	}

	asLabel := strings.TrimSpace(def.As)
	if err := validateRelationshipAsLabel(asLabel); err != nil {
		return RelationshipDefinition{}, err
	}

	return RelationshipDefinition{
		Type:          relType,
		Field:         field,
		FieldSource:   fieldSource,
		TargetConcept: target,
		Direction:     direction,
		As:            asLabel,
	}, nil
}

func checkDuplicateRelationship(tracker map[string]map[string]map[string]struct{}, conceptName string, def RelationshipDefinition) error {
	fieldMap, ok := tracker[conceptName]
	if !ok {
		fieldMap = make(map[string]map[string]struct{})
		tracker[conceptName] = fieldMap
	}

	fieldKey := def.Field + "|" + def.FieldSource
	typeSet, ok := fieldMap[fieldKey]
	if !ok {
		typeSet = make(map[string]struct{})
		fieldMap[fieldKey] = typeSet
	}

	if _, exists := typeSet[def.Type]; exists {
		return fmt.Errorf("concept %q relationship field %q: duplicate type %q", conceptName, def.Field, def.Type)
	}

	typeSet[def.Type] = struct{}{}
	return nil
}

func checkRelationshipDirection(edges map[string]relationshipEdge, conceptName string, def RelationshipDefinition) error {
	reverseKey := relationshipKey(def.TargetConcept, conceptName, def.Type, def.FieldSource)

	if existing, ok := edges[reverseKey]; ok {
		if !relationshipDirectionsCompatible(existing.Definition.Direction, def.Direction) {
			return fmt.Errorf(
				"concept %q relationship field %q type %q to %q conflicts with direction %q declared in concept %q",
				conceptName,
				def.Field,
				def.Type,
				def.TargetConcept,
				existing.Definition.Direction,
				existing.Source,
			)
		}
	}

	forwardKey := relationshipKey(conceptName, def.TargetConcept, def.Type, def.FieldSource)

	edges[forwardKey] = relationshipEdge{
		Source:     conceptName,
		Definition: def,
	}

	return nil
}

func deriveRelationshipFieldSource(field string) (string, error) {
	if strings.TrimSpace(field) == "" {
		return "", fmt.Errorf("field is required")
	}

	firstSegment := strings.ToLower(strings.TrimSpace(field))
	if dot := strings.Index(firstSegment, "."); dot >= 0 {
		firstSegment = firstSegment[:dot]
	}

	if concept.IsReservedPayloadField(firstSegment) {
		if strings.Contains(field, ".") {
			return "", fmt.Errorf("relationship field %q cannot reference nested paths under reserved property %q", field, firstSegment)
		}
		return concept.FieldSourceTable, nil
	}

	return concept.FieldSourcePayload, nil
}

func relationshipKey(source, target, relType, fieldSource string) string {
	return source + "|" + target + "|" + relType + "|" + fieldSource
}

// relationshipDirectionsCompatible reports whether two declarations of the same
// edge, one from each end, agree about which side carries the pointer field.
// One must be outgoing and the other incoming; two declarations claiming the
// same side contradict each other.
//
// Until memql#3668 a single word switched this check off: `bidirectional`
// returned true against anything, so declaring it disabled reverse-direction
// consistency for that edge entirely.
func relationshipDirectionsCompatible(a, b string) bool {
	return (a == relationshipDirectionOutgoing && b == relationshipDirectionIncoming) ||
		(a == relationshipDirectionIncoming && b == relationshipDirectionOutgoing)
}

func (e *MemQLEngine) run(ctx context.Context, markStarted func()) error {
	if !e.initialized {
		e.Logger.Error("start aborted; memory engine not initialized")

		return ErrEngineNotInitialized
	}

	if e.database() == nil {
		e.Logger.Error("start aborted; database handle not configured")

		return fmt.Errorf("memory engine database not configured")
	}

	// Start the bus handler goroutines if wiring is configured
	if e.wiring != nil {
		go e.runBus(ctx)
		go e.runIntegrationDispatcher(ctx)
	}

	// Each cache logs its hit/miss/eviction stats every 5 minutes, the
	// no-metrics fallback beside its Prometheus counters
	// (docs/public/ai/llm-cost-control.md). Emitters stay silent when the
	// cache hasn't been touched -- no log noise on a quiet system.
	const statsInterval = 5 * time.Minute
	if e.cache != nil {
		e.cache.startStatsEmitter(ctx, e.Logger, statsInterval)
	}
	if e.aiRuntime != nil && e.aiRuntime.cache != nil {
		e.aiRuntime.cache.startStatsEmitter(ctx, e.Logger, statsInterval)
	}

	// epic memql#5166: load the role + capability catalog, install it as the
	// resolver every Capable call reads, and keep it current on role and
	// capability events. WITHOUT THE RELOAD HALF THIS IS WORSE THAN ABSENT: a
	// role created on replica A would hold its grants there and nothing on
	// replica B, so the person who created it sees it work on one page and
	// refuse on the next, with both replicas reporting healthy.
	e.StartCapabilityCatalog(ctx)

	// 5.4: wire result-cache invalidation to the graph event bus. A
	// write to a concept evicts the dependent cached query results so a
	// cached read can never go stale. Scoped to the engine lifecycle
	// context (the subscription is torn down when ctx is cancelled).
	e.StartCacheInvalidationSubscriber(ctx)

	// #232: wire LIVE cross-node propagation of durable promotions. A durable
	// promote on any node broadcasts authoring.promote.<bundleId>; this
	// subscriber re-hydrates the promoted bundle into this node's shared
	// registry on receipt, so a promote on node A becomes callable on node B
	// within seconds (no restart). Scoped to the engine lifecycle context.
	e.StartAuthoringPromoteSubscriber(ctx)

	// epic memql#4440: wire LIVE cross-node re-resolution of AI provider auth.
	// Provider auth resolves once per process at boot, so a credential seeded
	// through the portal is invisible to every running node until one of them
	// is told to look again -- and the portal's Apply reaches exactly one
	// replica. The owner-gated `providersReload` builtin broadcasts
	// providers.reload.<requestId>; this subscriber re-resolves on receipt.
	// Scoped to the engine lifecycle context, like its siblings above.
	e.StartProvidersReloadSubscriber(ctx)

	// Account switching (Task 1.6): a switch announced by any node drops this
	// node's memo of the session's account (session_account_announce.go).
	e.StartSessionAccountSubscriber(ctx)

	// Design 2026-11-21 (A5): this process is the one that signs in to a
	// vendor, so it is the one that records its sign-ins where
	// `memql provider-auth check` reads them, and it signs in now, once, so
	// there is a record before anybody asks. A node with no vendor set up
	// sends nothing. See ai_vendor_signin_boot.go.
	enableVendorSignInStatusFile()
	e.SignInToConfiguredVendors(ctx)

	// epic memql#5118 (D5): wire this node's readiness rows to the events that
	// change them. Before it, the rows were rewritten at boot and on three
	// explicit triggers -- so pairing a machine, the one act the first-run
	// wizard asks for, left the `ai` verdict exactly as it was at boot and the
	// wizard's rail did not move. Debounced two seconds, because a cockpit
	// reconnecting re-advertises everything it holds in one burst. Scoped to
	// the engine lifecycle context, like its siblings above.
	e.StartReadinessRecomputeSubscriber(ctx)

	// memql#2163: wire LIVE cross-node propagation of durable DEMOTIONS, the
	// inverse of the promote subscriber above. A durable demote on any node
	// broadcasts authoring.demote.<bundleId>; this subscriber removes the
	// demoted bundle's constructs from this node's shared registry on receipt,
	// so a demote on node A takes effect on node B within seconds (no restart).
	e.StartAuthoringDemoteSubscriber(ctx)

	// memql#6022 (F1): wire LIVE cross-node ARMING of authored bundles. An
	// activation on any node broadcasts authoring.arm.<bundleId> and a retire
	// broadcasts authoring.disarm.<bundleId>; this subscriber reads the bundle
	// from the shared DB and arms or disarms it in this node's authored
	// registry and scheduler, so an email rule activated on node A fires on
	// whichever node its triggering write lands. Broadcasts are best effort,
	// so it also reconciles against the database -- now, and every few
	// minutes -- which covers a dropped broadcast and anything sent before
	// this subscription.
	// Inert until app/ hands the engine the authored runtime
	// (SetAuthoredRuntimeDeps).
	e.StartAuthoringArmSubscriber(ctx)

	markStarted()

	<-common.EnsureContext(ctx).Done()

	return nil
}

func (e *MemQLEngine) onStarted() {
	e.Logger.Info("memory engine ready")
}

func (e *MemQLEngine) onStop() {
	if e.cache != nil {
		e.cache.close()
	}
	e.Logger.Info("memory engine stopped")
}

// SetDatabaseGetter configures a function that returns the current DB handle.
// The getter function is called for each query, ensuring the engine always uses
// the current database connection even after reconnection.
func (e *MemQLEngine) SetDatabaseGetter(getter func() *bun.DB) {
	e.dbMu.Lock()
	e.dbGetter = getter
	e.db = nil // Clear static reference when using getter
	e.dbMu.Unlock()
}

// SetServiceVersion configures the service version exposed by memqlVersion()/queryVersion().
func (e *MemQLEngine) SetServiceVersion(version string) {
	if e == nil {
		return
	}
	e.serviceVersion = strings.TrimSpace(version)
}

func (e *MemQLEngine) currentServiceVersion() string {
	if e == nil {
		return "dev"
	}
	if v := strings.TrimSpace(e.serviceVersion); v != "" {
		return v
	}
	return "dev"
}

func (e *MemQLEngine) database() *bun.DB {
	e.dbMu.RLock()
	defer e.dbMu.RUnlock()

	// Prefer getter function if set (handles reconnection)
	if e.dbGetter != nil {
		return e.dbGetter()
	}
	return e.db
}

// defaultListLimit returns the implicit row limit the engine applies
// when a query declares NO explicit window. A query whose author wrote
// neither a `paginate` directive (plan.Limit set) nor a `sort` directive
// (plan.Sort populated) is an UNMARKED list read: the pagination runtime
// backstop (epic 5, memql#1965) caps it at config.DefaultListCap (50 by
// default) so it can never pull the whole table. Everything else --
// explicit paginate, explicit sort, the count aggregate, or an
// `@unbounded("reason")` query (rewritten to an explicit paginate) --
// states its own window and falls back to MaxResults, the pre-#1965
// behaviour.
//
// The cap is intentionally a backstop, not a hard window: it only
// changes the DEFAULT, so a query that genuinely needs more rows opts
// in by paginating, sorting, or marking @unbounded. This is the "safe to
// ship independently" half of #1965 -- it bounds blast radius without
// requiring the authoring sweep (issue 5.3).
func (e *MemQLEngine) defaultListLimit(plan *QueryPlan) int {
	if plan != nil && plan.Limit == nil && len(plan.Sort) == 0 {
		return e.config.DefaultListCap
	}
	return e.config.MaxResults
}

func (e *MemQLEngine) effectiveWindow(limitPtr *int, defaultLimit int) int {
	limit := defaultLimit
	if limit <= 0 {
		limit = e.config.MaxResults
	}
	if limitPtr != nil && *limitPtr > 0 {
		limit = *limitPtr
	}

	if limit > e.config.MaxWindow {
		limit = e.config.MaxWindow
	}
	// The evaluator already clamps to MaxResults. Cursor emission and cache
	// identity must use that SAME window; otherwise a clamped full page looks
	// short and silently claims exhaustion (memql#5836).
	if e.config.MaxResults > 0 && limit > e.config.MaxResults {
		limit = e.config.MaxResults
	}

	if limit < 0 {
		limit = 0
	}

	return limit
}

func (e *MemQLEngine) effectiveDepth(depthPtr *int) int {
	if depthPtr == nil || *depthPtr <= 0 {
		return 1
	}
	return *depthPtr
}

func (e *MemQLEngine) fetchTarget(limit int) int {
	target := limit
	if target <= 0 {
		target = e.config.MaxResults
	}
	if target > e.config.MaxWindow {
		target = e.config.MaxWindow
	}
	if target <= 0 {
		target = e.config.MaxResults
	}
	return target
}

func (e *MemQLEngine) cacheKey(query string, timestamp *time.Time, limit, depth int, sortSignature, selectSignature, shapeSignature, cursor string) string {
	tsKey := "latest"
	if timestamp != nil {
		tsKey = timestamp.UTC().Format(time.RFC3339Nano)
	}
	if strings.TrimSpace(sortSignature) == "" {
		sortSignature = "createdAt:desc"
	}
	if strings.TrimSpace(selectSignature) == "" {
		selectSignature = "none"
	}
	if strings.TrimSpace(shapeSignature) == "" {
		shapeSignature = "graph-bundle"
	}
	return string(cacheIdEngine.MustFromMap(map[string]any{
		"query":     query,
		"timestamp": tsKey,
		"limit":     limit,
		"depth":     depth,
		"sort":      sortSignature,
		"select":    selectSignature,
		"shape":     shapeSignature,
		// Keyset cursor (5.12 / 5.5): distinct continuation pages must not
		// collide on one key. Empty for non-paginated reads.
		"cursor": cursor,
	}))
}

// logBootValidationSummary emits a structured log entry summarizing component loading at boot.
// This provides visibility into system health from startup logs alone.
func (e *MemQLEngine) logBootValidationSummary(
	functions *FunctionRegistry,
	shapes *ShapeRegistry,
	specs *SpecRegistry,
	providers *ProviderRegistry,
) {
	if e.Logger == nil {
		return
	}

	conceptCount := 0
	if e.concepts != nil {
		conceptCount = len(e.concepts.List())
	}
	functionCount := 0
	if functions != nil {
		functionCount = functions.Count()
	}
	shapeCount := 0
	if shapes != nil {
		shapeCount = shapes.Count()
	}
	specCount := 0
	if specs != nil {
		specCount = specs.Count()
	}
	providerCount := 0
	if providers != nil {
		providerCount = providers.Count()
	}

	e.Logger.Info("boot validation complete",
		"component", ComponentName,
		"status", "healthy",
		"concepts", conceptCount,
		"functions", functionCount,
		"specs", specCount,
		"shapes", shapeCount,
		"providers", providerCount,
	)
}
