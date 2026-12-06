// Package app implements the phased bootstrap for the MemQL service.
// It separates the monolithic mustCreateDependencies into clearly scoped
// phases: config, database, engine, integrations, transport, and cluster.
//
// Build tags control which phases run for each node type binary:
//
//	go build .                  → standalone (all phases, all code)
//	go build -tags cognition .  → cognition binary
//	go build -tags agent .      → agent binary
//	go build -tags planner .    → planner binary
//	go build -tags bff .        → bff binary
//
// The Build() function is defined in build_*.go files gated by build tags.
package app

import (
	"context"
	"database/sql"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/automations"
	automationSteps "github.com/znasllc-io/memql/component/automations/steps"
	"github.com/znasllc-io/memql/component/bus"
	"github.com/znasllc-io/memql/component/database"
	memoryNodesDatabase "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/envregistry"
	"github.com/znasllc-io/memql/component/events"
	memqlgrpc "github.com/znasllc-io/memql/component/grpc"
	"github.com/znasllc-io/memql/component/identity/verifier"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/component/node"
	"github.com/znasllc-io/memql/component/router"
	"github.com/znasllc-io/memql/component/server"
	"github.com/znasllc-io/memql/component/service"
	"github.com/znasllc-io/memql/core/buildinfo"
	"github.com/znasllc-io/memql/core/common"
	"github.com/znasllc-io/memql/core/component"
	"github.com/znasllc-io/memql/core/logger"
	"github.com/znasllc-io/memql/integrations/workbench"
)

// Overrides holds injectable factory functions for testing.
// When a field is nil, the real implementation is used.
type Overrides struct {
	// AuthenticatedHTTPRoutes binds trusted carrier handlers behind the same
	// bearer verification and standing checks as the standard UTCP listener.
	AuthenticatedHTTPRoutes func(*http.ServeMux, AuthenticatedHTTPRuntime)
	NewDatabase             func(args ...database.DatabaseArg) (*memoryNodesDatabase.MemoryNodesDatabase, error)
	NewHTTPServer           func(args ...server.ServerArg) (*server.Server, error)
	NewEngine               func(db *bun.DB, args ...component.Arg) (*memql.MemQLEngine, error)
	FatalWithLogger         func(logger *slog.Logger, msg string, args ...any)
	LoadServiceEnvOpt       func() (service.ServiceEnvOptions, error)
	// AssertUnauthenticatedSurface is the boot check that every route
	// reachable without auth middleware is declared (memql#2939). Injectable
	// so the wiring test can drive its error path without a mutable global or
	// an exported test mutator in the shipped binary.
	AssertUnauthenticatedSurface func(routes []string) error
	// AssertSelfAuthenticatedSurface is the boot check that every route granted
	// the third-tier verifier exemption is also certified as failing closed
	// (memql#3062). Injectable for the same reason as the field above.
	//
	// Unlike that one it runs on EVERY binary, because it compares two static
	// declarations rather than a binary's route table -- and because the hole
	// it guards opens on verifier-CONSUMING nodes, which is precisely where the
	// check above does not run.
	AssertSelfAuthenticatedSurface func() error
}

// AuthenticatedHTTPRuntime supplies the initialized engine and the existing
// request and write-coordination pool resolvers to a carrier's routes.
type AuthenticatedHTTPRuntime struct {
	Engine    *memql.MemQLEngine
	RequestDB func() *bun.DB
	GateDB    func() *sql.DB
	Logger    *slog.Logger
}

