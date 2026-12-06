// Package web hosts the public-facing identity web app.
//
// The package owns the rendered HTML pages — login form, magic-link
// landing, logout splash, error page, first-run wizard, legal docs,
// and the per-user /me/* dashboard. The API endpoints live in the
// sibling component/identity/http package; this package's handlers
// post to those endpoints (or to themselves) over the same origin.
//
// Pages are rendered through templ-generated components in
// component/identity/web/templ. The handler builds a typed Data
// struct and calls Component.Render(ctx, w). All assets are
// embedded via embed.go's FS variable. CSP is enforced by csp.go.
// SetupSeedFunc / IssueMagicLinkFunc are dependency-injection seams
// the wiring layer fills in.
package web

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/a-h/templ"
	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/abuse"
	"github.com/znasllc-io/memql/component/identity/githubconnect"
	webtempl "github.com/znasllc-io/memql/component/identity/web/templ"
)

// LiveSettings is the read-side of the runtime-editable cluster
// settings. Implemented by the wiring layer with a memql query;
// abstracted here so the web package doesn't import the engine.
//
// All fields are best-effort — when a row hasn't been seeded yet,
// implementations should fall back to env-derived defaults so the
// page still renders something usable.
type LiveSettings interface {
	Snapshot(ctx context.Context) Settings
}

// Settings is the read-only snapshot rendered into templates.
type Settings struct {
	BrandName         string
	BrandPrimaryColor string
	BrandLogoDataURI  string
	BrandIconDataURI  string
	RegistrationMode  identity.RegistrationMode
	// RegistrationDomains comma-joined for the help-text rendering on
	// the login page (when RegistrationMode=domain_restricted).
	RegistrationDomains string
}

// IssueMagicLinkFunc adapts the web handler's POST /login form
// submission to the magiclink package without importing it directly
// (which would create a dependency cycle in some refactor scenarios).
//
// Implementation is provided by the wiring layer.
type IssueMagicLinkFunc func(ctx context.Context, in IssueMagicLinkInput) (IssueMagicLinkResult, error)

// IssueMagicLinkResult is what the issuer hands back so the web layer can
// BIND the link to this browser (memql#4302).
//
// BindingNonce goes into the memql_ml cookie and nowhere else -- only its
// digest reaches the row. RequestId names the row the /check-email page then
// polls; it is not a credential and is rendered on that page deliberately,
// because the cookie is what authorizes and the id only names.
//
// Both are empty on the paths that mint no row (the waitlist branch, a
// policy refusal). A caller that sets no cookie produces a link that can be
// approved but never finished, which is the safe direction to degrade in.
type IssueMagicLinkResult struct {
	RequestId    string
	BindingNonce string
	ExpiresAt    time.Time
}

// IssueMagicLinkInput mirrors the magiclink.IssueInput surface but
// without importing the magiclink package.
type IssueMagicLinkInput struct {
	Email           string
	ClientId        string
	RedirectURI     string
	State           string
	SourceIP        string
	UserAgent       string
	InvitationId    string
	WaitlistName    string
	WaitlistContext string
	IsAccessRequest bool

	// CodeChallenge / CodeChallengeMethod carry the OAuth 2.1 PKCE
	// challenge (RFC 7636) from the /authorize browser flow through to
	// the magic-link issuer, which stamps them onto the magic-link row's
	// OAuth context so /auth/complete mints a PKCE-bound auth code. The
	// /oauth/token exchange then requires the matching verifier. Empty
	// for the non-OAuth admin-session login path.
	CodeChallenge       string
	CodeChallengeMethod string

	// Bootstrap=true marks the call as the /setup wizard's owner-mint
	// path. Routed straight to the magic-link issuer with the same flag,
	// which bypasses the bootstrap-state gate AND the registration-mode
	// gate. Only the wizard's POST handler sets this; nothing else in
	// the web package should propagate it from a request body.
	Bootstrap bool

	// ExistingUser=true tells the issuer that routeLoginEmail's
	// existing-user check already passed, so the registration-mode
	// gate (waitlist / invite_only / domain_restricted) should be
	// skipped — those modes apply only to new sign-ups, never to
	// returning users.
	ExistingUser bool

	// AdminSession=true means /login was hit without a relying-party
	// in scope (no return_to / no client query). The verifier should
	// treat the click as an identity-admin sign-in: skip the OAuth
	// code flow, mint an access token + memql_admin cookie, redirect
	// to /admin/. Set by handleLoginPost when pickOAuthCtx couldn't
	// match the request to a registered client.
	AdminSession bool
}

// CountUsersFunc returns the number of cluster users. Drives the
// /setup wizard's 404-when-bootstrapped behavior.
type CountUsersFunc func(ctx context.Context) (int, error)

