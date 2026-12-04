package memql

// Phase 4 (#1534) @utcp promotion tests: the annotation parses onto a Function,
// and the engine reflects promoted query/mutation constructs into UTCP tool
// descriptors with a JSON-schema inputSchema. Pure -- no live DB.

import "testing"

// @utcp on a mutation flows through the compile path onto Function.UTCPPromoted
// (the bundle reuses the Phase-3 session author path, which compiles the
// mutation to an executable *Function).
func TestAtUtcpAnnotation_ParsedOntoFunction(t *testing.T) {
	const promotedMutation = `use utcpsess.concepts.{ utcpWidget }

@utcp
@description("Create a session widget (UTCP-promoted)")
mutation utcpWidget mutationCreatePromotedWidget {
  args {
    widgetId  string  @required
  }
  insert {
    id:    canonicalId(args.widgetId, "utcpWidget")
    label: "x"
  }
}`
	reg := NewAuthoredRuntimeRegistry()
	if _, err := AuthorSessionBundle(reg, "owner-1", sessionConceptSrc+"\n\n"+promotedMutation, "authoring/concepts.memql"); err != nil {
		t.Fatalf("author: %v", err)
	}
	c, ok := reg.Lookup("owner-1", "mutation", "mutationCreatePromotedWidget")
	if !ok {
		t.Fatal("mutation not registered")
	}
	fn, isFn := c.Compiled.(*Function)
	if !isFn || fn == nil {
		t.Fatalf("Compiled = %T, want *Function", c.Compiled)
	}
	if !fn.UTCPPromoted {
		t.Error("@utcp should set Function.UTCPPromoted")
	}
}

// A non-@utcp construct is NOT promoted.
func TestAtUtcpAnnotation_AbsentByDefault(t *testing.T) {
	reg := NewAuthoredRuntimeRegistry()
	if _, err := AuthorSessionBundle(reg, "owner-1", sessionConceptSrc+"\n\n"+sessionMutationSrc, "authoring/concepts.memql"); err != nil {
		t.Fatalf("author: %v", err)
	}
	c, _ := reg.Lookup("owner-1", "mutation", "mutationCreateUtcpWidget")
	if fn, ok := c.Compiled.(*Function); ok && fn.UTCPPromoted {
		t.Error("a construct without @utcp must not be promoted")
	}
}

// UTCPPromotedFunctionTools reflects only @utcp query/mutation, with a JSON-schema
// inputSchema; UTCPPromotedFunctionKind routes a promoted name to its kind.
func TestUTCPPromotedFunctionReflection(t *testing.T) {
	e := &MemQLEngine{functions: newFunctionRegistry()}
	// A promoted query with an args schema.
	promoted := &Function{
		Name: "promotedQuery", FunctionKind: "query", Enabled: true, UTCPPromoted: true,
		Description: "find things",
		ArgsSchema: &ArgsSchemaConfig{Fields: []*FunctionArgsField{
			{Name: "limit", Type: "number", Optional: true},
			{Name: "kind", Type: "string", Optional: false, Enum: []any{"a", "b"}},
		}},
	}
	plain := &Function{Name: "plainQuery", FunctionKind: "query", Enabled: true} // not promoted
	logicPromoted := &Function{Name: "promotedLogic", FunctionKind: "logic", Enabled: true, UTCPPromoted: true}
	for _, fn := range []*Function{promoted, plain, logicPromoted} {
		if err := e.functions.Upsert(fn); err != nil {
			t.Fatalf("seed %s: %v", fn.Name, err)
		}
	}

	tools := e.UTCPPromotedFunctionTools()
	if len(tools) != 1 {
		t.Fatalf("expected exactly 1 promoted tool (query only, not logic/plain), got %d: %+v", len(tools), tools)
	}
	tool := tools[0]
	if tool["name"] != "promotedQuery" || tool["description"] != "find things" {
		t.Errorf("unexpected tool descriptor: %+v", tool)
	}
	schema, _ := tool["inputSchema"].(map[string]any)
	props, _ := schema["properties"].(map[string]any)
	if _, ok := props["limit"]; !ok {
		t.Error("inputSchema missing 'limit' property")
	}
	required, _ := schema["required"].([]any)
	if len(required) != 1 || required[0] != "kind" {
		t.Errorf("required = %v, want [kind]", required)
	}
	if kindProp, _ := props["kind"].(map[string]any); kindProp["type"] != "string" {
		t.Errorf("kind property type = %v, want string", kindProp["type"])
	}

	// Kind routing: promoted query yes, logic no, plain no, unknown no.
	if k, ok := e.UTCPPromotedFunctionKind("promotedQuery"); !ok || k != "query" {
		t.Errorf("promotedQuery kind = %q,%v", k, ok)
	}
	if _, ok := e.UTCPPromotedFunctionKind("promotedLogic"); ok {
		t.Error("logic should not be a promoted UTCP function")
	}
	if _, ok := e.UTCPPromotedFunctionKind("plainQuery"); ok {
		t.Error("non-@utcp function should not route")
	}
	if _, ok := e.UTCPPromotedFunctionKind("nope"); ok {
		t.Error("unknown function should not route")
	}
}

