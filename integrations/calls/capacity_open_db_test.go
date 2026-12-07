package calls

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
	callrules "github.com/znasllc-io/memql/component/calls"
)

// capacity_open_db_test.go -- openings against the capacity ledger (capacity_open.go):
// an instant start that fits holds its time before its room row, one with nothing free
// now opens with no hold and its host waits in the line, one that fits now but runs into
// reserved time is refused capacity_reserved, a waiting opener is admitted on its own poll
// (on either replica) with its time starting then, a booked call always opens and marks
// the part past its booked end that did not fit, and a call's hold follows it: released
// when it ends, its talk load freed when transcription stops. Design
// 2026-11-30-calls-capacity.md, "Instant starts wait in line"; plan task E7.
//
// Postgres-gated like the rest of the package: MEMQL_REQUIRE_DB=1 turns a skip into a
// failure. A ledger test owns the installation-wide pool (newLedgerWorld).

// holdOf is one hold as stored, read straight off the table, or nil.
func (cw *callWorld) holdOf(holdID string) *holdRow {
	cw.t.Helper()
	rows, err := cw.db.QueryContext(context.Background(), `SELECT `+holdColumns+` FROM calls_capacity_holds WHERE hold_id = ?`, holdID)
	require.NoError(cw.t, err)
	holds, err := scanHolds(rows)
	require.NoError(cw.t, err)
	if len(holds) == 0 {
		return nil
	}
	return &holds[0]
}

// holdAs writes a hold under an id the test names, standing for a call the test does not
// need to make, so the test can end it (deleteHold) when that call would end.
func (cw *callWorld) holdAs(holdID string, start time.Time, minutes int, load callrules.Load) {
	cw.t.Helper()
	require.NoError(cw.t, cw.calls.store.putHold(context.Background(), holdRow{
		HoldID: holdID, Pool: mediaPool, SiteID: cw.site, Kind: "room", SourceID: holdID,
		Window: callrules.Interval{Start: start, End: start.Add(time.Duration(minutes) * time.Minute)}, Load: load,
	}))
}

// capacityEvents is the capacity events counted from a minute ago; a test compares two
// readings, so another test's events in that minute cancel out.
func (cw *callWorld) capacityEvents() map[string]int {
	cw.t.Helper()
	counts, err := cw.calls.store.capacityEventCounts(context.Background(), time.Now().Add(-time.Minute))
	require.NoError(cw.t, err)
	return counts
}

// roomOf is the room a booking opened.
func (cw *callWorld) roomOf(bookingID string) string {
	cw.t.Helper()
	for roomID, room := range cw.rowsOf(roomConcept) {
		if bare(room["scheduledCallId"]) == bookingID {
			return roomID
		}
	}
	cw.t.Fatalf("booking %s opened no room", bookingID)
	return ""
}

// plainStart is an unconfigured call started by a new key's host, whatever came of it.
func (cw *callWorld) plainStart(name string) (callrules.Session, callrules.StartResult) {
	cw.t.Helper()
	sess := cw.host()
	start, err := cw.svc.Start(context.Background(), sess, callrules.StartBody{Name: name, Confirm: confirmed})
	require.NoError(cw.t, err)
	sess, err = cw.svc.Session(context.Background(), cw.ref, sess.Token)
	require.NoError(cw.t, err)
	return sess, start
}

// requireCapacityWait checks a host's answer while its call waits for capacity: in line
// for the named resource, with no pass.
func requireCapacityWait(t *testing.T, res callrules.JoinResult, resource string, position int) {
	t.Helper()
	require.Equal(t, callrules.OutcomeQueue, res.Outcome, "the opener was not told to wait: %+v", res)
	require.Equal(t, "capacity", res.Reason)
	require.Equal(t, resource, res.Resource)
	require.Equal(t, position, res.Position)
	require.Empty(t, res.Pass, "a waiting opener was handed a pass")
	require.GreaterOrEqual(t, res.RetryAfter, 30*time.Second, "a capacity wait says when to ask again, never sooner than 30 seconds")
}

// configuredStart starts a configured call of a funded account's key.
func configuredStart(t *testing.T, cw *callWorld, k accountTestKey, people, minutes int, nonce string) (callrules.StartResult, error) {
	t.Helper()
	quote := commerceDo(t, cw, k, callrules.AccountRequest{Action: "quote_call", ParticipantLimit: people, DurationMinutes: minutes})
	return cw.svc.Start(context.Background(), *k.result.Session, callrules.StartBody{QuoteID: quote.Quote.QuoteID, IdempotencyKey: nonce, Name: "Host", Confirm: confirmed})
}

// TestUnconfiguredRoomHoldsOpenEnded: a call with no configuration has no end, so its
// hold is a day from its opening (the hold repair, capacity_reconcile.go, extends it while the room is open:
// TestRepairExtendsAnOpenEndedHold) and holds the policy's room:
// its people and its agents, one call, no talk load. A
// replica with no ledger database cannot decide, so its start fails and opens nothing:
// a ledger that cannot be read is never read as an empty one.
func TestUnconfiguredRoomHoldsOpenEnded(t *testing.T) {
	cw := newLedgerWorld(t, "capopenended", worldSeats)
	if cw == nil {
		return
	}
	ctx := context.Background()
	now := cw.clock.Now()
	_, start := cw.started("Host")
	hold := cw.holdOf(roomHoldID(start.Call.ID))
	require.NotNil(t, hold, "an admitted call holds nothing")
	require.Equal(t, "room", hold.Kind)
	require.Equal(t, start.Call.ID, hold.SourceID)
	require.Equal(t, cw.site, hold.SiteID)
	require.Equal(t, callrules.Interval{Start: now, End: now.Add(24 * time.Hour)}, hold.Window, "an open-ended call holds a day from its opening")
	require.Equal(t, callrules.Load{Seats: 10, Calls: 1}, hold.Load, "the policy's room: 8 people and 2 agents")
	require.False(t, hold.Overrun)
	require.False(t, rowBool(cw.row(roomConcept, start.Call.ID), "capacityWaiting"))

	_, err := cw.builtin(actorContext(cw.developer, auth.RoleDeveloper), "callsPolicySet", map[string]any{"siteId": cw.site, "maxPeople": 4})
	require.NoError(t, err)
	_, smaller := cw.started("Smaller")
	require.Equal(t, callrules.Load{Seats: 6, Calls: 1}, cw.holdOf(roomHoldID(smaller.Call.ID)).Load)

	blind := New(Deps{Engine: liveEngine{cw.eng}, GateDB: func() *sql.DB { return sharedBoot.gates }, ResolveSystemSecret: cw.eng.ResolveSystemSecret,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Now: cw.clock.Now, NewMediaBackend: cw.media.backend}).Service()
	rooms := len(cw.rowsOf(roomConcept))
	_, err = blind.Start(ctx, cw.host(), callrules.StartBody{Name: "Blind", Confirm: confirmed})
	require.ErrorIs(t, err, errNoCapacityDB)
	require.Len(t, cw.rowsOf(roomConcept), rooms, "a start that could not read the ledger opened a call")
}

// TestEndingACallReleasesItsHold: a call's hold goes after its room row says it ended,
// whether its host ended it or its last person left.
func TestEndingACallReleasesItsHold(t *testing.T) {
	cw := newLedgerWorld(t, "capended", worldSeats)
	if cw == nil {
		return
	}
	ctx := context.Background()
	host, start := cw.started("Host")
	require.NotNil(t, cw.holdOf(roomHoldID(start.Call.ID)))
	require.NoError(t, cw.svc.Host(ctx, host, callrules.HostActionRequest{Action: callrules.HostEnd}))
	require.Equal(t, "ended", cw.row(roomConcept, start.Call.ID)["status"])
	require.Nil(t, cw.holdOf(roomHoldID(start.Call.ID)), "an ended call still holds its seats")

	alone, start := cw.started("Alone")
	require.NotNil(t, cw.holdOf(roomHoldID(start.Call.ID)))
	require.NoError(t, cw.svc.Leave(ctx, alone))
	require.Equal(t, "ended", cw.row(roomConcept, start.Call.ID)["status"], "the last person left and the call stayed open")
	require.Nil(t, cw.holdOf(roomHoldID(start.Call.ID)), "a call its last person left still holds its seats")
}

