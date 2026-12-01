// Package mcp implements the MemQL MCP (Model Context Protocol) server --
// the protocol head that lets external MCP hosts (Claude Desktop / Claude
// Code and others) talk to a MemQL deployment's tool surface.
//
// It is the engine side of a new `mcp` node role (epic memql#1529): a
// transport/protocol head over the engine's existing tool surface, selected
// by the `mcp` build tag, mirroring the other node roles. This Phase 0
// (memql#1530) stands up the protocol skeleton -- a node that builds, boots,
// connects to the engine, and serves an (initially empty) MCP surface. The
// reflected tool surface, the capability-tier / role gates, authoring, and
// resources/prompts land in later phases (#1531-#1536).
//
// The core Server here is transport-agnostic: it reads newline-delimited
// JSON-RPC 2.0 messages from an io.Reader and writes responses to an
// io.Writer. The stdio binding (the local Claude Desktop / Claude Code path)
// lives in stdio.go; an HTTP/SSE binding is a later, env-flagged option (the
// transport-order open item on the epic).
package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/common"
)

// ComponentName identifies the MCP server in logs.
const ComponentName = common.ComponentName("mcpServer")

// DefaultProtocolVersion is the MCP protocol revision this server advertises
// when a client does not request a specific one. The server echoes the
// client's requested version back when present (best-effort interop), and
// falls back to this otherwise.
const DefaultProtocolVersion = "2025-06-18"

// JSON-RPC 2.0 standard error codes (subset used by the protocol head).
const (
	codeParseError    = -32700
	codeInvalidReq    = -32600
	codeMethodNotFnd  = -32601
	codeInvalidParams = -32602

	// codeToolTimeout is the implementation-defined server error returned when a
	// tools/call exceeds the per-call execute deadline (#1594). It sits in the
	// JSON-RPC server-error range (-32000..-32099). The client sees a structured
	// "tool execution timed out" error instead of an indefinite hang.
	codeToolTimeout = -32001
)

// Server is the transport-agnostic MCP protocol head. It dispatches
// JSON-RPC messages against the engine's tool surface.
type Server struct {
	logger  *slog.Logger
	name    string
	version string

	// engine is the in-process MemQL engine handle this head serves. It is
	// the "connection to the engine" Phase 0 stands up. Stored as any (Phase 0
	// decoupling); the Phase 1 tool surface adapts it to the narrow Engine
	// interface via asEngine().
	engine any

	// cfg carries the two MCP authz gates: the acting person's role (Gate B;
	// #1531, from MEMQL_MCP_ROLE or the verified token) and the capability tier
	// (Gate A; #1532, from MEMQL_MCP_MODE). The role is a PERSON's cluster
	// role: a tool is gated for them by @requiresRank against their rank, is
	// never offered when it carries @requiresAgentRole (a person is not an
	// agent), and the deprecated @allowedRoles compares this string as it
	// always did (memql#5438).
	cfg Config

	// session is the per-connection, owner-scoped, NON-DURABLE authored-construct
	// registry (Phase 3 #1533). One MCP stdio connection is one session, so a
	// single registry per Server is the session boundary; it is dropped when the
	// process exits (the session GC). define registers into it; ExecuteAuthored
	// resolves from it; promote lifts a construct out of it into the durable
	// shared registries.
	session *memql.AuthoredRuntimeRegistry

	// autoRunner drives run_automation + @mcp-automation tools (Phase 4 #1534).
	// Injected from the app bootstrap (it needs the automations Loader + a manual
	// Executor + the dry-run sandbox). nil-safe: those tools report unavailable.
	autoRunner AutomationRunner

	// appRecorder records an app session's calls back into MemQL as steps of
	// its recording run (epic memql#5396). Injected from the app bootstrap
	// over integrations/work's SessionWriter -- the SAME writer the replica
	// holding the session uses. nil-safe: a node without it serves the tools
	// and records nothing, which is what it did before.
	appRecorder AppSessionRecorder

	writeMu sync.Mutex
	out     io.Writer // the active connection's output, for proactive notifications

	// subs holds the active resource subscriptions for this connection (Phase 6
	// #1536), keyed by resource uri -> the engine unsubscribe func. Torn down
	// when the connection closes.
	subMu sync.Mutex
	subs  map[string]func()

	// toolTimeout bounds a single tools/call's engine execution (#1594).
	// Resolved from cfg.ToolTimeout with DefaultToolTimeout as the fallback.
	toolTimeout time.Duration

	// lastStackDump throttles the goroutine-stack dump emitted on a tools/call
	// timeout so repeated hangs don't flood the log (#1594). Unix-nanos of the
	// last dump.
	lastStackDump atomic.Int64
}

