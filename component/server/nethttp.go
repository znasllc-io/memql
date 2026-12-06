package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"os"
	"path"
	"strings"
	"sync"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/common"
	"github.com/znasllc-io/memql/core/httptls"
	"github.com/znasllc-io/memql/core/logger"
)

type (
	ServerArg       common.CtorArg[config]
	ListenerFactory func(network, address string) (net.Listener, error)

	NetHTTP struct {
		mu            sync.Mutex
		componentName common.ComponentName
		logger        *slog.Logger
		server        *http.Server
		listener      net.Listener
		config        *config
		running       bool
		lifecycle     common.Lifecycle
		activeBaseURL string
		readyCh       chan struct{}
	}

	config struct {
		address             string
		network             string
		useEnvBaseURL       bool
		baseURL             string
		writer              io.Writer
		level               slog.Level
		readTimeout         time.Duration
		readHeaderTimeout   time.Duration
		writeTimeout        time.Duration
		idleTimeout         time.Duration
		shutdownTimeout     time.Duration
		strictServer        StrictServerInterface
		strictMiddlewares   []StrictMiddlewareFunc
		stdMiddlewares      []MiddlewareFunc
		allowedOrigins      []string
		strictReqErrHandler func(http.ResponseWriter, *http.Request, error)
		strictResErrHandler func(http.ResponseWriter, *http.Request, error)
		stdErrorHandler     func(http.ResponseWriter, *http.Request, error)
		router              ServeMux
		listenerFactory     ListenerFactory
	}
)

const (
	defaultNetwork         = "tcp"
	defaultAddress         = ":8085"
	defaultReadTimeout     = 15 * time.Second
	defaultReadHeader      = 5 * time.Second
	defaultWriteTimeout    = 15 * time.Second
	defaultIdleTimeout     = 60 * time.Second
	defaultShutdownTimeout = 5 * time.Second
)

func defaultConfig() *config {
	return &config{
		address:           defaultAddress,
		network:           defaultNetwork,
		useEnvBaseURL:     true,
		allowedOrigins:    []string{"*"},
		writer:            os.Stdout,
		level:             slog.LevelInfo,
		readTimeout:       defaultReadTimeout,
		readHeaderTimeout: defaultReadHeader,
		writeTimeout:      defaultWriteTimeout,
		idleTimeout:       defaultIdleTimeout,
		shutdownTimeout:   defaultShutdownTimeout,
		strictServer:      nil,
		listenerFactory:   defaultListenerFactory,
	}
}

func defaultListenerFactory(network, address string) (net.Listener, error) {
	return net.Listen(network, address)
}

func optionalArg(name string, fn func(*config)) ServerArg {
	return common.NewCtorArg(name, true, fn)
}

func WithAddress(address string) ServerArg {
	return optionalArg("address", func(cfg *config) {
		trimmed := strings.TrimSpace(address)
		if trimmed != "" {
			cfg.address = trimmed
		}
	})
}

func WithNetwork(network string) ServerArg {
	return optionalArg("network", func(cfg *config) {
		if trimmed := strings.TrimSpace(network); trimmed != "" {
			cfg.network = trimmed
		}
	})
}

func WithBaseURL(baseURL string) ServerArg {
	return optionalArg("base_url", func(cfg *config) {
		cfg.baseURL = strings.TrimSpace(baseURL)
		cfg.useEnvBaseURL = false
	})
}

func WithBaseURLFromEnv() ServerArg {
	return optionalArg("base_url_env", func(cfg *config) {
		cfg.baseURL = ""
		cfg.useEnvBaseURL = true
	})
}

func WithLoggerWriter(writer io.Writer) ServerArg {
	return optionalArg("logger_writer", func(cfg *config) {
		if writer != nil {
			cfg.writer = writer
		}
	})
}

func WithLoggerLevel(level slog.Level) ServerArg {
	return optionalArg("logger_level", func(cfg *config) {
		cfg.level = level
	})
}

func WithReadTimeout(timeout time.Duration) ServerArg {
	return optionalArg("read_timeout", func(cfg *config) {
		if timeout >= 0 {
			cfg.readTimeout = timeout
		}
	})
}

func WithReadHeaderTimeout(timeout time.Duration) ServerArg {
	return optionalArg("read_header_timeout", func(cfg *config) {
		if timeout >= 0 {
			cfg.readHeaderTimeout = timeout
		}
	})
}

func WithWriteTimeout(timeout time.Duration) ServerArg {
	return optionalArg("write_timeout", func(cfg *config) {
		if timeout >= 0 {
			cfg.writeTimeout = timeout
		}
	})
}

func WithIdleTimeout(timeout time.Duration) ServerArg {
	return optionalArg("idle_timeout", func(cfg *config) {
		if timeout >= 0 {
			cfg.idleTimeout = timeout
		}
	})
}

func WithShutdownTimeout(timeout time.Duration) ServerArg {
	return optionalArg("shutdown_timeout", func(cfg *config) {
		if timeout >= 0 {
			cfg.shutdownTimeout = timeout
		}
	})
}

func WithStrictServer(strictServer StrictServerInterface) ServerArg {
	return optionalArg("strict_server", func(cfg *config) {
		if strictServer != nil {
			cfg.strictServer = strictServer
		}
	})
}

func WithStrictMiddlewares(middlewares ...StrictMiddlewareFunc) ServerArg {
	cloned := append([]StrictMiddlewareFunc(nil), middlewares...)
	return optionalArg("strict_middlewares", func(cfg *config) {
		cfg.strictMiddlewares = cloned
	})
}

func WithStandardMiddlewares(middlewares ...MiddlewareFunc) ServerArg {
	cloned := append([]MiddlewareFunc(nil), middlewares...)
	return optionalArg("standard_middlewares", func(cfg *config) {
		cfg.stdMiddlewares = cloned
	})
}

func WithAllowedOrigins(origins ...string) ServerArg {
	cloned := append([]string(nil), origins...)
	return optionalArg("allowedOrigins", func(cfg *config) {
		cfg.allowedOrigins = normalizeOrigins(cloned)
	})
}

func WithStrictRequestErrorHandler(handler func(http.ResponseWriter, *http.Request, error)) ServerArg {
	return optionalArg("strict_request_error_handler", func(cfg *config) {
		cfg.strictReqErrHandler = handler
	})
}

