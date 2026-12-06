package parser

import (
	"fmt"
	"strconv"
	"strings"

	"github.com/znasllc-io/memql/component/language/annotations"
	"github.com/znasllc-io/memql/component/language/ast"
	"github.com/znasllc-io/memql/core/num"
)

// parseToolDecl parses a struct-form `tool NAME { ... }` declaration.
// The leading attribute set is supplied by parseDefinition; this
// method consumes the `tool` keyword onward and walks the body's
// typed-field list.
//
// Body grammar (one tool per file):
//
//	tool <name> {
//	  <fieldName> <type> @required @description("...") @default("...") @enum("a", "b") @autoInjected
//	  ...
//	}
//
// The leading attributes that carry a typed payload
// (@handler / @rateLimit / @description / @executionTime) are
// surfaced as named fields on ast.ToolDecl so the converter doesn't
// reparse them. Flag annotations (@enabled / @disabled /
// @destructive / @requiresConfirmation) collapse to bool fields the
// same way.
func (p *Parser) parseToolDecl(attrs []*ast.Attribute) (*ast.ToolDecl, error) {
	if !p.check(TokenIdentifier) || p.current.Literal != "tool" {
		return nil, newParseErrorf(&p.current, "expected 'tool' keyword, got %q", p.current.Literal)
	}
	p.advance()

	if !p.check(TokenIdentifier) {
		return nil, newParseErrorf(&p.current, "expected tool name after 'tool', got %q", p.current.Literal)
	}
	decl := &ast.ToolDecl{Name: p.current.Literal}
	p.advance()

	// Which annotations, forms and keyword keys a tool takes is the
	// registry's answer (memql#5359); a typo'd annotation or a mistyped
	// @handler / @rateLimit key is refused there before anything is read
	// (#990, memql#3625). The switch below keeps only what a legal value
	// MEANS.
	if err := p.checkAnnotations(annotations.Tool, fmt.Sprintf("tool %q", decl.Name), attrs); err != nil {
		return nil, err
	}
	for _, attr := range attrs {
		if attr == nil {
			continue
		}
		switch attr.Name {
		// @enabled was an accepted no-op here (lifecycle ruling, #2606) until
		// memql#5375 retired it: it read like a switch and flipped nothing.
		// It now falls through to the retired-ledger check below, which names
		// @disabled as what an author actually wants.
		case ast.AttrDisabled:
			decl.Disabled = true
		case "description":
			decl.Description = attrStringValue(attr)
		case "destructive":
			decl.Destructive = true
		case "requiresConfirmation":
			decl.RequiresConfirmation = true
		case "executionTime":
			decl.ExecutionTime = attrStringValue(attr)
		case "handler":
			// A mistyped kwarg used to be DROPPED, not refused (memql#3625).
			// The two shapes that produced were the memql#3605 archetype
			// exactly: `@handler(type="function", nmae="createTodo")` left the
			// function name empty, and `@handler(tipe="function",
			// name="createTodo")` dropped the ENTIRE handler -- decl.HandlerType
			// stayed "", so toolDeclToTool never built a ToolHandler and the
			// tool registered with no way to execute. Both then reached the LLM
			// as an advertised, callable tool. The registry's closed key set
			// refuses both now, above.
			decl.HandlerType = attrArgString(attr, "type")
			if decl.HandlerType == "" {
				return nil, newParseErrorf(&p.current, "tool %q: @handler requires a non-empty type=... argument (\"function\", \"query\", \"webhook\" or \"delegate\") -- a @handler whose type does not resolve is dropped whole, and the tool then registers with no way to execute", decl.Name)
			}
			if v := attrArgString(attr, "name"); v != "" {
				decl.HandlerName = v
			}
			if v := attrArgString(attr, "query"); v != "" {
				decl.HandlerName = v
			}
			if v := attrArgString(attr, "url"); v != "" {
				decl.HandlerURL = v
			}
			if v := attrArgString(attr, "method"); v != "" {
				decl.HandlerMethod = strings.ToUpper(v)
			}
		// @allowedRoles is DEPRECATED (memql#5438) and still enforced while
		// its window runs: it compared one role string that was the acting
		// agent's role in an agent loop and the person's cluster role over
		// UTCP, so one list mixed two axes. Its two halves are the two
		// annotations below. D17 had proposed @requiresRank + @requiresCapability
		// alone, which cannot name an agent kind: substituting rank for agent
		// role would let every specialist call the assistant-only tools. The
		// window itself -- the warning, the count, the refusal once it is
		// spent -- is component/language/deprecation's, and the parser's half
		// of it is parseAttributeArgs.
		case "allowedRoles":
			decl.AllowedRoles = attrStringListValue(attr)
		// @requiresAgentRole gates WHICH AGENT is calling: the acting agent's
		// v1:agents:agent.role. Which values are legal is that concept's own
		// enum, read by the engine's load (component/memql, tool_gate.go),
		// because the parser holds no concept.
		case "requiresAgentRole":
			decl.RequiresAgentRole = attrStringListValue(attr)
		// @requiresRank gates the PERSON the call is for, exactly as it does on
		// a query, a mutation and a logic; the engine validates the slug
		// against the role ladder at load.
		case "requiresRank":
			decl.RequiresRank = strings.TrimSpace(attrStringValue(attr))
		case "utcp":
			decl.UTCPExposed = true
		}
	}

	if err := p.expect(TokenBraceOpen); err != nil {
		return nil, err
	}

	for !p.check(TokenBraceClose) && !p.check(TokenEOF) {
		field, err := p.parseToolFieldDecl(decl.Name)
		if err != nil {
			return nil, err
		}
		decl.Fields = append(decl.Fields, *field)
	}

	if err := p.expect(TokenBraceClose); err != nil {
		return nil, err
	}
	return decl, nil
}

