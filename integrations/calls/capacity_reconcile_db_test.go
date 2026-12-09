package calls

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/core/common"
)

// capacity_reconcile_db_test.go -- the hold repair, the daily audit and the operator reads
// (capacity_reconcile.go, plan task E8) against a real engine and database. A ledger test
// owns the installation-wide pool (newLedgerWorld). A hold's age is judged by its created_at,
// which putHold stamps from the service clock, so a test ages a hold by writing created_at
// itself. A booking hold is judged at most once every bookingJudgeEvery per replica
// (Ruling 34), so a test that calls repairHolds twice over booking holds moves its clock by
// that between the calls.

// ageHold sets a hold's created_at to age before the service's clock, as if it had been
// written that long ago.
func (cw *callWorld) ageHold(holdID string, age time.Duration) {
	cw.t.Helper()
	res, err := cw.db.ExecContext(context.Background(), `UPDATE calls_capacity_holds SET created_at = ? WHERE hold_id = ?`,
		cw.clock.Now().Add(-age).UTC(), holdID)
	require.NoError(cw.t, err)
	n, err := res.RowsAffected()
	require.NoError(cw.t, err)
	require.EqualValues(cw.t, 1, n, "no hold %s to age", holdID)
}

// orphan writes a hold whose source (a room or a booking of this id) does not exist.
func (cw *callWorld) orphan(holdID, kind, source string, generation int, age time.Duration) {
	cw.t.Helper()
	now := cw.clock.Now()
	require.NoError(cw.t, cw.calls.store.putHold(context.Background(), holdRow{
		HoldID: holdID, Pool: mediaPool, SiteID: cw.site, Kind: kind, SourceID: source, Generation: generation,
		Window: callrules.Interval{Start: now, End: now.Add(time.Hour)}, Load: callrules.Load{Seats: 4, Calls: 1},
	}))
	cw.ageHold(holdID, age)
}

// TestRepairRemovesOrphanHoldsAfterTwoMinutes: a hold whose source is gone, cancelled,
// ended or of another generation is removed once it is two minutes old, by the other
// replica from the one that wrote it (a hold's removal is a ledger write any replica may
// make under the admission gate). A live call's and a live booking's holds stay.
func TestRepairRemovesOrphanHoldsAfterTwoMinutes(t *testing.T) {
	cw := newLedgerWorld(t, "caprepairorphans", worldSeats)
	if cw == nil {
		return
	}
	replica := capacityReplica(t, cw)
	ctx := context.Background()
	base := cw.nearTermBase()

	_, live := cw.started("Live")
	liveBooking, err := cw.bookAt(cw.host(), base, 60)
	require.NoError(t, err)
	cancelSess := cw.host()
	cancelled, err := cw.bookAt(cancelSess, base.Add(2*time.Hour), 60)
	require.NoError(t, err)
	cw.ageHold(bookingHoldID(liveBooking.ID, 0), 10*time.Minute)
	cw.ageHold(bookingHoldID(cancelled.ID, 0), 10*time.Minute)

	cw.orphan("room:no-such-room", "room", "no-such-room", 0, 3*time.Minute)
	cw.orphan("booking:no-such-booking:0", "booking", "no-such-booking", 0, 3*time.Minute)
	// Another generation than the booking's current one.
	cw.orphan(bookingHoldID(liveBooking.ID, 7), "booking", liveBooking.ID, 7, 3*time.Minute)
	require.NotNil(t, cw.holdOf(roomHoldID(live.Call.ID)))
	cw.ageHold(roomHoldID(live.Call.ID), 10*time.Minute)

	// An ended call's hold that its end did not remove.
	ended, endedStart := cw.started("Ended")
	require.NoError(t, cw.svc.Host(ctx, ended, callrules.HostActionRequest{Action: callrules.HostEnd}))
	cw.orphan(roomHoldID(endedStart.Call.ID), "room", endedStart.Call.ID, 0, 3*time.Minute)

	removed, extended, trimmed, err := replica.repairHolds(ctx, replica.now())
	require.NoError(t, err)
	require.Equal(t, 4, removed, "room:no-such-room, booking:no-such-booking:0, generation 7 and the ended call's hold")
	require.Zero(t, extended)
	require.Zero(t, trimmed)
	for _, id := range []string{"room:no-such-room", "booking:no-such-booking:0", bookingHoldID(liveBooking.ID, 7), roomHoldID(endedStart.Call.ID)} {
		require.Nil(t, cw.holdOf(id), "orphan %s stayed", id)
	}
	require.NotNil(t, cw.holdOf(roomHoldID(live.Call.ID)), "a live call lost its hold")
	require.NotNil(t, cw.holdOf(bookingHoldID(liveBooking.ID, 0)), "a live booking lost its hold")
	// The cancelled booking is still scheduled in this test (nothing cancelled it), so its
	// hold also stays: only a source that says otherwise makes an orphan.
	require.NotNil(t, cw.holdOf(bookingHoldID(cancelled.ID, 0)))

	require.NoError(t, cw.svc.Cancel(ctx, cancelSess, cancelled.ID))
	cw.clock.Advance(bookingJudgeEvery)
	cw.orphan(bookingHoldID(cancelled.ID, 0), "booking", cancelled.ID, 0, 3*time.Minute)
	removed, _, _, err = replica.repairHolds(ctx, replica.now())
	require.NoError(t, err)
	require.Equal(t, 1, removed)
	require.Nil(t, cw.holdOf(bookingHoldID(cancelled.ID, 0)), "a cancelled booking's hold stayed")
}

