package web

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/abuse"
)

// A PAGE ON ANOTHER ORIGIN CANNOT ACT THROUGH IDENTITY'S PAGES (2026-12-06,
// origin.go). Two ways in, both measured on 867856a21 with only these tests
// applied:
//
//  1. A deployable under the cluster's domain (<slug>.<domain>; here
//     shop.test, beside identity.test and os.test) is the same SITE as
//     identity, so the person's memql_admin cookie (SameSite=Lax) goes with
//     its requests. The double-submit pair was all that stood in the way, and
//     a script there can set a memql_csrf cookie of its own for the parent
//     domain: with a longer path the browser lists it first (RFC 6265, section
//     5.4), r.Cookie returns the first, and the script posts the same value.
//     Every page that changes a person's account did what it asked, /device
//     among them, which approves the script author's device code as the
//     person: a session in their name.
//  2. POST /login takes no token at all, so a page on ANY site could post its
//     author's own address from the person's browser, and identity issued a
//     link bound to that browser (the memql_ml cookie). /auth/landing takes no
//     token either, and it finishes a link for the browser that holds its
//     binding cookie, so a sibling site, which that cookie goes with, could
//     post the token from the author's own mailbox and sign the person's
//     browser in as the author. Measured: the link issued and bound, and
//     /auth/landing running for a post from another site. The finishing post
//     (/auth/magic-link/finish, which signed the browser in once the link was
//     approved) was measured on 867856a21 after the fix was written. The whole
//     sign-in was not run in one piece.
//
// The requests below are the ones a browser sends for each case. That a
// browser stores the script's cookie and lists it first is the cookie
// specification's behaviour, not something these tests can show; a real
// browser was not tried.

const (
	// siblingOrigin is a deployable's origin: pages that anybody who can
	// publish a site writes, under the cluster's own domain.
	siblingOrigin = "https://shop.test"
	// tossedToken is the memql_csrf value a script there sets for the parent
	// domain, and then posts.
	tossedToken = "set-by-a-script-on-a-sibling-site"
	// personsToken is the memql_csrf value identity minted for the person's
	// browser on an earlier visit.
	personsToken = "minted-by-identity-for-the-person"
)

// withForm copies a route's form so a case can add its token without
// changing the table the next case reads.
func withForm(form url.Values, key, value string) url.Values {
	out := url.Values{}
	for k, v := range form {
		out[k] = append([]string(nil), v...)
	}
	if key != "" {
		out.Set(key, value)
	}
	return out
}

