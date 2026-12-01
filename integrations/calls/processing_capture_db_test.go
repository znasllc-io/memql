package calls

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
)

// processing_capture_db_test.go -- Task E4 of the call transcripts build (design record
// 2026-11-29-transcripts.md, section 3 "Continuous capture (required)", section 10 and
// decision 6): in a transcribed call every admitted microphone is leased, muted or not;
// joins, leaves, mutes, text-tone choices and the visual limit change only the tracks they
// touch, under one lease id and one sampler; each track carries its own epoch, and the
// lease's revision (the room's counter) is at least every one of them; a speaker who left,
// or a call that ended, still has its last words accepted for ProcessingSpeechGrace; and only
// a withdrawal by an admission still in the room rotates the lease. Every decision is read
// from rows, fresh, under the room gate, so a second Service with none of the first one's
// state (allowanceReplica) decides the same.
//
// The media worker (tools/media-worker in the Callkey repository) depends on these exact
// behaviours; its lease parser refuses a lease whose track epoch exceeds the revision.
//
// Postgres-gated like the rest of the package: MEMQL_REQUIRE_DB=1 turns a skip into a
// failure.

// microphone, mutedMicrophone and camera are one published track as the media server
// reports it.
func microphone(sid string) MediaTrack { return MediaTrack{SID: sid, Source: "microphone"} }
func mutedMicrophone(sid string) MediaTrack {
	return MediaTrack{SID: sid, Source: "microphone", Muted: true}
}
func camera(sid string) MediaTrack { return MediaTrack{SID: sid, Source: "camera"} }

// captureGuest is a guest who agreed to the transcript joining by the link, on the given
// replica: its session and the media identity of its admission.
func captureGuest(t *testing.T, svc *Service, cw *callWorld, start callrules.StartResult, name string) (callrules.Session, string) {
	t.Helper()
	res, sess, err := svc.Join(context.Background(), cw.ref, nil, callrules.JoinBody{Token: start.Call.GuestToken, Name: name, Confirm: agreed})
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, res.Outcome, "the guest was not admitted: %+v", res)
	return sess, res.Identity
}

// admissionOf is the media identity a seated session's admission holds now.
func admissionOf(t *testing.T, cw *callWorld, sess callrules.Session) string {
	t.Helper()
	c, err := cw.svc.SessionCall(context.Background(), sess)
	require.NoError(t, err)
	require.NotEmpty(t, c.Identity)
	return c.Identity
}

// captureLease is a granted lease on the given replica, checked against the worker's own
// rule: every track's epoch is at least 1 and at most the lease's revision.
func captureLease(t *testing.T, svc *Service, cw *callWorld, room, leaseID string) processingBundle {
	t.Helper()
	b, err := svc.processingLease(context.Background(), cw.ref, room, "operator", leaseID, false, 100)
	require.NoError(t, err)
	requireEpochsWithinRevision(t, b)
	return b
}

func requireEpochsWithinRevision(t *testing.T, b processingBundle) {
	t.Helper()
	for _, track := range b.Tracks {
		require.GreaterOrEqual(t, track.Epoch, int64(1), "track %s", track.TrackID)
		require.LessOrEqual(t, track.Epoch, b.Revision, "track %s carries an epoch above the room counter, which the worker refuses", track.TrackID)
	}
}

// leasedIDs is the track ids a lease holds, sorted.
func leasedIDs(b processingBundle) []string {
	out := []string{}
	for _, track := range b.Tracks {
		out = append(out, track.TrackID)
	}
	sort.Strings(out)
	return out
}

// leasedTrack is one track of a lease, by id.
func leasedTrack(t *testing.T, b processingBundle, sid string) processingTrack {
	t.Helper()
	for _, track := range b.Tracks {
		if track.TrackID == sid {
			return track
		}
	}
	require.Failf(t, "track not leased", "%s is not in the lease %v", sid, leasedIDs(b))
	return processingTrack{}
}

// spoken is a transcript of one leased microphone over the samples [start, end), under the
// track's own epoch.
func spoken(b processingBundle, track processingTrack, start, end int64) processingEvent {
	return processingEvent{Kind: "transcript", RoomID: b.RoomID, ParticipantID: track.ParticipantID, MediaIdentity: track.MediaIdentity, TrackID: track.TrackID, DisplayName: track.DisplayName, Epoch: track.Epoch, ConsentRevision: track.ConsentRevision, Source: track.Source, StartSample: start, EndSample: end, Text: fmt.Sprintf("Words between %d and %d", start, end), Language: "en", SegmentID: fmtSegment(track.Epoch, start, end)}
}

// toneOf is a text-tone result for a transcript segment.
func toneOf(said processingEvent) processingEvent {
	tone := said
	tone.Kind, tone.Text, tone.StartSample, tone.EndSample, tone.Language = "text_tone", "", 0, 0, ""
	tone.Label, tone.Uncertainty, tone.Provenance, tone.Scope = "mixed or neutral wording", "uncalibrated", "fixture", "text wording only; not a participant assessment"
	return tone
}

// glimpse is a visual observation of one leased camera, captured now.
func glimpse(b processingBundle, track processingTrack, now time.Time) processingEvent {
	return processingEvent{Kind: "visual_observation", RoomID: b.RoomID, ParticipantID: track.ParticipantID, MediaIdentity: track.MediaIdentity, TrackID: track.TrackID, Epoch: track.Epoch, ConsentRevision: track.ConsentRevision, Source: track.Source, CapturedAt: float64(now.Unix()), Observation: &processingObservation{Score: .1, Model: "benign-fixture", Hash: processingHash{Status: "fixture_only", Provider: "local-fixture"}}}
}

// publishUnder publishes one event under a lease's id and revision on the given replica.
func publishUnder(svc *Service, cw *callWorld, b processingBundle, ev processingEvent) (map[string]any, error) {
	return svc.processingPublish(context.Background(), cw.ref, b.RoomID, "operator", b.LeaseID, b.Revision, ev)
}

func requirePublished(t *testing.T, out map[string]any, err error, why string) {
	t.Helper()
	require.NoError(t, err, why)
	require.Equal(t, "published", out["status"], why)
}

// journalOf is the room's processing journal, read fresh.
func journalOf(t *testing.T, cw *callWorld, room string) *processingJournal {
	t.Helper()
	j, err := cw.svc.store.processing(context.Background(), cw.owner, "", room)
	require.NoError(t, err)
	require.NotNil(t, j)
	return j
}

// stopTranscript writes the stop the host's action records (Task E5) on the state row only:
// what the lease and publish read.
func stopTranscript(t *testing.T, cw *callWorld, room string) {
	t.Helper()
	st := mustTranscriptState(t, cw, room)
	require.NotNil(t, st)
	st.Status, st.StoppedAt = "stopped", cw.clock.Now()
	st.recomputeDue(nil)
	require.NoError(t, cw.svc.store.saveTranscriptState(context.Background(), cw.owner, "", st, cw.clock.Now()))
}

// removeWords records a reader's removal of its words (Task E6) on the state row only.
func removeWords(t *testing.T, cw *callWorld, room, key string) {
	t.Helper()
	st := mustTranscriptState(t, cw, room)
	require.NotNil(t, st)
	st.Removals = append(st.Removals, transcriptRemoval{KeyID: key, At: cw.clock.Now(), Through: st.LastSequence})
	st.recomputeDue(nil)
	require.NoError(t, cw.svc.store.saveTranscriptState(context.Background(), cw.owner, "", st, cw.clock.Now()))
}

// samplerRemoved reports whether the sampler identity was ever disconnected from the room.
func samplerRemoved(cw *callWorld, room, identity string) bool {
	for _, removal := range cw.media.removals() {
		if removal.Room == room && removal.Identity == identity {
			return true
		}
	}
	return false
}

// processingReplica is a second Service built the way the package's replica tests build one
// (allowanceReplica): its own gate pool and nothing of the first one's state. The media
// server stand-in and the commerce envelope are the outside world both replicas share.
func processingReplica(t *testing.T, cw *callWorld) *Service {
	t.Helper()
	replica := allowanceReplica(t, cw)
	replica.commerce = cw.svc.commerce
	replica.media = cw.svc.media
	return replica
}

