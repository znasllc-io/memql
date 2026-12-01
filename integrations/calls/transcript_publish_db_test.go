package calls

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
)

// transcript_publish_db_test.go -- Task E5 of the call transcripts build (design record
// 2026-11-29-transcripts.md, sections 1, 3, 5 and 10): a transcript publish in a transcribed
// call saves its segment once, inside the publish room gate and before the broadcast, under
// a receive sequence kept on the room's processing rate row; nothing is saved outside the
// speech rules or past the call's bounds; a host stops transcription for everyone, which cuts
// the worker's media at once; a worker outage while someone could be transcribed is noted as
// a pause; and every seat's session says whether its call is transcribed and which history
// entry holds the transcript. Every decision reads rows fresh under the room gate, so a second
// Service with none of the first one's state (processingReplica) decides the same.
//
// Postgres-gated like the rest of the package: MEMQL_REQUIRE_DB=1 turns a skip into a
// failure.

// segmentAt is the saved segment with the given receive sequence, or nil when none is saved.
func segmentAt(t *testing.T, cw *callWorld, room string, sequence int64) *transcriptSegment {
	t.Helper()
	rows, err := cw.svc.store.transcriptSegments(context.Background(), cw.owner, "", []string{callrules.TranscriptSegmentID(room, sequence)})
	require.NoError(t, err)
	if len(rows) == 0 {
		return nil
	}
	return &rows[0]
}

// savedSegmentVersions counts every stored version of every segment of a room.
func savedSegmentVersions(t *testing.T, cw *callWorld, room string) int {
	t.Helper()
	count, _ := processingStoredBytes(t, cw, transcriptSegmentConcept, room)
	return count
}

// rateOf is the room's processing rate row, read fresh: where the transcript's receive
// sequence, its saved bytes and the moment it reached a bound are kept.
func rateOf(t *testing.T, cw *callWorld, room string) processingRateState {
	t.Helper()
	r, err := cw.svc.store.processingRate(context.Background(), cw.owner, "", cw.site, room)
	require.NoError(t, err)
	require.NotNil(t, r, "the room has no processing rate row")
	return *r
}

// gapsOf is the transcript's noted gaps, read fresh.
func gapsOf(t *testing.T, cw *callWorld, room string) []callrules.TranscriptGap {
	t.Helper()
	st := mustTranscriptState(t, cw, room)
	require.NotNil(t, st)
	return st.Gaps
}

// requireStamp asserts that an RFC 3339 gap time names the given instant.
func requireStamp(t *testing.T, want time.Time, got string, why string) {
	t.Helper()
	at, err := time.Parse(time.RFC3339Nano, got)
	require.NoError(t, err, why)
	require.True(t, want.Equal(at), "%s: want %s, got %s", why, want.UTC().Format(time.RFC3339Nano), got)
}

// discovered reports whether the worker's room discovery lists the room.
func discovered(t *testing.T, cw *callWorld, room string) bool {
	t.Helper()
	rooms, err := cw.calls.handleProcessingRooms(actorContext(cw.owner, auth.RoleOwner), map[string]any{"siteId": cw.site}, 0)
	require.NoError(t, err)
	return strings.Contains(string(rooms[0].Payload), room)
}

// transcriptWorker stands in for the media worker's renewal loop (tools/media-worker
// bridge.py in the Callkey repository): it renews the lease it holds while that lease
// lives, asks for a room it holds no lease for only when room discovery lists it, and keeps
// what it holds when the engine refuses (the no-track answer is a refusal).
type transcriptWorker struct {
	t    *testing.T
	cw   *callWorld
	svc  *Service
	room string
	held processingBundle
}

func (w *transcriptWorker) poll() {
	w.t.Helper()
	leaseID := ""
	if w.held.LeaseID != "" && w.cw.clock.Now().Before(time.Unix(w.held.ExpiresAt, 0)) {
		leaseID = w.held.LeaseID
	}
	if leaseID == "" && !discovered(w.t, w.cw, w.room) {
		return
	}
	b, err := w.svc.processingLease(context.Background(), w.cw.ref, w.room, "operator", leaseID, false, 100)
	if err != nil {
		require.ErrorContains(w.t, err, "processing_no_consent")
		return
	}
	requireEpochsWithinRevision(w.t, b)
	w.held = b
}

// run lets the worker poll every ten seconds, as it renews, for d.
func (w *transcriptWorker) run(d time.Duration) {
	w.t.Helper()
	for step := time.Duration(0); step < d; step += 10 * time.Second {
		w.cw.clock.Advance(10 * time.Second)
		w.poll()
	}
}

