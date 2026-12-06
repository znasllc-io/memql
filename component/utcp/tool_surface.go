package utcp

// Discovery reflects registered tools and named constructs. Execution uses the
// authenticated actor for role, row and capability checks.

import (
	"context"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"

	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/common"
)

// ToolLister is the slice of the tool registry the surface reads. The concrete
// *memql.ToolRegistry satisfies it (List/Get are inherited from its embedded
// baseregistry), and tests fake it with hand-built tools.
type ToolLister interface {
	List() []*memql.Tool
	Get(name string) (*memql.Tool, error)
}

// Engine is the narrow slice of the in-process MemQL engine the UTCP tool
// surface needs. *memql.MemQLEngine is bridged onto it by engineAdapter (its
// Tools() returns the concrete *ToolRegistry, which satisfies ToolLister). A
// nil Engine yields an empty surface so the protocol head still answers (the
// Phase 0 behaviour + the no-engine tests).
//
// ExecuteAuthored (Phase 3 #1533) runs a query with the session's authored
// constructs resolvable by name, core-first; PromoteAuthoredConstruct registers
// a validated session construct into the engine's durable/shared registries.
type Engine interface {
	Tools() ToolLister
	// ToolListed answers whether the caller on ctx may be offered a tool: the
	// same gates a call is judged by (component/memql/tool_gate.go), so
	// tool discovery never offers a tool tool invocation would refuse (memql#5438).
	ToolListed(ctx context.Context, t *memql.Tool) bool
	ExecuteToolByName(ctx context.Context, name string, args map[string]any) (string, error)
	Execute(ctx context.Context, query string) (*memql.ExecuteResult, error)
	ExecuteAuthored(ctx context.Context, query, owner string, reg *memql.AuthoredRuntimeRegistry) (*memql.ExecuteResult, error)
	PromoteAuthoredConstruct(ctx context.Context, c *memql.AuthoredConstruct) error
	// PromoteConstructDurable is the DB-persisted, reviewable, restart-durable
	// promote (memql#1557): it persists a v1:authoring:bundle + construct row
	// pair (reuse + audit) then registers into the shared registry exactly as
	// PromoteAuthoredConstruct does. The UTCP promote handler calls this so a
	// promotion survives a restart.
	PromoteConstructDurable(ctx context.Context, owner string, c *memql.AuthoredConstruct) error
	// StageConstructDurable is the DURABLE, OWNER-SCOPED middle tier (epic
	// memql#3928): it persists the same reviewable bundle + construct row pair
	// PromoteConstructDurable does, at status "staged", and registers the
	// construct into an OWNER-SCOPED registry instead of the shared one -- so it
	// is callable by its author and by nobody else. The one step it omits is the
	// cross-node broadcast, and that omission IS the tier.
	StageConstructDurable(ctx context.Context, owner string, c *memql.AuthoredConstruct) error
	// DefineSessionBundle is the session define with the engine's registries
	// in the lowering scope (memql#5366): a query, spec or trait that does not
	// lower is refused at define, with its diagnostic, rather than at its
	// first call.
	DefineSessionBundle(reg *memql.AuthoredRuntimeRegistry, owner, bundle, origin string) (memql.SessionDefineResult, error)
	// ExecuteInline runs ad-hoc inline MemQL text with the inline-shape
	// restrictions lifted (UTCP Tier-3 #1535), resolving session-authored
	// constructs core-first. The server gates it to inline tier + owner/developer.
	ExecuteInline(ctx context.Context, query, owner string, reg *memql.AuthoredRuntimeRegistry) (*memql.ExecuteResult, error)
	// UTCPPromotedFunctionTools returns UTCP tool descriptors for @utcp-promoted
	// query/mutation constructs (Phase 4 #1534); UTCPPromotedFunctionKind reports
	// a promoted function's kind by name so a first-class call routes to the
	// named-construct executor.
	UTCPPromotedFunctionTools() []map[string]any
	UTCPPromotedFunctionKind(name string) (string, bool)
}

// AutomationRunner is the automation surface the UTCP head drives (Phase 4
// #1534): implemented by the app bootstrap over the automations Loader + a
// manual Executor + the engine's Gate-2 dry-run sandbox, and injected onto the
// Server. nil-safe: with no runner, run_automation + @utcp automations report
// unavailable.
type AutomationRunner interface {
	// RunAutomation executes a named automation's action chain under the owner's
	// authz envelope with input as the synthetic trigger event (skips trigger
	// matching). dryRun isolates writes (Gate-2 sandbox) for a safe preview.
	RunAutomation(ctx context.Context, owner, name string, input map[string]any, dryRun bool) (map[string]any, error)
	// RunInlineAutomation compiles ad-hoc automation .memql SOURCE submitted at
	// call time and runs its action chain directly through the Phase-4 manual
	// Executor path, NEVER persisting -- the run is isolated so writes land in an
	// ephemeral sandbox partition and other side effects are recorded, never
	// run. Tier-3
	// (inline); gated server-side to the inline tier + owner/developer before this
	// is reached. (#1558)
	RunInlineAutomation(ctx context.Context, owner, source string, input map[string]any) (map[string]any, error)
	// PromotedAutomationTools returns UTCP tool descriptors for @utcp automations.
	PromotedAutomationTools() []map[string]any
	// IsPromotedAutomation reports whether name is an @utcp-promoted automation.
	IsPromotedAutomation(name string) bool
}

