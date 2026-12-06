package memql

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
	"sync"

	"github.com/znasllc-io/memql/component/language/ast"
	"github.com/znasllc-io/memql/core/baseregistry"
)

var (
	// toolNamePattern enforces camelCase naming for tools.
	// Must start with lowercase letter, followed by letters/digits.
	toolNamePattern = regexp.MustCompile(`^[a-z]+[A-Za-z0-9]*$`)
)

// Tool represents an UTCP-compatible tool definition.
// Tools are callable functions that AI models can invoke to perform actions.
type Tool struct {
	// Name is the unique identifier (camelCase, e.g., "searchDocuments").
	Name string `json:"name"`

	// Description provides human-readable context for the tool.
	Description string `json:"description"`

	// InputSchema is the JSON Schema describing the tool's input parameters.
	InputSchema json.RawMessage `json:"inputSchema"`

	// Handler defines how the tool executes when called.
	Handler *ToolHandler `json:"handler,omitempty"`

	// Annotations provides hints about tool behavior.
	Annotations *ToolAnnotations `json:"annotations,omitempty"`

	// UTCPExposed, when true, opts this tool into the curated UTCP
	// connector surface (memql#1596). The UTCP node's tools/list reflects
	// only UTCPExposed tools once ANY tool carries the flag; with zero
	// tagged tools the full surface is reflected, so the annotation is
	// inert until the curated set is tagged.
	UTCPExposed bool `json:"utcpExposed,omitempty"`

	// Scopes the tool requires ("read" | "navigate" | "highlight" |
	// "create" | "update" | "delete" | "identity" | "billing"). The
	// caller's granted scope set must be a superset or the dispatcher
	// rejects the call. Middle layer of defense-in-depth between the
	// global deny-list and the per-tool confirmation UI.
	Scopes []string `json:"scopes,omitempty"`

	// AllowedRoles is the DEPRECATED @allowedRoles (memql#5438): one list
	// compared against ONE role string -- the acting agent's role in an
	// agent's tool loop, the person's cluster role over UTCP (see ToolCaller).
	// Empty = no restriction. It keeps that behaviour while its deprecation
	// window runs; RequiresAgentRole and RequiresRank are its two halves.
	AllowedRoles []string `json:"allowedRoles,omitempty"`

	// RequiresAgentRole is @requiresAgentRole: the acting agent's
	// v1:agents:agent.role must be one of these. A caller that is not an
	// agent (a person over UTCP) is refused and not listed. Empty = no
	// agent-kind restriction.
	RequiresAgentRole []string `json:"requiresAgentRole,omitempty"`

	// RequiresRank is @requiresRank on a tool: the PERSON the call is for --
	// the authenticated user over UTCP, the user an agent acts for -- must hold
	// this role or one ranked above it, resolved through the engine's role
	// ladder exactly as a query's floor is. Empty = no floor.
	RequiresRank string `json:"requiresRank,omitempty"`

	// AutoInjectedFields enumerates argument names marked
	// `@autoInjected` in the tool definition -- fields whose value
	// is stamped server-side at dispatch time (partitionId,
	// ownerUserId, agentId, etc.). The central validator in
	// si_tool_loop drops any LLM-supplied value for these fields
	// before the handler runs, and the server-side default (via
	// common.ToolDefaultsFromContext) is the only source of truth.
	// Closes the "LLM forges ownerUserId" attack surface
	// (memql#107).
	AutoInjectedFields []string `json:"autoInjectedFields,omitempty"`

	// Origin tracks where this tool was loaded from (file path).
	Origin string `json:"-"`
}

