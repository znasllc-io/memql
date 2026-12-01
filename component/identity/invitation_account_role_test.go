package identity

import (
	"context"
	"slices"
	"testing"
)

// invitation_account_role_test.go -- the account an invitation names and the
// role it gives there (client approval design, steps 2 and 4; Task C3), as the
// identity node reads them back. The engine decides an accepted invitation from
// its own read of the row (component/memql account_invitation_accept.go), but
// the node's groups placer learns from these two fields that the engine places
// the account's own group at the role, and leaves it alone
// (app/groups_placement.go). A field the shape leaves out or the lift drops
// reads as "names no account role": the groups placer would then write its own
// membership of that group over the engine's place, with no error. So the
// chain is pinned the way the binding hash's is (invitation_binding_test.go):
// from the store's own query to the shape the tree declares, and through the
// lift.

// TestInvitationLookupsProjectTheAccountAndItsRole: both lookups run queries
// whose shape carries accountId and accountRole.
func TestInvitationLookupsProjectTheAccountAndItsRole(t *testing.T) {
	for _, tc := range []struct {
		name string
		call func(s *Store)
	}{
		{"LookupInvitationByTokenHash", func(s *Store) {
			_, _ = s.LookupInvitationByTokenHash(context.Background(), "a-token-hash")
		}},
		{"LookupInvitationById", func(s *Store) {
			_, _ = s.LookupInvitationById(context.Background(), bindTestInvitationId)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &bindingEngine{}
			tc.call(&Store{Engine: e})
			calls := e.calls()
			if len(calls) != 1 {
				t.Fatalf("%s made %d engine call(s), want 1: %v", tc.name, len(calls), calls)
			}
			name := calledConstruct(t, calls[0])
			paths := shapePathsOfQuery(t, name)
			for _, field := range []string{"accountId", "accountRole"} {
				if !slices.Contains(paths, field) {
					t.Errorf("%s runs %s, whose shape projects %v -- no %s, so every invitation reads as "+
						"one that names no account role", tc.name, name, paths, field)
				}
			}
		})
	}
}

// TestInvitationLookupsLiftTheAccountAndItsRole: the lift keeps both, the
// account bare (the row stores the canonical reference, and the groups placer
// matches the account's own group by its bare id), and an invitation that names
// neither lifts two empty strings.
func TestInvitationLookupsLiftTheAccountAndItsRole(t *testing.T) {
	// The engine stores the account canonical, and today under the identity
	// domain's own `account` concept, which the relationship's bare target
	// binds first (dsl/identity/concepts.memql, the note on group.accountId):
	// either spelling lifts to the bare id.
	named := func(account string) map[string]string {
		row := boundRow(bindTestHash)
		row["accountId"], row["accountRole"] = account, "owner"
		return row
	}
	for _, tc := range []struct {
		name              string
		row               map[string]string
		account, roleName string
	}{
		{"an owner invitation, as the engine stores it", named("v1:identity:account:acme"), "acme", "owner"},
		{"an owner invitation, under the client registry's spelling", named("v1:accounts:account:acme"), "acme", "owner"},
		{"an ordinary invitation", boundRow(bindTestHash), "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, lookup := range []func(s *Store) (*InvitationRow, error){
				func(s *Store) (*InvitationRow, error) {
					return s.LookupInvitationByTokenHash(context.Background(), "a-token-hash")
				},
				func(s *Store) (*InvitationRow, error) {
					return s.LookupInvitationById(context.Background(), bindTestInvitationId)
				},
			} {
				row, err := lookup(&Store{Engine: &bindingEngine{row: tc.row}})
				if err != nil || row == nil {
					t.Fatalf("lookup: row=%v err=%v", row, err)
				}
				if row.AccountId != tc.account || row.AccountRole != tc.roleName {
					t.Errorf("lifted AccountId=%q AccountRole=%q, want %q and %q", row.AccountId, row.AccountRole, tc.account, tc.roleName)
				}
			}
		})
	}
}

// TestTheInvitationListsProjectTheAccountAndItsRole: the operator reads of
// invitations (the Users app's pending list, the Accounts ledger's rollup)
// carry the account and the role it gives, so a surface can say what an
// invitation gives and a re-send can name them again (Task E1).
func TestTheInvitationListsProjectTheAccountAndItsRole(t *testing.T) {
	for _, query := range []string{"pendingUserInvitations", "invitationsForAccount"} {
		paths := shapePathsOfQuery(t, query)
		for _, field := range []string{"accountId", "accountRole"} {
			if !slices.Contains(paths, field) {
				t.Errorf("%s projects %v -- no %s", query, paths, field)
			}
		}
	}
}
