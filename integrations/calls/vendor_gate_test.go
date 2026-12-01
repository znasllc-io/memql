package calls

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

// Owner ruling, 30 November 2026 (Callkey transcripts design, decision 6):
// Callkey never uses OpenAI or any other vendor for transcription. Speech is
// transcribed only on Callkey's own CPU by the media worker, and no code path
// sends call audio or transcript text to a vendor speech or model API, as a
// fallback or otherwise. The deny lists below are how that ruling is pinned
// to the build; removing an entry needs the owner, not a refactor.

const vendorRuling = "decision 6 of the transcripts design (owner, 30 November 2026): " +
	"calls never reach a vendor speech or model provider"

// vendorDeniedImports are import paths (matched as a path suffix after the
// module prefix) that reach a speech-to-text registry, a vendor client, the
// model router or the gRPC AI messages.
var vendorDeniedImports = []string{
	"integrations/stt",
	"integrations/openai",
	"integrations/openairealtime",
	"integrations/agent",
	"integrations/embedding",
	"core/airoute",
	"core/audio",
	"component/router",
	"component/grpc",
}

// vendorDeniedIdentifiers are engine entry points that run a model, render a
// prompt, call a tool or resolve a vision or embedding provider. Identifiers
// starting with vendorDeniedIdentifierPrefix are the AiTranscribe* messages.
var vendorDeniedIdentifiers = map[string]bool{
	"InvokeAI":                 true,
	"InvokeAIStructured":       true,
	"RenderPrompt":             true,
	"ExecuteToolByName":        true,
	"ToolDefinitionsForNames":  true,
	"ResolveVisionProvider":    true,
	"ResolveEmbeddingProvider": true,
}

const vendorDeniedIdentifierPrefix = "AiTranscribe"

// vendorAllowedExecutorPrefix and vendorAllowedExecutors are the only builtin
// executors dsl/calls may name. The retention one is the native transcript
// purge, which touches no vendor.
const vendorAllowedExecutorPrefix = "integration.calls."

var vendorAllowedExecutors = map[string]bool{
	"integration.retention.transcripts": true,
}

func TestCallsNeverReachAVendorSpeechOrModelProvider(t *testing.T) {
	var problems []string
	fail := func(file, item string) {
		problems = append(problems, fmt.Sprintf("%s: %s; violates %s", file, item, vendorRuling))
	}

	for _, dir := range []string{".", filepath.Join("..", "..", "component", "calls")} {
		files, err := filepath.Glob(filepath.Join(dir, "*.go"))
		if err != nil {
			t.Fatal(err)
		}
		if len(files) == 0 {
			t.Fatalf("no Go files under %s: the gate would pass on nothing", dir)
		}
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			tree, err := parser.ParseFile(token.NewFileSet(), f, nil, parser.SkipObjectResolution)
			if err != nil {
				t.Fatalf("parse %s: %v", f, err)
			}
			for _, imp := range tree.Imports {
				path := strings.Trim(imp.Path.Value, `"`)
				for _, denied := range vendorDeniedImports {
					if path == denied || strings.HasSuffix(path, "/"+denied) || strings.Contains(path, "/"+denied+"/") {
						fail(f, "imports "+path)
					}
				}
			}
			ast.Inspect(tree, func(n ast.Node) bool {
				id, ok := n.(*ast.Ident)
				if !ok {
					return true
				}
				if vendorDeniedIdentifiers[id.Name] || strings.HasPrefix(id.Name, vendorDeniedIdentifierPrefix) {
					fail(f, "uses identifier "+id.Name)
				}
				return true
			})
		}
	}

	dslDir := filepath.Join("..", "..", "dsl", "calls")
	dslFiles, err := filepath.Glob(filepath.Join(dslDir, "*.memql"))
	if err != nil {
		t.Fatal(err)
	}
	if len(dslFiles) == 0 {
		t.Fatalf("no DSL files under %s: the gate would pass on nothing", dslDir)
	}
	construct := regexp.MustCompile(`(?m)^\s*(prompt|tool)\s+\w+`)
	level := regexp.MustCompile(`@level\(`)
	executor := regexp.MustCompile(`@executor\("([^"]*)"\)`)
	for _, f := range dslFiles {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		src := string(raw)
		if m := construct.FindStringSubmatch(src); m != nil {
			fail(f, "declares a "+m[1]+" construct")
		}
		if level.MatchString(src) {
			fail(f, "carries @level( (a model call level)")
		}
		for _, m := range executor.FindAllStringSubmatch(src, -1) {
			if !strings.HasPrefix(m[1], vendorAllowedExecutorPrefix) && !vendorAllowedExecutors[m[1]] {
				fail(f, "builtin executor "+m[1]+" is outside integration.calls. and integration.retention.transcripts")
			}
		}
	}

	if len(problems) > 0 {
		t.Fatalf("calls reach a vendor or model provider:\n%s", strings.Join(problems, "\n"))
	}
}
