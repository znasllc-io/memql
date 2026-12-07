package app

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"strings"

	"google.golang.org/grpc"

	"github.com/znasllc-io/memql/component/auth"
	memqlgrpc "github.com/znasllc-io/memql/component/grpc"
	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/adminops"
	"github.com/znasllc-io/memql/component/identity/emailsender"
	"github.com/znasllc-io/memql/component/identity/roletest"
	"github.com/znasllc-io/memql/component/identity/verifier"
	memqlengine "github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/component/memql/sense"
	"github.com/znasllc-io/memql/component/server"
	"github.com/znasllc-io/memql/component/server/memqlws"
	"github.com/znasllc-io/memql/integrations/calls"
)

// transportBase creates the gRPC server, WebSocket bridge, and gateway middleware.
// Called by all tag-specific transport methods before wiring their endpoints.
func (a *App) transportBase() {
	// Safety gate (memql#230 + #234). Configures the process-wide
	// safety.DefaultGate BEFORE any handler is registered, so every
	// downstream dispatch sees the configured classifier chain +
	// recorder fanout. Idempotent + non-fatal on any "can't wire"
	// condition (rules-only + slog-only default stays). Knobs:
	//   - MEMQL_SAFETY_LLM_PROVIDER       (opt-in LLM layer)
	//   - MEMQL_SAFETY_PERSIST_CLASSIFICATIONS (opt-out persistence;
	//     default on when engine is ready)
	a.wireSafetyGate()

	// Safety output screener (memql#233). Parallel substrate to the
	// command-classifier gate above; screens INCOMING content (tool
	// outputs, HTTP fetches, file reads) for prompt-injection before
	// re-ingestion. Same env-knob shape (MEMQL_SAFETY_OUTPUT_SCREEN_MODE
	// + MEMQL_SAFETY_PERSIST_CLASSIFICATIONS opt-out for the
	// persisting recorder).
	a.wireOutputGate()

	// Model-call journal (memql#4999). Wired here, beside the other two
	// engine-level seams, and for the same reason: it has to be installed
	// before any handler can dispatch, or the first run on a freshly started
	// node journals nothing and a later replay of it reports a divergence
	// that blames the prompt.
	a.wireModelCallJournal()

	// The run-ceiling guard rides the SAME seam and is installed beside it,
	// for the same reason: a run dispatched before the guard exists spends
	// against ceilings nothing is reading (memql#5580).
	a.wireRunCeilings()

	// === gRPC Server ===
	memqlGRPCAddr := strings.TrimSpace(os.Getenv("MEMQL_GRPC_ADDRESS"))
	a.grpcServer = memqlgrpc.NewServer(memqlGRPCAddr, a.Logger)
	a.grpcServer.SetEngine(a.engine)
	a.grpcServer.SetEventBus(a.eventBus)
	a.grpcServer.SetWiring(a.wiring)
	a.grpcServer.SetConceptRegistry(a.registry)

	// MemQL Sense -- language intelligence service.
	senseAdapter := memqlengine.NewSenseAdapter(a.engine)
	a.grpcServer.SetSense(sense.New(senseAdapter))

	// Identity administration (memql#3324). The writes the server-rendered
	// /admin/* console owned -- profile, role, suspension, credential revoke,
	// cluster settings -- reached over MemqlService.Stream instead.
	//
	// WIRED ON EVERY NODE WITH AN ENGINE, deliberately unlike the
	// deploy-control bridge next door. Deploy control runs shell scripts
	// against an on-disk overlay checkout and so genuinely only exists on the
	// identity node; these are ordinary engine mutations against a shared
	// database, and the gate is Go running in this process. Pinning them to
	// identity would put them behind a gRPC surface that admits operator
	// credentials only (see the interceptor note above) -- which is to say,
	// out of the portal's reach entirely, since the portal is served by the
	// bff and dials the origin that served it.
	if a.engine != nil {
		// One store for the access-request review and the role-test service,
		// which takes the concrete type (adminops.Service.AccessRequests is
		// an interface only so a unit test can fill it).
		accessRequests := &identity.Store{Engine: a.engine, Logger: a.Logger, DirectDB: func() *sql.DB {
			if db := a.directDBGetter()(); db != nil {
				return db.DB
			}
			return nil
		}}
		identityAdmin, err := adminops.New(&adminops.Service{
			Engine:         a.engine,
			AccessRequests: accessRequests,
			// Same two-sink logger the identity binary builds for its own
			// audit trail: the slog stream for the operator tailing logs, and
			// the engine sink so the event lands on v1:identity:auditEvent
			// where the portal's Audit view reads it.
			Audit: &identity.SlogAuditLogger{
				Logger: a.Logger,
				DB:     &identity.EngineAuditSink{Engine: a.engine, Logger: a.Logger},
			},
			Logger: a.Logger,
			// The PUBLIC identity origin an enrolment link must point at
			// (memql#3408). Resolved per call rather than at boot so a cluster
			// that gets its domain from the settings row after bring-up starts
			// composing correct links without a restart.
			IdentityBaseURL: a.publicIdentityBaseURL,
			// The registration policy an invitation has to honour
			// (memql#4270). Resolved per call for the same reason the base URL
			// is: an owner who changes the mode from the portal should not
			// have to restart a node for the next invitation to respect it.
			RegistrationPolicy: a.registrationPolicy,
			// The invitation email (memql#4584). Points at the SAME
			// integration plug-in the magic-link issuer sends through, so a
			// cluster keeps one mail path with one set of credentials and one
			// failure mode. See the note on sendInvitationEmail.
			SendInvitationEmail: a.sendInvitationEmail,
		})
		if err != nil {
			a.fatal("identity admin: build failed", "error", err)
		}
		identityAdmin.RoleTests = &roletest.Service{Store: accessRequests, Audit: identityAdmin.Audit}
		if a.identityVerifier != nil {
			a.identityVerifier.SetRoleTestVerifier(identityAdmin.RoleTests)
		}
		auth.SetRoleTestValidator(identityAdmin.RoleTests)
		a.grpcServer.SetIdentityAdminHandler(identityAdmin)

		// The module registry's one write (SetPackEnabledMsg, memql#4183)
		// audits through the same two-sink logger: slog for the operator
		// tailing logs, the engine sink so the event lands on
		// v1:identity:auditEvent where the portal's Audit view reads it.
		// Without a sink the write surface refuses rather than flipping
		// packs unaudited.
		a.grpcServer.SetModuleAuditLogger(&identity.SlogAuditLogger{
			Logger: a.Logger,
			DB:     &identity.EngineAuditSink{Engine: a.engine, Logger: a.Logger},
		})
	}

	// Configure gRPC authentication. The interceptor chain reads
	// outside-in:
	//
	//   operator-aware -- Authorization: Operator <master_key>
	//                   admits out-of-band operator tooling
	//                   (`go run ./scripts/secrets seed`, `go run
	//                   ./scripts/secrets health`) as a synthetic
	//                   cluster owner.
	//                   Falls through on any other scheme.
	//   pair-aware    -- Authorization: Pair <code> redeems a
	//                   worker pairing code without an existing
	//                   JWT. Falls through on any other scheme.
	//   base          -- identity-issued JWT verification via JWKS, then
	//                   the check that the credential still stands: its
	//                   session row (read by the token's sid) is not
	//                   revoked, its person is active, and its token is
	//                   not older than the person's last change of role.
	//                   The check is the verifier's own (adoptVerifier);
	//                   it is not a layer of this chain.
	//
	// On the identity binary the chain collapses to operator-aware
	// alone. Identity is the JWKS authority; its gRPC surface
	// exists for operator tooling, not for end-user clients. End
	// users authenticate through the HTTP magic-link / OAuth /
	// admin paths wired by transportIdentity.
	if a.identityVerifier != nil {
		a.installVerifiedStreamAuth()
	} else if a.authDisabled {
		// Auth DISABLED for troubleshooting (MEMQL_IDENTITY_ENABLED=false
		// on a verifier-consuming node). Every stream is admitted as a
		// synthetic local-dev cluster owner (see
		// component/grpc/local_dev_stream_interceptor.go). The operator
		// credential path is layered on top so operator tooling still
		// works. NEVER reached in staging/production -- the master toggle
		// defaults on and the boot-time SECURITY warning fires when it is
		// not. No verifier => no in-stream rotation, no HTTP auth middleware.
		localDev := memqlgrpc.NewLocalDevStreamInterceptor(a.Logger)
		operatorChecked := memqlgrpc.NewOperatorAwareStreamInterceptor(localDev, a.Logger)
		recovered := memqlgrpc.NewPanicRecoveryStreamInterceptor(operatorChecked, a.Logger)
		a.grpcServer.SetStreamInterceptor(recovered)
	} else {
		// verifierRequired=false branch (identity binary). Operator
		// is the only admit path; everything else is rejected.
		a.grpcServer.SetStreamInterceptor(memqlgrpc.NewOperatorAwareStreamInterceptor(memqlgrpc.NewRejectAllStreamInterceptor(a.Logger), a.Logger))
	}

	// Email delivery is wired through the email integration plug-in
	// (see integrations/email/plugin.go). guest_handlers.go looks up
	// the integration on the engine's registry -- no direct wiring here.

	// === WebSocket Bridge ===
	wsEnvOpts, err := memqlws.LoadEnvOptions(memqlws.EnvLoader{})
	if err != nil {
		a.fatal("failed to load memql websocket env options", "error", err)
	}
	wsOptions := memqlws.Options{
		// The engine is read when a connection arrives, not when the bridge is
		// built, and WorkSites answers a nil one with no catalog: the upgrade
		// to a deployable's address is then refused, never admitted as OS.
		AdmitsWork: func(ctx context.Context, host, workScope string) (bool, error) {
			return identity.WebsocketAdmitsWork(ctx, WorkSites(a.engine), host, os.Getenv("MEMQL_DOMAIN"), workScope)
		},
		Logger:   a.Logger,
		Endpoint: a.grpcServer.Address(),
	}
	if err := wsEnvOpts.Apply(&wsOptions); err != nil {
		a.fatal("invalid memql websocket env options", "error", err)
	}
	memqlGateway, err := memqlgrpc.NewGateway(memqlgrpc.GatewayOptions{
		Logger:   a.Logger,
		Endpoint: a.grpcServer.Address(),
	})
	if err != nil {
		a.fatal("failed to initialize memql gateway", "error", err)
	}
	a.middlewares = append(a.middlewares, memqlGateway.Middleware())
	// Record the gateway's intercepted paths so the boot assertion can see
	// them (memql#3004). This middleware sits AHEAD of the mux and claims
	// POST /memql/query before any route matches, so it reaches neither
	// a.registeredRoutes nor ContractRoutes() -- it was served on the
	// verifier-less identity binary while appearing in no declaration at all.
	a.middlewareRoutes = append(a.middlewareRoutes, memqlgrpc.InterceptedPaths()...)

	wsBridge, err := memqlws.New(wsOptions)
	if err != nil {
		a.fatal("failed to initialize memql websocket handler", "error", err)
	}
	for _, path := range server.MemqlWebsocketPaths() {
		a.handleRouteFunc("GET "+path, wsBridge.ServeHTTP)
	}
}

