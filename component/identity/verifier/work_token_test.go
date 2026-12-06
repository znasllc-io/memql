package verifier_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/golang-jwt/jwt/v5"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/verifier"
)

// work_token_test.go -- a session for a deployable is its own kind of token.
//
// The token for a deployable used to be an ordinary access token with one
// more claim. Code that had never heard of the claim (an engine from before
// destinations existed, identity's own bearer routes, an endpoint that builds
// its actor from the subject and the role) read it as the person's MemQL OS
// session. These hold the property that replaced that: the token names an
// audience of its own, so whoever was not taught about it refuses it.

const (
	workTokenUser  = "v1:identity:user:work-token"
	workTokenScope = "site:studio:production"
)

type workTokenFixture struct {
	km  *identity.KeyManager
	iss *identity.JWTIssuer
	v   *verifier.Verifier
	url string
}

func newWorkTokenFixture(t *testing.T) *workTokenFixture {
	t.Helper()
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	km, iss := newIdentityIssuer(t, srv.URL)
	mux.Handle("/.well-known/jwks.json", jwksHandler(km))
	return &workTokenFixture{km: km, iss: iss, v: newVerifier(t, srv.URL), url: srv.URL}
}

func (f *workTokenFixture) mint(t *testing.T, scope string) string {
	t.Helper()
	tok, _, err := f.iss.IssueAccessToken(identity.IssueInput{
		UserId: workTokenUser, SessionId: "s1", Role: "writer", WorkScope: scope,
	}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

// forge signs claims with the installation's own key: what a build that
// minted destinations another way would have produced, and what nothing
// outside identity can produce at all. The verifier must not depend on the
// issuer never making one.
func (f *workTokenFixture) forge(t *testing.T, audience []string, scope string) string {
	t.Helper()
	if scope == "" {
		return f.forgeClaim(t, audience, nil)
	}
	return f.forgeClaim(t, audience, scope)
}

// forgeClaim is forge with the destination claim written exactly as given:
// nil leaves it out, and anything else goes on the token whatever its type.
func (f *workTokenFixture) forgeClaim(t *testing.T, audience []string, scope any) string {
	t.Helper()
	now := time.Now().UTC()
	claims := jwt.MapClaims{
		"iss": f.url, "sub": workTokenUser, "aud": audience, "sid": "s1", "role": "writer",
		"iat": now.Unix(), "nbf": now.Unix(), "exp": now.Add(time.Minute).Unix(),
	}
	if scope != nil {
		claims["work_scope"] = scope
	}
	tok := jwt.NewWithClaims(jwt.SigningMethodEdDSA, claims)
	tok.Header["kid"] = f.km.Current().KID
	signed, err := tok.SignedString(f.km.Current().Private)
	if err != nil {
		t.Fatal(err)
	}
	return signed
}

func audienceOf(t *testing.T, token string) []string {
	t.Helper()
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("not a compact JWT: %d parts", len(parts))
	}
	body, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var claims struct {
		Audience jwt.ClaimStrings `json:"aud"`
	}
	if err := json.Unmarshal(body, &claims); err != nil {
		t.Fatal(err)
	}
	return claims.Audience
}

func TestADeployableSessionIsItsOwnKindOfToken(t *testing.T) {
	f := newWorkTokenFixture(t)
	work, os := f.mint(t, workTokenScope), f.mint(t, "")

	if got := audienceOf(t, os); len(got) != 1 || got[0] != "memql" {
		t.Fatalf("a MemQL OS token's audience = %v, want the installation's alone: its tokens do not change", got)
	}
	if got := audienceOf(t, work); len(got) != 1 || got[0] != auth.WorkAudience("memql") || got[0] == "memql" {
		t.Fatalf("a deployable token's audience = %v, want %q alone", got, auth.WorkAudience("memql"))
	}

	t.Run("an engine that was never taught about destinations refuses it", func(t *testing.T) {
		// Every engine before this one validates the installation's audience
		// and nothing else. That it now fails is the whole protection of a
		// replica that was rolled back, or not yet rolled forward.
		_, err := jwt.Parse(work, func(*jwt.Token) (any, error) { return f.km.Current().Public, nil },
			jwt.WithIssuer(f.url), jwt.WithAudience("memql"), jwt.WithValidMethods([]string{"EdDSA"}))
		if err == nil {
			t.Fatal("a verifier holding the installation's audience accepted a deployable token; it would read it as MemQL OS")
		}
		if _, err := jwt.Parse(os, func(*jwt.Token) (any, error) { return f.km.Current().Public, nil },
			jwt.WithIssuer(f.url), jwt.WithAudience("memql"), jwt.WithValidMethods([]string{"EdDSA"})); err != nil {
			t.Fatalf("the same verifier refused a MemQL OS token: %v", err)
		}
	})

	t.Run("this engine accepts both and says which destination", func(t *testing.T) {
		for _, tc := range []struct{ name, token, scope string }{
			{"MemQL OS", os, ""},
			{"a deployable", work, workTokenScope},
		} {
			vc, err := f.v.VerifyBearer(context.Background(), tc.token)
			if err != nil {
				t.Fatalf("%s: %v", tc.name, err)
			}
			if vc.WorkScope != tc.scope || vc.UserId != workTokenUser || vc.Class != verifier.ClassUser {
				t.Fatalf("%s: verified as scope=%q user=%q class=%q", tc.name, vc.WorkScope, vc.UserId, vc.Class)
			}
			if claimed, _ := vc.ClaimsMap["work_scope"].(string); claimed != tc.scope {
				t.Fatalf("%s: the claims a handler reads say %q, want %q", tc.name, claimed, tc.scope)
			}
		}
	})

	t.Run("identity's own routes take a MemQL OS session and no other", func(t *testing.T) {
		now := time.Now().UTC()
		if _, err := f.iss.VerifyAccessToken(os, now); err != nil {
			t.Fatalf("VerifyAccessToken refused a MemQL OS token: %v", err)
		}
		if claims, err := f.iss.VerifyAccessToken(work, now); err == nil {
			t.Fatalf("VerifyAccessToken accepted a deployable token as a session (scope %q): every identity route that takes a bearer would act on it", claims.WorkScope)
		}
	})

	t.Run("a route that serves a deployable asks for its token by name", func(t *testing.T) {
		now := time.Now().UTC()
		claims, err := f.iss.VerifyWorkAccessToken(work, now)
		if err != nil {
			t.Fatalf("VerifyWorkAccessToken refused a deployable token: %v", err)
		}
		if claims.WorkScope != workTokenScope || claims.Subject != workTokenUser {
			t.Fatalf("claims = scope %q subject %q", claims.WorkScope, claims.Subject)
		}
		if _, err := f.iss.VerifyWorkAccessToken(os, now); err == nil {
			t.Fatal("VerifyWorkAccessToken accepted a MemQL OS token: a deployable's route would run on a session for another destination")
		}
	})
}

// The audience and the claim say the same thing or the token is refused. A
// token that carried the claim under the installation's audience is what the
// first build of destinations minted, and it is exactly the token an unaware
// reader takes for MemQL OS.
func TestATokenWhoseAudienceAndDestinationDisagreeIsRefused(t *testing.T) {
	f := newWorkTokenFixture(t)
	workAudience := auth.WorkAudience("memql")
	now := time.Now().UTC()

	for _, tc := range []struct {
		name     string
		audience []string
		scope    string
	}{
		{"a destination under the installation's audience", []string{"memql"}, workTokenScope},
		{"the deployable audience with no destination", []string{workAudience}, ""},
		{"both audiences with a destination", []string{"memql", workAudience}, workTokenScope},
		{"both audiences with no destination", []string{"memql", workAudience}, ""},
		{"neither audience", []string{"somebody-else"}, workTokenScope},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token := f.forge(t, tc.audience, tc.scope)
			if vc, err := f.v.VerifyBearer(context.Background(), token); err == nil {
				t.Fatalf("the verifier accepted it as scope %q", vc.WorkScope)
			}
			if _, err := f.iss.VerifyAccessToken(token, now); err == nil {
				t.Fatal("identity accepted it as a MemQL OS session")
			}
			if _, err := f.iss.VerifyWorkAccessToken(token, now); err == nil {
				t.Fatal("identity accepted it as a deployable session")
			}
		})
	}

	// The control: the same forge, consistent, verifies. Without it every
	// case above could be failing on the forge itself.
	for _, tc := range []struct {
		name     string
		audience []string
		scope    string
	}{
		{"MemQL OS", []string{"memql"}, ""},
		{"a deployable", []string{workAudience}, workTokenScope},
	} {
		vc, err := f.v.VerifyBearer(context.Background(), f.forge(t, tc.audience, tc.scope))
		if err != nil || vc.WorkScope != tc.scope {
			t.Fatalf("control %s: scope=%v err=%v", tc.name, vc, err)
		}
	}
}