// ClusterClaimedFunc reports whether this cluster has ever been claimed --
// wired to "an active user holding the cluster-OWNER role exists". It is the
// SECOND, independent signal sealing the /setup ownership wizard, alongside
// CountUsers (which the wiring layer backs with
// clusterSettings.bootstrappedAt).
//
// Why two signals (memql#3415). bootstrappedAt is a single field on a single
// append-only row; one stray write blanked it on a live cluster and /setup --
// the wizard that MINTS the cluster owner -- started answering 200 to anyone.
// A raw user-count was deliberately NOT restored as the second signal (a
// stray, out-of-band user row must not be able to seal setup on a genuinely
// fresh cluster). An OWNER user is the right cross-check: nothing but a
// completed claim mints one, and the auto-bootstrap claim-email guard already
// treats it as definitional proof of a claim (memql#1864).
//
// Errors are NOT swallowed: the caller cannot prove the cluster is unclaimed,
// and the surface being gated mints the cluster owner, so "unknown" seals the
// wizard.
type ClusterClaimedFunc func(ctx context.Context) (bool, error)

// UserExistsByEmailFunc returns true when a v1:identity:user row
// exists for the given primary email. Drives the /login flow's
// "is this a returning user or a new registration?" branch — the
// page renders the same email-only form for both, then the POST
// handler picks the right path based on this lookup.
//
// Callers MUST treat any error as "unknown" and fall through to
// the registration-mode-default path. The web layer never reveals
// the answer to the user (anti-enumeration).
type UserExistsByEmailFunc func(ctx context.Context, email string) (bool, error)

// PersistClusterSettingsFunc lands the wizard's submitted settings
// into v1:identity:clusterSettings (id="cluster"). The wiring layer
// supplies the implementation; web stays engine-free.
type PersistClusterSettingsFunc func(ctx context.Context, in ClusterSettingsInput) error

// ClusterSettingsInput is the wizard's submitted bundle.
type ClusterSettingsInput struct {
	Domain                    string
	OwnerEmail                string
	OwnerFirstName            string
	OwnerLastName             string
	OwnerPhone                string
	OwnerPrimaryRole          string
	OwnerGender               string
	OwnerBirthdate            string
	BrandName                 string
	RegistrationMode          string
	RegistrationDomains       string
	InternalDomains           string
	InternalDefaultRole       string
	AccessRequestNotifyEmails string
}

