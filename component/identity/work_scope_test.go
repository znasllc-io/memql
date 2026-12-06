package identity

import (
	"context"
	"errors"
	"testing"
)

// workCatalog answers as the site catalog does: a deployable by its own name,
// and a live custom domain by the deployable and the destination it is bound
// to. A miss is (nil, nil).
type workCatalog struct {
	sites   map[string]WorkSite
	domains map[string]workBinding
	failure error
}

type workBinding struct {
	site    string
	sandbox bool
}

func (c workCatalog) SiteByHostname(_ context.Context, hostname string) (*WorkSite, error) {
	if c.failure != nil {
		return nil, c.failure
	}
	site, found := c.sites[hostname]
	if !found {
		return nil, nil
	}
	return &site, nil
}

func (c workCatalog) SiteForCustomDomain(_ context.Context, hostname string) (*WorkSite, error) {
	if c.failure != nil {
		return nil, c.failure
	}
	binding, bound := c.domains[hostname]
	if !bound {
		return nil, nil
	}
	site, found := c.sites[binding.site]
	if !found {
		return nil, nil
	}
	if binding.sandbox {
		// The catalog answers a sandbox binding with the site as that name
		// reaches it.
		site.Hostname, site.Sandbox = hostname, true
	}
	return &site, nil
}

// The installation every test below reads: MemQL OS, a product whose client
// is bound to its deployable (`studio`, bound to `studio-app`, which the
// product also serves at a front address of its own, `studio.<domain>`), and
// an ordinary deployable whose client declares nothing (`office`).
const workDomain = "memql.example.test"

const (
	studioProduction = "site:installed-studio:production"
	studioSandbox    = "site:installed-studio:sandbox"
	officeProduction = "site:installed-office:production"
	officeSandbox    = "site:installed-office:sandbox"
)

func installedSites() workCatalog {
	return workCatalog{
		sites: map[string]WorkSite{
			"os." + workDomain:         {ID: "os", Hostname: "os." + workDomain, Kind: "spa", Status: "live", SystemOwned: true},
			"vscode." + workDomain:     {ID: "vscode", Hostname: "vscode." + workDomain, Kind: "static", Status: "live", SystemOwned: true},
			"studio-app." + workDomain: {ID: "installed-studio", Hostname: "studio-app." + workDomain, Kind: "spa", Status: "live"},
			"office." + workDomain:     {ID: "installed-office", Hostname: "office." + workDomain, Kind: "spa", Status: "live"},
			// A deployable with no address yet. Its row has an empty
			// hostname, which is what a read by an empty hostname matches.
			"": {ID: "unnamed", Kind: "spa", Status: "live"},
		},
		domains: map[string]workBinding{
			"public.example":  {site: "studio-app." + workDomain},
			"preview.example": {site: "studio-app." + workDomain, sandbox: true},
		},
	}
}

func callbackOf(host string) string { return "https://" + host + "/auth/callback" }

// workConfig registers the three clients, each with the callbacks given.
func workConfig(studio, office []string) Config {
	return Config{
		BaseURL: "https://identity." + workDomain,
		RegisteredClients: []RegisteredClient{
			{ClientId: "shell", RedirectURIs: []string{callbackOf("os." + workDomain)}},
			{ClientId: "studio", Site: "studio-app", RedirectURIs: studio},
			{ClientId: "office", RedirectURIs: office},
		},
	}
}

