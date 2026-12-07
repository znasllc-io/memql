package http

import (
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/webauthn"
)

// passkey_signin_page_test.go -- a passkey sign-in hands its code to the page
// that asked, so the page has to be one that may hold the code it named.
//
// Every other sign-in delivers the code by sending the BROWSER to the
// client's registered callback: only a page on the callback's origin ever
// sees it. The passkey ceremony answers the page that called it instead, in
// JSON, and that page chose the client, the callback and the PKCE challenge.
// A page that can run the ceremony could therefore name MemQL OS, receive a
// MemQL OS code and redeem it with the verifier it made up.
//
// Three kinds of page can run the ceremony: identity's own, MemQL OS (which
// renders identity's screens, the sign-in screen for every client among
// them), and a product's front page that the installation named as a passkey
// client. The first two are the installation's own sign-in pages and decide
// for themselves. The third may sign people in to ITSELF.
//
// The code is not the only thing the ceremony answers with. It also starts
// identity's own browser session, as cookies on the same response: an access
// token for MemQL OS and the credential that renews it. Whoever called finish
// holds them, and a product's server can be the one that calls. So a page
// that is not identity's gets the code for its own callback and NOTHING ELSE:
// no browser session, and no ceremony whose whole product is that session.
//
// What the rule reads is the origin inside the assertion: the browser writes
// it, the authenticator signs over it, and the request's Origin header is
// neither. A server can send any header it likes; it cannot make a passkey
// sign for a page the person was not on.

const (
	signInShell   = "https://os.test"
	signInProduct = "https://canvas.test"
	signInSandbox = "https://test--canvas-app.test"
)

// signInPageServer is an installation with a product in front of it: the
// product's front page is the installed plan frame parent, which makes it a
// passkey client, and its OAuth client has a callback there and one on its
// sandbox.
func signInPageServer(t *testing.T, a *httpSoftwareAuthenticator) (*Server, *passkeyLoginEngine, *recordingAudit) {
	t.Helper()
	s, engine := newPasskeyLoginServer(t, loginPasskeyRow(a, passkeyTestUserId, 0, true))
	audit := &recordingAudit{}
	s.Audit = audit
	s.Cfg.PlanFrameOrigin = signInProduct
	s.Cfg.RegisteredClients = append(s.Cfg.RegisteredClients,
		identity.RegisteredClient{ClientId: "canvas", Site: "canvas-app", RedirectURIs: []string{
			signInProduct + "/auth/callback", signInSandbox + "/auth/callback",
		}},
		identity.RegisteredClient{ClientId: "shell", RedirectURIs: []string{signInShell + "/auth/callback"}},
	)
	return s, engine, audit
}

// pageRefusals are the audit events that record a sign-in refused for the
// page it was asserted on. A refusal that left no record would be a product's
// page asking for MemQL OS with nobody able to find out that it had.
func pageRefusals(audit *recordingAudit) []identity.AuditEvent {
	var out []identity.AuditEvent
	for _, ev := range audit.snapshot() {
		if ev.Action != "passkey_login_denied" {
			continue
		}
		if ev.FailureReason == "callback_elsewhere" || ev.FailureReason == "first_party_elsewhere" {
			out = append(out, ev)
		}
	}
	return out
}

// sessionsCreated counts the session rows the ceremony recorded. Identity's
// browser session is a row as well as cookies, and a row with no cookie would
// be a session nobody holds and anybody could later be handed.
func (e *passkeyLoginEngine) sessionsCreated() int {
	n := 0
	for _, m := range e.mutations {
		if strings.HasPrefix(strings.TrimSpace(m), "mutation createAuthSession") {
			n++
		}
	}
	return n
}

func signInAs(client, callback string) WebAuthnLoginBeginRequest {
	req := pkceBeginRequest()
	req.ClientId, req.RedirectURI = client, callback
	return req
}

