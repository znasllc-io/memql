package identity

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/url"
	"slices"
	"strings"

	"github.com/znasllc-io/memql/component/frontdoor"
)

var (
	ErrMeliWorkHost           = errors.New("host is not a registered destination of this Meli installation")
	ErrDeployableWorkDisabled = errors.New("deployable Work sessions are disabled")
	// ErrNoWorkSiteCatalog is what a node with no catalog answers. It is an
	// error and never the empty destination, because the empty destination
	// is MemQL OS: a node that cannot say which deployable a host belongs to
	// must not hand the person an OS session there.
	ErrNoWorkSiteCatalog = errors.New("deployable site catalog unavailable")
)

// WorkSite is what the site catalog says about the installed deployable a
// host belongs to: the fields a Work destination is decided from, and no
// others.
type WorkSite struct {
	// ID is the site's bare id, the part of a destination that does not
	// change when the deployable is renamed or given another domain.
	ID          string
	Hostname    string
	Kind        string
	Status      string
	SystemOwned bool
	// Sandbox is true when the host reached the deployable's sandbox and not
	// what it serves. The catalog sets it for a custom domain bound to the
	// sandbox; workSite sets it for the deployable's own sandbox name.
	Sandbox bool
}

// WorkSiteCatalog is the site catalog as sign-in asks it: which installed
// deployable answers at this name, by its own hostname or through a live
// custom domain. A miss is (nil, nil); an error is a catalog that could not
// be read, and every resolver in this file refuses on it.
//
// WHY THIS IS AN INTERFACE AND NOT A CALL. The catalog's reads belong to
// component/edge, and this package cannot import it, for two reasons that
// each fail a build gate on their own:
//
//   - component/edge's tests import this package's web pages
//     (component/edge/identity_proxy_test.go), so an import from here closes
//     a cycle and `go vet` refuses the whole module graph.
//   - component/identity is a module of its own and component/edge is in the
//     root module, which this one does not require.
//     scripts/ci/module-integrity.sh builds every module with GOWORK=off,
//     where the workspace no longer hides the missing requirement.
//
// So this package says what it needs and app/work_sites.go, which may import
// both, adapts the edge's catalog to it. The identity node wires it onto its
// HTTP server (app/integrations_identity.go) and the bff onto the WebSocket
// bridge (app/transport.go).
//
// A NIL CATALOG REFUSES. See ErrNoWorkSiteCatalog.
type WorkSiteCatalog interface {
	SiteByHostname(ctx context.Context, hostname string) (*WorkSite, error)
	SiteForCustomDomain(ctx context.Context, hostname string) (*WorkSite, error)
}

func workHost(host string) string {
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.ToLower(strings.TrimSuffix(host, "."))
}

// workSite finds the deployable a host belongs to. The catalog is the
// authority for site ids and for verified custom-domain destinations.
func workSite(ctx context.Context, sites WorkSiteCatalog, host string) (*WorkSite, error) {
	if sites == nil {
		return nil, ErrNoWorkSiteCatalog
	}
	host = workHost(host)
	if production, testing := frontdoor.StorefrontProductionHost(host); testing {
		site, err := sites.SiteByHostname(ctx, production)
		if err != nil || site == nil {
			return nil, err
		}
		if workHost(site.Hostname) != production || !frontdoor.WebSandboxKind(site.Kind) || site.SystemOwned {
			return nil, nil
		}
		site.Sandbox = true
		return site, nil
	}
	site, err := sites.SiteByHostname(ctx, host)
	if err != nil || site != nil {
		return site, err
	}
	return sites.SiteForCustomDomain(ctx, host)
}

func siteWorkScope(site *WorkSite) (string, error) {
	if site == nil || site.ID == "" || !frontdoor.WebSandboxKind(site.Kind) {
		return "", ErrMeliWorkHost
	}
	if site.Sandbox && (site.Status == "live" || site.Status == "draft") {
		return "site:" + site.ID + ":sandbox", nil
	}
	if !site.Sandbox && site.Status == "live" {
		if site.SystemOwned && site.ID == frontdoor.OsSite {
			return "", nil
		}
		return "site:" + site.ID + ":production", nil
	}
	return "", ErrMeliWorkHost
}

// ResolveMeliWorkScope compares a host to the installation's stable platform-site identity.
// Both the dedicated gateway name and the deployable's native name serve its production scope.
func ResolveMeliWorkScope(ctx context.Context, sites WorkSiteCatalog, host, installationDomain string) (string, error) {
	domain, host := workHost(installationDomain), workHost(host)
	if domain == "" || host == "" {
		return "", ErrMeliWorkHost
	}
	canonical := "meli-app." + domain
	installed, err := workSite(ctx, sites, canonical)
	if err != nil {
		return "", err
	}
	if installed == nil || installed.ID == "" || workHost(installed.Hostname) != canonical {
		return "", ErrMeliWorkHost
	}
	if host == canonical || host == "meli."+domain {
		return siteWorkScope(installed)
	}
	dest, err := workSite(ctx, sites, host)
	if err != nil {
		return "", err
	}
	if dest == nil || dest.ID != installed.ID {
		return "", ErrMeliWorkHost
	}
	return siteWorkScope(dest)
}

