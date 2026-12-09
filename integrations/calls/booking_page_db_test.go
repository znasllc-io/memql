package calls

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	callrules "github.com/znasllc-io/memql/component/calls"
)

func TestPublicBookingPageJourneyAcrossReplicas(t *testing.T) {
	cw, k, commerce := commerceFixture(t, "booking-page-journey")
	if cw == nil {
		return
	}
	ctx := context.Background()
	token := k.result.Session.Token
	key := k.result.Account.AccountID
	template := callrules.BookingPageSettings{Title: "Tucson studio", Published: true, TimeZone: "America/Phoenix",
		Types: []callrules.BookingType{
			{ID: "intro", Title: "Intro", Format: "one-on-one", Durations: []int{15, 30}},
			{ID: "guided", Title: "Design review", Format: "working-session", ParticipantLimit: 4, Durations: []int{30}, SkillID: "working-session", SkillVersion: 1},
		},
	}
	for day := range 7 {
		template.Hours = append(template.Hours, callrules.BookingHours{Weekday: day, Start: "08:00", End: "18:00"})
	}
	pub := callrules.BookingPageRequest{Action: "publish", AccountID: key, Settings: &template}
	_, err := cw.svc.BookingPage(ctx, cw.ref, "", pub)
	require.Error(t, err)
	_, err = cw.svc.BookingPage(ctx, cw.ref, token, pub)
	require.Error(t, err, "unfunded account cannot publish a paying offer")
	commerceVerified(t, cw, k)
	host, err := cw.svc.BookingPage(ctx, cw.ref, token, pub)
	require.NoError(t, err)
	require.NotNil(t, host.Settings)
	pageID := host.Settings.PageID
	require.NotEmpty(t, pageID)
	_, err = cw.svc.BookingPage(ctx, cw.ref, token, pub)
	require.ErrorContains(t, err, "booking_page_changed")
	call := func(req callrules.BookingPageRequest) callrules.BookingPageResult {
		t.Helper()
		out, err := cw.svc.BookingPage(ctx, cw.ref, "", req)
		require.NoError(t, err)
		return out
	}
	public := call(callrules.BookingPageRequest{Action: "page", PageID: pageID})
	require.Nil(t, public.Settings)
	require.Empty(t, public.Upcoming)
	require.Len(t, public.Page.Types, 2)
	slotQuery := callrules.BookingPageRequest{Action: "slots", PageID: pageID, TypeID: "guided", DurationMinutes: 30}
	openings := call(slotQuery).Slots
	require.Greater(t, len(openings), 4)
	// Another replica must recheck a slot that was listed before the host imported a calendar.
	proposed, err := time.Parse(time.RFC3339, openings[0])
	require.NoError(t, err)
	imported := *host.Settings
	imported.ImportedCalendar = &callrules.ImportedBusyCalendar{From: cw.svc.now().Unix(), Until: cw.svc.now().Add(31 * 24 * time.Hour).Unix(),
		Zone: "America/Phoenix", Busy: [][]int64{{proposed.Unix(), proposed.Add(time.Minute).Unix()}}}
	_, err = cw.svc.BookingPage(ctx, cw.ref, token, callrules.BookingPageRequest{Action: "publish", AccountID: key, Settings: &imported})
	require.NoError(t, err)
	require.NotContains(t, call(slotQuery).Slots, openings[0])
	stale := callrules.BookingPageRequest{Action: "book", PageID: pageID, TypeID: "guided", Start: openings[0], DurationMinutes: 30,
		InviteeName: "Taylor", TimeZone: "UTC", RequestID: "b99816da-9c52-4b59-85e1-68bc127e497a"}
	confirmingReplica := allowanceReplica(t, cw)
	confirmingReplica.commerce = func() CommerceConfig { return *commerce }
	_, err = confirmingReplica.BookingPage(ctx, cw.ref, "", stale)
	require.ErrorContains(t, err, "slot_unavailable")
	first := openings[1]
	req := callrules.BookingPageRequest{Action: "book", InviteeName: "Taylor", PageID: pageID, TypeID: "guided", Start: first, DurationMinutes: 30, TimeZone: "Asia/Tokyo"}
	replica := allowanceReplica(t, cw)
	replica.commerce = func() CommerceConfig { return *commerce }
	ids := []string{"b46d53f8-5f44-4a15-906a-a42bd9bc13cd", "5fddfe42-8d07-4fe2-b4d7-40118a660451"}
	type attempt struct {
		nonce  string
		result callrules.BookingPageResult
		err    error
	}
	result := make(chan attempt, 2)
	var wg sync.WaitGroup
	for i, svc := range []*Service{cw.svc, replica} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			r := req
			r.RequestID = ids[i]
			o, e := svc.BookingPage(ctx, cw.ref, "", r)
			result <- attempt{r.RequestID, o, e}
		}()
	}
	wg.Wait()
	close(result)
	var receipt *callrules.PublicBooking
	for a := range result {
		if a.err != nil {
			require.ErrorContains(t, a.err, "slot_unavailable")
			continue
		}
		require.Nil(t, receipt, "only one request can own this slot")
		receipt = a.result.Booking
		req.RequestID = a.nonce
	}
	require.NotNil(t, receipt)
	require.NotContains(t, receipt.GuestURL, "&h=")
	require.NotContains(t, receipt.GuestURL, receipt.ManageToken)
	require.Equal(t, receipt, call(req).Booking)
	altered := req
	altered.DurationMinutes = 15
	_, err = cw.svc.BookingPage(ctx, cw.ref, "", altered)
	require.ErrorContains(t, err, "idempotency_conflict")
	require.NotContains(t, call(slotQuery).Slots, first)
	require.Equal(t, receipt, call(callrules.BookingPageRequest{Action: "manage", ManageToken: receipt.ManageToken}).Booking)
	_, err = cw.svc.BookingPage(ctx, cw.ref, "", callrules.BookingPageRequest{Action: "manage", ManageToken: receipt.GuestURL})
	require.True(t, errors.Is(err, callrules.ErrNotFound))
	manageSlots := callrules.BookingPageRequest{Action: "slots", ManageToken: receipt.ManageToken}
	require.Contains(t, call(manageSlots).Slots, first)
	settings, err := cw.svc.BookingPage(ctx, cw.ref, token, callrules.BookingPageRequest{Action: "settings", AccountID: key})
	require.NoError(t, err)
	require.Len(t, settings.Upcoming, 1)
	require.Contains(t, settings.Upcoming[0].HostURL, "&h=")
	require.Equal(t, receipt.ManageToken, settings.Upcoming[0].ManageToken)
	require.Equal(t, "Taylor", settings.Upcoming[0].InviteeName)
	// The same key's ordinary direct schedule shares the collision check.
	quote := commerceDo(t, cw, k, callrules.AccountRequest{Action: "quote_call", ParticipantLimit: 2, DurationMinutes: 30})
	taken, err := time.Parse(time.RFC3339, first)
	require.NoError(t, err)
	_, err = cw.svc.Schedule(ctx, *k.result.Session, callrules.ScheduleRequest{Start: taken, Minutes: 30, Title: "Conflicting direct call", QuoteID: quote.Quote.QuoteID, IdempotencyKey: "booking-page-direct-001"})
	require.ErrorContains(t, err, "overlaps")
	// A host catalog edit leaves this booking's pinned terms and management capability intact.
	edit := *settings.Settings
	edit.Types = edit.Types[:1]
	_, err = cw.svc.BookingPage(ctx, cw.ref, token, callrules.BookingPageRequest{Action: "publish", AccountID: key, Settings: &edit})
	require.NoError(t, err)
	move := callrules.BookingPageRequest{Action: "move", ManageToken: receipt.ManageToken, RequestID: "e2d5379f-d6b6-49c6-a20e-eb0b19501bf3", Start: openings[4], TimeZone: "America/Phoenix"}
	moved := call(move).Booking
	require.Equal(t, receipt.ID, moved.ID)
	require.NotEqual(t, receipt.GuestURL, moved.GuestURL)
	require.Equal(t, move.Start, moved.Start)
	require.Equal(t, moved, call(move).Booking)
	binding := workflowDo(t, cw, k, callrules.WorkflowRequest{Action: "snapshot_binding", BookingID: moved.ID}).Binding
	require.NotNil(t, binding)
	require.Equal(t, "working-session", binding.SkillID)
	row, err := cw.svc.store.bookingByID(ctx, cw.owner, "", moved.ID)
	require.NoError(t, err)
	require.NotNil(t, row)
	config, err := decodeUsageConfig(row.UsageConfig)
	require.NoError(t, err)
	require.Equal(t, 4, config.ParticipantLimit)
	require.Contains(t, call(callrules.BookingPageRequest{Action: "slots", PageID: pageID, TypeID: "intro", DurationMinutes: 30}).Slots, first)
	cancel := callrules.BookingPageRequest{Action: "cancel", ManageToken: moved.ManageToken}
	cancelled := call(cancel).Booking
	require.Equal(t, "cancelled", cancelled.Status)
	require.Empty(t, cancelled.GuestURL)
	require.Equal(t, cancelled, call(cancel).Booking)
	require.Contains(t, call(callrules.BookingPageRequest{Action: "slots", PageID: pageID, TypeID: "intro", DurationMinutes: 30}).Slots, move.Start)
	settings, err = cw.svc.BookingPage(ctx, cw.ref, token, callrules.BookingPageRequest{Action: "settings", AccountID: key})
	require.NoError(t, err)
	require.Empty(t, settings.Upcoming)
	pause := *settings.Settings
	pause.Published = false
	_, err = cw.svc.BookingPage(ctx, cw.ref, token, callrules.BookingPageRequest{Action: "publish", AccountID: key, Settings: &pause})
	require.NoError(t, err)
	_, err = cw.svc.BookingPage(ctx, cw.ref, "", callrules.BookingPageRequest{Action: "page", PageID: pageID})
	require.ErrorIs(t, err, callrules.ErrNotFound)
	require.Equal(t, cancelled, call(callrules.BookingPageRequest{Action: "manage", ManageToken: moved.ManageToken}).Booking)

}