// TestStopTranscriptionFreesTalkLoad: a transcribed call holds a talker and a hundredth a
// seat of the speech worker; when its host stops transcription the hold keeps its seats
// and its call and gives the talk load back.
func TestStopTranscriptionFreesTalkLoad(t *testing.T) {
	cw, k := transcribedFixture(t, "capstoptalk")
	if cw == nil {
		return
	}
	host, start := transcribedCall(t, cw, k, "cap-stop-talk-00001")
	hold := cw.holdOf(roomHoldID(start.Call.ID))
	require.NotNil(t, hold)
	require.Equal(t, callrules.Load{Seats: 6, Calls: 1, TalkLoad: 106}, hold.Load, "six seats, transcribed: one talker and a hundredth a seat")
	require.NoError(t, cw.svc.Host(context.Background(), host, callrules.HostActionRequest{Action: callrules.HostStopTranscription}))
	hold = cw.holdOf(roomHoldID(start.Call.ID))
	require.NotNil(t, hold, "stopping transcription released the call's seats")
	require.Equal(t, callrules.Load{Seats: 6, Calls: 1}, hold.Load)
}

// TestInstantStartThatFitsHolds: a configured start whose whole window fits is admitted
// and holds [now, now + its duration) for its configuration's seats. A retried start's
// room is its operation, so a hold an earlier attempt wrote before failing is its own and
// never counted against it, even when it fills the pool.
func TestInstantStartThatFitsHolds(t *testing.T) {
	cw, k, _ := ledgerCommerceFixture(t, "capfits", worldSeats)
	if cw == nil {
		return
	}
	commerceVerified(t, cw, k)
	now := cw.clock.Now()
	nonce := "cap-fits-start-00001"
	operation, err := configuredOperation(nil, cw.site, k.result.Session.KeyID, "start", nonce)
	require.NoError(t, err)
	cw.holdAs(roomHoldID(operation), now, 60, callrules.Load{Seats: worldSeats, Calls: 1})

	started, err := configuredStart(t, cw, k, 4, 60, nonce)
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, started.Join.Outcome, "%+v", started.Join)
	require.Equal(t, operation, started.Call.ID)
	hold := cw.holdOf(roomHoldID(operation))
	require.NotNil(t, hold)
	require.Equal(t, callrules.Interval{Start: now, End: now.Add(time.Hour)}, hold.Window)
	require.Equal(t, callrules.Load{Seats: 4, Calls: 1}, hold.Load, "the start's own earlier hold was counted against it, or kept")
	room := cw.row(roomConcept, operation)
	require.False(t, rowBool(room, "capacityWaiting"))
	require.Equal(t, now.Add(time.Hour), rowTime(room, "fundingDeadline"))
}

// TestInstantStartWaitsWhenNothingFitsNow: with the pool full now, a start opens its room
// with no hold and its host waits in the line for capacity, told which resource is short
// and when to ask again: the pool frees in 59 minutes, so it asks again within half its
// place's lifetime, which keeps its place. A plain start has no configured length, so it is
// offered no times (Ruling 31; TestACallWithNoConfiguredLengthIsOfferedNoTimes). Its poll
// answers the same and counts no second wait; a second opener waits behind it. A call that
// could not fit even an empty pool is refused, not queued, since no wait would let it in.
func TestInstantStartWaitsWhenNothingFitsNow(t *testing.T) {
	cw := newLedgerWorld(t, "capwaits", worldSeats)
	if cw == nil {
		return
	}
	ctx := context.Background()
	now := cw.clock.Now()
	cw.fill(now.Add(-time.Minute), 60, worldSeats, 0)
	before := cw.capacityEvents()
	sess, start := cw.plainStart("Host")
	requireCapacityWait(t, start.Join, "seats", 1)
	require.Equal(t, 5*time.Minute, start.Join.RetryAfter)
	require.Empty(t, start.Join.Alternatives, "a call with no configured length was offered times")
	require.True(t, rowBool(cw.row(roomConcept, start.Call.ID), "capacityWaiting"))
	require.Nil(t, cw.holdOf(roomHoldID(start.Call.ID)), "a waiting call holds capacity")
	after := cw.capacityEvents()
	require.Equal(t, before["start_waited:seats"]+1, after["start_waited:seats"])

	polled, err := cw.svc.Queue(ctx, sess)
	require.NoError(t, err)
	requireCapacityWait(t, polled, "seats", 1)
	require.Equal(t, 5*time.Minute, polled.RetryAfter)
	require.Empty(t, polled.Alternatives)
	require.Equal(t, after["start_waited:seats"], cw.capacityEvents()["start_waited:seats"], "a poll counted a second wait")
	require.Nil(t, cw.holdOf(roomHoldID(start.Call.ID)))

	_, second := cw.plainStart("Second")
	requireCapacityWait(t, second.Join, "seats", 2)

	_, err = cw.builtin(actorContext(cw.developer, auth.RoleDeveloper), "callsPolicySet", map[string]any{"siteId": cw.site, "maxPeople": 100})
	require.NoError(t, err)
	rooms := len(cw.rowsOf(roomConcept))
	_, err = cw.svc.Start(ctx, cw.host(), callrules.StartBody{Name: "Huge", Confirm: confirmed})
	refusal := requireCapacityRefusal(t, err, "seats")
	require.Empty(t, refusal.Alternatives, "a call larger than the pool fits at no other time either")
	require.Len(t, cw.rowsOf(roomConcept), rooms)
}

// TestWaitingStartIsAdmittedWhenACallEndsAndItsTimeStartsThen: a waiting opener is
// admitted on its own poll, on the other replica, once the call that filled the pool
// ends; its hold and its time limit start at that admission, not when it began waiting.
// Both a configured start and a private room's visit wait and are admitted so.
func TestWaitingStartIsAdmittedWhenACallEndsAndItsTimeStartsThen(t *testing.T) {
	t.Run("configured", func(t *testing.T) {
		cw, k, c := ledgerCommerceFixture(t, "capadmitted", 120)
		if cw == nil {
			return
		}
		ctx := context.Background()
		commerceVerified(t, cw, k)
		replica := questionReplica(t, cw, c, 0)
		t0 := cw.clock.Now()
		running := "running-" + cw.suffix
		cw.holdAs(running, t0.Add(-time.Minute), 60, callrules.Load{Seats: 100, Calls: 1})
		start, err := configuredStart(t, cw, k, 30, 60, "cap-admitted-start-01")
		require.NoError(t, err)
		requireCapacityWait(t, start.Join, "seats", 1)
		sess, err := cw.svc.Session(ctx, cw.ref, k.result.Session.Token)
		require.NoError(t, err)

		cw.clock.Advance(8 * time.Minute)
		polled, err := replica.Queue(ctx, sess)
		require.NoError(t, err)
		requireCapacityWait(t, polled, "seats", 1)

		require.NoError(t, cw.calls.store.deleteHold(ctx, running))
		cw.clock.Advance(4 * time.Minute)
		admitted := t0.Add(12 * time.Minute)
		polled, err = replica.Queue(ctx, sess)
		require.NoError(t, err)
		require.Equal(t, callrules.OutcomeAdmit, polled.Outcome, "%+v", polled)
		require.NotEmpty(t, polled.Pass)
		hold := cw.holdOf(roomHoldID(start.Call.ID))
		require.NotNil(t, hold, "an admitted waiter holds nothing")
		require.Equal(t, callrules.Interval{Start: admitted, End: admitted.Add(time.Hour)}, hold.Window)
		require.Equal(t, callrules.Load{Seats: 30, Calls: 1}, hold.Load)
		room := cw.row(roomConcept, start.Call.ID)
		require.False(t, rowBool(room, "capacityWaiting"))
		require.Equal(t, admitted, rowTime(room, "capacityAdmittedAt"))
		require.Equal(t, admitted.Add(time.Hour), rowTime(room, "fundingDeadline"), "the call's time ran while it waited")
	})
	t.Run("private", func(t *testing.T) {
		pw := newLedgerPrivateWorld(t, "capadmittedp", worldSeats)
		if pw == nil {
			return
		}
		ctx := context.Background()
		room := pw.saved("Garage")
		quote, err := pw.quote(pw.svc, pw.first, room.ID)
		require.NoError(t, err)
		t0 := pw.clock.Now()
		running := "running-" + pw.suffix
		pw.holdAs(running, t0.Add(-time.Minute), 60, callrules.Load{Seats: worldSeats, Calls: 1})
		start, err := pw.enter(pw.svc, pw.first, room.ID)
		require.NoError(t, err)
		requireCapacityWait(t, start.Join, "seats", 1)
		owner, err := pw.svc.Session(ctx, pw.ref, pw.first.Token)
		require.NoError(t, err)

		require.NoError(t, pw.calls.store.deleteHold(ctx, running))
		pw.clock.Advance(5 * time.Minute)
		admitted := t0.Add(5 * time.Minute)
		polled, err := pw.replica.Queue(ctx, owner)
		require.NoError(t, err)
		require.Equal(t, callrules.OutcomeAdmit, polled.Outcome, "%+v", polled)
		hold := pw.holdOf(roomHoldID(start.Call.ID))
		require.NotNil(t, hold)
		require.Equal(t, callrules.Interval{Start: admitted, End: admitted.Add(time.Hour)}, hold.Window)
		require.Equal(t, callrules.Load{Seats: quote.ParticipantLimit, Calls: 1}, hold.Load, "a visit holds its full size")
		require.Equal(t, admitted.Add(time.Hour), rowTime(pw.row(roomConcept, start.Call.ID), "fundingDeadline"))
	})
}

