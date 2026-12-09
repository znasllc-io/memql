package calls

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/database"
	"github.com/znasllc-io/memql/core/id"
	"github.com/znasllc-io/memql/integrations/calls/providers"
)

// capacity_booking_db_test.go -- reservations in booking and moving (capacity.go
// reserveBooking and releaseBooking, and the booking paths that call them) against a real
// engine and database. The world's one media server carries 50 seats, commerce is off (so
// calls are not limited), and a plain booking asks for the policy's room: 8 people and 2
// agents, 10 seats. A "fill" is a hold written straight through the store, standing for
// calls and bookings the test does not need to make.

const worldSeats = 50

// nearTermBase is an hour a day ahead of the test clock: inside the 14-day near-term window.
func (cw *callWorld) nearTermBase() time.Time {
	return cw.clock.Now().Add(24 * time.Hour).Truncate(time.Hour).Add(time.Hour)
}

// farBase is an hour 20 days ahead: beyond the near term and inside the 30-day horizon.
func (cw *callWorld) farBase() time.Time {
	return cw.clock.Now().Add(20 * 24 * time.Hour).Truncate(time.Hour).Add(time.Hour)
}

// fill holds seats of the pool for a span, as a running call would.
func (cw *callWorld) fill(start time.Time, minutes, seats, talk int) {
	cw.t.Helper()
	id := "fill-" + id.NewShortId()
	require.NoError(cw.t, cw.calls.store.putHold(context.Background(), holdRow{
		HoldID: id, Pool: mediaPool, SiteID: cw.site, Kind: "room", SourceID: id,
		Window: callrules.Interval{Start: start, End: start.Add(time.Duration(minutes) * time.Minute)},
		Load:   callrules.Load{Seats: seats, Calls: 1, TalkLoad: talk},
	}))
}

// holdsFor is the booking's holds, by id, over a wide window around at.
func (cw *callWorld) holdsFor(bookingID string, at time.Time) map[string]holdRow {
	cw.t.Helper()
	rows, err := cw.calls.store.holdsOverlapping(context.Background(), mediaPool,
		callrules.Interval{Start: at.Add(-24 * time.Hour), End: at.Add(24 * time.Hour)})
	require.NoError(cw.t, err)
	out := map[string]holdRow{}
	for _, r := range rows {
		if r.Kind == "booking" && r.SourceID == bookingID {
			out[r.HoldID] = r
		}
	}
	return out
}

func (cw *callWorld) bookAt(sess callrules.Session, start time.Time, minutes int) (callrules.ScheduledCall, error) {
	cw.t.Helper()
	return cw.svc.Schedule(context.Background(), sess, callrules.ScheduleRequest{Start: start, Minutes: minutes, Title: "Capacity"})
}

func requireCapacityRefusal(t *testing.T, err error, resource string) *callrules.Refusal {
	t.Helper()
	requireReason(t, err, callrules.ErrConflict, callrules.ReasonCapacityFull)
	var refusal *callrules.Refusal
	require.True(t, errors.As(err, &refusal))
	require.Equal(t, resource, refusal.Resource)
	return refusal
}

func startsOf(alts []callrules.Alternative) []time.Time {
	out := []time.Time{}
	for _, a := range alts {
		out = append(out, a.StartsAt)
	}
	return out
}

