package calls

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/identity/callkeylinks"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/id"
)

func TestBookingSyncsWithLinkedMemQLCalendar(t *testing.T) {
	cw, payer, _ := commerceFixture(t, "calendar-booking")
	if cw == nil {
		return
	}
	commerceVerified(t, cw, payer)
	ctx := context.Background()
	key := payer.result.Account.AccountID
	origin, err := cw.svc.store.publicHost(ctx, cw.ref.OwnerUserID, cw.ref.AccountID, cw.ref.SiteID)
	require.NoError(t, err)
	person := cw.stranger
	links := cw.svc.store.platformLinks()
	settings := callrules.BookingPageSettings{Title: "Calendar review", Published: true, TimeZone: "America/Phoenix", Types: []callrules.BookingType{{ID: "intro", Title: "Introduction", Format: "one-on-one", Durations: []int{30}}}}
	for day := range 7 {
		settings.Hours = append(settings.Hours, callrules.BookingHours{Weekday: day, Start: "08:00", End: "18:00"})
	}
	published, err := cw.svc.BookingPage(ctx, cw.ref, payer.result.Session.Token, callrules.BookingPageRequest{Action: "publish", AccountID: key, Settings: &settings})
	require.NoError(t, err)
	query := callrules.BookingPageRequest{Action: "slots", PageID: published.Settings.PageID, TypeID: "intro", DurationMinutes: 30}
	readSlots := func() []string {
		t.Helper()
		r, err := cw.svc.BookingPage(ctx, cw.ref, "", query)
		require.NoError(t, err)
		return r.Slots
	}
	original := readSlots()
	require.Greater(t, len(original), 10)
	req := callrules.BookingPageRequest{Action: "book", PageID: query.PageID, TypeID: query.TypeID, DurationMinutes: 30, Start: original[0], TimeZone: "Asia/Tokyo", RequestID: "1cc42200-f8e9-45bb-ab15-517a20e0172c", InviteeName: "Guest"}
	res, err := cw.svc.BookingPage(ctx, cw.ref, "", req)
	require.NoError(t, err)
	booking := res.Booking
	link, err := links.Create(ctx, callkeylinks.PlatformLink{UserID: person, SiteOwnerID: cw.ref.OwnerUserID, SiteID: cw.ref.SiteID, KeyID: key, Origin: "https://" + origin})
	require.NoError(t, err)
	t.Cleanup(func() { _ = links.Unlink(ctx, person, link.ID) })
	// Backfill a reservation created before linking. Recovery on another replica
	// uses the same pending row as an immediate submission.
	require.NoError(t, cw.svc.queueUpcomingCalendarSync(ctx, cw.ref, key))
	replica := allowanceReplica(t, cw)
	require.NoError(t, replica.reconcileBookingCalendars(ctx))
	read := func() bookingRow {
		t.Helper()
		b, err := cw.svc.store.bookingByID(memql.ContextWithFreshRead(ctx), cw.ref.OwnerUserID, cw.ref.AccountID, booking.ID)
		require.NoError(t, err)
		require.NotNil(t, b)
		return *b
	}
	source := read()
	require.False(t, source.CalendarPending)
	var ack bookingCalendarReceipt
	require.NoError(t, json.Unmarshal([]byte(source.CalendarReceipt), &ack))
	require.Equal(t, link.ID, ack.Link)
	require.NotEmpty(t, ack.Event)
	actor, err := calendarActor(ctx, person)
	require.NoError(t, err)
	calendarRow := func() map[string]any {
		t.Helper()
		var row map[string]any
		err := cw.svc.store.nativeCalendarRows(actor, "calendarCopyById", map[string]any{"eventId": ack.Event}, func(r map[string]any) error { row = r; return nil })
		require.NoError(t, err)
		require.NotNil(t, row)
		return row
	}
	event := calendarRow()
	require.Equal(t, "Introduction", rowString(event, "title"))
	require.True(t, source.Start.Equal(rowTime(event, "startsAt")))
	// A new calendar event after the guest sees a slot must invalidate it both
	// on a refresh and on final confirmation. Its title never goes on the wire.
	privateID := id.NewShortId()
	cw.mutate(actor, "createCalendarEvent", map[string]any{"eventId": privateID, "title": "Private appointment", "startsAt": original[5], "endsAt": original[7]})
	cw.rows = append(cw.rows, nativeEventConcept+":"+privateID, nativeEventConcept+":"+ack.Event)
	require.NotContains(t, readSlots(), original[5])
	req.Start, req.RequestID = original[5], "debf483e-7f19-41e4-82b3-201c503fa05f"
	_, err = cw.svc.BookingPage(ctx, cw.ref, "", req)
	require.ErrorContains(t, err, "slot_unavailable")
	move := callrules.BookingPageRequest{Action: "move", ManageToken: booking.ManageToken, Start: original[2], TimeZone: "America/Phoenix", RequestID: "290edeba-595e-4480-9dce-d6365c0556f3"}
	_, err = cw.svc.BookingPage(ctx, cw.ref, "", move)
	require.NoError(t, err)
	event = calendarRow()
	at, _ := time.Parse(time.RFC3339, move.Start)
	require.True(t, at.Equal(rowTime(event, "startsAt")))
	require.NoError(t, replica.projectBookingCalendar(ctx, cw.ref, key, booking.ID))
	require.Equal(t, rowTime(event, "createdAt"), rowTime(calendarRow(), "createdAt"))
	_, err = cw.svc.BookingPage(ctx, cw.ref, "", callrules.BookingPageRequest{Action: "cancel", ManageToken: booking.ManageToken})
	require.NoError(t, err)
	require.True(t, rowBool(calendarRow(), "deleted"))
	require.False(t, read().CalendarPending)
	require.Contains(t, readSlots(), move.Start)
}
