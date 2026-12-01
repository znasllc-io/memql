package memql

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
)

// account_owner_invitation_roster_db_test.go -- what the roster says about the
// invitations of an account that may name a role in it, Owner included (client
// approval design, step 2; Task C3), and what an invitation row stores. The
// identity node decides an owner invitation from these answers
// (component/identity/adminops, account_role_invitation.go): at most one pending
// per account, and the screen shows the one that is (Task C5).

// seedRosterInvitation writes one user invitation of the client account's own
// group, pending for a day unless over says otherwise.
func seedRosterInvitation(t *testing.T, e *MemQLEngine, id string, over map[string]any) {
	t.Helper()
	payload := map[string]any{
		"active": true, "kind": "user", "status": "pending", "inviteeRole": "viewer",
		"expiresAt":    time.Now().Add(24 * time.Hour).Format(time.RFC3339Nano),
		"inviteeEmail": id + "@example.test", "inviterId": "primary-owner",
		"groupIds": []string{"acct-client"}, "accountId": "client", "tokenHash": "never-return-" + id,
	}
	for key, value := range over {
		payload[key] = value
	}
	seedAuthorityFixture(t, e, "v1:identity:invitation", id, payload)
}

// rosterInvitations reads the roster of account as user and answers its
// invitations by id, with the pending flag.
func rosterInvitations(t *testing.T, e *MemQLEngine, user string, role auth.Role, account string) (map[string]map[string]any, bool, map[string]any) {
	t.Helper()
	state, err := hierarchyCall(t, e, user, role, account, nil)
	require.NoError(t, err)
	out := map[string]map[string]any{}
	for _, raw := range state["invitations"].([]any) {
		invite := raw.(map[string]any)
		out[invite["id"].(string)] = invite
	}
	pending, isBool := state["ownerInvitationPending"].(bool)
	require.True(t, isBool, "ownerInvitationPending is always answered: %v", state["ownerInvitationPending"])
	return out, pending, state
}

// TestTheRosterListsAnOwnerInvitationAsOne: a pending owner invitation (the
// account's own group, a viewer of the cluster, not yet expired) is listed with
// its account role, and the roster says one is pending, to the primary owner
// who sent it and to the account's own owner, who sees who is invited to
// replace them. An expired or withdrawn one is neither listed nor pending, and
// an ordinary invitation is listed as before with no account role.
func TestTheRosterListsAnOwnerInvitationAsOne(t *testing.T) {
	e, account, _ := hierarchyFixture(t)
	readers := []struct {
		user string
		role auth.Role
	}{{"primary-owner", auth.RoleOwner}, {"client-owner", auth.Role("viewer")}}

	seedRosterInvitation(t, e, "plain-invite", nil)
	for _, reader := range readers {
		invites, pending, state := rosterInvitations(t, e, reader.user, reader.role, account)
		require.False(t, pending, "%s: an ordinary invitation is not an owner one", reader.user)
		require.Equal(t, "", invites["plain-invite"]["accountRole"], "%s: an ordinary invitation names no account role", reader.user)
		require.Equal(t, "Client", state["accountName"], "%s: the roster names its account", reader.user)
	}

	seedRosterInvitation(t, e, "owner-invite", map[string]any{"accountRole": "owner"})
	for _, reader := range readers {
		invites, pending, _ := rosterInvitations(t, e, reader.user, reader.role, account)
		require.True(t, pending, "%s: a pending owner invitation", reader.user)
		require.Equal(t, "owner", invites["owner-invite"]["accountRole"], reader.user)
		require.Len(t, invites, 2, reader.user)
	}

	// Withdrawn: a newer version of the same row.
	seedRosterInvitation(t, e, "owner-invite", map[string]any{"accountRole": "owner", "active": false, "status": "dismissed"})
	invites, pending, _ := rosterInvitations(t, e, "primary-owner", auth.RoleOwner, account)
	require.False(t, pending, "a withdrawn owner invitation is not pending")
	require.NotContains(t, invites, "owner-invite")

	seedRosterInvitation(t, e, "expired-owner-invite", map[string]any{"accountRole": "owner", "expiresAt": time.Now().Add(-time.Minute).Format(time.RFC3339Nano)})
	invites, pending, _ = rosterInvitations(t, e, "primary-owner", auth.RoleOwner, account)
	require.False(t, pending, "an expired owner invitation is not pending")
	require.NotContains(t, invites, "expired-owner-invite")

	// Another account's owner invitation is not this one's.
	seedRosterInvitation(t, e, "other-owner-invite", map[string]any{"accountRole": "owner", "groupIds": []string{"acct-other"}, "accountId": "other"})
	_, pending, _ = rosterInvitations(t, e, "primary-owner", auth.RoleOwner, account)
	require.False(t, pending, "another account's owner invitation")
}