func WithStrictResponseErrorHandler(handler func(http.ResponseWriter, *http.Request, error)) ServerArg {
	return optionalArg("strict_response_error_handler", func(cfg *config) {
		cfg.strictResErrHandler = handler
	})
}

func WithStandardErrorHandler(handler func(http.ResponseWriter, *http.Request, error)) ServerArg {
	return optionalArg("standard_error_handler", func(cfg *config) {
		cfg.stdErrorHandler = handler
	})
}

func WithBaseRouter(router ServeMux) ServerArg {
	return optionalArg("base_router", func(cfg *config) {
		cfg.router = router
	})
}

func WithListenerFactory(factory ListenerFactory) ServerArg {
	return optionalArg("listener_factory", func(cfg *config) {
		if factory != nil {
			cfg.listenerFactory = factory
		}
	})
}

func NewNetHTTP(componentName common.ComponentName, args ...ServerArg) (*NetHTTP, error) {
	cfg := defaultConfig()

	for _, arg := range args {
		if arg == nil {
			continue
		}
		arg.Apply(cfg)
	}

	if cfg.strictServer == nil {
		return nil, fmt.Errorf("strict server implementation is required")
	}

	cfg.strictMiddlewares = prependStrictMiddleware(cfg.strictMiddlewares, injectRequestContext)

	if cfg.listenerFactory == nil {
		cfg.listenerFactory = defaultListenerFactory
	}

	if cfg.writer == nil {
		cfg.writer = os.Stdout
	}

	if strings.TrimSpace(cfg.network) == "" {
		cfg.network = defaultNetwork
	}

	logger := logger.New(componentName, cfg.writer, cfg.level)

	s := &NetHTTP{
		componentName: componentName,
		logger:        logger,
		config:        cfg,
		readyCh:       make(chan struct{}),
	}

	logger.Info("instance created")

	return s, nil
}

func prependStrictMiddleware(existing []StrictMiddlewareFunc, middleware StrictMiddlewareFunc) []StrictMiddlewareFunc {
	if middleware == nil {
		return existing
	}
	middlewares := make([]StrictMiddlewareFunc, 0, len(existing)+1)
	middlewares = append(middlewares, middleware)
	middlewares = append(middlewares, existing...)
	return middlewares
}

func (s *NetHTTP) Start(ctx context.Context) {
	if s == nil {
		return
	}

	err := s.lifecycle.Start(ctx, s.logger, common.LifecycleHooks{
		Prepare: s.prepareForRun,
		Run:     s.run,
		OnStop:  s.reset,
		OnStarted: func() {
			s.mu.Lock()
			s.running = true
			s.mu.Unlock()
			select {
			case <-s.readyCh:
			default:
				close(s.readyCh)
			}
		},
	})

	if err != nil {
		switch {
		case errors.Is(err, common.ErrLifecycleAlreadyRunning):
			s.logWarn("start skipped; server already running")
		case errors.Is(err, context.Canceled):
			// context cancellation already logged by lifecycle
		default:
			s.logError("failed to start", err)
		}
	}
}

func (s *NetHTTP) Stop(ctx context.Context) {
	if s == nil {
		return
	}

	if err := s.lifecycle.Stop(ctx, s.logger); err != nil && !errors.Is(err, common.ErrLifecycleNotRunning) && !errors.Is(err, context.Canceled) {
		s.logError("failed to stop", err)
	}
}

func (s *NetHTTP) IsRunning() bool {
	if s == nil {
		return false
	}

	return s.lifecycle.IsRunning()
}

func (s *NetHTTP) ComponentName() common.ComponentName {
	if s == nil {
		return ""
	}
	return s.componentName
}

func (s *NetHTTP) Order() int {
	return 100
}

// Ready returns a channel that is closed when the server is ready.
func (s *NetHTTP) Ready() <-chan struct{} {
	return s.readyCh
}

func (s *NetHTTP) Address() string {
	if s == nil || s.config == nil {
		return ""
	}
	return strings.TrimSpace(s.config.address)
}

func (s *NetHTTP) prepareForRun(ctx context.Context) (context.Context, context.CancelFunc, error) {
	ctx = ensureContext(ctx)

	s.mu.Lock()
	cfg := s.config
	baseURL := cfg.baseURL

	if cfg.useEnvBaseURL {
		baseURL = sanitizeBaseURLFromEnv()
	}

	strictHandler := s.buildStrictHandler(cfg)

	routerHandler := HandlerWithOptions(strictHandler, StdHTTPServerOptions{
		BaseURL:          baseURL,
		BaseRouter:       cfg.router,
		ErrorHandlerFunc: cfg.stdErrorHandler,
	})

	handler := http.Handler(routerHandler)
	for i := len(cfg.stdMiddlewares) - 1; i >= 0; i-- {
		if middleware := cfg.stdMiddlewares[i]; middleware != nil {
			handler = middleware(handler)
		}
	}

	// Apply CORS middleware as the outermost layer (runs first)
	handler = corsMiddleware(cfg.allowedOrigins, handler, routerHandler)

	server := &http.Server{
		Addr:              cfg.address,
		Handler:           handler,
		ReadTimeout:       cfg.readTimeout,
		ReadHeaderTimeout: cfg.readHeaderTimeout,
		WriteTimeout:      cfg.writeTimeout,
		IdleTimeout:       cfg.idleTimeout,
	}

	s.server = server
	s.activeBaseURL = baseURL
	s.listener = nil
	s.running = false
	s.mu.Unlock()

	runCtx, cancel := context.WithCancel(ctx)
	return runCtx, cancel, nil
}

