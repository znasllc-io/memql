package memql

import (
	"log/slog"
	"strings"
	"testing"

	memoryNodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

// TestForgeProjectScopingAndPartitionIsolation is the #1792 conformance guard
// for the forge multi-project scoping and partition isolation model.
//
// It verifies three properties without requiring a running database:
//
//  1. projectBySlug exists in the function registry and is bound to the
//     right concept (v1:forge:project) -- the slug->id resolver Claude uses
//     to go from a human project name to a projectId.
//
//  2. forgeResolveProject is present in the tool registry, is @utcp-tagged,
//     and its handler references projectBySlug (wired correctly).
//
//  3. projectRequests is bound to v1:forge:request -- confirming the
//     per-project filter chain (request.projectId -> project scoping) is
//     intact. This, combined with the engine's automatic partition WHERE
//     clause, implements the two-tier isolation model:
//
//     partition (engine-enforced, automatic)
//     └── project (payload.projectId filter in projectRequests)
//     └── request rows
//
// The partition dimension is NOT a DSL filter -- the engine stamps
// WHERE partition = $envelope unconditionally. This test therefore does NOT
// assert a partition filter on the query; it asserts the concept binding so
// that we know the engine will route the query to the right partition table.
// A full DB-backed isolation test (two projects in the same partition, two
// partitions with the same slug) is tracked for #1793.
func TestForgeProjectScopingAndPartitionIsolation(t *testing.T) {
	// Load concepts first (required for concept-bound function resolution).
	if _, err := LoadUnifiedConcepts(slog.Default()); err != nil {
		t.Fatalf("LoadUnifiedConcepts: %v", err)
	}
	conceptRegistry := memoryNodes.DefaultRegistry()

	// Load functions.
	fnReg := newFunctionRegistry()
	if _, _, err := LoadUnifiedFunctions(slog.Default(), fnReg, conceptRegistry); err != nil {
		t.Fatalf("LoadUnifiedFunctions: %v", err)
	}

	// Load tools.
	toolReg := newToolRegistry()
	if _, err := LoadUnifiedTools(slog.Default(), toolReg); err != nil {
		t.Fatalf("LoadUnifiedTools: %v", err)
	}

	// --- 1. projectBySlug -----------------------------------------------
	//
	// Must exist and be bound to the forge project concept. The slug field is
	// the required arg that uniquely identifies a project within a partition.
	qBySlug, err := fnReg.Get("projectBySlug")
	if err != nil || qBySlug == nil {
		t.Fatalf("projectBySlug missing from function registry (err=%v) -- the slug->id resolver is required for #1792", err)
	}
	if !strings.Contains(qBySlug.BoundConcept, "project") {
		t.Errorf("projectBySlug.BoundConcept = %q, expected to reference the forge project concept", qBySlug.BoundConcept)
	}
	// Confirm the slug arg is declared (it is @required).
	if qBySlug.ArgsSchema == nil {
		t.Fatal("projectBySlug.ArgsSchema is nil -- no args block parsed")
	}
	slugFound := false
	for _, f := range qBySlug.ArgsSchema.Fields {
		if f.Name == "slug" {
			slugFound = true
			break
		}
	}
	if !slugFound {
		t.Error("projectBySlug.ArgsSchema missing 'slug' field -- the resolver arg is absent")
	}

	// --- 2. projectRequests --------------------------------------------
	//
	// Must exist and be bound to the forge request concept. This is the
	// application-layer project scoping query (filter on payload.projectId).
	qProjReqs, err := fnReg.Get("projectRequests")
	if err != nil || qProjReqs == nil {
		t.Fatalf("projectRequests missing from function registry (err=%v)", err)
	}
	if !strings.Contains(qProjReqs.BoundConcept, "request") {
		t.Errorf("projectRequests.BoundConcept = %q, expected to reference the forge request concept", qProjReqs.BoundConcept)
	}
	// Confirm projectId arg is declared.
	if qProjReqs.ArgsSchema == nil {
		t.Fatal("projectRequests.ArgsSchema is nil")
	}
	pidFound := false
	for _, f := range qProjReqs.ArgsSchema.Fields {
		if f.Name == "projectId" {
			pidFound = true
			break
		}
	}
	if !pidFound {
		t.Error("projectRequests.ArgsSchema missing 'projectId' field -- project scoping arg is absent")
	}

	// --- 3. forgeResolveProject tool ----------------------------------------
	//
	// Must be present, @utcp-tagged, and wired to projectBySlug.
	resolverTool, err := toolReg.Get("forgeResolveProject")
	if err != nil || resolverTool == nil {
		t.Fatalf("forgeResolveProject missing from tool registry (err=%v) -- the UTCP slug resolver is required for #1792", err)
	}
	if !resolverTool.UTCPExposed {
		t.Error("forgeResolveProject is not @utcp-tagged -- it would be invisible to Claude via the UTCP connector")
	}
	if resolverTool.Handler == nil {
		t.Fatal("forgeResolveProject.Handler is nil -- no handler wired")
	}
	if !strings.Contains(resolverTool.Handler.Query, "projectBySlug") {
		t.Errorf("forgeResolveProject handler query = %q, expected to contain 'projectBySlug' (the backing query)", resolverTool.Handler.Query)
	}
	// slug must appear in the JSON input schema.
	if !strings.Contains(string(resolverTool.InputSchema), "slug") {
		t.Error("forgeResolveProject InputSchema does not contain 'slug' -- the resolver arg is absent from the UTCP tool schema")
	}
}
