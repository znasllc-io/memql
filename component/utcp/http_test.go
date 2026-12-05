package utcp

import (
	"context"
	"encoding/json"
	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/identity/verifier"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func newTestHandler(t *testing.T, base Config) http.Handler {
	t.Helper()
	return newTestHandlerCfg(t, HTTPConfig{BaseConfig: base})
}

// newTestHandlerCfg builds the handler from a caller-supplied HTTPConfig,
// filling in the test defaults (stub auth middleware + nil-engine server
// factory) so tests can set extras like PublicURL / AuthServerURL.
func newTestHandlerCfg(t *testing.T, cfg HTTPConfig) http.Handler {
	t.Helper()
	cfg.Logger = nil
	if cfg.NewServer == nil {
		cfg.NewServer = func(c Config) *Server {
			return NewServer(nil, "memql-utcp", "9.9.9", nil, c)
		}
	}
	if cfg.authMiddleware == nil {
		cfg.authMiddleware = stubAuthMiddleware
	}
	dep, err := NewHTTPDependency(cfg)
	if err != nil {
		t.Fatalf("NewHTTPDependency: %v", err)
	}
	return dep.(*httpDependency).srv.Handler
}

// stubAuthMiddleware stands in for verifier.HTTPMiddleware in tests: it
// default-denies any non-health request lacking a Bearer token.
func stubAuthMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if strings.HasPrefix(p, "/health") || strings.HasPrefix(p, "/readyz") || strings.HasPrefix(p, "/livez") || p == ProtectedResourcePath {
			next.ServeHTTP(w, r)
			return
		}
		bearer := r.Header.Get("Authorization")
		if !strings.HasPrefix(strings.ToLower(bearer), "bearer ") {
			http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
			return
		}
		claims := map[string]any{"sub": "utcp-person", "role": "owner"}
		ctx := auth.ContextWithClaims(r.Context(), claims)
		ctx = auth.ContextWithToken(ctx, auth.BuildTokenInfo(claims))
		next.ServeHTTP(w, r.WithContext(ctx))
	})
}

func request(t *testing.T, h http.Handler, method, path, body string, authenticated bool) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(method, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	if authenticated {
		r.Header.Set("Authorization", "Bearer test-token")
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}
func TestNativeDiscoveryAndDirectCalls(t *testing.T) {
	h := newTestHandlerCfg(t, HTTPConfig{BaseConfig: Config{Tier: TierAuthoring}, NewServer: func(c Config) *Server { return NewServer(nil, "memql", "1", newFakeEngine(), c) }})
	for _, tc := range []struct {
		method, path, body string
		auth               bool
		status             int
	}{
		{"GET", UTCPPath, "", false, 401}, {"GET", "/healthz", "", false, 200}, {"POST", UTCPPath, "{}", true, 405},
		{"GET", UTCPPath, "", true, 200}, {"POST", UTCPPath + "/tools/openTool", "{}", true, 200},
		{"POST", UTCPPath + "/tools/openTool", "{}", false, 401}, {"POST", UTCPPath + "/tools/missing", "{}", true, 404},
		{"POST", UTCPPath + "/tools/openTool", "null", true, 400}, {"POST", UTCPPath + "/tools/openTool", "{} {}", true, 400},
	} {
		rec := request(t, h, tc.method, tc.path, tc.body, tc.auth)
		if rec.Code != tc.status {
			t.Fatalf("%s %s: %d: %s", tc.method, tc.path, rec.Code, rec.Body)
		}
	}
}
func TestCannotStartWithoutVerifier(t *testing.T) {
	if _, err := NewHTTPDependency(HTTPConfig{NewServer: func(Config) *Server { return nil }}); err == nil {
		t.Fatal("missing verifier accepted")
	}
}
func TestHTTPProtectedResourceMetadata(t *testing.T) {
	const publicURL = "https://utcp.example.com"
	const authServer = "https://identity.example.com"
	h := newTestHandlerCfg(t, HTTPConfig{
		BaseConfig:    Config{Tier: TierAuthoring},
		PublicURL:     publicURL,
		AuthServerURL: authServer,
	})

	// No Authorization header -- must still succeed.
	req := httptest.NewRequest(http.MethodGet, ProtectedResourcePath, nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("unauthenticated %s status = %d, want 200; body=%s", ProtectedResourcePath, rec.Code, rec.Body.String())
	}

	var doc protectedResourceMetadata
	if err := json.Unmarshal(rec.Body.Bytes(), &doc); err != nil {
		t.Fatalf("body not JSON: %v; body=%s", err, rec.Body.String())
	}
	if doc.Resource != publicURL {
		t.Errorf("resource = %q, want %q", doc.Resource, publicURL)
	}
	if len(doc.AuthorizationServers) != 1 || doc.AuthorizationServers[0] != authServer {
		t.Errorf("authorization_servers = %v, want [%q]", doc.AuthorizationServers, authServer)
	}
	if doc.ResourceName != "MemQL UTCP" {
		t.Errorf("resource_name = %q, want %q", doc.ResourceName, "MemQL UTCP")
	}
	if len(doc.BearerMethodsSupported) != 1 || doc.BearerMethodsSupported[0] != "header" {
		t.Errorf("bearer_methods_supported = %v, want [header]", doc.BearerMethodsSupported)
	}
}

// TestHTTPUnauthorizedWWWAuthenticate asserts an unauthenticated request to
// /utcp returns 401 whose WWW-Authenticate header carries the RFC 9728
// resource_metadata hint pointing at the Protected Resource Metadata URL.
func TestHTTPUnauthorizedWWWAuthenticate(t *testing.T) {
	const publicURL = "https://utcp.example.com"
	// Use a stub middleware that exercises the production unauthorizedHandler so
	// the WWW-Authenticate wiring is tested without a live JWKS verifier.
	stub := func(next http.Handler) http.Handler {
		uh := unauthorizedHandler(publicURL)
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == ProtectedResourcePath {
				next.ServeHTTP(w, r)
				return
			}
			if !strings.HasPrefix(strings.ToLower(r.Header.Get("Authorization")), "bearer ") {
				uh(w, r)
				return
			}
			next.ServeHTTP(w, r)
		})
	}
	h := newTestHandlerCfg(t, HTTPConfig{
		BaseConfig:     Config{Tier: TierAuthoring},
		PublicURL:      publicURL,
		authMiddleware: stub,
	})

	rec := request(t, h, http.MethodGet, UTCPPath, "", false)
	if rec.Code != http.StatusUnauthorized {
		t.Fatalf("status = %d, want 401; body=%s", rec.Code, rec.Body.String())
	}
	wwwAuth := rec.Header().Get("WWW-Authenticate")
	wantMeta := `resource_metadata="` + publicURL + ProtectedResourcePath + `"`
	if !strings.Contains(wwwAuth, wantMeta) {
		t.Fatalf("WWW-Authenticate = %q, want it to contain %q", wwwAuth, wantMeta)
	}
}

