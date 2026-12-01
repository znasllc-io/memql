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