// A client that declares its deployable signs in to that deployable and to
// nothing else. Where the catalog knows the address the callback is on, the
// catalog decides, and it must be the same deployable. An address under the
// installation's domain that the catalog gives to nobody is the product's own
// front address and serves what the deployable serves. Every other outcome is
// a refusal: no path leaves this client with a session for MemQL OS.
func TestABoundClientSignsInOnlyToItsOwnDeployable(t *testing.T) {
	ctx := context.Background()
	for _, test := range []struct {
		name, uri, expected string
		refused             bool
	}{
		{"its front address", callbackOf("studio." + workDomain), studioProduction, false},
		{"the deployable's own address", callbackOf("studio-app." + workDomain), studioProduction, false},
		{"the deployable's sandbox", callbackOf("test--studio-app." + workDomain), studioSandbox, false},
		{"a custom domain bound to what it serves", callbackOf("public.example"), studioProduction, false},
		{"a custom domain bound to its sandbox", callbackOf("preview.example"), studioSandbox, false},
		{"another deployable's address", callbackOf("office." + workDomain), "", true},
		{"MemQL OS's address", callbackOf("os." + workDomain), "", true},
		{"a name outside the installation the catalog does not know", callbackOf("missing.example"), "", true},
		{"a sandbox-form name of no deployable", callbackOf("test--nothing." + workDomain), "", true},
		{"a loopback callback", "http://127.0.0.1/callback", "", true},
		{"a callback that is not https", "http://studio." + workDomain + "/auth/callback", "", true},
		// The catalog knows the next two addresses, so nothing but the rule
		// about the callback's own form refuses them.
		{"the deployable's own address over plain http", "http://studio-app." + workDomain + "/auth/callback", "", true},
		{"the deployable's own address behind a user name", "https://os." + workDomain + "@studio-app." + workDomain + "/auth/callback", "", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := workConfig([]string{test.uri}, nil)
			scope, err := WorkScopeForCallback(ctx, cfg, installedSites(), "studio", test.uri)
			if scope != test.expected {
				t.Fatalf("scope = %q, want %q (error %v)", scope, test.expected, err)
			}
			if test.refused != errors.Is(err, ErrWorkHost) {
				t.Fatalf("error = %v, refused must be %v", err, test.refused)
			}
			// The registration is exact. A callback that only resembles a
			// registered one is refused, never treated as an OS sign-in.
			if scope, err := WorkScopeForCallback(ctx, cfg, installedSites(), "studio", test.uri+"?other"); !errors.Is(err, ErrWorkHost) || scope != "" {
				t.Fatalf("an unregistered callback resolved to %q, %v", scope, err)
			}
		})
	}

	t.Run("a deployable that is not installed", func(t *testing.T) {
		uri := callbackOf("studio." + workDomain)
		scope, err := WorkScopeForCallback(ctx, workConfig([]string{uri}, nil), workCatalog{}, "studio", uri)
		if !errors.Is(err, ErrWorkHost) || scope != "" {
			t.Fatalf("scope = %q, error = %v", scope, err)
		}
	})

	t.Run("a deployable that is not serving yet", func(t *testing.T) {
		catalog := installedSites()
		draft := catalog.sites["studio-app."+workDomain]
		draft.Status = "draft"
		catalog.sites["studio-app."+workDomain] = draft
		uri := callbackOf("studio." + workDomain)
		if scope, err := WorkScopeForCallback(ctx, workConfig([]string{uri}, nil), catalog, "studio", uri); !errors.Is(err, ErrWorkHost) || scope != "" {
			t.Fatalf("the front address of a draft resolved to %q, %v", scope, err)
		}
		// Its sandbox is where a draft is exercised.
		uri = callbackOf("test--studio-app." + workDomain)
		if scope, err := WorkScopeForCallback(ctx, workConfig([]string{uri}, nil), catalog, "studio", uri); err != nil || scope != studioSandbox {
			t.Fatalf("the sandbox of a draft resolved to %q, %v", scope, err)
		}
	})

	t.Run("an installation whose domain is not known", func(t *testing.T) {
		uri := callbackOf("studio." + workDomain)
		cfg := workConfig([]string{uri}, nil)
		cfg.BaseURL = ""
		if scope, err := WorkScopeForCallback(ctx, cfg, installedSites(), "studio", uri); !errors.Is(err, ErrWorkHost) || scope != "" {
			t.Fatalf("scope = %q, error = %v", scope, err)
		}
	})

	// A grant with no callback to prove where it came from (the device grant)
	// is refused for a bound client, whatever the catalog can or cannot say.
	for name, sites := range map[string]WorkSiteCatalog{"with the catalog": installedSites(), "with no catalog": nil} {
		needs, err := ClientNeedsWorkCallback(ctx, workConfig([]string{"http://127.0.0.1/callback"}, nil), sites, "studio")
		if err != nil || !needs {
			t.Fatalf("%s: a bound client needs its callback; got %v, %v", name, needs, err)
		}
	}
}

