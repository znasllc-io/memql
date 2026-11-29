//go:build identity

package app

import "log/slog"

// Build constructs service dependencies for an identity node — the
// in-house authentication provider. Identity nodes host the public
// auth web pages, the admin web app, the OAuth-style token
// endpoints, and the JWKS feed every other node uses to verify
// access tokens.
//
// Identity nodes need: config, database (for v1:identity:auditEvent
// rows + magic-link / access-request rows), engine, core
// integrations, base transport, plus the identity-specific routes.
// They don't need: AI providers, voice pipeline, agent reply
// pipeline. Smaller binary, narrower attack surface.
func Build(serviceLogger *slog.Logger, version string, overrides Overrides) *App {
	a := newApp(serviceLogger, version, overrides)

	a.configAndAuth()
	a.databaseAndConcepts()
	// The database self-check runs here and on no other node type
	// (database_selfcheck.go): identity migrates, so its start after an
	// install is the reading after the install.
	a.databaseSelfCheck()
	// Anchor the deploy pack (flag-gated, #2115) BEFORE engineAndBus loads
	// the DSL tree, and after the boot-time env layering (.env override +
	// legacy-alias bridge + domain derivations, run in main before Build) so
	// any such flag is visible -- keeps the mount in lockstep with the
	// thinned Deploy path wired in setupDeployControlService.
	a.anchorDeployPack()
	a.engineAndBus()
	// The identity node calls no models and runs under a service account a
	// vendor's federation rule does not admit, so it must not sign in to a
	// vendor at start: every boot would be a refusal in the vendor's console
	// and in the denial counter (component/memql/ai_vendor_signin_boot.go).
	// TestOnlyTheIdentityNodeOptsOutOfVendorSignInAtStart holds this.
	a.engine.DisableVendorSignInAtStart()
	a.integrationsIdentity()
	a.transportBase()
	// Deploy-control gRPC service: depends on the gRPC server existing
	// (transportBase) + the engine being ready. Lands before
	// transportIdentity so the service is registered before serving.
	a.setupDeployControlService()
	a.transportIdentity()
	a.createHTTPServer()
	a.cluster()

	a.Dependencies = append(a.Dependencies, a.grpcServer)
	a.Dependencies = append(a.Dependencies, a.httpServer)

	return a
}
