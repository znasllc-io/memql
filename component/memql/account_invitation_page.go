package memql

import (
	"context"
	"fmt"
)

// AccountInvitationAccountName answers the name of the account an invitation
// names a role in, for the page the invitation's link opens, and "" for an
// invitation that names no account role (client approval design, steps 2 and
// 4; review R4, finding 4). The page says "Ada has invited you to join Acme as
// Admin" as the invitation's email does (component/identity/emailsender,
// accountSentence), instead of the cluster role the invitation carries, which
// for a new owner and every client's invitee is viewer.
//
// Read from the engine's own rows (authorityRow), the invitation first, as
// AccountInvitationAcceptable reads them: the identity node lifts only the
// token's row, and the account's row is not readable under the anonymous
// visitor the page serves. The name reaches only the holder of a live
// invitation's link, whom its email already told; the identity node asks only
// for a valid invitation (app/integrations_identity.go, the resolver), and a
// dead one names nobody. An account that is gone answers "" with no error: the
// page then says "an account", and whether the invitation can still be
// accepted is AccountInvitationAcceptable's question, asked when it is.
func (e *MemQLEngine) AccountInvitationAccountName(ctx context.Context, invitationID string) (string, error) {
	if e == nil || e.database() == nil {
		return "", errAccountInvitationUnavailable
	}
	db := e.database()
	row, found, err := authorityRow(ctx, db, conceptIdentityInvitation, invitationID)
	if err != nil {
		return "", fmt.Errorf("account_invitation_unreadable: %w", err)
	}
	if !found {
		return "", errAccountInvitationUnknown
	}
	inv := accountRowPayload(row)
	if stringFromAny(inv["accountRole"]) == "" {
		return "", nil
	}
	account, found, err := authorityRow(ctx, db, conceptAccount, BareShortId(stringFromAny(inv["accountId"])))
	if err != nil {
		return "", fmt.Errorf("account_invitation_unreadable: %w", err)
	}
	if !found {
		return "", nil
	}
	return stringFromAny(accountRowPayload(account)["name"]), nil
}
