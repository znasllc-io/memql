package calls

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/identity/callkeylinks"
	"github.com/znasllc-io/memql/core/id"
)

func TestCallkeyCalendarPrivateWindow(t *testing.T) {
	cw := newCallWorld(t, "selected-key-calendar", 10)
	if cw == nil {
		return
	}
	ctx := context.Background()
	host, other := cw.host(), cw.host()
	upcoming := cw.booked(host, time.Hour, 30, "Selected key appointment")
	cw.booked(other, 3*time.Hour, 30, "Other key's private appointment")
	later := cw.booked(host, 5*time.Hour, 30, "Later selected appointment")
	origin, err := cw.svc.store.publicHost(ctx, cw.owner, cw.site)
	require.NoError(t, err)
	actor := id.NewShortId()
	for _, key := range []string{host.KeyID, other.KeyID} {
		link, err := cw.svc.store.platformLinks().Create(ctx, callkeylinks.PlatformLink{UserID: actor, SiteID: cw.site, SiteOwnerID: cw.owner, Origin: "https://" + origin, KeyID: key, KeyLabel: "test"})
		require.NoError(t, err)
		t.Cleanup(func() { _, _ = cw.db.Exec("DELETE FROM identity_callkey_links WHERE link_id=?", link.ID) })
	}
	// This actual private OS event would overlap the query even as a redacted
	// busy block. Only the two real bookings must be present.
	eventID := id.NewShortId()
	cw.mutate(auth.ContextWithUserActor(ctx, actor), "createCalendarEvent", map[string]any{"eventId": eventID, "title": "Private OS appointment", "startsAt": cw.clock.Now().Add(2 * time.Hour).Format(time.RFC3339), "endsAt": cw.clock.Now().Add(2*time.Hour + time.Minute).Format(time.RFC3339)})
	t.Cleanup(func() {
		_, _ = cw.db.Exec(`DELETE FROM "MemoryNodes" WHERE concept=? AND payload->>'ownerUserId'=?`, nativeEventConcept, "v1:identity:user:"+actor)
	})
	now := cw.clock.Now()
	read := func(session callrules.Session, key string, start, end time.Time) (callrules.BookingPageResult, error) {
		return cw.svc.BookingPage(ctx, cw.ref, session.Token, callrules.BookingPageRequest{Action: "calendar_window", AccountID: key, Start: versionStamp(start), End: versionStamp(end)})
	}
	result, err := read(host, host.KeyID, now, now.Add(6*time.Hour))
	require.NoError(t, err)
	require.Equal(t, host.KeyID, result.CalendarWindow.AccountID)
	events := result.CalendarWindow.Events
	require.Len(t, events, 2)
	require.Equal(t, upcoming.Title, events[0].Title)
	require.Equal(t, later.Title, events[1].Title)
	require.Equal(t, "scheduled", events[0].Status)
	require.Equal(t, "host", events[0].Role)
	encoded, err := json.Marshal(result)
	require.NoError(t, err)
	for _, secret := range []string{"Private OS", "Other key", "hostUrl", "guestUrl", "manageToken", "credential", "busy"} {
		require.NotContains(t, string(encoded), secret)
	}
	_, err = read(other, host.KeyID, now, now.Add(time.Hour))
	require.Error(t, err)
	require.Equal(t, "account_changed", callrules.ReasonOf(err))
	_, err = read(host, host.KeyID, now, now.Add(63*24*time.Hour))
	require.ErrorIs(t, err, callrules.ErrInvalid)
	_, err = cw.moveTo(host, upcoming.ID, 7*time.Hour, 30, "Moved appointment")
	require.NoError(t, err)
	result, err = read(host, host.KeyID, now, now.Add(6*time.Hour))
	require.NoError(t, err)
	require.Len(t, result.CalendarWindow.Events, 1)
	require.Equal(t, later.Title, result.CalendarWindow.Events[0].Title)
	result, err = read(host, host.KeyID, now.Add(6*time.Hour), now.Add(8*time.Hour))
	require.NoError(t, err)
	require.Len(t, result.CalendarWindow.Events, 1)
	require.Equal(t, events[0].ID, result.CalendarWindow.Events[0].ID)
	require.NoError(t, cw.svc.Cancel(ctx, host, upcoming.ID))
	result, err = read(host, host.KeyID, now.Add(6*time.Hour), now.Add(8*time.Hour))
	require.NoError(t, err)
	require.Empty(t, result.CalendarWindow.Events)
}

// A room is visible to its host and an admitted key. A guest's event ends
// with their own attendance even while the host keeps the room open.
func TestCallkeyCalendarGuestAttendance(t *testing.T) {
	cw := newCallWorld(t, "private-guest-calendar", 10)
	if cw == nil {
		return
	}
	ctx := context.Background()
	host, started := cw.started("Private host")
	guestKey := accountRegister(t, cw, newSoftwareAuthenticator(t))
	guest := *guestKey.result.Session
	now := cw.clock.Now()
	cw.clock.Advance(time.Minute)
	joined, seated, err := cw.rejoin(guest, started.Call.GuestToken)
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, joined.Outcome)
	read := func(s callrules.Session) []callrules.CalendarCall {
		result, err := cw.svc.BookingPage(ctx, cw.ref, s.Token, callrules.BookingPageRequest{Action: "calendar_window", AccountID: s.KeyID, Start: versionStamp(now.Add(-time.Hour)), End: versionStamp(now.Add(time.Hour))})
		require.NoError(t, err)
		return result.CalendarWindow.Events
	}
	hosted := read(host)
	require.Len(t, hosted, 1)
	require.Equal(t, "host", hosted[0].Role)
	attended := read(seated)
	require.Len(t, attended, 1)
	require.Equal(t, "guest", attended[0].Role)
	require.Equal(t, "active", attended[0].Status)
	require.Nil(t, attended[0].End)
	require.NotEqual(t, hosted[0].ID, attended[0].ID)
	require.True(t, attended[0].Start.After(hosted[0].Start))
	cw.clock.Advance(time.Minute)
	require.NoError(t, cw.svc.Leave(ctx, seated))
	attended = read(seated)
	require.Len(t, attended, 1)
	require.Equal(t, "ended", attended[0].Status)
	require.NotNil(t, attended[0].End)
	hosted = read(host)
	require.Len(t, hosted, 1)
	require.Equal(t, "active", hosted[0].Status)
}
