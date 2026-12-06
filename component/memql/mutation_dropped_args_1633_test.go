package memql

import (
	"context"
	"encoding/json"
	"github.com/znasllc-io/memql/component/auth"
	"testing"

	"github.com/stretchr/testify/require"
	concept "github.com/znasllc-io/memql/component/database/memory-nodes"
)

// Regression coverage for memql#1633: several mutations silently dropped
// caller-supplied args that weren't declared in their args { ... } block (or
// weren't forwarded into the insert/update body), losing valid data with no
// error -- and in createTask's case leaving a @required concept field
// unsatisfied. The fix is two-pronged:
//
//  1. Wire the missing args through (args block + insert/update body) so the
//     caller value reaches the concept payload.
//  2. Reject unknown args at the UTCP boundary instead of silently dropping
//     them (rejectUnknownArgs, gated by WithStrictUnknownArgs).
//
// These tests load the REAL DSL tree so they fail against the pre-fix
// mutations and pass with the wire-through + strict-reject in place.

// load1633Functions loads concepts + functions from the embedded DSL tree.
func load1633Functions(t *testing.T) *FunctionRegistry {
	t.Helper()
	if _, err := LoadUnifiedConcepts(nil); err != nil {
		t.Fatalf("LoadUnifiedConcepts: %v", err)
	}
	conceptRegistry := concept.DefaultRegistry()
	require.NotNil(t, conceptRegistry)

	fnRegistry := newFunctionRegistry()
	_, _, err := LoadUnifiedFunctions(nil, fnRegistry, conceptRegistry)
	require.NoError(t, err)
	return fnRegistry
}

// renderPayload renders a loaded mutation's template with args and returns the
// decoded insert/update payload. A concepts-less engine makes
// canonicalizeRelationshipFields a no-op, so no DB is needed.
func renderPayload(t *testing.T, fnRegistry *FunctionRegistry, name string, args map[string]any) map[string]any {
	t.Helper()
	fn, err := fnRegistry.Get(name)
	require.NoError(t, err, "%s must load from the DSL tree", name)
	require.NotNil(t, fn.MutationTemplate, "%s must have a mutation template", name)

	e := &MemQLEngine{} // concepts nil -> canonicalize is a no-op
	// A CALLER, because several of these mutations stamp
	// `ownerUserId: actor.userId` and memql#3620 refuses to bind that against
	// an envelope carrying no caller identity -- a row owned by nobody wears
	// the value an owned-tier read compares against. No test here asserts an
	// empty owner; they are about which ARGS reach the payload.
	ctx := auth.ContextWithUserActor(context.Background(), "system:render-payload-test")
	mutation, err := e.renderMutationTemplate(ctx, fn.MutationTemplate, args)
	require.NoError(t, err)

	var payload map[string]any
	require.NoError(t, json.Unmarshal([]byte(mutation.PayloadRaw), &payload))
	return payload
}