// slotWorld is a funded host with a published page open every day, for the slot-list tests
// of E5 (capacity.go slotsThatFit). The world carries 120 media seats and commerce is on.
type slotWorld struct {
	cw     *callWorld
	k      accountTestKey
	c      *CommerceConfig
	pageID string
}

func publishSlotPage(t *testing.T, cw *callWorld, k accountTestKey) string {
	t.Helper()
	template := callrules.BookingPageSettings{Title: "Studio", Published: true, TimeZone: "UTC",
		Types: []callrules.BookingType{{ID: "guided", Title: "Review", Format: "working-session", ParticipantLimit: 4, Durations: []int{30}, SkillID: "working-session", SkillVersion: 1}}}
	for day := range 7 {
		template.Hours = append(template.Hours, callrules.BookingHours{Weekday: day, Start: "08:00", End: "18:00"})
	}
	commerceVerified(t, cw, k)
	host, err := cw.svc.BookingPage(context.Background(), cw.ref, k.result.Session.Token, callrules.BookingPageRequest{Action: "publish", AccountID: k.result.Account.AccountID, Settings: &template})
	require.NoError(t, err)
	return host.Settings.PageID
}

func newSlotWorld(t *testing.T, name string) *slotWorld {
	t.Helper()
	cw, k, c := ledgerCommerceFixture(t, name, 120)
	if cw == nil {
		return nil
	}
	return &slotWorld{cw: cw, k: k, c: c, pageID: publishSlotPage(t, cw, k)}
}

