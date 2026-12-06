package admin

import (
	"errors"
	"go/ast"
	"go/parser"
	"go/token"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/verifier"
)

// session_standing_test.go -- the admin gate and /admin/establish admit only a
// session that still stands.
//
// THE FAULT. requireAdmin and handleEstablish verified a token's signature,
// its class and its role, and never asked whether its session still stands:
// whether it was signed out, whether its person is still active, whether the
// person's access changed after it was minted. Every other place identity
// verifies a token for a person asks (component/identity/web, the /me/* pages;
// component/identity/http, the bearer routes). The gate guards only the 410
// that says where the console went, but establish plants the token it is given
// as memql_admin, the cookie every /me/* page and the single sign-on probe
// read: a session its person ended with "sign out everywhere" could be planted
// in a browser again for the rest of its token's life.

// standingRefusal is a state of the rows in which a token must not be
// admitted, and the refusal the check gives for it.
type standingRefusal struct {
	name   string
	change func(*routeGateRows)
	token  func(*testing.T, *identity.JWTIssuer) string
	want   error
}

func standingRefusals() []standingRefusal {
	owner := func(t *testing.T, iss *identity.JWTIssuer) string { return routeGateToken(t, iss, "owner") }
	return []standingRefusal{
		{"its session was signed out", func(r *routeGateRows) { r.sessionRevoked = true }, owner, verifier.ErrSessionRevoked},
		{"its session is not on record", func(r *routeGateRows) { r.sessionMissing = true }, owner, verifier.ErrSessionUnknown},
		{"its person was deactivated", func(r *routeGateRows) { r.personInactive = true }, owner, verifier.ErrPersonInactive},
		{"its person's access changed after it was minted", func(r *routeGateRows) { r.personEpoch = 1 }, owner, verifier.ErrTokenSuperseded},
		{"it names no session", func(*routeGateRows) {}, func(t *testing.T, iss *identity.JWTIssuer) string {
			t.Helper()
			tok, _, err := iss.IssueAccessToken(identity.IssueInput{
				UserId: classTestPerson, Email: "route-gate@test.invalid", Role: "owner",
			}, time.Now().UTC())
			if err != nil {
				t.Fatalf("mint: %v", err)
			}
			return tok
		}, verifier.ErrSessionUnknown},
	}
}

