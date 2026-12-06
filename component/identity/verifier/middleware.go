package verifier

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/metrics"
)

// MiddlewareOptions configures HTTPMiddleware.
type MiddlewareOptions struct {
	Logger      *slog.Logger
	PublicPaths []string
	// SelfAuthenticatedPaths are routes this middleware must SKIP even on a
	// verifier-consuming node, because they authenticate themselves with a
	// credential that is not a MemQL identity -- today a per-source vendor
	// HMAC over the request body (memql#2957, memql#3062).
	//
	// Deliberately NOT PublicPaths, and the difference is a security boundary
	// rather than bookkeeping. That set is matched with an OPEN PREFIX WALK
	// (shouldBypassAuth below), so putting "/inbound/" there would exempt
	// everything mounted under it later, including routes nobody has written
	// yet. This set is matched exactly, or at most ONE further path segment
	// under a trailing-slash entry -- never deeper -- and only on a path that
	// arrives already normalized. The bound is the point: "/inbound/shopify"
	// is exempt; "/inbound/shopify/anything", "/inbound/shopify/" and
	// "/inbound/shopify%20" are not.
	//
	// Skipping the middleware is not the same as being unauthenticated. The
	// handler still has to fail closed with no credentials, which is the bar
	// server.HandlerAuthorizedPaths() states and which the inbound receiver
	// meets twice over: an unlisted source is 404, and a listed one without a
	// matching signature is 401. That holds for every source configured with a
	// signature scheme; a source configured SIGNATURE_SCHEME=none accepts an
	// unsigned request by design, which is an operator decision this middleware
	// cannot see and does not certify.
	SelfAuthenticatedPaths []string
	UnauthorizedHandler    func(http.ResponseWriter, *http.Request)
	DelegationResolver     auth.DelegationResolver
}

// HTTPMiddleware wraps an HTTP handler with bearer-token verification.
// Public paths bypass; everything else requires a valid bearer token
// (Authorization header; the bearer Sec-WebSocket-Protocol entry for
// browser WebSocket upgrades, #2511; the memql_auth cookie; or the
// deprecated `?bearer_token=` / `?token=` query params).
func HTTPMiddleware(v *Verifier, opts MiddlewareOptions) func(http.Handler) http.Handler {
	if v == nil {
		return func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				http.Error(w, "verifier not configured", http.StatusInternalServerError)
			})
		}
	}
	logger := opts.Logger
	publicPaths := normalizePublicPathSet(opts.PublicPaths)
	selfAuthPaths := normalizeSelfAuthSet(opts.SelfAuthenticatedPaths)

	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if shouldBypassAuth(r, publicPaths) || isSelfAuthenticated(r, selfAuthPaths) {
				next.ServeHTTP(w, r)
				return
			}
			token, source, err := extractTokenHTTP(r)
			if err != nil {
				logAuthFailure(logger, err, r, source)
				metrics.AuthReject(metrics.SurfaceHTTP, metrics.ReasonMissingToken, metrics.CodeUnauthenticated)
				respondUnauthorized(w, r, opts.UnauthorizedHandler)
				return
			}
			vc, err := v.VerifyBearer(r.Context(), token)
			if err != nil {
				logAuthFailure(logger, err, r, source)
				metrics.AuthReject(metrics.SurfaceHTTP, rejectReason(err), metrics.CodeUnauthenticated)
				respondUnauthorized(w, r, opts.UnauthorizedHandler)
				return
			}
			// After the signature, before the claims are attached: a
			// credential that no longer stands must not reach a handler as an
			// identity. The bff's HTTP routes and the UTCP endpoint both get
			// this, because both are built from this function and both ask
			// the verifier they were given.
			//
			// It runs on every request the verifier accepts, and only on
			// those: a public or self-authenticated path returned above
			// before any token was read, so a bearer nobody verified still
			// costs no database read.
			if serr := v.CheckStanding(r.Context(), vc); serr != nil {
				if logger != nil {
					logger.Info("http auth: credential no longer stands",
						"subject", vc.UserId,
						"session_id", vc.SessionId,
						"reason", describeStanding(serr),
						"path", r.URL.Path,
						"token_source", source)
				}
				RecordStandingReject(metrics.SurfaceHTTP, serr)
				respondStanding(w, r, serr, opts.UnauthorizedHandler)
				return
			}
			if logger != nil {
				logger.Debug("http auth: success",
					"subject", vc.UserId,
					"role", vc.Role,
					"source", string(vc.Source),
					"path", r.URL.Path)
			}
			ctx := AttachToContext(r.Context(), vc)
			if vc.Source == SourceRoleTest {
				var cancel context.CancelFunc
				ctx, cancel = context.WithDeadline(ctx, vc.ExpiresAt)
				defer cancel()
			}
			if opts.DelegationResolver != nil {
				if dc, derr := opts.DelegationResolver.ResolveActiveDelegation(ctx, vc.UserId); derr == nil && dc != nil {
					ctx = auth.ContextWithDelegation(ctx, dc)
					if logger != nil {
						logger.Debug("http auth: delegation attached",
							"subject", vc.UserId,
							"agent_id", dc.AgentId,
							"role_ceiling", dc.RoleCeiling,
							"path", r.URL.Path)
					}
				}
			}
			next.ServeHTTP(w, r.WithContext(ctx))
		})
	}
}

