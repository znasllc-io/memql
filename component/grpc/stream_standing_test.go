package memql

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/verifier"
)

// stream_standing_test.go -- an open stream, and a rotation on it, are judged
// by whether the credential still stands.
//
// These drive the stream's own handler and loop with a real verifier over a
// real signing key; only the two rows are stand-ins, so each state can be set
// exactly. The same paths over a real database, through a node's real chain
// and across two replicas, are in app/session_standing_replicas_db_test.go.

const (
	streamStandingUser    = "v1:identity:user:stream-standing"
	streamStandingSession = "stream-session-1"
)

// streamRows is the two rows the standing check reads.
type streamRows struct {
	mu         sync.Mutex
	revoked    map[string]bool
	epochs     map[string]int64
	unreadable error
	// failNext makes exactly that many of the next session reads fail, so a
	// test can script "two checks could not be made, then the rows came back"
	// without racing the timer it is testing.
	failNext     int
	sessionReads int
}

func newStreamRows() *streamRows {
	return &streamRows{
		revoked: map[string]bool{streamStandingSession: false},
		epochs:  map[string]int64{streamStandingUser: 0},
	}
}

func (r *streamRows) SessionRevocation(_ context.Context, sessionId string) (bool, bool, string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.sessionReads++
	if r.unreadable != nil {
		return false, false, "", r.unreadable
	}
	if r.failNext > 0 {
		r.failNext--
		return false, false, "", errors.New("blip")
	}
	revoked, found := r.revoked[sessionId]
	return found, revoked, "", nil
}

func (r *streamRows) PersonStanding(_ context.Context, userId string) (bool, int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.unreadable != nil {
		return false, 0, r.unreadable
	}
	epoch, found := r.epochs[userId]
	return found, epoch, nil
}

func (r *streamRows) set(change func(*streamRows)) {
	r.mu.Lock()
	defer r.mu.Unlock()
	change(r)
}

func (r *streamRows) reads() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.sessionReads
}

// streamStandingFixture is a real issuer and verifier whose standing checker
// reads streamRows.
type streamStandingFixture struct {
	iss  *identity.JWTIssuer
	v    *verifier.Verifier
	rows *streamRows
}

func newStreamStandingFixture(t *testing.T) *streamStandingFixture {
	t.Helper()
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	dir := t.TempDir()
	km, err := identity.NewKeyManager(dir, "")
	require.NoError(t, err)
	require.NoError(t, km.Load())
	iss, err := identity.NewJWTIssuer(km, identity.Config{Enabled: true, BaseURL: srv.URL, JWTAudience: "memql", KeyDir: dir})
	require.NoError(t, err)
	mux.Handle("/.well-known/jwks.json", jwksTestHandler(km))
	vcfg := verifier.Config{BaseURL: srv.URL, ExpectedAudience: "memql", JWKSRefreshInterval: time.Hour, JWKSFetchTimeout: 5 * time.Second}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	cache, err := verifier.NewJWKSCache(vcfg, logger)
	require.NoError(t, err)
	v, err := verifier.New(vcfg, cache, nil, logger)
	require.NoError(t, err)
	rows := newStreamRows()
	v.SetStanding(verifier.SessionStanding{Source: rows})
	return &streamStandingFixture{iss: iss, v: v, rows: rows}
}

// token mints a session token for the fixture's person at the given counter.
func (f *streamStandingFixture) token(t *testing.T, epoch int64) string {
	t.Helper()
	tok, _, err := f.iss.IssueAccessToken(identity.IssueInput{
		UserId: streamStandingUser, SessionId: streamStandingSession, Role: "admin", RevocationEpoch: epoch,
	}, time.Now().UTC())
	require.NoError(t, err)
	return tok
}

// admitted is the context a stream holds once the verifier has admitted it.
func (f *streamStandingFixture) admitted(t *testing.T, ctx context.Context, token string) context.Context {
	t.Helper()
	vc, err := f.v.VerifyBearer(ctx, token)
	require.NoError(t, err)
	return verifier.AttachToContext(ctx, vc)
}

// sessionOn builds a stream session admitted on token.
func (f *streamStandingFixture) sessionOn(t *testing.T, token string) (*streamSession, *captureStream) {
	t.Helper()
	sess, cs := newSessionForRotate(&service{verifier: f.v})
	cs.ctx = f.admitted(t, context.Background(), token)
	sess.standingLost = make(chan error, 1)
	return sess, cs
}

func rotate(t *testing.T, sess *streamSession, cs *captureStream, token string) *memqlv1.RotateAuthResult {
	t.Helper()
	require.NoError(t, sess.handleRotateAuth(&memqlv1.MemqlClientMessage{MessageId: "rotate"}, &memqlv1.RotateAuthMsg{AccessToken: token}))
	result := cs.lastSent().GetRotateAuthResult()
	require.NotNil(t, result)
	return result
}

