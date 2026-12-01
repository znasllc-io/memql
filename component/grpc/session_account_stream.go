package memql

// session_account_stream.go -- THE SESSION'S ACCOUNT, BOUND TO EVERY REQUEST
// A PERSON'S STREAM MAKES (account switching, Task 1.5; design record
// docs/superpowers/specs/2026-12-01-account-switching-design.md, sections 1, 2,
// 6 and 12).
//
// A person's own sign-in session acts in one account at a time, kept in
// Postgres per session (component/memql session_account.go). This file is the
// stream's half: it reads that answer when the stream resolves its actor
// (ensureAccess) and again when a rotated-in token replaces the credential
// (handleRotateAuth), keeps it beside `access` under the same lock, and puts it
// on the context of every request the stream builds, through ONE helper
// (bindCaller). Handlers never bind it themselves: a handler that built its
// context from ContextWithAccess alone would act in no account, and that is
// invisible until Push 4 makes the account an authorization input.
//
// WHICH STREAMS. Only a person's own signed-in session carries an account:
// auth.RoleIsOwnSession on the actor and the verified claims, which refuses a
// badge, a personal access token, a machine class, an app session, an
// anonymous stream and a forwarded hop, and the token must carry a `sid`. A
// forwarded stream (the mesh) never binds here: its account travels, or does
// not, by the forwarding work (Task 3.4), and a node of the previous release
// forwards none.
//
// THE DOOR. The edge stamps the account whose front door a request came through
// (frontdoor.DoorAccountHeader). The WebSocket bridge hands it to the stream as
// gRPC metadata. It is a pointer to verify, never a credential: it is used only
// when LiveDoorAccount finds a live door row for that account, because a client
// that reaches the bff's own API host can write the header itself.
//
// A FAILED READ BINDS NOTHING for that request and logs a warning naming the
// subject. It is retried by a later request, no sooner than
// sessionAccountRetryEvery, rather than frozen for the life of the stream: the
// stream's actor is resolved once, so a read that failed at open would
// otherwise leave the stream unbound until it reconnected. Unbound is judged by
// the rules that held before account switching (Push 1 narrows nothing; Push 4
// decides whether unbound fails closed).
//
// ROTATION. The credential's person and session are re-read at rotation: the
// rotated-in token is verified and judged as a stream open would be, and the
// account follows it. A rotation to a credential that is not a person's own
// session clears the binding.
//
// Regression tests: session_account_stream_test.go.

import (
	"context"
	"strings"
	"time"

	"google.golang.org/grpc/metadata"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/frontdoor"
	memqlengine "github.com/znasllc-io/memql/component/memql"
)

// sessionAccountRetryEvery is the earliest a failed read is tried again.
// Section 12's window, so a stream that missed one read is back within the
// bound the record promises for a switch.
const sessionAccountRetryEvery = 2 * time.Second

// sessionAccountSource is the engine's half of the binding; the interface
// exists so a stream test can answer without a database.
type sessionAccountSource interface {
	SessionAccountFor(ctx context.Context, sessionID, userID, door string) (auth.SessionAccount, error)
	LiveDoorAccount(ctx context.Context, account string) bool
}

var _ sessionAccountSource = (*memqlengine.MemQLEngine)(nil)

// sessionAccounts is the source this service reads, nil when it has none.
func (sv *service) sessionAccounts() sessionAccountSource {
	if sv == nil {
		return nil
	}
	if sv.sessionAccountSource != nil {
		return sv.sessionAccountSource
	}
	if sv.engine != nil {
		return sv.engine
	}
	return nil
}

// streamSessionAccount is what a stream holds of its session's account, guarded
// by streamSession.accessMu beside `access`.
type streamSessionAccount struct {
	sid     string // bare session id; empty means nothing is bound for this stream
	userID  string // bare id of the person the row was read for
	value   auth.SessionAccount
	bound   bool
	retryAt time.Time
}

