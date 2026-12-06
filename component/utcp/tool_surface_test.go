package utcp

// Phase 1 (#1531) tool-surface tests: role-gated reflection into tool discovery,
// the per-tool gate on tool invocation, and the run_query / run_mutation /
// run_automation dispatchers. They mirror the allow/deny structure of
// component/auth/rbac_test.go using a fake engine, so no live DB/DSL is needed.

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/component"
)

// --- fakes ------------------------------------------------------------------

type fakeRegistry struct{ tools []*memql.Tool }

func (f *fakeRegistry) List() []*memql.Tool { return f.tools }
func (f *fakeRegistry) Get(name string) (*memql.Tool, error) {
	for _, t := range f.tools {
		if t.Name == name {
			return t, nil
		}
	}
	return nil, errNotFound{name}
}

type errNotFound struct{ name string }

func (e errNotFound) Error() string { return "tool " + e.name + " not found" }

type fakeEngine struct {
	reg *fakeRegistry

	// recorded for assertions
	toolName string
	toolArgs map[string]any
	// roleSeen is the ACTING AGENT role on the context a call reached the
	// engine with. Over UTCP it must be empty: a person is not an agent, and
	// stamping their cluster role as an agent's is what memql#5438 removed.
	roleSeen string
	// callerSeen is the tool caller that context carries (memql#5438).
	callerSeen    memql.ToolCaller
	actorUserSeen string // auth.AccessContext.UserId observed during ExecuteToolByName
	actorRoleSeen string // auth.AccessContext.Role observed during ExecuteToolByName
	// actorWorkScopeSeen is the Work destination that actor acts in: "" is
	// MemQL OS. The engine selects and stamps Work rows by it.
	actorWorkScopeSeen string
	query              string
	authoredOwner      string
	authoredReg        *memql.AuthoredRuntimeRegistry
	promoted           *memql.AuthoredConstruct
	durableOwner       string // owner threaded into PromoteConstructDurable (memql#1557)
	// staged / stagedOwner are the STAGED tier's counterparts (memql#3928), kept
	// SEPARATE from promoted / durableOwner rather than reusing them. The whole
	// difference between the two tools is which registry a construct lands in,
	// so a fake that recorded both into one field could not tell them apart --
	// and a `stage` that mistakenly called PromoteConstructDurable would pass.
	staged       *memql.AuthoredConstruct
	stagedOwner  string
	inlineCalled bool

	// @utcp promotion fakes (Phase 4 #1534)
	promotedFnTools []map[string]any
	promotedFns     map[string]string // name -> kind
}

func (e *fakeEngine) Tools() ToolLister { return e.reg }

// gateEngine is a bare engine the fakes hand the tool gates to, so these tests
// run the REAL decision (component/memql/tool_gate.go) rather than a
// restatement of it that could agree with itself and nothing else. It has no
// database, so its role ladder is the compiled base ladder (owner, developer,
// admin, writer, reader).
var gateEngine = func() *memql.MemQLEngine {
	eng, err := memql.New(nil, (&component.Component{}).WithLoggerWriter(io.Discard))
	if err != nil {
		panic(err)
	}
	return eng
}()

func (e *fakeEngine) ToolListed(ctx context.Context, t *memql.Tool) bool {
	return gateEngine.ToolListed(ctx, t)
}

func (e *fakeEngine) ExecuteToolByName(ctx context.Context, name string, args map[string]any) (string, error) {
	e.toolName, e.toolArgs = name, args
	e.roleSeen = memql.ActingAgentRoleFromContext(ctx)
	e.callerSeen = memql.ToolCallerFromContext(ctx)
	if ac, ok := auth.AccessFromContext(ctx); ok && ac != nil {
		e.actorUserSeen = ac.UserId
		e.actorRoleSeen = string(ac.Role)
		e.actorWorkScopeSeen = ac.WorkScope
	}
	tool, err := e.reg.Get(name)
	if err != nil {
		return "", err
	}
	// The engine's own call gate, as ExecuteTool asks it.
	if refusal := gateEngine.ToolCallRefusal(ctx, tool); refusal != nil {
		return "", refusal
	}
	return `{"content":[{"type":"text","text":"ok"}],"isError":false}`, nil
}

