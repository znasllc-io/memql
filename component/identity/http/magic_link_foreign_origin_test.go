package http

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/abuse"
	"github.com/znasllc-io/memql/component/identity/magiclink"
	memqlengine "github.com/znasllc-io/memql/component/memql"
)

// A PAGE ON ANOTHER SITE CANNOT START A SIGN-IN THROUGH THE JSON API
// (2026-12-06, magic_link.go).
//
// POST /auth/magic-link issues a link for the address in its body and binds it
// to the browser that asked, with the memql_ml cookie. It read the body as JSON
// whatever its Content-Type, so a page could reach it with the requests a
// browser sends without asking first (no CORS preflight): a script's fetch
// whose body is typed text/plain, a form type or multipart, or not typed at
// all (a Blob), and a form on the page posted with enctype="text/plain", whose
// one field's name and value spell a JSON object between them. The page's
// author put their own address in the body, and identity bound a link for the
// author's account to the visitor's browser: the first half of a login CSRF.
// Measured with only these tests applied to 64557ca0c: every such request
// below issued a link and set the cookie (status 200).
//
// Whether the browser keeps that cookie (SameSite=Lax) is the cookie
// specification's behaviour and not something these tests can show: it keeps
// one set by a top-level navigation from any site (the form) and one set for a
// script on a site under the cluster's own domain (a deployable), and drops one
// set for a script on another site. Not tried in a real browser.
//
// What these tests measure is the server's half: whether identity issued the
// link and set the cookie. Since identity's pages refused posts from other
// origins (component/identity/web/origin.go), neither /auth/landing nor
// /auth/magic-link/finish takes a post from another origin, so no way was found
// to finish a link started this way; this closes the start.

const (
	// jsonAPIBase is identity's own origin under the cluster's domain.
	jsonAPIBase = "https://identity.memql.test"
	// jsonAPIAppOrigin is a browser client on identity's CORS allowlist (the
	// boot list derives the cluster's own surfaces from MEMQL_DOMAIN).
	jsonAPIAppOrigin = "https://app.memql.test"
	jsonAPIClientId  = "app"
	jsonAPIRedirect  = "https://app.memql.test/auth/callback"
	// jsonAPISiblingOrigin is a deployable: the same site as identity, pages
	// that anybody who can publish a site writes.
	jsonAPISiblingOrigin = "https://shop.memql.test"
	// jsonAPIAttackerOrigin is a page on another site entirely.
	jsonAPIAttackerOrigin = "https://attacker.example"
	// jsonAPIAuthor is the address the page's author puts in the body: their
	// own, so the link reaches their mailbox.
	jsonAPIAuthor = "author@attacker.example"
)

// magicLinkIssueEngine answers the statements an open-registration issue for a
// new address makes, and records the one row it writes. Anything else fails
// the test, so the fixture cannot pass by answering what production would not.
type magicLinkIssueEngine struct {
	mu      sync.Mutex
	issued  []string
	unknown []string
}

func (e *magicLinkIssueEngine) Execute(_ context.Context, q string) (*memqlengine.ExecuteResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	empty := &memqlengine.ExecuteResult{Bundle: &memqlv1.GraphBundle{}}
	switch {
	case q == "query clusterSettingsCurrent()":
		// No saved settings row: the installation's config (open
		// registration) decides.
		return empty, nil
	case strings.HasPrefix(q, "query userByEmail("):
		// Nobody has the author's address yet.
		return empty, nil
	case q == "query oAuthClientCORSGrants()":
		// The CORS middleware asks for granted origins when an Origin is not
		// on the boot list. Nothing is granted.
		return empty, nil
	case strings.HasPrefix(q, "mutation createMagicLinkRequest("):
		e.issued = append(e.issued, extractField(q, "email"))
		return empty, nil
	}
	e.unknown = append(e.unknown, q)
	return nil, fmt.Errorf("magicLinkIssueEngine: unexpected statement: %s", q)
}

func (e *magicLinkIssueEngine) issuedLinks() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	return append([]string(nil), e.issued...)
}

// jsonAPIFixture is identity's JSON API mounted as the identity node mounts
// it, with a real magic-link issuer over the fake store.
type jsonAPIFixture struct {
	engine *magicLinkIssueEngine
	mux    *http.ServeMux
}

func newJSONAPIFixture(t *testing.T) *jsonAPIFixture {
	t.Helper()
	return newJSONAPIFixtureWith(t, 0)
}

