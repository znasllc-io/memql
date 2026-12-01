package calls

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/identity/callkeylinks"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/id"
)

// The dual-proof ceremony has its own tests. Seed its durable result and drive the
// same projection/availability entry points used by the booking lifecycle.
func TestNativeCalendarLinkedProjectionAndConflicts(t *testing.T) {
	cw := newCallWorld(t, "native-calendar", 8)
	if cw == nil {
		return
	}
	ctx := context.Background()
	platformUser := id.NewShortId()
	linkKey := func() (string, string) {
		t.Helper()
		holder := cw.host()
		key := holder.KeyID
		host, err := cw.calls.store.publicHost(ctx, cw.owner, "", cw.site)
		require.NoError(t, err)
		link, err := cw.calls.store.platformLinks().Create(ctx, callkeylinks.PlatformLink{UserID: platformUser, Origin: "https://" + host, SiteID: cw.site, SiteOwnerID: cw.owner, KeyID: key, KeyLabel: "test"})
		require.NoError(t, err)
		t.Cleanup(func() { _, _ = cw.db.Exec("DELETE FROM identity_callkey_links WHERE link_id=?", link.ID) })
		return key, link.ID
	}
	key, link := linkKey()
	secondKey, _ := linkKey()
	one, err := cw.svc.nativeCalendarGate(ctx, cw.ref, key)
	require.NoError(t, err)
	two, err := cw.svc.nativeCalendarGate(ctx, cw.ref, secondKey)
	require.NoError(t, err)
	require.NotEmpty(t, one)
	require.Equal(t, one, two)
	start := cw.clock.Now().Add(24 * time.Hour).Truncate(time.Second)
	event := nativeBookingCalendarEvent{Key: calendarBookingKey(cw.site, key, "booking"), Start: start, End: start.Add(time.Hour), Title: "Calendar fixture"}
	copyID, err := cw.svc.writeNativeCalendarEvent(ctx, cw.ref, key, link, "", event)
	require.NoError(t, err)
	_, err = cw.svc.writeNativeCalendarEvent(ctx, cw.ref, key, link, "", event)
	require.NoError(t, err)
	require.Equal(t, 1, cw.versions(nativeEventConcept, copyID))
	require.Equal(t, "v1:identity:user:"+platformUser, cw.row(nativeEventConcept, copyID)["ownerUserId"])
	t.Cleanup(func() {
		_, _ = cw.db.Exec(`DELETE FROM "MemoryNodes" WHERE concept=? AND payload->>'ownerUserId'=?`, nativeEventConcept, "v1:identity:user:"+platformUser)
	})
	busy, err := cw.svc.nativeCalendarBusy(ctx, cw.ref, secondKey, start.Add(-time.Minute), event.End.Add(time.Hour), nil)
	require.NoError(t, err)
	require.Equal(t, []callrules.Interval{{Start: event.Start, End: event.End}}, busy)
	event.Start = event.End
	event.End = event.Start.Add(time.Hour)
	_, err = cw.svc.writeNativeCalendarEvent(ctx, cw.ref, key, link, copyID, event)
	require.NoError(t, err)
	_, err = cw.svc.writeNativeCalendarEvent(ctx, cw.ref, key, "obsolete-link", copyID, event)
	require.ErrorIs(t, err, errCalendarDisconnected)
	_, err = cw.svc.writeNativeCalendarEvent(ctx, cw.ref, key, link, "another-event", event)
	require.ErrorIs(t, err, callrules.ErrForbidden)
	busy, err = cw.svc.nativeCalendarBusy(ctx, cw.ref, secondKey, start, event.End, []string{event.Key})
	require.NoError(t, err)
	require.Empty(t, busy)
	err = cw.svc.deleteNativeCalendarEvent(ctx, cw.ref, key, link, "", event.Key)
	require.NoError(t, err)
	err = cw.svc.deleteNativeCalendarEvent(ctx, cw.ref, key, link, copyID, event.Key)
	require.NoError(t, err)
	require.Equal(t, 3, cw.versions(nativeEventConcept, copyID))
	cw.mutate(auth.ContextWithUserActor(ctx, platformUser), "createCalendarEvent", map[string]any{"title": "Private fixture", "startsAt": start.Format(time.RFC3339), "endsAt": start.Add(time.Hour).Format(time.RFC3339)})
	booked := newBooking{ID: id.NewShortId(), SiteID: cw.site, KeyID: secondKey, Title: "Personal reservation", Start: event.Start, End: event.End, GuestDigest: strings.Repeat("1", 64), HostDigest: strings.Repeat("2", 64), CalendarUID: id.NewShortId()}
	require.NoError(t, cw.calls.store.createBooking(ctx, cw.owner, "", booked, cw.clock.Now()))
	busy, err = cw.svc.nativeCalendarBusy(ctx, cw.ref, key, start, event.End, nil)
	require.NoError(t, err)
	require.Equal(t, []callrules.Interval{{Start: start, End: event.End}}, busy, "private event and the other key's unprojected booking must both hold time")
	busy, err = cw.svc.nativeCalendarBusy(ctx, cw.ref, key, start, event.End, []string{calendarBookingKey(cw.site, secondKey, booked.ID)})
	require.NoError(t, err)
	require.Equal(t, []callrules.Interval{{Start: start, End: event.Start}}, busy)
	// The same user relinks. Its new generation resumes the same event, while a
	// retry against the old grant is incapable of acting for the new one.
	_, err = cw.svc.writeNativeCalendarEvent(ctx, cw.ref, key, link, "", event)
	require.NoError(t, err)
	actor := auth.ContextWithUserActor(ctx, platformUser)
	_, err = cw.eng.Execute(actor, `mutation deleteCalendarEvent(eventId:"`+copyID+`")`)
	require.ErrorContains(t, err, "managed by its source")
	links := cw.calls.store.platformLinks()
	require.NoError(t, links.Unlink(ctx, platformUser, link))
	_, err = cw.svc.writeNativeCalendarEvent(ctx, cw.ref, key, link, copyID, event)
	require.ErrorIs(t, err, errCalendarDisconnected)
	_, err = cw.eng.Execute(actor, `mutation deleteCalendarEvent(eventId:"`+copyID+`")`)
	require.NoError(t, err)
	host, err := cw.calls.store.publicHost(ctx, cw.owner, "", cw.site)
	require.NoError(t, err)
	relinked, err := links.Create(ctx, callkeylinks.PlatformLink{UserID: platformUser, Origin: "https://" + host, SiteID: cw.site, SiteOwnerID: cw.owner, KeyID: key, KeyLabel: "test"})
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = cw.db.Exec("DELETE FROM identity_callkey_links WHERE link_id=?", relinked.ID) })
	require.NotEqual(t, link, relinked.ID)
	reused, err := cw.svc.writeNativeCalendarEvent(ctx, cw.ref, key, relinked.ID, "", event)
	require.NoError(t, err)
	require.Equal(t, copyID, reused)
	require.Equal(t, "callkey:"+event.Key+":"+relinked.ID, cw.row(nativeEventConcept, copyID)["externalRef"])
	_, err = cw.eng.Execute(actor, `mutation deleteCalendarEvent(eventId:"`+copyID+`")`)
	require.ErrorContains(t, err, "managed by its source")

	// Every page matters, including the oldest event beyond the 50-row head.
	pageStart := start.AddDate(0, 0, 3)
	for i := range 51 {
		at := pageStart.Add(time.Duration(i) * 2 * time.Minute)
		cw.mutate(actor, "createCalendarEvent", map[string]any{"eventId": id.NewShortId(), "title": "Pagination fixture", "startsAt": at.Format(time.RFC3339), "endsAt": at.Add(time.Minute).Format(time.RFC3339)})
	}
	busy, err = cw.svc.nativeCalendarBusy(ctx, cw.ref, key, pageStart, pageStart.Add(2*time.Hour), nil)
	require.NoError(t, err)
	require.Len(t, busy, 51)
	require.Equal(t, pageStart, busy[0].Start)

	seed := start.AddDate(0, 0, -14)
	cw.mutate(actor, "createCalendarEvent", map[string]any{"title": "Weekly", "startsAt": seed.Format(time.RFC3339), "endsAt": seed.Add(30 * time.Minute).Format(time.RFC3339), "recurrence": "FREQ=WEEKLY"})
	later := start.AddDate(0, 0, 7)
	busy, err = cw.svc.nativeCalendarBusy(ctx, cw.ref, key, later, later.Add(time.Hour), nil)
	require.NoError(t, err)
	require.Equal(t, []callrules.Interval{{Start: later, End: later.Add(30 * time.Minute)}}, busy)
	cw.mutate(actor, "createCalendarEvent", map[string]any{"title": "Unknown rule", "startsAt": seed.Format(time.RFC3339), "endsAt": seed.Add(30 * time.Minute).Format(time.RFC3339), "recurrence": "FREQ=UNRECOGNIZED"})
	busy, err = cw.svc.nativeCalendarBusy(ctx, cw.ref, key, later, later.Add(time.Hour), nil)
	require.ErrorIs(t, err, memql.ErrCalendarRecurrence)
	require.Empty(t, busy)
}