// TestNearTermBookingIntoAFullTimeIsRefusedWithAlternatives: a booking whose start is inside
// the near-term window and whose window does not fit answers 409 capacity_full naming the
// short resource, and writes neither a booking nor a hold. It offers the next three times
// that fit in 15-minute steps -- searched over the HOLD window, which opens 10 minutes
// before the start, so a candidate never runs its early minutes into the full time: with
// the seats full until base+60, the booking at base+75 is the first whose hold (opening
// at base+65) is clear.
func TestNearTermBookingIntoAFullTimeIsRefusedWithAlternatives(t *testing.T) {
	cw := newLedgerWorld(t, "capfull", worldSeats)
	if cw == nil {
		return
	}
	ctx := context.Background()
	sess := cw.host()
	base := cw.nearTermBase()
	cw.fill(base, 60, worldSeats, 0)
	before, err := cw.calls.store.capacityEventCounts(ctx, time.Now().Add(-time.Minute))
	require.NoError(t, err)

	_, err = cw.bookAt(sess, base, 60)
	refusal := requireCapacityRefusal(t, err, "seats")
	require.Equal(t, []time.Time{base.Add(75 * time.Minute), base.Add(90 * time.Minute), base.Add(105 * time.Minute)}, startsOf(refusal.Alternatives))
	for _, a := range refusal.Alternatives {
		require.Equal(t, 60, a.Minutes)
		require.False(t, a.Transcription)
	}
	require.Zero(t, refusal.RetryAfter, "a booking refusal carries no retry wait")
	require.Empty(t, cw.rowsOf(scheduledCallConcept), "a refused booking was written")
	rows, e := cw.calls.store.holdsOverlapping(ctx, mediaPool, callrules.Interval{Start: base.Add(-time.Hour), End: base.Add(4 * time.Hour)})
	require.NoError(t, e)
	require.Len(t, rows, 1, "a refused booking wrote a hold beside the fill")
	after, err := cw.calls.store.capacityEventCounts(ctx, time.Now().Add(-time.Minute))
	require.NoError(t, err)
	require.Equal(t, before["booking_refused:seats"]+1, after["booking_refused:seats"])

	// The first alternative really is bookable, and writes its hold 10 minutes early.
	sc, err := cw.bookAt(sess, refusal.Alternatives[0].StartsAt, 60)
	require.NoError(t, err)
	holds := cw.holdsFor(sc.ID, base)
	require.Len(t, holds, 1)
	require.Equal(t, base.Add(65*time.Minute), holds[bookingHoldID(sc.ID, 0)].Window.Start)
	// A booking that ends exactly where the full time begins touches it and fits.
	_, err = cw.bookAt(cw.host(), base.Add(-60*time.Minute), 60)
	require.NoError(t, err)
}

// TestAlternativesSkipATimeAHoldOutsideTheAskedWindowFills: a refusal's alternatives are
// searched over every hold their own windows can meet, not only over the holds of the time
// asked for (Ruling 27, capacity.go reserveBooking). The seats are full until base+60 and
// again from base+65 to base+80; the second fill lies wholly outside the asked hold window
// [base-10, base+60). The first time past the asked one, base+75, opens its hold at base+65,
// inside the second fill: read over the asked window alone it was offered, and a host who
// took it was refused. The offer starts at base+90, whose hold opens where the second fill
// ends, and that time really is bookable.
func TestAlternativesSkipATimeAHoldOutsideTheAskedWindowFills(t *testing.T) {
	cw := newLedgerWorld(t, "capwide", worldSeats)
	if cw == nil {
		return
	}
	sess := cw.host()
	base := cw.nearTermBase()
	cw.fill(base, 60, worldSeats, 0)
	cw.fill(base.Add(65*time.Minute), 15, worldSeats, 0)

	_, err := cw.bookAt(sess, base, 60)
	refusal := requireCapacityRefusal(t, err, "seats")
	require.Equal(t, []time.Time{base.Add(90 * time.Minute), base.Add(105 * time.Minute), base.Add(120 * time.Minute)}, startsOf(refusal.Alternatives),
		"a time whose hold meets a hold outside the asked window was offered")
	_, err = cw.bookAt(sess, base.Add(75*time.Minute), 60)
	requireCapacityRefusal(t, err, "seats")
	_, err = cw.bookAt(sess, refusal.Alternatives[0].StartsAt, 60)
	require.NoError(t, err, "the first time offered was refused")
}