// TestRepairKeepsAFreshHold: a hold under two minutes old whose row is not yet written is
// the write order's gap (the hold goes before the row it covers), not an orphan.
func TestRepairKeepsAFreshHold(t *testing.T) {
	cw := newLedgerWorld(t, "caprepairfresh", worldSeats)
	if cw == nil {
		return
	}
	cw.orphan("room:fresh", "room", "fresh", 0, 30*time.Second)
	cw.orphan("booking:fresh:0", "booking", "fresh", 0, 119*time.Second)
	removed, extended, trimmed, err := cw.svc.repairHolds(context.Background(), cw.clock.Now())
	require.NoError(t, err)
	require.Zero(t, removed+extended+trimmed)
	require.NotNil(t, cw.holdOf("room:fresh"))
	require.NotNil(t, cw.holdOf("booking:fresh:0"))
	// Ten minutes on (the booking holds' next judgment), the same holds are orphans.
	removed, _, _, err = cw.svc.repairHolds(context.Background(), cw.clock.Now().Add(bookingJudgeEvery))
	require.NoError(t, err)
	require.Equal(t, 2, removed)
}

// TestRepairExtendsAnOpenEndedHold: a call with no configuration holds a day from its
// opening and its hold is kept ahead of it while the room is open, so a call open for
// three days still counts. A hold with most of its day left is not rewritten. That a
// configured call, a booked call, a usage preview and a private visit are NEVER extended
// is TestJudgeHoldOverEachKindAndState's.
func TestRepairExtendsAnOpenEndedHold(t *testing.T) {
	cw := newLedgerWorld(t, "caprepairextend", worldSeats)
	if cw == nil {
		return
	}
	ctx := context.Background()
	_, start := cw.started("Host")
	holdID := roomHoldID(start.Call.ID)
	opened := cw.holdOf(holdID)
	require.NotNil(t, opened)
	cw.ageHold(holdID, time.Hour)

	cw.clock.Advance(time.Hour)
	_, extended, _, err := cw.svc.repairHolds(ctx, cw.clock.Now())
	require.NoError(t, err)
	require.Zero(t, extended, "a hold with 23 hours left was rewritten")
	require.Equal(t, opened.Window, cw.holdOf(holdID).Window)

	for day := 1; day <= 3; day++ {
		cw.clock.Advance(13 * time.Hour)
		now := cw.clock.Now()
		_, extended, _, err = cw.svc.repairHolds(ctx, now)
		require.NoError(t, err)
		require.Equal(t, 1, extended, "day %d: the open call's hold was not extended", day)
		hold := cw.holdOf(holdID)
		require.Equal(t, now.Add(24*time.Hour), hold.Window.End)
		require.LessOrEqual(t, hold.Window.End.Sub(hold.Window.Start), longestHold, "an extended hold is never longer than the longest hold")
		rows, err := cw.calls.store.holdsOverlapping(ctx, mediaPool, callrules.Interval{Start: now.Add(20 * time.Hour), End: now.Add(21 * time.Hour)})
		require.NoError(t, err)
		require.Contains(t, holdIDs(rows), holdID, "the extended hold is not found by a capacity read")
		cw.clock.Advance(13 * time.Hour)
	}

	// The call's hold is gone (the call's end removes it, which this test stands in for by
	// deleting it directly while the room stays as it is): a missing hold is not extended
	// again, because the repair judges the holds that exist.
	require.NoError(t, cw.calls.store.deleteHold(ctx, holdID))
	_, extended, _, err = cw.svc.repairHolds(ctx, cw.clock.Now())
	require.NoError(t, err)
	require.Zero(t, extended)
	require.Nil(t, cw.holdOf(holdID))
}

