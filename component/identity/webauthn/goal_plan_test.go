package webauthn

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/identity/goalproof"
)

func TestGoalPlanAssertionIsSessionAndPurposeBound(t *testing.T) {
	c, err := New(Config{BaseURL: testBaseURL})
	require.NoError(t, err)
	a := newSoftwareAuthenticator(t)
	row := storedRow(a, testUserId, 0)
	intent, err := goalproof.NewIntent(testUserId, "approval", strings.Repeat("a", 64), true)
	require.NoError(t, err)
	for _, tc := range []struct{ owner, session string }{{testUserId, "different-session"}, {"another-person", "session"}} {
		ch, err := c.BeginGoalPlanApproval(intent, "session")
		require.NoError(t, err)
		body := a.Assert(ch.Options.Response.Challenge.String(), testRPID, testOrigin, testUserId)
		_, _, err = c.FinishGoalPlanApproval(ch.ChallengeId, tc.owner, tc.session, bytes.NewReader(body), resolverFor(row))
		require.ErrorIs(t, err, ErrChallengeUserMismatch)
	}
	// A new challenge always requires user verification, even from the
	// very same authenticator that signed the person's previous login.
	ch, err := c.BeginGoalPlanApproval(intent, "session")
	require.NoError(t, err)
	a.flags &^= flagUserVerified
	response := a.Assert(ch.Options.Response.Challenge.String(), testRPID, testOrigin, testUserId)
	_, _, err = c.FinishGoalPlanApproval(ch.ChallengeId, testUserId, "session", bytes.NewReader(response), resolverFor(row))
	require.Error(t, err)
	a.flags |= flagUserVerified
	login, err := c.BeginLogin(OAuthContext{})
	require.NoError(t, err)
	body := a.Assert(login.Options.Response.Challenge.String(), testRPID, testOrigin, testUserId)
	_, _, err = c.FinishGoalPlanApproval(login.ChallengeId, testUserId, "session", bytes.NewReader(body), resolverFor(row))
	require.Error(t, err)
}
