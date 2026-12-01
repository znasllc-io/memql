package http

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"encoding/base64"
	"encoding/json"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/oidc"
)

// oidc_callback_test.go -- where the browser is sent when a directory sign-in
// ends (memql#4611).
//
// THE WHOLE CALLBACK IS DRIVEN, against a stand-in provider with a real
// signing key: discovery, the code exchange, the id token's signature and
// nonce, the linking decision, the session mint. The protocol's pieces are
// tested in component/identity/oidc; what had no test at all was the last
// step, the one a person sees.
//
// It used to end in nothing. The session was started, its cookies were set,
// and the handler returned without writing a response, so the browser got
// `200 OK` with an empty body and sat on a blank page at
// /auth/oidc/callback?code=..., signed in. Every refusal redirected, which is
// why the handler read as finished.

// standInProvider is a directory: discovery, keys and a token endpoint that
// answers any code with an id token for the nonce it is told to use.
type standInProvider struct {
	srv    *httptest.Server
	key    *rsa.PrivateKey
	nonce  string
	claims func(jwt.MapClaims)
}

func newStandInProvider(t *testing.T) *standInProvider {
	t.Helper()
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	p := &standInProvider{key: key, nonce: "nonce-1"}
	mux := http.NewServeMux()
	mux.HandleFunc(oidc.DiscoveryPath, func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"issuer": p.srv.URL, "authorization_endpoint": p.srv.URL + "/authorize",
			"token_endpoint": p.srv.URL + "/token", "jwks_uri": p.srv.URL + "/jwks",
			"code_challenge_methods_supported": []string{"S256"},
		})
	})
	mux.HandleFunc("/jwks", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{"keys": []map[string]string{{
			"kty": "RSA", "kid": "k1",
			"n": base64.RawURLEncoding.EncodeToString(key.PublicKey.N.Bytes()),
			"e": base64.RawURLEncoding.EncodeToString(big.NewInt(int64(key.PublicKey.E)).Bytes()),
		}}})
	})
	mux.HandleFunc("/token", func(w http.ResponseWriter, _ *http.Request) {
		now := time.Now()
		claims := jwt.MapClaims{
			"iss": p.srv.URL, "sub": "upstream-1", "aud": "memql-client", "nonce": p.nonce,
			"exp": now.Add(time.Hour).Unix(), "iat": now.Unix(),
			"email": "team@acme.test", "email_verified": true, "name": "A Person",
		}
		if p.claims != nil {
			p.claims(claims)
		}
		tok := jwt.NewWithClaims(jwt.SigningMethodRS256, claims)
		tok.Header["kid"] = "k1"
		signed, err := tok.SignedString(key)
		if err != nil {
			t.Error(err)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"id_token": signed, "token_type": "Bearer"})
	})
	// TLS, because discovery refuses a plaintext issuer and is right to.
	p.srv = httptest.NewTLSServer(mux)
	t.Cleanup(p.srv.Close)
	return p
}

// federatedServer is an identity server federated with the stand-in provider,
// whose one returning person already has a link.
func federatedServer(t *testing.T, p *standInProvider) *Server {
	t.Helper()
	s, _, _ := newSessionRowServer(t)
	s.Cfg.OIDC = oidc.Config{Enabled: true, Issuer: p.srv.URL, ClientID: "memql-client"}
	s.oidcHTTP = p.srv.Client()
	// An established (issuer, subject) link: the ordinary returning sign-in.
	s.OIDCLookup = func(context.Context, oidc.Claims) oidc.LinkLookup {
		return oidc.LinkLookup{UserIdByLink: "v1:identity:user:u1"}
	}
	s.OIDCSignIn = s.DefaultOIDCSignIn
	return s
}

// callback drives GET /auth/oidc/callback as the provider's redirect delivers
// it: the code and state in the query, the state cookie this browser was given
// at /start, and any other cookie the browser holds.
func callback(s *Server, query url.Values, cookies ...*http.Cookie) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, "/auth/oidc/callback?"+query.Encode(), nil)
	req.Header.Set("X-Forwarded-Proto", "https")
	for _, c := range cookies {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	s.handleOIDCCallback(rec, req)
	return rec
}

func stateCookie(nonce string) *http.Cookie {
	return &http.Cookie{Name: oidcStateCookie, Value: strings.Join([]string{"state-1", nonce, "verifier-1"}, "|")}
}

func goodQuery() url.Values { return url.Values{"code": {"c1"}, "state": {"state-1"}} }

func setCookies(rec *httptest.ResponseRecorder) map[string]*http.Cookie {
	out := map[string]*http.Cookie{}
	for _, c := range rec.Result().Cookies() {
		out[c.Name] = c
	}
	return out
}