func TestJSONSchemaType(t *testing.T) {
	cases := map[string]string{
		"string": "string", "number": "number", "int": "number", "integer": "number",
		"bool": "boolean", "boolean": "boolean", "object": "object", "array": "array",
		"any": "", "": "", "weird": "",
	}
	for in, want := range cases {
		if got := jsonSchemaType(in); got != want {
			t.Errorf("jsonSchemaType(%q) = %q, want %q", in, got, want)
		}
	}
}

// A @disabled @utcp function must drop out of the ADVERTISED surface entirely
// (memql#2647): the lifecycle annotation hides it from functions() and from
// function-backed tool registration (function_tools.go), and the promote path
// must be equally honest -- not advertise a tool the #2605 execution gate will
// refuse at call time. The enabled peer stays advertised.
func TestUTCPPromotedFunctionTools_DisabledDropped(t *testing.T) {
	e := &MemQLEngine{functions: newFunctionRegistry()}
	for _, fn := range []*Function{
		{Name: "disabledPromotedQuery", FunctionKind: "query", Enabled: false, UTCPPromoted: true},
		{Name: "enabledPromotedQuery", FunctionKind: "query", Enabled: true, UTCPPromoted: true},
		// Both routable kinds: the drop must not be query-scoped.
		{Name: "disabledPromotedMutation", FunctionKind: "mutation", Enabled: false, UTCPPromoted: true},
		{Name: "enabledPromotedMutation", FunctionKind: "mutation", Enabled: true, UTCPPromoted: true},
	} {
		if err := e.functions.Upsert(fn); err != nil {
			t.Fatalf("seed %s: %v", fn.Name, err)
		}
	}

	tools := e.UTCPPromotedFunctionTools()
	if len(tools) != 2 {
		t.Fatalf("expected exactly the 2 enabled peers advertised, got %d: %+v", len(tools), tools)
	}
	if tools[0]["name"] != "enabledPromotedMutation" || tools[1]["name"] != "enabledPromotedQuery" {
		t.Errorf("advertised tools = %v, %v; want enabledPromotedMutation, enabledPromotedQuery (sorted)", tools[0]["name"], tools[1]["name"])
	}

	// The ROUTER deliberately keeps routing the @disabled name: a direct
	// call of the no-longer-advertised tool must reach the #2605 execution
	// gate's 'function is disabled' refusal, not an unknown-tool error.
	if kind, ok := e.UTCPPromotedFunctionKind("disabledPromotedQuery"); !ok || kind != "query" {
		t.Errorf("UTCPPromotedFunctionKind(disabled) = (%q, %v), want (query, true): the router must keep routing @disabled names", kind, ok)
	}
}

func toolNames(tools []map[string]any) []string {
	out := make([]string, 0, len(tools))
	for _, t := range tools {
		name, _ := t["name"].(string)
		out = append(out, name)
	}
	return out
}

func TestUTCPDirectActionRequiresADeclaredMutation(t *testing.T) {
	body := "# Archive a label\nArchive a label on your account."
	fn := Function{FunctionKind: "mutation", MutationTemplate: &FunctionMutationTemplate{}, RequiresCapability: CapabilityRequirement{Verb: "execute", Resource: "app:test/labels"}}
	fn.DocComment = body + "\nDirect action: Archive"
	fn.Description = fn.DocComment
	if desc, action := utcpFunctionPresentation(&fn); desc != body || action != "Archive" {
		t.Fatalf("declared button: %q, %q", desc, action)
	}
	for _, tc := range []struct {
		name   string
		change func(*Function)
	}{
		{"query", func(f *Function) { f.FunctionKind = "query" }},
		{"internal", func(f *Function) { f.ServerOnly = true }},
		{"no capability", func(f *Function) { f.RequiresCapability = CapabilityRequirement{} }},
		{"no template", func(f *Function) { f.MutationTemplate = nil }},
		{"external description", func(f *Function) { f.DocComment = "" }},
		{"prose", func(f *Function) {
			f.DocComment = body + " Use the direct action: Archive."
			f.Description = f.DocComment
		}},
		{"another paragraph", func(f *Function) { f.DocComment += "\nMore context"; f.Description = f.DocComment }},
		{"control character", func(f *Function) { f.DocComment += "\t"; f.DocComment += "now"; f.Description = f.DocComment }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			copy := fn
			tc.change(&copy)
			if _, action := utcpFunctionPresentation(&copy); action != "" {
				t.Fatalf("unexpected direct action %q", action)
			}
		})
	}
}
