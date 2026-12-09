package calls

import (
	"context"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
)

// booking_reserve_db_test.go -- paid reservations (booking_reserve.go): a booking sets
// aside its configuration's maximum cost from the payer's available balance, and returns
// it on a cancellation, an end that passes unopened, or the hand-over to the room. A
// 2-person hour quotes 30 cents, a 3-person hour 45 and a 2-person half hour 15.

// reserveWorld is a funded account with the configured-call policy on. credit is the
// simulated balance in cents.
func reserveWorld(t *testing.T, name string, credit int64) (*callWorld, accountTestKey, callrules.Session) {
	t.Helper()
	cw := newCallWorld(t, name, 120)
	if cw == nil {
		return nil, accountTestKey{}, callrules.Session{}
	}
	_, err := cw.builtin(actorContext(cw.developer, auth.RoleDeveloper), "callsPolicySet", map[string]any{"siteId": cw.site, "simulatedFunding": 1, "callConfiguration": 1, "maxPeople": 100, "maxScheduledMinutes": 1440, "roomJoinsPerMinute": 1000})
	require.NoError(t, err)
	k := accountRegister(t, cw, newSoftwareAuthenticator(t))
	// A top-up is at least 1000 cents; a smaller balance is a settlement of earlier use.
	seedSimulatedCredit(t, cw, k.result.Account.KeyID, 1000)
	if credit < 1000 {
		lowerBalanceTo(t, cw, k.result.Account.KeyID, credit)
	}
	return cw, k, *k.result.Session
}

// reserveBook books a quoted call n people for minutes, hours ahead of now.
func reserveBook(t *testing.T, cw *callWorld, svc *Service, k accountTestKey, host callrules.Session, n, minutes int, hoursAhead int, nonce string) (callrules.ScheduledCall, error) {
	t.Helper()
	q := meteredQuote(t, cw, k, n, minutes)
	return svc.Schedule(context.Background(), host, callrules.ScheduleRequest{Start: cw.clock.Now().Add(time.Duration(hoursAhead) * time.Hour), Minutes: minutes, QuoteID: q.QuoteID, IdempotencyKey: "reserve-booking-" + nonce + "-0001", Title: "Reserved"})
}

type amounts struct{ balance, reserved, available int64 }

func accountAmounts(t *testing.T, cw *callWorld, host callrules.Session) amounts {
	t.Helper()
	out, err := cw.svc.Account(context.Background(), cw.ref, host.Token, nil)
	require.NoError(t, err)
	return amounts{*out.Account.BalanceCents, *out.Account.ReservedCents, *out.Account.AvailableCents}
}

func bookingOf(t *testing.T, cw *callWorld, id string) *bookingRow {
	t.Helper()
	b, err := cw.svc.store.bookingByID(memql.ContextWithFreshRead(context.Background()), cw.owner, "", id)
	require.NoError(t, err)
	require.NotNil(t, b)
	return b
}

func TestBookingSetsAsideItsMaximumCost(t *testing.T) {
	cw, k, host := reserveWorld(t, "reserve-set", 1000)
	if cw == nil {
		return
	}
	require.Equal(t, amounts{1000, 0, 1000}, accountAmounts(t, cw, host))
	booked, err := reserveBook(t, cw, cw.svc, k, host, 2, 60, 2, "set")
	require.NoError(t, err)
	require.EqualValues(t, 30, bookingOf(t, cw, booked.ID).UsageReservedCents)
	// No money moved: the balance stands, and the reserve is set aside from available.
	require.Equal(t, amounts{1000, 30, 970}, accountAmounts(t, cw, host))
	available, err := cw.svc.availableCents(context.Background(), cw.ref, k.result.Account.KeyID)
	require.NoError(t, err)
	require.EqualValues(t, 970, available)
	require.Len(t, cw.rowsOf(simulationWalletConcept), 1, "a booking wrote a wallet entry")
	// Another replica sees the same amounts.
	replica, err := allowanceReplica(t, cw).Account(context.Background(), cw.ref, host.Token, nil)
	require.NoError(t, err)
	require.EqualValues(t, 970, *replica.Account.AvailableCents)
}

func TestBookingRefusedWhenAvailableDoesNotCover(t *testing.T) {
	cw, k, host := reserveWorld(t, "reserve-refuse", 70)
	if cw == nil {
		return
	}
	_, err := reserveBook(t, cw, cw.svc, k, host, 2, 60, 2, "a")
	require.NoError(t, err)
	_, err = reserveBook(t, cw, cw.svc, k, host, 2, 60, 4, "b")
	require.NoError(t, err)
	// 70 covers a third call's 30 as a balance, but 10 is what is left available.
	_, err = reserveBook(t, cw, cw.svc, k, host, 2, 60, 6, "c")
	require.Error(t, err)
	require.Equal(t, "insufficient_balance", callrules.ReasonOf(err))
	require.Equal(t, amounts{70, 60, 10}, accountAmounts(t, cw, host))
	require.Len(t, cw.rowsOf(scheduledCallConcept), 2, "a refused booking was written")
	// The refusal wrote no capacity hold either.
	holds, err := cw.svc.store.holdsOverlapping(context.Background(), mediaPool, callrules.Interval{Start: cw.clock.Now(), End: cw.clock.Now().Add(24 * time.Hour)})
	require.NoError(t, err)
	require.Len(t, holds, 2)
}

