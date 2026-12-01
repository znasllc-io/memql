package memql

// A STREAM'S OWN SESSION AT FAN-OUT (client approval step 1,
// docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md).
//
// The fan-out decides each live event on a context of its own
// (component/memql subscriptionReadContext), which carries the stream's actor
// and no sign-in. Without the stream's session carried there, a person's own
// stream would be judged as a context that is not their session: by their
// stored role, read again for every window of events. rankScopeContext carries
// it (auth.CarryOwnSession) from the context a request on the stream gets
// (callerContext), and RotateAuth's reset of rankCtx carries the new actor's.
//
// The engine here has no database, which makes the difference visible: a
// stored role cannot be read on it, and a person the client boundary judges
// by one that failed is given no account at all, the primary account
// included. A person's own stream reads none and keeps the primary account.

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
)

const ownStreamPerson = "v1:identity:user:olga"

// signInReading is an identity resolver whose user rows all hold role.
func signInReading(role string) *auth.IdentityResolver {
	return auth.NewIdentityResolver(auth.QueryRunnerFunc(func(context.Context, string) (any, error) {
		return map[string]any{"role": role}, nil
	}), nil)
}

// ownStreamSession is a stream opened with claims, as the verifier interceptor
// leaves its context, subscribed to every graph event, with its caller
// resolved the way the first message resolves it (ensureAccess).
func ownStreamSession(t *testing.T, svc *service, claims map[string]any) (*streamSession, *recordingClientStream) {
	t.Helper()
	rec := newRecordingClientStream(auth.ContextWithClaims(context.Background(), claims))
	s := newTestStreamSession(svc, rec)
	s.subscriptions.Store("sub-1", &subscriptionInfo{
		kind:     memqlv1.SubscriptionKind_SUBSCRIPTION_KIND_GRAPH_EVENTS,
		patterns: []string{"graph.node.*.#"},
	})
	require.NotNil(t, s.ensureAccess(rec.Context()))
	return s, rec
}

// primaryFolder is a folder of the primary account that somebody else owns:
// the cluster-owner tier admits it to an owner, and the client boundary to a
// judged person whose allowed set holds the primary account.
func primaryFolder() eventForFanOut {
	return eventForFanOut{concept: "v1:library:folder", id: "v1:library:folder:f-self", row: map[string]any{
		"ownerUserId": "v1:identity:user:someone-else", "accountId": "self", "name": "Primary",
	}}
}

type eventForFanOut struct {
	concept, id string
	row         map[string]any
}

// delivered is how many notifications the stream sent for one event.
func delivered(t *testing.T, s *streamSession, rec *recordingClientStream, ev eventForFanOut) int {
	t.Helper()
	before := len(notificationsOf(t, rec))
	s.handleBusEvent(graphEvent(ev.concept, ev.id, ev.row))
	return len(notificationsOf(t, rec)) - before
}

// The stream a person's own sign-in opened is their own session when an event
// is admitted for it: the primary owner's folder of the primary account
// arrives. The same person on a stream whose actor was built from the token's
// claims (FallbackFromClaims, no sign-in mark) is judged by a stored role this
// engine cannot read, and the folder is withheld.
func TestAPersonsOwnStreamIsTheirOwnSessionAtFanOut(t *testing.T) {
	eng := newRealDSLEngine(t)
	claims := map[string]any{"sub": ownStreamPerson, "role": "owner"}

	own, rec := ownStreamSession(t, &service{logger: testLogger(), engine: eng, identityResolver: signInReading("owner")}, claims)
	require.True(t, auth.RoleIsOwnSession(auth.ContextWithAccess(own.rankScopeContext(), own.currentAccess())),
		"the fan-out's context does not carry the stream's own session")
	require.Equal(t, 1, delivered(t, own, rec, primaryFolder()), "a person's own stream withheld a folder of the primary account")

	fromClaims, rec := ownStreamSession(t, &service{logger: testLogger(), engine: eng}, claims)
	require.False(t, auth.RoleIsOwnSession(auth.ContextWithAccess(fromClaims.rankScopeContext(), fromClaims.currentAccess())),
		"control: an actor built from the token's claims is not the person's own session")
	require.Zero(t, delivered(t, fromClaims, rec, primaryFolder()), "control: a stored role that cannot be read gives nothing")
}

// RotateAuth swaps the stream's actor and clears its fan-out context, and the
// next event carries the NEW actor's session: the superseded context's
// session is the old actor's alone. A badge rotated in is never the person's
// own session, as a request on the stream would find.
func TestRotateAuthCarriesTheNewActorsOwnSession(t *testing.T) {
	issue, issueBadge, v := newRotateAuthFixtureWithBadge(t)
	eng := newRealDSLEngine(t)
	svc := &service{logger: testLogger(), engine: eng, identityResolver: signInReading("owner"), verifier: v}
	s, rec := ownStreamSession(t, svc, map[string]any{"sub": ownStreamPerson})

	before, first := s.rankScopeContext(), s.currentAccess()
	require.True(t, auth.RoleIsOwnSession(auth.ContextWithAccess(before, first)), "precondition: the stream's first actor is carried")

	rotate := func(token string) {
		t.Helper()
		require.NoError(t, s.handleRotateAuth(&memqlv1.MemqlClientMessage{MessageId: "rot"}, &memqlv1.RotateAuthMsg{AccessToken: token}))
		res := rec.snapshot()[len(rec.snapshot())-1].GetRotateAuthResult()
		require.NotNil(t, res)
		require.True(t, res.GetOk(), "%s", res.GetErrorDescription())
	}
	rotate(issue(ownStreamPerson, "olga@example.test", "owner"))
	after, second := s.rankScopeContext(), s.currentAccess()
	require.NotSame(t, first, second, "precondition: the rotation resolved a new actor")
	require.True(t, auth.RoleIsOwnSession(auth.ContextWithAccess(after, second)), "the rotated-in actor's own session is not carried")
	require.False(t, auth.RoleIsOwnSession(auth.ContextWithAccess(before, second)), "the superseded context vouches for the new actor")
	require.Equal(t, 1, delivered(t, s, rec, primaryFolder()), "the rotated stream withheld a folder of the primary account")

	rotate(issueBadge(ownStreamPerson, "owner", 5*time.Minute))
	require.False(t, auth.RoleIsOwnSession(auth.ContextWithAccess(s.rankScopeContext(), s.currentAccess())),
		"a badge rotated in was carried as the person's own session")
}
