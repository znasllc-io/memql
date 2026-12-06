package conformance

// harness_test.go -- the shared rig for the UTCP conformance suite (memql#1715).
//
// One *Env carries a real, fully-loaded engine (the same New + LoadUnifiedConcepts
// + Init bootstrap the cluster runs) plus a real UTCP Server head over it, so the
// suite exercises the genuine connector surface (tools/list + tools/call,
// including the run_query / run_mutation meta-tools) rather than poking engine
// internals.
//
// Postgres gating mirrors the sibling *_db_test.go pattern: probe the DSN; if no
// DB is reachable the DB-backed dimensions are reported SKIP (and the suite stays
// green for a laptop `go test ./...`). When a DB IS reachable the suite migrates
// it on connect via the production NewMemoryNodesDatabase + Start path -- so a
// blank CI Postgres comes up fully schema'd with no external migrate step.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/automations"
	automationSteps "github.com/znasllc-io/memql/component/automations/steps"
	memoryNodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/events"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/component/utcp"
)

// defaultDSN matches the readmerge / pii sibling DB tests so a developer with
// the dev cluster up gets the DB-backed dimensions for free.
//
// This is the one suite that keeps its own copy rather than routing through
// dbtest.DSN() (memql#3149), and the reason is deliberate rather than an
// oversight -- scripts/cidb's dsnLiteralExemptions records it, and reds if this
// const is ever removed without the entry going too.
//
// It is NOT that routing it would break the gate: measured 2026-08-07, adding
// the import compiles, creates no cycle, and leaves scripts/cidb green (this
// file declares no Test functions, and the db-gated scan is per-file). It is
// that an import of component/database/dbtest from a _test.go file IS
// scripts/cidb's definition of "db-gated, belongs in the db-tests lane". This
// suite runs in the separate utcp-conformance lane with its own Postgres service
// and its own HasDB gating; it never calls dbtest.Unreachable. Importing dbtest
// would make that heuristic wrong here and eventually demand a second
// hardcoded, selfPkg-shaped exemption -- a worse trade than one string.
const defaultDSN = "postgres://memql:memql_dev@localhost:5432/memql?sslmode=disable"

// ownerUID is the cluster-owner the suite acts as. Owner role clears per-row
// authz for the owned/admin constructs the lifecycle dimensions exercise.
const ownerUID = "user-conformance-owner"

// Env is the per-run conformance rig: a loaded engine, an UTCP head over it, an
// owner-scoped context, and (when reachable) a migrated Postgres handle.
type Env struct {
	Eng      *memql.MemQLEngine
	Srv      *utcp.Server
	Ctx      context.Context
	DB       *bun.DB
	Registry memoryNodes.Registry
	HasDB    bool
}

// newEnv builds an isolated rig for each test. The DSL load + engine Init is
// DB-free; the Postgres connect/migrate is best-effort and sets HasDB.
func newEnv(t *testing.T) *Env {
	t.Helper()

	if _, err := memql.LoadUnifiedConcepts(nil); err != nil {
		t.Fatalf("LoadUnifiedConcepts (dsl/ domain-first tree): %v", err)
	}
	registry := memoryNodes.DefaultRegistry()
	if registry == nil || len(registry.List()) == 0 {
		t.Fatal("concept registry empty after LoadUnifiedConcepts; DSL tree did not load")
	}

	db, hasDB := tryDB(t)

	var bunDB *bun.DB
	if hasDB {
		bunDB = db
	}

	eng, err := memql.New(bunDB)
	if err != nil {
		t.Fatalf("construct engine: %v", err)
	}
	// Quiet the provider loader (one WARN per provider when no secrets are
	// seeded -- expected here, not what the suite checks).
	eng.Logger = slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
	if err := eng.Init(registry); err != nil {
		t.Fatalf("engine.Init over the full DSL tree failed: %v", err)
	}

	// Wire the multi-step LogicRunner the same way app bootstrap does, so the
	// event-trigger dimension (#1706) can drive a multi-step event logic through
	// the genuine step registry. An in-memory event bus lets the logic's
	// publishEvent step run (no subscribers needed) instead of erroring.
	eng.SetEventBus(events.NewBus())
	eng.SetLogicRunner(automations.NewLogicRunner(eng, automationSteps.NewRegistry(), eng.Logger))

	srv := utcp.NewServer(
		slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError})),
		"memql-conformance", "test", eng,
		utcp.Config{ActingRole: string(auth.RoleOwner), ActingUser: ownerUID, Tier: utcp.DefaultTier},
	)

	ctx := auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: ownerUID, Role: auth.RoleOwner})
	ctx = auth.ContextWithToken(ctx, &auth.TokenInfo{Subject: ownerUID})

	return &Env{Eng: eng, Srv: srv, Ctx: ctx, DB: bunDB, Registry: registry, HasDB: hasDB}
}