// slots lists the page's slots through svc as a visitor.
func (w *slotWorld) slots(t *testing.T, svc *Service, pageID string) []time.Time {
	t.Helper()
	out, err := svc.BookingPage(context.Background(), w.cw.ref, "", callrules.BookingPageRequest{Action: "slots", PageID: pageID, TypeID: "guided", DurationMinutes: 30})
	require.NoError(t, err)
	return parseSlots(t, out.Slots)
}

func parseSlots(t *testing.T, raw []string) []time.Time {
	t.Helper()
	out := make([]time.Time, 0, len(raw))
	for _, r := range raw {
		at, err := time.Parse(time.RFC3339, r)
		require.NoError(t, err)
		out = append(out, at)
	}
	return out
}

// intersectsHold is the test's own statement of the rule: a 30-minute slot's hold window
// opens 10 minutes early and meets a fill that overlaps it (touching does not).
func intersectsHold(slot, fillStart, fillEnd time.Time) bool {
	return slot.Add(-callrules.ScheduledCallOpensEarly).Before(fillEnd) && slot.Add(30*time.Minute).After(fillStart)
}

func without(slots []time.Time, drop func(time.Time) bool) []time.Time {
	out := []time.Time{}
	for _, s := range slots {
		if !drop(s) {
			out = append(out, s)
		}
	}
	return out
}

