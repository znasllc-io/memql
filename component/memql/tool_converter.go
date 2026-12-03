package memql

import (
	"encoding/json"
	"fmt"
	languageParser "github.com/znasllc-io/memql/component/language/parser"
	"strings"

	"github.com/znasllc-io/memql/component/language/ast"
)

// toolDeclToTool translates the langparser-produced *ast.ToolDecl
// into the *Tool the registry stores. Mirrors what the legacy
// parseToolMemQL produced: a JSON-Schema input descriptor compiled
// from the field list, a ToolHandler dispatched by handler-type,
// and a ToolAnnotations block when any of destructive /
// requiresConfirmation / executionTime / rateLimit was declared.
//
// Returns ([]*Tool, error) -- always exactly one entry today --
// to match the legacy parseToolMemQL signature LoadUnifiedTools'
// baseloader.LoadMany pipeline already wires through.
func toolDeclToTool(decl *ast.ToolDecl, origin string) ([]*Tool, error) {
	if decl == nil {
		return nil, fmt.Errorf("tool declaration is nil")
	}

	properties := make(map[string]any, len(decl.Fields))
	var required []string
	var autoInjected []string

	for _, f := range decl.Fields {
		prop := map[string]any{}

		switch strings.ToLower(f.Type) {
		case "string":
			prop["type"] = "string"
		case "number", "float":
			prop["type"] = "number"
		case "integer", "int":
			prop["type"] = "integer"
		case "bool", "boolean":
			prop["type"] = "boolean"
		case "object":
			prop["type"] = "object"
		case "array":
			prop["type"] = "array"
			// OpenAI's function-tool schema requires array properties
			// to specify "items". A DSL tool field can't declare an
			// item type, so emit a permissive empty schema ({}) rather
			// than forcing {"type":"object"}. The old object default
			// made every scalar-array tool uncallable -- e.g.
			// notesCreate.tags (a list of string tags) rejected its
			// strings with `items/type: expected object, but got
			// string` (#1606). An empty items schema accepts scalars
			// and objects alike.
			prop["items"] = map[string]any{}
		default:
			// Unknown type -- REFUSED (memql#3625). This used to fall back
			// to "string", justified as forward-compat: a typo or a
			// future-only type slipped through permissively instead of
			// breaking the loader.
			//
			// The fallback is removed rather than downgraded to a warning,
			// because it does not degrade toward "unconstrained" -- it
			// degrades toward CONFIDENTLY WRONG, in three places at once:
			// the LLM is told the field is a string, coerceSchemaDefault
			// switches on the EMITTED type and so coerces the @default to a
			// string, and the value then arrives at a `@required integer`
			// handler argument as "10". One transposed letter (`interger`)
			// produced all three, silently.
			//
			// Nor is there a forward-compat case left to serve: the type
			// vocabulary is closed and lives in this switch, so adding a
			// type means editing here anyway. An unknown type today can
			// only be a typo, and the permissive read of a typo is exactly
			// the memql#3605 archetype.
			return nil, fmt.Errorf("tool %q field %q: unknown type %q (supported: string, number, float, integer, int, bool, boolean, object, array) -- an unknown type used to be emitted as \"string\", which advertises the wrong contract to the model and coerces @default to the wrong Go type",
				decl.Name, f.Name, f.Type)
		}

		if f.Fields != nil {
			if f.Type != "object" {
				return nil, fmt.Errorf("tool %q field %q: only objects have nested properties", decl.Name, f.Name)
			}
			for _, child := range f.Fields {
				if child.AutoInjected {
					return nil, fmt.Errorf("tool %q: nested fields cannot be autoInjected", decl.Name)
				}
			}
			nested, err := toolDeclToTool(&ast.ToolDecl{Name: decl.Name + "." + f.Name, Fields: f.Fields}, origin)
			if err != nil {
				return nil, err
			}
			if err := json.Unmarshal(nested[0].InputSchema, &prop); err != nil {
				return nil, err
			}
		}

		if f.Description != "" {
			prop["description"] = f.Description
		}
		if len(f.EnumValues) > 0 {
			enumAny := make([]any, len(f.EnumValues))
			for i, v := range f.EnumValues {
				enumAny[i] = v
			}
			prop["enum"] = enumAny
		}
		// A default is a literal of the field's type, published with that
		// type (memql#5430): `"default": 10` on an integer field, never the
		// string "10", and never "twenty".
		if f.HasDefault || f.Default != "" {
			value, err := toolDefaultValue(decl.Name, f, prop["type"].(string))
			if err != nil {
				return nil, err
			}
			prop["default"] = value
		}

		properties[f.Name] = prop

		if f.Required {
			required = append(required, f.Name)
		}
		if f.AutoInjected {
			autoInjected = append(autoInjected, f.Name)
		}
	}

	schema := map[string]any{
		"type":                 "object",
		"additionalProperties": false,
		"properties":           properties,
	}
	if len(required) > 0 {
		schema["required"] = required
	}

	schemaJSON, err := json.Marshal(schema)
	if err != nil {
		return nil, fmt.Errorf("tool %q: marshal inputSchema: %w", decl.Name, err)
	}

	tool := &Tool{
		Name:               decl.Name,
		Description:        languageParser.EffectiveDescription(decl.DocComment, decl.Description),
		InputSchema:        json.RawMessage(schemaJSON),
		AutoInjectedFields: autoInjected,
		UTCPExposed:         decl.UTCPExposed,
		Origin:             origin,
	}
	if len(decl.AllowedRoles) > 0 {
		tool.AllowedRoles = append([]string(nil), decl.AllowedRoles...)
	}
	// The two gates that replace @allowedRoles (memql#5438): which AGENT is
	// calling, and the rank of the PERSON the call is for. Both are enforced
	// by toolCallRefusal / toolListed (tool_gate.go) and validated at load by
	// recordToolGateProblems.
	if len(decl.RequiresAgentRole) > 0 {
		tool.RequiresAgentRole = append([]string(nil), decl.RequiresAgentRole...)
	}
	tool.RequiresRank = strings.TrimSpace(decl.RequiresRank)
	if len(decl.Scopes) > 0 {
		tool.Scopes = append([]string(nil), decl.Scopes...)
	}

	// Handler. Match the legacy mapping of @handler args to
	// ToolHandler fields per handler type. The "delegate" handler
	// kind passes through with just a Type populated.
	if decl.HandlerType != "" {
		handler := &ToolHandler{Type: decl.HandlerType}
		switch decl.HandlerType {
		case "function":
			handler.FunctionName = decl.HandlerName
		case "query":
			handler.Query = decl.HandlerName
			// Parsed ONCE, here: a handler that is not a handler -- the
			// retired `$args.` placeholder included -- is a load refusal (a
			// baseloader Skip strict boot refuses), not a failure on the
			// first call a model makes (tool_handler_v1.go).
			plan, err := prepareToolQueryV1(handler.Query)
			if err != nil {
				return nil, fmt.Errorf("tool %q: @handler: %w", decl.Name, err)
			}
			handler.queryV1 = plan
		case "webhook":
			handler.URL = decl.HandlerURL
			// The url is an expression, parsed and checked here for the
			// same reason the query is.
			if strings.TrimSpace(handler.URL) != "" {
				url, err := prepareWebhookURL(handler.URL)
				if err != nil {
					return nil, fmt.Errorf("tool %q: @handler: %w", decl.Name, err)
				}
				handler.urlV1 = url
			}
			if decl.HandlerMethod != "" {
				handler.Method = decl.HandlerMethod
			} else {
				handler.Method = "POST"
			}
		}
		tool.Handler = handler
	}

	// Annotations. Materialise the block only when at least one
	// annotation actually fires; otherwise leave it nil so the JSON
	// representation stays clean (matches legacy behaviour).
	if decl.Destructive || decl.RequiresConfirmation || decl.ExecutionTime != "" || decl.RateLimitMaxCalls > 0 {
		ann := &ToolAnnotations{
			Destructive:          decl.Destructive,
			RequiresConfirmation: decl.RequiresConfirmation,
			ExecutionTime:        decl.ExecutionTime,
		}
		if decl.RateLimitMaxCalls > 0 {
			ann.RateLimit = &ToolRateLimit{
				MaxCalls:      decl.RateLimitMaxCalls,
				PeriodSeconds: decl.RateLimitPeriod,
			}
		}
		tool.Annotations = ann
	}

	return []*Tool{tool}, nil
}