// tryDB probes the configured DSN. When reachable it boots the production
// MemoryNodesDatabase (migrate-on-start) so a blank database is fully migrated,
// waits for readiness, and asserts the critical schema actually applied. When
// not reachable it returns (nil,false) and the DB-backed dimensions are skipped.
func tryDB(t *testing.T) (*bun.DB, bool) {
	t.Helper()
	dsn := os.Getenv("MEMQL_DATABASE_DSN")
	if dsn == "" {
		dsn = defaultDSN
	}

	// Cheap reachability probe first so the no-DB path never blocks on the
	// migrate lifecycle.
	probe := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dsn))), pgdialect.New())
	if err := probe.PingContext(context.Background()); err != nil {
		_ = probe.Close()
		t.Logf("conformance: no Postgres reachable at %s (%v) -- DB-backed dimensions will SKIP", safeDSN(dsn), err)
		return nil, false
	}
	_ = probe.Close()

	// Make sure NewMemoryNodesDatabase (which reads the env) sees the DSN we
	// just proved reachable, then migrate via the production lifecycle.
	_ = os.Setenv("MEMQL_DATABASE_DSN", dsn)
	mnd, err := memoryNodes.NewMemoryNodesDatabase()
	if err != nil {
		t.Fatalf("conformance: NewMemoryNodesDatabase: %v", err)
	}
	// Register before starting so failed readiness/schema checks also release
	// the monitor and its pools. Later row cleanups run first (LIFO).
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		mnd.ClosePool(ctx)
	})
	mnd.Start(context.Background())
	select {
	case <-mnd.Ready():
	case <-time.After(90 * time.Second):
		t.Fatalf("conformance: database did not become ready within 90s (migrations stuck?)")
	}
	if err := mnd.AssertCriticalSchema(context.Background()); err != nil {
		t.Fatalf("conformance: migrations did not apply cleanly: %v", err)
	}
	bunDB := mnd.BunDB()
	if bunDB == nil {
		t.Fatal("conformance: database ready but BunDB() is nil")
	}
	return bunDB, true
}

func safeDSN(dsn string) string {
	if i := strings.Index(dsn, "@"); i >= 0 {
		if j := strings.Index(dsn, "://"); j >= 0 && j+3 < i {
			return dsn[:j+3] + "***" + dsn[i:]
		}
	}
	return dsn
}

// ---------------------------------------------------------------------------
// listTools reads the same manual the HTTP transport serializes.
func (e *Env) listTools(t *testing.T) map[string]map[string]any {
	t.Helper()
	manual, err := e.Srv.Manual(e.Ctx, "https://example.test")
	if err != nil {
		t.Fatal(err)
	}
	tools, ok := manual["tools"].([]map[string]any)
	if !ok {
		t.Fatal("manual has no tools")
	}
	out := make(map[string]map[string]any, len(tools))
	for _, tool := range tools {
		name := tool["name"].(string)
		inputs := tool["inputs"].(map[string]any)
		out[name] = inputs["properties"].(map[string]any)["request"].(map[string]any)
	}
	return out
}

func (e *Env) toolCall(t *testing.T, name string, args map[string]any) (any, bool) {
	t.Helper()
	value, err := e.Srv.Call(e.Ctx, name, args)
	if err != nil {
		return err.Error(), true
	}
	if raw, ok := value.(json.RawMessage); ok {
		var decoded any
		if err := json.Unmarshal(raw, &decoded); err != nil {
			t.Fatal(err)
		}
		return decoded, false
	}
	return value, false
}

func (e *Env) runMutation(t *testing.T, name string, args map[string]any) any {
	t.Helper()
	out, isErr := e.toolCall(t, "run_mutation", map[string]any{"name": name, "args": args})
	if isErr {
		t.Fatalf("run_mutation %s failed: %v", name, out)
	}
	return out
}

// runQuery invokes a named query through the UTCP run_query meta-tool and returns
// the decoded result (canonical array per #1710).
func (e *Env) runQuery(t *testing.T, name string, args map[string]any) any {
	t.Helper()
	out, isErr := e.toolCall(t, "run_query", map[string]any{"name": name, "args": args})
	if isErr {
		t.Fatalf("run_query %s failed: %v", name, out)
	}
	return out
}