// TestSlotsInTheNearTermSkipFullTimes: a near-term slot whose hold window meets a full
// time is left out, including one whose first 10 minutes (the early opening) run into it
// while its start does not; every other slot stays.
func TestSlotsInTheNearTermSkipFullTimes(t *testing.T) {
	w := newSlotWorld(t, "slots-near-full")
	if w == nil {
		return
	}
	all := w.slots(t, w.cw.svc, w.pageID)
	require.Greater(t, len(all), 30)
	near := all[2]
	// A fill that ends 5 minutes before another slot starts: only its early minutes touch.
	early := all[12]
	w.cw.fill(near, 30, 120, 0)
	w.cw.fill(early.Add(-35*time.Minute), 30, 120, 0)
	got := w.slots(t, w.cw.svc, w.pageID)
	want := without(all, func(s time.Time) bool {
		return intersectsHold(s, near, near.Add(30*time.Minute)) || intersectsHold(s, early.Add(-35*time.Minute), early.Add(-5*time.Minute))
	})
	require.Equal(t, want, got)
	require.NotContains(t, got, near)
	require.NotContains(t, got, early, "a slot whose early minutes run into a full time is left out")
	require.Less(t, len(got), len(all))
	require.Greater(t, len(got), len(all)-30)
}

// TestSlotsBeyondTheNearTermListEveryOpenHour: past the near term capacity does not
// shorten the list (reserve freely), even over a time that is full now.
func TestSlotsBeyondTheNearTermListEveryOpenHour(t *testing.T) {
	w := newSlotWorld(t, "slots-far")
	if w == nil {
		return
	}
	all := w.slots(t, w.cw.svc, w.pageID)
	edge := w.cw.clock.Now().Add(14 * 24 * time.Hour)
	var far []time.Time
	for _, s := range all {
		if !s.Before(edge) {
			far = append(far, s)
		}
	}
	require.NotEmpty(t, far, "the horizon reaches past the near term")
	target := far[len(far)/2]
	w.cw.fill(target, 30, 120, 0)
	got := w.slots(t, w.cw.svc, w.pageID)
	require.Equal(t, all, got)
	require.Contains(t, got, target)
}