func TestAnAppSessionActsAsItsOwnerHoldingNoRole(t *testing.T) {
	claims := map[string]any{
		"sub":     "v1:identity:user:owner",
		"class":   appSessionClass,
		"node_id": appSessionLabelPrefix + "s1",
	}
	ctx := auth.ContextWithClaims(context.Background(), claims)
	ctx = auth.ContextWithToken(ctx, auth.BuildTokenInfo(claims))
	h := &httpHead{base: Config{Tier: TierAuthoring}}
	cfg := h.configForRequest(httptest.NewRequest(http.MethodPost, UTCPPath, nil).WithContext(ctx))
	if cfg.AppSessionId != "s1" {
		t.Fatalf("the credential was not read as an app session: %+v", cfg)
	}
	if cfg.ActingUser != "v1:identity:user:owner" || cfg.ActingRole != "" {
		t.Fatalf("an app session acts as %q holding %q; the procedure replay reproduces the owner holding no role, and must change with this", cfg.ActingUser, cfg.ActingRole)
	}
}

func TestCarrierRoutesRequireVerifiedClaims(t *testing.T) {
	// Stand in for the verifier's public prefix exemptions and signed request.
	h := newTestHandlerCfg(t, HTTPConfig{
		authMiddleware: func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Authorization") != "" {
					r = r.WithContext(verifier.AttachToContext(r.Context(), &verifier.VerifiedClaims{UserId: "person", ClaimsMap: map[string]any{"sub": "person"}}))
				}
				next.ServeHTTP(w, r)
			})
		},
		AdditionalRoutes: func(mux *http.ServeMux) {
			serve := func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusNoContent) }
			mux.HandleFunc("GET /product/record", serve)
			mux.HandleFunc("GET /healthz/detail", serve)
		},
	})
	for _, path := range []string{"/product/record", "/healthz/detail"} {
		if got := request(t, h, "GET", path, "", false).Code; got != http.StatusUnauthorized {
			t.Fatalf("unsigned %s: HTTP %d", path, got)
		}
		if got := request(t, h, "GET", path, "", true).Code; got != http.StatusNoContent {
			t.Fatalf("signed %s: HTTP %d", path, got)
		}
	}
	if got := request(t, h, "GET", "/healthz", "", false).Code; got != http.StatusOK {
		t.Fatalf("public health: HTTP %d", got)
	}
}
