package http

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/refresh"
)

// destinations is a site catalog with two deployables, or one that cannot be
// read.
type destinations struct{ failure error }

const destinationDomain = "memql.example.test"

func (d destinations) SiteByHostname(_ context.Context, hostname string) (*identity.WorkSite, error) {
	if d.failure != nil {
		return nil, d.failure
	}
	for label, id := range map[string]string{"office": "installed-office", "studio-app": "installed-studio"} {
		if hostname == label+"."+destinationDomain {
			return &identity.WorkSite{ID: id, Hostname: hostname, Kind: "spa", Status: "live"}, nil
		}
	}
	return nil, nil
}

func (d destinations) SiteForCustomDomain(context.Context, string) (*identity.WorkSite, error) {
	return nil, d.failure
}

// The browser's refresh cookie is presented from whichever origin asks. A
// refresh from an origin that may not have an OS session is refused BEFORE the
// credential is looked at: this server has no rotator at all, so reaching it
// would be a nil dereference. The two answers are different on the wire, and
// each leaves a line an operator can find: with neither, a sign-in that fails
// for everybody shows up as nothing but a status code.
func TestARefreshIsRefusedByItsOriginBeforeTheCredentialIsRead(t *testing.T) {
	shell := identity.RegisteredClient{ClientId: "shell", RedirectURIs: []string{"https://os." + destinationDomain + "/auth/callback"}}

	for _, test := range []struct {
		name, origin  string
		sites         identity.WorkSiteCatalog
		status        int
		code, message string
	}{
		{"a deployable with no callback registered there", "https://office." + destinationDomain, destinations{},
			http.StatusUnauthorized, "invalid_grant", "Sign in to this Work destination."},
		{"a name under the installation's domain that is nobody's", "https://unclaimed." + destinationDomain, destinations{},
			http.StatusUnauthorized, "invalid_grant", "Sign in to this Work destination."},
		{"a page whose origin the browser withheld", "null", destinations{},
			http.StatusUnauthorized, "invalid_grant", "Sign in to this Work destination."},
		{"a catalog that cannot be read", "https://elsewhere.example", destinations{failure: errors.New("database unavailable")},
			http.StatusServiceUnavailable, "temporarily_unavailable", "Could not verify the Work destination."},
		{"a node with no catalog", "https://elsewhere.example", nil,
			http.StatusServiceUnavailable, "temporarily_unavailable", "Could not verify the Work destination."},
	} {
		t.Run(test.name, func(t *testing.T) {
			var logs bytes.Buffer
			server := &Server{
				Cfg:       identity.Config{BaseURL: "https://identity." + destinationDomain, RegisteredClients: []identity.RegisteredClient{shell}},
				WorkSites: test.sites,
				Logger:    slog.New(slog.NewJSONHandler(&logs, nil)),
			}
			request := httptest.NewRequest(http.MethodPost, "/auth/refresh", nil)
			request.AddCookie(&http.Cookie{Name: refreshCookieName, Value: "an-opaque-credential"})
			request.Header.Set("Origin", test.origin)
			response := httptest.NewRecorder()

			server.handleRefresh(response, request)

			body := response.Body.String()
			if response.Code != test.status || !strings.Contains(body, `"`+test.code+`"`) || !strings.Contains(body, test.message) {
				t.Fatalf("answered %d %s", response.Code, body)
			}
			line := logs.String()
			if !strings.Contains(line, "refresh_work_destination_refused") || !strings.Contains(line, strings.TrimPrefix(test.origin, "https://")) {
				t.Fatalf("no line names the refusal and the origin; logged: %q", line)
			}
			if strings.Contains(line, "an-opaque-credential") {
				t.Fatalf("the credential was logged: %q", line)
			}

			// A refusal is final for this credential at this origin, so the
			// cookie and the marker the page probes by go with it: left in
			// place, every page load asks again and is refused again. A
			// catalog that did not answer clears nothing, or one database
			// blip would sign everybody out.
			cleared := map[string]bool{}
			for _, cookie := range response.Result().Cookies() {
				cleared[cookie.Name] = cookie.MaxAge < 0 && cookie.Value == ""
			}
			refused := test.status == http.StatusUnauthorized
			if cleared[refreshCookieName] != refused || cleared[sessionMarkerCookieName] != refused {
				t.Fatalf("cookies cleared = %v; want both cleared exactly when the origin is refused (%v)", cleared, refused)
			}
		})
	}
}

