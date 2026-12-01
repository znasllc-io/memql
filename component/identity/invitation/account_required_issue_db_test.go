package invitation_test

// account_required_issue_db_test.go -- every invitation names its account,
// against a REAL engine (client approval design, step 4, D3; Task E1).
//
// The rules are adminops' and their unit tests drive an engine double
// (component/identity/adminops, account_required_test.go). A double answers
// the roster and the groups as a case sets them; what only real rows can show
// is that the People tab's invitation, which names its account by carrying the
// account's own group, reaches the roster of the right account as its inviter,
// passes the group check against the group row as the engine stores it (its
// account in the accounts domain's canonical spelling), and lands on the
// invitation row with the account and the role in it.

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/database/dbtest"
	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/adminops"
	"github.com/znasllc-io/memql/component/identity/invitation"
)

func TestAClientsOwnerInvitesThroughTheAccountsOwnGroup(t *testing.T) {
	eng, db := realEngine(t)
	store := &identity.Store{Engine: eng, Logger: discardLogger()}
	system := identity.ContextWithSystemCredentialActor(context.Background())

	// Digits only: the ids below go through short-id canonicalization.
	stamp := strconv.FormatInt(time.Now().UnixNano(), 10)
	owner, account := "e1-client-owner-"+stamp, "e1-acme-"+stamp
	require.NoError(t, store.CreateUserOnFirstLogin(system, owner, owner, owner+"@example.test", "viewer", false, identity.UserProfileSeed{}))
	t.Cleanup(func() {
		_, err := db.ExecContext(context.Background(), `DELETE FROM "MemoryNodes" WHERE id = ?`, "v1:identity:user:"+owner)
		require.NoError(t, err)
	})
	// acme, owned by its own person: a viewer of the cluster, whose whole
	// authority in acme is the ownership acme gives them.
	dbtest.SeedClientAccount(t, db.DB, account, "Acme", owner)

	svc, err := adminops.New(&adminops.Service{
		Engine:          eng,
		Audit:           &identity.SlogAuditLogger{Logger: discardLogger()},
		Logger:          discardLogger(),
		IdentityBaseURL: func(context.Context) string { return "https://identity.example.test" },
	})
	require.NoError(t, err)
	asOwner := auth.ContextWithToken(auth.ContextWithAccess(context.Background(), &auth.AccessContext{
		UserId: "v1:identity:user:" + owner, PrimaryEmail: owner + "@example.test", Role: auth.Role("viewer"),
	}), &auth.TokenInfo{Subject: "v1:identity:user:" + owner})

	issue := func(t *testing.T, in adminops.UserInvitation) *identity.InvitationRow {
		t.Helper()
		issued := svc.IssueUserInvitation(asOwner, in)
		require.True(t, issued.OK, "code=%d %s", issued.Code, issued.ErrorMessage)
		row, err := store.LookupInvitationByTokenHash(system, invitation.Hash(tokenFromInvitationURL(t, issued.InvitationURL)))
		require.NoError(t, err)
		require.NotNil(t, row, "the issued invitation is not there")
		t.Cleanup(func() {
			_, err := db.ExecContext(context.Background(), `DELETE FROM "MemoryNodes" WHERE id = ?`, row.ID)
			require.NoError(t, err)
		})
		return row
	}

	t.Run("the account's own group alone", func(t *testing.T) {
		row := issue(t, adminops.UserInvitation{Email: "e1-viewer-" + stamp + "@example.test", Role: "viewer", GroupIds: []string{"acct-" + account}})

		require.Equal(t, account, row.AccountId, "the account its own group names")
		require.Equal(t, "viewer", row.AccountRole)
		require.Equal(t, "viewer", row.Role)
		require.Equal(t, []string{"acct-" + account}, row.GroupIds)
		require.Equal(t, "v1:identity:user:"+owner, row.InviterId)
	})
	t.Run("the account named, a role below its owner's", func(t *testing.T) {
		row := issue(t, adminops.UserInvitation{Email: "e1-developer-" + stamp + "@example.test", AccountId: account, AccountRole: "developer"})

		require.Equal(t, account, row.AccountId)
		require.Equal(t, "developer", row.AccountRole, "only an account's owner gives Developer, and this inviter is acme's")
		require.Equal(t, []string{"acct-" + account}, row.GroupIds, "the account's own group is added")
	})
	t.Run("no account", func(t *testing.T) {
		refused := svc.IssueUserInvitation(asOwner, adminops.UserInvitation{Email: "e1-nowhere-" + stamp + "@example.test", Role: "viewer"})

		require.False(t, refused.OK)
		require.Equal(t, int32(adminops.CodeInvalidArgument), refused.Code, refused.ErrorMessage)
		require.Equal(t, "identity admin: choose the account this person joins", refused.ErrorMessage)
	})
}