func TestAPasskeySignInHandsItsCodeOnlyToAPageThatMayHoldIt(t *testing.T) {
	for _, tc := range []struct {
		name  string
		page  string // the origin the browser wrote into the assertion
		begin WebAuthnLoginBeginRequest
		admit bool
		// session: identity's own browser session rides on the answer. Only
		// for a page that is identity's.
		session bool
	}{
		{"identity's own page, for a client with a loopback callback", passkeyTestOrigin, pkceBeginRequest(), true, true},
		{"identity's own page, for a product", passkeyTestOrigin, signInAs("canvas", signInProduct+"/auth/callback"), true, true},
		{"MemQL OS, for a client with a loopback callback", signInShell, pkceBeginRequest(), true, true},
		{"MemQL OS, for a product", signInShell, signInAs("canvas", signInProduct+"/auth/callback"), true, true},
		{"MemQL OS, for a product's sandbox", signInShell, signInAs("canvas", signInSandbox+"/auth/callback"), true, true},
		{"a product's page, for itself", signInProduct, signInAs("canvas", signInProduct+"/auth/callback"), true, false},

		{"a product's page, for MemQL OS", signInProduct, signInAs("shell", signInShell+"/auth/callback"), false, false},
		{"a product's page, for a client with a loopback callback", signInProduct, pkceBeginRequest(), false, false},
		{"a product's page, for its own sandbox", signInProduct, signInAs("canvas", signInSandbox+"/auth/callback"), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newHTTPSoftwareAuthenticator(t)
			a.origin = tc.page
			a.signCount = 1
			s, engine, audit := signInPageServer(t, a)

			rec := runPasskeyLogin(t, s, a, passkeyTestUserId, tc.begin)
			resp := decodeLoginFinish(t, rec)

			// Identity's browser session is three cookies and one of them IS a
			// MemQL OS access token. A page that is not identity's is answered
			// with no cookie of any name: nothing was started for it.
			cookies := map[string]bool{}
			for _, c := range rec.Result().Cookies() {
				cookies[c.Name] = true
			}
			if tc.session {
				require.True(t, cookies[adminCookieName] && cookies[refreshCookieName],
					"a sign-in on one of identity's pages leaves identity's browser session: %v", cookies)
			} else {
				require.Empty(t, cookies, "identity's browser session is not this page's to be handed")
				require.Zero(t, engine.sessionsCreated(), "no session row exists for a session nobody was given")
			}

			if tc.admit {
				require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
				require.True(t, resp.Success)
				require.True(t, strings.HasPrefix(resp.RedirectTo, tc.begin.RedirectURI+"?"),
					"the code goes to the callback that was named: %q", resp.RedirectTo)
				require.NotNil(t, engine.authCode, "an admitted sign-in mints its code")
				require.Empty(t, pageRefusals(audit))
				return
			}

			require.Equal(t, http.StatusForbidden, rec.Code, "body=%s", rec.Body.String())
			require.Equal(t, "callback_elsewhere", resp.ErrorCode)
			require.False(t, resp.Success)
			require.Empty(t, resp.RedirectTo, "a refused page is told nothing it could follow")
			require.NotContains(t, rec.Body.String(), "code=")
			require.Nil(t, engine.authCode, "no code exists for a page to have intercepted or guessed")

			// The refusal is on the record, naming the person whose passkey
			// it was, the page and the client the page asked for.
			refusals := pageRefusals(audit)
			require.Len(t, refusals, 1)
			require.Equal(t, identity.AuditOutcomeBlocked, refusals[0].Outcome)
			require.Equal(t, "callback_elsewhere", refusals[0].FailureReason)
			require.Equal(t, passkeyTestUserId, refusals[0].ActorUserId)
			require.Equal(t, tc.page, refusals[0].Detail["page"])
			require.Equal(t, tc.begin.ClientId, refusals[0].Detail["clientId"])
		})
	}
}

// The ceremony that mints no code exists for identity's own screens: its
// whole product is identity's browser session, handed to whoever called. On a
// product's page it would be a MemQL OS access token for the price of one
// prompt that looks like the page's own.
func TestTheSessionOnlyCeremonyIsForIdentitysOwnPages(t *testing.T) {
	for _, tc := range []struct {
		name  string
		page  string
		admit bool
	}{
		{"identity's own page", passkeyTestOrigin, true},
		{"MemQL OS", signInShell, true},
		{"a product's page", signInProduct, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := newHTTPSoftwareAuthenticator(t)
			a.origin = tc.page
			a.signCount = 1
			s, engine, audit := signInPageServer(t, a)

			rec := runPasskeyLogin(t, s, a, passkeyTestUserId, WebAuthnLoginBeginRequest{FirstParty: true})
			resp := decodeLoginFinish(t, rec)
			if tc.admit {
				require.Equal(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
				require.True(t, resp.Success)
				require.Empty(t, pageRefusals(audit))
				return
			}
			require.Equal(t, http.StatusForbidden, rec.Code, "body=%s", rec.Body.String())
			require.Equal(t, "first_party_elsewhere", resp.ErrorCode)
			require.Empty(t, resp.RedirectTo)
			require.Empty(t, rec.Result().Cookies(), "the refusal carries no session")
			require.Zero(t, engine.sessionsCreated())

			refusals := pageRefusals(audit)
			require.Len(t, refusals, 1)
			require.Equal(t, identity.AuditOutcomeBlocked, refusals[0].Outcome)
			require.Equal(t, "first_party_elsewhere", refusals[0].FailureReason)
			require.Equal(t, tc.page, refusals[0].Detail["page"])
		})
	}
}