// TestRepairTrimsHoldsEndedAWeekAgo: a hold keeps its place in the table, for diagnosis, until
// its window ended seven days ago.
func TestRepairTrimsHoldsEndedAWeekAgo(t *testing.T) {
	cw := newLedgerWorld(t, "caprepairtrim", worldSeats)
	if cw == nil {
		return
	}
	now := cw.clock.Now()
	cw.holdAs("fill-old", now.Add(-8*24*time.Hour), 60, callrules.Load{Seats: 1, Calls: 1})
	cw.holdAs("fill-recent", now.Add(-6*24*time.Hour), 60, callrules.Load{Seats: 1, Calls: 1})
	// Aged, so only the trim (which judges by the window) and not an orphan rule removes it.
	cw.ageHold("fill-old", time.Second)
	removed, _, trimmed, err := cw.svc.repairHolds(context.Background(), now)
	require.NoError(t, err)
	require.Equal(t, 1, trimmed)
	require.Zero(t, removed)
	require.Nil(t, cw.holdOf("fill-old"))
	require.NotNil(t, cw.holdOf("fill-recent"))
}

// TestAuditRestoresAMissingHoldEvenPastCapacity: a booking and an open call whose holds are
// missing get them back, written without asking whether they fit (the ledger counts what
// was promised and the call is running; reporting is the capacity event), and a second pass
// adds nothing.
func TestAuditRestoresAMissingHoldEvenPastCapacity(t *testing.T) {
	cw := newLedgerWorld(t, "capauditrestore", worldSeats)
	if cw == nil {
		return
	}
	ctx := context.Background()
	base := cw.nearTermBase()
	booking, err := cw.bookAt(cw.host(), base, 60)
	require.NoError(t, err)
	_, start := cw.started("Host")
	bookingHold := bookingHoldID(booking.ID, 0)
	roomHold := roomHoldID(start.Call.ID)
	wantBooking, wantRoom := *cw.holdOf(bookingHold), *cw.holdOf(roomHold)
	require.NoError(t, cw.calls.store.deleteHold(ctx, bookingHold))
	require.NoError(t, cw.calls.store.deleteHold(ctx, roomHold))
	// The pool is full where both would sit: they come back anyway.
	cw.fill(base.Add(-time.Hour), 4*60, worldSeats, 0)
	cw.fill(cw.clock.Now().Add(-time.Hour), 3*60, worldSeats, 0)
	before := cw.capacityEvents()

	added, err := cw.svc.auditHolds(ctx, cw.clock.Now())
	require.NoError(t, err)
	require.Equal(t, 2, added)
	gotBooking, gotRoom := cw.holdOf(bookingHold), cw.holdOf(roomHold)
	require.NotNil(t, gotBooking)
	require.NotNil(t, gotRoom)
	require.Equal(t, wantBooking.Window, gotBooking.Window)
	require.Equal(t, wantBooking.Load, gotBooking.Load)
	require.Equal(t, "booking", gotBooking.Kind)
	require.Equal(t, wantRoom.Load, gotRoom.Load)
	require.Equal(t, "room", gotRoom.Kind)
	require.Equal(t, wantRoom.Window.End.Sub(wantRoom.Window.Start), gotRoom.Window.End.Sub(gotRoom.Window.Start))
	require.Equal(t, before["hold_restored_booking"]+1, cw.capacityEvents()["hold_restored_booking"])
	require.Equal(t, before["hold_restored_room"]+1, cw.capacityEvents()["hold_restored_room"])

	added, err = cw.svc.auditHolds(ctx, cw.clock.Now())
	require.NoError(t, err)
	require.Zero(t, added)
}

