package invitation_test

// owner_invitation_issue_db_test.go -- the primary owner invites a new owner
// for a client account that has not added him, and withdraws that invitation,
// against a REAL engine (client approval design, step 2, D10; Task C3).
//
// The rules are adminops' and their unit tests drive an engine double
// (component/identity/adminops, account_role_invitation_test.go). A double has
// no client boundary, and the boundary is what decides this path: the
// invitation records the client account, its own group is a boundary kind's
// row, and the boundary keeps a primary person from reading or filing a row
// under a client account that has not added them, internal origin or not. D10
// lets the primary owner replace a client account's owner from outside it, so
// the identity node reads that group, files the invitation, stamps its
// delivery verdict and withdraws it as the deployment (ownerInvitationContext).
// Only a real engine can show that every one of those steps gets through.
//
// THE PRIMARY ACCOUNT'S ROW is written here, naming this test's owner, because
// the primary owner is whom it names (primaryOwnerOf): on a shared database
// other owner-role people may exist, and "the one owner" would then be nobody.
// The version is removed when the test ends. The db-tests lane runs packages
// one at a time (GOFLAGS=-p=1), so no other package reads it meanwhile.

import (
	"context"
	"encoding/json"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/database/dbtest"
	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/adminops"
	"github.com/znasllc-io/memql/component/identity/invitation"
)

// seedPrimaryAccountNaming writes a version of the primary account's row that
// names owner, removed when the test ends.
func seedPrimaryAccountNaming(t *testing.T, db *bun.DB, owner string) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{"name": "Primary", "ownerUserId": owner, "status": "active", "domainStatus": "unverified"})
	require.NoError(t, err)
	at := time.Now().UTC().Truncate(time.Microsecond)
	_, err = db.ExecContext(context.Background(),
		`INSERT INTO "MemoryNodes" (id,"createdAt","createdBy",concept,type,schema,payload,provenance) VALUES (?,?,'test-fixture','v1:accounts:account','object','{}',?,'{"kind":"system","name":"test-fixture"}')`,
		"v1:accounts:account:self", at, string(payload))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := db.ExecContext(context.Background(), `DELETE FROM "MemoryNodes" WHERE id = ? AND "createdAt" = ?`, "v1:accounts:account:self", at)
		require.NoError(t, err)
	})
}

func TestThePrimaryOwnerInvitesANewOwnerFromOutsideTheAccount(t *testing.T) {
	eng, db := realEngine(t)
	store := &identity.Store{Engine: eng, Logger: discardLogger()}
	system := identity.ContextWithSystemCredentialActor(context.Background())

	// Digits only: the ids below go through short-id canonicalization.
	stamp := strconv.FormatInt(time.Now().UnixNano(), 10)
	primary, clientOwner := "c3-primary-"+stamp, "c3-client-owner-"+stamp
	account := "c3-acme-" + stamp
	invitee := "c3-new-owner-" + stamp + "@example.test"
	for _, p := range []struct{ id, role string }{{primary, "owner"}, {clientOwner, "viewer"}} {
		require.NoError(t, store.CreateUserOnFirstLogin(system, p.id, p.id, p.id+"@example.test", p.role, false, identity.UserProfileSeed{}))
		id := "v1:identity:user:" + p.id
		t.Cleanup(func() {
			_, err := db.ExecContext(context.Background(), `DELETE FROM "MemoryNodes" WHERE id = ?`, id)
			require.NoError(t, err)
		})
	}
	seedPrimaryAccountNaming(t, db, "v1:identity:user:"+primary)
	// acme, owned by its own person; the primary owner is not in it.
	dbtest.SeedClientAccount(t, db.DB, account, "Acme", clientOwner)

	svc, err := adminops.New(&adminops.Service{
		Engine:          eng,
		Audit:           &identity.SlogAuditLogger{Logger: discardLogger()},
		Logger:          discardLogger(),
		IdentityBaseURL: func(context.Context) string { return "https://identity.example.test" },
	})
	require.NoError(t, err)
	// His own operator session as the stream resolves it: an actor the client
	// boundary judges by his stored role, an owner's.
	asHim := auth.ContextWithToken(auth.ContextWithAccess(context.Background(), &auth.AccessContext{
		UserId: "v1:identity:user:" + primary, PrimaryEmail: primary + "@example.test", Role: auth.RoleOwner,
	}), &auth.TokenInfo{Subject: "v1:identity:user:" + primary})

	issued := svc.IssueUserInvitation(asHim, adminops.UserInvitation{Email: invitee, AccountId: account, AccountRole: "owner"})
	require.True(t, issued.OK, "code=%d %s", issued.Code, issued.ErrorMessage)

	row, err := store.LookupInvitationByTokenHash(system, invitation.Hash(tokenFromInvitationURL(t, issued.InvitationURL)))
	require.NoError(t, err)
	require.NotNil(t, row, "the issued invitation is not there")
	t.Cleanup(func() {
		_, err := db.ExecContext(context.Background(), `DELETE FROM "MemoryNodes" WHERE id = ?`, row.ID)
		require.NoError(t, err)
	})
	require.Equal(t, account, row.AccountId)
	require.Equal(t, "owner", row.AccountRole)
	require.Equal(t, "viewer", row.Role, "a new owner lands as a viewer of the cluster")
	require.Equal(t, []string{"acct-" + account}, row.GroupIds)
	require.Equal(t, "v1:identity:user:"+primary, row.InviterId, "he is its inviter")

	// The delivery verdict reached the row: the stamp after the create is the
	// deployment's too, or the boundary would have refused it in silence.
	var deliveryState string
	require.NoError(t, db.QueryRowContext(context.Background(),
		`SELECT payload->>'deliveryState' FROM "MemoryNodes" WHERE id = ? ORDER BY "createdAt" DESC LIMIT 1`, row.ID).Scan(&deliveryState))
	require.Equal(t, "not_attempted", deliveryState)

	withdrawn := svc.RevokeUserInvitation(asHim, row.ID)
	require.True(t, withdrawn.OK, "code=%d %s", withdrawn.Code, withdrawn.ErrorMessage)
	after, err := store.LookupInvitationByTokenHash(system, invitation.Hash(tokenFromInvitationURL(t, issued.InvitationURL)))
	require.NoError(t, err)
	require.False(t, after.Active, "the owner invitation was not withdrawn")
	require.Equal(t, "dismissed", after.Status)
}