// ToolHandler defines the execution behavior of a tool.
type ToolHandler struct {
	// Type specifies the handler type: "query", "webhook", or "function".
	Type string `json:"type"`

	// Query is the MemQL expression to execute (for type "query").
	Query string `json:"query,omitempty"`

	// Shape is an optional output shaping template (for type "query").
	Shape map[string]any `json:"shape,omitempty"`

	// Name is the function name to call (for type "function").
	FunctionName string `json:"name,omitempty"`

	// URL is the webhook endpoint (for type "webhook"): an edition-2026
	// expression rendering the address over the tool's args, a fixed address
	// being a quoted string (tool_handler_v1.go, webhookURL).
	URL string `json:"url,omitempty"`

	// Method is the HTTP method (for type "webhook", defaults to POST).
	Method string `json:"method,omitempty"`

	// Headers are HTTP headers to send (for type "webhook").
	Headers map[string]string `json:"headers,omitempty"`

	// Body is the request body template (for type "webhook"): a map whose
	// string leaves are edition-2026 expressions over the tool's args
	// (tool_handler_v1.go, webhookBody). Built in Go only -- a `.memql`
	// @handler declares no body.
	Body map[string]any `json:"body,omitempty"`

	// queryV1 is Query parsed as an edition-2026 handler, set when the tool
	// loads from `.memql` (toolDeclToTool); nil for a tool built in Go, whose
	// handler is parsed on each call instead (tool_handler_v1.go). Immutable
	// once set, so clone shares it.
	queryV1 *toolQueryV1

	// urlV1 is URL parsed, set when a webhook tool loads from `.memql`; nil
	// for one built in Go, whose url is parsed on each call. Immutable once
	// set, so clone shares it.
	urlV1 ast.ExpressionNode
}

// ToolAnnotations provides hints about tool behavior for AI models.
type ToolAnnotations struct {
	// Destructive indicates if the tool modifies data.
	Destructive bool `json:"destructive,omitempty"`

	// RequiresConfirmation indicates if user confirmation is needed.
	RequiresConfirmation bool `json:"requiresConfirmation,omitempty"`

	// ExecutionTime hints at how long the tool takes: "fast", "medium", "slow".
	ExecutionTime string `json:"executionTime,omitempty"`

	// RateLimit provides rate limiting hints.
	RateLimit *ToolRateLimit `json:"rateLimit,omitempty"`
}

// ToolRateLimit defines rate limiting hints for a tool.
type ToolRateLimit struct {
	// MaxCalls is the maximum number of calls allowed in the period.
	MaxCalls int `json:"maxCalls,omitempty"`

	// PeriodSeconds is the rate limit period in seconds.
	PeriodSeconds int `json:"periodSeconds,omitempty"`
}

// ToolCallResult represents the result of executing a tool.
type ToolCallResult struct {
	// Content is the result content returned by the tool.
	Content []ToolResultContent `json:"content"`

	// IsError indicates if the result represents an error.
	IsError bool `json:"isError,omitempty"`
}

// ToolResultContent represents a single piece of content in a tool result.
type ToolResultContent struct {
	// Type is the content type: "text", "image", "resource".
	Type string `json:"type"`

	// Text is the text content (for type "text").
	Text string `json:"text,omitempty"`

	// MimeType is the MIME type (for type "image" or "resource").
	MimeType string `json:"mimeType,omitempty"`

	// Data is base64-encoded binary data (for type "image").
	Data string `json:"data,omitempty"`

	// URI is a resource URI (for type "resource").
	URI string `json:"uri,omitempty"`
}

// clone creates a deep copy of the Tool.
func (t *Tool) clone() *Tool {
	if t == nil {
		return nil
	}

	cloned := &Tool{
		Name:        t.Name,
		Description: t.Description,
		UTCPExposed:  t.UTCPExposed,
		Origin:      t.Origin,
	}

	if t.InputSchema != nil {
		cloned.InputSchema = make(json.RawMessage, len(t.InputSchema))
		copy(cloned.InputSchema, t.InputSchema)
	}

	if t.Handler != nil {
		cloned.Handler = t.Handler.clone()
	}

	if t.Annotations != nil {
		cloned.Annotations = t.Annotations.clone()
	}

	if len(t.Scopes) > 0 {
		cloned.Scopes = append([]string(nil), t.Scopes...)
	}
	if len(t.AllowedRoles) > 0 {
		cloned.AllowedRoles = append([]string(nil), t.AllowedRoles...)
	}
	if len(t.RequiresAgentRole) > 0 {
		cloned.RequiresAgentRole = append([]string(nil), t.RequiresAgentRole...)
	}
	cloned.RequiresRank = t.RequiresRank
	if len(t.AutoInjectedFields) > 0 {
		cloned.AutoInjectedFields = append([]string(nil), t.AutoInjectedFields...)
	}

	return cloned
}

