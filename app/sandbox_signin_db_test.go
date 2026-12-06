package app

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/edge"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
)

// Exercise the native builtin and the real edge against the same database,
// including a sign-out after the first request has warmed the edge grant cache.
func TestSandboxBrowserClosesWhenItsMemQLSessionEnds(t *testing.T) {
	rig := bootVersionScopeRig(t)
	for _, plugin := range memql.RegisteredPlugins() {
		if plugin.Name == "sitePreview" {
			p, err := plugin.Factory(memql.PluginContext{Engine: rig.eng, Logger: rig.eng.Logger})
			require.NoError(t, err)
			require.NoError(t, rig.eng.RegisterIntegration(p))
		}
	}
	owner := "account-owner-" + rig.account
	subject := "v1:identity:user:" + owner
	session := "v1:identity:authSession:" + rig.account
	sessionRow := map[string]any{"subject": subject, "userId": subject, "expiresAt": time.Now().Add(time.Hour).UTC().Format(time.RFC3339)}
	rig.rawRow(session, "v1:identity:authSession", sessionRow)
	site, host := rig.site(owner, "live")
	sandbox := "test--" + host
	executor := edge.NewEngineExecutor(&EdgeEngineAdapter{Engine: rig.eng})
	gateway := edge.NewHandler(edge.Options{Resolver: edge.NewResolver(executor, time.Second), PreviewExec: executor.(edge.PreviewExecutor)})
	claims := map[string]any{"sub": subject, "sid": session}
	resolver := auth.NewIdentityResolver(auth.QueryRunnerFunc(func(ctx context.Context, q string) (any, error) {
		result, err := rig.eng.Execute(ctx, q)
		if err != nil {
			return nil, err
		}
		return result.OutputPayload(), nil
	}), nil)
	ctx := context.Background()
	person, err := resolver.LoadFromClaims(ctx, claims)
	require.NoError(t, err)
	ctx = auth.ContextWithAccess(auth.ContextWithToken(auth.ContextWithClaims(ctx, claims), auth.BuildTokenInfo(claims)), person)
	visit := func(path string, cookies ...*http.Cookie) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "https://"+sandbox+path, nil)
		for _, c := range cookies {
			req.AddCookie(c)
		}
		w := httptest.NewRecorder()
		gateway.ServeHTTP(w, req)
		return w
	}
	browser, challenge, err := memql.MintPreviewToken()
	require.NoError(t, err)
	proof := &http.Cookie{Name: memql.SandboxBrowserCookie, Value: browser}
	res, err := rig.eng.Execute(ctx, fmt.Sprintf("builtin siteSandboxAuthorizeBrowser(siteId: %s, hostname: %s, challenge: %s)", langparser.QuoteString(site), langparser.QuoteString(sandbox), langparser.QuoteString(challenge)))
	require.NoError(t, err)
	rows := memql.MaterializeRows(res)
	require.Len(t, rows, 1)
	rig.rows = append(rig.rows, "v1:platform:sitePreviewGrant:"+fmt.Sprint(rows[0]["grantId"]))
	entry, err := url.Parse(fmt.Sprint(rows[0]["url"]))
	require.NoError(t, err)
	require.Equal(t, sandbox, entry.Host)
	require.Empty(t, visit(entry.RequestURI()).Result().Cookies())
	cookies := visit(entry.RequestURI(), proof).Result().Cookies()
	require.Len(t, cookies, 1)
	require.Equal(t, memql.PreviewCookieName, cookies[0].Name)
	path := "/_memql/sandbox.js"
	require.Equal(t, http.StatusOK, visit(path, proof, cookies[0]).Code)
	sessionRow["revokedAt"] = time.Now().UTC().Format(time.RFC3339)
	rig.rawRow(session, "v1:identity:authSession", sessionRow)
	require.Equal(t, http.StatusUnauthorized, visit(path, proof, cookies[0]).Code)
}