// TestFarAheadBookingIsAcceptedPastCapacity: the same full time 20 days out -- beyond the
// near-term window -- is accepted, and its hold is written past capacity.
func TestFarAheadBookingIsAcceptedPastCapacity(t *testing.T) {
	cw := newLedgerWorld(t, "capfar", worldSeats)
	if cw == nil {
		return
	}
	sess := cw.host()
	base := cw.farBase()
	cw.fill(base, 60, worldSeats, 0)
	sc, err := cw.bookAt(sess, base, 60)
	require.NoError(t, err)
	holds := cw.holdsFor(sc.ID, base)
	require.Len(t, holds, 1)
	h := holds[bookingHoldID(sc.ID, 0)]
	require.Equal(t, callrules.Load{Seats: 10, Calls: 1}, h.Load)
	require.Equal(t, callrules.Interval{Start: base.Add(-10 * time.Minute), End: base.Add(time.Hour)}, h.Window)
	require.Equal(t, "booking", h.Kind)
	require.Equal(t, cw.site, h.SiteID)
}

// TestTranscriptionFullOffersTheSameTimeWithout: when talk load alone is short for a
// transcribed call, the first alternative is the same time without transcription, then the
// next times at which the transcribed call fits. Seats are not short, so the refusal names
// talk_load. (reserveBooking is asked directly: the configured paths that carry a talk load
// are quoted, funded calls, which the existing configured-booking tests cover.)
func TestTranscriptionFullOffersTheSameTimeWithout(t *testing.T) {
	cw := newLedgerWorld(t, "captalk", worldSeats)
	if cw == nil {
		return
	}
	cw.svc.talkLoad = 300 // three talkers
	base := cw.nearTermBase()
	cw.fill(base, 60, 2, 250)
	b := bookingRow{ID: id.NewShortId(), SiteID: cw.site, Start: base, End: base.Add(time.Hour)}
	transcribed := callrules.Load{Seats: 4, Calls: 1, TalkLoad: 104}

	_, err := cw.svc.reserveBooking(context.Background(), b, transcribed, cw.clock.Now(), callrules.DefaultPolicy())
	refusal := requireCapacityRefusal(t, err, "talk_load")
	require.Equal(t, []callrules.Alternative{
		{StartsAt: base, Minutes: 60, Transcription: false},
		{StartsAt: base.Add(75 * time.Minute), Minutes: 60, Transcription: true},
		{StartsAt: base.Add(90 * time.Minute), Minutes: 60, Transcription: true},
	}, refusal.Alternatives)
	require.Empty(t, cw.holdsFor(b.ID, base))

	// The same call without transcription is accepted, and holds no talk load.
	hold, err := cw.svc.reserveBooking(context.Background(), b, callrules.Load{Seats: 4, Calls: 1}, cw.clock.Now(), callrules.DefaultPolicy())
	require.NoError(t, err)
	require.Zero(t, cw.holdsFor(b.ID, base)[hold.HoldID].Load.TalkLoad)
}

// TestMoveDoesNotCollideWithItsOwnHold: seats stand at 40 of 50 beside a booking of 10, so
// the booking exactly fits. Moving it half an hour overlaps its own old window; were its
// old hold counted the move would need 60 seats and be refused. It is not: the booking
// moves to the next generation, whose hold stands and whose predecessor is gone.
func TestMoveDoesNotCollideWithItsOwnHold(t *testing.T) {
	cw := newLedgerWorld(t, "capmoveself", worldSeats)
	if cw == nil {
		return
	}
	sess := cw.host()
	base := cw.nearTermBase()
	cw.fill(base.Add(-time.Hour), 240, 40, 0)
	sc, err := cw.bookAt(sess, base, 60)
	require.NoError(t, err)
	require.Contains(t, cw.holdsFor(sc.ID, base), bookingHoldID(sc.ID, 0))

	moved, err := cw.svc.Reschedule(context.Background(), sess, sc.ID, callrules.ScheduleRequest{Start: base.Add(30 * time.Minute), Minutes: 60})
	require.NoError(t, err, "a move was refused by its own hold")
	holds := cw.holdsFor(sc.ID, base)
	require.Len(t, holds, 1, "the previous generation's hold was left behind: %v", holds)
	require.Contains(t, holds, bookingHoldID(sc.ID, 1))
	require.Equal(t, moved.Start.Add(-10*time.Minute), holds[bookingHoldID(sc.ID, 1)].Window.Start)
	require.EqualValues(t, 1, cw.row(scheduledCallConcept, sc.ID)["capacityGeneration"])
	moved, err = cw.svc.Reschedule(context.Background(), sess, sc.ID, callrules.ScheduleRequest{Start: base.Add(time.Hour), Minutes: 60})
	require.NoError(t, err)
	require.Contains(t, cw.holdsFor(sc.ID, base), bookingHoldID(sc.ID, 2))
	require.Len(t, cw.holdsFor(sc.ID, base), 1)
}