// Server bundles the handlers and dependency adapters. Constructed
// once at bootstrap and shared across requests.
type Server struct {
	Cfg                    identity.Config
	Live                   LiveSettings
	Logger                 *slog.Logger
	IssueMagicLink         IssueMagicLinkFunc
	CountUsers             CountUsersFunc
	ClusterClaimed         ClusterClaimedFunc
	UserExistsByEmail      UserExistsByEmailFunc
	PersistClusterSettings PersistClusterSettingsFunc

	// The device-bound magic-link flow (memql#4302). All three are wired
	// together by SetMagicLinkFlow and all three must be non-nil for the
	// four routes to mount at all -- a sign-in flow that renders but cannot
	// complete is worse than one that is absent, because the first looks
	// like it works. Same all-or-nothing judgment as resolveEnrolment /
	// enrolAudit below.
	mlVerifier MagicLinkVerifier
	mlSession  BrowserSessionFunc
	mlAudit    identity.AuditLogger

	// cspOrigins caches clientFormActionOrigins(Cfg.RegisteredClients) --
	// the registered OAuth clients' redirect origins that form-action is
	// extended with (see csp.go's regression note). Boot-static: the env
	// clients cannot change within a process lifetime.
	cspOnce    sync.Once
	cspOrigins []string

	// Abuse is the anti-abuse stack (per-IP velocity, Turnstile,
	// disposable-domain blocklist, MX validation) on POST /login, after its
	// origin check (Mount). The SAME instance component/identity/http puts on
	// POST /auth/magic-link -- one stack, both issue paths, so a rule
	// tightened for one cannot leave the other behind. Nil leaves the route
	// ungated, which is what tests and engine-less binaries get.
	Abuse *abuse.Middleware

	// Store backs the DB-side OAuth client resolution on /authorize.
	// When non-nil, a client_id not present in the static
	// MEMQL_IDENTITY_REGISTERED_CLIENTS slice falls back to the
	// dynamically-registered (RFC 7591) v1:identity:oauthClient rows.
	// Nil keeps the static-only behaviour (tests / engine-less binaries).
	Store *identity.Store

	// GitHubOAuthBaseURL is where the GitHub App setup page posts its
	// manifest. Empty means https://github.com, which is the shipped
	// configuration; it is a field only so a test can point the form at a
	// server it owns, and there is no configuration path that sets it (the
	// http package's GitHubClient, for the same reason).
	GitHubOAuthBaseURL string

	// Phase 7: PAT management for the /me/tokens page. Wired by the
	// integration layer once the engine is up. Nil leaves the routes
	// unmounted so binaries without the engine don't 500 on the page.
	meTokens *MeTokens

	// deviceFlow backs GET/POST /device, the RFC 8628 verification page
	// (memql#3410). Wired by the integration layer once the engine is
	// up; nil leaves the routes unmounted, same as meTokens.
	deviceFlow *DeviceFlow

	// deviceVerifyLimiterVal is the per-IP limiter on /device, lazily
	// built on first use. See verifyLimiter in device.go for why the
	// page needs one at all.
	deviceVerifyLimiterVal  *abuse.IPRateLimiter
	deviceVerifyLimiterOnce sync.Once

	// Passkey management for the /me/devices page (memql#3409). Wired
	// by the integration layer once the engine is up. Nil renders
	// /me/devices as the plain sessions shell and leaves the management
	// routes unmounted.
	mePasskeys *MePasskeys

	// SSO auth-code minter -- when wired, signed-in users hitting
	// /login?return_to=<registered-client> get a fresh auth code
	// minted from their existing session and bounced straight to
	// the relying-party callback. Nil leaves the redirectIf-
	// Authenticated middleware in "fall through to login form"
	// mode for return_to flows.
	mintSSOAuthCode MintSSOAuthCodeFunc

	// Enrolment redeem (memql#3408). resolveEnrolment validates a presented
	// enrolment token; enrolAudit receives one event per outcome, refusals
	// included. Both are wired together by SetResolveEnrolment and both must
	// be non-nil for GET /enroll to mount at all -- an unaudited
	// credential-redeem surface is worse than an absent one, the same
	// judgment adminops.New makes about its own Audit.
	resolveEnrolment ResolveEnrolmentFunc
	enrolAudit       identity.AuditLogger

	// Owner recovery redeem (memql#3968). Same contract as the pair above:
	// resolveRecovery validates a presented recovery key AND applies the
	// break-glass gate; recoverAudit receives one event per outcome. Both nil
	// leaves /recover unmounted.
	//
	// A SEPARATE audit sink field from enrolAudit even though the wiring layer
	// passes the same logger to both: the two surfaces are wired independently
	// (SetResolveEnrolment / SetResolveRecovery), and a shared field would let
	// wiring one silently satisfy the other's mount condition.
	resolveRecovery ResolveRecoveryFunc
	recoverAudit    identity.AuditLogger

	// Per-IP redeem limiter, lazily built per-Server on first use so each
	// Server (and each test) gets its own buckets.
	enrolLimiterValue *abuse.IPRateLimiter
	enrolLimiterOnce  sync.Once

	// Invitation redeem (memql#4601). resolveInvitation validates a presented
	// invitation token, bindInvitation stamps the browser binding when the
	// invitee presses Continue, acceptInvitation spends it (provision + mark
	// accepted + mint the enrolment token), and invitationAudit receives one
	// event per outcome.
	//
	// All four are wired together by SetInvitationFlow and all four must be
	// non-nil for either route to mount, the same all-or-nothing judgment the
	// pairs above make: a credential-redeem surface that renders but cannot
	// complete is worse than one that is absent, because the first looks like
	// it works.
	//
	// Its own audit field rather than a borrowed one, for the reason recorded
	// on recoverAudit: a shared sink would let wiring one surface silently
	// satisfy another's mount condition.
	resolveInvitation ResolveInvitationFunc
	bindInvitation    BindInvitationFunc
	acceptInvitation  AcceptInvitationFunc
	invitationAudit   identity.AuditLogger

	// Per-IP invitation redeem limiter, Server-scoped for enrolLimiter's
	// reason.
	invitationLimiterValue *abuse.IPRateLimiter
	invitationLimiterOnce  sync.Once

	// Asset versioning. Computed once at boot from the embedded FS.
	// The webtempl layout pulls versioned URLs through LayoutData.Asset
	// (a closure over s.assetURL), and handlers run paths through
	// assetURL when they construct URLs in Go (e.g. ExtraScripts).
	assetVersions map[string]string

	// The two legal documents, loaded once at boot: the installation's
	// override file when MEMQL_IDENTITY_TOS_OVERRIDE_PATH /
	// MEMQL_IDENTITY_PRIVACY_OVERRIDE_PATH names a readable file, else the
	// embedded engine default under legal/. See loadLegalDoc.
	tos     legalDocument
	privacy legalDocument
}

// NewServer loads legal docs (with override-path support) and returns
// a ready-to-mount Server. Templates are compiled into the binary by
// the templ generator; nothing is parsed at runtime.
func NewServer(cfg identity.Config, logger *slog.Logger, live LiveSettings) (*Server, error) {
	if logger == nil {
		return nil, fmt.Errorf("identity/web: logger required")
	}
	versions, err := computeAssetVersions(FS, "static")
	if err != nil {
		return nil, fmt.Errorf("identity/web: compute asset versions: %w", err)
	}
	s := &Server{
		Cfg:           cfg,
		Live:          live,
		Logger:        logger.With(slog.String("component", "identity-web")),
		assetVersions: versions,
	}
	if s.tos, err = loadLegalDoc(s.Logger, cfg.TosOverridePath, "legal/tos.md"); err != nil {
		return nil, fmt.Errorf("identity/web: load TOS: %w", err)
	}
	if s.privacy, err = loadLegalDoc(s.Logger, cfg.PrivacyOverridePath, "legal/privacy.md"); err != nil {
		return nil, fmt.Errorf("identity/web: load Privacy: %w", err)
	}
	return s, nil
}