// TestPublishedSegmentIsSavedOnce: design sections 5 and 10. A transcript publish saves one
// segment row, attributed to the seat's server-stamped name and Callkey, at the receive time,
// under the room's receive sequence; the same publish again, on either replica, is a
// duplicate that saves nothing new; a publish whose receipt landed but whose segment row did
// not is repaired by its duplicate, at the time it was first received.
func TestPublishedSegmentIsSavedOnce(t *testing.T) {
	cw, _, host, start, media := transcribedProcessingFixture(t, 30)
	if cw == nil {
		return
	}
	ctx := context.Background()
	room := start.Call.ID
	replica := processingReplica(t, cw)
	hostID := admissionOf(t, cw, host)
	cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")))
	b := captureLease(t, cw.svc, cw, room, "")
	mic := leasedTrack(t, b, "TR_host_mic")
	said := spoken(b, mic, 0, 16000)
	said.DisplayName = "forged worker name"
	receivedAt := cw.clock.Now()
	out, err := publishUnder(cw.svc, cw, b, said)
	requirePublished(t, out, err, "an open transcript's speech is published")

	g := segmentAt(t, cw, room, 1)
	require.NotNil(t, g, "the published segment is saved as sequence 1")
	require.Equal(t, "Host", g.SpeakerName, "the seat's server-stamped name, never the worker's")
	require.Equal(t, memql.BareShortId(host.KeyID), g.SpeakerKeyID)
	require.Equal(t, mic.ParticipantID, g.SpeakerSeatID)
	require.Equal(t, string(callrules.KindPerson), g.SpeakerKind)
	require.True(t, receivedAt.Equal(g.ReceivedAt), "saved at the receive time")
	require.EqualValues(t, 1, g.Sequence)
	require.Equal(t, said.Text, g.Text)
	require.Equal(t, mic.TrackID, g.TrackID)
	require.Equal(t, said.SegmentID, g.SegmentID)
	require.Equal(t, mic.Epoch, g.Epoch)
	require.EqualValues(t, 0, g.StartSample)
	require.EqualValues(t, 16000, g.EndSample)
	require.Equal(t, "en", g.Language)
	rate := rateOf(t, cw, room)
	require.EqualValues(t, 1, rate.TranscriptSequence)
	require.EqualValues(t, len(said.Text), rate.TranscriptBytes)
	require.True(t, rate.TranscriptLimitAt.IsZero())

	for name, svc := range map[string]*Service{"replica A": cw.svc, "replica B": replica} {
		again, err := publishUnder(svc, cw, b, said)
		require.NoError(t, err, name)
		require.Equal(t, "duplicate", again["status"], "%s: the same publish again is a duplicate", name)
	}
	require.Equal(t, 1, savedSegmentVersions(t, cw, room), "a duplicate saves nothing new")
	require.EqualValues(t, 1, rateOf(t, cw, room).TranscriptSequence, "a duplicate takes no sequence")
	require.Len(t, media.packets, 1)

	// The receipt landed and the segment row did not (the save failed after it): the
	// worker's retry is a duplicate, and the duplicate saves the missing row under the
	// sequence its receipt recorded, at the time it was first received.
	_, err = cw.db.NewDelete().TableExpr(`"MemoryNodes"`).Where("concept = ? AND payload->>'roomId' = ?", transcriptSegmentConcept, roomConcept+":"+room).Exec(ctx)
	require.NoError(t, err)
	require.Nil(t, segmentAt(t, cw, room, 1))
	cw.clock.Advance(time.Second)
	again, err := publishUnder(replica, cw, b, said)
	require.NoError(t, err)
	require.Equal(t, "duplicate", again["status"])
	repaired := segmentAt(t, cw, room, 1)
	require.NotNil(t, repaired, "the duplicate repairs the missing segment")
	require.Equal(t, said.Text, repaired.Text)
	require.True(t, receivedAt.Equal(repaired.ReceivedAt), "repaired at its first receive time")
	require.Equal(t, 1, savedSegmentVersions(t, cw, room))
	require.EqualValues(t, 1, rateOf(t, cw, room).TranscriptSequence)
	require.Len(t, media.packets, 1, "a duplicate is never broadcast again")

	next := spoken(b, mic, 16000, 32000)
	out, err = publishUnder(replica, cw, b, next)
	requirePublished(t, out, err, "the next segment, on the other replica")
	require.NotNil(t, segmentAt(t, cw, room, 2), "the next segment takes the next sequence")
	require.EqualValues(t, 2, rateOf(t, cw, room).TranscriptSequence)
	require.EqualValues(t, len(said.Text)+len(next.Text), rateOf(t, cw, room).TranscriptBytes)
	require.Len(t, media.packets, 2)
}

