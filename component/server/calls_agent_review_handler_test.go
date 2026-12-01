package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/calls"
)

// A host who has not passed the age check is told how many guest-agent requests
// wait for it, and nothing about them: the session reply carries the count as
// pendingAgentsAwaitingVerification and no pendingAgents. Zero is omitted, which
// the Callkey client relies on (it refuses a zero or fractional count).
func TestCallsSessionReplyCountsAgentRequestsAwaitingTheAgeCheck(t *testing.T) {
	h := &callsHandler{now: func() time.Time { return callsT0 }}
	host := calls.Session{Kind: calls.SessionHost, ExpiresAt: callsT0.Add(time.Hour)}
	reply := func(call calls.SeatCall) map[string]json.RawMessage {
		t.Helper()
		encoded, err := json.Marshal(h.sessionReply(host, call))
		require.NoError(t, err)
		var body map[string]json.RawMessage
		require.NoError(t, json.Unmarshal(encoded, &body))
		return body
	}
	waiting := reply(calls.SeatCall{Host: true, PendingAgentsAwaitingVerification: 2})
	require.JSONEq(t, `2`, string(waiting["pendingAgentsAwaitingVerification"]))
	require.NotContains(t, waiting, "pendingAgents")
	require.NotContains(t, reply(calls.SeatCall{Host: true}), "pendingAgentsAwaitingVerification")
}

func TestAgentReviewHostTransportBindsExactDigestAndRejectsMixedAuthority(t *testing.T) {
	rig := newCallsRig(t)
	valid := map[string]string{"action": "agent_approve", "requestId": strings.Repeat("a", 64), "reviewDigest": strings.Repeat("b", 64)}
	response := rig.post("/calls/host", callsJSON(t, valid), rig.secrets.hostSession)
	require.Equal(t, http.StatusNoContent, response.Code, response.Body.String())
	got := rig.svc.got[len(rig.svc.got)-1].host
	require.Equal(t, valid["requestId"], got.RequestID)
	require.Equal(t, valid["reviewDigest"], got.ReviewDigest)
	for _, mixed := range []map[string]string{
		{"action": "agent_approve", "requestId": valid["requestId"]},
		{"action": "agent_approve", "requestId": valid["requestId"], "reviewDigest": valid["reviewDigest"], "seat": "other-seat"},
		{"action": "lock", "requestId": valid["requestId"], "reviewDigest": valid["reviewDigest"]},
	} {
		before := len(rig.svc.got)
		response = rig.post("/calls/host", callsJSON(t, mixed), rig.secrets.hostSession)
		require.Equal(t, http.StatusBadRequest, response.Code)
		for _, call := range rig.svc.got[before:] {
			require.NotEqual(t, "Host", call.op)
		}
	}
}
