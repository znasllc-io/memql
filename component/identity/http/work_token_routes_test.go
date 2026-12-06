package http

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"sort"
	"strings"
	"testing"
)

// ONE ROUTE FAMILY HERE TAKES A SESSION FOR A DEPLOYABLE, AND A NEW ONE
// CANNOT JOIN IT BY ACCIDENT.
//
// Every bearer route of the identity node acts on the person's account
// itself: it mints a code for any client, a personal access token, a pairing
// code, a passkey. A deployable's page must reach none of them with the
// session it holds, which is why that session is a token of its own kind and
// requireBearer refuses it. The exception is a goal's plan, approved from the
// page the goal runs in. This reads the package's source and holds the whole
// chain from the token to the two handlers, so that admitting a deployable's
// session somewhere else is a change to this list, made on purpose.
//
// The behaviour is held by TestOnlyThePlanApprovalRoutesTakeADeployablesSession;
// the rest of the identity module by
// TestEveryIdentityBearerRouteRefusesADeployableSession (component/identity).
func TestOnlyThePlanApprovalRoutesVerifyADeployablesToken(t *testing.T) {
	callers := map[string][]string{}
	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			seen := map[string]bool{}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				// A call, and a method value handed somewhere to be called
				// later: both reach the function.
				if sel, ok := n.(*ast.SelectorExpr); ok && !seen[sel.Sel.Name] {
					seen[sel.Sel.Name] = true
					callers[sel.Sel.Name] = append(callers[sel.Sel.Name], fn.Name.Name)
				}
				return true
			})
		}
	}
	for callee, want := range map[string][]string{
		// The token of that kind is verified in one function,
		"VerifyWorkAccessToken": {"requireWorkBearer"},
		// which one function calls, after deciding which destination the
		// asking page is,
		"requireWorkBearer": {"passkeyActorAt"},
		// behind two entrances: MemQL OS alone, and the page's own session.
		"passkeyActorAt": {"browserPasskeyActor", "pagePasskeyActor"},
		// The second is the plan approval's, and nothing else's.
		"pagePasskeyActor": {"goalPlanReview", "handleGoalPlanFinish"},
	} {
		got := callers[callee]
		sort.Strings(got)
		if strings.Join(got, ",") != strings.Join(want, ",") {
			t.Errorf("%s is reached from %v, want exactly %v.\n"+
				"A session for a deployable is admitted on the identity node for a goal's plan approval and nothing else.\n"+
				"If a second route really must take one, decide which destination its page is first (passkeyActorAt), say\n"+
				"why in the handler's comment and in docs/internal/ops/harness-decisions.md, then add it here.", callee, got, want)
		}
	}
}