// TestHostWhoCannotCoverAMeetingTypeListsNoSlots: the funding half. A host whose available
// balance does not cover the type's reserve gets the whole slots call answered
// host_not_taking_bookings (not an empty list, and never an amount).
func TestHostWhoCannotCoverAMeetingTypeListsNoSlots(t *testing.T) {
	w := newSlotWorld(t, "slots-funding")
	if w == nil {
		return
	}
	require.NotEmpty(t, w.slots(t, w.cw.svc, w.pageID))
	lowerBalanceTo(t, w.cw, w.k.result.Account.KeyID, 1)
	_, err := w.cw.svc.BookingPage(context.Background(), w.cw.ref, "", callrules.BookingPageRequest{Action: "slots", PageID: w.pageID, TypeID: "guided", DurationMinutes: 30})
	require.Equal(t, "host_not_taking_bookings", callrules.ReasonOf(err), "%v", err)
	require.NotContains(t, strings.ToLower(err.Error()), "balance")
	require.NotContains(t, err.Error(), "cents")
}

// TestSlotsReadThroughAnotherReplicaSeeTheFullTime: a booking another host made through
// one Service takes the last seats of a time, and slots read through a second Service on
// the same database leave that time out (the holds are the database's, not a Service's).
func TestSlotsReadThroughAnotherReplicaSeeTheFullTime(t *testing.T) {
	w := newSlotWorld(t, "slots-replica")
	if w == nil {
		return
	}
	k2 := accountRegister(t, w.cw, newSoftwareAuthenticator(t))
	page2 := publishSlotPage(t, w.cw, k2)
	replica := capacityReplica(t, w.cw)
	replica.commerce = func() CommerceConfig { return *w.c }
	all := w.slots(t, replica, w.pageID)
	target := all[3]
	// 115 of 120 seats stand taken: the second host's 4-seat booking fits, a second does not.
	w.cw.fill(target.Add(-time.Hour), 120, 115, 0)
	require.Contains(t, w.slots(t, replica, w.pageID), target)
	_, err := w.cw.svc.BookingPage(context.Background(), w.cw.ref, "", callrules.BookingPageRequest{Action: "book", PageID: page2, TypeID: "guided", Start: target.Format(time.RFC3339), DurationMinutes: 30, InviteeName: "Taylor", TimeZone: "UTC", RequestID: "b99816da-9c52-4b59-85e1-68bc127e497a"})
	require.NoError(t, err)
	for _, svc := range []*Service{replica, w.cw.svc} {
		got := w.slots(t, svc, w.pageID)
		require.NotContains(t, got, target)
		require.Equal(t, without(all, func(s time.Time) bool {
			return intersectsHold(s, target.Add(-callrules.ScheduledCallOpensEarly), target.Add(30*time.Minute))
		}), got)
	}
}

// TestSlotsForAMovingBookingLeaveOutItsOwnHold: the list for a booking being moved does not
// count the booking's own hold, so its time stays offered where a new booking would be full.
func TestSlotsForAMovingBookingLeaveOutItsOwnHold(t *testing.T) {
	w := newSlotWorld(t, "slots-move")
	if w == nil {
		return
	}
	ctx := context.Background()
	all := w.slots(t, w.cw.svc, w.pageID)
	target := all[3]
	w.cw.fill(target.Add(-time.Hour), 120, 116, 0) // exactly one 4-seat booking fits
	booked, err := w.cw.svc.BookingPage(ctx, w.cw.ref, "", callrules.BookingPageRequest{Action: "book", PageID: w.pageID, TypeID: "guided", Start: target.Format(time.RFC3339), DurationMinutes: 30, InviteeName: "Taylor", TimeZone: "UTC", RequestID: "b99816da-9c52-4b59-85e1-68bc127e497a"})
	require.NoError(t, err)
	moving, err := w.cw.svc.BookingPage(ctx, w.cw.ref, "", callrules.BookingPageRequest{Action: "slots", ManageToken: booked.Booking.ManageToken})
	require.NoError(t, err)
	require.Contains(t, parseSlots(t, moving.Slots), target, "a move never collides with its own hold")
	// The start 30 minutes later still overlaps the own hold only, and is offered too.
	require.Contains(t, parseSlots(t, moving.Slots), target.Add(30*time.Minute))
}
