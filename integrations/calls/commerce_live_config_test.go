package calls

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestLiveAdmissionUsesOnlyTheProductionObservation(t *testing.T) {
	t.Setenv("MEMQL_CALLS_DESTINATIONS", `{"websiteSiteId":"web","sandboxSiteId":"web","productionSiteId":"fresh","sandboxHost":"sandbox.example.com","productionHost":"example.com"}`)
	t.Setenv("MEMQL_CALLS_COMMERCE_MODE", "live")
	t.Setenv("MEMQL_CALLS_STRIPE_SECRET_KEY", "rk_live_fixture")
	t.Setenv("MEMQL_CALLS_STRIPE_WEBHOOK_SECRET", "whsec_fixture")
	t.Setenv("MEMQL_CALLS_DIDIT_API_KEY", "fixture")
	t.Setenv("MEMQL_CALLS_DIDIT_WEBHOOK_SECRET", "fixture")
	t.Setenv("MEMQL_CALLS_DIDIT_WORKFLOW_ID", "workflow_1")
	t.Setenv("MEMQL_CALLS_DIDIT_WORKFLOW_VERSION", "3")
	now := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	envelope := map[string]string{
		"VALID_UNTIL": now.Add(time.Hour).Format(time.RFC3339),
		"CASH_CENTS":  "5000", "PROTECTED_CENTS": "100", "FIXED_CENTS": "10",
		"VERIFICATION_UNIT_CENTS": "10", "VERIFICATION_BUDGET_CENTS": "50",
		"PROVIDER_CREDIT_CENTS": "50", "CALL_BUDGET_CENTS": "100",
		"FULFILLMENT_RESERVE_BPS": "1000", "MAX_ACCOUNTS": "20",
		"MAX_PENDING_VERIFICATIONS": "3", "MAX_VERIFICATION_ATTEMPTS": "2",
		"MAX_OPEN_CALLS": "5", "MAX_PARTICIPANTS": "10",
	}
	for name, value := range envelope {
		t.Setenv("MEMQL_CALLS_COMMERCE_"+name, value)
	}
	var svc Service
	for _, invalid := range []string{"", "{}", "invalid json"} {
		t.Setenv("MEMQL_CALLS_COMMERCE_LIVE_ENVELOPE", invalid)
		require.Error(t, svc.commerceConfig("fresh").admission(now))
		require.NoError(t, svc.commerceConfig("web").admission(now))
	}

	envelope["CASH_CENTS"] = "750"
	install := func() {
		data, err := json.Marshal(envelope)
		require.NoError(t, err)
		t.Setenv("MEMQL_CALLS_COMMERCE_LIVE_ENVELOPE", string(data))
	}
	install()
	production := svc.commerceConfig("fresh")
	require.NoError(t, production.admission(now))
	require.EqualValues(t, 750, production.AvailableCashCents)
	require.EqualValues(t, 5000, svc.commerceConfig("web").AvailableCashCents)
	delete(envelope, "FIXED_CENTS")
	install()
	require.Error(t, svc.commerceConfig("fresh").admission(now))
	require.NotNil(t, svc.commerceConfig("fresh").Payments)
}