// TestTranscribedLeaseKeepsMutedMicrophones: design section 3, "an admitted seat's
// microphone stays leased while muted". Every admitted seat's microphone is leased with
// transcription authority, muted or not, without any processing consent; none is leased in a
// call that is not transcribed, and none after the transcript is stopped.
func TestTranscribedLeaseKeepsMutedMicrophones(t *testing.T) {
	t.Run("transcribed", func(t *testing.T) {
		cw, _, host, start, _ := transcribedProcessingFixture(t, 30)
		if cw == nil {
			return
		}
		ctx := context.Background()
		room := start.Call.ID
		hostID := admissionOf(t, cw, host)
		_, guestID := captureGuest(t, cw.svc, cw, start, "Guest")
		_, quietID := captureGuest(t, cw.svc, cw, start, "Quiet guest")
		cw.media.setPresent(room, person(hostID, microphone("TR_host_mic"), camera("TR_host_cam")), person(guestID, mutedMicrophone("TR_guest_mic")), person(quietID, mutedMicrophone("TR_quiet_mic")))
		rooms, err := cw.calls.handleProcessingRooms(actorContext(cw.owner, auth.RoleOwner), map[string]any{"siteId": cw.site}, 0)
		require.NoError(t, err)
		require.Contains(t, string(rooms[0].Payload), room, "a transcribed call is discovered with no processing choice saved")

		b := captureLease(t, cw.svc, cw, room, "")
		require.Equal(t, []string{"TR_guest_mic", "TR_host_mic", "TR_quiet_mic"}, leasedIDs(b), "every admitted microphone, muted or not; no camera without a safety choice")
		for _, track := range b.Tracks {
			require.True(t, track.TranscriptionAllowed)
			require.False(t, track.SafetyAllowed)
			require.False(t, track.InsightsAllowed)
			require.Equal(t, "microphone", track.Source)
			require.Equal(t, "0", track.ConsentRevision, "the agreement at join, not a processing choice, covers speech")
		}

		// After a stop nobody's speech is leased. The seats still in the call lost authority
		// they held, which is a withdrawal: the lease ends and its sampler is disconnected,
		// and nothing stays publishable.
		stopTranscript(t, cw, room)
		_, err = cw.svc.processingLease(ctx, cw.ref, room, "operator", b.LeaseID, false, 100)
		require.ErrorContains(t, err, "processing_no_consent")
		j := journalOf(t, cw, room)
		require.Empty(t, j.Lease.ID)
		require.Empty(t, j.Lease.Tracks)
		require.Empty(t, j.Departed)
		require.True(t, samplerRemoved(cw, room, b.MediaIdentity))
		rooms, err = cw.calls.handleProcessingRooms(actorContext(cw.owner, auth.RoleOwner), map[string]any{"siteId": cw.site}, 0)
		require.NoError(t, err)
		require.NotContains(t, string(rooms[0].Payload), room, "a stopped call with no safety choice has nothing to process")
	})

	t.Run("untranscribed", func(t *testing.T) {
		cw, _, host, start, _ := processingFixture(t, true)
		if cw == nil {
			return
		}
		ctx := context.Background()
		room := start.Call.ID
		hostID := admissionOf(t, cw, host)
		cw.media.setPresent(room, person(hostID, microphone("TR_host_mic"), camera("TR_host_cam")))
		_, err := cw.svc.processingLease(ctx, cw.ref, room, "operator", "", false, 100)
		require.ErrorContains(t, err, "processing_no_consent", "no speech is processed in a call that is not transcribed")
		consentProcessing(t, cw, host, true, false)
		b := captureLease(t, cw.svc, cw, room, "")
		require.Equal(t, []string{"TR_host_cam"}, leasedIDs(b))
	})
}

// TestMuteJoinAndLeaveChangeOnlyThatTrack: design section 3, "a seat joining or leaving
// adds or removes only its own track, without rotating the others". After a mute, a new
// seat's microphone and a departure, each renewal keeps the lease id and sampler identity,
// unchanged tracks keep their epochs, the new track takes the room counter's next value, and
// no sampler is disconnected.
func TestMuteJoinAndLeaveChangeOnlyThatTrack(t *testing.T) {
	cw, _, host, start, _ := transcribedProcessingFixture(t, 30)
	if cw == nil {
		return
	}
	ctx := context.Background()
	room := start.Call.ID
	hostID := admissionOf(t, cw, host)
	cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")))
	first := captureLease(t, cw.svc, cw, room, "")
	hostEpoch := leasedTrack(t, first, "TR_host_mic").Epoch

	cw.media.setPresent(room, person(hostID, mutedMicrophone("TR_host_mic")))
	muted := captureLease(t, cw.svc, cw, room, first.LeaseID)
	require.Equal(t, first.LeaseID, muted.LeaseID)
	require.Equal(t, first.MediaIdentity, muted.MediaIdentity)
	require.Equal(t, first.Revision, muted.Revision, "a mute leases nothing new")
	require.Equal(t, hostEpoch, leasedTrack(t, muted, "TR_host_mic").Epoch, "a muted microphone stays leased as it was")

	guest, guestID := captureGuest(t, cw.svc, cw, start, "Guest")
	cw.media.setPresent(room, person(hostID, mutedMicrophone("TR_host_mic")), person(guestID, microphone("TR_guest_mic")))
	joined := captureLease(t, cw.svc, cw, room, muted.LeaseID)
	require.Equal(t, first.LeaseID, joined.LeaseID)
	require.Equal(t, first.MediaIdentity, joined.MediaIdentity)
	require.Equal(t, hostEpoch, leasedTrack(t, joined, "TR_host_mic").Epoch)
	require.Equal(t, muted.Revision+1, leasedTrack(t, joined, "TR_guest_mic").Epoch, "the new track takes the room counter's next value")
	require.Equal(t, muted.Revision+1, joined.Revision)

	require.NoError(t, cw.svc.Leave(ctx, guest))
	cw.media.setPresent(room, person(hostID, mutedMicrophone("TR_host_mic")))
	left := captureLease(t, cw.svc, cw, room, joined.LeaseID)
	require.Equal(t, first.LeaseID, left.LeaseID)
	require.Equal(t, first.MediaIdentity, left.MediaIdentity)
	require.Equal(t, []string{"TR_host_mic"}, leasedIDs(left))
	require.Equal(t, hostEpoch, leasedTrack(t, left, "TR_host_mic").Epoch)
	require.Equal(t, joined.Revision, left.Revision)
	j := journalOf(t, cw, room)
	require.Len(t, j.Departed, 1, "the departed microphone stays publishable for the grace")
	require.Equal(t, leasedTrack(t, joined, "TR_guest_mic"), j.Departed[0].Track)
	require.True(t, j.Departed[0].At.Equal(cw.clock.Now()))
	require.False(t, j.CoveredUntil.Before(j.Lease.ExpiresAt), "every grant covers the room until the lease expires")
	require.False(t, samplerRemoved(cw, room, first.MediaIdentity), "no change rotated the lease or disconnected its sampler")
}

// TestDepartedSpeechIsAcceptedWithinGrace: design section 3, "a segment spoken while its
// track was leased is accepted after the speaker mutes or leaves, within a short grace". A
// transcript for a microphone whose seat left is accepted 10 seconds after the renewal that
// removed it and refused 31 seconds after; a camera has no grace.
func TestDepartedSpeechIsAcceptedWithinGrace(t *testing.T) {
	cw, _, host, start, media := transcribedProcessingFixture(t, 30)
	if cw == nil {
		return
	}
	ctx := context.Background()
	room := start.Call.ID
	hostID := admissionOf(t, cw, host)
	guest, guestID := captureGuest(t, cw.svc, cw, start, "Guest")
	consentProcessing(t, cw, guest, true, false)
	cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")), person(guestID, microphone("TR_guest_mic"), camera("TR_guest_cam")))
	b := captureLease(t, cw.svc, cw, room, "")
	require.Equal(t, []string{"TR_guest_cam", "TR_guest_mic", "TR_host_mic"}, leasedIDs(b))
	guestMic, guestCam := leasedTrack(t, b, "TR_guest_mic"), leasedTrack(t, b, "TR_guest_cam")

	require.NoError(t, cw.svc.Leave(ctx, guest))
	cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")))
	renewed := captureLease(t, cw.svc, cw, room, b.LeaseID)
	require.Equal(t, b.LeaseID, renewed.LeaseID)
	require.Equal(t, []string{"TR_host_mic"}, leasedIDs(renewed))

	cw.clock.Advance(10 * time.Second)
	out, err := publishUnder(cw.svc, cw, renewed, spoken(renewed, guestMic, 0, 16000))
	requirePublished(t, out, err, "words the guest said before leaving are kept within the grace")
	_, err = publishUnder(cw.svc, cw, renewed, glimpse(renewed, guestCam, cw.clock.Now()))
	require.Error(t, err, "a departed camera has no grace")
	cw.clock.Advance(21 * time.Second)
	_, err = publishUnder(cw.svc, cw, renewed, spoken(renewed, guestMic, 16000, 32000))
	require.ErrorContains(t, err, "processing_tracks_changed", "31 seconds after the renewal that removed it, the grace is over")
	require.Len(t, media.packets, 1)
}