// TestAuditLeavesAWaitingCallWithoutAHold (Ruling 23): a call whose opener waits for capacity
// holds nothing until it is admitted, so the audit gives it none, and a hold such a call
// somehow carries is the repair's to remove once it is old.
func TestAuditLeavesAWaitingCallWithoutAHold(t *testing.T) {
	cw := newLedgerWorld(t, "capauditwaiting", worldSeats)
	if cw == nil {
		return
	}
	ctx := context.Background()
	cw.fill(cw.clock.Now().Add(-time.Minute), 60, worldSeats, 0)
	_, start := cw.plainStart("Host")
	requireCapacityWait(t, start.Join, "seats", 1)
	added, err := cw.svc.auditHolds(ctx, cw.clock.Now())
	require.NoError(t, err)
	require.Zero(t, added)
	require.Nil(t, cw.holdOf(roomHoldID(start.Call.ID)))

	cw.orphan(roomHoldID(start.Call.ID), "room", start.Call.ID, 0, 3*time.Minute)
	removed, _, _, err := cw.svc.repairHolds(ctx, cw.clock.Now())
	require.NoError(t, err)
	require.Equal(t, 1, removed, "a hold of a call that still waits stayed")
}

// TestCapacityDaysReportsTheInstallationPoolUnderTheDefaultDestination: each day's peak per
// dimension against capacity, the installation-wide pool under the envelope of the
// destination commerceConfig resolves for a site with no destination of its own (Ruling 32).
func TestCapacityDaysReportsTheInstallationPoolUnderTheDefaultDestination(t *testing.T) {
	cw := newLedgerWorld(t, "capdays", worldSeats)
	if cw == nil {
		return
	}
	ctx := context.Background()
	day := cw.clock.Now().UTC().Truncate(24 * time.Hour)
	cw.fill(day.Add(25*time.Hour), 60, 12, 0)
	cw.fill(day.Add(25*time.Hour+30*time.Minute), 60, 7, 306)
	days, err := cw.svc.capacityDays(ctx, day, 3)
	require.NoError(t, err)
	require.Len(t, days, 3)
	require.Equal(t, day, days[0].Day)
	require.Equal(t, callrules.Load{}, days[0].Peak)
	require.Equal(t, callrules.Load{Seats: 19, Calls: 2, TalkLoad: 306}, days[1].Peak)
	require.Equal(t, day.Add(24*time.Hour), days[1].Day)
	require.Equal(t, worldSeats, days[1].Capacity.Seats)
	require.Zero(t, days[2].Peak.Seats)
}

// TestCallsCapacityIsClusterOwnerOnly: the three operator builtins answer a cluster owner
// and nobody else, whatever part they hold, and none runs inside a run. The audit is also
// the cluster's own automation's act (the automation path is TestCapacityAuditRunsForItsAutomationAndAClusterOwnerOnly).
func TestCallsCapacityIsClusterOwnerOnly(t *testing.T) {
	cw := newLedgerWorld(t, "capoperator", worldSeats)
	if cw == nil {
		return
	}
	base := cw.nearTermBase()
	cw.fill(base, 60, 12, 0)
	window := map[string]any{"from": base.Add(-time.Hour).Format(time.RFC3339), "to": base.Add(2 * time.Hour).Format(time.RFC3339)}
	calls := map[string]map[string]any{
		"callsCapacityAudit": {}, "callsCapacity": {"days": 3}, "callsCapacityHolds": window,
	}
	for name, args := range calls {
		// A developer holds the calls part, so the handler's own gate answers; a writer
		// holds nothing, so the capability does.
		_, err := cw.builtin(actorContext(cw.developer, auth.RoleDeveloper), name, args)
		require.Error(t, err, "%s admitted a developer who is not a cluster owner", name)
		require.Contains(t, requireSentence(t, err), "cluster owner")
		_, err = cw.builtin(actorContext(cw.stranger, auth.RoleWriter), name, args)
		require.Error(t, err, "%s admitted a person who holds no part", name)
		inRun := common.ContextWithRun(actorContext(cw.operator, auth.RoleOwner), common.RunContext{RunId: "run-" + cw.suffix})
		_, err = cw.builtin(inRun, name, args)
		require.Error(t, err, "%s ran inside a run", name)
		require.Contains(t, requireSentence(t, err), "run", "%s: the refusal does not say a run is the reason", name)
	}

	rows, err := cw.builtin(actorContext(cw.operator, auth.RoleOwner), "callsCapacityHolds", window)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	payload, _ := rows[0]["payload"].(map[string]any)
	holds, _ := payload["holds"].([]any)
	require.Len(t, holds, 1)
	require.EqualValues(t, 1, payload["total"])

	rows, err = cw.builtin(actorContext(cw.operator, auth.RoleOwner), "callsCapacity", map[string]any{"days": 3})
	require.NoError(t, err)
	payload, _ = rows[0]["payload"].(map[string]any)
	require.Equal(t, "default", payload["destination"])
	require.Len(t, payload["days"], 3)

	rows, err = cw.builtin(actorContext(cw.operator, auth.RoleOwner), "callsCapacityAudit", map[string]any{})
	require.NoError(t, err)
	payload, _ = rows[0]["payload"].(map[string]any)
	require.EqualValues(t, 0, payload["added"])
}

