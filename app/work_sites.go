package app

import (
	"context"

	"github.com/znasllc-io/memql/component/edge"
	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/memql"
)

// WorkSites is the site catalog as component/identity asks it when it decides
// which Work destination a sign-in, a refresh or a WebSocket upgrade is for
// (component/identity/work_scope.go).
//
// WHY IT LIVES HERE. The catalog's reads are component/edge's, and
// component/identity can import neither that package (its tests import
// identity's web pages, so the import closes a cycle) nor its module (identity
// is a module of its own that does not require the root module). This package
// may import both, so the adapter is here: the identity node puts it on its
// HTTP server, the bff on the WebSocket bridge, and a product's authenticated
// routes call it for the host a request arrived on.
//
// A NIL ENGINE IS NO CATALOG, AND THE NIL IS UNTYPED. The parameter is the
// concrete engine type so the check below can see a nil one: an interface
// holding a nil *MemQLEngine is not nil to its caller, and the first sign-in
// would panic inside it. With no catalog identity refuses every host it has to
// look up (identity.ErrNoWorkSiteCatalog); it never answers the empty
// destination, which is MemQL OS.
// Test: TestWorkSitesOnANodeWithNoEngineRefuseTheSignIn.
func WorkSites(engine *memql.MemQLEngine) identity.WorkSiteCatalog {
	if engine == nil {
		return nil
	}
	return workSitesOver(engine)
}

// workSitesOver is WorkSites for anything that executes a query, which is what
// lets a test put an engine holding only the catalog's rows behind it.
func workSitesOver(engine identity.EngineExecutor) identity.WorkSiteCatalog {
	return workSites{catalog: edge.NewEngineExecutor(freshSiteReads{engine})}
}

// freshSiteReads sends every catalog read past this node's result cache.
//
// A destination is decided once and then lives as long as the session: the
// site's id goes into the token and the refresh credential. The result cache
// can still hold a site as it was before it was archived, or a custom domain
// before it was removed, so a sign-in served from it could mint a session for
// a destination that no longer exists at that name. The edge's own serving
// path keeps its cached reads; this is only the sign-in decision.
// Test: TestWorkSitesResolveADeployableThroughTheCatalog.
type freshSiteReads struct{ engine identity.EngineExecutor }

func (f freshSiteReads) Execute(ctx context.Context, query string) (any, error) {
	return f.engine.Execute(memql.ContextWithFreshRead(ctx), query)
}

type workSites struct{ catalog edge.QueryExecutor }

func (w workSites) SiteByHostname(ctx context.Context, hostname string) (*identity.WorkSite, error) {
	site, err := w.catalog.SiteByHostname(ctx, hostname)
	return workSiteOf(site), err
}

func (w workSites) SiteForCustomDomain(ctx context.Context, hostname string) (*identity.WorkSite, error) {
	site, err := w.catalog.SiteForCustomDomain(ctx, hostname)
	return workSiteOf(site), err
}

// workSiteOf keeps the fields a destination is decided from. The edge marks a
// site reached through a custom domain bound to its sandbox as
// StorefrontTesting; that is the Sandbox identity reads.
func workSiteOf(site *edge.Site) *identity.WorkSite {
	if site == nil {
		return nil
	}
	return &identity.WorkSite{
		ID: site.ID, Hostname: site.Hostname, Kind: site.Kind, Status: site.Status,
		SystemOwned: site.SystemOwned, Sandbox: site.StorefrontTesting,
	}
}
