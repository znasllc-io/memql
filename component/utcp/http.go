package utcp

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/identity/verifier"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/common"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strings"
	"sync/atomic"
	"time"
)

const (
	DefaultHTTPAddr       = ":8090"
	UTCPPath              = "/utcp"
	ProtectedResourcePath = "/.well-known/oauth-protected-resource"
	maxRequestBodyBytes   = 8 << 20
)

type HTTPConfig struct {
	Addr                     string
	Logger                   *slog.Logger
	Verifier                 *verifier.Verifier
	BaseConfig               Config
	NewServer                func(Config) *Server
	PublicURL, AuthServerURL string
	// AdditionalRoutes shares this server's verified actor and standing middleware.
	AdditionalRoutes func(*http.ServeMux)
	authMiddleware   func(http.Handler) http.Handler
}

func NewHTTPDependency(cfg HTTPConfig) (common.Dependency, error) {
	logger := cfg.Logger
	if logger == nil {
		logger = slog.Default()
	}
	if cfg.NewServer == nil {
		return nil, errors.New("utcp http: NewServer factory is required")
	}
	publicURL := strings.TrimRight(strings.TrimSpace(cfg.PublicURL), "/")
	authServerURL := strings.TrimSpace(cfg.AuthServerURL)

	authMW := cfg.authMiddleware
	if authMW == nil {
		if cfg.Verifier == nil {
			return nil, errors.New("utcp http: identity verifier is required (the remote endpoint must not be reachable without auth)")
		}
		authMW = verifier.HTTPMiddleware(cfg.Verifier, verifier.MiddlewareOptions{
			Logger: logger,
			// The RFC 9728 Protected Resource Metadata document MUST be reachable
			// without a bearer token (a client fetches it precisely because it has
			// no token yet). Mark it public the same way the verifier treats
			// /healthz + /readyz.
			PublicPaths:         []string{ProtectedResourcePath},
			UnauthorizedHandler: unauthorizedHandler(publicURL),
		})
	}

	addr := strings.TrimSpace(cfg.Addr)
	if addr == "" {
		addr = DefaultHTTPAddr
	}
	head := &httpHead{base: cfg.BaseConfig, newSrv: cfg.NewServer, publicURL: publicURL, authServerURL: authServerURL, registry: memql.NewAuthoredRuntimeRegistry()}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+UTCPPath, head.manual)
	mux.HandleFunc("POST "+UTCPPath+"/tools/{name}", head.call)
	mux.HandleFunc("GET "+ProtectedResourcePath, head.handleProtectedResource)
	for _, path := range []string{"/healthz", "/readyz", "/livez"} {
		mux.HandleFunc("GET "+path, healthOK)
	}
	if cfg.AdditionalRoutes != nil {
		products := http.NewServeMux()
		cfg.AdditionalRoutes(products)
		unauthorized := unauthorizedHandler(publicURL)
		mux.Handle("/", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Public discovery and probe prefixes carry no verified actor. A
			// carrier handler always requires one, including beneath a public prefix.
			if claims, ok := verifier.VerifiedFromContext(r.Context()); !ok || claims == nil {
				unauthorized(w, r)
				return
			}
			products.ServeHTTP(w, r)
		}))
	}
	return &httpDependency{srv: &http.Server{Handler: authMW(mux), Addr: addr, ReadHeaderTimeout: 10 * time.Second, IdleTimeout: 120 * time.Second}, logger: logger, addr: addr, readyCh: make(chan struct{}), doneCh: make(chan struct{})}, nil
}
func healthOK(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) }

type httpHead struct {
	base                     Config
	newSrv                   func(Config) *Server
	publicURL, authServerURL string
	registry                 *memql.AuthoredRuntimeRegistry
}