// Mount registers all web-UI routes on the supplied mux. Wraps
// every handler in CSP + security-headers middleware.
func (s *Server) Mount(mux *http.ServeMux) {
	if s == nil || mux == nil {
		return
	}

	// Static assets — served straight from the embed FS, with the
	// long-lived immutable Cache-Control header. Safe because the URL
	// templates emit carries a content hash (?v=<hex>); a deploy that
	// changes a file changes its hash and therefore its URL, so the
	// browser is guaranteed to fetch fresh bytes.
	staticFS, err := fs.Sub(FS, "static")
	if err == nil {
		// Generated ahead of the file server: brand.css is rendered per request
		// from cluster settings, not embedded (component/identity/web/brand.go).
		mux.HandleFunc("GET /static/brand.css", s.handleBrandCSS)
		mux.Handle("GET /static/", staticCacheHeaders(http.StripPrefix("/static/", http.FileServer(http.FS(staticFS)))))
	}

	// CSRF middleware (memql#111). Double-submit-cookie pattern:
	// every GET / HEAD / OPTIONS gets a memql_csrf cookie minted
	// (or carries an existing one through); every POST / PUT /
	// PATCH / DELETE on a non-exempt path must echo the cookie
	// value back via the `_csrf` form field or `X-CSRF-Token`
	// header.
	//
	// /login and /auth/landing skip the token, because the person
	// arriving at either has no pair yet: /login is the email form,
	// /auth/landing the post that approves a link from the page its
	// email opens. Neither is open to other sites for that:
	// refuseOtherOrigins (origin.go), in wrap below, holds every unsafe
	// request to identity's own origin or MemQL OS's, these two
	// included. Until 2026-12-06 nothing did: a page on any site could
	// post its author's address to /login from a person's browser and
	// get a link bound to that browser, and /auth/landing finishes a
	// link for the browser holding its binding cookie, so a sibling
	// site could post the token from the author's own mailbox (login
	// CSRF; the old note here said the author could not read the
	// email, and the author reads their own).
	//
	// /setup is not listed: the branch in wrap holds it, like every
	// native request, to the token with no exemptions.
	secure := s.cookieSecure()
	csrf := CSRFMiddlewareFunc(CSRFOptions{
		Secure: &secure,
		ExemptPaths: []string{
			"/login",
			"/auth/landing",
		},
		Logger: s.Logger,
	})

	// wrapGated builds every page's chain, with gate, when there is one,
	// between refuseOtherOrigins and the CSRF check (POST /login's anti-abuse
	// stack, below).
	wrapGated := func(h http.HandlerFunc, gate func(http.Handler) http.Handler) http.HandlerFunc {
		// SystemActorHandlerFunc stamps "system:identity-svc" when
		// no upstream auth has attached a TokenInfo. Identity's
		// HTTP surface is an unauthenticated entry point by design,
		// so without this middleware every mutation downstream
		// fails the engine's actor-required check. See
		// component/identity/middleware.go for the full rationale.
		//
		// CSRF wraps innermost so the cookie minted on a fresh GET
		// is set BEFORE the security-headers / CSP layer writes
		// other headers; ordering is otherwise irrelevant.
		//
		// refuseOtherOrigins runs before it, inside nativeUI: nativeUI
		// answers the OS's preflights and refuses a native request from
		// any origin but the OS's, and refuseOtherOrigins then refuses an
		// unsafe request of any kind from a page on another origin, a
		// sibling site under the cluster's domain included, before the
		// token or the handler is read (origin.go).
		var handler http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if nativeRequest(r) || r.URL.Path == "/setup" {
				CSRFMiddlewareFunc(CSRFOptions{Secure: &secure, Logger: s.Logger})(h)(w, r)
			} else {
				csrf(h)(w, r)
			}
		})
		if gate != nil {
			handler = gate(handler)
		}
		return identity.SystemActorHandlerFunc(SecurityHeadersHandlerFunc(s.cspHandlerFunc(s.nativeUI(s.refuseOtherOrigins(handler.ServeHTTP)))))
	}
	wrap := func(h http.HandlerFunc) http.HandlerFunc {
		return wrapGated(h, nil)
	}

	for _, path := range []string{"/login", "/authorize", "/setup", "/check-email", "/error", "/logout-complete", "/enroll", "/recover", "/invitation", "/invitation/accept", "/device", "/me/", "/legal/", "/auth/complete", "/auth/landing", "/auth/magic-link/status", "/auth/magic-link/finish", "/auth/setup/state", "/auth/setup/passkey", "/auth/setup/resume"} {
		if path == "/enroll" && s.resolveEnrolment == nil {
			continue
		}
		if path == "/recover" && s.resolveRecovery == nil {
			continue
		}
		if strings.HasPrefix(path, "/invitation") && s.resolveInvitation == nil {
			continue
		}
		mux.HandleFunc("OPTIONS "+path, s.nativeUI(func(w http.ResponseWriter, r *http.Request) {}))
	}
	mux.HandleFunc("GET /auth/setup/state", wrap(s.handleSetupState))
	mux.HandleFunc("GET /auth/setup/passkey", wrap(s.handleBootstrapPasskey))
	mux.HandleFunc("POST /auth/setup/resume", wrap(s.handleBootstrapResume))

	// Pre-auth GET surfaces wrap with redirectIfAuthenticated. If
	// the caller already has a valid memql_admin cookie, the
	// browser is bounced to the portal (memql#4144) instead of
	// being asked to re-authenticate. /admin/ is retired (410).
	// The middleware no-ops on requests that carry a return_to
	// (relying-party flow) so SPA sign-in callbacks still see the
	// form. Add new pre-auth GETs here rather than open-coding
	// "if signed in, redirect" inside the handler.
	preAuth := func(h http.HandlerFunc) http.HandlerFunc {
		return s.redirectIfAuthenticated(s.shellHome(nil), h)
	}
	mux.HandleFunc("GET /{$}", wrap(preAuth(s.handleRoot)))
	mux.HandleFunc("GET /login", wrap(preAuth(s.handleLoginGet)))
	// POST /login RUNS THE ABUSE STACK (memql#4303).
	//
	// The same middleware instance that wraps POST /auth/magic-link, wrapped
	// around the browser's issue path -- because the stack is a property of
	// the ROUTE, not of the issuer, and until now it guarded only the JSON
	// API. Turnstile, the disposable-domain blocklist, the MX check and the
	// per-IP velocity limit applied to a surface that takes a client library
	// to reach, and not to the form a human abuser actually posts.
	//
	// Nil Abuse leaves the route exactly as it was, which is what tests and
	// engine-less binaries get.
	//
	// THE STACK RUNS AFTER THE ORIGIN CHECK (2026-12-06;
	// TestAPostRefusedForItsOriginSpendsNoSignInBudget). It gives each IP
	// address a few links an hour and counts a post before it reads anything
	// else. Wrapped around the whole chain, it counted the posts
	// refuseOtherOrigins went on to refuse, so a page on any site could have
	// its visitors' browsers spend their addresses' budgets, and the visitors,
	// with everybody else behind the same address, were told "Too many sign-in
	// attempts" until the budget refilled. POST /auth/magic-link checks its
	// media type before the same stack (component/identity/http/magic_link.go).
	//
	// It still runs before the CSRF check, which parses the form when a post
	// carries its token there rather than in a header. The stack reads the
	// body itself, for the address and the Turnstile token, and puts it back
	// for what follows; after the form had been parsed there would be no body
	// left to read. Inside nativeUI, its refusal now reaches MemQL OS with the
	// CORS headers that let the OS read it; written outside, it had none.
	var loginGate func(http.Handler) http.Handler
	if s.Abuse != nil {
		loginGate = s.Abuse.Wrap
	}
	mux.HandleFunc("POST /login", wrapGated(s.handleLoginPost, loginGate))
	// OAuth 2.1 authorization endpoint (advertised by the RFC 8414
	// metadata document). A browser-based OAuth client opens this; it
	// validates the code-flow params and funnels into the magic-link
	// login carrying the PKCE-bound OAuth context.
	//
	// Wrapped with preAuth (redirectIfAuthenticated) so an ALREADY-
	// signed-in user (e.g. the cluster owner who just claimed ownership)
	// connecting an OAuth client gets the SSO short-circuit -- mint a
	// PKCE-bound auth code and 303 straight to redirect_uri?code=...&
	// state=... -- instead of being shown the email/login form again,
	// which dropped the OAuth context and landed them on /admin/ (#1556).
	// Unauthenticated callers fall through to handleAuthorize (the
	// consent/login page), unchanged.
	mux.HandleFunc("GET /authorize", wrap(preAuth(s.handleAuthorize)))
	// THE GITHUB APP SETUP PAGE (design record 2026-09-20-github-app-setup, D4;
	// owner-approved HTTP exception, CLAUDE.md). It lives HERE rather than beside
	// the GitHub callbacks in component/identity/http because it is a page --
	// it needs the layout, the brand and this package's policy machinery -- and
	// on identity's own route table for the callback's reason: declared in
	// component/server it would route to the bff. No preAuth: a signed-in
	// browser is exactly who opens it, and the state is what admits it.
	mux.HandleFunc("GET "+githubconnect.AppSetupStartPath, wrap(s.handleGitHubAppSetupStart))
	// THE PASSKEY WINDOW (memql#6233; owner-approved HTTP exception, CLAUDE.md).
	// A page for the same reason as the GitHub one above: it must run on
	// identity's own origin, so nativeUI leaves it here instead of sending the
	// browser to OS. No preAuth: it carries no state and writes nothing itself.
	// Like a static asset, the embedded button has no session or CSRF cookie.
	mux.HandleFunc("GET "+PlanPasskeyPath, SecurityHeadersHandlerFunc(CSPHandlerFunc(s.handlePlanPasskey)))
	mux.HandleFunc("GET "+PasskeyWindowPath, wrap(s.handlePasskeyWindow))
	mux.HandleFunc("GET /check-email", wrap(s.handleCheckEmail))

	// The device-bound magic-link flow (memql#4302, design D8). Four routes,
	// mounted together or not at all -- see magicLinkMounted. They live on
	// the identity server's OWN route table, not component/server's, so the
	// bff front-door path generator is untouched; and they are inside the
	// magic-link exception CLAUDE.md already carves out of the gRPC-first
	// rule, which the owner approved explicitly for these two new names.
	//
	// GET /auth/complete moved HERE from component/identity/http. It renders
	// a page now instead of consuming a credential, and pages are this
	// package's job -- it needs the layout, the brand and the templates. The
	// http package no longer registers it; two registrations of one pattern
	// on one mux would panic at boot, which is the loud failure this comment
	// exists to keep loud.
	if s.magicLinkMounted() {
		mux.HandleFunc("GET /auth/complete", wrap(s.handleAuthComplete))
		mux.HandleFunc("POST /auth/landing", wrap(s.handleAuthLanding))
		mux.HandleFunc("GET /auth/magic-link/status", wrap(s.handleMagicLinkStatus))
		mux.HandleFunc("POST /auth/magic-link/finish", wrap(s.handleMagicLinkFinish))
	}
	mux.HandleFunc("GET /logout-complete", wrap(s.handleLogoutComplete))
	mux.HandleFunc("GET /error", wrap(s.handleError))
	mux.HandleFunc("GET /setup", wrap(preAuth(s.handleSetupGet)))
	mux.HandleFunc("POST /setup", wrap(s.handleSetupPost))
	mux.HandleFunc("GET /legal/tos", wrap(s.handleLegalTOS))
	mux.HandleFunc("GET /legal/privacy", wrap(s.handleLegalPrivacy))

	// Enrolment redeem (memql#3408). Unauthenticated by Bearer standards --
	// the enrolment code IS the credential, exactly as the pair code is on
	// /pair/redeem -- so it is NOT wrapped in preAuth: a person following an
	// enrolment link may already hold a session (an admin enrolling a second
	// device) and bouncing them to /admin/ would silently drop the link.
	// Mounts only when the validator + audit sink are both wired.
	if s.resolveEnrolment != nil && s.enrolAudit != nil {
		mux.HandleFunc("GET /enroll", wrap(s.handleEnroll))
	}

	// Owner recovery redeem (memql#3968). Same reasoning as /enroll above --
	// the recovery key IS the credential, so this is NOT wrapped in preAuth.
	// Mounts only when the validator + audit sink are both wired.
	if s.resolveRecovery != nil && s.recoverAudit != nil {
		mux.HandleFunc("GET /recover", wrap(s.handleRecover))
	}

	// Invitation redeem (memql#4601). Same reasoning as /enroll and /recover
	// above -- the invitation code IS the credential, so neither route is
	// wrapped in preAuth. Mounts only when the whole flow is wired.
	//
	// TWO ROUTES, AND THE SPLIT IS LOAD-BEARING. The GET renders and writes
	// nothing; the POST carries both writes, Continue (intent=continue, which
	// binds the invitation to the browser) and Accept (which spends it).
	// Enterprise mail security prefetches URLs out of email to scan them, so a
	// GET that consumed the invitation -- or bound it -- would hand it to a
	// scanner before its recipient ever clicked. See the notes at the top of
	// invitation.go.
	if s.resolveInvitation != nil && s.bindInvitation != nil && s.acceptInvitation != nil && s.invitationAudit != nil {
		mux.HandleFunc("GET /invitation", wrap(s.handleInvitationGet))
		mux.HandleFunc("POST /invitation/accept", wrap(s.handleInvitationAccept))
	}

	// /me/* SPA shells. Authentication is fetched client-side via
	// /auth/refresh — these handlers only render the shell.
	mux.HandleFunc("GET /me/", wrap(s.handleMeDashboard))
	mux.HandleFunc("GET /me/settings", wrap(s.handleMeSettings))
	mux.HandleFunc("GET /me/devices", wrap(s.handleMeDevices))
	mux.HandleFunc("GET /me/export", wrap(s.handleMeExport))
	mux.HandleFunc("GET /me/deletion-pending", wrap(s.handleMeDeletionPending))

	// Phase 7: server-rendered /me/tokens. Auth-gated server-side
	// (Bearer header or memql_admin cookie); see requireUser in
	// me_tokens.go. Routes mount only when the adapter is wired.
	if s.meTokens != nil && s.meTokens.Adapter != nil {
		mux.HandleFunc("GET /me/tokens", wrap(s.handleMeTokensGet))
		mux.HandleFunc("POST /me/tokens", wrap(s.handleMeTokensPost))
		mux.HandleFunc("POST /me/tokens/revoke", wrap(s.handleMeTokensRevoke))
	}

	// RFC 8628 verification page (memql#3410). Auth-gated server-side
	// (requireUserForDevice); a signed-out visitor goes through /login
	// and comes back here with their code. Mounts only when the device
	// flow is wired.
	if s.deviceFlow != nil && s.deviceFlow.Adapter != nil {
		mux.HandleFunc("GET /device", wrap(s.handleDeviceGet))
		mux.HandleFunc("POST /device", wrap(s.handleDevicePost))
	}

	// memql#3409: passkey management on /me/devices. The GET is the
	// same route registered above -- handleMeDevices branches on
	// whether the adapter is wired -- so only the two writes are
	// conditional here.
	if s.passkeysWired() {
		// The sign-in-security controls (memql#4304). Mounted with the
		// passkey routes because the passkey-only switch has a passkey-count
		// precondition it cannot check without that adapter -- a page that
		// offered the control and then refused every submission would be
		// worse than one that does not offer it.
		// The sessions panel's two actions (memql#4306). POST
		// /me/devices/revoke-all has had a form on the page since the card was
		// written and was mounted nowhere, so the button did nothing.
		mux.HandleFunc("POST /me/devices/sessions/revoke", wrap(s.handleMeSessionRevoke))
		mux.HandleFunc("POST /me/devices/revoke-all", wrap(s.handleMeSessionRevokeAll))
		mux.HandleFunc("POST /me/settings/sign-in-policy", wrap(s.handleMeSignInPolicy))
		mux.HandleFunc("POST /me/settings/shared-mailbox", wrap(s.handleMeSharedMailbox))
		mux.HandleFunc("POST /me/devices/passkeys/rename", wrap(s.handleMePasskeysRename))
		mux.HandleFunc("POST /me/devices/passkeys/revoke", wrap(s.handleMePasskeysRevoke))
	}

	if s.Logger != nil {
		s.Logger.Info("identity web routes mounted")
	}
}