func (s *NetHTTP) run(ctx context.Context, markStarted func()) error {
	cfg := s.config
	listener, err := cfg.listenerFactory(cfg.network, cfg.address)

	if err != nil {
		s.logError("failed to listen", err, "network", cfg.network, "address", cfg.address)
		return err
	}

	s.mu.Lock()
	s.listener = listener
	server := s.server
	s.mu.Unlock()

	if server == nil {
		_ = listener.Close()
		s.mu.Lock()
		s.listener = nil
		s.mu.Unlock()
		s.logError("server not configured", errors.New("http server is nil"))
		return errors.New("server not configured")
	}

	// Optional TLS: when MEMQL_HTTP_TLS_CERT_FILE/_KEY_FILE are set
	// (e.g. on the identity node so /node/bootstrap + JWKS are served
	// over https), serve TLS on the same listener. Unset == plaintext
	// (the legacy default, fine behind a TLS-terminating proxy / LB).
	certFile, keyFile, tlsEnabled, tlsErr := httptls.ServerCertFiles()
	if tlsErr != nil {
		_ = listener.Close()
		s.mu.Lock()
		s.listener = nil
		s.mu.Unlock()
		s.logError("http server tls misconfigured", tlsErr)
		return tlsErr
	}

	s.logInfo("http server listening", "network", cfg.network, "address", listener.Addr().String(), "base_url", s.activeBaseURL, "tls", tlsEnabled)
	markStarted()

	errCh := make(chan error, 1)
	go func() {
		if tlsEnabled {
			errCh <- server.ServeTLS(listener, certFile, keyFile)
		} else {
			errCh <- server.Serve(listener)
		}
	}()

	var serveErr error

	select {
	case <-ctx.Done():
		s.gracefulShutdown(ctx)
		serveErr = <-errCh
	case serveErr = <-errCh:
	}

	if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
		s.logError("http server stopped with error", serveErr)
		return serveErr
	}

	if serveErr == nil {
		s.logInfo("http server stopped")
	}

	return nil
}

func (s *NetHTTP) gracefulShutdown(ctx context.Context) {
	ctx = ensureContext(ctx)

	s.mu.Lock()
	server := s.server
	timeout := s.config.shutdownTimeout
	s.mu.Unlock()

	if server == nil {
		return
	}

	shutdownCtx := ctx

	if _, hasDeadline := ctx.Deadline(); !hasDeadline && timeout > 0 {
		var cancel context.CancelFunc
		shutdownCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	if err := server.Shutdown(shutdownCtx); err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, http.ErrServerClosed) {
		s.logError("graceful shutdown failed", err)
	} else {
		s.logInfo("graceful shutdown complete")
	}
}

func (s *NetHTTP) reset() {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.listener != nil {
		_ = s.listener.Close()
	}

	s.listener = nil
	s.server = nil
	s.running = false
}

func (s *NetHTTP) buildStrictHandler(cfg *config) ServerInterface {
	middlewares := append([]StrictMiddlewareFunc(nil), cfg.strictMiddlewares...)

	if cfg.strictReqErrHandler != nil || cfg.strictResErrHandler != nil {
		options := StrictHTTPServerOptions{
			RequestErrorHandlerFunc:  cfg.strictReqErrHandler,
			ResponseErrorHandlerFunc: cfg.strictResErrHandler,
		}

		if options.RequestErrorHandlerFunc == nil {
			options.RequestErrorHandlerFunc = defaultStrictRequestErrorHandler
		}

		if options.ResponseErrorHandlerFunc == nil {
			options.ResponseErrorHandlerFunc = defaultStrictResponseErrorHandler
		}

		return NewStrictHandlerWithOptions(cfg.strictServer, middlewares, options)
	}

	return NewStrictHandler(cfg.strictServer, middlewares)
}

func (s *NetHTTP) Addr() string {
	s.mu.Lock()
	defer s.mu.Unlock()

	if s.listener != nil {
		return s.listener.Addr().String()
	}

	if s.server != nil && strings.TrimSpace(s.server.Addr) != "" {
		return s.server.Addr
	}

	if s.config != nil {
		return s.config.address
	}

	return ""
}

func defaultStrictRequestErrorHandler(w http.ResponseWriter, r *http.Request, err error) {
	WriteSafeError(w, r, nil, http.StatusBadRequest, "bad_request", "invalid request", err)
}

func defaultStrictResponseErrorHandler(w http.ResponseWriter, r *http.Request, err error) {
	WriteSafeError(w, r, nil, http.StatusInternalServerError, "internal", "internal server error", err)
}

func ensureContext(ctx context.Context) context.Context {
	if ctx != nil {
		return ctx
	}
	return context.Background()
}

func (s *NetHTTP) logInfo(msg string, args ...any) {
	if s == nil || s.logger == nil {
		return
	}
	s.logger.Info(msg, args...)
}

func (s *NetHTTP) logWarn(msg string, args ...any) {
	if s == nil || s.logger == nil {
		return
	}
	s.logger.Warn(msg, args...)
}

func (s *NetHTTP) logError(msg string, err error, args ...any) {
	if s == nil || s.logger == nil || err == nil {
		return
	}
	args = append(args, "error", err)
	s.logger.Error(msg, args...)
}

const (
	defaultPublicPath   = "/"
	serverPublicPathEnv = "MEMQL_SERVER_PUBLIC_PATH"
)

func sanitizeBaseURLFromEnv() string {
	raw := strings.TrimSpace(os.Getenv(serverPublicPathEnv))
	if raw == "" {
		raw = defaultPublicPath
	}
	return normalizeBaseURL(raw)
}

func normalizeBaseURL(raw string) string {
	if !strings.HasPrefix(raw, "/") {
		raw = "/" + raw
	}

	cleanPath := path.Clean(raw)

	if cleanPath == "." {
		cleanPath = defaultPublicPath
	}

	if cleanPath == defaultPublicPath {
		return ""
	}

	return cleanPath
}

func HealthzPaths() []string {
	base := sanitizeBaseURLFromEnv()
	paths := []string{"/healthz"}

	if base != "" {
		healthPath := base + "/healthz"
		if healthPath != "/healthz" {
			paths = append(paths, healthPath)
		}
	}

	return paths
}

// ReadyzPaths returns the public path(s) for the schema-assertion readiness
// probe (#657), honoring MEMQL_SERVER_PUBLIC_PATH the same way HealthzPaths does.
func ReadyzPaths() []string {
	base := sanitizeBaseURLFromEnv()
	paths := []string{"/readyz"}

	if base != "" {
		readyPath := base + "/readyz"
		if readyPath != "/readyz" {
			paths = append(paths, readyPath)
		}
	}

	return paths
}