// TestEveryoneLeavingDrainsUnderTheSameLease: when every speaker of a lease departs, the
// renewal is a no-track answer that keeps the lease's id and sampler for the drain. The
// departed speech is still accepted within the grace, the sampler stays exempt from
// reconciliation meanwhile, a speaker who joins while the lease lives is leased under the
// same id and sampler, and past the grace the departed speech is refused.
func TestEveryoneLeavingDrainsUnderTheSameLease(t *testing.T) {
	cw, _, host, start, _ := transcribedProcessingFixture(t, 30)
	if cw == nil {
		return
	}
	ctx := context.Background()
	room := start.Call.ID
	hostID := admissionOf(t, cw, host)
	guest, guestID := captureGuest(t, cw.svc, cw, start, "Guest")
	cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")), person(guestID, microphone("TR_guest_mic")))
	b := captureLease(t, cw.svc, cw, room, "")
	hostMic, guestMic := leasedTrack(t, b, "TR_host_mic"), leasedTrack(t, b, "TR_guest_mic")

	require.NoError(t, cw.svc.Leave(ctx, guest))
	cw.media.setPresent(room, person(hostID))
	_, err := cw.svc.processingLease(ctx, cw.ref, room, "operator", b.LeaseID, false, 100)
	require.ErrorContains(t, err, "processing_no_consent")
	j := journalOf(t, cw, room)
	require.Equal(t, b.LeaseID, j.Lease.ID, "the drain keeps the lease")
	require.Equal(t, b.MediaIdentity, j.Lease.Identity)
	require.Empty(t, j.Lease.Tracks)
	require.Len(t, j.Departed, 2)
	require.False(t, samplerRemoved(cw, room, b.MediaIdentity))
	exempt, err := cw.svc.processingSampler(ctx, *mustProcessingRoom(t, cw, room), b.MediaIdentity)
	require.NoError(t, err)
	require.True(t, exempt, "a draining sampler is not reconciled away")

	cw.clock.Advance(20 * time.Second)
	out, err := publishUnder(cw.svc, cw, b, spoken(b, guestMic, 0, 16000))
	requirePublished(t, out, err, "the departed guest's words drain under the same lease")
	_, nextID := captureGuest(t, cw.svc, cw, start, "Next guest")
	cw.media.setPresent(room, person(hostID), person(nextID, microphone("TR_next_mic")))
	again := captureLease(t, cw.svc, cw, room, b.LeaseID)
	require.Equal(t, b.LeaseID, again.LeaseID, "a speaker joining while the lease lives is leased under it")
	require.Equal(t, b.MediaIdentity, again.MediaIdentity)
	require.Equal(t, []string{"TR_next_mic"}, leasedIDs(again))

	cw.clock.Advance(11 * time.Second)
	_, err = publishUnder(cw.svc, cw, b, spoken(b, hostMic, 0, 16000))
	require.ErrorContains(t, err, "processing_tracks_changed", "past the grace the departed speech is refused")
}

// TestWithdrawalStillRotates: the rotation rule. A seat withdrawing its safety choice ends
// the lease at once and disconnects the old sampler, because withdrawal is the guarantee a
// worker loses media it lost authority for; adding text tone withdraws nothing and does not
// rotate. The lease finds a withdrawal itself too: a revoked sign-in of a seat still in the
// call.
func TestWithdrawalStillRotates(t *testing.T) {
	cw, k, host, start, _ := transcribedProcessingFixture(t, 30)
	if cw == nil {
		return
	}
	ctx := context.Background()
	room := start.Call.ID
	hostID := admissionOf(t, cw, host)
	cw.media.setPresent(room, person(hostID, microphone("TR_host_mic"), camera("TR_host_cam")))
	consentProcessing(t, cw, host, true, false)
	b := captureLease(t, cw.svc, cw, room, "")
	require.Equal(t, []string{"TR_host_cam", "TR_host_mic"}, leasedIDs(b))

	consentProcessing(t, cw, host, true, true)
	require.Equal(t, b.LeaseID, journalOf(t, cw, room).Lease.ID, "a choice that withdraws nothing leaves the lease alone")
	insights := captureLease(t, cw.svc, cw, room, b.LeaseID)
	require.Equal(t, b.LeaseID, insights.LeaseID)
	require.Equal(t, b.MediaIdentity, insights.MediaIdentity)
	require.True(t, leasedTrack(t, insights, "TR_host_mic").InsightsAllowed)
	require.Greater(t, leasedTrack(t, insights, "TR_host_mic").Epoch, leasedTrack(t, b, "TR_host_mic").Epoch, "a changed track takes a new epoch without rotating the room")
	require.False(t, samplerRemoved(cw, room, b.MediaIdentity))

	consentProcessing(t, cw, host, false, true)
	require.Empty(t, journalOf(t, cw, room).Lease.ID, "a safety withdrawal ends the lease at once")
	require.True(t, samplerRemoved(cw, room, b.MediaIdentity), "and disconnects the sampler that held the camera")
	_, err := publishUnder(cw.svc, cw, insights, spoken(insights, leasedTrack(t, insights, "TR_host_mic"), 0, 16000))
	require.ErrorContains(t, err, "processing_lease_expired")
	rotated := captureLease(t, cw.svc, cw, room, insights.LeaseID)
	require.NotEqual(t, insights.LeaseID, rotated.LeaseID)
	require.NotEqual(t, insights.MediaIdentity, rotated.MediaIdentity)
	require.Equal(t, []string{"TR_host_mic"}, leasedIDs(rotated))
	require.Greater(t, leasedTrack(t, rotated, "TR_host_mic").Epoch, insights.Revision, "after a rotation every track carries a new epoch")

	cred, err := cw.svc.store.credentialByID(ctx, cw.owner, "", k.result.Credentials[0].ID)
	require.NoError(t, err)
	require.NoError(t, cw.svc.store.updateCredential(ctx, cw.owner, "", *cred, map[string]any{"revokedAt": versionStamp(cw.clock.Now())}, cw.clock.Now()))
	_, err = cw.svc.processingLease(ctx, cw.ref, room, "operator", rotated.LeaseID, false, 100)
	require.ErrorContains(t, err, "processing_no_consent")
	require.Empty(t, journalOf(t, cw, room).Lease.ID)
	require.True(t, samplerRemoved(cw, room, rotated.MediaIdentity), "a seat in the call that lost its sign-in is a withdrawal the lease finds itself")
}

// TestVisualLimitDropsOnlyVisualTracks: design section 3, "speech is not refused because of
// the ten-visual-source limit". Eleven unmuted visual sources with consent: the lease holds
// every microphone and no visual track, says why, and refuses nothing; back under the limit
// the visual tracks return and the microphones are untouched.
func TestVisualLimitDropsOnlyVisualTracks(t *testing.T) {
	cw, _, host, start, _ := transcribedProcessingFixture(t, 30)
	if cw == nil {
		return
	}
	ctx := context.Background()
	room := start.Call.ID
	hostID := admissionOf(t, cw, host)
	guest, guestID := captureGuest(t, cw.svc, cw, start, "Guest")
	consentProcessing(t, cw, host, true, false)
	consentProcessing(t, cw, guest, true, false)
	hostTracks := []MediaTrack{microphone("TR_host_mic")}
	for n := 0; n < 6; n++ {
		hostTracks = append(hostTracks, camera(fmt.Sprintf("TR_host_cam_%d", n)))
	}
	guestTracks := []MediaTrack{microphone("TR_guest_mic")}
	for n := 0; n < 5; n++ {
		source := "camera"
		if n%2 == 0 {
			source = "screen_share"
		}
		guestTracks = append(guestTracks, MediaTrack{SID: fmt.Sprintf("TR_guest_visual_%d", n), Source: source})
	}
	cw.media.setPresent(room, person(hostID, hostTracks...), person(guestID, guestTracks...))
	b, err := cw.svc.processingLease(ctx, cw.ref, room, "operator", "", false, 100)
	require.NoError(t, err, "the visual limit never refuses speech")
	requireEpochsWithinRevision(t, b)
	require.Equal(t, []string{"TR_guest_mic", "TR_host_mic"}, leasedIDs(b))
	for _, track := range b.Tracks {
		require.False(t, track.SafetyAllowed)
	}
	require.Equal(t, "processing_visual_capacity", journalOf(t, cw, room).Reason)
	status, err := cw.svc.SessionCall(ctx, host)
	require.NoError(t, err)
	require.Equal(t, "processing_visual_capacity", status.Processing.Reason)
	require.True(t, status.Processing.Active)

	cw.media.setPresent(room, person(hostID, hostTracks[:6]...), person(guestID, guestTracks...))
	back := captureLease(t, cw.svc, cw, room, b.LeaseID)
	require.Equal(t, b.LeaseID, back.LeaseID)
	require.Len(t, back.Tracks, 12)
	require.Equal(t, leasedTrack(t, b, "TR_host_mic").Epoch, leasedTrack(t, back, "TR_host_mic").Epoch)
	require.Equal(t, leasedTrack(t, b, "TR_guest_mic").Epoch, leasedTrack(t, back, "TR_guest_mic").Epoch)
	require.Empty(t, journalOf(t, cw, room).Reason)
}