// App holds the shared state accumulated across bootstrap phases.
type App struct {
	callsPortraitStorage *callsPortraitBlobStore
	Logger               *slog.Logger
	Version              string
	Dependencies         []common.Dependency

	overrides Overrides

	// Phase 1: config
	mux *http.ServeMux
	// registeredRoutes records every route app code mounts on mux, so the
	// identity binary can assert its unauthenticated surface is declared
	// (memql#2939). Populated only via handleRoute/handleRouteFunc.
	registeredRoutes []string
	// middlewareRoutes records paths served from MIDDLEWARE, ahead of the mux,
	// so the same assertion can see them (memql#3004).
	//
	// A middleware that claims a request never touches the mux, so such a path
	// reaches neither registeredRoutes nor ContractRoutes() -- it was a third
	// registration channel the model did not cover, and POST /memql/query was
	// served on the verifier-less identity binary while appearing in no
	// declaration. The producer declares its paths (memqlgrpc.InterceptedPaths)
	// and they are folded in here.
	middlewareRoutes []string
	// surfaceSealed is set once createHTTPServer has asserted the
	// unauthenticated surface. Registering after that point would mount a
	// route the assertion never saw, so handleRoute/handleRouteFunc refuse
	// it. See the comment on handleRoute.
	surfaceSealed    bool
	httpArgs         []server.ServerArg
	middlewares      []server.MiddlewareFunc
	identityVerifier *verifier.Verifier
	// authDisabled is set on a verifier-consuming node when the master
	// auth toggle MEMQL_IDENTITY_ENABLED is explicitly false
	// (troubleshooting only). It selects the local-dev no-auth admit
	// path in transportBase instead of the verifier chain.
	authDisabled bool

	// Phase 2: database
	db       *memoryNodesDatabase.MemoryNodesDatabase
	registry memoryNodesDatabase.Registry

	// Phase 3: engine
	engine *memql.MemQLEngine
	// disabledPackDomains is the boot-time projection of
	// v1:platform:packState (module-registry design section 4.2): the pack
	// domains whose newest row says enabled=false, read in engineAndBus
	// after the database starts and before engine.Init runs the loaders.
	// Phase 4 consults it to skip disabled packs' Go factories
	// (materializePlugins) and pack-conditional wiring (the harness
	// reconciler). The same set is handed to the DSL layer, which owns the
	// loaders' mounted-inert view of it.
	disabledPackDomains map[string]struct{}
	eventBus            *events.Bus
	wiring              *bus.Wiring
	automationScheduler *automations.Scheduler
	automationLoader    *automations.Loader
	stepRegistry        *automationSteps.Registry
	// clusterGuard is the cross-replica execution claim (#561, bounded
	// fail-open per #1142). Built for the automation scheduler and shared
	// with the planner integration's plan-execution dispatcher (memql#1363)
	// so both claim through the same DB ledger + counters.
	clusterGuard *automations.ClusterExecutionGuard

	// Phase 3d: the owner-scoped authored-construct runtime (epic memql#954,
	// #961 / #959 live glue): the registry activated bundles register into,
	// plus the per-owner authored scheduler that fires their automations under
	// the author's envelope. Constructed in wireAuthoredRuntime during the
	// engine phase; the cluster owner gate is wired later (cluster phase).
	authoredRuntime   *memql.AuthoredRuntimeRegistry
	authoredScheduler *automations.AuthoredScheduler
	authoredBreaker   *automations.AuthoredBreaker

	// Phase 3c: AI Router -- the single point every AI call flows through.
	// Constructed after the engine is initialized so it can read the
	// provider registry. Embedded in every node that calls AI; it is
	// never a standalone node type.
	router *router.Router

	// Phase 4: integrations
	// Stored as any to avoid importing integrations/stt (pulls in go-openai SDK) in all builds.
	sttProvider any

	// appInference is the app door's seam implementation, held so the
	// transport phase can hand it the blob store a VISION call stages images
	// through (issue memql#5523). `any` for the reason sttProvider is: the
	// field is declared in every build and only the agent build has the
	// package that fills it.
	appInference any

	// pipelineRunner answers the four pipeline forward actions on a
	// workbench node (epic memql#5478): set by the workbench's integrations
	// phase, installed on its forward handler by the cluster phase
	// (workbenchForwardHandler). A NIL INTERFACE on every other node type and
	// on a workbench that cannot run steps -- never a typed nil, which the
	// handler would call rather than answer pipelines_not_configured.
	pipelineRunner workbench.PipelineRunner

	// Phase 5: transport
	grpcServer *memqlgrpc.Server
	httpServer *server.Server
	// The installer shares the transport phase's Library client, but cannot
	// bind its executor until the cluster phase installs the Workbench router.
	installationUploader server.FileUploader
	installationBucket   string

	// Phase 6: cluster
	nodeIdentity *node.Identity

	// nodeLifecycle is THIS node's lifecycle state machine
	// (Starting/Ready/Draining/Stopped, epic memql#1259 #4, memql#1268),
	// resolved from the PeerManager during cluster bootstrap. Nil on
	// non-mesh binaries (no PeerManager). MarkNodeReady / BeginNodeDrain
	// drive it from the Run lifecycle.
	nodeLifecycle *node.NodeLifecycle

	// opDrain carries an operator-initiated maintenance/drain request
	// (memql#1270). An owner/admin operator's gRPC NodeMaintenanceMsg
	// lands in the handler, which calls RequestOperatorDrain; that closes
	// opDrain exactly once. app.Run's wait path selects on this channel
	// alongside the OS shutdown signal, so an operator trigger funnels
	// into the IDENTICAL graceful-drain sequence #1269 runs on SIGTERM
	// (Draining advertised in gossip + readiness 503, in-flight drained
	// within MEMQL_SHUTDOWN_GRACE_PERIOD, Stopped, then the Stop sweep) --
	// the operator path is a second TRIGGER into the one drain mechanism,
	// not a re-implementation. opDrainReason records why, for logs.
	// Constructed in cluster() on mesh binaries; nil on non-mesh ones.
	opDrain       chan struct{}
	opDrainOnce   sync.Once
	opDrainReason atomic.Value // string

	// agentForwarder is the AiForwardRouter used on cognition binaries
	// to forward AgentGenerateTurnMsg to agent peers. Nil on all other
	// node types (BFF uses its own aiForwarder on grpcServer for a
	// different forwarding flow).
	agentForwarder *memqlgrpc.AiForwardRouter

	// deliverySubstrate is the durable outbox+cursor mesh delivery substrate
	// (memql#1263), constructed once in the cluster phase and shared by every
	// path migrated onto it -- Plan delivery (memql#1264) is the one that
	// survives. Nil on single-node / non-mesh binaries.
	deliverySubstrate node.DeliverySubstrate

	// plannerIntegration is stashed here so cluster.go can inject the
	// task-dispatch forwarder after creating it, on planner-tagged
	// binaries. Owns Plan / Task lifecycle dispatch. Stored as `any` to
	// avoid importing integrations/planner in all builds; the
	// planner-tagged helper in integrations_planner_init.go reads it
	// back via type assertion.
	plannerIntegration any

	// identityService is the in-house identity provider that owns
	// magic-link auth, JWT issuance, JWKS publishing, and the admin
	// surfaces on identity-tagged binaries. Stored as `any` to avoid
	// importing component/identity in builds that don't need it; the
	// identity-tagged helpers in integrations_identity.go and
	// transport_identity.go read it back via type assertion.
	identityService any

	// workerService is the WorkerService gRPC implementation + the
	// in-memory registry of connected Cockpit worker machines. Set on
	// the agent build only; stored as `any` to avoid importing
	// component/worker in non-agent binaries. The agent-tagged helper
	// in integrations_worker_agent.go reads it back via type
	// assertion.
	workerService any

	// deployControlService is the DeployControlService gRPC
	// implementation behind the MemQL Deployment Console
	// (znasllc-io/memql#725 + #728). Set on the identity build only
	// (the identity node is where the on-disk overlay checkout lives).
	// Stored as `any` to avoid importing component/deploycontrol in
	// non-identity binaries; the identity-tagged helper in
	// integrations_deploy_control.go constructs it, and app/cluster.go
	// reads it back via a memqlv1.DeployControlServiceServer assertion to
	// install the mesh forward handler (memql#3380) -- which is what lets a
	// bff-served portal drive a deployment at all.
	deployControlService any

	// adminServer is the *admin.AdminServer wired during the identity
	// integrations phase. Stored as `any` to avoid importing
	// component/identity/admin in non-identity builds. Nil on binaries built
	// without -tags identity.
	//
	// Nothing reads it back any more: the last consumer was the
	// /admin/deployments reader + write ports, which went to the portal with
	// the page in memql#3380. Kept as the wiring layer's handle on a
	// constructed component, in the same shape as the others.
	adminServer any
}