type utcpRunnerKey struct{}

func withUTCPAutomationRunner(ctx context.Context, r AutomationRunner) context.Context {
	if r == nil {
		return ctx
	}
	return context.WithValue(ctx, utcpRunnerKey{}, r)
}

func automationRunnerFromContext(ctx context.Context) AutomationRunner {
	if r, ok := ctx.Value(utcpRunnerKey{}).(AutomationRunner); ok {
		return r
	}
	return nil
}

// Meta-tool names — the generic dispatchers (design §6.2) + the tier-gated
// authoring / inline ops (define lands in Phase 3 #1533; inline query in
// Phase 5 #1535).
const (
	toolRunQuery            = "run_query"
	toolRunMutation         = "run_mutation"
	toolRunAutomation       = "run_automation"
	toolDefine              = "define"
	toolStage               = "stage"
	toolPromote             = "promote"
	toolQuery               = "query"
	toolRunInlineAutomation = "run_inline_automation"
)

// utcpSession carries the per-connection authoring state: the owner (the acting
// user every authored construct is scoped to) and the session-scoped,
// non-durable authored-construct registry. It rides on the context so the tool
// dispatch + the existing test call-sites stay signature-stable.
type utcpSession struct {
	owner    string
	registry *memql.AuthoredRuntimeRegistry
}

type utcpSessionKey struct{}

// withUTCPSession attaches the session authoring state to ctx. A nil registry or
// empty owner yields a no-op session (define/promote then report unavailable),
// so callers can always attach unconditionally.
func withUTCPSession(ctx context.Context, owner string, reg *memql.AuthoredRuntimeRegistry) context.Context {
	return context.WithValue(ctx, utcpSessionKey{}, utcpSession{owner: strings.TrimSpace(owner), registry: reg})
}

// utcpSessionFromContext returns the attached session, or a zero session (no
// owner, no registry) when none was set.
func utcpSessionFromContext(ctx context.Context) utcpSession {
	if s, ok := ctx.Value(utcpSessionKey{}).(utcpSession); ok {
		return s
	}
	return utcpSession{}
}

func (s utcpSession) available() bool { return s.registry != nil && s.owner != "" }

// listUTCPTools reflects the engine's DSL tools 1:1 into UTCP tool descriptors,
// filtered by each tool's gates for the person this session is (Gate B), then
// appends the meta-tools. The tier-gated `define` (Tier 2) and `query` (Tier 3)
// tools are listed only when BOTH the deployment tier (Gate A) and the acting
// role (Gate B) permit them.
//
// ctx carries the session's actor (Server.withActorEnvelope); role is the
// person's cluster role. The caller is a PERSON over UTCP, never an agent
// (memql#5438): a tool carrying @requiresAgentRole is not listed, one carrying
// @requiresRank is listed only at the person's rank, and the deprecated
// @allowedRoles is compared with role exactly as it always was.
func listUTCPTools(ctx context.Context, eng Engine, role string, tier Tier, appSessionId string, selected ...string) []map[string]any {
	if appSessionId != "" {
		tools, _ := delegatedUTCPTools(ctx, eng, appSessionId)
		return tools
	}
	ctx = memql.WithUTCPHumanCaller(ctx, role)
	out := make([]map[string]any, 0)
	if eng != nil {
		if reg := eng.Tools(); reg != nil {
			all := reg.List()
			// #1596 curated surface: once ANY tool carries @utcp
			// (Tool.UTCPExposed), tool discovery reflects ONLY @utcp tools --
			// an opt-in allowlist that trims the 456-tool surface to an
			// intentional set and keeps the infra/admin/cluster/identity/
			// sweep families off the connector (#1597) simply by not
			// tagging them. With zero tagged tools the annotation is inert
			// and the full reflected surface shows, so this is a no-op
			// until the curated set is tagged. The meta-tools + @utcp-
			// promoted functions appended below are unaffected by this gate.
			curated := false
			for _, t := range all {
				if t != nil && t.UTCPExposed {
					curated = true
					break
				}
			}
			for _, t := range all {
				if t == nil {
					continue
				}
				if len(selected) > 0 && t.Name != selected[0] {
					continue
				}
				if curated && !t.UTCPExposed {
					continue
				}
				if !eng.ToolListed(ctx, t) {
					continue
				}
				if m := memql.ToolDefinitionToUTCP(t); m != nil {
					out = append(out, m)
				}
			}
		}
	}
	out = append(out, metaToolDefs()...)
	// THE APP-SESSION BACK-CHANNEL, listed only for the credential that can
	// use it (epic memql#5096, design D7). tool discovery is what a model reads
	// to decide what it can do, so offering `submit` to a browser session
	// offers an action that can only fail -- and a model shown a tool it
	// cannot use spends turns discovering that. The handler refuses too; this
	// is the half that keeps the refusal from ever being needed.
	if appSessionId != "" {
		out = append(out, appSessionToolDefs()...)
	}
	if tierAllows(tier, classAuthor) && roleCanAuthor(role) {
		out = append(out, map[string]any{
			"name":        toolDefine,
			"description": "Author a MemQL .memql bundle: validate + register session-scoped (non-durable) constructs callable by name within this session. Requires the authoring tier + owner/developer role.",
			"inputSchema": map[string]any{
				"type":       "object",
				"properties": map[string]any{"bundle": map[string]any{"type": "string", "description": "The .memql source to author."}},
				"required":   []any{"bundle"},
			},
		})
	}
	// stage lists at exactly define's bar, which is the point of the tier: it is
	// define made durable, and it registers nothing shared and broadcasts
	// nothing. A developer who can author into a session can author into their
	// own durable tier.
	if tierAllows(tier, classAuthor) && roleCanAuthor(role) {
		out = append(out, map[string]any{
			"name":        toolStage,
			"description": "Stage a session-authored construct into your OWN durable tier: persisted, replayed when the cluster restarts, and callable by you and by nobody else. Use `promote` to train it -- to make it live for every session. Requires the authoring tier + owner/developer role.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{"type": "string", "description": "Name of the session-authored construct to stage."},
					"kind": map[string]any{"type": "string", "description": "Construct kind (query / mutation / logic / spec). Optional; resolved by name when omitted."},
				},
				"required": []any{"name"},
			},
		})
	}
	// promote is owner-only (a developer authors; only an owner makes a
	// construct durable), so it lists strictly tighter than define.
	if tierAllows(tier, classAuthor) && roleCanPromote(role) {
		out = append(out, map[string]any{
			"name":        toolPromote,
			"description": "Promote a session-authored construct into the durable, shared schema so it is callable by every session. Owner only.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name": map[string]any{"type": "string", "description": "Name of the session-authored construct to promote."},
					"kind": map[string]any{"type": "string", "description": "Construct kind (query / mutation / logic / spec). Optional; resolved by name when omitted."},
				},
				"required": []any{"name"},
			},
		})
	}
	if tierAllows(tier, classInline) && roleCanRunInline(role) {
		out = append(out, map[string]any{
			"name":        toolQuery,
			"description": "Run ad-hoc inline MemQL query text. Requires the inline tier + owner/developer role.",
			"inputSchema": map[string]any{
				"type":       "object",
				"properties": map[string]any{"query": map[string]any{"type": "string", "description": "Inline MemQL query text."}},
				"required":   []any{"query"},
			},
		})
		out = append(out, map[string]any{
			"name":        toolRunInlineAutomation,
			"description": "Compile ad-hoc automation .memql source submitted at call time and run its action chain directly, NEVER persisting (isolated: writes land in an ephemeral sandbox partition; a publish, an action or a sub-automation is recorded, never run). Requires the inline tier + owner/developer role.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"source": map[string]any{"type": "string", "description": "The automation .memql source to compile and run."},
					"input":  map[string]any{"type": "object", "description": "Payload bound as the synthetic trigger event."},
				},
				"required": []any{"source"},
			},
		})
	}
	// @utcp-promoted query/mutation constructs surface as first-class tools
	// (Phase 4 #1534), in addition to staying reachable via run_query/run_mutation.
	if eng != nil {
		if scoped, ok := eng.(interface {
			UTCPVisibleFunctionTools(context.Context, ...string) []map[string]any
		}); ok {
			out = append(out, scoped.UTCPVisibleFunctionTools(ctx, selected...)...)
		} else {
			out = append(out, eng.UTCPPromotedFunctionTools()...)
		}
	}
	return out
}