// installVerifiedStreamAuth gives the gRPC server the two things a node with a
// verifier authenticates streams with: the chain every stream opens through,
// and the verifier itself for what happens AFTER a stream is open.
//
// The second half is easy to mistake for bookkeeping. The stream handler uses
// the verifier to re-verify a bearer at an in-stream rotation (RotateAuthMsg)
// against the same JWKS + audience + issuer the interceptor enforces at stream
// open, and to ask whether a credential still stands: for the token being
// rotated in, and on a timer for every open stream
// (component/grpc/stream_standing.go). Without it rotation answers
// error="verifier_unconfigured" (the cockpit then reconnects with a fresh
// token) and an open stream is never re-checked.
//
// Its own function so a test can stand up a server exactly as a node does and
// drive real streams through it (session_standing_replicas_db_test.go).
func (a *App) installVerifiedStreamAuth() {
	a.grpcServer.SetStreamInterceptor(a.verifiedStreamChain())
	a.grpcServer.SetVerifier(a.identityVerifier)
}

// verifiedStreamChain is the MemqlService stream chain of a node with a verifier,
// as transportBase describes it. It is a method so a test can open a stream
// through what the node really installs, because that chain is the only thing
// that refuses a revoked bearer the gateway forwards from a path the verifier
// skipped (TestARevokedSessionIsRefusedThroughTheGatewayOnAPublicPrefix).
//
// There is no session-revocation layer in it any more. That layer looked the
// session up by the bearer's hash, which matched a session's first token
// only; the base interceptor now asks the verifier whether the credential
// still stands, by the token's sid and sub (adoptVerifier).
func (a *App) verifiedStreamChain() grpc.StreamServerInterceptor {
	// Delegation resolver (memql#112). When the verified JWT
	// subject has an active delegation row, the resolver builds a
	// DelegationContext (role-ceiling-clamped, scope-narrowed,
	// lifetime-checked) and the interceptor stamps it on the
	// request ctx. Audit emit goes through a SlogAuditLogger
	// rooted in a.Logger -- on the identity binary the boot
	// path also wires a DB sink on top (see app/integrations_identity.go),
	// but the resolver itself only needs the slog stream.
	delegationAuditor := &identity.SlogAuditLogger{Logger: a.Logger}
	delegationResolver := identity.NewEngineDelegationResolver(a.engine, delegationAuditor, a.Logger)
	base := verifier.StreamInterceptor(a.identityVerifier, a.Logger, delegationResolver)
	operatorChecked := memqlgrpc.NewOperatorAwareStreamInterceptor(base, a.Logger)
	// Service-account: class="service_account" identity-issued JWT pinned
	// to the read/query surface (#691, deployment-v2 Phase 3). Verified via
	// the same JWKS verifier (no DB lookup), so it works on the BFF/mesh
	// where a PAT does not. This is what lets the in-cluster deploy gate
	// run its authenticated query. See component/grpc/
	// service_account_stream_interceptor.go.
	// Calls speech worker: Authorization "CallsWorker mql_cwk_..." is resolved against the
	// credential's own row, never the verifier, and pinned to the three processing constructs
	// (component/grpc/calls_worker_stream_interceptor.go; docs/public/operate/auth/
	// calls-worker-credential.md). The calls integration is looked up per stream, not captured,
	// because integrations are wired after the transport; a node without it answers
	// Unavailable and admits nothing.
	workerChecked := memqlgrpc.NewCallsWorkerAwareStreamInterceptor(operatorChecked, func(ctx context.Context, token string) (auth.CallsWorker, error) {
		integration, ok := a.engine.IntegrationByName("calls").(*calls.Integration)
		if !ok || integration == nil {
			return auth.CallsWorker{}, auth.ErrCallsWorkerUnavailable
		}
		return integration.ResolveWorkerCredential(ctx, token)
	}, func(ctx context.Context, w auth.CallsWorker) (bool, error) {
		integration, ok := a.engine.IntegrationByName("calls").(*calls.Integration)
		if !ok || integration == nil {
			return false, auth.ErrCallsWorkerUnavailable
		}
		return integration.CheckWorkerStanding(ctx, w)
	}, a.Logger)
	serviceAccountChecked := memqlgrpc.NewServiceAccountStreamInterceptor(workerChecked, a.identityVerifier, a.Logger)
	// Anonymous: a stream carrying NO credential at all, on a cluster
	// whose operator opted into having an anonymous surface (epic
	// memql#4541, D4). Default OFF, and off it is a pass-through --
	// a credential-less dial is refused by the same code as before.
	//
	// OUTERMOST of the auth chain, and that is the point: it has to
	// decide before the verifier refuses. Everything inside it still
	// sees exactly what it saw, because a stream carrying any
	// credential is handed straight down.
	publicReads := auth.PublicReadsEnabled()
	if publicReads {
		a.Logger.Warn("PUBLIC READS ENABLED: this cluster accepts unauthenticated sessions, pinned to public-tier reads and graph subscriptions",
			"env", auth.PublicReadsEnabledEnv,
			"note", "no concept in the engine tree declares @rowAuthz(public), so this publishes nothing until a bundle declares the tier")
	}
	anonymousChecked := memqlgrpc.NewAnonymousStreamInterceptor(serviceAccountChecked, publicReads, a.Logger)
	// Panic recovery wraps the entire chain. A panic anywhere
	// downstream is caught here, logged with stack + error id,
	// and surfaced to the client as codes.Internal with the
	// safe message "internal server error [ERR-...]" -- never
	// the raw panic value.
	return memqlgrpc.NewPanicRecoveryStreamInterceptor(anonymousChecked, a.Logger)
}

