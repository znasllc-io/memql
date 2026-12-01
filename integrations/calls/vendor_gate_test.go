package calls

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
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
//
// # The rules
//
// Each rule is a function that answers problems, run on the real tree by
// TestCallsNeverReachAVendorSpeechOrModelProvider and TestCallsGoNamesNoModelConstruct,
// and on a fixture each by TestCallsNeverReachAVendorRulesCatchTheirFixtures, which
// proves every rule refuses what it is there for (ruling 155: a gate an ordinary future
// change slips past is no gate). The Go rules read integrations/calls, its subpackages
// and component/calls; the DSL rules read dsl/calls.
//
//  1. goImportProblems: no import that reaches a speech or model provider, and no
//     identifier that runs a model, a prompt or a tool.
//  2. goIntegrationProblems (I1 of the final engine review): another integration is looked
//     up by name only through a name on vendorAllowedIntegrations, written as a literal or a
//     constant, and no capability list, capability handler or integration registry is
//     reached. A lookup by any other name would hand over that integration's capabilities,
//     speech-to-text's or an agent's among them, without a denied import or identifier.
//  3. goStatementProblems (I1): every statement handed to the engine is "query "+x or
//     "mutation "+x, x rendered by RenderCall in the same function (or passed down from a
//     caller who rendered it), or a raw equality filter on one concept. A statement written
//     by hand could call any builtin, prompt or logic, and rule 4 reads only RenderCall's
//     names.
//  4. goConstructNameProblems: every construct name RenderCall is handed is a query, a
//     mutation or a builtin on an allowed executor.
//  5. dslDeclarationProblems: dsl/calls declares only the construct kinds on
//     dslAllowedDeclarations, carries no @level, and names no builtin executor outside
//     vendorAllowedExecutors.
//  6. dslBodyProblems (I1): every construct a dsl/calls body calls, and every construct a
//     dsl/calls file imports, is a query, a mutation, a builtin on an allowed executor or a
//     logic declared in dsl/calls (whose body this rule reads too); never a prompt, a tool,
//     an agent, an action, an automation or a capability. Rule 5 sees declarations; a body
//     composing builtin calls is where a model call would be added.
//
// NOT CHECKED (known limitations, recorded at G1 and at the final review): a helper is
// matched by its bare function name and its first matching parameter; a method value or a
// function variable that is not Execute, IntegrationByName or a Handler is not followed;
// a capability list read as a method value (x.Capabilities without a call) reads like a
// field; and code outside the scanned packages that the calls code hands the engine to
// (integrations/siteaccess) is that package's to check.

const vendorRuling = "decision 6 of the transcripts design (owner, 30 November 2026): " +
	"calls never reach a vendor speech or model provider"

// vendorDeniedImports are import paths (matched as a path suffix after the module prefix),
// each with what it reaches.
var vendorDeniedImports = map[string]string{
	"integrations/stt":            "the speech-to-text registry and its vendor providers",
	"integrations/openai":         "OpenAI's speech-to-text client",
	"integrations/openairealtime": "OpenAI Realtime client secrets, for speech sent straight to OpenAI",
	"integrations/agent":          "the AI tool loop and chat replier",
	"integrations/embedding":      "vendor text embedding",
	"core/airoute":                "the model router's vocabulary, which every model call resolves through",
	"component/router":            "the model router",
	// Denied whole although most of the package is not a model call: it carries the
	// AiTranscribe and AiChat messages (the engine's speech-to-text and chat on the gRPC
	// stream), and the calls code has no use for the rest of it.
	"component/grpc": "the gRPC server, which carries the AiTranscribe and AiChat messages",
	// Denied whole for the same reason: it is the resampler between Polyphon's 16 kHz and
	// OpenAI's 24 kHz PCM, which nothing but a vendor speech path needs.
	"core/audio": "the OpenAI resampler (16 to 24 kHz PCM for OpenAI realtime speech)",
}

// vendorDeniedIdentifiers are engine entry points that run a model, render a
// prompt, call a tool, transcribe or speak, or resolve a vision or embedding provider.
// Identifiers starting with one of vendorDeniedIdentifierPrefixes are the AiTranscribe*
// messages and the engine's InvokeAI*, CallAI* and InvokeCapturedPrompt* families. They are
// named here, and not only kept out by the narrow Engine interface, because the engine is
// also handed over as `any` (plugin.go mailSenderFor), and an assertion to an interface
// carrying one of them would reach it with no denied import.
var vendorDeniedIdentifiers = map[string]bool{
	"InvokeAI":                 true,
	"InvokeAIStructured":       true,
	"RenderPrompt":             true,
	"ExecuteToolByName":        true,
	"ToolDefinitionsForNames":  true,
	"ResolveVisionProvider":    true,
	"ResolveEmbeddingProvider": true,
	"TranscribeAudio":          true,
	"SpeakAudio":               true,
	"RunAsk":                   true,
	"MCPGetPrompt":             true,
}

var vendorDeniedIdentifierPrefixes = []string{"AiTranscribe", "InvokeAI", "CallAI", "InvokeCapturedPrompt"}

// vendorAllowedExecutorPrefix and vendorAllowedExecutors are the only builtin executors the
// calls code and dsl/calls may name, each besides the calls integration's own a non-AI
// integration. Adding one needs a reason and, because it widens what calls may reach, the
// owner.
const vendorAllowedExecutorPrefix = "integration.calls."

var vendorAllowedExecutors = map[string]string{
	"integration.retention.transcripts": "the native transcript purge, which deletes rows and reaches no vendor (transcripts design section 6)",
}

func executorAllowed(exec string) bool {
	_, ok := vendorAllowedExecutors[exec]
	return ok || strings.HasPrefix(exec, vendorAllowedExecutorPrefix)
}

// vendorAllowedIntegrations are the only integrations the calls code may look up by name
// (IntegrationByName), each with why it reaches no speech or model provider. Adding one needs
// the owner, for vendorAllowedExecutors' reason.
var vendorAllowedIntegrations = map[string]string{
	"email": "the installation's own mail transport, which the transcripts' per-minute pass sends the copies people asked for through (plugin.go mailSenderFor); it sends mail and reaches no speech or model provider",
}