func (e *fakeEngine) Execute(ctx context.Context, query string) (*memql.ExecuteResult, error) {
	e.query = query
	e.roleSeen = memql.ActingAgentRoleFromContext(ctx)
	e.callerSeen = memql.ToolCallerFromContext(ctx)
	return &memql.ExecuteResult{}, nil
}

func (e *fakeEngine) ExecuteAuthored(ctx context.Context, query, owner string, reg *memql.AuthoredRuntimeRegistry) (*memql.ExecuteResult, error) {
	e.query = query
	e.authoredOwner = owner
	e.authoredReg = reg
	e.roleSeen = memql.ActingAgentRoleFromContext(ctx)
	return &memql.ExecuteResult{}, nil
}

func (e *fakeEngine) PromoteAuthoredConstruct(ctx context.Context, c *memql.AuthoredConstruct) error {
	e.promoted = c
	return nil
}

func (e *fakeEngine) PromoteConstructDurable(ctx context.Context, owner string, c *memql.AuthoredConstruct) error {
	e.promoted = c
	e.durableOwner = owner
	return nil
}

func (e *fakeEngine) StageConstructDurable(ctx context.Context, owner string, c *memql.AuthoredConstruct) error {
	e.staged = c
	e.stagedOwner = owner
	return nil
}

// DefineSessionBundle has no engine registries to lower in, so it defines as
// the engine-free AuthorSessionBundle does; a test asserting the engine's
// lowering drives a real engine instead.
func (e *fakeEngine) DefineSessionBundle(reg *memql.AuthoredRuntimeRegistry, owner, bundle, origin string) (memql.SessionDefineResult, error) {
	return memql.AuthorSessionBundle(reg, owner, bundle, origin)
}

func (e *fakeEngine) ExecuteInline(ctx context.Context, query, owner string, reg *memql.AuthoredRuntimeRegistry) (*memql.ExecuteResult, error) {
	e.query = query
	e.inlineCalled = true
	e.authoredOwner = owner
	e.authoredReg = reg
	e.roleSeen = memql.ActingAgentRoleFromContext(ctx)
	return &memql.ExecuteResult{}, nil
}

func (e *fakeEngine) UTCPPromotedFunctionTools() []map[string]any { return e.promotedFnTools }

func (e *fakeEngine) UTCPPromotedFunctionKind(name string) (string, bool) {
	kind, ok := e.promotedFns[name]
	return kind, ok
}

func tool(name string, roles []string) *memql.Tool {
	return &memql.Tool{Name: name, Description: name + " desc", AllowedRoles: roles}
}

// asPerson is the context an UTCP session's tool discovery and tool invocation carry:
// the authenticated person Server.withActorEnvelope stamps, with their role.
func asPerson(role string) context.Context {
	return auth.ContextWithAccess(context.Background(), &auth.AccessContext{
		UserId: "v1:identity:user:utcp-person",
		Role:   auth.Role(role),
	})
}

func newFakeEngine() *fakeEngine {
	return &fakeEngine{reg: &fakeRegistry{tools: []*memql.Tool{
		tool("openTool", nil),                 // unrestricted
		tool("gaTool", []string{"assistant"}), // restricted to assistant
	}}}
}

func toolNames(list []map[string]any) map[string]bool {
	out := map[string]bool{}
	for _, t := range list {
		if n, ok := t["name"].(string); ok {
			out[n] = true
		}
	}
	return out
}

// --- tests ------------------------------------------------------------------

func TestListUTCPTools_RoleFilterAndMetaTools(t *testing.T) {
	eng := newFakeEngine()

	cases := []struct {
		role       string
		wantGATool bool
		wantOpen   bool
		wantClient bool
		wantNumDSL int // reflected DSL tools (excludes the 3 meta-tools)
	}{
		{role: "", wantGATool: false, wantOpen: true, wantClient: false, wantNumDSL: 1}, // -> specialist
		{role: "specialist", wantGATool: false, wantOpen: true, wantClient: false, wantNumDSL: 1},
		{role: "assistant", wantGATool: true, wantOpen: true, wantClient: false, wantNumDSL: 2},
	}
	for _, tc := range cases {
		t.Run("role="+tc.role, func(t *testing.T) {
			names := toolNames(listUTCPTools(asPerson(tc.role), eng, tc.role, TierAuthoring, ""))
			if names["openTool"] != tc.wantOpen {
				t.Errorf("openTool visible=%v, want %v", names["openTool"], tc.wantOpen)
			}
			if names["gaTool"] != tc.wantGATool {
				t.Errorf("gaTool visible=%v, want %v (role gate)", names["gaTool"], tc.wantGATool)
			}
			if names["uiClick"] != tc.wantClient {
				t.Errorf("client-execution tool visible=%v, want %v", names["uiClick"], tc.wantClient)
			}
			// Meta-tools are always present.
			for _, mt := range []string{toolRunQuery, toolRunMutation, toolRunAutomation} {
				if !names[mt] {
					t.Errorf("missing meta-tool %q", mt)
				}
			}
		})
	}
}