// TestCapacityAuditRunsForItsAutomationAndAClusterOwnerOnly: the daily pass is the engine's
// own auditCallsCapacity automation's act at internal origin; another automation, a pack's
// automation of the same name and the automation without internal origin are refused.
func TestCapacityAuditRunsForItsAutomationAndAClusterOwnerOnly(t *testing.T) {
	cw := newLedgerWorld(t, "capauditactor", worldSeats)
	if cw == nil {
		return
	}
	ctx := context.Background()
	internal := func(ac *auth.AccessContext) context.Context {
		return auth.ContextWithInternalOrigin(auth.ContextWithAccess(ctx, ac))
	}
	// Every automation step carries a run, so the daily audit is asked WITH one: a handler
	// that checked the run before the automation would refuse the daily pass.
	withRun := func(c context.Context) context.Context {
		return common.ContextWithRun(c, common.RunContext{RunId: "run-" + cw.suffix})
	}
	_, err := cw.calls.handleCapacityAudit(withRun(internal(auth.AutomationActor(auth.AutomationOriginEngine, capacityAuditAutomation))), nil, 0)
	require.NoError(t, err)
	for name, caller := range map[string]context.Context{
		"another automation":                     internal(auth.AutomationActor(auth.AutomationOriginEngine, reconcileAutomation)),
		"a pack's automation of the same name":   internal(auth.AutomationActor(auth.AutomationOriginOther, capacityAuditAutomation)),
		"the automation without internal origin": auth.ContextWithClientOrigin(auth.ContextWithAccess(ctx, auth.AutomationActor(auth.AutomationOriginEngine, capacityAuditAutomation))),
	} {
		_, err := cw.calls.handleCapacityAudit(withRun(caller), nil, 0)
		require.Error(t, err, "%s ran the capacity audit", name)
	}
}

// TestAuditLeavesAWaitingPrivateVisitWithoutAHold (Ruling 23, private visits included): a
// saved private room's visit that waits for seats holds nothing until its turn admits it,
// so the audit gives it none, where it would restore a plain admitted visit's.
func TestAuditLeavesAWaitingPrivateVisitWithoutAHold(t *testing.T) {
	pw := newLedgerPrivateWorld(t, "capauditprivate", worldSeats)
	if pw == nil {
		return
	}
	room := pw.saved("Garage")
	pw.fill(pw.clock.Now().Add(-time.Minute), 20, worldSeats, 0)
	start, err := pw.enter(pw.svc, pw.first, room.ID)
	require.NoError(t, err)
	requireCapacityWait(t, start.Join, "seats", 1)
	require.Nil(t, pw.holdOf(roomHoldID(start.Call.ID)), "a waiting visit holds nothing")
	added, err := pw.svc.auditHolds(context.Background(), pw.clock.Now())
	require.NoError(t, err)
	require.Zero(t, added, "the audit gave a waiting private visit a hold")
	require.Nil(t, pw.holdOf(roomHoldID(start.Call.ID)))
}