// ownSessionID is the `sid` of a person's own signed-in session, or "" when ctx
// and ac are anything else. ctx must carry the verified claims; ac the actor
// LoadFromClaims resolved for them.
func ownSessionID(ctx context.Context, ac *auth.AccessContext) string {
	if ac == nil || !auth.RoleIsOwnSession(auth.ContextWithAccess(ctx, ac)) {
		return ""
	}
	return sessionIdFromClaims(ctx)
}

// doorAccountFromStream is the account named by the door header the stream
// arrived with, kept only when a live front door row confirms it.
func (s *streamSession) doorAccountFromStream(src sessionAccountSource) string {
	if src == nil || s.stream == nil {
		return ""
	}
	ctx := s.stream.Context()
	md, ok := metadata.FromIncomingContext(ctx)
	if !ok {
		return ""
	}
	vals := md.Get(strings.ToLower(frontdoor.DoorAccountHeader))
	if len(vals) != 1 {
		return ""
	}
	door := memqlengine.BareShortId(strings.TrimSpace(vals[0]))
	if door == "" || !src.LiveDoorAccount(ctx, door) {
		return ""
	}
	return door
}

// resetSessionAccountLocked starts the stream's binding afresh for the person
// and session given ("" sid binds nothing) and reads the row. Caller holds
// accessMu.
func (s *streamSession) resetSessionAccountLocked(ac *auth.AccessContext, sid string) {
	s.sessionAcct = streamSessionAccount{}
	if ac == nil || sid == "" {
		return
	}
	s.sessionAcct.sid = memqlengine.BareShortId(sid)
	s.sessionAcct.userID = memqlengine.BareShortId(ac.UserId)
	s.readSessionAccountLocked()
}

// readSessionAccountLocked reads the session's account from its row (writing
// its default at the session's first request) and keeps the answer. A failure
// keeps nothing and schedules the retry. Caller holds accessMu.
func (s *streamSession) readSessionAccountLocked() {
	sa := &s.sessionAcct
	src := s.service.sessionAccounts()
	if sa.sid == "" || src == nil {
		return
	}
	got, err := src.SessionAccountFor(s.stream.Context(), sa.sid, sa.userID, s.doorAccountFromStream(src))
	if err != nil {
		sa.bound = false
		sa.retryAt = time.Now().Add(sessionAccountRetryEvery)
		if s.logger != nil {
			s.logger.Warn("session account: the read failed; requests carry no account until it is read again",
				"error", err, "subject", s.identity.Subject)
		}
		return
	}
	sa.value, sa.bound, sa.retryAt = got, true, time.Time{}
}

// bindCaller is THE ONE PLACE a request context on this stream gets its actor
// and its session's account: ac is what ensureAccess returned, and the context
// that comes back carries both. A handler that needs the caller on a context
// calls this and nothing else.
//
// The account is bound only while ac is still the stream's actor: a rotation
// that swapped the actor while the request was built binds no account for the
// old one, which could not match the new person anyway
// (auth.ContextWithSessionAccount records whom it was bound for).
func (s *streamSession) bindCaller(ctx context.Context, ac *auth.AccessContext) context.Context {
	return s.bindSessionAccountOf(auth.ContextWithAccess(ctx, ac), ac)
}

// bindSessionAccountOf adds the session's account to a context whose actor was
// set some other way (a context rebuilt over a forwarded authority, as an
// automation run's is), for the stream's actor ac and nobody else.
func (s *streamSession) bindSessionAccountOf(ctx context.Context, ac *auth.AccessContext) context.Context {
	if ac == nil {
		return ctx
	}
	s.accessMu.Lock()
	sa := &s.sessionAcct
	if s.access == ac && sa.sid != "" && !sa.bound && !time.Now().Before(sa.retryAt) {
		s.readSessionAccountLocked()
	}
	value, bound := sa.value, s.access == ac && sa.sid != "" && sa.bound
	s.accessMu.Unlock()
	if !bound {
		return ctx
	}
	return auth.ContextWithSessionAccount(ctx, ac.UserId, value)
}
