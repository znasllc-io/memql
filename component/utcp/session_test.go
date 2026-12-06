package utcp

// Phase 3 (#1533) Tier-2 authoring tests: the `define` op (validate + register
// session-scoped, owner-scoped, non-durable), session-aware call-by-name
// routing, and the owner-gated `promote` op. They mirror the gate-bypass
// structure of the Phase 2 tests and use the fake engine + a real authored
// registry (no live DB -- validation + registration are pure).

import (
	"context"
	"strings"
	"testing"

	"github.com/znasllc-io/memql/component/memql"
)

// validSpecBundle is a context-spec: it compiles + binds with no concept
// dependency, so it validates cleanly through the Gate-1 sandbox.
const validSpecBundle = `@description("UTCP session test spec")
spec actorEnvelope utcpSessionSpec = actor => actor.role == "admin"`

func newAuthoredRegistry() *memql.AuthoredRuntimeRegistry {
	return memql.NewAuthoredRuntimeRegistry()
}

// define authors into the caller's session registry, owner-scoped + callable by
// name afterward; it does NOT leak to another owner (the shared-schema isolation
// half of the acceptance).
func TestDefine_RegistersSessionScopedAndOwnerIsolated(t *testing.T) {
	eng := newFakeEngine()
	reg := newAuthoredRegistry()
	ctx := withUTCPSession(context.Background(), "owner-1", reg)

	res := callUTCPTool(ctx, eng, "developer", TierAuthoring, "", toolDefine, map[string]any{"bundle": validSpecBundle})
	if isError(res) {
		t.Fatalf("define should succeed, got %v", res)
	}
	if !strings.Contains(resultText(res), "utcpSessionSpec") {
		t.Fatalf("result should name the authored construct, got %q", resultText(res))
	}
	// Registered for owner-1...
	if _, ok := reg.Lookup("owner-1", "spec", "utcpSessionSpec"); !ok {
		t.Error("construct not registered for the authoring owner")
	}
	// ...and invisible to a different owner (owner-scoped, not shared).
	if _, ok := reg.Lookup("owner-2", "spec", "utcpSessionSpec"); ok {
		t.Error("a different owner can see the session-authored construct (isolation broken)")
	}
}

// define needs an authoring identity; without one it reports unavailable rather
// than authoring anonymously.
func TestDefine_UnavailableWithoutSessionIdentity(t *testing.T) {
	eng := newFakeEngine()
	// withUTCPSession with an empty owner -> session not available.
	ctx := withUTCPSession(context.Background(), "", newAuthoredRegistry())
	res := callUTCPTool(ctx, eng, "owner", TierAuthoring, "", toolDefine, map[string]any{"bundle": validSpecBundle})
	if !isError(res) || !strings.Contains(resultText(res), "unavailable") {
		t.Fatalf("expected an unavailable error, got %v", res)
	}
}

// a bundle that fails validation registers nothing and surfaces diagnostics.
func TestDefine_RejectsInvalidBundle(t *testing.T) {
	eng := newFakeEngine()
	reg := newAuthoredRegistry()
	ctx := withUTCPSession(context.Background(), "owner-1", reg)
	// Dangling operator -> Gate-1 compile failure.
	res := callUTCPTool(ctx, eng, "developer", TierAuthoring, "", toolDefine,
		map[string]any{"bundle": `spec actorEnvelope brokenSpec = actor => actor.role ==`})
	if !isError(res) {
		t.Fatalf("invalid bundle should be an error result, got %v", res)
	}
	if reg.Count() != 0 {
		t.Errorf("a failed validation must register nothing, registry has %d", reg.Count())
	}
}

// run_query resolves against the session (ExecuteAuthored) when a session is
// present, and falls back to plain Execute when it is not -- the call-by-name
// wiring for session-authored constructs.
func TestRunQuery_RoutesThroughSessionWhenPresent(t *testing.T) {
	t.Run("with session -> ExecuteAuthored", func(t *testing.T) {
		eng := newFakeEngine()
		reg := newAuthoredRegistry()
		ctx := withUTCPSession(context.Background(), "owner-1", reg)
		callUTCPTool(ctx, eng, "reader", TierAuthoring, "", toolRunQuery, map[string]any{"name": "someAuthored"})
		if eng.authoredOwner != "owner-1" || eng.authoredReg != reg {
			t.Errorf("run_query with a session should route to ExecuteAuthored(owner=%q reg=%p), got owner=%q reg=%p",
				"owner-1", reg, eng.authoredOwner, eng.authoredReg)
		}
		if !strings.HasPrefix(eng.query, "someAuthored(") {
			t.Errorf("query = %q, want someAuthored(...)", eng.query)
		}
	})
	t.Run("no session -> Execute", func(t *testing.T) {
		eng := newFakeEngine()
		callUTCPTool(context.Background(), eng, "reader", TierAuthoring, "", toolRunQuery, map[string]any{"name": "coreQuery"})
		if eng.authoredOwner != "" {
			t.Errorf("run_query without a session must use Execute, not ExecuteAuthored (owner=%q)", eng.authoredOwner)
		}
	})
}