// TestInstantStartIntoReservedTimeOffersAShorterCall: the whole pool is reserved from
// half an hour on, so an hour-long start fits now but not for its length: refused
// capacity_reserved, naming the short resource, the longest allowed length that fits now
// (30 minutes), the next times the full call can be booked (its hold opening ten minutes
// early, clear of the reserved time) and when the full call fits if every call runs to its
// limit. It opens nothing and holds nothing, and the shorter call it offered starts. A
// private visit is refused the same way, offered the times its whole visit fits if it is
// started then.
func TestInstantStartIntoReservedTimeOffersAShorterCall(t *testing.T) {
	t.Run("configured", func(t *testing.T) {
		cw, k, _ := ledgerCommerceFixture(t, "capreserved", 120)
		if cw == nil {
			return
		}
		ctx := context.Background()
		commerceVerified(t, cw, k)
		now := cw.clock.Now()
		cw.fill(now.Add(30*time.Minute), 60, 120, 0)
		rooms := len(cw.rowsOf(roomConcept))
		eventsBefore := cw.capacityEvents()
		_, err := configuredStart(t, cw, k, 4, 60, "cap-reserved-start-01")
		requireReason(t, err, callrules.ErrConflict, callrules.ReasonCapacityReserved)
		// The turned-away start is counted once, under the resource the refusal names (I1).
		require.Equal(t, 1, cw.capacityEvents()[eventStartRefused+":seats"]-eventsBefore[eventStartRefused+":seats"])
		var refusal *callrules.Refusal
		require.True(t, errors.As(err, &refusal))
		require.Equal(t, "seats", refusal.Resource)
		require.Equal(t, 30, refusal.FitsNowMinutes)
		require.Equal(t, []time.Time{now.Add(105 * time.Minute), now.Add(120 * time.Minute), now.Add(135 * time.Minute)}, startsOf(refusal.Alternatives))
		for _, a := range refusal.Alternatives {
			require.Equal(t, 60, a.Minutes)
			require.False(t, a.Transcription)
		}
		require.Equal(t, 90*time.Minute, refusal.RetryAfter, "the full call fits once the reserved time ends")
		require.Len(t, cw.rowsOf(roomConcept), rooms, "a refused start opened a call")
		holds, err := cw.calls.store.holdsOverlapping(ctx, mediaPool, callrules.Interval{Start: now.Add(-time.Hour), End: now.Add(4 * time.Hour)})
		require.NoError(t, err)
		require.Len(t, holds, 1, "a refused start wrote a hold")

		started, err := configuredStart(t, cw, k, 4, 30, "cap-reserved-start-02")
		require.NoError(t, err)
		require.Equal(t, callrules.OutcomeAdmit, started.Join.Outcome, "%+v", started.Join)
	})
	t.Run("private", func(t *testing.T) {
		pw := newLedgerPrivateWorld(t, "capreservedp", worldSeats)
		if pw == nil {
			return
		}
		ctx := context.Background()
		room := pw.saved("Garage")
		now := pw.clock.Now()
		pw.fill(now.Add(30*time.Minute), 60, worldSeats, 0)
		rooms := len(pw.rowsOf(roomConcept))
		_, err := pw.enter(pw.svc, pw.first, room.ID)
		requireReason(t, err, callrules.ErrConflict, callrules.ReasonCapacityReserved)
		var refusal *callrules.Refusal
		require.True(t, errors.As(err, &refusal))
		require.Equal(t, "seats", refusal.Resource)
		require.Equal(t, 30, refusal.FitsNowMinutes)
		// A visit is never booked and its length is its saved room's, so it is offered the
		// times its whole visit fits if it is started then: no early minutes.
		require.Equal(t, []time.Time{now.Add(90 * time.Minute), now.Add(105 * time.Minute), now.Add(120 * time.Minute)}, startsOf(refusal.Alternatives))
		for _, a := range refusal.Alternatives {
			require.Equal(t, 60, a.Minutes)
			require.False(t, a.Transcription)
		}
		require.Equal(t, 90*time.Minute, refusal.RetryAfter, "the whole visit fits once the reserved time ends")
		require.Len(t, pw.rowsOf(roomConcept), rooms, "a refused visit opened a call")
		holds, err := pw.calls.store.holdsOverlapping(ctx, mediaPool, callrules.Interval{Start: now.Add(-time.Hour), End: now.Add(4 * time.Hour)})
		require.NoError(t, err)
		require.Len(t, holds, 1, "a refused visit wrote a hold")
	})
}

// TestBookedCallOpensEvenWhenFull: a booked call is never refused for capacity. Its
// booking held its time; whatever else took the pool past capacity since, the call opens,
// its room's hold replaces its booking's, and inside its booked time it is no overrun.
func TestBookedCallOpensEvenWhenFull(t *testing.T) {
	cw := newLedgerWorld(t, "capbookedfull", worldSeats)
	if cw == nil {
		return
	}
	start := cw.clock.Now().Truncate(time.Hour).Add(2 * time.Hour)
	booked, err := cw.bookAt(cw.host(), start, 60)
	require.NoError(t, err)
	require.Len(t, cw.holdsFor(booked.ID, start), 1)
	cw.fill(start.Add(-time.Hour), 180, worldSeats, 0)
	before := cw.capacityEvents()

	cw.advanceTo(start)
	joined, _, err := cw.joinBy(callrules.JoinBody{HostToken: booked.HostToken, Name: "Host"})
	require.NoError(t, err, "a booked call was refused for capacity")
	require.Equal(t, callrules.OutcomeAdmit, joined.Outcome, "%+v", joined)
	hold := cw.holdOf(roomHoldID(cw.roomOf(booked.ID)))
	require.NotNil(t, hold)
	require.Equal(t, callrules.Interval{Start: start, End: start.Add(time.Hour)}, hold.Window)
	require.Equal(t, callrules.Load{Seats: 10, Calls: 1}, hold.Load)
	require.False(t, hold.Overrun, "a booked call inside its booked time is no overrun")
	require.Empty(t, cw.holdsFor(booked.ID, start), "the booking still holds beside its room")
	require.Equal(t, before["overrun:seats"], cw.capacityEvents()["overrun:seats"])
}

// TestLateBookedCallHoldsItsOverrun: a booked call opened twenty minutes late still runs
// its whole length, so twenty minutes of it fall past its booked end. Where the pool is
// full there, the hold is written anyway and marked overrun, and the overrun is counted;
// where it is free, the late call is no overrun.
func TestLateBookedCallHoldsItsOverrun(t *testing.T) {
	cw := newLedgerWorld(t, "capoverrun", worldSeats)
	if cw == nil {
		return
	}
	base := cw.clock.Now().Truncate(time.Hour).Add(2 * time.Hour)
	early, err := cw.bookAt(cw.host(), base, 60)
	require.NoError(t, err)
	later, err := cw.bookAt(cw.host(), base.Add(5*time.Hour), 60)
	require.NoError(t, err)
	cw.fill(base.Add(time.Hour), 120, worldSeats, 0)
	before := cw.capacityEvents()

	cw.advanceTo(base.Add(20 * time.Minute))
	joined, _, err := cw.joinBy(callrules.JoinBody{HostToken: early.HostToken, Name: "Host"})
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, joined.Outcome, "%+v", joined)
	hold := cw.holdOf(roomHoldID(cw.roomOf(early.ID)))
	require.NotNil(t, hold)
	require.Equal(t, callrules.Interval{Start: base.Add(20 * time.Minute), End: base.Add(80 * time.Minute)}, hold.Window, "a late booked call runs its whole length")
	require.True(t, hold.Overrun, "the part past the booked end ran into a full time unmarked")
	require.Equal(t, before["overrun:seats"]+1, cw.capacityEvents()["overrun:seats"])

	cw.advanceTo(base.Add(5*time.Hour + 20*time.Minute))
	joined, _, err = cw.joinBy(callrules.JoinBody{HostToken: later.HostToken, Name: "Host"})
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, joined.Outcome, "%+v", joined)
	hold = cw.holdOf(roomHoldID(cw.roomOf(later.ID)))
	require.NotNil(t, hold)
	require.False(t, hold.Overrun, "a late call whose extra time is free was marked overrun")
	require.Equal(t, before["overrun:seats"]+1, cw.capacityEvents()["overrun:seats"])
}