func formPost(path string, form url.Values) *http.Request {
	req := httptest.NewRequest(http.MethodPost, "https://identity.test"+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return req
}

// fromASiblingSite is what a deployable's script sends from the person's
// browser: a plain form body, which needs no preflight; the person's cookies,
// with the script's own memql_csrf listed first; and the headers the browser
// adds. A browser older than Sec-Fetch-Site sends the Origin alone.
func fromASiblingSite(path string, form url.Values, sessionToken string, sendsSecFetchSite bool) *http.Request {
	req := formPost(path, withForm(form, CSRFFormField, tossedToken))
	req.Header.Set("Origin", siblingOrigin)
	if sendsSecFetchSite {
		req.Header.Set("Sec-Fetch-Site", "same-site")
	}
	req.AddCookie(&http.Cookie{Name: CSRFCookieName, Value: tossedToken})
	req.AddCookie(&http.Cookie{Name: CSRFCookieName, Value: personsToken})
	if sessionToken != "" {
		req.AddCookie(&http.Cookie{Name: "memql_admin", Value: sessionToken})
	}
	return req
}

// fromMemQLOS is the same action as MemQL OS sends it (nativeIdentity in
// clients/os/src/auth/nativeIdentity.ts): its own representation, from its
// own origin, with the token identity gave it.
func fromMemQLOS(s *Server, path string, form url.Values, sessionToken string) *http.Request {
	req := formPost(path, form)
	req.Header.Set("Accept", NativeMediaType)
	req.Header.Set("Origin", s.nativeOrigin(req))
	req.Header.Set("Sec-Fetch-Site", "same-site")
	req.Header.Set(CSRFHeader, personsToken)
	req.AddCookie(&http.Cookie{Name: CSRFCookieName, Value: personsToken})
	if sessionToken != "" {
		req.AddCookie(&http.Cookie{Name: "memql_admin", Value: sessionToken})
	}
	return req
}

// fromIdentitysOwnPage is a form on a page identity serves on its own origin.
func fromIdentitysOwnPage(path string, form url.Values, sessionToken string) *http.Request {
	req := formPost(path, withForm(form, CSRFFormField, personsToken))
	req.Header.Set("Origin", "https://identity.test")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.AddCookie(&http.Cookie{Name: CSRFCookieName, Value: personsToken})
	if sessionToken != "" {
		req.AddCookie(&http.Cookie{Name: "memql_admin", Value: sessionToken})
	}
	return req
}

// EVERY PAGE THAT CHANGES A PERSON'S ACCOUNT REFUSES A SIBLING SITE.
func TestASiblingSiteCannotActOnThePersonsAccount(t *testing.T) {
	routes := []struct {
		name string
		path string
		form url.Values
	}{
		{"approving a device", "/device", url.Values{"user_code": {deviceTestUserCode}, "action": {"approve"}}},
		{"minting a personal access token", "/me/tokens", url.Values{"label": {"ci"}}},
		{"revoking a personal access token", "/me/tokens/revoke", url.Values{"id": {classTestPAT}}},
		{"ending one session", "/me/devices/sessions/revoke", url.Values{"id": {standingTestSession}}},
		{"signing out everywhere", "/me/devices/revoke-all", url.Values{}},
		{"switching to passkey-only sign-in", "/me/settings/sign-in-policy", url.Values{"policy": {identity.SignInPolicyPasskeyOnly}}},
		{"marking the mailbox shared", "/me/settings/shared-mailbox", url.Values{"shared": {"true"}}},
		{"renaming a passkey", "/me/devices/passkeys/rename", url.Values{"id": {classTestPasskey}, "label": {"renamed"}}},
		{"revoking a passkey", "/me/devices/passkeys/revoke", url.Values{"id": {classTestPasskey}, "confirm": {"yes"}}},
	}
	for _, route := range routes {
		t.Run(route.name, func(t *testing.T) {
			// The callers that must keep working do it, so a refusal below is
			// the origin being refused and not a route that does nothing.
			controls := []struct {
				name  string
				build func(f *classFixture) *http.Request
			}{
				{"MemQL OS", func(f *classFixture) *http.Request {
					return fromMemQLOS(f.s, route.path, route.form, f.personToken(t))
				}},
				{"a page on identity's own origin", func(f *classFixture) *http.Request {
					return fromIdentitysOwnPage(route.path, route.form, f.personToken(t))
				}},
			}
			for _, control := range controls {
				f := newClassFixture(t)
				rec := httptest.NewRecorder()
				f.mux.ServeHTTP(rec, control.build(f))
				if f.changed() == "" {
					t.Fatalf("%s, POST %s: status %d and nothing changed; the fixture proves nothing. Body: %s",
						control.name, route.path, rec.Code, rec.Body.String())
				}
			}

			for _, sendsSecFetchSite := range []bool{true, false} {
				browser := "a current browser"
				if !sendsSecFetchSite {
					browser = "a browser that sends no Sec-Fetch-Site"
				}
				f := newClassFixture(t)
				rec := httptest.NewRecorder()
				f.mux.ServeHTTP(rec, fromASiblingSite(route.path, route.form, f.personToken(t), sendsSecFetchSite))
				if did := f.changed(); did != "" {
					t.Errorf("a sibling site's script in %s, POST %s: status %d, and it %s",
						browser, route.path, rec.Code, did)
					continue
				}
				if rec.Code != http.StatusForbidden {
					t.Errorf("a sibling site's script in %s, POST %s: status %d, want 403",
						browser, route.path, rec.Code)
				}
			}
		})
	}
}

// loginFixture is the magic-link flow with POST /login wired to an issuer that
// counts what it issued.
type loginFixture struct {
	*flowFixture
	mux    *http.ServeMux
	issued []string
}

func newLoginFixture(t *testing.T) *loginFixture {
	return newLoginFixtureWith(t, nil)
}

// newLoginFixtureWith lets a test change the server before Mount builds the
// route chains.
func newLoginFixtureWith(t *testing.T, configure func(*Server)) *loginFixture {
	t.Helper()
	lf := &loginFixture{flowFixture: newFlowFixture(t), mux: http.NewServeMux()}
	s := lf.server
	s.CountUsers = func(context.Context) (int, error) { return 1, nil }
	// A known address always gets a link, whatever the registration mode.
	s.UserExistsByEmail = func(context.Context, string) (bool, error) { return true, nil }
	s.IssueMagicLink = func(_ context.Context, in IssueMagicLinkInput) (IssueMagicLinkResult, error) {
		lf.issued = append(lf.issued, in.Email)
		return IssueMagicLinkResult{RequestId: "ml-req-login", BindingNonce: "nonce-for-this-browser", ExpiresAt: time.Now().Add(10 * time.Minute)}, nil
	}
	if configure != nil {
		configure(s)
	}
	s.Mount(lf.mux)
	return lf
}

// withSignInBudget attaches the anti-abuse stack as production wires it
// (app/integrations_identity.go), with every check but the per-IP budget left
// off, and a budget of perHour links.
func withSignInBudget(perHour int) func(*Server) {
	return func(s *Server) {
		s.Abuse = &abuse.Middleware{
			Logger:       slog.Default(),
			IPLimiter:    abuse.NewIPRateLimiter(perHour, nil),
			RenderReject: s.RenderAbuseRejection,
		}
	}
}

func setsCookie(rec *httptest.ResponseRecorder, name string) bool {
	for _, c := range rec.Result().Cookies() {
		if c.Name == name && c.Value != "" && c.MaxAge >= 0 {
			return true
		}
	}
	return false
}

// THE ROUTES THAT TAKE NO TOKEN ARE STILL HELD TO THEIR ORIGIN.
//
// /login and /auth/landing skip the double-submit check, because the person
// arriving at either has no pair yet. That was the whole of what stood between
// them and a page on another site.
func TestAPageOnAnotherSiteCannotStartASignInInThePersonsBrowser(t *testing.T) {
	login := url.Values{"form": {"email"}, "email": {"author@attacker.test"}}
	attackers := []struct {
		name    string
		origin  string
		secSite string
	}{
		{"a page on another site", "https://attacker.test", "cross-site"},
		{"a page on another site, in a browser that sends no Sec-Fetch-Site", "https://attacker.test", ""},
		{"a sibling site under the cluster's domain", siblingOrigin, "same-site"},
	}
	for _, attacker := range attackers {
		t.Run(attacker.name, func(t *testing.T) {
			lf := newLoginFixture(t)
			req := formPost("/login", login)
			req.Header.Set("Origin", attacker.origin)
			if attacker.secSite != "" {
				req.Header.Set("Sec-Fetch-Site", attacker.secSite)
			}
			rec := httptest.NewRecorder()
			lf.mux.ServeHTTP(rec, req)
			if len(lf.issued) != 0 || setsCookie(rec, magicLinkCookieName) {
				t.Errorf("POST /login: status %d; issued a link for %v and bound it to this browser: %v",
					rec.Code, lf.issued, setsCookie(rec, magicLinkCookieName))
			} else if rec.Code != http.StatusForbidden {
				t.Errorf("POST /login: status %d, want 403", rec.Code)
			}

			// The landing post approves a link from the page its email opens.
			landing := formPost("/auth/landing", url.Values{"ml": {testMagicToken}})
			landing.Header.Set("Origin", attacker.origin)
			if attacker.secSite != "" {
				landing.Header.Set("Sec-Fetch-Site", attacker.secSite)
			}
			rec = httptest.NewRecorder()
			lf.mux.ServeHTTP(rec, landing)
			if lf.verifier.inspects != 0 || rec.Code != http.StatusForbidden {
				t.Errorf("POST /auth/landing: status %d, and the handler read the link %d times; want 403 before it",
					rec.Code, lf.verifier.inspects)
			}
		})
	}

	// The two callers /login has: MemQL OS, which draws the sign-in page, and
	// a program with no browser around it.
	t.Run("MemQL OS", func(t *testing.T) {
		lf := newLoginFixture(t)
		rec := httptest.NewRecorder()
		lf.mux.ServeHTTP(rec, fromMemQLOS(lf.server, "/login", login, ""))
		if len(lf.issued) != 1 || !setsCookie(rec, magicLinkCookieName) {
			t.Fatalf("POST /login from MemQL OS: status %d, issued %v; body %s", rec.Code, lf.issued, rec.Body.String())
		}
	})
	t.Run("a program", func(t *testing.T) {
		lf := newLoginFixture(t)
		rec := httptest.NewRecorder()
		lf.mux.ServeHTTP(rec, formPost("/login", login))
		if len(lf.issued) != 1 || !setsCookie(rec, magicLinkCookieName) {
			t.Fatalf("POST /login with no browser headers: status %d, issued %v; body %s", rec.Code, lf.issued, rec.Body.String())
		}
	})
}

// A POST REFUSED FOR ITS ORIGIN SPENDS NONE OF THE VISITOR'S SIGN-IN BUDGET
// (2026-12-06, server.go).
//
// The anti-abuse stack (component/identity/abuse) gives each IP address a few
// links an hour (MEMQL_IDENTITY_RATE_LIMIT_PER_IP_PER_HOUR, 10 by default) and
// counts a post before it looks at anything else. It wrapped the whole route,
// so it also counted the posts refuseOtherOrigins went on to refuse. A page on
// any site could have each visitor's browser post until that address's budget
// was spent, and the visitor, with everybody else behind the same address, was
// then told "Too many sign-in attempts" until it refilled. Measured with only
// these tests applied to afc395681: the visitor's own post was refused 429.
func TestAPostRefusedForItsOriginSpendsNoSignInBudget(t *testing.T) {
	const budget = 2
	lf := newLoginFixtureWith(t, withSignInBudget(budget))
	for i := 1; i <= budget+1; i++ {
		req := formPost("/login", url.Values{"form": {"email"}, "email": {"author@attacker.test"}})
		req.Header.Set("Origin", "https://attacker.test")
		req.Header.Set("Sec-Fetch-Site", "cross-site")
		rec := httptest.NewRecorder()
		lf.mux.ServeHTTP(rec, req)
		if rec.Code != http.StatusForbidden {
			t.Errorf("post %d from another site: status %d, want 403", i, rec.Code)
		}
	}
	rec := httptest.NewRecorder()
	lf.mux.ServeHTTP(rec, fromIdentitysOwnPage("/login", url.Values{"form": {"email"}, "email": {"person@example.test"}}, ""))
	if len(lf.issued) != 1 {
		t.Fatalf("the visitor's own post after %d refused ones: status %d, issued %v; want one link",
			budget+1, rec.Code, lf.issued)
	}
}

// THE BUDGET STILL COUNTS EVERY POST THAT IS READ, AND MEMQL OS CAN READ THE
// REFUSAL.
//
// The stack runs after the origin check now, inside the wrappers every page
// has, and still before the CSRF check, which may read the form. It counts a
// post from identity's own page and one from MemQL OS as it did. Its refusal
// now reaches MemQL OS through nativeUI, with the CORS headers that let the OS
// read it; it used to be written outside nativeUI, with none, so the browser
// kept it from the OS.
func TestTheSignInBudgetStillCountsEveryPostThatIsRead(t *testing.T) {
	const budget = 2
	lf := newLoginFixtureWith(t, withSignInBudget(budget))
	login := url.Values{"form": {"email"}, "email": {"person@example.test"}}
	posts := []struct {
		from  string
		build func() *http.Request
	}{
		{"identity's own sign-in page", func() *http.Request { return fromIdentitysOwnPage("/login", login, "") }},
		{"MemQL OS", func() *http.Request { return fromMemQLOS(lf.server, "/login", login, "") }},
	}
	for i, post := range posts {
		rec := httptest.NewRecorder()
		lf.mux.ServeHTTP(rec, post.build())
		if len(lf.issued) != i+1 {
			t.Fatalf("post %d of %d, from %s: status %d, issued %v. Body: %s",
				i+1, budget, post.from, rec.Code, lf.issued, rec.Body.String())
		}
	}
	over := fromMemQLOS(lf.server, "/login", login, "")
	rec := httptest.NewRecorder()
	lf.mux.ServeHTTP(rec, over)
	if rec.Code != http.StatusTooManyRequests || len(lf.issued) != budget {
		t.Fatalf("post %d: status %d, issued %d links; want 429 and %d", budget+1, rec.Code, len(lf.issued), budget)
	}
	if got, want := rec.Header().Get("Access-Control-Allow-Origin"), over.Header.Get("Origin"); got != want {
		t.Errorf("the refusal's Access-Control-Allow-Origin is %q, want %q: MemQL OS cannot read it", got, want)
	}
}

// NOR CAN A SIBLING SITE FINISH ONE THERE.
//
// /auth/magic-link/finish completes an approved link for the browser holding
// its binding cookie. That cookie (memql_ml, SameSite=Lax) goes with a sibling
// site's post, and the CSRF pair can be one the sibling's script set for
// itself. So a link bound to the person's browser and approved from its
// author's own mailbox was the sibling's to finish, whichever route started it:
// this route and /auth/landing are what keep a link started elsewhere (POST
// /auth/magic-link, the JSON API, sets the same cookie) from becoming a
// sign-in.
func TestASiblingSiteCannotFinishASignInInThePersonsBrowser(t *testing.T) {
	finish := url.Values{"request": {testRequestId}}
	// approvedLink is a link bound to the person's browser (testNonce) whose
	// author approved it from their own mailbox, in their own browser.
	approvedLink := func(t *testing.T) *loginFixture {
		t.Helper()
		lf := newLoginFixture(t)
		postLanding(t, lf.flowFixture, false)
		if lf.engine.row.ApprovedAt.IsZero() {
			t.Fatal("the author's approval was not recorded; the fixture proves nothing")
		}
		return lf
	}
	inThePersonsBrowser := func(req *http.Request) *http.Request {
		req.AddCookie(&http.Cookie{Name: magicLinkCookieName, Value: testNonce})
		return req
	}

	t.Run("MemQL OS", func(t *testing.T) {
		lf := approvedLink(t)
		rec := httptest.NewRecorder()
		lf.mux.ServeHTTP(rec, inThePersonsBrowser(fromMemQLOS(lf.server, "/auth/magic-link/finish", finish, "")))
		if lf.sessions != 1 {
			t.Fatalf("MemQL OS finishing the link: status %d, %d session(s), want 1; the fixture proves nothing. Body: %s",
				rec.Code, lf.sessions, rec.Body.String())
		}
	})
	for _, sendsSecFetchSite := range []bool{true, false} {
		browser := "a current browser"
		if !sendsSecFetchSite {
			browser = "a browser that sends no Sec-Fetch-Site"
		}
		t.Run(browser, func(t *testing.T) {
			lf := approvedLink(t)
			rec := httptest.NewRecorder()
			lf.mux.ServeHTTP(rec, inThePersonsBrowser(fromASiblingSite("/auth/magic-link/finish", finish, "", sendsSecFetchSite)))
			if lf.sessions != 0 || lf.verifier.finishes != 0 {
				t.Errorf("a sibling site's script in %s, POST /auth/magic-link/finish: status %d, and it signed the person's browser in as the link's author (%d session(s))",
					browser, rec.Code, lf.sessions)
			} else if rec.Code != http.StatusForbidden {
				t.Errorf("a sibling site's script in %s, POST /auth/magic-link/finish: status %d, want 403", browser, rec.Code)
			}
		})
	}
}