// createHTTPServer finalizes middleware and creates the HTTP server.
// Called at the end of each tag-specific transport method after endpoints are wired.
func (a *App) createHTTPServer() {
	// No verifier means no HTTP auth middleware ran, so PublicPaths() is never
	// consulted and the routes below are reachable unauthenticated. Two binaries
	// take that path, and they get different scopes on purpose (memql#2939):
	//
	//   - identity binary (verifierRequired=false): assert the OpenAPI contract
	//     PLUS every route app code mounts through a.handleRoute. This is the
	//     binary that runs this way in production, and the silence worth removing
	//     is a bare a.mux.HandleFunc landing here unnoticed. It is NOT the whole
	//     surface: routes reaching the mux through one of the enumerated handoffs
	//     (server.RegisterConceptsEndpoint, identity's svc.RegisterRoutes) are not
	//     covered -- see app/mux_registration_test.go and memql#3004.
	//     Registration is sealed below once this has run, because being declared
	//     is only half of it -- a route mounted by a later phase would be served
	//     having never been checked.
	//   - MEMQL_IDENTITY_ENABLED=false: contract routes only, and NOT because
	//     the rest are safe there. That mode disables authentication outright:
	//     the local-dev admit path is a gRPC stream interceptor rather than HTTP
	//     middleware, attachments and audio 401 on the missing actor but
	//     polyphon's room-token and status check nothing, and the gateway
	//     middleware ahead of the mux admits POST /memql/query as the synthetic
	//     cluster owner. A per-route "safe unauthenticated" declaration would
	//     assert something false by construction in a mode where nothing is
	//     authenticated, so it stays a floor rather than a full scope. See the
	//     longer note at the same early return in app/config.go.
	//
	// Fail-fast rather than warn: a boot warning is exactly the signal that went
	// unread when the automations routes were added.
	// The third tier is checked on EVERY binary, because the hole it guards is
	// the mirror image of the branch below's: an entry in
	// SelfAuthenticatedPaths() makes the verifier middleware step aside on a
	// node that DOES install one -- precisely the case that branch skips. It
	// compares two static declarations, so it needs no route table and cannot
	// depend on which binary is booting (memql#3062).
	//
	// UNCONDITIONAL is the load-bearing property, and it is pinned: moving this
	// inside the branch below turns
	// TestCreateHTTPServerRejectsUncertifiedSelfAuthRouteWithVerifier red.
	// Sitting AHEAD of that branch is not load-bearing and is not pinned --
	// measured, moving it after the branch while leaving it unconditional
	// changes nothing. It reads better here, next to the assertion it mirrors,
	// which is the whole of the reason for the position.
	if err := a.overrides.AssertSelfAuthenticatedSurface(); err != nil {
		a.fatal("self-authenticated route not certified as failing closed", "error", err)
	}

	if a.identityVerifier == nil {
		routes := a.unauthenticatedSurfaceRoutes(!verifierRequired)
		if err := a.overrides.AssertUnauthenticatedSurface(routes); err != nil {
			a.fatal("undeclared unauthenticated HTTP surface", "error", err)
		}
		a.Logger.Info("no HTTP auth middleware on this binary; unauthenticated surface verified against declarations",
			"routes", len(routes),
			"whole_mux", !verifierRequired)
	}

	// Seal the registered set: it has now been asserted (or deliberately not, on
	// a verifier-consuming binary), and later phases still run after this one --
	// a.cluster() follows createHTTPServer in every Build. A route mounted from
	// here on would be served by the same mux having never been checked, so
	// handleRoute/handleRouteFunc refuse it.
	a.surfaceSealed = true

	if len(a.middlewares) > 0 {
		a.httpArgs = append(a.httpArgs, server.WithStandardMiddlewares(a.middlewares...))
	}

	httpServer, err := a.overrides.NewHTTPServer(a.httpArgs...)
	if err != nil {
		a.fatal("failed to create http server", "error", err, "server", server.ComponentName)
	}

	if httpServer != nil {
		httpServer.SetAutomationScheduler(a.automationScheduler)
		httpServer.SetAutomationLoader(a.automationLoader)
		httpServer.SetMemoryEngine(a.engine)
		httpServer.SetWiring(a.wiring)
	}

	a.httpServer = httpServer
}