// TestAnOrdinaryInvitationStoresNoAccountRole: createUserInvitation stamps
// accountRole only when given. An invitation that names none stores no key at
// all, because an older engine still serving during a roll rewrites invitation
// rows (the accepted stamp) and refuses a key its concept does not declare
// (memql#5199); one that names a role stores it as given, and the identity
// node's read of one invitation (invitationById, invitationFull) carries it.
//
// On the shared engine, with ids of its own: the read by id goes through the
// one-row scan, which reads the cluster's own table, so the two-engine schema
// of hierarchyFixture cannot serve it. The rows record the primary account,
// which every primary person may file under; a client account the inviter is
// not in is the boundary's question, held by the test below.
func TestAnOrdinaryInvitationStoresNoAccountRole(t *testing.T) {
	e, db, _ := sharedReadMergeEngine(t)
	suffix := fmt.Sprint(time.Now().UnixNano())
	inviter := "c3-inviter-" + suffix
	seedPrincipal(t, e, inviter, auth.RoleOwner)
	ctx := auth.ContextWithInternalOrigin(rankActorCtx(inviter, auth.RoleOwner))
	issue := func(id, tail string) map[string]any {
		t.Helper()
		t.Cleanup(func() {
			_, err := db.ExecContext(context.Background(), `DELETE FROM "MemoryNodes" WHERE id = ?`, "v1:identity:invitation:"+id)
			require.NoError(t, err)
			e.InvalidateCacheForConcept("v1:identity:invitation")
		})
		_, err := e.Execute(ctx, `mutation createUserInvitation(invitationId: "`+id+`", email: "`+id+`@example.test", tokenHash: "hash-`+id+`", expiresAt: "2030-01-01T00:00:00Z", inviterId: "`+inviter+`", inviterName: "inviter@example.test", role: "viewer", groupIds: ["acct-self"], accountId: "self"`+tail+`)`)
		require.NoError(t, err)
		row, found, err := authorityRow(context.Background(), db, "v1:identity:invitation", id)
		require.NoError(t, err)
		require.True(t, found)
		return accountRowPayload(row)
	}

	plainID, namedID := "c3-plain-"+suffix, "c3-named-"+suffix
	plain := issue(plainID, "")
	_, present := plain["accountRole"]
	require.False(t, present, "an invitation that names no account role stores no accountRole key: %v", plain)

	named := issue(namedID, `, accountRole: "viewer"`)
	require.Equal(t, "viewer", named["accountRole"])
	require.Equal(t, "self", BareShortId(stringFromAny(named["accountId"])))

	// Read as the identity node reads one invitation (adminops'
	// ownerInvitationContext): as the deployment, which the client boundary
	// does not judge.
	deployment := auth.ContextWithInternalOrigin(auth.ContextWithSystemActor(context.Background(), "account-owner-invitation"))
	res, err := e.Execute(deployment, `query invitationById(invitationId: "`+namedID+`")`)
	require.NoError(t, err)
	rows := MaterializeRows(res)
	require.Len(t, rows, 1)
	require.Equal(t, "viewer", rows[0]["accountRole"])
}

// TestOnlyTheDeploymentFilesAnOwnerInvitationUnderAnAccountThatRemovedItsInviter:
// an invitation records the client account it is for, so it is a boundary
// kind's row, and the client boundary refuses a primary person every write of
// one under a client account that has not added them: the create, the
// delivery stamp and the withdrawal, internal origin or not. The primary owner
// may replace a client account's owner from outside it (D10), so the identity
// node files and withdraws his owner invitation as the deployment
// (component/identity/adminops, ownerInvitationContext), which the boundary
// does not judge. This pins both halves the identity node relies on: refused
// as him, written as the deployment, with him still its inviter.
func TestOnlyTheDeploymentFilesAnOwnerInvitationUnderAnAccountThatRemovedItsInviter(t *testing.T) {
	e, _, _ := hierarchyFixture(t)
	// third: a client account nobody from the primary side is in.
	seedAccountOwnedBy(t, e, "client-owner", auth.Role("viewer"), "third", "Third")
	seedGroup(t, e, "acct-third", "Third", "account", "third")

	invite := func(id string) string {
		return `mutation createUserInvitation(invitationId: "` + id + `", email: "` + id + `@example.test", tokenHash: "hash-` + id + `", expiresAt: "2030-01-01T00:00:00Z", inviterId: "primary-owner", inviterName: "primary-owner@example.test", role: "viewer", groupIds: ["acct-third"], accountId: "third", accountRole: "owner")`
	}
	asHim := auth.ContextWithInternalOrigin(rankActorCtx("primary-owner", auth.RoleOwner))
	deployment := auth.ContextWithInternalOrigin(auth.ContextWithSystemActor(context.Background(), "account-owner-invitation"))

	_, err := e.Execute(asHim, invite("his"))
	require.ErrorContains(t, err, ErrClientAccountNotJoined.Error(), "the boundary refuses him the row")

	_, err = e.Execute(deployment, invite("deployed"))
	require.NoError(t, err)
	row, found, err := authorityRow(context.Background(), e.database(), "v1:identity:invitation", "deployed")
	require.NoError(t, err)
	require.True(t, found)
	payload := accountRowPayload(row)
	require.Equal(t, "owner", payload["accountRole"])
	require.Equal(t, "third", BareShortId(stringFromAny(payload["accountId"])))
	require.Equal(t, "primary-owner", BareShortId(stringFromAny(payload["inviterId"])), "he is still its inviter")

	stamp := `mutation recordUserInvitationDelivery(invitationId: "deployed", deliveryState: "sent", deliveryError: "")`
	_, err = e.Execute(asHim, stamp)
	require.Error(t, err, "the boundary refuses him the delivery stamp")
	_, err = e.Execute(deployment, stamp)
	require.NoError(t, err)

	withdraw := `mutation revokeUserInvitation(invitationId: "deployed")`
	_, err = e.Execute(asHim, withdraw)
	require.Error(t, err, "the boundary refuses him the withdrawal")
	_, err = e.Execute(deployment, withdraw)
	require.NoError(t, err)
	row, _, err = authorityRow(context.Background(), e.database(), "v1:identity:invitation", "deployed")
	require.NoError(t, err)
	require.Equal(t, false, accountRowPayload(row)["active"])
	require.Equal(t, "sent", accountRowPayload(row)["deliveryState"])
}
