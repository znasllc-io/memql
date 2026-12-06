//go:build utcp

package utcp

// Exercise native discovery with the same embedded DSL catalog as the UTCP node.

import (
	"context"

	"io"
	"log/slog"
	"strings"
	"testing"

	concept "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/memql"
)

// loadedEngine builds a real *memql.MemQLEngine with the full embedded DSL tree
// loaded (concepts + specs/shapes/functions/builtins/tools/prompts/providers),
// mirroring the engine bootstrap in component/memql/engine_load_smoke_test.go.
// No Postgres is required: the DSL load + validation is DB-free.
func loadedEngine(t *testing.T) *memql.MemQLEngine {
	t.Helper()
	if _, err := memql.LoadUnifiedConcepts(nil); err != nil {
		t.Fatalf("LoadUnifiedConcepts (dsl/ domain-first tree): %v", err)
	}
	registry := concept.DefaultRegistry()
	if registry == nil || len(registry.List()) == 0 {
		t.Fatal("concept registry is empty after LoadUnifiedConcepts; DSL tree did not load")
	}
	eng, err := memql.New(nil)
	if err != nil {
		t.Fatalf("construct engine: %v", err)
	}
	// Quiet the provider loader (one WARN per provider when no secrets are seeded;
	// expected here, not what this test checks).
	eng.Logger = slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
	if err := eng.Init(registry); err != nil {
		t.Fatalf("engine.Init over the full DSL tree failed: %v", err)
	}
	return eng
}

// Exercise the authoring path over the production DSL and then build a manual
// for just these two authorized operations without executing either one.
func TestManualUsesAuthoredSettingsOperationLabels(t *testing.T) {
	registry := loadedEngine(t).Functions()
	available := newFakeEngine()
	expected := map[string]struct{ label, purpose string }{
		"externalConnectionsMine":      {"Your external connections", "See the services connected to your account."},
		"disconnectExternalConnection": {"Disconnect an external connection", "Remove this saved connection while keeping provider access and deployed sites active."},
	}
	for name := range expected {
		fn, ok := registry.Lookup(name)
		if !ok {
			t.Fatalf("missing platform operation %s", name)
		}
		available.promotedFnTools = append(available.promotedFnTools, map[string]any{
			"name": fn.Name, "description": fn.Description, "kind": fn.FunctionKind, "app": "settings",
		})
	}
	srv := NewServer(nil, "memql", "1", available, Config{ActingUser: "reader", ActingRole: "reader", Tier: TierSealed})
	manual, err := srv.Manual(context.Background(), "https://example.org")
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range manual["tools"].([]map[string]any) {
		name := tool["name"].(string)
		want, ok := expected[name]
		if !ok {
			continue
		}
		description := tool["description"].(string)
		if got := tool["x_memql"].(map[string]any)["label"]; got != want.label || !strings.HasPrefix(description, want.purpose) || strings.Contains(description, "# ") {
			t.Errorf("%s: label %q, description %q", name, got, description)
		}
		if url := tool["tool_call_template"].(map[string]any)["url"]; url != "https://example.org/utcp/tools/"+name {
			t.Errorf("%s: call template changed to %q", name, url)
		}
		delete(expected, name)
	}
	if len(expected) != 0 {
		t.Errorf("operations missing from manual: %v", expected)
	}
}

// TestRealEngineExposesResourcesAndPrompts is the #1598 smoke assertion: over a
// real, fully-loaded engine the deployed-style surface must expose >0 resources
// AND >0 prompts. This is what the connector hits as list_concept_resources +
// list_prompts. It fails if asResourceEngine(s.engine) is nil (bridge not wired)
// or if the engine carries no concepts/prompts under the utcp build.
func TestRealEngineExposesResourcesAndPrompts(t *testing.T) {
	eng := loadedEngine(t)

	// Guard the seam directly first: the real engine MUST satisfy the
	// ResourceEngine bridge the server adapts s.engine through. A nil here is the
	// exact failure mode #1598 suspected on the deployed node.
	if asResourceEngine(eng) == nil {
		t.Fatal("asResourceEngine(*memql.MemQLEngine) returned nil: the ResourceEngine bridge is not satisfied -- list_concept_resources + list_prompts would be empty on the deployed utcp node (#1598)")
	}

	s := NewServer(slog.Default(), "memql-utcp", "test", eng, Config{})

	r, err := s.Call(context.Background(), "list_concept_resources", nil)
	if err != nil {
		t.Fatal(err)
	}
	resources := r.([]map[string]any)
	if len(resources) == 0 {
		t.Fatal("list_concept_resources returned 0 resources over a fully-loaded engine: the concept-resource surface is empty (#1598)")
	}

	p, err := s.Call(context.Background(), "list_prompts", nil)
	if err != nil {
		t.Fatal(err)
	}
	prompts := p.([]map[string]any)
	if len(prompts) == 0 {
		t.Fatal("list_prompts returned 0 prompts over a fully-loaded engine: the DSL-prompt surface is empty (#1598)")
	}

	t.Logf("real-engine UTCP surface: %d resources, %d prompts", len(resources), len(prompts))
}

