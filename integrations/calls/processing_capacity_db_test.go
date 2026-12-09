package calls

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
	callrules "github.com/znasllc-io/memql/component/calls"
)

// Transcription by talk load (processing_capacity.go, capacity Task E9).

// report is a manager's lease-call report: talkers declared, nothing waiting.
func reportOf(manager string, talkers int, lag time.Duration) *managerReport {
	return &managerReport{ManagerID: manager, CapacityTalkers: talkers, OldestLag: lag}
}

// leaseFor leases the room to a manager under the shared operator identity.
func leaseFor(cw *callWorld, svc *Service, room, leaseID string, r *managerReport) (processingBundle, error) {
	return svc.processingLeaseFor(context.Background(), cw.ref, room, "operator", leaseID, false, 100, r)
}

// TestLeaseRefusedPastTheManagersTalkLoad: a new lease is granted only while the load the
// manager already leases (other rooms) plus the room's, 106 hundredths for a six-seat
// transcribed call, stays within the talkers it declared; a refusal writes nothing, and a
// lease it already holds is renewed whatever the load has grown to.
func TestLeaseRefusedPastTheManagersTalkLoad(t *testing.T) {
	cw, _, _, start, _ := transcribedProcessingFixture(t, 30)
	if cw == nil {
		return
	}
	ctx, room := context.Background(), start.Call.ID
	s := cw.svc.store

	// One talker declared: the call's 106 hundredths do not fit even alone.
	_, err := leaseFor(cw, cw.svc, room, "", reportOf("m1", 1, 0))
	require.Equal(t, "processing_manager_capacity", callrules.ReasonOf(err))
	j, err := s.processing(ctx, cw.owner, "", room)
	require.NoError(t, err)
	require.True(t, j == nil || j.Lease.ID == "", "a refused lease writes no lease")

	// Another room already holds 100 of the manager's two talkers: 100 + 106 > 200.
	require.NoError(t, s.putRoomLease(ctx, "other-room", "m1", 100, cw.clock.Now().Add(time.Minute)))
	t.Cleanup(func() { _ = s.deleteRoomLease(ctx, "other-room"); _ = s.deleteRoomLease(ctx, room) })
	_, err = leaseFor(cw, cw.svc, room, "", reportOf("m1", 2, 0))
	require.Equal(t, "processing_manager_capacity", callrules.ReasonOf(err))

	// Three talkers fit; the lease records its load and the manager's report says so.
	b, err := leaseFor(cw, cw.svc, room, "", reportOf("m1", 3, 0))
	require.NoError(t, err)
	require.NotEmpty(t, b.LeaseID)
	require.True(t, carriesSpeech(toTracks(b)))
	leased, err := s.leasedLoadOf(ctx, "m1", "", cw.clock.Now())
	require.NoError(t, err)
	require.Equal(t, 206, leased)
	reports, err := s.workerReports(ctx, cw.clock.Now().Add(-time.Hour))
	require.NoError(t, err)
	var got *workerReport
	for n := range reports {
		if reports[n].ManagerID == "m1" {
			got = &reports[n]
		}
	}
	require.NotNil(t, got)
	require.Equal(t, 300, got.Capacity)
	require.Equal(t, 206, got.Leased)
	require.Empty(t, got.CredentialID, "the cluster owner path names no credential; a worker lease fills it (worker_credential_db_test.go)")

	// A renewal is never refused for load, even when the manager now declares less than it
	// carries: ending a lease would cut speech mid-call.
	renewed, err := leaseFor(cw, cw.svc, room, b.LeaseID, reportOf("m1", 1, 0))
	require.NoError(t, err)
	require.Equal(t, b.LeaseID, renewed.LeaseID)
}

func toTracks(b processingBundle) []processingTrack { return b.Tracks }

