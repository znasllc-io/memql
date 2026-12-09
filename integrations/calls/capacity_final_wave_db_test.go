package calls

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/require"

	callrules "github.com/znasllc-io/memql/component/calls"
)

// capacity_final_wave_db_test.go -- the fixes of the calls capacity branch's final review
// (.superpowers/sdd/2026-11-30-calls-capacity/final-review.md, I1-I3 and M1, M2, M7): the
// at-capacity notice on turn-aways below a full pool, the three side-table trims, a refused
// envelope as data, the monthly report made up after a missed fire. Postgres-gated like the rest
// of the package.

func (c *testClock) set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = t
}

func noticeBody(sink *noticeSink, kind string) string {
	sink.mu.Lock()
	defer sink.mu.Unlock()
	for _, c := range sink.sent {
		if c.Kind == kind {
			return c.Subject + "\n" + c.Body
		}
	}
	return ""
}

// TestAtCapacityNoticeFiresOnTurnAwaysBelowAFullPool (I1): 75% of the seats are in use, a
// booking is refused, an instant start is turned away and another call waits. No notice used to
// go (the pool was not full), and nothing recorded the turned-away start. The notice goes once,
// worded for a pool that is not full, with each count and the singular where it is one.
func TestAtCapacityNoticeFiresOnTurnAwaysBelowAFullPool(t *testing.T) {
	cw, sink := noticeWorld(t, "noteturned")
	if cw == nil {
		return
	}
	ctx := context.Background()
	now := cw.clock.Now()
	cw.fill(now.Add(-time.Minute), 240, worldSeats*3/4, 0)
	store := cw.calls.store
	require.NoError(t, store.recordCapacityEvent(ctx, eventBookingRefused, "seats", cw.site, now))
	require.NoError(t, store.recordCapacityEvent(ctx, eventStartRefused, "seats", cw.site, now))
	require.NoError(t, store.recordCapacityEvent(ctx, "start_waited", "seats", cw.site, now))

	require.Contains(t, sentKinds(cw.runPass(cw.calls)), "atcap:seats")
	text := noticeBody(sink, "atcap:seats")
	require.Contains(t, text, "turned away for lack of seats")
	require.NotContains(t, text, "at capacity now", "the pool is at 75%, not full")
	require.Contains(t, text, "In use now: 37 seats (74%)")
	require.Contains(t, text, "1 booking refused, 1 start turned away, 1 call made to wait, 0 calls kept past their time.")

	cw.clock.Advance(30 * time.Minute)
	require.NotContains(t, sentKinds(cw.runPass(cw.calls)), "atcap:seats", "told twice inside the hour")
	cw.clock.Advance(40 * time.Minute)
	require.NotContains(t, sentKinds(cw.runPass(cw.calls)), "atcap:seats", "nothing was turned away since the notice, and the pool is not full")
}

// TestAStartRefusedForCapacityIsCounted (I1): the real opening path records start_refused once
// per attempt for the dimension the refusal names. (The reserved-time case is also asserted in
// TestInstantStartIntoReservedTimeOffersAShorterCall.)
func TestAStartRefusedForCapacityIsCounted(t *testing.T) {
	cw := newLedgerWorld(t, "countrefused", worldSeats)
	if cw == nil {
		return
	}
	now := cw.clock.Now()
	// Everything is in use for the next hour and a half: an instant start fits for no minutes.
	cw.fill(now.Add(-time.Minute), 90, worldSeats, 0)
	before := cw.capacityEvents()
	sess := cw.host()
	_, err := cw.svc.Start(context.Background(), sess, callrules.StartBody{Name: "Big", Confirm: confirmed})
	var refusal *callrules.Refusal
	if errors.As(err, &refusal) && (refusal.Reason == callrules.ReasonCapacityFull || refusal.Reason == callrules.ReasonCapacityReserved) {
		after := cw.capacityEvents()
		require.Equal(t, 1, after[eventStartRefused+":"+refusal.Resource]-before[eventStartRefused+":"+refusal.Resource])
		return
	}
	// A full pool makes an unconfigured start WAIT rather than be refused (the wait is counted
	// as start_waited); the refusal path is then covered by the reserved-time test.
	require.NoError(t, err)
	require.Equal(t, 1, cw.capacityEvents()["start_waited:seats"]-before["start_waited:seats"])
}