// A client that declares nothing is placed by the catalog alone.
func TestAnUnboundClientIsPlacedByTheCatalog(t *testing.T) {
	ctx := context.Background()
	for _, test := range []struct {
		name, client, uri, expected string
		refused                     bool
	}{
		{"a deployable's own address", "office", callbackOf("office." + workDomain), officeProduction, false},
		{"a deployable's sandbox", "office", callbackOf("test--office." + workDomain), officeSandbox, false},
		{"MemQL OS", "shell", callbackOf("os." + workDomain), "", false},
		{"a native client's loopback callback", "office", "http://127.0.0.1/callback", "", false},
		{"a name outside the installation that is nobody's", "office", callbackOf("elsewhere.example"), "", false},
		// Answering the empty destination here would sign a person in to
		// MemQL OS from an address under the installation's own domain that
		// is not the OS. The catalog answered, so this is a refusal and not a
		// failure to find out: trying again changes nothing.
		{"a name under the installation's domain that is nobody's", "office", callbackOf("unclaimed." + workDomain), "", true},
		// The scheme and a user name in front do not change who answers at an
		// address. Both used to answer the empty destination.
		{"a deployable's address over plain http", "office", "http://office." + workDomain + "/auth/callback", officeProduction, false},
		{"a deployable's address behind a user name", "office", "https://os." + workDomain + "@office." + workDomain + "/auth/callback", officeProduction, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			cfg := workConfig(nil, []string{test.uri})
			scope, err := WorkScopeForCallback(ctx, cfg, installedSites(), test.client, test.uri)
			if scope != test.expected || (err != nil) != test.refused || errors.Is(err, ErrWorkHost) != test.refused {
				t.Fatalf("scope = %q, error = %v", scope, err)
			}
		})
	}

	// THE CONFIGURATION VOUCHES FOR A CALLBACK, NOT FOR A CLIENT. A listed
	// client presenting a deployable's address it has not registered is
	// refused there like a client nobody listed. A native client's loopback
	// callback is registered without a port and presented with the one it was
	// given, and needs no vouching: it is no deployable's address.
	native := workConfig(nil, []string{"http://127.0.0.1/callback"})
	if scope, err := WorkScopeForCallback(ctx, native, installedSites(), "office", callbackOf("office."+workDomain)); scope != "" || !errors.Is(err, ErrWorkHost) {
		t.Fatalf("a callback the client has not registered resolved to %q, %v", scope, err)
	}
	if scope, err := WorkScopeForCallback(ctx, native, installedSites(), "office", "http://127.0.0.1:53211/callback"); scope != "" || err != nil {
		t.Fatalf("a native client's callback on its own port resolved to %q, %v", scope, err)
	}

	needs, err := ClientNeedsWorkCallback(ctx, workConfig(nil, []string{"http://127.0.0.1/callback"}), installedSites(), "office")
	if err != nil || needs {
		t.Fatalf("a native client was held to a deployable's callback: %v, %v", needs, err)
	}
	needs, err = ClientNeedsWorkCallback(ctx, workConfig(nil, []string{callbackOf("office." + workDomain)}), installedSites(), "office")
	if err != nil || !needs {
		t.Fatalf("a deployable's client was let past its callback: %v, %v", needs, err)
	}
}

