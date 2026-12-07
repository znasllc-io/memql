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
	// ErrWorkHost is a REFUSAL: the address is not a Work destination this
	// sign-in may use. It is what a caller answers "sign in there" to. Every
	// other error from this file is a catalog that could not be read, which
	// a caller answers "try again" to, so the two are never folded together.
	ErrWorkHost               = errors.New("this address is not a Work destination this sign-in may use")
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
//
// AN EMPTY NAME IS NOBODY'S, AND THE CATALOG IS NOT ASKED ABOUT IT. A read by
// an empty hostname matches a deployable that has no address yet, so a caller
// that arrived here with no host (a product that could not read its own
// address, a request with no Host) would be handed that deployable's
// destination. Every lookup comes through here, which is why the rule is here
// and not at each caller.
// Test: TestAProductsServerPlacesARequestOnItsOwnDeployable.
func workSite(ctx context.Context, sites WorkSiteCatalog, host string) (*WorkSite, error) {
	if sites == nil {
		return nil, ErrNoWorkSiteCatalog
	}
	host = workHost(host)
	if host == "" {
		return nil, nil
	}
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

// siteWorkScope is the destination a site is, as the name that found it
// reaches it.
//
// A SITE THE PLATFORM SHIPS IS MEMQL OS. Every system-owned row is one of the
// platform's own surfaces (frontdoor.PlatformSites: the OS shell and the
// editor's page), and a session there is the session a person has always had.
// Only `os` used to answer the empty destination, which made the editor's
// page a deployable with a destination of its own that no client could sign
// in to, so a refresh from its origin was refused.
// Test: TestThePlatformsOwnSitesAreMemQLOS.
func siteWorkScope(site *WorkSite) (string, error) {
	if site == nil || site.ID == "" || !frontdoor.WebSandboxKind(site.Kind) {
		return "", ErrWorkHost
	}
	if site.SystemOwned {
		if !site.Sandbox && site.Status == "live" {
			return "", nil
		}
		return "", ErrWorkHost
	}
	if site.Sandbox && (site.Status == "live" || site.Status == "draft") {
		return "site:" + site.ID + ":sandbox", nil
	}
	if !site.Sandbox && site.Status == "live" {
		return "site:" + site.ID + ":production", nil
	}
	return "", ErrWorkHost
}

// WorkScopeOfSite is the destination of ONE installed deployable as `host`
// reaches it: what a product's own server asks for a request that arrived at
// it, and what sign-in asks for a client that declares its deployable.
//
// siteHost is the deployable's own address, <label>.<domain>. fronts are the
// addresses the product serves itself in front of it, which the catalog has
// no row for.
//
// THE ORDER IS THE RULE.
//
//  1. The deployable must be installed at exactly siteHost.
//  2. THE CATALOG OUTRANKS THE DECLARATION. Where the catalog knows `host`
//     (the deployable's own name, its sandbox name, a live custom domain),
//     the catalog decides, and it must be the SAME deployable. A front
//     address the catalog gives to another deployable is that deployable's.
//  3. Only a name the catalog gives to NOBODY can be a front address, and
//     only when it was declared, is a sibling of the deployable under the
//     installation's domain (one label), and is not a sandbox-form name. It
//     serves what the deployable serves. A name outside the installation's
//     domain is never accepted on a declaration alone: there, only a custom
//     domain the catalog verified proves who answers.
//
// Everything else is ErrWorkHost. A catalog that could not be read is its
// own error, not a refusal.
// Test: TestAProductsServerPlacesARequestOnItsOwnDeployable.
func WorkScopeOfSite(ctx context.Context, sites WorkSiteCatalog, siteHost string, fronts []string, host string) (string, error) {
	siteHost, host = workHost(siteHost), workHost(host)
	_, domain, _ := strings.Cut(siteHost, ".")
	installed, err := workSite(ctx, sites, siteHost)
	if err != nil {
		return "", err
	}
	if installed == nil || installed.ID == "" || installed.Sandbox || workHost(installed.Hostname) != siteHost {
		return "", ErrWorkHost
	}
	if host == siteHost {
		return siteWorkScope(installed)
	}
	reached, err := workSite(ctx, sites, host)
	if err != nil {
		return "", err
	}
	if reached != nil {
		if reached.ID != installed.ID {
			return "", ErrWorkHost
		}
		return siteWorkScope(reached)
	}
	front, rest, found := strings.Cut(host, ".")
	if !found || front == "" || rest != domain || strings.HasPrefix(front, frontdoor.StorefrontTestingPrefix) {
		return "", ErrWorkHost
	}
	if !slices.ContainsFunc(fronts, func(declared string) bool { return workHost(declared) == host }) {
		return "", ErrWorkHost
	}
	return siteWorkScope(installed)
}

// callbackHosts are the hosts of a client's registered https callbacks: for a
// client that declares its deployable, the candidates for a front address.
func callbackHosts(client *RegisteredClient) []string {
	var hosts []string
	for _, uri := range client.RedirectURIs {
		if u, err := url.Parse(uri); err == nil && u.Scheme == "https" && u.User == nil && u.Hostname() != "" {
			hosts = append(hosts, workHost(u.Hostname()))
		}
	}
	return hosts
}

// WorkScopeForCallback is the destination a sign-in is for, from the exact
// redirect URI of a verified PKCE authorization code.
//
// A CLIENT THAT DECLARES ITS DEPLOYABLE (RegisteredClient.Site) is placed by
// WorkScopeOfSite, with its own registered callback hosts as the candidate
// front addresses. Every exit for it is that deployable's destination or
// ErrWorkHost: a callback that is not registered exactly, is not https or is
// a loopback never falls through to the empty destination, which is MemQL OS.
//
// EVERY OTHER CLIENT IS PLACED BY THE ADDRESS THE CODE IS SENT TO, whoever
// the client is: one the configuration lists, one the engine ships, one that
// registered itself. The empty destination is MemQL OS, so it is given only
// where the address is known to be one of these:
//
//   - a native client's: a scheme of its own (no page on the web receives
//     that), a loopback name or an address;
//   - MemQL OS's own callback, an account door's, or a site the platform
//     ships;
//   - a name outside the installation that the catalog gives to nobody, as it
//     was before destinations existed: somebody registered that callback for
//     a relying party of their own. That is why a product's client declares
//     its deployable: without the declaration the engine cannot tell a
//     deployable's custom domain that is not live yet from somebody else's
//     website.
//
// A name under the installation's domain that the catalog gives to nobody is
// refused. AN ADDRESS THAT CANNOT BE READ IS REFUSED, and so is a web address
// with no host: a browser and this server do not read every malformed
// address the same way (a browser reads `https:/name/` and a backslash after
// the scheme as a host), so "could not tell" is never answered as MemQL OS.
// The scheme and a user name in front do not change who answers at an
// address, and neither does leaving the scheme out.
//
// WHERE A DEPLOYABLE ANSWERS, THE CONFIGURATION MUST LIST THE CLIENT WITH
// EXACTLY THAT CALLBACK. Then the destination is the deployable's. Anybody
// else is refused there. This function used to answer the empty destination
// for every client the configuration does not list, before it looked at the
// address: a page a deployable serves could register a client (registration
// asks for no sign-in), take the code at its own address and hold a MemQL OS
// session (review finding I4).
//
// The alternative is to give such a client the deployable's own destination.
// It is not built: a refresh from an address a deployable answers at is
// already refused unless a listed client has a callback there
// (WorkScopeForRefresh), so that session would end at its first refresh, and
// which pages are given sessions would stop being the operator's decision.
// Tests: TestABoundClientSignsInOnlyToItsOwnDeployable,
// TestAnUnboundClientIsPlacedByTheCatalog,
// TestAClientTheConfigurationDoesNotListHasNoSessionAtADeployablesAddress,
// TestAProductNameIsNotSpecialToTheEngine.
func WorkScopeForCallback(ctx context.Context, cfg Config, sites WorkSiteCatalog, clientID, redirectURI string) (string, error) {
	client := cfg.FindClient(clientID)
	listed := client != nil && slices.Contains(client.RedirectURIs, redirectURI)
	u, err := url.Parse(redirectURI)
	domain := workHost(clusterDomainOf(cfg))
	if client != nil && client.Site != "" {
		if !listed || err != nil || u.Scheme != "https" || u.User != nil || u.Hostname() == "" {
			return "", ErrWorkHost
		}
		// An installation whose domain is not known gives WorkScopeOfSite an
		// address with no domain, which it refuses.
		return WorkScopeOfSite(ctx, sites, client.Site+"."+domain, callbackHosts(client), workHost(u.Hostname()))
	}
	if err != nil {
		return "", fmt.Errorf("%w: the callback is not an address this server can read", ErrWorkHost)
	}
	if u.Scheme != "https" && u.Scheme != "http" && u.Scheme != "" {
		// A scheme of the client's own. The operating system hands that to
		// an installed application; no page receives it.
		return "", nil
	}
	host := workHost(u.Hostname())
	if host == "" {
		return "", fmt.Errorf("%w: the callback names no host", ErrWorkHost)
	}
	if ip := net.ParseIP(host); ip != nil || host == "localhost" {
		return "", nil
	}
	if (domain != "" && host == frontdoor.OsHost(domain)) || DoorAllowsRedirectURI(ctx, cfg, Doors(), clientID, redirectURI) {
		return "", nil
	}
	site, err := workSite(ctx, sites, host)
	if err != nil {
		return "", err
	}
	if site == nil {
		if domain != "" && strings.HasSuffix(host, "."+domain) {
			// The catalog answered and no deployable is there. That is a
			// refusal, not a failure to find out.
			return "", fmt.Errorf("%w: no deployable answers at %q", ErrWorkHost, host)
		}
		return "", nil
	}
	scope, err := siteWorkScope(site)
	if err != nil || scope == "" {
		// Not a destination, or a site the platform ships, which is MemQL OS.
		return scope, err
	}
	if !listed {
		return "", fmt.Errorf("%w: a deployable answers at %q, and the configuration lists no client with this callback", ErrWorkHost, host)
	}
	return scope, nil
}

// workPlace is what a host is to this installation, as far as a Work
// destination is concerned.
type workPlace int

const (
	// placeShared: no site answers here and the name is not one a site could
	// have under the installation's domain. A role's host (api, identity,
	// utcp), an in-cluster service name, an address, an account door's API.
	// The bearer alone decides what is read.
	placeShared workPlace = iota
	// placeSite: a site answers here, and the scope says which destination
	// that is (empty for a site the platform ships).
	placeSite
	// placeUnclaimed: a name under the installation's domain that is neither
	// a role nor a site. Whatever answers there is not MemQL OS.
	placeUnclaimed
)

// placeOf classifies a host.
//
// THE PLATFORM'S OWN NAMES ARE DECIDED BEFORE THE CATALOG IS ASKED: the role
// hosts and the hosts of the sites the platform ships. MemQL OS opens its
// connection on its own host, so asking the catalog there made every OS
// connection cost a database read and fail when that read failed.
// Test: TestWorkIsRefusedWhenTheCatalogCannotBeRead.
func placeOf(ctx context.Context, sites WorkSiteCatalog, host, installationDomain string) (workPlace, string, error) {
	host, domain := workHost(host), workHost(installationDomain)
	if host == "" || !strings.Contains(host, ".") || net.ParseIP(host) != nil {
		return placeShared, "", nil
	}
	if domain != "" {
		for _, role := range frontdoor.Roles() {
			if host == frontdoor.RoleHost(role, domain) {
				return placeShared, "", nil
			}
		}
		for _, site := range frontdoor.PlatformSites() {
			if host == frontdoor.PlatformSiteHost(site, domain) {
				return placeSite, "", nil
			}
		}
	}
	site, err := workSite(ctx, sites, host)
	if err != nil {
		return placeShared, "", err
	}
	if site != nil {
		scope, err := siteWorkScope(site)
		return placeSite, scope, err
	}
	if domain != "" && strings.HasSuffix(host, "."+domain) {
		return placeUnclaimed, "", nil
	}
	return placeShared, "", nil
}

// WebsocketAdmitsWork decides a signed-in connection by the address it
// arrived at and the destination on its verified bearer.
//
//   - Where a site answers, the session must be for that site and that
//     destination, exactly. An OS session at a deployable, a deployable's at
//     MemQL OS, one deployable's at another and a sandbox's at what the
//     deployable serves are all refused.
//   - At a name under the installation's domain that is neither a role nor a
//     site, an OS session is refused and any other is admitted. Such a name
//     is a product's own front address: the bff has no row saying which
//     deployable it fronts (the declaration is on the identity node), so it
//     holds the one line it can. The bearer still bounds what is read, and
//     the product's own server checks the exact destination
//     (WorkScopeOfSite).
//   - Everywhere else the transport is shared and the bearer alone decides.
//
// THIS IS NOT A BOUNDARY AGAINST THE PERSON WHO HOLDS THE TOKEN. The host is
// whatever the caller connected to, and the API host admits every session.
// What it stops is a page at one destination running on a session minted for
// another, which is what a session from before destinations existed is.
// Test: TestAnOSSessionOpensAConnectionOnlyOnThePlatformsOwnNames.
func WebsocketAdmitsWork(ctx context.Context, sites WorkSiteCatalog, host, installationDomain, tokenScope string) (bool, error) {
	place, scope, err := placeOf(ctx, sites, host, installationDomain)
	if err != nil {
		return false, err
	}
	switch place {
	case placeSite:
		return tokenScope == scope, nil
	case placeUnclaimed:
		return tokenScope != "", nil
	}
	return true, nil
}

// ClientNeedsWorkCallback prevents grants without a proven redirect from minting
// an unscoped session for a hosted deployable. A client that declares its
// deployable always needs one, whatever the catalog can say.
func ClientNeedsWorkCallback(ctx context.Context, cfg Config, sites WorkSiteCatalog, clientID string) (bool, error) {
	c := cfg.FindClient(clientID)
	if c == nil {
		return false, nil
	}
	if c.Site != "" {
		return true, nil
	}
	for _, uri := range c.RedirectURIs {
		scope, err := WorkScopeForCallback(ctx, cfg, sites, clientID, uri)
		if err != nil || scope != "" {
			return true, err
		}
	}
	return false, nil
}

// WorkScopeForRefresh bounds a browser's refresh to the origin it came from.
// A native client presenting an opaque refresh credential without an Origin
// remains bound to the destination in that credential.
//
// An origin where this client has a registered callback expects that
// callback's destination. From any other origin the answer is a refusal or
// the empty destination, and the empty one is given only where MemQL OS
// could be what is asking:
//
//   - a client that declares its deployable is refused: it has no session
//     anywhere but there;
//   - an address registered to such a client is refused, whichever client id
//     was presented;
//   - an address a deployable answers at is refused;
//   - a name under the installation's domain that is neither a role nor a
//     site is refused (see WebsocketAdmitsWork for what such a name is);
//   - an origin the browser withheld (`Origin: null`) is refused. A
//     sandboxed frame sends it, and so does any page that asks with no
//     referrer, which makes it the one value a page can choose: taken for
//     "not https, so a development server", it let a page on a deployable
//     keep refreshing a MemQL OS credential by hiding where it was. A caller
//     that is not a browser sends no Origin at all, and is held to the
//     destination inside its credential;
//   - the platform's own names, an origin that is not https (a development
//     server) and an origin outside the installation that the catalog gives
//     to nobody keep the empty destination.
//
// WITH NO CATALOG THE LAST STEP IS AN ERROR, NOT A PASS. It was skipped when
// the catalog was absent, which answered "MemQL OS" for an origin nothing
// had looked up.
// Test: TestARefreshIsBoundToTheOriginItCameFrom.
func WorkScopeForRefresh(ctx context.Context, cfg Config, sites WorkSiteCatalog, clientID, origin string) (scope *string, requireHosted bool, err error) {
	if origin == "" {
		if clientID == "" {
			return nil, false, nil
		}
		needed, err := ClientNeedsWorkCallback(ctx, cfg, sites, clientID)
		return nil, needed, err
	}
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
	if c := cfg.FindClient(clientID); c != nil && c.Site != "" {
		return nil, false, ErrWorkHost
	}
	if origin == "null" {
		return nil, false, fmt.Errorf("%w: the browser withheld the page's origin", ErrWorkHost)
	}
	if u, e := url.Parse(origin); e == nil && u.Scheme == "https" {
		host := workHost(u.Hostname())
		for i := range cfg.RegisteredClients {
			if c := &cfg.RegisteredClients[i]; c.Site != "" && slices.Contains(callbackHosts(c), host) {
				return nil, false, ErrWorkHost
			}
		}
		place, placed, e := placeOf(ctx, sites, host, clusterDomainOf(cfg))
		if e != nil {
			return nil, false, e
		}
		if place == placeUnclaimed || (place == placeSite && placed != "") {
			return nil, false, ErrWorkHost
		}
	}
	none := ""
	return &none, false, nil
}