// TestARefusedEnvelopeStillSendsTheCredentialNotice (I3a): the default destination's envelope is
// stale, so the report used to fail at its first statement and no notice went. Now the report
// carries the refusal as data: the envelope notice goes, a credential about to end still goes,
// and the capacity notices that depend on the envelope's limits wait.
func TestARefusedEnvelopeStillSendsTheCredentialNotice(t *testing.T) {
	cw, sink := noticeWorld(t, "noteenvelope")
	if cw == nil {
		return
	}
	credentialID, _ := mintWorker(t, cw, cw.calls, "ending-soon", 3)
	cw.fill(cw.farBase(), 60, worldSeats*12/10, 0)
	env := liveEnvelope(cw)
	env.ValidUntil = cw.clock.Now().Add(-time.Minute)
	cw.svc.commerce = func() CommerceConfig { return env }
	t.Cleanup(func() { cw.svc.commerce = nil })

	got := sentKinds(cw.runPass(cw.calls))
	require.Contains(t, got, "envelope_refused")
	require.Contains(t, got, "credential:"+credentialID, "an expiring credential was silenced by the envelope")
	require.NotContains(t, got, "over:seats", "a limit was worded under an envelope that is not in force")
	text := noticeBody(sink, "envelope_refused")
	require.Contains(t, text, "admission_stale")
	require.Contains(t, text, "new calls are refused until it is renewed")

	cw.clock.Advance(2 * time.Hour)
	require.NotContains(t, sentKinds(cw.runPass(cw.calls)), "envelope_refused", "told twice inside the day")
	cw.clock.Advance(23 * time.Hour)
	require.Contains(t, sentKinds(cw.runPass(cw.calls)), "envelope_refused")

	// Renewed: the capacity notices come back and the envelope notice stops.
	cw.clock.Advance(25 * time.Hour)
	env = liveEnvelope(cw)
	again := sentKinds(cw.runPass(cw.calls))
	require.NotContains(t, again, "envelope_refused")
	require.Contains(t, again, "over:seats")
}

// TestTheMonthlyReportSurvivesAMissedFireAndGoesOnce (I3b): the automation fires every 30
// minutes and the logic decides it is due from the 20th at 15:00 UTC until it has been sent
// once. A failed first send is made up by a later fire, and a sent report is not sent again that
// month, until the next 20th.
func TestTheMonthlyReportSurvivesAMissedFireAndGoesOnce(t *testing.T) {
	cw, sink := noticeWorld(t, "notemonthlyretry")
	if cw == nil {
		return
	}
	cw.clock.set(time.Date(2031, 5, 21, 12, 0, 0, 0, time.UTC))
	sink.fail(errors.New("mail server down"))
	first := cw.runMonthly(cw.calls)
	require.NotNil(t, first, "a report never sent is due after the 20th")
	require.False(t, first.Sent)
	require.Equal(t, "send_failed", first.Reason)
	// The fire after it, inside the claim's thirty minutes, leaves the claim alone.
	cw.clock.Advance(10 * time.Minute)
	held := cw.runMonthly(cw.calls)
	require.NotNil(t, held)
	require.Equal(t, "claimed", held.Reason)
	require.Empty(t, sink.kinds())
	// A later fire, with the mail back, makes it up.
	sink.fail(nil)
	cw.clock.Advance(25 * time.Minute)
	second := cw.runMonthly(cw.calls)
	require.NotNil(t, second)
	require.True(t, second.Sent, "%+v", second)
	require.Equal(t, []string{noticeMonthlyKind}, sink.kinds())
	// And it is not sent again that month, whichever fire comes.
	for range 5 {
		cw.clock.Advance(30 * time.Minute)
		require.Nil(t, cw.runMonthly(cw.calls), "sent twice in one month")
	}
	cw.clock.set(time.Date(2031, 6, 20, 14, 59, 0, 0, time.UTC))
	require.Nil(t, cw.runMonthly(cw.calls), "June's report is not due before 15:00 on the 20th")
	cw.clock.set(time.Date(2031, 6, 20, 15, 1, 0, 0, time.UTC))
	june := cw.runMonthly(cw.calls)
	require.NotNil(t, june)
	require.True(t, june.Sent)
	cw.clock.Advance(30 * time.Minute)
	require.Nil(t, cw.runMonthly(cw.calls))
	require.Equal(t, []string{noticeMonthlyKind, noticeMonthlyKind}, sink.kinds())
}