// A CLIENT THE CONFIGURATION DOES NOT LIST IS PLACED BY THE CATALOG TOO. A
// client that registered itself (dynamic registration) and a built-in one are
// not in the configuration. Answering the empty destination for every
// callback of theirs handed a page at a deployable's address a MemQL OS
// session: anybody may register a client whose callback is that address
// (review finding I4). The address decides, whoever registered the client and
// whether the callback is https or the http that the front door upgrades.
// A CLIENT THE CONFIGURATION DOES NOT LIST HAS NO SESSION AT A DEPLOYABLE'S
// ADDRESS. A client that registered itself and a client the engine ships are
// in no operator's list, and every callback of theirs used to answer the
// empty destination, which is MemQL OS: a page a deployable serves could
// register a client, take the code at its own address and hold a MemQL OS
// session (review finding I4).
//
// The callback's address decides now, for every client. Where a deployable
// answers, only a client the configuration lists with exactly that callback
// is given the deployable's destination, and anybody else is refused. The
// empty destination is left for the addresses that are MemQL OS's, a native
// client's, or outside the installation and nobody's. An address that cannot
// be read is refused: a browser and this server do not read every malformed
// address the same way, so "could not tell" is never answered as MemQL OS.
func TestAClientTheConfigurationDoesNotListHasNoSessionAtADeployablesAddress(t *testing.T) {
	ctx := context.Background()
	office := "office." + workDomain
	for _, test := range []struct {
		name, uri string
		refused   bool
	}{
		{"a deployable's own address", callbackOf(office), true},
		{"a deployable's sandbox", callbackOf("test--" + office), true},
		{"a deployable's live custom domain", callbackOf("public.example"), true},
		{"a custom domain bound to a deployable's sandbox", callbackOf("preview.example"), true},
		{"a deployable's address over plain http", "http://" + office + "/auth/callback", true},
		{"a deployable's address behind a user name", "https://os." + workDomain + "@" + office + "/auth/callback", true},
		{"a deployable's address with the scheme left to the browser", "//" + office + "/auth/callback", true},
		{"a deployable's address in capitals, with a final dot and a port", "https://OFFICE." + workDomain + ".:8443/auth/callback", true},
		{"a name under the installation's domain that is nobody's", callbackOf("unclaimed." + workDomain), true},
		// A browser reads the next two as the deployable's address. This
		// server reads no host in the first and cannot read the second.
		{"a web address this server reads no host in", "https:/" + office + "/auth/callback", true},
		{"an address this server cannot read", "https://" + office + "\\@elsewhere.example/auth/callback", true},
		{"MemQL OS", callbackOf("os." + workDomain), false},
		{"the platform's editor page", callbackOf("vscode." + workDomain), false},
		{"a native client's loopback callback", "http://127.0.0.1:53211/callback", false},
		{"a native client's loopback callback by name", "http://localhost:53211/callback", false},
		{"a native client's loopback callback over IPv6", "http://[::1]:53211/callback", false},
		{"a native client's own scheme", "vscode://memql.memql/callback", false},
		{"a native client's own scheme, whatever follows it", "notes://" + office + "/auth/callback", false},
		{"a name outside the installation that is nobody's", callbackOf("elsewhere.example"), false},
	} {
		t.Run(test.name, func(t *testing.T) {
			for _, client := range []string{"registered-itself", BuiltinClientVSCode} {
				scope, err := WorkScopeForCallback(ctx, workConfig(nil, nil), installedSites(), client, test.uri)
				if scope != "" || (err != nil) != test.refused || errors.Is(err, ErrWorkHost) != test.refused {
					t.Fatalf("%s: scope = %q, error = %v", client, scope, err)
				}
			}
		})
	}

	// THE CATALOG IS ASKED ONLY WHERE IT COULD CHANGE THE ANSWER, AND WITH NONE
	// TO ASK THE ANSWER IS AN ERROR. A native client's callback and MemQL OS's
	// own are decided without it. An address that could be a deployable's is
	// not answered as MemQL OS there, and it is not a refusal either: nothing
	// was found out, so the caller is told to try again.
	for _, uri := range []string{
		"http://127.0.0.1:53211/callback", "http://localhost:53211/callback", "http://[::1]:53211/callback",
		"vscode://memql.memql/callback", callbackOf("os." + workDomain),
	} {
		if scope, err := WorkScopeForCallback(ctx, workConfig(nil, nil), nil, "registered-itself", uri); scope != "" || err != nil {
			t.Fatalf("with no catalog %q resolved to %q, %v", uri, scope, err)
		}
	}
	for _, uri := range []string{callbackOf(office), callbackOf("elsewhere.example")} {
		scope, err := WorkScopeForCallback(ctx, workConfig(nil, nil), nil, "registered-itself", uri)
		if scope != "" || err == nil || errors.Is(err, ErrWorkHost) {
			t.Fatalf("with no catalog %q resolved to %q, %v", uri, scope, err)
		}
	}
}