// parseToolFieldDecl reads one `name type @annotations` line inside
// a tool body. Returns a populated *ast.ToolFieldDecl. Trailing
// annotations stop at the next bare identifier (next field's name)
// or the body's closing brace.
func (p *Parser) parseToolFieldDecl(toolName string) (*ast.ToolFieldDecl, error) {
	return p.parseToolFieldDepth(toolName, 0)
}

func (p *Parser) parseToolFieldDepth(toolName string, depth int) (*ast.ToolFieldDecl, error) {
	if depth > 8 {
		return nil, newParseErrorf(&p.current, "tool %q: object nesting exceeds 8", toolName)
	}
	if !p.check(TokenIdentifier) {
		return nil, newParseErrorf(&p.current, "tool %q: expected field name, got %q", toolName, p.current.Literal)
	}
	field := &ast.ToolFieldDecl{Name: p.current.Literal}
	p.advance()

	if !p.check(TokenIdentifier) {
		return nil, newParseErrorf(&p.current, "tool %q field %q: expected type, got %q", toolName, field.Name, p.current.Literal)
	}
	field.Type = p.current.Literal
	p.advance()

	// First-class enum type + required sigil (#2618): the type form
	// lands exactly where @enum's values land (field.EnumValues).
	if field.Type == "enum" && p.check(TokenParenOpen) {
		values, err := p.parseParenStringList("tool " + toolName + " field " + field.Name)
		if err != nil {
			return nil, err
		}
		field.Type = "string"
		field.EnumValues = values
	}
	if p.check(TokenBang) {
		p.advance()
		field.Required = true
	}

	// Trailing annotations. Anything the ToolField receiver does not take
	// used to fall off the end of the switch below and be discarded
	// (memql#3625): `@enums("a", "b")` was the measured case -- the constraint
	// the author wrote never reached the JSON schema, so the LLM was told the
	// field was an unconstrained string and nothing complained. The registry
	// refuses it now, before anything is read.
	var attrs []*ast.Attribute
	for p.check(TokenAt) {
		attr, err := p.parseAttribute()
		if err != nil {
			return nil, err
		}
		if attr != nil {
			attrs = append(attrs, attr)
		}
	}
	if err := p.checkAnnotations(annotations.ToolField, fmt.Sprintf("tool %q field %q", toolName, field.Name), attrs); err != nil {
		return nil, err
	}
	for _, attr := range attrs {
		switch attr.Name {
		case "required":
			field.Required = true
		case "autoInjected":
			field.AutoInjected = true
		case "description":
			field.Description = attrStringValue(attr)
		case "default":
			// The registry admits one string here, so what a default MEANS --
			// a literal of the field's type -- is the loader's to check
			// (memql#5430): the type vocabulary is its.
			field.Default = attrStringValue(attr)
			field.HasDefault = true
		case "enum":
			field.EnumValues = attrEnumValues(attr)
		}
	}

	if p.check(TokenBraceOpen) {
		if field.Type != "object" {
			return nil, newParseErrorf(&p.current, "tool %q field %q: only object fields may declare properties", toolName, field.Name)
		}
		p.advance()
		field.Fields = []ast.ToolFieldDecl{}
		seen := map[string]bool{}
		for !p.check(TokenBraceClose) && !p.check(TokenEOF) {
			child, err := p.parseToolFieldDepth(toolName+"."+field.Name, depth+1)
			if err != nil {
				return nil, err
			}
			if child.AutoInjected {
				return nil, newParseErrorf(&p.current, "tool %q: nested fields cannot be autoInjected", toolName)
			}
			if seen[child.Name] {
				return nil, newParseErrorf(&p.current, "tool %q: duplicate object field %q", toolName, child.Name)
			}
			seen[child.Name] = true
			field.Fields = append(field.Fields, *child)
		}
		if err := p.expect(TokenBraceClose); err != nil {
			return nil, err
		}
	}
	return field, nil
}

