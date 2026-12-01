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

// requireClientPeopleSeen refuses to list a CLIENT account's people to primary
// staff its own roster does not show them to (client approval design, step 1,
// D14, docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md).
//
// WHY IT EXISTS. requireOrganizationCapability answers whether the caller may
// manage groups, and a cluster operator passes it by role for every account;
// before client approval that was how primary staff stood in every account.
// Who of them sees a client account's people is now the account's own
// question, and the engine answers it in the roster account access returns
// (seesPeople, Task B4): its managers (Admin and above by the role the account
// gave them) and the primary owner, the person the primary account names,
// whose one kept power over a client account he is not in is seeing its
// people (step 2: primaryOwnerInTx, never the role a request carries, so a
// second owner-role person outside the account is refused here). So the
// roster is read before anything is listed, through the same account access
// the five other doors write through, and nothing is listed unless it says
// so. The read takes the account authority lock and loads the account's state,
// which is why it comes after the cheaper guard.
//
// ONLY FOR A PERSON THE CLIENT BOUNDARY JUDGES (memql.ClientBoundaryJudges:
// primary staff). The rule exists to take from them what standing in every
// account gave them, and people the boundary does not judge must not change
// (the controller's ruling on Review R3, finding F3). Everybody else is
// answered by the organization guard alone, as before client approval: a
// client's own people, one below Admin who manages groups by an organization
// role among them, a person whose role is scoped to one organization, the
// operator credential and the cluster acting. Asked of them, the roster
// refused every one, and the OS showed such a manager a list that could not
// be read and a Retry that could not succeed.
//
// For a judged person a refusal from the roster is returned as the account
// gave it, as the other doors return theirs: a person below Admin in the
// account, and somebody it has not added who sets none of its apps. The
// primary account's group is listed as before: there the people are the
// cluster's, and cluster roles keep their meaning. The OS asks this read only
// for a person who is not a cluster operator (GroupPage), to pick the people a
// group may add.
//
// AN ENGINE THAT CANNOT SAY WHOM THE BOUNDARY JUDGES JUDGES EVERYBODY, and A
// NODE WITHOUT THE ACCOUNT ADAPTER LISTS NO JUDGED PERSON A CLIENT'S PEOPLE.
// Production always has both (plugin.go wires engineAdapter, and the engine
// answers); without them the rule would fall back to the capability alone,
// the rule it replaces, so it fails toward listing nobody.
// Regressions: TestGroupPeopleOfAClientAccount,
// TestGroupPeopleIsAsBeforeForPeopleTheBoundaryDoesNotJudge
// (people_boundary_db_test.go); TestGroupPeopleOfAClientAccountAsksTheAccountsRoster
// (people_test.go).
func (i *Integration) requireClientPeopleSeen(ctx context.Context, accountID string) error {
	account := memql.BareShortId(strings.TrimSpace(accountID))
	if account == "" || account == "self" {
		return nil
	}
	if judge, ok := i.store.engine.(clientBoundaryJudge); ok && !judge.ClientBoundaryJudges(ctx) {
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

// clientBoundaryJudge is the engine's answer to whom the client boundary
// judges (memql.MemQLEngine.ClientBoundaryJudges): primary staff. Declared
// here, as accountAccessEngine is, so this package's doubles need not stand up
// an engine; a double that does not answer is judged (requireClientPeopleSeen
// says why that is the safe side).
type clientBoundaryJudge interface {
	ClientBoundaryJudges(ctx context.Context) bool
}

// ClientBoundaryJudges asks the engine the adapter wraps. An engine that does
// not answer judges everybody, for requireClientPeopleSeen's reason.
func (a engineAdapter) ClientBoundaryJudges(ctx context.Context) bool {
	judge, ok := a.engine.(clientBoundaryJudge)
	return !ok || judge.ClientBoundaryJudges(ctx)
}
