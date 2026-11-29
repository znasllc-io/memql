package calls

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	callrules "github.com/znasllc-io/memql/component/calls"
)

func TestPublicBookingBuffersSurviveEditsAndGuardDirectBookings(t *testing.T) {
	cw, holder, _ := commerceFixture(t, "booking-availability")
	if cw == nil {
		return
	}
	commerceVerified(t, cw, holder)
	ctx, key, token := context.Background(), holder.result.Account.AccountID, holder.result.Session.Token
	day := cw.clock.Now().UTC().Truncate(24 * time.Hour).Add(48 * time.Hour)
	settings := callrules.BookingPageSettings{
		Title: "Office hours", Published: true, TimeZone: "UTC",
		Types: []callrules.BookingType{{ID: "intro", Title: "Intro", Format: "one-on-one", Durations: []int{30}}},
		BookingAvailabilityRules: callrules.BookingAvailabilityRules{BufferBeforeMinutes: 15, BufferAfterMinutes: 30, DateOverrides: []callrules.BookingDateOverride{
			{Date: day.Format(time.DateOnly), Hours: []callrules.BookingClockInterval{{Start: "09:00", End: "12:00"}}},
		}},
	}
	save := func() {
		reply, err := cw.svc.BookingPage(ctx, cw.ref, token, callrules.BookingPageRequest{Action: "publish", AccountID: key, Settings: &settings})
		require.NoError(t, err)
		settings = *reply.Settings
	}
	save()
	start := day.Add(10 * time.Hour)
	req := callrules.BookingPageRequest{Action: "book", PageID: settings.PageID, TypeID: "intro", InviteeName: "Sam", Start: pageTime(start), DurationMinutes: 30, TimeZone: "UTC", RequestID: "b46d53f8-5f44-4a15-906a-a42bd9bc13cd"}
	confirmed, err := cw.svc.BookingPage(ctx, cw.ref, "", req)
	require.NoError(t, err)
	require.Equal(t, pageTime(start.Add(30*time.Minute)), confirmed.Booking.End)
	query := callrules.BookingPageRequest{Action: "slots", PageID: settings.PageID, TypeID: "intro", DurationMinutes: 30}
	getSlots := func() []string {
		reply, err := cw.svc.BookingPage(ctx, cw.ref, "", query)
		require.NoError(t, err)
		return reply.Slots
	}
	require.NotContains(t, getSlots(), pageTime(start.Add(time.Hour)))
	require.Contains(t, getSlots(), pageTime(start.Add(75*time.Minute)))
	settings.BufferBeforeMinutes, settings.BufferAfterMinutes = 0, 0
	save()
	require.Contains(t, getSlots(), pageTime(start.Add(time.Hour)), "new bookings use current page rules")
	req.RequestID = "5fddfe42-8d07-4fe2-b4d7-40118a660451"
	req.Start = pageTime(start.Add(45 * time.Minute))
	_, err = cw.svc.BookingPage(ctx, cw.ref, "", req)
	require.ErrorContains(t, err, "slot_unavailable", "existing booking retains its confirmed after-buffer")
	quote, err := cw.svc.Account(ctx, cw.ref, token, &callrules.AccountRequest{Action: "quote_call", AccountID: key, ParticipantLimit: 2, DurationMinutes: 30})
	require.NoError(t, err)
	_, err = cw.svc.Schedule(ctx, *holder.result.Session, callrules.ScheduleRequest{Title: "Direct", Start: start.Add(45 * time.Minute), Minutes: 30, QuoteID: quote.Quote.QuoteID, IdempotencyKey: "direct-buffer-collision"})
	require.ErrorIs(t, err, callrules.ErrOverlaps)
	move := callrules.BookingPageRequest{Action: "move", ManageToken: confirmed.Booking.ManageToken, Start: pageTime(start.Add(30 * time.Minute)), TimeZone: "UTC", RequestID: "bf97dc73-fb82-4d19-af67-906abd70ad1a"}
	moved, err := cw.svc.BookingPage(ctx, cw.ref, "", move)
	require.NoError(t, err, "moving a booking releases its own previous buffer")
	require.Equal(t, move.Start, moved.Booking.Start)
	require.Contains(t, getSlots(), pageTime(start))
	settings.DateOverrides[0].Hours = nil
	save()
	move.RequestID = "31c802f7-b21d-4a9a-839e-58e903ab0561"
	move.Start = pageTime(start)
	_, err = cw.svc.BookingPage(ctx, cw.ref, "", move)
	require.ErrorContains(t, err, "slot_unavailable", "a guest cannot move to a date the host has since closed")
}
