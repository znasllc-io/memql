package calls

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/integrations/calls/providers"
)

func TestExistingTesterSessionAndPurchasesStayInSandbox(t *testing.T) {
	sandbox, tester, _ := commerceFixture(t, "dest-env")
	if sandbox == nil {
		return
	}
	commerceVerified(t, sandbox, tester)
	production := sandbox.ref
	production.SiteID = sandbox.second
	mapping := callrules.Destinations{Website: sandbox.site, Sandbox: sandbox.site, Production: production.SiteID, SandboxHost: "sandbox.example.com", ProductionHost: "example.com"}
	data, err := json.Marshal(mapping)
	require.NoError(t, err)
	t.Setenv("MEMQL_CALLS_DESTINATIONS", string(data))
	t.Setenv("MEMQL_CALLS_COMMERCE_MODE", "live")
	sandbox.svc.commerce = nil
	require.Equal(t, providers.Mock, sandbox.svc.commerceConfig(sandbox.site).Mode)
	require.Equal(t, providers.Live, sandbox.svc.commerceConfig(production.SiteID).Mode)
	ctx := context.Background()
	token := tester.result.Session.Token
	old, err := sandbox.svc.Account(ctx, sandbox.ref, token, nil)
	require.NoError(t, err)
	require.True(t, old.Authenticated)
	require.NotNil(t, old.Account.BalanceCents)
	require.Positive(t, *old.Account.BalanceCents)
	require.Equal(t, "verified", old.Lifecycle.Adult.Status)
	fresh, err := sandbox.svc.Account(ctx, production, token, nil)
	require.NoError(t, err)
	require.False(t, fresh.Authenticated)
	require.Nil(t, fresh.Account)
	state, err := sandbox.svc.store.commerceState(ctx, production.OwnerUserID, production.AccountID, production.SiteID, tester.result.Account.AccountID)
	require.NoError(t, err)
	require.Nil(t, state)
}

func TestSeparateSandboxKeepsProductionAccountsAndLinks(t *testing.T) {
	production, tester, _ := commerceFixture(t, "dest-separate")
	if production == nil {
		return
	}
	commerceVerified(t, production, tester)
	sandbox := production.ref
	sandbox.SiteID = production.second
	mapping := callrules.Destinations{
		Website: production.site, Sandbox: sandbox.SiteID, Production: production.site,
		SandboxHost: "test--" + production.siteHost(), ProductionHost: production.siteHost(),
	}
	data, err := json.Marshal(mapping)
	require.NoError(t, err)
	t.Setenv("MEMQL_CALLS_DESTINATIONS", string(data))
	t.Setenv("MEMQL_CALLS_COMMERCE_MODE", "live")
	production.svc.commerce = nil
	require.Equal(t, providers.Live, production.svc.commerceConfig(production.site).Mode)
	require.Equal(t, providers.Mock, production.svc.commerceConfig(sandbox.SiteID).Mode)

	ctx := context.Background()
	token := tester.result.Session.Token
	current, err := production.svc.Account(ctx, production.ref, token, nil)
	require.NoError(t, err)
	require.True(t, current.Authenticated)
	require.NotNil(t, current.Account.BalanceCents)
	require.Positive(t, *current.Account.BalanceCents)
	isolated, err := production.svc.Account(ctx, sandbox, token, nil)
	require.NoError(t, err)
	require.False(t, isolated.Authenticated)
	require.Nil(t, isolated.Account)

	productionHost, err := production.svc.store.publicHost(ctx, production.ref.OwnerUserID, production.ref.AccountID, production.site)
	require.NoError(t, err)
	require.Equal(t, production.siteHost(), productionHost)
	sandboxHost, err := production.svc.store.publicHost(ctx, production.ref.OwnerUserID, production.ref.AccountID, sandbox.SiteID)
	require.NoError(t, err)
	require.Equal(t, "test--"+production.siteHost(), sandboxHost)
}