// The engine knows no product. An installation may name a site and a client
// anything at all, and they are placed by the catalog and by what the client
// declares, as every other one is. This installation's happen to carry the
// names of a product that once had rules of its own here.
func TestAProductNameIsNotSpecialToTheEngine(t *testing.T) {
	ctx := context.Background()
	const theirs = "site:someone-elses:production"
	catalog := workCatalog{sites: map[string]WorkSite{
		"meli." + workDomain: {ID: "someone-elses", Hostname: "meli." + workDomain, Kind: "spa", Status: "live"},
	}}
	uri := callbackOf("meli." + workDomain)
	cfg := Config{BaseURL: "https://identity." + workDomain, RegisteredClients: []RegisteredClient{
		{ClientId: "memql-meli", RedirectURIs: []string{uri, "http://127.0.0.1/callback"}},
	}}

	scope, err := WorkScopeForCallback(ctx, cfg, catalog, "memql-meli", uri)
	if err != nil || scope != theirs {
		t.Fatalf("the callback resolved to %q, %v; want the site the catalog names, %q", scope, err, theirs)
	}
	if scope, err := WorkScopeForCallback(ctx, cfg, catalog, "memql-meli", "http://127.0.0.1/callback"); err != nil || scope != "" {
		t.Fatalf("a client that declares no deployable was refused its loopback callback: %q, %v", scope, err)
	}
	admitted, err := WebsocketAdmitsWork(ctx, catalog, "meli."+workDomain, workDomain, theirs)
	if err != nil || !admitted {
		t.Fatalf("the site's own session was refused its connection: %v, %v", admitted, err)
	}
	expected, _, err := WorkScopeForRefresh(ctx, cfg, catalog, "", "https://meli."+workDomain)
	if err != nil || expected == nil || *expected != theirs {
		t.Fatalf("the refresh expected %v, %v; want %q", expected, err, theirs)
	}

	native := Config{BaseURL: cfg.BaseURL, RegisteredClients: []RegisteredClient{
		{ClientId: "memql-meli", RedirectURIs: []string{"http://127.0.0.1/callback"}},
	}}
	if needs, err := ClientNeedsWorkCallback(ctx, native, catalog, "memql-meli"); err != nil || needs {
		t.Fatalf("a native client was held to a deployable's callback because of its name: %v, %v", needs, err)
	}
}

// The browser's refresh credential is one cookie on the identity service,
// presented from whichever origin asks. The destination a refresh may be for
// is decided by the origin it came from, so the cookie cannot carry a session
// from one destination to another.
func TestARefreshIsBoundToTheOriginItCameFrom(t *testing.T) {
	ctx := context.Background()
	cfg := workConfig(
		[]string{callbackOf("studio." + workDomain), callbackOf("test--studio-app." + workDomain), callbackOf("unverified.example")},
		[]string{callbackOf("office." + workDomain)},
	)
	expect := func(scope string) *string { return &scope }

	for _, test := range []struct {
		name, client, origin string
		expected             *string
		hosted, refused      bool
	}{
		// No origin: a native client presenting its own credential. The
		// destination in the credential stands; a client of a deployable must
		// present one that has a destination.
		{"no origin, no client", "", "", nil, false, false},
		{"no origin, the OS's client", "shell", "", nil, false, false},
		{"no origin, a bound client", "studio", "", nil, true, false},
		{"no origin, a deployable's client", "office", "", nil, true, false},

		{"MemQL OS", "", "https://os." + workDomain, expect(""), false, false},
		{"a bound client's front address", "", "https://studio." + workDomain, expect(studioProduction), false, false},
		{"a bound client's front address, naming itself", "studio", "https://studio." + workDomain, expect(studioProduction), false, false},
		{"a bound client's sandbox", "", "https://test--studio-app." + workDomain, expect(studioSandbox), false, false},
		{"a deployable", "", "https://office." + workDomain, expect(officeProduction), false, false},

		// The cases the cookie makes possible, each of which would hand an OS
		// session to a page that is not MemQL OS.
		{"another client id, from a bound client's front address", "shell", "https://studio." + workDomain, nil, false, true},
		{"a bound client, from MemQL OS", "studio", "https://os." + workDomain, nil, false, true},
		{"a bound client, from another deployable", "studio", "https://office." + workDomain, nil, false, true},
		{"a deployable's address with no callback registered there", "", "https://studio-app." + workDomain, nil, false, true},
		{"another client id, from a deployable", "shell", "https://office." + workDomain, nil, false, true},
		{"a name under the installation's domain that is nobody's", "", "https://unclaimed." + workDomain, nil, false, true},
		{"another client id, from a bound client's address the catalog does not know", "shell", "https://unverified.example", nil, false, true},

		// A browser that withholds where the page is sends `Origin: null`: a
		// sandboxed frame, and any page that asks with no referrer. It cannot
		// be placed, and it is the one value a page can choose, so it is
		// refused and never taken for MemQL OS.
		{"an origin the browser withheld", "", "null", nil, false, true},
		{"an origin the browser withheld, naming the OS's client", "shell", "null", nil, false, true},
		{"an origin the browser withheld, naming a bound client", "studio", "null", nil, false, true},

		// The platform's own names, and origins that are no site of this
		// installation, keep the OS session they always had.
		{"the identity service's own pages", "", "https://identity." + workDomain, expect(""), false, false},
		{"a development server", "", "http://localhost:8080", expect(""), false, false},
		{"an origin outside the installation that is nobody's", "", "https://elsewhere.example", expect(""), false, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			scope, hosted, err := WorkScopeForRefresh(ctx, cfg, installedSites(), test.client, test.origin)
			if test.refused {
				if !errors.Is(err, ErrWorkHost) || scope != nil {
					t.Fatalf("expected %v, hosted %v, error %v; the refresh must be refused", scope, hosted, err)
				}
				return
			}
			if err != nil || hosted != test.hosted {
				t.Fatalf("hosted = %v, error = %v", hosted, err)
			}
			if (scope == nil) != (test.expected == nil) || (scope != nil && *scope != *test.expected) {
				t.Fatalf("expected destination = %v, want %v", scope, test.expected)
			}
		})
	}
}

