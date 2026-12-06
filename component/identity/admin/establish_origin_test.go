package admin

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// establish_origin_test.go -- /admin/establish takes a token only from a page
// on identity's own origin.
//
// THE FAULT. /admin/establish is the one admin route the CSRF check skips
// (server.go), and it sets the owner or admin token it is posted as the
// browser's memql_admin cookie: the cookie every /me/* page and the single
// sign-on probe read. A page on another site could post its author's own
// admin token and sign the visitor's browser into that account (login CSRF):
// a cookie set by the response to a top-level form post is kept even when the
// post came from another site, SameSite=Lax included (RFC 6265bis, storage
// model). A sibling site under the cluster's domain -- every deployable is
// one, at <slug>.<domain> -- is not even cross-site, and the double-submit
// check would not stop it either: it can set a memql_csrf cookie of its own
// for the parent domain, which identity cannot tell from the one it minted.

// establishWith posts a standing owner token to /admin/establish carrying the
// given browser headers. The request is addressed to identity's own host, as
// the front door forwards it.
func establishWith(t *testing.T, f *routeGateFixture, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "https://identity.test/admin/establish",
		strings.NewReader(url.Values{"token": {routeGateToken(t, f.iss, "owner")}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	mux := http.NewServeMux()
	f.srv.Mount(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func TestTheAdminCookieIsEstablishedOnlyFromIdentitysOwnOrigin(t *testing.T) {
	refused := []struct {
		name    string
		headers map[string]string
	}{
		{"a page on another site", map[string]string{"Sec-Fetch-Site": "cross-site", "Origin": "https://attacker.example"}},
		{"a deployable under the cluster's domain", map[string]string{"Sec-Fetch-Site": "same-site", "Origin": "https://shop.test"}},
		{"a page on another site, in a browser that sends no Sec-Fetch-Site", map[string]string{"Origin": "https://attacker.example"}},
		{"a document with an opaque origin", map[string]string{"Origin": "null"}},
	}
	for _, c := range refused {
		t.Run(c.name, func(t *testing.T) {
			f := newRouteGateFixture(t)
			rec := establishWith(t, f, c.headers)

			if writes := adminCookieWrites(rec); len(writes) != 0 {
				t.Errorf("the answer %v memql_admin: a page on another origin signed this browser into its author's "+
					"session", writes)
			}
			if rec.Code != http.StatusForbidden {
				t.Errorf("status %d, want 403", rec.Code)
			}
			events := f.audit.snapshot()
			if _, ok := auditReason(events, "admin_established"); ok {
				t.Errorf("an admin session was recorded as established from another origin")
			}
			if reason, ok := auditReason(events, "admin_establish_forbidden"); !ok || reason != "cross_origin_request" {
				t.Errorf("recorded %q (recorded: %v), want admin_establish_forbidden with cross_origin_request", reason, ok)
			}
			if n := f.rows.readCount(); n != 0 {
				t.Errorf("%d session read(s) for a post that was refused for where it came from", n)
			}
		})
	}

	admitted := []struct {
		name    string
		headers map[string]string
	}{
		{"the sign-in page itself", map[string]string{"Sec-Fetch-Site": "same-origin", "Origin": "https://identity.test"}},
		{"the sign-in page, in a browser that sends no Sec-Fetch-Site", map[string]string{"Origin": "https://identity.test"}},
		// No browser posts across origins without saying where from, so a
		// request with neither header is a program presenting a token it
		// holds (the Authorization-header form handleEstablish documents).
		{"a caller that is not a browser", map[string]string{}},
	}
	for _, c := range admitted {
		t.Run(c.name, func(t *testing.T) {
			f := newRouteGateFixture(t)
			rec := establishWith(t, f, c.headers)
			if writes := adminCookieWrites(rec); len(writes) != 1 || writes[0] != "set" {
				t.Errorf("status %d, cookies %v: want the session established", rec.Code, writes)
			}
		})
	}
}
