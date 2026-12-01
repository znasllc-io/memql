package calls

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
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
