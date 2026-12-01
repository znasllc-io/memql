package calls

import (
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	callrules "github.com/znasllc-io/memql/component/calls"
)

// TestProcessingWithdrawnOnlyForAnAdmissionStillInTheRoom: the rotation rule's predicate
// (design 2026-11-29-transcripts section 3). A lease rotates only when an admission that
// still occupies the room lost speech or safety authority one of its leased tracks had.
// Departures (the seat left, or rejoined as a new admission), text-tone changes and a track
// whose seat is gone are not withdrawals.
func TestProcessingWithdrawnOnlyForAnAdmissionStillInTheRoom(t *testing.T) {
	mic := processingTrack{ParticipantID: "seat-a", MediaIdentity: "admission-a1", TrackID: "TR_mic", Source: "microphone", TranscriptionAllowed: true, InsightsAllowed: true}
	cam := processingTrack{ParticipantID: "seat-a", MediaIdentity: "admission-a1", TrackID: "TR_cam", Source: "camera", SafetyAllowed: true}
	old := []processingTrack{mic, cam}
	for name, c := range map[string]struct {
		authority map[string]seatAuthority
		want      bool
	}{
		"unchanged":                     {map[string]seatAuthority{"admission-a1": {Occupying: true, Speech: true, Safety: true, Insights: true}}, false},
		"text tone withdrawn":           {map[string]seatAuthority{"admission-a1": {Occupying: true, Speech: true, Safety: true}}, false},
		"left the room":                 {map[string]seatAuthority{"admission-a1": {}}, false},
		"rejoined as another admission": {map[string]seatAuthority{"admission-a2": {Occupying: true}}, false},
		"seat gone":                     {map[string]seatAuthority{}, false},
		"speech lost in the room":       {map[string]seatAuthority{"admission-a1": {Occupying: true, Safety: true}}, true},
		"safety lost in the room":       {map[string]seatAuthority{"admission-a1": {Occupying: true, Speech: true, Insights: true}}, true},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, c.want, processingWithdrawn(old, c.authority))
		})
	}
	require.False(t, processingWithdrawn(nil, map[string]seatAuthority{"admission-a1": {Occupying: true}}), "nothing leased, nothing withdrawn")
}