// authCookieName matches the cookie set by the legacy auth path. The
// identity-issued JWTs ride the same cookie name so existing browser
// sessions continue to work after the cutover.
const authCookieName = "memql_auth"

func extractTokenHTTP(r *http.Request) (string, string, error) {
	if header := r.Header.Get("Authorization"); header != "" {
		tok, err := extractBearer(header)
		if err == nil {
			return tok, "header", nil
		}
	}
	// Browsers can't set headers on the WebSocket upgrade; the SDK carries
	// the bearer JWT as the second Sec-WebSocket-Protocol entry
	// (`new WebSocket(url, ["bearer", token])`, #2511). Beats the cookie:
	// an explicit dial credential wins over an ambient (possibly stale)
	// browser session cookie.
	if scheme, cred := auth.WebSocketSubprotocolCredential(r); scheme == auth.WSCredentialSchemeBearer && cred != "" {
		return cred, "ws-subprotocol", nil
	}
	if c, err := r.Cookie(authCookieName); err == nil && c != nil && strings.TrimSpace(c.Value) != "" {
		return strings.TrimSpace(c.Value), "cookie", nil
	}
	if r.URL != nil {
		// DEPRECATED (#2511): query-param token carry predates the
		// subprotocol channel and leaks the credential into request-line
		// access logs. Kept working until downstream clients migrate
		// (memql-project#16); ?token= is the older legacy alias.
		if v := strings.TrimSpace(r.URL.Query().Get("bearer_token")); v != "" {
			return v, "query", nil
		}
		if v := strings.TrimSpace(r.URL.Query().Get("token")); v != "" {
			return v, "query", nil
		}
	}
	return "", "", errors.New("no authentication token found")
}

func extractBearer(header string) (string, error) {
	header = strings.TrimSpace(header)
	if header == "" {
		return "", errors.New("authorization header empty")
	}
	parts := strings.Fields(header)
	if len(parts) != 2 || !strings.EqualFold(parts[0], "Bearer") {
		return "", errors.New("invalid authorization header format")
	}
	tok := strings.TrimSpace(parts[1])
	if tok == "" {
		return "", errors.New("bearer token empty")
	}
	return tok, nil
}

func shouldBypassAuth(r *http.Request, publicPaths map[string]struct{}) bool {
	if r == nil || r.URL == nil {
		return false
	}
	path := normalizePath(r.URL.Path)
	if _, ok := publicPaths[path]; ok {
		return true
	}
	for allowed := range publicPaths {
		if allowed == "" || allowed == "/" || allowed == path {
			continue
		}
		if strings.HasPrefix(path, allowed+"/") {
			return true
		}
	}
	return false
}

