package accounts

import (
	"context"
	"errors"
	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/memql"
)

var errAccountAccess = errors.New("account_access_refused: this operation requires access from the account")

func (i *Integration) allowed(ctx context.Context, account, part string) bool {
	return account != "" && i.accountAccess != nil && i.accountAccess(ctx, account, part)
}

func (i *Integration) mayPlace(ctx context.Context, concept, id string) bool {
	return i.unassignedAccess != nil && i.unassignedAccess(ctx, concept, id)
}

func (i *Integration) mayInspectConflict(ctx context.Context, concept, id string, candidates []string, part string) bool {
	if !i.mayPlace(ctx, concept, id) {
		return false
	}
	for _, account := range candidates {
		if !i.allowed(ctx, account, part) {
			return false
		}
	}
	return true
}

func bulkPersonID(ctx context.Context) string {
	id, _ := auth.RequirePersonSession(ctx)
	return id
}

// Inventory includes complete per-kind counts and historical version counts.
// Within its existing bounded snapshot, refuse a mixed primary inventory.
func visiblePrimaryInventory(ctx context.Context, q memql.AccountQuerier, counts []memql.AccountKindCount) error {
	requester := bulkPersonID(ctx)
	for _, kind := range counts {
		if kind.Rows == 0 {
			continue
		}
		err := memql.AccountKindVersions(ctx, q, primaryAccount, kind.Concept, func(n memorynodes.MemoryNode, _ bool) error {
			if !memql.PrimaryAccountVersionReadable(requester, n) {
				return errAccountAccess
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}