// TestRealEngineCuratedToolSurface pins the curated tool-surface decision
// over a real, fully-loaded engine: describeFunction (function/arg
// introspection) is in the curated @utcp allowlist because it materially
// improves UTCP-client usability; searchUsers (already @utcp) stays in. This
// is the #1596/#1646 gate.
//
// recentChat (the space-chat lens, #1684) was in this surface until #1976
// moved it to the product pack (the pack's tools file) -- it binds the
// chat integration's recentChat builtin, a product capability, so
// it is no longer in the engine-only core surface loadedEngine builds. The
// carrier build (pack registered) re-adds it; the pack covers its @utcp tag.
func TestRealEngineCuratedToolSurface(t *testing.T) {
	eng := loadedEngine(t)

	names := map[string]bool{}
	for _, m := range listUTCPTools(asPerson("assistant"), asEngine(eng), "assistant", TierSealed, "") {
		if n, _ := m["name"].(string); n != "" {
			names[n] = true
		}
	}

	if !names["describeFunction"] {
		t.Errorf("describeFunction must be in the curated UTCP surface (#1646); got tools %v", names)
	}
	if !names["searchUsers"] {
		t.Errorf("searchUsers (already @utcp) must remain in the curated UTCP surface; got tools %v", names)
	}
}

// TestWorkJournalIsNotReachableOverUTCP is what became of
// TestHarnessStepChainReachableOverUTCP when the work spine retired the harness
// (epic memql#4962).
//
// THE ORIGINAL PROPERTY (memql#1679) WAS: a mutation chain an agent must call
// IN SEQUENCE has to be promoted WHOLE, because a half-promoted chain is worse
// than none -- the agent gets to `pending` and stops. Its subject was the seven
// harness step-chain mutations, and all seven are deleted. There is no promoted
// mutation chain left in the tree to re-point it at: every @utcp-promoted
// function today is a READ.
//
// SO THE TEST IS INVERTED RATHER THAN DELETED, because the work spine gives the
// same question a new and sharper answer. The journal's writes are the engine's
// testimony about its own execution: a caller who can insert a run or a step row
// can claim an execution that never happened, and resume, replay and recall will
// serve that forgery back as fact. Every one of them is @serverOnly for exactly
// that reason -- so the property worth guarding is that NONE of them is
// reachable over the connector, which is the opposite of what #1679 asked and
// the same kind of claim.
//
// The promoted set is asserted NON-EMPTY first. Without that, a build in which
// promotion is broken outright would satisfy every absence check below while
// measuring nothing.
func TestWorkJournalIsNotReachableOverUTCP(t *testing.T) {
	eng := loadedEngine(t)

	promoted := map[string]bool{}
	for _, m := range eng.UTCPPromotedFunctionTools() {
		if n, _ := m["name"].(string); n != "" {
			promoted[n] = true
		}
	}
	if len(promoted) == 0 {
		t.Fatal("no functions are @utcp-promoted at all, so the absence checks below prove nothing " +
			"-- promotion itself is broken, or loadedEngine did not load the tree")
	}

	s := NewServer(slog.Default(), "memql-utcp", "test", eng, Config{})
	toolNames := map[string]bool{}
	defs, err := s.definitions(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range defs {
		if m == nil {
			continue
		}
		if n, _ := m["name"].(string); n != "" {
			toolNames[n] = true
		}
	}
	if len(toolNames) == 0 {
		t.Fatal("tool discovery came back empty, so the absence checks below prove nothing")
	}

	// The journal's writers, plus the two reads resume makes under the
	// synthetic cluster actor. A caller reaching any of these is either
	// forging an execution record or reading another tenant's run.
	sealed := []string{
		"createWorkRun",
		"updateWorkRun",
		"createWorkStep",
		"updateWorkStep",
		"createWorkGoal",
		"createWorkModelCall",
		"createWorkObservation",
		"createWorkApproval",
		"decideWorkApproval",
		"workRunById",
		"workStepsForRun",
	}
	for _, name := range sealed {
		if promoted[name] {
			t.Errorf("%q is @utcp-promoted. It is @serverOnly: a client-reachable write here forges an "+
				"execution record that resume and replay then serve back as fact (work spine, epic memql#4962)", name)
		}
		if toolNames[name] {
			t.Errorf("%q appears in tool discovery over the UTCP server, so it is callable by a connected agent", name)
		}
	}

	// The owner-facing reads are @actor and caller-scoped rather than
	// @serverOnly, so they are ALLOWED to be promoted -- this test must not
	// grow into "nothing in the work namespace may ever be reachable".
	t.Logf("work journal UTCP surface: %d sealed constructs absent from a %d-tool surface",
		len(sealed), len(toolNames))
}