// unauthenticatedSurfaceRoutes assembles the routes the boot check must account
// for (memql#2939).
//
// Split out because the caller decides wholeMux from `verifierRequired`, a
// build-tag const -- so inside one test binary only one branch would ever run,
// and the identity-only branch (the one that matters in production) would go
// unexercised. Taking it as a parameter lets both be tested.
func (a *App) unauthenticatedSurfaceRoutes(wholeMux bool) []string {
	routes := server.ContractRoutes()
	// Middleware-served paths are included UNCONDITIONALLY, not under
	// wholeMux (memql#3004). wholeMux distinguishes "assert the whole mux" from
	// "assert the contract floor", and a middleware path is in neither
	// category -- it bypasses the mux entirely, so gating it on a mux-scope
	// flag would reproduce the invisibility this fixes. The MEMQL_IDENTITY_
	// ENABLED=false mode is the case that matters: it takes the contract-only
	// branch precisely BECAUSE nothing is authenticated there, and the gateway
	// admitting POST /memql/query as the synthetic cluster owner is called out
	// by name in the note above as a reason that mode is a floor. Declaring the
	// path is what makes that note checkable instead of prose.
	routes = append(routes, a.middlewareRoutes...)
	if wholeMux {
		routes = append(routes, a.registeredRoutes...)
	}
	return routes
}

