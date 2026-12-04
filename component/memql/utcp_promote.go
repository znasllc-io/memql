package memql

// utcp_promote.go -- engine support for the @utcp promotion annotation (UTCP epic
// memql#1529 Phase 4 #1534). A query / mutation carrying @utcp is promoted into
// its own first-class UTCP tool; the UTCP protocol head reflects these and routes
// a call by name to the named-construct execution path. The automation half of
// @utcp lives on the automations Loader (the engine does not own automations),
// wired from the UTCP node's app bootstrap.

import (
	"context"
	"fmt"
	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/core/dslfs"
	"log/slog"
	"regexp"
	"sort"
	"strings"

	languageParser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql/baseloader"
)

// A declaration can opt a named mutation into an explicitly submitted form
// with a final "Direct action: ..." paragraph. Its existing capability and row
// checks still decide discovery and execution. Ordinary prose has no effect.
var directActionLabel = regexp.MustCompile(`^[\p{L}][\p{L}\p{M} -]{0,31}$`)

func utcpFunctionPresentation(fn *Function) (description, directAction string) {
	description = strings.TrimSpace(fn.Description)
	const marker = "\nDirect action: "
	before, after, found := strings.Cut(description, marker)
	if !found || !strings.HasPrefix(before, "# ") || !directActionLabel.MatchString(after) {
		return description, ""
	}
	// Only a declared, capability-gated mutation with a concrete write template
	// can expose the control. Descriptions on generic tools and generated scenes
	// cannot opt an operation in.
	if fn.FunctionKind != "mutation" || fn.MutationTemplate == nil || fn.ServerOnly ||
		!fn.RequiresCapability.complete() || strings.TrimSpace(fn.DocComment) != description {
		return strings.TrimSpace(before), ""
	}
	return strings.TrimSpace(before), strings.TrimSpace(after)
}

// UTCPVisibleFunctionTools discovers public named constructs at the person's
// current rank and capability grants. App capabilities are declared by the
// installed DSL, so enabling an app adds its surface to discovery automatically.
func (e *MemQLEngine) UTCPVisibleFunctionTools(ctx context.Context, selected ...string) []map[string]any {
	if e == nil || e.functions == nil {
		return nil
	}
	ctx = auth.ContextWithGrantMemo(contextWithAccountScopeMemo(contextWithRankScopeMemo(ctx, e), e))
	functions := e.functions.Snapshot()
	counts := map[string]int{}
	for _, fn := range functions {
		if fn != nil {
			counts[fn.Name]++
		}
	}
	tools := make([]map[string]any, 0)
	for _, fn := range functions {
		if fn == nil || !fn.Enabled || fn.ServerOnly {
			continue
		}
		qualified := QualifyConstruct(ConstructNamespaceForOrigin(fn.Origin), fn.Name)
		name := fn.Name
		if counts[name] > 1 {
			name = strings.ReplaceAll(strings.ReplaceAll(qualified, "/", "__"), ".", "__")
		}
		if len(selected) > 0 && selected[0] != name {
			continue
		}
		app := workCapabilityApp(fn)
		if path, ok := strings.CutPrefix(fn.RequiresCapability.Resource, "app:"); ok {
			app, _, _ = strings.Cut(path, "/")
		}
		if !fn.UTCPPromoted && app == "" {
			continue
		}
		if !e.workCapabilityAllowed(ctx, fn) {
			continue
		}
		if app != "" && app != workCapabilityApp(fn) {
			subject, ok := e.subjectFor(ctx)
			if !ok || !auth.CapableFor(ctx, subject, auth.VerbRead, "app:"+app) {
				continue
			}
		}
		if app == "" {
			app = dslfs.RootDomainFromFilePath(fn.Origin)
		}
		desc, directAction := utcpFunctionPresentation(fn)
		if desc == "" {
			desc = "Run " + fn.Name + "."
		}
		tool := map[string]any{"name": name, "description": desc, "inputSchema": FunctionInputJSONSchema(fn), "qualified": qualified, "app": app, "kind": fn.FunctionKind, "target": qualified}
		if directAction != "" {
			tool["directAction"] = directAction
		}
		tools = append(tools, tool)
	}
	sort.Slice(tools, func(i, j int) bool { return tools[i]["name"].(string) < tools[j]["name"].(string) })
	return tools
}

// AuthorizeUTCPData applies the same data-plane checks as a signed-in OS call.
func (e *MemQLEngine) AuthorizeUTCPData(ctx context.Context, call string) error {
	if e.OrganizationDataPlaneEnforced(ctx, call) {
		return nil
	}
	if !e.GlobalDataCapable(ctx, auth.VerbRead) {
		return fmt.Errorf("permission denied: data read access required")
	}
	if e.DataVerbFor(ctx, call) != auth.VerbRead && !e.GlobalDataCapable(ctx, auth.VerbCreate) && !e.PersonalDataPlaneEnforced(ctx, call) {
		return fmt.Errorf("permission denied: data write access required")
	}
	return nil
}