// IsAllowedForRole reports whether this tool may be called by an agent
// with the given role. Empty role string is treated as "specialist"
// (matches the Agent.role default). An empty AllowedRoles list means
// the tool has no role restriction.
func (t *Tool) IsAllowedForRole(role string) bool {
	if t == nil {
		return false
	}
	if len(t.AllowedRoles) == 0 {
		return true
	}
	effective := role
	if effective == "" {
		effective = "specialist"
	}
	for _, allowed := range t.AllowedRoles {
		if allowed == effective {
			return true
		}
	}
	return false
}

// clone creates a deep copy of the ToolHandler.
func (h *ToolHandler) clone() *ToolHandler {
	if h == nil {
		return nil
	}

	cloned := &ToolHandler{
		Type:         h.Type,
		Query:        h.Query,
		FunctionName: h.FunctionName,
		URL:          h.URL,
		Method:       h.Method,
		// The parsed handler and url are immutable, so the clone shares
		// them; leaving them out would silently re-parse a registry clone
		// on every call.
		queryV1: h.queryV1,
		urlV1:   h.urlV1,
	}

	if h.Shape != nil {
		cloned.Shape = cloneMapStringAny(h.Shape)
	}

	if h.Headers != nil {
		cloned.Headers = make(map[string]string, len(h.Headers))
		for k, v := range h.Headers {
			cloned.Headers[k] = v
		}
	}

	if h.Body != nil {
		cloned.Body = cloneMapStringAny(h.Body)
	}

	return cloned
}

// clone creates a deep copy of the ToolAnnotations.
func (a *ToolAnnotations) clone() *ToolAnnotations {
	if a == nil {
		return nil
	}

	cloned := &ToolAnnotations{
		Destructive:          a.Destructive,
		RequiresConfirmation: a.RequiresConfirmation,
		ExecutionTime:        a.ExecutionTime,
	}

	if a.RateLimit != nil {
		cloned.RateLimit = &ToolRateLimit{
			MaxCalls:      a.RateLimit.MaxCalls,
			PeriodSeconds: a.RateLimit.PeriodSeconds,
		}
	}

	return cloned
}

// cloneMapStringAny creates a deep copy of a map[string]any.
func cloneMapStringAny(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}

	cloned := make(map[string]any, len(m))
	for k, v := range m {
		switch val := v.(type) {
		case map[string]any:
			cloned[k] = cloneMapStringAny(val)
		case []any:
			cloned[k] = cloneSliceAny(val)
		default:
			cloned[k] = v
		}
	}
	return cloned
}

// cloneSliceAny creates a deep copy of a []any.
func cloneSliceAny(s []any) []any {
	if s == nil {
		return nil
	}

	cloned := make([]any, len(s))
	for i, v := range s {
		switch val := v.(type) {
		case map[string]any:
			cloned[i] = cloneMapStringAny(val)
		case []any:
			cloned[i] = cloneSliceAny(val)
		default:
			cloned[i] = v
		}
	}
	return cloned
}

// ToolRegistry stores globally registered tools, plus the names the unified
// loader skipped as @disabled. A disabled name stays OCCUPIED: the registry
// has a second writer (registerFunctionTools auto-generates a tool for every
// enabled, non-internal function unless the name is taken), and without the
// reservation a @disabled DSL tool would be resurrected from its backing
// function with @allowedRoles and @autoInjected stripped -- fail-open, the
// opposite of disabled (#2606).
type ToolRegistry struct {
	*baseregistry.Registry[Tool]

	disabledMu sync.RWMutex
	disabled   map[string]bool
}

// newToolRegistry creates a new empty ToolRegistry.
func newToolRegistry() *ToolRegistry {
	return &ToolRegistry{
		Registry: baseregistry.New[Tool]("tool",
			func(t *Tool) *Tool { return t.clone() },
			validateToolName),
		disabled: make(map[string]bool),
	}
}

// MarkDisabled records a tool name skipped as @disabled at load, keeping the
// name occupied for every later registration pass and observable to
// operators (disabled, not deleted).
func (r *ToolRegistry) MarkDisabled(name string) {
	name = strings.TrimSpace(name)
	if name == "" {
		return
	}
	r.disabledMu.Lock()
	r.disabled[name] = true
	r.disabledMu.Unlock()
}