// SetAutomationRunner injects the automation runner the MCP node's app bootstrap
// builds (Phase 4 #1534). Wired before the server starts serving.
func (s *Server) SetAutomationRunner(r AutomationRunner) { s.autoRunner = r }

// SetAppSessionRecorder injects the recorder an app session's tool calls are
// written through (epic memql#5396). Wired before the server starts serving.
func (s *Server) SetAppSessionRecorder(r AppSessionRecorder) { s.appRecorder = r }

// NewServer constructs an MCP protocol head. name/version populate the
// MCP serverInfo block; engine is the in-process engine handle (may be nil in
// tests, where only the protocol surface is exercised); cfg carries the acting
// role + capability tier the session enforces.
func NewServer(logger *slog.Logger, name, version string, engine any, cfg Config) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	timeout := cfg.ToolTimeout
	if timeout <= 0 {
		timeout = DefaultToolTimeout
	}
	return &Server{logger: logger, name: name, version: version, engine: engine, cfg: cfg, session: memql.NewAuthoredRuntimeRegistry(), toolTimeout: timeout}
}

// Engine returns the in-process engine handle this head serves. Used by the
// reflected tool surface (#1531); nil-safe for callers.
func (s *Server) Engine() any { return s.engine }

// rpcRequest is an inbound JSON-RPC 2.0 message. A request carries an id; a
// notification omits it. id is kept as RawMessage so a present-but-null id
// and an absent id are distinguishable, and so it can be echoed back
// verbatim.
type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

func (r *rpcRequest) isNotification() bool {
	return len(bytes.TrimSpace(r.ID)) == 0 || string(bytes.TrimSpace(r.ID)) == "null"
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// Serve reads newline-delimited JSON-RPC messages from in and writes
// responses to out until the context is cancelled or in reaches EOF.
// Notifications produce no response. A blocking read on in cannot be
// interrupted by ctx; cancellation takes effect on the next message
// boundary (the stdio dependency bounds teardown with the shutdown ctx).
func (s *Server) Serve(ctx context.Context, in io.Reader, out io.Writer) error {
	// Make the connection's writer available to proactive notifications (the
	// resource-subscription pushes, Phase 6 #1536) and tear down any
	// subscriptions when the connection ends.
	s.writeMu.Lock()
	s.out = out
	s.writeMu.Unlock()
	defer s.closeSubscriptions()

	reader := bufio.NewReader(in)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		line, readErr := reader.ReadBytes('\n')
		if len(bytes.TrimSpace(line)) > 0 {
			if resp := s.handleMessage(ctx, line); resp != nil {
				if err := s.writeMessage(out, resp); err != nil {
					return fmt.Errorf("mcp: write response: %w", err)
				}
			}
		}

		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				return nil
			}
			return fmt.Errorf("mcp: read: %w", readErr)
		}
	}
}