func TestMoveRepricesTheReserve(t *testing.T) {
	cw, k, host := reserveWorld(t, "reserve-move", 40)
	if cw == nil {
		return
	}
	ctx := context.Background()
	booked, err := reserveBook(t, cw, cw.svc, k, host, 2, 60, 2, "m")
	require.NoError(t, err)
	require.Equal(t, amounts{40, 30, 10}, accountAmounts(t, cw, host))
	move := func(n, minutes int, nonce string) (callrules.ScheduledCall, error) {
		q := meteredQuote(t, cw, k, n, minutes)
		return cw.svc.Reschedule(ctx, host, booked.ID, callrules.ScheduleRequest{Start: booked.Start.Add(time.Hour), Minutes: minutes, QuoteID: q.QuoteID, IdempotencyKey: "reserve-move-" + nonce + "-01", Title: "Moved"})
	}
	// Only 10 is available, but the booking's own 30 is released in the same decision, so
	// a call of the same cost moves.
	_, err = move(2, 60, "same")
	require.NoError(t, err)
	require.Equal(t, amounts{40, 30, 10}, accountAmounts(t, cw, host))
	// 45 is more than the 40 the balance holds in all: refused, and the old reserve stands.
	_, err = move(3, 60, "dear")
	require.Equal(t, "insufficient_balance", callrules.ReasonOf(err))
	require.Equal(t, amounts{40, 30, 10}, accountAmounts(t, cw, host))
	// A cheaper quote holds the new amount only.
	_, err = move(2, 30, "cheap")
	require.NoError(t, err)
	require.EqualValues(t, 15, bookingOf(t, cw, booked.ID).UsageReservedCents)
	require.Equal(t, amounts{40, 15, 25}, accountAmounts(t, cw, host))
}

func TestCancelReturnsTheWholeReserve(t *testing.T) {
	cw, k, host := reserveWorld(t, "reserve-cancel", 1000)
	if cw == nil {
		return
	}
	booked, err := reserveBook(t, cw, cw.svc, k, host, 2, 60, 2, "c")
	require.NoError(t, err)
	require.Equal(t, amounts{1000, 30, 970}, accountAmounts(t, cw, host))
	require.NoError(t, cw.svc.Cancel(context.Background(), host, booked.ID))
	require.Equal(t, amounts{1000, 0, 1000}, accountAmounts(t, cw, host))
	require.Len(t, cw.rowsOf(simulationWalletConcept), 1, "a cancellation wrote a wallet entry")
}

func TestUnopenedBookingReleasesAtItsEnd(t *testing.T) {
	cw, k, host := reserveWorld(t, "reserve-end", 1000)
	if cw == nil {
		return
	}
	booked, err := reserveBook(t, cw, cw.svc, k, host, 2, 60, 2, "e")
	require.NoError(t, err)
	cw.advanceTo(booked.Start.Add(time.Hour).Add(-time.Minute))
	require.Equal(t, amounts{1000, 30, 970}, accountAmounts(t, cw, host), "released before the booked end")
	cw.advanceTo(booked.Start.Add(time.Hour))
	require.Equal(t, amounts{1000, 0, 1000}, accountAmounts(t, cw, host), "still held at the booked end")
	// Nothing was written to release it: the row still names the amount.
	require.EqualValues(t, 30, bookingOf(t, cw, booked.ID).UsageReservedCents)
}

// interleaveRoomWriteEngine runs hook once, just before the room row of an opening is
// written: the booking is marked started by then and the room does not exist yet.
type interleaveRoomWriteEngine struct {
	Engine
	once sync.Once
	hook func()
}

func (e *interleaveRoomWriteEngine) Execute(ctx context.Context, query string) (any, error) {
	if strings.Contains(query, "createCallsRoom(") {
		e.once.Do(e.hook)
	}
	return e.Engine.Execute(ctx, query)
}

