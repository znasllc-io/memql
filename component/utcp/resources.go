package utcp

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"time"
)

// ResourceEngine is the narrow engine surface the resources/prompts handlers
// need. *memql.MemQLEngine satisfies it; tests fake it. A nil engine yields an
// empty surface so the protocol head still answers.
type ResourceEngine interface {
	UTCPConceptResources() []map[string]any
	UTCPReadConceptResource(ctx context.Context, uri string) (string, error)
	UTCPSubscribeConceptResource(uri string, onUpdate func()) (func(), error)
	UTCPPromptDefinitions() []map[string]any
	UTCPGetPrompt(name string, args map[string]any) (string, error)
}

// asResourceEngine adapts the engine handle to ResourceEngine, returning nil
// when the handle does not provide the method set (the protocol-only tests).
func asResourceEngine(engine any) ResourceEngine {
	if engine == nil {
		return nil
	}
	if r, ok := engine.(ResourceEngine); ok {
		return r
	}
	return nil
}

func conceptResources(eng ResourceEngine) []map[string]any {
	if eng == nil {
		return []map[string]any{}
	}
	if r := eng.UTCPConceptResources(); r != nil {
		return r
	}
	return []map[string]any{}
}

func promptDefinitions(eng ResourceEngine) []map[string]any {
	if eng == nil {
		return []map[string]any{}
	}
	if p := eng.UTCPPromptDefinitions(); p != nil {
		return p
	}
	return []map[string]any{}
}

func resourceDefinitions() []map[string]any {
	def := func(name, desc string, fields map[string]any, required ...string) map[string]any {
		schema := map[string]any{"type": "object", "properties": fields, "additionalProperties": false}
		if len(required) > 0 {
			schema["required"] = required
		}
		return map[string]any{"name": name, "description": desc, "inputSchema": schema, "kind": "query"}
	}
	str := map[string]any{"type": "string"}
	return []map[string]any{
		def("list_concept_resources", "List published concept schemas.", map[string]any{}),
		def("read_concept_resource", "Read visible rows of a published concept.", map[string]any{"uri": str}, "uri"),
		def("wait_for_concept_change", "Wait for a change in the concept rows visible to you. An empty revision returns the current revision immediately.", map[string]any{"uri": str, "revision": str}, "uri"),
		def("list_prompts", "List published prompts.", map[string]any{}),
		def("render_prompt", "Render a published prompt with arguments.", map[string]any{"name": str, "arguments": map[string]any{"type": "object"}}, "name"),
	}
}
func (s *Server) resource(ctx context.Context, name string, args map[string]any) (any, bool, error) {
	eng := asResourceEngine(s.engine)
	if eng == nil {
		return nil, false, nil
	}
	switch name {
	case "list_concept_resources":
		return conceptResources(eng), true, nil
	case "list_prompts":
		return promptDefinitions(eng), true, nil
	case "wait_for_concept_change":
		uri, _ := args["uri"].(string)
		revision, _ := args["revision"].(string)
		value, err := waitForConceptChange(ctx, eng, uri, revision, s.toolTimeout/2)
		return value, true, err
	case "read_concept_resource":
		uri, _ := args["uri"].(string)
		if uri == "" {
			return nil, true, fmt.Errorf("uri is required")
		}
		text, err := eng.UTCPReadConceptResource(ctx, uri)
		if err != nil {
			return nil, true, err
		}
		return json.RawMessage(text), true, nil
	case "render_prompt":
		prompt, _ := args["name"].(string)
		if prompt == "" {
			return nil, true, fmt.Errorf("name is required")
		}
		values, _ := args["arguments"].(map[string]any)
		text, err := eng.UTCPGetPrompt(prompt, values)
		return text, true, err
	}
	return nil, false, nil
}

// Subscribe before reading so a write between discovery and the first wait
// cannot go missing. Only changes to this actor's visible rows wake the client.
func waitForConceptChange(ctx context.Context, eng ResourceEngine, uri, previous string, timeout time.Duration) (map[string]any, error) {
	if uri == "" {
		return nil, fmt.Errorf("uri is required")
	}
	updates := make(chan struct{}, 1)
	unsubscribe, err := eng.UTCPSubscribeConceptResource(uri, func() {
		select {
		case updates <- struct{}{}:
		default:
		}
	})
	if err != nil {
		return nil, err
	}
	defer unsubscribe()
	if timeout > 15*time.Second {
		timeout = 15 * time.Second
	}
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	for {
		view, err := eng.UTCPReadConceptResource(ctx, uri)
		if err != nil {
			return nil, err
		}
		sum := sha256.Sum256([]byte(view))
		current := hex.EncodeToString(sum[:])
		changed := previous != "" && previous != current
		result := map[string]any{"uri": uri, "revision": current, "changed": changed}
		if previous == "" || changed {
			return result, nil
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-timer.C:
			return result, nil
		case <-updates:
		}
	}
}