// TestLeaseRefusedWhileTheManagerLagsPastTheBound: a manager whose oldest waiting speech is
// three minutes old or more is given no new room; a renewal is still answered.
func TestLeaseRefusedWhileTheManagerLagsPastTheBound(t *testing.T) {
	cw, _, _, start, _ := transcribedProcessingFixture(t, 30)
	if cw == nil {
		return
	}
	room := start.Call.ID
	t.Cleanup(func() { _ = cw.svc.store.deleteRoomLease(context.Background(), room) })
	_, err := leaseFor(cw, cw.svc, room, "", reportOf("m1", 8, 3*time.Minute))
	require.Equal(t, "processing_manager_behind", callrules.ReasonOf(err))
	b, err := leaseFor(cw, cw.svc, room, "", reportOf("m1", 8, 3*time.Minute-time.Millisecond))
	require.NoError(t, err)
	_, err = leaseFor(cw, cw.svc, room, b.LeaseID, reportOf("m1", 8, 10*time.Minute))
	require.NoError(t, err, "a lease the manager holds is renewed whatever its lag")
	counts, err := cw.svc.store.capacityEventCounts(context.Background(), cw.clock.Now().Add(-time.Hour))
	require.NoError(t, err)
	require.GreaterOrEqual(t, counts["transcription_refused:lag"], 1)
}

// TestAdmissionLeaseOnAnotherManagersRoomIsBusy: two managers share the operator's
// identity; a room one holds is processing_lease_busy to the other, whether it asks for a
// new lease or names the live one, and the holder renews it.
func TestAdmissionLeaseOnAnotherManagersRoomIsBusy(t *testing.T) {
	cw, _, _, start, _ := transcribedProcessingFixture(t, 30)
	if cw == nil {
		return
	}
	room := start.Call.ID
	t.Cleanup(func() { _ = cw.svc.store.deleteRoomLease(context.Background(), room) })
	b, err := leaseFor(cw, cw.svc, room, "", reportOf("m1", 8, 0))
	require.NoError(t, err)
	_, err = leaseFor(cw, cw.svc, room, "", reportOf("m2", 8, 0))
	require.Equal(t, "processing_lease_busy", callrules.ReasonOf(err))
	_, err = leaseFor(cw, cw.svc, room, b.LeaseID, reportOf("m2", 8, 0))
	require.Equal(t, "processing_lease_busy", callrules.ReasonOf(err), "naming the lease id does not make it m2's")
	_, err = cw.svc.processingLeaseFor(context.Background(), cw.ref, room, "operator", b.LeaseID, true, 100, reportOf("m2", 8, 0))
	require.Equal(t, "processing_lease_busy", callrules.ReasonOf(err), "nor does a reset")
	renewed, err := leaseFor(cw, cw.svc, room, b.LeaseID, reportOf("m1", 8, 0))
	require.NoError(t, err)
	require.Equal(t, b.LeaseID, renewed.LeaseID)

	// THE HOP: another replica, with none of this one's state, reaches the same answers.
	replica := processingReplica(t, cw)
	_, err = leaseFor(cw, replica, room, "", reportOf("m2", 8, 0))
	require.Equal(t, "processing_lease_busy", callrules.ReasonOf(err))
	_, err = leaseFor(cw, replica, room, b.LeaseID, reportOf("m1", 8, 0))
	require.NoError(t, err)
}

// TestAnotherReplicaSeesTheManagersLoad: the load a manager's leases carry lives in the
// database, so a lease granted on one replica counts against the manager on the other.
func TestAnotherReplicaSeesTheManagersLoad(t *testing.T) {
	cw, _, _, start, _ := transcribedProcessingFixture(t, 30)
	if cw == nil {
		return
	}
	ctx, room := context.Background(), start.Call.ID
	replica := processingReplica(t, cw)
	t.Cleanup(func() {
		_ = cw.svc.store.deleteRoomLease(ctx, room)
		_ = cw.svc.store.deleteRoomLease(ctx, "elsewhere")
	})
	b, err := leaseFor(cw, cw.svc, room, "", reportOf("m1", 3, 0))
	require.NoError(t, err)
	require.NotEmpty(t, b.LeaseID)
	leased, err := replica.store.leasedLoadOf(ctx, "m1", "elsewhere", cw.clock.Now())
	require.NoError(t, err)
	require.Equal(t, 106, leased, "the other replica reads the first one's grant")
}

