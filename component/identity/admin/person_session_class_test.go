package admin

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/znasllc-io/memql/component/identity"
	identityweb "github.com/znasllc-io/memql/component/identity/web"
)

// person_session_class_test.go -- the admin gate admits only a person's own
// signed-in session.
//
// THE FAULT. requireAdmin and handleEstablish verified a token's signature and
// then asked one question, its role claim. The class was never read. Every
// machine class is refused today only because none of their mints writes a
// role claim, which is an accident of the mints and not a decision of the
// gate: a class that carries one is admitted, and handleEstablish then plants
// it as the browser's memql_admin cookie, the cookie every /me/* page reads.
//
// And a refusal signed the person out. writeAuthError cleared memql_admin on
// every HTML refusal, including one of a token that came in the Authorization
// header while the person's own cookie rode along untouched: "clear the bad
// cookie" cleared a good one.

const classTestPerson = "v1:identity:user:route-gate"

type classToken struct {
	name  string
	token string
}

// otherClassTokens mints one token of each class that is not a person's own
// session, every one of them signed by the gate's own issuer. The last carries
// everything a person's owner token carries, with a class nobody defined: no
// mint produces it today, and it is here so a class added later is refused
// until somebody decides otherwise.
func otherClassTokens(t *testing.T, iss *identity.JWTIssuer) []classToken {
	t.Helper()
	now := time.Now().UTC()
	must := func(token string, _ time.Time, err error) string {
		t.Helper()
		if err != nil {
			t.Fatalf("mint: %v", err)
		}
		return token
	}
	return []classToken{
		{"an app_session token", must(iss.IssueAppSessionAccessToken(identity.ServiceAccountIssueInput{
			Subject: classTestPerson, Label: "app-session:run-1"}, now))},
		{"a badge token", must(iss.IssueBadgeGrantToken(identity.BadgeGrantIssueInput{
			UserId: classTestPerson, RoleCeiling: "owner", BadgeIdentityId: "v1:identity:identity:bdg-class"}, now))},
		{"a service_account token", must(iss.IssueServiceAccountAccessToken(identity.ServiceAccountIssueInput{
			Subject: "system:deploy-gate", Label: "deploy-gate"}, now))},
		{"a node token", must(iss.IssueNodeAccessToken(identity.NodeIssueInput{
			IdentityId: "v1:identity:identity:node-token-1", NodeId: "bff-1", NodeType: "bff"}, now))},
		{"a token of a class nobody defined", must(iss.IssueAccessToken(identity.IssueInput{
			UserId: classTestPerson, Email: "route-gate@test.invalid", SessionId: "sess-admin-1",
			Role: "owner", Class: "a-class-nobody-defined"}, now))},
	}
}

// classGateRequest presents a token as a Bearer with the person's own admin
// cookie riding along, as an HTML browser request (the path that clears
// cookies) or as an XHR one.
func classGateRequest(method, path, bearer, personsCookie string, asJSON bool) *http.Request {
	req := httptest.NewRequest(method, path, strings.NewReader(""))
	if asJSON {
		req.Header.Set("Accept", "application/json")
	} else {
		req.Header.Set("Accept", "text/html")
	}
	if method != http.MethodGet {
		const csrf = "class-gate-csrf-token"
		req.AddCookie(&http.Cookie{Name: identityweb.CSRFCookieName, Value: csrf})
		req.Header.Set("X-CSRF-Token", csrf)
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if personsCookie != "" {
		req.AddCookie(&http.Cookie{Name: adminCookieName, Value: personsCookie})
	}
	return req
}

// adminCookieWrites lists every Set-Cookie of memql_admin in an answer, set or
// cleared.
func adminCookieWrites(rec *httptest.ResponseRecorder) []string {
	var out []string
	for _, c := range rec.Result().Cookies() {
		if c.Name == adminCookieName {
			if c.Value == "" || c.MaxAge < 0 {
				out = append(out, "cleared")
			} else {
				out = append(out, "set")
			}
		}
	}
	return out
}

func TestTheAdminGateAdmitsOnlyAPersonsOwnSession(t *testing.T) {
	_, iss, _, _ := newRouteGateServer(t)
	personsCookie := routeGateToken(t, iss, "owner")

	t.Run("the person's own owner session is admitted", func(t *testing.T) {
		srv, _, _, _ := newRouteGateServer(t)
		srv.Issuer = iss
		mux := http.NewServeMux()
		srv.Mount(mux)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, classGateRequest("GET", "/admin/", personsCookie, "", true))
		if rec.Code != http.StatusGone {
			t.Fatalf("status %d: the control must reach the handler, or the cases below prove nothing", rec.Code)
		}
	})

	for _, tok := range otherClassTokens(t, iss) {
		for _, asJSON := range []bool{true, false} {
			shape := "an HTML request"
			if asJSON {
				shape = "an XHR request"
			}
			t.Run(tok.name+", "+shape, func(t *testing.T) {
				srv, _, _, audit := newRouteGateServer(t)
				srv.Issuer = iss
				mux := http.NewServeMux()
				srv.Mount(mux)
				rec := httptest.NewRecorder()
				mux.ServeHTTP(rec, classGateRequest("GET", "/admin/", tok.token, personsCookie, asJSON))

				if rec.Code == http.StatusGone {
					t.Errorf("%s was admitted: the handler behind the gate ran", tok.name)
				}
				if asJSON && rec.Code != http.StatusForbidden {
					t.Errorf("%s: status %d, want 403", tok.name, rec.Code)
				}
				if writes := adminCookieWrites(rec); len(writes) != 0 {
					t.Errorf("%s: the answer %v the person's memql_admin cookie; refusing a token that came in the "+
						"Authorization header must not sign out the browser it was sent from", tok.name, writes)
				}
				var reason string
				for _, ev := range audit.snapshot() {
					if ev.Action == "admin_auth_forbidden" {
						reason = ev.FailureReason
					}
				}
				if !strings.HasPrefix(reason, "caller_class_") {
					t.Errorf("%s: the refusal was recorded as %q, want the class it was refused for", tok.name, reason)
				}
			})
		}
	}
}