// Dispatch parses and handles a single inbound JSON-RPC message and returns
// the marshaled response bytes. The bool is false for notifications and
// client->server responses (no reply is expected). It is the
// transport-agnostic entry point the HTTP head (http.go) uses; the stdio
// Serve loop calls handleMessage directly and frames the reply itself.
//
// One Server == one MCP session, so callers MUST serialise Dispatch per
// Server (the authoring registry + subscription map are not safe for
// concurrent mutation).
func (s *Server) Dispatch(ctx context.Context, raw []byte) ([]byte, bool) {
	resp := s.handleMessage(ctx, raw)
	if resp == nil {
		return nil, false
	}
	payload, err := json.Marshal(resp)
	if err != nil {
		// A result that won't marshal is a server bug; surface a protocol
		// error envelope rather than dropping the reply on the floor.
		payload, _ = json.Marshal(errorResponse(resp.ID, codeInvalidReq, "response marshal error"))
	}
	return payload, true
}

// SetOutput registers the writer that proactive notifications (the resource
// subscription pushes, Phase 6 #1536) are written to. The stdio transport
// sets this implicitly in Serve; the HTTP transport sets it when a client
// opens the GET SSE channel and clears it (nil) when that channel closes.
func (s *Server) SetOutput(w io.Writer) {
	s.writeMu.Lock()
	s.out = w
	s.writeMu.Unlock()
}

// Close tears down any per-session state (active resource subscriptions).
// Idempotent. The HTTP transport calls this when a session is reaped or
// explicitly deleted; the stdio Serve loop tears subscriptions down on EOF.
func (s *Server) Close() { s.closeSubscriptions() }

// writeMessage encodes resp as a single line of JSON followed by a newline
// (the MCP stdio framing: one message per line, no embedded newlines).
func (s *Server) writeMessage(out io.Writer, resp *rpcResponse) error {
	payload, err := json.Marshal(resp)
	if err != nil {
		return err
	}
	payload = append(payload, '\n')

	s.writeMu.Lock()
	defer s.writeMu.Unlock()
	_, err = out.Write(payload)
	return err
}

// handleMessage parses and dispatches one raw JSON-RPC message, returning the
// response bytes to send (nil for notifications, which get no reply). Every
// non-notification request emits one structured log line (method, tool name
// for tools/call, acting user/role, request id, duration, outcome) so a slow
// or failing call is never invisible (#1594).
func (s *Server) handleMessage(ctx context.Context, raw []byte) *rpcResponse {
	var req rpcRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return errorResponse(nil, codeParseError, "parse error")
	}

	if req.isNotification() {
		// Notifications (e.g. notifications/initialized) are fire-and-forget.
		return nil
	}

	start := time.Now()
	resp := s.route(ctx, &req)
	s.logRequest(&req, resp, time.Since(start))
	return resp
}

// route dispatches a parsed (non-notification) request to its handler.
func (s *Server) route(ctx context.Context, req *rpcRequest) *rpcResponse {
	// Stamp the authenticated actor onto the context so the engine's query
	// evaluator resolves actor.userId / actor.role for self-scoped reads
	// (currentUser et al.) and per-row authz. The MCP layer previously only
	// set the agent ROLE; without the auth AccessContext a reflected query tool
	// ran with an empty actor and self-scoped reads failed with "id cannot be
	// empty" (#1595). Applies to every engine-backed method (tools/call,
	// resources/read, prompts/get).
	ctx = s.withActorEnvelope(ctx)
	ctx = s.withSessionAccount(ctx)
	switch req.Method {
	case "initialize":
		return successResponse(req.ID, s.initializeResult(req.Params))
	case "tools/list":
		if s.cfg.AppSessionId != "" {
			tools, err := delegatedMCPTools(ctx, asEngine(s.engine), s.cfg.AppSessionId)
			if err != nil {
				return errorResponse(req.ID, codeInvalidReq, err.Error())
			}
			return successResponse(req.ID, map[string]any{"tools": tools})
		}
		// Reflect the engine's DSL tools (role-gated) + the generic dispatchers
		// + @mcp-promoted query/mutation (Phase 4 #1534). @mcp-promoted
		// automations come from the runner (the engine does not own automations).
		tools := listMCPTools(ctx, asEngine(s.engine), s.cfg.ActingRole, s.cfg.Tier, s.cfg.AppSessionId)
		if s.autoRunner != nil {
			tools = append(tools, s.autoRunner.PromotedAutomationTools()...)
		}
		return successResponse(req.ID, map[string]any{"tools": tools})
	case "tools/call":
		return s.handleToolsCall(ctx, req.ID, req.Params)
	case "resources/list":
		// Phase 6 (#1536): concept schemas as MCP resources.
		return successResponse(req.ID, map[string]any{"resources": conceptResources(asResourceEngine(s.engine))})
	case "resources/read":
		return s.handleResourcesRead(ctx, req.ID, req.Params)
	case "resources/subscribe":
		return s.handleResourcesSubscribe(req.ID, req.Params)
	case "resources/unsubscribe":
		return s.handleResourcesUnsubscribe(req.ID, req.Params)
	case "prompts/list":
		// Phase 6 (#1536): DSL prompts as MCP prompts.
		return successResponse(req.ID, map[string]any{"prompts": promptDefinitions(asResourceEngine(s.engine))})
	case "prompts/get":
		return s.handlePromptsGet(ctx, req.ID, req.Params)
	case "ping":
		return successResponse(req.ID, map[string]any{})
	default:
		return errorResponse(req.ID, codeMethodNotFnd, "method not found: "+req.Method)
	}
}