// LivezPaths returns the public path(s) for the pure process-liveness probe
// (#1117), honoring MEMQL_SERVER_PUBLIC_PATH the same way HealthzPaths does. The
// k8s livenessProbe targets /livez so a transient dependency/mesh blip never
// liveness-kills an otherwise-alive pod (readiness stays on /healthz).
func LivezPaths() []string {
	base := sanitizeBaseURLFromEnv()
	paths := []string{"/livez"}

	if base != "" {
		livePath := base + "/livez"
		if livePath != "/livez" {
			paths = append(paths, livePath)
		}
	}

	return paths
}

// AuthPaths returns paths for the identity-service auth endpoints
// proxied through this binary. They're listed as public so the
// verifier's HTTP middleware doesn't gate the unauthenticated
// landing/login redirect surface that some browsers still hit.
//
// Note: the identity service itself owns the canonical auth pages
// at the MEMQL_IDENTITY_BASE_URL. These entries are kept for backward
// compatibility and the dev-mode landing/logout shim in
// app/config.go.
func AuthPaths() []string {
	base := sanitizeBaseURLFromEnv()
	authEndpoints := []string{"/auth/login", "/auth/callback", "/auth/logout", "/auth/landing", "/auth/exchange"}
	paths := make([]string, 0, len(authEndpoints)*2)

	for _, endpoint := range authEndpoints {
		paths = append(paths, endpoint)
		if base != "" {
			basePath := base + endpoint
			if basePath != endpoint {
				paths = append(paths, basePath)
			}
		}
	}

	return paths
}

// JWKSPaths returns the public JWKS endpoint(s). The keyset MUST be
// fetchable WITHOUT auth: every node's verifier fetches it to validate
// tokens, and in cluster mode it does so over HTTP (e.g.
// http://identity:8085/.well-known/jwks.json) before it holds any token
// of its own. Gating this path deadlocks cross-node auth.
func JWKSPaths() []string {
	return withBasePath("/.well-known/jwks.json")
}

// IdentityDiscoveryPaths returns the identity service's public discovery
// documents. Both are mounted by identity's Service.RegisterRoutes and both
// MUST be reachable without auth to do their job: the memql-config document is
// what `memql cluster add <url>` reads to learn which gRPC endpoint and
// client_id to use, and the RFC 8414 metadata is how an OAuth client discovers
// the authorize/token/registration endpoints before it holds any credential.
// Neither carries user data.
//
// Declared here because #2939 is about the unauthenticated surface being
// DECLARED rather than incidental. These two were unauthenticated by
// deliberate design and named in no list at all -- and the handoff exemption
// in app/mux_registration_test.go justified itself by asserting identity's
// well-knowns were already in PublicPaths(), which was true of jwks.json and
// false of these. component/identity/wellknown_declared_test.go keeps the
// declaration in step with what identity actually mounts.
//
// Know what declaring them costs, because PublicPaths() is not only read by
// this package's boot check: verifier.shouldBypassAuth treats EVERY entry as a
// prefix regardless of trailing slash, so on every verifier-consuming node
// these entries also bypass auth for anything mounted BENEATH them --
// /.well-known/oauth-authorization-server/<issuer>, the RFC 8414
// issuer-suffixed form, being the realistic one. Nothing is mounted there
// today on any binary. Anything added there later inherits the bypass without
// a further decision, so it is a decision to make then, not an accident to
// discover.
func IdentityDiscoveryPaths() []string {
	return withBasePath(
		"/.well-known/memql-config.json",
		"/.well-known/oauth-authorization-server",
	)
}

// withBasePath returns each path as written, plus its base-prefixed spelling
// when MEMQL_SERVER_PUBLIC_PATH is configured and that spelling differs.
func withBasePath(paths ...string) []string {
	base := sanitizeBaseURLFromEnv()
	out := make([]string, 0, len(paths)*2)
	for _, p := range paths {
		out = append(out, p)
		if base == "" {
			continue
		}
		if prefixed := base + p; prefixed != p {
			out = append(out, prefixed)
		}
	}
	return out
}

// MetricsPaths returns the public Prometheus scrape endpoint(s). The
// /metrics endpoint carries no user data and is only reachable on the
// in-cluster pod network, so it is unauthenticated like the health
// probes -- a ServiceMonitor/Prometheus scrape can't present a bearer
// token. memql#1523.
//
// THE SECOND CLAUSE IS A LOAD-BEARING DEPLOYMENT FACT, and it is now checked
// rather than asserted (memql#3703). It used to end "(the public ingress routes
// specific paths only)", which was true while the front door's path list was
// hand-written and stopped being self-evident the moment that list became
// GENERATED from these declarations: the generator reads PublicPaths(), which
// appends this function, so the naive derivation would have published an
// unauthenticated Prometheus scrape at api.<domain> -- and being in PublicPaths()
// is what makes that serious, since the verifier bypasses these paths, so
// external reachability is the whole of the exposure.
//
// This declaration is therefore classified servedButNotExternallyRouted in
// cmd/frontdoorpaths, and TestWithheldPathsAreAbsentFromTheEmittedSet fails if
// /metrics ever appears in the emitted block. Wanting metrics externally
// reachable is a decision to make there, and it needs authentication first.
func MetricsPaths() []string {
	base := sanitizeBaseURLFromEnv()
	metricsPath := "/metrics"
	paths := []string{metricsPath}
	if base != "" {
		p := base + metricsPath
		if p != metricsPath {
			paths = append(paths, p)
		}
	}
	return paths
}

func PublicPaths() []string {
	paths := HealthzPaths()
	paths = append(paths, ReadyzPaths()...)  // schema-assertion readiness probe (#657)
	paths = append(paths, LivezPaths()...)   // pure process-liveness probe (#1117)
	paths = append(paths, MetricsPaths()...) // prometheus scrape (#1523)
	paths = append(paths, JWKSPaths()...)    // public keyset (cross-node verifier fetch)
	// identity's public discovery documents (cockpit authorize + RFC 8414)
	paths = append(paths, IdentityDiscoveryPaths()...)
	paths = append(paths, AuthPaths()...) // identity-service auth endpoints
	// The two Polyphon Bridge Agent endpoints that used to be appended here
	// were removed in memql#3531 -- see the removal note below PolyphonStatusPaths.
	// AI HTTP endpoints (service-to-service, e.g., frontend -> MemQL)
	paths = append(paths, AIHTTPPaths()...)
	// Concept metadata endpoint (public, no auth required)
	paths = append(paths, ConceptAPIPaths()...)
	// The edge node's site-serving mount (memql#3710) -- "/", and ONLY on the
	// edge binary (EdgePaths' return value is build-tag-scoped; see its doc
	// comment for why an unconditional entry here would be unsafe).
	paths = append(paths, EdgePaths()...)
	return paths
}