// metaToolDefs are the generic dispatchers added to tool discovery alongside the
// reflected DSL tools. Each takes a construct `name` + `args`; the per-construct
// authz is enforced by the engine on execution.
func metaToolDefs() []map[string]any {
	schema := func(what string) map[string]any {
		return map[string]any{
			"type": "object",
			"properties": map[string]any{
				"name": map[string]any{"type": "string", "description": "Name of the " + what + " to run."},
				"args": map[string]any{"type": "object", "description": "Arguments passed to the " + what + "."},
			},
			"required": []any{"name"},
		}
	}
	automationSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name":    map[string]any{"type": "string", "description": "Name of the automation to run."},
			"input":   map[string]any{"type": "object", "description": "Payload bound as the synthetic trigger event (skips trigger matching)."},
			"dry_run": map[string]any{"type": "boolean", "description": "Execute without committing writes -- a safe preview (Gate-2 sandbox isolation)."},
		},
		"required": []any{"name"},
	}
	return []map[string]any{
		{"name": toolRunQuery, "description": "Run a named MemQL query by name with args.", "inputSchema": schema("query")},
		{"name": toolRunMutation, "description": "Run a named MemQL mutation by name with args.", "inputSchema": schema("mutation")},
		{"name": toolRunAutomation, "description": "Run a named MemQL automation's action chain directly with an input payload; set dry_run to preview without committing writes.", "inputSchema": automationSchema},
	}
}