// TestMoveIntoAFullNearTermTimeIsRefused: a booking made far ahead, past capacity's reach,
// moved into a full near-term time is refused like a new booking there. Nothing moved: the
// row keeps its time and generation, its old hold stands, and no new one was written.
func TestMoveIntoAFullNearTermTimeIsRefused(t *testing.T) {
	cw := newLedgerWorld(t, "capmovefull", worldSeats)
	if cw == nil {
		return
	}
	sess := cw.host()
	far, near := cw.farBase(), cw.nearTermBase()
	sc, err := cw.bookAt(sess, far, 60)
	require.NoError(t, err)
	cw.fill(near, 60, worldSeats, 0)

	_, err = cw.svc.Reschedule(context.Background(), sess, sc.ID, callrules.ScheduleRequest{Start: near, Minutes: 60})
	refusal := requireCapacityRefusal(t, err, "seats")
	require.Equal(t, near.Add(75*time.Minute), refusal.Alternatives[0].StartsAt)
	require.Equal(t, far, rowTime(cw.row(scheduledCallConcept, sc.ID), "start"))
	holds := cw.holdsFor(sc.ID, far)
	require.Len(t, holds, 1)
	require.Contains(t, holds, bookingHoldID(sc.ID, 0))
	require.Empty(t, cw.holdsFor(sc.ID, near))

	// Moving to a free near-term time, and back to a far one, both work.
	_, err = cw.svc.Reschedule(context.Background(), sess, sc.ID, callrules.ScheduleRequest{Start: near.Add(3 * time.Hour), Minutes: 60})
	require.NoError(t, err)
	_, err = cw.svc.Reschedule(context.Background(), sess, sc.ID, callrules.ScheduleRequest{Start: far, Minutes: 60})
	require.NoError(t, err)
	require.Len(t, cw.holdsFor(sc.ID, far), 1)
}

// TestCancelReleasesTheHold: cancelling removes the booking's hold after the row says
// cancelled, and a retried cancel of a cancelled booking removes one that was left.
func TestCancelReleasesTheHold(t *testing.T) {
	cw := newLedgerWorld(t, "capcancel", worldSeats)
	if cw == nil {
		return
	}
	ctx := context.Background()
	sess := cw.host()
	base := cw.nearTermBase()
	sc, err := cw.bookAt(sess, base, 60)
	require.NoError(t, err)
	require.Len(t, cw.holdsFor(sc.ID, base), 1)

	require.NoError(t, cw.svc.Cancel(ctx, sess, sc.ID))
	require.Equal(t, "cancelled", cw.row(scheduledCallConcept, sc.ID)["status"])
	require.Empty(t, cw.holdsFor(sc.ID, base))

	// A hold an earlier cancel failed to remove is removed by the retry.
	require.NoError(t, cw.calls.store.putHold(ctx, holdRow{
		HoldID: bookingHoldID(sc.ID, 0), Pool: mediaPool, SiteID: cw.site, Kind: "booking", SourceID: sc.ID,
		Window: callrules.BookingHoldWindow(base, base.Add(time.Hour)), Load: callrules.Load{Seats: 10, Calls: 1},
	}))
	require.NoError(t, cw.svc.Cancel(ctx, sess, sc.ID))
	require.Empty(t, cw.holdsFor(sc.ID, base))
	// The freed time books again.
	cw.fill(base.Add(-time.Hour), 180, 40, 0)
	_, err = cw.bookAt(sess, base, 60)
	require.NoError(t, err)
}