// TestCallUTCPTool_ReflectedTool: a reflected tool is dispatched by name, and
// the caller reaches the engine as a PERSON over UTCP whose role is the one the
// session carries -- never as an acting agent (memql#5438). gaTool carries the
// deprecated @allowedRoles("assistant"), which compares that role string
// exactly as it always did while its window runs.
func TestCallUTCPTool_ReflectedTool(t *testing.T) {
	eng := newFakeEngine()
	res := callUTCPTool(asPerson("assistant"), eng, "assistant", TierAuthoring, "", "gaTool", map[string]any{"x": 1})
	if isErr, _ := res["isError"].(bool); isErr {
		t.Fatalf("expected success, got error result: %v", res)
	}
	if eng.toolName != "gaTool" {
		t.Errorf("ExecuteToolByName name = %q, want gaTool", eng.toolName)
	}
	if eng.roleSeen != "" {
		t.Errorf("the UTCP surface stamped %q as an ACTING AGENT role; a person over UTCP is not an agent", eng.roleSeen)
	}
	if want := (memql.ToolCaller{Kind: memql.ToolCallerUTCPHuman, LegacyRole: "assistant"}); eng.callerSeen != want {
		t.Errorf("tool caller threaded to ctx = %+v, want %+v", eng.callerSeen, want)
	}
}

func TestCallUTCPTool_RoleGateRejects(t *testing.T) {
	eng := newFakeEngine()
	// "specialist" (default) calling an assistant-only tool -> engine gate
	// rejects -> surfaced as an isError result.
	res := callUTCPTool(context.Background(), eng, "", TierAuthoring, "", "gaTool", nil)
	if isErr, _ := res["isError"].(bool); !isErr {
		t.Fatalf("expected role-gate rejection (isError), got %v", res)
	}
}

func TestCallUTCPTool_RunQueryBuildsInvocation(t *testing.T) {
	eng := newFakeEngine()
	res := callUTCPTool(context.Background(), eng, "reader", TierAuthoring, "", toolRunQuery,
		map[string]any{"name": "activeSpaces", "args": map[string]any{"limit": 5}})
	if isErr, _ := res["isError"].(bool); isErr {
		t.Fatalf("run_query unexpected error: %v", res)
	}
	if !strings.HasPrefix(eng.query, "activeSpaces(") || !strings.Contains(eng.query, `limit: 5`) {
		t.Errorf("run_query built %q, want activeSpaces(limit: 5)", eng.query)
	}
	if eng.roleSeen != "" {
		t.Errorf("run_query stamped %q as an ACTING AGENT role; a person over UTCP is not an agent", eng.roleSeen)
	}
	if want := (memql.ToolCaller{Kind: memql.ToolCallerUTCPHuman, LegacyRole: "reader"}); eng.callerSeen != want {
		t.Errorf("run_query tool caller = %+v, want %+v", eng.callerSeen, want)
	}
}

func TestCallUTCPTool_RunQueryNoArgs(t *testing.T) {
	eng := newFakeEngine()
	callUTCPTool(context.Background(), eng, "reader", TierAuthoring, "", toolRunMutation, map[string]any{"name": "ping"})
	if eng.query != "ping()" {
		t.Errorf("no-arg invocation = %q, want ping()", eng.query)
	}
}

func TestCallUTCPTool_RunQueryRequiresName(t *testing.T) {
	eng := newFakeEngine()
	res := callUTCPTool(context.Background(), eng, "reader", TierAuthoring, "", toolRunQuery, map[string]any{})
	if isErr, _ := res["isError"].(bool); !isErr {
		t.Fatalf("run_query without name should be an error result, got %v", res)
	}
	if eng.query != "" {
		t.Errorf("engine should not be called when name missing, got query %q", eng.query)
	}
}