// UTCPPromotedFunctionTools returns UTCP tool descriptors (name / description /
// inputSchema) for every @utcp-promoted query + mutation in the function
// registry, sorted by name for deterministic listing. Logic functions are not
// promoted (they are an internal dispatch shape, not a model-facing surface).
func (e *MemQLEngine) UTCPPromotedFunctionTools() []map[string]any {
	fns := e.utcpPromotedFunctions()
	out := make([]map[string]any, 0, len(fns))
	for _, fn := range fns {
		desc, _ := utcpFunctionPresentation(fn)
		if desc == "" {
			desc = "Run the " + fn.FunctionKind + " " + fn.Name + "."
		}
		out = append(out, map[string]any{
			"name":        fn.Name,
			"description": desc,
			"inputSchema": FunctionInputJSONSchema(fn),
		})
	}
	return out
}

// UTCPPromotedFunctionKind reports the kind ("query" / "mutation") of a
// @utcp-promoted function by name, so the protocol head can route a first-class
// tool call to the named-construct executor. Non-promoted or unknown names
// return false.
func (e *MemQLEngine) UTCPPromotedFunctionKind(name string) (string, bool) {
	if e.functions == nil {
		return "", false
	}
	fn, err := e.functions.Get(name)
	if err != nil || fn == nil || !fn.UTCPPromoted {
		return "", false
	}
	if fn.FunctionKind == "query" || fn.FunctionKind == "mutation" {
		return fn.FunctionKind, true
	}
	return "", false
}