// TestRetriedBookingWritesOneHold: a booking whose first attempt wrote its hold and then
// failed before its row is retried under the same id: the hold's id is deterministic, so
// the retry writes the same row, never a second.
func TestRetriedBookingWritesOneHold(t *testing.T) {
	cw := newLedgerWorld(t, "capretry", worldSeats)
	if cw == nil {
		return
	}
	ctx := context.Background()
	sess := cw.host()
	base := cw.nearTermBase()
	h, err := cw.svc.keyHolderOf(ctx, sess)
	require.NoError(t, err)
	links, err := cw.svc.mintLinks()
	require.NoError(t, err)
	n := newBooking{
		ID: id.NewShortId(), SiteID: cw.site, KeyID: sess.KeyID, Start: base, End: base.Add(time.Hour),
		GuestDigest: callrules.Digest(cw.pepper(), []byte(links.GuestToken)), HostDigest: callrules.Digest(cw.pepper(), []byte(links.HostToken)),
		CalendarUID: "retry@" + cw.siteHost(),
	}
	policy := callrules.DefaultPolicy()
	demand := callrules.UnconfiguredLoad(policy)
	_, err = cw.svc.reserveBooking(ctx, bookingRow{ID: n.ID, SiteID: n.SiteID, Start: n.Start, End: n.End}, demand, cw.clock.Now(), policy)
	require.NoError(t, err)
	_, err = cw.svc.bookGated(ctx, h, policy, n, demand)
	require.NoError(t, err)
	holds := cw.holdsFor(n.ID, base)
	require.Len(t, holds, 1)
	require.Contains(t, holds, bookingHoldID(n.ID, 0))
}

// capacityReplica is a second bff replica: its own Service and write-gate pool over the same
// database, holding none of the first replica's in-process state.
func capacityReplica(t *testing.T, cw *callWorld) *Service {
	t.Helper()
	pool, err := database.NewGatePool(sharedBoot.dsn, database.DefaultGatePoolSize)
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	return New(Deps{Engine: liveEngine{cw.eng}, GateDB: func() *sql.DB { return pool }, BunDB: func() *bun.DB { return cw.db },
		TranscriptionTalkers: cw.svc.talkLoad, ResolveSystemSecret: cw.eng.ResolveSystemSecret, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now: cw.clock.Now, NewMediaBackend: cw.media.backend}).Service()
}

// TestTwoReplicasBookTheLastSeat: room for exactly one more booking stands at each of
// several times, and two keys book it at once, one through each replica. Every decision
// runs under the cluster-wide admission gate and reads the other's hold, so exactly one
// is accepted and the other is told the time is full.
func TestTwoReplicasBookTheLastSeat(t *testing.T) {
	cw := newLedgerWorld(t, "caprace", worldSeats)
	if cw == nil {
		return
	}
	replica := capacityReplica(t, cw)
	ctx := context.Background()
	base := cw.nearTermBase()
	for round := 0; round < 6; round++ {
		at := base.Add(time.Duration(round) * 3 * time.Hour)
		cw.fill(at.Add(-time.Hour), 180, worldSeats-10, 0) // one 10-seat booking fits, two do not
		keyA, keyB := cw.host(), cw.host()
		var wg sync.WaitGroup
		errs := make([]error, 2)
		for i, run := range []func() error{
			func() error {
				_, e := cw.svc.Schedule(ctx, keyA, callrules.ScheduleRequest{Start: at, Minutes: 60})
				return e
			},
			func() error {
				_, e := replica.Schedule(ctx, keyB, callrules.ScheduleRequest{Start: at, Minutes: 60})
				return e
			},
		} {
			wg.Add(1)
			go func() { defer wg.Done(); errs[i] = run() }()
		}
		wg.Wait()
		accepted := 0
		for _, e := range errs {
			if e == nil {
				accepted++
				continue
			}
			requireReason(t, e, callrules.ErrConflict, callrules.ReasonCapacityFull)
		}
		require.Equal(t, 1, accepted, "round %d: both replicas took the last seat, or neither did: %v", round, errs)
	}
}

