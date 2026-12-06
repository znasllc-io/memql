package http

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/abuse"
)

// AN ALLOWLISTED BROWSER CLIENT CAN READ THE ANTI-ABUSE REFUSALS (2026-12-06).
//
// The stack used to wrap cors(handleMagicLink), so its refusals were written
// before cors() ran and carried no CORS headers: the browser kept them from the
// client, which saw a failed fetch where the API had refused. And one instance
// serves both issue routes with the web server's renderer set for /login
// (app/integrations_identity.go), so what the browser kept back was identity's
// HTML error page rather than the JSON envelope. Measured with only this test
// applied to a61e4faad: each refusal below reached the allowlisted client with
// no Access-Control-Allow-Origin and the HTML page. Every answer of the route
// is now written inside cors() (Mount), and the stack answers this route with
// its JSON envelope (reject, component/identity/abuse/middleware.go).
func TestAnAllowlistedClientCanReadTheAntiAbuseRefusals(t *testing.T) {
	const throwaway = "someone@mailinator.com"
	signInFor := func(email string) string {
		b, err := json.Marshal(map[string]string{
			"email":       email,
			"clientId":    jsonAPIClientId,
			"redirectURI": jsonAPIRedirect,
		})
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	// asWired is the stack as production wires it: one instance for both issue
	// routes, the disposable-address blocklist on, and the web server's HTML
	// renderer set for /login, here a stand-in that writes a page.
	asWired := func(perHour int) *abuse.Middleware {
		return &abuse.Middleware{
			Cfg:       identity.Config{DisposableEmailBlocklistEnabled: true},
			Logger:    slog.Default(),
			IPLimiter: abuse.NewIPRateLimiter(perHour, nil),
			RenderReject: func(w http.ResponseWriter, _ *http.Request, status int, _ string) {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				w.WriteHeader(status)
				_, _ = w.Write([]byte("<!doctype html><p>We couldn't process that request.</p>"))
			},
		}
	}
	// fromTheApp is what memql-project's web client sends: JSON typed as JSON,
	// from an origin on identity's CORS allowlist, after its preflight.
	fromTheApp := func(body string) *http.Request {
		return jsonAPIPost{
			contentType: "application/json", body: body,
			origin: jsonAPIAppOrigin, secFetchSite: "same-site", secFetchMode: "cors",
		}.request()
	}
	readableRefusal := func(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int) {
		t.Helper()
		if rec.Code != wantStatus {
			t.Fatalf("status %d, want %d. Body: %s", rec.Code, wantStatus, rec.Body.String())
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != jsonAPIAppOrigin {
			t.Errorf("Access-Control-Allow-Origin is %q, want %q: the browser keeps the refusal from the client",
				got, jsonAPIAppOrigin)
		}
		if got := rec.Header().Get("Access-Control-Allow-Credentials"); got != "true" {
			t.Errorf("Access-Control-Allow-Credentials is %q, want true: a client that sends credentials, "+
				"as keeping the memql_ml cookie needs, cannot read the refusal without it", got)
		}
		if ct := rec.Header().Get("Content-Type"); !strings.HasPrefix(ct, "application/json") {
			t.Errorf("Content-Type is %q, want application/json", ct)
		}
		var envelope struct {
			Error   string `json:"error"`
			ErrorId string `json:"errorId"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &envelope); err != nil || envelope.Error != "request_blocked" || envelope.ErrorId == "" {
			t.Errorf("body %q (decode error %v), want the request_blocked envelope with an errorId", rec.Body.String(), err)
		}
	}

	t.Run("a throwaway address", func(t *testing.T) {
		f := newJSONAPIFixtureGuardedBy(t, asWired(10))
		readableRefusal(t, f.serve(fromTheApp(signInFor(throwaway))), http.StatusBadRequest)
		if issued := f.engine.issuedLinks(); len(issued) != 0 {
			t.Errorf("issued %v", issued)
		}
	})
	t.Run("a body the checks cannot read whole", func(t *testing.T) {
		f := newJSONAPIFixtureGuardedBy(t, asWired(10))
		readableRefusal(t, f.serve(fromTheApp(signInFor(jsonAPIAuthor)+" x")), http.StatusBadRequest)
		if issued := f.engine.issuedLinks(); len(issued) != 0 {
			t.Errorf("issued %v", issued)
		}
	})
	t.Run("a request over its address's budget", func(t *testing.T) {
		f := newJSONAPIFixtureGuardedBy(t, asWired(1))
		if rec := f.serve(fromTheApp(signInFor(jsonAPIAuthor))); rec.Code != http.StatusOK {
			t.Fatalf("the first request: status %d, want 200. Body: %s", rec.Code, rec.Body.String())
		}
		readableRefusal(t, f.serve(fromTheApp(signInFor(jsonAPIAuthor))), http.StatusTooManyRequests)
		if issued := f.engine.issuedLinks(); len(issued) != 1 {
			t.Errorf("issued %v, want only the first request's link", issued)
		}
	})

	// A page that is not on the allowlist still cannot read them, so the
	// headers above are the allowlist answering and not CORS opened wider.
	t.Run("a page on another site", func(t *testing.T) {
		f := newJSONAPIFixtureGuardedBy(t, asWired(10))
		rec := f.serve(jsonAPIPost{
			contentType: "application/json", body: signInFor(throwaway),
			origin: jsonAPIAttackerOrigin, secFetchSite: "cross-site", secFetchMode: "cors",
		}.request())
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("status %d, want 400", rec.Code)
		}
		if got := rec.Header().Get("Access-Control-Allow-Origin"); got != "" {
			t.Errorf("Access-Control-Allow-Origin is %q for a page on another site, want none", got)
		}
	})
}