// TestNothingIsSavedOutsideTheRules: design sections 3 and 5. No segment is saved in a call
// that is not transcribed, after a host stop, for a seat that recorded no agreement, or for a
// Callkey that removed its words or that the host removed; and past the call's segment bound
// the caption is still broadcast while nothing more is saved, and the transcript notes one
// "limit" gap.
func TestNothingIsSavedOutsideTheRules(t *testing.T) {
	t.Run("untranscribed", func(t *testing.T) {
		cw, _, host, start, media := processingFixture(t, true)
		if cw == nil {
			return
		}
		room := start.Call.ID
		hostID := admissionOf(t, cw, host)
		consentProcessing(t, cw, host, true, false)
		cw.media.setPresent(room, person(hostID, microphone("TR_host_mic"), camera("TR_host_cam")))
		b := captureLease(t, cw.svc, cw, room, "")
		require.Equal(t, []string{"TR_host_cam"}, leasedIDs(b))
		said := spoken(b, leasedTrack(t, b, "TR_host_cam"), 0, 16000)
		said.TrackID, said.Source = "TR_host_mic", "microphone"
		_, err := publishUnder(cw.svc, cw, b, said)
		require.Error(t, err, "no speech is published in a call that is not transcribed")
		out, err := publishUnder(cw.svc, cw, b, glimpse(b, leasedTrack(t, b, "TR_host_cam"), cw.clock.Now()))
		requirePublished(t, out, err, "the camera's safety check still runs")
		require.Zero(t, savedSegmentVersions(t, cw, room))
		require.Nil(t, mustTranscriptState(t, cw, room))
		require.Zero(t, rateOf(t, cw, room).TranscriptSequence, "a call that is not transcribed takes no sequence")
		require.Empty(t, media.packets)
	})

	t.Run("after a stop", func(t *testing.T) {
		cw, _, host, start, _ := transcribedProcessingFixture(t, 30)
		if cw == nil {
			return
		}
		room := start.Call.ID
		hostID := admissionOf(t, cw, host)
		cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")))
		b := captureLease(t, cw.svc, cw, room, "")
		mic := leasedTrack(t, b, "TR_host_mic")
		out, err := publishUnder(cw.svc, cw, b, spoken(b, mic, 0, 16000))
		requirePublished(t, out, err, "before the stop")
		require.NoError(t, cw.act(host, callrules.HostStopTranscription, ""))
		_, err = publishUnder(cw.svc, cw, b, spoken(b, mic, 16000, 32000))
		require.Error(t, err, "nothing is published after the stop")
		_, err = cw.svc.processingLease(context.Background(), cw.ref, room, "operator", "", false, 100)
		require.ErrorContains(t, err, "processing_no_consent", "no speech is leased after the stop")
		require.Equal(t, 1, savedSegmentVersions(t, cw, room), "only the segment before the stop is saved")
		require.EqualValues(t, 1, rateOf(t, cw, room).TranscriptSequence)
	})

	t.Run("a seat with no agreement or a Callkey that removed its words or was removed", func(t *testing.T) {
		cw, _, host, start, media := transcribedProcessingFixture(t, 30)
		if cw == nil {
			return
		}
		ctx := context.Background()
		room := start.Call.ID
		hostID := admissionOf(t, cw, host)
		guest, guestID := captureGuest(t, cw.svc, cw, start, "Guest")
		other, otherID := captureGuest(t, cw.svc, cw, start, "Other guest")
		removed, removedID := captureGuest(t, cw.svc, cw, start, "Removed guest")
		cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")), person(guestID, microphone("TR_guest_mic")), person(otherID, microphone("TR_other_mic")), person(removedID, microphone("TR_removed_mic")))
		b := captureLease(t, cw.svc, cw, room, "")
		require.Equal(t, []string{"TR_guest_mic", "TR_host_mic", "TR_other_mic", "TR_removed_mic"}, leasedIDs(b))

		// A Callkey the host removed (Task E6 records it in RemovedReaders) is not saved.
		st := mustTranscriptState(t, cw, room)
		st.RemovedReaders = append(st.RemovedReaders, removed.KeyID)
		st.recomputeDue(nil)
		require.NoError(t, cw.svc.store.saveTranscriptState(ctx, cw.owner, "", st, cw.clock.Now()))
		_, err := publishUnder(cw.svc, cw, b, spoken(b, leasedTrack(t, b, "TR_removed_mic"), 0, 16000))
		require.ErrorContains(t, err, "processing_tracks_changed", "a Callkey the host removed is not saved")

		// A seat whose row records no agreement (a seat admitted before the agreement was
		// asked, say) is not transcribed, even under a lease that listed it.
		seat, err := cw.svc.store.seatByID(memql.ContextWithFreshRead(ctx), cw.owner, "", guest.SeatID)
		require.NoError(t, err)
		require.NoError(t, cw.svc.store.updateSeat(ctx, cw.owner, "", *seat, map[string]any{"transcriptNotice": ""}, memql.VersionTimeAfter(seat.Version, cw.clock.Now())))
		require.Empty(t, seatNotice(cw, guest.SeatID))
		_, err = publishUnder(cw.svc, cw, b, spoken(b, leasedTrack(t, b, "TR_guest_mic"), 0, 16000))
		require.ErrorContains(t, err, "processing_tracks_changed", "a seat with no recorded agreement is not saved")

		require.NoError(t, cw.svc.Leave(ctx, other))
		removeWords(t, cw, room, other.KeyID)
		_, err = publishUnder(cw.svc, cw, b, spoken(b, leasedTrack(t, b, "TR_other_mic"), 0, 16000))
		require.ErrorContains(t, err, "processing_tracks_changed", "a Callkey that removed its words is not saved")

		require.Zero(t, savedSegmentVersions(t, cw, room))
		require.Empty(t, media.packets)
		out, err := publishUnder(cw.svc, cw, b, spoken(b, leasedTrack(t, b, "TR_host_mic"), 0, 16000))
		requirePublished(t, out, err, "the host still speaks")
		require.NotNil(t, segmentAt(t, cw, room, 1), "the host's words take the first sequence")
		require.Equal(t, 1, savedSegmentVersions(t, cw, room))
	})

	t.Run("past the segment bound", func(t *testing.T) {
		cw, _, host, start, media := transcribedProcessingFixture(t, 30)
		if cw == nil {
			return
		}
		ctx := context.Background()
		room := start.Call.ID
		hostID := admissionOf(t, cw, host)
		cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")))
		b := captureLease(t, cw.svc, cw, room, "")
		mic := leasedTrack(t, b, "TR_host_mic")
		out, err := publishUnder(cw.svc, cw, b, spoken(b, mic, 0, 16000))
		requirePublished(t, out, err, "within the bounds")
		require.NotNil(t, segmentAt(t, cw, room, 1))

		// The call has saved as many segments as it may: the rate row says so.
		r := rateOf(t, cw, room)
		r.TranscriptSequence = callrules.TranscriptSegmentLimit
		cw.clock.Advance(time.Second)
		require.NoError(t, cw.svc.store.saveProcessingRate(ctx, cw.owner, "", &r, cw.clock.Now()))
		limitAt := cw.clock.Now()
		out, err = publishUnder(cw.svc, cw, b, spoken(b, mic, 16000, 32000))
		requirePublished(t, out, err, "past the bound the caption is still broadcast")
		require.Len(t, media.packets, 2)
		require.Nil(t, segmentAt(t, cw, room, callrules.TranscriptSegmentLimit+1), "nothing is saved past the bound")
		require.Equal(t, 1, savedSegmentVersions(t, cw, room))
		after := rateOf(t, cw, room)
		require.EqualValues(t, callrules.TranscriptSegmentLimit, after.TranscriptSequence)
		require.True(t, limitAt.Equal(after.TranscriptLimitAt), "the rate row records when the bound was reached")
		gaps := gapsOf(t, cw, room)
		require.Len(t, gaps, 1)
		require.Equal(t, "limit", gaps[0].Kind)
		requireStamp(t, limitAt, gaps[0].From, "the limit gap starts when the bound was reached")
		require.Empty(t, gaps[0].To, "nothing more is saved for the rest of the call")

		cw.clock.Advance(time.Second)
		out, err = publishUnder(cw.svc, cw, b, spoken(b, mic, 32000, 48000))
		requirePublished(t, out, err, "and the next caption")
		require.Len(t, media.packets, 3)
		require.Equal(t, 1, savedSegmentVersions(t, cw, room))
		require.Len(t, gapsOf(t, cw, room), 1, "the limit is noted once")
		require.True(t, limitAt.Equal(rateOf(t, cw, room).TranscriptLimitAt), "the moment is recorded once")
	})

	t.Run("a bound whose first note failed", func(t *testing.T) {
		cw, _, host, start, _ := transcribedProcessingFixture(t, 30)
		if cw == nil {
			return
		}
		ctx := context.Background()
		room := start.Call.ID
		hostID := admissionOf(t, cw, host)
		cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")))
		b := captureLease(t, cw.svc, cw, room, "")
		mic := leasedTrack(t, b, "TR_host_mic")
		out, err := publishUnder(cw.svc, cw, b, spoken(b, mic, 0, 16000))
		requirePublished(t, out, err, "within the bounds")

		// A publication reached the bound and its rate row recorded when, but the limit gap
		// it went on to note was not written. A later limited publication notes the gap at
		// the moment the bound was reached, not at its own time.
		reached := cw.clock.Now()
		r := rateOf(t, cw, room)
		r.TranscriptSequence, r.TranscriptLimitAt = callrules.TranscriptSegmentLimit, reached
		cw.clock.Advance(time.Second)
		require.NoError(t, cw.svc.store.saveProcessingRate(ctx, cw.owner, "", &r, cw.clock.Now()))
		require.Empty(t, gapsOf(t, cw, room))
		cw.clock.Advance(15 * time.Second)
		out, err = publishUnder(cw.svc, cw, b, spoken(b, mic, 16000, 32000))
		requirePublished(t, out, err, "past the bound the caption is still broadcast")
		gaps := gapsOf(t, cw, room)
		require.Len(t, gaps, 1)
		require.Equal(t, "limit", gaps[0].Kind)
		requireStamp(t, reached, gaps[0].From, "the limit gap records when the bound was reached")
	})
}