// publicIdentityBaseURL resolves the origin an enrolment link must point at
// (memql#3408).
//
// NOT MEMQL_IDENTITY_VERIFIER_BASE_URL, which is the only identity address a
// non-identity node has. That one is the IN-CLUSTER service address
// (https://identity:8085) -- a perfectly good place for this process to fetch
// a JWKS document from, and a link nobody outside the cluster can open. Using
// it would produce enrolment links that fail for exactly the people they are
// issued to.
//
// Resolution order, both env-free-capable so a bff can answer:
//
//  1. MEMQL_IDENTITY_BASE_URL -- what the identity node itself is configured
//     with, and the operator's explicit override anywhere else.
//  2. v1:identity:clusterSettings.clusterDomain -> https://identity.<domain>,
//     the same composition the Cockpit's identityBaseUrlFor uses. This is the
//     branch that answers on the bff, where the portal actually runs.
//
// An empty result is not papered over: adminops refuses to mint rather than
// emitting a link to nowhere, and says which of the two to set.
func (a *App) publicIdentityBaseURL(ctx context.Context) string {
	if v := strings.TrimRight(strings.TrimSpace(os.Getenv("MEMQL_IDENTITY_BASE_URL")), "/"); v != "" {
		return v
	}
	if a == nil || a.engine == nil {
		return ""
	}
	store := &identity.Store{Engine: a.engine, Logger: a.Logger}
	row, err := store.ReadClusterSettings(ctx)
	if err != nil || row == nil {
		return ""
	}
	domain := strings.Trim(strings.TrimSpace(row.ClusterDomain), ".")
	if domain == "" {
		return ""
	}
	return "https://identity." + domain
}