// A refresh is held to the destination its credential was minted for, at both
// endpoints a credential can be presented to: the cookie endpoint a page
// calls and the token endpoint's refresh grant.
//
// This is the whole path, because each half alone proves nothing about the
// other: the request's Origin (and, with no Origin, the client it names) is
// turned into what the rotator is told to expect, and the rotator compares
// that with the destination inside the credential. A handler that resolved
// the origin and did not pass it on would refresh an OS credential for a page
// on a deployable, with every unit test of both halves passing.
func TestARefreshIsHeldToItsOriginAtBothEndpoints(t *testing.T) {
	const studioScope, officeScope = "site:installed-studio:production", "site:installed-office:production"
	callback := func(host string) string { return "https://" + host + "/auth/callback" }
	clients := []identity.RegisteredClient{
		{ClientId: "shell", RedirectURIs: []string{callback("os." + destinationDomain)}},
		{ClientId: "studio", Site: "studio-app", RedirectURIs: []string{callback("studio." + destinationDomain)}},
		{ClientId: "office", RedirectURIs: []string{callback("office." + destinationDomain)}},
	}
	origin := func(label string) string { return "https://" + label + "." + destinationDomain }

	for _, test := range []struct {
		name           string
		minted         string // the destination inside the credential
		origin, client string // what the request carries (the grant alone names a client)
		refreshes      bool
	}{
		{"an OS credential from MemQL OS", "", origin("os"), "", true},
		{"an OS credential from a deployable's front address", "", origin("studio"), "", false},
		{"an OS credential from a deployable", "", origin("office"), "", false},
		{"a deployable's credential from its front address", studioScope, origin("studio"), "", true},
		{"a deployable's credential from MemQL OS", studioScope, origin("os"), "", false},
		{"a deployable's credential from another deployable", studioScope, origin("office"), "", false},
		{"another deployable's credential from this one's address", officeScope, origin("studio"), "", false},
		{"a deployable's credential with no origin, as its server presents it", studioScope, "", "studio", true},
		{"an OS credential with no origin, for a client of a deployable", "", "", "studio", false},
		{"an OS credential with no origin", "", "", "shell", true},
		// Refused before the credential is looked at: no destination is
		// expected from these origins at all.
		{"an OS credential from a name nobody answers at", "", origin("unclaimed"), "", false},
		{"a deployable's credential from an origin its client has no callback at", studioScope, "https://elsewhere.example", "studio", false},
	} {
		for _, endpoint := range []string{"/auth/refresh", "/oauth/token"} {
			if endpoint == "/auth/refresh" && test.client != "" && test.client != "shell" {
				continue // the cookie endpoint is told no client
			}
			t.Run(test.name+" at "+endpoint, func(t *testing.T) {
				server, engine, _ := newRefreshGrantTestServer(t)
				plain, hash, err := refresh.NewScopedRefreshToken(test.minted)
				if err != nil {
					t.Fatal(err)
				}
				engine.curHash = hash
				server.Cfg.BaseURL = "https://identity." + destinationDomain
				server.Cfg.RegisteredClients = clients
				server.Cfg.DeployableWorkEnabled = true
				server.Rotator.Cfg = server.Cfg
				server.WorkSites = destinations{}

				var request *http.Request
				refusedStatus := http.StatusUnauthorized
				if endpoint == "/auth/refresh" {
					request = httptest.NewRequest(http.MethodPost, endpoint, nil)
					request.AddCookie(&http.Cookie{Name: refreshCookieName, Value: plain})
				} else {
					form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {plain}}
					if test.client != "" {
						form.Set("client_id", test.client)
					}
					request = httptest.NewRequest(http.MethodPost, endpoint, strings.NewReader(form.Encode()))
					request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
					refusedStatus = http.StatusBadRequest
				}
				if test.origin != "" {
					request.Header.Set("Origin", test.origin)
				}
				response := httptest.NewRecorder()
				if endpoint == "/auth/refresh" {
					server.handleRefresh(response, request)
				} else {
					server.handleToken(response, request)
				}

				body := response.Body.String()
				if !test.refreshes {
					if response.Code != refusedStatus || !strings.Contains(body, `"invalid_grant"`) || !strings.Contains(body, "Sign in to this Work destination.") {
						t.Fatalf("answered %d %s; want %d invalid_grant", response.Code, body, refusedStatus)
					}
					if engine.rotations != 0 {
						t.Fatal("a refused refresh rotated the credential")
					}
					if endpoint != "/auth/refresh" {
						return
					}
					// The cookie holds a credential for somewhere else, and it
					// stays so: it goes, with the marker the page probes by.
					cleared := map[string]bool{}
					for _, cookie := range response.Result().Cookies() {
						cleared[cookie.Name] = cookie.MaxAge < 0 && cookie.Value == ""
					}
					if !cleared[refreshCookieName] || !cleared[sessionMarkerCookieName] {
						t.Fatalf("a refused refresh left its cookies: %v", cleared)
					}
					return
				}

				if response.Code != http.StatusOK {
					t.Fatalf("answered %d %s; want a refresh", response.Code, body)
				}
				var minted struct {
					AccessToken  string `json:"access_token"`
					RefreshToken string `json:"refresh_token"`
				}
				if err := json.Unmarshal(response.Body.Bytes(), &minted); err != nil {
					t.Fatalf("decoding %s: %v", body, err)
				}
				if destination := tokenDestination(t, server.Rotator.Issuer, minted.AccessToken); destination != test.minted {
					t.Fatalf("the new token is for %q, want %q", destination, test.minted)
				}
				if _, scope, _ := strings.Cut(minted.RefreshToken, "."); scope != test.minted {
					t.Fatalf("the new credential is for %q, want %q", scope, test.minted)
				}
			})
		}
	}
}

// tokenDestination verifies a minted access token and says which destination
// it is for: "" for MemQL OS. A token is one kind or the other, so exactly one
// of the issuer's two verifications must take it; a token both take, or
// neither, fails the test here.
func tokenDestination(t *testing.T, issuer *identity.JWTIssuer, token string) string {
	t.Helper()
	now := time.Now().UTC()
	os, osErr := issuer.VerifyAccessToken(token, now)
	work, workErr := issuer.VerifyWorkAccessToken(token, now)
	switch {
	case osErr == nil && workErr != nil:
		return os.WorkScope
	case workErr == nil && osErr != nil:
		return work.WorkScope
	}
	t.Fatalf("the minted token is not exactly one kind of session: as MemQL OS %v, as a deployable %v", osErr, workErr)
	return ""
}
