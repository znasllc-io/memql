package magiclink

// stepup_invitation_db_test.go -- a magic link issued under an invitation
// spends it when it completes (review R4, finding 3), against a REAL engine.
//
// The step-up of an owner or admin invitation (component/identity/web,
// acceptViaStepUp), the sign-in page's invitation form and the API all issue a
// magic link that carries an invitation. Before, Finish never read it: the
// invitee was created as a reader, the invitation stayed pending, and neither
// of the account's questions was asked, so a primary-account Admin invitation
// (whose cluster role is admin since every invitation names its account)
// landed its person as a reader in no account.
//
// Real engine, because what decides here is the engine's: the invitation row
// as adminops writes it, the account's acceptability and place
// (component/memql, account_invitation_accept.go), the accepted stamp's
// @serverOnly mutation, and the relationship canonicalization of the link
// row's invitationId. The seams are wired to the engine as the identity node
// wires them (app/groups_placement.go). The primary account's row is written
// here naming this test's owner, as component/identity/invitation's real-engine
// tests do, and every version written after the test began is removed.

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/database/dbtest"
	concept "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/adminops"
	"github.com/znasllc-io/memql/component/identity/invitation"
	memqlengine "github.com/znasllc-io/memql/component/memql"
)

// stepUpCast is a cluster with a primary owner, the issuer and verifier on a
// real engine, and the seams the identity node wires.
type stepUpCast struct {
	eng      *memqlengine.MemQLEngine
	db       *bun.DB
	store    *identity.Store
	svc      *adminops.Service
	issuer   *Issuer
	verifier *Verifier
	system   context.Context
	owner    string // the primary owner's bare id
	asOwner  context.Context
	stamp    string
	placed   []string // the calls the groups placer received
}