// vendorRefusedCalls are accessors no scanned code may call, each of which hands out another
// integration's capabilities to run (rule 2).
var vendorRefusedCalls = map[string]string{
	"Capabilities":      "an integration's capability list, each capability with the Handler that runs it",
	"Integrations":      "the engine's integration registry, which answers any capability's handler by its name",
	"RegisteredPlugins": "every registered plug-in factory, which builds any integration",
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

// scannedGoTrees parses every non-test Go file of the calls integration and of
// component/calls.
func scannedGoTrees(t *testing.T) (*token.FileSet, []*ast.File) {
	t.Helper()
	fset := token.NewFileSet()
	var trees []*ast.File
	for _, root := range []string{".", filepath.Join("..", "..", "component", "calls")} {
		for _, f := range goSourceFiles(t, root) {
			tree, err := parser.ParseFile(fset, f, nil, parser.SkipObjectResolution)
			if err != nil {
				t.Fatalf("parse %s: %v", f, err)
			}
			trees = append(trees, tree)
		}
	}
	return fset, trees
}

// goStringConsts is every package-level string constant of trees, by name.
func goStringConsts(trees []*ast.File) map[string]string {
	consts := map[string]string{}
	for _, tree := range trees {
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
	return consts
}

func vendorProblem(where, item string) string {
	return fmt.Sprintf("%s: %s; violates %s", where, item, vendorRuling)
}

// goImportProblems is rule 1: no denied import, and no denied identifier.
func goImportProblems(fset *token.FileSet, trees []*ast.File) []string {
	var problems []string
	for _, tree := range trees {
		f := fset.Position(tree.Pos()).Filename
		for _, imp := range tree.Imports {
			path := strings.Trim(imp.Path.Value, `"`)
			for denied, reason := range vendorDeniedImports {
				if path == denied || strings.HasSuffix(path, "/"+denied) || strings.Contains(path, "/"+denied+"/") {
					problems = append(problems, vendorProblem(f, "imports "+path+" ("+reason+")"))
				}
			}
		}
		ast.Inspect(tree, func(n ast.Node) bool {
			id, ok := n.(*ast.Ident)
			if !ok {
				return true
			}
			denied := vendorDeniedIdentifiers[id.Name]
			for _, prefix := range vendorDeniedIdentifierPrefixes {
				denied = denied || strings.HasPrefix(id.Name, prefix)
			}
			if denied {
				problems = append(problems, vendorProblem(f, "uses identifier "+id.Name))
			}
			return true
		})
	}
	return problems
}

// importNames is the name each import of tree is referred to by.
func importNames(tree *ast.File) map[string]string {
	out := map[string]string{}
	for _, imp := range tree.Imports {
		path := strings.Trim(imp.Path.Value, `"`)
		name := path[strings.LastIndex(path, "/")+1:]
		if imp.Name != nil {
			name = imp.Name.Name
		}
		out[name] = path
	}
	return out
}

// callFuns is every selector of tree that a call calls, so a selector outside it is a value.
func callFuns(tree *ast.File) map[*ast.SelectorExpr]bool {
	out := map[*ast.SelectorExpr]bool{}
	ast.Inspect(tree, func(n ast.Node) bool {
		if c, ok := n.(*ast.CallExpr); ok {
			if sel, ok := c.Fun.(*ast.SelectorExpr); ok {
				out[sel] = true
			}
		}
		return true
	})
	return out
}

// goIntegrationProblems is rule 2 (I1 of the final engine review).
//
// WHY A NAME POSITION. memql.MemQLEngine's IntegrationByName hands back any integration by
// name, and an integration's Capabilities()[i].Handler runs it: speech-to-text's transcribe,
// an agent's invoke. Neither needs a denied import or identifier, so the name is read where it
// is used: it must be a string literal, or a constant holding one, on
// vendorAllowedIntegrations. The lookup taken as a value would hide its name, so it is refused
// too. And whatever an allowed lookup returns, no capability list, capability handler or
// integration registry may be reached from here (vendorRefusedCalls; a Handler read off
// anything but a package, called or not).
func goIntegrationProblems(fset *token.FileSet, trees []*ast.File, consts map[string]string) []string {
	var problems []string
	for _, tree := range trees {
		imports := importNames(tree)
		funs := callFuns(tree)
		ast.Inspect(tree, func(n ast.Node) bool {
			switch x := n.(type) {
			case *ast.CallExpr:
				pos := fset.Position(x.Pos()).String()
				name := calleeName(x)
				if reason, refused := vendorRefusedCalls[name]; refused {
					problems = append(problems, vendorProblem(pos, "calls "+name+"() ("+reason+")"))
				}
				if name != "IntegrationByName" {
					return true
				}
				var arg string
				var resolved bool
				if len(x.Args) == 1 {
					switch a := x.Args[0].(type) {
					case *ast.BasicLit:
						v, err := strconv.Unquote(a.Value)
						arg, resolved = v, a.Kind == token.STRING && err == nil
					case *ast.Ident:
						arg, resolved = consts[a.Name]
					}
				}
				switch {
				case !resolved:
					problems = append(problems, vendorProblem(pos, "IntegrationByName(...) must name its integration with a string literal or a constant, so the gate can check it against vendorAllowedIntegrations"))
				case vendorAllowedIntegrations[arg] == "":
					problems = append(problems, vendorProblem(pos, fmt.Sprintf("IntegrationByName(%q) looks up an integration that is not on vendorAllowedIntegrations", arg)))
				}
			case *ast.SelectorExpr:
				pkg, isIdent := x.X.(*ast.Ident)
				onPackage := isIdent && imports[pkg.Name] != ""
				switch {
				case x.Sel.Name == "Handler" && !onPackage:
					problems = append(problems, vendorProblem(fset.Position(x.Pos()).String(), "reads .Handler, which runs a capability"))
				case x.Sel.Name == "IntegrationByName" && !funs[x]:
					problems = append(problems, vendorProblem(fset.Position(x.Pos()).String(), "takes IntegrationByName as a value, which hides the integration it looks up"))
				}
			}
			return true
		})
	}
	return problems
}

// statementHelper is a function that hands one of its parameters to the engine: idx is the
// parameter; rendered is true when the function puts "query " or "mutation " in front of it
// (a rendered call), false when the parameter is the whole statement.
type statementHelper struct {
	idx      int
	rendered bool
}

// rawFilterFormat and conceptIDPattern are the one statement besides a rendered call the
// calls code may hand the engine: a raw equality filter on one concept, every value quoted.
// It names no construct, so it reaches nothing but that concept's rows. Store.secretRowID
// finds a sealed secret's row this way (store.go); a filter of any other form is refused.
var (
	rawFilterFormat  = regexp.MustCompile(`^concept==%s(&&payload\.[A-Za-z][A-Za-z0-9_]*==%s)*$`)
	conceptIDPattern = regexp.MustCompile(`^v1:[a-z][A-Za-z0-9]*:[A-Za-z][A-Za-z0-9]*$`)
)

// paramIndex is the index of name among fd's parameters, or -1.
func paramIndex(fd *ast.FuncDecl, name string) int {
	for i, p := range funcParams(fd) {
		if p == name {
			return i
		}
	}
	return -1
}

// identParam is the parameter index e names when it is one of fd's parameters, or -1.
func identParam(fd *ast.FuncDecl, e ast.Expr) int {
	if id, ok := e.(*ast.Ident); ok {
		return paramIndex(fd, id.Name)
	}
	return -1
}

// queryPrefixed is x when e is "query "+x or "mutation "+x.
func queryPrefixed(e ast.Expr) (ast.Expr, bool) {
	b, ok := e.(*ast.BinaryExpr)
	if !ok || b.Op != token.ADD {
		return nil, false
	}
	lit, ok := b.X.(*ast.BasicLit)
	if !ok || lit.Kind != token.STRING {
		return nil, false
	}
	v, err := strconv.Unquote(lit.Value)
	if err != nil || v != "query " && v != "mutation " {
		return nil, false
	}
	return b.Y, true
}

// localAssignedOnly is whether every assignment of the local e names in fd has the value ok
// accepts (given the assignment's right-hand side and the variable's position on its left),
// and there is one. A range over it, or a function literal taking a parameter of its name, is
// a value nobody can vouch for.
func localAssignedOnly(fd *ast.FuncDecl, e ast.Expr, ok func(rhs []ast.Expr, i int) bool) bool {
	id, isIdent := e.(*ast.Ident)
	if !isIdent || paramIndex(fd, id.Name) >= 0 {
		return false
	}
	name := id.Name
	found, good := false, true
	ast.Inspect(fd.Body, func(n ast.Node) bool {
		switch st := n.(type) {
		case *ast.AssignStmt:
			for i, lhs := range st.Lhs {
				if l, isIdent := lhs.(*ast.Ident); isIdent && l.Name == name {
					found = true
					good = good && st.Tok != token.ADD_ASSIGN && ok(st.Rhs, i)
				}
			}
		case *ast.ValueSpec:
			for i, nm := range st.Names {
				if nm.Name == name && len(st.Values) > 0 {
					found = true
					good = good && ok(st.Values, i)
				}
			}
		case *ast.RangeStmt:
			for _, v := range []ast.Expr{st.Key, st.Value} {
				if l, isIdent := v.(*ast.Ident); isIdent && l.Name == name {
					found, good = true, false
				}
			}
		case *ast.FuncLit:
			for _, f := range st.Type.Params.List {
				for _, nm := range f.Names {
					if nm.Name == name {
						good = false
					}
				}
			}
		}
		return true
	})
	return found && good
}

// renderedLocal is whether e is a local of fd every assignment of which is the first result of
// a RenderCall call: `call, err := langparser.RenderCall(name, args)`.
func renderedLocal(fd *ast.FuncDecl, e ast.Expr) bool {
	return localAssignedOnly(fd, e, func(rhs []ast.Expr, i int) bool {
		c, isCall := rhs[0].(*ast.CallExpr)
		return i == 0 && len(rhs) == 1 && isCall && calleeName(c) == "RenderCall"
	})
}

// rawFilterLocal is whether e is a local of fd every assignment of which is a raw equality
// filter (rawFilterFormat): fmt.Sprintf of a literal format, its concept a string constant
// holding a concept id, and every other value langparser.QuoteString's.
func rawFilterLocal(fd *ast.FuncDecl, e ast.Expr, consts map[string]string) bool {
	return localAssignedOnly(fd, e, func(rhs []ast.Expr, i int) bool {
		if len(rhs) != 1 || i != 0 {
			return false
		}
		c, isCall := rhs[0].(*ast.CallExpr)
		if !isCall || len(c.Args) < 2 {
			return false
		}
		sel, isSel := c.Fun.(*ast.SelectorExpr)
		if !isSel || sel.Sel.Name != "Sprintf" {
			return false
		}
		if pkg, isIdent := sel.X.(*ast.Ident); !isIdent || pkg.Name != "fmt" {
			return false
		}
		lit, isLit := c.Args[0].(*ast.BasicLit)
		if !isLit || lit.Kind != token.STRING {
			return false
		}
		format, err := strconv.Unquote(lit.Value)
		if err != nil || !rawFilterFormat.MatchString(format) || strings.Count(format, "%") != len(c.Args)-1 {
			return false
		}
		concept, isIdent := c.Args[1].(*ast.Ident)
		if !isIdent || !conceptIDPattern.MatchString(consts[concept.Name]) {
			return false
		}
		for _, v := range c.Args[2:] {
			q, isCall := v.(*ast.CallExpr)
			if !isCall || calleeName(q) != "QuoteString" {
				return false
			}
		}
		return true
	})
}

// templateVars are the package-level variables of trees built from html/template or
// text/template: their Execute renders a page and hands nothing to the engine.
func templateVars(trees []*ast.File) map[string]bool {
	out := map[string]bool{}
	for _, tree := range trees {
		imports := importNames(tree)
		for _, decl := range tree.Decls {
			gd, ok := decl.(*ast.GenDecl)
			if !ok || gd.Tok != token.VAR {
				continue
			}
			for _, sp := range gd.Specs {
				vs := sp.(*ast.ValueSpec)
				for i, nm := range vs.Names {
					if i >= len(vs.Values) {
						continue
					}
					root := vs.Values[i]
					for {
						switch r := root.(type) {
						case *ast.CallExpr:
							root = r.Fun
							continue
						case *ast.SelectorExpr:
							root = r.X
							continue
						}
						break
					}
					if id, isIdent := root.(*ast.Ident); isIdent {
						if path := imports[id.Name]; path == "html/template" || path == "text/template" {
							out[nm.Name] = true
						}
					}
				}
			}
		}
	}
	return out
}

// goTypeName is the name of a type expression, without its pointer: T, or pkg.T for another
// package's.
func goTypeName(e ast.Expr) string {
	switch x := e.(type) {
	case *ast.StarExpr:
		return goTypeName(x.X)
	case *ast.Ident:
		return x.Name
	case *ast.SelectorExpr:
		if pkg, ok := x.X.(*ast.Ident); ok {
			return pkg.Name + "." + x.Sel.Name
		}
	}
	return ""
}

// goStructFields is, for every struct type trees declare, the type name of each of its fields
// (an embedded field under its type's name).
func goStructFields(trees []*ast.File) map[string]map[string]string {
	out := map[string]map[string]string{}
	for _, tree := range trees {
		ast.Inspect(tree, func(n ast.Node) bool {
			ts, ok := n.(*ast.TypeSpec)
			if !ok {
				return true
			}
			st, ok := ts.Type.(*ast.StructType)
			if !ok {
				return true
			}
			fields := map[string]string{}
			for _, f := range st.Fields.List {
				typ := goTypeName(f.Type)
				if len(f.Names) == 0 {
					fields[typ[strings.LastIndex(typ, ".")+1:]] = typ
				}
				for _, nm := range f.Names {
					fields[nm.Name] = typ
				}
			}
			out[ts.Name.Name] = fields
			return true
		})
	}
	return out
}

// goFuncKey is how a function is named among the helpers: Type.method for a method, the bare
// name for a function.
func goFuncKey(fd *ast.FuncDecl) string {
	if fd.Recv != nil && len(fd.Recv.List) > 0 {
		return goTypeName(fd.Recv.List[0].Type) + "." + fd.Name.Name
	}
	return fd.Name.Name
}

// goExprType is the type name of e inside fd as the declarations say it, "" when they do not:
// the receiver, a parameter, a field of something whose type is known (fields), a composite
// literal, or a local every assignment of which has one known type.
func goExprType(fd *ast.FuncDecl, e ast.Expr, fields map[string]map[string]string, depth int) string {
	if depth > 6 {
		return ""
	}
	switch x := e.(type) {
	case *ast.ParenExpr:
		return goExprType(fd, x.X, fields, depth+1)
	case *ast.UnaryExpr:
		return goExprType(fd, x.X, fields, depth+1)
	case *ast.CompositeLit:
		return goTypeName(x.Type)
	case *ast.SelectorExpr:
		if t := goExprType(fd, x.X, fields, depth+1); t != "" {
			return fields[t][x.Sel.Name]
		}
	case *ast.Ident:
		lists := []*ast.FieldList{fd.Type.Params}
		if fd.Recv != nil {
			lists = append(lists, fd.Recv)
		}
		for _, list := range lists {
			for _, f := range list.List {
				for _, nm := range f.Names {
					if nm.Name == x.Name {
						return goTypeName(f.Type)
					}
				}
			}
		}
		typ, ok := "", true
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			if as, isAssign := n.(*ast.AssignStmt); isAssign && len(as.Lhs) == len(as.Rhs) {
				for i, lhs := range as.Lhs {
					if id, isIdent := lhs.(*ast.Ident); isIdent && id.Name == x.Name {
						t := goExprType(fd, as.Rhs[i], fields, depth+1)
						ok = ok && t != "" && (typ == "" || typ == t)
						typ = t
					}
				}
			}
			return true
		})
		if ok {
			return typ
		}
	}
	return ""
}

