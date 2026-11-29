package http

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/refresh"
	"github.com/znasllc-io/memql/component/identity/webauthn"
	"github.com/znasllc-io/memql/component/memql"
)

type callkeyBrowserEngine struct{ *passkeyLoginEngine }

func (e callkeyBrowserEngine) Execute(ctx context.Context, call string) (*memql.ExecuteResult, error) {
	if strings.Contains(call, "query authSessionByRefreshTokenHash(") && strings.Contains(call, refresh.HashRefreshToken("local-fixture-cookie")) {
		return e.nodes(map[string]any{"id": "fixture-session", "userId": passkeyTestUserId, "expiresAt": time.Now().Add(time.Hour).Format(time.RFC3339Nano)})
	}
	return e.passkeyLoginEngine.Execute(ctx, call)
}

func TestCallkeyApprovalRequiresLiveOSBrowserAndCurrentPasskey(t *testing.T) {
	a := newHTTPSoftwareAuthenticator(t)
	a.origin = "https://os.test"
	a.signCount = 1
	s, e := newPasskeyLoginServer(t, loginPasskeyRow(a, passkeyTestUserId, 0, true))
	e.user["active"] = true
	s.Store.Engine = callkeyBrowserEngine{e}
	c, err := s.webauthnCeremony()
	require.NoError(t, err)
	id, err := c.StartCallkeyRequest(webauthn.CallkeyHandoff{Action: "access", Origin: "https://calls.example", SiteID: "test-site"})
	require.NoError(t, err)
	token, _, err := s.Issuer.IssueAccessToken(identity.IssueInput{UserId: passkeyTestUserId, SessionId: "fixture-session"}, time.Now().UTC())
	require.NoError(t, err)
	post := func(handler http.HandlerFunc, origin, cookie string, body any) *httptest.ResponseRecorder {
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		req := httptest.NewRequest("POST", "https://os.test/auth/webauthn/callkey", bytes.NewReader(raw))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Origin", origin)
		req.AddCookie(&http.Cookie{Name: refreshCookieName, Value: cookie})
		w := httptest.NewRecorder()
		handler(w, req)
		return w
	}
	beginBody := map[string]string{"requestId": id}
	require.Equal(t, 403, post(s.handleCallkeyBegin, "https://calls.example", "local-fixture-cookie", beginBody).Code)
	require.Equal(t, 403, post(s.handleCallkeyBegin, "https://os.test", "", beginBody).Code)
	begin := post(s.handleCallkeyBegin, "https://os.test", "local-fixture-cookie", beginBody)
	require.Equal(t, 200, begin.Code, begin.Body.String())
	ch := decodeLoginBegin(t, begin)
	require.Equal(t, passkeyTestRPID, ch.RequestOptions.Response.RelyingPartyID)
	finishBody := WebAuthnLoginFinishRequest{ChallengeId: ch.ChallengeId, Credential: a.assert(ch.RequestOptions.Response.Challenge.String(), passkeyTestUserId)}
	finish := post(s.handleCallkeyFinish, "https://os.test", "local-fixture-cookie", finishBody)
	require.Equal(t, 200, finish.Code, finish.Body.String())
	require.Equal(t, "no-store", finish.Header().Get("Cache-Control"))
	var answer struct{ Grant, Origin string }
	require.NoError(t, json.Unmarshal(finish.Body.Bytes(), &answer))
	require.Equal(t, "https://calls.example", answer.Origin)
	h, err := c.TakeCallkeyGrant(answer.Grant)
	require.NoError(t, err)
	require.Equal(t, "op-1", h.UserID)
	require.NotEqual(t, 200, post(s.handleCallkeyFinish, "https://os.test", "local-fixture-cookie", finishBody).Code)
}