func TestOpeningHandsTheReserveToTheRoomOnce(t *testing.T) {
	cw, k, host := reserveWorld(t, "reserve-open", 1000)
	if cw == nil {
		return
	}
	ctx := context.Background()
	booked, err := reserveBook(t, cw, cw.svc, k, host, 2, 60, 1, "o")
	require.NoError(t, err)
	cw.advanceTo(booked.Start)
	require.Equal(t, amounts{1000, 30, 970}, accountAmounts(t, cw, host))

	// Between the two writes of the opening -- the booking marked started, its room not
	// written -- the 30 is still counted, once.
	var between amounts
	replica := *cw.svc
	store := *replica.store
	store.engine = &interleaveRoomWriteEngine{Engine: store.engine, hook: func() {
		require.Equal(t, callrules.BookingStarted, bookingOf(t, cw, booked.ID).status())
		between = accountAmounts(t, cw, host)
	}}
	replica.store = &store
	_, live, err := replica.Join(ctx, cw.ref, &host, callrules.JoinBody{HostToken: booked.HostToken, Name: "Host", Confirm: confirmed})
	require.NoError(t, err)
	require.NotEmpty(t, live.Token)
	require.Equal(t, amounts{1000, 30, 970}, between, "between the booking's start and the room's write")

	// Once the room is written its reserve counts and the booking's does not: 30, not 60.
	require.Equal(t, amounts{1000, 30, 970}, accountAmounts(t, cw, host))
	rooms, err := cw.svc.store.openRoomsForKey(memql.ContextWithFreshRead(ctx), cw.owner, "", k.result.Account.KeyID)
	require.NoError(t, err)
	require.Len(t, rooms, 1)
	require.EqualValues(t, 30, rooms[0].UsageReservedCents)
	counted, err := cw.svc.bookingReserveFor(memql.ContextWithFreshRead(ctx), cw.owner, "", cw.site, k.result.Account.KeyID, "")
	require.NoError(t, err)
	require.Zero(t, counted, "the started booking's reserve counted beside its room's")
}

func TestSettlementChargesUseAndReturnsTheRest(t *testing.T) {
	cw, k, host := reserveWorld(t, "reserve-settle", 1000)
	if cw == nil {
		return
	}
	ctx := context.Background()
	booked, err := reserveBook(t, cw, cw.svc, k, host, 2, 60, 1, "s")
	require.NoError(t, err)
	cw.advanceTo(booked.Start)
	joined, live, err := cw.svc.Join(ctx, cw.ref, &host, callrules.JoinBody{HostToken: booked.HostToken, Name: "Host", Confirm: confirmed})
	require.NoError(t, err)
	require.Equal(t, amounts{1000, 30, 970}, accountAmounts(t, cw, host))
	rooms, err := cw.svc.store.openRoomsForKey(memql.ContextWithFreshRead(ctx), cw.owner, "", k.result.Account.KeyID)
	require.NoError(t, err)
	require.Len(t, rooms, 1)
	cw.clock.Advance(time.Second)
	cw.media.setPresent(rooms[0].MediaRoom, MediaParticipant{SID: "reserve-sid", Identity: joined.Identity, JoinedAt: cw.clock.Now()})
	require.NoError(t, applyJoined(cw, rooms[0].MediaRoom, joined.Identity, "reserve-sid"))
	cw.clock.Advance(10 * time.Minute)
	require.NoError(t, cw.svc.Host(ctx, live, callrules.HostActionRequest{Action: callrules.HostEnd}))
	after := accountAmounts(t, cw, host)
	require.Zero(t, after.reserved, "the reserve outlived the call")
	require.Less(t, after.balance, int64(1000), "use was not charged")
	require.GreaterOrEqual(t, after.balance, int64(970), "more than the reserve was charged")
	require.Equal(t, after.balance, after.available)
}

func applyJoined(cw *callWorld, room, identity, sid string) error {
	_, err := cw.svc.applyMediaEvent(context.Background(), mediaEvent{Kind: eventParticipantJoined, Room: room, Identity: identity, ParticipantSID: sid, At: cw.clock.Now()})
	return err
}

