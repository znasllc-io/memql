// Package utcp publishes the engine's authorized tools as a UTCP HTTP manual.
package utcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/santhosh-tekuri/jsonschema/v5"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/common"
)

const ComponentName = common.ComponentName("utcpServer")
const DefaultProtocolVersion = "1.1.0"

type Server struct {
	logger        *slog.Logger
	name, version string
	engine        any
	cfg           Config
	session       *memql.AuthoredRuntimeRegistry
	autoRunner    AutomationRunner
	appRecorder   AppSessionRecorder
	toolTimeout   time.Duration
}

func (s *Server) SetAutomationRunner(r AutomationRunner) { s.autoRunner = r }

// SetAppSessionRecorder injects the recorder an app session's tool calls are
// written through (epic memql#5396). Wired before the server starts serving.
func (s *Server) SetAppSessionRecorder(r AppSessionRecorder) { s.appRecorder = r }

// NewServer constructs an UTCP protocol head. name/version populate the
// UTCP serverInfo block; engine is the in-process engine handle (may be nil in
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

func (s *Server) withActorEnvelope(ctx context.Context) context.Context {
	user := strings.TrimSpace(s.cfg.ActingUser)
	if user == "" {
		return ctx
	}
	if ac, ok := auth.AccessFromContext(ctx); ok && ac != nil && strings.TrimSpace(ac.UserId) != "" {
		return ctx
	}
	return auth.ContextWithAccess(ctx, &auth.AccessContext{
		UserId:    user,
		Role:      auth.Role(strings.TrimSpace(s.cfg.ActingRole)),
		WorkScope: s.cfg.ActingWorkScope,
	})
}

// definitions resolves the same catalog used to authorize direct calls. A delegated
// credential gets only its current, server-recorded contract.
func (s *Server) definitions(ctx context.Context, selected ...string) ([]map[string]any, error) {
	ctx = s.withActorEnvelope(ctx)
	eng := asEngine(s.engine)
	if s.cfg.AppSessionId != "" {
		return delegatedUTCPTools(ctx, eng, s.cfg.AppSessionId)
	}
	tools := listUTCPTools(ctx, eng, s.cfg.ActingRole, s.cfg.Tier, "", selected...)
	if lib, ok := s.engine.(artifactCollectionEngine); ok && (len(selected) == 0 || selected[0] == artifactPageTool) && lib.PersonalAppCapable(ctx, "files") {
		tools = append([]map[string]any{artifactPageDefinition(lib.OrganizationCapable(ctx, "", auth.VerbRead, "app:pipelines"))}, tools...)
	}
	if s.autoRunner != nil {
		tools = append(tools, s.autoRunner.PromotedAutomationTools()...)
	}
	if asResourceEngine(s.engine) != nil {
		tools = append(tools, resourceDefinitions()...)
	}
	return tools, nil
}

// A declaration can supply its display title as the leading Markdown heading
// in its documentation. Only that heading becomes the human label. The
// executable name, call template and authorization continue to use the ID.
func toolPresentation(d map[string]any, name string) (string, string) {
	label, _ := d["label"].(string)
	description, _ := d["description"].(string)
	first, rest, _ := strings.Cut(strings.TrimSpace(description), "\n")
	if heading, ok := strings.CutPrefix(first, "# "); ok {
		if label == "" {
			label = strings.TrimSpace(heading)
		}
		description = strings.TrimSpace(rest)
	}
	if label == "" {
		label = name
	}
	return label, description
}

// Manual publishes the current actor's native HTTP call templates.
func (s *Server) Manual(ctx context.Context, base string) (map[string]any, error) {
	ctx = s.withSessionAccount(s.withActorEnvelope(ctx))
	defs, err := s.definitions(ctx)
	if err != nil {
		return nil, err
	}
	tools := make([]map[string]any, 0, len(defs))
	seen := map[string]bool{}
	for _, d := range defs {
		name, _ := d["name"].(string)
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		schema := d["inputSchema"]
		if schema == nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		app, _ := d["app"].(string)
		kind, _ := d["kind"].(string)
		qualified, _ := d["qualified"].(string)
		if qualified == "" {
			qualified = name
		}
		if app == "" {
			app = "memql"
		}
		if kind == "" {
			kind = "builtin"
		}
		outputs := d["outputSchema"]
		if outputs == nil {
			outputs = map[string]any{}
		}
		tags := []string{"app:" + app, "kind:" + kind}
		if collection, ok := d["collection"].(string); ok {
			tags = append(tags, "collection:"+collection)
		}
		label, description := toolPresentation(d, name)
		metadata := map[string]any{"app": app, "kind": kind, "qualified": qualified, "label": label}
		if action, ok := d["directAction"].(string); ok && action != "" && kind == "mutation" && d["target"] == qualified && s.cfg.AppSessionId == "" {
			metadata["directAction"] = action
		}
		tools = append(tools, map[string]any{
			"name": name, "description": description,
			"inputs":             map[string]any{"type": "object", "properties": map[string]any{"request": schema}, "required": []string{"request"}, "additionalProperties": false},
			"outputs":            outputs,
			"tags":               tags,
			"x_memql":            metadata,
			"tool_call_template": map[string]any{"call_template_type": "http", "url": base + UTCPPath + "/tools/" + url.PathEscape(name), "http_method": "POST", "content_type": "application/json", "body_field": "request", "auth": map[string]any{"auth_type": "api_key", "api_key": "Bearer ${MEMQL_TOKEN}", "var_name": "Authorization", "location": "header"}},
		})
	}
	sort.Slice(tools, func(i, j int) bool { return tools[i]["name"].(string) < tools[j]["name"].(string) })
	return map[string]any{"utcp_version": DefaultProtocolVersion, "manual_version": "1.0.0", "tools": tools}, nil
}

