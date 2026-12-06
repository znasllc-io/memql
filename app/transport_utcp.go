//go:build utcp

package app

import (
	"net/http"
	"os"
	"strings"
	"time"

	"github.com/znasllc-io/memql/component/utcp"
)

// transportUTCP serves direct HTTP tool calls and authenticated UTCP discovery.
func (a *App) transportUTCP() {
	uploader, container := a.resolveBlobStore()
	// Delegated apps read retained Library evidence through this node's
	// integration instance, with the same owner and version gates as BFF.
	a.wireLibraryIntegration(uploader, container)
	if wb := a.lookupWorkbenchIntegration(); wb != nil {
		wb.RequireRemote()
		wb.SetAttachmentUploader(uploader, container)
	}
	a.transportBase()
	a.createHTTPServer()

	cfg := utcp.Config{
		Tier:        utcp.ParseTier(os.Getenv("MEMQL_UTCP_MODE")),
		ToolTimeout: parseToolTimeout(os.Getenv("MEMQL_UTCP_TOOL_TIMEOUT")),
	}

	// All requests share the immutable automation catalog.
	sharedRunner := newUTCPAutomationRunner(a)
	// THE RECORDING (epic memql#5396, task memql#5399). Shared for the same
	// reason the automation runner is: it holds no per-session state -- the
	// session, its owner and its recording run all come off the row the
	// bearer's own credential names. Without it an app's calls back into
	// MemQL are the one hole in the account of what it did, because the
	// harness sees an opaque UTCP result and the replica running the session
	// never sees the call at all.
	sharedRecorder := newUTCPAppSessionRecorder(a)
	newServer := func(c utcp.Config) *utcp.Server {
		s := utcp.NewServer(a.Logger, "memql-utcp", a.Version, a.engine, c)
		// Phase 4 (#1534): wire the automation runner (run_automation + @utcp
		// automations) over the automation Loader + a dedicated manual Executor.
		s.SetAutomationRunner(sharedRunner)
		if sharedRecorder != nil {
			s.SetAppSessionRecorder(sharedRecorder)
		}
		return s
	}

	addr := strings.TrimSpace(os.Getenv("MEMQL_UTCP_HTTP_ADDR"))
	if addr == "" {
		addr = utcp.DefaultHTTPAddr
	}
	// OAuth discovery (epic #1556 / #1571): the public URL of this resource
	// (advertised in the RFC 9728 Protected Resource Metadata + the 401
	// WWW-Authenticate resource_metadata hint) and the public identity issuer
	// (the authorization_servers entry). AuthServerURL falls back to the
	// public issuer the verifier already expects.
	authServerURL := strings.TrimSpace(os.Getenv("MEMQL_UTCP_AUTH_SERVER_URL"))
	if authServerURL == "" {
		authServerURL = strings.TrimSpace(os.Getenv("MEMQL_IDENTITY_VERIFIER_EXPECTED_ISSUER"))
	}
	var mountRoutes func(*http.ServeMux)
	if mount := a.overrides.AuthenticatedHTTPRoutes; mount != nil {
		mountRoutes = func(mux *http.ServeMux) {
			mount(mux, AuthenticatedHTTPRuntime{Engine: a.engine, RequestDB: a.BunDB, GateDB: a.gateDBGetter(), Logger: a.Logger})
		}
	}
	dep, err := utcp.NewHTTPDependency(utcp.HTTPConfig{
		Addr:             addr,
		Logger:           a.Logger,
		Verifier:         a.identityVerifier,
		BaseConfig:       cfg,
		NewServer:        newServer,
		PublicURL:        strings.TrimSpace(os.Getenv("MEMQL_UTCP_PUBLIC_URL")),
		AuthServerURL:    authServerURL,
		AdditionalRoutes: mountRoutes,
	})
	if err != nil {
		// Default-deny: with no verifier wired (or any other misconfig) we
		// refuse to stand up an unauthenticated remote endpoint.
		a.fatal("failed to create utcp http transport", "error", err)
	}
	a.Dependencies = append(a.Dependencies, dep)
	a.Logger.Info("utcp http transport enabled", "addr", addr, "tier", cfg.Tier.String())
}

// parseToolTimeout parses MEMQL_UTCP_TOOL_TIMEOUT as a Go duration. An empty,
// unparseable, or non-positive value yields 0 so the server falls back to
// utcp.DefaultToolTimeout.
func parseToolTimeout(v string) time.Duration {
	v = strings.TrimSpace(v)
	if v == "" {
		return 0
	}
	d, err := time.ParseDuration(v)
	if err != nil || d <= 0 {
		return 0
	}
	return d
}