// TestPublishChecksTheTracksOwnEpoch: a publish carrying another track's epoch is refused;
// one whose revision is older than the room counter but whose track is unchanged is accepted;
// a revision cannot vouch for a track generation newer than itself; and receipts follow the
// track's own epoch, so the same segment under a newer revision is a duplicate.
func TestPublishChecksTheTracksOwnEpoch(t *testing.T) {
	cw, _, host, start, _ := transcribedProcessingFixture(t, 30)
	if cw == nil {
		return
	}
	ctx := context.Background()
	room := start.Call.ID
	hostID := admissionOf(t, cw, host)
	cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")))
	first := captureLease(t, cw.svc, cw, room, "")
	hostMic := leasedTrack(t, first, "TR_host_mic")
	_, guestID := captureGuest(t, cw.svc, cw, start, "Guest")
	cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")), person(guestID, microphone("TR_guest_mic")))
	second := captureLease(t, cw.svc, cw, room, first.LeaseID)
	guestMic := leasedTrack(t, second, "TR_guest_mic")
	require.NotEqual(t, hostMic.Epoch, guestMic.Epoch)
	require.Greater(t, second.Revision, first.Revision)

	forged := spoken(second, hostMic, 0, 16000)
	forged.Epoch, forged.SegmentID = guestMic.Epoch, fmtSegment(guestMic.Epoch, 0, 16000)
	_, err := publishUnder(cw.svc, cw, second, forged)
	require.ErrorContains(t, err, "processing_authority_changed", "another track's epoch is refused")

	out, err := cw.svc.processingPublish(ctx, cw.ref, room, "operator", first.LeaseID, first.Revision, spoken(first, hostMic, 0, 16000))
	requirePublished(t, out, err, "an older revision publishes for its unchanged track")
	_, err = cw.svc.processingPublish(ctx, cw.ref, room, "operator", second.LeaseID, first.Revision, spoken(second, guestMic, 0, 16000))
	require.ErrorContains(t, err, "processing_authority_changed", "a revision cannot vouch for a newer track generation")
	_, err = cw.svc.processingPublish(ctx, cw.ref, room, "operator", second.LeaseID, second.Revision+1, spoken(second, guestMic, 0, 16000))
	require.ErrorContains(t, err, "processing_lease_expired", "no revision beyond the room counter")
	again, err := publishUnder(cw.svc, cw, second, spoken(second, hostMic, 0, 16000))
	require.NoError(t, err)
	require.Equal(t, "duplicate", again["status"], "receipts are keyed by the track's own epoch")
	out, err = publishUnder(cw.svc, cw, second, spoken(second, guestMic, 0, 16000))
	requirePublished(t, out, err, "the new track's own epoch")
}

// TestLeaseAndPublishAcrossReplicas: design section 10. The renewal is granted on replica A;
// a guest joins and a segment is published on replica B, which holds none of A's state; the
// next renewal is on B. One lease id, one sampler, nobody's track rotates, and the segment is
// accepted once.
func TestLeaseAndPublishAcrossReplicas(t *testing.T) {
	cw, _, host, start, media := transcribedProcessingFixture(t, 30)
	if cw == nil {
		return
	}
	room := start.Call.ID
	replica := processingReplica(t, cw)
	hostID := admissionOf(t, cw, host)
	cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")))
	onA := captureLease(t, cw.svc, cw, room, "")
	hostMic := leasedTrack(t, onA, "TR_host_mic")

	_, guestID := captureGuest(t, replica, cw, start, "Guest on B")
	cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")), person(guestID, microphone("TR_guest_mic")))
	out, err := publishUnder(replica, cw, onA, spoken(onA, hostMic, 0, 16000))
	requirePublished(t, out, err, "B accepts a segment under the lease A granted")
	onB := captureLease(t, replica, cw, room, onA.LeaseID)
	require.Equal(t, onA.LeaseID, onB.LeaseID)
	require.Equal(t, onA.MediaIdentity, onB.MediaIdentity)
	require.Equal(t, hostMic.Epoch, leasedTrack(t, onB, "TR_host_mic").Epoch, "the join on B rotated nobody's track")
	require.Equal(t, onA.Revision+1, leasedTrack(t, onB, "TR_guest_mic").Epoch)
	again, err := publishUnder(cw.svc, cw, onB, spoken(onB, leasedTrack(t, onB, "TR_host_mic"), 0, 16000))
	require.NoError(t, err)
	require.Equal(t, "duplicate", again["status"], "the receipt B wrote is what A reads")
	out, err = publishUnder(cw.svc, cw, onB, spoken(onB, leasedTrack(t, onB, "TR_guest_mic"), 0, 16000))
	requirePublished(t, out, err, "A accepts the guest B admitted")
	require.Len(t, media.packets, 2)
	require.False(t, samplerRemoved(cw, room, onA.MediaIdentity))
	// Task E5: each segment is saved once, under the room's receive sequence, whichever
	// replica took it; the duplicate on A saved nothing new.
	require.Equal(t, 2, savedSegmentVersions(t, cw, room))
	require.Equal(t, hostMic.TrackID, segmentAt(t, cw, room, 1).TrackID)
	require.Equal(t, "TR_guest_mic", segmentAt(t, cw, room, 2).TrackID)
}

// TestReturningTrackTakesANewEpoch: a track that leaves the lease and comes back carries a
// new epoch, never its old one (the worker restarts its sample positions at 0 for a new
// generation, and refuses a re-listed retiring track under its old epoch); after a rotation
// every track carries a new epoch; and every lease's revision is at least every epoch in it.
func TestReturningTrackTakesANewEpoch(t *testing.T) {
	cw, _, host, start, _ := transcribedProcessingFixture(t, 30)
	if cw == nil {
		return
	}
	ctx := context.Background()
	room := start.Call.ID
	hostID := admissionOf(t, cw, host)
	consentProcessing(t, cw, host, true, false)
	cw.media.setPresent(room, person(hostID, microphone("TR_host_mic"), camera("TR_host_cam")))
	first := captureLease(t, cw.svc, cw, room, "")
	micEpoch, camEpoch := leasedTrack(t, first, "TR_host_mic").Epoch, leasedTrack(t, first, "TR_host_cam").Epoch

	cw.media.setPresent(room, person(hostID, microphone("TR_host_mic"), MediaTrack{SID: "TR_host_cam", Source: "camera", Muted: true}))
	mutedCam := captureLease(t, cw.svc, cw, room, first.LeaseID)
	require.Equal(t, []string{"TR_host_mic"}, leasedIDs(mutedCam), "a muted camera leaves the lease")
	cw.media.setPresent(room, person(hostID, microphone("TR_host_mic"), camera("TR_host_cam")))
	unmuted := captureLease(t, cw.svc, cw, room, mutedCam.LeaseID)
	require.Greater(t, leasedTrack(t, unmuted, "TR_host_cam").Epoch, camEpoch, "a returning camera takes a new epoch")
	require.Equal(t, mutedCam.Revision+1, leasedTrack(t, unmuted, "TR_host_cam").Epoch)

	cw.media.setPresent(room, person(hostID, camera("TR_host_cam")))
	gone := captureLease(t, cw.svc, cw, room, unmuted.LeaseID)
	require.Equal(t, []string{"TR_host_cam"}, leasedIDs(gone))
	require.Len(t, journalOf(t, cw, room).Departed, 1)
	cw.media.setPresent(room, person(hostID, microphone("TR_host_mic"), camera("TR_host_cam")))
	returned := captureLease(t, cw.svc, cw, room, gone.LeaseID)
	require.Equal(t, first.LeaseID, returned.LeaseID)
	require.Greater(t, leasedTrack(t, returned, "TR_host_mic").Epoch, micEpoch, "a returning microphone takes a new epoch, never its old one")
	require.Equal(t, leasedTrack(t, unmuted, "TR_host_cam").Epoch, leasedTrack(t, returned, "TR_host_cam").Epoch)
	require.Empty(t, journalOf(t, cw, room).Departed, "the returning generation supersedes its departed one")

	reset, err := cw.svc.processingLease(ctx, cw.ref, room, "operator", returned.LeaseID, true, 100)
	require.NoError(t, err)
	requireEpochsWithinRevision(t, reset)
	require.NotEqual(t, returned.LeaseID, reset.LeaseID)
	require.NotEqual(t, returned.MediaIdentity, reset.MediaIdentity)
	require.Len(t, reset.Tracks, 2)
	for _, track := range reset.Tracks {
		require.Greater(t, track.Epoch, returned.Revision, "after a rotation every track carries a new epoch")
	}
}