// TestHostStopsTranscription: design section 1, "the host can stop transcription, never start
// it". The stop sets the transcript stopped and notes a "stopped" gap; it rotates the lease
// at once, disconnecting the old sampler, so a segment in flight is refused and not saved; it
// is idempotent; it is refused transcription_not_on in a call that is not transcribed and
// not_host for a guest; after it a guest joins with no agreement, a host's rejoin leaves it
// stopped, and a delegated agent with the control scope can make it. A lease holding no
// speech lost nothing and is left alone, and a stop whose state write landed and whose revoke
// did not is finished by the host's retry (the stop's comment, transcript_capture.go).
func TestHostStopsTranscription(t *testing.T) {
	t.Run("the host", func(t *testing.T) {
		cw, _, host, start, media := transcribedProcessingFixture(t, 30)
		if cw == nil {
			return
		}
		ctx := context.Background()
		room := start.Call.ID
		replica := processingReplica(t, cw)
		hostID := admissionOf(t, cw, host)
		guest, guestID := captureGuest(t, cw.svc, cw, start, "Guest")
		cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")), person(guestID, microphone("TR_guest_mic")))
		b := captureLease(t, cw.svc, cw, room, "")
		out, err := publishUnder(cw.svc, cw, b, spoken(b, leasedTrack(t, b, "TR_host_mic"), 0, 16000))
		requirePublished(t, out, err, "before the stop")

		requireReason(t, cw.svc.Host(ctx, guest, callrules.HostActionRequest{Action: callrules.HostStopTranscription}), callrules.ErrForbidden, callrules.ReasonNotHost)
		require.Equal(t, "open", mustTranscriptState(t, cw, room).Status, "a guest's stop changes nothing")

		cw.clock.Advance(5 * time.Second)
		stoppedAt := cw.clock.Now()
		require.NoError(t, replica.Host(ctx, host, callrules.HostActionRequest{Action: callrules.HostStopTranscription}), "the stop is decided on a replica holding no lease state")
		st := mustTranscriptState(t, cw, room)
		require.Equal(t, "stopped", st.Status)
		require.True(t, stoppedAt.Equal(st.StoppedAt))
		require.Len(t, st.Gaps, 1)
		require.Equal(t, "stopped", st.Gaps[0].Kind)
		requireStamp(t, stoppedAt, st.Gaps[0].From, "the stopped gap starts at the stop")
		require.Empty(t, st.Gaps[0].To)
		require.Empty(t, journalOf(t, cw, room).Lease.ID, "the stop ends the lease")
		require.True(t, samplerRemoved(cw, room, b.MediaIdentity), "and disconnects the sampler, so the worker loses the media at once")

		late := spoken(b, leasedTrack(t, b, "TR_guest_mic"), 0, 16000)
		_, err = publishUnder(cw.svc, cw, b, late)
		require.ErrorContains(t, err, "processing_lease_expired", "a segment in flight at the stop is refused")
		require.Equal(t, 1, savedSegmentVersions(t, cw, room), "and not saved")
		require.Len(t, media.packets, 1)

		version := st.Version
		cw.clock.Advance(time.Second)
		require.NoError(t, cw.act(host, callrules.HostStopTranscription, ""), "a second stop is no failure")
		again := mustTranscriptState(t, cw, room)
		require.True(t, version.Equal(again.Version), "a second stop writes nothing")
		require.Len(t, again.Gaps, 1)
		_, err = cw.svc.processingLease(ctx, cw.ref, room, "operator", "", false, 100)
		require.ErrorContains(t, err, "processing_no_consent", "no speech is leased after the stop")

		res, later, err := cw.svc.Join(ctx, cw.ref, nil, callrules.JoinBody{Token: start.Call.GuestToken, Name: "Later", Confirm: confirmed})
		require.NoError(t, err)
		require.Equal(t, callrules.OutcomeAdmit, res.Outcome, "a later guest joins with no agreement")
		require.Empty(t, seatNotice(cw, later.SeatID))
		res, _, err = cw.svc.Join(ctx, cw.ref, &host, callrules.JoinBody{Name: "Host", Confirm: confirmed})
		require.NoError(t, err)
		require.Equal(t, callrules.OutcomeAdmit, res.Outcome)
		require.Equal(t, "stopped", mustTranscriptState(t, cw, room).Status, "the host's rejoin does not restart it")
	})

	t.Run("a call that is not transcribed", func(t *testing.T) {
		cw, _, host, start, _ := processingFixture(t, true)
		if cw == nil {
			return
		}
		requireReason(t, cw.act(host, callrules.HostStopTranscription, ""), callrules.ErrConflict, "transcription_not_on")
		require.Nil(t, mustTranscriptState(t, cw, start.Call.ID), "a refused stop writes nothing")
	})

	t.Run("a delegated agent", func(t *testing.T) {
		cw, k := transcribedFixture(t, "transcript-agent-stop")
		if cw == nil {
			return
		}
		cleanupDelegationTestRows(t, cw)
		ctx := context.Background()
		grant := delegationTestRequest(cw)
		grant.TranscriptNotice = transcriptNoticeVersion
		require.Contains(t, grant.Scopes, "control")
		agent, _ := delegationTestGrant(t, cw, k, grant)
		quoted, err := delegationTestAgent(t, cw, cw.svc, ctx, cw.ref, agent, callrules.AgentRequest{Action: "quote", ParticipantLimit: 2, DurationMinutes: 60, Insights: true, Transcription: true})
		require.NoError(t, err)
		started, err := delegationTestAgent(t, cw, cw.svc, ctx, cw.ref, agent, callrules.AgentRequest{Action: "start", IdempotencyKey: "transcript-agent-stop-0001", QuoteID: quoted.(*callrules.CallQuote).QuoteID, Name: "Assistant"})
		require.NoError(t, err)
		call := started.(callrules.StartResult)
		require.Equal(t, "open", mustTranscriptState(t, cw, call.Call.ID).Status)
		_, err = delegationTestAgent(t, cw, cw.svc, ctx, cw.ref, agent, callrules.AgentRequest{Action: "host", Control: callrules.HostStopTranscription})
		require.NoError(t, err, "the control scope reaches the stop")
		require.Equal(t, "stopped", mustTranscriptState(t, cw, call.Call.ID).Status)
	})

	t.Run("a lease holding no speech is left alone", func(t *testing.T) {
		cw, _, host, start, _ := transcribedProcessingFixture(t, 30)
		if cw == nil {
			return
		}
		room := start.Call.ID
		hostID := admissionOf(t, cw, host)
		consentProcessing(t, cw, host, true, false)
		cw.media.setPresent(room, person(hostID, camera("TR_host_cam")))
		b := captureLease(t, cw.svc, cw, room, "")
		require.Equal(t, []string{"TR_host_cam"}, leasedIDs(b), "a camera for the host's safety choice, and no microphone")
		require.NoError(t, cw.act(host, callrules.HostStopTranscription, ""))
		require.Equal(t, "stopped", mustTranscriptState(t, cw, room).Status)
		require.Equal(t, b.LeaseID, journalOf(t, cw, room).Lease.ID, "a lease holding no speech lost nothing at the stop")
		require.False(t, samplerRemoved(cw, room, b.MediaIdentity), "and its sampler stays connected")
		renewed := captureLease(t, cw.svc, cw, room, b.LeaseID)
		require.Equal(t, b.LeaseID, renewed.LeaseID, "the camera's lease renews in place")
		require.Equal(t, []string{"TR_host_cam"}, leasedIDs(renewed))
	})

	t.Run("a retried stop finishes its revoke", func(t *testing.T) {
		cw, _, host, start, _ := transcribedProcessingFixture(t, 30)
		if cw == nil {
			return
		}
		ctx := context.Background()
		room := start.Call.ID
		hostID := admissionOf(t, cw, host)
		cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")))
		b := captureLease(t, cw.svc, cw, room, "")

		// The stop's state write lands and its journal write does not.
		failing, broken := failingService(cw, "saveCallsProcessing")
		require.Error(t, failing.Host(ctx, host, callrules.HostActionRequest{Action: callrules.HostStopTranscription}))
		require.Equal(t, 1, broken.failures)
		stopped := mustTranscriptState(t, cw, room)
		require.Equal(t, "stopped", stopped.Status, "the state write landed")
		require.Equal(t, b.LeaseID, journalOf(t, cw, room).Lease.ID, "the revoke did not")
		require.True(t, samplerRemoved(cw, room, b.MediaIdentity), "the sampler is disconnected all the same")

		// The host's retry writes the state no second time and finishes the revoke.
		require.NoError(t, cw.svc.Host(ctx, host, callrules.HostActionRequest{Action: callrules.HostStopTranscription}))
		require.True(t, stopped.Version.Equal(mustTranscriptState(t, cw, room).Version), "the retry writes the state no second time")
		j := journalOf(t, cw, room)
		require.Empty(t, j.Lease.ID, "the retry finishes the revoke")
		require.Empty(t, j.Lease.Tracks)
	})
}