// TestAuditRestoresALateOpenedBookedCallWithItsWholeLength (review I1): a booked call that
// opened twenty minutes late held its whole booked length from its opening, to 80 minutes
// past the booked start. Its hold, deleted, comes back with that window cut to start now:
// not one that ends at the booked end while the call still runs, and not the ten-minute
// overrun the first version gave it.
func TestAuditRestoresALateOpenedBookedCallWithItsWholeLength(t *testing.T) {
	cw := newLedgerWorld(t, "capauditlate", worldSeats)
	if cw == nil {
		return
	}
	ctx := context.Background()
	base := cw.clock.Now().Truncate(time.Hour).Add(2 * time.Hour)
	booked, err := cw.bookAt(cw.host(), base, 60)
	require.NoError(t, err)
	cw.advanceTo(base.Add(20 * time.Minute))
	joined, _, err := cw.joinBy(callrules.JoinBody{HostToken: booked.HostToken, Name: "Host"})
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, joined.Outcome, "%+v", joined)
	holdID := roomHoldID(cw.roomOf(booked.ID))
	opened := cw.holdOf(holdID)
	require.NotNil(t, opened)
	require.NoError(t, cw.calls.store.deleteHold(ctx, holdID))

	// Past the booked end, with the call still running: the rest of its opening's window.
	now := base.Add(65 * time.Minute)
	cw.advanceTo(now)
	added, err := cw.svc.auditHolds(ctx, now)
	require.NoError(t, err)
	require.Equal(t, 1, added)
	got := cw.holdOf(holdID)
	require.NotNil(t, got)
	require.Equal(t, callrules.Interval{Start: now, End: opened.Window.End}, got.Window,
		"the restored window is the opening's, from now: the call opened late and still runs its whole booked length")
	require.False(t, got.Overrun)
}

// TestRepairReadsBookingHoldsOnceEveryTenMinutes (Ruling 34): a replica judges the holds of
// bookings still to come once per bookingJudgeEvery, while a room's hold is judged on every
// pass. An orphan booking hold written after a judgment survives the passes before the next
// one and goes at it; an orphan room hold goes on the very next pass.
func TestRepairReadsBookingHoldsOnceEveryTenMinutes(t *testing.T) {
	cw := newLedgerWorld(t, "caprepaircadence", worldSeats)
	if cw == nil {
		return
	}
	ctx := context.Background()
	reads := func() int64 { return cw.svc.repair.bookingReads.Load() }
	_, _, _, err := cw.svc.repairHolds(ctx, cw.clock.Now())
	require.NoError(t, err)

	cw.orphan("booking:cadence:0", "booking", "cadence", 0, 3*time.Minute)
	cw.orphan("room:cadence", "room", "cadence", 0, 3*time.Minute)
	before := reads()
	cw.clock.Advance(2 * time.Minute)
	removed, _, _, err := cw.svc.repairHolds(ctx, cw.clock.Now())
	require.NoError(t, err)
	require.Equal(t, 1, removed, "only the room's hold is judged on a pass inside the booking cadence")
	require.Nil(t, cw.holdOf("room:cadence"))
	require.NotNil(t, cw.holdOf("booking:cadence:0"))
	require.Equal(t, before, reads(), "a booking was read inside the cadence")

	cw.clock.Advance(bookingJudgeEvery)
	removed, _, _, err = cw.svc.repairHolds(ctx, cw.clock.Now())
	require.NoError(t, err)
	require.Equal(t, 1, removed)
	require.Nil(t, cw.holdOf("booking:cadence:0"))
	require.Greater(t, reads(), before)
}

