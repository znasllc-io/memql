package http

import (
	"encoding/json"
	"log/slog"
	"net/http"
	"strings"
	"testing"

	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/abuse"
)

// THE ANTI-ABUSE CHECKS JUDGE EVERY ADDRESS THIS ROUTE ISSUES A LINK FOR
// (2026-12-06).
//
// The checks read the address from a copy of the body, and used to hand the
// request on unchecked whenever that copy did not parse, or was longer than
// they read; handleMagicLink decodes the first JSON value of the body and
// ignores what follows it and the fields it does not use. So a throwaway
// address the blocklist refuses got a link when the body carried one stray
// character after the object, a second object, padding past 16 KiB, or a
// Turnstile field of the wrong type. Measured with only this test applied to
// 4b926ba41: each of those four got 200 and a link. The stack now refuses a
// body it cannot read whole (component/identity/abuse/middleware.go).
func TestTheAbuseChecksJudgeEveryAddressTheJSONAPIIssuesFor(t *testing.T) {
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
	// guarded is the route behind the stack with the disposable-address
	// blocklist on and every other check off.
	guarded := func(t *testing.T) *jsonAPIFixture {
		return newJSONAPIFixtureGuardedBy(t, &abuse.Middleware{
			Cfg:    identity.Config{DisposableEmailBlocklistEnabled: true},
			Logger: slog.Default(),
		})
	}
	post := func(body string) *http.Request {
		return jsonAPIPost{contentType: "application/json", body: body}.request()
	}

	// The controls: an address the blocklist passes gets a link, and the
	// throwaway address, sent plainly, does not. So a refusal below is the
	// body being refused, and the route is not one that refuses everything.
	t.Run("a program naming the author's own address", func(t *testing.T) {
		f := guarded(t)
		rec := f.serve(post(signInFor(jsonAPIAuthor)))
		if issued := f.engine.issuedLinks(); rec.Code != http.StatusOK || len(issued) != 1 {
			t.Fatalf("status %d, issued %v; want 200 and one link. Body: %s", rec.Code, issued, rec.Body.String())
		}
	})
	t.Run("a program naming a throwaway address", func(t *testing.T) {
		f := guarded(t)
		rec := f.serve(post(signInFor(throwaway)))
		if issued := f.engine.issuedLinks(); len(issued) != 0 || rec.Code != http.StatusBadRequest {
			t.Fatalf("status %d, issued %v; want 400 and no link", rec.Code, issued)
		}
	})

	shapes := []struct {
		name string
		body string
	}{
		{"with one stray character after the JSON object", signInFor(throwaway) + " x"},
		{"followed by a second JSON object", signInFor(throwaway) + signInFor(jsonAPIAuthor)},
		{"padded past the 16 KiB the checks read", signInFor(throwaway) + strings.Repeat(" ", 16*1024)},
		{"with a Turnstile field that is not a string",
			strings.TrimSuffix(signInFor(throwaway), "}") + `,"turnstile":5}`},
	}
	for _, shape := range shapes {
		t.Run("a throwaway address "+shape.name, func(t *testing.T) {
			f := guarded(t)
			rec := f.serve(post(shape.body))
			if issued := f.engine.issuedLinks(); len(issued) != 0 || bindsALink(rec) {
				t.Fatalf("status %d, issued %v: a link for an address no check judged", rec.Code, issued)
			}
			if rec.Code < http.StatusBadRequest {
				t.Errorf("status %d, want a refusal", rec.Code)
			}
		})
	}
}