// TestAHotNoticeIsToldAgainWhenAnotherDayCrosses (M1).
func TestAHotNoticeIsToldAgainWhenAnotherDayCrosses(t *testing.T) {
	cw, _ := noticeWorld(t, "notehotday")
	if cw == nil {
		return
	}
	cw.fill(cw.farBase(), 60, worldSeats*80/100, 0)
	require.Equal(t, []string{"hot:seats"}, sentKinds(cw.runPass(cw.calls)))
	cw.clock.Advance(time.Hour)
	require.Empty(t, sentKinds(cw.runPass(cw.calls)), "the same day at the same level was told twice")
	// Another day becomes the busiest, still in the 80s: the design says it is told again.
	cw.fill(cw.farBase().Add(48*time.Hour), 60, worldSeats*84/100, 0)
	cw.clock.Advance(time.Hour)
	require.Equal(t, []string{"hot:seats"}, sentKinds(cw.runPass(cw.calls)))
	cw.clock.Advance(time.Hour)
	require.Empty(t, sentKinds(cw.runPass(cw.calls)))
}

// TestTranscriptionUnavailableWhenWorkersCarryLessThanTheTalkLoad (M2).
func TestTranscriptionUnavailableWhenWorkersCarryLessThanTheTalkLoad(t *testing.T) {
	cw, sink := noticeWorld(t, "notesmall")
	if cw == nil {
		return
	}
	ctx := context.Background()
	require.Greater(t, cw.svc.talkLoad, 200)
	now := cw.clock.Now()
	require.NoError(t, cw.calls.store.putWorkerReport(ctx, workerReport{ManagerID: "small-" + cw.suffix, Capacity: cw.svc.talkLoad, At: now}))
	require.NotContains(t, sentKinds(cw.runPass(cw.calls)), "transcription_unavailable", "a worker that carries the whole talk load")
	require.NoError(t, cw.calls.store.putWorkerReport(ctx, workerReport{ManagerID: "small-" + cw.suffix, Capacity: 200, At: now}))
	require.Contains(t, sentKinds(cw.runPass(cw.calls)), "transcription_unavailable")
	require.Contains(t, noticeBody(sink, "transcription_unavailable"), "less than the")
}

// TestTheNoticeNamesTheNearTermWindowItUsed (M5).
func TestTheNoticeNamesTheNearTermWindowItUsed(t *testing.T) {
	cw, sink := noticeWorld(t, "notenear")
	if cw == nil {
		return
	}
	cw.fill(cw.farBase(), 60, worldSeats*12/10, 0)
	cw.runPass(cw.calls)
	days := int(callrules.DefaultPolicy().CapacityNearTerm / (24 * time.Hour))
	require.Contains(t, noticeBody(sink, "over:seats"), "Within the next "+strconv.Itoa(days)+" days (bookings must fit)")
}

// TestDiscordTextIsCutAtARuneBoundary (M7).
func TestDiscordTextIsCutAtARuneBoundary(t *testing.T) {
	text := strings.Repeat("a", discordContentLimit-1) + "é" + "tail"
	cut := cutAtRune(text, discordContentLimit)
	require.True(t, utf8.ValidString(cut), "a rune was split")
	require.Equal(t, strings.Repeat("a", discordContentLimit-1), cut, "the rune that straddles the limit is dropped whole")
	require.Equal(t, "short", cutAtRune("short", discordContentLimit))
	three := strings.Repeat("a", discordContentLimit-2) + "€"
	require.True(t, utf8.ValidString(cutAtRune(three, discordContentLimit)))
}