// runQueryServerSide executes a named query straight against the engine with
// INTERNAL origin, bypassing the UTCP meta-tool.
//
// It exists for @serverOnly constructs (memql#2800 / #2883), which run_query
// correctly refuses because UTCP is a client surface. A conformance assertion
// that needs such a query's ROWS -- rather than its reachability -- has to
// reach it the way its real callers do.
//
// Use this only where the property under test is the query's RESULT. Where the
// property is "a client may reach this", assert the refusal instead.
func (e *Env) runQueryServerSide(t *testing.T, query string) int {
	t.Helper()
	res, err := e.Eng.Execute(auth.ContextWithInternalOrigin(e.Ctx), query)
	if err != nil {
		t.Fatalf("server-side %s failed: %v", query, err)
	}
	if res == nil || res.Bundle == nil {
		return 0
	}
	return len(res.Bundle.Nodes)
}

// latestPayload reads the most-recent version of (concept, id) directly off the
// append-only MemoryNodes table -- the ground-truth read for sibling-field
// preservation + PII-scrub assertions.
func (e *Env) latestPayload(t *testing.T, conceptName, id string) map[string]any {
	t.Helper()
	var node memoryNodes.MemoryNode
	err := e.DB.NewSelect().Model(&node).
		Where("concept = ?", conceptName).
		Where("id = ?", id).
		Order("createdAt DESC").
		Limit(1).
		Scan(e.Ctx)
	if err != nil {
		t.Fatalf("read-back of %s/%s failed: %v", conceptName, id, err)
	}
	var p map[string]any
	if err := json.Unmarshal(node.Payload, &p); err != nil {
		t.Fatalf("decode payload of %s/%s: %v", conceptName, id, err)
	}
	return p
}

// uniqueSuffix is deterministic-but-unique within a process so re-runs against a
// persistent local DB don't collide.
func uniqueSuffix(name string) string {
	return fmt.Sprintf("%s-%d", name, os.Getpid())
}

// asArray coerces a decoded UTCP result to a slice, enforcing the canonical
// array envelope (#1710): a query result is ALWAYS a JSON array.
func asArray(t *testing.T, v any) []any {
	t.Helper()
	arr, ok := v.([]any)
	if !ok {
		t.Fatalf("expected a canonical array envelope (#1710), got %T: %#v", v, v)
	}
	return arr
}

// ---------------------------------------------------------------------------
// Check registry + pass-rate emission.
// ---------------------------------------------------------------------------

// check is one conformance dimension. NeedsDB marks the DB-backed dimensions
// that SKIP without Postgres.
type check struct {
	Issue   string
	Dim     string
	NeedsDB bool
	Run     func(t *testing.T, e *Env)
}

// emitPassRate logs the published pass-rate metric and, in CI, appends a
// step-summary table. Pass-rate is over the dimensions that actually RAN
// (skips are reported separately so a no-DB laptop run isn't penalised).
func emitPassRate(t *testing.T, pass, fail, skip int, rows []string) {
	ran := pass + fail
	rate := 100.0
	if ran > 0 {
		rate = float64(pass) / float64(ran) * 100
	}
	t.Logf("CONFORMANCE PASS-RATE: %d/%d ran passed (%.1f%%); %d skipped (no DB)", pass, ran, rate, skip)
	for _, r := range rows {
		t.Logf("  %s", r)
	}

	summaryPath := os.Getenv("GITHUB_STEP_SUMMARY")
	if summaryPath == "" {
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "## UTCP Conformance Suite (memql#1715)\n\n")
	fmt.Fprintf(&b, "**Pass-rate: %d/%d ran passed (%.1f%%)** -- %d skipped (no DB)\n\n", pass, ran, rate, skip)
	fmt.Fprintf(&b, "| Issue | Dimension | Result |\n|---|---|---|\n")
	for _, r := range rows {
		// rows are "RESULT #issue/dim"
		parts := strings.SplitN(r, " ", 2)
		if len(parts) != 2 {
			continue
		}
		result := parts[0]
		idDim := strings.SplitN(parts[1], "/", 2)
		issue, dim := parts[1], ""
		if len(idDim) == 2 {
			issue, dim = idDim[0], idDim[1]
		}
		fmt.Fprintf(&b, "| %s | %s | %s |\n", issue, dim, result)
	}
	f, err := os.OpenFile(summaryPath, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o644)
	if err != nil {
		t.Logf("conformance: could not open GITHUB_STEP_SUMMARY: %v", err)
		return
	}
	defer f.Close()
	if _, err := f.WriteString(b.String()); err != nil {
		t.Logf("conformance: could not write GITHUB_STEP_SUMMARY: %v", err)
	}
}