// promote is OWNER-only: a developer (who may author) is refused, an owner is
// allowed through the gate.
func TestPromote_OwnerOnlyGate(t *testing.T) {
	cases := []struct {
		role        string
		tier        Tier
		wantRefused bool
		wantReason  string
	}{
		{"developer", TierAuthoring, true, "owner role"},
		{"writer", TierAuthoring, true, "owner role"},
		{"owner", TierSealed, true, "tier"},
		{"owner", TierAuthoring, false, ""},
	}
	for _, c := range cases {
		t.Run(c.role+"/"+c.tier.String(), func(t *testing.T) {
			eng := newFakeEngine()
			reg := newAuthoredRegistry()
			ctx := withUTCPSession(context.Background(), "owner-1", reg)
			// Pre-author a construct so an allowed promote has something to find.
			if _, err := memql.AuthorSessionBundle(reg, "owner-1", validSpecBundle, "authoring/concepts.memql"); err != nil {
				t.Fatalf("seed author: %v", err)
			}
			res := callUTCPTool(ctx, eng, c.role, c.tier, "", toolPromote, map[string]any{"name": "utcpSessionSpec"})
			if c.wantRefused {
				if !isError(res) || !strings.Contains(resultText(res), c.wantReason) {
					t.Fatalf("expected refusal mentioning %q, got %v", c.wantReason, res)
				}
				if eng.promoted != nil {
					t.Error("a refused promote must not reach the engine")
				}
				return
			}
			if isError(res) {
				t.Fatalf("owner promote should succeed, got %v", res)
			}
			if eng.promoted == nil || eng.promoted.Name != "utcpSessionSpec" {
				t.Errorf("promote should pass the construct to the engine, got %+v", eng.promoted)
			}
			// Durable promote (memql#1557): the session owner is threaded through so
			// the persisted v1:authoring rows are owner-stamped.
			if eng.durableOwner != "owner-1" {
				t.Errorf("durable promote should thread the session owner, got %q", eng.durableOwner)
			}
		})
	}
}

// stage takes the AUTHORING bar, not the promote bar -- and the developer row is
// the whole point of the tier (epic memql#3928). Staging registers nothing
// shared and broadcasts nothing, so its blast radius is a database row: the same
// blast radius `define` already has, made durable.
func TestStage_AuthoringGate(t *testing.T) {
	cases := []struct {
		role        string
		tier        Tier
		wantRefused bool
		wantReason  string
	}{
		// The row promote refuses and this must not: a developer authors, and
		// staging is authoring that survives the connection.
		{"developer", TierAuthoring, false, ""},
		{"owner", TierAuthoring, false, ""},
		{"writer", TierAuthoring, true, "owner or developer role"},
		{"reader", TierAuthoring, true, "owner or developer role"},
		{"owner", TierSealed, true, "tier"},
	}
	for _, c := range cases {
		t.Run(c.role+"/"+c.tier.String(), func(t *testing.T) {
			eng := newFakeEngine()
			reg := newAuthoredRegistry()
			ctx := withUTCPSession(context.Background(), "owner-1", reg)
			if _, err := memql.AuthorSessionBundle(reg, "owner-1", validSpecBundle, "authoring/concepts.memql"); err != nil {
				t.Fatalf("seed author: %v", err)
			}
			res := callUTCPTool(ctx, eng, c.role, c.tier, "", toolStage, map[string]any{"name": "utcpSessionSpec"})
			if c.wantRefused {
				if !isError(res) || !strings.Contains(resultText(res), c.wantReason) {
					t.Fatalf("expected refusal mentioning %q, got %v", c.wantReason, res)
				}
				if eng.staged != nil {
					t.Error("a refused stage must not reach the engine")
				}
				return
			}
			if isError(res) {
				t.Fatalf("%s stage should succeed, got %v", c.role, res)
			}
			if eng.staged == nil || eng.staged.Name != "utcpSessionSpec" {
				t.Errorf("stage should pass the construct to the engine, got %+v", eng.staged)
			}
			if eng.stagedOwner != "owner-1" {
				t.Errorf("stage should thread the session owner, got %q", eng.stagedOwner)
			}
			// AND NOT THE SHARED PATH. The two tools differ in exactly which
			// engine call they make, so this is the assertion that a `stage`
			// which quietly promoted would fail.
			if eng.promoted != nil {
				t.Error("stage must not reach the durable-PROMOTE path -- that is the other tier")
			}
		})
	}
}

// staging a name the session never defined is a not-found error, matching
// promote. The two resolve through the same helper for that reason.
func TestStage_UnknownConstruct(t *testing.T) {
	eng := newFakeEngine()
	reg := newAuthoredRegistry()
	ctx := withUTCPSession(context.Background(), "owner-1", reg)
	res := callUTCPTool(ctx, eng, "developer", TierAuthoring, "", toolStage, map[string]any{"name": "neverDefined"})
	if !isError(res) || !strings.Contains(resultText(res), "no session-authored construct") {
		t.Fatalf("expected a not-found error, got %v", res)
	}
	if eng.staged != nil {
		t.Error("unknown construct must not reach the engine")
	}
}

// promoting a name the session never defined is a not-found error, not a silent
// pass to the engine.
func TestPromote_UnknownConstruct(t *testing.T) {
	eng := newFakeEngine()
	reg := newAuthoredRegistry()
	ctx := withUTCPSession(context.Background(), "owner-1", reg)
	res := callUTCPTool(ctx, eng, "owner", TierAuthoring, "", toolPromote, map[string]any{"name": "neverDefined"})
	if !isError(res) || !strings.Contains(resultText(res), "no session-authored construct") {
		t.Fatalf("expected a not-found error, got %v", res)
	}
	if eng.promoted != nil {
		t.Error("unknown construct must not reach the engine")
	}
}
