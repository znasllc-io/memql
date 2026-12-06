package web

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/znasllc-io/memql/component/identity"
)

// passkey_window_test.go -- identity's passkey window (memql#6233).
//
// The page exists to run a passkey request on identity's OWN origin, so what
// is pinned is that it stays there (every other identity page goes to OS),
// that it answers MemQL OS and nobody else, and that it carries the strict
// policy and no cached copy.

func passkeyWindowServer() *Server {
	return &Server{
		Cfg:    identity.Config{BaseURL: "https://identity.lab.example.com", PlanFrameOrigin: "https://canvas.lab.example.com"},
		Logger: slog.Default(),
		Store:  &identity.Store{Engine: &setupEngine{}, Logger: slog.Default()},
	}
}

func getPath(s *Server, path string) *httptest.ResponseRecorder {
	mux := http.NewServeMux()
	s.Mount(mux)
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func TestThePasskeyWindowRendersOnIdentitysOwnOrigin(t *testing.T) {
	rec := getPath(passkeyWindowServer(), PasskeyWindowPath)
	if rec.Code != http.StatusOK || rec.Header().Get("Location") != "" {
		t.Fatalf("status = %d, Location = %q: the window must not be sent to OS", rec.Code, rec.Header().Get("Location"))
	}
	if ct := rec.Header().Get("Content-Type"); !strings.Contains(ct, "text/html") {
		t.Errorf("Content-Type = %q", ct)
	}
	body := rec.Body.String()
	if !strings.Contains(body, `data-opener-origins="https://os.lab.example.com"`) {
		t.Errorf("the window must answer MemQL OS and nobody else:\n%s", body)
	}
	if !strings.Contains(body, "/static/passkey-window.js") {
		t.Errorf("the window lost its script:\n%s", body)
	}
	if cache := rec.Header().Get("Cache-Control"); !strings.Contains(cache, "no-store") {
		t.Errorf("Cache-Control = %q: a passkey page must not be cached", cache)
	}
	policy := rec.Header().Get("Content-Security-Policy")
	for _, directive := range []string{"default-src 'self'", "script-src 'self'", "connect-src 'self'", "frame-ancestors 'none'"} {
		if !strings.Contains(policy, directive) {
			t.Errorf("the window's policy lost %q:\n  %s", directive, policy)
		}
	}
}

// The window hands whoever opened it a passkey assertion made ON IDENTITY'S
// ORIGIN, for whatever request the opener prepared. A sign-in trusts such an
// assertion to name any client (component/identity/http, a passkey sign-in
// hands its code to the page that asked), because only identity's own pages
// and MemQL OS, which renders them, can come to hold one.
//
// A product's front page is an installed passkey client: it may prompt on its
// own page, and what it gets there says so. It is not one of identity's
// pages. Answering it here would give it an assertion that reads as
// identity's own, for a sign-in it began as MemQL OS.
func TestThePasskeyWindowDoesNotAnswerAProductsPage(t *testing.T) {
	s := passkeyWindowServer()
	if clients := s.Cfg.PasskeyClientOrigins(); len(clients) != 2 || clients[1] != "https://canvas.lab.example.com" {
		t.Fatalf("the fixture's product page is no longer a passkey client (%v): this test would pass for nothing", clients)
	}
	body := getPath(s, PasskeyWindowPath).Body.String()
	if strings.Contains(body, "canvas.lab.example.com") {
		t.Fatalf("the window answers a product's page:\n%s", body)
	}
	if !strings.Contains(body, `data-opener-origins="https://os.lab.example.com"`) {
		t.Fatalf("the window no longer answers MemQL OS:\n%s", body)
	}

	// An installation that cannot name its shell answers nobody. The script
	// stops when the list is empty; a list of every passkey client would be
	// the product's page alone here.
	s.Cfg.BaseURL = "https://login.lab.example.com"
	if body := getPath(s, PasskeyWindowPath).Body.String(); !strings.Contains(body, `data-opener-origins=""`) {
		t.Fatalf("with no shell to name, the window must answer nobody:\n%s", body)
	}
	// Nobody is an empty list, not a list holding one empty origin. The two
	// render alike, and the second would match a request that names no origin
	// the day anything compares against it.
	if openers := s.passkeyWindowOpeners(nil); len(openers) != 0 {
		t.Fatalf("with no shell to name, the list of openers must be empty: %q", openers)
	}
}

// THE CONTROL: the exemption is the window's alone. Another identity page
// still sends a browser to OS.
func TestOtherIdentityPagesStillOpenInOS(t *testing.T) {
	rec := getPath(passkeyWindowServer(), "/logout-complete")
	if rec.Code != http.StatusSeeOther || !strings.HasPrefix(rec.Header().Get("Location"), "https://os.lab.example.com/identity/logout-complete") {
		t.Fatalf("status = %d, Location = %q: identity pages open in OS", rec.Code, rec.Header().Get("Location"))
	}
}

// The window holds nothing in its URL: a request arrives by message, so a
// query string can neither carry one nor change who is trusted.
func TestThePasskeyWindowIgnoresItsQuery(t *testing.T) {
	plain := getPath(passkeyWindowServer(), PasskeyWindowPath).Body.String()
	asked := getPath(passkeyWindowServer(), PasskeyWindowPath+"?opener=https://evil.example&authorization=Bearer+x").Body.String()
	if strings.Contains(asked, "evil.example") || strings.Contains(asked, "Bearer") {
		t.Errorf("the window echoed its query into the page:\n%s", asked)
	}
	if len(plain) == 0 || !strings.Contains(asked, `data-opener-origins="https://os.lab.example.com"`) {
		t.Errorf("a query changed who the window trusts:\n%s", asked)
	}
}

func TestOnlyGoalPlanButtonMayBeFramedByInstalledClient(t *testing.T) {
	s := passkeyWindowServer()
	rec := getPath(s, PlanPasskeyPath+"?parent=https://evil.example")
	if rec.Code != 200 || rec.Header().Get("X-Frame-Options") != "" || rec.Header().Get("Location") != "" {
		t.Fatalf("frame unavailable: %d", rec.Code)
	}
	policy := rec.Header().Get("Content-Security-Policy")
	const parent = "https://canvas.lab.example.com"
	if !strings.HasSuffix(policy, "frame-ancestors "+parent) || !strings.Contains(policy, "default-src 'none'") || strings.Contains(policy, "evil") {
		t.Fatalf("unsafe policy %q", policy)
	}
	if !strings.Contains(rec.Body.String(), `data-parent-origin="`+parent+`"`) || strings.Contains(rec.Body.String(), "evil") {
		t.Fatal("frame trusted an unexpected parent")
	}
	perms := rec.Header().Get("Permissions-Policy")
	if !strings.Contains(perms, "publickey-credentials-get=(self)") || !strings.Contains(perms, "publickey-credentials-create=()") {
		t.Errorf("frame permissions %q", perms)
	}
	other := getPath(s, PasskeyWindowPath)
	if other.Header().Get("X-Frame-Options") != "DENY" || !strings.Contains(other.Header().Get("Content-Security-Policy"), "frame-ancestors 'none'") {
		t.Fatal("other identity page became frameable")
	}
}

func TestPlanPasskeyFrameNeedsAnInstalledClient(t *testing.T) {
	s := passkeyWindowServer()
	s.Cfg.PlanFrameOrigin = ""
	rec := getPath(s, PlanPasskeyPath)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("unconfigured frame returned %d", rec.Code)
	}
}