// TestBookingMovingAndCancellingTakeTheAdmissionGate: the race above is a narrow window, so
// this holds the cluster-wide admission gate (commerceGlobalGate) from outside and shows
// that a booking, a move and a cancel each wait for it rather than deciding without it,
// and finish once it is released. A decision that skipped the gate would read the holds
// while another replica was between its own read and its hold.
func TestBookingMovingAndCancellingTakeTheAdmissionGate(t *testing.T) {
	cw := newLedgerWorld(t, "capgate", worldSeats)
	if cw == nil {
		return
	}
	ctx := context.Background()
	sess := cw.host()
	base := cw.nearTermBase()
	moving, err := cw.bookAt(sess, base.Add(6*time.Hour), 30)
	require.NoError(t, err)
	cancelling, err := cw.bookAt(sess, base.Add(8*time.Hour), 30)
	require.NoError(t, err)

	for name, run := range map[string]func() error{
		"book": func() error { _, e := cw.bookAt(sess, base, 30); return e },
		"move": func() error {
			_, e := cw.svc.Reschedule(ctx, sess, moving.ID, callrules.ScheduleRequest{Start: base.Add(10 * time.Hour), Minutes: 30})
			return e
		},
		"cancel": func() error { return cw.svc.Cancel(ctx, sess, cancelling.ID) },
	} {
		release, err := cw.svc.gates(ctx, commerceGlobalGate)
		require.NoError(t, err)
		done := make(chan error, 1)
		go func() { done <- run() }()
		select {
		case e := <-done:
			release()
			t.Fatalf("%s decided without the admission gate (err %v)", name, e)
		case <-time.After(1500 * time.Millisecond):
		}
		release()
		select {
		case e := <-done:
			require.NoError(t, e, name)
		case <-time.After(10 * time.Second):
			t.Fatalf("%s never finished once the gate was released", name)
		}
	}
}

// TestADrainingServerStillCountsForBookings: the ledger's seats are those of every media
// server that is not removed. While the only server drains (for a resize), a near-term
// booking is accepted; once it is removed the installation has no media capacity and the
// same booking is refused, naming seats, with no alternative (none would fit).
func TestADrainingServerStillCountsForBookings(t *testing.T) {
	cw := newLedgerWorld(t, "capdrain", worldSeats)
	if cw == nil {
		return
	}
	cluster, err := asCluster(context.Background())
	require.NoError(t, err)
	setState := func(state string, plus time.Duration) {
		cw.mutate(cluster, "updateCallsMediaServer", map[string]any{
			"mediaServerId": BootstrapMediaServerID, "state": state, "versionTime": versionStamp(time.Now().Add(plus)),
		})
	}
	sess := cw.host()
	base := cw.nearTermBase()
	setState("draining", time.Minute)
	_, err = cw.bookAt(sess, base, 60)
	require.NoError(t, err, "a draining server made the near term unbookable")

	setState("removed", 2*time.Minute)
	_, err = cw.bookAt(sess, base.Add(3*time.Hour), 60)
	refusal := requireCapacityRefusal(t, err, "seats")
	require.Empty(t, refusal.Alternatives)
}

// liveEnvelope is a complete, fresh commerce envelope: a mock site with limits well above
// the world's 50 media seats.
func liveEnvelope(cw *callWorld) CommerceConfig {
	return CommerceConfig{Mode: providers.Mock, ValidUntil: cw.clock.Now().Add(time.Hour), AvailableCashCents: 1000000, ProtectedCents: 10000, FixedCents: 10000, VerificationUnitCents: 100, VerificationBudgetCents: 10000, ProviderCreditCents: 10000, CallBudgetCents: 100000, FulfillmentReserveBPS: 5000, MaxAccounts: 900, MaxPendingVerifications: 50, MaxVerificationAttempts: 3, MaxOpenCalls: 20, MaxParticipants: 1000}
}

