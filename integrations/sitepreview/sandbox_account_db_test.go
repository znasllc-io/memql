package sitepreview

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/database/dbtest"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
)

func TestSandboxSignInIssuesABrowserSessionForTheAccountOwner(t *testing.T) {
	e, db := parityBoot(t)
	ctx := context.Background()
	suffix := fmt.Sprint(time.Now().UnixNano())
	account, site, host := "shop-"+suffix, "web-"+suffix, "web-"+suffix+".example.test"
	owner, outsider := "v1:identity:user:client-"+suffix, "v1:identity:user:staff-"+suffix
	dbtest.SeedClientAccount(t, db.DB, account, "Sandbox test", memql.BareShortId(owner))
	t.Cleanup(func() {
		_, err := db.DB.ExecContext(ctx, `DELETE FROM "MemoryNodes" WHERE id IN ($1,$2,$3) OR payload->>'siteId' IN ($3,$4)`, owner, outsider, "v1:platform:site:"+site, site)
		require.NoError(t, err)
	})
	signIn := func(user, role string) context.Context {
		_, err := db.DB.ExecContext(ctx, `INSERT INTO "MemoryNodes" (id,"createdAt","createdBy",concept,type,schema,payload) VALUES ($1,NOW(),'sandbox-test','v1:identity:user','object','{}',jsonb_build_object('active',true,'role',$2::text))`, user, role)
		require.NoError(t, err)
		claims := map[string]any{"sub": user, "sid": "v1:identity:authSession:session-" + memql.BareShortId(user), "revocation_epoch": 2}
		resolver := auth.NewIdentityResolver(auth.QueryRunnerFunc(func(ctx context.Context, q string) (any, error) {
			result, err := e.Execute(ctx, q)
			if err != nil {
				return nil, err
			}
			return result.OutputPayload(), nil
		}), nil)
		access, err := resolver.LoadFromClaims(ctx, claims)
		require.NoError(t, err)
		return auth.ContextWithAccess(auth.ContextWithToken(auth.ContextWithClaims(ctx, claims), auth.BuildTokenInfo(claims)), access)
	}
	ownerSession, staffSession := signIn(owner, "viewer"), signIn(outsider, "owner")
	_, err := db.DB.ExecContext(ctx, `INSERT INTO "MemoryNodes" (id,"createdAt","createdBy",concept,type,schema,payload) VALUES ($1,NOW(),'sandbox-test','v1:platform:site','object','{}',jsonb_build_object('ownerUserId',$2::text,'accountId',$3::text,'hostname',$4::text,'kind','spa','status','live','bundleRef','blob://sites/test/v1/'))`, "v1:platform:site:"+site, owner, "v1:accounts:account:"+account, host)
	require.NoError(t, err)
	require.NoError(t, e.RegisterIntegration(NewIntegration(engineAdapter{e}, Config{}, e.Logger)))
	browser, challenge, err := memql.MintPreviewToken()
	require.NoError(t, err)
	query := func(hostname, challenge string) string {
		return fmt.Sprintf("builtin siteSandboxAuthorizeBrowser(siteId: %s, hostname: %s, challenge: %s)", langparser.QuoteString(site), langparser.QuoteString(hostname), langparser.QuoteString(challenge))
	}
	sandbox := "test--" + host
	for _, actor := range []context.Context{staffSession, parityOwner(owner), ctx} {
		_, err = e.Execute(actor, query(sandbox, challenge))
		require.Error(t, err)
	}
	for _, input := range []struct{ host, challenge string }{{host, challenge}, {sandbox, strings.Repeat("z", 64)}} {
		_, err = e.Execute(ownerSession, query(input.host, input.challenge))
		require.Error(t, err)
	}
	readiness, err := e.Execute(ownerSession, fmt.Sprintf("builtin sitePreviewReadiness(siteId:%s)", langparser.QuoteString(site)))
	require.NoError(t, err)
	access := memql.MaterializeRows(readiness)
	require.Len(t, access, 1)
	require.Equal(t, true, access[0]["canVisitSandbox"])
	require.Equal(t, "https://"+sandbox+"/", access[0]["testingUrl"])
	require.NotContains(t, access[0], "storeId")
	require.NotContains(t, access[0], "bundleRef")
	res, err := e.Execute(ownerSession, query(sandbox, challenge))
	require.NoError(t, err)
	rows := memql.MaterializeRows(res)
	require.Len(t, rows, 1)
	u, err := url.Parse(rowString(rows[0], "url"))
	require.NoError(t, err)
	require.Equal(t, sandbox, u.Host)
	require.Equal(t, memql.PreviewEnterPath, u.Path)
	ticket := u.Query().Get(memql.PreviewGrantParam)
	require.True(t, memql.WellFormedPreviewToken(ticket))
	var digest, user string
	err = db.DB.QueryRowContext(ctx, `SELECT payload->>'tokenHash',payload->>'ownerUserId' FROM "MemoryNodes" WHERE id=$1`, "v1:platform:sitePreviewGrant:"+rowString(rows[0], "grantId")).Scan(&digest, &user)
	require.NoError(t, err)
	require.Equal(t, memql.BareShortId(owner), memql.BareShortId(user))
	require.Equal(t, memql.SandboxGrantDigest(sandbox, site, memql.PreviewTokenDigest(browser), ticket), digest)
}