// IN-STREAM ROTATION JUDGES A BEARER AS STREAM OPEN WOULD.
//
// It used to check the signature and nothing else, so the first token of a
// session revoked a minute earlier rotated in cleanly, and a stream could be
// kept alive on a revoked session for as long as its tokens lasted.
func TestRotateAuthRefusesABearerThatNoLongerStands(t *testing.T) {
	for _, tc := range []struct {
		name    string
		arrange func(*streamRows)
		code    string
	}{
		{"its session is revoked", func(r *streamRows) { r.revoked[streamStandingSession] = true }, "session_revoked"},
		{"its session has no row", func(r *streamRows) { delete(r.revoked, streamStandingSession) }, "session_not_found"},
		{"its person is not active", func(r *streamRows) { delete(r.epochs, streamStandingUser) }, "account_not_active"},
		{"it predates the person's role change", func(r *streamRows) { r.epochs[streamStandingUser] = 2 }, "token_revoked"},
		{"the rows cannot be read", func(r *streamRows) { r.unreadable = errors.New("connection reset") }, "session_check_unavailable"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStreamStandingFixture(t)
			sess, cs := newSessionForRotate(&service{verifier: f.v})
			sess.standingLost = make(chan error, 1)
			f.rows.set(tc.arrange)

			result := rotate(t, sess, cs, f.token(t, 0))
			assert.False(t, result.GetOk(), "a bearer that no longer stands was rotated in")
			assert.Equal(t, tc.code, result.GetError())
			assert.NotEmpty(t, result.GetErrorDescription())
			assert.Equal(t, "v1:identity:user:before-rotate", sess.identity.Subject, "a refused rotation changes nothing")
			assert.Nil(t, sess.credential, "a refused bearer must not become the stream's credential")
		})
	}

	t.Run("a bearer that stands is rotated in and becomes the credential", func(t *testing.T) {
		f := newStreamStandingFixture(t)
		sess, cs := newSessionForRotate(&service{verifier: f.v})
		result := rotate(t, sess, cs, f.token(t, 0))
		require.True(t, result.GetOk(), result.GetErrorDescription())
		require.NotNil(t, sess.currentCredential())
		assert.Equal(t, streamStandingSession, sess.currentSessionId())
	})
}

// A REFUSED ROTATION ENDS THE STREAM WHEN THE CREDENTIAL IN PLACE HAS GONE TOO.
//
// A revoked session is revoked for every token of it. The stream is running
// on an older token of the same session, so it does not wait for its timer.
func TestARefusedRotationEndsAStreamWhoseOwnCredentialNoLongerStands(t *testing.T) {
	f := newStreamStandingFixture(t)
	sess, cs := f.sessionOn(t, f.token(t, 0))
	f.rows.set(func(r *streamRows) { r.revoked[streamStandingSession] = true })

	result := rotate(t, sess, cs, f.token(t, 0))
	require.False(t, result.GetOk())
	select {
	case err := <-sess.standingLost:
		assert.Equal(t, codes.Unauthenticated, status.Code(err))
		assert.Contains(t, err.Error(), "session revoked")
	default:
		t.Fatal("the stream was left open on a session the rotation had just found revoked")
	}

	t.Run("an unreadable row at rotation ends nothing", func(t *testing.T) {
		f := newStreamStandingFixture(t)
		sess, cs := f.sessionOn(t, f.token(t, 0))
		f.rows.set(func(r *streamRows) { r.unreadable = errors.New("statement timeout") })
		result := rotate(t, sess, cs, f.token(t, 0))
		require.False(t, result.GetOk())
		select {
		case err := <-sess.standingLost:
			t.Fatalf("a check that could not be made ended the stream: %v", err)
		default:
		}
	})
}

// THE RE-CHECK ASKS ABOUT THE CREDENTIAL THE STREAM RUNS ON NOW.
//
// After a role change a client refreshes and rotates. The stream-open token
// is then behind the counter and the rotated one is not. A re-check that kept
// asking about the stream-open token would end every correctly rotated stream
// a few minutes after any role change.
func TestTheReCheckFollowsARotation(t *testing.T) {
	f := newStreamStandingFixture(t)
	sess, cs := f.sessionOn(t, f.token(t, 0))
	ctx := cs.Context()
	require.NoError(t, sess.standingOfCurrentCredential(ctx))

	// The person's role changes: the counter moves to 1.
	f.rows.set(func(r *streamRows) { r.epochs[streamStandingUser] = 1 })
	require.ErrorIs(t, sess.standingOfCurrentCredential(ctx), verifier.ErrTokenSuperseded,
		"the stream-open token is now behind the counter")

	// The client refreshes (a token minted at 1) and rotates it in.
	require.True(t, rotate(t, sess, cs, f.token(t, 1)).GetOk())
	assert.NoError(t, sess.standingOfCurrentCredential(ctx),
		"the stream now runs on the rotated token and stands; asking about the stream-open one would end it")
}