// WorkScopeForCallback receives the exact redirect URI of a verified PKCE authorization code.
// Self-registered clients and loopback callbacks have no authority to select a deployable.
func WorkScopeForCallback(ctx context.Context, cfg Config, sites WorkSiteCatalog, clientID, redirectURI string) (string, error) {
	meli := clientID == "memql-meli"
	client := cfg.FindClient(clientID)
	u, err := url.Parse(redirectURI)
	if client == nil || !slices.Contains(client.RedirectURIs, redirectURI) || err != nil || u.Scheme != "https" || u.User != nil || u.Hostname() == "" {
		if meli {
			return "", ErrMeliWorkHost
		}
		return "", nil
	}
	host, domain := workHost(u.Hostname()), clusterDomainOf(cfg)
	if meli {
		if u.Path != "/auth/callback" || u.RawQuery != "" || u.Fragment != "" {
			return "", ErrMeliWorkHost
		}
		return ResolveMeliWorkScope(ctx, sites, host, domain)
	}
	if ip := net.ParseIP(host); ip != nil || host == "localhost" {
		return "", nil
	}
	if host == frontdoor.OsHost(domain) || DoorAllowsRedirectURI(ctx, cfg, Doors(), clientID, redirectURI) {
		return "", nil
	}
	// Non-browser static clients (native IDEs, device clients) have no hosted site.
	// An explicit HTTPS web callback can belong to any site's live custom domain.
	site, err := workSite(ctx, sites, host)
	if err != nil {
		return "", err
	}
	if site == nil {
		if domain != "" && strings.HasSuffix(host, "."+domain) {
			return "", fmt.Errorf("no registered deployable for callback host %q", host)
		}
		return "", nil
	}
	return siteWorkScope(site)
}

// WorkScopeForWebsocket returns the destination to require on a verified bearer at this site's upgrade.
// Public API and non-site authorities remain shared transports; their bearer still sets WorkScope.
func WorkScopeForWebsocket(ctx context.Context, sites WorkSiteCatalog, host, installationDomain string) (string, bool, error) {
	host, domain := workHost(host), workHost(installationDomain)
	if host == "" || !strings.Contains(host, ".") || net.ParseIP(host) != nil {
		return "", false, nil
	}
	if domain != "" {
		if host == "meli."+domain || host == "meli-app."+domain || host == "test--meli-app."+domain {
			scope, err := ResolveMeliWorkScope(ctx, sites, host, domain)
			return scope, true, err
		}
		for _, role := range frontdoor.Roles() {
			if host == string(role)+"."+domain {
				return "", false, nil
			}
		}
	}
	site, err := workSite(ctx, sites, host)
	if err != nil || site == nil {
		return "", false, err
	}
	scope, err := siteWorkScope(site)
	return scope, true, err
}

// ClientNeedsWorkCallback prevents grants without a proven redirect from minting
// an unscoped session for a hosted deployable.
func ClientNeedsWorkCallback(ctx context.Context, cfg Config, sites WorkSiteCatalog, clientID string) (bool, error) {
	if clientID == "memql-meli" {
		return true, nil
	}
	c := cfg.FindClient(clientID)
	if c == nil {
		return false, nil
	}
	for _, uri := range c.RedirectURIs {
		scope, err := WorkScopeForCallback(ctx, cfg, sites, clientID, uri)
		if err != nil || scope != "" {
			return true, err
		}
	}
	return false, nil
}

// WorkScopeForRefresh bounds a browser's shared identity cookie to its own registered
// origin. A native client presenting an opaque refresh credential without an Origin
// remains bound to the destination in that credential.
func WorkScopeForRefresh(ctx context.Context, cfg Config, sites WorkSiteCatalog, clientID, origin string) (scope *string, requireHosted bool, err error) {
	if origin == "" {
		if clientID == "" {
			return nil, false, nil
		}
		needed, err := ClientNeedsWorkCallback(ctx, cfg, sites, clientID)
		return nil, needed, err
	}
	legacy := ""
	for _, c := range cfg.RegisteredClients {
		if clientID != "" && clientID != c.ClientId {
			continue
		}
		for _, uri := range c.RedirectURIs {
			u, e := url.Parse(uri)
			if e != nil || u.User != nil || origin != u.Scheme+"://"+u.Host {
				continue
			}
			scope, e := WorkScopeForCallback(ctx, cfg, sites, c.ClientId, uri)
			if e != nil {
				return nil, false, e
			}
			return &scope, false, nil
		}
	}
	// A hosted product never receives an ambient OS session when its registration
	// is missing or the caller supplies a different (or self-registered) client ID.
	u, e := url.Parse(origin)
	if e == nil && u.Scheme == "https" {
		host, domain := workHost(u.Hostname()), clusterDomainOf(cfg)
		if domain != "" && (host == "meli."+domain || host == "meli-app."+domain || host == "test--meli-app."+domain) {
			return nil, false, ErrMeliWorkHost
		}
		if sites != nil {
			scope, required, e := WorkScopeForWebsocket(ctx, sites, host, domain)
			if e != nil {
				return nil, false, e
			}
			if required && scope != "" {
				return nil, false, ErrMeliWorkHost
			}
		}
	}
	if clientID == "memql-meli" {
		return nil, false, ErrMeliWorkHost
	}
	return &legacy, false, nil
}