// withActorEnvelope stamps the session's authenticated identity onto ctx as an
// auth.AccessContext so engine query/mutation evaluation resolves actor.userId /
// actor.role (and the per-row authz model applies the real identity). The
// acting user + role come from the verified token (http) or the env pins
// (stdio), resolved once at session creation into s.cfg. It is a no-op when the
// session has no acting user (an unauthenticated stdio session) or when the
// context already carries a non-empty AccessContext (so a richer envelope from
// the transport is never clobbered).
func (s *Server) withActorEnvelope(ctx context.Context) context.Context {
	user := strings.TrimSpace(s.cfg.ActingUser)
	if user == "" {
		return ctx
	}
	if ac, ok := auth.AccessFromContext(ctx); ok && ac != nil && strings.TrimSpace(ac.UserId) != "" {
		return ctx
	}
	return auth.ContextWithAccess(ctx, &auth.AccessContext{
		UserId: user,
		Role:   auth.Role(strings.TrimSpace(s.cfg.ActingRole)),
	})
}

// isDispatchableTool reports whether name resolves to something this server can
// actually dispatch: a generic/authoring meta-tool, a reflected engine tool, an
// @mcp-promoted query/mutation, or an @mcp-promoted automation. A name matching
// none of these does not exist and a tools/call for it is a protocol error
// (codeMethodNotFnd) rather than a 200 isError result. Tier/role gating is NOT
// applied here -- a gated-out-but-real tool is "known" and its handler reports
// the permission denial in-band; only a genuinely nonexistent name is rejected.
func (s *Server) isDispatchableTool(name string) bool {
	if isAppSessionTool(name) {
		return true
	}
	switch name {
	case toolRunQuery, toolRunMutation, toolRunAutomation,
		toolDefine, toolPromote, toolQuery, toolRunInlineAutomation:
		return true
	}
	if eng := asEngine(s.engine); eng != nil {
		if reg := eng.Tools(); reg != nil {
			if t, err := reg.Get(name); err == nil && t != nil {
				return true
			}
		}
		if _, ok := eng.MCPPromotedFunctionKind(name); ok {
			return true
		}
	}
	if s.autoRunner != nil && s.autoRunner.IsPromotedAutomation(name) {
		return true
	}
	return false
}