// TestLeftSpeakerStillLeasedIsAccepted: a transcript for a microphone still in the current
// lease whose seat has just left, or whose publication vanished, is accepted (the lease is
// at most 30 seconds old, ProcessingSpeechGrace); the same is refused after a removal of
// words, a revoked grant or a host stop, which are withdrawals.
func TestLeftSpeakerStillLeasedIsAccepted(t *testing.T) {
	cw, _, host, start, media := transcribedProcessingFixture(t, 30)
	if cw == nil {
		return
	}
	cleanupDelegationTestRows(t, cw)
	ctx := context.Background()
	room := start.Call.ID
	hostID := admissionOf(t, cw, host)
	guest, guestID := captureGuest(t, cw.svc, cw, start, "Guest")
	other, otherID := captureGuest(t, cw.svc, cw, start, "Other guest")
	owner := accountRegister(t, cw, newSoftwareAuthenticator(t))
	commerceVerified(t, cw, owner)
	token, grantID := guestAgentGrant(t, cw, owner, transcriptNoticeVersion)
	raw, err := cw.svc.Agent(ctx, cw.ref, token, approvedGuestAgent(t, cw, host, token, start, "capture-left-agent-01"))
	require.NoError(t, err)
	agentID := raw.(callrules.JoinResult).Identity
	cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")), person(guestID, microphone("TR_guest_mic")), person(otherID, microphone("TR_other_mic")), MediaParticipant{Identity: agentID, Kind: string(callrules.KindAgent), Tracks: []MediaTrack{microphone("TR_agent_mic")}})
	b := captureLease(t, cw.svc, cw, room, "")
	require.Equal(t, []string{"TR_agent_mic", "TR_guest_mic", "TR_host_mic", "TR_other_mic"}, leasedIDs(b), "an agent's microphone is leased on its grant's declaration, no processing scope")

	require.NoError(t, cw.svc.Leave(ctx, guest))
	out, err := publishUnder(cw.svc, cw, b, spoken(b, leasedTrack(t, b, "TR_guest_mic"), 0, 16000))
	requirePublished(t, out, err, "a speaker who just left is a departure")
	cw.media.setPresent(room, person(hostID), person(otherID, microphone("TR_other_mic")), MediaParticipant{Identity: agentID, Kind: string(callrules.KindAgent), Tracks: []MediaTrack{microphone("TR_agent_mic")}})
	out, err = publishUnder(cw.svc, cw, b, spoken(b, leasedTrack(t, b, "TR_host_mic"), 0, 16000))
	requirePublished(t, out, err, "a microphone whose publication vanished is a departure")

	require.NoError(t, cw.svc.Leave(ctx, other))
	removeWords(t, cw, room, other.KeyID)
	_, err = publishUnder(cw.svc, cw, b, spoken(b, leasedTrack(t, b, "TR_other_mic"), 0, 16000))
	require.ErrorContains(t, err, "processing_tracks_changed", "a removal of words is a withdrawal")

	_, err = cw.svc.Agent(ctx, cw.ref, token, callrules.AgentRequest{Action: "leave"})
	require.NoError(t, err)
	release, err := cw.svc.gates(ctx, accountGate(owner.result.Session.KeyID), delegationGate(grantID))
	require.NoError(t, err)
	d, err := cw.svc.store.delegation(memql.ContextWithFreshRead(ctx), cw.owner, "", grantID)
	require.NoError(t, err)
	d.State.RevokedAt = cw.clock.Now()
	err = cw.svc.store.saveDelegation(ctx, cw.owner, "", d, cw.clock.Now())
	release()
	require.NoError(t, err)
	_, err = publishUnder(cw.svc, cw, b, spoken(b, leasedTrack(t, b, "TR_agent_mic"), 0, 16000))
	require.ErrorContains(t, err, "processing_tracks_changed", "a revoked grant is a withdrawal")

	stopTranscript(t, cw, room)
	_, err = publishUnder(cw.svc, cw, b, spoken(b, leasedTrack(t, b, "TR_guest_mic"), 16000, 32000))
	require.ErrorContains(t, err, "processing_tracks_changed", "a host stop is a withdrawal")
	require.Len(t, media.packets, 2)
}

// TestSpeechJustBeforeTheEndIsKept: the end of a call is a departure for every speech track.
// For ProcessingSpeechGrace after the room ends, a transcript for a track of the final lease
// is accepted under the same lease id and owner, even after the lease expired; later it is
// refused; camera and text-tone results after the end are refused at once.
func TestSpeechJustBeforeTheEndIsKept(t *testing.T) {
	cw, _, host, start, media := transcribedProcessingFixture(t, 30)
	if cw == nil {
		return
	}
	room := start.Call.ID
	hostID := admissionOf(t, cw, host)
	_, guestID := captureGuest(t, cw.svc, cw, start, "Guest")
	consentProcessing(t, cw, host, true, true)
	cw.media.setPresent(room, person(hostID, microphone("TR_host_mic"), camera("TR_host_cam")), person(guestID, microphone("TR_guest_mic")))
	b := captureLease(t, cw.svc, cw, room, "")
	hostMic, guestMic := leasedTrack(t, b, "TR_host_mic"), leasedTrack(t, b, "TR_guest_mic")
	out, err := publishUnder(cw.svc, cw, b, spoken(b, hostMic, 0, 16000))
	requirePublished(t, out, err, "the call is open")

	cw.clock.Advance(10 * time.Second)
	require.NoError(t, cw.act(host, callrules.HostEnd, ""))
	cw.clock.Advance(25 * time.Second)
	require.False(t, cw.clock.Now().Before(time.Unix(b.ExpiresAt, 0)), "the final lease has expired")
	last := spoken(b, hostMic, 16000, 32000)
	out, err = publishUnder(cw.svc, cw, b, last)
	requirePublished(t, out, err, "words in flight when the call ended are kept")
	out, err = publishUnder(cw.svc, cw, b, spoken(b, guestMic, 0, 16000))
	requirePublished(t, out, err, "every track of the final lease drains")
	_, err = publishUnder(cw.svc, cw, b, toneOf(last))
	require.Error(t, err, "no text tone after the end")
	_, err = publishUnder(cw.svc, cw, b, glimpse(b, leasedTrack(t, b, "TR_host_cam"), cw.clock.Now()))
	require.Error(t, err, "no camera result after the end")

	cw.clock.Advance(6 * time.Second)
	_, err = publishUnder(cw.svc, cw, b, spoken(b, hostMic, 32000, 48000))
	require.Error(t, err, "31 seconds after the end, the grace is over")
	require.Len(t, media.packets, 1, "after the end nobody is in the call to receive a caption")
}

// TestSpeechGraceCountsFromWhenTheEndWasWritten: the final speech grace counts from when a
// call's end was written, not from the settlement cutoff the room records (final engine
// review M1). A host who leaves with a firm wrap-up has the call ended by the reconcile pass at
// its first run after the deadline, which deletes the media room and records the DEADLINE as
// the room's endedAt, up to a pass interval earlier. A transcript the worker drains from the
// final lease six seconds after that end was written is still accepted and saved, under a
// lease that had already expired; thirty-one seconds after the end was written it is refused.
func TestSpeechGraceCountsFromWhenTheEndWasWritten(t *testing.T) {
	cw, _, host, start, _ := transcribedProcessingFixture(t, 30)
	if cw == nil {
		return
	}
	ctx := context.Background()
	room := start.Call.ID
	hostID := admissionOf(t, cw, host)
	_, guestID := captureGuest(t, cw.svc, cw, start, "Guest")
	cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")), person(guestID, microphone("TR_guest_mic")))
	b := captureLease(t, cw.svc, cw, room, "")
	ask := departureAsk(t, cw.svc, host, callrules.LeaveWrapUp, "wrap-up-grace-0001")
	require.NoError(t, cw.svc.LeaveWithOptions(ctx, host, ask))
	deadline := cw.clock.Now().Add(5 * time.Minute)
	cw.media.setPresent(room, person(guestID, microphone("TR_guest_mic")))
	for cw.clock.Now().Before(deadline.Add(-10 * time.Second)) {
		cw.clock.Advance(10 * time.Second)
		b = captureLease(t, cw.svc, cw, room, b.LeaseID)
	}
	guestMic := leasedTrack(t, b, "TR_guest_mic")

	// The pass runs 25 seconds after the deadline: it deletes the media room and ends the call,
	// recording the deadline as its end.
	cw.clock.Advance(35 * time.Second)
	written := cw.clock.Now()
	require.NoError(t, cw.svc.Reconcile(ctx))
	ended := mustProcessingRoom(t, cw, room)
	require.False(t, ended.open())
	require.Equal(t, callrules.EndReasonWrapUp, ended.EndReason)
	require.True(t, ended.EndedAt.Before(written.Add(-20*time.Second)), "the room records the wrap-up deadline as its end: %s, written at %s", ended.EndedAt, written)
	require.False(t, written.Before(time.Unix(b.ExpiresAt, 0)), "the final lease expired before the end was written")

	cw.clock.Advance(6 * time.Second)
	out, err := publishUnder(cw.svc, cw, b, spoken(b, guestMic, 0, 16000))
	requirePublished(t, out, err, "the guest's last words, drained six seconds after the end was written")
	require.NotNil(t, segmentAt(t, cw, room, 1), "and saved")

	cw.clock.Advance(25 * time.Second)
	_, err = publishUnder(cw.svc, cw, b, spoken(b, guestMic, 16000, 32000))
	require.ErrorContains(t, err, "processing_not_available", "31 seconds after the end was written, the grace is over")
	require.Nil(t, segmentAt(t, cw, room, 2))
}