// TestPausesAreNoted: design section 3, "Gaps". A grant that comes more than
// TranscriptPauseThreshold after the worker's last answer covered the room notes a "paused"
// gap from then to the grant, but only for time when someone in the call could have been
// transcribed: a muted microphone stays leased and a seat with no microphone is answered, so
// neither lapses; and when nobody left in the call can be transcribed, room discovery stops
// listing it, so that time is not an outage. A speaker who left during an outage counts
// until they left.
func TestPausesAreNoted(t *testing.T) {
	t.Run("a lapse past the threshold", func(t *testing.T) {
		cw, _, host, start, _ := transcribedProcessingFixture(t, 30)
		if cw == nil {
			return
		}
		room := start.Call.ID
		replica := processingReplica(t, cw)
		hostID := admissionOf(t, cw, host)
		cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")))
		w := &transcriptWorker{t: t, cw: cw, svc: cw.svc, room: room}
		w.poll()
		require.NotEmpty(t, w.held.LeaseID)
		require.Empty(t, gapsOf(t, cw, room))

		cw.clock.Advance(40 * time.Second)
		w.poll()
		require.Empty(t, gapsOf(t, cw, room), "a 10-second lapse is not a pause")

		coveredUntil := journalOf(t, cw, room).CoveredUntil
		cw.clock.Advance(processingTTL + 40*time.Second)
		grantedAt := cw.clock.Now()
		w.svc = replica
		w.poll()
		gaps := gapsOf(t, cw, room)
		require.Len(t, gaps, 1, "no lease for 40 seconds is a pause")
		require.Equal(t, "paused", gaps[0].Kind)
		requireStamp(t, coveredUntil, gaps[0].From, "the pause starts where the coverage ended")
		requireStamp(t, grantedAt, gaps[0].To, "and ends at the grant")
		w.run(40 * time.Second)
		require.Len(t, gapsOf(t, cw, room), 1, "renewals that keep the room covered note nothing more")
	})

	t.Run("over capacity", func(t *testing.T) {
		cw, _, host, start, _ := transcribedProcessingFixture(t, 30)
		if cw == nil {
			return
		}
		ctx := context.Background()
		room := start.Call.ID
		hostID := admissionOf(t, cw, host)
		cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")))
		w := &transcriptWorker{t: t, cw: cw, svc: cw.svc, room: room}
		w.poll()
		require.NotEmpty(t, w.held.LeaseID)

		// Five seconds in, the worker has no capacity for the room (maxTracks 0) and keeps
		// asking for thirty seconds while the host speaks; then it has room again.
		cw.clock.Advance(5 * time.Second)
		overFrom := cw.clock.Now()
		leaseID := w.held.LeaseID
		for step := 0; step < 3; step++ {
			_, err := cw.svc.processingLease(ctx, cw.ref, room, "operator", leaseID, false, 0)
			require.ErrorContains(t, err, "processing_capacity")
			leaseID = ""
			cw.clock.Advance(10 * time.Second)
		}
		w.held = processingBundle{}
		w.poll()
		require.Equal(t, []string{"TR_host_mic"}, leasedIDs(w.held))
		gaps := gapsOf(t, cw, room)
		require.Len(t, gaps, 1, "the time over capacity is a pause")
		require.Equal(t, "paused", gaps[0].Kind)
		requireStamp(t, overFrom, gaps[0].From, "from the refusal that revoked the lease, not the revoked lease's expiry")
		requireStamp(t, cw.clock.Now(), gaps[0].To, "to the grant")
	})

	t.Run("the first lease comes late", func(t *testing.T) {
		cw, _, host, start, _ := transcribedProcessingFixture(t, 30)
		if cw == nil {
			return
		}
		room := start.Call.ID
		hostID := admissionOf(t, cw, host)
		openedAt := mustProcessingRoom(t, cw, room).OpenedAt
		cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")))
		cw.clock.Advance(40 * time.Second)
		w := &transcriptWorker{t: t, cw: cw, svc: cw.svc, room: room}
		w.poll()
		require.NotEmpty(t, w.held.LeaseID)
		gaps := gapsOf(t, cw, room)
		require.Len(t, gaps, 1, "no worker covered the call's first 40 seconds, with the host in it")
		requireStamp(t, openedAt, gaps[0].From, "from the call's opening")
		requireStamp(t, cw.clock.Now(), gaps[0].To, "to the first grant")
	})

	t.Run("nobody admitted yet", func(t *testing.T) {
		cw, k := transcribedFixture(t, "transcript-pause-booked")
		if cw == nil {
			return
		}
		ctx := context.Background()
		t.Cleanup(func() {
			_, _ = cw.db.NewDelete().TableExpr(`"MemoryNodes"`).Where("concept IN (?)", bun.In([]string{processingConcept, processingReceiptConcept, processingRateConcept, transcriptSegmentConcept})).Where("payload->>'siteId' = ?", siteConcept+":"+cw.site).Exec(context.Background())
		})
		booked, err := cw.svc.Schedule(ctx, *k.result.Session, callrules.ScheduleRequest{Start: cw.clock.Now().Add(time.Hour), Minutes: 30, Title: "Transcribed", QuoteID: transcribedQuoteID(t, cw, k, true), IdempotencyKey: "transcript-pause-book-0001"})
		require.NoError(t, err)
		cw.advanceTo(booked.Start)
		res, _, err := cw.svc.Join(ctx, cw.ref, nil, callrules.JoinBody{Token: booked.GuestToken, Name: "Early guest", Confirm: agreed})
		require.NoError(t, err)
		require.Equal(t, callrules.OutcomeWait, res.Outcome, "a booked call opens locked, its guest waiting for the host")
		b, err := cw.svc.store.bookingByID(memql.ContextWithFreshRead(ctx), cw.owner, "", booked.ID)
		require.NoError(t, err)
		room := b.RoomID
		require.NotEmpty(t, room)
		backend, err := cw.svc.backendFor(ctx, *mustProcessingRoom(t, cw, room))
		require.NoError(t, err)
		cw.svc.media = func(MediaServer, MediaCredential) (MediaBackend, error) {
			return &processingTestMedia{MediaBackend: backend}, nil
		}

		w := &transcriptWorker{t: t, cw: cw, svc: cw.svc, room: room}
		w.run(40 * time.Second)
		require.False(t, discovered(t, cw, room), "a guest waiting in the lobby cannot be transcribed")
		joined, _, err := cw.svc.Join(ctx, cw.ref, k.result.Session, callrules.JoinBody{HostToken: booked.HostToken, Name: "Host", Confirm: agreed})
		require.NoError(t, err)
		require.Equal(t, callrules.OutcomeAdmit, joined.Outcome)
		cw.media.setPresent(room, person(joined.Identity, microphone("TR_host_mic")))
		w.poll()
		require.Equal(t, []string{"TR_host_mic"}, leasedIDs(w.held), "the host's arrival is the room's first grant")
		require.Empty(t, gapsOf(t, cw, room), "the time before anybody could be transcribed is not a pause")
	})

	t.Run("muted or missing microphones are covered", func(t *testing.T) {
		cw, _, host, start, _ := transcribedProcessingFixture(t, 30)
		if cw == nil {
			return
		}
		room := start.Call.ID
		hostID := admissionOf(t, cw, host)
		cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")))
		w := &transcriptWorker{t: t, cw: cw, svc: cw.svc, room: room}
		w.poll()
		cw.media.setPresent(room, person(hostID, mutedMicrophone("TR_host_mic")))
		w.run(60 * time.Second)
		require.Equal(t, []string{"TR_host_mic"}, leasedIDs(w.held), "a muted microphone stays leased")
		cw.media.setPresent(room, person(hostID))
		w.run(60 * time.Second)
		cw.media.setPresent(room, person(hostID, microphone("TR_host_mic_2")))
		w.poll()
		require.Equal(t, []string{"TR_host_mic_2"}, leasedIDs(w.held))
		require.Empty(t, gapsOf(t, cw, room), "time a speaker was muted or had no microphone is not a pause")
	})

	t.Run("time nobody could be transcribed is not an outage", func(t *testing.T) {
		cw, k, host, start, _ := transcribedProcessingFixture(t, 30)
		if cw == nil {
			return
		}
		ctx := context.Background()
		room := start.Call.ID
		hostID := admissionOf(t, cw, host)
		// The host stays in the call but can no longer be transcribed: their sign-in was
		// revoked.
		cred, err := cw.svc.store.credentialByID(ctx, cw.owner, "", k.result.Credentials[0].ID)
		require.NoError(t, err)
		require.NoError(t, cw.svc.store.updateCredential(ctx, cw.owner, "", *cred, map[string]any{"revokedAt": versionStamp(cw.clock.Now())}, cw.clock.Now()))
		guest, guestID := captureGuest(t, cw.svc, cw, start, "Guest")
		cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")), person(guestID, microphone("TR_guest_mic")))
		w := &transcriptWorker{t: t, cw: cw, svc: cw.svc, room: room}
		w.poll()
		require.Equal(t, []string{"TR_guest_mic"}, leasedIDs(w.held))

		// Every speaker is gone: the worker drains, then finds nothing to discover. Seventy
		// seconds later a new speaker joins.
		cw.clock.Advance(10 * time.Second)
		require.NoError(t, cw.svc.Leave(ctx, guest))
		cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")))
		w.poll()
		w.run(70 * time.Second)
		require.False(t, discovered(t, cw, room), "nobody left in the call can be transcribed")
		next, nextID := captureGuest(t, cw.svc, cw, start, "Next guest")
		cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")), person(nextID, microphone("TR_next_mic")))
		w.poll()
		require.Equal(t, []string{"TR_next_mic"}, leasedIDs(w.held))
		require.Empty(t, gapsOf(t, cw, room), "time nobody could be transcribed is not a pause")

		// The worker is away while the next speaker talks; they leave sixty seconds in, and
		// forty seconds later a third speaker joins. The pause is the time the next speaker
		// could have been transcribed, until they left.
		coveredUntil := journalOf(t, cw, room).CoveredUntil
		cw.clock.Advance(60 * time.Second)
		leftAt := cw.clock.Now()
		require.NoError(t, cw.svc.Leave(ctx, next))
		cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")))
		cw.clock.Advance(40 * time.Second)
		_, thirdID := captureGuest(t, cw.svc, cw, start, "Third guest")
		cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")), person(thirdID, microphone("TR_third_mic")))
		w.poll()
		require.Equal(t, []string{"TR_third_mic"}, leasedIDs(w.held))
		gaps := gapsOf(t, cw, room)
		require.Len(t, gaps, 1)
		require.Equal(t, "paused", gaps[0].Kind)
		requireStamp(t, coveredUntil, gaps[0].From, "from where the coverage ended")
		requireStamp(t, leftAt, gaps[0].To, "until the only speaker left")
	})
}

