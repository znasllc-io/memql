package http

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/znasllc-io/memql/component/identity"
)

// passkey_work_session_test.go -- a passkey approval is made on the session of
// the page that asks for it.
//
// A session for a deployable is a token of its own kind, and identity's
// routes take a MemQL OS session and no other: a deployable's page must not
// mint the person a personal access token or change how they sign in. One
// route family is the exception by design. A goal's plan is approved with a
// passkey from the page the goal runs in, and for an installed product that
// page is the product's, signed in to its own destination. So the plan
// routes ask which destination the request's Origin is and admit exactly the
// session for it, and every other passkey route asks the same question and
// takes MemQL OS alone.

const (
	passkeyStudioScope = "site:installed-studio:production"
	passkeyOfficeScope = "site:installed-office:production"
)

func passkeyPage(label string) string { return "https://" + label + "." + destinationDomain }

// passkeyWorkServer is an identity node of an installation with MemQL OS, a
// product that fronts its own deployable (studio, as its setup registers it:
// the plan client and a general passkey client) and a deployable served by
// the platform (office, a plan frame parent only).
func passkeyWorkServer(t *testing.T, sites identity.WorkSiteCatalog) (*Server, *bytes.Buffer) {
	t.Helper()
	a := newHTTPSoftwareAuthenticator(t)
	s, e := newPasskeyLoginServer(t, loginPasskeyRow(a, passkeyTestUserId, 0, true))
	s.Store.Engine = callkeyBrowserEngine{e}
	s.Cfg.BaseURL = "https://identity." + destinationDomain
	s.Cfg.Bootstrap.Domain = destinationDomain
	s.Cfg.RegisteredClients = []identity.RegisteredClient{
		{ClientId: "shell", RedirectURIs: []string{passkeyPage("os") + "/auth/callback"}},
		{ClientId: "studio", Site: "studio-app", RedirectURIs: []string{passkeyPage("studio") + "/auth/callback"}},
		{ClientId: "office", RedirectURIs: []string{passkeyPage("office") + "/auth/callback"}},
	}
	s.Cfg.PlanFrameOrigin = passkeyPage("studio")
	s.Cfg.PlanFrameOrigins = []string{passkeyPage("office")}
	s.WorkSites = sites
	var logs bytes.Buffer
	s.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	return s, &logs
}