// MemqlWebsocketPaths returns all valid websocket endpoints for the WebSocket bridge.
func MemqlWebsocketPaths() []string {
	base := sanitizeBaseURLFromEnv()
	wsPath := "/memql/ws"
	paths := []string{wsPath}
	if base != "" {
		p := base + wsPath
		if p != wsPath {
			paths = append(paths, p)
		}
	}
	return paths
}

// pathsWithBase is a helper that returns paths with optional MEMQL_SERVER_PUBLIC_PATH prefix.
func pathsWithBase(path string) []string {
	base := sanitizeBaseURLFromEnv()
	paths := []string{path}
	if base != "" {
		p := base + path
		if p != path {
			paths = append(paths, p)
		}
	}
	return paths
}

// PolyphonUtterancePaths and PolyphonPreloadPaths used to live here, returning
// /polyphon/utterance and /polyphon/preload. Both were removed in memql#3531.
//
// They were declared in PublicPaths(), the strongest of the three surface lists,
// so they bypassed the identity verifier -- and the utterance handler executed a
// graph insert under a system actor from caller-supplied partitionId /
// participantId / text. The bypass was justified in the handler by the Bridge
// Agent being "a trusted service running in the same Docker network": the Bridge
// Agent was retired, and the Compose network with it (memql#2068 / #2088), which
// left an unauthenticated write on the externally-routed bff serving nobody.
//
// Do not reintroduce them. Polyphon utterance insertion is PolyphonUtteranceMsg
// on MemqlService.Stream, which is authenticated and is where the gRPC-first
// policy puts a service-to-service call. /polyphon/room-token and
// /polyphon/status are unaffected and stay authenticated.

// AIHTTPPaths used to return the legacy /si/* HTTP endpoints. All of
// them have been retired in favour of MemqlService.Stream with
// AiChatMsg / AiSpeechMsg / AiTranscribeMsg / AiSuggestMsg. The
// function stays as an empty stub so callers that walked the list
// compile without fanning out to every call site; the auth middleware
// just gets an empty list now.
func AIHTTPPaths() []string {
	return nil
}

// EdgePaths returns the edge node's site-serving mount (memql#3710) -- "/"
// on the edge binary, nothing on every other binary. Unlike every other
// function in this file, the value is not computed here: it is
// edgeRootPaths, a package var selected per build tag by
// edge_paths_edge.go / edge_paths_default.go. EdgePaths itself stays an
// ordinary, unconditionally-compiled function (never build-tagged) so it
// remains visible to a source scan over this package -- only its RETURN
// VALUE is tag-scoped, not its declaration.
//
// Unlike every other function in this file, this is NOT composed with
// pathsWithBase: the edge resolves a request by HOSTNAME, not by a shared
// MEMQL_SERVER_PUBLIC_PATH prefix -- every hosted site owns the WHOLE path space
// under its own hostname, so app/transport_edge.go registers the literal
// pattern "/" (a.handleRoute("/", handler)) regardless of any configured
// base path, and the declaration below has to name that exact pattern to be
// found.
//
// # Why the contribution is scoped to the edge binary, not unconditional
//
// PublicPaths() has TWO consumers with DIFFERENT matching rules over the
// same list, and that asymmetry is the whole reason this needed scoping
// rather than a plain unconditional "/" entry:
//
//   - The boot check, AssertUnauthenticatedSurfaceDeclared ->
//     surfaceDeclaredBy (unauthenticated_surface.go). This one is safe: it
//     deliberately refuses to treat "/" as a PREFIX declaration (that would
//     bless every route on every node from one entry and pass vacuously),
//     but an EXACT "/" route still matches an EXACT "/" declaration --
//     TestSurfaceDeclaredByRefusesRootAsPrefix pins both halves. It also
//     only ever runs on a binary with NO verifier installed, so today that
//     is the edge alone.
//   - component/identity/verifier/middleware.go's shouldBypassAuth, which
//     EVERY verifier-consuming node's HTTP auth middleware consults on
//     EVERY request. Its exact-match branch --
//     `if _, ok := publicPaths[path]; ok { return true }` -- runs BEFORE
//     the prefix loop and has NO "/" guard at all; the `allowed == "/"`
//     skip lives only in the prefix loop below it, and guards only
//     PREFIX-blessing, not this exact-match branch. So an unconditional "/"
//     in PublicPaths() would make a request to exactly "/" bypass
//     authentication on the bff, identity, utcp, cognition -- every
//     verifier-consuming node -- not just the edge.
//
// Today that second effect would be latent rather than live: nothing
// besides the edge registers "/" (app/transport_edge.go:75 is the only
// handleRoute("/") in the repo), so an exempted request just reaches a mux
// with no handler and 404s. But it is exactly the failure shape
// IdentityDiscoveryPaths' own comment warns about elsewhere in this file:
// a later root handler on ANY other node type would inherit the bypass with
// no decision made and nothing to flag it, because the boot check that
// would have caught an undeclared route does not run at all on a node that
// has a verifier. Scoping the contribution to the edge binary keeps that
// decision from being made by accident.
func EdgePaths() []string {
	return append([]string(nil), edgeRootPaths...)
}

// InboundWebhookPaths returns the path prefix the inbound-delivery receiver
// mounts under (POST /inbound/{source}, memql#2957).
//
// HTTP rather than gRPC because the caller is a third party that dials US --
// Shopify, Amazon SP-API, a POS -- so the endpoint-protocol policy's
// external-requirement exception applies exactly as it does to the OAuth
// callbacks.
//
// Declared in HandlerAuthorizedPaths(), NOT PublicPaths(): the receiver
// authorizes every request itself against a deny-by-default source allowlist
// plus a per-source HMAC check, and refuses with 404/401 when either is
// missing. Listing it in PublicPaths() would bypass the verifier for
// /inbound/* on every verifier-consuming node -- unnecessary (the handler
// wants no MemQL identity) and strictly worse, since the prefix would then
// bless anything mounted beneath it later.
func InboundWebhookPaths() []string {
	return pathsWithBase("/inbound/")
}

