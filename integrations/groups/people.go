package groups

import (
	"context"
	"sort"
	"strings"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/memql"
)

// groupPeople projects only an already-authorized organization's roster. A
// delegated admin never scans global users or looks up arbitrary identities.
func (i *Integration) handleGroupPeople(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	c, err := resolveCaller(ctx)
	if err != nil {
		return nil, err
	}
	g, err := i.requireActiveGroup(ctx, asString(args["groupId"]))
	if err != nil {
		return nil, err
	}
	if err := i.requireOrganizationCapability(ctx, c, g.AccountID, auth.VerbUpdate); err != nil {
		return nil, err
	}
	if g.AccountID == "" {
		return nil, nil
	}
	if err := i.requireClientPeopleSeen(ctx, g.AccountID); err != nil {
		return nil, err
	}
	groups, err := i.store.GroupsForAccount(ctx, g.AccountID)
	if err != nil {
		return nil, err
	}
	ids := map[string]bool{}
	for _, group := range groups {
		if group.Status != StatusActive {
			continue
		}
		members, err := i.store.MembersOfGroup(ctx, group.ID)
		if err != nil {
			return nil, err
		}
		for _, member := range members {
			if member.Status == StatusActive {
				ids[memql.BareShortId(member.UserID)] = true
			}
		}
	}
	ordered := make([]string, 0, len(ids))
	for id := range ids {
		if id != "" {
			ordered = append(ordered, id)
		}
	}
	sort.Strings(ordered)
	if len(ordered) > 100 {
		ordered = ordered[:100]
	}
	var out []memorynodes.MemoryNode
	for _, id := range ordered {
		row, err := i.store.PersonForOrganizationManagement(ctx, id)
		if err != nil {
			return nil, err
		}
		if row == nil {
			continue
		}
		if active, ok := row["active"].(bool); !ok || !active {
			continue
		}
		person := map[string]any{"id": id, "active": true, "status": "active"}
		for _, field := range []string{"displayName", "firstName", "lastName", "primaryEmail", "role"} {
			person[field] = rowString(row, field)
		}
		nodes, err := i.node("groupPeople", person)
		if err != nil {
			return nil, err
		}
		nodes[0].ID = id
		out = append(out, nodes...)
	}
	return out, nil
}

// requireClientPeopleSeen refuses to list a CLIENT account's people to a
// caller its own roster does not show them to (client approval design, step
// 1, D14; Task B13 of docs/superpowers/plans/2026-11-28-client-approval-step-1.md).
//
// WHY IT EXISTS. requireOrganizationCapability answers whether the caller may
// manage groups, and a cluster operator passes it by role for every account;
// before client approval that was how primary staff stood in every account.
// Who sees a client account's people is now the account's own question, and
// the engine answers it in the roster account access returns (seesPeople,
// Task B4): its managers (Admin and above by the role the account gave them)
// and the primary owner, the person the primary account names, whose one kept
// power over a client account he is not in is seeing its people (step 2:
// primaryOwnerInTx, never the role a request carries, so a second owner-role
// person outside the account is refused here). So the roster is read before
// anything is listed, through the same account access the five other doors
// write through, and nothing is listed unless it says so. The read takes the
// account authority lock and loads the account's state, which is why it comes
// after the cheaper guard.
//
// A refusal from the roster itself is returned as the account gave it, as the
// other doors return theirs: a person below Admin in the account, somebody it
// has not added who sets none of its apps, and anybody who is not a signed-in
// person. That includes a client's own person below Admin who manages groups
// by an organization role: they read no roster now, and account access
// already refused every change they would have picked a person for. The
// operator credential is no person in any account, so a client's group
// refuses it here as it does at every other door. The primary account's
// group is listed as before: there the people are the cluster's, and cluster
// roles keep their meaning. The OS asks this read only for a person who is not
// a cluster operator (GroupPage), to pick the people a group may add.
//
// A NODE WITHOUT THE ACCOUNT ADAPTER LISTS NO CLIENT'S PEOPLE. Production
// always has it (plugin.go wires engineAdapter); a node that did not would
// otherwise list them on the capability alone, the rule this replaces.
// Regressions: TestGroupPeopleOfAClientAccount (people_boundary_db_test.go),
// TestGroupPeopleOfAClientAccountAsksTheAccountsRoster (people_test.go).
func (i *Integration) requireClientPeopleSeen(ctx context.Context, accountID string) error {
	account := memql.BareShortId(strings.TrimSpace(accountID))
	if account == "" || account == "self" {
		return nil
	}
	native, ok := i.store.engine.(accountAccessEngine)
	if !ok {
		return refusal(CodeCapabilityMissing, "this node cannot read the client account's own roster, so it lists none of its people")
	}
	roster, err := native.ManageAccount(ctx, account, nil)
	if err != nil {
		return err
	}
	if seen, _ := roster["seesPeople"].(bool); !seen {
		return refusal(CodeCapabilityMissing, "only a manager of this client account, or the primary owner, sees its people")
	}
	return nil
}
