package app

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	memoryNodesDatabase "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/logstore"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/component/metrics"
	"github.com/znasllc-io/memql/component/observe"
	"github.com/znasllc-io/memql/component/packages"
	"github.com/znasllc-io/memql/component/server"
	memqldsl "github.com/znasllc-io/memql/dsl"
	"github.com/znasllc-io/memql/integrations/azureblob"

	"github.com/uptrace/bun"
)

// databaseAndConcepts creates the database and loads and validates concepts.
func (a *App) databaseAndConcepts() {
	mnd, err := a.overrides.NewDatabase()
	if err != nil {
		a.fatal("failed to create database", "error", err)
	}
	a.db = mnd
	metrics.RegisterMigrationLockHeldSource(func() time.Duration {
		if a.db == nil {
			return 0
		}
		return a.db.MigrationLockHeldFor()
	})
	azureblob.ConfigureCapacity(func() *sql.DB {
		if a.db == nil || a.db.BunDB() == nil {
			return nil
		}
		return a.db.BunDB().DB
	}, func() *sql.DB {
		if a.db == nil {
			return nil
		}
		return a.db.GateDB()
	})

	// Product concepts can import a storefront pack's concepts. Register the
	// pack trees before this FIRST concept pass, not in the later engine
	// phase: otherwise a valid product import resolves during Analyze but is
	// still bare when the database registry is built at boot. Registration
	// declares disabled defaults; behavior remains gated by loadPackEnablement.
	a.anchorStorefrontPacks()

	// Mount any product DSL delivered at runtime via MEMQL_DSL_PATH (a bundle
	// image's init-container populates that volume) BEFORE the first Tree()
	// walk below. This is what lets a product-agnostic engine image run a
	// product's DSL with no compiled-in product code (platform-consolidation,
	// #2472). No-op when MEMQL_DSL_PATH is unset (every carrier/engine node
	// that ships its DSL at compile time).
	memqldsl.MountRuntimeDomainsFromEnv(a.Logger)

	// A runtime domain this node cannot take -- one with a construct that
	// takes the engine's or a pack's name or executor, or one a strict start
	// would refuse -- is unmounted here, before the first loader reads the
	// tree, and logged. The node starts without it; a refusal caused by the
	// engine's own tree still stops the node below.
	packages.AdmitRuntimeDomains(a.Logger)

	// Load concepts from the unified domain-first tree
	// (dsl/<domain>/concepts.memql) into the global registry. This is
	// the sole concept loader; the legacy version-directory walk
	// (LoadConcepts) was retired once the embedded concept FS emptied.
	// CONCEPT SKIPS REFUSE BOOT, under the same break-glass as every other
	// construct (memql#3622).
	//
	// This used to call LoadUnifiedConcepts, which DISCARDS the skip list --
	// a malformed concept produced a Warn and a nil error, so a product bundle
	// with one mistyped field booted green on every node and every query,
	// mutation and shape bound to that concept failed only at runtime. That is
	// exactly the pack-rot failure engine_bootstrap.go's strict gate exists to
	// prevent, and concepts were the one construct outside it: shapes already
	// fold their drops into the LoadReport and do gate boot.
	//
	// Concepts load in this phase, before the engine builds that report, so
	// the check lives here rather than there. The asymmetry was backwards --
	// a concept is the base of the dependency tree, so everything else
	// resolves against it.
	loaded, skips, err := memql.LoadUnifiedConceptsWithSkips(a.Logger)
	if err != nil {
		a.fatal("failed to load unified concepts", "error", err)
	}
	if len(skips) > 0 {
		detail := make([]string, 0, len(skips))
		for _, s := range skips {
			detail = append(detail, "  - "+s.File+": "+s.String())
		}
		joined := strings.Join(detail, "\n")
		// The heading names what was found: a domain whose language line the
		// engine refuses (memql#5357) is not a malformed concept, and the
		// operator's fix differs.
		heading := memql.ConceptSkipsHeading(skips)
		if !memql.DSLAllowSkips() {
			a.fatal("strict DSL boot refused: "+heading,
				"skipped", len(skips),
				"loaded", loaded,
				"breakGlass", memql.AllowSkipsEnvVar+"=1",
				"detail", "\n"+joined)
		}
		a.Logger.Error(memql.AllowSkipsEnvVar+" set: booting despite "+heading+" (operator break-glass)",
			"skipped", len(skips), "loaded", loaded, "detail", "\n"+joined)
	}

	a.registry = memoryNodesDatabase.DefaultRegistry()

	server.RegisterConceptsEndpoint(a.mux, a.registry)

	// The legacy `seed.memql` sidecar seeder used to be constructed and run
	// here. It is gone (memql#3176): it wrote via concept.Create directly
	// against the store, bypassing executeWrite and therefore every write
	// guard hooked there. Authored seeds go through the SeedMaterializer,
	// which takes the guarded path. See the guard in
	// unguarded_concept_create_test.go at the repo root.
	a.Dependencies = append(a.Dependencies, a.db)

	// Readiness probe (#657): GET /readyz asserts critical schema presence so a
	// deploy gate can prove migrations actually applied WITHOUT DB credentials
	// (the staging DB is firewalled to in-cluster egress). The closure resolves
	// a.db lazily; a not-yet-connected DB reports not-ready instead of panicking.
	// Runtime counterpart to the #671 migrate gate.
	server.RegisterReadinessCheck("critical-schema", func(ctx context.Context) error {
		if a.db == nil {
			return fmt.Errorf("database not initialized")
		}
		return a.db.AssertCriticalSchema(ctx)
	})

	// Observe runtime: wire the TimescaleDB sink so instrumentation
	// calls via component/observe land in the code_invocation
	// hypertable. Closure captures a.db; resolution is lazy at Start
	// time so the sink doesn't depend on a particular db init order.
	provider := func() *bun.DB {
		if a.db == nil {
			return nil
		}
		return a.db.BunDB()
	}
	schemaCompactor, err := memoryNodesDatabase.NewSchemaCompactor(provider, a.startupNodeID, a.Logger)
	if err != nil {
		a.fatal("invalid schema-reference activation configuration", "error", err)
	}
	a.Dependencies = append(a.Dependencies, schemaCompactor)
	observeSink := observe.NewSinkComponent(a.Logger, provider, observe.TimescaleSinkOptions{Logger: a.Logger}, 0)
	a.Dependencies = append(a.Dependencies, observeSink)

	// The log store (epic memql#4893): the batching sink that persists every
	// line core/logger's handler chain forwards -- this node's own lines and
	// the OS's, through logsRecordClient -- into the log_line hypertable. On
	// EVERY node type, beside the observe sink and over the same lazily
	// resolved handle, at the same order. Registering it installs it as the
	// process's logger.Sink, which drains the pre-boot ring so the lines
	// written before this point are kept too. Without a database it installs
	// a no-op sink and says so once; the console is untouched either way.
	logsSink := logstore.NewSinkComponent(a.Logger, provider, logstore.SinkOptions{Logger: a.Logger}, 0)
	a.Dependencies = append(a.Dependencies, logsSink)

	// The hold line of desktopAccess (desktop-access design, section 3): the
	// reference a held answer carries must be findable in Logs, so the line is
	// written through logstore.InsertNow, confirmed, never through the
	// droppable queue. Installed beside the sink and under the same condition
	// (every node type, because any node can answer desktopAccess), and it
	// resolves logstore.Current() at call time. A node whose sink is the
	// no-op one (no database) has no Current(), so the recorder reports
	// ErrNoStore and that node's held answers carry NO reference: no
	// reference is honest, one naming a line nobody can find is not. "Held"
	// is the engine's word for a person with no model access set up, whom
	// MemQL OS shows no Ask (desktop_access.go, top).
	memql.SetAccessHoldRecorder(logstore.RecordAccessHold)
}
