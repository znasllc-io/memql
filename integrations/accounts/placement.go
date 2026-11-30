package accounts

// placement.go -- people to place (client approval design,
// docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md,
// step 4, D13): the two calls behind Accounts > People to place.
// accountlessPeople answers the people who are in no account;
// accountlessPlace places one of them in the primary account or a client
// account at a role. The placement itself, its rules, its lock and the notice
// and audit row it writes, is the engine's
// (component/memql/account_placement.go); this file is who may call it.
//
// # Who may call
//
// Both builtins declare @requiresCapability("execute", "app:accounts/placement")
// (dsl/accounts/builtins.memql), seeded on the owner role alone, and the engine
// refuses every other caller before a handler here runs. Each handler then asks
// auth.RequirePersonSession FIRST, before anything is read: the owner deciding,
// in their own signed-in session, never inside a run, from an app session or
// under a badge, with a personal access token, as the operator credential or
// the no-auth shim. A place opens an account's rows to the person, and none of
// those is a person deciding that. The engine then refuses anybody the primary
// account does not name as its owner (account_placement_refused): the part is a
// grant a cluster can give a role it authored, and a second person holding the
// owner role is not the cluster's owner. It asks the session again itself, so
// its rule holds for any caller.
//
// The list asks the same as the act, although it writes nothing: it names
// every person in no account with their address, which is the owner's to read
// before placing them.
//
// # What they answer
//
// accountlessPeople: one row per person, {id, name, email, role, listed}, in
// the engine's order (by name, then by id), and no row when everybody has an
// account. role is the person's cluster role; listed is whether they were in
// no account on the day the list was recorded (account_required.go).
//
// accountlessPlace: one row, {placed: true}, or the engine's refusal in words:
// account_placement_refused (not the cluster's owner, the person no longer
// waiting, Developer in an account he does not own, a role of another
// account, an account whose own group is not there yet), account_role_invalid
// (Owner, or no role of the four), account_owner_required (an account that
// names no owner) or account_unavailable (an account that is not active).
//
// Tests: placement_db_test.go.

import (
	"context"
	"fmt"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/memql"
)

// errPlacementUnavailable answers a call on a node with no engine to place on.
var errPlacementUnavailable = fmt.Errorf("account_placement_unavailable: this node has no engine to place people on")

// AccountlessPlacement is the engine's placement, as the two builtins need it
// (memql.MemQLEngine).
type AccountlessPlacement interface {
	AccountlessPeopleToPlace(ctx context.Context) ([]memql.AccountlessPerson, error)
	PlaceAccountlessPerson(ctx context.Context, userID, accountID string, role auth.AccountRole) error
}

// Placement is the people-to-place half of the accounts plug-in. Its field is
// named apart from the other halves' because Provider embeds them all.
type Placement struct {
	placementEngine AccountlessPlacement
}

// NewPlacement builds the half over the engine's placement. A nil engine is a
// node with no engine to place on, and both calls say so.
func NewPlacement(engine AccountlessPlacement) *Placement {
	return &Placement{placementEngine: engine}
}

// wirePlacement connects the half to the engine the plug-in was handed. A typed
// nil engine is kept out of the interface, where it would read as an engine.
func wirePlacement(pctx memql.PluginContext) *Placement {
	if e, ok := pctx.Engine.(*memql.MemQLEngine); ok && e != nil {
		return NewPlacement(e)
	}
	return NewPlacement(nil)
}

// placementCapabilities are the half's builtins. Nil-safe, so a Provider built
// without this half (a test harness of another half) still registers both
// names, and a call reaches a handler that answers in words.
func (p *Placement) placementCapabilities() []memql.IntegrationCapability {
	return []memql.IntegrationCapability{
		{Name: "accountlessPeople", Description: "The people who are in no account, for the cluster's owner to place. Writes nothing.",
			Handler: p.handleAccountlessPeople, PreserveOrder: true},
		{Name: "accountlessPlace", Description: "Place one person who is in no account in the primary account or a client account, at a role.",
			Handler: p.handleAccountlessPlace,
			ArgsSchema: map[string]string{"userId": "string (required) -- the person.", "accountId": "string (required) -- self or a client account.",
				"role": "string (required) -- developer, admin, member or viewer."}},
	}
}

func (p *Placement) handleAccountlessPeople(ctx context.Context, _ map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	if _, err := auth.RequirePersonSession(ctx); err != nil {
		return nil, err
	}
	if p == nil || p.placementEngine == nil {
		return nil, errPlacementUnavailable
	}
	people, err := p.placementEngine.AccountlessPeopleToPlace(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]memorynodes.MemoryNode, 0, len(people))
	for _, person := range people {
		n, err := node("accountless:"+person.ID, map[string]any{
			"id": person.ID, "name": person.Name, "email": person.Email, "role": person.Role, "listed": person.Listed,
		})
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, nil
}

func (p *Placement) handleAccountlessPlace(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	if _, err := auth.RequirePersonSession(ctx); err != nil {
		return nil, err
	}
	if p == nil || p.placementEngine == nil {
		return nil, errPlacementUnavailable
	}
	userID, _ := args["userId"].(string)
	accountID, _ := args["accountId"].(string)
	role, _ := args["role"].(string)
	// The role as typed: a value that only resembles one of the four is not
	// one, and the engine refuses it in words (account_role_invalid).
	if err := p.placementEngine.PlaceAccountlessPerson(ctx, userID, accountID, auth.AccountRole(role)); err != nil {
		return nil, err
	}
	n, err := node("placed", map[string]any{"placed": true})
	if err != nil {
		return nil, err
	}
	return []memorynodes.MemoryNode{n}, nil
}