// ---------------------------------------------------------------------------
// the side-table trims (I2)
// ---------------------------------------------------------------------------

func TestDeleteCapacityEventsBeforeTrimsInBatches(t *testing.T) {
	s, _ := ledgerStore(t)
	if s == nil {
		return
	}
	ctx := context.Background()
	db, err := s.ledger()
	require.NoError(t, err)
	old := time.Date(2001, 3, 1, 0, 0, 0, 0, time.UTC)
	_, err = db.ExecContext(ctx, `DELETE FROM calls_capacity_events WHERE at < ?`, old.AddDate(1, 0, 0))
	require.NoError(t, err)
	for i := 0; i < 5; i++ {
		require.NoError(t, s.recordCapacityEvent(ctx, "overrun", "seats", "site", old.Add(time.Duration(i)*time.Hour)))
	}
	keep := old.Add(48 * time.Hour)
	require.NoError(t, s.recordCapacityEvent(ctx, "overrun", "seats", "site", keep))
	cut := old.Add(4*time.Hour + 30*time.Minute)
	n, err := s.deleteCapacityEventsBefore(ctx, cut, 2)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	n, err = s.deleteCapacityEventsBefore(ctx, cut, 2)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	n, err = s.deleteCapacityEventsBefore(ctx, cut, 2)
	require.NoError(t, err)
	require.Equal(t, 1, n, "the last old one")
	n, err = s.deleteCapacityEventsBefore(ctx, cut, 2)
	require.NoError(t, err)
	require.Equal(t, 0, n)
	counts, err := s.capacityEventCounts(ctx, old.Add(-time.Hour))
	require.NoError(t, err)
	require.Equal(t, 1, counts["overrun:seats"], "the event after the cut stays")
	_, err = db.ExecContext(ctx, `DELETE FROM calls_capacity_events WHERE at < ?`, old.AddDate(1, 0, 0))
	require.NoError(t, err)
}

func TestDeleteRoomLeasesExpiredBeforeTrimsInBatches(t *testing.T) {
	s, _ := ledgerStore(t)
	if s == nil {
		return
	}
	ctx := context.Background()
	db, err := s.ledger()
	require.NoError(t, err)
	old := time.Date(2001, 3, 1, 0, 0, 0, 0, time.UTC)
	_, err = db.ExecContext(ctx, `DELETE FROM calls_processing_room_leases WHERE expires_at < ?`, old.AddDate(1, 0, 0))
	require.NoError(t, err)
	for i := 0; i < 5; i++ {
		require.NoError(t, s.putRoomLease(ctx, "trim-room-"+strconv.Itoa(i), "mgr", 100, old.Add(time.Duration(i)*time.Hour)))
	}
	require.NoError(t, s.putRoomLease(ctx, "trim-room-live", "mgr", 100, old.Add(48*time.Hour)))
	cut := old.Add(4*time.Hour + 30*time.Minute)
	for _, want := range []int{2, 2, 1, 0} {
		n, err := s.deleteRoomLeasesExpiredBefore(ctx, cut, 2)
		require.NoError(t, err)
		require.Equal(t, want, n)
	}
	live, err := s.liveLeasedRooms(ctx, old.Add(47*time.Hour))
	require.NoError(t, err)
	require.True(t, live["trim-room-live"], "a lease that expires after the cut stays")
	require.NoError(t, s.deleteRoomLease(ctx, "trim-room-live"))
}

