package server

import (
	"encoding/json"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/calls"
)

// calls_transcript_handler_test.go -- the transcript's wire on the calls routes (design
// 2026-11-29-transcripts sections 1 and 2; Task E5): the host's stop is a host control that
// names the call and nothing else, and a seat's session carries `transcript` with the same
// shape on the human and the agent routes. The Callkey client reads both.

// TestStopTranscriptionIsAHostControlOnTheCall: POST /host {"action":"stop_transcription"}
// reaches the service as that control; a body that also names a seat, a mailbox, a token, an
// identity or a title is refused 400 before the service is asked.
func TestStopTranscriptionIsAHostControlOnTheCall(t *testing.T) {
	rig := newCallsRig(t)
	response := rig.post("/calls/host", callsJSON(t, map[string]any{"action": calls.HostStopTranscription}), rig.secrets.hostSession)
	require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
	got := rig.svc.got[len(rig.svc.got)-1]
	require.Equal(t, "Host", got.op)
	require.Equal(t, calls.HostActionRequest{Action: calls.HostStopTranscription}, got.host)
	for _, extra := range []map[string]any{{"seat": "someone"}, {"email": "a@example.test"}, {"token": "t"}, {"identity": "i"}, {"title": "x"}} {
		body := map[string]any{"action": calls.HostStopTranscription}
		for k, v := range extra {
			body[k] = v
		}
		before := len(rig.svc.got)
		response = rig.post("/calls/host", callsJSON(t, body), rig.secrets.hostSession)
		require.Equal(t, http.StatusBadRequest, response.Code, "%v", extra)
		for _, call := range rig.svc.got[before:] {
			require.NotEqual(t, "Host", call.op, "a malformed stop reached the service: %v", extra)
		}
	}
}

// TestTranscriptStatusReachesHumanAndAgentReplies: the session's `transcript` is the
// service's status as it is, on both routes, under the wire names the client reads, and is
// absent for a call that is not transcribed.
func TestTranscriptStatusReachesHumanAndAgentReplies(t *testing.T) {
	h := &callsHandler{now: func() time.Time { return time.Unix(100, 0) }}
	status := &calls.TranscriptCallStatus{Status: "stopped", StoppedAt: "2026-11-30T12:00:00Z", HistoryID: "history-entry"}
	view := calls.SeatCall{Transcript: status}
	human := h.sessionReply(calls.Session{}, view)
	agent := h.agentReply(view).(callsAgentSessionReply)
	require.Equal(t, status, human.Transcript)
	require.Equal(t, status, agent.Transcript)
	for _, reply := range []any{human, agent} {
		raw, err := json.Marshal(reply)
		require.NoError(t, err)
		var wire map[string]any
		require.NoError(t, json.Unmarshal(raw, &wire))
		require.Equal(t, map[string]any{"status": "stopped", "stoppedAt": "2026-11-30T12:00:00Z", "historyId": "history-entry"}, wire["transcript"])
	}
	on, err := json.Marshal(h.sessionReply(calls.Session{}, calls.SeatCall{Transcript: &calls.TranscriptCallStatus{Status: "on", HistoryID: "history-entry"}}))
	require.NoError(t, err)
	require.Contains(t, string(on), `"transcript":{"status":"on","historyId":"history-entry"}`, "stoppedAt is absent while the transcript is on")
	none, err := json.Marshal(h.sessionReply(calls.Session{}, calls.SeatCall{}))
	require.NoError(t, err)
	require.NotContains(t, string(none), `"transcript"`)
	agentNone, err := json.Marshal(h.agentReply(calls.SeatCall{}))
	require.NoError(t, err)
	require.NotContains(t, string(agentNone), `"transcript"`)
}
