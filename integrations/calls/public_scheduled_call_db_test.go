package calls

import (
	"context"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
)

func TestPublicScheduledCallDatabaseCarriesSkillIntoRealRoom(t *testing.T) {
	cw, k, _ := commerceFixture(t, "public-guided-room")
	if cw == nil {
		return
	}
	ctx := context.Background()
	key := k.result.Account.KeyID
	cfg := callrules.CallConfiguration{ParticipantLimit: 2, DurationMinutes: 15, Insights: true, RateVersion: callrules.GuidanceRateVersion}
	start := cw.clock.Now().Add(15 * time.Minute)
	const bookingID = "test-public-guided-booking"
	write := func(op string, when time.Time, create bool) (*bookingRow, error) {
		release, err := cw.svc.gates(ctx, accountGate(key), keyGate(key), bookingGate(bookingID))
		if err != nil {
			return nil, err
		}
		defer release()
		return cw.svc.publicScheduledWrite(memql.ContextWithFreshRead(ctx), cw.ref, key, bookingID, op, when, "Planning", cfg, "working-session", 1, op, create, callrules.BookingAvailabilityRules{})
	}
	_, err := write("anonymous-create", start, true)
	require.Error(t, err, "a page cannot authorize an unfunded, unverified account")
	commerceVerified(t, cw, k)
	b, err := write("anonymous-create", start, true)
	require.NoError(t, err)
	require.True(t, b.HistoryPending)
	require.Equal(t, "anonymous-create", publicBookingMetadata(*b))
	before, err := cw.svc.publicScheduledGuestLink(ctx, cw.ref, *b)
	require.NoError(t, err)
	hostBefore, err := cw.svc.publicScheduledHostLink(ctx, cw.ref, *b)
	require.NoError(t, err)
	require.NotContains(t, before, "&h=")
	require.Contains(t, hostBefore, "&h=")
	// The host pays: the booking sets aside its maximum cost (booking_reserve.go).
	require.EqualValues(t, 14, *commerceDoSnapshot(t, cw, k).Account.ReservedCents)
	b, err = write("anonymous-move", start.Add(10*time.Minute), false)
	require.NoError(t, err)
	require.Equal(t, "anonymous-move", publicBookingMetadata(*b))
	after, err := cw.svc.publicScheduledGuestLink(ctx, cw.ref, *b)
	require.NoError(t, err)
	hostAfter, err := cw.svc.publicScheduledHostLink(ctx, cw.ref, *b)
	require.NoError(t, err)
	require.NotEqual(t, before, after)
	require.NotEqual(t, hostBefore, hostAfter)
	token := func(link, name string) string {
		u, err := url.Parse(link)
		require.NoError(t, err)
		parts, err := url.ParseQuery(u.Fragment)
		require.NoError(t, err)
		return parts.Get(name)
	}
	_, _, err = cw.joinBy(callrules.JoinBody{Token: token(before, "j")})
	require.ErrorIs(t, err, callrules.ErrNotFound)
	guidance := workflowDo(t, cw, k, callrules.WorkflowRequest{Action: "snapshot_binding", BookingID: b.ID})
	require.Equal(t, "working-session", guidance.Binding.SkillID)
	require.True(t, guidance.Binding.HostFacilitates)
	require.Empty(t, guidance.Binding.Bindings)
	cw.clock.Advance(25 * time.Minute)
	guest, guestSession, err := cw.joinBy(callrules.JoinBody{Token: token(after, "j")})
	require.NoError(t, err)
	require.NotEqual(t, callrules.OutcomeAdmit, guest.Outcome)
	_, err = cw.svc.Workflow(ctx, cw.ref, guestSession.Token, callrules.WorkflowRequest{Action: "start", SkillID: "working-session", Version: 1, IdempotencyKey: "anonymous-start"})
	require.Error(t, err, "the invitee cannot facilitate")
	_, _, err = cw.svc.Join(ctx, cw.ref, k.result.Session, callrules.JoinBody{HostToken: token(hostAfter, "h"), Name: "Host", Confirm: confirmed})
	require.NoError(t, err)
	live := workflowDo(t, cw, k, callrules.WorkflowRequest{Action: "snapshot"})
	require.NotNil(t, live.Binding)
	require.Nil(t, live.Run)
	// The invitee opened this room, so it was created naming no host seat. The host
	// link's seat became the room's host when it was admitted (Service.hostIsIn), and
	// that is what makes the person who published the page the call's facilitator.
	hostSeat := live.Binding.Bindings["facilitator"]
	require.NotEmpty(t, hostSeat)
	require.True(t, live.Facilitation.IsFacilitator)
	require.Equal(t, hostSeat, live.Facilitation.SeatID)
	// The facilitator role belongs to the room's current facilitator in every call, not
	// only in a booking whose host facilitates, so a start may not hand it to another
	// admitted seat. (A seat nobody occupies is refused earlier, as an invalid binding.)
	require.NoError(t, cw.svc.Host(ctx, *k.result.Session, callrules.HostActionRequest{Action: callrules.HostAdmit, Seat: guestSession.SeatID}))
	admitted, err := cw.svc.Queue(ctx, guestSession)
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, admitted.Outcome)
	_, err = cw.svc.Workflow(ctx, cw.ref, k.result.Session.Token, callrules.WorkflowRequest{Action: "start", SkillID: "working-session", Version: 1, Bindings: map[string]string{"facilitator": guestSession.SeatID}, IdempotencyKey: "wrong-facilitator"})
	require.ErrorContains(t, err, "workflow_facilitator_binding")
	running := workflowDo(t, cw, k, callrules.WorkflowRequest{Action: "start", SkillID: "working-session", Version: 1, IdempotencyKey: "start-published-guidance"})
	require.Equal(t, "working-session", running.Run.DefinitionID)
	require.Equal(t, hostSeat, running.Run.Bindings["facilitator"])
	require.Equal(t, callrules.PreviewReservation(cfg), *commerceDoSnapshot(t, cw, k).Account.ReservedCents)
	_, err = write("move-live", start.Add(2*time.Hour), false)
	require.ErrorContains(t, err, callrules.ReasonStarted)
	require.NoError(t, cw.svc.Host(ctx, *k.result.Session, callrules.HostActionRequest{Action: callrules.HostEnd}))
}