// TestInsightsConsentNeedsTranscription: text tone reads the transcript's words, so it needs
// a transcribed Insights call whose transcript is open; and transcription is no longer a
// consent: a consent body naming it is refused as invalid by the strict decoders of the host
// and agent routes (component/server tests the routes themselves).
func TestInsightsConsentNeedsTranscription(t *testing.T) {
	t.Run("untranscribed", func(t *testing.T) {
		cw, _, host, start, _ := processingFixture(t, true)
		if cw == nil {
			return
		}
		ctx := context.Background()
		c, err := cw.svc.SessionCall(ctx, host)
		require.NoError(t, err)
		require.False(t, c.Processing.Capabilities.Transcription)
		require.False(t, c.Processing.Capabilities.Insights, "text tone is offered only in a transcribed call")
		req := callrules.HostActionRequest{Action: "processing_consent", Processing: &callrules.ProcessingConsentRequest{RoomID: start.Call.ID, Identity: c.Identity, Revision: c.Processing.Consent.Revision, Insights: true}}
		require.ErrorContains(t, cw.svc.Host(ctx, host, req), "processing_not_available")
		req.Processing.Safety = true
		require.ErrorContains(t, cw.svc.Host(ctx, host, req), "processing_not_available")
		safety := consentProcessing(t, cw, host, true, false)
		require.True(t, safety.Processing.Consent.Safety)
		require.False(t, safety.Processing.Consent.Insights)
	})

	t.Run("transcribed", func(t *testing.T) {
		cw, _, host, start, _ := transcribedProcessingFixture(t, 30)
		if cw == nil {
			return
		}
		ctx := context.Background()
		c := consentProcessing(t, cw, host, false, true)
		require.True(t, c.Processing.Consent.Insights)
		require.True(t, c.Processing.Capabilities.Insights)
		c = consentProcessing(t, cw, host, false, false)
		stopTranscript(t, cw, start.Call.ID)
		req := callrules.HostActionRequest{Action: "processing_consent", Processing: &callrules.ProcessingConsentRequest{RoomID: start.Call.ID, Identity: c.Identity, Revision: c.Processing.Consent.Revision, Insights: true}}
		require.ErrorContains(t, cw.svc.Host(ctx, host, req), "processing_not_available", "nothing is transcribed after a stop, so there is no text to read")
	})

	t.Run("a consent naming transcription is invalid", func(t *testing.T) {
		for _, body := range []struct {
			raw  string
			into any
		}{
			{`{"roomId":"room","identity":"seat","revision":"0","safety":true,"insights":false,"transcription":true}`, &callrules.ProcessingConsentRequest{}},
			{`{"action":"processing_consent","processing":{"roomId":"room","identity":"seat","revision":"0","safety":true,"transcription":true}}`, &callrules.AgentRequest{}},
		} {
			d := json.NewDecoder(strings.NewReader(body.raw))
			d.DisallowUnknownFields()
			require.Error(t, d.Decode(body.into), "the transports decode strictly, so transcription is an unknown field: %s", body.raw)
		}
	})
}

// TestProcessingStatusListsTranscribedSpeakers: in a transcribed call capabilities.transcription
// is true, and the speakers are the seats whose tracks the lease holds (final engine review M4
// and its ruling): every leased microphone's seat with transcription: true, one that never
// saved a processing choice (revision "0") included, and nobody before a lease holds their
// track. A processing choice shows from the renewal that leases it. After a host stop both
// capabilities are false, the stop ends the speech lease, and the next lease lists only the
// seat whose camera it holds for a safety choice.
func TestProcessingStatusListsTranscribedSpeakers(t *testing.T) {
	cw, _, host, start, _ := transcribedProcessingFixture(t, 30)
	if cw == nil {
		return
	}
	ctx := context.Background()
	room := start.Call.ID
	host, err := cw.svc.Session(ctx, cw.ref, host.Token)
	require.NoError(t, err)
	require.NotEmpty(t, host.SeatID)
	hostID := admissionOf(t, cw, host)
	guest, guestID := captureGuest(t, cw.svc, cw, start, "Guest")
	c, err := cw.svc.SessionCall(ctx, guest)
	require.NoError(t, err)
	status := c.Processing
	require.NotNil(t, status)
	require.True(t, status.Capabilities.Transcription)
	require.True(t, status.Capabilities.Insights)
	require.Equal(t, "0", status.Consent.Revision)
	require.Empty(t, status.Speakers, "no lease yet: nobody is listed until a lease holds their track")

	cw.media.setPresent(room, person(hostID, microphone("TR_host_mic"), camera("TR_host_cam")), person(guestID, microphone("TR_guest_mic")))
	b := captureLease(t, cw.svc, cw, room, "")
	require.Equal(t, []string{"TR_guest_mic", "TR_host_mic"}, leasedIDs(b))
	c, err = cw.svc.SessionCall(ctx, guest)
	require.NoError(t, err)
	require.ElementsMatch(t, []callrules.ProcessingSpeaker{
		{Seat: host.SeatID, Identity: hostID, ConsentRevision: "0", Transcription: true},
		{Seat: guest.SeatID, Identity: guestID, ConsentRevision: "0", Transcription: true},
	}, c.Processing.Speakers, "every leased microphone's seat is transcribed")

	chose := consentProcessing(t, cw, host, true, true)
	revision := chose.Processing.Consent.Revision
	b = captureLease(t, cw.svc, cw, room, b.LeaseID)
	require.Equal(t, []string{"TR_guest_mic", "TR_host_cam", "TR_host_mic"}, leasedIDs(b))
	c, err = cw.svc.SessionCall(ctx, guest)
	require.NoError(t, err)
	require.ElementsMatch(t, []callrules.ProcessingSpeaker{
		{Seat: host.SeatID, Identity: hostID, ConsentRevision: revision, Transcription: true, Insights: true},
		{Seat: guest.SeatID, Identity: guestID, ConsentRevision: "0", Transcription: true},
	}, c.Processing.Speakers, "the renewal lists the host's new choice, its microphone's earlier generation not beside it")

	require.NoError(t, cw.act(host, callrules.HostStopTranscription, ""))
	c, err = cw.svc.SessionCall(ctx, guest)
	require.NoError(t, err)
	require.False(t, c.Processing.Capabilities.Transcription)
	require.False(t, c.Processing.Capabilities.Insights)
	require.Empty(t, c.Processing.Speakers, "the stop ended the speech lease")
	b = captureLease(t, cw.svc, cw, room, "")
	require.Equal(t, []string{"TR_host_cam"}, leasedIDs(b))
	c, err = cw.svc.SessionCall(ctx, guest)
	require.NoError(t, err)
	require.Equal(t, []callrules.ProcessingSpeaker{{Seat: host.SeatID, Identity: hostID, ConsentRevision: revision}}, c.Processing.Speakers, "after a stop nobody's speech is transcribed; the host's safety choice still lists it")
}

// credentialReads counts the reads of each named calls credential (callsCredentialById) that
// pass through it, and passes every statement on: how a test sees whose sign-in a decision
// asked about.
type credentialReads struct {
	Engine
	mu    sync.Mutex
	reads map[string]int
}

func (e *credentialReads) Execute(ctx context.Context, query string) (any, error) {
	if strings.Contains(query, "callsCredentialById(") {
		e.mu.Lock()
		for id := range e.reads {
			if strings.Contains(query, id) {
				e.reads[id]++
			}
		}
		e.mu.Unlock()
	}
	return e.Engine.Execute(ctx, query)
}

// counted is the test's Service over a store whose engine counts the reads of the given
// credentials (credentialReads); the same media, gates and clock, nothing else changed.
func counted(cw *callWorld, credentials ...string) (*Service, *credentialReads) {
	store := *cw.svc.store
	reads := &credentialReads{Engine: store.engine, reads: map[string]int{}}
	for _, id := range credentials {
		reads.reads[id] = 0
	}
	store.engine = reads
	service := *cw.svc
	service.store = &store
	return &service, reads
}

