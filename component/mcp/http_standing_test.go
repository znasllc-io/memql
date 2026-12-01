package mcp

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

// http_standing_test.go -- the MCP endpoint refuses a session that no longer
// stands.
//
// # Why this endpoint had no check at all
//
// The remote MCP endpoint authenticates the person's own session token, by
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
	mcpStandingUser    = "v1:identity:user:mcp-standing"
	mcpStandingSession = "mcp-session-1"
)

type mcpRows struct {
	mu         sync.Mutex
	revoked    bool
	missing    bool
	inactive   bool
	epoch      int64
	unreadable error
}

func (r *mcpRows) set(change func(*mcpRows)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	change(r)
}

func (r *mcpRows) SessionRevocation(_ context.Context, sessionId string) (bool, bool, string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.unreadable != nil {
		return false, false, "", r.unreadable
	}
	if r.missing || sessionId != mcpStandingSession {
		return false, false, "", nil
	}
	return true, r.revoked, "", nil
}

func (r *mcpRows) PersonStanding(_ context.Context, userId string) (bool, int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.unreadable != nil {
		return false, 0, r.unreadable
	}
	return !r.inactive && userId == mcpStandingUser, r.epoch, nil
}

type mcpStandingFixture struct {
	handler http.Handler
	iss     *identity.JWTIssuer
	v       *verifier.Verifier
	rows    *mcpRows
}

func newMCPStandingFixture(t *testing.T) *mcpStandingFixture {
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
	rows := &mcpRows{}
	v.SetStanding(verifier.SessionStanding{Source: rows})

	// The real construction path: a Verifier and no auth override.
	dep, err := NewHTTPDependency(HTTPConfig{
		Verifier:  v,
		PublicURL: "https://mcp.example.test",
		NewServer: func(c Config) *Server { return NewServer(nil, "memql-mcp", "9.9.9", nil, c) },
	})
	if err != nil {
		t.Fatal(err)
	}
	return &mcpStandingFixture{handler: dep.(*httpDependency).srv.Handler, iss: iss, v: v, rows: rows}
}

func (f *mcpStandingFixture) token(t *testing.T) string {
	t.Helper()
	tok, _, err := f.iss.IssueAccessToken(identity.IssueInput{
		UserId: mcpStandingUser, SessionId: mcpStandingSession, Role: "writer",
	}, time.Now().UTC())
	if err != nil {
		t.Fatal(err)
	}
	return tok
}

func (f *mcpStandingFixture) initialize(token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodPost, MCPPath, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{}}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	f.handler.ServeHTTP(rec, req)
	return rec
}

func TestTheMCPEndpointRefusesASessionThatNoLongerStands(t *testing.T) {
	for _, tc := range []struct {
		name    string
		arrange func(*mcpRows)
		status  int
	}{
		{"a live session is served", func(*mcpRows) {}, http.StatusOK},
		{"its session was revoked", func(r *mcpRows) { r.revoked = true }, http.StatusUnauthorized},
		{"its session has no row", func(r *mcpRows) { r.missing = true }, http.StatusUnauthorized},
		{"its person's role changed since the mint", func(r *mcpRows) { r.epoch = 1 }, http.StatusUnauthorized},
		{"its person was deactivated", func(r *mcpRows) { r.inactive = true }, http.StatusUnauthorized},
		{"the rows cannot be read", func(r *mcpRows) { r.unreadable = errors.New("connection reset") }, http.StatusServiceUnavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newMCPStandingFixture(t)
			f.rows.set(tc.arrange)
			rec := f.initialize(f.token(t))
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
		f := newMCPStandingFixture(t)
		token := f.token(t)
		if rec := f.initialize(token); rec.Code != http.StatusOK {
			t.Fatalf("first call: status %d", rec.Code)
		}
		f.rows.set(func(r *mcpRows) { r.revoked = true })
		if rec := f.initialize(token); rec.Code != http.StatusUnauthorized {
			t.Fatalf("after the revocation: status %d, want 401", rec.Code)
		}
	})

	t.Run("an endpoint built on a verifier with no checker serves no person", func(t *testing.T) {
		f := newMCPStandingFixture(t)
		f.v.SetStanding(nil)
		if rec := f.initialize(f.token(t)); rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500: the check is not something an endpoint can be built without", rec.Code)
		}
	})

	t.Run("the metadata document is still public", func(t *testing.T) {
		f := newMCPStandingFixture(t)
		f.rows.set(func(r *mcpRows) { r.revoked = true })
		req := httptest.NewRequest(http.MethodGet, ProtectedResourcePath, nil)
		rec := httptest.NewRecorder()
		f.handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d: a client fetches this precisely because it has no usable token", rec.Code)
		}
	})
}