// goStatementProblems is rule 3 (I1 of the final engine review): every statement handed to the
// engine is checked where it is built.
//
// WHERE A STATEMENT GOES. The second argument of every Execute call on anything but a
// template, and the argument at the parameter of every function that hands that parameter on
// to one (statementHelper, followed to a fixpoint as rule 4 follows RenderCall's helpers). A
// parameter handed on is checked at each call site of its function, never where it is
// forwarded. A helper method is matched by its receiver's type where the declarations say it
// (goExprType: s.store.read is Store.read, a grantReads value's read is not), so two methods of
// one name on different types are not mixed up; where they do not say, every helper method of
// that name is taken to be meant, which can only refuse more.
//
// WHAT IT MAY BE. "query "+x or "mutation "+x, x a local every assignment of which is the
// first result of RenderCall in the same function (rule 4 then reads the construct name RenderCall
// was given); or a raw equality filter on one concept (rawFilterLocal). Anything else -- a
// literal written by hand, fmt.Sprintf, a value from another function or package -- is refused
// rather than guessed at: it could call a builtin, a logic or a prompt by name, which no other
// rule would see. Execute taken as a value would hide where its statement goes, so it is
// refused too.
func goStatementProblems(fset *token.FileSet, trees []*ast.File, consts map[string]string) (problems []string, sites, helperCount int) {
	templates := templateVars(trees)
	fields := goStructFields(trees)
	onTemplate := func(c *ast.CallExpr) bool {
		sel, ok := c.Fun.(*ast.SelectorExpr)
		if !ok {
			return false
		}
		id, ok := sel.X.(*ast.Ident)
		return ok && templates[id.Name]
	}
	helpers := map[string]statementHelper{}
	type scannedFunc struct {
		fd      *ast.FuncDecl
		imports map[string]string
	}
	// helperFor is the helper a call calls, if any.
	helperFor := func(sf scannedFunc, c *ast.CallExpr) (statementHelper, bool) {
		switch f := c.Fun.(type) {
		case *ast.Ident:
			h, ok := helpers[f.Name]
			return h, ok
		case *ast.SelectorExpr:
			if pkg, ok := f.X.(*ast.Ident); ok && sf.imports[pkg.Name] != "" {
				h, ok := helpers[f.Sel.Name] // a function of another scanned package
				return h, ok
			}
			if t := goExprType(sf.fd, f.X, fields, 0); t != "" {
				h, ok := helpers[t+"."+f.Sel.Name]
				return h, ok
			}
			keys := make([]string, 0, len(helpers))
			for key := range helpers {
				if strings.HasSuffix(key, "."+f.Sel.Name) {
					keys = append(keys, key)
				}
			}
			if len(keys) > 0 {
				sort.Strings(keys)
				return helpers[keys[0]], true
			}
		}
		return statementHelper{}, false
	}
	position := func(sf scannedFunc, c *ast.CallExpr) (ast.Expr, bool, bool) {
		if onTemplate(c) {
			return nil, false, false
		}
		if sel, ok := c.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Execute" && len(c.Args) == 2 {
			return c.Args[1], false, true
		}
		if h, ok := helperFor(sf, c); ok && h.idx < len(c.Args) {
			return c.Args[h.idx], h.rendered, true
		}
		return nil, false, false
	}
	var funcs []scannedFunc
	for _, tree := range trees {
		imports := importNames(tree)
		for _, decl := range tree.Decls {
			if fd, ok := decl.(*ast.FuncDecl); ok && fd.Body != nil {
				funcs = append(funcs, scannedFunc{fd: fd, imports: imports})
			}
		}
	}
	// passedOn is the helper fd becomes when the argument at a position is its own parameter.
	passedOn := func(fd *ast.FuncDecl, arg ast.Expr, rendered bool) (statementHelper, bool) {
		if i := identParam(fd, arg); i >= 0 {
			return statementHelper{idx: i, rendered: rendered}, true
		}
		if inner, ok := queryPrefixed(arg); ok && !rendered {
			if i := identParam(fd, inner); i >= 0 {
				return statementHelper{idx: i, rendered: true}, true
			}
		}
		return statementHelper{}, false
	}
	for changed := true; changed; {
		changed = false
		for _, sf := range funcs {
			ast.Inspect(sf.fd.Body, func(n ast.Node) bool {
				c, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				arg, rendered, ok := position(sf, c)
				if !ok {
					return true
				}
				if h, ok := passedOn(sf.fd, arg, rendered); ok {
					if _, have := helpers[goFuncKey(sf.fd)]; !have {
						helpers[goFuncKey(sf.fd)] = h
						changed = true
					}
				}
				return true
			})
		}
	}
	for _, sf := range funcs {
		fd := sf.fd
		ast.Inspect(fd.Body, func(n ast.Node) bool {
			c, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			arg, rendered, ok := position(sf, c)
			if !ok {
				return true
			}
			if _, ok := passedOn(fd, arg, rendered); ok {
				return true // checked at each call site of fd
			}
			sites++
			pos := fset.Position(c.Pos()).String()
			if rendered {
				if !renderedLocal(fd, arg) {
					problems = append(problems, vendorProblem(pos, calleeName(c)+"(...) is handed a call that RenderCall did not render in the same function"))
				}
				return true
			}
			inner, prefixed := queryPrefixed(arg)
			if prefixed && renderedLocal(fd, inner) || rawFilterLocal(fd, arg, consts) {
				return true
			}
			problems = append(problems, vendorProblem(pos, "the statement handed to "+calleeName(c)+"(...) must be \"query \"+x or \"mutation \"+x with x rendered by RenderCall in the same function, or a raw equality filter on one concept, so the gate can check it"))
			return true
		})
	}
	for _, tree := range trees {
		funs := callFuns(tree)
		ast.Inspect(tree, func(n ast.Node) bool {
			sel, ok := n.(*ast.SelectorExpr)
			if !ok || sel.Sel.Name != "Execute" || funs[sel] {
				return true
			}
			if id, ok := sel.X.(*ast.Ident); ok && templates[id.Name] {
				return true
			}
			problems = append(problems, vendorProblem(fset.Position(sel.Pos()).String(), "takes Execute as a value, which hides the statement it is handed"))
			return true
		})
	}
	return problems, sites, len(helpers)
}

