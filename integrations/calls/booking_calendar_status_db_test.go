package calls

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/identity/callkeylinks"
)

func TestNativeBookingCalendarStatusIsPrivateAndFollowsOSLink(t *testing.T) {
	cw, k, _ := commerceFixture(t, "calendar-status")
	if cw == nil {
		return
	}
	ctx := context.Background()
	key := k.result.Account.AccountID
	token := k.result.Session.Token
	status := func(token, accountID string) (callrules.BookingPageResult, error) {
		return cw.svc.BookingPage(ctx, cw.ref, token, callrules.BookingPageRequest{Action: "calendar_status", AccountID: accountID})
	}
	_, err := status("", key)
	require.Error(t, err)
	_, err = status(token, "unrelated-key")
	require.ErrorContains(t, err, "account_changed")
	t.Setenv("MEMQL_DOMAIN", "memql.localhost")
	const settingsURL = "https://os.memql.localhost/?calendar=settings"
	check := func(want string) {
		result, err := status(token, key)
		require.NoError(t, err)
		wire, err := json.Marshal(result)
		require.NoError(t, err)
		require.JSONEq(t, `{"calendar":{"status":"`+want+`","settingsUrl":"`+settingsURL+`"}}`, string(wire))
	}
	check("disconnected")
	host, err := cw.svc.store.publicHost(ctx, cw.ref.OwnerUserID, cw.ref.AccountID, cw.ref.SiteID)
	require.NoError(t, err)
	links := cw.svc.store.platformLinks()
	grant, err := links.Create(ctx, callkeylinks.PlatformLink{UserID: cw.owner, SiteID: cw.ref.SiteID, SiteOwnerID: cw.ref.OwnerUserID, Origin: "https://" + host, KeyID: key, KeyLabel: "My Callkey"})
	require.NoError(t, err)
	t.Cleanup(func() { _ = links.Unlink(ctx, grant.UserID, grant.ID) })
	check("connected")
	require.NoError(t, links.Unlink(ctx, grant.UserID, grant.ID))
	check("disconnected")
	t.Setenv("MEMQL_DOMAIN", "")
	result, err := status(token, key)
	require.NoError(t, err)
	require.Empty(t, result.Calendar.SettingsURL)
}
