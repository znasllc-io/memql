package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"testing"

	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/magiclink"
)

// login_arrival_test.go -- the sign-in page's half of "a person who arrives
// with no invitation waits" (client approval design, step 4; Task E2).
//
// The issuer files an access request for a new arrival that nothing places
// and answers magiclink.ErrAccessRequestPath. On the email form that answer
// used to be impossible (only the waitlist form ever produced a request, and
// the wiring turned its answer into nil), so the page treated every error as a
// failure. A filed request is not one: the person is owed the same receipt the
// waitlist gives, not "we couldn't process that request".

func TestALoginThatFilesAnAccessRequestShowsTheReceipt(t *testing.T) {
	s, captured, calls := newInviteStageServer(t)
	s.Cfg.RegistrationMode = identity.RegistrationModeOpen
	s.IssueMagicLink = func(_ context.Context, in IssueMagicLinkInput) (IssueMagicLinkResult, error) {
		*captured = in
		*calls++
		return IssueMagicLinkResult{}, magiclink.ErrAccessRequestPath
	}

	rec := postLogin(t, s, url.Values{"form": {"email"}, "email": {"newcomer@acme.test"}})
	if *calls != 1 {
		t.Fatalf("the issuer was called %d time(s), want 1", *calls)
	}
	if rec.Code != http.StatusSeeOther {
		t.Fatalf("status = %d, want 303 to the receipt; body=%s", rec.Code, rec.Body.String())
	}
	location, err := url.Parse(rec.Header().Get("Location"))
	if err != nil {
		t.Fatal(err)
	}
	if location.Path != "/check-email" || location.Query().Get("action") != "access_request_created" ||
		location.Query().Get("email") != "newcomer@acme.test" {
		t.Fatalf("location = %s, want the access-request receipt for the address", location)
	}
	if location.Query().Get("request") != "" {
		t.Errorf("the receipt names a request to poll (%s); there is no link to wait for", location)
	}
	for _, c := range rec.Result().Cookies() {
		if c.Name == magicLinkCookieName {
			t.Errorf("a binding cookie was set for an arrival that got no link: %+v", c)
		}
	}
}

// The negative control: any other failure is still the error page.
func TestALoginWhoseIssueFailsStillShowsTheError(t *testing.T) {
	s, _, _ := newInviteStageServer(t)
	s.Cfg.RegistrationMode = identity.RegistrationModeOpen
	s.IssueMagicLink = func(context.Context, IssueMagicLinkInput) (IssueMagicLinkResult, error) {
		return IssueMagicLinkResult{}, errors.New("magiclink: could not tell whether this address joins an account: boom")
	}
	rec := postLogin(t, s, url.Values{"form": {"email"}, "email": {"newcomer@acme.test"}})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400 for a failed issue", rec.Code)
	}
	if loc := rec.Header().Get("Location"); loc != "" {
		t.Errorf("a failed issue redirected to %s", loc)
	}
}