// TestRoomsInsideTheirReservationLeaseFirst: discovery orders rooms inside their reservation
// (a hold that is not an overrun) before every other room, by id inside a rank, and an
// overrun hold moves the room back.
func TestRoomsInsideTheirReservationLeaseFirst(t *testing.T) {
	got, next := pageRankedRooms([]rankedRoom{{1, "a"}, {0, "z"}, {1, "b"}, {0, "m"}}, false, 0, "", 100)
	require.Equal(t, []rankedRoom{{0, "m"}, {0, "z"}, {1, "a"}, {1, "b"}}, got)
	require.Empty(t, next)

	cw, _, _, start, _ := transcribedProcessingFixture(t, 30)
	if cw == nil {
		return
	}
	ctx, room := context.Background(), start.Call.ID
	operator := actorContext(cw.owner, auth.RoleOwner)
	hold, err := cw.svc.store.holdByID(ctx, roomHoldID(room))
	require.NoError(t, err)
	require.NotNil(t, hold, "an admitted start holds its reservation")
	require.False(t, hold.Overrun)
	rooms, err := cw.calls.handleProcessingRooms(operator, map[string]any{"siteId": cw.site}, 0)
	require.NoError(t, err)
	require.Contains(t, string(rooms[0].Payload), room)
	hold.Overrun = true
	require.NoError(t, cw.svc.store.putHold(ctx, *hold))
	rooms, err = cw.calls.handleProcessingRooms(operator, map[string]any{"siteId": cw.site}, 0)
	require.NoError(t, err)
	require.Contains(t, string(rooms[0].Payload), room, "an overrun room is still discovered, after the reserved ones")
}

// TestProcessingRoomsPagesPastOneHundred: discovery answers 100 rooms and a cursor to the
// next page, in one total order, until a page with no cursor; nothing repeats or is lost.
func TestProcessingRoomsPagesPastOneHundred(t *testing.T) {
	var all []rankedRoom
	for n := 0; n < 250; n++ {
		all = append(all, rankedRoom{rank: n % 2, id: fmt.Sprintf("room-%03d", n)})
	}
	seen, cursor, pages := map[string]bool{}, "", 0
	lastRank, lastID := 0, ""
	for {
		paged, rank, id := cursor != "", 0, ""
		if paged {
			var ok bool
			rank, id, ok = decodeRoomsCursor(cursor)
			require.True(t, ok)
		}
		page, next := pageRankedRooms(all, paged, rank, id, 100)
		pages++
		for _, r := range page {
			require.False(t, seen[r.id], "a room appears on one page only")
			seen[r.id] = true
			require.True(t, r.rank > lastRank || r.rank == lastRank && r.id > lastID, "the order never goes backwards")
			lastRank, lastID = r.rank, r.id
		}
		if next == "" {
			require.Less(t, len(page), 101)
			break
		}
		require.Len(t, page, 100)
		cursor = next
	}
	require.Equal(t, 3, pages)
	require.Len(t, seen, 250)
	_, _, ok := decodeRoomsCursor("not a cursor!")
	require.False(t, ok)

	// The builtin: the answer says its limit, and a cursor it did not make is refused.
	cw, _, _, start, _ := transcribedProcessingFixture(t, 30)
	if cw == nil {
		return
	}
	operator := actorContext(cw.owner, auth.RoleOwner)
	rows, err := cw.calls.handleProcessingRooms(operator, map[string]any{"siteId": cw.site}, 0)
	require.NoError(t, err)
	var answer map[string]any
	require.NoError(t, json.Unmarshal(rows[0].Payload, &answer))
	require.EqualValues(t, 100, answer["limit"])
	require.NotContains(t, answer, "cursor", "the last page carries no cursor")
	require.Contains(t, fmt.Sprint(answer["rooms"]), start.Call.ID)
	_, err = cw.calls.handleProcessingRooms(operator, map[string]any{"siteId": cw.site, "cursor": "%%%"}, 0)
	require.ErrorIs(t, err, callrules.ErrInvalid)
}

