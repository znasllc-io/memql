package app

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/identity"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
)

// siteRows is an engine holding the catalog's rows, answering the three named
// reads the catalog issues. It records every read that arrived without the
// fresh-read mark.
type siteRows struct {
	rows  map[string]map[string]any
	stale []string
}

func (s *siteRows) Execute(ctx context.Context, query string) (*memql.ExecuteResult, error) {
	if !memql.FreshReadFromContext(ctx) {
		s.stale = append(s.stale, query)
	}
	if row := s.rows[query]; row != nil {
		return memql.NewResultWithOutput(row), nil
	}
	return memql.NewResultWithOutput([]any{}), nil
}

func (s *siteRows) site(id, host string) {
	row := map[string]any{"id": "v1:platform:site:" + id, "hostname": host, "kind": "spa", "status": "live"}
	s.rows[fmt.Sprintf("query siteByHostname(hostname: %s)", langparser.QuoteString(host))] = row
	s.rows[fmt.Sprintf("query siteById(siteId: %s)", langparser.QuoteString(id))] = row
}

func (s *siteRows) customDomain(host, siteId, destination string) {
	s.rows[fmt.Sprintf("query liveCustomDomainByHostname(hostname: %s)", langparser.QuoteString(host))] = map[string]any{"siteId": siteId, "destination": destination}
}

// The identity node decides which Work destination a sign-in is for from the
// site catalog, and the catalog's reads belong to component/edge, which
// component/identity cannot import (identity.WorkSiteCatalog says why). This
// is the hop between them: a host, through the adapter, through the catalog's
// own queries, back to the destination the session is minted for.
func TestWorkSitesResolveADeployableThroughTheCatalog(t *testing.T) {
	const domain = "memql.example.test"
	engine := &siteRows{rows: map[string]map[string]any{}}
	engine.site("6a1f0c", "office."+domain)
	engine.customDomain("office.example", "6a1f0c", "serving")
	engine.customDomain("preview.example", "6a1f0c", "sandbox")
	sites := workSitesOver(engine)
	ctx := context.Background()

	for host, expected := range map[string]string{
		"office." + domain:       "site:6a1f0c:production",
		"test--office." + domain: "site:6a1f0c:sandbox",
		"office.example":         "site:6a1f0c:production",
		"preview.example":        "site:6a1f0c:sandbox",
	} {
		uri := "https://" + host + "/auth/callback"
		cfg := identity.Config{BaseURL: "https://identity." + domain, RegisteredClients: []identity.RegisteredClient{{ClientId: "office", RedirectURIs: []string{uri}}}}
		scope, err := identity.WorkScopeForCallback(ctx, cfg, sites, "office", uri)
		require.NoError(t, err, host)
		require.Equal(t, expected, scope, host)
	}

	// A name under the installation's domain that the catalog does not know
	// is refused. Answering the empty destination would sign the person in to
	// MemQL OS from a deployable's address.
	uri := "https://unknown." + domain + "/auth/callback"
	cfg := identity.Config{BaseURL: "https://identity." + domain, RegisteredClients: []identity.RegisteredClient{{ClientId: "office", RedirectURIs: []string{uri}}}}
	scope, err := identity.WorkScopeForCallback(ctx, cfg, sites, "office", uri)
	require.Error(t, err)
	require.Empty(t, scope)

	// Sign-in decides on the row as it is now. This node's result cache can
	// hold a site as it was before it was archived, or a custom domain before
	// it was removed, and a destination read from it outlives both.
	require.Empty(t, engine.stale, "a catalog read for sign-in was served from this node's result cache")
}

// A node with no engine has no catalog. The adapter must hand back nothing at
// all: a catalog value wrapping a nil engine is not nil to the code that asks
// it, and would panic on the first sign-in instead of refusing it.
func TestWorkSitesOnANodeWithNoEngineRefuseTheSignIn(t *testing.T) {
	const domain = "memql.example.test"
	sites := WorkSites(nil)
	require.True(t, sites == nil, "WorkSites(nil) is a catalog over a nil engine; it must be no catalog")

	uri := "https://office." + domain + "/auth/callback"
	cfg := identity.Config{BaseURL: "https://identity." + domain, RegisteredClients: []identity.RegisteredClient{{ClientId: "office", RedirectURIs: []string{uri}}}}
	scope, err := identity.WorkScopeForCallback(context.Background(), cfg, sites, "office", uri)
	require.True(t, errors.Is(err, identity.ErrNoWorkSiteCatalog), "got %v", err)
	require.Empty(t, scope)
}
