package calls

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/identity/callkeylinks"
	"github.com/znasllc-io/memql/component/memql"
)

func TestLinkedCallkeysRaceForOneCalendarSlotAcrossReplicas(t *testing.T) {
	cw, first, commerce := commerceFixture(t, "linked-calendar-race")
	if cw == nil {
		return
	}
	ctx := context.Background()
	host, err := cw.svc.store.publicHost(ctx, cw.owner, "", cw.site)
	require.NoError(t, err)
	links := cw.svc.store.platformLinks()
	other := allowanceReplica(t, cw)
	other.commerce = func() CommerceConfig { return *commerce }
	replicas := []*Service{cw.svc, other}
	holders := []accountTestKey{first, accountRegister(t, cw, newSoftwareAuthenticator(t))}
	require.NotEqual(t, holders[0].result.Account.AccountID, holders[1].result.Account.AccountID)
	settings := callrules.BookingPageSettings{
		Title: "Calendar hours", TimeZone: "UTC", Published: true,
		Types: []callrules.BookingType{{ID: "intro", Title: "Introduction", Format: "one-on-one", Durations: []int{30}}},
	}
	for day := range 7 {
		settings.Hours = append(settings.Hours, callrules.BookingHours{Weekday: day, Start: "08:00", End: "18:00"})
	}
	queries := make([]callrules.BookingPageRequest, len(holders))
	// Use an interior slot so moving this 30-minute meeting by 15 minutes
	// necessarily overlaps the event that has already reached the OS calendar.
	at := cw.clock.Now().UTC().Truncate(24 * time.Hour).Add(34 * time.Hour)
	start, overlap := at.Format(time.RFC3339), at.Add(15*time.Minute).Format(time.RFC3339)
	for i, holder := range holders {
		commerceVerified(t, cw, holder)
		key := holder.result.Account.AccountID
		link, err := links.Create(ctx, callkeylinks.PlatformLink{UserID: cw.stranger, SiteOwnerID: cw.owner, SiteID: cw.site, KeyID: key, Origin: "https://" + host})
		require.NoError(t, err)
		t.Cleanup(func() { _ = links.Unlink(ctx, cw.stranger, link.ID) })
		saved, err := replicas[i].BookingPage(ctx, cw.ref, holder.result.Session.Token, callrules.BookingPageRequest{Action: "publish", AccountID: key, Settings: &settings})
		require.NoError(t, err)
		queries[i] = callrules.BookingPageRequest{Action: "slots", PageID: saved.Settings.PageID, TypeID: "intro", DurationMinutes: 30}
		offered, err := replicas[i].BookingPage(ctx, cw.ref, "", queries[i])
		require.NoError(t, err)
		require.Contains(t, offered.Slots, start)
		require.Contains(t, offered.Slots, overlap)
	}

	type attempt struct {
		index   int
		booking *callrules.PublicBooking
		err     error
	}
	var ready sync.WaitGroup
	ready.Add(len(replicas))
	begin := make(chan struct{})
	results := make(chan attempt, len(replicas))
	nonces := []string{"b9537771-5c48-4fb2-a351-15df0d6fb9ff", "4abf1009-4b05-452a-a584-edacd7f81ea3"}
	for i, replica := range replicas {
		go func() {
			r := queries[i]
			r.Action, r.Start, r.RequestID, r.InviteeName, r.TimeZone = "book", start, nonces[i], "Guest", "UTC"
			ready.Done()
			<-begin
			result, err := replica.BookingPage(ctx, cw.ref, "", r)
			results <- attempt{i, result.Booking, err}
		}()
	}
	ready.Wait()
	close(begin)
	one, two := <-results, <-results
	winner, loser := one, two
	if winner.err != nil {
		winner, loser = loser, winner
	}
	require.NoError(t, winner.err)
	require.NotNil(t, winner.booking)
	require.ErrorIs(t, loser.err, callrules.ErrConflict)
	require.ErrorContains(t, loser.err, "slot_unavailable")
	require.Nil(t, loser.booking)

	// Verify durable booking state on each key, even if both requests return
	// the expected status. A losing write must not survive the conflict.
	for i, holder := range holders {
		snapshot, err := replicas[i].BookingPage(ctx, cw.ref, holder.result.Session.Token, callrules.BookingPageRequest{Action: "settings", AccountID: holder.result.Account.AccountID})
		require.NoError(t, err)
		if i == winner.index {
			require.Len(t, snapshot.Upcoming, 1)
			require.Equal(t, winner.booking.ID, snapshot.Upcoming[0].ID)
		} else {
			require.Empty(t, snapshot.Upcoming)
		}
	}
	stored, err := cw.svc.store.bookingByID(memql.ContextWithFreshRead(ctx), cw.owner, "", winner.booking.ID)
	require.NoError(t, err)
	require.NotNil(t, stored)
	var receipt bookingCalendarReceipt
	require.NoError(t, json.Unmarshal([]byte(stored.CalendarReceipt), &receipt))
	require.NotEmpty(t, receipt.Event)
	cw.rows = append(cw.rows, nativeEventConcept+":"+receipt.Event)
	calendarStart := func() time.Time {
		t.Helper()
		row := cw.row(nativeEventConcept, receipt.Event)
		require.False(t, rowBool(row, "deleted"))
		return rowTime(row, "startsAt")
	}
	require.True(t, stored.Start.Equal(calendarStart()))
	read, err := replicas[loser.index].BookingPage(ctx, cw.ref, "", queries[loser.index])
	require.NoError(t, err)
	require.NotContains(t, read.Slots, overlap)

	manage := winner.booking.ManageToken
	manageable, err := replicas[loser.index].BookingPage(ctx, cw.ref, "", callrules.BookingPageRequest{Action: "slots", ManageToken: manage})
	require.NoError(t, err)
	require.Contains(t, manageable.Slots, overlap)
	moved, err := replicas[loser.index].BookingPage(ctx, cw.ref, "", callrules.BookingPageRequest{
		Action: "move", ManageToken: manage, Start: overlap, TimeZone: "UTC", RequestID: "6ca42130-c4ef-478b-b81a-b7a247b2c505",
	})
	require.NoError(t, err)
	require.NotNil(t, moved.Booking)
	require.Equal(t, winner.booking.ID, moved.Booking.ID)
	require.Equal(t, overlap, moved.Booking.Start)
	newStart, err := time.Parse(time.RFC3339, overlap)
	require.NoError(t, err)
	require.True(t, newStart.Equal(calendarStart()), "move updates the existing calendar event")
}