// TestLoweredCapacityKeepsRunningCalls (Review Focus 5): the media server's seats are
// lowered under two running calls. Neither is touched: both stay open through a reconcile
// pass, their holds stand past capacity, and a guest still joins one. Only a new call
// sees the lowered pool, and waits.
func TestLoweredCapacityKeepsRunningCalls(t *testing.T) {
	cw := newLedgerWorld(t, "caplowered", worldSeats)
	if cw == nil {
		return
	}
	ctx := context.Background()
	_, first := cw.started("First")
	_, second := cw.started("Second")
	holds := map[string]*holdRow{}
	for _, s := range []callrules.StartResult{first, second} {
		holds[s.Call.ID] = cw.holdOf(roomHoldID(s.Call.ID))
		require.NotNil(t, holds[s.Call.ID])
	}
	cluster, err := asCluster(ctx)
	require.NoError(t, err)
	cw.mutate(cluster, "updateCallsMediaServer", map[string]any{"mediaServerId": BootstrapMediaServerID, "seats": 15, "versionTime": versionStamp(time.Now().Add(time.Minute))})

	cw.reconcile()
	for roomID, hold := range holds {
		require.NotEqual(t, "ended", cw.row(roomConcept, roomID)["status"], "lowering the pool ended a running call")
		require.Equal(t, hold, cw.holdOf(roomHoldID(roomID)), "lowering the pool changed a running call's hold")
	}
	joined, _, err := cw.join(first.Call.GuestToken, "Guest")
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, joined.Outcome, "a running call's guest was held to the lowered pool: %+v", joined)

	_, waiting := cw.plainStart("Third")
	requireCapacityWait(t, waiting.Join, "seats", 1)
}

// TestAStrangerNamingAPrivateRoomOnAFullInstallationLearnsNothing: the ledger decision sits
// after the private seat rule, so on a full installation a stranger naming somebody's
// private room still gets the one miss every stranger gets, and nothing is written, held
// or counted.
func TestAStrangerNamingAPrivateRoomOnAFullInstallationLearnsNothing(t *testing.T) {
	pw := newLedgerPrivateWorld(t, "capstranger", worldSeats)
	if pw == nil {
		return
	}
	ctx := context.Background()
	room := pw.saved("Garage")
	pw.fill(pw.clock.Now().Add(-time.Minute), 120, worldSeats, 0)
	stranger, err := pw.svc.Unlock(ctx, pw.ref, pw.mintKey("active"))
	require.NoError(t, err)
	before, events := pw.snapshot(), pw.capacityEvents()

	_, err = pw.svc.Start(ctx, stranger, callrules.StartBody{Name: "Stranger", Confirm: confirmed, QuoteID: "not-a-quote", IdempotencyKey: pw.next("knock"), PrivateRoomID: room.ID})
	requireNothingHere(t, err, "a stranger's start of a private room on a full installation")
	_, _, err = pw.joinRoom(pw.replica, &stranger, room.ID)
	requireNothingHere(t, err, "a stranger's join of a private room on a full installation")
	require.Equal(t, before, pw.snapshot(), "a stranger's request wrote something")
	require.Equal(t, events, pw.capacityEvents(), "a stranger's request was counted as a capacity wait")
	holds, err := pw.calls.store.holdsOverlapping(ctx, mediaPool, callrules.Interval{Start: pw.clock.Now(), End: pw.clock.Now().Add(time.Hour)})
	require.NoError(t, err)
	require.Len(t, holds, 1, "a stranger's request wrote a hold")
}

// TestNobodyEntersACallWhoseOpenerWaitsForCapacity: while a call's opener waits for
// capacity, nobody else enters it, though the media server has seats for them: an
// instant call's guest by its link, a private visit's guest by its code and the visit's
// approved agent wait in the line too, told the call's place and no resource or times (only
// the opener asks the ledger). Once the opener is admitted and its hold written, each is
// admitted.
func TestNobodyEntersACallWhoseOpenerWaitsForCapacity(t *testing.T) {
	t.Run("guest link", func(t *testing.T) {
		cw := newLedgerWorld(t, "capguestwaits", worldSeats)
		if cw == nil {
			return
		}
		ctx := context.Background()
		full := "full-" + cw.suffix
		cw.holdAs(full, cw.clock.Now().Add(-time.Minute), 60, callrules.Load{Seats: worldSeats, Calls: 1})
		host, start := cw.plainStart("Host")
		requireCapacityWait(t, start.Join, "seats", 1)
		joined, guest, err := cw.join(start.Call.GuestToken, "Guest")
		require.NoError(t, err)
		require.Equal(t, callrules.OutcomeQueue, joined.Outcome, "a guest entered a call whose opener waits: %+v", joined)
		require.Equal(t, "capacity", joined.Reason)
		require.Empty(t, joined.Pass)
		polled, err := cw.svc.Queue(ctx, guest)
		require.NoError(t, err)
		require.Equal(t, callrules.OutcomeQueue, polled.Outcome, "a guest's poll let it into a call whose opener waits")

		require.NoError(t, cw.calls.store.deleteHold(ctx, full))
		in, err := cw.svc.Queue(ctx, host)
		require.NoError(t, err)
		require.Equal(t, callrules.OutcomeAdmit, in.Outcome, "%+v", in)
		require.NotNil(t, cw.holdOf(roomHoldID(start.Call.ID)))
		polled, err = cw.svc.Queue(ctx, guest)
		require.NoError(t, err)
		require.Equal(t, callrules.OutcomeAdmit, polled.Outcome, "the guest still waits after its opener came in: %+v", polled)
	})
	t.Run("room code", func(t *testing.T) {
		pw := newLedgerPrivateWorld(t, "capcodewaits", worldSeats)
		if pw == nil {
			return
		}
		ctx := context.Background()
		room := pw.saved("Garage")
		created := createRoomCode(t, pw, room, callrules.PrivateRoomCodeCreate, 1, "1h")
		full := "full-" + pw.suffix
		pw.holdAs(full, pw.clock.Now().Add(-time.Minute), 60, callrules.Load{Seats: worldSeats, Calls: 1})
		start, err := pw.enter(pw.svc, pw.first, room.ID)
		require.NoError(t, err)
		requireCapacityWait(t, start.Join, "seats", 1)
		joined, guest, err := joinRoomCode(pw.replica, pw, created.Code)
		require.NoError(t, err)
		require.Equal(t, callrules.OutcomeQueue, joined.Outcome, "a code guest entered a visit whose owner waits: %+v", joined)
		require.Equal(t, "capacity", joined.Reason)

		require.NoError(t, pw.calls.store.deleteHold(ctx, full))
		owner, err := pw.svc.Session(ctx, pw.ref, pw.first.Token)
		require.NoError(t, err)
		in, err := pw.replica.Queue(ctx, owner)
		require.NoError(t, err)
		require.Equal(t, callrules.OutcomeAdmit, in.Outcome, "%+v", in)
		polled, err := pw.svc.Queue(ctx, guest)
		require.NoError(t, err)
		require.Equal(t, callrules.OutcomeAdmit, polled.Outcome, "the code guest still waits after the owner came in: %+v", polled)
	})
	t.Run("approved agent", func(t *testing.T) {
		pw := newLedgerPrivateWorld(t, "capagentwaits", worldSeats)
		if pw == nil {
			return
		}
		ctx := context.Background()
		room := pw.saved("Garage")
		approval := delegationTestRequest(pw.callWorld)
		approval.Label = "Scout"
		approval.Scopes = []string{"join", "message"}
		approval.PrivateRoomIDs = []string{room.ID}
		approval.MaxParticipants = 8
		credential, _ := delegationTestGrant(t, pw.callWorld, pw.k, approval)
		full := "full-" + pw.suffix
		pw.holdAs(full, pw.clock.Now().Add(-time.Minute), 60, callrules.Load{Seats: worldSeats, Calls: 1})
		start, err := pw.enter(pw.svc, pw.first, room.ID)
		require.NoError(t, err)
		requireCapacityWait(t, start.Join, "seats", 1)
		answer, err := delegationTestAgent(t, pw.callWorld, pw.replica, ctx, pw.ref, credential, callrules.AgentRequest{Action: "join", PrivateRoomID: room.ID, Name: "Scout", IdempotencyKey: "cap-agent-join-00001"})
		require.NoError(t, err)
		joined := answer.(callrules.JoinResult)
		require.Equal(t, callrules.OutcomeQueue, joined.Outcome, "an approved agent entered a visit whose owner waits: %+v", joined)
		require.Equal(t, "capacity", joined.Reason)
		require.Equal(t, 1, joined.Position)
		require.Empty(t, joined.Resource, "the agent was told what the ledger is short of")
		require.Empty(t, joined.Alternatives, "the agent was offered the owner's times")
		require.Empty(t, joined.Pass)

		require.NoError(t, pw.calls.store.deleteHold(ctx, full))
		owner, err := pw.svc.Session(ctx, pw.ref, pw.first.Token)
		require.NoError(t, err)
		in, err := pw.replica.Queue(ctx, owner)
		require.NoError(t, err)
		require.Equal(t, callrules.OutcomeAdmit, in.Outcome, "%+v", in)
		answer, err = delegationTestAgent(t, pw.callWorld, pw.svc, ctx, pw.ref, credential, callrules.AgentRequest{Action: "join", PrivateRoomID: room.ID, Name: "Scout", IdempotencyKey: "cap-agent-join-00002"})
		require.NoError(t, err)
		require.Equal(t, callrules.OutcomeAdmit, answer.(callrules.JoinResult).Outcome, "the agent still waits after the owner came in: %+v", answer)
	})
}