// TestProcessingStatusListsTheLeasesSpeakers: final engine review M4 and its ruling. A session
// poll works out only the asking seat's own authority: in a call of three signed-in seats it
// reads no other seat's sign-in, however many are in the call, so a poll costs the same in a
// room of three or of a hundred. Its speakers are the live lease's tracks, one speaker per seat
// with its media identity, consent revision, transcription and text tone, and every speech
// track that departed the lease within the grace, so a speaker who just left keeps their last
// captions. A seat is listed once a lease holds its track, and a departed speaker leaves the
// list when its grace ends.
func TestProcessingStatusListsTheLeasesSpeakers(t *testing.T) {
	cw, _, host, start, _ := transcribedProcessingFixture(t, 30)
	if cw == nil {
		return
	}
	ctx := context.Background()
	room := start.Call.ID
	host, err := cw.svc.Session(ctx, cw.ref, host.Token)
	require.NoError(t, err)
	hostID := admissionOf(t, cw, host)
	signedIn := func(name string) callrules.Session {
		t.Helper()
		k := accountRegister(t, cw, newSoftwareAuthenticator(t))
		res, sess, err := cw.svc.Join(ctx, cw.ref, k.result.Session, callrules.JoinBody{Token: start.Call.GuestToken, Name: name, Confirm: agreed})
		require.NoError(t, err)
		require.Equal(t, callrules.OutcomeAdmit, res.Outcome)
		return sess
	}
	guest, other := signedIn("Guest"), signedIn("Other guest")
	guestID, otherID := admissionOf(t, cw, guest), admissionOf(t, cw, other)
	credentialOf := func(seat string) string {
		t.Helper()
		id := memql.BareShortId(rowString(cw.row(seatConcept, seat), "credentialId"))
		require.NotEmpty(t, id, "seat %s is signed in", seat)
		return id
	}
	hostCredential, guestCredential, otherCredential := credentialOf(host.SeatID), credentialOf(guest.SeatID), credentialOf(other.SeatID)
	svc, reads := counted(cw, hostCredential, guestCredential, otherCredential)
	// poll is the guest's session poll, and how many times it read the guest's own sign-in.
	poll := func(why string) (*callrules.ProcessingStatus, int) {
		t.Helper()
		reads.mu.Lock()
		for id := range reads.reads {
			reads.reads[id] = 0
		}
		reads.mu.Unlock()
		c, err := svc.SessionCall(ctx, guest)
		require.NoError(t, err, why)
		require.NotNil(t, c.Processing, why)
		reads.mu.Lock()
		defer reads.mu.Unlock()
		require.Zero(t, reads.reads[hostCredential], "%s: a poll reads no other seat's sign-in", why)
		require.Zero(t, reads.reads[otherCredential], "%s: a poll reads no other seat's sign-in", why)
		return c.Processing, reads.reads[guestCredential]
	}

	// No worker has leased the room for longer than a lease lives: the asking seat, whose
	// speech is transcribed, is told so, from its own authority alone.
	cw.clock.Advance(processingTTL + time.Second)
	status, ownWithoutLease := poll("no lease yet")
	require.Equal(t, "processing_worker_unavailable", status.Reason)
	require.Empty(t, status.Speakers, "nobody is listed before a lease holds their track")

	tone := consentProcessing(t, cw, guest, false, true).Processing.Consent.Revision
	cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")), person(guestID, microphone("TR_guest_mic")), person(otherID, mutedMicrophone("TR_other_mic")))
	b := captureLease(t, cw.svc, cw, room, "")
	require.Equal(t, []string{"TR_guest_mic", "TR_host_mic", "TR_other_mic"}, leasedIDs(b))
	status, ownWithLease := poll("a lease")
	require.True(t, status.Active)
	require.Empty(t, status.Reason)
	require.Equal(t, ownWithLease+1, ownWithoutLease, "the asking seat's authority is worked out once, and only to tell it no worker holds a lease")
	speakers := []callrules.ProcessingSpeaker{
		{Seat: guest.SeatID, Identity: guestID, ConsentRevision: tone, Transcription: true, Insights: true},
		{Seat: host.SeatID, Identity: hostID, ConsentRevision: "0", Transcription: true},
		{Seat: other.SeatID, Identity: otherID, ConsentRevision: "0", Transcription: true},
	}
	require.ElementsMatch(t, speakers, status.Speakers, "the lease's tracks, a muted microphone and one that never saved a choice included")

	// The other guest leaves: the renewal moves their microphone to Departed, and they stay
	// listed for the grace, so their last captions still show.
	require.NoError(t, cw.svc.Leave(ctx, other))
	cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")), person(guestID, microphone("TR_guest_mic")))
	cw.clock.Advance(10 * time.Second)
	b = captureLease(t, cw.svc, cw, room, b.LeaseID)
	require.Equal(t, []string{"TR_guest_mic", "TR_host_mic"}, leasedIDs(b))
	status, _ = poll("a departure within the grace")
	require.ElementsMatch(t, speakers, status.Speakers)

	// Past the grace the departed speaker is gone from the list.
	for range 3 {
		cw.clock.Advance(11 * time.Second)
		b = captureLease(t, cw.svc, cw, room, b.LeaseID)
	}
	status, _ = poll("past the grace")
	require.ElementsMatch(t, speakers[:2], status.Speakers)
}

// TestLeaseRotatesOnWithdrawalWithOtherTracksRemaining: the guarantee rotation exists for.
// When an admission still in the room loses authority it held while other tracks stay
// leased, the renewal does not update the lease in place: it rotates (a new lease id and
// sampler identity, the old sampler disconnected, every remaining track a new epoch),
// because only a new sampler guarantees the worker stops receiving the withdrawn media.
func TestLeaseRotatesOnWithdrawalWithOtherTracksRemaining(t *testing.T) {
	rotated := func(t *testing.T, cw *callWorld, room string, before processingBundle, remaining []string) {
		t.Helper()
		after := captureLease(t, cw.svc, cw, room, before.LeaseID)
		require.NotEqual(t, before.LeaseID, after.LeaseID, "a withdrawal rotates the lease")
		require.NotEqual(t, before.MediaIdentity, after.MediaIdentity, "and its sampler identity")
		require.True(t, samplerRemoved(cw, room, before.MediaIdentity), "the old sampler is disconnected")
		require.Equal(t, remaining, leasedIDs(after))
		for _, track := range after.Tracks {
			require.Greater(t, track.Epoch, before.Revision, "every remaining track takes a new epoch")
		}
	}

	t.Run("revoked sign-in", func(t *testing.T) {
		cw, k, host, start, _ := transcribedProcessingFixture(t, 30)
		if cw == nil {
			return
		}
		ctx := context.Background()
		room := start.Call.ID
		hostID := admissionOf(t, cw, host)
		_, guestID := captureGuest(t, cw.svc, cw, start, "Guest")
		cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")), person(guestID, microphone("TR_guest_mic")))
		b := captureLease(t, cw.svc, cw, room, "")
		require.Equal(t, []string{"TR_guest_mic", "TR_host_mic"}, leasedIDs(b))
		cred, err := cw.svc.store.credentialByID(ctx, cw.owner, "", k.result.Credentials[0].ID)
		require.NoError(t, err)
		require.NoError(t, cw.svc.store.updateCredential(ctx, cw.owner, "", *cred, map[string]any{"revokedAt": versionStamp(cw.clock.Now())}, cw.clock.Now()))
		rotated(t, cw, room, b, []string{"TR_guest_mic"})
	})

	t.Run("revoked grant", func(t *testing.T) {
		cw, _, host, start, _ := transcribedProcessingFixture(t, 30)
		if cw == nil {
			return
		}
		cleanupDelegationTestRows(t, cw)
		ctx := context.Background()
		room := start.Call.ID
		hostID := admissionOf(t, cw, host)
		owner := accountRegister(t, cw, newSoftwareAuthenticator(t))
		commerceVerified(t, cw, owner)
		token, grantID := guestAgentGrant(t, cw, owner, transcriptNoticeVersion)
		raw, err := cw.svc.Agent(ctx, cw.ref, token, approvedGuestAgent(t, cw, host, token, start, "capture-rotate-agent-01"))
		require.NoError(t, err)
		agentID := raw.(callrules.JoinResult).Identity
		cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")), MediaParticipant{Identity: agentID, Kind: string(callrules.KindAgent), Tracks: []MediaTrack{microphone("TR_agent_mic")}})
		b := captureLease(t, cw.svc, cw, room, "")
		require.Equal(t, []string{"TR_agent_mic", "TR_host_mic"}, leasedIDs(b))
		release, err := cw.svc.gates(ctx, accountGate(owner.result.Session.KeyID), delegationGate(grantID))
		require.NoError(t, err)
		d, err := cw.svc.store.delegation(memql.ContextWithFreshRead(ctx), cw.owner, "", grantID)
		require.NoError(t, err)
		d.State.RevokedAt = cw.clock.Now()
		err = cw.svc.store.saveDelegation(ctx, cw.owner, "", d, cw.clock.Now())
		release()
		require.NoError(t, err)
		rotated(t, cw, room, b, []string{"TR_host_mic"})
	})

	t.Run("stopped transcription with a camera still leased", func(t *testing.T) {
		cw, _, host, start, _ := transcribedProcessingFixture(t, 30)
		if cw == nil {
			return
		}
		room := start.Call.ID
		hostID := admissionOf(t, cw, host)
		_, guestID := captureGuest(t, cw.svc, cw, start, "Guest")
		consentProcessing(t, cw, host, true, false)
		cw.media.setPresent(room, person(hostID, microphone("TR_host_mic"), camera("TR_host_cam")), person(guestID, microphone("TR_guest_mic")))
		b := captureLease(t, cw.svc, cw, room, "")
		require.Equal(t, []string{"TR_guest_mic", "TR_host_cam", "TR_host_mic"}, leasedIDs(b))
		stopTranscript(t, cw, room)
		rotated(t, cw, room, b, []string{"TR_host_cam"})
	})
}