// attrArgString fetches a named argument from an annotation's
// argument map, returning "" when the argument is absent or not a
// string. Used for `@handler(type="query", query="...")` /
// `@rateLimit(maxCalls=10, periodSeconds=60)` shapes.
func attrArgString(attr *ast.Attribute, name string) string {
	if attr == nil || len(attr.Args) == 0 {
		return ""
	}
	v, ok := attr.Args[name]
	if !ok || v == nil {
		return ""
	}
	switch s := v.(type) {
	case string:
		return s
	case int:
		return strconv.Itoa(s)
	case int64:
		return strconv.FormatInt(s, 10)
	case float64:
		// Integer-valued floats render without decimal noise.
		//
		// narrowing: GUARDED -- num.WholeInt64 IS the guard, replacing
		// `s == float64(int64(s))`, whose result is undefined for an s outside
		// int64 (memql#4779). A whole float too large for an int64 renders
		// through the float branch, which is the honest answer for it.
		if whole, ok := num.WholeInt64(s); ok {
			return strconv.FormatInt(whole, 10)
		}
		return strconv.FormatFloat(s, 'f', -1, 64)
	}
	return ""
}

// attrStringListValue extracts an ordered string list from a
// leading-attribute argument set. Handles all three storage shapes
// the parser produces for positional string arguments:
//   - []string (multi-value path in parsePositionalAttrs)
//   - []any   (in-body @enum path that goes through parseValue)
//   - string  (single-value form, e.g. @allowedRoles("assistant"))
//
// Returns nil when the annotation has no value.
func attrStringListValue(attr *ast.Attribute) []string {
	if attr == nil || attr.Value == nil {
		return nil
	}
	switch v := attr.Value.(type) {
	case []string:
		return append([]string(nil), v...)
	case []any:
		out := make([]string, 0, len(v))
		for _, item := range v {
			if s, ok := item.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case string:
		if v == "" {
			return nil
		}
		return []string{v}
	}
	return nil
}

// attrEnumValues extracts the ordered string list from an
// `@enum("a", "b", "c")` annotation. Returns nil when the annotation
// is absent or has no values.
//
// The shared parser stores `@enum(a, b)` arguments in attr.Args as a
// map with bare-identifier keys set to true. For tool field enums the
// values are quoted strings stored on attr.Value as a []any.
func attrEnumValues(attr *ast.Attribute) []string {
	if attr == nil {
		return nil
	}
	// parseAttribute stores multiple comma-separated strings as
	// []string -- the missing case here silently dropped every
	// multi-value tool @enum from UTCP inputSchemas until the #2618
	// equivalence probe caught the constraint reappearing when the
	// codemod switched those fields to the enum TYPE.
	if vs, ok := attr.Value.([]string); ok {
		return vs
	}
	if vs, ok := attr.Value.([]any); ok {
		out := make([]string, 0, len(vs))
		for _, v := range vs {
			if s, ok := v.(string); ok {
				out = append(out, s)
			}
		}
		return out
	}
	if s, ok := attr.Value.(string); ok && s != "" {
		return []string{s}
	}
	return nil
}