// TestBookingAndSettlementOnTwoReplicasNeverGoNegative: two replicas decide against one
// account at once. Two bookings of 30 against 40 take exactly one (the payer's gate
// serializes them, so the second sees the first's reserve); a booking racing the
// settlement of an open room never leaves available below zero or counts a reserve twice.
func TestBookingAndSettlementOnTwoReplicasNeverGoNegative(t *testing.T) {
	cw, k, host := reserveWorld(t, "reserve-race", 40)
	if cw == nil {
		return
	}
	ctx := context.Background()
	replica := allowanceReplica(t, cw)
	svcs := []*Service{cw.svc, replica}

	var wg sync.WaitGroup
	results := make([]error, 2)
	quotes := []*callrules.CallQuote{meteredQuote(t, cw, k, 2, 60), meteredQuote(t, cw, k, 2, 60)}
	for i, svc := range svcs {
		wg.Add(1)
		go func(i int, svc *Service) {
			defer wg.Done()
			_, results[i] = svc.Schedule(ctx, host, callrules.ScheduleRequest{Start: cw.clock.Now().Add(time.Duration(2+2*i) * time.Hour), Minutes: 60, QuoteID: quotes[i].QuoteID, IdempotencyKey: fmt.Sprintf("race-two-%d-000001", i), Title: "Race"})
		}(i, svc)
	}
	wg.Wait()
	won := 0
	for _, err := range results {
		if err == nil {
			won++
			continue
		}
		require.Equal(t, "insufficient_balance", callrules.ReasonOf(err), "%v", err)
	}
	require.Equal(t, 1, won, "two bookings of 30 against 40: %v", results)
	require.Equal(t, amounts{40, 30, 10}, accountAmounts(t, cw, host))

	// A booking racing an open room's settlement. Cancel the booking above first.
	rows := cw.rowsOf(scheduledCallConcept)
	require.Len(t, rows, 1)
	for id := range rows {
		require.NoError(t, cw.svc.Cancel(ctx, host, memql.BareShortId(id)))
	}
	q := meteredQuote(t, cw, k, 2, 60)
	started, err := cw.svc.Start(ctx, host, callrules.StartBody{Name: "Host", Confirm: confirmed, QuoteID: q.QuoteID, IdempotencyKey: "race-room-start-0001"})
	require.NoError(t, err)
	require.Equal(t, amounts{40, 30, 10}, accountAmounts(t, cw, host))
	bookQuote := meteredQuote(t, cw, k, 2, 60)
	var bookErr, endErr error
	wg.Add(2)
	go func() {
		defer wg.Done()
		_, bookErr = replica.Schedule(ctx, host, callrules.ScheduleRequest{Start: cw.clock.Now().Add(3 * time.Hour), Minutes: 60, QuoteID: bookQuote.QuoteID, IdempotencyKey: "race-after-room-0001", Title: "After"})
	}()
	go func() {
		defer wg.Done()
		endErr = cw.svc.Host(ctx, host, callrules.HostActionRequest{Action: callrules.HostEnd})
	}()
	wg.Wait()
	require.NoError(t, endErr)
	_ = started
	got := accountAmounts(t, cw, host)
	require.GreaterOrEqual(t, got.available, int64(0))
	require.Equal(t, got.balance, got.reserved+got.available, "a reserve was counted twice or lost: %+v", got)
	if bookErr == nil {
		require.EqualValues(t, 30, got.reserved, "the booking's reserve is the only one left: %+v", got)
	} else {
		require.Equal(t, "insufficient_balance", callrules.ReasonOf(bookErr), "%v", bookErr)
		require.Zero(t, got.reserved)
	}
}

func TestDelegatedBookingCountsAgainstTheGrantLimit(t *testing.T) {
	cw, k, c := commerceFixture(t, "reserve-delegated")
	if cw == nil {
		return
	}
	cleanupDelegationTestRows(t, cw)
	c.ValidUntil = cw.clock.Now().Add(3 * time.Hour)
	commerceVerified(t, cw, k)
	grantReq := delegationTestRequest(cw)
	grantReq.MaxCallCents, grantReq.PeriodLimitCents, grantReq.LifetimeLimitCents = 40, 40, 40
	credential, grant := delegationTestGrant(t, cw, k, grantReq)
	ctx := context.Background()
	host := *k.result.Session
	before := accountAmounts(t, cw, host)
	agent := func(req callrules.AgentRequest) (any, error) {
		return delegationTestAgent(t, cw, cw.svc, ctx, cw.ref, credential, req)
	}
	quote := func(n, minutes int) *callrules.CallQuote {
		out, err := agent(callrules.AgentRequest{Action: "quote", ParticipantLimit: n, DurationMinutes: minutes})
		require.NoError(t, err)
		return out.(*callrules.CallQuote)
	}

	// A call dearer than the grant's per-call limit (45 against 40) is refused at its
	// quote, and sets nothing aside.
	_, err := agent(callrules.AgentRequest{Action: "quote", ParticipantLimit: 3, DurationMinutes: 60})
	require.Equal(t, "delegation_call_limit", callrules.ReasonOf(err), "%v", err)
	require.Equal(t, before, accountAmounts(t, cw, host))

	// A booking within it sets aside the delegating account's balance and uses the
	// grant's spending allowance, as an open call would.
	q := quote(2, 60)
	first, err := agent(callrules.AgentRequest{Action: "schedule", IdempotencyKey: "agent-reserve-one-00001", QuoteID: q.QuoteID, Title: "First", Start: cw.clock.Now().Add(time.Hour)})
	require.NoError(t, err)
	booking := first.(callrules.ScheduledCall)
	require.EqualValues(t, 30, bookingOf(t, cw, booking.ID).UsageReservedCents)
	after := accountAmounts(t, cw, host)
	require.Equal(t, before.reserved+30, after.reserved)
	require.Equal(t, before.available-30, after.available)
	stored, err := cw.svc.store.delegation(memql.ContextWithFreshRead(ctx), cw.owner, "", grant)
	require.NoError(t, err)
	_, usage := delegationUsage(stored, "usage", cw.clock.Now())
	require.EqualValues(t, 30, usage)

	// A second 30 would pass the grant's 40 in all: refused by the grant, not the balance.
	q2 := quote(2, 60)
	_, err = agent(callrules.AgentRequest{Action: "schedule", IdempotencyKey: "agent-reserve-two-00001", QuoteID: q2.QuoteID, Title: "Second", Start: cw.clock.Now().Add(3 * time.Hour)})
	require.Contains(t, fmt.Sprint(err), "delegation_budget")
	require.Equal(t, after, accountAmounts(t, cw, host))
}

