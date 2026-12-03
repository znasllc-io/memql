package app

import (
	"context"
	"errors"
	"net/http"
	"os"

	"github.com/znasllc-io/memql/component/config"
	"github.com/znasllc-io/memql/component/envregistry"
	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/verifier"
	"github.com/znasllc-io/memql/component/metrics"
	"github.com/znasllc-io/memql/component/server"
)

// configAndAuth loads service configuration, initializes the per-node
// identity-verifier (JWKS-fetched JWT validator), sets up the base
// HTTP mux, and configures auth middleware.
//
// On verifier-consuming nodes (bff, voice, cognition, agent, planner,
// default -- everything where verifierRequired=true), IDENTITY_VERIFIER_
// BASE_URL is required. Every gRPC call carries an identity-issued
// JWT that the per-node verifier validates against the identity
// service's JWKS feed. Out-of-band operator tooling
// (`go run ./scripts/secrets seed` etc.) authenticates via the operator
// credential -- see operator_stream_interceptor.go.
//
// On the identity binary (verifierRequired=false), configAndAuth
// skips the verifier wiring entirely. Identity IS the JWKS
// authority -- it does not verify against itself; its own auth path
// is HTTP-based (magic-link / OAuth / admin session) and the gRPC
// surface is consumed only by operator tooling.
func (a *App) configAndAuth() {
	_, err := a.overrides.LoadServiceEnvOpt()
	if err != nil {
		a.fatal("failed to load service environment options", "error", err)
	}

	// Fail-fast required-var validation (#2108). Each node validates only
	// the vars its own MEMQL_NODE_TYPE requires (the multi-node default:
	// a voice pod must fail if the LiveKit vars are missing; a bff pod
	// must not). This runs FIRST so a misconfigured node exits with one
	// clear, actionable error instead of panicking deep in init. The
	// .env override, legacy-alias bridge, and domain derivations have
	// already been applied to the process environment by main.go, so os.LookupEnv is the source
	// of truth here. The verifier's MEMQL_IDENTITY_VERIFIER_BASE_URL check
	// below is a separate, node-shape-specific gate and complements this.
	a.validateRequiredEnv()

	// Note: the engine's partition defaults to "default" via
	// MemQLEngine.Partition() and PartitionFromContext returns "" for
	// missing values, so no per-deployment env var is needed. Per-
	// request partition selection lives exclusively on the gRPC
	// envelope (MemqlClientMessage.partition).

	a.mux = http.NewServeMux()
	a.httpArgs = make([]server.ServerArg, 0, 2)
	a.httpArgs = append(a.httpArgs, server.WithBaseRouter(a.mux))
	// Prometheus scrape endpoint. Mounted on every node type (auth
	// rejects + JWKS keyset metrics live here, memql#1523). Public via
	// server.MetricsPaths(), so the verifier HTTP middleware below does
	// not gate it -- an in-cluster scrape can't present a bearer token.
	for _, p := range server.MetricsPaths() {
		a.handleRoute("GET "+p, metrics.Handler())
	}
	a.middlewares = make([]server.MiddlewareFunc, 0, 4)
	// Panic recovery is the outermost layer of the HTTP chain. A panic
	// in any downstream middleware or handler is caught here, logged
	// with stack + error id, and surfaced to the client as a 500
	// envelope -- never the raw panic value (which can include
	// sensitive locals from closures). Must be the first middleware
	// because the chain is composed back-to-front: middlewares[0]
	// wraps everything that follows.
	a.middlewares = append(a.middlewares, server.PanicRecoveryMiddleware(a.Logger))
	// Security headers (X-Frame-Options, X-Content-Type-Options,
	// Referrer-Policy, Permissions-Policy, HSTS-on-TLS) on every
	// HTTP response, not just the identity web UI. The identity web
	// stack still mounts its own CSP + frame-ancestors policy on
	// HTML routes; this middleware adds the API-safe headers
	// uniformly.
	a.middlewares = append(a.middlewares, server.SecurityHeadersMiddleware)

	if !verifierRequired {
		// Identity binary path: no per-node verifier, because identity is
		// the JWKS authority and must not verify against itself. Setting
		// MEMQL_IDENTITY_VERIFIER_BASE_URL on the identity binary is a
		// no-op -- short-circuit before the verifier-construction
		// path so identity does not try to fetch its own JWKS.
		//
		// Returning here means NO HTTP auth middleware is installed, so
		// server.PublicPaths() is never consulted on this binary and every
		// route HandlerWithOptions registers is reachable unauthenticated.
		//
		// This comment used to say identity "authenticates HTTP requests via
		// its own magic-link / OAuth / admin-session middleware (wired in
		// transportIdentity)". That is true of identity's OWN routes and false
		// as a statement about the binary's HTTP surface: transportIdentity
		// calls svc.RegisterRoutes(a.mux) and wraps nothing. A reader checking
		// whether identity was authenticated found a comment saying yes, in a
		// function that does not do it -- which is how two automations routes
		// went unauthenticated unnoticed (#2937, #2908).
		//
		// That surface is now declared rather than incidental: createHTTPServer
		// asserts the OpenAPI contract plus everything app code mounts via
		// a.handleRoute is in PublicPaths() or HandlerAuthorizedPaths(), and
		// refuses to boot otherwise (#2939). Seven paths on identity with no base
		// path configured; nine when MEMQL_SERVER_PUBLIC_PATH adds prefixed spellings.
		//
		// That is NOT every route this binary serves, and the difference is
		// exactly what the next reader needs: routes handed to the mux through
		// one of the enumerated handoffs -- svc.RegisterRoutes named above,
		// server.RegisterConceptsEndpoint -- are not covered, nor are routes
		// mounted by middleware ahead of the mux. See memql#3004. Overstating
		// the coverage here would repeat, in the same spot, the mistake this
		// very comment was rewritten to correct.
		a.Logger.Info("identity binary: per-node verifier intentionally disabled (identity is the JWKS authority); no HTTP auth middleware -- unauthenticated surface asserted in createHTTPServer")
		return
	}

	// Master auth toggle (MEMQL_IDENTITY_ENABLED, default true). On a
	// verifier-consuming node an explicit false DISABLES authentication for
	// troubleshooting: skip the verifier entirely and let transportBase
	// install the local-dev no-auth admit path (every request is treated as
	// the cluster owner). Loud + metered by design -- this must NEVER be set
	// in staging/production. The verifier URL stays configured (so fail-fast
	// env validation still passes); the toggle, not a blanked URL, is the
	// off switch.
	//
	// This takes the SAME early return as the identity binary above, so it has
	// the same consequence: no HTTP auth middleware, PublicPaths() never
	// consulted, routes reachable unauthenticated. createHTTPServer's assertion
	// covers this path too (#2939), but over the CONTRACT routes only -- not the
	// helper-registered routes as on identity.
	//
	// The reason is NOT that the undeclared routes are safe here. They are not,
	// and it is worth being exact, because a comfortable half-truth at this
	// return is what #2939 is about:
	//
	//   - "everything is the cluster owner" is true of gRPC and not of HTTP --
	//     the local-dev admit path is a STREAM interceptor.
	//   - attachments and audio do 401 on the missing actor, but polyphon's
	//     room-token and status handlers check nothing at all, and the gateway
	//     middleware sits AHEAD of the mux and admits POST /memql/query as the
	//     synthetic cluster owner.
	//
	// So on this node the HTTP surface is simply unauthenticated. That is the
	// toggle's documented meaning, which is why it is loudly warned and must
	// never be set in staging or production.
	//
	// The scope is contract-only because a per-route "this is safe
	// unauthenticated" declaration asserts a property that is false here by
	// construction -- nothing is authenticated in this mode -- and demanding it
	// would fail-fast a posture whose whole purpose is to run without auth. The
	// contract check still runs as a floor. The identity binary gets the wider
	// scope because there the declarations mean something: that node serves an
	// unauthenticated HTTP surface in PRODUCTION.
	if !config.IdentityAuthEnabled() {
		a.authDisabled = true
		metrics.SetAuthEnabled(false)
		a.Logger.Warn("SECURITY: authentication DISABLED on this node (MEMQL_IDENTITY_ENABLED=false) -- running local-dev no-auth identity; EVERY request is treated as cluster owner with no credential. Troubleshooting only; never enable in staging/production.")
		return
	}
	metrics.SetAuthEnabled(true)

	verifierCfg, err := verifier.LoadConfigFromEnv()
	if err != nil {
		a.fatal("failed to load identity verifier configuration", "error", err)
	}
	if err := verifierCfg.Validate(); err != nil {
		a.fatal("invalid identity verifier configuration", "error", err)
	}
	if !verifierCfg.Enabled() {
		a.fatal("identity verifier not configured: set MEMQL_IDENTITY_VERIFIER_BASE_URL to the identity service base URL")
	}

	cache, err := verifier.NewJWKSCache(verifierCfg, a.Logger)
	if err != nil {
		a.fatal("failed to construct identity verifier JWKS cache", "error", err, "jwks_url", verifierCfg.EffectiveJWKSURL())
	}
	// Background refresh runs for the lifetime of the process.
	// Using context.Background here is intentional — the
	// goroutine is naturally bounded by process lifetime, and the
	// lower-level HTTP client carries its own per-request timeout.
	cache.Start(context.Background())

	// PAT verification on bff/voice/etc. is not wired today; the
	// identity service is the authority that holds the PAT store.
	// nil here means tokens with the mql_pat_ prefix are rejected
	// outright on these nodes — they only ever appear when a CLI
	// client hits the identity binary directly.
	v, err := verifier.New(verifierCfg, cache, nil, a.Logger)
	if err != nil {
		a.fatal("failed to construct identity verifier", "error", err)
	}
	a.adoptVerifier(v)
	a.Logger.Info("identity verifier enabled",
		"jwks_url", verifierCfg.EffectiveJWKSURL(),
		"expected_issuer", verifierCfg.EffectiveIssuer(),
		"expected_audience", verifierCfg.EffectiveAudience(),
	)

	a.middlewares = append(a.middlewares, a.identityHTTPMiddleware())
	a.Logger.Info("identity verifier HTTP middleware configured")
}