// passkeyAsk is one approval request as a page sends it: its own Origin, the
// access token it holds and the browser's refresh cookie.
func passkeyAsk(t *testing.T, s *Server, method, path, from, minted string) *http.Request {
	t.Helper()
	token, _, err := s.Issuer.IssueAccessToken(identity.IssueInput{UserId: passkeyTestUserId, SessionId: "fixture-session", WorkScope: minted}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(method, from+path, strings.NewReader("{}"))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Origin", from)
	req.AddCookie(&http.Cookie{Name: refreshCookieName, Value: "local-fixture-cookie"})
	return req
}

var passkeyPlanPages = []string{passkeyPage("os"), passkeyPage("studio"), passkeyPage("office")}

func TestAPlanApprovalIsMadeOnTheSessionOfThePageThatAsks(t *testing.T) {
	for _, tc := range []struct {
		name         string
		minted, from string
		admitted     bool
	}{
		{"a MemQL OS session from MemQL OS", "", passkeyPage("os"), true},
		{"a deployable's session from the product's front address", passkeyStudioScope, passkeyPage("studio"), true},
		{"a deployable's session from the deployable", passkeyOfficeScope, passkeyPage("office"), true},
		{"a MemQL OS session from a product's front address", "", passkeyPage("studio"), false},
		{"a MemQL OS session from a deployable", "", passkeyPage("office"), false},
		{"a deployable's session from MemQL OS", passkeyStudioScope, passkeyPage("os"), false},
		{"a deployable's session from another deployable", passkeyStudioScope, passkeyPage("office"), false},
		{"a deployable's sandbox session from its production address", "site:installed-office:sandbox", passkeyPage("office"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := passkeyWorkServer(t, destinations{})
			rec := httptest.NewRecorder()

			claims := s.pagePasskeyActor(rec, passkeyAsk(t, s, http.MethodPost, "/auth/webauthn/goal-plan/review", tc.from, tc.minted), passkeyPlanPages)

			if !tc.admitted {
				if claims != nil {
					t.Fatalf("admitted as %q in destination %q", claims.Subject, claims.WorkScope)
				}
				if rec.Code != http.StatusUnauthorized {
					t.Fatalf("refused with %d %s; want 401, the answer that sends the page to sign in again", rec.Code, rec.Body)
				}
				return
			}
			if claims == nil {
				t.Fatalf("refused: %d %s", rec.Code, rec.Body)
			}
			if claims.Subject != passkeyTestUserId || claims.WorkScope != tc.minted {
				t.Fatalf("admitted as %q in destination %q, want %q in %q", claims.Subject, claims.WorkScope, passkeyTestUserId, tc.minted)
			}
		})
	}
}

// Every other passkey approval is one a person makes in MemQL OS (a request a
// deployable handed over to be approved there). The product's front address
// is a general passkey client of this installation, so the Origin list alone
// admits its page: the destination of that Origin is what refuses it, with
// either kind of session.
func TestAnApprovalMadeInMemQLOSIsRefusedFromADeployablesPage(t *testing.T) {
	for _, tc := range []struct {
		name         string
		minted, from string
		status       int
	}{
		{"a MemQL OS session from MemQL OS", "", passkeyPage("os"), http.StatusOK},
		{"a deployable's session from MemQL OS", passkeyStudioScope, passkeyPage("os"), http.StatusUnauthorized},
		{"a deployable's session from the product's front address", passkeyStudioScope, passkeyPage("studio"), http.StatusForbidden},
		{"a MemQL OS session from the product's front address", "", passkeyPage("studio"), http.StatusForbidden},
		{"a deployable's session from the deployable", passkeyOfficeScope, passkeyPage("office"), http.StatusForbidden},
		{"a MemQL OS session from the deployable", "", passkeyPage("office"), http.StatusForbidden},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _ := passkeyWorkServer(t, destinations{})
			rec := httptest.NewRecorder()

			claims := s.browserPasskeyActor(rec, passkeyAsk(t, s, http.MethodPost, "/auth/webauthn/callkey/begin", tc.from, tc.minted), passkeyPlanPages)

			if tc.status == http.StatusOK {
				if claims == nil || claims.WorkScope != "" {
					t.Fatalf("refused, or admitted in a destination: %v %d %s", claims, rec.Code, rec.Body)
				}
				return
			}
			if claims != nil {
				t.Fatalf("admitted as %q in destination %q", claims.Subject, claims.WorkScope)
			}
			if rec.Code != tc.status {
				t.Fatalf("refused with %d %s, want %d", rec.Code, rec.Body, tc.status)
			}
		})
	}
}

// A destination that cannot be decided admits nobody, and says which of the
// two things happened: the page is not one this session may approve from, or
// the catalog did not answer and the person should try again.
func TestAPasskeyApprovalFromAnUndecidedOriginIsRefused(t *testing.T) {
	for _, tc := range []struct {
		name, from string
		sites      identity.WorkSiteCatalog
		status     int
	}{
		{"a name under the installation's domain that is nobody's", passkeyPage("unclaimed"), destinations{}, http.StatusForbidden},
		{"a catalog that cannot be read", passkeyPage("office"), destinations{failure: errors.New("database unavailable")}, http.StatusServiceUnavailable},
		{"a node with no catalog", passkeyPage("office"), nil, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for _, minted := range []string{"", passkeyOfficeScope} {
				for name, actor := range map[string]func(*Server, http.ResponseWriter, *http.Request, []string) *identity.AccessTokenClaims{
					"a plan approval":         (*Server).pagePasskeyActor,
					"an approval in MemQL OS": (*Server).browserPasskeyActor,
				} {
					s, logs := passkeyWorkServer(t, tc.sites)
					rec := httptest.NewRecorder()
					if claims := actor(s, rec, passkeyAsk(t, s, http.MethodPost, "/auth/webauthn/goal-plan/review", tc.from, minted), []string{tc.from}); claims != nil {
						t.Fatalf("%s, minted %q: admitted in destination %q", name, minted, claims.WorkScope)
					}
					if rec.Code != tc.status {
						t.Fatalf("%s, minted %q: answered %d %s, want %d", name, minted, rec.Code, rec.Body, tc.status)
					}
					line := logs.String()
					if !strings.Contains(line, "passkey_work_destination_refused") || !strings.Contains(line, strings.TrimPrefix(tc.from, "https://")) {
						t.Fatalf("%s: no line names the refusal and the origin; logged: %q", name, line)
					}
				}
			}
		})
	}
}

