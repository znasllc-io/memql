# Component Directory

**Purpose:** Core Go service components
**Language:** Go
**Type:** Reusable service modules (database, server, auth, etc.)

MemQL has **exactly three** extension words -- component / integration / pack;
intake "plugin" means pack. See
[Component vs integration vs pack](../docs/public/concepts/component-integration-pack.md).

---

## Directory Structure

`component/` currently has 37 subdirectories (`ls component/`), including
several not detailed below (actions, architecture, automations, backup,
campaigns, deploycontrol, edge, envregistry, frontdoor, harness, healing,
inbound, utcp, metadata, metrics, observe, outbound, planner, provenance,
router, safety, secret, worker -- see their own CLAUDE.md files or source
where present). The core ones:

```
component/
├── CLAUDE.md           # This file
├── memql/             # Core MemQL query engine
│   └── sense/         # MemQL Sense language intelligence (tokenize, complete, diagnose, hover, signature)
├── database/          # Database providers
│   └── memory-nodes/  # PostgreSQL + TimescaleDB
├── server/            # HTTP/WebSocket servers
│   ├── memqlws/       # MemQL WebSocket
│   ├── audiows/       # Audio WebSocket
│   └── polyphonws/    # Polyphon WebSocket (multi-agent voice)
├── auth/              # Shared auth context helpers + RBAC + delegation
├── identity/          # In-house identity service (magic-link, passkeys, JWT, JWKS, PAT)
│   └── verifier/      # Per-node JWT verifier (used by bff/voice/cognition/agent/planner)
├── polyphon/          # Polyphon multi-agent voice pipeline
├── fileprocessor/     # File processing (PDF, DOCX, images, text)
├── bus/               # Channel-based inter-component communication
│   └── gen/           # Generated protobuf code (bus.proto)
├── config/            # Centralized configuration loading
├── events/            # Event bus
├── grpc/              # gRPC server (MemqlService)
├── node/              # Distributed node system
│   └── gen/           # Generated gRPC code (NodeService)
├── language/          # MemQL parser/compiler
└── service/           # Service utilities
```