// A destination claim that is on the token must be a destination. One that is
// there and empty, or is not text, is not the same as no claim: read loosely
// it is "no destination", which is MemQL OS, on a token that was built to say
// something else. Identity never mints one, and the verifier does not depend
// on that.
func TestADestinationClaimThatIsNotADestinationIsRefused(t *testing.T) {
	f := newWorkTokenFixture(t)
	workAudience := auth.WorkAudience("memql")
	now := time.Now().UTC()

	for _, tc := range []struct {
		name     string
		audience string
		claim    any
	}{
		{"there and empty", "memql", ""},
		{"a number", "memql", 7},
		{"a list holding a destination", "memql", []string{workTokenScope}},
		{"true", "memql", true},
		{"a number under the deployable audience", workAudience, 7},
		{"there and empty under the deployable audience", workAudience, ""},
		// A destination is compared as text wherever it is used, so one with
		// a space around it is another destination that names nowhere.
		{"a destination with a space before it", workAudience, " " + workTokenScope},
		{"a destination with a line end after it", workAudience, workTokenScope + "\n"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token := f.forgeClaim(t, []string{tc.audience}, tc.claim)
			if vc, err := f.v.VerifyBearer(context.Background(), token); err == nil {
				t.Fatalf("the verifier accepted it as scope %q", vc.WorkScope)
			}
			if _, err := f.iss.VerifyWorkAccessToken(token, now); err == nil {
				t.Fatal("identity accepted it as a deployable session")
			}
		})
	}

	// The control: the same forge with no claim at all is a MemQL OS session.
	if vc, err := f.v.VerifyBearer(context.Background(), f.forgeClaim(t, []string{"memql"}, nil)); err != nil || vc.WorkScope != "" {
		t.Fatalf("control: scope=%v err=%v", vc, err)
	}
}