// A signed-in connection is admitted by the address it arrives at. Where a
// site answers, the session must be for that site and that destination. An OS
// session, which has no destination, is accepted only on the platform's own
// names: anywhere else under the installation's domain it is a session that
// was minted for one place being used at another.
func TestAnOSSessionOpensAConnectionOnlyOnThePlatformsOwnNames(t *testing.T) {
	ctx := context.Background()
	for _, test := range []struct {
		name, host, scope string
		admitted          bool
	}{
		{"the API, an OS session", "api." + workDomain, "", true},
		{"the API, a deployable's session", "api." + workDomain, officeProduction, true},
		{"MemQL OS, an OS session", "os." + workDomain, "", true},
		{"MemQL OS, a deployable's session", "os." + workDomain, officeProduction, false},

		{"a deployable, its own session", "office." + workDomain, officeProduction, true},
		{"a deployable, its own session, with a port", "office." + workDomain + ":8443", officeProduction, true},
		{"a deployable, an OS session", "office." + workDomain, "", false},
		{"a deployable, its sandbox's session", "office." + workDomain, officeSandbox, false},
		{"a deployable, another deployable's session", "office." + workDomain, studioProduction, false},
		{"a sandbox, its own session", "test--office." + workDomain, officeSandbox, true},
		{"a sandbox, what the deployable serves", "test--office." + workDomain, officeProduction, false},
		{"a custom domain, its deployable's session", "public.example", studioProduction, true},
		{"a custom domain, an OS session", "public.example", "", false},

		// A product's own front address: under the installation's domain, no
		// role, no site. The bff cannot say which deployable it fronts, so it
		// holds only the line it can: no OS session here.
		{"a front address, an OS session", "studio." + workDomain, "", false},
		{"a front address, a deployable's session", "studio." + workDomain, studioProduction, true},

		// Names no site answers at and that are not under the installation's
		// domain are shared transports; the bearer alone decides what is read.
		{"an in-cluster service name", "bff-http.memql.svc.cluster.local:8085", "", true},
		{"a bare service name", "bff-http:8085", "", true},
		{"an address", "10.42.0.7:8085", "", true},
		{"an account door's API", "api.client.example", "", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			admitted, err := WebsocketAdmitsWork(ctx, installedSites(), test.host, workDomain, test.scope)
			if err != nil || admitted != test.admitted {
				t.Fatalf("admitted = %v, error = %v; want %v", admitted, err, test.admitted)
			}
		})
	}
}

