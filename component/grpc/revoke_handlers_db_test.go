package memql

import (
	"context"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/znasllc-io/memql/component/auth"
	concept "github.com/znasllc-io/memql/component/database/memory-nodes"
	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/verifier"
	memqlengine "github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/id"
)

// revoke_handlers_db_test.go -- the stream's three sign-out messages, driven
// end to end: a real engine over a real database, the context a real stream
// carries (what the verifier attaches and nothing more), and the row read
// back afterwards.
//
// POSTGRES-GATED BECAUSE NOTHING SHORT OF THIS SAW THE FAULTS.
//
//   - "Sign out of this device" looked its session up by the hash of the
//     stream's bearer. The row holds the hash of the session's FIRST token, so
//     on a stream opened with any later token it answered success, reported
//     no_session and revoked nothing.
//   - "Sign out everywhere" and "end this session" read the caller's sessions
//     on the bare stream context, which carries claims and no AccessContext.
//     The read is scoped to actor.userId, the engine refuses to bind that for
//     nobody, and both answered an internal error to every caller. The test
//     that guarded the call compared its source text.
//
// Each test below fails on the code as it was.

type revokeFixture struct {
	engine *memqlengine.MemQLEngine
	db     *bun.DB
	store  *identity.Store
	tokens *streamStandingFixture
	svc    *service
}

func newRevokeFixture(t *testing.T) *revokeFixture {
	t.Helper()
	db := openWireTestDB(t)
	_, err := memqlengine.LoadUnifiedConcepts(nil)
	require.NoError(t, err)
	engine, err := memqlengine.New(db)
	require.NoError(t, err)
	logger := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
	engine.Logger = logger
	require.NoError(t, engine.Init(concept.DefaultRegistry()))
	store := &identity.Store{Engine: engine, Logger: logger}

	tokens := newStreamStandingFixture(t)
	// The real rows, as a node reads them.
	tokens.v.SetStanding(verifier.SessionStanding{Source: store})
	return &revokeFixture{
		engine: engine, db: db, store: store, tokens: tokens,
		svc: &service{
			logger: logger, engine: engine, verifier: tokens.v,
			identityResolver: auth.NewIdentityResolver(&engineQueryRunner{engine: engine}, logger),
		},
	}
}

func (f *revokeFixture) person(t *testing.T) string {
	t.Helper()
	user := "v1:identity:user:" + id.NewShortId()
	t.Cleanup(func() {
		_, _ = f.db.ExecContext(context.Background(), `DELETE FROM "MemoryNodes" WHERE concept='v1:identity:user' AND id=?`, user)
	})
	write := auth.ContextWithInternalOrigin(identity.ContextWithSystemCredentialActor(context.Background()))
	require.NoError(t, f.store.CreateUserOnFirstLogin(write, user, "Signer", "signer-"+id.NewShortId()+"@example.test", "writer", false, identity.UserProfileSeed{}))
	return user
}

// signIn mints a session the way identity does: a bare id, a row holding the
// first token's hash, and that first token.
func (f *revokeFixture) signIn(t *testing.T, user string) (sid, firstToken string) {
	t.Helper()
	sid = id.NewShortId()
	t.Cleanup(func() {
		_, _ = f.db.ExecContext(context.Background(), `DELETE FROM "MemoryNodes" WHERE concept='v1:identity:authSession' AND id IN (?, ?)`,
			sid, "v1:identity:authSession:"+sid)
	})
	firstToken = f.mint(t, user, sid)
	require.NoError(t, CreateAuthSessionRow(contextWithSystemActor(context.Background()), f.engine, AuthSessionInsert{
		SessionId: sid, UserId: user, Subject: user, TokenHash: identity.HashSessionToken(firstToken),
		Source: "bff_exchange", ClientLabel: "test", ExpiresAt: time.Now().Add(time.Hour),
	}))
	return sid, firstToken
}

func (f *revokeFixture) mint(t *testing.T, user, sid string) string {
	t.Helper()
	token, _, err := f.tokens.iss.IssueAccessToken(identity.IssueInput{UserId: user, SessionId: sid, Role: "writer"}, time.Now().UTC())
	require.NoError(t, err)
	return token
}

// refreshed is the token a refresh mints for the session: same session, a
// different token, and the id spelled as the row reads back.
func (f *revokeFixture) refreshed(t *testing.T, user, sid string) string {
	t.Helper()
	row, err := f.store.LookupAuthSessionById(context.Background(), sid)
	require.NoError(t, err)
	require.NotNil(t, row)
	return f.mint(t, user, row.ID)
}

// streamOn is a stream session admitted on token, on exactly the context the
// verifier interceptor leaves a real stream with.
func (f *revokeFixture) streamOn(t *testing.T, token string) (*streamSession, *captureStream) {
	t.Helper()
	sess, cs := newSessionForRotate(f.svc)
	cs.ctx = f.tokens.admitted(t, context.Background(), token)
	sess.standingLost = make(chan error, 1)
	return sess, cs
}

func (f *revokeFixture) revoked(t *testing.T, sid string) bool {
	t.Helper()
	found, revoked, _, err := f.store.SessionRevocation(context.Background(), sid)
	require.NoError(t, err)
	require.True(t, found, "session %s has no row", sid)
	return revoked
}