// establishFromTheSignInPage posts a token to /admin/establish the way the
// sign-in page's own form does, so that only the session decides.
func establishFromTheSignInPage(f *routeGateFixture, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, "https://identity.test/admin/establish",
		strings.NewReader(url.Values{"token": {token}}.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Origin", "https://identity.test")
	mux := http.NewServeMux()
	f.srv.Mount(mux)
	rec := httptest.NewRecorder()
	mux.ServeHTTP(rec, req)
	return rec
}

func auditReason(events []identity.AuditEvent, action string) (string, bool) {
	for _, ev := range events {
		if ev.Action == action {
			return ev.FailureReason, true
		}
	}
	return "", false
}

func TestAnAdminSessionIsEstablishedOnlyForASessionThatStands(t *testing.T) {
	t.Run("a session that stands is established", func(t *testing.T) {
		f := newRouteGateFixture(t)
		rec := establishFromTheSignInPage(f, routeGateToken(t, f.iss, "owner"))
		if writes := adminCookieWrites(rec); len(writes) != 1 || writes[0] != "set" {
			t.Fatalf("status %d, cookies %v: a standing owner session must be established, or the cases below prove nothing",
				rec.Code, writes)
		}
	})

	for _, c := range standingRefusals() {
		t.Run(c.name, func(t *testing.T) {
			f := newRouteGateFixture(t)
			f.rows.set(c.change)
			rec := establishFromTheSignInPage(f, c.token(t, f.iss))

			if writes := adminCookieWrites(rec); len(writes) != 0 {
				t.Errorf("the answer %v memql_admin: a session that no longer stands was planted as the cookie "+
					"every /me/* page and the single sign-on probe read", writes)
			}
			if loc := rec.Header().Get("Location"); !strings.HasPrefix(loc, "/admin/login?") || !strings.Contains(loc, "flash_kind=error") {
				t.Errorf("status %d Location %q, want the sign-in page with an error", rec.Code, loc)
			}
			events := f.audit.snapshot()
			if _, ok := auditReason(events, "admin_established"); ok {
				t.Errorf("an admin session was recorded as established")
			}
			if reason, ok := auditReason(events, "admin_establish_forbidden"); !ok || reason != c.want.Error() {
				t.Errorf("the refusal was recorded as %q (recorded: %v), want admin_establish_forbidden with %q",
					reason, ok, c.want.Error())
			}
		})
	}
}

// A check that could not be made establishes nothing, and says so: the person
// is not told their session is over, because nothing says it is.
func TestAnAdminSessionIsNotEstablishedWhileItsSessionCannotBeChecked(t *testing.T) {
	f := newRouteGateFixture(t)
	f.rows.set(func(r *routeGateRows) { r.unreadable = errors.New("database unavailable") })
	rec := establishFromTheSignInPage(f, routeGateToken(t, f.iss, "owner"))

	if writes := adminCookieWrites(rec); len(writes) != 0 {
		t.Errorf("the answer %v memql_admin while the session could not be checked", writes)
	}
	if loc := rec.Header().Get("Location"); !strings.HasPrefix(loc, "/admin/login?") || !strings.Contains(loc, "flash_kind=error") {
		t.Errorf("status %d Location %q, want the sign-in page with an error", rec.Code, loc)
	}
	events := f.audit.snapshot()
	if _, ok := auditReason(events, "admin_established"); ok {
		t.Errorf("an admin session was recorded as established while its session could not be checked")
	}
	if reason, ok := auditReason(events, "admin_establish_failed"); !ok || reason != "session_check_unavailable" {
		t.Errorf("recorded %q (recorded: %v), want admin_establish_failed with session_check_unavailable", reason, ok)
	}
}

func TestTheAdminGateAdmitsOnlyASessionThatStands(t *testing.T) {
	for _, asCookie := range []bool{true, false} {
		carrier := "as a Bearer"
		if asCookie {
			carrier = "as the memql_admin cookie"
		}
		present := func(token string, asJSON bool) *http.Request {
			if asCookie {
				return classGateRequest("GET", "/admin/", "", token, asJSON)
			}
			return classGateRequest("GET", "/admin/", token, "", asJSON)
		}

		t.Run("a session that stands is admitted, "+carrier, func(t *testing.T) {
			f := newRouteGateFixture(t)
			mux := http.NewServeMux()
			f.srv.Mount(mux)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, present(routeGateToken(t, f.iss, "owner"), true))
			if rec.Code != http.StatusGone {
				t.Fatalf("status %d: the control must reach the handler, or the cases below prove nothing", rec.Code)
			}
		})

		for _, c := range standingRefusals() {
			for _, asJSON := range []bool{true, false} {
				shape := "an HTML request"
				if asJSON {
					shape = "an XHR request"
				}
				t.Run(c.name+", "+carrier+", "+shape, func(t *testing.T) {
					f := newRouteGateFixture(t)
					f.rows.set(c.change)
					mux := http.NewServeMux()
					f.srv.Mount(mux)
					rec := httptest.NewRecorder()
					mux.ServeHTTP(rec, present(c.token(t, f.iss), asJSON))

					if rec.Code == http.StatusGone {
						t.Fatalf("admitted: the handler behind the gate ran for a session that no longer stands")
					}
					if asJSON && rec.Code != http.StatusUnauthorized {
						t.Errorf("status %d, want 401", rec.Code)
					}
					if !asJSON {
						if loc := rec.Header().Get("Location"); !strings.HasPrefix(loc, "/admin/login?") {
							t.Errorf("status %d Location %q, want the sign-in page", rec.Code, loc)
						}
					}
					// The cookie of a session that is over is cleared, as an
					// expired one is: no later request can be admitted on it.
					// A Bearer was the token judged, so the cookie riding
					// along is not touched (person_session_class_test.go).
					writes := adminCookieWrites(rec)
					switch {
					case asCookie && !asJSON:
						if len(writes) != 1 || writes[0] != "cleared" {
							t.Errorf("memql_admin writes %v, want the dead session's cookie cleared", writes)
						}
					default:
						if len(writes) != 0 {
							t.Errorf("memql_admin writes %v, want none", writes)
						}
					}
					if reason, ok := auditReason(f.audit.snapshot(), "admin_auth_failed"); !ok || reason != c.want.Error() {
						t.Errorf("the refusal was recorded as %q (recorded: %v), want admin_auth_failed with %q",
							reason, ok, c.want.Error())
					}
				})
			}
		}
	}
}