// TestRepairNeverReadsABookingForAnEndedBookingHold (Ruling 34): a no-show booking stays
// scheduled and its hold is kept a week past its end, but a hold whose window has ended can
// change no decision, so its booking is not read at all, on a pass that judges bookings.
func TestRepairNeverReadsABookingForAnEndedBookingHold(t *testing.T) {
	cw := newLedgerWorld(t, "caprepairended", worldSeats)
	if cw == nil {
		return
	}
	now := cw.clock.Now()
	require.NoError(t, cw.calls.store.putHold(context.Background(), holdRow{
		HoldID: "booking:noshow:0", Pool: mediaPool, SiteID: cw.site, Kind: "booking", SourceID: "noshow",
		Window: callrules.Interval{Start: now.Add(-3 * time.Hour), End: now.Add(-2 * time.Hour)}, Load: callrules.Load{Seats: 4, Calls: 1},
	}))
	cw.ageHold("booking:noshow:0", 3*time.Hour)
	before := cw.svc.repair.bookingReads.Load()
	removed, _, trimmed, err := cw.svc.repairHolds(context.Background(), now)
	require.NoError(t, err)
	require.Zero(t, removed+trimmed)
	require.NotNil(t, cw.holdOf("booking:noshow:0"), "an ended booking hold is kept for the week, for diagnosis")
	require.Equal(t, before, cw.svc.repair.bookingReads.Load(), "its booking was read")
}

// TestReconcileRepairsFromTheRoomsItAlreadyRead: the repair runs inside Reconcile over the
// servers and rooms the pass read (Ruling 34), so an orphan room hold is removed by a
// reconcile pass and a live call's hold stays.
func TestReconcileRepairsFromTheRoomsItAlreadyRead(t *testing.T) {
	cw := newLedgerWorld(t, "capreconcilerepair", worldSeats)
	if cw == nil {
		return
	}
	_, live := cw.started("Live")
	cw.ageHold(roomHoldID(live.Call.ID), 10*time.Minute)
	cw.orphan("room:gone", "room", "gone", 0, 3*time.Minute)
	require.NoError(t, cw.svc.Reconcile(context.Background()))
	require.Nil(t, cw.holdOf("room:gone"))
	require.NotNil(t, cw.holdOf(roomHoldID(live.Call.ID)))
}

// TestCapacityDaysDefaultDestinationIsNotTheSandbox (Ruling 32, review M10): with the
// installation's destinations named, the read sits on the envelope of a site with no
// destination of its own (commerce off, media seats alone), and answers; the sandbox
// destination, whose mock envelope is not configured here, is refused admission. A read
// that took any named destination's site would fail where this one answers.
func TestCapacityDaysDefaultDestinationIsNotTheSandbox(t *testing.T) {
	cw := newLedgerWorld(t, "capdaysdest", worldSeats)
	if cw == nil {
		return
	}
	data, err := json.Marshal(callrules.Destinations{Website: cw.site, Sandbox: cw.site, Production: cw.second, SandboxHost: "sandbox.example.com", ProductionHost: "example.com"})
	require.NoError(t, err)
	t.Setenv("MEMQL_CALLS_DESTINATIONS", string(data))
	t.Setenv("MEMQL_CALLS_COMMERCE_MODE", "mock")
	cw.svc.commerce = nil
	ctx := context.Background()
	_, err = cw.svc.capacityOn(ctx, cw.site)
	require.Error(t, err, "the sandbox destination's envelope is not configured in this test")
	days, err := cw.svc.capacityDays(ctx, cw.clock.Now().UTC().Truncate(24*time.Hour), 1)
	require.NoError(t, err)
	require.Equal(t, worldSeats, days[0].Capacity.Seats)
	require.Zero(t, days[0].Capacity.Calls, "commerce is off for a site with no destination: no limit on calls")
}

// TestCapacityReadSaysNoLimitOnCallsExplicitly (review M7): a calls limit of 0 is no limit,
// not a pool already full, so the answer carries callsLimited false and leaves calls out.
func TestCapacityReadSaysNoLimitOnCallsExplicitly(t *testing.T) {
	cw := newLedgerWorld(t, "capnolimit", worldSeats)
	if cw == nil {
		return
	}
	rows, err := cw.builtin(actorContext(cw.operator, auth.RoleOwner), "callsCapacity", map[string]any{"days": 1})
	require.NoError(t, err)
	payload, _ := rows[0]["payload"].(map[string]any)
	days, _ := payload["days"].([]any)
	require.Len(t, days, 1)
	capacity, _ := days[0].(map[string]any)["capacity"].(map[string]any)
	require.Equal(t, false, capacity["callsLimited"])
	require.NotContains(t, capacity, "calls", "a 0 would read as a full pool")
	require.EqualValues(t, worldSeats, capacity["seats"])
}