// callUTCPTool executes a registered tool or generic dispatcher and returns
// the engine observation used for recording. The native HTTP boundary unwraps
// the observation into its underlying value or a non-success status.
func callUTCPTool(ctx context.Context, eng Engine, role string, tier Tier, appSessionId, name string, args map[string]any) map[string]any {
	if appSessionId != "" {
		return callDelegatedTool(ctx, eng, appSessionId, name, args)
	}
	if eng == nil {
		return errorResult("utcp tool surface unavailable: engine not connected")
	}
	// The back-channel pair, dispatched before the role/tier machinery: their
	// gate is the CREDENTIAL, not a role, and running them through the acting-
	// role plumbing would invite a later edit to gate them on one.
	//
	// They also return BEFORE the recording below, which is the exclusion
	// design D12 asks for: they are the session's own plumbing rather than
	// its work, and a procedure lifted from a timeline containing them would
	// try to replay them.
	if isAppSessionTool(name) {
		switch name {
		case toolSubmit:
			return handleSubmit(ctx, eng, appSessionId, args)
		default:
			return handleNextTask(ctx, eng, appSessionId)
		}
	}
	// AN APP'S CALLS BACK INTO MEMQL ARE PART OF ITS RECORDING (epic
	// memql#5396). Deferred so it records the RESULT the app actually
	// received, including a failure: a recording that only kept the calls
	// that worked would make every lifted procedure look more reliable than
	// the session it came from. A no-op for every other caller, and for a
	// node with no recorder wired.
	//
	// THE RECORDING CONTEXT IS BOUND HERE, before the derivations below. A
	// deferred closure captures the VARIABLE, so writing `ctx` would hand the
	// recorder whatever `ctx` had become by the time the tool returned --
	// carrying the UTCP caller mark, the strict-unknown-args mark and the
	// UTCP-tool-execution mark, none of which belong on a write this package
	// is not making on the caller's behalf. Harmless today and the kind of
	// coupling that is only ever noticed once it breaks something.
	recordCtx := ctx
	result := errorResult("utcp tool surface: the tool returned nothing")
	defer func() { recordAppSessionToolCall(recordCtx, appSessionId, name, args, result) }()
	// A PERSON over UTCP (memql#5438). This used to be WithActingAgentRole(ctx,
	// role): the person's cluster role stamped as if it were an agent's, which
	// is how dsl/forge came to gate on human roles through the same
	// @allowedRoles the agents' tools gate agent kinds with. ExecuteTool admits
	// a person over UTCP only with an authenticated identity on ctx.
	ctx = memql.WithUTCPHumanCaller(ctx, role)
	// Reject unknown mutation args at the UTCP boundary instead of silently
	// dropping them (memql#1633). Scoped to UTCP calls so internal engine
	// callers stay lenient; mirrors the unknown-tool rejection (memql#1602).
	ctx = memql.WithStrictUnknownArgs(ctx)
	// Flag this as an UTCP-originated tool execution so applyToolDefaults
	// preserves caller-supplied values for @autoInjected fields that have
	// no server default (e.g. partitionId on recentChat -- no agent runtime is
	// present on the UTCP path to stamp the space). Over UTCP the caller IS
	// the authenticated user, so their partitionId is a legitimate input
	// (memql#1684).
	ctx = memql.WithUTCPToolExecution(ctx)

	// The wire bound on DSL source is checked before a handler lexes it. See
	// source_size.go.
	if err := oversizedToolSource(name, args); err != nil {
		return errorResult(err.Error())
	}

	switch name {
	case toolRunQuery, toolRunMutation:
		result = runNamedConstruct(ctx, eng, name, args)
		return result
	case toolRunAutomation:
		result = handleRunAutomation(ctx, args)
		return result
	case toolDefine:
		result = handleDefine(ctx, eng, role, tier, args)
		return result
	case toolStage:
		result = handleStage(ctx, eng, role, tier, args)
		return result
	case toolPromote:
		result = handlePromote(ctx, eng, role, tier, args)
		return result
	case toolQuery:
		result = handleInlineQuery(ctx, eng, role, tier, args)
		return result
	case toolRunInlineAutomation:
		result = handleInlineAutomation(ctx, role, tier, args)
		return result
	default:
		// A first-class @utcp-promoted query/mutation is called by its own name
		// with its args directly; route it to the named-construct executor.
		if kind, ok := eng.UTCPPromotedFunctionKind(name); ok {
			result = runNamedConstructDirect(ctx, eng, kind, name, args)
			return result
		}
		// A first-class @utcp-promoted automation is called by its own name with
		// its input directly; route it to the automation runner.
		if r := automationRunnerFromContext(ctx); r != nil && r.IsPromotedAutomation(name) {
			result = runAutomationVia(ctx, r, name, args, false)
			return result
		}
		raw, err := eng.ExecuteToolByName(ctx, name, args)
		if err != nil {
			result = errorResult(fmt.Sprintf("tool %q failed: %v", name, err))
			return result
		}
		result, _ = presentExecutedToolResult(name, args, raw)
		return result
	}
}

// handleRunAutomation implements the run_automation meta-tool: resolve the
// runner from the session context and execute the named automation with the
// given input, honouring dry_run. Tier-1 (run-class); the runner enforces the
// per-construct authz under the author's envelope.
func handleRunAutomation(ctx context.Context, args map[string]any) map[string]any {
	r := automationRunnerFromContext(ctx)
	if r == nil {
		return errorResult("run_automation is unavailable: no automation runner is wired in this deployment")
	}
	name, _ := args["name"].(string)
	if strings.TrimSpace(name) == "" {
		return errorResult("run_automation requires a 'name'")
	}
	dryRun, _ := args["dry_run"].(bool)
	return runAutomationVia(ctx, r, name, args, dryRun)
}