// IsDisabled reports whether the name was skipped as @disabled at load.
func (r *ToolRegistry) IsDisabled(name string) bool {
	r.disabledMu.RLock()
	defer r.disabledMu.RUnlock()
	return r.disabled[strings.TrimSpace(name)]
}

// Upsert inserts or replaces a tool registration. Used by the
// unified loader (Pass 2) so it can register tools from the new
// tree on top of legacy registrations without erroring on
// duplicates.
func (r *ToolRegistry) Upsert(tool *Tool) error {
	if tool == nil {
		return fmt.Errorf("tool is nil")
	}
	return r.Registry.Upsert(QualifyConstruct(ConstructNamespaceForOrigin(tool.Origin), tool.Name), tool)
}

// add inserts a tool into the registry. Errors when the name is
// already taken.
func (r *ToolRegistry) add(tool *Tool) error {
	if tool == nil {
		return fmt.Errorf("tool is nil")
	}
	return r.Registry.Add(QualifyConstruct(ConstructNamespaceForOrigin(tool.Origin), tool.Name), tool)
}

// validateToolName ensures a tool name follows the camelCase convention.
func validateToolName(name string) error {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return fmt.Errorf("tool name is required")
	}
	if !toolNamePattern.MatchString(trimmed) {
		return fmt.Errorf("tool name %q must be camelCase (letters/digits, starting lowercase)", name)
	}
	return nil
}

// ValidateTool performs comprehensive validation of a tool definition.
func ValidateTool(tool *Tool) error {
	if tool == nil {
		return fmt.Errorf("tool is nil")
	}

	if err := validateToolName(tool.Name); err != nil {
		return err
	}

	if strings.TrimSpace(tool.Description) == "" {
		return fmt.Errorf("tool %q: description is required", tool.Name)
	}

	if len(tool.InputSchema) == 0 {
		return fmt.Errorf("tool %q: inputSchema is required", tool.Name)
	}

	// Validate inputSchema is valid JSON
	var schema map[string]any
	if err := json.Unmarshal(tool.InputSchema, &schema); err != nil {
		return fmt.Errorf("tool %q: inputSchema is not valid JSON: %w", tool.Name, err)
	}

	// A tool needs SOMETHING to execute (memql#3625). There is no longer an
	// exception: @clientExecution put a tool's body in the connected browser
	// and reached it over the client-tool relay, which went with the
	// conversational product (epic memql#4988).
	//
	// Without this, a tool declaring no handler at all registered fine and
	// was advertised to the model, which then received
	// `Tool %q has no handler defined` as its RESULT -- see the
	// IsError:true fix at the same call site.
	if tool.Handler == nil {
		return fmt.Errorf("tool %q: a handler is required (@handler(type=...)) -- a tool without one has no way to execute, but is still advertised to the model", tool.Name)
	}

	return validateToolHandler(tool.Name, tool.Handler)
}

// validateToolHandler validates a tool handler configuration.
func validateToolHandler(toolName string, handler *ToolHandler) error {
	if handler == nil {
		return nil
	}

	handlerType := strings.TrimSpace(strings.ToLower(handler.Type))
	switch handlerType {
	case "query":
		if strings.TrimSpace(handler.Query) == "" {
			return fmt.Errorf("tool %q: handler type 'query' requires a query", toolName)
		}
	case "function":
		if strings.TrimSpace(handler.FunctionName) == "" {
			return fmt.Errorf("tool %q: handler type 'function' requires a function name", toolName)
		}
	case "webhook":
		if strings.TrimSpace(handler.URL) == "" {
			return fmt.Errorf("tool %q: handler type 'webhook' requires a URL", toolName)
		}
	case "delegate":
		// "delegate" handlers take no additional config -- they
		// invoke delegate_takeover.go, which requires the caller to
		// pass a targetAgentId in args. args are validated by the
		// tool's inputSchema at call time.
	case "":
		return fmt.Errorf("tool %q: handler type is required", toolName)
	default:
		return fmt.Errorf("tool %q: unknown handler type %q", toolName, handler.Type)
	}

	return nil
}
