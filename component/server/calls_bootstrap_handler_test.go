package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/calls"
)

func TestMachineBootstrapStartsWithoutCredentialAndDoesNotIssueCookie(t *testing.T) {
	rig := newCallsRig(t)
	svc := &delegatedHandlerFake{callsFakeService: rig.svc, result: calls.AgentBootstrapResult{Credential: "pending-secret", PollAfterMs: 2000}}
	handler := NewCallsHandler(svc, nil, rig.clock.now)
	req := httptest.NewRequest(http.MethodPost, "/calls/agent", strings.NewReader(`{"action":"bootstrap","name":"Kimi Code"}`))
	req.Header.Set("Content-Type", "application/json")
	for key, value := range rig.stamp {
		req.Header.Set(key, value)
	}
	req.AddCookie(&http.Cookie{Name: CallsCookieName, Value: rig.secrets.hostSession})
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	require.Equal(t, 1, svc.invoked)
	require.Empty(t, svc.token)
	require.Empty(t, response.Header().Get("Set-Cookie"))
	require.Contains(t, response.Body.String(), "pending-secret")
}

func TestMachineBootstrapStatusStillRequiresPendingCredential(t *testing.T) {
	rig := newCallsRig(t)
	svc := &delegatedHandlerFake{callsFakeService: rig.svc}
	handler := NewCallsHandler(svc, nil, rig.clock.now)
	req := httptest.NewRequest(http.MethodPost, "/calls/agent", strings.NewReader(`{"action":"bootstrap_status"}`))
	req.Header.Set("Content-Type", "application/json")
	for key, value := range rig.stamp {
		req.Header.Set(key, value)
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, req)
	require.Equal(t, http.StatusUnauthorized, response.Code)
	require.Zero(t, svc.invoked)
}

func TestAgentScheduledCallWithoutGuestInvitationOmitsQR(t *testing.T) {
	handler := &callsHandler{}
	result, err := handler.agentReply(calls.ScheduledCall{})
	require.NoError(t, err)
	require.Nil(t, result.(callsScheduledReply).GuestQR)
}