// runAutomationVia executes an automation through the runner under the session
// owner's envelope, rendering the result (or dry-run report) as a tool result.
// For the run_automation meta-tool the trigger payload is args["input"]; for a
// first-class @utcp automation call the whole args map is the input.
func runAutomationVia(ctx context.Context, r AutomationRunner, name string, args map[string]any, dryRun bool) map[string]any {
	name = strings.TrimSpace(name)
	owner := utcpSessionFromContext(ctx).owner
	input := automationInput(args)
	res, err := r.RunAutomation(ctx, owner, name, input, dryRun)
	if err != nil {
		return errorResult(fmt.Sprintf("automation %q failed: %v", name, err))
	}
	payload, mErr := json.Marshal(res)
	if mErr != nil {
		return errorResult(fmt.Sprintf("automation %q: encode result: %v", name, mErr))
	}
	return textResult(string(payload))
}

// automationInput extracts the trigger payload: the explicit `input` object for
// the run_automation meta-tool, else the args themselves (minus the meta keys)
// for a first-class @utcp automation call.
func automationInput(args map[string]any) map[string]any {
	if in, ok := args["input"].(map[string]any); ok {
		return in
	}
	out := make(map[string]any, len(args))
	for k, v := range args {
		if k == "name" || k == "dry_run" || k == "input" {
			continue
		}
		out[k] = v
	}
	return out
}

// runNamedConstructDirect runs a promoted query/mutation whose UTCP call carries
// its args directly (not wrapped in {name, args} like the run_query dispatcher).
func runNamedConstructDirect(ctx context.Context, eng Engine, kind, name string, callArgs map[string]any) map[string]any {
	query, err := namedCallQuery(name, callArgs)
	if err != nil {
		return errorResult(err.Error())
	}
	res, err := executeForSession(ctx, eng, query)
	if err != nil {
		return errorResult(fmt.Sprintf("%s %q failed: %v", kind, name, err))
	}
	payload, err := json.Marshal(res.OutputPayload())
	if err != nil {
		return errorResult(fmt.Sprintf("%s %q: encode result: %v", kind, name, err))
	}
	return textResult(string(payload))
}

// runNamedConstruct executes a named query/mutation via the engine's normal
// Execute path. Args are passed as the json-encoded function-call form the
// engine itself uses for tool function handlers (buildFunctionCallQuery), so
// escaping is the engine's, not hand-rolled string interpolation.
func runNamedConstruct(ctx context.Context, eng Engine, kind string, args map[string]any) map[string]any {
	name, _ := args["name"].(string)
	name = strings.TrimSpace(name)
	if name == "" {
		return errorResult(kind + " requires a 'name'")
	}
	callArgs, _ := args["args"].(map[string]any)
	query, err := namedCallQuery(name, callArgs)
	if err != nil {
		return errorResult(err.Error())
	}
	// Resolve session-authored constructs by name (core-first) when a session is
	// active; otherwise the plain core execution path.
	res, err := executeForSession(ctx, eng, query)
	if err != nil {
		return errorResult(fmt.Sprintf("%s %q failed: %v", kind, name, err))
	}
	payload, err := json.Marshal(res.OutputPayload())
	if err != nil {
		return errorResult(fmt.Sprintf("%s %q: encode result: %v", kind, name, err))
	}
	return textResult(string(payload))
}