// TestConfiguredAndPrivateStartsWaitingForCapacityAnswerTheResource: a configured start and
// a private visit reply from their poll (Queue), so the capacity answer -- the resource,
// the place, when to ask again and the next times the whole call fits -- is the poll's. A
// transcribed call short of talk load alone waits for transcription, and is offered first
// the same call now without it; a visit short of seats waits for seats.
func TestConfiguredAndPrivateStartsWaitingForCapacityAnswerTheResource(t *testing.T) {
	t.Run("configured", func(t *testing.T) {
		cw, k, c := ledgerCommerceFixture(t, "capanswerc", worldSeats)
		if cw == nil {
			return
		}
		c.ValidUntil = cw.clock.Now().Add(4 * time.Hour)
		commerceVerified(t, cw, k)
		transcriptProcessing(t, cw, 1)
		cw.svc.talkLoad = 150
		cw.fill(cw.clock.Now().Add(-time.Minute), 60, 0, 100)
		quote := commerceDo(t, cw, k, callrules.AccountRequest{Action: "quote_call", ParticipantLimit: 6, DurationMinutes: 30, Insights: true, Transcription: true})
		start, err := cw.svc.Start(context.Background(), *k.result.Session, callrules.StartBody{QuoteID: quote.Quote.QuoteID, IdempotencyKey: "cap-answer-start-0001", Name: "Host", Confirm: agreed})
		require.NoError(t, err)
		requireCapacityWait(t, start.Join, "talk_load", 1)
		require.Equal(t, 5*time.Minute, start.Join.RetryAfter)
		now := cw.clock.Now()
		require.Equal(t, []callrules.Alternative{
			{StartsAt: now, Minutes: 30},
			{StartsAt: now.Add(75 * time.Minute), Minutes: 30, Transcription: true},
			{StartsAt: now.Add(90 * time.Minute), Minutes: 30, Transcription: true},
		}, start.Join.Alternatives, "short of talk load alone, the same call now without transcription comes first")
	})
	t.Run("private", func(t *testing.T) {
		pw := newLedgerPrivateWorld(t, "capanswerp", worldSeats)
		if pw == nil {
			return
		}
		room := pw.saved("Garage")
		pw.fill(pw.clock.Now().Add(-time.Minute), 20, worldSeats, 0)
		start, err := pw.enter(pw.svc, pw.first, room.ID)
		require.NoError(t, err)
		requireCapacityWait(t, start.Join, "seats", 1)
		require.Equal(t, 5*time.Minute, start.Join.RetryAfter, "the pool frees in 19 minutes; the owner asks again within half its place's lifetime")
	})
}

// TestADayLongCallAdmittedAfterAWaitRunsItsWholeLength: a call of 1,440 minutes that
// waited two hours runs its whole day from its admission. Every limit pinned to the
// call's start -- its funding, its message and observation windows, its question
// lifetime -- counts from the admission, not from when its room was written.
func TestADayLongCallAdmittedAfterAWaitRunsItsWholeLength(t *testing.T) {
	check := func(t *testing.T, cw *callWorld, roomID string, admitted time.Time) {
		t.Helper()
		row := cw.row(roomConcept, roomID)
		require.Equal(t, admitted, rowTime(row, "capacityAdmittedAt"))
		room := roomFromRow(row)
		require.Equal(t, admitted.Add(24*time.Hour), room.FundingDeadline)
		late := admitted.Add(23*time.Hour + 50*time.Minute)
		require.NoError(t, fundingRoomAllowed(room, late), "a day-long call was cut short by its wait")
		require.Error(t, fundingRoomAllowed(room, admitted.Add(24*time.Hour)), "a day-long call outlived its day")
		require.True(t, messageRoomReady(room, late), "messages closed before the call's day ended")
		require.Equal(t, admitted.Add(25*time.Hour), questionExpiry(room), "questions lapse an hour after the call's day, counted from its admission")
	}
	t.Run("configured", func(t *testing.T) {
		cw, k, c := ledgerCommerceFixture(t, "capdaylongc", worldSeats)
		if cw == nil {
			return
		}
		ctx := context.Background()
		c.ValidUntil = cw.clock.Now().Add(48 * time.Hour)
		commerceVerified(t, cw, k)
		commercePurchase(t, cw, k, "commerce-purchase-002")
		t0 := cw.clock.Now()
		cw.fill(t0.Add(-time.Minute), 120, worldSeats, 0)
		start, err := configuredStart(t, cw, k, 2, 1440, "cap-daylong-start-001")
		require.NoError(t, err)
		requireCapacityWait(t, start.Join, "seats", 1)
		sess, err := cw.svc.Session(ctx, cw.ref, k.result.Session.Token)
		require.NoError(t, err)
		for range 4 {
			cw.clock.Advance(30 * time.Minute)
			_, err = cw.svc.Queue(ctx, sess)
			require.NoError(t, err)
		}
		admitted := t0.Add(2 * time.Hour)
		require.NotNil(t, cw.holdOf(roomHoldID(start.Call.ID)), "the waiter was not admitted once the pool freed")
		check(t, cw, start.Call.ID, admitted)
	})
	t.Run("private", func(t *testing.T) {
		pw := newLedgerPrivateWorld(t, "capdaylongp", worldSeats)
		if pw == nil {
			return
		}
		ctx := context.Background()
		commercePurchase(t, pw.callWorld, pw.k, "commerce-purchase-002") // a day of three seats costs more than one purchase
		// The envelope outlives the two-hour wait, as the configured case's does: a waiting
		// opener's turn reads the ledger's limits from it, and a stale one decides nothing.
		envelope := pw.svc.commerce()
		envelope.ValidUntil = pw.clock.Now().Add(48 * time.Hour)
		pw.svc.commerce = func() CommerceConfig { return envelope }
		pw.replica.commerce = func() CommerceConfig { return envelope }
		out, err := pw.svc.PrivateRoom(ctx, pw.ref, pw.first.Token, callrules.PrivateRoomRequest{
			Action: callrules.PrivateRoomSave, RequestID: pw.next("room"), Room: &callrules.PrivateRoomSpec{Name: "All day", VisitMinutes: 1440},
		})
		require.NoError(t, err)
		require.Len(t, out.Rooms, 1)
		t0 := pw.clock.Now()
		pw.fill(t0.Add(-time.Minute), 120, worldSeats, 0)
		start, err := pw.enter(pw.svc, pw.first, out.Rooms[0].ID)
		require.NoError(t, err)
		requireCapacityWait(t, start.Join, "seats", 1)
		owner, err := pw.svc.Session(ctx, pw.ref, pw.first.Token)
		require.NoError(t, err)
		for range 4 {
			pw.clock.Advance(30 * time.Minute)
			_, err = pw.replica.Queue(ctx, owner)
			require.NoError(t, err)
		}
		require.NotNil(t, pw.holdOf(roomHoldID(start.Call.ID)), "the waiting owner was not admitted once the pool freed")
		check(t, pw.callWorld, start.Call.ID, t0.Add(2*time.Hour))
	})
}

