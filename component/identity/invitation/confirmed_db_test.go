package invitation_test

// confirmed_db_test.go -- the confirmed accept, the half of spending an
// invitation the magic-link verifier uses when a link issued under one
// completes (confirmed.go; review R4, finding 3), against a REAL engine. The
// whole sign-in is tested in component/identity/magiclink
// (stepup_invitation_db_test.go); this file holds what only this package
// decides: the invitation is read again by id and must still be spendable FOR
// THE ADDRESS THE LINK WAS MAILED TO, the checks write nothing, and the writes
// are Accept's.

import (
	"context"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/adminops"
	"github.com/znasllc-io/memql/component/identity/invitation"
)

func TestAConfirmedAcceptSpendsOnlyForTheInvitedAddress(t *testing.T) {
	eng, db := realEngine(t)
	store := &identity.Store{Engine: eng, Logger: discardLogger()}
	system := identity.ContextWithSystemCredentialActor(context.Background())
	stamp := strconv.FormatInt(time.Now().UnixNano(), 10)
	owner := "fwd-owner-" + stamp
	invitee := "fwd-invitee-" + stamp + "@example.test"
	require.NoError(t, store.CreateUserOnFirstLogin(system, owner, "Owner", owner+"@example.test", "owner", false, identity.UserProfileSeed{}))
	t.Cleanup(func() {
		_, err := db.ExecContext(context.Background(), `DELETE FROM "MemoryNodes" WHERE concept IN ('v1:identity:user', 'v1:identity:invitation') AND payload::text LIKE ?`, "%"+stamp+"%")
		require.NoError(t, err)
	})
	seedPrimaryAccountNaming(t, db, "v1:identity:user:"+owner)
	svc, err := adminops.New(&adminops.Service{
		Engine:          eng,
		Audit:           &identity.SlogAuditLogger{Logger: discardLogger()},
		Logger:          discardLogger(),
		IdentityBaseURL: func(context.Context) string { return "https://identity.example.test" },
	})
	require.NoError(t, err)
	asOwner := auth.ContextWithToken(auth.ContextWithAccess(context.Background(), &auth.AccessContext{
		UserId: "v1:identity:user:" + owner, PrimaryEmail: owner + "@example.test", Role: auth.RoleOwner,
	}), &auth.TokenInfo{Subject: "v1:identity:user:" + owner})
	issued := svc.IssueUserInvitation(asOwner, adminops.UserInvitation{Email: invitee, Role: "developer", AccountId: "self"})
	require.True(t, issued.OK, "code=%d %s", issued.Code, issued.ErrorMessage)
	row, err := store.LookupInvitationByTokenHash(system, invitation.Hash(tokenFromInvitationURL(t, issued.InvitationURL)))
	require.NoError(t, err)

	calls := []string{}
	deps := invitation.AcceptDeps{
		Store: store, InternalEmail: func(string) bool { return false },
		AccountAcceptable: func(context.Context, *identity.InvitationRow) error { calls = append(calls, "acceptable"); return nil },
		PlaceInAccount:    func(context.Context, string, *identity.InvitationRow) { calls = append(calls, "account") },
		PlaceInGroups:     func(context.Context, string, *identity.InvitationRow) { calls = append(calls, "groups") },
	}

	_, err = invitation.PrepareConfirmed(system, deps, row.ID, "somebody-else-"+stamp+"@example.test")
	require.ErrorIs(t, err, invitation.ErrNotRedeemable, "an invitation was made spendable for an address it does not name")
	_, err = invitation.PrepareConfirmed(system, deps, "no-such-invitation-"+stamp, invitee)
	require.ErrorIs(t, err, invitation.ErrNotRedeemable)
	require.Empty(t, calls, "a refused confirmed accept asked the account about the invitation")

	confirmed, err := invitation.PrepareConfirmed(system, deps, row.ID, strings.ToUpper(invitee))
	require.NoError(t, err, "an address differing only in letter case is the invited address")
	require.Equal(t, "developer", confirmed.Role())
	require.Equal(t, []string{"acceptable"}, calls)
	u, err := store.LookupUserByEmail(system, invitee)
	require.NoError(t, err)
	require.Nil(t, u, "the checks wrote a user row")

	require.NoError(t, confirmed.Spend(system, "fwd-user-"+stamp, "Invitee"))
	require.Equal(t, []string{"acceptable", "account", "groups"}, calls)
	u, err = store.LookupUserByEmail(system, invitee)
	require.NoError(t, err)
	require.NotNil(t, u)
	require.Equal(t, "developer", u.Role)
	spent, err := store.LookupInvitationById(system, row.ID)
	require.NoError(t, err)
	require.Equal(t, "accepted", spent.Status)

	_, err = invitation.PrepareConfirmed(system, deps, row.ID, invitee)
	require.ErrorIs(t, err, invitation.ErrNotRedeemable, "a spent invitation was made spendable again")
}