// dslAllowedDeclarations are the construct kinds dsl/calls may declare, each with why it
// reaches no model. Every other construct keyword the engine knows
// (langparser.ConstructKeywords: prompt, tool, action, capability, provider, policy, rule,
// and any kind the language gains later) is refused, so a new kind is refused here until
// somebody reviews it.
var dslAllowedDeclarations = map[string]string{
	"concept":    "a row schema",
	"query":      "a read of rows",
	"mutation":   "a write of rows",
	"logic":      "a procedure, whose body rule 6 reads",
	"automation": "an automation, whose body rule 6 reads",
	"builtin":    "a Go-backed function, whose @executor rule 5 holds to vendorAllowedExecutors",
	"shape":      "a projection of a row",
	"spec":       "a row or actor predicate",
	"trait":      "a row predicate",
	"seed":       "rows written at boot",
}

// dslRefusedCalls are the construct kinds no dsl/calls body may call, each with what it runs.
// A body calls a construct as `<kind> <name>(...)`; an agent, a prompt or a tool would also be
// refused when called bare, `agent(...)`.
var dslRefusedCalls = map[string]string{
	"prompt":     "a model prompt",
	"tool":       "a tool a model calls",
	"agent":      "an agent's goal or turn, which runs a model",
	"action":     "an external side effect through a capability verb",
	"automation": "another automation, whose body this gate does not read",
	"capability": "a capability verb, which runs another integration",
}

