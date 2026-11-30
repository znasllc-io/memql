package memql

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

// AN INVITATION FROM PRIMARY STAFF PLACES NOBODY IN A CLIENT ACCOUNT THEY DO
// NOT MANAGE (client approval, Task B12). An invitation is checked at issue,
// and one issued before that check shipped, or by somebody the account has
// removed since, is still redeemable: the membership its acceptance writes is
// judged by the store, against the person the invitation recorded as its
// issuer (addedBy), as the account stands at that moment.

// redeemed is an invitation's acceptance as the store receives it: an active
// membership of group for user, of origin invitation, naming issuer as the
// person who added them, written the way the groups integration writes one
// (internal origin, without the account access mutation key). accountID is
// what the row records; the store reads the group's own account.
func redeemed(t *testing.T, e *MemQLEngine, group, accountID, user, issuer string) error {
	t.Helper()
	encoded, err := json.Marshal(map[string]any{
		"groupId": conceptIdentityGroup + ":" + group, "userId": conceptIdentityUser + ":" + user, "accountId": accountID,
		"ownerUserId": "", "status": "active", "origin": "invitation", "addedBy": issuer,
	})
	require.NoError(t, err)
	node := memorynodes.MemoryNode{ID: conceptIdentityGroupMembership + ":" + group + "-" + user, Concept: conceptIdentityGroupMembership, Type: memorynodes.NodeTypeObject, CreatedAt: time.Now().UTC().Add(time.Second), CreatedBy: "invitation-test", Schema: json.RawMessage(`{}`), Payload: encoded}
	err = newBunStore(e.database()).InsertMemoryNode(auth.ContextWithInternalOrigin(context.Background()), &node)
	e.InvalidateCacheForConcept(conceptIdentityGroupMembership)
	return err
}

const invitationRefused = "account_invitation_refused: the person who sent this invitation is not a manager of this account"

func TestAnOldInvitationFromOutsideTheAccountPlacesNobody(t *testing.T) {
	e := approvalFixture(t)
	client := conceptAccount + ":client"

	// dev is primary staff and in no account.
	require.ErrorContains(t, redeemed(t, e, "acct-client", client, "stranger", "dev"), invitationRefused)
	require.Nil(t, membershipRow(t, e, "acct-client", "stranger"), "nothing was stored")
	require.Equal(t, auth.AccountRole(""), inAccountOf(t, e, "client", "stranger"))
	require.ErrorContains(t, redeemed(t, e, "acct-client", client, "stranger", conceptIdentityUser+":dev"), invitationRefused, "either spelling of the issuer")
	require.ErrorContains(t, redeemed(t, e, "acct-client", "", "stranger", "dev"), invitationRefused, "the group's account decides, not what the row says")
	seedGroup(t, e, "client-reviewers", "Reviewers", "custom", "client")
	require.ErrorContains(t, redeemed(t, e, "client-reviewers", client, "stranger", "dev"), invitationRefused, "a custom group of the client is the client's")

	// A place below Admin manages nobody; Admin does.
	placeStaff(t, e, "client", "adm", auth.AccountMember)
	require.ErrorContains(t, redeemed(t, e, "acct-client", client, "stranger", "adm"), invitationRefused)
	placeStaff(t, e, "client", "adm", auth.AccountAdmin)
	seedPrincipal(t, e, "invited-by-adm", auth.Role("viewer"))
	require.NoError(t, redeemed(t, e, "acct-client", client, "invited-by-adm", "adm"))

	// primary-owner holds the previous owner's Developer place, above Admin.
	require.NoError(t, redeemed(t, e, "acct-client", client, "stranger", "primary-owner"))
	require.Equal(t, auth.AccountViewer, inAccountOf(t, e, "client", "stranger"))

	// An issuer who is not primary staff is judged as before: the account's
	// owner, and one of its own people at a role below Admin (who sent it,
	// say, before the account lowered them).
	seedPrincipal(t, e, "invited-by-owner", auth.Role("viewer"))
	require.NoError(t, redeemed(t, e, "acct-client", client, "invited-by-owner", "client-owner"))
	require.Equal(t, auth.AccountViewer, inAccountOf(t, e, "client", "invited-by-owner"))
	require.Equal(t, auth.AccountViewer, inAccountOf(t, e, "client", "member"), "precondition: the client's Viewer")
	seedPrincipal(t, e, "invited-by-member", auth.Role("viewer"))
	require.NoError(t, redeemed(t, e, "acct-client", client, "invited-by-member", "member"))

	// A group of no account is no client's.
	seedGroup(t, e, "loose", "Loose", "custom", "")
	require.NoError(t, redeemed(t, e, "loose", "", "stranger", "dev"))
}

// The decision is read from rows when the invitation is accepted, on whichever
// replica accepts it: an issuer the account's owner removes stops placing
// anybody, and the people their invitations already placed stay.
func TestTheOwnerRemovingAnIssuerEndsTheirPendingInvitations(t *testing.T) {
	a, b, _, _, _ := livenessEngines(t)
	t.Cleanup(a.cache.close)
	t.Cleanup(b.cache.close)
	seedHierarchy(t, a)
	seedPrincipal(t, a, "accepted", auth.Role("viewer"))
	client := conceptAccount + ":client"
	require.NoError(t, redeemed(t, b, "acct-client", client, "accepted", "primary-owner"))

	_, err := accessChange(t, a, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"primary-owner"}, "remove": true})
	require.NoError(t, err)
	require.Equal(t, auth.AccountRole(""), inAccountOf(t, b, "client", "primary-owner"))

	require.ErrorContains(t, redeemed(t, b, "acct-client", client, "stranger", "primary-owner"), invitationRefused, "accepted on the other replica after the removal")
	require.Nil(t, membershipRow(t, b, "acct-client", "stranger"))
	require.Equal(t, auth.AccountViewer, inAccountOf(t, b, "client", "accepted"), "removing the issuer removes nobody they placed")
}