// A check that could not be made is neither a refusal nor an admission: the
// gate answers 503, and the cookie, which may be a perfectly good session, is
// left alone.
func TestTheAdminGateAnswersUnavailableWhileTheSessionCannotBeChecked(t *testing.T) {
	for _, asJSON := range []bool{true, false} {
		shape := "an HTML request"
		if asJSON {
			shape = "an XHR request"
		}
		t.Run(shape, func(t *testing.T) {
			f := newRouteGateFixture(t)
			f.rows.set(func(r *routeGateRows) { r.unreadable = errors.New("database unavailable") })
			mux := http.NewServeMux()
			f.srv.Mount(mux)
			rec := httptest.NewRecorder()
			mux.ServeHTTP(rec, classGateRequest("GET", "/admin/", "", routeGateToken(t, f.iss, "owner"), asJSON))

			if rec.Code != http.StatusServiceUnavailable {
				t.Errorf("status %d, want 503", rec.Code)
			}
			if rec.Header().Get("Retry-After") == "" {
				t.Errorf("no Retry-After on a check that could not be made")
			}
			if writes := adminCookieWrites(rec); len(writes) != 0 {
				t.Errorf("memql_admin writes %v: a session nothing is known to be wrong with was signed out", writes)
			}
			if reason, ok := auditReason(f.audit.snapshot(), "admin_auth_failed"); !ok || reason != "session_check_unavailable" {
				t.Errorf("recorded %q (recorded: %v), want admin_auth_failed with session_check_unavailable", reason, ok)
			}
		})
	}
}

// EVERY FUNCTION HERE THAT VERIFIES A TOKEN ASKS WHETHER ITS SESSION STANDS.
//
// The two that admit somebody forgot the second question, so this reads the
// package's source: a function that calls VerifyAccessToken must also call
// SessionStanding (component/identity/web, the /me/* pages' own decision).
// One is exempt by name, for the reason written beside it.
func TestEveryAdminRouteThatVerifiesATokenAsksWhetherItsSessionStands(t *testing.T) {
	exempt := map[string]string{
		// Sign-out admits nothing and sets nothing: it clears the browser's
		// cookie whatever is presented, and the token decides only whose name
		// the audit entry carries.
		"claimsFromRequestToken": "names the person on a sign-out",
	}

	fset := token.NewFileSet()
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	var verifiers []string
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") {
			continue
		}
		file, err := parser.ParseFile(fset, name, nil, 0)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			calls := map[string]bool{}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				if call, ok := n.(*ast.CallExpr); ok {
					if sel, ok := call.Fun.(*ast.SelectorExpr); ok {
						calls[sel.Sel.Name] = true
					}
				}
				return true
			})
			if !calls["VerifyAccessToken"] {
				continue
			}
			verifiers = append(verifiers, fn.Name.Name)
			if _, ok := exempt[fn.Name.Name]; ok {
				continue
			}
			if !calls["SessionStanding"] {
				t.Errorf("%s (%s) verifies an access token and never asks whether its session still stands.\n"+
					"A signature says the token was minted and has not expired; it does not say the person has since\n"+
					"signed out, lost the role it was minted with, or been deactivated. Ask s.WebServer.SessionStanding\n"+
					"with the claims.", fn.Name.Name, name)
			}
		}
	}
	sort.Strings(verifiers)
	want := []string{"claimsFromRequestToken", "handleEstablish", "requireAdmin"}
	if strings.Join(verifiers, ",") != strings.Join(want, ",") {
		t.Errorf("the functions that verify a token are %v, want %v: a new one landed, or one was renamed; "+
			"check it asks about the session and update this list", verifiers, want)
	}
}