func TestADirectorySignInSendsTheBrowserOn(t *testing.T) {
	p := newStandInProvider(t)

	t.Run("to the cluster's shell when no page asked for the sign-in", func(t *testing.T) {
		s := federatedServer(t, p)
		rec := callback(s, goodQuery(), stateCookie(p.nonce))

		cookies := setCookies(rec)
		if cookies[adminCookieName] == nil || cookies[adminCookieName].Value == "" {
			t.Fatalf("control: the sign-in did not reach the session mint (status %d, Location %q), so this proves nothing about what follows it",
				rec.Code, rec.Header().Get("Location"))
		}
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("status %d with body %q: the session was started and the browser was sent nowhere", rec.Code, rec.Body.String())
		}
		// The server was configured as https://identity.test, so the shell is
		// its sibling.
		if got, want := rec.Header().Get("Location"), "https://os.test/"; got != want {
			t.Errorf("Location = %q, want the shell %q", got, want)
		}
		if c := cookies[oidcStateCookie]; c == nil || c.MaxAge >= 0 {
			t.Error("the state cookie outlived its use on the success path")
		}
		if cookies[refreshCookieName] == nil || cookies[refreshCookieName].Value == "" {
			t.Error("the session's refresh cookie is missing")
		}
	})

	t.Run("back to the identity page that sent the person to sign in", func(t *testing.T) {
		// /device and /me/* park their own path before bouncing to /login.
		s := federatedServer(t, p)
		rec := callback(s, goodQuery(), stateCookie(p.nonce),
			&http.Cookie{Name: identity.PostLoginCookieName, Value: "/device?user_code=ABCD-EFGH"})
		if rec.Code != http.StatusSeeOther {
			t.Fatalf("status %d", rec.Code)
		}
		if got, want := rec.Header().Get("Location"), "/device?user_code=ABCD-EFGH"; got != want {
			t.Errorf("Location = %q, want %q", got, want)
		}
		if c := setCookies(rec)[identity.PostLoginCookieName]; c == nil || c.MaxAge >= 0 {
			t.Error("the post-login destination was not consumed; it would redirect the next sign-in too")
		}
	})

	t.Run("never to a destination the request names", func(t *testing.T) {
		// The callback's query comes from the provider's redirect. A target
		// read from it would be an open redirect off the one page a person
		// has just authenticated on; so would a parked destination that is
		// not a same-origin path.
		s := federatedServer(t, p)
		query := goodQuery()
		query.Set("return_to", "https://evil.test/")
		query.Set("redirect_uri", "https://evil.test/")
		rec := callback(s, query, stateCookie(p.nonce),
			&http.Cookie{Name: identity.PostLoginCookieName, Value: "https://evil.test/"})
		if got := rec.Header().Get("Location"); got != "https://os.test/" {
			t.Errorf("Location = %q, want the shell", got)
		}
	})

	t.Run("to /me when the shell's origin cannot be named", func(t *testing.T) {
		s := federatedServer(t, p)
		s.Cfg.BaseURL = "https://auth.example.test" // not identity.<domain>, and no cluster domain saved
		rec := callback(s, goodQuery(), stateCookie(p.nonce))
		if rec.Code != http.StatusSeeOther || rec.Header().Get("Location") != "/me" {
			t.Errorf("status %d Location %q, want 303 /me", rec.Code, rec.Header().Get("Location"))
		}
	})
}

// Every OTHER way out of the callback already redirected, and still does: to
// the sign-in page, with a reason, and with no session.
func TestADirectorySignInThatFailsStillLandsOnTheSignInPage(t *testing.T) {
	p := newStandInProvider(t)
	for _, tc := range []struct {
		name    string
		arrange func(*Server, *standInProvider) (url.Values, []*http.Cookie)
		reason  string
	}{
		{"the provider refused", func(*Server, *standInProvider) (url.Values, []*http.Cookie) {
			return url.Values{"error": {"access_denied"}}, []*http.Cookie{stateCookie("nonce-1")}
		}, "provider_refused"},
		{"this browser never started a sign-in", func(*Server, *standInProvider) (url.Values, []*http.Cookie) {
			return goodQuery(), nil
		}, "expired"},
		{"the state does not match", func(*Server, *standInProvider) (url.Values, []*http.Cookie) {
			return url.Values{"code": {"c1"}, "state": {"another"}}, []*http.Cookie{stateCookie("nonce-1")}
		}, "state_mismatch"},
		{"the id token is for another nonce", func(*Server, *standInProvider) (url.Values, []*http.Cookie) {
			return goodQuery(), []*http.Cookie{stateCookie("a-different-nonce")}
		}, "token_rejected"},
		{"the session could not be started", func(s *Server, _ *standInProvider) (url.Values, []*http.Cookie) {
			s.OIDCSignIn = func(http.ResponseWriter, *http.Request, oidc.Claims, oidc.LinkDecision) error {
				return errors.New("the database is away")
			}
			return goodQuery(), []*http.Cookie{stateCookie("nonce-1")}
		}, "provision_failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := federatedServer(t, p)
			query, cookies := tc.arrange(s, p)
			rec := callback(s, query, cookies...)
			if rec.Code != http.StatusSeeOther {
				t.Fatalf("status %d, want 303", rec.Code)
			}
			if got, want := rec.Header().Get("Location"), "/login?oidc_error="+tc.reason; got != want {
				t.Errorf("Location = %q, want %q", got, want)
			}
			sent := setCookies(rec)
			if c := sent[adminCookieName]; c != nil && c.Value != "" {
				t.Error("a refused sign-in left a session cookie")
			}
			// The verifier is cleared on every way out. It was cleared in a
			// defer, which ran after the redirect had been written and so
			// never reached the browser.
			if c := sent[oidcStateCookie]; c == nil || c.MaxAge >= 0 {
				t.Error("the state cookie outlived a refused sign-in")
			}
		})
	}
}