func TestDroppedArgs1633_WireThrough(t *testing.T) {
	reg := load1633Functions(t)

	// The two subtests here drove createTask's `category`, which was the
	// original #1633 defect: a caller-supplied enum silently dropped, and an
	// absent one taking the `??` default. createTask went with v1:planner:task
	// in memql#5053, so the pair moved to mintSkill's `category` -- the same
	// shape, a caller-supplied enum beside a `?? "specialized"` default, on a
	// mutation that is still in the tree.
	t.Run("mintSkill carries category", func(t *testing.T) {
		payload := renderPayload(t, reg, "mintSkill", map[string]any{
			"slug": "s1", "name": "S", "tier": "personal", "category": "core",
		})
		require.Equal(t, "core", payload["category"],
			"caller-supplied category must reach the v1:skills:skill payload (#1633)")
	})

	t.Run("mintSkill defaults category to specialized", func(t *testing.T) {
		payload := renderPayload(t, reg, "mintSkill", map[string]any{
			"slug": "s2", "name": "S2", "tier": "personal",
		})
		require.Equal(t, "specialized", payload["category"],
			"an absent category must take the `?? \"specialized\"` default")
	})

	t.Run("createNode carries capabilities", func(t *testing.T) {
		payload := renderPayload(t, reg, "createNode", map[string]any{
			"id": "n1", "nodeType": "bff", "capabilities": []any{"http"},
		})
		require.Equal(t, []any{"http"}, payload["capabilities"],
			"caller-supplied capabilities must reach the v1:cluster:node payload (#1633)")
	})

	t.Run("createSpawnEvent carries initiatorId and metadata", func(t *testing.T) {
		payload := renderPayload(t, reg, "createSpawnEvent", map[string]any{
			"nodeId": "n1", "nodeType": "bff", "action": "spawned",
			"initiatorId": "n0", "metadata": map[string]any{"k": "v"},
		})
		require.Equal(t, "n0", payload["initiatorId"], "initiatorId must persist (#1633)")
		require.Equal(t, map[string]any{"k": "v"}, payload["metadata"], "metadata must persist (#1633)")
	})

	// The two `createCluster` status subtests that stood here are GONE with the
	// field (memql#4772): `v1:cluster:cluster.status` had one writer that
	// stamped a constant at bootstrap and nothing that ever refreshed it, so
	// the OS Settings panel rendered a health verdict that was a literal.
	//
	// Worth noting what they were actually testing, because it is the reason
	// they passed for months on a broken field: they proved the ARGUMENT
	// reached the payload -- which it did -- and said nothing about whether any
	// caller ever passed it. `bootstrapCluster`, the only caller, never did.
	// `test/dslconformance/bootstrap_forwards_every_field_test.go` is the gate
	// that asks that second question, and it is why this one is now closed.
	//
	// `createCluster` still has coverage here through its siblings above; it is
	// the STATUS argument that no longer exists to test.

	t.Run("createCluster carries region", func(t *testing.T) {
		payload := renderPayload(t, reg, "createCluster", map[string]any{
			"clusterId": "c1", "name": "staging", "region": "us-central1",
		})
		require.Equal(t, "us-central1", payload["region"],
			"caller-supplied region must reach the v1:cluster:cluster payload (#1633)")
	})

	t.Run("markChunkSuperseded maps reason to supersededReason", func(t *testing.T) {
		payload := renderPayload(t, reg, "markChunkSuperseded", map[string]any{
			"chunkId": "c1", "supersededAt": "2026-01-01T00:00:00Z",
			"reason": "superseded by 2026 figures",
		})
		require.Equal(t, "superseded by 2026 figures", payload["supersededReason"],
			"`reason` must land on the concept's supersededReason field (#1633)")
	})

}

func TestDroppedArgs1633_RejectUnknownArgs(t *testing.T) {
	reg := load1633Functions(t)

	// mintSkill replaces createTask here for the reason given in
	// TestDroppedArgs1633_WireThrough: same shape, still in the tree.
	fn, err := reg.Get("mintSkill")
	require.NoError(t, err)

	// A declared arg is accepted.
	require.NoError(t, rejectUnknownArgs(fn, map[string]any{
		"slug": "s1", "name": "S", "tier": "personal", "category": "core",
	}))

	// An undeclared arg is rejected, naming the offending arg.
	err = rejectUnknownArgs(fn, map[string]any{
		"slug": "s1", "name": "S", "tier": "personal", "bogusArg": "x",
	})
	require.Error(t, err)
	require.Contains(t, err.Error(), "bogusArg")
}

// TestDroppedArgs1633_StrictGateOnlyAtUTCP confirms the unknown-arg rejection
// fires only when WithStrictUnknownArgs is set (the UTCP boundary), so internal
// engine callers stay lenient. With strict on, an undeclared arg errors before
// any DB work; with strict off, it falls through to the (DB-needing) render and
// does NOT error on the unknown arg.
func TestDroppedArgs1633_StrictGateOnlyAtUTCP(t *testing.T) {
	reg := load1633Functions(t)
	e := &MemQLEngine{} // concepts/db nil

	call := &FunctionCallExpression{
		Name: "mintSkill",
		Args: map[string]any{"bogusArg": "x"},
	}

	_, err := e.executeMutationFunctionCall(WithStrictUnknownArgs(context.Background()), call, reg)
	require.Error(t, err)
	require.Contains(t, err.Error(), "bogusArg",
		"strict UTCP path must reject the unknown arg before touching the DB")

	// Without the strict flag the unknown arg is not the failure cause: the
	// lenient path proceeds past arg validation (and fails later for an
	// unrelated reason -- missing required fields / no DB -- never mentioning
	// the unknown arg).
	_, lenientErr := e.executeMutationFunctionCall(context.Background(), call, reg)
	if lenientErr != nil {
		require.NotContains(t, lenientErr.Error(), "bogusArg",
			"internal (non-UTCP) callers must stay lenient about unknown args")
	}
}