// The rule above trusts an assertion made on identity's own origin, so every
// way a page can come to hold one matters. The embedded plan button is one:
// it runs on identity's origin inside a product's page and prompts with the
// request options that page hands it, and nothing in the browser says those
// options are a plan approval's. What keeps a sign-in challenge out is that
// the browser marks the assertion as made in a frame, and a sign-in refuses a
// framed assertion. This held before the rule; the rule now depends on it.
func TestASignInAssertedInsideTheEmbeddedPlanButtonIsRefused(t *testing.T) {
	a := newHTTPSoftwareAuthenticator(t)
	a.signCount = 1
	s, engine, _ := signInPageServer(t, a)

	begin := decodeLoginBegin(t, beginPasskeyLogin(t, s, signInAs("shell", signInShell+"/auth/callback")))
	require.True(t, begin.Success)

	rec := drivePasskey(t, s, "/auth/webauthn/login/finish", "", WebAuthnLoginFinishRequest{
		ChallengeId: begin.ChallengeId,
		Credential:  a.assertFromFrame(begin.RequestOptions.Response.Challenge.String(), passkeyTestUserId, signInProduct),
	}, s.handleWebAuthnLoginFinish)

	require.NotEqual(t, http.StatusOK, rec.Code, "body=%s", rec.Body.String())
	require.Nil(t, engine.authCode)
}

// The decision on its own, with the cases no browser produces.
//
// The handler cannot be driven to some of them: the ceremony refuses an
// origin it was not configured with before the decision is reached, so a page
// that "could not be named" never arrives. The guard for it is still a line
// of the rule, and a line only an unreachable case exercises is a line no
// test would notice losing. So the rule is a function of its four inputs and
// is asked here.
func TestWhatAPageMayBeHandedAfterASignIn(t *testing.T) {
	client := func(callback string) webauthn.OAuthContext {
		return webauthn.OAuthContext{ClientId: "canvas", RedirectURI: callback}
	}
	for _, tc := range []struct {
		name    string
		ownPage bool
		page    string
		oauth   webauthn.OAuthContext
		want    string
	}{
		{"an issuer's page, a client anywhere", true, signInShell, client("http://127.0.0.1:7421/callback"), ""},
		{"an issuer's page, a client with no web page at all", true, signInShell, client("memql://callback"), ""},
		{"an issuer's page, no client", true, signInShell, webauthn.OAuthContext{}, ""},

		{"another page, its own callback", false, signInProduct, client(signInProduct + "/auth/callback"), ""},
		// One origin, three spellings. A registration is matched as it was
		// typed, so the callback can arrive in any of them; the page arrives
		// the way a browser writes it.
		{"another page, its own callback with the default port", false, signInProduct, client("https://canvas.test:443/auth/callback"), ""},
		{"another page, its own callback in capitals", false, signInProduct, client("HTTPS://Canvas.Test/auth/callback"), ""},

		{"another page, a callback on MemQL OS", false, signInProduct, client(signInShell + "/auth/callback"), "callback_elsewhere"},
		{"another page, a loopback callback", false, signInProduct, client("http://127.0.0.1:7421/callback"), "callback_elsewhere"},
		{"another page, its own host on another port", false, signInProduct, client("https://canvas.test:8443/auth/callback"), "callback_elsewhere"},
		{"another page, its own host without TLS", false, signInProduct, client("http://canvas.test/auth/callback"), "callback_elsewhere"},
		{"another page, a host that only starts like its own", false, signInProduct, client("https://canvas.test.evil.example/auth/callback"), "callback_elsewhere"},
		{"another page, its own host as the userinfo of another", false, signInProduct, client("https://canvas.test@evil.example/auth/callback"), "callback_elsewhere"},
		{"another page, a callback no web page is at", false, signInProduct, client("memql://callback"), "callback_elsewhere"},
		{"another page, a callback that does not parse", false, signInProduct, client("://"), "callback_elsewhere"},
		{"another page, no client", false, signInProduct, webauthn.OAuthContext{}, "first_party_elsewhere"},

		// A page that could not be named is no page: it does not match a
		// callback that names no page either.
		{"no page, a callback no web page is at", false, "", client("memql://callback"), "callback_elsewhere"},
		{"no page, a callback that does not parse", false, "", client("://"), "callback_elsewhere"},
		{"no page, no client", false, "", webauthn.OAuthContext{}, "first_party_elsewhere"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, signInPageRefusal(tc.ownPage, tc.page, tc.oauth))
		})
	}
}
