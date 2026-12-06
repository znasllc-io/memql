package utcp

// session_account.go -- THE SESSION'S ACCOUNT ON A UTCP REQUEST (account
// switching, Task 1.5; design record
// docs/superpowers/specs/2026-12-01-account-switching-design.md, sections 6 and
// 12; the stream's half is component/grpc session_account_stream.go).
//
// An OAuth session on the remote endpoint is a person's own sign-in token, so
// what a tool writes for them takes the account that sign-in session acts in.
// The engine is reachable here (Server.engine, the in-process handle), so the
// binding is by the verified token's `sid` through BoundSessionAccount, the
// two-second per-node memo, because a tool-heavy client makes many requests.
//
// WHICH REQUESTS. Manual and Call bind after withActorEnvelope builds the
// actor. auth.PersonSessionForAccountBinding requires the verified claims to
// name that actor, carry no badge, personal access token, machine class or app
// session, and carry a `sid`. A deployable session binds here for the same
// reason a stream does: recording its account is not administration. A
// configured acting user without matching person claims binds nothing. There
// is no front door on this host: the edge does not proxy it, so the door is
// always empty.
//
// A FAILED READ BINDS NOTHING and logs a warning with the subject; the next
// request reads again (nothing is cached on failure).
//
// Regression tests: session_account_test.go.

import (
	"context"
	"strings"

	"github.com/znasllc-io/memql/component/auth"
)

// sessionAccountBinder is the engine's half; the interface lets a test answer
// without a database.
type sessionAccountBinder interface {
	BoundSessionAccount(ctx context.Context, sessionID, userID, door string) (auth.SessionAccount, error)
}

func (s *Server) withSessionAccount(ctx context.Context) context.Context {
	binder, ok := s.engine.(sessionAccountBinder)
	if !ok || binder == nil {
		return ctx
	}
	userID, err := auth.PersonSessionForAccountBinding(ctx)
	if err != nil {
		return ctx
	}
	claims, _ := auth.ClaimsFromContext(ctx)
	sid, _ := claims["sid"].(string)
	sid = strings.TrimSpace(sid)
	if sid == "" {
		return ctx
	}
	got, err := binder.BoundSessionAccount(ctx, sid, userID, "")
	if err != nil {
		if s.logger != nil {
			s.logger.Warn("session account: the read failed; this request carries no account",
				"error", err, "subject", userID)
		}
		return ctx
	}
	return auth.ContextWithSessionAccount(ctx, userID, got)
}