// TestCapacityOnRefusesToDecideOnAnInvalidEnvelope: a site whose commerce is on and whose
// envelope is invalid or refuses admission gets the envelope's own refusal from
// capacityOn, never zero limits read as none (a missing MAX_OPEN_CALLS would otherwise
// lift the call limit while every opening is refused). A site whose commerce is off keeps
// the media seats alone, whatever its envelope says (engine ledger Ruling 20).
func TestCapacityOnRefusesToDecideOnAnInvalidEnvelope(t *testing.T) {
	cw := newLedgerWorld(t, "capinvalid", worldSeats)
	if cw == nil {
		return
	}
	ctx := context.Background()
	off, err := cw.svc.capacityOn(ctx, cw.site)
	require.NoError(t, err)
	require.Equal(t, worldSeats, off.Seats)
	require.Zero(t, off.Calls)

	env := liveEnvelope(cw)
	cw.svc.commerce = func() CommerceConfig { return env }
	on, err := cw.svc.capacityOn(ctx, cw.site)
	require.NoError(t, err)
	require.Equal(t, worldSeats, on.Seats)
	require.Equal(t, 20, on.Calls)

	for name, broken := range map[string]struct {
		change func(*CommerceConfig)
		reason string
	}{
		"no call limit":          {func(c *CommerceConfig) { c.MaxOpenCalls = 0 }, "admission_unavailable"},
		"no participant limit":   {func(c *CommerceConfig) { c.MaxParticipants = 0 }, "admission_unavailable"},
		"an unparsable envelope": {func(c *CommerceConfig) { c.Invalid = true }, "admission_unavailable"},
		"a stale envelope":       {func(c *CommerceConfig) { c.ValidUntil = cw.clock.Now().Add(-time.Minute) }, "admission_stale"},
	} {
		env = liveEnvelope(cw)
		broken.change(&env)
		_, err := cw.svc.capacityOn(ctx, cw.site)
		require.Equal(t, broken.reason, callrules.ReasonOf(err), "%s: %v", name, err)
	}
	// Commerce off for the site: an invalid envelope decides nothing.
	env = CommerceConfig{Mode: providers.Disabled, Invalid: true}
	off, err = cw.svc.capacityOn(ctx, cw.site)
	require.NoError(t, err)
	require.Equal(t, worldSeats, off.Seats)
	require.Zero(t, off.Calls)
}

// TestConfiguredBookingIsRefusedWhileTheEnvelopeIsInvalid: a configured booking with no
// Insights or Resources asks the envelope as the booking page does, in the quote and in
// the booking, whatever the capacity rule does.
func TestConfiguredBookingIsRefusedWhileTheEnvelopeIsInvalid(t *testing.T) {
	cw, k, env := commerceFixture(t, "capinvalid-configured")
	if cw == nil {
		return
	}
	commerceVerified(t, cw, k)
	host := *k.result.Session
	ctx := context.Background()
	quote := meteredQuote(t, cw, k, 2, 60)
	_, err := cw.svc.Schedule(ctx, host, callrules.ScheduleRequest{Start: cw.clock.Now().Add(2 * time.Hour), Minutes: 60, QuoteID: quote.QuoteID, IdempotencyKey: "invalid-env-book-0001", Title: "Valid"})
	require.NoError(t, err, "a booking under a complete envelope")

	env.MaxOpenCalls = 0
	_, err = cw.svc.Account(ctx, cw.ref, host.Token, &callrules.AccountRequest{Action: "quote_call", AccountID: k.result.Account.KeyID, ParticipantLimit: 2, DurationMinutes: 60})
	require.Equal(t, "admission_unavailable", callrules.ReasonOf(err), "a quote under an invalid envelope: %v", err)
	before := len(cw.rowsOf(scheduledCallConcept))
	_, err = cw.svc.Schedule(ctx, host, callrules.ScheduleRequest{Start: cw.clock.Now().Add(4 * time.Hour), Minutes: 60, QuoteID: quote.QuoteID, IdempotencyKey: "invalid-env-book-0002", Title: "Invalid"})
	require.Equal(t, "admission_unavailable", callrules.ReasonOf(err), "a booking under an invalid envelope: %v", err)
	require.Len(t, cw.rowsOf(scheduledCallConcept), before)
}