// TestDrainingSamplerLosesItsExemptionWhenTheLeaseExpires: a drained lease keeps its sampler
// exempt from reconciliation only until the lease itself expires, which is at most the grace;
// past that a reconciliation pass disconnects it, while the departed speech stays publishable
// to the end of its own grace.
func TestDrainingSamplerLosesItsExemptionWhenTheLeaseExpires(t *testing.T) {
	cw, _, host, start, _ := transcribedProcessingFixture(t, 30)
	if cw == nil {
		return
	}
	ctx := context.Background()
	room := start.Call.ID
	hostID := admissionOf(t, cw, host)
	guest, guestID := captureGuest(t, cw.svc, cw, start, "Guest")
	cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")), person(guestID, microphone("TR_guest_mic")))
	b := captureLease(t, cw.svc, cw, room, "")
	guestMic := leasedTrack(t, b, "TR_guest_mic")

	cw.clock.Advance(5 * time.Second)
	require.NoError(t, cw.svc.Leave(ctx, guest))
	cw.media.setPresent(room, person(hostID))
	_, err := cw.svc.processingLease(ctx, cw.ref, room, "operator", b.LeaseID, false, 100)
	require.ErrorContains(t, err, "processing_no_consent")
	exempt, err := cw.svc.processingSampler(ctx, *mustProcessingRoom(t, cw, room), b.MediaIdentity)
	require.NoError(t, err)
	require.True(t, exempt, "the drained lease lives, so its sampler is exempt")
	// The sampler connects through the signalling boundary, as a real one does, and only
	// then shows in the media room; the signalling audit judges it by the same exemption.
	signal, err := cw.svc.BeginMediaSignal(ctx, b.MediaToken)
	require.NoError(t, err)
	require.NoError(t, signal.Confirm(ctx))
	cw.media.setPresent(room, person(hostID), MediaParticipant{Identity: b.MediaIdentity})
	cw.reconcile()
	require.False(t, samplerRemoved(cw, room, b.MediaIdentity), "reconciliation leaves a draining sampler connected")

	cw.clock.Advance(26 * time.Second)
	exempt, err = cw.svc.processingSampler(ctx, *mustProcessingRoom(t, cw, room), b.MediaIdentity)
	require.NoError(t, err)
	require.False(t, exempt, "the lease expired: the exemption ends with it, inside the departed speech's grace")
	cw.reconcile()
	require.True(t, samplerRemoved(cw, room, b.MediaIdentity), "reconciliation disconnects the sampler once its lease expired")
	out, err := publishUnder(cw.svc, cw, b, spoken(b, guestMic, 0, 16000))
	requirePublished(t, out, err, "the departed speech's own grace has not ended")
}

// TestOwnChoiceChangeKeepsSpeechInFlight: a person's own processing choice does not cut their
// speech. Saving a text-tone choice changes the microphone's consent revision, so the next
// renewal gives it a new epoch in place; its prior generation moves to Departed for the grace,
// so a transcript of it still in flight is accepted, and refused once the grace is over.
func TestOwnChoiceChangeKeepsSpeechInFlight(t *testing.T) {
	cw, _, host, start, _ := transcribedProcessingFixture(t, 30)
	if cw == nil {
		return
	}
	room := start.Call.ID
	hostID := admissionOf(t, cw, host)
	cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")))
	first := captureLease(t, cw.svc, cw, room, "")
	before := leasedTrack(t, first, "TR_host_mic")

	consentProcessing(t, cw, host, false, true)
	renewed := captureLease(t, cw.svc, cw, room, first.LeaseID)
	require.Equal(t, first.LeaseID, renewed.LeaseID)
	after := leasedTrack(t, renewed, "TR_host_mic")
	require.Greater(t, after.Epoch, before.Epoch, "the changed microphone takes a new epoch in place")
	require.True(t, after.InsightsAllowed)
	j := journalOf(t, cw, room)
	require.Len(t, j.Departed, 1)
	require.Equal(t, before, j.Departed[0].Track, "the prior generation stays publishable")

	cw.clock.Advance(10 * time.Second)
	out, err := publishUnder(cw.svc, cw, renewed, spoken(first, before, 0, 16000))
	requirePublished(t, out, err, "a transcript of the prior generation still in flight is kept")
	out, err = publishUnder(cw.svc, cw, renewed, spoken(renewed, after, 0, 16000))
	requirePublished(t, out, err, "the new generation keeps its own receipts")
	_, err = publishUnder(cw.svc, cw, renewed, toneOf(spoken(first, before, 0, 16000)))
	require.Error(t, err, "only transcripts drain")
	cw.clock.Advance(21 * time.Second)
	_, err = publishUnder(cw.svc, cw, renewed, spoken(first, before, 16000, 32000))
	require.ErrorContains(t, err, "processing_tracks_changed", "past the grace the prior generation is refused")
}

// TestProcessingRefusesDepartedTextTone: the departed guard alone (the final engine review's
// E4 row). Only transcripts have a grace: a text-tone result for a speech generation that
// departed the lease is refused processing_tracks_changed, even when that generation carried
// text tone, so the consent check (processing_not_consented) cannot be what refuses it. The
// guard refuses before the speaker's seat is read: a service whose seat reads fail refuses the
// result for the guard's reason and never reaches the read. The same generation's transcript
// is still accepted within its grace.
func TestProcessingRefusesDepartedTextTone(t *testing.T) {
	cw, _, host, start, _ := transcribedProcessingFixture(t, 30)
	if cw == nil {
		return
	}
	ctx := context.Background()
	room := start.Call.ID
	hostID := admissionOf(t, cw, host)
	guest, guestID := captureGuest(t, cw.svc, cw, start, "Guest")
	consentProcessing(t, cw, guest, false, true)
	cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")), person(guestID, microphone("TR_guest_mic")))
	b := captureLease(t, cw.svc, cw, room, "")
	guestMic := leasedTrack(t, b, "TR_guest_mic")
	require.True(t, guestMic.InsightsAllowed, "the guest's microphone carries text tone")
	said := spoken(b, guestMic, 0, 16000)
	out, err := publishUnder(cw.svc, cw, b, said)
	requirePublished(t, out, err, "the guest speaks while in the call")

	require.NoError(t, cw.svc.Leave(ctx, guest))
	cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")))
	renewed := captureLease(t, cw.svc, cw, room, b.LeaseID)
	require.Equal(t, []string{"TR_host_mic"}, leasedIDs(renewed))
	j := journalOf(t, cw, room)
	require.Len(t, j.Departed, 1)
	require.True(t, j.Departed[0].Track.InsightsAllowed, "the departed generation carried text tone")

	failing, broken := failingService(cw, "callsSeatById")
	_, err = publishUnder(failing, cw, renewed, toneOf(said))
	require.ErrorContains(t, err, "processing_tracks_changed", "text tone has no grace")
	require.Zero(t, broken.failures, "the departed guard refused it before the seat was read")

	out, err = publishUnder(cw.svc, cw, renewed, spoken(renewed, guestMic, 16000, 32000))
	requirePublished(t, out, err, "the departed generation's transcript is still accepted within the grace")
}

// TestSafetyWithdrawalRotatesOnlyWithALeasedCamera: the consent route rotates the lease on a
// safety withdrawal only when the withdrawing admission holds a leased camera or screen. With
// none leased (a muted camera is not) nothing it could receive is withdrawn: the consent is
// saved and the lease and its sampler are left alone.
func TestSafetyWithdrawalRotatesOnlyWithALeasedCamera(t *testing.T) {
	t.Run("no leased camera", func(t *testing.T) {
		cw, _, host, start, _ := transcribedProcessingFixture(t, 30)
		if cw == nil {
			return
		}
		room := start.Call.ID
		hostID := admissionOf(t, cw, host)
		consentProcessing(t, cw, host, true, false)
		cw.media.setPresent(room, person(hostID, microphone("TR_host_mic"), MediaTrack{SID: "TR_host_cam", Source: "camera", Muted: true}))
		b := captureLease(t, cw.svc, cw, room, "")
		require.Equal(t, []string{"TR_host_mic"}, leasedIDs(b), "a muted camera is not leased")
		withdrawn := consentProcessing(t, cw, host, false, false)
		require.False(t, withdrawn.Processing.Consent.Safety, "the withdrawal is saved")
		require.Equal(t, b.LeaseID, journalOf(t, cw, room).Lease.ID, "no leased camera, no rotation")
		require.False(t, samplerRemoved(cw, room, b.MediaIdentity))
		renewed := captureLease(t, cw.svc, cw, room, b.LeaseID)
		require.Equal(t, b.LeaseID, renewed.LeaseID)
		require.Equal(t, b.MediaIdentity, renewed.MediaIdentity)
	})

	t.Run("leased camera", func(t *testing.T) {
		cw, _, host, start, _ := transcribedProcessingFixture(t, 30)
		if cw == nil {
			return
		}
		room := start.Call.ID
		hostID := admissionOf(t, cw, host)
		consentProcessing(t, cw, host, true, false)
		cw.media.setPresent(room, person(hostID, microphone("TR_host_mic"), camera("TR_host_cam")))
		b := captureLease(t, cw.svc, cw, room, "")
		require.Equal(t, []string{"TR_host_cam", "TR_host_mic"}, leasedIDs(b))
		consentProcessing(t, cw, host, false, false)
		require.Empty(t, journalOf(t, cw, room).Lease.ID, "a leased camera's withdrawal ends the lease at once")
		require.True(t, samplerRemoved(cw, room, b.MediaIdentity))
	})
}