type callError struct {
	Status  int
	Message string
}

func (e *callError) Error() string { return e.Message }

// Call dispatches one advertised tool under the current actor and deadline.
func (s *Server) Call(ctx context.Context, name string, args map[string]any) (value any, err error) {
	started := time.Now()
	defer func() {
		outcome := "ok"
		if err != nil {
			outcome = "error"
		}
		s.logger.Info("utcp tool call", "tool", name, "acting_user", s.cfg.ActingUser, "acting_role", s.cfg.ActingRole, "duration_ms", time.Since(started).Milliseconds(), "outcome", outcome)
	}()
	ctx = s.withSessionAccount(s.withActorEnvelope(ctx))
	ctx, cancel := context.WithTimeout(ctx, s.toolTimeout)
	defer cancel()
	defs, err := s.definitions(ctx, name)
	if err != nil {
		return nil, &callError{http.StatusForbidden, err.Error()}
	}
	var definition map[string]any
	for _, d := range defs {
		if d["name"] == name {
			definition = d
			break
		}
	}
	if definition == nil {
		return nil, &callError{http.StatusNotFound, fmt.Sprintf("tool %q is not available to this caller", name)}
	}
	if args == nil {
		args = map[string]any{}
	}
	if schema := definition["inputSchema"]; schema != nil {
		encoded, err := json.Marshal(schema)
		if err != nil {
			return nil, &callError{http.StatusInternalServerError, "invalid tool schema"}
		}
		c := jsonschema.NewCompiler()
		c.LoadURL = func(string) (io.ReadCloser, error) {
			return nil, errors.New("external schema references are unsupported")
		}
		const address = "memql://utcp/arguments.json"
		if err = c.AddResource(address, bytes.NewReader(encoded)); err != nil {
			return nil, &callError{http.StatusInternalServerError, "invalid tool schema"}
		}
		valid, err := c.Compile(address)
		if err != nil {
			return nil, &callError{http.StatusInternalServerError, "invalid tool schema"}
		}
		if err = valid.Validate(args); err != nil {
			return nil, &callError{http.StatusBadRequest, "arguments do not match the tool input schema: " + err.Error()}
		}
	}
	ctx = withUTCPSession(ctx, s.cfg.ActingUser, s.session)
	ctx = withUTCPAutomationRunner(ctx, s.autoRunner)
	ctx = withUTCPAppSessionRecorder(ctx, s.appRecorder)
	type response struct {
		value any
		err   error
	}
	done := make(chan response, 1)
	go func() {
		if s.cfg.AppSessionId == "" {
			if result, handled, err := s.resource(ctx, name, args); handled {
				done <- response{result, err}
				return
			}
		}
		if name == artifactPageTool && definition["collection"] == "artifacts" && s.cfg.AppSessionId == "" {
			page, err := s.engine.(artifactCollectionEngine).ReadArtifactCollection(ctx, args)
			if errors.Is(err, memql.ErrArtifactCollectionAccess) {
				err = &callError{http.StatusForbidden, err.Error()}
			}
			done <- response{page, err}
			return
		}
		if src, ok := definition["target"].(string); ok && s.cfg.AppSessionId == "" {
			callCtx := memql.WithStrictUnknownArgs(memql.WithUTCPToolExecution(memql.WithUTCPHumanCaller(ctx, s.cfg.ActingRole)))
			result := runNamedConstructDirect(callCtx, asEngine(s.engine), definition["kind"].(string), src, args)
			value, err := nativeResult(result)
			done <- response{value, err}
			return
		}
		result := callUTCPTool(ctx, asEngine(s.engine), s.cfg.ActingRole, s.cfg.Tier, s.cfg.AppSessionId, name, args)
		value, err := nativeResult(result)
		done <- response{value, err}
	}()
	select {
	case r := <-done:
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, &callError{http.StatusGatewayTimeout, "tool execution timed out"}
		}
		return r.value, r.err
	case <-ctx.Done():
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, &callError{http.StatusGatewayTimeout, "tool execution timed out"}
		}
		return nil, ctx.Err()
	}
}

// A native caller receives the underlying value, including images and mixed
// media. The engine's structured observation stays intact for work recording.
func nativeResult(result map[string]any) (any, error) {
	if failed, _ := result["isError"].(bool); failed {
		return nil, errors.New(toolResultText(result, true))
	}
	var blocks []map[string]any
	switch v := result["content"].(type) {
	case []map[string]any:
		blocks = v
	case []any:
		for _, entry := range v {
			block, ok := entry.(map[string]any)
			if !ok {
				return nil, errors.New("invalid tool result")
			}
			blocks = append(blocks, block)
		}
	}
	if len(blocks) == 1 && blocks[0]["type"] == "text" {
		text, _ := blocks[0]["text"].(string)
		if json.Valid([]byte(text)) {
			return json.RawMessage(text), nil
		}
		return text, nil
	}
	return blocks, nil
}
