package memql

import (
	"context"
	"strings"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

// SiteSandboxMember checks the account currently attached to the deployable.
// A site creator, cluster capability, or an old grant cannot supply membership.
func (e *MemQLEngine) SiteSandboxMember(ctx context.Context, siteID, userID string) bool {
	if e == nil || strings.TrimSpace(userID) == "" || strings.TrimSpace(siteID) == "" {
		return false
	}
	db := e.authorityReader(ctx)
	if db == nil {
		return false
	}
	site, found, err := authorityRow(ctx, db, conceptPlatformSite, BareShortId(siteID))
	if err != nil || !found {
		return false
	}
	accountID, err := BareAccountID(stringFromAny(accountRowPayload(site)["accountId"]))
	if err != nil {
		return false
	}
	account, found, err := authorityRow(ctx, db, conceptAccount, accountID)
	if err != nil || !found || accountRowPayload(account)["status"] != "active" {
		return false
	}
	userID = BareShortId(userID)
	user, found, err := authorityRow(ctx, db, conceptIdentityUser, userID)
	if err != nil || !found || !activeAuthorityUser(accountRowPayload(user)) {
		return false
	}
	// The row owner and primary operators have a role without a group. For a
	// client membership, read just this person's rows and the account's own group.
	state := accountAccessState{account: account, users: map[string]memorynodes.MemoryNode{userID: user}}
	role := state.role(userID)
	if role == "" {
		groupID := "acct-" + accountID
		group, found, err := authorityRow(ctx, db, conceptIdentityGroup, groupID)
		if err != nil || !found {
			return false
		}
		state.groups = map[string]memorynodes.MemoryNode{groupID: group}
		state.members, err = authorityMembershipsForUser(ctx, db, userID)
		if err != nil {
			return false
		}
		role = state.role(userID)
	}
	return role == auth.AccountOwner || role == auth.AccountDeveloper
}