// handleToolsCall dispatches an MCP tools/call. Tool-level failures are
// reported inside the result (isError:true) per the MCP convention; only
// malformed requests produce a JSON-RPC protocol error.
func (s *Server) handleToolsCall(ctx context.Context, id json.RawMessage, params json.RawMessage) *rpcResponse {
	var p struct {
		Name      string         `json:"name"`
		Arguments map[string]any `json:"arguments"`
	}
	if len(params) > 0 {
		if err := json.Unmarshal(params, &p); err != nil {
			return errorResponse(id, codeInvalidParams, "invalid params: "+err.Error())
		}
	}
	if strings.TrimSpace(p.Name) == "" {
		return errorResponse(id, codeInvalidParams, "tools/call requires a tool name")
	}
	// Unknown tool -> a JSON-RPC protocol error, NOT a 200 with isError:true. A
	// name the server does not advertise was never a real call; surfacing it as a
	// successful-looking response masks the mistake. (A tool that EXISTS but
	// fails -- including a meta-tool like run_query whose named construct is
	// missing -- still reports in-band via isError, per the MCP convention.)
	if s.cfg.AppSessionId == "" && !s.isDispatchableTool(p.Name) {
		return errorResponse(id, codeMethodNotFnd,
			fmt.Sprintf("unknown tool %q: not an available tool on this MCP server", p.Name))
	}
	// Attach the per-connection authoring session (owner + non-durable registry)
	// so define/promote and authored call-by-name resolve against it, plus the
	// automation runner for run_automation + @mcp automations (Phase 4 #1534).
	ctx = withMCPSession(ctx, s.cfg.ActingUser, s.session)
	ctx = withMCPAutomationRunner(ctx, s.autoRunner)
	ctx = withMCPAppSessionRecorder(ctx, s.appRecorder)

	// Bound the engine execution: a slow/blocked tool must not hang the HTTP
	// request (and hold the per-session mutex) forever (#1594). callMCPTool runs
	// in its own goroutine; whichever finishes first -- the tool result or the
	// deadline -- wins. On timeout we return a structured JSON-RPC error and let
	// the orphaned goroutine drain in the background, so the session mutex is
	// released and the session stays usable for the next call.
	tctx, cancel := context.WithTimeout(ctx, s.toolTimeout)
	defer cancel()
	done := make(chan map[string]any, 1)
	go func() {
		done <- callMCPTool(tctx, asEngine(s.engine), s.cfg.ActingRole, s.cfg.Tier, s.cfg.AppSessionId, p.Name, p.Arguments)
	}()
	select {
	case result := <-done:
		return successResponse(id, result)
	case <-tctx.Done():
		// Deadline (or parent cancellation) before the tool returned. Capture a
		// goroutine dump so the exact block is diagnosable (#1595) without
		// crashing the single-replica node, then surface a proper error.
		s.dumpStacksOnTimeout(p.Name)
		s.logger.Warn("mcp tools/call timed out",
			"tool", p.Name, "acting_user", s.cfg.ActingUser,
			"acting_role", s.cfg.ActingRole, "timeout", s.toolTimeout.String())
		return errorResponse(id, codeToolTimeout,
			fmt.Sprintf("tool %q execution timed out after %s", p.Name, s.toolTimeout))
	}
}

// dumpStacksOnTimeout writes a full goroutine stack dump to the log when a
// tools/call times out, so the exact blocking frame is recoverable from pod
// logs alone (no pprof endpoint, no SIGQUIT crash). Throttled to at most once
// per toolTimeout window so a burst of hung calls can't flood the log.
func (s *Server) dumpStacksOnTimeout(tool string) {
	now := time.Now().UnixNano()
	last := s.lastStackDump.Load()
	if last != 0 && time.Duration(now-last) < s.toolTimeout {
		return
	}
	if !s.lastStackDump.CompareAndSwap(last, now) {
		return // another timeout won the race; it owns this window's dump
	}
	buf := make([]byte, 1<<20) // 1 MiB cap; runtime.Stack truncates to fit
	n := runtime.Stack(buf, true)
	s.logger.Warn("mcp tools/call timeout: goroutine dump",
		"tool", tool, "stacks", string(buf[:n]))
}

