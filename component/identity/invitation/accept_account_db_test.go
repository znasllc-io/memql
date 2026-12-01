package invitation_test

// accept_account_db_test.go -- the accept seam's account half against a REAL
// engine (client approval design, steps 2 and 4; Task C4). An invitation that
// names a role in an account is asked about before anything is written
// (AcceptDeps.AccountAcceptable), and its invitee is placed after the user row
// and the accepted stamp, before the groups placer runs
// (AcceptDeps.PlaceInAccount). The placing itself is the engine's and is
// tested there (component/memql, account_invitation_accept_db_test.go); this
// file holds what only the seam can get wrong: the order, and that a refusal
// leaves nothing behind.
//
// The cast is owner_invitation_issue_db_test.go's: the primary owner, a client
// account owned by its own person that the primary owner is not in, and an
// owner invitation issued through adminops, as the portal issues it. The
// primary account's row names this test's owner (seedPrimaryAccountNaming) for
// the reason that file gives.

import (
	"context"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/database/dbtest"
	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/adminops"
	"github.com/znasllc-io/memql/component/identity/enrolment"
	"github.com/znasllc-io/memql/component/identity/invitation"
	memqlengine "github.com/znasllc-io/memql/component/memql"
)

// ownerInvitationCast is a pending owner invitation, issued by the primary
// owner for a client account he is not in.
type ownerInvitationCast struct {
	eng                  *memqlengine.MemQLEngine
	db                   *bun.DB
	store                *identity.Store
	enrolments           *enrolment.Store
	system               context.Context
	primary, clientOwner string // bare user ids
	account              string // bare account id
	invitee, token       string // the invited address and the plaintext token
}

func issueOwnerInvitation(t *testing.T, tag string) ownerInvitationCast {
	t.Helper()
	eng, db := realEngine(t)
	c := ownerInvitationCast{
		eng: eng, db: db,
		store:      &identity.Store{Engine: eng, Logger: discardLogger()},
		enrolments: &enrolment.Store{Engine: eng, Logger: discardLogger()},
		system:     identity.ContextWithSystemCredentialActor(context.Background()),
	}
	stamp := strconv.FormatInt(time.Now().UnixNano(), 10)
	c.primary, c.clientOwner = "c4-"+tag+"-primary-"+stamp, "c4-"+tag+"-client-owner-"+stamp
	c.account = "c4-" + tag + "-acme-" + stamp
	c.invitee = "c4-" + tag + "-new-owner-" + stamp + "@example.test"
	for _, p := range []struct{ id, role string }{{c.primary, "owner"}, {c.clientOwner, "viewer"}} {
		require.NoError(t, c.store.CreateUserOnFirstLogin(c.system, p.id, p.id, p.id+"@example.test", p.role, false, identity.UserProfileSeed{}))
		id := "v1:identity:user:" + p.id
		t.Cleanup(func() {
			_, err := db.ExecContext(context.Background(), `DELETE FROM "MemoryNodes" WHERE id = ?`, id)
			require.NoError(t, err)
		})
	}
	seedPrimaryAccountNaming(t, db, "v1:identity:user:"+c.primary)
	dbtest.SeedClientAccount(t, db.DB, c.account, "Acme", c.clientOwner)
	removeWhatTheAcceptanceWrites(t, c)

	svc, err := adminops.New(&adminops.Service{
		Engine:          eng,
		Audit:           &identity.SlogAuditLogger{Logger: discardLogger()},
		Logger:          discardLogger(),
		IdentityBaseURL: func(context.Context) string { return "https://identity.example.test" },
	})
	require.NoError(t, err)
	asHim := auth.ContextWithToken(auth.ContextWithAccess(context.Background(), &auth.AccessContext{
		UserId: "v1:identity:user:" + c.primary, PrimaryEmail: c.primary + "@example.test", Role: auth.RoleOwner,
	}), &auth.TokenInfo{Subject: "v1:identity:user:" + c.primary})
	issued := svc.IssueUserInvitation(asHim, adminops.UserInvitation{Email: c.invitee, AccountId: c.account, AccountRole: "owner"})
	require.True(t, issued.OK, "code=%d %s", issued.Code, issued.ErrorMessage)
	c.token = tokenFromInvitationURL(t, issued.InvitationURL)
	row, err := c.store.LookupInvitationByTokenHash(c.system, invitation.Hash(c.token))
	require.NoError(t, err)
	require.NotNil(t, row)
	t.Cleanup(func() {
		_, err := db.ExecContext(context.Background(), `DELETE FROM "MemoryNodes" WHERE id = ?`, row.ID)
		require.NoError(t, err)
	})
	return c
}

// removeWhatTheAcceptanceWrites removes, when the test ends, the rows an
// accepted owner invitation writes on this shared database: the invitee's user
// row and enrolment token, the account's memberships and newer versions, the
// change's audit row and its notices.
func removeWhatTheAcceptanceWrites(t *testing.T, c ownerInvitationCast) {
	t.Helper()
	t.Cleanup(func() {
		ctx := context.Background()
		if u, err := c.store.LookupUserByEmail(c.system, c.invitee); err == nil && u != nil {
			_, err := c.db.ExecContext(ctx, `DELETE FROM "MemoryNodes" WHERE concept = 'v1:identity:enrolmentToken' AND payload->>'userId' = ?`, u.ID)
			require.NoError(t, err)
			_, err = c.db.ExecContext(ctx, `DELETE FROM "MemoryNodes" WHERE id = ?`, u.ID)
			require.NoError(t, err)
		}
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`DELETE FROM "MemoryNodes" WHERE id = ?`, []any{"v1:accounts:account:" + c.account}},
			{`DELETE FROM "MemoryNodes" WHERE concept = 'v1:identity:groupMembership' AND id LIKE ?`, []any{"v1:identity:groupMembership:acct-" + c.account + "-%"}},
			{`DELETE FROM "MemoryNodes" WHERE concept = 'v1:identity:auditEvent' AND payload->>'targetId' = ?`, []any{c.account}},
			{`DELETE FROM account_notice WHERE account_id IN (?, ?)`, []any{c.account, "v1:accounts:account:" + c.account}},
		} {
			_, err := c.db.ExecContext(ctx, q.sql, q.args...)
			require.NoError(t, err)
		}
	})
}