// cookieSecure reports whether cookies the web surface mints
// should carry the Secure flag. Derived from Cfg.BaseURL --
// https:// turns on the flag. Tests pass BaseURL=http://localhost
// and get Secure=false so the cookie still sticks.
func (s *Server) cookieSecure() bool {
	return s != nil && strings.HasPrefix(strings.ToLower(strings.TrimSpace(s.Cfg.BaseURL)), "https://")
}

// LayoutData builds the brand-aware base layout payload for a request.
// Exported because the sibling admin package needs the same builder
// to render through the shared templ Layout component.
func (s *Server) LayoutData(r *http.Request, title string, dataMe bool, navLinks []webtempl.NavLink, extraScripts []string) webtempl.LayoutData {
	settings := s.snapshotSettings(r)
	path := ""
	if r != nil && r.URL != nil {
		path = r.URL.Path
	}
	return webtempl.LayoutData{
		Title:            title,
		BrandName:        settings.BrandName,
		BrandLogoDataURI: settings.BrandLogoDataURI,
		BrandIconDataURI: settings.BrandIconDataURI,
		BrandCSSVersion:  s.brandAssetVersion(r),
		Year:             time.Now().UTC().Year(),
		NavLinks:         navLinks,
		ExtraScripts:     extraScripts,
		DataMe:           dataMe,
		Path:             path,
		Asset:            s.assetURL,
		CSRFToken:        CSRFTokenFromRequest(r),
	}
}