// TestDroppedRangeBecomesATranscriptGap: a catch_up_dropped incomplete event names a range of
// the speaker's own track clock; the engine notes it as a paused gap of that wall-clock
// length, counts the manager as behind and records a transcription_behind event. The two
// sample fields are accepted on incomplete with that reason only.
func TestDroppedRangeBecomesATranscriptGap(t *testing.T) {
	cw, _, _, start, _ := transcribedProcessingFixture(t, 30)
	if cw == nil {
		return
	}
	ctx, room := context.Background(), start.Call.ID
	t.Cleanup(func() {
		_ = cw.svc.store.deleteRoomLease(ctx, room)
		_, _ = cw.svc.store.ledgerDB().Exec(`DELETE FROM calls_capacity_events WHERE kind = ?`, eventTranscriptionBehind)
		_, _ = cw.svc.store.ledgerDB().Exec(`DELETE FROM calls_processing_workers WHERE manager_id = 'm1'`)
	})
	b, err := leaseFor(cw, cw.svc, room, "", reportOf("m1", 8, 0))
	require.NoError(t, err)
	track := b.Tracks[0]
	dropped := processingEvent{Kind: "incomplete", Reason: droppedReason, RoomID: b.RoomID, ParticipantID: track.ParticipantID, MediaIdentity: track.MediaIdentity, TrackID: track.TrackID, DisplayName: track.DisplayName, Epoch: track.Epoch, ConsentRevision: track.ConsentRevision, Source: track.Source, StartSample: 16000 * 10, EndSample: 16000 * 40}
	raw, err := json.Marshal(dropped)
	require.NoError(t, err)
	decoded, err := decodeProcessingEvent(raw)
	require.NoError(t, err)
	require.True(t, decoded.droppedRange())

	cw.clock.Advance(10 * time.Second)
	out, err := publishUnder(cw.svc, cw, b, dropped)
	requirePublished(t, out, err, "a dropped range is accepted under the lease")
	st := mustTranscriptState(t, cw, room)
	require.Len(t, st.Gaps, 1)
	require.Equal(t, "paused", st.Gaps[0].Kind)
	from, ok1 := transcriptParse(st.Gaps[0].From)
	to, ok2 := transcriptParse(st.Gaps[0].To)
	require.True(t, ok1 && ok2)
	require.Equal(t, 30*time.Second, to.Sub(from), "the gap is as long as the range")
	counts, err := cw.svc.store.capacityEventCounts(ctx, cw.clock.Now().Add(-time.Hour))
	require.NoError(t, err)
	require.Equal(t, 1, counts[eventTranscriptionBehind+":talk_load"])
	reports, err := cw.svc.store.workerReports(ctx, cw.clock.Now().Add(-time.Hour))
	require.NoError(t, err)
	var count int
	for _, r := range reports {
		if r.ManagerID == "m1" {
			count = r.Dropped
		}
	}
	require.Equal(t, 1, count)

	// A retry of the same range is a duplicate: counted and noted once.
	out, err = publishUnder(cw.svc, cw, b, dropped)
	require.NoError(t, err)
	require.Equal(t, "duplicate", out["status"])
	counts, _ = cw.svc.store.capacityEventCounts(ctx, cw.clock.Now().Add(-time.Hour))
	require.Equal(t, 1, counts[eventTranscriptionBehind+":talk_load"])

	// The wire shape: samples only with that reason, and a range with no length is refused.
	for name, body := range map[string]string{
		"samples with another reason": `{"kind":"incomplete","reason":"worker_paused","room_id":"r","participant_id":"p","media_identity":"m","track_id":"t","epoch":1,"consent_revision":"0","source":"microphone","start_sample":0,"end_sample":16000}`,
		"no length":                   `{"kind":"incomplete","reason":"catch_up_dropped","room_id":"r","participant_id":"p","media_identity":"m","track_id":"t","epoch":1,"consent_revision":"0","source":"microphone","start_sample":5,"end_sample":5}`,
		"no samples":                  `{"kind":"incomplete","reason":"catch_up_dropped","room_id":"r","participant_id":"p","media_identity":"m","track_id":"t","epoch":1,"consent_revision":"0","source":"microphone"}`,
	} {
		_, err := decodeProcessingEvent([]byte(body))
		require.ErrorIs(t, err, callrules.ErrInvalid, name)
	}
}