// TestSessionCarriesTranscriptStatus: design sections 1 and 2. Every seat in a transcribed
// call is told its transcript's status, "on", then "stopped" with when, and the history entry
// of its own Callkey for the call, which the history transcript actions take; a call that is
// not transcribed says nothing about a transcript.
func TestSessionCarriesTranscriptStatus(t *testing.T) {
	t.Run("transcribed", func(t *testing.T) {
		cw, k := transcribedFixture(t, "transcript-session")
		if cw == nil {
			return
		}
		ctx := context.Background()
		host, started := transcribedCall(t, cw, k, "transcript-session-0001")
		res, guest, err := cw.svc.Join(ctx, cw.ref, nil, callrules.JoinBody{Token: started.Call.GuestToken, Name: "Guest", Confirm: agreed})
		require.NoError(t, err)
		require.Equal(t, callrules.OutcomeAdmit, res.Outcome)

		mine, err := cw.svc.SessionCall(ctx, host)
		require.NoError(t, err)
		require.NotNil(t, mine.Transcript)
		require.Equal(t, "on", mine.Transcript.Status)
		require.Empty(t, mine.Transcript.StoppedAt)
		require.Equal(t, completeHistory(t, cw, host).Calls[0].ID, mine.Transcript.HistoryID, "the host's own history entry")
		theirs, err := cw.svc.SessionCall(ctx, guest)
		require.NoError(t, err)
		require.NotNil(t, theirs.Transcript)
		require.Equal(t, "on", theirs.Transcript.Status)
		require.Equal(t, completeHistory(t, cw, guest).Calls[0].ID, theirs.Transcript.HistoryID, "the guest's own history entry")
		require.NotEqual(t, mine.Transcript.HistoryID, theirs.Transcript.HistoryID)

		cw.clock.Advance(time.Minute)
		stoppedAt := cw.clock.Now()
		require.NoError(t, cw.svc.Host(ctx, host, callrules.HostActionRequest{Action: callrules.HostStopTranscription}))
		for _, sess := range []callrules.Session{host, guest} {
			c, err := cw.svc.SessionCall(ctx, sess)
			require.NoError(t, err)
			require.NotNil(t, c.Transcript)
			require.Equal(t, "stopped", c.Transcript.Status)
			requireStamp(t, stoppedAt, c.Transcript.StoppedAt, "the session says when it stopped")
		}
		mine, err = cw.svc.SessionCall(ctx, host)
		require.NoError(t, err)
		require.Equal(t, completeHistory(t, cw, host).Calls[0].ID, mine.Transcript.HistoryID)
	})

	t.Run("booked", func(t *testing.T) {
		cw, k := transcribedFixture(t, "transcript-session-booked")
		if cw == nil {
			return
		}
		ctx := context.Background()
		booked, err := cw.svc.Schedule(ctx, *k.result.Session, callrules.ScheduleRequest{Start: cw.clock.Now().Add(time.Hour), Minutes: 30, Title: "Transcribed", QuoteID: transcribedQuoteID(t, cw, k, true), IdempotencyKey: "transcript-session-book-0001"})
		require.NoError(t, err)
		cw.advanceTo(booked.Start)
		joined, host, err := cw.svc.Join(ctx, cw.ref, k.result.Session, callrules.JoinBody{HostToken: booked.HostToken, Name: "Host", Confirm: agreed})
		require.NoError(t, err)
		require.Equal(t, callrules.OutcomeAdmit, joined.Outcome)
		res, guest, err := cw.svc.Join(ctx, cw.ref, nil, callrules.JoinBody{Token: booked.GuestToken, Name: "Guest", Confirm: agreed})
		require.NoError(t, err)
		require.Equal(t, callrules.OutcomeWait, res.Outcome, "a booked call opens locked")
		require.NoError(t, cw.act(host, callrules.HostAdmit, guest.SeatID))
		in, err := cw.svc.Queue(ctx, guest)
		require.NoError(t, err)
		require.Equal(t, callrules.OutcomeAdmit, in.Outcome)

		// A booked call's history entries are keyed by its booking, not its room: the
		// session names that entry for each reader.
		for name, sess := range map[string]callrules.Session{"host": host, "guest": guest} {
			c, err := cw.svc.SessionCall(ctx, sess)
			require.NoError(t, err, name)
			require.NotNil(t, c.Transcript, name)
			require.Equal(t, "on", c.Transcript.Status, name)
			page := completeHistory(t, cw, sess)
			require.Len(t, page.Calls, 1, name)
			require.Equal(t, page.Calls[0].ID, c.Transcript.HistoryID, "%s: the booked call's own history entry", name)
		}
	})

	t.Run("untranscribed", func(t *testing.T) {
		cw, k := transcribedFixture(t, "transcript-session-none")
		if cw == nil {
			return
		}
		ctx := context.Background()
		started, err := cw.svc.Start(ctx, *k.result.Session, callrules.StartBody{QuoteID: transcribedQuoteID(t, cw, k, false), IdempotencyKey: "transcript-session-none-0001", Name: "Host", Confirm: confirmed})
		require.NoError(t, err)
		require.Equal(t, callrules.OutcomeAdmit, started.Join.Outcome)
		host, err := cw.svc.Session(ctx, cw.ref, k.result.Session.Token)
		require.NoError(t, err)
		c, err := cw.svc.SessionCall(ctx, host)
		require.NoError(t, err)
		require.NotEmpty(t, c.Identity)
		require.Nil(t, c.Transcript, "a call that is not transcribed says nothing about a transcript")
	})
}
