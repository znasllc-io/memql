package app

import (
	"context"
	"os"
	"time"

	"github.com/znasllc-io/memql/component/automations"
	automationSteps "github.com/znasllc-io/memql/component/automations/steps"
	"github.com/znasllc-io/memql/component/automations/workflowhost"
	"github.com/znasllc-io/memql/component/bus"
	"github.com/znasllc-io/memql/component/campaigns"
	"github.com/znasllc-io/memql/component/datasync"
	"github.com/znasllc-io/memql/component/envregistry"
	"github.com/znasllc-io/memql/component/events"
	"github.com/znasllc-io/memql/component/memql"
	nodeMetadata "github.com/znasllc-io/memql/component/metadata"
	"github.com/znasllc-io/memql/component/observe"
	"github.com/znasllc-io/memql/component/outbound"
	"github.com/znasllc-io/memql/component/router"
	"github.com/znasllc-io/memql/integrations/email"
)

// engineAndBus creates the MemQL engine, sets up the component bus wiring,
// event bus, telemetry, automation scheduler, and Polyphon score engine.
func (a *App) engineAndBus() {
	memEngine, err := a.overrides.NewEngine(nil)
	if err != nil {
		a.fatal("failed to create memory engine", "error", err, "component", memql.ComponentName)
	}
	a.engine = memEngine

	// Start the database synchronously and wire its handle into the
	// engine BEFORE Init. Init runs the provider loader, which
	// resolves auth.apiKey="${MEMQL_SI_X_API_KEY}" placeholders
	// against v1:platform:globalSecret rows -- that lookup needs a
	// live DB handle. Database.Start is idempotent
	// (ErrLifecycleAlreadyRunning is swallowed), so main.go's later
	// StartDependencies call is safe.
	//
	// Subtle: the context passed to a.db.Start becomes the lifetime
	// context of the database's run loop. We MUST NOT cancel it when
	// this function returns -- doing so triggers cleanupAfterRun,
	// which nils out d.Bun and turns every subsequent query into
	// "memory engine database not configured." Use a process-
	// lifetime context here. The wait-for-ready is bounded by a
	// SEPARATE short-lived timeout so a stuck DB still fails fast at
	// boot without coupling that timeout to the run loop's lifetime.
	a.db.Start(context.Background())
	waitCtx, waitCancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer waitCancel()
	select {
	case <-a.db.Ready():
	case <-waitCtx.Done():
		a.fatal("database did not become ready before engine init", "error", waitCtx.Err(), "component", memql.ComponentName)
	}
	if a.db.BunDB() == nil {
		a.fatal("memory nodes database bun handle not available", "component", memql.ComponentName)
	}
	a.engine.SetDatabaseGetter(a.db.BunDB)
	a.engine.SetAskCoordinationPool(a.gateDBGetter())

	// Per-instance pack enablement (module-registry design section 4.2):
	// read v1:platform:packState in the window where the database is live
	// and no behavioral DSL loader has run, so Init below loads a disabled pack
	// mounted-inert (concepts only) and phase 4 skips its Go factories.
	// This ordering is the whole mechanism -- moving Init above this call
	// would load every pack's behavioral constructs before the node knows
	// which packs the instance has switched off.
	// The database phase already registered the storefront pack trees and
	// their disabled defaults before resolving product concept imports. Fold
	// instance rows over those defaults before any behavioral constructs load.

	a.loadPackEnablement()

	if err := a.engine.Init(a.registry); err != nil {
		a.fatal("failed to initialize memory engine", "error", err, "component", memql.ComponentName)
	}
	a.engine.SetServiceVersion(a.Version)
	// Engine.Partition() defaults to "default"; the active partition
	// per request is set on the gRPC envelope and propagated through
	// context (see component/memql/partition_context.go).

	// Initialize metadata collector for enriching mutations with contextual metadata.
	// The instance is the hostname, which Kubernetes sets to the pod's name.
	serverInstance, _ := os.Hostname()
	a.engine.SetMetadataCollector(nodeMetadata.NewCollector(
		nodeMetadata.ServerMeta{
			Region:   os.Getenv("MEMQL_REGION"),
			NodeType: os.Getenv("MEMQL_NODE_TYPE"),
			Version:  a.Version,
			Instance: serverInstance,
		},
		os.Getenv("MEMQL_GEOIP_DB_PATH"),
		a.Logger,
	))

	// Create event bus (creates its own logger via common.NewLogger)
	a.eventBus = events.NewBus()

	// Create channel-based communication wiring
	channelCfg := bus.DefaultChannelConfig()
	a.wiring = bus.NewWiring(channelCfg)

	// Bridge channel-based EventPublish messages into existing pub/sub
	go a.eventBus.RunWithChannel(context.Background(), a.wiring.EventPublishCh)

	// Start telemetry collector for channel metrics
	telemetry := bus.NewTelemetry(a.wiring, a.Logger)
	telemetry.Start(context.Background())

	a.Logger.Info("channel-based component bus initialized",
		"default_buffer", channelCfg.Default,
		"channels", len(a.wiring.Channels()),
	)

	// Wire bus and event bus to engine
	a.engine.SetWiring(a.wiring)
	a.engine.SetEventBus(a.eventBus)

	// Audit sink for the authored-lifecycle acts the engine emits from INSIDE
	// its own paths -- currently the breaking concept schema-change override
	// (memql#3757), which is reached from the promote path and so has no
	// AuthoredRuntimeDeps to carry a sink the way the activation path does. Same
	// adapter, same identity audit logger, same v1:identity:auditEvent rows.
	a.engine.SetAuthoredAuditSink(authoredAuditSink{logger: a.authoredAuditLogger()})

	// Bridge codeProfile concept events into the observe runtime's
	// per-FQN cache. Subscribes immediately; lifecycle is owned by
	// the dependency chain so Stop() removes the subscription on
	// shutdown.
	a.Dependencies = append(a.Dependencies, observe.NewCodeProfileSubscriber(a.Logger, a.eventBus))

	// Create automation scheduler (creates its own logger via common.NewLogger)
	a.automationLoader = automations.NewLoader(automations.LoaderOptions{
		Logger:   nil,
		Registry: a.registry,
		// The static loop check reads what each automation writes from the
		// engine's function registry, loaded by Init above (memql#5381).
		Functions: a.engine.Functions(),
	})

	// Strict automation boot (memql#2830). The scheduler loads automations
	// from its own goroutine, where a load error can only be LOGGED -- the
	// node would come up green with the broken automation silently missing.
	// So gate it here, synchronously, where a.fatal can still refuse the
	// boot. This is the automation-tree half of the same strict-boot
	// contract engine.Init enforces for every other construct kind;
	// MEMQL_DSL_ALLOW_SKIPS is the shared operator break-glass.
	loadedAutomations, err := a.automationLoader.LoadAll()
	if err != nil {
		a.fatal("automation tree failed to load", "error", err, "component", automations.ComponentName)
	}

	a.stepRegistry = automationSteps.NewRegistry()

	// #561: elect one cluster-wide owner of SCHEDULED (cron) automations via
	// a Postgres advisory lock, so the daily purges + the */5min feedback
	// sweep run once across the whole cluster instead of once per node-type
	// (and once per replica once the node-types scale). Started BEFORE the
	// scheduler so the lock is held by the time the first cron can fire.
	//
	// memql#1930: the lock is session-scoped and held for the leader's
	// LIFETIME, so it resolves its connection via the DIRECT (non-pooled)
	// endpoint -- a transaction-mode pooler would recycle the backend out
	// from under the held lock. Unchanged when DIRECT_DSN is unset.
	cronLeader := automations.NewCronLeader(a.directDBGetter(), a.Logger)
	a.Dependencies = append(a.Dependencies, cronLeader)

	// #561: cross-replica idempotency for EVENT-triggered automations. When a
	// node-type runs >=2 replicas an event can reach more than one (the
	// EventBridge dedup is per-process); the guard claims each execution in
	// the DB so exactly one replica runs it, and logs/counts any prevented
	// duplicate so a double-fire is always observable.
	clusterGuard := automations.NewClusterExecutionGuard(a.db.BunDB, a.Logger)
	a.Dependencies = append(a.Dependencies, clusterGuard)
	// Stash for the planner integration's plan-execution claim (memql#1363):
	// the same guard instance gates approved-plan dispatch across replicas.
	a.clusterGuard = clusterGuard

	// memql#2521: the outbound-delivery worker drains
	// v1:platform:outboundRequest rows products stage from pure DSL and
	// delivers them (email via the engine email integration, webhook via
	// HTTPS POST). Deny-by-default: without a MEMQL_OUTBOUND_*_ALLOWLIST
	// the worker refuses that medium's rows loudly, so an unconfigured
	// node never egresses. The cluster guard keys each (row, attempt) so
	// multi-replica deployments deliver once.
	outboundWorker := outbound.NewWorker(
		&OutboundEngineAdapter{Engine: a.engine},
		clusterGuard,
		a.eventBus,
		map[string]outbound.Transport{
			"email":   outbound.NewEmailTransport(a.engine, a.Logger),
			"webhook": outbound.NewWebhookTransport(),
		},
		a.Logger,
	)
	// memql#5480: a webhook row may name the globalSecret holding its URL
	// instead of carrying the URL, because a Discord webhook's token is in
	// its path. The worker reads the value at send time through the same
	// system-secret resolver the plug-in context hands integrations, and it
	// lives in memory for one attempt.
	outboundWorker.Secrets = a.engine.ResolveSystemSecret
	a.Dependencies = append(a.Dependencies, outboundWorker)

	// memql#3348: the campaign sending engine. Drains
	// v1:campaigns:sendJob rows, enforces the cluster-wide suppression
	// list at the point of send, paces itself against the provider's rate
	// limit and obeys its 429s, and writes the per-recipient delivery
	// ledger that makes a resumed send idempotent.
	//
	// Registered as an INTEGRATION as well as a dependency: the same
	// object carries the drain loop and the DSL-callable surface
	// (campaignStartSend / PauseSend / ResumeSend / Suppress /
	// RecordFeedback), because starting a send is a preflight over
	// several rows plus two writes -- neither expressible in a mutation
	// body -- and the preflight has to consult the very config the worker
	// runs on.
	//
	// It is wired here rather than as a self-registering plug-in for the
	// reason app/plugins_core.go states: the cluster guard is not on
	// PluginContext, and without it two replicas drain the same campaign
	// whenever a drain lease handover overlaps two passes. Nor is the cron
	// leader, whose scoped lease decides which ONE node drains.
	//
	// The email sender is resolved at SEND time off the integration
	// registry, mirroring outbound.EmailTransport: on a booting node the
	// registry is not yet populated, and a sender captured now would be
	// nil forever.
	campaignWorker := campaigns.NewWorker(
		&CampaignsEngineAdapter{Engine: a.engine},
		clusterGuard,
		a.campaignEmailSender,
		a.Logger,
		a.gateDBGetter(),
	)
	// The drain runs on one node at a time: the one holding the cron
	// leader's campaigns.DrainLeaseScope lease (app/campaign_drain_lease.go,
	// component/campaigns/drain_lease.go). Before it, every node drained
	// every 15 s and the drain's reads and per-journey lock waits multiplied
	// by the pod count while one pod at a time did the work.
	wireCampaignDrainLease(campaignWorker, cronLeader)
	// memql#6022: the sweep that puts the address digest on recipients written
	// without one. It runs from the worker, ten minutes after this node boots and
	// hourly after that -- NOT from a migration, which would run before the
	// rollout, while replicas of the previous release (which cannot write a
	// recipient that carries the field) are still serving.
	campaignWorker.SetRecipientDigestSweep(a.campaignRecipientDigestSweep)
	// Starting, cancelling and retrying an email composition open and cancel a
	// work goal on the Apps route and ask the app doors whether the caller has
	// a signed-in app (app/campaigns_composition.go). Each seam resolves the
	// work runtime and the doors when it is called: neither exists yet here.
	a.wireCampaignComposition(campaignWorker)
	a.Dependencies = append(a.Dependencies, campaignWorker)
	if err := a.engine.RegisterIntegration(campaignWorker); err != nil {
		a.fatal("failed to register campaigns integration", "error", err)
	}

	// memql#4824: the Graph mailbox reader -- the other end of the loop the
	// worker above opens. On the Graph transport a failed delivery comes
	// back as a `multipart/report` DSN mailed to the sending mailbox, not as
	// a webhook, so without something reading that mailbox the suppression
	// list starves on the one transport this deployment actually sends on.
	// It stages what it finds as v1:platform:inboundRequest rows and the
	// existing feedback automation takes over.
	//
	// Wired HERE rather than as a self-registering plug-in, for BOTH of the
	// reasons the campaigns worker is:
	//
	//  1. The cluster execution guard is not on PluginContext, and it is not
	//     optional here -- two replicas polling one mailbox both list it and
	//     both race to mark the same message read, so the loser's PATCH
	//     404s on a message that has already moved. The claim is per PASS
	//     because the listing is the racy part.
	//  2. Whether campaigns are enabled is component/campaigns' answer, and
	//     integrations/email must not grow an edge to that package to ask
	//     it. The config is already loaded here; passing it in is one
	//     definition of the switch instead of two.
	//
	// The sender resolves at POLL time off the integration registry, the
	// same seam and for the same reason as the worker's.
	ndrPoller := email.NewNDRPoller(
		&CampaignsEngineAdapter{Engine: a.engine},
		clusterGuard,
		a.campaignEmailSender,
		campaigns.LoadConfig().Enabled,
		a.Logger,
	)
	a.Dependencies = append(a.Dependencies, ndrPoller, email.NewOperationPoller(a.emailIntegration, a.Logger))

	// epic memql#4378: the outbox drain worker. Delivers every change to
	// an ORIGIN concept out to the systems that mirror it, with an
	// idempotency key, backoff, dead-lettering and audit.
	//
	// Wired HERE rather than as a self-registering plug-in for exactly
	// the reason the campaigns worker above is: the cluster execution
	// guard is not on PluginContext, and without it two replicas drain
	// the same connector concurrently -- at which point the only thing
	// between MemQL and a double delivery is the receiver honouring the
	// idempotency key, which is a promise about somebody else's system.
	//
	// The rest of the runtime -- the inbound dispatcher and the two
	// runners -- IS a self-registering plug-in (component/datasync/
	// plugin.go), because none of it needs the guard: the inbound
	// automation is already claimed by the scheduler, and a backfill is
	// operator-driven.
	drainWorker := datasync.NewWorker(
		&CampaignsEngineAdapter{Engine: a.engine},
		clusterGuard,
		a.Logger,
	)
	a.Dependencies = append(a.Dependencies, drainWorker)

	scheduleGate, err := a.scheduledAutomationGate(cronLeader, loadedAutomations)
	if err != nil {
		a.fatal("invalid automation schedule placement", "error", err)
	}
	a.automationScheduler, err = automations.NewScheduler(automations.SchedulerOptions{
		Logger:       nil,
		Loader:       a.automationLoader,
		Engine:       a.engine,
		EventBus:     a.eventBus,
		StepRegistry: a.stepRegistry,
		LeaderGate:   cronLeader.IsLeader,
		ScheduleGate: scheduleGate,
		ClusterGuard: clusterGuard,
	})
	if err != nil {
		a.fatal("failed to create automation scheduler", "error", err, "component", automations.ComponentName)
	}
	a.automationScheduler.SetWiring(a.wiring)

	// F.5 of the ctx-envelope purge: wire the multi-step Logic
	// dispatcher. Reuses the same step registry the automation
	// scheduler uses so Logic step executors (function / query /
	// mutation / forEach / parallel / switch) get the same
	// integration plug-ins, AI providers, and caching behaviour.
	// When this binary doesn't include the automations package
	// the engine keeps its "no LogicRunner wired" error path and
	// single-step Logic dispatch continues to work unchanged.
	a.engine.SetScopedWorkflowRunner(func(ctx context.Context, name string, args map[string]any, operations map[string]memql.WorkflowOperation) (any, error) {
		return workflowhost.Run(ctx, name, args, workflowhost.Options{Logger: a.Logger, AmbientEngine: a.engine, Operations: operations})
	})
	a.engine.SetScopedSnapshotRunner(func(ctx context.Context, value map[string]any, contract, entry string, args map[string]any, operations map[string]memql.WorkflowOperation) (any, error) {
		return workflowhost.RunPhase(ctx, value, contract, entry, args, workflowhost.Options{Logger: a.Logger, AmbientEngine: a.engine, Operations: operations})
	})
	a.engine.SetLogicRunner(automations.NewLogicRunner(a.engine, a.stepRegistry, a.Logger))
	automations.InstallBeforeWriteHooks(a.engine, loadedAutomations, a.stepRegistry, a.Logger)

	// Automations are the one runnable construct kind the engine holds no
	// registry for -- the scheduler owns them -- so the construct catalog
	// (memql#3749) reads them back through this seam. A binary with no
	// scheduler leaves it unwired and reports no automations, which for that
	// node is the truth rather than a gap.
	a.engine.SetAutomationCataloger(a.automationScheduler)

	// The same seam, for the automation graph MemQL OS's Cluster >
	// Automations section draws (memql#5384): the static loop graph over the
	// automations this scheduler registered, built once per registered set.
	// Unwired, the automationGraph builtin refuses rather than answering an
	// empty graph.
	a.engine.SetAutomationGraphSource(a.automationScheduler)

	a.Dependencies = append(a.Dependencies, a.engine)
	a.Dependencies = append(a.Dependencies, a.automationScheduler)

	// Account stamping's rollout switch (component/memql/account_ownership_runner.go).
	// The engine records the account of a row only once every live node runs an
	// engine that knows the accountId field, and a node learns that from the
	// database through this runner. Without it the engine's flag stays off on
	// this node for good: it never stamps, and it never assigns the rows written
	// before. On EVERY node type, which is why it is built here and not in one
	// role's phase: the stamp is in the write path every node type runs.
	//
	// Registered after the engine, so it is started after it and, at the same
	// order, stopped before it. It reports ready only after its first reading of
	// the switch, bounded at five seconds, so a node restarting into a cluster
	// that already stamps has its flag on before it takes requests. The database
	// handle and the node id are the app's own getters, resolved on every tick,
	// because the node's identity is not known until the cluster phase. A value
	// of MEMQL_ACCOUNT_STAMPING_ACTIVATE that is not a boolean refuses the boot
	// here.
	accountOwnership, err := memql.NewAccountOwnershipRunner(a.engine, a.BunDB, a.startupNodeID, a.Logger)
	if err != nil {
		a.fatal("invalid account-stamping activation configuration", "error", err, "component", memql.ComponentName)
	}
	a.Dependencies = append(a.Dependencies, accountOwnership)

	// Required accounts' day-one list (component/memql/account_required.go,
	// client approval design step 4). Once per installation the engine records
	// who is in no account on the day this release first runs, and places a
	// person whose role is scoped to a client account in that account. The
	// pass has no other caller, so without this runner the list is never
	// recorded and nobody is placed by their role. On EVERY node type, as the
	// account ownership runner is: whichever node asks first records the list,
	// and the others find it recorded and stop asking. Registered after the
	// engine, so it is started after it and, at the same order, stopped before
	// it; it reports started at once and first asks thirty seconds later.
	accountRequired := memql.NewAccountRequiredRunner(a.engine, a.BunDB, a.Logger)
	a.Dependencies = append(a.Dependencies, accountRequired)

	// The lookup table's runner (component/memql/lookup_table_runner.go). Every
	// lookup asks the engine whether to read memory_lookup or the old index, and
	// the engine learns the cluster's answer only from this runner, which also
	// speaks for this node in the switch's handshake and, on the node holding
	// the lease, runs the job that fills the table, checks it and drops the old
	// indexes. On EVERY node type, for the same reason as account stamping:
	// every node type runs lookups. Registered after the engine; it reads the
	// switch once, bounded at five seconds, before it reports started.
	lookupTable, err := memql.NewLookupTableRunner(a.engine, a.BunDB, a.startupNodeID, a.Logger)
	if err != nil {
		a.fatal("could not build the lookup table runner", "error", err, "component", memql.ComponentName)
	}
	a.Dependencies = append(a.Dependencies, lookupTable)

	// Stand up the owner-scoped authored-construct runtime (epic memql#954,
	// #961 / #959 live glue): registry + per-owner scheduler (run hook -> the
	// authored runner: event firings claimed once per event across replicas,
	// scheduled firings unclaimed) + per-automation breaker (onTrip -> the
	// engine's PauseTrippedAutomation, which pauses the version that failed on
	// every replica and records it) + the cluster-wide global kill switch. The
	// cluster owner gate, which places scheduled firings, is wired later in the
	// cluster phase.
	a.wireAuthoredRuntime()

	// Kick off the seed materializer in the background, but only AFTER
	// the engine's Ready channel closes -- the engine's database
	// getter (SetDatabaseGetter) is wired by its PrepareHook during
	// startDependencies, NOT during Init. If the materializer's
	// goroutine fires too early it gets "memory engine database not
	// configured" from every engine.Execute and writes zero rows
	// (which is exactly the bug the agents-empty cockpit was
	// reporting). The startup sweep iterates v1:identity:user to
	// materialize per-user seeds (GA + Planner + Trainer rows for
	// every existing user) and subscribes to user-create events for
	// runtime fanout. Failures stay logged and don't crash boot.
	if sm := a.engine.SeedMaterializer(); sm != nil {
		go func() {
			<-a.engine.Ready()
			if err := sm.Start(context.Background()); err != nil {
				a.Logger.Warn("seed materializer failed to start",
					"component", "memql.seedMaterializer", "error", err)
			}
		}()
	}

	// First-deploy default injection (Epic 7 / memql#2109): seed the
	// registry's DEFAULTED platform-scoped vars/secrets as cluster
	// variable/secret rows, but ONLY IF ABSENT -- a re-deploy where an
	// operator already set a value is a strict NO-OP. Loads the same
	// manifest envregistry loads and boot-validates against, so all three
	// consumers read one source of truth. Runs in the background after
	// the engine's Ready channel closes (same gate as the seed
	// materializer: the DB getter is wired during startDependencies, not
	// Init). Safe to run on every node concurrently -- the only-if-absent
	// check + deterministic-id upserts make racing replicas converge on
	// one row without clobbering an operator edit. Failures stay logged
	// and never crash boot.
	if manifest, mErr := envregistry.LoadManifest(""); mErr != nil {
		a.Logger.Warn("default injection skipped: could not load env-var registry manifest",
			"component", "memql.defaultInjector", "error", mErr)
	} else if di := memql.NewDefaultInjector(a.engine, manifest); di != nil {
		go func() {
			<-a.engine.Ready()
			if _, err := di.InjectDefaults(context.Background()); err != nil {
				a.Logger.Warn("default injection sweep failed",
					"component", "memql.defaultInjector", "error", err)
			}
		}()
	}

	// AI Router: embedded in every AI-calling node. Takes the provider
	// registry (for lookup + pricing) and the engine (to write
	// v1:router:call rows via recordRouterCall). The router is
	// never a separate node; it's a library the agent replier, the
	// gRPC AI handlers, and future policy-driven call sites all share.
	a.wireFleetCatalog()
	a.router = router.New(a.engine.Providers(), a.engine.Policies(), a.engine.Rules(), a.engine, a.Logger)

	// THE SETTER IS THE FEATURE (epic memql#5127, design D2). The engine holds
	// the router as an INTERFACE -- component/router imports component/memql
	// and the dependency cannot go back -- and this line is the only place in
	// the tree where the two halves meet. Without it every call site that was
	// re-pointed onto the seam gets ErrAIResolverUnwired, and with a fallback
	// in place of that refusal it would instead get whatever the registry
	// happened to default to, spending money on a paid vendor model and
	// recording no decision. A seam whose setter is never called is green,
	// silent and inert; app/ai_resolver_wiring_test.go asserts this call
	// exists for exactly that reason.
	a.engine.SetAIResolver(a.router)

	// NO "default" FIELD (epic memql#5137, D3). The registry has no default any
	// more, and logging one was the last place in the tree still claiming a paid
	// model was the cluster's ordinary choice.
	a.Logger.Info("AI Router initialized",
		"providers", a.engine.Providers().Count(),
		"policies", a.engine.Policies().Count(),
		"rules", a.engine.Rules().Count(),
	)
}