// The issuer refuses to sign what the verifiers refuse to read. A destination
// that arrives with a space around it is a bug in whoever resolved it, and a
// token for it would be a session that every node turns away: the failure
// belongs at sign-in, where it names the destination.
func TestADestinationThatNamesNowhereIsNotMinted(t *testing.T) {
	f := newWorkTokenFixture(t)
	for _, scope := range []string{" " + workTokenScope, workTokenScope + " ", workTokenScope + "\n", " "} {
		tok, _, err := f.iss.IssueAccessToken(identity.IssueInput{
			UserId: workTokenUser, SessionId: "s1", Role: "writer", WorkScope: scope,
		}, time.Now().UTC())
		if err == nil {
			t.Fatalf("a token was minted for the destination %q (audience %v)", scope, audienceOf(t, tok))
		}
	}
}

// The audience is derived, never configured twice: an installation that names
// its own audience gets a deployable audience that follows it on both sides.
func TestTheDeployableAudienceFollowsTheInstallations(t *testing.T) {
	if auth.WorkAudience("memql") == "memql" || auth.WorkAudience("acme") == auth.WorkAudience("memql") {
		t.Fatalf("WorkAudience does not separate: %q %q", auth.WorkAudience("memql"), auth.WorkAudience("acme"))
	}
	if !strings.HasPrefix(auth.WorkAudience("acme"), "acme") {
		t.Fatalf("WorkAudience(%q) = %q, want it derived from the installation's", "acme", auth.WorkAudience("acme"))
	}
}