// snapshotSettings collapses the immutable Config + the live settings
// snapshot into the Settings shape the layout needs. Used both by
// LayoutData and by the few handlers that need access to mode /
// allowed-domains hints (e.g. the login form renderer).
func (s *Server) snapshotSettings(r *http.Request) Settings {
	settings := Settings{
		BrandName:           "MemQL",
		RegistrationMode:    s.Cfg.RegistrationMode,
		RegistrationDomains: strings.Join(s.Cfg.RegistrationDomains, ", "),
	}
	if s.Cfg.BrandName != "" {
		settings.BrandName = s.Cfg.BrandName
	}
	if s.Cfg.BrandPrimaryColor != "" {
		settings.BrandPrimaryColor = s.Cfg.BrandPrimaryColor
	}
	if s.Cfg.BrandLogoDataURI != "" {
		settings.BrandLogoDataURI = s.Cfg.BrandLogoDataURI
	}
	if s.Live != nil {
		live := s.Live.Snapshot(r.Context())
		if live.BrandName != "" {
			settings.BrandName = live.BrandName
		}
		if live.BrandPrimaryColor != "" {
			settings.BrandPrimaryColor = live.BrandPrimaryColor
		}
		if live.BrandLogoDataURI != "" {
			settings.BrandLogoDataURI = live.BrandLogoDataURI
		}
		if live.BrandIconDataURI != "" {
			settings.BrandIconDataURI = live.BrandIconDataURI
		}
		if live.RegistrationMode != "" {
			settings.RegistrationMode = live.RegistrationMode
		}
		if live.RegistrationDomains != "" {
			settings.RegistrationDomains = live.RegistrationDomains
		}
	}
	return settings
}