// dslAllowedImports are the construct files a dsl/calls file may import from (`use
// <domain>.<file>.{ names }`, the file being the path's last segment), each with what of them
// is checked: the names imported from queries, mutations, builtins and logic are held to the
// same rule as a call. An import from any other file (prompts, tools, providers, policies,
// rules, actions, capabilities, automations) is refused.
var dslAllowedImports = map[string]string{
	"concepts":  "row schemas",
	"shapes":    "projections",
	"traits":    "predicates",
	"specs":     "predicates",
	"queries":   "each name must be a query",
	"mutations": "each name must be a mutation",
	"builtins":  "each name must be a builtin on an allowed executor",
	"logic":     "each name must be a logic declared in dsl/calls",
}

// dslExcludedBlocks are the blocks whose words are declarations, never calls: a concept's
// fields (`action enum("read", "review")!` reads like a call), a shape's paths, a builtin's
// input schema, an args block and a use statement's names.
var dslExcludedBlocks = map[string]bool{"concept": true, "shape": true, "builtin": true, "args": true, "use": true}

// constructKeywordSet is langparser.ConstructKeywords as a set.
func constructKeywordSet() map[string]bool {
	out := map[string]bool{}
	for _, k := range langparser.ConstructKeywords() {
		out[k] = true
	}
	return out
}

// dslDeclarationAt is the construct keyword tokens[i] declares, or "": an identifier that is a
// construct keyword at brace and parenthesis depth 0 (so not inside a body or an annotation's
// arguments), after neither `@` (an annotation's name) nor `.` (a member), and not right after
// another word on its line. A header is `<kind> [<concept>] <name> {`, so a keyword after a
// word of its own line is a name in that header (`concept policy {`, `mutation policy
// createCallsPolicy {`: calls has a concept named policy); a word that is an annotation's name
// (`@serverOnly prompt x`) does not count, nor does a word on an earlier line (a predicate's
// lambda ending in a field).
func dslDeclarationAt(tokens []langparser.Token, i, braces, parens int, keywords map[string]bool) string {
	tok := tokens[i]
	if braces != 0 || parens != 0 || tok.Type != langparser.TokenIdentifier || !keywords[tok.Literal] {
		return ""
	}
	if i > 0 {
		prev := tokens[i-1]
		if prev.Type == langparser.TokenAt || prev.Type == langparser.TokenDot {
			return ""
		}
		annotation := i > 1 && tokens[i-2].Type == langparser.TokenAt
		if prev.Type == langparser.TokenIdentifier && prev.Line == tok.Line && !annotation {
			return ""
		}
	}
	return tok.Literal
}

// dslDeclarationProblems is rule 5 for one dsl/calls file: only the construct kinds on
// dslAllowedDeclarations, no @level, and every @executor allowed.
//
// BRACES ARE COUNTED BY TOKEN TYPE (G1 deferred item). The lexer hands a string's contents
// back without its quotes, so a pattern like @pattern("{") has the literal "{": counting by
// literal would end a body early or never, and a declaration after it would be read as inside
// a body and missed.
func dslDeclarationProblems(file string, tokens []langparser.Token) []string {
	var problems []string
	keywords := constructKeywordSet()
	braces, parens := 0, 0
	for i, tok := range tokens {
		where := fmt.Sprintf("%s:%d", file, tok.Line)
		switch tok.Type {
		case langparser.TokenBraceOpen:
			braces++
			continue
		case langparser.TokenBraceClose:
			braces--
			continue
		case langparser.TokenParenOpen:
			parens++
			continue
		case langparser.TokenParenClose:
			parens--
			continue
		}
		if kind := dslDeclarationAt(tokens, i, braces, parens, keywords); kind != "" && dslAllowedDeclarations[kind] == "" {
			name := ""
			if i+1 < len(tokens) {
				name = " " + tokens[i+1].Literal
			}
			problems = append(problems, vendorProblem(where, "declares "+kind+name+", a construct kind dsl/calls may not declare"))
		}
		if tok.Type == langparser.TokenAt && i+1 < len(tokens) && tokens[i+1].Literal == "level" {
			problems = append(problems, vendorProblem(where, "carries @level (a model call level)"))
		}
		if tok.Type == langparser.TokenAt && i+3 < len(tokens) && tokens[i+1].Literal == "executor" {
			if exec := strings.Trim(tokens[i+3].Literal, `"`); !executorAllowed(exec) {
				problems = append(problems, vendorProblem(where, "builtin executor "+exec+" is outside integration.calls. and vendorAllowedExecutors"))
			}
		}
	}
	return problems
}

// dslBodyProblems is rule 6 for one dsl/calls file (I1 of the final engine review): what its
// bodies call and what it imports.
//
// A CALL is `<kind> <name>(` (how the engine's parser reads one, parser atV1Call), or a bare
// `<kind>(` for a kind on dslRefusedCalls, anywhere but inside dslExcludedBlocks and never
// after `@` or `.`. Its name is first read through the file's `use ... as` aliases. A builtin
// must resolve, through the dsl/ index (byName), to builtins every one of which runs on an
// allowed executor; a query or a mutation to a construct of its kind; a logic to one declared
// in dsl/calls (callsLogic), whose body this same rule reads. Any kind on dslRefusedCalls is
// refused, resolved or not.
//
// A USE imports from a file kind on dslAllowedImports, and each name imported from queries,
// mutations, builtins or logic passes the rule its call would.
func dslBodyProblems(file string, tokens []langparser.Token, byName map[string][]dslConstruct, callsLogic map[string]bool) []string {
	var problems []string
	keywords := constructKeywordSet()
	aliases, useProblems := dslUseImports(file, tokens, byName, callsLogic)
	problems = append(problems, useProblems...)
	resolve := func(name string) string {
		if real, ok := aliases[name]; ok {
			return real
		}
		return name
	}
	var stack []bool // per open block: whether its words are declarations
	braces, parens := 0, 0
	declaration, pendingUse := "", false
	for i, tok := range tokens {
		where := fmt.Sprintf("%s:%d", file, tok.Line)
		switch tok.Type {
		case langparser.TokenKeywordUse:
			pendingUse = true
			continue
		case langparser.TokenBraceOpen:
			kind := "inner"
			switch {
			case pendingUse:
				kind, pendingUse = "use", false
			case braces == 0:
				kind = declaration
			case i > 0 && tokens[i-1].Type == langparser.TokenIdentifier && tokens[i-1].Literal == "args":
				kind = "args"
			}
			parent := len(stack) > 0 && stack[len(stack)-1]
			stack = append(stack, parent || dslExcludedBlocks[kind])
			braces++
			continue
		case langparser.TokenBraceClose:
			if len(stack) > 0 {
				stack = stack[:len(stack)-1]
			}
			braces--
			continue
		case langparser.TokenParenOpen:
			parens++
			continue
		case langparser.TokenParenClose:
			parens--
			continue
		}
		if kind := dslDeclarationAt(tokens, i, braces, parens, keywords); kind != "" {
			declaration = kind
			continue
		}
		if len(stack) > 0 && stack[len(stack)-1] || tok.Type != langparser.TokenIdentifier {
			continue
		}
		if i > 0 && (tokens[i-1].Type == langparser.TokenAt || tokens[i-1].Type == langparser.TokenDot) {
			continue
		}
		kind := tok.Literal
		_, refused := dslRefusedCalls[kind]
		if refused && i+1 < len(tokens) && tokens[i+1].Type == langparser.TokenParenOpen {
			problems = append(problems, vendorProblem(where, "calls "+kind+"(...), "+dslRefusedCalls[kind]))
			continue
		}
		if i+2 >= len(tokens) || tokens[i+1].Type != langparser.TokenIdentifier || tokens[i+2].Type != langparser.TokenParenOpen {
			continue
		}
		name := tokens[i+1].Literal
		call := kind + " " + name
		switch {
		case refused:
			problems = append(problems, vendorProblem(where, "calls "+call+", "+dslRefusedCalls[kind]))
		case kind == "builtin":
			problems = append(problems, dslBuiltinProblems(where, "calls "+call, resolve(name), byName)...)
		case kind == "query" || kind == "mutation":
			if !dslHasKind(byName[resolve(name)], kind) {
				problems = append(problems, vendorProblem(where, "calls "+call+", which names no "+kind+" under dsl/"))
			}
		case kind == "logic":
			if !callsLogic[resolve(name)] {
				problems = append(problems, vendorProblem(where, "calls "+call+", a logic not declared in dsl/calls, whose body this gate does not read"))
			}
		}
	}
	return problems
}