func TestBackfillReservesWhatTheBalanceCovers(t *testing.T) {
	cw, k, host := reserveWorld(t, "reserve-backfill", 160)
	if cw == nil {
		return
	}
	ctx := context.Background()
	key := k.result.Account.KeyID
	var ids []string
	for i, hours := range []int{2, 4, 6} {
		// Booked with the money to spare, then made legacy: the reserve cleared as a
		// booking made before reservations existed has none.
		b, err := reserveBook(t, cw, cw.svc, k, host, 2, 60, hours, fmt.Sprintf("bf%d", i))
		require.NoError(t, err)
		ids = append(ids, b.ID)
	}
	for _, id := range ids {
		row := bookingOf(t, cw, id)
		require.NoError(t, cw.svc.store.updateBooking(memql.ContextWithFreshRead(ctx), cw.owner, "", *row, map[string]any{"usageReservedCents": 0}, memql.VersionTimeAfter(row.Version, cw.clock.Now())))
	}
	// 160 of balance, 90 of bookings none of which holds anything: spend down to 70.
	require.Equal(t, amounts{160, 0, 160}, accountAmounts(t, cw, host))
	lowerBalanceTo(t, cw, key, 70)
	require.Equal(t, amounts{70, 0, 70}, accountAmounts(t, cw, host))

	run := func(who string, role auth.Role) ([]map[string]any, error) {
		return cw.builtin(actorContext(who, role), "callsReservationBackfill", map[string]any{})
	}
	_, err := run(cw.developer, auth.RoleDeveloper)
	require.Error(t, err)
	require.Contains(t, requireSentence(t, err), "cluster owner")
	for _, id := range ids {
		require.Zero(t, bookingOf(t, cw, id).UsageReservedCents, "a refused backfill wrote")
	}

	rows, err := run(cw.operator, auth.RoleOwner)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	payload, _ := rows[0]["payload"].(map[string]any)
	require.EqualValues(t, 2, payload["reserved"])
	left, _ := payload["left"].([]any)
	require.Len(t, left, 1)
	only, _ := left[0].(map[string]any)
	require.Equal(t, ids[2], only["bookingId"], "the soonest two are the ones reserved")
	require.EqualValues(t, 30, only["reserveCents"])
	require.EqualValues(t, 10, only["availableCents"])
	require.EqualValues(t, 30, bookingOf(t, cw, ids[0]).UsageReservedCents)
	require.EqualValues(t, 30, bookingOf(t, cw, ids[1]).UsageReservedCents)
	require.Zero(t, bookingOf(t, cw, ids[2]).UsageReservedCents, "an uncovered booking was written")
	require.Equal(t, amounts{70, 60, 10}, accountAmounts(t, cw, host))

	// Run again: nothing more is affordable, nothing changes, the same booking is left.
	rows, err = run(cw.operator, auth.RoleOwner)
	require.NoError(t, err)
	payload, _ = rows[0]["payload"].(map[string]any)
	require.EqualValues(t, 0, payload["reserved"])
	require.Len(t, payload["left"], 1)
	require.Equal(t, amounts{70, 60, 10}, accountAmounts(t, cw, host))
}

// lowerBalanceTo writes a wallet entry that spends the balance down to cents, as a
// settlement of earlier use would.
func lowerBalanceTo(t *testing.T, cw *callWorld, keyID string, cents int64) {
	t.Helper()
	release, err := cw.svc.gates(context.Background(), accountGate(keyID), keyGate(keyID))
	require.NoError(t, err)
	defer release()
	ctx := memql.ContextWithFreshRead(context.Background())
	wallet, err := cw.svc.simulatedWallet(ctx, cw.owner, "", cw.site, keyID)
	require.NoError(t, err)
	require.NotNil(t, wallet)
	entry := simulationWalletEntry{ID: callrules.HistoryDigest(nil, "test-lower", keyID, fmt.Sprint(cents))[:32], SiteID: cw.site, KeyID: keyID, Kind: "settlement", RequestDigest: callrules.HistoryDigest(nil, "test-lower-request", keyID), Version: memql.VersionTimeAfter(wallet.Version, cw.clock.Now()), BalanceCents: cents, DebitedCents: wallet.BalanceCents - cents, Pass: wallet.Pass, UsageRemainderUnits: wallet.UsageRemainderUnits}
	require.NoError(t, cw.svc.store.createSimulatedWalletEntry(ctx, cw.owner, "", entry))
}

// settleBetweenReads runs hook once, at the first room scan after a wallet read: the
// moment between availability's wallet read and its room and receipt scan.
type settleBetweenReads struct {
	Engine
	mu          sync.Mutex
	walletReads int
	fired       bool
	hook        func()
}

func (e *settleBetweenReads) Execute(ctx context.Context, query string) (any, error) {
	e.mu.Lock()
	run := false
	switch {
	case strings.Contains(query, "callsSimulatedWalletLatest("):
		e.walletReads++
	case strings.Contains(query, "callsOpenRoomsForKey(") && e.walletReads > 0 && !e.fired:
		e.fired, run = true, true
	}
	e.mu.Unlock()
	if run {
		e.hook()
	}
	return e.Engine.Execute(ctx, query)
}

