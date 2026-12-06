package utcp

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/verifier"
)

// http_standing_test.go -- the UTCP endpoint refuses a session that no longer
// stands.
//
// # Why this endpoint had no check at all
//
// The remote UTCP endpoint authenticates the person's own session token, by
// the same verifier middleware the bff's HTTP routes use. The bff composed a
// second middleware behind that one for session revocation; this endpoint is
// built by a different function and never got it. So a session revoked a
// minute ago, a person whose role had just changed and a person who had just
// been deactivated were all served here until the token expired, whatever the
// bff did.
//
// The check now belongs to the verifier, so an endpoint built from the
// verifier's middleware has it without being told to. These drive the real
// handler NewHTTPDependency builds, with a real verifier over a real signing
// key; only the two rows are stand-ins. The other tests in this package use a
// stub in place of the verifier, which is why none of them could have seen
// this.

const (
	utcpStandingUser    = "v1:identity:user:utcp-standing"
	utcpStandingSession = "utcp-session-1"
)

type utcpRows struct {
	mu         sync.Mutex
	revoked    bool
	missing    bool
	inactive   bool
	epoch      int64
	unreadable error
}

func (r *utcpRows) set(change func(*utcpRows)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	change(r)
}

func (r *utcpRows) SessionRevocation(_ context.Context, sessionId string) (bool, bool, string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.unreadable != nil {
		return false, false, "", r.unreadable
	}
	if r.missing || sessionId != utcpStandingSession {
		return false, false, "", nil
	}
	return true, r.revoked, "", nil
}

func (r *utcpRows) PersonStanding(_ context.Context, userId string) (bool, int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.unreadable != nil {
		return false, 0, r.unreadable
	}
	return !r.inactive && userId == utcpStandingUser, r.epoch, nil
}

type utcpStandingFixture struct {
	handler http.Handler
	iss     *identity.JWTIssuer
	v       *verifier.Verifier
	rows    *utcpRows
}

func newUTCPStandingFixture(t *testing.T) *utcpStandingFixture {
	t.Helper()
	return newUTCPVerifiedFixture(t, nil)
}

// newUTCPVerifiedFixture is the real handler behind a real verifier, serving
// the given engine (nil: the protocol surface alone).
func newUTCPVerifiedFixture(t *testing.T, engine any) *utcpStandingFixture {
	t.Helper()
	mux := http.NewServeMux()
	feed := httptest.NewServer(mux)
	t.Cleanup(feed.Close)
	dir := t.TempDir()
	km, err := identity.NewKeyManager(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := km.Load(); err != nil {
		t.Fatal(err)
	}
	iss, err := identity.NewJWTIssuer(km, identity.Config{Enabled: true, BaseURL: feed.URL, JWTAudience: "memql", KeyDir: dir})
	if err != nil {
		t.Fatal(err)
	}
	mux.HandleFunc("/.well-known/jwks.json", func(w http.ResponseWriter, _ *http.Request) {
		_ = json.NewEncoder(w).Encode(identity.BuildJWKS(km, time.Now().UTC()))
	})
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	config := verifier.Config{BaseURL: feed.URL, ExpectedAudience: "memql", JWKSRefreshInterval: time.Hour, JWKSFetchTimeout: 5 * time.Second}
	cache, err := verifier.NewJWKSCache(config, logger)
	if err != nil {
		t.Fatal(err)
	}
	v, err := verifier.New(config, cache, nil, logger)
	if err != nil {
		t.Fatal(err)
	}
	rows := &utcpRows{}
	v.SetStanding(verifier.SessionStanding{Source: rows})

	// The real construction path: a Verifier and no auth override.
	dep, err := NewHTTPDependency(HTTPConfig{
		Verifier:  v,
		PublicURL: "https://utcp.example.test",
		NewServer: func(c Config) *Server { return NewServer(nil, "memql-utcp", "9.9.9", engine, c) },
	})
	if err != nil {
		t.Fatal(err)
	}
	return &utcpStandingFixture{handler: dep.(*httpDependency).srv.Handler, iss: iss, v: v, rows: rows}
}

func (f *utcpStandingFixture) token(t *testing.T) string {
	t.Helper()
	tok, _, err := f.iss.IssueAccessToken(identity.IssueInput{
		UserId: utcpStandingUser, SessionId: utcpStandingSession, Role: "writer",
	}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func (f *utcpStandingFixture) discover(token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, UTCPPath, nil)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)
	return rec
}

func TestTheUTCPEndpointRefusesASessionThatNoLongerStands(t *testing.T) {
	for _, tc := range []struct {
		name    string
		arrange func(*utcpRows)
		status  int
	}{
		{"a live session is served", func(*utcpRows) {}, http.StatusOK},
		{"its session was revoked", func(r *utcpRows) { r.revoked = true }, http.StatusUnauthorized},
		{"its session has no row", func(r *utcpRows) { r.missing = true }, http.StatusUnauthorized},
		{"its person's role changed since the mint", func(r *utcpRows) { r.epoch = 1 }, http.StatusUnauthorized},
		{"its person was deactivated", func(r *utcpRows) { r.inactive = true }, http.StatusUnauthorized},
		{"the rows cannot be read", func(r *utcpRows) { r.unreadable = errors.New("connection reset") }, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newUTCPStandingFixture(t)
			f.rows.set(tc.arrange)
			rec := f.discover(f.token(t))
			if rec.Code != tc.status {
				t.Fatalf("status = %d, want %d; body=%s", rec.Code, tc.status, rec.Body.String())
			}
			if tc.status == http.StatusUnauthorized {
				// The endpoint's own refusal, so a client re-authorizes from
				// the metadata hint exactly as it does for a missing token.
				if hint := rec.Header().Get("WWW-Authenticate"); !strings.Contains(hint, "resource_metadata") {
					t.Errorf("a refused session carried no WWW-Authenticate hint: %q", hint)
				}
			}
			if tc.status == http.StatusServiceUnavailable && rec.Header().Get("Retry-After") == "" {
				t.Error("a 503 with no Retry-After")
			}
		})
	}

	t.Run("a session revoked between two calls is refused on the second", func(t *testing.T) {
		f := newUTCPStandingFixture(t)
		token := f.token(t)
		if rec := f.discover(token); rec.Code != http.StatusOK {
			t.Fatalf("first call: status %d", rec.Code)
		}
		f.rows.set(func(r *utcpRows) { r.revoked = true })
		if rec := f.discover(token); rec.Code != http.StatusUnauthorized {
			t.Fatalf("after the revocation: status %d, want 401", rec.Code)
		}
	})

	t.Run("an endpoint built on a verifier with no checker serves no person", func(t *testing.T) {
		f := newUTCPStandingFixture(t)
		f.v.SetStanding(nil)
		if rec := f.discover(f.token(t)); rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500: the check is not something an endpoint can be built without", rec.Code)
		}
	})

	t.Run("the metadata document is still public", func(t *testing.T) {
		f := newUTCPStandingFixture(t)
		f.rows.set(func(r *utcpRows) { r.revoked = true })
		req := httptest.NewRequest(http.MethodGet, ProtectedResourcePath, nil)
		rec := httptest.NewRecorder()
		f.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: a client fetches this precisely because it has no usable token", rec.Code)
		}
	})
}