// dslHasKind is whether one of found is of kind.
func dslHasKind(found []dslConstruct, kind string) bool {
	for _, c := range found {
		if c.kind == kind {
			return true
		}
	}
	return false
}

// dslBuiltinProblems holds a builtin named name (what it is, for the message) to the dsl/
// index: at least one builtin of that name, and every one on an allowed executor.
func dslBuiltinProblems(where, what, name string, byName map[string][]dslConstruct) []string {
	var problems []string
	found := false
	for _, c := range byName[name] {
		if c.kind != "builtin" {
			continue
		}
		found = true
		if !executorAllowed(c.executor) {
			problems = append(problems, vendorProblem(where, fmt.Sprintf("%s, a builtin on executor %q (declared in %s)", what, c.executor, c.file)))
		}
	}
	if !found {
		problems = append(problems, vendorProblem(where, what+", which names no builtin under dsl/"))
	}
	return problems
}

// dslUseImports reads every `use <path>.{ name [as alias], ... }` of one file: the aliases it
// declares, and the problems of rule 6's import half. A use the gate cannot read is refused.
func dslUseImports(file string, tokens []langparser.Token, byName map[string][]dslConstruct, callsLogic map[string]bool) (map[string]string, []string) {
	aliases := map[string]string{}
	var problems []string
	for i, tok := range tokens {
		if tok.Type != langparser.TokenKeywordUse {
			continue
		}
		where := fmt.Sprintf("%s:%d", file, tok.Line)
		if i+3 >= len(tokens) || tokens[i+1].Type != langparser.TokenIdentifier || tokens[i+2].Type != langparser.TokenDot || tokens[i+3].Type != langparser.TokenBraceOpen {
			problems = append(problems, vendorProblem(where, "a use the gate cannot read"))
			continue
		}
		path := tokens[i+1].Literal
		fileKind := path[strings.LastIndex(path, ".")+1:]
		what := "use " + path
		if dslAllowedImports[fileKind] == "" {
			problems = append(problems, vendorProblem(where, what+" imports from a "+fileKind+" file, which dsl/calls may not import from"))
			continue
		}
		for j := i + 4; j < len(tokens) && tokens[j].Type != langparser.TokenBraceClose; j++ {
			if tokens[j].Type == langparser.TokenComma {
				continue
			}
			if tokens[j].Type != langparser.TokenIdentifier {
				problems = append(problems, vendorProblem(where, what+": a use the gate cannot read"))
				break
			}
			name := tokens[j].Literal
			if j+2 < len(tokens) && tokens[j+1].Type == langparser.TokenKeywordAs {
				aliases[tokens[j+2].Literal] = name
				j += 2
			}
			imported := what + ".{ " + name + " }"
			switch fileKind {
			case "builtins":
				problems = append(problems, dslBuiltinProblems(where, imported, name, byName)...)
			case "queries", "mutations":
				kind := map[string]string{"queries": "query", "mutations": "mutation"}[fileKind]
				if !dslHasKind(byName[name], kind) {
					problems = append(problems, vendorProblem(where, imported+", which names no "+kind+" under dsl/"))
				}
			case "logic":
				if !callsLogic[name] {
					problems = append(problems, vendorProblem(where, imported+", a logic not declared in dsl/calls, whose body this gate does not read"))
				}
			}
		}
	}
	return aliases, problems
}

// lexDSL lexes one .memql source with the engine's own lexer.
func lexDSL(t *testing.T, file string, src []byte) []langparser.Token {
	t.Helper()
	tokens, err := langparser.NewLexer(string(src)).Tokenize()
	if err != nil {
		t.Fatalf("lex %s: %v", file, err)
	}
	return tokens
}

// callsDSLFiles is every .memql file of dsl/calls, lexed.
func callsDSLFiles(t *testing.T) map[string][]langparser.Token {
	t.Helper()
	dslDir := filepath.Join("..", "..", "dsl", "calls")
	dslFiles, err := filepath.Glob(filepath.Join(dslDir, "*.memql"))
	if err != nil {
		t.Fatal(err)
	}
	if len(dslFiles) == 0 {
		t.Fatalf("no DSL files under %s: the gate would pass on nothing", dslDir)
	}
	out := map[string][]langparser.Token{}
	for _, f := range dslFiles {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		out[f] = lexDSL(t, f, raw)
	}
	return out
}

// callsLogicIn is every logic the dsl/calls files declare: the only logic a calls body may
// call, because rule 6 reads its body too.
func callsLogicIn(files map[string][]langparser.Token) map[string]bool {
	out := map[string]bool{}
	for f, tokens := range files {
		for _, c := range dslConstructsIn(f, tokens) {
			if c.kind == "logic" {
				out[c.name] = true
			}
		}
	}
	return out
}

func TestCallsNeverReachAVendorSpeechOrModelProvider(t *testing.T) {
	fset, trees := scannedGoTrees(t)
	consts := goStringConsts(trees)
	problems := goImportProblems(fset, trees)
	problems = append(problems, goIntegrationProblems(fset, trees, consts)...)
	statements, statementSites, statementHelpers := goStatementProblems(fset, trees, consts)
	problems = append(problems, statements...)
	// Every read and write of the calls store reaches the engine through helpers (Store.read,
	// Store.write and the ones built on them); none found, or no statement checked, means rule 3
	// is reading nothing.
	if statementSites == 0 || statementHelpers == 0 {
		t.Fatalf("rule 3 checked %d statements through %d helpers: it would pass on nothing", statementSites, statementHelpers)
	}
	t.Logf("rule 3 checked %d statements through %d helpers", statementSites, statementHelpers)

	// The DSL is read through the engine's own lexer, not a text pattern, so a
	// comment, an annotation before the keyword or odd spacing can neither hide
	// nor fake an item. (The full file parser needs the loader's struct-form
	// rewrite, which a test of this size must not reimplement.)
	byName, _ := dslConstructIndex(t)
	files := callsDSLFiles(t)
	callsLogic := callsLogicIn(files)
	calls := 0
	for f, tokens := range files {
		problems = append(problems, dslDeclarationProblems(f, tokens)...)
		problems = append(problems, dslBodyProblems(f, tokens, byName, callsLogic)...)
		for i := 0; i+2 < len(tokens); i++ {
			if tokens[i].Literal == "builtin" && tokens[i+2].Type == langparser.TokenParenOpen {
				calls++
			}
		}
	}
	// The automations call builtins today (reconcileCalls, deliverCallTranscripts,
	// applyMediaEvent); none found means the body rule is reading nothing.
	if calls == 0 {
		t.Fatal("no builtin call found in a dsl/calls body: rule 6 would pass on nothing")
	}
	t.Logf("rule 6 read %d builtin calls in %d dsl/calls files", calls, len(files))

	sort.Strings(problems)
	if len(problems) > 0 {
		t.Fatalf("calls reach a vendor or model provider:\n%s", strings.Join(problems, "\n"))
	}
}