// TestAvailabilityRereadsTheWalletAfterASettlement: a settlement takes no account gate, so
// a booking that read the wallet, then found the room's receipt, would count the room's
// reserve as released and book against money just charged. Balance 40, a room reserving
// 30 that really costs 30: once it settles only 10 is available, and a booking of 30
// racing it is refused.
func TestAvailabilityRereadsTheWalletAfterASettlement(t *testing.T) {
	cw, k, host := reserveWorld(t, "reserve-stable", 40)
	if cw == nil {
		return
	}
	ctx := context.Background()
	key := k.result.Account.KeyID
	q := meteredQuote(t, cw, k, 2, 60)
	start, err := cw.svc.Start(ctx, host, callrules.StartBody{Name: "Host", Confirm: confirmed, QuoteID: q.QuoteID, IdempotencyKey: "stable-room-start-0001"})
	require.NoError(t, err)
	guest, _, err := cw.join(start.Call.GuestToken, "Guest")
	require.NoError(t, err)
	cw.clock.Advance(time.Second)
	for _, p := range []struct{ id, sid string }{{start.Join.Identity, "stable-host"}, {guest.Identity, "stable-guest"}} {
		require.NoError(t, applyJoined(cw, start.Call.ID, p.id, p.sid))
	}
	cw.clock.Advance(60 * time.Minute)
	for _, p := range []struct{ id, sid string }{{start.Join.Identity, "stable-host"}, {guest.Identity, "stable-guest"}} {
		_, err = cw.svc.applyMediaEvent(ctx, mediaEvent{Kind: eventParticipantLeft, Room: start.Call.ID, Identity: p.id, ParticipantSID: p.sid, At: cw.clock.Now()})
		require.NoError(t, err)
	}
	bookQuote := meteredQuote(t, cw, k, 2, 60)

	replica := *allowanceReplica(t, cw)
	store := *replica.store
	hooked := &settleBetweenReads{Engine: store.engine}
	hooked.hook = func() {
		rooms, err := cw.svc.store.openRoomsForKey(memql.ContextWithFreshRead(ctx), cw.owner, "", key)
		require.NoError(t, err)
		require.Len(t, rooms, 1)
		cost, err := cw.svc.settleUsage(memql.ContextWithFreshRead(ctx), rooms[0], cw.clock.Now())
		require.NoError(t, err)
		require.Greater(t, *cost, int64(10), "the room must cost more than the balance left free")
	}
	store.engine = hooked
	replica.store = &store
	_, err = replica.Schedule(ctx, host, callrules.ScheduleRequest{Start: cw.clock.Now().Add(3 * time.Hour), Minutes: 60, QuoteID: bookQuote.QuoteID, IdempotencyKey: "stable-booking-00001", Title: "Stale"})
	require.True(t, hooked.fired, "the settlement did not land between the wallet read and the room scan")
	require.Equal(t, "insufficient_balance", callrules.ReasonOf(err), "booked against money just charged: %v", err)
	require.Empty(t, cw.rowsOf(scheduledCallConcept))
}

// TestOpeningIsCheckedAgainstTheBookingsReserves: an ad hoc call needs the AVAILABLE
// balance to cover its reserve, so it cannot take money an upcoming booking holds; a
// booked opening leaves out its own booking's reserve (and only that) when it checks.
func TestOpeningIsCheckedAgainstTheBookingsReserves(t *testing.T) {
	cw, k, host := reserveWorld(t, "reserve-adhoc", 100)
	if cw == nil {
		return
	}
	ctx := context.Background()
	big, err := reserveBook(t, cw, cw.svc, k, host, 100, 10, 5, "adhoc")
	require.NoError(t, err)
	require.Equal(t, amounts{100, 96, 4}, accountAmounts(t, cw, host))
	q := meteredQuote(t, cw, k, 2, 60)
	body := callrules.StartBody{Name: "Host", Confirm: confirmed, QuoteID: q.QuoteID, IdempotencyKey: "adhoc-start-000000001"}
	_, err = cw.svc.Start(ctx, host, body)
	require.Equal(t, "insufficient_balance", callrules.ReasonOf(err), "an ad hoc call took money a booking holds: %v", err)
	open, err := cw.svc.store.openRoomsForKey(memql.ContextWithFreshRead(ctx), cw.owner, "", k.result.Account.KeyID)
	require.NoError(t, err)
	require.Empty(t, open)
	// Cancelled, the booking holds nothing and the same call opens.
	require.NoError(t, cw.svc.Cancel(ctx, host, big.ID))
	_, err = cw.svc.Start(ctx, host, body)
	require.NoError(t, err)

}