func newStepUpCast(t *testing.T) *stepUpCast {
	t.Helper()
	dsn := dbtest.DSN()
	db := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dsn))), pgdialect.New())
	if err := db.PingContext(context.Background()); err != nil {
		dbtest.Unreachable(t, "magic-link invitation real-engine DB test", dsn, err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := memqlengine.LoadUnifiedConcepts(nil); err != nil {
		t.Fatalf("LoadUnifiedConcepts: %v", err)
	}
	eng, err := memqlengine.New(db)
	require.NoError(t, err)
	eng.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	require.NoError(t, eng.Init(concept.DefaultRegistry()))

	began := time.Now().UTC()
	c := &stepUpCast{eng: eng, db: db, system: identity.ContextWithSystemCredentialActor(context.Background())}
	c.store = &identity.Store{Engine: eng, Logger: eng.Logger}
	c.stamp = strconv.FormatInt(time.Now().UnixNano(), 10)
	c.owner = "r4-owner-" + c.stamp
	require.NoError(t, c.store.CreateUserOnFirstLogin(c.system, c.owner, "Owner", c.owner+"@example.test", "owner", false, identity.UserProfileSeed{}))
	// Everything this test leaves behind: the users it made and what their
	// sign-ins wrote, the invitations and links, the places, and every
	// version of the primary account's row written since it began (its own
	// seed and the access revision a place advances).
	t.Cleanup(func() {
		ctx := context.Background()
		var users []string
		require.NoError(t, db.NewRaw(`SELECT DISTINCT id FROM "MemoryNodes" WHERE concept = 'v1:identity:user' AND payload->>'primaryEmail' LIKE ?`, "%"+c.stamp+"%").Scan(ctx, &users))
		for _, id := range users {
			_, err := db.ExecContext(ctx, `DELETE FROM "MemoryNodes" WHERE concept IN ('v1:identity:authCode', 'v1:identity:identity', 'v1:identity:groupMembership') AND payload->>'userId' = ?`, id)
			require.NoError(t, err)
		}
		for _, q := range []struct {
			sql  string
			args []any
		}{
			{`DELETE FROM "MemoryNodes" WHERE concept IN ('v1:identity:user', 'v1:identity:invitation', 'v1:identity:magicLinkRequest') AND payload::text LIKE ?`, []any{"%" + c.stamp + "%"}},
			{`DELETE FROM "MemoryNodes" WHERE id = ? AND "createdAt" >= ?`, []any{"v1:accounts:account:self", began}},
		} {
			_, err := db.ExecContext(ctx, q.sql, q.args...)
			require.NoError(t, err)
		}
	})
	seedPrimaryAccount(t, db, "v1:identity:user:"+c.owner)

	c.svc, err = adminops.New(&adminops.Service{
		Engine:          eng,
		Audit:           &identity.SlogAuditLogger{Logger: eng.Logger},
		Logger:          eng.Logger,
		IdentityBaseURL: func(context.Context) string { return "https://identity.example.test" },
	})
	require.NoError(t, err)
	c.asOwner = auth.ContextWithToken(auth.ContextWithAccess(context.Background(), &auth.AccessContext{
		UserId: "v1:identity:user:" + c.owner, PrimaryEmail: c.owner + "@example.test", Role: auth.RoleOwner,
	}), &auth.TokenInfo{Subject: "v1:identity:user:" + c.owner})

	cfg := identity.Config{BaseURL: "https://identity.example.test", MagicLinkTTL: 10 * time.Minute}
	c.issuer = &Issuer{Cfg: cfg, Store: c.store, Logger: eng.Logger}
	c.verifier = &Verifier{Cfg: cfg, Store: c.store, Logger: eng.Logger,
		OnUserProvisioned: func(context.Context, string, string, bool) { c.placed = append(c.placed, "first-sign-in") },
		// As the identity node wires them (app/groups_placement.go): the engine
		// answers and places, the groups placer is recorded.
		Invitation: invitation.AcceptDeps{
			AccountAcceptable: func(ctx context.Context, row *identity.InvitationRow) error {
				return eng.AccountInvitationAcceptable(ctx, row.ID)
			},
			PlaceInAccount: func(ctx context.Context, userId string, row *identity.InvitationRow) {
				if err := eng.AcceptAccountInvitation(ctx, row.ID, userId); err != nil {
					t.Errorf("the engine could not place the invitee: %v", err)
				}
			},
			PlaceInGroups: func(context.Context, string, *identity.InvitationRow) { c.placed = append(c.placed, "groups") },
		},
	}
	return c
}

// seedPrimaryAccount writes a version of the primary account's row naming
// owner (the cast's cleanup removes it).
func seedPrimaryAccount(t *testing.T, db *bun.DB, owner string) {
	t.Helper()
	_, err := db.ExecContext(context.Background(),
		`INSERT INTO "MemoryNodes" (id,"createdAt","createdBy",concept,type,schema,payload,provenance) VALUES (?,?,'test-fixture','v1:accounts:account','object','{}',?,'{"kind":"system","name":"test-fixture"}')`,
		"v1:accounts:account:self", time.Now().UTC().Truncate(time.Microsecond),
		`{"name":"Primary","ownerUserId":"`+owner+`","status":"active","domainStatus":"unverified"}`)
	require.NoError(t, err)
}

// invite issues an invitation as the primary owner and returns its token and row.
func (c *stepUpCast) invite(t *testing.T, in adminops.UserInvitation) (string, *identity.InvitationRow) {
	t.Helper()
	issued := c.svc.IssueUserInvitation(c.asOwner, in)
	require.True(t, issued.OK, "code=%d %s", issued.Code, issued.ErrorMessage)
	u, err := url.Parse(issued.InvitationURL)
	require.NoError(t, err)
	token := u.Query().Get("code")
	if token == "" {
		token = u.Query().Get("invitation")
	}
	require.NotEmpty(t, token, "the invitation link carries no token: %s", issued.InvitationURL)
	row, err := c.store.LookupInvitationByTokenHash(c.system, invitation.Hash(token))
	require.NoError(t, err)
	require.NotNil(t, row)
	return token, row
}

// link issues the magic link the step-up issues (component/identity/web,
// acceptViaStepUp): to the invited address, carrying the token, an admin
// session.
func (c *stepUpCast) link(t *testing.T, email, token string) string {
	t.Helper()
	out, err := c.issuer.Issue(c.system, IssueInput{Email: email, InvitationId: token, AdminSession: true, SourceIP: "203.0.113.7", UserAgent: "test"})
	require.NoError(t, err)
	require.NotEmpty(t, out.RequestId)
	return out.RequestId
}

func (c *stepUpCast) user(t *testing.T, email string) *identity.UserRow {
	t.Helper()
	u, err := c.store.LookupUserByEmail(c.system, email)
	require.NoError(t, err)
	return u
}

func (c *stepUpCast) invitationNow(t *testing.T, id string) *identity.InvitationRow {
	t.Helper()
	row, err := c.store.LookupInvitationById(c.system, id)
	require.NoError(t, err)
	require.NotNil(t, row)
	return row
}

// An Admin invitation into the primary account takes the step-up, and its link
// completes it: the invitee is an admin, the invitation is accepted, and the
// engine places them in the primary account at Admin. The link row names the
// invitation by its row id and holds no token.
func TestAStepUpLinkCompletesTheInvitationItWasIssuedUnder(t *testing.T) {
	c := newStepUpCast(t)
	invitee := "r4-admin-" + c.stamp + "@example.test"
	token, inv := c.invite(t, adminops.UserInvitation{Email: invitee, Role: "admin", AccountId: "self"})
	require.True(t, invitation.RequiresStepUp(inv.Role), "an Admin invitation into the primary account must take the step-up, or this test drives the wrong path")

	requestId := c.link(t, invitee, token)
	ml, err := c.store.LookupMagicLinkById(c.system, requestId)
	require.NoError(t, err)
	require.Equal(t, memqlengine.BareShortId(inv.ID), memqlengine.BareShortId(ml.InvitationId), "the link names the invitation it was issued under")
	require.NotContains(t, ml.InvitationId, invitation.TokenPrefix, "the link row holds the invitation's token, a live credential at rest")

	res, err := c.verifier.Finish(c.system, FinishInput{RequestId: requestId, SourceIP: "203.0.113.7", UserAgent: "test"})
	require.NoError(t, err)
	require.True(t, res.NewUser)

	u := c.user(t, invitee)
	require.NotNil(t, u, "the step-up made nobody")
	require.Equal(t, "admin", u.Role, "the step-up gave the invitee a role other than the invitation's")
	require.Equal(t, memqlengine.BareShortId(u.ID), memqlengine.BareShortId(res.UserId))

	spent := c.invitationNow(t, inv.ID)
	require.Equal(t, "accepted", spent.Status, "the step-up left the invitation pending")

	var role, origin string
	require.NoError(t, c.db.QueryRowContext(context.Background(),
		`SELECT payload->>'organizationRole', payload->>'origin' FROM "MemoryNodes" WHERE id = ? ORDER BY "createdAt" DESC LIMIT 1`,
		"v1:identity:groupMembership:acct-self-"+memqlengine.BareShortId(u.ID)).Scan(&role, &origin))
	require.Equal(t, "admin", role, "the engine did not place the invitee in the primary account at the invitation's role")
	require.Equal(t, "invitation", origin)
	require.Equal(t, []string{"groups"}, c.placed, "the invitation's groups were not placed, or the first-sign-in placement ran besides them")

	_, err = c.verifier.Finish(c.system, FinishInput{RequestId: requestId})
	require.ErrorIs(t, err, ErrTokenAlreadyUsed)
}

// An invitation withdrawn after its link was sent is not spent by the link:
// nothing is written, and the link is not consumed.
func TestALinkWhoseInvitationWasWithdrawnWritesNothing(t *testing.T) {
	c := newStepUpCast(t)
	invitee := "r4-withdrawn-" + c.stamp + "@example.test"
	token, inv := c.invite(t, adminops.UserInvitation{Email: invitee, Role: "admin", AccountId: "self"})
	requestId := c.link(t, invitee, token)
	withdrawn := c.svc.RevokeUserInvitation(c.asOwner, inv.ID)
	require.True(t, withdrawn.OK, "code=%d %s", withdrawn.Code, withdrawn.ErrorMessage)

	_, err := c.verifier.Finish(c.system, FinishInput{RequestId: requestId})
	require.ErrorIs(t, err, ErrInvitationNotAcceptable)
	require.ErrorIs(t, err, invitation.ErrNotRedeemable)
	require.Nil(t, c.user(t, invitee), "a withdrawn invitation's link made somebody")
	ml, err := c.store.LookupMagicLinkById(c.system, requestId)
	require.NoError(t, err)
	require.True(t, ml.ConsumedAt.IsZero(), "a refused link was consumed")
	require.Empty(t, c.placed)
}

// An owner invitation whose inviter is no longer the primary owner lapses
// (component/memql, AccountInvitationAcceptable). Its link, here from the
// sign-in page's invitation form, refuses with nothing written, and the lapse
// is the identity package's re-export of the engine's answer, so the page can
// say so.
func TestALinkWhoseInvitationLapsedWritesNothing(t *testing.T) {
	c := newStepUpCast(t)
	clientOwner := "r4-client-owner-" + c.stamp
	require.NoError(t, c.store.CreateUserOnFirstLogin(c.system, clientOwner, "Client", clientOwner+"@example.test", "viewer", false, identity.UserProfileSeed{}))
	account := "r4-acme-" + c.stamp
	dbtest.SeedClientAccount(t, c.db.DB, account, "Acme", clientOwner)
	t.Cleanup(func() {
		_, err := c.db.ExecContext(context.Background(), `DELETE FROM "MemoryNodes" WHERE id = ?`, "v1:accounts:account:"+account)
		require.NoError(t, err)
	})
	invitee := "r4-new-owner-" + c.stamp + "@example.test"
	token, _ := c.invite(t, adminops.UserInvitation{Email: invitee, AccountId: account, AccountRole: "owner"})
	requestId := c.link(t, invitee, token)
	// The primary account now names somebody who holds no owner role, so it
	// names no primary owner, and the inviter is not one.
	seedPrimaryAccount(t, c.db, "v1:identity:user:"+clientOwner)

	_, err := c.verifier.Finish(c.system, FinishInput{RequestId: requestId})
	require.ErrorIs(t, err, ErrInvitationNotAcceptable)
	require.ErrorIs(t, err, identity.ErrInvitationLapsed)
	require.Nil(t, c.user(t, invitee), "a lapsed invitation's link made somebody")
}

// An address that already has a user signs in as it is: an invitation creates
// a person and never changes one, so its role is not given and it is not spent.
func TestAnInvitationLinkForAnExistingPersonSignsThemInAsTheyAre(t *testing.T) {
	c := newStepUpCast(t)
	invitee := "r4-existing-" + c.stamp + "@example.test"
	token, inv := c.invite(t, adminops.UserInvitation{Email: invitee, Role: "admin", AccountId: "self"})
	require.NoError(t, c.store.CreateUserOnFirstLogin(c.system, "r4-existing-"+c.stamp, "Existing", invitee, "viewer", false, identity.UserProfileSeed{}))
	requestId := c.link(t, invitee, token)

	res, err := c.verifier.Finish(c.system, FinishInput{RequestId: requestId})
	require.NoError(t, err)
	require.False(t, res.NewUser)
	require.Equal(t, "viewer", c.user(t, invitee).Role, "an invitation changed an existing person's role")
	require.Equal(t, "pending", c.invitationNow(t, inv.ID).Status)
	require.Empty(t, c.placed)
	require.True(t, strings.HasSuffix(res.UserId, "r4-existing-"+c.stamp))
}