func TestPlanFrameSelectsOneInstalledParent(t *testing.T) {
	s := passkeyWindowServer()
	const extra = "https://sandbox.example.com"
	const primary = "https://canvas.lab.example.com"
	s.Cfg.PlanFrameOrigins = []string{extra}
	for _, tc := range []struct {
		query, parent string
		status        int
	}{
		{"", primary, 200}, {"?parentOrigin=" + url.QueryEscape(extra), extra, 200},
		{"?parentOrigin=https%3A%2F%2Funknown.example", "", 404}, {"?parentOrigin=", "", 404},
		{"?parentOrigin=" + url.QueryEscape(extra) + "&parentOrigin=" + url.QueryEscape(primary), "", 404},
		{"?parentOrigin=%zz", "", 404},
	} {
		res := getPath(s, PlanPasskeyPath+tc.query)
		if res.Code != tc.status {
			t.Errorf("%s: got %d, want %d", tc.query, res.Code, tc.status)
		}
		if tc.status == 200 {
			if !strings.HasSuffix(res.Header().Get("Content-Security-Policy"), "frame-ancestors "+tc.parent) || !strings.Contains(res.Body.String(), "data-parent-origin=\""+tc.parent+"\"") {
				t.Errorf("wrong frame parent for %s", tc.query)
			}
		}
	}
	s.Cfg.PlanFrameOrigin = ""
	if got := getPath(s, PlanPasskeyPath).Code; got != 404 {
		t.Fatalf("unselected additional parent: %d", got)
	}
	if got := getPath(s, PlanPasskeyPath+"?parentOrigin="+url.QueryEscape(extra)).Code; got != 200 {
		t.Fatalf("registered additional-only parent: %d", got)
	}
}