// newApp creates an App with the given overrides, applying defaults for nil fields.
// Called by build-tagged Build() functions in build_*.go files.
func newApp(serviceLogger *slog.Logger, version string, overrides Overrides) *App {
	a := &App{
		Logger:    serviceLogger,
		Version:   version,
		overrides: overrides,
	}

	// The app logger is the PROCESS DEFAULT from here on (epic memql#4893).
	// Nothing in the tree called slog.SetDefault before, so every
	// slog.Default() fallback -- a component built without a logger, a
	// package-level helper, a library that logs on its own -- bypassed
	// logger.New's chain entirely: no redaction, no ordered JSON, and now no
	// store. Set once, here, on the one path every build_*.go shares, those
	// lines take the same redactor -> fanout(console, store) path as
	// everything else, so the log store keeps them and the console prints
	// them the way it prints the rest. The standard library's log package
	// output rides the same handler from this point. Guarded like
	// logBuildIdentity below: a nil logger (tests) must not panic the
	// process on the line whose whole job is to be present.
	if serviceLogger != nil {
		slog.SetDefault(serviceLogger)
	}

	if a.overrides.NewDatabase == nil {
		a.overrides.NewDatabase = memoryNodesDatabase.NewMemoryNodesDatabase
	}
	if a.overrides.NewHTTPServer == nil {
		a.overrides.NewHTTPServer = server.NewServer
	}
	if a.overrides.NewEngine == nil {
		a.overrides.NewEngine = memql.New
	}
	if a.overrides.FatalWithLogger == nil {
		a.overrides.FatalWithLogger = logger.FatalWithLogger
	}
	if a.overrides.LoadServiceEnvOpt == nil {
		a.overrides.LoadServiceEnvOpt = service.LoadDefaultServiceEnvOptions
	}
	if a.overrides.AssertUnauthenticatedSurface == nil {
		a.overrides.AssertUnauthenticatedSurface = server.AssertUnauthenticatedSurfaceDeclared
	}
	if a.overrides.AssertSelfAuthenticatedSurface == nil {
		a.overrides.AssertSelfAuthenticatedSurface = server.AssertSelfAuthenticatedRoutesFailClosed
	}

	logBuildIdentity(a.Logger)

	return a
}

