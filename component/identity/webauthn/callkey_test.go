package webauthn

import (
	"bytes"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCallkeyApprovalRequiresMatchingSignedInPlatformSubject(t *testing.T) {
	now := time.Now().UTC()
	backend := NewMemoryChallengeBackend()
	callsRP, err := New(Config{BaseURL: "https://callkey.memql.localhost", ChallengeBackend: backend, Now: func() time.Time { return now }})
	require.NoError(t, err)
	platformRP, err := New(Config{BaseURL: "https://identity.memql.localhost", UIOrigins: []string{"https://os.memql.localhost"}, ChallengeBackend: backend, Now: func() time.Time { return now }})
	require.NoError(t, err)
	authenticator := newSoftwareAuthenticator(t)
	row := storedRow(authenticator, "signed-in-owner", 0)
	request := func() string {
		t.Helper()
		handle, e := callsRP.StartCallkeyRequest(CallkeyHandoff{Action: "link", Origin: callsRP.Origin()})
		require.NoError(t, e)
		return handle
	}
	approve := func(handle, beginActor, finishActor, origin string) (CallkeyHandoff, error) {
		t.Helper()
		begin, _, err := platformRP.BeginCallkeyApproval(handle, beginActor)
		if err != nil {
			return CallkeyHandoff{}, err
		}
		assertion := authenticator.Assert(begin.Options.Response.Challenge.String(), platformRP.RPID(), origin, row.UserId)
		_, h, err := platformRP.FinishCallkeyApproval(begin.ChallengeId, finishActor, bytes.NewReader(assertion), resolverFor(row))
		return h, err
	}
	const osOrigin = "https://os.memql.localhost"
	_, err = approve(request(), row.UserId, "different-user", osOrigin)
	require.ErrorIs(t, err, ErrChallengeUserMismatch)
	_, err = approve(request(), "different-user", "different-user", osOrigin)
	require.ErrorIs(t, err, ErrChallengeUserMismatch)
	_, err = approve(request(), row.UserId, row.UserId, callsRP.Origin())
	require.Error(t, err)
	handle := request()
	h, err := approve(handle, "v1:identity:user:"+row.UserId, row.UserId, osOrigin)
	require.NoError(t, err)
	_, err = approve(handle, row.UserId, row.UserId, osOrigin)
	require.ErrorIs(t, err, ErrChallengeNotFound)
	grant, err := platformRP.IssueCallkeyGrant(h)
	require.NoError(t, err)
	redeemed, err := callsRP.TakeCallkeyGrant(grant)
	require.NoError(t, err)
	require.Equal(t, row.UserId, redeemed.UserID)
	_, err = callsRP.TakeCallkeyGrant(grant)
	require.ErrorIs(t, err, ErrChallengeNotFound)
	handle = request()
	now = now.Add(DefaultChallengeTTL)
	_, err = approve(handle, row.UserId, row.UserId, osOrigin)
	require.ErrorIs(t, err, ErrChallengeExpired)
}
