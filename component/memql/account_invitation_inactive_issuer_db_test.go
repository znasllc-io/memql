package memql

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
)

// A DEACTIVATED PRIMARY-STAFF INVITER IS JUDGED AS A REMOVED ONE (final fix
// wave FW-B item 4; review R2 minor 8).
//
// An invitation into a client account is redeemed only while its issuer, when
// primary staff, is one of the account's managers (issuerMayPlace), asked by
// the store of a lifecycle writer's invitation membership and by the
// acceptance itself. The test of "primary staff" was operator(), which needs
// an active person, so an issuer the account removed was refused while the same
// issuer once deactivated as well escaped the question and placed their
// invitee: the stronger removal gave the weaker check. Primary staff are now
// recognised by their stored role whether or not they are active, and an
// inactive person is in no account, so their invitations place nobody.

func TestADeactivatedPrimaryStaffInviterPlacesNobody(t *testing.T) {
	e := boundaryCast(t)
	ctx := context.Background()
	client := conceptAccount + ":client"
	placeStaff(t, e, "client", "adm", auth.AccountAdmin)
	seedPrincipal(t, e, "invited-early", clientOwnerRole)
	seedAcceptedInvitation(t, e, "early", "client", auth.AccountMember, "adm", "invited-early", nil)
	require.NoError(t, e.AcceptAccountInvitation(ctx, "early", "invited-early"))
	require.Equal(t, auth.AccountMember, inAccountOf(t, e, "client", "invited-early"), "precondition: an active manager's invitation places")

	// The account never removed adm; adm is deactivated.
	seedInactivePerson(t, e, "adm", auth.RoleAdmin)
	seedPrincipal(t, e, "invited-late", clientOwnerRole)
	seedAcceptedInvitation(t, e, "late", "client", auth.AccountMember, "adm", "invited-late", nil)
	require.NoError(t, e.AcceptAccountInvitation(ctx, "late", "invited-late"))
	require.Nil(t, membershipRow(t, e, "acct-client", "invited-late"), "a deactivated primary-staff inviter placed somebody")
	require.Equal(t, auth.AccountRole(""), inAccountOf(t, e, "client", "invited-late"))
	lapses := invitationLapseAudits(t, e)
	require.Len(t, lapses, 1)
	require.Equal(t, "account_invitation_lapsed", lapses[0]["action"])
	require.Equal(t, "inviter_not_a_manager", lapseDetail(t, lapses[0])["reason"])

	// The store asks the same of a lifecycle writer's invitation membership.
	seedPrincipal(t, e, "invited-through-the-store", clientOwnerRole)
	require.ErrorContains(t, redeemed(t, e, "acct-client", client, "invited-through-the-store", "adm"), invitationRefused)
	require.Nil(t, membershipRow(t, e, "acct-client", "invited-through-the-store"))

	// A deleted one alike.
	placeStaff(t, e, "client", "dev", auth.AccountAdmin)
	seedAuthorityFixture(t, e, conceptIdentityUser, "dev", map[string]any{
		"displayName": "dev", "primaryEmail": "dev@example.test", "role": string(auth.RoleDeveloper), "active": true, "deleted": true,
	})
	seedPrincipal(t, e, "invited-by-the-deleted", clientOwnerRole)
	require.ErrorContains(t, redeemed(t, e, "acct-client", client, "invited-by-the-deleted", "dev"), invitationRefused)

	// An issuer who is not primary staff is judged as before, deactivated or
	// not: the rule closes a way in for primary staff and changes nothing for
	// a client's own people.
	seedInactivePerson(t, e, "member", clientOwnerRole)
	seedPrincipal(t, e, "invited-by-member", clientOwnerRole)
	require.NoError(t, redeemed(t, e, "acct-client", client, "invited-by-member", "member"))
	require.Equal(t, auth.AccountViewer, inAccountOf(t, e, "client", "invited-by-member"))
}