// logBuildIdentity writes the one line that lets a running cluster state what
// it is running (memql#4486).
//
// Before this, answering "what version is running?" required mapping a live
// image DIGEST back to a registry tag, because no node said anything at boot --
// there was no version or commit field anywhere in a node's startup output. The
// value was already IN the binary (core/buildinfo, memql#3998); nothing ever
// printed it.
//
// AND THE INTUITIVE ANSWER IS WRONG, NOT MERELY UNAVAILABLE, which is what
// makes a log line worth adding rather than a runbook step. An instance
// declares ENGINE_REF=v0.19.6 and composes cloud-entry?ref=v0.19.6 while its
// binaries are 0.19.5, because a tag's image pins are written before that tag's
// own images exist. So "we are on v0.19.6" is a statement about MANIFESTS that
// every reader hears as a statement about CODE, and during an incident that is
// the difference between reading the right diff and the wrong one. The commit
// is the field that settles it.
//
// IT LIVES IN newApp, WHICH IS DELIBERATE. newApp is the one constructor every
// tagged Build() calls, so the line reaches all ten node types with no build
// tag able to make it inert -- a failure mode this repository has shipped
// before. Putting it in a per-node Build() would give nine node types a boot
// line and one silence, and the silent one would be discovered during an
// incident.
//
// It is INFO on the node's own logger, so it lands on stdout for a server (what
// kubectl logs and cloud ingestion already collect) and on stderr for a CLI
// subcommand -- which is what keeps `bearer=$(... mint)` capturing a bearer and
// not a log line (memql#353).
func logBuildIdentity(log *slog.Logger) {
	if log == nil {
		return
	}
	attrs := buildinfo.LogAttrs()
	if nt := envregistry.ResolveNodeType(); nt != "" {
		attrs = append(attrs, "nodeType", nt)
	}
	if id := strings.TrimSpace(os.Getenv("MEMQL_NODE_ID")); id != "" {
		attrs = append(attrs, "nodeId", id)
	}
	log.Info("memql node build identity", attrs...)
}

// fatal logs a fatal error and exits. Uses the injectable FatalWithLogger.
func (a *App) fatal(msg string, args ...any) {
	a.overrides.FatalWithLogger(a.Logger, msg, args...)
}

// directDBGetter returns the *bun.DB resolver that session-scoped,
// lifetime-held coordination locks (cron leader election, topology
// reconciler leader) must use: the DIRECT (non-pooled) endpoint
// (epic memql#1925). These locks live on one held connection for the
// leader's lifetime, so they CANNOT ride a transaction-mode PgBouncer
// pooler -- it recycles the server backend between statements and would
// silently drop the advisory lock. DirectBunDB() falls back to the main
// (pooled) pool when DIRECT_DSN is unset, so local/dev is unchanged.
func (a *App) directDBGetter() func() *bun.DB {
	return func() *bun.DB {
		if a.db == nil {
			return nil
		}
		return a.db.DirectBunDB()
	}
}

// gateDBGetter returns the *sql.DB resolver for the pool WRITE GATES run on
// (memql#6022): connections used for nothing else, opened beside the request pool
// by the database component (component/database, gate_pool.go;
// MEMQL_DB_GATE_POOL_SIZE, 4 by default). Everything that takes a write gate
// resolves its pool here. It is never the request pool -- the work under a gate
// needs a connection of that one, and its sessions end an idle transaction after
// 60 s, which would take the gate's lock with them -- and there is no fallback to
// it: nil means "shared write coordination is unavailable", and the gate says so.
func (a *App) gateDBGetter() func() *sql.DB {
	return func() *sql.DB {
		if a.db == nil {
			return nil
		}
		return a.db.GateDB()
	}
}