// TestAgentWatchOpeningOnAFullInstallationLeavesNoClosedVisitBehind: an agent's camera
// watch with nothing free now is refused, never queued: it says when the whole watch fits,
// opens no visit and sets nothing aside, so no closed visit is left for a reconcile pass
// to find.
func TestAgentWatchOpeningOnAFullInstallationLeavesNoClosedVisitBehind(t *testing.T) {
	pw := newLedgerPrivateWorld(t, "capagentwatch", worldSeats)
	if pw == nil {
		return
	}
	ctx := context.Background()
	_, err := pw.builtin(actorContext(pw.developer, auth.RoleDeveloper), "callsPolicySet", map[string]any{"siteId": pw.site, "cameraWatch": 1})
	require.NoError(t, err)
	camera := pw.camera("Front door")
	room := pw.saved("Garage", camera.ID)
	grant := delegationTestRequest(pw.callWorld)
	grant.Scopes = []string{"host", "join", "frames"}
	grant.ResourceIDs = []string{camera.ID}
	grant.PrivateRoomIDs = []string{room.ID}
	grant.FramePaceSeconds = 30
	grant.FrameRecipient = "Owner's own agent"
	grant.FrameDeclaration = callrules.CameraWatchDeclarationVersion
	grant.MaxParticipants = 8
	credential, _ := delegationTestGrant(t, pw.callWorld, pw.k, grant)
	quoted, err := pw.replica.Agent(ctx, pw.ref, credential, callrules.AgentRequest{Action: "quote", PrivateRoomID: room.ID})
	require.NoError(t, err)
	quote := quoted.(*callrules.CallQuote)
	pw.fill(pw.clock.Now().Add(-time.Minute), 120, worldSeats, 0)
	reserved := accountAmounts(t, pw.callWorld, pw.first).reserved

	_, err = delegationTestAgent(t, pw.callWorld, pw.replica, ctx, pw.ref, credential, callrules.AgentRequest{Action: "start", PrivateRoomID: room.ID, QuoteID: quote.QuoteID, Name: "Scout", IdempotencyKey: "cap-watch-start-00001"})
	refusal := requireCapacityRefusal(t, err, "seats")
	require.Equal(t, 119*time.Minute, refusal.RetryAfter, "the whole watch fits once the pool frees")
	require.Empty(t, pw.rowsOf(roomConcept), "a refused watch opened a visit")
	pw.reconcile()
	require.Empty(t, pw.rowsOf(roomConcept))
	require.Equal(t, reserved, accountAmounts(t, pw.callWorld, pw.first).reserved, "a refused watch set money aside")
}

// TestOpenCallLimitIsTheLedgers: the envelope's open-call and participant limits are the
// ledger's calls dimension and its ceiling on seats (capacity.go capacityOn), so a
// configured start past either, beside a real running call, waits for that call to end,
// naming the dimension, rather than being refused call_capacity by the commerce check
// (commerce_admission.go), which decides money alone.
func TestOpenCallLimitIsTheLedgers(t *testing.T) {
	for _, tc := range []struct {
		name, world, resource string
		limit                 func(*CommerceConfig)
	}{
		{"open calls", "capcalls", "calls", func(c *CommerceConfig) { c.MaxOpenCalls = 1 }},
		{"participants", "capparticipants", "seats", func(c *CommerceConfig) { c.MaxParticipants = 6 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cw, k, c := ledgerCommerceFixture(t, tc.world, worldSeats)
			if cw == nil {
				return
			}
			commerceVerified(t, cw, k)
			tc.limit(c)
			other := accountRegister(t, cw, newSoftwareAuthenticator(t))
			commercePurchase(t, cw, other, "cap-limit-buy-000002")
			running, err := configuredStart(t, cw, other, 4, 30, "cap-limit-start-00002")
			require.NoError(t, err)
			require.Equal(t, callrules.OutcomeAdmit, running.Join.Outcome, "%+v", running.Join)

			start, err := configuredStart(t, cw, k, 4, 30, "cap-limit-start-00001")
			require.NoError(t, err, "a start past the envelope's limit was refused, not queued")
			requireCapacityWait(t, start.Join, tc.resource, 1)
			require.Nil(t, cw.holdOf(roomHoldID(start.Call.ID)), "a start past the envelope's limit holds capacity")
		})
	}
}

// TestAWaitingOpenerIsAdmittedOnlyWhenItsMediaServerSeatsIt (Ruling 28): a waiting opener's
// turn asks its media server as well as the ledger. Here the ledger has room (a draining
// headroom server counts for it) while the opener's media server, two seats, is full with
// another call. The opener's poll then writes nothing -- no hold, no admission, no deadline
// -- and answers that seats are short, to ask again in 30 seconds, offering no times (the
// ledger would offer now). Once a seat frees, its poll admits it, on the other replica, and
// its hold and its time start then.
func TestAWaitingOpenerIsAdmittedOnlyWhenItsMediaServerSeatsIt(t *testing.T) {
	cw, k, c := ledgerCommerceFixture(t, "capmediaseat", 2)
	if cw == nil {
		return
	}
	ctx := context.Background()
	cw.addHeadroom()
	commerceVerified(t, cw, k)
	replica := questionReplica(t, cw, c, 0)
	other := accountRegister(t, cw, newSoftwareAuthenticator(t))
	commercePurchase(t, cw, other, "cap-mediaseat-buy-0002")
	running, err := configuredStart(t, cw, other, 2, 60, "cap-mediaseat-start-02")
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, running.Join.Outcome, "%+v", running.Join)
	joined, guest, err := cw.join(running.Call.GuestToken, "Guest")
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, joined.Outcome, "%+v", joined)

	t0 := cw.clock.Now()
	full := "full-" + cw.suffix
	cw.holdAs(full, t0.Add(-time.Minute), 60, callrules.Load{Seats: c.MaxParticipants, Calls: 1})
	start, err := configuredStart(t, cw, k, 2, 60, "cap-mediaseat-start-01")
	require.NoError(t, err)
	requireCapacityWait(t, start.Join, "seats", 1)
	deadline := rowTime(cw.row(roomConcept, start.Call.ID), "fundingDeadline")
	sess, err := cw.svc.Session(ctx, cw.ref, k.result.Session.Token)
	require.NoError(t, err)

	// The ledger frees; the media server is still full.
	require.NoError(t, cw.calls.store.deleteHold(ctx, full))
	cw.clock.Advance(time.Minute)
	polled, err := replica.Queue(ctx, sess)
	require.NoError(t, err)
	requireCapacityWait(t, polled, "seats", 1)
	require.Equal(t, 30*time.Second, polled.RetryAfter, "a media seat frees when somebody leaves, which no hold predicts")
	require.Empty(t, polled.Alternatives, "an opener the ledger has room for was offered other times")
	require.Nil(t, cw.holdOf(roomHoldID(start.Call.ID)), "the ledger admitted an opener its media server cannot seat")
	room := cw.row(roomConcept, start.Call.ID)
	require.True(t, rowBool(room, "capacityWaiting"))
	require.True(t, rowTime(room, "capacityAdmittedAt").IsZero(), "an opener its media server cannot seat was recorded admitted")
	require.Equal(t, deadline, rowTime(room, "fundingDeadline"), "the call's time was set before its opener was in")

	// A seat frees: the opener's next poll admits it, and its time starts then.
	require.NoError(t, cw.svc.Leave(ctx, guest))
	cw.clock.Advance(time.Minute)
	admitted := t0.Add(2 * time.Minute)
	polled, err = replica.Queue(ctx, sess)
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, polled.Outcome, "%+v", polled)
	require.NotEmpty(t, polled.Pass)
	hold := cw.holdOf(roomHoldID(start.Call.ID))
	require.NotNil(t, hold, "an admitted opener holds nothing")
	require.Equal(t, callrules.Interval{Start: admitted, End: admitted.Add(time.Hour)}, hold.Window)
	room = cw.row(roomConcept, start.Call.ID)
	require.False(t, rowBool(room, "capacityWaiting"))
	require.Equal(t, admitted, rowTime(room, "capacityAdmittedAt"))
	require.Equal(t, admitted.Add(time.Hour), rowTime(room, "fundingDeadline"))
}

