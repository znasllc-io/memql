package http

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/webauthn"
)

func TestOSPasskeyCrossReplicaKeepsRPAndRejectsUntrustedOrigin(t *testing.T) {
	const product = "https://canvas.test"
	for _, tc := range []struct {
		origin string
		begin  WebAuthnLoginBeginRequest
		admit  bool
	}{
		{"https://os.test", pkceBeginRequest(), true},
		// A product's front page is a passkey client too, and it signs people
		// in to itself: the callback it names is its own. What it is refused
		// when it names somebody else's is passkey_signin_page_test.go's
		// subject, not this test's.
		{product, signInAs("canvas", product+"/auth/callback"), true},
		{"https://evil.test", pkceBeginRequest(), false},
	} {
		t.Run(tc.origin, func(t *testing.T) {
			a := newHTTPSoftwareAuthenticator(t)
			a.origin = tc.origin
			a.signCount = 1
			first, _ := newPasskeyLoginServer(t, loginPasskeyRow(a, passkeyTestUserId, 0, true))
			second, _ := newPasskeyLoginServer(t, loginPasskeyRow(a, passkeyTestUserId, 0, true))
			shared := webauthn.NewMemoryChallengeBackend()
			for _, replica := range []*Server{first, second} {
				replica.Cfg.PlanFrameOrigin = product
				replica.Cfg.RegisteredClients = append(replica.Cfg.RegisteredClients,
					identity.RegisteredClient{ClientId: "canvas", RedirectURIs: []string{product + "/auth/callback"}})
				replica.ChallengeBackend = shared
			}
			begin := decodeLoginBegin(t, beginPasskeyLogin(t, first, tc.begin))
			require.Equal(t, passkeyTestRPID, begin.RequestOptions.Response.RelyingPartyID)
			rec := drivePasskey(t, second, "/auth/webauthn/login/finish", "", WebAuthnLoginFinishRequest{
				ChallengeId: begin.ChallengeId, Credential: a.assert(begin.RequestOptions.Response.Challenge.String(), passkeyTestUserId),
			}, second.handleWebAuthnLoginFinish)
			if tc.admit {
				require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
			} else {
				require.NotEqual(t, http.StatusOK, rec.Code)
			}
			replay := drivePasskey(t, first, "/auth/webauthn/login/finish", "", WebAuthnLoginFinishRequest{
				ChallengeId: begin.ChallengeId, Credential: a.assert(begin.RequestOptions.Response.Challenge.String(), passkeyTestUserId),
			}, first.handleWebAuthnLoginFinish)
			require.NotEqual(t, http.StatusOK, replay.Code)
		})
	}
}

func TestRelatedOriginsComeOnlyFromInstallationConfiguration(t *testing.T) {
	s, _ := newPasskeyLoginServer(t)
	s.Cfg.PlanFrameOrigin = "https://canvas.test"
	s.Cfg.PlanFrameOrigins = []string{"https://sandbox.test"}
	w := httptest.NewRecorder()
	r := httptest.NewRequest("GET", "https://evil.test/.well-known/webauthn", nil)
	r.Header.Set("Origin", "https://evil.test")
	s.handleWebAuthnOrigins(w, r)
	require.Equal(t, `{"origins":["https://os.test","https://canvas.test"]}`, strings.TrimSpace(w.Body.String()))
}
