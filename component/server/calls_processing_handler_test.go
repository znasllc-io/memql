package server

import (
	"github.com/stretchr/testify/require"
	"net/http"
	"testing"
)

// The processing body carries this admission's two choices, safety checks and text tone.
// Transcription is not a consent (design 2026-11-29-transcripts sections 2 and 3: the call's
// setting, agreed to at join), so a body naming it is refused like any unknown field.
func TestProcessingConsentTransportBindsAdmissionAndRejectsMixedAuthority(t *testing.T) {
	rig := newCallsRig(t)
	body := map[string]any{"action": "processing_consent", "processing": map[string]any{"roomId": "room", "identity": "current-admission", "revision": "0", "safety": true, "insights": false}}
	response := rig.post("/calls/host", callsJSON(t, body), rig.secrets.hostSession)
	require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
	got := rig.svc.got[len(rig.svc.got)-1].host
	require.NotNil(t, got.Processing)
	require.Equal(t, "current-admission", got.Processing.Identity)
	require.True(t, got.Processing.Safety)
	transcription := map[string]any{"roomId": "room", "identity": "current-admission", "revision": "0", "safety": true, "transcription": true, "insights": false}
	for _, bad := range []map[string]any{{"action": "processing_consent"}, {"action": "processing_consent", "processing": body["processing"], "seat": "someone-else"}, {"action": "lock", "processing": body["processing"]}, {"action": "processing_consent", "processing": map[string]any{"roomId": "room", "identity": "identity", "revision": "0", "otherSeat": "not-mine"}}, {"action": "processing_consent", "processing": transcription}} {
		before := len(rig.svc.got)
		response = rig.post("/calls/host", callsJSON(t, bad), rig.secrets.hostSession)
		require.Equal(t, http.StatusBadRequest, response.Code)
		for _, call := range rig.svc.got[before:] {
			require.NotEqual(t, "Host", call.op)
		}
	}
}