// TestAWaitingOpenerIsOfferedTheNextTimesItsWholeCallFits (Ruling 29): a waiting opener's
// answer carries up to three next times its whole call fits, searched as an opening's
// refusal searches them, so its host can book the call instead of waiting. A configured
// call is offered the times it can be booked, its hold opening ten minutes early; a private
// visit the times its whole visit fits if it is started then. The offer is on the opener's
// own answers, its start and its polls on either replica, and never on a guest's.
func TestAWaitingOpenerIsOfferedTheNextTimesItsWholeCallFits(t *testing.T) {
	t.Run("configured", func(t *testing.T) {
		cw, k, c := ledgerCommerceFixture(t, "capoffersc", worldSeats)
		if cw == nil {
			return
		}
		ctx := context.Background()
		commerceVerified(t, cw, k)
		replica := questionReplica(t, cw, c, 0)
		now := cw.clock.Now()
		cw.fill(now.Add(-time.Minute), 60, worldSeats, 0)
		start, err := configuredStart(t, cw, k, 4, 60, "cap-offers-start-0001")
		require.NoError(t, err)
		requireCapacityWait(t, start.Join, "seats", 1)
		// The pool frees at now+59; a booking's hold opens ten minutes before its start.
		offered := []time.Time{now.Add(75 * time.Minute), now.Add(90 * time.Minute), now.Add(105 * time.Minute)}
		require.Equal(t, offered, startsOf(start.Join.Alternatives))
		for _, a := range start.Join.Alternatives {
			require.Equal(t, 60, a.Minutes)
			require.False(t, a.Transcription)
		}
		sess, err := cw.svc.Session(ctx, cw.ref, k.result.Session.Token)
		require.NoError(t, err)
		polled, err := replica.Queue(ctx, sess)
		require.NoError(t, err)
		requireCapacityWait(t, polled, "seats", 1)
		require.Equal(t, offered, startsOf(polled.Alternatives), "the opener's poll offered other times than its start")

		joined, guest, err := cw.join(start.Call.GuestToken, "Guest")
		require.NoError(t, err)
		require.Equal(t, callrules.OutcomeQueue, joined.Outcome, "%+v", joined)
		require.Empty(t, joined.Alternatives, "a guest was offered the opener's times")
		polled, err = cw.svc.Queue(ctx, guest)
		require.NoError(t, err)
		require.Equal(t, callrules.OutcomeQueue, polled.Outcome, "%+v", polled)
		require.Empty(t, polled.Alternatives, "a guest's poll was offered the opener's times")
	})
	t.Run("private", func(t *testing.T) {
		pw := newLedgerPrivateWorld(t, "capoffersp", worldSeats)
		if pw == nil {
			return
		}
		ctx := context.Background()
		room := pw.saved("Garage")
		now := pw.clock.Now()
		pw.fill(now.Add(-time.Minute), 20, worldSeats, 0)
		start, err := pw.enter(pw.svc, pw.first, room.ID)
		require.NoError(t, err)
		requireCapacityWait(t, start.Join, "seats", 1)
		// A visit is never booked: offered the times its whole visit fits if it is started
		// then, with no early minutes. The pool frees at now+19.
		offered := []time.Time{now.Add(30 * time.Minute), now.Add(45 * time.Minute), now.Add(60 * time.Minute)}
		require.Equal(t, offered, startsOf(start.Join.Alternatives))
		for _, a := range start.Join.Alternatives {
			require.Equal(t, 60, a.Minutes, "a visit is offered its saved room's length")
			require.False(t, a.Transcription)
		}
		owner, err := pw.svc.Session(ctx, pw.ref, pw.first.Token)
		require.NoError(t, err)
		polled, err := pw.replica.Queue(ctx, owner)
		require.NoError(t, err)
		requireCapacityWait(t, polled, "seats", 1)
		require.Equal(t, offered, startsOf(polled.Alternatives), "the owner's poll offered other times than its start")
	})
}

// TestAGuestOfAWaitingCallAsksAgainWithinHalfItsPlacesLifetime (review Minor 12): while a
// call's opener waits for capacity its entries live at least a minute, and once the opener
// is admitted they live the deployable's QueueEntryTTL again, here 20 seconds. A guest that
// asks when told keeps its place across the admission because it is told half that, 10
// seconds, never 30: told 30, its first poll after the admission found its place lapsed and
// it came in from the back of the line.
func TestAGuestOfAWaitingCallAsksAgainWithinHalfItsPlacesLifetime(t *testing.T) {
	cw := newLedgerWorld(t, "capguestretry", worldSeats)
	if cw == nil {
		return
	}
	ctx := context.Background()
	_, err := cw.builtin(actorContext(cw.developer, auth.RoleDeveloper), "callsPolicySet", map[string]any{"siteId": cw.site, "queueEntryTtl": 20})
	require.NoError(t, err)
	full := "full-" + cw.suffix
	cw.holdAs(full, cw.clock.Now().Add(-time.Minute), 60, callrules.Load{Seats: worldSeats, Calls: 1})
	host, start := cw.plainStart("Host")
	requireCapacityWait(t, start.Join, "seats", 1)
	joined, guest, err := cw.join(start.Call.GuestToken, "Guest")
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeQueue, joined.Outcome, "%+v", joined)
	require.Equal(t, 10*time.Second, joined.RetryAfter, "a guest was told to ask again later than half its place's lifetime once the call is admitted")

	// The guest asks when told, each time; the opener is admitted between its polls.
	cw.clock.Advance(joined.RetryAfter)
	polled, err := cw.svc.Queue(ctx, guest)
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeQueue, polled.Outcome, "%+v", polled)
	require.Equal(t, 10*time.Second, polled.RetryAfter)
	require.NoError(t, cw.calls.store.deleteHold(ctx, full))
	cw.clock.Advance(time.Second)
	in, err := cw.svc.Queue(ctx, host)
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, in.Outcome, "%+v", in)
	cw.clock.Advance(polled.RetryAfter - time.Second)
	polled, err = cw.svc.Queue(ctx, guest)
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, polled.Outcome, "%+v", polled)
	require.Equal(t, "admitted", cw.entryOf(guest.SeatID)["status"], "the guest's place lapsed on its first poll after the admission")
}

// waitingTranscribedCall starts a transcribed configured call of six people for 30 minutes
// that waits for talk load alone: the speech worker carries 150, 100 of it is held, and the
// call needs 106. Talk load is asked last, so its seats and its call fit, and the opener's
// first alternative is the same call now without transcription. It answers the opener's
// session, which waits.
func waitingTranscribedCall(t *testing.T, name string) (*callWorld, accountTestKey, callrules.Session, callrules.StartResult) {
	t.Helper()
	cw, k, c := ledgerCommerceFixture(t, name, worldSeats)
	if cw == nil {
		return nil, accountTestKey{}, callrules.Session{}, callrules.StartResult{}
	}
	c.ValidUntil = cw.clock.Now().Add(4 * time.Hour)
	commerceVerified(t, cw, k)
	transcriptProcessing(t, cw, 1)
	cw.svc.talkLoad = 150
	cw.fill(cw.clock.Now().Add(-time.Minute), 60, 0, 100)
	quote := commerceDo(t, cw, k, callrules.AccountRequest{Action: "quote_call", ParticipantLimit: 6, DurationMinutes: 30, Insights: true, Transcription: true})
	start, err := cw.svc.Start(context.Background(), *k.result.Session, callrules.StartBody{QuoteID: quote.Quote.QuoteID, IdempotencyKey: "cap-untranscribed-001", Name: "Host", Confirm: agreed})
	require.NoError(t, err)
	requireCapacityWait(t, start.Join, "talk_load", 1)
	require.NotEmpty(t, start.Join.Alternatives)
	require.Equal(t, callrules.Alternative{StartsAt: cw.clock.Now(), Minutes: 30}, start.Join.Alternatives[0], "the same call now without transcription is not offered first")
	sess, err := cw.svc.Session(context.Background(), cw.ref, k.result.Session.Token)
	require.NoError(t, err)
	return cw, k, sess, start
}

