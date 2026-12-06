package edge

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/memql"
)

func TestSandboxNavigationStartsAccountSignInWithoutServingTheApp(t *testing.T) {
	t.Setenv("MEMQL_DOMAIN", "example.test")
	site := previewSiteRow("live")
	h := previewHandler(site, newStubPreviewExec())
	req := httptest.NewRequest(http.MethodGet, "https://"+sandboxRow(site).Hostname+"/cart", nil)
	req.Header.Set("Accept", "text/html")
	w := httptest.NewRecorder()
	h.ServeHTTP(w, req)
	require.Equal(t, http.StatusSeeOther, w.Code)
	u, err := url.Parse(w.Header().Get("Location"))
	require.NoError(t, err)
	require.Equal(t, "os.example.test", u.Host)
	require.Equal(t, site.ID, u.Query().Get("sandboxSite"))
	var browser *http.Cookie
	for _, c := range w.Result().Cookies() {
		if c.Name == memql.SandboxBrowserCookie {
			browser = c
		}
	}
	require.NotNil(t, browser)
	require.True(t, browser.Secure && browser.HttpOnly && browser.Domain == "")
	require.Equal(t, memql.PreviewTokenDigest(browser.Value), u.Query().Get("sandboxChallenge"))
	require.NotContains(t, u.String(), browser.Value)
}

func TestSandboxRequiresTheBrowserAndCurrentAccountRole(t *testing.T) {
	site := previewSiteRow("live")
	sandbox := sandboxRow(site)
	grants := newStubPreviewExec()
	ticket := grants.issue(t, PreviewGrant{ID: "grant", SiteID: site.ID})
	h := previewHandler(site, grants)
	read := func(path, browser, ticket string) int {
		req := httptest.NewRequest(http.MethodGet, "https://"+sandbox.Hostname+path, nil)
		if browser != "" {
			req.AddCookie(&http.Cookie{Name: memql.SandboxBrowserCookie, Value: browser})
		}
		if ticket != "" {
			req.AddCookie(&http.Cookie{Name: memql.PreviewCookieName, Value: ticket})
		}
		res := httptest.NewRecorder()
		h.ServeHTTP(res, req)
		return res.Code
	}
	require.Equal(t, 200, read("/", sandboxTestBrowser, ticket))
	for _, path := range []string{"/", runtimeConfigPath, "/_memql/sandbox.js", "/_memql/sandbox/notes"} {
		require.Equal(t, 401, read(path, "", ticket))
		require.Equal(t, 401, read(path, sandboxTestBrowser, ""))
	}
	other, _, err := memql.MintPreviewToken()
	require.NoError(t, err)
	require.Equal(t, 401, read("/", other, ticket))
	grants.memberRemoved = true
	require.Equal(t, 401, read("/", sandboxTestBrowser, ticket))
}

func TestSandboxLoginReturnsToTheOriginalPage(t *testing.T) {
	t.Setenv("MEMQL_DOMAIN", "example.test")
	site := previewSiteRow("live")
	sandbox := sandboxRow(site)
	grants := newStubPreviewExec()
	h := previewHandler(site, grants)
	page := "/cart/items?sort=recent"
	request := httptest.NewRequest(http.MethodGet, "https://"+sandbox.Hostname+page, nil)
	request.Header.Set("Accept", "text/html")
	request.AddCookie(&http.Cookie{Name: memql.SandboxBrowserCookie, Value: sandboxTestBrowser})
	start := httptest.NewRecorder()
	h.ServeHTTP(start, request)
	require.Equal(t, 303, start.Code)
	ticket := grants.issue(t, PreviewGrant{ID: "grant", SiteID: site.ID})
	callback := httptest.NewRequest(http.MethodGet, memql.PreviewEnterURL(sandbox.Hostname, ticket), nil)
	callback.AddCookie(&http.Cookie{Name: memql.SandboxBrowserCookie, Value: sandboxTestBrowser})
	for _, c := range start.Result().Cookies() {
		callback.AddCookie(c)
	}
	done := httptest.NewRecorder()
	h.ServeHTTP(done, callback)
	require.Equal(t, page, done.Header().Get("Location"))
}
