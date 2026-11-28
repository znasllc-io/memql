package memql

import (
	"context"
	"encoding/json"
	"errors"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	langparser "github.com/znasllc-io/memql/component/language/parser"

	"github.com/znasllc-io/memql/component/auth"
)

// AccountBulkAccess checks the actual account before an administrative tool
// reads directly from storage. Its outer capability gate only opens the tool.
func (e *MemQLEngine) AccountBulkAccess(ctx context.Context, account, part string) bool {
	// These tools enumerate or transfer whole accounts, including kinds outside
	// a member's assigned apps. A scoped member grant cannot authorize that.
	if BareShortId(account) != "self" {
		ac, _ := auth.AccessFromContext(ctx)
		if !actorIsAPerson(ac) {
			return false
		}
		state, err := e.accountAccessFor(ctx, account)
		if err != nil || state.role(ac.UserId) != auth.AccountOwner {
			return false
		}
	}
	return e.MayAccessAccountContent(ctx, account) &&
		e.OrganizationCapable(ctx, account, auth.VerbExecute, "app:accounts/"+part)
}

// An unassigned row has no account that can authorize disclosure. Use its
// stored personal owner until assignment supplies a trustworthy account.
func (e *MemQLEngine) MayPlaceUnassignedRow(ctx context.Context, concept, id string) bool {
	ac, ok := auth.AccessFromContext(ctx)
	if !ok || ac == nil || ac.UserId == "" {
		return false
	}
	meta, err := e.concepts.Get(concept)
	if err != nil || meta == nil || meta.RowAuthz == nil || meta.RowAuthz.Owner == "" {
		return false
	}
	prior, exists, err := e.loadPriorPayload(ctx, meta, id)
	if err != nil || !exists || stringFromAny(prior["accountId"]) != "" {
		return false
	}
	owner := stringFromAny(prior[meta.RowAuthz.Owner])
	return owner != "" && BareShortId(owner) == BareShortId(ac.UserId)
}

// ClientExportOwnerEmail resolves a background notification recipient using
// current client authority, including a transfer or revocation since enqueue.
func (e *MemQLEngine) ClientExportOwnerEmail(ctx context.Context, account string) (string, error) {
	state, err := e.accountAccessFor(ctx, account)
	if err != nil {
		return "", err
	}
	owner := state.owner()
	if owner == "" || state.role(owner) != auth.AccountOwner {
		return "", nil
	}
	return stringArg(accountRowPayload(state.users[owner]), "primaryEmail"), nil
}

// PrimaryAccountVersionReadable checks the actual stored version (including
// observation versions). It deliberately doesn't borrow authority from a
// client for an archive or a move of the primary account.
func PrimaryAccountVersionReadable(requester string, n memorynodes.MemoryNode) bool {
	if requester == "" {
		return false
	}
	if n.Concept == conceptAccountsAccount {
		return BareShortId(n.ID) == "self"
	}
	var p map[string]any
	if json.Unmarshal(n.Payload, &p) != nil || p == nil {
		return false
	}
	if raw := p["accountId"]; raw != nil {
		v, ok := raw.(string)
		if !ok || (v != "" && BareShortId(v) != "self") {
			return false
		}
	}
	if !belongsToDeclFor(n.Concept).AccountScoped() {
		return false
	}
	decl := rowAuthzDeclFor(n.Concept)
	if decl != nil && decl.Tier == langparser.RowAuthzPublic {
		return true
	}
	owner, sharing := "", ""
	if decl != nil {
		owner, sharing = decl.Owner, decl.Account
	}
	expr := primaryContentPredicate(n.Concept, decl, owner, sharing, contentOwnerMatch(owner, requester))
	ok, err := nodeMatchesExpression(n, expr, map[string]map[string]any{n.ID: p})
	return err == nil && ok
}

// A move rewrites all stored versions, not only the current display row.
func (e *MemQLEngine) mayMovePrimaryAccountRow(ctx context.Context, concept, id string) bool {
	ac, _ := auth.AccessFromContext(ctx)
	if !actorIsAPerson(ac) || e == nil || e.database() == nil {
		return false
	}
	found := false
	err := AccountRowVersions(ctx, e.database().DB, concept, []string{id}, func(n memorynodes.MemoryNode, _ bool) error {
		found = true
		if !PrimaryAccountVersionReadable(ac.UserId, n) {
			return errors.New("private primary account row")
		}
		return nil
	})
	return found && err == nil
}
