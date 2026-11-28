package clustere2e

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"
	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/database/dbtest"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/memql"
)

// A badge identifies the staff member even at a reader terminal. An old
// membership is insufficient consent; a current client grant is bounded by
// the terminal credential, including when the request travels to another node.
func TestBadgeRespectsClientConsentAndTerminalCeiling(t *testing.T) {
	dsn := isolatedReplicaDSN(t)
	db := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dsn))), pgdialect.New())
	t.Cleanup(func() { _ = db.Close() })
	_, err := memql.LoadUnifiedConcepts(nil)
	require.NoError(t, err)
	e, err := memql.New(db)
	require.NoError(t, err)
	require.NoError(t, e.Init(memorynodes.DefaultRegistry()))
	systemActor := auth.SystemActor("badge-account-fixture")
	system := auth.ContextWithInternalOrigin(auth.ContextWithAccess(context.Background(), systemActor))
	system = auth.ContextWithToken(system, &auth.TokenInfo{Subject: systemActor.UserId})
	_, err = e.Execute(system, `insert("v1:identity:user",id="operator",payload={"primaryEmail":"operator@example.test","displayName":"Operator","role":"developer","active":true})`)
	require.NoError(t, err)
	_, err = e.Execute(system, `insert("v1:identity:user",id="client-owner",payload={"primaryEmail":"client@example.test","displayName":"Client","role":"writer","active":true})`)
	require.NoError(t, err)
	for _, account := range []string{"approved", "legacy"} {
		dbtest.SeedClientAccount(t, db.DB, account, account, "client-owner", "app:calendar")
	}
	_, err = e.Execute(system, `mutation writeGroupMembership(membershipId:"acct-legacy-operator",groupId:"acct-legacy",userId:"operator",origin:"added",status:"active",accountId:"legacy")`)
	require.NoError(t, err)
	owner := auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: "client-owner", Role: auth.RoleWriter})
	owner = auth.ContextWithToken(owner, &auth.TokenInfo{Subject: "client-owner"})
	_, err = e.Execute(owner, `builtin accountAccessUpdate(accountId:"approved",revision:"",operation:"members",userIds:["operator"],role:"developer",apps:["app:calendar"])`)
	require.NoError(t, err)

	keys, err := identity.NewKeyManager(t.TempDir(), "")
	require.NoError(t, err)
	require.NoError(t, keys.Load())
	issuer, err := identity.NewJWTIssuer(keys, identity.Config{Enabled: true, BaseURL: "https://issuer.example.test", JWTAudience: "memql"})
	require.NoError(t, err)
	now := time.Now().UTC()
	bearer, expires, err := issuer.IssueBadgeGrantToken(identity.BadgeGrantIssueInput{UserId: "v1:identity:user:operator", RoleCeiling: "reader", BadgeIdentityId: "v1:identity:identity:test-badge"}, now)
	require.NoError(t, err)
	verified, err := issuer.VerifyAccessToken(bearer, now)
	require.NoError(t, err)
	claims := map[string]any{"sub": verified.Subject, "class": verified.Class, "role_ceiling": verified.RoleCeiling, "exp": expires.Unix()}
	resolver := auth.NewIdentityResolver(auth.QueryRunnerFunc(func(ctx context.Context, q string) (any, error) {
		result, err := e.Execute(ctx, q)
		if err != nil {
			return nil, err
		}
		return result.OutputPayload(), nil
	}), nil)
	access, err := resolver.LoadFromClaims(system, claims)
	require.NoError(t, err)
	require.Equal(t, auth.RoleReader, access.Role)
	direct := auth.ContextWithAccess(auth.ContextWithClaims(context.Background(), claims), access)
	assertion, err := auth.ForwardedAuthorityForUser(access, verified.Class, auth.Role(verified.RoleCeiling), expires, now)
	require.NoError(t, err)
	atReplica, err := auth.VerifyForwardedAuthority(assertion, now)
	require.NoError(t, err)
	forward := auth.BindForwardedContext(context.Background(), assertion.Principal().Claims, atReplica, assertion)
	fullAccess, err := resolver.LoadFromClaims(system, map[string]any{"sub": verified.Subject, "class": "user"})
	require.NoError(t, err)
	full := auth.ContextWithAccess(context.Background(), fullAccess)
	require.True(t, e.OrganizationCapable(full, "approved", auth.VerbUpdate, auth.ResourceData))
	require.False(t, e.MayAccessAccountContent(full, "legacy"))
	for name, ctx := range map[string]context.Context{"direct": direct, "forwarded": forward, "subscription": auth.ContextWithAccess(context.Background(), access), "borrowed": auth.ContextWithUserActor(direct, "operator")} {
		t.Run(name, func(t *testing.T) {
			require.True(t, auth.BadgeCredential(ctx))
			require.False(t, e.MayAccessAccountContent(ctx, "legacy"))
			require.False(t, e.OrganizationCapable(ctx, "legacy", auth.VerbRead, auth.ResourceData))
			require.True(t, e.OrganizationCapable(ctx, "approved", auth.VerbRead, auth.ResourceData))
			require.False(t, e.OrganizationCapable(ctx, "approved", auth.VerbUpdate, auth.ResourceData))
			_, err := e.Execute(ctx, `builtin accountAccess(accountId:"approved")`)
			require.ErrorContains(t, err, "badge_grant_restricted")
			_, err = e.Execute(ctx, `builtin accountAccessUpdate(accountId:"approved",revision:"",operation:"members",userIds:["client-owner"],role:"viewer")`)
			require.ErrorContains(t, err, "badge_grant_restricted")
		})
	}
	wrong := auth.ContextWithUserActor(direct, "client-owner")
	require.ErrorIs(t, wrong.Err(), context.Canceled)
	require.True(t, auth.BadgeCredential(wrong))
}