// sendInvitationEmail delivers an issued invitation to its recipient
// (memql#4584).
//
// # It reuses the magic-link sender, deliberately
//
// emailsender.EngineEmailSender is the shim the identity service already sends
// every magic link through: it resolves the engine-resident email integration
// plug-in off the integration registry at call time and hands it a Message.
// That is the code path a production node is describing when it logs
// `"msg":"email sent via graph","sender":"noreply@<domain>"`.
//
// Building a second path here -- a Graph client of its own, a second set of
// MEMQL_EMAIL_* reads, a second place to be misconfigured -- would double the
// surface on which mail can silently stop working, which is the exact failure
// memql#4477 spent a release closing. So this constructs the same shim and
// calls it. The shim's own no-sender branch then applies unchanged: log-only
// on a local install, a refusal on one that must really deliver.
//
// # Why the shim is built per call
//
// For the reason publicIdentityBaseURL and registrationPolicy resolve per
// call: BRANDING lives in the cluster settings row, an owner can change it
// from the portal, and a shim built once at boot would keep sending the old
// brand until the node restarted. Construction is two struct fields and no
// I/O; the settings read is the same one its two siblings already do.
//
// The engine is the only hard requirement. Without one there is nothing to
// resolve an integration off, so the seam reports that rather than pretending
// to have sent something.
func (a *App) sendInvitationEmail(ctx context.Context, in adminops.InvitationEmail) error {
	if a == nil || a.engine == nil {
		return fmt.Errorf("identity admin: no engine on this node, so no invitation email could be sent")
	}

	// Brand, from the settings row when it answers. Absent is not an error:
	// emailsender defaults the name to "MemQL" and the template has a default
	// colour, so an unbranded cluster still sends a correct invitation.
	var cfg identity.Config
	store := &identity.Store{Engine: a.engine, Logger: a.Logger}
	if row, err := store.ReadClusterSettings(ctx); err == nil && row != nil {
		cfg.BrandName = row.BrandName
		cfg.BrandPrimaryColor = row.BrandPrimaryColor
		cfg.BrandLogoDataURI = row.BrandLogoDataURI
	}

	return emailsender.New(a.engine, a.Logger, cfg).SendUserInvitation(ctx, invitationEmailInput(in, cfg))
}