func TestCallUTCPTool_RunAutomationNotEnabled(t *testing.T) {
	eng := newFakeEngine()
	res := callUTCPTool(context.Background(), eng, "owner", TierAuthoring, "", toolRunAutomation, map[string]any{"name": "x"})
	if isErr, _ := res["isError"].(bool); !isErr {
		t.Fatalf("run_automation should be a not-enabled error in Phase 1, got %v", res)
	}
}

func TestCallUTCPTool_NilEngine(t *testing.T) {
	res := callUTCPTool(context.Background(), nil, "owner", TierAuthoring, "", "anything", nil)
	if isErr, _ := res["isError"].(bool); !isErr {
		t.Fatalf("nil engine should yield an error result, got %v", res)
	}
}

func TestNamedCallQuery(t *testing.T) {
	if q, _ := namedCallQuery("foo", nil); q != "foo()" {
		t.Errorf("no args = %q, want foo()", q)
	}
	q, err := namedCallQuery("foo", map[string]any{"a": "b"})
	if err != nil || q != `foo(a: "b")` {
		t.Errorf("with args = %q (err %v), want foo(a: \"b\")", q, err)
	}
	if _, err := namedCallQuery("", nil); err == nil {
		t.Error("empty name should error")
	}
}

// TestListUTCPTools_CuratedAllowlist pins the #1596 curated surface: once
// ANY tool carries @utcp (Tool.UTCPExposed), tool discovery reflects ONLY the
// @utcp tools; with zero tagged tools the annotation is inert and the full
// reflected surface shows. The meta-tools are unaffected either way.
func TestListUTCPTools_CuratedAllowlist(t *testing.T) {
	utcpTool := func(name string) *memql.Tool {
		return &memql.Tool{Name: name, Description: name + " desc", UTCPExposed: true}
	}

	// Inert: no tool tagged -> full reflected surface (back-compat).
	t.Run("inert when none tagged", func(t *testing.T) {
		eng := &fakeEngine{reg: &fakeRegistry{tools: []*memql.Tool{
			tool("alpha", nil),
			tool("beta", nil),
		}}}
		names := toolNames(listUTCPTools(asPerson("assistant"), eng, "assistant", TierSealed, ""))
		if !names["alpha"] || !names["beta"] {
			t.Fatalf("with zero @utcp tools, full surface must show; got %v", names)
		}
	})

	// Curated: one tool tagged -> only @utcp tools reflected; untagged
	// (e.g. an infra/admin tool, #1597) is dropped. Meta-tools still present.
	t.Run("allowlist when any tagged", func(t *testing.T) {
		eng := &fakeEngine{reg: &fakeRegistry{tools: []*memql.Tool{
			utcpTool("notesCreate"),   // curated -> shown
			tool("clusterSweep", nil), // untagged infra -> hidden
		}}}
		names := toolNames(listUTCPTools(asPerson("assistant"), eng, "assistant", TierSealed, ""))
		if !names["notesCreate"] {
			t.Errorf("@utcp tool notesCreate must be in the curated surface; got %v", names)
		}
		if names["clusterSweep"] {
			t.Errorf("untagged tool clusterSweep must be excluded from the curated surface; got %v", names)
		}
		// run_query / run_mutation / run_automation meta-tools are not gated.
		if !names["run_query"] {
			t.Errorf("meta-tools must remain present under curation; got %v", names)
		}
	})

	// Curation respects the role gate too: an @utcp tool restricted to a
	// role the caller lacks is still dropped.
	t.Run("curation composes with role gate", func(t *testing.T) {
		restricted := &memql.Tool{Name: "gaOnly", Description: "d", UTCPExposed: true, AllowedRoles: []string{"assistant"}}
		eng := &fakeEngine{reg: &fakeRegistry{tools: []*memql.Tool{
			utcpTool("notesCreate"),
			restricted,
		}}}
		names := toolNames(listUTCPTools(asPerson("specialist"), eng, "specialist", TierSealed, ""))
		if !names["notesCreate"] {
			t.Errorf("notesCreate should be visible to specialist; got %v", names)
		}
		if names["gaOnly"] {
			t.Errorf("assistant-restricted @utcp tool must be hidden from specialist; got %v", names)
		}
	})
}
