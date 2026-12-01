package calls

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	langparser "github.com/znasllc-io/memql/component/language/parser"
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

// goSourceFiles walks root (subpackages included, so integrations/calls/providers
// and any future subpackage are scanned) and returns every non-test Go file,
// skipping testdata. An empty walk fails: a gate that scanned nothing is not
// evidence of anything.
func goSourceFiles(t *testing.T, root string) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		if strings.HasSuffix(path, ".go") && !strings.HasSuffix(path, "_test.go") {
			files = append(files, path)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatalf("no Go files under %s: the gate would pass on nothing", root)
	}
	return files
}

func TestCallsNeverReachAVendorSpeechOrModelProvider(t *testing.T) {
	var problems []string
	fail := func(file, item string) {
		problems = append(problems, fmt.Sprintf("%s: %s; violates %s", file, item, vendorRuling))
	}

	for _, root := range []string{".", filepath.Join("..", "..", "component", "calls")} {
		for _, f := range goSourceFiles(t, root) {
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

	// The DSL is read through the engine's own lexer, not a text pattern, so a
	// comment, an annotation before the keyword or odd spacing can neither hide
	// nor fake an item. (The full file parser needs the loader's struct-form
	// rewrite, which a test of this size must not reimplement.) A construct
	// keyword at brace depth 0 starts a declaration; `@` then a name is an
	// annotation.
	dslDir := filepath.Join("..", "..", "dsl", "calls")
	dslFiles, err := filepath.Glob(filepath.Join(dslDir, "*.memql"))
	if err != nil {
		t.Fatal(err)
	}
	if len(dslFiles) == 0 {
		t.Fatalf("no DSL files under %s: the gate would pass on nothing", dslDir)
	}
	for _, f := range dslFiles {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		tokens, err := langparser.NewLexer(string(raw)).Tokenize()
		if err != nil {
			t.Fatalf("lex %s: %v", f, err)
		}
		depth := 0
		for i, tok := range tokens {
			switch {
			case tok.Literal == "{":
				depth++
			case tok.Literal == "}":
				depth--
			case depth == 0 && (tok.Literal == "prompt" || tok.Literal == "tool") && i+1 < len(tokens) && tokens[i+1].Type != langparser.TokenAt:
				fail(f, "declares a "+tok.Literal+" construct")
			case tok.Type == langparser.TokenAt && i+1 < len(tokens) && tokens[i+1].Literal == "level":
				fail(f, "carries @level (a model call level)")
			case tok.Type == langparser.TokenAt && i+3 < len(tokens) && tokens[i+1].Literal == "executor":
				exec := strings.Trim(tokens[i+3].Literal, `"`)
				if !strings.HasPrefix(exec, vendorAllowedExecutorPrefix) && !vendorAllowedExecutors[exec] {
					fail(f, "builtin executor "+exec+" is outside integration.calls. and integration.retention.transcripts")
				}
			}
		}
	}

	if len(problems) > 0 {
		t.Fatalf("calls reach a vendor or model provider:\n%s", strings.Join(problems, "\n"))
	}
}