// The routes themselves, through the mux: which of them a deployable's page
// reaches with its own session. A handler that took the wrong actor would
// pass every test of the actors.
func TestOnlyThePlanApprovalRoutesTakeADeployablesSession(t *testing.T) {
	// What the two actors answer when they refuse. Anything else was written
	// by the handler behind them, which is what "reached" means here: the
	// request body is empty on purpose, so every handler stops at its own
	// first check.
	refusals := map[string]bool{"origin_refused": true, "unauthenticated": true, "session_required": true, "account_unavailable": true, "rate_limited": true}

	for _, route := range []struct {
		method, path string
		plan         bool
	}{
		{http.MethodPost, "/auth/webauthn/goal-plan/review", true},
		{http.MethodPost, "/auth/webauthn/goal-plan/begin", true},
		{http.MethodPost, "/auth/webauthn/goal-plan/finish", true},
		{http.MethodPost, "/auth/webauthn/callkey/begin", false},
		{http.MethodPost, "/auth/webauthn/callkey/finish", false},
		{http.MethodGet, "/auth/webauthn/callkey/links", false},
		{http.MethodPost, "/auth/webauthn/callkey/unlink", false},
	} {
		for _, tc := range []struct {
			name         string
			minted, from string
			reached      bool
		}{
			{"MemQL OS on its own session", "", passkeyPage("os"), true},
			{"the product's page on its own session", passkeyStudioScope, passkeyPage("studio"), route.plan},
			{"the product's page on a MemQL OS session", "", passkeyPage("studio"), false},
			{"MemQL OS on a deployable's session", passkeyStudioScope, passkeyPage("os"), false},
		} {
			t.Run(route.path+": "+tc.name, func(t *testing.T) {
				s, _ := passkeyWorkServer(t, destinations{})
				mux := http.NewServeMux()
				s.Mount(mux)
				rec := httptest.NewRecorder()

				mux.ServeHTTP(rec, passkeyAsk(t, s, route.method, route.path, tc.from, tc.minted))

				var answer struct {
					Error     string `json:"error"`
					ErrorCode string `json:"errorCode"`
				}
				_ = json.Unmarshal(rec.Body.Bytes(), &answer)
				refused := refusals[answer.Error] || refusals[answer.ErrorCode]
				if refused == tc.reached {
					t.Fatalf("reached=%v, want %v: %d %s", !refused, tc.reached, rec.Code, rec.Body)
				}
				if !tc.reached && rec.Code != http.StatusUnauthorized && rec.Code != http.StatusForbidden {
					t.Fatalf("refused with %d %s; want 401 or 403", rec.Code, rec.Body)
				}
			})
		}
	}
}

// Every other bearer route of this server takes a MemQL OS session only. The
// route list is held by TestEveryIdentityBearerRouteRefusesADeployableSession
// (component/identity); this is the behaviour at the one place they all pass.
func TestIdentitysBearerRoutesRefuseADeployableSession(t *testing.T) {
	s, _ := passkeyWorkServer(t, destinations{})
	for _, tc := range []struct {
		name, minted string
		admitted     bool
	}{
		{"a MemQL OS session", "", true},
		{"a deployable's session", passkeyOfficeScope, false},
	} {
		token, _, err := s.Issuer.IssueAccessToken(identity.IssueInput{UserId: passkeyTestUserId, SessionId: "fixture-session", WorkScope: tc.minted}, time.Now().UTC())
		if err != nil {
			t.Fatal(err)
		}
		req := httptest.NewRequest(http.MethodGet, "https://identity."+destinationDomain+"/me/tokens", nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		claims, ok := s.requireBearer(rec, req)
		if ok != tc.admitted || (claims != nil) != tc.admitted {
			t.Fatalf("%s: admitted=%v (%d %s), want %v", tc.name, ok, rec.Code, rec.Body, tc.admitted)
		}
		if !tc.admitted && rec.Code != http.StatusUnauthorized {
			t.Fatalf("%s: refused with %d, want 401", tc.name, rec.Code)
		}
	}
}