// newJSONAPIFixtureWith attaches the anti-abuse stack with a budget of
// perHour links per IP address and every other check off, when perHour is
// above zero.
func newJSONAPIFixtureWith(t *testing.T, perHour int) *jsonAPIFixture {
	t.Helper()
	if perHour <= 0 {
		return newJSONAPIFixtureGuardedBy(t, nil)
	}
	return newJSONAPIFixtureGuardedBy(t, &abuse.Middleware{Logger: slog.Default(), IPLimiter: abuse.NewIPRateLimiter(perHour, nil)})
}

// newJSONAPIFixtureGuardedBy attaches the given anti-abuse stack; nil leaves
// the route ungated.
func newJSONAPIFixtureGuardedBy(t *testing.T, stack *abuse.Middleware) *jsonAPIFixture {
	t.Helper()
	engine := &magicLinkIssueEngine{}
	store := &identity.Store{Engine: engine, Logger: slog.Default()}
	cfg := identity.Config{
		Enabled:          true,
		BaseURL:          jsonAPIBase,
		JWTAudience:      "memql",
		RegistrationMode: identity.RegistrationModeOpen,
		RegisteredClients: []identity.RegisteredClient{
			{ClientId: jsonAPIClientId, RedirectURIs: []string{jsonAPIRedirect}},
		},
		CORSAllowedOrigins: []string{jsonAPIBase, "https://os.memql.test", jsonAPIAppOrigin},
	}
	srv := &Server{
		Cfg:      cfg,
		Store:    store,
		MLIssuer: &magiclink.Issuer{Cfg: cfg, Store: store, Logger: slog.Default()},
	}
	if stack != nil {
		srv.Abuse = stack
	}
	f := &jsonAPIFixture{engine: engine, mux: http.NewServeMux()}
	srv.Mount(f.mux)
	t.Cleanup(func() {
		engine.mu.Lock()
		defer engine.mu.Unlock()
		if len(engine.unknown) != 0 {
			t.Errorf("the fixture was asked statements it does not answer: %v", engine.unknown)
		}
	})
	return f
}

func (f *jsonAPIFixture) serve(req *http.Request) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	f.mux.ServeHTTP(rec, req)
	return rec
}

// authorsSignInRequest is the body the route documents, naming the author's
// own address and a registered client.
func authorsSignInRequest() string {
	b, err := json.Marshal(map[string]string{
		"email":       jsonAPIAuthor,
		"clientId":    jsonAPIClientId,
		"redirectURI": jsonAPIRedirect,
	})
	if err != nil {
		panic(err)
	}
	return string(b)
}

// textPlainFormBody is what a browser posts for a form with
// enctype="text/plain" holding one hidden field: its name, "=", its value and a
// line break (the HTML text/plain encoding). The name is a JSON object up to an
// open string, and the value closes it, so the whole body reads as JSON.
func textPlainFormBody() string {
	name := `{"email":"` + jsonAPIAuthor + `","clientId":"` + jsonAPIClientId +
		`","redirectURI":"` + jsonAPIRedirect + `","pad":"`
	value := `"}`
	return name + "=" + value + "\r\n"
}

// jsonAPIPost is one request a browser or a program sends to the route.
type jsonAPIPost struct {
	name string
	// contentType "" sends no Content-Type, as a fetch with an untyped Blob
	// body does.
	contentType  string
	body         string
	origin       string
	secFetchSite string // "" for a browser that sends none
	secFetchMode string
}

func (p jsonAPIPost) request() *http.Request {
	req := httptest.NewRequest(http.MethodPost, jsonAPIBase+"/auth/magic-link", strings.NewReader(p.body))
	if p.contentType != "" {
		req.Header.Set("Content-Type", p.contentType)
	}
	if p.origin != "" {
		req.Header.Set("Origin", p.origin)
	}
	if p.secFetchSite != "" {
		req.Header.Set("Sec-Fetch-Site", p.secFetchSite)
	}
	if p.secFetchMode != "" {
		req.Header.Set("Sec-Fetch-Mode", p.secFetchMode)
	}
	return req
}

// bindsALink reports whether the response hands the browser a binding cookie.
func bindsALink(rec *httptest.ResponseRecorder) bool {
	for _, c := range rec.Result().Cookies() {
		if c.Name == magicLinkCookieName && c.Value != "" && c.MaxAge > 0 {
			return true
		}
	}
	return false
}

