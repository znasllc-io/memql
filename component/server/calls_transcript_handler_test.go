package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
)

// calls_transcript_handler_test.go -- the transcript's wire on the calls routes (design
// 2026-11-29-transcripts sections 1, 2 and 7, decision 3; Tasks E5 and E6): the host's stop is
// a host control that names the call and nothing else; a seat's session carries `transcript`
// with the same shape on the human and the agent routes; the history route's transcript
// actions and the agent route's transcript action carry exactly their own fields and answer
// the transcript under `transcript`; and a history row names its transcript's status. The
// Callkey client reads all of them.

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
	agentResult, err := h.agentReply(view)
	require.NoError(t, err)
	agent := agentResult.(callsAgentSessionReply)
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
	agentNoneResult, err := h.agentReply(calls.SeatCall{})
	require.NoError(t, err)
	agentNone, err := json.Marshal(agentNoneResult)
	require.NoError(t, err)
	require.NotContains(t, string(agentNone), `"transcript"`)
}

// transcriptHistoryHTTP answers every history action with a transcript, as the service's
// transcript actions do, and records each request as it reached the service.
type transcriptHistoryHTTP struct {
	*historyHTTPService
}

func (s *transcriptHistoryHTTP) HistoryAction(ctx context.Context, sess calls.Session, req calls.HistoryActionRequest) (calls.HistoryActionResult, error) {
	if _, err := s.historyHTTPService.HistoryAction(ctx, sess, req); err != nil {
		return calls.HistoryActionResult{}, err
	}
	return calls.HistoryActionResult{Transcript: &calls.HistoryTranscript{Status: "available", Lines: []calls.TranscriptLine{{Sequence: 1, At: "2026-11-30T12:00:00Z", Speaker: "Ada", Text: "Hello"}}, Cursor: "2"}}, nil
}

// TestTranscriptHistoryActionsKeepTheirFields: the history route's four transcript actions
// (Task E6) reach the service with exactly the fields the Callkey app sends -- the entry id, a
// page's cursor, the address, the acknowledgment -- and their answer is the transcript object
// under `transcript`, never an empty body. A field no action takes is refused 400 before the
// service is asked. A history row carries its transcript's summary when it has one, and no
// `transcript` key otherwise.
func TestTranscriptHistoryActionsKeepTheirFields(t *testing.T) {
	r, base := historyHTTPRig(t)
	svc := &transcriptHistoryHTTP{historyHTTPService: base}
	r.h = NewCallsHandler(svc, slog.Default(), r.clock.now)
	id := strings.Repeat("a", 64)
	for _, body := range []map[string]any{
		{"action": "transcript_status", "id": id},
		{"action": "transcript_read", "id": id, "cursor": "201"},
		{"action": "transcript_email", "id": id, "email": "guest@example.test"},
		{"action": "transcript_remove", "id": id, "acknowledged": true},
	} {
		rec := r.post("/calls/history", callsJSON(t, body), r.secrets.hostSession)
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var wire map[string]any
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &wire))
		require.Equal(t, map[string]any{"status": "available", "removedParticipants": float64(0), "wordsRemoved": false, "cursor": "2", "lines": []any{map[string]any{"sequence": float64(1), "at": "2026-11-30T12:00:00Z", "speaker": "Ada", "text": "Hello"}}}, wire["transcript"])
	}
	require.Equal(t, []calls.HistoryActionRequest{
		{Action: "transcript_status", ID: id},
		{Action: "transcript_read", ID: id, Cursor: "201"},
		{Action: "transcript_email", ID: id, Email: "guest@example.test"},
		{Action: "transcript_remove", ID: id, Acknowledged: true},
	}, svc.actions)
	before := len(svc.actions)
	for _, body := range []string{
		`{"action":"transcript_read","id":"` + id + `","page":2}`,
		`{"action":"transcript_email","id":"` + id + `","email":"a@example.test","name":"Ada"}`,
		`{"action":"transcript_remove","id":"` + id + `","acknowledged":"yes"}`,
	} {
		require.Equal(t, http.StatusBadRequest, r.post("/calls/history", body, r.secrets.hostSession).Code, body)
	}
	require.Len(t, svc.actions, before)

	row, err := json.Marshal(calls.HistoryCall{ID: id, Title: "Review", Role: "guest", Status: "ended", Transcript: &calls.HistoryTranscriptSummary{Status: "pending", AvailableAt: "2026-11-30T12:10:00Z"}})
	require.NoError(t, err)
	require.Contains(t, string(row), `"transcript":{"status":"pending","availableAt":"2026-11-30T12:10:00Z"}`)
	plain, err := json.Marshal(calls.HistoryCall{ID: id, Title: "Review", Role: "guest", Status: "ended"})
	require.NoError(t, err)
	require.NotContains(t, string(plain), `"transcript"`)
}

// transcriptAgentFake records the agent route's requests as they reach the service and
// answers a transcript, as the service's transcript action does.
type transcriptAgentFake struct {
	*delegatedHandlerFake
	got []calls.AgentRequest
}

func (f *transcriptAgentFake) Agent(_ context.Context, _ calls.SiteRef, _ string, req calls.AgentRequest) (any, error) {
	f.got = append(f.got, req)
	return calls.HistoryActionResult{Transcript: &calls.HistoryTranscript{Status: "pending", AvailableAt: "2026-11-30T12:10:00Z"}}, nil
}

// TestAgentTranscriptActionCarriesItsEntryAndCursor: decision 3. The agent route's transcript
// action carries the history entry id and an optional cursor under `id` and `cursor`, reaches
// the service as written, and answers the transcript under `transcript`; any other field is
// refused 400 before the service is asked.
func TestAgentTranscriptActionCarriesItsEntryAndCursor(t *testing.T) {
	rig := newCallsRig(t)
	svc := &transcriptAgentFake{delegatedHandlerFake: &delegatedHandlerFake{callsFakeService: rig.svc}}
	h := NewCallsHandler(svc, nil, rig.clock.now)
	send := func(body string) *httptest.ResponseRecorder {
		t.Helper()
		req := httptest.NewRequest(http.MethodPost, "/calls/agent", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		for k, v := range rig.stamp {
			req.Header.Set(k, v)
		}
		req.Header.Set(memql.CallsAgentCredentialHeader, "grant."+rig.secrets.guestSession)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}
	id := strings.Repeat("b", 64)
	rec := send(callsJSON(t, map[string]any{"action": "transcript", "id": id, "cursor": "201"}))
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Equal(t, []calls.AgentRequest{{Action: "transcript", ID: id, Cursor: "201"}}, svc.got)
	var wire map[string]any
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &wire))
	require.Equal(t, map[string]any{"status": "pending", "availableAt": "2026-11-30T12:10:00Z", "removedParticipants": float64(0), "wordsRemoved": false}, wire["transcript"])
	require.Equal(t, http.StatusBadRequest, send(`{"action":"transcript","id":"`+id+`","page":1}`).Code)
	require.Len(t, svc.got, 1)
}