Component wiring and lifecycle now lives in `core/component/component.go`
(memql#3241), not here.

---

## Key Components

### bus/ - **Component Communication Bus**
**Purpose:** Channel-based inter-component communication with protobuf messages

**Key Files:**
- `bus.proto` - Protobuf definitions for all internal messages (31 types)
- `channel.go` - Generic `Channel[T]` wrapper with telemetry hooks
- `replyto.go` - Request-response pattern over channels (ReplyTo)
- `wiring.go` - `Wiring` registry holding all typed channels
- `message.go` - Message factory with correlation ID tracking
- `telemetry.go` - Channel metrics collection (fill-level, send/drop counts)

### config/ - **Configuration Loading**
**Purpose:** Centralized env var loading into `ConfigSnapshot` protobuf

**Key Files:**
- `config.go` - Reads all env vars at startup, implements Dependency interface

### memql/ - **Core Query Engine**
**Purpose:** Executes MemQL queries, manages automations and functions

**Key Files:**
- `engine.go` - Main query engine
- `engine_bus.go` - Channel-based request handler (Execute, RenderPrompt, ToolExec, VariableResolve, IntegrationDispatch)
- `executor.go` - Query execution logic
- `parser.go` - MemQL query parsing
- `function_loader.go` - Function loading and registration
- `ai_tool_loop.go` - AI tool calling loop (UTCP integration)
- `ai_providers.go` - AI provider registry (OpenAI, Anthropic) with ChatAIProvider, VisionAIProvider, TTSAIProvider, ChatStreamProvider interfaces
- `integration_provider.go` - IntegrationProvider interface and IntegrationCapability struct
- `integration_registry.go` - Thread-safe registry for integration providers and capabilities
- `integration_engine.go` - IntegrationEngineAccess narrow interface for integrations
- `prompt_loader.go` - Loads Prompt definitions from `dsl/<ns>/prompts.memql` (template bodies under `dsl/<ns>/prompts/*.tmpl`)
- `provider_loader.go` - Loads Provider definitions from `dsl/providers/providers.memql`
- `shape_loader.go` - Loads Shape definitions sliced out of `dsl/<ns>/<construct>.memql`
- `arch.md` - Architecture documentation

**What It Does:**
- Parses and executes MemQL queries
- Manages automation lifecycle
- Registers and executes functions (Query, Mutation, Automation, Prompt, Provider, Shape)
- Loads prompts, providers, and shapes from `.memql` files
- Handles AI tool calling (UTCP integration)

### database/memory-nodes/ - **Database Layer**
**Purpose:** PostgreSQL + TimescaleDB connection and migrations

**What It Does:**
- Append-only row storage in `"MemoryNodes"` / `"SecretMemoryNodes"`, keyed
  `PRIMARY KEY (id, "createdAt")` and partitioned as a hypertable on
  `"createdAt"`. There is no `partition` column and no partition isolation
  here: the dimension was retired in memql#56 phase 3, and caller isolation
  is now enforced a layer up, by the per-row authz predicates every
  user-scoped DSL query and mutation carries
  (`docs/public/operate/auth/per-row-authz-audit.md`). Storage sees rows,
  not tenants
- Database connection pooling
- Automatic migrations
- Health checks
- Query execution

### server/ - **HTTP & WebSocket Servers**
**Purpose:** Expose MemQL via HTTP API and WebSocket connections

**Components:**
- `memqlws/` - MemQL query WebSocket
- `audiows/` - Real-time audio WebSocket
- `polyphonws/` - Polyphon multi-agent voice WebSocket
- HTTP handlers for REST API

### polyphon/ - **Multi-Agent Voice Pipeline**
**Purpose:** Polyphon voice orchestration for group conversations

**What It Does:**
- Score-engine-based turn management for multi-agent conversations
- Session lifecycle management
- ASR/TTS provider bridge (OpenAI); LLM provider bridge (OpenAI, Anthropic) for AI
- Turn policy and scoring

### AiSuggest extension point (suggest domains)

`AiSuggestMsg` dispatch lives on `MemqlService.Stream` (`grpc/ai_handlers.go`).
The handler is generic: it resolves a registered handler for the request
`domain` via `memql.RegisterSuggestDomain` / `LookupSuggestDomain`
(`component/memql/suggest_registry.go`) and runs the shared structured-output
path. The `knowledge` domain registers from core
(`component/memql/suggest_knowledge.go`); the product domains
(spaces / spaceTitle / agents / groups / groupDescription / *CardSummary /
guide) register from the product's own suggest pack — a thin Go module
that self-registers via `RegisterSuggestDomain` from the product repo, so
engine-only core carries no product suggest helpers (memql#1959). Under the
consolidated platform (memql#2472) the engine ships product-agnostic and the
product's DSL rides in at runtime via `MEMQL_DSL_PATH`; the product suggest
handlers that still need Go remain a transitional product-repo pack (not
core), pending engine-generic absorption or bundle delivery.

### fileprocessor/ - **File Processing**
**Purpose:** Extract content from uploaded files

**What It Does:**
- PDF text extraction
- DOCX text extraction
- Image description via VisionAIProvider interface (OpenAI/Anthropic)
- Plain text handling

### auth/ & identity/ - **Authentication**
**Purpose:** User authentication and authorization

**What It Does:**
- Identity-issued JWT validation via per-node verifier
  (`identity/verifier`) on every non-identity binary
- Magic-link auth, WebAuthn passkeys, enrolment tokens, OAuth-style token
  endpoints and JWKS publishing (the identity binary itself). The admin web
  app is GONE -- `/admin/` answers 410 and the screens live in the MemQL
  portal, gated by `component/identity/adminops` over `IdentityAdminMsg`
- Personal Access Token (PAT) issuance for CLI clients
- Identity / role context propagation (auth package helpers)
- Per-row authorization is enforced inside DSL queries + mutations
  (see docs/public/operate/auth/per-row-authz-audit.md)

### events/ - **Event Bus**
**Purpose:** Publish/subscribe event system for automations

**What It Does:**
- Event publishing (node created, updated, etc.)
- Event subscription
- Async event processing
- Event filtering

### language/ - **MemQL Language**
**Purpose:** Parser and compiler for MemQL DSL

**Components:**
- `parser/` - Lexer and parser
- `compiler/` - AST to execution plan

---

## Workflow boundary

Read [Engine, integration and workflow boundaries](../docs/public/build/integration-boundary.md)
when adding an engine capability. Components interpret and enforce; `.memql`
chooses recipes, order, thresholds, content and task policy. Internal runtime
algorithms, authorization, cost ceilings, approval validation, shared locks,
receipts and cancellation remain mandatory native machinery. Do not move an
integration workflow into `component/` or `app/` to disguise the same coupling.
Use the existing scoped automation interpreter for authorized native operations
that need declarative composition, and preserve the parent's identity and run.

## Component Architecture

```
┌─────────────────────────────────────────────┐
│            HTTP/gRPC API                    │
│         (server/, grpc/)                    │
└─────────────────┬───────────────────────────┘
                  │ EngineRequests channel
         ┌────────▼────────┐
         │  Component Bus  │ (bus/)
         │  (Wiring)       │ Typed Go channels + protobuf messages
         └────────┬────────┘
                  │
         ┌────────▼────────┐
         │  MemQL Engine   │
         │  (memql/)       │
         └────────┬────────┘
                  │
    ┌─────────────┼─────────────┐
    │             │             │
┌───▼────┐  ┌────▼────┐  ┌─────▼──────┐
│Database│  │ Events  │  │Integrations│
│(internal) │(EventPub│  │(IntReqs ch)│
└────────┘  │  ch)    │  └────────────┘
            └─────────┘
```

---

## MemQL Engine Deep Dive

The heart of the system - executes all MemQL queries.

### Key Responsibilities

1. **Query Execution**
   - Parse MemQL syntax
   - Compile to execution plan
   - Execute against database
   - Return shaped results

2. **Automation Management**
   - Load automations from disk
   - Register event triggers
   - Execute on events/schedule
   - Track execution history

3. **Function Registry**
   - Load functions from disk
   - Validate function signatures
   - Execute with type checking
   - Cache compiled functions

4. **AI Tool Integration**
   - Expose functions as UTCP tools
   - Handle tool calling from AI
   - Bounded iteration loop
   - Error handling

### Performance Optimizations

- **Concept Cache** - Cache concept schemas
- **Function Compilation** - Compile functions once
- **Query Planning** - Optimize execution plans
- **Result Cache** - Pure reads are cached BY DEFAULT for 60s
  (`result_cache_policy.go`); `@cache(N)` overrides, `@cache(0)` opts out,
  `v1:identity:`, `v1:platform:siteAccess`, `v1:calls:` and
  `v1:router:vendorKey` are denylisted from the default path. Freshness is
  event-driven: a write evicts its concept's dependent entries on the
  writing node synchronously and broadcasts `cache.invalidate.<concept>`
  to the rest of the mesh. The TTL is a backstop, not the mechanism. See
  Performance Monitoring below for how to tell whether it is working.
  **A sibling's eviction is asynchronous**, so Go code doing a
  read-modify-write under a cross-replica lock reads with
  `memql.ContextWithFreshRead` (`fresh_read.go`, memql#5431): that one call
  is answered by the database and neither consults nor fills the cache,
  while the same query stays cached for every other caller.
- **One-row reads reuse a plan** - a read whose filter requires one row id
  (`row.id == X` beside its concept) is scanned through `memql_latest_node`
  (`memql/latest_scan_point.go`). That statement names no table, so
  PostgreSQL plans no chunk of the hypertable for it. A list, a membership
  (`row.id in [...]`) and an id under `||` or `!` name the hypertable and are
  planned across every chunk and index on every call, which costs more as
  chunks and indexes are added. The function keeps plans on its connection,
  never rows.
- **Lookups by a payload field read one table** - a filter that requires a
  field a lookup serves (`payloadLookups`) reads candidate ids from
  `memory_lookup` once the cluster's switch is on, and its old partial index
  before (`memql/latest_scan_lookup.go`, `lookupPlace`). The database keeps the
  table in step through triggers; a job drops the old indexes
  (`database/memory-nodes/lookup_table.go`). **Never add an index to
  "MemoryNodes"**: every index is planned by every read of every chunk, and
  `TestMemoryNodesCarriesOnlyTheReviewedIndexes` fails the build on one outside
  the 13 reviewed. A new lookup is a key in `memorynodes.LookupKeys`.
- **Planning has a budget** - `component/memql/planning_budget_db_test.go`
  plans four standard reads over a 17-chunk copy of the migrated
  `"MemoryNodes"` and fails a change that raises their warm planning buffers
  or time past a budget: a new index on the table is exactly such a change. On
  a live installation the identity node measures the same costs daily
  (`database/selfcheck`, docs/public/operate/database-self-check.md).

---

## Component Interfaces

### Dependency Interface (all components)

Lives in `core/common/interfaces.go` as `common.Dependency`, not
component/-local:
```go
type Dependency interface {
    Start(ctx context.Context)
    Stop(ctx context.Context)
    IsRunning() bool
    Order() int
    ComponentName() ComponentName
    Ready() <-chan struct{} // Closed when component is ready (parallel startup)
}
```

### SetWiring Pattern
Components that participate in channel-based communication accept bus wiring:
```go
func (c *MyComponent) SetWiring(w *bus.Wiring) { c.wiring = w }
```
Components with SetWiring: Engine, gRPC Server, HTTP Server, Automations Scheduler, Node EventBridge.

### IntegrationEngineAccess Interface

Narrow interface for integrations, defined in
`component/memql/integration_engine.go`. Integrations receive this instead
of the full `MemQLEngine` (a struct, not an interface).

```go
type IntegrationEngineAccess interface {
    RegisterIntegration(provider IntegrationProvider) error
    Execute(ctx context.Context, query string) (*ExecuteResult, error)
    InvokeAI(ctx context.Context, templateId string, data map[string]any) (any, error)
    InvokeAIStructured(ctx context.Context, templateId string, data map[string]any, schemaName string, schema json.RawMessage, strict bool) (string, error)
    RenderPrompt(templateId string, data map[string]any) (string, error)
    ToolDefinitionsForNames(names []string) []common.ToolDefinition
    ExecuteToolByName(ctx context.Context, name string, args map[string]any) (string, error)
    ResolveSkills(ctx context.Context, skillIds []string) (SkillBundle, error)
}
```

---

## Adding New Components

### 1. Create Component Package
```bash
mkdir -p component/<component-name>
```

### 2. Define Component
```go
// component/<name>/<name>.go
package <name>

type Component struct {
    // dependencies
    logger *slog.Logger
}

func New(logger *slog.Logger, ...) *Component {
    return &Component{
        logger: logger,
    }
}

func (c *Component) Start(ctx context.Context) error {
    c.logger.Info("component started")
    return nil
}

func (c *Component) Stop(ctx context.Context) error {
    c.logger.Info("component stopped")
    return nil
}
```

### 3. Wire in app/ bootstrap

New components are wired in the appropriate phase file in the `app/` package.
The bootstrap runs phases in order: config -> database -> engine -> integrations -> transport -> cluster.

```go
// In the relevant app/phase_*.go file (e.g., app/integrations.go):
myComponent := <name>.New(a.Logger, ...)
if err := a.engine.RegisterIntegration(myComponent); err != nil {
    a.fatal("failed to register <name> integration", "error", err)
}
a.Dependencies = append(a.Dependencies, myComponent)
```

The `app.Build()` function in `app/app.go` orchestrates all phases and returns
the final `App` with populated `Dependencies` slice. `main.go` calls `Build()`
and then starts/stops dependencies.

---

## Debugging Components

### Check Component Startup
```bash
kubectl logs -n memql deploy/bff | grep "component.*started"
```

### Watch Component Activity
```bash
# MemQL engine
kubectl logs -n memql deploy/bff -f | grep "MemQLEngine"

# Database
kubectl logs -n memql deploy/bff -f | grep "memoryNodesDB"

# Events
kubectl logs -n memql deploy/bff -f | grep "eventBus"
```

### Performance Monitoring

**Cache hit rates: ask `/metrics`, not the logs** (memql#4532). The log
grep this recipe used to open with (`grep "cache.*hit"`) finds only the
5-minute aggregate Info line each cache emits, so it cannot answer the
question anyone actually has -- *which* query, and is invalidation
firing. Prometheus counters answer both. `/metrics` is in-cluster-only
by design (`servedButNotExternallyRouted`); port-forward to read it.

```bash
kubectl port-forward -n memql deploy/bff 9090:8085 &

# The engine result cache: hits, misses, sets, evictions.
curl -s localhost:9090/metrics | grep memql_result_cache

# Is invalidation reaching THIS replica? The events series moves on every
# cache.invalidate the node acts on, local writes and mesh-forwarded
# remote writes alike -- so a flat line here while writes are happening
# is the broadcast rule failing, NOT an idle cache. The evictions series
# is the subset of those events that actually dropped a cached result.
curl -s localhost:9090/metrics | grep memql_result_cache_invalidation

# One query's hit ratio. The label is the registered construct's name.
curl -s localhost:9090/metrics | grep 'query_reads_total{query="spaceParticipants"'

# The two AI caches (exact-match and semantic).
curl -s localhost:9090/metrics | grep memql_ai_cache

# Query performance
kubectl logs -n memql deploy/bff | grep "query.*ms"
```

The 5-minute log emitters are still there and still useful as the
no-metrics fallback -- a shell on a node with no scrape target, or a
post-mortem over retained logs:

```bash
kubectl logs -n memql deploy/bff | grep "resultCache: stats"
```

---

## See Also

- [memql/arch.md](memql/arch.md) - MemQL engine architecture
- [Architecture Overview](../docs/public/concepts/architecture.md) - System architecture
- [MemQL Language](../docs/public/language/memql.md) - Query language
- [docs/public/overview/quickstart.md](../docs/public/overview/quickstart.md) -- Dev setup

---

## Key Components Reference

| Component | Purpose | Key Files |
|-----------|---------|-----------|
| **memql/** | Query engine | `engine.go`, `executor.go`, `parser.go`, `function_loader.go`, `ai_tool_loop.go` (AI tool loop), `ai_providers.go` (AI providers), `prompt_loader.go`, `provider_loader.go`, `shape_loader.go` |
| **database/** | Database layer | `memory-nodes/database.go` |
| **server/** | HTTP/WS servers | `server.go`, `memqlws/`, `audiows/`, `polyphonws/` |
| **auth/** | Auth context helpers + RBAC + delegation + identity resolver | `context.go`, `identity.go`, `rbac.go`, `security.go`, `identity_resolver.go` |
| **identity/** | In-house identity service (magic-link, passkeys, JWT issuance, JWKS, PAT) | `identity.go`, `keys.go`, `jwt.go`, `jwks.go`, `verifier/` (per-node verifier) |
| **polyphon/** | Voice pipeline | `session.go`, `score_engine.go`, `state_machine.go` |
| **fileprocessor/** | File processing | `processor.go` |
| **events/** | Event bus | `bus.go` |
| **grpc/** | gRPC server | `server.go`, `ai_handlers.go`, `polyphon_handlers.go`, `concepts_handlers.go`, `sense_handlers.go` |
| **language/** | Parser/compiler | `parser/`, `compiler/` |
| **memql/sense/** | MemQL Sense language intelligence | `sense.go` (types), `tokenize.go`, `complete.go`, `diagnose.go`, `hover.go`, `signature.go`, `builtins.go`, `context.go` |

---

**For complete component documentation:** See component-specific arch.md files
