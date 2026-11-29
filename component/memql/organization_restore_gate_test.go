package memql

import (
	"go/ast"
	"go/parser"
	"go/token"
	"go/types"
	"strings"
	"testing"
)

// AN ORGANIZATION ROW'S OWNER NEVER CHANGES (client approval design record,
// "Nothing changes owner"). executeWrite puts the stored owner back on every
// write to an organization-owned row recorded under an account, whoever writes;
// a condition added to organizationRestore would be a way past it, so its one
// assignment and the one branch that reads it are pinned exactly. The behaviour
// is TestNobodyChangesTheOwnerOfAnOrganizationRow (account_built_kinds_db_test.go).
func TestNoConditionIsAddedToTheOrganizationOwnerRestore(t *testing.T) {
	const restore = `ownerBefore.field != "" && organizationOwnedConcept(conceptMeta.Name) && strings.TrimSpace(stringFromAny(priorPayload["accountId"])) != ""`
	file, err := parser.ParseFile(token.NewFileSet(), "executor_mutation.go", nil, 0)
	if err != nil {
		t.Fatalf("parse executor_mutation.go: %v", err)
	}
	var sets, reads []string
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.AssignStmt:
			for i, lhs := range n.Lhs {
				if id, ok := lhs.(*ast.Ident); ok && id.Name == "organizationRestore" && i < len(n.Rhs) {
					sets = append(sets, types.ExprString(n.Rhs[i]))
				}
			}
		case *ast.IfStmt:
			if cond := types.ExprString(n.Cond); strings.Contains(cond, "organizationRestore") {
				reads = append(reads, cond)
			}
		}
		return true
	})
	if len(sets) != 1 || sets[0] != restore || len(reads) != 1 || reads[0] != "organizationRestore" {
		t.Fatalf("organizationRestore is set as %q and read as %q; want exactly %q, read as a bare `if organizationRestore`. "+
			"An organization row's owner never changes, and a condition added here lets a write move it (design record "+
			"docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md, \"Nothing changes owner\").",
			sets, reads, restore)
	}
}
