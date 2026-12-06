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

func TestWorkScopeFromRegisteredDeployableCallback(t *testing.T) {
	const domain = "memql.meli.localhost"
	catalog := workCatalog{
		sites: map[string]WorkSite{
			"meli-app." + domain: {ID: "installed-meli", Hostname: "meli-app." + domain, Kind: "spa", Status: "live"},
			"office." + domain:   {ID: "another-install", Hostname: "office." + domain, Kind: "spa", Status: "live"},
		},
		domains: map[string]workBinding{
			"public.example":  {site: "meli-app." + domain},
			"preview.example": {site: "meli-app." + domain, sandbox: true},
		},
	}
	ctx := context.Background()
	for _, test := range []struct {
		client, host, expected string
		fail                   bool
	}{
		{"memql-meli", "meli." + domain, "site:installed-meli:production", false},
		{"memql-meli", "meli-app." + domain, "site:installed-meli:production", false},
		{"memql-meli", "test--meli-app." + domain, "site:installed-meli:sandbox", false},
		{"memql-meli", "public.example", "site:installed-meli:production", false},
		{"memql-meli", "preview.example", "site:installed-meli:sandbox", false},
		{"memql-meli", "office." + domain, "", true},
		{"memql-meli", "missing.example", "", true},
		{"office", "office." + domain, "site:another-install:production", false},
		{"office", "test--office." + domain, "site:another-install:sandbox", false},
		{"shell", "os." + domain, "", false},
	} {
		t.Run(test.client+"/"+test.host, func(t *testing.T) {
			uri := "https://" + test.host + "/auth/callback"
			cfg := Config{BaseURL: "https://identity." + domain, RegisteredClients: []RegisteredClient{{ClientId: test.client, RedirectURIs: []string{uri}}}}
			scope, err := WorkScopeForCallback(ctx, cfg, catalog, test.client, uri)
			if scope != test.expected || (err != nil) != test.fail {
				t.Fatalf("scope=%q, error=%v", scope, err)
			}
			if test.client == "memql-meli" {
				if _, err := WorkScopeForCallback(ctx, cfg, catalog, test.client, uri+"?other"); !errors.Is(err, ErrMeliWorkHost) {
					t.Fatalf("unregistered callback: %v", err)
				}
			}
		})
	}
	if _, err := ResolveMeliWorkScope(ctx, workCatalog{}, "meli."+domain, domain); !errors.Is(err, ErrMeliWorkHost) {
		t.Fatalf("missing Meli site: %v", err)
	}
	if scope, required, err := WorkScopeForWebsocket(ctx, nil, "api."+domain, domain); err != nil || required || scope != "" {
		t.Fatalf("shared API: %q %v %v", scope, required, err)
	}
}

// A node that cannot read the catalog does not know which deployable a host
// is. It must refuse the sign-in, because the answer it would otherwise give
// is the empty destination, and that is MemQL OS.
func TestSignInIsRefusedWhenTheCatalogCannotBeRead(t *testing.T) {
	const domain = "memql.example.test"
	const uri = "https://office." + domain + "/auth/callback"
	cfg := Config{BaseURL: "https://identity." + domain, RegisteredClients: []RegisteredClient{{ClientId: "office", RedirectURIs: []string{uri}}}}
	ctx := context.Background()

	for name, sites := range map[string]WorkSiteCatalog{
		"no catalog on this node": nil,
		"the read failed":         workCatalog{failure: errors.New("database unavailable")},
	} {
		t.Run(name, func(t *testing.T) {
			scope, err := WorkScopeForCallback(ctx, cfg, sites, "office", uri)
			if err == nil || scope != "" {
				t.Fatalf("a deployable's sign-in resolved to %q with no error; it must be refused", scope)
			}
			if scope, required, err := WorkScopeForWebsocket(ctx, sites, "office."+domain, domain); err == nil {
				t.Fatalf("a deployable's connection resolved to %q (required=%v) with no error; it must be refused", scope, required)
			}
		})
	}
}