// UnsubscribePaths declares the RFC 8058 one-click unsubscribe endpoint
// (memql#3348), mounted on the bff.
//
// EXACT, not a prefix. The route takes its token from a query parameter,
// so nothing legitimate is ever mounted beneath it, and a prefix here
// would bless a future `/unsubscribe/<anything>` nobody reviewed.
//
// Why the endpoint is HTTP at all: it is the same exception the inbound
// webhook is. The caller is the RECIPIENT'S MAIL CLIENT -- Gmail,
// Outlook, Yahoo -- which reads the `List-Unsubscribe` header and POSTs
// `List-Unsubscribe=One-Click` to the URI it finds there. There is no
// gRPC form of that conversation, and without it there is no one-click
// unsubscribe, which the same providers now require of bulk senders.
func UnsubscribePaths() []string {
	return pathsWithBase("/unsubscribe")
}

// TrackingPaths declares the campaign open- and click-tracking endpoints
// (GET /t/o/{token} and GET /t/c/{token}, memql#4823), mounted on the bff.
//
// Why the endpoints are HTTP at all: the same exception UnsubscribePaths is,
// and the owner approved these two by name as documented exceptions in the
// program design record (2026-09-01-email-campaigns-program-design.md, P3).
// The caller is the RECIPIENT'S MAIL CLIENT fetching an image out of a
// message body, or their BROWSER following a link in one. Neither will ever
// speak gRPC to us: an <img src> is a GET or it is not a pixel, and a
// rewritten href is a URL or it is not a link. There is no gRPC form of that
// conversation, exactly as there is none for /unsubscribe.
//
// PREFIXES, not UnsubscribePaths' exact form, and the token is what decides
// it. /unsubscribe carries its token in a QUERY parameter, so nothing
// legitimate is ever mounted beneath it and an open prefix there would bless
// a future /unsubscribe/<anything> nobody reviewed. These two carry the token
// as a PATH SEGMENT -- the mail client fetches /t/o/<token> -- so the mount
// has to be the prefix and the handler parses the token out of the full path
// itself, the same shape SpaceAttachmentPaths and SitesBundlePaths already
// take for the same reason.
//
// THE TOKEN MUST BE A SINGLE PATH SEGMENT, and that is a constraint on the
// token's ENCODING rather than a property of this declaration. The
// self-authenticated exemption these routes rely on is bounded to exactly one
// further segment under the mount (verifier.isSelfAuthenticated), and Go's
// mux splits on "/" as well -- so a token containing a slash is not merely
// mis-parsed, it is not exempted, and the mail client's unauthenticated GET
// is 401'd before the handler ever runs. Standard base64 emits "/"; base64url
// and the dot-delimited shape the unsubscribe token already uses
// (u2.<keyId>....<tag>) do not. Nothing here can check that, which is why it
// is written down here.
//
// Two entries from one declaration rather than two functions, because they
// are one decision: both are minted by the same key ring under one context
// string, both are mounted by the same handler, and a reviewer asking "what
// does tracking expose" should get one answer.
//
// The literals must agree with campaigns.TrackingOpenPath and
// campaigns.TrackingClickPath, which is what the renderer builds the URLs in
// the message body from -- the same coupling UnsubscribePaths already has
// with campaigns.UnsubscribePath, kept the same way (a literal here, not an
// import) because component/server has no other reason to depend on
// component/campaigns. If the two ever disagree the front door routes a path
// no mail client fetches and the pixel 404s with nothing anywhere saying so.
func TrackingPaths() []string {
	return append(pathsWithBase("/t/o/"), pathsWithBase("/t/c/")...)
}

// EmailLinkPaths declares the owner-approved HTTP exceptions recorded on
// 2026-10-11 in the email-layouts-automations design, section 4.4. The caller is
// a recipient's browser following an email link and cannot speak gRPC. GET
// renders; POST acts, because mail scanners prefetch GETs. These are exact
// paths: the sealed capability is in the query. The literals must agree with
// campaigns.ConfirmPath, PreferencesPath and ViewPath.
func EmailLinkPaths() []string {
	paths := append(pathsWithBase("/email/confirm"), pathsWithBase("/email/preferences")...)
	return append(paths, pathsWithBase("/email/view")...)
}

// SitesBundlePaths returns the path prefix the atomic bundle-publish
// endpoint mounts under (POST /sites/{id}/bundles, memql#3713), served by
// SiteBundleHandler on the bff.
//
// A PREFIX, matching SpaceAttachmentPaths' shape rather than
// UnsubscribePaths' exact form: the id is a path segment, not a query
// parameter, so the handler parses it out of the full path itself
// (parseSiteBundlePublishPath, site_bundle_handler.go) the same way
// AttachmentHandler parses {partitionId} out of the /spaces/ prefix.
//
// HTTP rather than gRPC for the reasoning CLAUDE.md's endpoint-protocol
// exception table records for this route: a CI job hands over an arbitrary,
// variable-shaped tree of files, which is exactly the shape multipart
// form-data exists to carry and a fixed protobuf schema does not -- the
// same reasoning already recorded for SpaceAttachmentPaths.
//
// Declared in HandlerAuthorizedPaths(), NOT PublicPaths(): SiteBundleHandler
// verifies a class="service_account" credential itself before doing
// anything else, so admitting every bearer here (what PublicPaths()
// membership would do on every verifier-consuming node) would be strictly
// weaker than what the handler already enforces.
func SitesBundlePaths() []string {
	return pathsWithBase("/sites/")
}