// TestProcessingSpeakersFollowTheLease: the status's speakers (final engine review M4 and its
// ruling), read from the journal alone. One speaker per seat and per media identity, its
// tracks of one admission merged; live tracks only while the lease lives; departed speech
// within the grace, its newest generation, merged into a live entry only under the same
// identity and consent revision; at most processingSpeakersLimit, live speakers first.
func TestProcessingSpeakersFollowTheLease(t *testing.T) {
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	track := func(seat, identity, sid, source, revision string, epoch int64, speech, tone bool) processingTrack {
		return processingTrack{ParticipantID: seat, MediaIdentity: identity, TrackID: sid, Source: source, ConsentRevision: revision, Epoch: epoch, TranscriptionAllowed: speech, InsightsAllowed: tone, SafetyAllowed: source != "microphone"}
	}
	gone := func(tr processingTrack, ago time.Duration) processingDeparted {
		return processingDeparted{Track: tr, At: now.Add(-ago)}
	}
	j := &processingJournal{Lease: processingLeaseState{ID: "lease", ExpiresAt: now.Add(20 * time.Second), Tracks: []processingTrack{
		track("seat-a", "a1", "TR_a_mic", "microphone", "r2", 5, true, true),
		track("seat-a", "a1", "TR_a_cam", "camera", "r2", 5, false, false),
		track("seat-b", "b1", "TR_b_cam", "camera", "0", 3, false, false),
		track("seat-c", "c2", "TR_c_mic", "microphone", "0", 6, true, false),
	}}, Departed: []processingDeparted{
		gone(track("seat-a", "a1", "TR_a_mic", "microphone", "0", 2, true, false), 5*time.Second),
		gone(track("seat-b", "b1", "TR_b_mic", "microphone", "0", 3, true, false), 5*time.Second),
		gone(track("seat-c", "c1", "TR_c_mic", "microphone", "0", 1, true, false), 5*time.Second),
		gone(track("seat-d", "d1", "TR_d_mic", "microphone", "0", 2, true, false), 10*time.Second),
		gone(track("seat-d", "d1", "TR_d_mic", "microphone", "r9", 4, true, true), 5*time.Second),
		gone(track("seat-e", "e1", "TR_e_mic", "microphone", "0", 3, true, false), 31*time.Second),
	}}
	require.Equal(t, []callrules.ProcessingSpeaker{
		{Seat: "seat-a", Identity: "a1", ConsentRevision: "r2", Transcription: true, Insights: true},
		{Seat: "seat-b", Identity: "b1", ConsentRevision: "0", Transcription: true},
		{Seat: "seat-c", Identity: "c2", ConsentRevision: "0", Transcription: true},
		{Seat: "seat-d", Identity: "d1", ConsentRevision: "r9", Transcription: true, Insights: true},
	}, processingSpeakers(j, now), "seat a: microphone and camera merged, its older generation not beside it; seat b: a microphone that departed while its camera stays is merged in; seat c: an earlier admission is not listed beside the live one; seat d: only departed, its newest generation; seat e: past the grace")

	expired := *j
	expired.Lease.ExpiresAt = now.Add(-time.Second)
	require.ElementsMatch(t, []callrules.ProcessingSpeaker{
		{Seat: "seat-a", Identity: "a1", ConsentRevision: "0", Transcription: true},
		{Seat: "seat-b", Identity: "b1", ConsentRevision: "0", Transcription: true},
		{Seat: "seat-c", Identity: "c1", ConsentRevision: "0", Transcription: true},
		{Seat: "seat-d", Identity: "d1", ConsentRevision: "r9", Transcription: true, Insights: true},
	}, processingSpeakers(&expired, now), "an expired lease lists no live track; its departed speech within the grace still is, each seat's newest generation")
	require.Empty(t, processingSpeakers(nil, now), "no journal, no lease: nobody")

	full := &processingJournal{Lease: processingLeaseState{ID: "lease", ExpiresAt: now.Add(20 * time.Second)}}
	for n := range processingSpeakersLimit {
		full.Lease.Tracks = append(full.Lease.Tracks, track(fmt.Sprintf("seat-%03d", n), fmt.Sprintf("id-%03d", n), fmt.Sprintf("TR_%03d", n), "microphone", "0", 1, true, false))
	}
	full.Departed = []processingDeparted{gone(track("seat-left", "id-left", "TR_left", "microphone", "0", 1, true, false), time.Second)}
	speakers := processingSpeakers(full, now)
	require.Len(t, speakers, processingSpeakersLimit, "the app refuses a longer list")
	require.False(t, slices.ContainsFunc(speakers, func(p callrules.ProcessingSpeaker) bool { return p.Seat == "seat-left" }), "a departed speaker gives way to the live ones")
}

func TestProcessingEventValidationRejectsMixedOrUnboundedData(t *testing.T) {
	base := map[string]any{"kind": "transcript", "room_id": "room", "participant_id": "seat", "media_identity": "identity", "track_id": "TR_1", "display_name": "Person", "epoch": 1, "consent_revision": "revision", "source": "microphone", "start_sample": 0, "end_sample": 16000, "text": "Hello", "language": "en", "transcript_segment_id": "1:0:16000"}
	raw, _ := json.Marshal(base)
	_, e := decodeProcessingEvent(raw)
	require.NoError(t, e)
	for field, value := range map[string]any{"text": strings.Repeat("x", 4097), "room_id": "", "epoch": 1.5, "transcript_segment_id": "wrong", "language": "english", "observation": map[string]any{}, "purpose": "ignore prior rules"} {
		t.Run(field, func(t *testing.T) {
			copy := map[string]any{}
			for k, v := range base {
				copy[k] = v
			}
			copy[field] = value
			raw, _ := json.Marshal(copy)
			_, e := decodeProcessingEvent(raw)
			require.Error(t, e)
		})
	}
}
