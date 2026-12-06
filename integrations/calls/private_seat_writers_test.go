package calls

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// private_seat_writers_test.go -- a gate on the SOURCE, beside the behaviour tests of
// private_never_db_test.go. Design record: memql-callkey
// docs/design/2026-12-01-private-rooms.md, "Who may enter".
//
// WHY A SOURCE GATE. A private room's promise is that nothing takes a seat in it except
// through one rule (callrules.DecidePrivateSeat). That holds only while every place that
// writes a seat asks the rule, and asks it before the general admission decision
// (callrules.DecideJoin), so that a refusal comes before anything is counted or written.
// The behaviour tests prove it for the three places that exist. They cannot notice a
// FOURTH place added later, which would seat people in a private call with no test of
// this suite failing. This gate does: it reads the package's own source and fails when a
// seat is written anywhere else, or when one of the three stops asking first.
//
// WHAT TO DO WHEN IT FAILS. If a new function writes a seat, a private call must be
// asked its rule there, from rows read fresh under the call's gates, before DecideJoin
// and before the write (see privateOpeningAllowed, privateJoinAllowed and
// privateSourceAllowed in private_visit.go). Then add the function and its check to
// seatWriters below, and a case to TestTheThreeSeatWritersAskThePrivateSeatRule.

// seatWriters is every function of this package that writes a seat row, and the private
// rule's check it asks first.
var seatWriters = map[string]string{
	"openRoom":      "privateOpeningAllowed",
	"joinGated":     "privateJoinAllowed",
	"startResource": "privateSourceAllowed",
}

// calledName is the name a call expression calls: f(...) or x.y.f(...).
func calledName(call *ast.CallExpr) string {
	switch fun := call.Fun.(type) {
	case *ast.Ident:
		return fun.Name
	case *ast.SelectorExpr:
		return fun.Sel.Name
	}
	return ""
}

// TestOnlyThreePlacesWriteASeatAndEachAsksThePrivateRuleFirst: the functions that call
// createSeat are exactly seatWriters, and in each of them the private rule's check comes
// before the admission decision and before the seat is written.
func TestOnlyThreePlacesWriteASeatAndEachAsksThePrivateRuleFirst(t *testing.T) {
	entries, err := os.ReadDir(".")
	require.NoError(t, err)
	fset := token.NewFileSet()
	type positions struct{ check, decide, write []token.Pos }
	found := map[string]*positions{}
	files := 0
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, parser.SkipObjectResolution)
		require.NoError(t, err)
		files++
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			p := &positions{}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				switch called := calledName(call); {
				case called == "createSeat":
					p.write = append(p.write, call.Pos())
				case called == "DecideJoin":
					p.decide = append(p.decide, call.Pos())
				case called == seatWriters[fn.Name.Name] && called != "":
					p.check = append(p.check, call.Pos())
				}
				return true
			})
			if len(p.write) > 0 {
				require.Nil(t, found[fn.Name.Name], "two functions named %s write a seat", fn.Name.Name)
				found[fn.Name.Name] = p
			}
		}
	}
	require.Greater(t, files, 50, "the package's source was not read from the test's directory")

	writers := []string{}
	for name := range found {
		writers = append(writers, name)
	}
	sort.Strings(writers)
	want := []string{}
	for name := range seatWriters {
		want = append(want, name)
	}
	sort.Strings(want)
	require.Equal(t, want, writers, "the functions that write a seat row changed: a private call's seat rule must be asked wherever a seat is written (this file's note says what to do)")

	for name, p := range found {
		check := seatWriters[name]
		require.Len(t, p.write, 1, "%s writes a seat in more than one place", name)
		require.Len(t, p.check, 1, "%s must ask %s exactly once", name, check)
		require.Len(t, p.decide, 1, "%s must make exactly one admission decision", name)
		at := func(pos token.Pos) string { return fset.Position(pos).String() }
		require.Less(t, p.check[0], p.decide[0], "%s asks %s (%s) after the admission decision (%s)", name, check, at(p.check[0]), at(p.decide[0]))
		require.Less(t, p.decide[0], p.write[0], "%s writes its seat (%s) before the admission decision (%s)", name, at(p.write[0]), at(p.decide[0]))
	}
}