// dslConstruct is one top-level declaration found by the lexer.
type dslConstruct struct {
	kind, name, executor, file string
}

// dslConstructKinds are the declarations a construct name can resolve to (a Go string or a DSL
// call). A name that is a concept, shape or spec is not callable.
var dslConstructKinds = map[string]bool{
	"query": true, "mutation": true, "logic": true, "builtin": true,
	"prompt": true, "tool": true, "action": true, "automation": true, "capability": true,
}

// dslConstructsIn returns the callable constructs of one lexed .memql source (the same reading
// as rule 5's: braces and parentheses by token type, a keyword at depth 0 after neither `@` nor
// `.`). The name is the identifier before the body's opening brace; a builtin's executor is its
// @executor.
func dslConstructsIn(file string, tokens []langparser.Token) []dslConstruct {
	keywords := constructKeywordSet()
	var out []dslConstruct
	braces, parens, executor := 0, 0, ""
	for i, tok := range tokens {
		switch tok.Type {
		case langparser.TokenBraceOpen:
			braces++
			continue
		case langparser.TokenBraceClose:
			braces--
			continue
		case langparser.TokenParenOpen:
			parens++
			continue
		case langparser.TokenParenClose:
			parens--
			continue
		}
		if braces == 0 && tok.Type == langparser.TokenAt && i+3 < len(tokens) && tokens[i+1].Literal == "executor" {
			executor = strings.Trim(tokens[i+3].Literal, `"`)
			continue
		}
		kind := dslDeclarationAt(tokens, i, braces, parens, keywords)
		if kind == "" {
			continue
		}
		if dslConstructKinds[kind] {
			for j := i + 1; j < len(tokens); j++ {
				if tokens[j].Type == langparser.TokenBraceOpen {
					out = append(out, dslConstruct{kind: kind, name: tokens[j-1].Literal, executor: executor, file: file})
					break
				}
			}
		}
		executor = ""
	}
	return out
}

// minIndexedDSLConstructs is the least the dsl/ index may hold before the name rules trust it.
// The tree declares well over a thousand callable constructs; an index this small means the
// walk stopped reaching it, and every name check would then pass, or fail, on almost nothing.
const minIndexedDSLConstructs = 100