// runStream runs the real service loop over a stream nobody sends on, and
// returns the error it ends with.
func runStream(svc *service, cs *captureStream) <-chan error {
	done := make(chan error, 1)
	go func() { done <- svc.Stream(cs) }()
	return done
}

func awaitEnd(t *testing.T, done <-chan error, within time.Duration) error {
	t.Helper()
	select {
	case err := <-done:
		return err
	case <-time.After(within):
		t.Fatalf("the stream was still open after %s", within)
		return nil
	}
}

// generous is how long a test waits for something that takes milliseconds.
// The waits return as soon as the thing happens, so the bound only matters on
// a machine too busy to run a timer on time, where a tight one fails falsely.
const generous = 15 * time.Second

// staysOpenUntilRead waits until the rows have been read at least want times
// and fails if the stream ends first. It replaces "sleep, then count": how
// many checks fit in a fixed sleep depends on how busy the machine is.
func staysOpenUntilRead(t *testing.T, rows *streamRows, want int, done <-chan error) {
	t.Helper()
	deadline := time.Now().Add(generous)
	for rows.reads() < want {
		select {
		case err := <-done:
			t.Fatalf("the stream ended after %d read(s), before the %d the test waits for: %v", rows.reads(), want, err)
		case <-time.After(2 * time.Millisecond):
		}
		if time.Now().After(deadline) {
			t.Fatalf("the stream was re-checked %d time(s) in %s, want %d", rows.reads(), generous, want)
		}
	}
}

// AN OPEN STREAM ENDS WHEN ITS CREDENTIAL STOPS STANDING.
//
// The client here never sends anything: it subscribed and is listening, which
// is what most of an OS session's life looks like. Before this, nothing the
// server learned could end such a stream -- the loop only returned when the
// client spoke or hung up.
func TestAnOpenStreamEndsWhenItsCredentialNoLongerStands(t *testing.T) {
	for _, tc := range []struct {
		name    string
		change  func(*streamRows)
		message string
	}{
		{"its session is revoked", func(r *streamRows) { r.revoked[streamStandingSession] = true }, "session revoked"},
		{"its person's role changes", func(r *streamRows) { r.epochs[streamStandingUser] = 1 }, "token revoked"},
		{"its person is deactivated", func(r *streamRows) { delete(r.epochs, streamStandingUser) }, "account not active"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newStreamStandingFixture(t)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			cs := &captureStream{ctx: f.admitted(t, ctx, f.token(t, 0))}
			done := runStream(&service{verifier: f.v, standingInterval: 20 * time.Millisecond}, cs)

			// It stays open while the credential stands, across several checks.
			staysOpenUntilRead(t, f.rows, f.rows.reads()+3, done)

			f.rows.set(tc.change)
			err := awaitEnd(t, done, generous)
			assert.Equal(t, codes.Unauthenticated, status.Code(err))
			assert.Contains(t, err.Error(), tc.message)
		})
	}
}

// A CHECK THAT CANNOT BE MADE DOES NOT END THE STREAM AT ONCE, AND DOES IN THE
// END. One failed read must not make every client redial into a slow database;
// a stream nobody can check must not run on its last answer for ever.
func TestAnOpenStreamOutlivesOneUnreadableCheckButNotThree(t *testing.T) {
	f := newStreamStandingFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	cs := &captureStream{ctx: f.admitted(t, ctx, f.token(t, 0))}
	f.rows.set(func(r *streamRows) { r.unreadable = errors.New("too many connections") })
	started := f.rows.reads()
	done := runStream(&service{verifier: f.v, standingInterval: 40 * time.Millisecond}, cs)

	err := awaitEnd(t, done, generous)
	assert.Equal(t, codes.Unavailable, status.Code(err), "ended as a check that could not be made, never as a refused credential")
	assert.Equal(t, standingUncheckedLimit, f.rows.reads()-started, "it is retried up to the limit before the stream ends")

	t.Run("a read that comes back clears the count", func(t *testing.T) {
		f := newStreamStandingFixture(t)
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		cs := &captureStream{ctx: f.admitted(t, ctx, f.token(t, 0))}
		// Two checks in a row cannot be made: one short of the limit.
		short := standingUncheckedLimit - 1
		start := f.rows.reads()
		f.rows.set(func(r *streamRows) { r.failNext = short })
		done := runStream(&service{verifier: f.v, standingInterval: 20 * time.Millisecond}, cs)
		// ...then the rows come back and a check succeeds.
		staysOpenUntilRead(t, f.rows, start+short+2, done)
		// Two more failures. Had the earlier two still counted, this would be
		// four in a row and the stream would end; it does not, because a
		// check that succeeds clears the count.
		again := f.rows.reads()
		f.rows.set(func(r *streamRows) { r.failNext = short })
		staysOpenUntilRead(t, f.rows, again+short+2, done)
	})
}