// utcpPromotedFunctions returns the @utcp-promoted query/mutation functions sorted
// by name.
func (e *MemQLEngine) utcpPromotedFunctions() []*Function {
	out := make([]*Function, 0)
	if e.functions == nil {
		return out
	}
	for _, fn := range e.functions.Snapshot() {
		if fn == nil || !fn.UTCPPromoted {
			continue
		}
		// @disabled drops the function from the ADVERTISED surface, matching
		// the Enabled check on the function-backed tool registration path
		// (function_tools.go) -- the #2605 execution gate already refuses it
		// at call time, and an advertised-but-refused tool is a dishonest
		// surface (memql#2647). The router (UTCPPromotedFunctionKind) keeps
		// routing the name so a direct call gets that refusal, not an
		// unknown-tool error.
		if !fn.Enabled {
			continue
		}
		// #2800: same reasoning, different gate. A @serverOnly construct is
		// refused for every client-originated call, and UTCP is a client
		// surface -- advertising it would be the same dishonest surface, and
		// worse here, since these constructs exist precisely because they
		// read across users. sdk/gen applies the identical skip for the typed
		// SDK.
		//
		// No construct carries both @serverOnly and @utcp today, and nothing
		// REJECTS the pair -- component/language/annotations/registry.go
		// permits both on a query/mutation and no loader refuses the
		// combination. So this skip keeps such a construct OFF the advertised
		// surface; it does not make one impossible. An earlier version of this
		// comment claimed "by construction", which was the same overclaiming
		// this issue exists to correct. The skip is pinned by
		// TestUTCPPromotionDropsServerOnlyConstructs.
		if fn.ServerOnly {
			continue
		}
		if fn.FunctionKind == "query" || fn.FunctionKind == "mutation" {
			out = append(out, fn)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// FunctionInputJSONSchema renders a function's args-block schema as a JSON-Schema
// object -- THE single source of truth for a function's UTCP input contract
// (memql#1713). Both the @utcp typed-wrapper surface (UTCPPromotedFunctionTools)
// and the describeFunction/help introspection payload render through this one
// function, so the two contracts can never diverge: there is exactly one
// renderer over fn.ArgsSchema. A function with no args block yields an empty
// object schema {"type":"object"}.
//
// Completeness: every constraint the args-block declares (type, enum, format,
// minimum/maximum, maxLength, pattern, array items, nested object
// properties+required, additionalProperties) is carried into the schema, so a
// connector consumer sees the full, correct contract rather than a bare type.
func FunctionInputJSONSchema(fn *Function) map[string]any {
	schema := map[string]any{"type": "object"}
	if fn == nil || len(workCapabilityFields(fn)) == 0 {
		return schema
	}
	props := make(map[string]any, len(workCapabilityFields(fn)))
	required := make([]any, 0)
	for _, f := range workCapabilityFields(fn) {
		if f == nil || f.Name == "" {
			continue
		}
		props[f.Name] = argsFieldToJSONSchema(f)
		if !f.Optional {
			required = append(required, f.Name)
		}
	}
	schema["properties"] = props
	if len(required) > 0 {
		schema["required"] = required
	}
	if fn.ArgsSchema != nil && fn.ArgsSchema.AdditionalProperties != nil {
		schema["additionalProperties"] = *fn.ArgsSchema.AdditionalProperties
	} else if fn.BuiltinArgs != nil && fn.BuiltinArgs.AdditionalProperties != nil {
		schema["additionalProperties"] = *fn.BuiltinArgs.AdditionalProperties
	}
	return schema
}

// argsFieldToJSONSchema maps one args field to a JSON-schema property. MemQL
// scalar type names map to JSON-schema types; every declared constraint
// (enum / format / numeric bounds / maxLength / pattern / array items / nested
// object fields) carries through so the rendered schema is complete.
func argsFieldToJSONSchema(f *FunctionArgsField) map[string]any {
	prop := map[string]any{}
	if f == nil {
		return prop
	}
	if f.Description != "" {
		prop["description"] = f.Description
	}
	jsType := jsonSchemaType(f.Type)
	if jsType != "" {
		prop["type"] = jsType
	}
	if len(f.Enum) > 0 {
		prop["enum"] = append([]any(nil), f.Enum...)
	}
	if f.Format != "" {
		prop["format"] = f.Format
	}
	if f.Minimum != nil {
		prop["minimum"] = *f.Minimum
	}
	if f.Maximum != nil {
		prop["maximum"] = *f.Maximum
	}
	if f.MaxLength > 0 {
		prop["maxLength"] = f.MaxLength
	}
	if f.Pattern != "" {
		prop["pattern"] = f.Pattern
	}
	if f.Items != nil {
		prop["items"] = argsFieldToJSONSchema(f.Items)
	}
	// Nested object fields project into properties + required, mirroring the
	// top-level rendering so a structured object arg advertises its full shape.
	if jsType == "object" && len(f.Nested) > 0 {
		nprops := make(map[string]any, len(f.Nested))
		nrequired := make([]any, 0)
		for _, nf := range f.Nested {
			if nf == nil || nf.Name == "" {
				continue
			}
			nprops[nf.Name] = argsFieldToJSONSchema(nf)
			if !nf.Optional {
				nrequired = append(nrequired, nf.Name)
			}
		}
		prop["properties"] = nprops
		if len(nrequired) > 0 {
			prop["required"] = nrequired
		}
		if f.AdditionalProperties != nil {
			prop["additionalProperties"] = *f.AdditionalProperties
		}
	}
	return prop
}

// jsonSchemaType maps a MemQL args type name to its JSON-schema type. "any" maps
// to "" (no type constraint -- any value is permitted).
func jsonSchemaType(t string) string {
	switch strings.ToLower(strings.TrimSpace(t)) {
	case "string":
		return "string"
	case "number", "int", "integer", "float":
		return "number"
	case "bool", "boolean":
		return "boolean"
	case "object":
		return "object"
	case "array":
		return "array"
	default: // "any" / unknown -> unconstrained
		return ""
	}
}

// DSLConstructSource returns the raw `.memql` source slice for a named
// construct (query / mutation / logic / automation) by scanning the
// embedded/override DSL tree: the first slice of that (kind, name) in any file.
// Returns false when no slice with that (kind, name) is found.
//
// It answers a TEXT, and a text is a copy: an automation compiled from it has
// no recorded origin and runs as its caller. A dry run of the tree's own
// automation is asked for by name instead (DryRunRequest), which is what the
// UTCP run_automation dry run does.
//
// Automations are NOT function-registry constructs, so ExtractFunctionSlices
// deliberately skips them (the function-parse pipeline has no automation case).
// They are sliced by the dedicated ExtractAutomationSlices instead, so a
// kind=="automation" lookup actually resolves -- the dry-run gap reported in
// memql#1663, where the kind was hardcoded to "automation" against an extractor
// that never emits automation slices. The lookup is now keyed on the ACTUAL
// construct kind the caller asks for.
func DSLConstructSource(logger *slog.Logger, kind, name string) (string, bool) {
	for _, raw := range baseloader.ReadAll(logger) {
		var slices []FunctionSlice
		if kind == string(languageParser.FunctionTypeAutomation) {
			slices = ExtractAutomationSlices(raw.Content)
		} else {
			slices = ExtractFunctionSlices(raw.Content)
		}
		for _, slice := range slices {
			if string(slice.Kind) == kind && slice.Name == name {
				return slice.Source, true
			}
		}
	}
	return "", false
}
