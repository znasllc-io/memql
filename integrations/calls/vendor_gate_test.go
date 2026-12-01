package calls

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/core/repowalk"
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
			// repowalk.SkipDir is the one repository skip list (memql#3678);
			// testdata is this gate's own addition, and SkipDir deliberately
			// leaves it walkable for other walkers.
			if repowalk.SkipDir(d.Name()) || d.Name() == "testdata" {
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

// dslConstruct is one top-level declaration found by the lexer.
type dslConstruct struct {
	kind, name, executor, file string
}

// dslConstructKinds are the declarations a Go string can name and have the
// engine run. A name that is a concept, shape or spec is not callable.
var dslConstructKinds = map[string]bool{
	"query": true, "mutation": true, "logic": true, "builtin": true,
	"prompt": true, "tool": true, "action": true, "automation": true,
}

// dslConstructsIn lexes one .memql source (the same approach as the calls
// DSL check) and returns its callable constructs. The name is the identifier
// before the body's opening brace; a builtin's executor is its @executor.
func dslConstructsIn(t *testing.T, file string, src []byte) []dslConstruct {
	t.Helper()
	tokens, err := langparser.NewLexer(string(src)).Tokenize()
	if err != nil {
		t.Fatalf("lex %s: %v", file, err)
	}
	var out []dslConstruct
	depth, executor := 0, ""
	for i, tok := range tokens {
		switch {
		case tok.Literal == "{":
			depth++
		case tok.Literal == "}":
			depth--
		case depth == 0 && tok.Type == langparser.TokenAt && i+3 < len(tokens) && tokens[i+1].Literal == "executor":
			executor = strings.Trim(tokens[i+3].Literal, `"`)
		case depth == 0 && dslConstructKinds[tok.Literal] && i+1 < len(tokens) && tokens[i+1].Type != langparser.TokenAt:
			for j := i + 1; j < len(tokens); j++ {
				if tokens[j].Literal == "{" {
					out = append(out, dslConstruct{kind: tok.Literal, name: tokens[j-1].Literal, executor: executor, file: file})
					break
				}
			}
			executor = ""
		}
	}
	return out
}

// nonAICallsExecutors are the executors besides integration.calls.* that the
// calls code names as a construct, each a non-AI integration. Adding one
// needs a reason and, because it widens what calls may reach, the owner.
var nonAICallsExecutors = map[string]string{
	"integration.retention.transcripts": "native transcript purge, no vendor (transcripts design section 6)",
}

// renderSite is one place a construct name is given to the engine.
type renderSite struct {
	pos  string
	expr ast.Expr
}

type renderHelper struct{ idx int }

// funcParams lists a function's parameter names in call order (the receiver
// is not a parameter).
func funcParams(fd *ast.FuncDecl) []string {
	var names []string
	for _, f := range fd.Type.Params.List {
		if len(f.Names) == 0 {
			names = append(names, "_")
		}
		for _, n := range f.Names {
			names = append(names, n.Name)
		}
	}
	return names
}

func calleeName(c *ast.CallExpr) string {
	switch f := c.Fun.(type) {
	case *ast.Ident:
		return f.Name
	case *ast.SelectorExpr:
		return f.Sel.Name
	}
	return ""
}

// resolveNames returns the string literals expr can hold, looking only inside
// fd: a literal, a string constant, a local variable whose every assignment
// resolves, a range variable over a literal slice, or a field of a range
// variable over a literal struct list. ok is false when anything else could
// reach the name.
func resolveNames(fd *ast.FuncDecl, expr ast.Expr, consts map[string]string, depth int) (names []string, ok bool) {
	if depth > 8 {
		return nil, false
	}
	litString := func(e ast.Expr) (string, bool) {
		switch a := e.(type) {
		case *ast.BasicLit:
			v, err := strconv.Unquote(a.Value)
			return v, a.Kind == token.STRING && err == nil
		case *ast.Ident:
			v, ok := consts[a.Name]
			return v, ok && v != ""
		}
		return "", false
	}
	if v, ok := litString(expr); ok {
		return []string{v}, true
	}
	// elements of a literal slice, resolved to strings through pick.
	listOf := func(e ast.Expr, pick func(ast.Expr) (ast.Expr, bool)) ([]string, bool) {
		cl, ok := e.(*ast.CompositeLit)
		if !ok || len(cl.Elts) == 0 {
			return nil, false
		}
		var out []string
		for _, el := range cl.Elts {
			pe, ok := pick(el)
			if !ok {
				return nil, false
			}
			v, ok := litString(pe)
			if !ok {
				return nil, false
			}
			out = append(out, v)
		}
		return out, true
	}
	var varName, field string
	switch a := expr.(type) {
	case *ast.Ident:
		varName = a.Name
	case *ast.SelectorExpr:
		x, ok := a.X.(*ast.Ident)
		if !ok {
			return nil, false
		}
		varName, field = x.Name, a.Sel.Name
	default:
		return nil, false
	}
	for _, p := range funcParams(fd) {
		if p == varName {
			return nil, false
		}
	}
	found, failed := false, false
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		switch st := n.(type) {
		case *ast.RangeStmt:
			if id, ok := st.Value.(*ast.Ident); !ok || id.Name != varName {
				return true
			}
			found = true
			cl, isLit := st.X.(*ast.CompositeLit)
			if !isLit {
				failed = true
				return true
			}
			pick := func(e ast.Expr) (ast.Expr, bool) { return e, field == "" }
			if field != "" {
				st2, isStruct := cl.Type.(*ast.ArrayType)
				if !isStruct {
					failed = true
					return true
				}
				stype, isStruct := st2.Elt.(*ast.StructType)
				if !isStruct {
					failed = true
					return true
				}
				pos := -1
				i := 0
				for _, f := range stype.Fields.List {
					for _, nm := range f.Names {
						if nm.Name == field {
							pos = i
						}
						i++
					}
				}
				pick = func(e ast.Expr) (ast.Expr, bool) {
					el, ok := e.(*ast.CompositeLit)
					if !ok || pos < 0 || pos >= len(el.Elts) {
						return nil, false
					}
					if kv, ok := el.Elts[pos].(*ast.KeyValueExpr); ok {
						return kv.Value, true
					}
					return el.Elts[pos], true
				}
			}
			vs, ok := listOf(cl, pick)
			if !ok {
				failed = true
			}
			names = append(names, vs...)
		case *ast.AssignStmt:
			if field != "" {
				return true
			}
			for i, lhs := range st.Lhs {
				if id, ok := lhs.(*ast.Ident); ok && id.Name == varName {
					found = true
					if len(st.Lhs) != len(st.Rhs) {
						failed = true
						continue
					}
					vs, ok := resolveNames(fd, st.Rhs[i], consts, depth+1)
					if !ok || st.Tok == token.ADD_ASSIGN {
						failed = true
					}
					names = append(names, vs...)
				}
			}
		case *ast.ValueSpec:
			if field != "" {
				return true
			}
			for i, nm := range st.Names {
				if nm.Name != varName {
					continue
				}
				found = true
				if len(st.Values) == 0 {
					continue // a zero value; later assignments are checked
				}
				if i >= len(st.Values) {
					failed = true
					continue
				}
				vs, ok := resolveNames(fd, st.Values[i], consts, depth+1)
				if !ok {
					failed = true
				}
				names = append(names, vs...)
			}
		}
		return true
	})
	return names, found && !failed && len(names) > 0
}