// TestLiveFalseTranscriptIsSavedAndNeverCaptioned: a transcript with live false is saved to
// the transcript and not pushed to the room (Ruling 12); absent or true is captioned as before.
func TestLiveFalseTranscriptIsSavedAndNeverCaptioned(t *testing.T) {
	cw, _, _, start, media := transcribedProcessingFixture(t, 30)
	if cw == nil {
		return
	}
	room := start.Call.ID
	t.Cleanup(func() { _ = cw.svc.store.deleteRoomLease(context.Background(), room) })
	b, err := leaseFor(cw, cw.svc, room, "", reportOf("m1", 8, 0))
	require.NoError(t, err)
	track := leasedTrack(t, b, b.Tracks[0].TrackID)
	late := spoken(b, track, 0, 16000)
	no := false
	late.Live = &no
	out, err := publishUnder(cw.svc, cw, b, late)
	requirePublished(t, out, err, "a late line is accepted")
	media.mu.Lock()
	require.Empty(t, media.packets, "nothing was pushed as a live caption")
	media.mu.Unlock()
	saved, err := cw.svc.store.transcriptSegments(context.Background(), cw.owner, "", []string{callrules.TranscriptSegmentID(room, 1)})
	require.NoError(t, err)
	require.Len(t, saved, 1, "the line is in the transcript")
	out, err = publishUnder(cw.svc, cw, b, spoken(b, track, 16000, 32000))
	requirePublished(t, out, err, "a live line")
	media.mu.Lock()
	require.Len(t, media.packets, 1)
	media.mu.Unlock()
}

// TestWorkerLeaseCarriesMicrophonesOnly: a transcribed call's lease carries its microphones
// and nothing visual, and only that speech counts toward the manager's talk load.
func TestWorkerLeaseCarriesMicrophonesOnly(t *testing.T) {
	cw, _, _, start, _ := transcribedProcessingFixture(t, 30)
	if cw == nil {
		return
	}
	room := start.Call.ID
	t.Cleanup(func() { _ = cw.svc.store.deleteRoomLease(context.Background(), room) })
	b, err := leaseFor(cw, cw.svc, room, "", reportOf("m1", 8, 0))
	require.NoError(t, err)
	require.NotEmpty(t, b.Tracks)
	for _, track := range b.Tracks {
		require.Equal(t, "microphone", track.Source)
		require.True(t, track.TranscriptionAllowed)
		require.False(t, track.SafetyAllowed)
	}
	leased, err := cw.svc.store.leasedLoadOf(context.Background(), "m1", "", cw.clock.Now())
	require.NoError(t, err)
	require.Equal(t, 106, leased)
}

// TestBehindWorkerClosesNewTranscribedStarts: while a worker reported dropped speech in the
// last two minutes capacityNow answers the talk load already committed, so a new transcribed
// start waits; capacityOn, which every booking is judged by, is unchanged, and the window
// ends two minutes after the last drop.
func TestBehindWorkerClosesNewTranscribedStarts(t *testing.T) {
	cw, k, _ := ledgerCommerceFixture(t, "behindworker", worldSeats)
	if cw == nil {
		return
	}
	ctx := context.Background()
	commerceVerified(t, cw, k)
	transcriptProcessing(t, cw, 1)
	cw.svc.talkLoad = 100000
	t.Cleanup(func() {
		_, _ = cw.svc.store.ledgerDB().Exec(`DELETE FROM calls_capacity_events WHERE kind = ?`, eventTranscriptionBehind)
	})
	cw.fill(cw.clock.Now().Add(-time.Minute), 60, 0, 300)
	configured, err := cw.svc.capacityOn(ctx, cw.site)
	require.NoError(t, err)
	require.Equal(t, 100000, configured.TalkLoad)
	now, err := cw.svc.capacityNow(ctx, cw.site)
	require.NoError(t, err)
	require.Equal(t, 100000, now.TalkLoad, "no drop reported: capacityNow is capacityOn")

	require.NoError(t, cw.svc.store.recordCapacityEvent(ctx, eventTranscriptionBehind, "talk_load", cw.site, cw.clock.Now()))
	t.Cleanup(func() {
		cw.svc.store.ledgerDB().Exec(`DELETE FROM calls_capacity_events WHERE kind = ?`, eventTranscriptionBehind)
	})
	now, err = cw.svc.capacityNow(ctx, cw.site)
	require.NoError(t, err)
	require.Equal(t, 300, now.TalkLoad, "talk-load capacity equals the load already leased")
	require.Equal(t, configured.Seats, now.Seats)
	still, err := cw.svc.capacityOn(ctx, cw.site)
	require.NoError(t, err)
	require.Equal(t, 100000, still.TalkLoad, "bookings are judged by capacityOn and are unaffected")

	quote := commerceDo(t, cw, k, callrules.AccountRequest{Action: "quote_call", ParticipantLimit: 6, DurationMinutes: 30, Insights: true, Transcription: true})
	started, err := cw.svc.Start(ctx, *k.result.Session, callrules.StartBody{QuoteID: quote.Quote.QuoteID, IdempotencyKey: "behind-worker-start-0001", Name: "Host", Confirm: agreed})
	require.NoError(t, err)
	requireCapacityWait(t, started.Join, "talk_load", 1)

	cw.clock.Advance(processingBehindWindow + time.Second)
	reopened, err := cw.svc.capacityNow(ctx, cw.site)
	require.NoError(t, err)
	require.Equal(t, 100000, reopened.TalkLoad, "two minutes after the last drop the start is open again")
}

