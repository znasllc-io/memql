package app

import (
	"go/ast"
	"go/parser"
	"go/token"
	"testing"
)

// arrival_wiring_test.go -- guards the wiring of the arrival check (client
// approval design, step 4, "Arrivals with no invitation"; Task E2).
//
// WHY A SOURCE-LEVEL GUARD, as identity_store_wiring_test.go: the identity
// node's wiring is under the `identity` build tag and nothing in the repo
// builds a real one in a test. The behaviour is tested where it lives --
// component/identity/magiclink (Issue), component/identity/http (the directory
// sign-in) and groups_placement_test.go (the check itself). What only this file
// can lose is the CONNECTION: both seams treat an unset check as "admit as
// before", which is right for a test's issuer and silently reopens open
// registration on a node that forgot to install it.
func TestTheArrivalCheckIsInstalled(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "integrations_identity.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Both seams, keyed by the composite literal that builds each.
	want := map[string]string{
		"magiclink.Issuer":    "the magic-link issuer, which mints a sign-in link for a new address",
		"httpidentity.Server": "the HTTP server, whose directory (OIDC) sign-in writes a new user row",
	}
	built, installed := map[string]bool{}, map[string]int{}
	ast.Inspect(file, func(node ast.Node) bool {
		literal, ok := node.(*ast.CompositeLit)
		if !ok {
			return true
		}
		typ, ok := literal.Type.(*ast.SelectorExpr)
		if !ok {
			return true
		}
		pkg, ok := typ.X.(*ast.Ident)
		if !ok {
			return true
		}
		name := pkg.Name + "." + typ.Sel.Name
		if _, watched := want[name]; !watched {
			return true
		}
		built[name] = true
		for _, element := range literal.Elts {
			field, ok := element.(*ast.KeyValueExpr)
			if !ok {
				continue
			}
			key, ok := field.Key.(*ast.Ident)
			if !ok || key.Name != "ArrivalPlaced" {
				continue
			}
			value, ok := field.Value.(*ast.SelectorExpr)
			if !ok {
				continue
			}
			receiver, ok := value.X.(*ast.Ident)
			if ok && receiver.Name == "placer" && value.Sel.Name == "arrivalPlaced" {
				installed[name]++
			}
		}
		return true
	})
	for name, what := range want {
		if !built[name] {
			t.Fatalf("integrations_identity.go no longer builds a %s literal; this guard needs updating", name)
		}
		if count := installed[name]; count != 1 {
			t.Errorf("%s is built with ArrivalPlaced: placer.arrivalPlaced %d time(s), want exactly 1. Without it %s "+
				"admits every stranger the registration mode admits, and they land in no account.", name, count, what)
		}
	}
}

// The engine's half of an arrival whose role names a client account (Task FX1)
// is wired onto the placer both seams use. Without it the arrival check's role
// arm and the first sign-in's placement by role do nothing, so such an arrival
// waits in the access-request queue as before and nothing ever places it: a
// silent loss no behaviour test on a hand-built placer would see.
func TestTheArrivalRolePlacementIsWired(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "integrations_identity.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	wired := 0
	ast.Inspect(file, func(node ast.Node) bool {
		assign, ok := node.(*ast.AssignStmt)
		if !ok || len(assign.Lhs) != 1 || len(assign.Rhs) != 1 {
			return true
		}
		target, ok := assign.Lhs[0].(*ast.SelectorExpr)
		if !ok || target.Sel.Name != "roles" {
			return true
		}
		if receiver, ok := target.X.(*ast.Ident); !ok || receiver.Name != "placer" {
			return true
		}
		value, ok := assign.Rhs[0].(*ast.SelectorExpr)
		if !ok || value.Sel.Name != "engine" {
			return true
		}
		if app, ok := value.X.(*ast.Ident); ok && app.Name == "a" {
			wired++
		}
		return true
	})
	if wired != 1 {
		t.Errorf("integrations_identity.go assigns placer.roles = a.engine %d time(s), want exactly 1: without it an arrival "+
			"whose role names a client account is never placed there", wired)
	}
}
