package identity

import (
	"go/ast"
	"go/parser"
	"go/token"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/znasllc-io/memql/core/repowalk"
)

// EVERY BEARER ROUTE OF THE IDENTITY NODE REFUSES A SESSION FOR A DEPLOYABLE,
// BY CONSTRUCTION.
//
// A session for a deployable is a token of its own kind (its own audience).
// VerifyAccessToken, which every identity route asks, refuses it. That is
// only a property of the whole module while nothing in it verifies a token
// another way, so this reads the module's source and pins the ways there
// are:
//
//   - VerifyWorkAccessToken, the one function that accepts a deployable's
//     token, has one caller (the plan approval's bearer check);
//   - VerifyBearer, which accepts either kind and says which, is the other
//     nodes' verifier and is called only inside its own package;
//   - verifySigned, which both exported methods share, is called by them
//     alone;
//   - a token is parsed in three functions and no fourth.
//
// A route that parsed a bearer by hand, or took the either-kind verifier
// because it was nearer, would read a deployable's token as the person's
// MemQL OS session, which is the hole this replaced. It lands here instead.
//
// Behaviour: TestADeployableSessionIsItsOwnKindOfToken (verifier),
// TestIdentitysBearerRoutesRefuseADeployableSession and
// TestOnlyThePlanApprovalRoutesVerifyADeployablesToken (http).
func TestEveryIdentityBearerRouteRefusesADeployableSession(t *testing.T) {
	callers := map[string][]string{}
	fset := token.NewFileSet()
	err := filepath.WalkDir(".", func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			// The one skip list every repository walker shares (memql#3678). A
			// worktree checked out below this directory is a second copy of the
			// module, and every caller in it would be found twice.
			if repowalk.SkipDir(d.Name()) {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			return nil
		}
		file, err := parser.ParseFile(fset, path, nil, 0)
		if err != nil {
			return err
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			where := filepath.ToSlash(path) + ":" + fn.Name.Name
			seen := map[string]bool{}
			note := func(name string) {
				if !seen[name] {
					seen[name] = true
					callers[name] = append(callers[name], where)
				}
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				sel, ok := n.(*ast.SelectorExpr)
				if !ok {
					return true
				}
				switch sel.Sel.Name {
				case "VerifyWorkAccessToken", "VerifyBearer", "verifySigned":
					note(sel.Sel.Name)
				case "ParseWithClaims", "ParseUnverified":
					note("parses a token")
				case "Parse":
					// jwt.Parse, not url.Parse or time.Parse.
					if pkg, ok := sel.X.(*ast.Ident); ok && pkg.Name == "jwt" {
						note("parses a token")
					}
				}
				return true
			})
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}

	for what, want := range map[string][]string{
		"VerifyWorkAccessToken": {"http/pair.go:requireWorkBearer"},
		"verifySigned":          {"jwt.go:VerifyAccessToken", "jwt.go:VerifyWorkAccessToken"},
		"parses a token": {
			// this issuer's own tokens, held to one audience by its callers
			"jwt.go:verifySigned",
			// an upstream provider's ID token at sign-in, never a bearer
			"oidc/idtoken.go:VerifyIDToken",
			// the other nodes' verifier, which holds the audience to the
			// destination itself
			"verifier/verifier.go:verifyJWT",
		},
	} {
		got := callers[what]
		sort.Strings(got)
		if strings.Join(got, "\n") != strings.Join(want, "\n") {
			t.Errorf("%s in:\n  %s\nwant exactly:\n  %s\n"+
				"A deployable's session is refused by every identity route because each one asks VerifyAccessToken.\n"+
				"A new way to verify or parse a token has to say which kind of session it takes before it is added here.",
				what, strings.Join(got, "\n  "), strings.Join(want, "\n  "))
		}
	}
	for _, where := range callers["VerifyBearer"] {
		if !strings.HasPrefix(where, "verifier/") {
			t.Errorf("%s calls VerifyBearer, which accepts a session for a deployable as well as a MemQL OS one.\n"+
				"An identity route asks Issuer.VerifyAccessToken; the one that serves a deployable's page asks\n"+
				"requireWorkBearer (component/identity/http).", where)
		}
	}
	if len(callers["VerifyBearer"]) == 0 {
		t.Error("no caller of VerifyBearer was found at all: this test no longer reads the verifier package, so it proves nothing about it")
	}
}