// A node that cannot read the catalog does not know which deployable a host
// is. It must refuse, because the answer it would otherwise give is the empty
// destination, and that is MemQL OS.
func TestWorkIsRefusedWhenTheCatalogCannotBeRead(t *testing.T) {
	ctx := context.Background()
	cfg := workConfig([]string{callbackOf("studio." + workDomain)}, []string{callbackOf("office." + workDomain)})
	failure := errors.New("database unavailable")

	for name, sites := range map[string]WorkSiteCatalog{
		"no catalog on this node": nil,
		"the read failed":         workCatalog{failure: failure},
	} {
		t.Run(name, func(t *testing.T) {
			for _, client := range []string{"office", "studio"} {
				uri := cfg.FindClient(client).RedirectURIs[0]
				scope, err := WorkScopeForCallback(ctx, cfg, sites, client, uri)
				if err == nil || scope != "" {
					t.Fatalf("%s: a deployable's sign-in resolved to %q with no error", client, scope)
				}
				// A catalog that could not be read is not a wrong address:
				// the person is told to try again, not that they may not.
				if errors.Is(err, ErrWorkHost) {
					t.Fatalf("%s: an unreadable catalog was reported as a refusal: %v", client, err)
				}
			}
			if admitted, err := WebsocketAdmitsWork(ctx, sites, "office."+workDomain, workDomain, officeProduction); err == nil || admitted {
				t.Fatalf("a deployable's connection was decided (%v) with no catalog", admitted)
			}
			// The shared cookie, from an origin with no callback registered:
			// without the catalog nothing says this is not a deployable.
			if scope, _, err := WorkScopeForRefresh(ctx, cfg, sites, "", "https://elsewhere.example"); err == nil || scope != nil {
				t.Fatalf("a refresh from an unplaced origin expected %v with no catalog", scope)
			}
		})
	}

	// What needs no catalog still works without one: the platform's own
	// names are decided before it is asked.
	if admitted, err := WebsocketAdmitsWork(ctx, nil, "api."+workDomain, workDomain, ""); err != nil || !admitted {
		t.Fatalf("the API refused an OS session with no catalog: %v, %v", admitted, err)
	}
	if scope, _, err := WorkScopeForRefresh(ctx, cfg, nil, "", "https://os."+workDomain); err != nil || scope == nil || *scope != "" {
		t.Fatalf("MemQL OS could not refresh with no catalog: %v, %v", scope, err)
	}
	if scope, _, err := WorkScopeForRefresh(ctx, cfg, nil, "", "https://identity."+workDomain); err != nil || scope == nil || *scope != "" {
		t.Fatalf("the identity service's own pages could not refresh with no catalog: %v, %v", scope, err)
	}
}

// WorkScopeOfSite is what a product's own server asks for a request that
// reached it: the destination of ITS deployable as that address reaches it.
// It names its deployable and the front addresses it serves itself.
func TestAProductsServerPlacesARequestOnItsOwnDeployable(t *testing.T) {
	ctx := context.Background()
	site := "studio-app." + workDomain
	fronts := []string{"studio." + workDomain}

	for _, test := range []struct {
		name, host, expected string
		refused              bool
	}{
		{"the deployable's own address", site, studioProduction, false},
		{"the same, as a request carries it", "Studio-App." + workDomain + ":443", studioProduction, false},
		{"its sandbox", "test--" + site, studioSandbox, false},
		{"its front address", "studio." + workDomain, studioProduction, false},
		{"a custom domain bound to what it serves", "public.example", studioProduction, false},
		{"a custom domain bound to its sandbox", "preview.example", studioSandbox, false},
		{"another deployable", "office." + workDomain, "", true},
		{"MemQL OS", "os." + workDomain, "", true},
		{"a front address it did not declare", "other." + workDomain, "", true},
		{"a name outside the installation the catalog does not know", "missing.example", "", true},
		{"no host", "", "", true},
	} {
		t.Run(test.name, func(t *testing.T) {
			scope, err := WorkScopeOfSite(ctx, installedSites(), site, fronts, test.host)
			if scope != test.expected || test.refused != errors.Is(err, ErrWorkHost) {
				t.Fatalf("scope = %q, error = %v", scope, err)
			}
			// AN EMPTY NAME IS NOBODY'S. A product that could not read its
			// own address asks with none, and a request can arrive with no
			// host. The catalog must not be asked about an empty name: a
			// deployable that has no address yet is what answers to it.
			for _, named := range []string{"", "." + workDomain} {
				if scope, err := WorkScopeOfSite(ctx, installedSites(), named, fronts, test.host); scope != "" || !errors.Is(err, ErrWorkHost) {
					t.Fatalf("a deployable named %q resolved %q to %q, %v", named, test.host, scope, err)
				}
			}
		})
	}

	// The catalog outranks the declaration: a front address the catalog gives
	// to another deployable is that deployable's, whatever was declared.
	if scope, err := WorkScopeOfSite(ctx, installedSites(), site, []string{"office." + workDomain}, "office."+workDomain); !errors.Is(err, ErrWorkHost) || scope != "" {
		t.Fatalf("a declared front address took another deployable's name: %q, %v", scope, err)
	}
	// A front address is a sibling of the deployable under the installation's
	// domain. A name outside it must be a custom domain the catalog verified,
	// and a sandbox-form name is never what the deployable serves.
	for _, front := range []string{"missing.example", "test--studio." + workDomain, "deep.studio." + workDomain} {
		if scope, err := WorkScopeOfSite(ctx, installedSites(), site, []string{front}, front); !errors.Is(err, ErrWorkHost) || scope != "" {
			t.Fatalf("%s was accepted as a front address: %q, %v", front, scope, err)
		}
	}
	// The deployable is named by its own address. A custom domain is a way in
	// to it, not its name: naming it by one would make every name beside that
	// domain a candidate front address.
	for _, name := range []string{"preview.example", "public.example"} {
		if scope, err := WorkScopeOfSite(ctx, installedSites(), name, []string{"beside.example"}, name); !errors.Is(err, ErrWorkHost) || scope != "" {
			t.Fatalf("the custom domain %s was taken for the deployable's own address: %q, %v", name, scope, err)
		}
	}
	if scope, err := WorkScopeOfSite(ctx, workCatalog{}, site, fronts, site); !errors.Is(err, ErrWorkHost) || scope != "" {
		t.Fatalf("a deployable that is not installed resolved to %q, %v", scope, err)
	}
	failure := errors.New("database unavailable")
	if _, err := WorkScopeOfSite(ctx, workCatalog{failure: failure}, site, fronts, site); !errors.Is(err, failure) {
		t.Fatalf("an unreadable catalog answered %v", err)
	}
	if _, err := WorkScopeOfSite(ctx, nil, site, fronts, site); !errors.Is(err, ErrNoWorkSiteCatalog) {
		t.Fatalf("no catalog answered %v", err)
	}
}