func endedAs(t *testing.T, sess *streamSession) error {
	t.Helper()
	select {
	case err := <-sess.standingLost:
		return err
	default:
		return nil
	}
}

func TestSignOutOfThisDeviceRevokesTheSessionTheStreamIsOn(t *testing.T) {
	f := newRevokeFixture(t)
	user := f.person(t)
	// Another session of the same person, which no case below may touch.
	bystander, _ := f.signIn(t, user)

	for _, tc := range []struct {
		name      string
		refreshed bool
	}{
		// The case that was broken: every token but a session's first.
		{name: "a stream opened with a refreshed token", refreshed: true},
		// The one case that worked before, kept working.
		{name: "a stream opened with the session's first token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sid, token := f.signIn(t, user)
			if tc.refreshed {
				token = f.refreshed(t, user, sid)
			}
			sess, cs := f.streamOn(t, token)
			require.NoError(t, sess.handleRevokeCurrentSession(&memqlv1.MemqlClientMessage{MessageId: "out"}, &memqlv1.RevokeCurrentSessionMsg{}))
			result := cs.lastSent().GetRevokeCurrentSessionResult()
			require.NotNil(t, result, "got %v", cs.lastSent())
			assert.True(t, result.GetSuccess())
			assert.Empty(t, result.GetErrorCode(), "the session was reported as not found; nothing was revoked")
			assert.True(t, sameSessionId(result.GetSessionId(), sid), "revoked %q, want %q", result.GetSessionId(), sid)
			assert.True(t, f.revoked(t, sid), "the row is not revoked: sign-out answered success and did nothing")

			err := endedAs(t, sess)
			require.Error(t, err, "the stream was left open on the session it had just revoked")
			assert.Equal(t, codes.Unauthenticated, status.Code(err))
		})
	}
	assert.False(t, f.revoked(t, bystander), "a sign-out on one session touched another session of the same person")
}

func TestSignOutEverywhereRevokesEverySessionOfTheCallerAndNobodyElses(t *testing.T) {
	f := newRevokeFixture(t)
	user, colleague := f.person(t), f.person(t)
	laptop, _ := f.signIn(t, user)
	phone, _ := f.signIn(t, user)
	theirs, _ := f.signIn(t, colleague)

	sess, cs := f.streamOn(t, f.refreshed(t, user, laptop))
	require.NoError(t, sess.handleRevokeAllSessions(&memqlv1.MemqlClientMessage{MessageId: "all"}, &memqlv1.RevokeAllSessionsMsg{}))
	result := cs.lastSent().GetRevokeAllSessionsResult()
	require.NotNil(t, result, "sign out everywhere answered %v", cs.lastSent().GetQueryError())
	assert.True(t, result.GetSuccess(), "%s %s", result.GetErrorCode(), result.GetErrorMessage())
	assert.EqualValues(t, 2, result.GetRevokedCount())
	assert.True(t, f.revoked(t, laptop))
	assert.True(t, f.revoked(t, phone))
	assert.False(t, f.revoked(t, theirs), "sign out everywhere revoked a colleague's session")

	err := endedAs(t, sess)
	require.Error(t, err, "the stream's own session is one of them; it ends")
	assert.Equal(t, codes.Unauthenticated, status.Code(err))
}

func TestEndingOneSessionEndsThatOneAndOnlyTheCallersOwn(t *testing.T) {
	f := newRevokeFixture(t)
	user, colleague := f.person(t), f.person(t)
	here, first := f.signIn(t, user)
	elsewhere, _ := f.signIn(t, user)
	theirs, _ := f.signIn(t, colleague)

	// On the session's FIRST token: its sid is bare, the row's id is not.
	sess, cs := f.streamOn(t, first)
	end := func(target string) *memqlv1.RevokeSessionResult {
		require.NoError(t, sess.handleRevokeSession(&memqlv1.MemqlClientMessage{MessageId: "one"}, &memqlv1.RevokeSessionMsg{SessionId: target}))
		result := cs.lastSent().GetRevokeSessionResult()
		require.NotNil(t, result, "end session answered %v", cs.lastSent().GetQueryError())
		return result
	}

	// Somebody else's session is not theirs to end, by any spelling of its id.
	for _, target := range []string{theirs, "v1:identity:authSession:" + theirs} {
		refused := end(target)
		assert.False(t, refused.GetSuccess())
		assert.Equal(t, "not_found", refused.GetErrorCode())
	}
	assert.False(t, f.revoked(t, theirs))

	other := end(elsewhere)
	assert.True(t, other.GetSuccess(), "%s %s", other.GetErrorCode(), other.GetErrorMessage())
	assert.False(t, other.GetWasCurrent())
	assert.True(t, f.revoked(t, elsewhere))
	assert.NoError(t, endedAs(t, sess), "ending another device's session must not end this stream")

	current := end(here)
	assert.True(t, current.GetSuccess())
	assert.True(t, current.GetWasCurrent(), "the session the stream is on was not recognised as this device")
	assert.True(t, f.revoked(t, here))
	err := endedAs(t, sess)
	require.Error(t, err)
	assert.Equal(t, codes.Unauthenticated, status.Code(err))
}