// TestStartingAWaitingCallWithoutTranscription: the cue calls.md gives a host whose
// transcribed call waits for talk load alone (Ruling 30). A guest waits in the call with
// its opener. The opener stops the call's transcription while it waits (POST /calls/host
// stop_transcription): its next poll is judged without the talk load and admits it, the
// media server having seats, with a hold that carries none, and the guest comes in after
// it, in the same call. Nothing of the call's money changes: no second amount is set
// aside and none is released. A join after the stop asks for no transcript agreement, and
// the transcript records the admission, not the wait, as the call's start.
func TestStartingAWaitingCallWithoutTranscription(t *testing.T) {
	cw, k, sess, start := waitingTranscribedCall(t, "capuntranscribed")
	if cw == nil {
		return
	}
	ctx := context.Background()
	joined, guest, err := cw.svc.Join(ctx, cw.ref, nil, callrules.JoinBody{Token: start.Call.GuestToken, Name: "Guest", Confirm: agreed})
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeQueue, joined.Outcome, "%+v", joined)
	reserved := accountAmounts(t, cw, *k.result.Session).reserved
	require.Positive(t, reserved, "the waiting call set no money aside, so an unchanged reserve would prove nothing")
	rooms := len(cw.rowsOf(roomConcept))

	require.NoError(t, cw.act(sess, callrules.HostStopTranscription, ""), "the waiting opener could not stop its call's transcription")
	state := mustTranscriptState(t, cw, start.Call.ID)
	require.NotNil(t, state)
	require.Equal(t, "stopped", state.Status)
	require.True(t, state.OpenedAt.IsZero(), "a call that has not started recorded an opening")
	require.True(t, rowBool(cw.row(roomConcept, start.Call.ID), "capacityWaiting"), "the stop admitted the call")
	require.Nil(t, cw.holdOf(roomHoldID(start.Call.ID)), "the stop wrote a hold")
	late, _, err := cw.join(start.Call.GuestToken, "Late")
	require.NoError(t, err, "a join after the stop was asked to agree to a transcript")
	require.Equal(t, callrules.OutcomeQueue, late.Outcome, "%+v", late)

	now := cw.clock.Now()
	in, err := cw.svc.Queue(ctx, sess)
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, in.Outcome, "the opener was not admitted without transcription: %+v", in)
	hold := cw.holdOf(roomHoldID(start.Call.ID))
	require.NotNil(t, hold, "the admitted call holds nothing")
	require.Equal(t, callrules.Load{Seats: 6, Calls: 1}, hold.Load, "the admitted call holds the talk load it no longer uses")
	require.Equal(t, callrules.Interval{Start: now, End: now.Add(30 * time.Minute)}, hold.Window)
	polled, err := cw.svc.Queue(ctx, guest)
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, polled.Outcome, "the guest still waits after its opener came in: %+v", polled)
	require.Equal(t, start.Call.ID, bare(cw.row(seatConcept, guest.SeatID)["roomId"]), "the guest came in to another call")
	require.Len(t, cw.rowsOf(roomConcept), rooms, "starting without transcription opened another call")
	require.Equal(t, "open", cw.row(roomConcept, start.Call.ID)["status"])
	require.Equal(t, reserved, accountAmounts(t, cw, *k.result.Session).reserved, "the call's money changed")
	state = mustTranscriptState(t, cw, start.Call.ID)
	require.Equal(t, "stopped", state.Status)
	require.True(t, state.OpenedAt.Equal(now), "the transcript's opening is not the admission: %v", state.OpenedAt)
}

// TestOnlyTheOpenerStopsAWaitingCallsTranscription: while a call waits for capacity, only
// its opener may stop its transcription (Ruling 30), as only a host in the call may in a
// running call. A guest waiting in it, and a host who came by the host link and waits with
// it, are refused not_host, and nothing changes: no transcript state is written and the
// opener's next poll still waits for talk load.
func TestOnlyTheOpenerStopsAWaitingCallsTranscription(t *testing.T) {
	cw, _, sess, start := waitingTranscribedCall(t, "capstopopener")
	if cw == nil {
		return
	}
	ctx := context.Background()
	_, guest, err := cw.svc.Join(ctx, cw.ref, nil, callrules.JoinBody{Token: start.Call.GuestToken, Name: "Guest", Confirm: agreed})
	require.NoError(t, err)
	joined, cohost, err := cw.svc.Join(ctx, cw.ref, nil, callrules.JoinBody{HostToken: start.Call.HostToken, Name: "Co-host", Confirm: agreed})
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeQueue, joined.Outcome, "a host by the host link entered a call whose opener waits: %+v", joined)
	require.Equal(t, true, cw.row(seatConcept, cohost.SeatID)["host"], "the host link seated no host")

	requireReason(t, cw.act(guest, callrules.HostStopTranscription, ""), callrules.ErrForbidden, callrules.ReasonNotHost)
	requireReason(t, cw.act(cohost, callrules.HostStopTranscription, ""), callrules.ErrForbidden, callrules.ReasonNotHost)
	require.Nil(t, mustTranscriptState(t, cw, start.Call.ID), "a refused stop wrote the call's transcript state")
	polled, err := cw.svc.Queue(ctx, sess)
	require.NoError(t, err)
	requireCapacityWait(t, polled, "talk_load", 1)
	require.Nil(t, cw.holdOf(roomHoldID(start.Call.ID)))
}

// TestACallWithNoConfiguredLengthIsOfferedNoTimes (Ruling 31): a plain start has no
// configured length, and the day it holds is past the longest call a deployable lets
// anybody book (maxScheduledMinutes, 480 minutes by default), so neither its
// capacity_reserved refusal nor its wait offers other times: each carries RetryAfter alone.
func TestACallWithNoConfiguredLengthIsOfferedNoTimes(t *testing.T) {
	t.Run("refused", func(t *testing.T) {
		cw := newLedgerWorld(t, "capnotimesr", worldSeats)
		if cw == nil {
			return
		}
		now := cw.clock.Now()
		cw.fill(now.Add(30*time.Minute), 60, worldSeats, 0)
		rooms := len(cw.rowsOf(roomConcept))
		_, err := cw.svc.Start(context.Background(), cw.host(), callrules.StartBody{Name: "Host", Confirm: confirmed})
		requireReason(t, err, callrules.ErrConflict, callrules.ReasonCapacityReserved)
		var refusal *callrules.Refusal
		require.True(t, errors.As(err, &refusal))
		require.Equal(t, "seats", refusal.Resource)
		require.Equal(t, 30, refusal.FitsNowMinutes)
		require.Empty(t, refusal.Alternatives, "a call with no configured length was offered times to book it at")
		require.Equal(t, 90*time.Minute, refusal.RetryAfter, "the whole day fits once the reserved time ends")
		require.Len(t, cw.rowsOf(roomConcept), rooms, "a refused start opened a call")
	})
	t.Run("waits", func(t *testing.T) {
		cw := newLedgerWorld(t, "capnotimesw", worldSeats)
		if cw == nil {
			return
		}
		cw.fill(cw.clock.Now().Add(-time.Minute), 60, worldSeats, 0)
		sess, start := cw.plainStart("Host")
		requireCapacityWait(t, start.Join, "seats", 1)
		require.Empty(t, start.Join.Alternatives, "a call with no configured length was offered times to book it at")
		require.Equal(t, 5*time.Minute, start.Join.RetryAfter)
		polled, err := cw.svc.Queue(context.Background(), sess)
		require.NoError(t, err)
		requireCapacityWait(t, polled, "seats", 1)
		require.Empty(t, polled.Alternatives, "a poll of a call with no configured length was offered times")
		require.Equal(t, 5*time.Minute, polled.RetryAfter)
	})
}

// TestAWaitingOpenersLeaveEndsTheEmptyCallAndReturnsWhatWasSetAside (carried from E8,
// Callkey's "Schedule for" relies on it): the opener of a configured call waiting for
// capacity leaves the line, and that ends the call (nobody is in it), leaves no hold,
// and returns the amount the start set aside, so the account's reserve is zero again.
func TestAWaitingOpenersLeaveEndsTheEmptyCallAndReturnsWhatWasSetAside(t *testing.T) {
	cw, k, _ := ledgerCommerceFixture(t, "capleavewait", 120)
	if cw == nil {
		return
	}
	ctx := context.Background()
	commerceVerified(t, cw, k)
	t0 := cw.clock.Now()
	cw.holdAs("running-"+cw.suffix, t0.Add(-time.Minute), 60, callrules.Load{Seats: 100, Calls: 1})
	before, err := cw.svc.Account(ctx, cw.ref, k.result.Session.Token, nil)
	require.NoError(t, err)
	start, err := configuredStart(t, cw, k, 30, 60, "cap-leave-wait-start1")
	require.NoError(t, err)
	requireCapacityWait(t, start.Join, "seats", 1)
	require.True(t, rowBool(cw.row(roomConcept, start.Call.ID), "capacityWaiting"))
	waiting, err := cw.svc.Account(ctx, cw.ref, k.result.Session.Token, nil)
	require.NoError(t, err)
	require.Greater(t, *waiting.Account.ReservedCents, *before.Account.ReservedCents, "the start set nothing aside")

	sess, err := cw.svc.Session(ctx, cw.ref, k.result.Session.Token)
	require.NoError(t, err)
	require.NoError(t, cw.svc.Leave(ctx, sess))

	require.Equal(t, "ended", cw.row(roomConcept, start.Call.ID)["status"], "the opener left and the empty call stayed open")
	require.Nil(t, cw.holdOf(roomHoldID(start.Call.ID)), "the call's hold remains")
	after, err := cw.svc.Account(ctx, cw.ref, k.result.Session.Token, nil)
	require.NoError(t, err)
	require.Equal(t, *before.Account.ReservedCents, *after.Account.ReservedCents, "the amount set aside was not returned")
	require.Equal(t, *before.Account.BalanceCents, *after.Account.BalanceCents)
}