func commerceDoSnapshot(t *testing.T, cw *callWorld, k accountTestKey) callrules.AccountResult {
	t.Helper()
	result, err := cw.svc.Account(context.Background(), cw.ref, k.result.Session.Token, nil)
	require.NoError(t, err)
	return result
}

func TestPublicScheduledCallDatabaseSharesDirectCollisionGate(t *testing.T) {
	cw, k, _ := commerceFixture(t, "public-booking-collision")
	if cw == nil {
		return
	}
	commerceVerified(t, cw, k)
	ctx := context.Background()
	key := k.result.Account.KeyID
	cfg := callrules.CallConfiguration{ParticipantLimit: 2, DurationMinutes: 30, RateVersion: callrules.PreviewRateVersion}
	when := cw.clock.Now().Add(1 * time.Hour)
	quote, err := cw.svc.Account(ctx, cw.ref, k.result.Session.Token, &callrules.AccountRequest{Action: "quote_call", AccountID: key, ParticipantLimit: 2, DurationMinutes: 30})
	require.NoError(t, err)
	const publicID = "test-public-racing-booking"
	public := func(start time.Time) (*bookingRow, error) {
		release, err := cw.svc.gates(ctx, accountGate(key), keyGate(key), bookingGate(publicID))
		if err != nil {
			return nil, err
		}
		defer release()
		return cw.svc.publicScheduledWrite(memql.ContextWithFreshRead(ctx), cw.ref, key, publicID, "book", start, "Introduction", cfg, "", 0, "receipt", true, callrules.BookingAvailabilityRules{})
	}
	type outcome struct {
		public bool
		err    error
	}
	results := make(chan outcome, 2)
	start := make(chan struct{})
	go func() { <-start; _, err := public(when); results <- outcome{true, err} }()
	go func() {
		<-start
		_, err := cw.svc.Schedule(ctx, *k.result.Session, callrules.ScheduleRequest{Title: "Direct", Start: when.Add(15 * time.Minute), Minutes: 30, QuoteID: quote.Quote.QuoteID, IdempotencyKey: "direct-race-booking"})
		results <- outcome{false, err}
	}()
	close(start)
	first, second := <-results, <-results
	if first.err != nil {
		first, second = second, first
	}
	require.NoError(t, first.err)
	require.ErrorIs(t, second.err, callrules.ErrOverlaps)
	if !first.public {
		_, err = public(when.Add(time.Hour))
		require.NoError(t, err)
	}
	b, err := cw.svc.store.bookingByID(ctx, cw.owner, "", publicID)
	require.NoError(t, err)
	require.NotNil(t, b)
	require.NoError(t, cw.svc.publicScheduledCancel(ctx, cw.ref, key, b, "cancelled receipt"))
	cancelled, err := cw.svc.store.bookingByID(memql.ContextWithFreshRead(ctx), cw.owner, "", b.ID)
	require.NoError(t, err)
	require.Equal(t, callrules.BookingCancelled, cancelled.status())
	require.Equal(t, "cancelled receipt", publicBookingMetadata(*cancelled))
	require.NoError(t, cw.svc.publicScheduledCancel(ctx, cw.ref, key, cancelled, "cancelled receipt"))
	require.ErrorIs(t, cw.svc.publicScheduledCancel(ctx, cw.ref, "some-other-key", cancelled, "bad"), callrules.ErrNotFound)
	oldLink, err := cw.svc.publicScheduledGuestLink(ctx, cw.ref, *b)
	require.NoError(t, err)
	_, _, err = cw.joinBy(callrules.JoinBody{Token: strings.Split(oldLink, "#j=")[1]})
	require.ErrorContains(t, err, callrules.ReasonCancelled)
}