// adoptVerifier makes v this node's verifier and installs, on it, the check
// that a credential it accepts still stands: its session is not revoked, its
// person is active, and its token is not older than the person's last change
// of role (component/identity/verifier/standing.go).
//
// THE ONE PLACE THAT CHECK IS WIRED, and it is wired on the verifier rather
// than on any surface. Everything on this node that accepts a person's token
// is handed this same object -- the stream chain (verifiedStreamChain), the
// HTTP middleware (identityHTTPMiddleware), the UTCP endpoint (transportUTCP)
// and in-stream rotation (grpcServer.SetVerifier) -- and each asks it. That
// is the fix for how the check went missing: an interceptor that compared the
// revocation counter existed, as a variant no node installed, and the session
// check was a separate middleware that only two of the four surfaces had.
//
// A verifier this function did not adopt has no checker and REFUSES every
// person, so assigning a.identityVerifier directly is a node nobody can use
// rather than a node that skips the check.
//
// The source reads the rows through this node's engine, resolved when a
// request arrives: the verifier is built in the config phase and the engine
// in a later one. Until the engine exists the check cannot be made and a
// request is refused as unavailable; nothing is served that early.
func (a *App) adoptVerifier(v *verifier.Verifier) {
	if v != nil {
		v.SetStanding(verifier.SessionStanding{Source: nodeStandingSource{app: a}})
	}
	a.identityVerifier = v
}