// ShopperSurfacePaths declares the routes a pack's SHOPPER SURFACE mounts
// under on the bff (epic memql#5532, issue memql#5551): POST /forms/ for
// every form a loaded pack declares, GET /reads/ for every read. A hosted
// site reaches them on its OWN origin at /_memql/forms/ and /_memql/reads/,
// which the edge strips the marker from -- the same mapping "/artifacts"
// already takes, and for the same reason: these are the bff's own roots,
// not part of the "/memql" multiplexed API. Nothing about them speaks gRPC.
//
// PREFIXES, not exact paths, because the pack and the route are path
// segments the handler parses out -- SitesBundlePaths' shape, for
// SitesBundlePaths' reason.
//
// WHY HTTP AT ALL. A plain HTML form post is a form post or it is not one.
// The first product's wholesale form is method="post" so a federal tax
// identifier never reaches a query string, a browser history entry or an
// access log, and its own comment forbids downgrading it to a JS submit
// handler because the served policy is script-src 'self'. There is no gRPC
// form of that conversation, exactly as there is none for /unsubscribe or a
// tracking pixel: the other party dictates the wire, and here the other
// party is a browser with no JavaScript and no MemQL identity at all. The
// owner approved it by name (epic memql#5532, issue memql#5551).
//
// IN HandlerAuthorizedPaths(), NOT PublicPaths(), and the distinction is
// the real one that list draws: the handler authorizes every request itself
// and FAILS CLOSED WITH NO CREDENTIALS. A request carrying no edge stamp --
// the shape a direct caller sends -- reaches no read and no write. Listing
// it in PublicPaths() would make the verifier step aside for /forms/* on
// every verifier-consuming node, which buys nothing the handler does not
// already do and blesses anything mounted beneath the prefix later.
//
// AND CLASSIFIED servedButNotExternallyRouted in cmd/frontdoorpaths: the
// bff serves these, and no front-door rule may exist for them, because the
// edge is the only intended caller and a rule would publish an
// unauthenticated write endpoint at api.<domain>. That is the inverted
// pricing the generator's own package comment describes.
func ShopperSurfacePaths() []string {
	return append(pathsWithBase(memql.ShopperFormPathPrefix),
		pathsWithBase(memql.ShopperReadPathPrefix)...)
}

// AccessSurfacePaths declares the base a deployable's ACCESS SURFACE mounts under
// on the bff (design record 2026-10-29-deployable-access-codes, section 6): POST
// /access/unlock, GET /access/session, POST /access/leave, POST /access/call and POST
// /access/guest (design record 2026-11-08-deployable-guest-access, section 6). A
// hosted site reaches them on its OWN origin under /_memql/access, which the edge
// maps to these, as it does for the shopper surface above. Nothing about them
// speaks gRPC, and nothing else in the tree mounts /access/.
//
// A PREFIX, because that is the mount: GET and POST on one base, with the handler
// answering 404 for everything that is not one of its five pairs, so "there is
// nothing here" has one answer rather than a 405 a prober can tell apart. What the
// verifier steps aside for is narrower, and is AccessSelfAuthenticatedPaths.
//
// WHY HTTP AT ALL. Owner-approved exception, 2026-10-29, and for the guest route
// 2026-11-08. A visitor's browser has no MemQL identity to open a stream with, and only
// an HTTP response can set an HttpOnly cookie, so the other party dictates the wire.
//
// IN HandlerAuthorizedPaths(), NOT PublicPaths(), for ShopperSurfacePaths' reason:
// the handler authorizes every request itself and FAILS CLOSED WITH NO CREDENTIALS. A
// request carrying no edge stamp reaches no read and no write.
//
// AND CLASSIFIED servedButNotExternallyRouted in cmd/frontdoorpaths: the edge is the
// only intended caller, and a front-door rule would publish an unauthenticated route
// at api.<domain> with none of the edge's caps and rate limits in front of it.
func AccessSurfacePaths() []string {
	return pathsWithBase(memql.AccessSurfacePathPrefix)
}

// CallsSurfacePaths declares the base a deployable's CALLS SURFACE mounts under on the bff:
// POST /calls/unlock, GET /calls/session, POST /calls/start, POST /calls/schedule, POST
// /calls/reschedule, POST /calls/cancel, POST /calls/join, GET /calls/queue, POST /calls/host
// and POST /calls/leave, served by the calls handler (calls_handler.go). A hosted site
// reaches them on its OWN origin under /_memql/calls, which the edge maps to these, as it
// does for the access surface above. Nothing else in the tree mounts /calls/.
//
// A PREFIX, because that is the mount: GET and POST on one base, with the handler answering
// 404 for everything that is not one of its ten pairs, so "there is nothing here" has one
// answer rather than a 405 a prober can tell apart. What the verifier steps aside for is
// narrower, and is CallsSelfAuthenticatedPaths.
//
// WHY HTTP AT ALL. Owner-approved exception, 2026-11-17. A person joining a call has no
// MemQL identity to open a stream with, and only an HTTP response can set an HttpOnly
// cookie, so the other party dictates the wire.
//
// IN HandlerAuthorizedPaths(), NOT PublicPaths(), for ShopperSurfacePaths' reason: the
// handler authorizes every request itself and FAILS CLOSED WITH NO CREDENTIALS. A request
// carrying no edge stamp reaches no read and no write.
//
// AND CLASSIFIED servedButNotExternallyRouted in cmd/frontdoorpaths: the edge is the only
// intended caller, and a front-door rule would publish at api.<domain> the routes that trade
// a key for a session and seat a person in a call, with none of the switch, caps and rate
// limits the edge puts in front of them.
func CallsSurfacePaths() []string {
	return pathsWithBase(memql.CallsSurfacePathPrefix)
}