// TestAPrivateCallCarriesNoTalkLoad (Ruling 23): a private call is never processed and
// holds no talk load, whatever its configuration says.
func TestAPrivateCallCarriesNoTalkLoad(t *testing.T) {
	c := callrules.CallConfiguration{ParticipantLimit: 4, DurationMinutes: 30, Insights: true, Transcription: true, RateVersion: callrules.GuidanceRateVersion}
	raw, err := json.Marshal(c)
	require.NoError(t, err)
	policy := callrules.DefaultPolicy()
	var open roomRow
	open.UsageConfig = string(raw)
	sh, err := shapeOfRoom(open, policy)
	require.NoError(t, err)
	require.Equal(t, 104, sh.load.TalkLoad)
	private := open
	private.PrivateRoomID = "saved-room"
	sh, err = shapeOfRoom(private, policy)
	require.NoError(t, err)
	require.Zero(t, sh.load.TalkLoad)
	require.Zero(t, shapeOf(roomOpening{configuration: &c, privateRoomID: "saved-room"}, policy, roomFunding{}).load.TalkLoad)
	require.Equal(t, 104, shapeOf(roomOpening{configuration: &c}, policy, roomFunding{}).load.TalkLoad)
	require.Zero(t, roomTalkLoad(private, policy, nil))
	policy.ProcessingEnabled = true
	require.False(t, processingRoomEligible(private, policy, time.Now()), "a private call is never leased to the worker")
}

// TestManagerReportIsWholeOrAbsent: the four lease arguments come together or not at all.
func TestManagerReportIsWholeOrAbsent(t *testing.T) {
	r, err := parseManagerReport(map[string]any{})
	require.NoError(t, err)
	require.Nil(t, r)
	r, err = parseManagerReport(map[string]any{"managerId": "m-1", "capacityTalkers": float64(8), "backlogSeconds": 1.5, "oldestLagMs": float64(2500)})
	require.NoError(t, err)
	require.Equal(t, &managerReport{ManagerID: "m-1", CapacityTalkers: 8, BacklogSeconds: 2, OldestLag: 2500 * time.Millisecond}, r)
	for name, args := range map[string]map[string]any{
		"half a report":  {"managerId": "m-1", "capacityTalkers": 8},
		"no talkers":     {"managerId": "m-1", "capacityTalkers": 0, "backlogSeconds": 0, "oldestLagMs": 0},
		"bad manager id": {"managerId": "m 1", "capacityTalkers": 1, "backlogSeconds": 0, "oldestLagMs": 0},
		"negative lag":   {"managerId": "m-1", "capacityTalkers": 1, "backlogSeconds": 0, "oldestLagMs": -1},
	} {
		_, err := parseManagerReport(args)
		require.ErrorIs(t, err, callrules.ErrInvalid, name)
	}
}