// nodeStandingSource is verifier.StandingSource over this node's engine: the
// identity store's two reads by id (component/identity/session_standing.go).
// Every node reads the same two rows from the shared database, which is what
// makes a revocation made through one node hold on all the others.
type nodeStandingSource struct{ app *App }

func (s nodeStandingSource) store() (*identity.Store, error) {
	if s.app == nil || s.app.engine == nil {
		return nil, errors.New("this node has no engine yet")
	}
	return &identity.Store{Engine: s.app.engine, Logger: s.app.Logger}, nil
}

func (s nodeStandingSource) SessionRevocation(ctx context.Context, sessionId string) (bool, bool, string, error) {
	store, err := s.store()
	if err != nil {
		return false, false, "", err
	}
	return store.SessionRevocation(ctx, sessionId)
}

func (s nodeStandingSource) PersonStanding(ctx context.Context, userId string) (bool, int64, error) {
	store, err := s.store()
	if err != nil {
		return false, 0, err
	}
	return store.PersonStanding(ctx, userId)
}

// identityHTTPMiddleware captures route declarations when the completed mux is
// wrapped, after databaseAndConcepts anchors packs. Capturing in configAndAuth
// would omit the shopper routes on a fresh process and reject them with 401
// before their handler's site/owner/store authorization can run.
//
// The check that a verified session still stands is not composed here any
// more. It was a second middleware built in behind the verifier
// (NewSessionRevocationHTTPMiddleware), which looked the session up by the
// bearer's hash and so matched a session's first token only. It is now part
// of the verifier's own middleware and is installed on the verifier itself
// (adoptVerifier), so there is no second layer to order, or to leave out.
//
// No UnauthorizedHandler: the default answers a refused session with the
// refusal's own sentence ("session revoked"), which a custom handler would
// replace with a bare "Unauthorized".
func (a *App) identityHTTPMiddleware() server.MiddlewareFunc {
	return func(next http.Handler) http.Handler {
		return verifier.HTTPMiddleware(a.identityVerifier, verifier.MiddlewareOptions{
			Logger:                 a.Logger,
			PublicPaths:            server.PublicPaths(),
			SelfAuthenticatedPaths: server.SelfAuthenticatedPaths(),
		})(next)
	}
}

// validateRequiredEnv loads the secrets/variable registry and exits the
// process via a.fatal with ONE actionable error if any var this node
// type requires at boot is missing. Keyed on MEMQL_NODE_TYPE so each
// node in the mesh validates only its own required set (#2108). A
// manifest that cannot be loaded is treated as non-fatal here -- the
// embedded snapshot always loads, so a load error means a caller-
// supplied override path is broken, which is logged and skipped rather
// than blocking boot on the validator itself.
func (a *App) validateRequiredEnv() {
	manifest, err := envregistry.LoadManifest("")
	if err != nil {
		a.Logger.Warn("boot var validation skipped: could not load secrets registry", "error", err)
		return
	}
	nodeType := envregistry.ResolveNodeType()
	missing := envregistry.MissingRequired(nodeType, manifest, os.LookupEnv)
	if msg := envregistry.MissingRequiredError(nodeType, missing); msg != "" {
		a.fatal(msg, "node_type", nodeType, "missing", missing)
	}
}