// A stream the verifier did not admit has no session to re-check: an operator
// credential, a service account, an anonymous stream. It is never asked about
// and never ended by this.
func TestAStreamWithNoVerifiedCredentialIsNeverReChecked(t *testing.T) {
	f := newStreamStandingFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	// Claims on the context, as an operator-admitted stream has, and no
	// verified credential.
	cs := &captureStream{ctx: contextWithSystemActor(ctx)}
	f.rows.set(func(r *streamRows) { r.revoked[streamStandingSession] = true })
	before := f.rows.reads()
	done := runStream(&service{verifier: f.v, standingInterval: 15 * time.Millisecond}, cs)

	select {
	case err := <-done:
		t.Fatalf("a stream with no verified credential was ended: %v", err)
	case <-time.After(150 * time.Millisecond):
	}
	assert.Equal(t, before, f.rows.reads(), "nothing to ask about, so nothing is read")
	cancel()
	awaitEnd(t, done, generous)
}

// scriptedStream hands the loop a fixed sequence of client messages and then
// the end of the stream, recording what the server sent back.
type scriptedStream struct {
	captureStream
	inbox []*memqlv1.MemqlClientMessage
	next  int
}

func (s *scriptedStream) Recv() (*memqlv1.MemqlClientMessage, error) {
	if s.next < len(s.inbox) {
		msg := s.inbox[s.next]
		s.next++
		return msg, nil
	}
	return nil, io.EOF
}

// THE LOOP STILL DOES WHAT IT DID. Receiving moved to its own goroutine so the
// loop can end a stream; messages are still handled one at a time, in the
// order they arrived, and a client that closes its side still ends cleanly.
func TestTheStreamLoopHandlesMessagesInOrderAndEndsOnEOF(t *testing.T) {
	f := newStreamStandingFixture(t)
	stream := &scriptedStream{captureStream: captureStream{ctx: f.admitted(t, context.Background(), f.token(t, 0))}}
	for _, id := range []string{"m1", "m2", "m3", "m4", "m5"} {
		stream.inbox = append(stream.inbox, &memqlv1.MemqlClientMessage{
			MessageId: id,
			Payload:   &memqlv1.MemqlClientMessage_ClientHello{ClientHello: &memqlv1.ClientHello{}},
		})
	}
	require.NoError(t, (&service{verifier: f.v}).Stream(stream), "a client that closes its side ends the stream without an error")

	stream.mu.Lock()
	defer stream.mu.Unlock()
	require.Len(t, stream.sent, 5)
	for i, reply := range stream.sent {
		assert.Equal(t, stream.inbox[i].MessageId, reply.GetCorrelateTo(), "reply %d answers a different message", i)
		assert.NotNil(t, reply.GetServerHello())
	}
}

func TestSessionIdsAreComparedByTheirShortId(t *testing.T) {
	const short = "0b8f6f0e-4a55-4d0c-9a2e-3d3f0b6f7c11"
	canonical := "v1:identity:authSession:" + short
	assert.True(t, sameSessionId(short, canonical), "a first token carries the bare id and the row reads back canonical")
	assert.True(t, sameSessionId(canonical, short))
	assert.True(t, sameSessionId(canonical, canonical))
	assert.False(t, sameSessionId(short, "v1:identity:authSession:another"))
	assert.False(t, sameSessionId("", ""), "no session is not the same session as no session")
	assert.False(t, sameSessionId("", canonical))

	owned := []*authSessionSummary{{ID: canonical}, {ID: "v1:identity:authSession:other", RevokedAt: time.Now()}}
	assert.Same(t, owned[0], pickOwnedSession(owned, short))
	assert.Same(t, owned[1], pickOwnedSession(owned, "other"), "the per-device sign-out finds a revoked row too, to report it")
	assert.Nil(t, pickOwnedSession(owned, "not-mine"))
	assert.Same(t, owned[0], pickOwnedLiveSession(owned, short, time.Now()))
	assert.Nil(t, pickOwnedLiveSession(owned, "other", time.Now()), "a revoked row is not a live one")
}