// TestCallsGoNamesNoModelConstruct closes the indirect path: the calls Go
// code renders DSL calls by name. A name is checked where it is USED as a
// construct name, not wherever the same word appears in a string ("agent" is
// also a seat kind). Positions: the first argument of RenderCall, and, for
// every function that passes one of its parameters on as that name (followed
// transitively, methods included, matched by name within the scanned
// packages), the argument at that parameter's position at each call site.
// The outermost name must be a string literal, a string constant, or a local
// variable or range element in the SAME function whose every assignment (or
// literal list) is such a literal; the analysis never leaves the enclosing
// function, so a name from a parameter of another package, a map, a field of
// something else or fmt.Sprintf is rejected so the gate can read it; each name must then be a query, a mutation, or a builtin on an
// allowed executor in the dsl/ tree. Names built at run time (fmt.Sprintf and
// the like) are rejected, not guessed at (decision 6).
func TestCallsGoNamesNoModelConstruct(t *testing.T) {
	byName := map[string][]dslConstruct{}
	count := 0
	root := filepath.Join("..", "..", "dsl")
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() || !strings.HasSuffix(path, ".memql") {
			return nil
		}
		raw, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		for _, c := range dslConstructsIn(t, path, raw) {
			byName[c.name] = append(byName[c.name], c)
			count++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if count < 100 {
		t.Fatalf("only %d constructs indexed under %s: the gate would pass on almost nothing", count, root)
	}

	fset := token.NewFileSet()
	var trees []*ast.File
	consts := map[string]string{}
	for _, goRoot := range []string{".", filepath.Join("..", "..", "component", "calls")} {
		for _, f := range goSourceFiles(t, goRoot) {
			tree, err := parser.ParseFile(fset, f, nil, parser.SkipObjectResolution)
			if err != nil {
				t.Fatalf("parse %s: %v", f, err)
			}
			trees = append(trees, tree)
			for _, decl := range tree.Decls {
				gd, ok := decl.(*ast.GenDecl)
				if !ok || gd.Tok != token.CONST {
					continue
				}
				for _, sp := range gd.Specs {
					vs := sp.(*ast.ValueSpec)
					for i, n := range vs.Names {
						if i < len(vs.Values) {
							if l, ok := vs.Values[i].(*ast.BasicLit); ok && l.Kind == token.STRING {
								if v, err := strconv.Unquote(l.Value); err == nil {
									consts[n.Name] = v
								}
							}
						}
					}
				}
			}
		}
	}

	// Fixpoint: helpers[name] is the parameter index carrying a construct name.
	helpers := map[string]renderHelper{}
	nameArg := func(c *ast.CallExpr) (ast.Expr, bool) {
		if calleeName(c) == "RenderCall" && len(c.Args) > 0 {
			return c.Args[0], true
		}
		if h, ok := helpers[calleeName(c)]; ok && h.idx < len(c.Args) {
			return c.Args[h.idx], true
		}
		return nil, false
	}
	for changed := true; changed; {
		changed = false
		for _, tree := range trees {
			for _, decl := range tree.Decls {
				fd, ok := decl.(*ast.FuncDecl)
				if !ok || fd.Body == nil {
					continue
				}
				params := funcParams(fd)
				ast.Inspect(fd.Body, func(n ast.Node) bool {
					c, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					arg, ok := nameArg(c)
					if !ok {
						return true
					}
					if id, ok := arg.(*ast.Ident); ok {
						for i, p := range params {
							if p == id.Name {
								if _, have := helpers[fd.Name.Name]; !have {
									helpers[fd.Name.Name] = renderHelper{idx: i}
									changed = true
								}
							}
						}
					}
					return true
				})
			}
		}
	}
	if _, ok := helpers["lifecyclePage"]; !ok && len(helpers) == 0 {
		t.Fatal("no render helpers found: the gate would pass on nothing")
	}

	allowed := func(c dslConstruct) bool {
		switch c.kind {
		case "query", "mutation":
			return true
		case "builtin":
			_, ok := nonAICallsExecutors[c.executor]
			return ok || strings.HasPrefix(c.executor, vendorAllowedExecutorPrefix)
		}
		return false
	}
	var problems []string
	sites := 0
	for _, tree := range trees {
		for _, decl := range tree.Decls {
			fd, ok := decl.(*ast.FuncDecl)
			if !ok || fd.Body == nil {
				continue
			}
			params := map[string]bool{}
			for _, p := range funcParams(fd) {
				params[p] = true
			}
			ast.Inspect(fd.Body, func(n ast.Node) bool {
				c, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				arg, ok := nameArg(c)
				if !ok {
					return true
				}
				pos := fset.Position(c.Pos()).String()
				if id, ok := arg.(*ast.Ident); ok && params[id.Name] {
					return true // passed through: checked where the helper is called
				}
				sites++
				resolved, literal := resolveNames(fd, arg, consts, 0)
				if !literal {
					problems = append(problems, fmt.Sprintf("%s: construct name in %s(...) must be a string literal, a constant, or a local resolved to literals in the same function, so the gate can check it; violates %s", pos, calleeName(c), vendorRuling))
					return true
				}
				for _, name := range resolved {
					found := byName[name]
					if len(found) == 0 {
						problems = append(problems, fmt.Sprintf("%s: %q names no construct under dsl/ (typo or removed); violates %s", pos, name, vendorRuling))
					}
					for _, k := range found {
						if allowed(k) {
							continue
						}
						problems = append(problems, fmt.Sprintf("%s: %q is a %s (executor %q, declared in %s); violates %s", pos, name, k.kind, k.executor, k.file, vendorRuling))
					}
				}
				return true
			})
		}
	}
	if sites == 0 {
		t.Fatal("no construct-name sites found: the gate would pass on nothing")
	}
	if len(problems) > 0 {
		t.Fatalf("calls Go code names a construct that may reach a model:\n%s", strings.Join(problems, "\n"))
	}
}
