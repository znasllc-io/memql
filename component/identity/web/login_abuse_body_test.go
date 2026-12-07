package web

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/abuse"
)

// THE ANTI-ABUSE CHECKS JUDGE EVERY ADDRESS THE SIGN-IN FORM ISSUES A LINK FOR
// (2026-12-06).
//
// The checks read the address from a copy of the body, at most 16 KiB of it,
// and used to hand a longer body on with no address read and the copy cut to
// that length. The form parses whatever arrives, so a throwaway address the
// blocklist refuses got a link once the form carried a field long enough to
// push the body past the limit. Measured with only this test applied to
// 4b926ba41: the padded post got a link. The stack now refuses a body it
// cannot read whole (component/identity/abuse/middleware.go).
//
// The handler reads the address from the posted body only, which is all the
// checks read; the query-string case keeps it that way.
func TestTheAbuseChecksJudgeEveryAddressTheSignInFormIssuesFor(t *testing.T) {
	const throwaway = "someone@mailinator.com"
	// withBlocklist attaches the stack as production wires it
	// (app/integrations_identity.go), with the disposable-address blocklist on
	// and every other check off.
	withBlocklist := func(s *Server) {
		s.Abuse = &abuse.Middleware{
			Cfg:          identity.Config{DisposableEmailBlocklistEnabled: true},
			Logger:       slog.Default(),
			RenderReject: s.RenderAbuseRejection,
		}
	}
	signInFor := func(email string) url.Values {
		return url.Values{"form": {"email"}, "email": {email}}
	}
	serve := func(t *testing.T, req *http.Request) (*loginFixture, *httptest.ResponseRecorder) {
		t.Helper()
		lf := newLoginFixtureWith(t, withBlocklist)
		rec := httptest.NewRecorder()
		lf.mux.ServeHTTP(rec, req)
		return lf, rec
	}

	// The controls: an address the blocklist passes gets a link, and the
	// throwaway address, posted plainly, does not. So a refusal below is the
	// body being refused, and the route is not one that refuses everything.
	t.Run("the person's own address", func(t *testing.T) {
		lf, rec := serve(t, fromIdentitysOwnPage("/login", signInFor("person@example.test"), ""))
		if len(lf.issued) != 1 {
			t.Fatalf("status %d, issued %v; want one link. Body: %s", rec.Code, lf.issued, rec.Body.String())
		}
	})
	t.Run("a throwaway address", func(t *testing.T) {
		lf, rec := serve(t, fromIdentitysOwnPage("/login", signInFor(throwaway), ""))
		if len(lf.issued) != 0 || rec.Code != http.StatusBadRequest {
			t.Fatalf("status %d, issued %v; want 400 and no link", rec.Code, lf.issued)
		}
	})

	t.Run("a throwaway address padded past the 16 KiB the checks read", func(t *testing.T) {
		form := signInFor(throwaway)
		form.Set("pad", strings.Repeat("a", 16*1024))
		lf, rec := serve(t, fromIdentitysOwnPage("/login", form, ""))
		if len(lf.issued) != 0 {
			t.Fatalf("status %d, issued %v: a link for an address no check judged", rec.Code, lf.issued)
		}
		if rec.Code < http.StatusBadRequest {
			t.Errorf("status %d, want a refusal", rec.Code)
		}
	})
	t.Run("a throwaway address in the query string", func(t *testing.T) {
		lf, rec := serve(t, fromIdentitysOwnPage("/login?email="+url.QueryEscape(throwaway), url.Values{"form": {"email"}}, ""))
		for _, email := range lf.issued {
			if email == throwaway {
				t.Fatalf("status %d: a link for %s, which the checks never read", rec.Code, email)
			}
		}
	})
}