// isSelfAuthenticated reports whether the request is one of the routes that
// carries its own non-MemQL credential, and is therefore exempt from bearer
// verification on a verifier-consuming node.
//
// The matching rule is the entire security argument, so it is written out
// rather than shared with shouldBypassAuth:
//
//   - an exact match, or
//   - EXACTLY ONE further path segment under a trailing-slash entry,
//   - and the request's path must arrive in its already-normalized form.
//
// "/inbound/shopify" matches "/inbound/". "/inbound/shopify/anything" does
// NOT, and neither does "/inbound/" itself -- an empty source is not a route.
// That is what makes this safe where an open prefix walk is not: a route
// mounted deeper later cannot inherit the exemption, so adding one stays an
// explicit act rather than a silent consequence.
//
// The third clause is the second half of the argument: an exemption is only
// sound on a path the mux will actually route to the exempting handler, so
// wherever this function's view of the request and the mux's can diverge --
// an encoded separator, or any spelling normalizePath would rewrite -- the
// request is not exempted (memql#3128).
func isSelfAuthenticated(r *http.Request, selfAuthPaths map[string]bool) bool {
	if r == nil || r.URL == nil || len(selfAuthPaths) == 0 {
		return false
	}
	// This decision is made on the DECODED path (r.URL.Path); the mux routes on
	// the ESCAPED one. Where the two differ, refuse to exempt rather than reason
	// about which way the difference cuts.
	//
	// Decoding only ever ADDS separators, so for a segment-counting rule the
	// decoded view is the stricter one and every %2F-inside-a-segment case
	// already fails closed. The inverted case is an encoded separator in the
	// MOUNT segment: "/inbound%2Fx" decodes to the one-segment "/inbound/x" and
	// would be exempted, while the mux sees the single literal segment
	// "inbound%2Fx" and dispatches elsewhere. Today that 404s because no binary
	// registers a "/" catch-all -- but that is a property of the current route
	// table, not of this function, and nobody re-checks it when the next route
	// lands. Closing it here makes the exemption depend on nothing external.
	if r.URL.RawPath != "" && r.URL.RawPath != r.URL.Path {
		return false
	}
	// Same argument, generalised: NORMALIZATION is the other way the two views
	// diverge. The entries below are normalized, so matching a request means
	// normalizing it too -- and every rewrite normalizePath performs is a
	// difference between the path this function judged and the path the mux will
	// route. "/inbound/shopify/" reduces to the one-segment "/inbound/shopify"
	// and satisfies the rule below, while `POST /inbound/{source}` does not match
	// a path ending in "/" and the mux dispatches elsewhere.
	//
	// The refusal is on the general property rather than on the trailing slash,
	// because the slash is only the first spelling. normalizePath TrimSpace's
	// BEFORE it TrimSuffix's the slash, so "/inbound/shopify/%20" reduces the
	// same way while its path does NOT end in "/" -- a HasSuffix guard closes
	// the repro and leaves the class open. Requiring the path to arrive already
	// normalized closes every rewrite at once, including ones nobody has thought
	// of, and costs nothing: a real request to an exempt route is already in that
	// form.
	//
	// Refused here rather than left to the handler's own parsing, for the reason
	// the paragraph above gives: what the route table and splitSource happen to
	// reject today is not this function's invariant to lean on. memql#3128.
	path := normalizePath(r.URL.Path)
	if path != r.URL.Path {
		return false
	}
	for allowed, isMount := range selfAuthPaths {
		if allowed == "" || allowed == "/" {
			continue
		}
		if !isMount {
			// Declared without a trailing slash: an exact route, matched exactly.
			if allowed == path {
				return true
			}
			continue
		}
		// Declared WITH a trailing slash: a mount taking exactly one segment.
		//
		// The bare form is deliberately not a match. normalizePath strips the
		// trailing slash, so "/inbound/" and the entry "/inbound/" both reduce
		// to "/inbound" and an exact-match arm would admit a request naming no
		// source at all. The handler 404s that, but the middleware should not
		// be the layer that waves it through -- and a test asserting the bound
		// would pass for the wrong reason.
		if allowed == path {
			continue
		}
		prefix := allowed + "/"
		if !strings.HasPrefix(path, prefix) {
			continue
		}
		// Exactly one further segment, and it must be non-empty.
		if rest := path[len(prefix):]; rest != "" && !strings.Contains(rest, "/") {
			return true
		}
	}
	return false
}

// normalizeSelfAuthSet keeps what normalizePath throws away: whether an entry
// was declared as a MOUNT (trailing slash, takes one segment) or as an exact
// route. The distinction decides the matching rule, so it cannot be recovered
// after normalization.
func normalizeSelfAuthSet(paths []string) map[string]bool {
	set := make(map[string]bool, len(paths))
	for _, p := range paths {
		isMount := strings.HasSuffix(strings.TrimSpace(p), "/")
		if n := normalizePath(p); n != "" {
			// A path declared both ways stays a mount: the wider of the two
			// readings is still bounded to one segment, and silently dropping
			// the mount form would gate a live route.
			set[n] = set[n] || isMount
		}
	}
	return set
}

func normalizePublicPathSet(paths []string) map[string]struct{} {
	set := make(map[string]struct{}, len(paths)+2)
	for _, p := range paths {
		if n := normalizePath(p); n != "" {
			set[n] = struct{}{}
		}
	}
	set["/health"] = struct{}{}
	set["/healthz"] = struct{}{}
	set["/readyz"] = struct{}{} // schema-assertion readiness probe (#657), unauthenticated
	return set
}

func normalizePath(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	if !strings.HasPrefix(path, "/") {
		path = "/" + path
	}
	if path != "/" {
		path = strings.TrimSuffix(path, "/")
	}
	return path
}

func respondUnauthorized(w http.ResponseWriter, r *http.Request, handler func(http.ResponseWriter, *http.Request)) {
	if handler != nil {
		handler(w, r)
		return
	}
	http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
}

// respondStanding answers a request whose credential verified and then
// failed the standing check.
//
// A REFUSAL is a 401, through the installer's own unauthorized handler when
// it has one: the UTCP endpoint's adds the WWW-Authenticate hint its clients
// re-authorize from, and a revoked session is exactly when they should.
// Otherwise the body is the refusal's own sentence ("session revoked"), which
// is what the revocation middleware this replaces answered.
//
// A check that could not be MADE is a 503 with Retry-After, never a 401. A
// 401 tells a client its session is gone, and it would discard a session
// nothing is wrong with because the database was slow for a moment.
func respondStanding(w http.ResponseWriter, r *http.Request, err error, unauthorized func(http.ResponseWriter, *http.Request)) {
	code, message := StandingHTTPStatus(err)
	switch code {
	case http.StatusUnauthorized:
		if unauthorized != nil {
			unauthorized(w, r)
			return
		}
	case http.StatusServiceUnavailable:
		w.Header().Set("Retry-After", "1")
	}
	http.Error(w, message, code)
}

func logAuthFailure(logger *slog.Logger, err error, r *http.Request, tokenSource string) {
	if logger == nil {
		return
	}
	logger.Warn("http auth failed",
		"error", err,
		"path", r.URL.Path,
		"token_source", tokenSource)
}
