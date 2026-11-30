package calls

import (
	"go/ast"
	"go/parser"
	"go/token"
	"path/filepath"
	"strings"
	"testing"
)

// workflowEntitlement takes the definition a skill action runs under, and a nil
// definition asks only the host check (workflow_runtime.go). Every production
// caller holds a run's pinned definition or the one being started, changed or
// pinned, so a nil there would let a skill whose effective
// requiresAdultVerification is set run on the host's 18+ declaration instead of
// the account's completed age check. This scan keeps every production call
// passing a definition. It reads the source, so it needs no database.
func TestNoProductionWorkflowEntitlementCallPassesANilDefinition(t *testing.T) {
	// The detector first, on a call that must be refused.
	fset := token.NewFileSet()
	probe, err := parser.ParseFile(fset, "probe.go", "package calls\nfunc probe(s *Service) { _ = s.workflowEntitlement(ctx, site, room, nil) }\n", 0)
	if err != nil {
		t.Fatal(err)
	}
	if found, refused := workflowEntitlementCalls(fset, probe); found != 1 || len(refused) != 1 {
		t.Fatalf("the scan missed a nil definition in a probe: %d calls, refused %v", found, refused)
	}

	files, err := filepath.Glob("*.go")
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	var refused []string
	for _, name := range files {
		if strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		found, bad := workflowEntitlementCalls(fset, file)
		calls += found
		refused = append(refused, bad...)
	}
	if calls == 0 {
		t.Fatal("found no workflowEntitlement call: the scan no longer reads the package source")
	}
	if len(refused) > 0 {
		t.Fatalf("a production workflowEntitlement call passes a nil definition, which skips the age check a skill may require; pass the run's or the request's definition: %s", strings.Join(refused, ", "))
	}
}

// workflowEntitlementCalls counts the file's calls of a method named
// workflowEntitlement and names, by position, each one whose definition (the
// fourth argument) is a literal nil or which does not take four arguments.
func workflowEntitlementCalls(fset *token.FileSet, file *ast.File) (int, []string) {
	calls := 0
	var refused []string
	ast.Inspect(file, func(n ast.Node) bool {
		call, ok := n.(*ast.CallExpr)
		if !ok {
			return true
		}
		sel, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || sel.Sel.Name != "workflowEntitlement" {
			return true
		}
		calls++
		if len(call.Args) != 4 {
			refused = append(refused, fset.Position(call.Pos()).String()+" (expected four arguments)")
		} else if id, ok := call.Args[3].(*ast.Ident); ok && id.Name == "nil" {
			refused = append(refused, fset.Position(call.Pos()).String())
		}
		return true
	})
	return calls, refused
}
