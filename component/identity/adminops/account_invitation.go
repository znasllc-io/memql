package adminops

// account_invitation.go -- what an invitation asks the engine about the
// account it names. A client's manager inviting a Viewer through the account's
// own group was decided here by a reading of its own until Task E1 folded it
// into the account-role rule (account_role_invitation.go): every invitation
// names its account now, and the roster's actorRole is the one answer about
// the inviter, as that rule asks it. Such an invitation still needs no cluster
// capability: the role the account gave the inviter authorizes it, reaching the
// account's own groups only (confines). Roles above Viewer are assigned after
// arrival through the account's transactional membership API, or named on the
// invitation within the account's rank rule.

import (
	"context"
	"errors"
	"fmt"

	"github.com/znasllc-io/memql/component/auth"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
)

// accountRoster is the engine's answer about one account, read as the caller
// (builtin accountAccess): the roster an account's People tab reads, reduced
// to what an invitation needs. The engine decides each answer from the rows,
// per request; this package keeps no account state of its own, so it cannot
// disagree with the answer every account-access change is decided by.
type accountRoster struct {
	accountID   string
	accountName string
	// actorRole is the role the account gave the caller, "" for somebody
	// outside it.
	actorRole auth.AccountRole
	// canReplaceOwner is the primary owner on a client account (D10), the one
	// person who invites a new owner for it and withdraws that invitation.
	canReplaceOwner bool
	// ownerInvitationPending says the account already has an owner invitation
	// waiting for its invitee.
	ownerInvitationPending bool
	// groups are the account's own groups, for a reader the roster shows them
	// to (its managers and the primary owner); empty for anybody else.
	groups map[string]bool
}

// accountRoster asks the engine about one account. Deliberately the caller's
// own context, with no internal-origin or synthetic elevation: the engine
// resolves current account authority, and a refusal (somebody the account has
// not added, a person who is not active, an account that is not active) comes
// back as the error, in the engine's words. An answer about another account
// than the one asked is refused, never trusted.
func (s *Service) accountRoster(ctx context.Context, accountID string) (accountRoster, error) {
	result, err := s.Engine.Execute(ctx, fmt.Sprintf("builtin accountAccess(accountId: %s)", langparser.QuoteString(accountID)))
	if err != nil {
		return accountRoster{}, err
	}
	rows := memql.MaterializeRows(result)
	if len(rows) != 1 {
		return accountRoster{}, errors.New("account_access_unreadable: the engine gave no answer about this account")
	}
	state := rows[0]
	if payload, ok := state["payload"].(map[string]any); ok {
		state = payload
	}
	roster := accountRoster{
		accountID:              memql.BareShortId(rowString(state, "accountId")),
		accountName:            rowString(state, "accountName"),
		actorRole:              auth.AccountRole(rowString(state, "actorRole")),
		canReplaceOwner:        state["canReplaceOwner"] == true,
		ownerInvitationPending: state["ownerInvitationPending"] == true,
		groups:                 map[string]bool{},
	}
	if roster.accountID != memql.BareShortId(accountID) {
		return accountRoster{}, errors.New("account_access_unreadable: the engine answered about another account")
	}
	if groups, ok := state["groups"].([]any); ok {
		for _, raw := range groups {
			if g, ok := raw.(map[string]any); ok {
				roster.groups[memql.BareShortId(rowString(g, "id"))] = true
			}
		}
	}
	return roster, nil
}

// confines reports whether every group named is one of the account's own: the
// reach of an authority that is a role in the account and nothing more.
func (r accountRoster) confines(groupIDs []string) bool {
	for _, gid := range groupIDs {
		if !r.groups[memql.BareShortId(gid)] {
			return false
		}
	}
	return true
}