// The sites the platform ships are MemQL OS, every one of them: a session
// there is the session a person has always had. The editor's page is one. It
// registers no client, so when it was treated as a deployable with a
// destination of its own nothing could sign in to it and a refresh from its
// origin was refused.
func TestThePlatformsOwnSitesAreMemQLOS(t *testing.T) {
	ctx := context.Background()
	cfg := workConfig(nil, nil)
	for _, name := range []string{"os", "vscode"} {
		host := name + "." + workDomain
		for label, sites := range map[string]WorkSiteCatalog{"the catalog": installedSites(), "no catalog": nil} {
			if admitted, err := WebsocketAdmitsWork(ctx, sites, host, workDomain, ""); err != nil || !admitted {
				t.Fatalf("%s, %s: an OS session was refused its connection: %v, %v", host, label, admitted, err)
			}
			if admitted, err := WebsocketAdmitsWork(ctx, sites, host, workDomain, officeProduction); err != nil || admitted {
				t.Fatalf("%s, %s: a deployable's session was admitted: %v, %v", host, label, admitted, err)
			}
			scope, _, err := WorkScopeForRefresh(ctx, cfg, sites, "", "https://"+host)
			if err != nil || scope == nil || *scope != "" {
				t.Fatalf("%s, %s: a refresh expected %v, %v; want MemQL OS", host, label, scope, err)
			}
		}
	}

	// Asked of the catalog, as a callback is, the answer is the same.
	uri := callbackOf("vscode." + workDomain)
	scope, err := WorkScopeForCallback(ctx, workConfig(nil, []string{uri}), installedSites(), "office", uri)
	if err != nil || scope != "" {
		t.Fatalf("a callback on a platform site resolved to %q, %v", scope, err)
	}
	// A platform site has no sandbox, and one that is not serving is nowhere.
	if admitted, err := WebsocketAdmitsWork(ctx, installedSites(), "test--os."+workDomain, workDomain, ""); err != nil || admitted {
		t.Fatalf("an OS session was admitted at a sandbox name of the OS: %v, %v", admitted, err)
	}
	if scope, err := siteWorkScope(&WorkSite{ID: "vscode", Kind: "static", Status: "disabled", SystemOwned: true}); !errors.Is(err, ErrWorkHost) || scope != "" {
		t.Fatalf("a platform site that is not serving resolved to %q, %v", scope, err)
	}
}
