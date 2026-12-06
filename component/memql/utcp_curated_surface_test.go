package memql

import (
	"log/slog"
	"sort"
	"testing"
)

// TestUTCPCuratedToolSurface is the #1596/#1597 conformance guard: it pins
// exactly which engine `tool {}` constructs are exposed to the UTCP connector
// via the @utcp allowlist. The UTCP node reflects only @utcp-tagged tools into
// tools/list once any tool carries the flag (component/utcp/tool_surface.go);
// this test loads the real engine DSL and asserts the curated set is tagged
// (UTCPExposed) and that infra/uncurated tools are NOT -- so an accidental
// retag (either direction) fails CI instead of silently widening or emptying
// the connector surface.
func TestUTCPCuratedToolSurface(t *testing.T) {
	// The intentional curated `tool {}` surface (#1596). Queries promoted
	// with @utcp (currentUser, query*ById, ...) ride the separate
	// UTCPPromotedFunctionTools path and are not in this registry, so they
	// are out of scope here.
	curated := []string{
		"notesCreate", "notesList", "notesSearch", "notesUpdate",
		"todosCreate", "todosList", "todosUpdate", "todosComplete",
		"calendarCreate", "calendarList", "calendarFind", "calendarUpdate", "calendarDelete",
		"searchUsers",
		// describeFunction re-added to the curated surface: #1646 supersedes the
		// #1597 decision to exclude it. Function/arg introspection materially
		// improves UTCP-client usability, so it is intentionally @utcp-tagged.
		"describeFunction",
		// recentChat (the space-chat lens, #1684) moved to the product pack
		// (the pack's tools.memql) in #1976 -- it binds the chat integration's
		// recentChat builtin, a product capability. It is no longer in
		// the engine-only core surface this test loads; the carrier build (pack
		// registered) re-adds it to the curated UTCP surface. The pack's own
		// operator_tools_load_test covers its @utcp tag.
		// Forge company-operating-system surface (#1786): the full development +
		// people-ops workflow (submit, browse, validate, approve, send back).
		// Role-gated in the engine via the pre-insert guard (#1787).
		// forgeResolveProject added in #1792: slug->projectId resolver so Claude
		// can go from a human project name to the id needed for request submission.
		"forgeRegisterProject", "forgeActiveProjects", "forgeResolveProject",
		"forgeSubmitRequest", "forgeMyRequests", "forgeRequestById", "forgeRequestHistory",
		"forgeValidationQueue", "forgeValidateRequest",
		"forgeApprovalQueue", "forgeApproveRequest",
		"forgeRequestChanges",
		// forgeAttachToRequest (#1790): links a v1:common:attachment to a request.
		"forgeAttachToRequest",
		// forgeRecordMentoring (#1789): records a `mentored` event after Claude
		// teaches a non-owner submitter about the area they touched.
		"forgeRecordMentoring",
	}

	registry := newToolRegistry()
	if _, err := LoadUnifiedTools(slog.Default(), registry); err != nil {
		t.Fatalf("LoadUnifiedTools failed: %v", err)
	}

	// Every curated tool must be present AND @utcp-tagged.
	for _, name := range curated {
		tool, err := registry.Get(name)
		if err != nil {
			t.Fatalf("curated tool %q missing from the engine registry: %v", name, err)
		}
		if !tool.UTCPExposed {
			t.Errorf("curated tool %q is not @utcp-tagged (UTCPExposed=false) -- it would be dropped from the connector surface", name)
		}
	}

	// The set of @utcp-tagged engine tools must be EXACTLY the curated set --
	// no more (a stray tag widens the surface), no fewer (a dropped tag
	// shrinks it). Catches accidental over/under-tagging.
	var exposed []string
	for _, tool := range registry.List() {
		if tool != nil && tool.UTCPExposed {
			exposed = append(exposed, tool.Name)
		}
	}
	sort.Strings(exposed)
	want := append([]string(nil), curated...)
	sort.Strings(want)
	if len(exposed) != len(want) {
		t.Fatalf("@utcp-tagged engine tools = %v (n=%d), want exactly the curated set %v (n=%d)", exposed, len(exposed), want, len(want))
	}
	for i := range want {
		if exposed[i] != want[i] {
			t.Fatalf("@utcp-tagged engine tools = %v, want exactly %v", exposed, want)
		}
	}
}