// ArtifactPaths returns the paths the Library's two byte-bearing routes mount
// under (memql#4341): POST /artifacts and GET /artifacts/{id}/content, served
// by ArtifactHandler on the bff.
//
// HTTP rather than gRPC for the reasoning CLAUDE.md's endpoint-protocol
// exception table now records for this pair, and the owner approved them
// explicitly in the epic's design record (D1): the upload is multipart, which
// is the same "an arbitrary file, not a fixed protobuf schema" argument
// already recorded for SpaceAttachmentPaths and SitesBundlePaths, and the
// download is the export side of the same bytes.
//
// AUTHENTICATED, so it appears in NONE of PublicPaths(),
// HandlerAuthorizedPaths() or SelfAuthenticatedPaths(). That is not an
// omission: both routes require a bearer that resolves to a user, and per-row
// authorization decides every read. It is also exactly the class
// cmd/frontdoorpaths exists to catch -- an authenticated route is in no
// aggregate, which is how /spaces/ came to be served by the bff and routed by
// nothing -- so the classification lives there, in includedPathFuncs.
//
// TWO SPELLINGS, and the bare one is load-bearing. The upload's own path has
// NO trailing slash, and a Prefix rule of "/artifacts/" is not guaranteed to
// match a request for "/artifacts": the k8s Ingress spec says a trailing slash
// is ignored, but traefik -- which fronts the LOCAL overlay -- compiles
// pathType: Prefix into PathPrefix(`/artifacts/`), which does not. A path the
// front door does not route is not a 404; it falls through to the "/" h2c
// catch-all and fails with a protocol error naming nothing. Emitting both
// costs one redundant Ingress rule on nginx and buys the upload route on
// traefik.
//
// The bare form is also why the mux registration cannot rely on ServeMux's
// subtree redirect: "/artifacts/" alone would answer POST /artifacts with a
// 301, and a 301 on a POST loses the body.
//
// No collision with the portal's own /artifacts page: that is a client-side
// route on portal.<domain>, served by the edge, and this block is on the
// api.<domain> Ingress.
func ArtifactPaths() []string {
	return append(pathsWithBase("/artifacts"), pathsWithBase("/artifacts/")...)
}

// AccountExportPaths returns the path GET /accounts/exports/{id}/content mounts
// under, served by AccountExportHandler on the bff (account export design,
// section G; owner-approved HTTP exception 2026-11-12). HTTP because a finished
// export is one file a browser must save as it arrives, larger than any stream
// message carries.
//
// AUTHENTICATED, so it is in none of the three aggregates, and the front door
// routes it through cmd/frontdoorpaths' includedPathFuncs, as ArtifactPaths.
// It is meant to be externally reachable: the handler admits only a person's
// own session holding `execute app:accounts/export` and answers 404 to
// everything else.
//
// One spelling, the subtree: the only route under it is GET, so there is no
// bare collection path to lose to a ServeMux redirect.
func AccountExportPaths() []string {
	return pathsWithBase("/accounts/exports/")
}

func normalizeOrigins(origins []string) []string {
	if len(origins) == 0 {
		return []string{"*"}
	}

	var (
		normalized []string
		seen       = make(map[string]struct{}, len(origins))
		allowAll   bool
	)

	for _, origin := range origins {
		trimmed := strings.TrimSpace(origin)
		if trimmed == "" {
			continue
		}
		if trimmed == "*" {
			allowAll = true
			break
		}
		key := strings.ToLower(trimmed)
		if _, ok := seen[key]; ok {
			continue
		}
		seen[key] = struct{}{}
		normalized = append(normalized, trimmed)
	}

	if allowAll {
		return []string{"*"}
	}

	if len(normalized) == 0 {
		return []string{"*"}
	}

	return normalized
}

// corsMiddleware returns an HTTP middleware that handles CORS preflight requests
// and adds appropriate CORS headers to all responses.
func corsMiddleware(allowedOrigins []string, next http.Handler, router http.Handler) http.Handler {
	// Build a set of allowed origins for O(1) lookup
	allowAll := false
	originSet := make(map[string]struct{}, len(allowedOrigins))
	for _, origin := range allowedOrigins {
		if origin == "*" {
			allowAll = true
			break
		}
		originSet[strings.ToLower(origin)] = struct{}{}
	}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// A method-specific OPTIONS registration owns this route's CORS
		// policy. Let it handle preflights and actual responses alike: the
		// generic defaults must neither swallow its allowed headers nor add
		// credentials/origins that its narrower policy refused.
		if routes, ok := router.(interface {
			Handler(*http.Request) (http.Handler, string)
		}); ok {
			preflight := r.Clone(r.Context())
			preflight.Method = http.MethodOptions
			_, pattern := routes.Handler(preflight)
			if strings.HasPrefix(pattern, http.MethodOptions+" ") {
				next.ServeHTTP(w, r)
				return
			}
		}

		origin := r.Header.Get("Origin")
		// Editor file traffic carries an explicit bearer. Never grant these
		// public editor hosts cookie access to the rest of the HTTP surface.
		if auth.IsWebEditorOrigin(origin) && (r.URL.Path == "/artifacts" || strings.HasPrefix(r.URL.Path, "/artifacts/")) {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Add("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, OPTIONS")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
			w.Header().Set("Access-Control-Max-Age", "600")
			r = r.Clone(r.Context())
			r.Header.Del("Cookie")
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}
			next.ServeHTTP(w, r)
			return
		}

		// Determine if origin is allowed
		var allowedOrigin string
		if origin != "" {
			if allowAll {
				allowedOrigin = origin
			} else if _, ok := originSet[strings.ToLower(origin)]; ok {
				allowedOrigin = origin
			}
		}

		// Set CORS headers if origin is allowed.
		//
		// Credentials posture: `Access-Control-Allow-Credentials: true`
		// is ONLY emitted when the allow-list is explicit (not `*`).
		// The CORS spec forbids credentials + wildcard; browsers
		// silently reject the response. Worse, when we echoed the
		// caller's Origin alongside `Credentials: true`, the response
		// was effectively "any origin may read credentialed
		// responses" -- a credentialed-XHR exfiltration surface.
		// Dev environments that need credentialed requests must
		// configure an explicit allow-list; the legacy wildcard
		// fallback degrades to a credential-less posture instead.
		if allowedOrigin != "" {
			w.Header().Set("Access-Control-Allow-Origin", allowedOrigin)
			if !allowAll {
				w.Header().Set("Access-Control-Allow-Credentials", "true")
			}
			w.Header().Set("Vary", "Origin")
		}

		// Handle preflight OPTIONS request
		if r.Method == http.MethodOptions {
			if allowedOrigin != "" {
				w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, PATCH, DELETE, OPTIONS")
				w.Header().Set("Access-Control-Allow-Headers", "Accept, Authorization, Content-Type, X-Requested-With")
				w.Header().Set("Access-Control-Max-Age", "86400") // 24 hours
			}
			w.WriteHeader(http.StatusNoContent)
			return
		}

		next.ServeHTTP(w, r)
	})
}

// AzureEmailFeedbackPaths is the approved provider HTTP exception (#6037).
// The handler authenticates Event Grid and correlates its original send receipt.
func AzureEmailFeedbackPaths() []string { return pathsWithBase("/email/events/azure") }