func TestOnlyAPersonsOwnSessionEstablishesTheAdminCookie(t *testing.T) {
	_, iss, _, _ := newRouteGateServer(t)
	establish := func(token string) (*httptest.ResponseRecorder, *routeGateAudit) {
		srv, _, _, audit := newRouteGateServer(t)
		srv.Issuer = iss
		mux := http.NewServeMux()
		srv.Mount(mux)
		req := httptest.NewRequest("POST", "/admin/establish", strings.NewReader(url.Values{"token": {token}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, req)
		return rec, audit
	}

	if rec, _ := establish(routeGateToken(t, iss, "owner")); len(adminCookieWrites(rec)) != 1 || adminCookieWrites(rec)[0] != "set" {
		t.Fatalf("the person's own owner session must establish the cookie (status %d, cookies %v)", rec.Code, adminCookieWrites(rec))
	}

	for _, tok := range otherClassTokens(t, iss) {
		t.Run(tok.name, func(t *testing.T) {
			rec, audit := establish(tok.token)
			if writes := adminCookieWrites(rec); len(writes) != 0 {
				t.Errorf("%s: the answer %v memql_admin, the cookie every /me/* page reads", tok.name, writes)
			}
			if loc := rec.Header().Get("Location"); !strings.HasPrefix(loc, "/admin/login?") {
				t.Errorf("%s: status %d Location %q, want the sign-in page with an error", tok.name, rec.Code, loc)
			}
			for _, ev := range audit.snapshot() {
				if ev.Action == "admin_established" {
					t.Errorf("%s: an admin session was recorded as established for %s", tok.name, ev.ActorUserId)
				}
			}
		})
	}
}

// Signing out is open to anybody: it clears the browser's own cookie and
// nothing else. What a token decides is whom the audit row names, and only a
// person's own session may name its person.
func TestAnAdminSignOutIsAttributedOnlyToAPersonsOwnSession(t *testing.T) {
	_, iss, _, _ := newRouteGateServer(t)
	signOut := func(token string) []identity.AuditEvent {
		srv, _, _, audit := newRouteGateServer(t)
		srv.Issuer = iss
		mux := http.NewServeMux()
		srv.Mount(mux)
		rec := httptest.NewRecorder()
		mux.ServeHTTP(rec, classGateRequest("POST", "/admin/logout", token, "", false))
		if loc := rec.Header().Get("Location"); !strings.HasPrefix(loc, "/admin/login?") {
			t.Fatalf("status %d Location %q: sign-out must still land on the sign-in page", rec.Code, loc)
		}
		return audit.snapshot()
	}

	attributed := func(events []identity.AuditEvent) string {
		for _, ev := range events {
			if ev.Action == "admin_logout" {
				return ev.ActorUserId
			}
		}
		return ""
	}
	if got := attributed(signOut(routeGateToken(t, iss, "owner"))); got != classTestPerson {
		t.Fatalf("the person's own session must be named on its sign-out, got %q", got)
	}
	for _, tok := range otherClassTokens(t, iss) {
		if got := attributed(signOut(tok.token)); got != "" {
			t.Errorf("%s: a sign-out was recorded as %s's", tok.name, got)
		}
	}
}