// render writes the standard Cache-Control + Content-Type headers
// then renders the supplied templ.Component. Logs a single warning
// on render failure but does not retry — partial writes are already
// out the door.
func (s *Server) render(w http.ResponseWriter, r *http.Request, name string, c templ.Component, data ...any) {
	if nativeRequest(r) && len(data) == 1 {
		payload, err := json.Marshal(data[0])
		if err != nil {
			http.Error(w, "Identity page unavailable", http.StatusInternalServerError)
			return
		}
		var nativeData map[string]any
		if err := json.Unmarshal(payload, &nativeData); err != nil {
			http.Error(w, "Identity page unavailable", http.StatusInternalServerError)
			return
		}
		nativeData["Local"] = s.Cfg.LocalPasskeyOnly()
		if name == "login" && s.Store != nil && s.Store.DirectDB != nil {
			pending, err := s.Store.PendingOwnerSetup(r.Context(), s.Cfg)
			nativeData["CanResumeSetup"] = err == nil && pending != nil
		}
		writeNative(w, map[string]any{"page": name, "data": nativeData, "csrf": CSRFTokenFromRequest(r)})
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	noStoreHTMLHeaders(w)
	if err := c.Render(r.Context(), w); err != nil {
		s.Logger.Error("identity-web: render failed", "name", name, "error", err)
	}
}

// legalDocument is one of the two legal pages as loaded at boot: the
// markdown source, front matter included (stripFrontMatter removes it at
// render time), plus the two front-matter values the page shows.
//
// The front-matter shape (documentType / version / effectiveDate) is the
// contract an installation's override file has to keep: the version is what
// a user sees change when the operator publishes a new document, and the
// effective date is what the documents' own 30-day notice promise is
// measured against. The operator's side of the contract is
// docs/public/operate/auth/legal-pages.md.
type legalDocument struct {
	Markdown      []byte
	Version       string
	EffectiveDate string
}

// loadLegalDoc reads a legal document from the override path when one is
// set AND readable, and otherwise from the embedded engine default.
//
// The fallback is deliberate: an installation must never boot without legal
// pages. But it is also the failure an operator cannot see from outside: a
// mistyped mount path serves the engine default under the operator's brand,
// and nothing on the page says so. Hence the WARN naming the path and the
// error, so the substitution is at least loud in the boot log; the version
// shown on the page (the override's front matter, not the embedded file's)
// is the other way to tell.
func loadLegalDoc(logger *slog.Logger, overridePath, embedPath string) (legalDocument, error) {
	if p := strings.TrimSpace(overridePath); p != "" {
		body, err := os.ReadFile(p)
		if err == nil {
			return newLegalDocument(body), nil
		}
		if logger != nil {
			logger.Warn("identity-web: legal override unreadable, serving the embedded default",
				"path", p, "embedded", embedPath, "error", err)
		}
	}
	body, err := fs.ReadFile(FS, embedPath)
	if err != nil {
		return legalDocument{}, err
	}
	return newLegalDocument(body), nil
}

func newLegalDocument(body []byte) legalDocument {
	return legalDocument{
		Markdown:      body,
		Version:       frontMatterValue(body, "version", "unknown"),
		EffectiveDate: frontMatterValue(body, "effectiveDate", ""),
	}
}

// LegalDocumentsInForce names the version of each legal document this node
// serves, for the session seam that records a sign-in's acceptance
// (component/identity/http.Server.LegalDocuments, wired in
// app/integrations_identity.go). What a sign-in records is exactly what the
// page shows, override file included, because both read the same loaded
// document.
//
// A document whose front matter declares no version is left out: the page
// shows "unknown" for it, and a record saying somebody accepted version
// "unknown" would be no evidence of anything.
func (s *Server) LegalDocumentsInForce() []identity.LegalDocumentVersion {
	if s == nil {
		return nil
	}
	out := make([]identity.LegalDocumentVersion, 0, 2)
	for _, d := range []struct {
		kind string
		doc  legalDocument
	}{{"tos", s.tos}, {"privacy", s.privacy}} {
		version := strings.TrimSpace(d.doc.Version)
		if version == "" || version == "unknown" {
			continue
		}
		out = append(out, identity.LegalDocumentVersion{DocumentType: d.kind, Version: version})
	}
	return out
}

// frontMatterValue does a minimal scan of the leading `---` block for
// `<key>:` and returns its trimmed value, or fallback when the document has
// no front matter or no such key. Minimal on purpose: the block is three
// scalar keys, and a YAML parser in the sign-in path would buy nothing.
func frontMatterValue(body []byte, key, fallback string) string {
	src := string(body)
	if !strings.HasPrefix(src, "---") {
		return fallback
	}
	end := strings.Index(src[3:], "---")
	if end < 0 {
		return fallback
	}
	front := src[3 : 3+end]
	for _, line := range strings.Split(front, "\n") {
		line = strings.TrimSpace(line)
		if strings.HasPrefix(line, key+":") {
			return strings.TrimSpace(strings.TrimPrefix(line, key+":"))
		}
	}
	return fallback
}

// cspHandlerFunc is CSPHandlerFunc with form-action extended by the
// registered clients' redirect origins. Every web-UI route mounts through
// this: the magic-link flow ends in a form POST whose 303 lands on a client
// origin, and Chrome enforces form-action against the whole redirect chain
// (csp.go has the full account). The package-level CSPHandlerFunc stays
// strict for callers outside the web UI.
func (s *Server) cspHandlerFunc(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		s.cspOnce.Do(func() {
			s.cspOrigins = clientFormActionOrigins(s.Cfg.RegisteredClients)
		})
		w.Header().Set("Content-Security-Policy", policyForOrigins(r, s.cspOrigins))
		next(w, r)
	}
}