// invitationEmailInput is what the mail shim is handed for one invitation: the
// issue path's facts and the cluster's brand. Its own function so the mapping
// is tested without an engine (TestTheInvitationEmailCarriesTheAccountAndItsRole).
func invitationEmailInput(in adminops.InvitationEmail, cfg identity.Config) emailsender.UserInvitationInput {
	return emailsender.UserInvitationInput{
		Email:             in.To,
		InviterName:       in.InviterName,
		Role:              in.Role,
		LinkURL:           in.LinkURL,
		ExpiresAt:         in.ExpiresAt,
		BrandName:         cfg.BrandName,
		BrandPrimaryColor: cfg.BrandPrimaryColor,
		BrandLogoDataURI:  cfg.BrandLogoDataURI,
		// The account and the role an invitation names (client approval,
		// steps 2 and 4): without them the message would invite an account's
		// new owner as a viewer of the cluster.
		AccountName: in.AccountName,
		AccountRole: in.AccountRole,
	}
}

// registrationPolicy resolves the cluster's registration mode and its domain
// allowlist for adminops (memql#4270).
//
// The stored SETTINGS ROW wins over the environment, deliberately and in that
// order: MEMQL_IDENTITY_REGISTRATION_MODE is the bootstrap value, and an owner
// who later changed the mode from the portal's Cluster settings page meant the
// change. Reading env first would let a redeploy silently revert a policy
// decision nobody made again.
//
// Only an absent settings row uses installation configuration. A failed read
// refuses issuance so it cannot bypass a saved domain restriction.
func (a *App) registrationPolicy(ctx context.Context) (string, []string, error) {
	split := func(list string) []string {
		var out []string
		for _, part := range strings.Split(list, ",") {
			if p := strings.TrimSpace(part); p != "" {
				out = append(out, p)
			}
		}
		return out
	}

	if a != nil && a.engine != nil {
		store := &identity.Store{Engine: a.engine, Logger: a.Logger}
		row, err := store.ReadClusterSettings(memqlengine.ContextWithFreshRead(auth.ContextWithInternalOrigin(ctx)))
		if err != nil {
			return "", nil, fmt.Errorf("registration policy unavailable: %w", err)
		}
		if row != nil {
			mode := identity.RegistrationMode(strings.TrimSpace(row.RegistrationMode))
			if !mode.IsValid() {
				return "", nil, fmt.Errorf("invalid saved registration mode %q", mode)
			}
			return string(mode), split(row.RegistrationDomains), nil
		}
	}
	return strings.TrimSpace(os.Getenv("MEMQL_IDENTITY_REGISTRATION_MODE")),
		split(os.Getenv("MEMQL_IDENTITY_REGISTRATION_DOMAINS")), nil
}