// TestBookedOpeningLeavesOutItsOwnReserve: balance 40 and its own 30 held leaves 10, yet
// the booking opens, because its room's reserve replaces its booking's.
func TestBookedOpeningLeavesOutItsOwnReserve(t *testing.T) {
	ctx := context.Background()
	cw2, k2, host2 := reserveWorld(t, "reserve-booked-open", 40)
	if cw2 == nil {
		return
	}
	booked, err := reserveBook(t, cw2, cw2.svc, k2, host2, 2, 60, 1, "own")
	require.NoError(t, err)
	cw2.advanceTo(booked.Start)
	_, _, err = cw2.svc.Join(ctx, cw2.ref, &host2, callrules.JoinBody{HostToken: booked.HostToken, Name: "Host", Confirm: confirmed})
	require.NoError(t, err)
	require.Equal(t, amounts{40, 30, 10}, accountAmounts(t, cw2, host2))

}

// TestBookedOpeningRefusedWhenTheBalanceFellBelowItsReserve: the balance fell below the
// room's reserve since the booking, so it does not open.
func TestBookedOpeningRefusedWhenTheBalanceFellBelowItsReserve(t *testing.T) {
	ctx := context.Background()
	cw3, k3, host3 := reserveWorld(t, "reserve-booked-short", 40)
	if cw3 == nil {
		return
	}
	short, err := reserveBook(t, cw3, cw3.svc, k3, host3, 2, 60, 1, "short")
	require.NoError(t, err)
	lowerBalanceTo(t, cw3, k3.result.Account.KeyID, 20)
	cw3.advanceTo(short.Start)
	_, _, err = cw3.svc.Join(ctx, cw3.ref, &host3, callrules.JoinBody{HostToken: short.HostToken, Name: "Host", Confirm: confirmed})
	require.Equal(t, "insufficient_balance", callrules.ReasonOf(err), "%v", err)
}

// TestGuestBookingPageHostPaysAndNeverShowsTheBalance: the host's reserve grows with a
// guest's booking, a guest move replaces it (not adds), and a booking the host cannot
// cover answers host_not_taking_bookings, with no balance in it.
func TestGuestBookingPageHostPaysAndNeverShowsTheBalance(t *testing.T) {
	cw, k, _ := commerceFixture(t, "reserve-guest-page")
	if cw == nil {
		return
	}
	ctx := context.Background()
	token := k.result.Session.Token
	key := k.result.Account.AccountID
	template := callrules.BookingPageSettings{Title: "Studio", Published: true, TimeZone: "UTC",
		Types: []callrules.BookingType{{ID: "intro", Title: "Intro", Format: "one-on-one", Durations: []int{30}}}}
	for day := range 7 {
		template.Hours = append(template.Hours, callrules.BookingHours{Weekday: day, Start: "08:00", End: "18:00"})
	}
	commerceVerified(t, cw, k)
	host, err := cw.svc.BookingPage(ctx, cw.ref, token, callrules.BookingPageRequest{Action: "publish", AccountID: key, Settings: &template})
	require.NoError(t, err)
	pageID := host.Settings.PageID
	slots, err := cw.svc.BookingPage(ctx, cw.ref, "", callrules.BookingPageRequest{Action: "slots", PageID: pageID, TypeID: "intro", DurationMinutes: 30})
	require.NoError(t, err)
	require.Greater(t, len(slots.Slots), 6)
	reserved := func() int64 { return *commerceDoSnapshot(t, cw, k).Account.ReservedCents }
	base := reserved()

	booked, err := cw.svc.BookingPage(ctx, cw.ref, "", callrules.BookingPageRequest{Action: "book", PageID: pageID, TypeID: "intro", Start: slots.Slots[0], DurationMinutes: 30, InviteeName: "Taylor", TimeZone: "UTC", RequestID: "b99816da-9c52-4b59-85e1-68bc127e497a"})
	require.NoError(t, err)
	require.Equal(t, base+15, reserved(), "the host pays for a guest's booking")
	moved, err := cw.svc.BookingPage(ctx, cw.ref, "", callrules.BookingPageRequest{Action: "move", ManageToken: booked.Booking.ManageToken, Start: slots.Slots[3], TimeZone: "UTC", RequestID: "290edeba-595e-4480-9dce-d6365c0556f3"})
	require.NoError(t, err)
	require.NotEqual(t, booked.Booking.Start, moved.Booking.Start)
	require.Equal(t, base+15, reserved(), "a guest move replaces the reserve")

	// The host's funds fall to exactly what is held: a further booking is not covered.
	lowerBalanceTo(t, cw, k.result.Account.KeyID, base+15)
	for _, req := range []callrules.BookingPageRequest{
		{Action: "slots", PageID: pageID, TypeID: "intro", DurationMinutes: 30},
		{Action: "book", PageID: pageID, TypeID: "intro", Start: slots.Slots[6], DurationMinutes: 30, InviteeName: "Sam", TimeZone: "UTC", RequestID: "6ca42130-c4ef-478b-b81a-b7a247b2c505"},
	} {
		_, err = cw.svc.BookingPage(ctx, cw.ref, "", req)
		require.Equal(t, "host_not_taking_bookings", callrules.ReasonOf(err), "%s: %v", req.Action, err)
		require.NotContains(t, strings.ToLower(err.Error()), "balance")
		require.NotContains(t, err.Error(), fmt.Sprint(base+15))
	}
	require.Equal(t, base+15, reserved())
}