// dslConstructIndex is every callable construct of the dsl/ tree, by name.
func dslConstructIndex(t *testing.T) (map[string][]dslConstruct, int) {
	t.Helper()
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
		for _, c := range dslConstructsIn(path, lexDSL(t, path, raw)) {
			byName[c.name] = append(byName[c.name], c)
			count++
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if count < minIndexedDSLConstructs {
		t.Fatalf("only %d constructs indexed under %s: the gate would pass on almost nothing", count, root)
	}
	return byName, count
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
				// A KEYED ELEMENT IS MATCHED BY ITS KEY (G1 deferred item): {name: "x",
				// kind: "y"} may list its fields in any order and leave some out, so the
				// field's position in the struct type says nothing about where its value is.
				// An element written by position is read at the field's position.
				pick = func(e ast.Expr) (ast.Expr, bool) {
					el, ok := e.(*ast.CompositeLit)
					if !ok {
						return nil, false
					}
					keyed := false
					for _, elt := range el.Elts {
						kv, isKV := elt.(*ast.KeyValueExpr)
						if !isKV {
							continue
						}
						keyed = true
						if key, isIdent := kv.Key.(*ast.Ident); isIdent && key.Name == field {
							return kv.Value, true
						}
					}
					if keyed || pos < 0 || pos >= len(el.Elts) {
						return nil, false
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

// goConstructNameProblems is rule 4 over trees: every name a RenderCall (or a helper passing
// its parameter on to one) is handed must resolve, in the same function, to a query, a
// mutation or a builtin on an allowed executor in byName. It answers the problems, the number
// of sites checked and of helpers found.
func goConstructNameProblems(fset *token.FileSet, trees []*ast.File, consts map[string]string, byName map[string][]dslConstruct) (problems []string, sites, helperCount int) {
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

	allowed := func(c dslConstruct) bool {
		switch c.kind {
		case "query", "mutation":
			return true
		case "builtin":
			return executorAllowed(c.executor)
		}
		return false
	}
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
	return problems, sites, len(helpers)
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
// something else or fmt.Sprintf is rejected so the gate can read it; each name
// must then be a query, a mutation, or a builtin on an allowed executor in the
// dsl/ tree. Names built at run time (fmt.Sprintf and the like) are rejected,
// not guessed at (decision 6). Rule 3 (goStatementProblems) is what makes
// RenderCall the only way a construct is named.
func TestCallsGoNamesNoModelConstruct(t *testing.T) {
	byName, _ := dslConstructIndex(t)
	fset, trees := scannedGoTrees(t)
	problems, sites, helpers := goConstructNameProblems(fset, trees, goStringConsts(trees), byName)
	// The calls code renders through helpers (lifecyclePage among them); none found means the
	// fixpoint read nothing, and the helpers' call sites would go unchecked.
	if helpers == 0 {
		t.Fatal("no render helpers found: the gate would pass on nothing")
	}
	if sites == 0 {
		t.Fatal("no construct-name sites found: the gate would pass on nothing")
	}
	if len(problems) > 0 {
		t.Fatalf("calls Go code names a construct that may reach a model:\n%s", strings.Join(problems, "\n"))
	}
}

// vendorFixture is one input a rule must refuse: Go source (goSrc) or a dsl/calls file
// (dslSrc), and the phrases the refusals of it must name.
type vendorFixture struct {
	name, goSrc, dslSrc string
	want                []string
}

// TestCallsNeverReachAVendorRulesCatchTheirFixtures proves every rule of the gate refuses what
// it is there for (ruling 155: a gate an ordinary future change slips past is no gate; I1 of
// the final engine review). Each fixture is a small Go file or dsl/calls file holding one way
// to reach another construct or integration; the rules run on it as they run on the real tree,
// with the real dsl/ index, and each fixture must be refused, naming what it reached. The real
// tree passing the same rules is the other half (TestCallsNeverReachAVendorSpeechOrModelProvider,
// TestCallsGoNamesNoModelConstruct).
func TestCallsNeverReachAVendorRulesCatchTheirFixtures(t *testing.T) {
	byName, _ := dslConstructIndex(t)
	for _, fx := range vendorFixtures {
		t.Run(fx.name, func(t *testing.T) {
			var problems []string
			if fx.goSrc != "" {
				fset := token.NewFileSet()
				tree, err := parser.ParseFile(fset, "fixture.go", fx.goSrc, parser.SkipObjectResolution)
				if err != nil {
					t.Fatalf("parse the fixture: %v", err)
				}
				trees := []*ast.File{tree}
				consts := goStringConsts(trees)
				problems = append(problems, goImportProblems(fset, trees)...)
				problems = append(problems, goIntegrationProblems(fset, trees, consts)...)
				statements, _, _ := goStatementProblems(fset, trees, consts)
				problems = append(problems, statements...)
				names, _, _ := goConstructNameProblems(fset, trees, consts, byName)
				problems = append(problems, names...)
			}
			if fx.dslSrc != "" {
				tokens := lexDSL(t, "fixture.memql", []byte(fx.dslSrc))
				files := map[string][]langparser.Token{"fixture.memql": tokens}
				problems = append(problems, dslDeclarationProblems("fixture.memql", tokens)...)
				problems = append(problems, dslBodyProblems("fixture.memql", tokens, byName, callsLogicIn(files))...)
			}
			sort.Strings(problems)
			joined := strings.Join(problems, "\n")
			if len(problems) == 0 {
				t.Fatalf("the gate passed a fixture it must refuse")
			}
			for _, w := range fx.want {
				if !strings.Contains(joined, w) {
					t.Fatalf("the gate refused the fixture without naming %q:\n%s", w, joined)
				}
			}
		})
	}
}

// vendorFixtures are the ways around the gate the final engine review found (I1) and the
// deferred G1 items, each written as the smallest file that takes one.
var vendorFixtures = []vendorFixture{
	{
		name: "the speech-to-text integration looked up by name",
		goSrc: `package fixture

type byName interface{ IntegrationByName(name string) any }

func transcriber(engine any) any {
	lookup, _ := engine.(byName)
	return lookup.IntegrationByName("stt")
}
`,
		want: []string{`IntegrationByName("stt")`},
	},
	{
		name: "an integration named at run time",
		goSrc: `package fixture

type byName interface{ IntegrationByName(name string) any }

func integration(lookup byName, name string) any { return lookup.IntegrationByName(name) }
`,
		want: []string{"IntegrationByName(...) must name its integration"},
	},
	{
		name: "an integration's capabilities listed",
		goSrc: `package fixture

type provider interface{ Capabilities() []int }

func capabilities(p provider) []int { return p.Capabilities() }
`,
		want: []string{"calls Capabilities()"},
	},
	{
		name: "a capability's handler run",
		goSrc: `package fixture

type capability struct{ Handler func() }

func run(caps []capability) { caps[0].Handler() }
`,
		want: []string{"reads .Handler"},
	},
	{
		name: "a statement written by hand",
		goSrc: `package fixture

import "context"

type engine interface {
	Execute(ctx context.Context, query string) (any, error)
}

func summary(ctx context.Context, e engine) {
	_, _ = e.Execute(ctx, "builtin runAgentTurn(agentId: \"a\", prompt: \"summarize\")")
}
`,
		want: []string{"the statement handed to Execute(...)"},
	},
	{
		name: "a helper handed a statement RenderCall did not render",
		goSrc: `package fixture

import "context"

type engine interface {
	Execute(ctx context.Context, query string) (any, error)
}

func read(ctx context.Context, e engine, call string) {
	_, _ = e.Execute(ctx, "query "+call)
}

func summary(ctx context.Context, e engine) {
	read(ctx, e, "runAgentTurn(agentId: \"a\")")
}
`,
		want: []string{"read(...) is handed a call that RenderCall did not render"},
	},
	{
		name: "a raw filter that is not one concept's equality filter",
		goSrc: `package fixture

import (
	"context"
	"fmt"
)

type engine interface {
	Execute(ctx context.Context, query string) (any, error)
}

const secretConcept = "v1:platform:globalSecret"

func lookup(ctx context.Context, e engine, name string) {
	query := fmt.Sprintf("concept==%s||builtin runAgentTurn(prompt: %s)", secretConcept, name)
	_, _ = e.Execute(ctx, query)
}
`,
		want: []string{"the statement handed to Execute(...)"},
	},
	{
		name: "the engine's Execute taken as a value",
		goSrc: `package fixture

import "context"

type engine interface {
	Execute(ctx context.Context, query string) (any, error)
}

func summary(ctx context.Context, e engine) {
	run := e.Execute
	_, _ = run(ctx, "builtin runAgentTurn(agentId: \"a\")")
}
`,
		want: []string{"takes Execute as a value"},
	},
	{
		name: "an automation body running an agent turn, with its use import",
		dslSrc: `use agents.builtins.{ runAgentTurn }

@trigger(schedule="0 * * * * *", node="bff", lease="calls-summary")
@mode(single)
automation summarizeCallTranscripts {
  pass := builtin callsTranscriptsDeliver()
  for purge in pass.purges {
    summary := builtin runAgentTurn(agentId: "summarizer", prompt: purge.roomId) on error continue
  }
}
`,
		want: []string{"use agents.builtins.{ runAgentTurn }, a builtin on executor", "calls builtin runAgentTurn, a builtin on executor"},
	},
	{
		name: "a prompt called from a body",
		dslSrc: `@trigger(schedule="0 * * * * *")
automation summarizeCalls {
  reply := prompt agentReply(space: {}, history: [])
}
`,
		want: []string{"calls prompt agentReply, a model prompt"},
	},
	{
		name: "a string holding a brace hides a prompt declaration",
		dslSrc: `builtin callsQuoted {
  opening  string  @pattern("{")
}

prompt callsSummary {
  text  string
}

builtin callsQuotedAgain {
  closing  string  @pattern("}")
}

tool callsSummaryTool {
  text  string
}
`,
		want: []string{"declares prompt callsSummary,", "declares tool callsSummaryTool,"},
	},
	{
		name: "a logic another domain declares",
		dslSrc: `automation callsElsewhere {
  answer := logic releaseWorkspaceOnRunTerminal(event: {})
}
`,
		want: []string{"calls logic releaseWorkspaceOnRunTerminal, a logic not declared in dsl/calls"},
	},
	{
		name: "an agent, an action, an automation and a capability called",
		dslSrc: `automation callsOthers {
  goal := agent(name: "assistant", prompt: "summarize")
  sent := action deploySite(siteId: "a")
  automation reconcileCalls()
  heard := capability integration.stt.transcribe(audio: "a")
}
`,
		want: []string{"calls agent(...)", "calls action deploySite", "calls automation reconcileCalls", "calls capability integration.stt.transcribe"},
	},
	{
		name: "a prompt file imported",
		dslSrc: `use agents.prompts.{ agentReply }

automation callsQuiet {
  pass := builtin callsTranscriptsDeliver()
}
`,
		want: []string{"use agents.prompts imports from a prompts file"},
	},
	{
		name: "an action, a capability and a provider declared",
		dslSrc: `action callsShell {
  args {
    command  string
  }
  capability shell.exec(command: args.command)
}

capability integration.calls.listen {
}

provider callsModel {
}
`,
		want: []string{"declares action callsShell,", "declares capability integration.calls.listen,", "declares provider callsModel,"},
	},
	{
		name: "a builtin alias of a model builtin",
		dslSrc: `use agents.builtins.{ runAgentTurn as summarize }

automation callsAliased {
  reply := builtin summarize(agentId: "a", prompt: "p")
}
`,
		want: []string{"calls builtin summarize, a builtin on executor"},
	},
}