func TestDeleteWorkersNotReportedSinceTrimsInBatches(t *testing.T) {
	s, _ := ledgerStore(t)
	if s == nil {
		return
	}
	ctx := context.Background()
	db, err := s.ledger()
	require.NoError(t, err)
	old := time.Date(2001, 3, 1, 0, 0, 0, 0, time.UTC)
	_, err = db.ExecContext(ctx, `DELETE FROM calls_processing_workers WHERE at < ?`, old.AddDate(1, 0, 0))
	require.NoError(t, err)
	for i := 0; i < 5; i++ {
		require.NoError(t, s.putWorkerReport(ctx, workerReport{ManagerID: "trim-mgr-" + strconv.Itoa(i), At: old.Add(time.Duration(i) * time.Hour)}))
	}
	require.NoError(t, s.putWorkerReport(ctx, workerReport{ManagerID: "trim-mgr-recent", At: old.Add(48 * time.Hour)}))
	cut := old.Add(4*time.Hour + 30*time.Minute)
	for _, want := range []int{2, 2, 1, 0} {
		n, err := s.deleteWorkersNotReportedSince(ctx, cut, 2)
		require.NoError(t, err)
		require.Equal(t, want, n)
	}
	reports, err := s.workerReports(ctx, old.Add(-time.Hour))
	require.NoError(t, err)
	require.Len(t, reports, 1)
	require.Equal(t, "trim-mgr-recent", reports[0].ManagerID)
	_, err = db.ExecContext(ctx, `DELETE FROM calls_processing_workers WHERE at < ?`, old.AddDate(1, 0, 0))
	require.NoError(t, err)
}

// TestTheRepairPassTrimsTheSideTablesByTheirRetention (I2): through the real repair pass.
func TestTheRepairPassTrimsTheSideTablesByTheirRetention(t *testing.T) {
	cw := newLedgerWorld(t, "trimrepair", worldSeats)
	if cw == nil {
		return
	}
	clearNotices(t, cw)
	ctx := context.Background()
	now := cw.clock.Now()
	store := cw.calls.store
	require.NoError(t, store.putRoomLease(ctx, "gone-"+cw.suffix, "m", 1, now.Add(-25*time.Hour)))
	require.NoError(t, store.putRoomLease(ctx, "recent-"+cw.suffix, "m", 1, now.Add(-time.Hour)))
	require.NoError(t, store.recordCapacityEvent(ctx, "overrun", "seats", cw.site, now.Add(-36*24*time.Hour)))
	require.NoError(t, store.recordCapacityEvent(ctx, "overrun", "seats", cw.site, now.Add(-34*24*time.Hour)))
	require.NoError(t, store.putWorkerReport(ctx, workerReport{ManagerID: "gone-" + cw.suffix, At: now.Add(-8 * 24 * time.Hour)}))
	require.NoError(t, store.putWorkerReport(ctx, workerReport{ManagerID: "kept-" + cw.suffix, At: now.Add(-6 * 24 * time.Hour)}))

	_, _, _, err := cw.svc.repairHolds(ctx, now)
	require.NoError(t, err)

	var leases, events, workers int
	require.NoError(t, cw.db.QueryRowContext(ctx, `SELECT count(*) FROM calls_processing_room_leases`).Scan(&leases))
	require.NoError(t, cw.db.QueryRowContext(ctx, `SELECT count(*) FROM calls_capacity_events`).Scan(&events))
	require.NoError(t, cw.db.QueryRowContext(ctx, `SELECT count(*) FROM calls_processing_workers`).Scan(&workers))
	require.Equal(t, 1, leases, "only the lease that expired a day ago went")
	require.Equal(t, 1, events, "only the event past the 35 days went")
	require.Equal(t, 1, workers, "only the manager silent for a week went")
}

// TestATranscriptionRefusalIsRecordedOncePerRoomAndManagerAMinute (I2).
func TestATranscriptionRefusalIsRecordedOncePerRoomAndManagerAMinute(t *testing.T) {
	s := &Service{repair: &repairState{}}
	now := time.Date(2031, 1, 1, 0, 0, 0, 0, time.UTC)
	require.True(t, s.transcriptionRefusedDue("room", "mgr", now))
	require.False(t, s.transcriptionRefusedDue("room", "mgr", now.Add(59*time.Second)))
	require.True(t, s.transcriptionRefusedDue("other", "mgr", now.Add(time.Second)), "another room is its own")
	require.True(t, s.transcriptionRefusedDue("room", "mgr2", now.Add(time.Second)), "another manager is its own")
	require.True(t, s.transcriptionRefusedDue("room", "mgr", now.Add(time.Minute)))
}