// namedCallQuery builds a `name(k: v, ...)` invocation -- the named-args
// invocation form the engine uses for tool function handlers
// (component/memql buildFunctionCallQuery), so the engine's parser handles
// escaping of the JSON-encoded values. Story 9 (#2335): emits named args, not
// the legacy object-literal wrapper `name({...})` (rejected by the parser).
// Keys sorted for a deterministic call string.
var constructIdentifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*(?:[./][A-Za-z_][A-Za-z0-9_]*)*$`)
var argumentIdentifier = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func namedCallQuery(name string, args map[string]any) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", fmt.Errorf("name is required")
	}
	if !constructIdentifier.MatchString(name) {
		return "", fmt.Errorf("invalid construct name %q", name)
	}
	if len(args) == 0 {
		return name + "()", nil
	}
	keys := make([]string, 0, len(args))
	for k := range args {
		if !argumentIdentifier.MatchString(k) {
			return "", fmt.Errorf("invalid argument name %q", k)
		}
		keys = append(keys, k)
	}
	sort.Strings(keys)
	var b strings.Builder
	b.WriteString(name)
	b.WriteByte('(')
	for i, k := range keys {
		if i > 0 {
			b.WriteString(", ")
		}
		v, err := json.Marshal(args[k])
		if err != nil {
			return "", fmt.Errorf("args encode: %w", err)
		}
		b.WriteString(k)
		b.WriteString(": ")
		b.Write(v)
	}
	b.WriteByte(')')
	return b.String(), nil
}

// handleInlineQuery implements the Tier-3 `query` op (design §3 Tier 3): both
// gates first (inline tier + CanRunInline, server-side), then run the ad-hoc
// inline MemQL text via ExecuteInline -- which lifts the inline-shape parser
// restrictions and resolves the caller's session-authored constructs core-first.
func handleInlineQuery(ctx context.Context, eng Engine, role string, tier Tier, args map[string]any) map[string]any {
	if !tierAllows(tier, classInline) {
		return errorResult("inline query is not permitted: deployment tier is " + tier.String() + " (set MEMQL_UTCP_MODE=inline)")
	}
	if !roleCanRunInline(role) {
		return errorResult("inline query requires the owner or developer role")
	}
	q, _ := args["query"].(string)
	if strings.TrimSpace(q) == "" {
		return errorResult("query requires inline 'query' text")
	}
	s := utcpSessionFromContext(ctx)
	res, err := eng.ExecuteInline(ctx, q, s.owner, s.registry)
	if err != nil {
		return errorResult(fmt.Sprintf("inline query failed: %v", err))
	}
	payload, mErr := json.Marshal(res.OutputPayload())
	if mErr != nil {
		return errorResult(fmt.Sprintf("inline query: encode result: %v", mErr))
	}
	return textResult(string(payload))
}

// handleInlineAutomation implements the Tier-3 `run_inline_automation` op
// (#1558): both gates first (inline tier + CanRunInline, server-side), then
// hand the submitted automation source to the runner, which compiles it via
// the Phase-4 Loader.CompileSource path and runs the action chain through the
// manual Executor WITHOUT persisting (the isolated Gate-2 sandbox). This is the
// automation analogue of handleInlineQuery: ad-hoc source in, action-chain
// trace out, zero durable side effects.
func handleInlineAutomation(ctx context.Context, role string, tier Tier, args map[string]any) map[string]any {
	if !tierAllows(tier, classInline) {
		return errorResult("run_inline_automation is not permitted: deployment tier is " + tier.String() + " (set MEMQL_UTCP_MODE=inline)")
	}
	if !roleCanRunInline(role) {
		return errorResult("run_inline_automation requires the owner or developer role")
	}
	r := automationRunnerFromContext(ctx)
	if r == nil {
		return errorResult("run_inline_automation is unavailable: no automation runner is wired in this deployment")
	}
	source, _ := args["source"].(string)
	if strings.TrimSpace(source) == "" {
		return errorResult("run_inline_automation requires automation 'source' (.memql)")
	}
	input, _ := args["input"].(map[string]any)
	owner := utcpSessionFromContext(ctx).owner
	res, err := r.RunInlineAutomation(ctx, owner, source, input)
	if err != nil {
		return errorResult(fmt.Sprintf("inline automation failed: %v", err))
	}
	payload, mErr := json.Marshal(res)
	if mErr != nil {
		return errorResult(fmt.Sprintf("inline automation: encode result: %v", mErr))
	}
	return textResult(string(payload))
}

// executeForSession runs a query, resolving the caller's session-authored
// constructs by name (core-first) when a session is active. With no session it
// is the plain Execute path, so callers route every named-construct run through
// it unconditionally.
func executeForSession(ctx context.Context, eng Engine, query string) (*memql.ExecuteResult, error) {
	if gate, ok := eng.(interface {
		AuthorizeUTCPData(context.Context, string) error
	}); ok {
		if err := gate.AuthorizeUTCPData(ctx, query); err != nil {
			return nil, err
		}
	}
	if s := utcpSessionFromContext(ctx); s.available() {
		return eng.ExecuteAuthored(ctx, query, s.owner, s.registry)
	}
	return eng.Execute(ctx, query)
}

// handleDefine implements the Tier-2 `define` op (design §3 Tier 2, §5): both
// gates first (server-side), then validate + register the bundle into the
// caller's session-scoped, owner-scoped, non-durable registry. New
// function-family constructs become callable by name within the session; they
// do NOT touch the shared/durable schema until an owner promotes them.
func handleDefine(ctx context.Context, eng Engine, role string, tier Tier, args map[string]any) map[string]any {
	if ok, deny := authoringGate(role, tier); !ok {
		return errorResult(deny)
	}
	s := utcpSessionFromContext(ctx)
	if !s.available() {
		return errorResult("define is unavailable: this UTCP session has no authoring identity (a signed-in identity is required)")
	}
	bundle, _ := args["bundle"].(string)
	if strings.TrimSpace(bundle) == "" {
		return errorResult("define requires a 'bundle' (.memql source)")
	}
	// origin is the bundle's tree-relative path when the caller knows it
	// ("planner/queries.memql"), which supplies the ambient domain for
	// signature-concept resolution (memql#3800). Optional: a bundle composed in
	// a chat has no file, and the dir=="" degrade is correct for it.
	origin, _ := args["origin"].(string)
	// Through the engine, whose define lowers the bundle's queries, specs and
	// traits in its registries (memql#5366): what does not lower is refused
	// here, with its diagnostic, not at the construct's first call.
	var res memql.SessionDefineResult
	var err error
	if eng != nil {
		res, err = eng.DefineSessionBundle(s.registry, s.owner, bundle, origin)
	} else {
		res, err = memql.AuthorSessionBundle(s.registry, s.owner, bundle, origin)
	}
	if err != nil {
		// A validation failure carries per-construct diagnostics; surface them.
		payload, _ := json.Marshal(res)
		return errorResult(fmt.Sprintf("define failed: %v\n%s", err, string(payload)))
	}
	payload, mErr := json.Marshal(res)
	if mErr != nil {
		return errorResult(fmt.Sprintf("define: encode result: %v", mErr))
	}
	return textResult(string(payload))
}

// handlePromote implements the owner-gated promotion of a session-authored
// construct into the durable/shared schema (design §5). Both gates first
// (authoring tier + OWNER role -- stricter than define), then look the construct
// up in the caller's session registry and register it into the engine's shared
// registries so every session can call it. A non-owner is refused by the gate;
// a construct the caller never defined is not found.
func handlePromote(ctx context.Context, eng Engine, role string, tier Tier, args map[string]any) map[string]any {
	if ok, deny := promoteGate(role, tier); !ok {
		return errorResult(deny)
	}
	s := utcpSessionFromContext(ctx)
	if !s.available() {
		return errorResult("promote is unavailable: this UTCP session has no authoring identity (a signed-in identity is required)")
	}
	name, _ := args["name"].(string)
	name = strings.TrimSpace(name)
	if name == "" {
		return errorResult("promote requires the 'name' of a session-authored construct")
	}
	c, err := resolveSessionConstruct(s, name, args)
	if err != nil {
		return errorResult(err.Error())
	}
	// Durable promote (memql#1557): persist a reviewable v1:authoring:bundle +
	// construct row pair (so the promotion survives a restart) AND register into
	// the shared registry (callable by every session, core-first never-shadow).
	if err := eng.PromoteConstructDurable(ctx, s.owner, c); err != nil {
		return errorResult(fmt.Sprintf("promote %s %q failed: %v", c.Kind, c.Name, err))
	}
	return textResult(fmt.Sprintf("promoted %s %q into the durable shared schema; it is persisted (reviewable + restart-durable) and now callable by every session", c.Kind, name))
}

// handleStage implements the `stage` meta-tool (epic memql#3928): durably stage
// a session-authored construct into the caller's OWN tier -- persisted, replayed
// at boot, callable by them and by nobody else.
//
// IDENTICAL IN SHAPE TO handlePromote and deliberately so, down to reusing
// resolveSessionConstruct: both take a construct the session already defined, by
// name, and make it durable. The only differences are the gate (owner-or-
// developer, not owner-only) and which registry the construct lands in.
//
// TRAINING A STAGED CONSTRUCT IS `promote`. There is no third tool, because
// there is no third act: the engine sees the construct is staged for this owner
// and flips the same persisted row rather than writing a second one. A `train`
// tool would have been a second name for one operation, and a model choosing
// between them would have to know which tier a construct was in first.
func handleStage(ctx context.Context, eng Engine, role string, tier Tier, args map[string]any) map[string]any {
	if ok, deny := stageGate(role, tier); !ok {
		return errorResult(deny)
	}
	s := utcpSessionFromContext(ctx)
	if !s.available() {
		return errorResult("stage is unavailable: this UTCP session has no authoring identity (a signed-in identity is required)")
	}
	name, _ := args["name"].(string)
	name = strings.TrimSpace(name)
	if name == "" {
		return errorResult("stage requires the 'name' of a session-authored construct")
	}
	c, err := resolveSessionConstruct(s, name, args)
	if err != nil {
		return errorResult(err.Error())
	}
	if err := eng.StageConstructDurable(ctx, s.owner, c); err != nil {
		return errorResult(fmt.Sprintf("stage %s %q failed: %v", c.Kind, c.Name, err))
	}
	return textResult(fmt.Sprintf("staged %s %q: persisted (reviewable + restart-durable) and callable by you and by nobody else. Use promote to train it -- to make it live for every session", c.Kind, name))
}

// resolveSessionConstruct finds an active session-authored construct by name.
// When `kind` is supplied it pins the lookup; otherwise it scans the owner's
// constructs for a unique name match and errors on an ambiguous one.
func resolveSessionConstruct(s utcpSession, name string, args map[string]any) (*memql.AuthoredConstruct, error) {
	if kind, _ := args["kind"].(string); strings.TrimSpace(kind) != "" {
		if c, ok := s.registry.Lookup(s.owner, strings.TrimSpace(kind), name); ok {
			return c, nil
		}
		return nil, fmt.Errorf("no session-authored %s %q to promote (define it first)", kind, name)
	}
	var match *memql.AuthoredConstruct
	for _, c := range s.registry.ListForOwner(s.owner) {
		if c.Name == name {
			if match != nil {
				return nil, fmt.Errorf("construct name %q is ambiguous; pass 'kind' to disambiguate", name)
			}
			match = c
		}
	}
	if match == nil {
		return nil, fmt.Errorf("no session-authored construct %q to promote (define it first)", name)
	}
	return match, nil
}

func textResult(text string) map[string]any {
	return map[string]any{"content": []map[string]any{{"type": "text", "text": text}}, "isError": false}
}

func errorResult(text string) map[string]any {
	return map[string]any{"content": []map[string]any{{"type": "text", "text": text}}, "isError": true}
}

// toolResultFromJSON parses the engine's marshalled ToolCallResult (already
// {content,isError}-shaped) into the UTCP result map; falls back to wrapping the
// raw string as text if it is not the expected shape.
func toolResultFromJSON(raw string) map[string]any {
	var m map[string]any
	if err := json.Unmarshal([]byte(raw), &m); err == nil && m["content"] != nil {
		return m
	}
	return textResult(raw)
}

// engineAdapter bridges the concrete in-process engine (held on Server as
// `any`) onto the testable Engine interface. The concrete Tools() returns
// *memql.ToolRegistry, which satisfies ToolLister.
type engineAdapter struct{ c concreteEngine }

// concreteEngine is the method set of *memql.MemQLEngine the surface uses.
type concreteEngine interface {
	Tools() *memql.ToolRegistry
	RecordDelegatedToolSource(context.Context, string, map[string]any, string) error
	PrepareDelegatedFeedback(context.Context, string, []common.ChatMessage, string, map[string]any) error
	ToolListed(ctx context.Context, t *memql.Tool) bool
	ExecuteToolByName(ctx context.Context, name string, args map[string]any) (string, error)
	Execute(ctx context.Context, query string) (*memql.ExecuteResult, error)
	ExecuteAuthored(ctx context.Context, query, owner string, reg *memql.AuthoredRuntimeRegistry) (*memql.ExecuteResult, error)
	ExecuteInline(ctx context.Context, query, owner string, reg *memql.AuthoredRuntimeRegistry) (*memql.ExecuteResult, error)
	PromoteAuthoredConstruct(ctx context.Context, c *memql.AuthoredConstruct) error
	PromoteConstructDurable(ctx context.Context, owner string, c *memql.AuthoredConstruct) error
	StageConstructDurable(ctx context.Context, owner string, c *memql.AuthoredConstruct) error
	DefineSessionBundle(reg *memql.AuthoredRuntimeRegistry, owner, bundle, origin string) (memql.SessionDefineResult, error)
	UTCPPromotedFunctionTools() []map[string]any
	UTCPPromotedFunctionKind(name string) (string, bool)
}

// The deployed UTCP node hands asEngine a *memql.MemQLEngine, and asEngine
// answers nil for a handle missing any method of concreteEngine -- which
// would serve an EMPTY tool surface with no error anywhere. A method added to
// the interface and not to the engine must fail the build instead.
var _ concreteEngine = (*memql.MemQLEngine)(nil)

func (a engineAdapter) Tools() ToolLister { return a.c.Tools() }
func (a engineAdapter) RecordDelegatedToolSource(ctx context.Context, name string, args map[string]any, result string) error {
	return a.c.RecordDelegatedToolSource(ctx, name, args, result)
}
func (a engineAdapter) PrepareDelegatedFeedback(ctx context.Context, sessionID string, messages []common.ChatMessage, name string, args map[string]any) error {
	return a.c.PrepareDelegatedFeedback(ctx, sessionID, messages, name, args)
}
func (a engineAdapter) ToolListed(ctx context.Context, t *memql.Tool) bool {
	return a.c.ToolListed(ctx, t)
}
func (a engineAdapter) ExecuteToolByName(ctx context.Context, name string, args map[string]any) (string, error) {
	return a.c.ExecuteToolByName(ctx, name, args)
}
func (a engineAdapter) Execute(ctx context.Context, query string) (*memql.ExecuteResult, error) {
	return a.c.Execute(ctx, query)
}
func (a engineAdapter) ExecuteAuthored(ctx context.Context, query, owner string, reg *memql.AuthoredRuntimeRegistry) (*memql.ExecuteResult, error) {
	return a.c.ExecuteAuthored(ctx, query, owner, reg)
}
func (a engineAdapter) ExecuteInline(ctx context.Context, query, owner string, reg *memql.AuthoredRuntimeRegistry) (*memql.ExecuteResult, error) {
	return a.c.ExecuteInline(ctx, query, owner, reg)
}
func (a engineAdapter) PromoteAuthoredConstruct(ctx context.Context, c *memql.AuthoredConstruct) error {
	return a.c.PromoteAuthoredConstruct(ctx, c)
}
func (a engineAdapter) PromoteConstructDurable(ctx context.Context, owner string, c *memql.AuthoredConstruct) error {
	return a.c.PromoteConstructDurable(ctx, owner, c)
}
func (a engineAdapter) StageConstructDurable(ctx context.Context, owner string, c *memql.AuthoredConstruct) error {
	return a.c.StageConstructDurable(ctx, owner, c)
}
func (a engineAdapter) DefineSessionBundle(reg *memql.AuthoredRuntimeRegistry, owner, bundle, origin string) (memql.SessionDefineResult, error) {
	return a.c.DefineSessionBundle(reg, owner, bundle, origin)
}
func (a engineAdapter) AuthorizeUTCPData(ctx context.Context, call string) error {
	if gate, ok := a.c.(interface {
		AuthorizeUTCPData(context.Context, string) error
	}); ok {
		return gate.AuthorizeUTCPData(ctx, call)
	}
	return nil
}
func (a engineAdapter) UTCPVisibleFunctionTools(ctx context.Context, selected ...string) []map[string]any {
	if concrete, ok := a.c.(interface {
		UTCPVisibleFunctionTools(context.Context, ...string) []map[string]any
	}); ok {
		return concrete.UTCPVisibleFunctionTools(ctx, selected...)
	}
	return a.c.UTCPPromotedFunctionTools()
}
func (a engineAdapter) UTCPPromotedFunctionTools() []map[string]any {
	return a.c.UTCPPromotedFunctionTools()
}
func (a engineAdapter) UTCPPromotedFunctionKind(name string) (string, bool) {
	return a.c.UTCPPromotedFunctionKind(name)
}

// asEngine adapts an arbitrary engine handle to the Engine interface, returning
// nil when the handle does not provide the concrete engine's method set (e.g.
// the nil handle used in protocol-only tests).
func asEngine(engine any) Engine {
	if engine == nil {
		return nil
	}
	// A handle that already implements the narrow Engine interface is used
	// as-is. The production engine (*memql.MemQLEngine) does NOT -- its Tools()
	// returns the concrete *ToolRegistry, not ToolLister -- so it falls through
	// to the concreteEngine adapter below. This branch is what lets a test
	// inject a hand-built Engine (e.g. a blocking fake for the execute-timeout
	// path).
	if e, ok := engine.(Engine); ok {
		return e
	}
	if c, ok := engine.(concreteEngine); ok {
		return engineAdapter{c}
	}
	return nil
}