func TestAPageOnAnotherSiteCannotStartASignInThroughTheJSONAPI(t *testing.T) {
	// The callers the route has: a program, and a browser client on identity's
	// CORS allowlist (memql-project's web client sends exactly this). Both send
	// JSON typed as JSON, and both must keep working, so a refusal below is the
	// type being refused and not a route that does nothing.
	controls := []jsonAPIPost{
		{name: "a program", contentType: "application/json", body: authorsSignInRequest()},
		{name: "a program spelling the type in capitals, with a charset", contentType: "Application/JSON; charset=UTF-8", body: authorsSignInRequest()},
		{
			name: "a browser client on identity's CORS allowlist, after its preflight", contentType: "application/json",
			body: authorsSignInRequest(), origin: jsonAPIAppOrigin, secFetchSite: "same-site", secFetchMode: "cors",
		},
	}
	for _, control := range controls {
		t.Run(control.name, func(t *testing.T) {
			f := newJSONAPIFixture(t)
			rec := f.serve(control.request())
			if rec.Code != http.StatusOK || len(f.engine.issuedLinks()) != 1 || !bindsALink(rec) {
				t.Fatalf("status %d, issued %v, bound to this browser: %v; the fixture proves nothing. Body: %s",
					rec.Code, f.engine.issuedLinks(), bindsALink(rec), rec.Body.String())
			}
		})
	}

	// The requests a page sends without a preflight, each carrying the
	// author's address as JSON.
	attacks := []jsonAPIPost{
		{
			name: "a script on a deployable under the cluster's domain, typing the JSON text/plain", contentType: "text/plain;charset=UTF-8",
			body: authorsSignInRequest(), origin: jsonAPISiblingOrigin, secFetchSite: "same-site", secFetchMode: "no-cors",
		},
		{
			name: "a script on another site, typing the JSON text/plain", contentType: "text/plain;charset=UTF-8",
			body: authorsSignInRequest(), origin: jsonAPIAttackerOrigin, secFetchSite: "cross-site", secFetchMode: "no-cors",
		},
		{
			name: "a script sending the JSON as an untyped Blob, which carries no Content-Type",
			body: authorsSignInRequest(), origin: jsonAPISiblingOrigin, secFetchSite: "same-site", secFetchMode: "no-cors",
		},
		{
			name: "a script typing the JSON as a form", contentType: "application/x-www-form-urlencoded",
			body: authorsSignInRequest(), origin: jsonAPISiblingOrigin, secFetchSite: "same-site", secFetchMode: "no-cors",
		},
		{
			name: "a script typing the JSON as multipart", contentType: "multipart/form-data; boundary=x",
			body: authorsSignInRequest(), origin: jsonAPISiblingOrigin, secFetchSite: "same-site", secFetchMode: "no-cors",
		},
		{
			name: "a form on another site posted as text/plain, a top-level navigation", contentType: "text/plain",
			body: textPlainFormBody(), origin: jsonAPIAttackerOrigin, secFetchSite: "cross-site", secFetchMode: "navigate",
		},
		{
			name: "the same form, in a browser that sends no Sec-Fetch-Site", contentType: "text/plain",
			body: textPlainFormBody(), origin: jsonAPIAttackerOrigin,
		},
	}
	for _, attack := range attacks {
		t.Run(attack.name, func(t *testing.T) {
			f := newJSONAPIFixture(t)
			rec := f.serve(attack.request())
			if issued := f.engine.issuedLinks(); len(issued) != 0 || bindsALink(rec) {
				t.Fatalf("status %d: issued a link for %v and bound it to this browser: %v",
					rec.Code, issued, bindsALink(rec))
			}
			if rec.Code != http.StatusUnsupportedMediaType {
				t.Fatalf("status %d, want 415. Body: %s", rec.Code, rec.Body.String())
			}
			if code := errorCode(t, rec.Body.Bytes()); code != "unsupported_media_type" {
				t.Errorf("error %q, want unsupported_media_type", code)
			}
		})
	}

	// A browser client on the allowlist that sends the wrong type by mistake
	// is told why: the refusal carries the CORS headers that let it read the
	// answer, because the check runs inside the CORS middleware.
	t.Run("a browser client on the allowlist sending the wrong type reads why", func(t *testing.T) {
		f := newJSONAPIFixture(t)
		rec := f.serve(jsonAPIPost{
			contentType: "text/plain;charset=UTF-8", body: authorsSignInRequest(),
			origin: jsonAPIAppOrigin, secFetchSite: "same-site", secFetchMode: "cors",
		}.request())
		if issued := f.engine.issuedLinks(); len(issued) != 0 || bindsALink(rec) || rec.Code != http.StatusUnsupportedMediaType {
			t.Fatalf("status %d, issued %v, bound: %v; want 415 and nothing issued", rec.Code, issued, bindsALink(rec))
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != jsonAPIAppOrigin {
			t.Errorf("Access-Control-Allow-Origin %q, want %q: the client cannot read the refusal", got, jsonAPIAppOrigin)
		}
	})
}

// A REQUEST REFUSED FOR ITS TYPE SPENDS NONE OF THE VISITOR'S SIGN-IN BUDGET
// (2026-12-06, server.go).
//
// The anti-abuse stack gives each IP address a few links an hour
// (MEMQL_IDENTITY_RATE_LIMIT_PER_IP_PER_HOUR, 10 by default) and counts a
// request before it looks at anything else. It wrapped the whole route, so it
// also counted the requests the type check went on to refuse. A page on any
// site could have each visitor's browser post until that address's budget was
// spent, and the visitor, with everybody else behind the same address, got no
// link until it refilled. Measured with only these tests applied to
// afc395681: the visitor's own request was refused 429.
func TestARequestRefusedForItsTypeSpendsNoSignInBudget(t *testing.T) {
	const budget = 2
	f := newJSONAPIFixtureWith(t, budget)
	for i := 1; i <= budget+1; i++ {
		rec := f.serve(jsonAPIPost{
			contentType: "text/plain;charset=UTF-8", body: authorsSignInRequest(),
			origin: jsonAPIAttackerOrigin, secFetchSite: "cross-site", secFetchMode: "no-cors",
		}.request())
		if rec.Code != http.StatusUnsupportedMediaType {
			t.Errorf("request %d from another site: status %d, want 415", i, rec.Code)
		}
	}
	rec := f.serve(jsonAPIPost{contentType: "application/json", body: authorsSignInRequest()}.request())
	if rec.Code != http.StatusOK || len(f.engine.issuedLinks()) != 1 {
		t.Fatalf("the visitor's own request after %d refused ones: status %d, issued %v; want 200 and one link. Body: %s",
			budget+1, rec.Code, f.engine.issuedLinks(), rec.Body.String())
	}
}

// THE BUDGET STILL COUNTS EVERY REQUEST THAT IS READ.
func TestTheSignInBudgetStillCountsEveryRequestThatIsRead(t *testing.T) {
	const budget = 2
	f := newJSONAPIFixtureWith(t, budget)
	for i := 1; i <= budget; i++ {
		if rec := f.serve(jsonAPIPost{contentType: "application/json", body: authorsSignInRequest()}.request()); rec.Code != http.StatusOK {
			t.Fatalf("request %d of %d: status %d, want 200. Body: %s", i, budget, rec.Code, rec.Body.String())
		}
	}
	rec := f.serve(jsonAPIPost{contentType: "application/json", body: authorsSignInRequest()}.request())
	if rec.Code != http.StatusTooManyRequests || len(f.engine.issuedLinks()) != budget {
		t.Fatalf("request %d: status %d, issued %d links; want 429 and %d",
			budget+1, rec.Code, len(f.engine.issuedLinks()), budget)
	}
}

// JSON TYPED AS JSON TAKES A PREFLIGHT, WHICH ONLY THE ALLOWLIST PASSES.
//
// application/json is not a type a browser sends across origins without asking
// first, and identity answers the question only for an origin on its CORS
// allowlist (cors.go). So a page elsewhere that types its JSON correctly never
// gets to send it, and the media-type check above leaves it no other way.
// Unchanged behaviour, kept as the half of the argument the check relies on.
func TestOnlyTheAllowlistPassesTheJSONAPIPreflight(t *testing.T) {
	origins := []struct {
		origin string
		passes bool
	}{
		{jsonAPIAppOrigin, true},
		{jsonAPISiblingOrigin, false},
		{jsonAPIAttackerOrigin, false},
	}
	for _, o := range origins {
		t.Run(o.origin, func(t *testing.T) {
			f := newJSONAPIFixture(t)
			req := httptest.NewRequest(http.MethodOptions, jsonAPIBase+"/auth/magic-link", nil)
			req.Header.Set("Origin", o.origin)
			req.Header.Set("Access-Control-Request-Method", http.MethodPost)
			req.Header.Set("Access-Control-Request-Headers", "content-type")
			rec := f.serve(req)
			allowed := rec.Header().Get("Access-Control-Allow-Origin") == o.origin &&
				rec.Header().Get("Access-Control-Allow-Credentials") == "true" &&
				strings.Contains(strings.ToLower(rec.Header().Get("Access-Control-Allow-Headers")), "content-type")
			if allowed != o.passes {
				t.Fatalf("preflight from %s passes: %v, want %v (headers %v)", o.origin, allowed, o.passes, rec.Header())
			}
			if len(f.engine.issuedLinks()) != 0 {
				t.Fatalf("a preflight issued a link: %v", f.engine.issuedLinks())
			}
		})
	}
}