// maintenanceSessionOpener returns the opener of the dedicated maintenance
// session (component/database, maintenance_session.go): one connection, opened
// per run on the direct endpoint, with no statement_timeout and no client read
// deadline beyond the caller's context. The closed-chunk compaction rewrites a
// chunk for minutes on it. There is no fallback to any pool: each of them ends
// such a statement part-way, at the request deadline or at pgdriver's 10 s read
// deadline, so a node without a database answers that it has none.
func (a *App) maintenanceSessionOpener() func(context.Context) (*sql.Conn, func(), error) {
	return func(ctx context.Context) (*sql.Conn, func(), error) {
		if a.db == nil {
			return nil, nil, database.ErrMaintenanceSessionUnavailable
		}
		return a.db.OpenMaintenanceSession(ctx)
	}
}

// Engine exposes the MemQL engine wired during the engine-and-bus phase.
// Used by operator subcommands (mint, etc.) that bootstrap the App but
// don't bring up transport. Nil until engineAndBus() has run.
func (a *App) Engine() *memql.MemQLEngine { return a.engine }

// BunDB exposes the pooled database handle, for the operator subcommands that
// work at the ROW level rather than through the engine.
//
// `memql backup export` is the case that needs it: a backup is every row in the
// cluster, in storage order, streamed at constant memory. The engine's query
// path is the wrong instrument for that -- it shapes and filters per concept
// and gates per row, which is exactly right for serving a caller and exactly
// wrong for taking a faithful copy. A backup that silently omitted rows the
// query layer chose not to return would be discovered only during a restore,
// which is the worst possible moment.
//
// The authorization for this is the same one `pat mint` and
// `enrolment-token mint` rely on: somebody who can exec the binary inside the
// pod already holds the cluster's secrets. It is not reachable over any wire.
//
// Nil until the database phase has run.
func (a *App) BunDB() *bun.DB {
	if a.db == nil {
		return nil
	}
	return a.db.BunDB()
}

// IdentityService exposes the identity service wired during the
// identity integrations phase. Returned as `any` to keep
// component/identity out of non-identity builds' import graphs; the
// identity-tagged subcommand handler type-asserts back to
// *identity.Service. Nil on binaries built without -tags identity.
func (a *App) IdentityService() any { return a.identityService }

// DeployControlService exposes the deploy-control service wired during
// the identity integrations phase. Returned as `any` to keep
// component/deploycontrol out of non-identity builds' import graphs;
// the identity-tagged admin portal type-asserts back to
// *deploycontrol.Service for in-process calls. Nil on binaries built
// without -tags identity.
func (a *App) DeployControlService() any { return a.deployControlService }

// handleRoute mounts an HTTP route and records it, so the identity binary's
// boot check can account for the routes app code mounts -- not just the
// OpenAPI contract's five (memql#2939).
//
// Register through this rather than a.mux directly. A bare a.mux.HandleFunc is
// invisible to the check, which is precisely the silence #2939 exists to
// remove; app/mux_registration_test.go enforces it.
//
// Registering here is also only half of what the check needs. createHTTPServer
// reads a.registeredRoutes ONCE and every Build runs later phases after it
// (a.cluster()), so a route mounted after that point would be served by the
// same mux while the assertion never saw it -- a compliant handleRoute call in
// a late phase passed every gate green. Being recorded is not enough; being
// recorded IN TIME is the requirement, so the set seals when it is asserted
// and registering afterwards is fatal rather than silent.
func (a *App) handleRoute(pattern string, handler http.Handler) {
	a.requireUnsealedSurface(pattern)
	a.registeredRoutes = append(a.registeredRoutes, pattern)
	a.mux.Handle(pattern, handler)
}

// handleRouteFunc is handleRoute for a HandlerFunc.
func (a *App) handleRouteFunc(pattern string, handler http.HandlerFunc) {
	a.requireUnsealedSurface(pattern)
	a.registeredRoutes = append(a.registeredRoutes, pattern)
	a.mux.HandleFunc(pattern, handler)
}

// requireUnsealedSurface refuses a route registered after the unauthenticated
// surface has been asserted. Fail-fast for the same reason the assertion
// itself is fatal rather than a warning: the failure it guards against is one
// nobody would notice, and a boot warning is exactly the signal that went
// unread when the automations routes were added.
func (a *App) requireUnsealedSurface(pattern string) {
	if a.surfaceSealed {
		a.fatal("HTTP route registered after the unauthenticated surface was asserted",
			"pattern", pattern,
			"detail", "createHTTPServer has already checked the registered surface, so this "+
				"route would be served without ever being declared. Register it before "+
				"createHTTPServer runs (see app/build_<tag>.go for the phase order).")
	}
}