func (h *httpHead) configForRequest(r *http.Request) Config {
	cfg := h.base
	cfg.ActingUser, cfg.ActingRole, cfg.AppSessionId, cfg.ActingWorkScope = "", "", "", ""
	if id, err := auth.UserIdentityFromContext(r.Context()); err == nil {
		cfg.ActingUser = id.Subject
		cfg.ActingRole = id.Role
	}
	if claims, ok := auth.ClaimsFromContext(r.Context()); ok {
		if class, _ := claims["class"].(string); class != "" && class != verifier.ClassUser && class != appSessionClass {
			cfg.ActingUser = ""
			return cfg
		}
		cfg.ActingWorkScope = auth.ClaimedWorkScope(claims)
		cfg.AppSessionId = AppSessionFromClaims(claims)
		if claims["class"] == appSessionClass {
			cfg.ActingRole = ""
			if cfg.AppSessionId == "" {
				cfg.ActingUser = ""
			}
		}
	}
	return cfg
}
func (h *httpHead) server(w http.ResponseWriter, r *http.Request) *Server {
	cfg := h.configForRequest(r)
	if cfg.ActingUser == "" {
		unauthorizedHandler(h.publicURL)(w, r)
		return nil
	}
	srv := h.newSrv(cfg)
	srv.session = h.registry
	return srv
}
func (h *httpHead) manual(w http.ResponseWriter, r *http.Request) {
	s := h.server(w, r)
	if s == nil {
		return
	}
	base := h.publicURL
	if base == "" {
		base = requestBaseURL(r)
	}
	manual, err := s.Manual(r.Context(), base)
	if err != nil {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, manual)
}
func (h *httpHead) call(w http.ResponseWriter, r *http.Request) {
	s := h.server(w, r)
	if s == nil {
		return
	}
	typ, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || typ != "application/json" {
		writeJSON(w, http.StatusUnsupportedMediaType, map[string]string{"error": "application/json required"})
		return
	}
	reader := http.MaxBytesReader(w, r.Body, maxRequestBodyBytes)
	dec := json.NewDecoder(reader)
	var args map[string]any
	err = dec.Decode(&args)
	if err == nil {
		var extra any
		if tail := dec.Decode(&extra); tail != io.EOF {
			if tail != nil {
				err = tail
			} else {
				err = errors.New("multiple values")
			}
		}
	}
	if err != nil || args == nil {
		status := http.StatusBadRequest
		var tooLarge *http.MaxBytesError
		if errors.As(err, &tooLarge) {
			status = http.StatusRequestEntityTooLarge
		}
		writeJSON(w, status, map[string]string{"error": "expected a single JSON object"})
		return
	}
	result, err := s.Call(r.Context(), r.PathValue("name"), args)
	if err != nil {
		status := http.StatusBadRequest
		var e *callError
		if errors.As(err, &e) {
			status = e.Status
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, result)
}
func writeJSON(w http.ResponseWriter, status int, value any) {
	data, err := json.Marshal(value)
	if err != nil {
		status = http.StatusInternalServerError
		data = []byte(`{"error":"could not encode result"}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "private, no-store")
	w.Header().Add("Vary", "Authorization")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}

type protectedResourceMetadata struct {
	Resource               string   `json:"resource"`
	AuthorizationServers   []string `json:"authorization_servers,omitempty"`
	BearerMethodsSupported []string `json:"bearer_methods_supported"`
	ResourceName           string   `json:"resource_name"`
}

// handleProtectedResource serves the RFC 9728 Protected Resource Metadata
// document UNAUTHENTICATED. The client uses it to discover which authorization
// server issues the bearer tokens this resource accepts.
func (h *httpHead) handleProtectedResource(w http.ResponseWriter, r *http.Request) {
	resource := h.publicURL
	if resource == "" {
		// No configured public URL -> derive the resource from the request.
		resource = requestBaseURL(r)
	}
	doc := protectedResourceMetadata{
		Resource:               resource,
		BearerMethodsSupported: []string{"header"},
		ResourceName:           "MemQL UTCP",
	}
	if h.authServerURL != "" {
		doc.AuthorizationServers = []string{h.authServerURL}
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(doc)
}

type httpDependency struct {
	srv    *http.Server
	logger *slog.Logger
	addr   string

	readyCh chan struct{}
	doneCh  chan struct{}
	running atomic.Bool
}

func (d *httpDependency) Start(_ context.Context) {
	d.running.Store(true)
	close(d.readyCh)

	go func() {
		defer close(d.doneCh)
		defer d.running.Store(false)
		d.logger.Info("utcp http server listening", "addr", d.addr, "path", UTCPPath)
		if err := d.srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			d.logger.Error("utcp http server exited with error", "error", err)
			return
		}
		d.logger.Info("utcp http server stopped")
	}()
}

func (d *httpDependency) Stop(ctx context.Context) {
	if err := d.srv.Shutdown(ctx); err != nil {
		d.logger.Warn("utcp http server shutdown error", "error", err)
	}
	select {
	case <-d.doneCh:
	case <-ctx.Done():
	}
}

func (d *httpDependency) IsRunning() bool { return d.running.Load() }

// Order places the UTCP head near the top of the stack so it stops before the
// engine/database underneath it during shutdown.
func (d *httpDependency) Order() int { return 80 }

func (d *httpDependency) ComponentName() common.ComponentName { return ComponentName }

func (d *httpDependency) Ready() <-chan struct{} { return d.readyCh }

// ---------------------------------------------------------------------------
// helpers
// ---------------------------------------------------------------------------

func unauthorizedHandler(publicURL string) func(http.ResponseWriter, *http.Request) {
	return func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("WWW-Authenticate", wwwAuthenticate(publicURL))
		http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
	}
}

// wwwAuthenticate builds the WWW-Authenticate challenge for a 401. When
// publicURL is set it adds the RFC 9728 §5.1 resource_metadata hint pointing at
// the Protected Resource Metadata document; otherwise it falls back to the bare
// realm form.
func wwwAuthenticate(publicURL string) string {
	if publicURL == "" {
		return `Bearer realm="memql-utcp"`
	}
	return `Bearer realm="memql-utcp", resource_metadata="` + publicURL + ProtectedResourcePath + `"`
}

// requestBaseURL reconstructs the scheme+host base URL from an inbound request,
// used as the RFC 9728 `resource` identifier when no PublicURL is configured.
func requestBaseURL(r *http.Request) string {
	scheme := "http"
	if r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host
}