// TestBackfillRereadsTheWalletAfterASettlement (final review, recommendation 3): the
// reservation backfill holds no key gate, so a settlement can land between its wallet read and
// its room scan. A legacy booking of 30 beside a room that reserved 30 on a balance of 40: read
// before the settlement, the room's receipt already counts and 40 looks free, so the backfill
// would reserve 30 against money the settlement just spent. The stability loop reads the wallet
// again, sees it moved and decides from the new balance: the booking is left, not reserved.
func TestBackfillRereadsTheWalletAfterASettlement(t *testing.T) {
	cw, k, host := reserveWorld(t, "reserve-backfill-stable", 40)
	if cw == nil {
		return
	}
	ctx := context.Background()
	key := k.result.Account.KeyID
	b, err := reserveBook(t, cw, cw.svc, k, host, 2, 60, 5, "bfs")
	require.NoError(t, err)
	row := bookingOf(t, cw, b.ID)
	require.NoError(t, cw.svc.store.updateBooking(memql.ContextWithFreshRead(ctx), cw.owner, "", *row, map[string]any{"usageReservedCents": 0}, memql.VersionTimeAfter(row.Version, cw.clock.Now())))

	q := meteredQuote(t, cw, k, 2, 60)
	start, err := cw.svc.Start(ctx, host, callrules.StartBody{Name: "Host", Confirm: confirmed, QuoteID: q.QuoteID, IdempotencyKey: "bf-stable-room-start-01"})
	require.NoError(t, err)
	guest, _, err := cw.join(start.Call.GuestToken, "Guest")
	require.NoError(t, err)
	cw.clock.Advance(time.Second)
	for _, p := range []struct{ id, sid string }{{start.Join.Identity, "bfs-host"}, {guest.Identity, "bfs-guest"}} {
		require.NoError(t, applyJoined(cw, start.Call.ID, p.id, p.sid))
	}
	cw.clock.Advance(60 * time.Minute)
	for _, p := range []struct{ id, sid string }{{start.Join.Identity, "bfs-host"}, {guest.Identity, "bfs-guest"}} {
		_, err = cw.svc.applyMediaEvent(ctx, mediaEvent{Kind: eventParticipantLeft, Room: start.Call.ID, Identity: p.id, ParticipantSID: p.sid, At: cw.clock.Now()})
		require.NoError(t, err)
	}

	replica := *allowanceReplica(t, cw)
	store := *replica.store
	hooked := &settleBetweenReads{Engine: store.engine}
	hooked.hook = func() {
		rooms, err := cw.svc.store.openRoomsForKey(memql.ContextWithFreshRead(ctx), cw.owner, "", key)
		require.NoError(t, err)
		require.Len(t, rooms, 1)
		cost, err := cw.svc.settleUsage(memql.ContextWithFreshRead(ctx), rooms[0], cw.clock.Now())
		require.NoError(t, err)
		require.Greater(t, *cost, int64(10), "the room must cost more than the balance left free")
	}
	store.engine = hooked
	replica.store = &store
	done, miss, err := replica.backfillOne(ctx, callrules.SiteRef{OwnerUserID: cw.owner, SiteID: cw.site}, *bookingOf(t, cw, b.ID))
	require.NoError(t, err)
	require.True(t, hooked.fired, "the settlement did not land between the wallet read and the room scan")
	require.False(t, done, "reserved against money the settlement just spent")
	require.NotNil(t, miss, "the booking was neither reserved nor reported left")
	require.Less(t, miss.AvailableCents, miss.ReserveCents)
	require.Zero(t, bookingOf(t, cw, b.ID).UsageReservedCents)
}

// TestAnOvercommittedBalanceIsLogged (final review, recommendation 2): reserves above the
// balance read as zero available, and now say so, with the account and both amounts.
func TestAnOvercommittedBalanceIsLogged(t *testing.T) {
	cw, k, host := reserveWorld(t, "reserve-overcommit", 160)
	if cw == nil {
		return
	}
	key := k.result.Account.KeyID
	_, err := reserveBook(t, cw, cw.svc, k, host, 2, 60, 3, "oc")
	require.NoError(t, err)
	lowerBalanceTo(t, cw, key, 10)
	var logged strings.Builder
	previous := cw.svc.logger
	cw.svc.logger = slog.New(slog.NewTextHandler(&logged, nil))
	t.Cleanup(func() { cw.svc.logger = previous })
	require.Equal(t, amounts{10, 30, 0}, accountAmounts(t, cw, host))
	require.Contains(t, logged.String(), "reserves exceed its balance")
	require.Contains(t, logged.String(), "balanceCents=10")
	require.Contains(t, logged.String(), "reservedCents=30")
}