// initializeResult builds the MCP initialize result, echoing the client's
// requested protocolVersion when present.
func (s *Server) initializeResult(params json.RawMessage) map[string]any {
	protocol := DefaultProtocolVersion
	if len(params) > 0 {
		var p struct {
			ProtocolVersion string `json:"protocolVersion"`
		}
		if err := json.Unmarshal(params, &p); err == nil && p.ProtocolVersion != "" {
			protocol = p.ProtocolVersion
		}
	}
	return map[string]any{
		"protocolVersion": protocol,
		// Phase 0 advertises the tools capability; the list is empty until
		// #1531. listChanged stays false until a phase wires change
		// notifications.
		"capabilities": map[string]any{
			"tools": map[string]any{"listChanged": false},
			// Phase 6 (#1536): concept resources (with live subscribe) + DSL prompts.
			"resources": map[string]any{"subscribe": true, "listChanged": false},
			"prompts":   map[string]any{"listChanged": false},
		},
		"serverInfo": map[string]any{
			"name":       s.name,
			"title":      "MemQL",
			"version":    s.version,
			"websiteUrl": "https://memql.io",
			// Branded connector icon (MCP Implementation.icons). Clients such
			// as Claude render this instead of a placeholder. Embedded SVG as a
			// data: URI so there's no separate static endpoint to route/secure.
			"icons": []map[string]any{
				{"src": serverIconDataURI, "mimeType": "image/svg+xml", "sizes": []string{"any"}},
			},
		},
	}
}

// logRequest emits one structured line per dispatched request. For tools/call
// it adds the tool name. Arguments/values are NEVER logged (only the tool name
// and outcome) so caller data is not leaked into logs (#1594). The outcome is
// "error" when the JSON-RPC response carries an error envelope OR (for
// tools/call) when the tool result is flagged isError.
func (s *Server) logRequest(req *rpcRequest, resp *rpcResponse, dur time.Duration) {
	if s.logger == nil {
		return
	}
	outcome := "ok"
	var errMsg string
	if resp != nil && resp.Error != nil {
		outcome = "error"
		errMsg = resp.Error.Message
	} else if req.Method == "tools/call" && resp != nil && resultIsError(resp.Result) {
		outcome = "error"
	}
	attrs := []any{
		"method", req.Method,
		"acting_user", s.cfg.ActingUser,
		"acting_role", s.cfg.ActingRole,
		"request_id", string(bytes.TrimSpace(req.ID)),
		"duration_ms", dur.Milliseconds(),
		"outcome", outcome,
	}
	if req.Method == "tools/call" {
		attrs = append(attrs, "tool", toolNameFromParams(req.Params))
	}
	if errMsg != "" {
		attrs = append(attrs, "error", errMsg)
	}
	s.logger.Info("mcp request", attrs...)
}

// toolNameFromParams pulls just the tool name out of a tools/call params blob
// for logging, ignoring the arguments.
func toolNameFromParams(params json.RawMessage) string {
	if len(params) == 0 {
		return ""
	}
	var p struct {
		Name string `json:"name"`
	}
	_ = json.Unmarshal(params, &p)
	return p.Name
}

// resultIsError reports whether a tools/call result map is flagged isError per
// the MCP convention (tool-level failures are reported in-band, not as
// JSON-RPC errors).
func resultIsError(result any) bool {
	m, ok := result.(map[string]any)
	if !ok {
		return false
	}
	isErr, _ := m["isError"].(bool)
	return isErr
}

func successResponse(id json.RawMessage, result any) *rpcResponse {
	return &rpcResponse{JSONRPC: "2.0", ID: normalizeID(id), Result: result}
}

func errorResponse(id json.RawMessage, code int, msg string) *rpcResponse {
	return &rpcResponse{JSONRPC: "2.0", ID: normalizeID(id), Error: &rpcError{Code: code, Message: msg}}
}

// normalizeID returns a JSON null when no id was supplied, so the response
// always carries the required "id" field.
func normalizeID(id json.RawMessage) json.RawMessage {
	if len(bytes.TrimSpace(id)) == 0 {
		return json.RawMessage("null")
	}
	return id
}