// Default 7, through the seam: an owner invitation whose inviter is no longer
// the primary owner is refused before anything is written. No user row is
// made, nothing is placed, and the invitation stays pending, so nothing about
// it has to be undone.
func TestALapsedOwnerInvitationIsRefusedWithNothingWritten(t *testing.T) {
	c := issueOwnerInvitation(t, "lapsed")
	// The primary account now names somebody who holds no owner role, so it
	// names no primary owner, and the inviter is not one.
	seedPrimaryAccountNaming(t, c.db, "v1:identity:user:"+c.clientOwner)

	placed := []string{}
	deps := invitation.AcceptDeps{
		Store: c.store, Enrolments: c.enrolments, InternalEmail: func(string) bool { return false },
		AccountAcceptable: func(ctx context.Context, row *identity.InvitationRow) error {
			return c.eng.AccountInvitationAcceptable(ctx, row.ID)
		},
		PlaceInAccount: func(context.Context, string, *identity.InvitationRow) { placed = append(placed, "account") },
		PlaceInGroups:  func(context.Context, string, *identity.InvitationRow) { placed = append(placed, "groups") },
	}
	_, err := invitation.Accept(c.system, deps, c.token, "203.0.113.7")
	require.ErrorIs(t, err, memqlengine.ErrAccountInvitationLapsed)
	require.Empty(t, placed, "a refused accept placed somebody")
	u, err := c.store.LookupUserByEmail(c.system, c.invitee)
	require.NoError(t, err)
	require.Nil(t, u, "a refused accept wrote a user row")
	row, err := c.store.LookupInvitationByTokenHash(c.system, invitation.Hash(c.token))
	require.NoError(t, err)
	require.True(t, row.Active)
	require.Equal(t, "pending", row.Status, "a refused accept spent the invitation")
}

// The order the accept seam promises: the account is asked about before the
// user row exists, the person is placed in it after the user row and the
// accepted stamp, and the groups placer runs after that. Wired to the real
// engine, the accepted owner invitation makes the invitee the account's
// owner, so the seam hands the engine what it needs to find the invitation
// and its invitee.
func TestAcceptCallsThePlacementAfterTheUserRow(t *testing.T) {
	c := issueOwnerInvitation(t, "order")
	userExists := func(ctx context.Context) bool {
		t.Helper()
		u, err := c.store.LookupUserByEmail(ctx, c.invitee)
		require.NoError(t, err)
		return u != nil
	}
	calls := []string{}
	deps := invitation.AcceptDeps{
		Store: c.store, Enrolments: c.enrolments, InternalEmail: func(string) bool { return false },
		AccountAcceptable: func(ctx context.Context, row *identity.InvitationRow) error {
			calls = append(calls, "acceptable")
			require.False(t, userExists(ctx), "the account was asked about after the user row was written")
			require.Equal(t, c.account, row.AccountId)
			require.Equal(t, "owner", row.AccountRole)
			return c.eng.AccountInvitationAcceptable(ctx, row.ID)
		},
		PlaceInAccount: func(ctx context.Context, userId string, row *identity.InvitationRow) {
			calls = append(calls, "account")
			require.True(t, userExists(ctx), "the person was placed before their user row was written")
			current, err := c.store.LookupInvitationByTokenHash(ctx, invitation.Hash(c.token))
			require.NoError(t, err)
			require.Equal(t, "accepted", current.Status, "the person was placed before the invitation was spent")
			require.NoError(t, c.eng.AcceptAccountInvitation(ctx, row.ID, userId))
		},
		PlaceInGroups: func(context.Context, string, *identity.InvitationRow) { calls = append(calls, "groups") },
	}
	out, err := invitation.Accept(c.system, deps, c.token, "203.0.113.7")
	require.NoError(t, err)
	require.Equal(t, []string{"acceptable", "account", "groups"}, calls)

	var owner string
	require.NoError(t, c.db.QueryRowContext(context.Background(),
		`SELECT payload->>'ownerUserId' FROM "MemoryNodes" WHERE id = ? ORDER BY "createdAt" DESC LIMIT 1`, "v1:accounts:account:"+c.account).Scan(&owner))
	require.Equal(t, memqlengine.BareShortId(out.UserId), memqlengine.BareShortId(owner), "the accepted owner invitation did not make the invitee the owner")
	var kept, origin string
	require.NoError(t, c.db.QueryRowContext(context.Background(),
		`SELECT payload->>'organizationRole', payload->>'origin' FROM "MemoryNodes" WHERE id = ? ORDER BY "createdAt" DESC LIMIT 1`,
		"v1:identity:groupMembership:acct-"+c.account+"-"+c.clientOwner).Scan(&kept, &origin))
	require.Equal(t, "developer", kept, "the previous owner stays as a Developer (D12)")
	require.Equal(t, "transfer", origin)
}
