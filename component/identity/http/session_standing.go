package http

import (
	"context"
	"errors"
	"net/http"
	"strings"

	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/verifier"
)

// session_standing.go -- identity's own bearer routes ask whether the session
// behind a token still STANDS.
//
// # Why these routes ask it themselves
//
// The identity node verifies its own tokens (Issuer.VerifyAccessToken), so
// none of the other nodes' checks run here: there is no verifier middleware in
// front of these handlers. A signature says a token was minted and has not
// expired. It does not say that the person has since signed out, lost the
// role the token was minted with, or been deactivated. Those facts are on the
// session's row and the person's row, and the decision over them is one
// function, shared with every other node (verifier.SessionStanding).
//
// # Why it matters more here than anywhere
//
// Three of these routes turn a token into something that OUTLIVES it:
//
//	POST /pair/codes                    a pairing code, redeemed for a
//	                                    long-lived worker token
//	POST /auth/webauthn/register/*      a passkey: a new way into the account
//	POST /auth/badge/grant              an operator grant on a shared station
//
// (The device approval page, which mints a whole new session for another
// device, is the fourth; it lives in component/identity/web and asks the same
// question there.)
//
// Until 2026-12-01 only the badge grant asked. The other two verified the
// signature and went ahead, so a token of a session the person had just ended
// with "sign out everywhere" could still, for the rest of its fifteen
// minutes, register a passkey or pair a machine: exactly the persistence a
// thief wants, and exactly what the person signing out believed they had
// stopped.
//
// # One gate, held by a test
//
// requireBearer verifies a signature and nothing else. A handler that calls
// it is therefore responsible for asking this question too, and
// TestEveryBearerRouteAsksWhetherTheSessionStands fails the build on one
// that does not. The check went missing once already because it was something
// each caller had to remember.

// sessionStands asks, about a token this node verified itself, the question
// every other node asks about the same token: is its session unrevoked, its
// person active, and its counter not behind the person's row. Nil means it
// stands.
//
// A refusal satisfies verifier.StandingRefused. Any other error means the rows
// could not be read; a caller answers that as "try again", never as a refusal
// and never by going ahead.
//
// Only a person's own session token carries a session. Any other class this
// node may be shown (a service account, an app session, a badge grant) has no
// row to read and passes, as it does on every node; whether such a class may
// use a given route is that route's own decision.
func (s *Server) sessionStands(ctx context.Context, claims *identity.AccessTokenClaims) error {
	if claims == nil {
		return verifier.ErrSessionUnknown
	}
	if class := strings.TrimSpace(claims.Class); class != "" && class != identity.ClassUser {
		return nil
	}
	if s == nil || s.Store == nil {
		return &verifier.StandingUnavailableError{Err: errors.New("no identity store wired")}
	}
	return verifier.SessionStanding{Source: s.Store}.Check(ctx, verifier.SessionCredential{
		UserId:          claims.Subject,
		SessionId:       claims.SessionId,
		RevocationEpoch: claims.RevocationEpoch,
	})
}

// Codes a JSON caller of these routes can branch on. They are the codes an
// in-stream rotation answers with (component/grpc rotateStandingError), so a
// client learns one vocabulary for "this session is over".
const (
	codeSessionRevoked          = "session_revoked"
	codeSessionNotFound         = "session_not_found"
	codeAccountNotActive        = "account_not_active"
	codeTokenRevoked            = "token_revoked"
	codeSessionCheckUnavailable = "session_check_unavailable"
)

// standingRefusal names a refused session for a response: a stable code and a
// sentence that tells the person holding the token what to do next.
func standingRefusal(err error) (code, message string) {
	switch {
	case errors.Is(err, verifier.ErrSessionRevoked):
		return codeSessionRevoked, "this session has been signed out; sign in again"
	case errors.Is(err, verifier.ErrPersonInactive):
		return codeAccountNotActive, "this account is not active"
	case errors.Is(err, verifier.ErrTokenSuperseded):
		return codeTokenRevoked, "your access has changed since this token was issued; refresh it and try again"
	default:
		return codeSessionNotFound, "this token names no session on record; sign in again"
	}
}

// standingUnavailableMessage is what a caller is told when the check could not
// be made. Not a verdict on the token: the caller keeps it and tries again.
const standingUnavailableMessage = "the session could not be checked just now; try again"

// requireStandingBearer is requireBearer for a route that acts for the person
// behind the token: the signature first, then whether the session still
// stands. It writes the refusal and returns ok=false.
//
//   - The rows say no: 401 with one of the codes above.
//   - The rows could not be read: 503 with Retry-After and
//     session_check_unavailable. Going ahead would make a revoked session
//     usable whenever the database is slow; answering 401 would tell a client
//     to throw away a session nothing is wrong with.
//
// The errors are written in the pairing routes' shape, as requireBearer's own
// are. A route with a response shape or an audit trail of its own calls
// requireBearer and sessionStands itself and writes its own answer (the
// passkey ceremony and the badge grant do).
func (s *Server) requireStandingBearer(w http.ResponseWriter, r *http.Request) (*identity.AccessTokenClaims, bool) {
	claims, ok := s.requireBearer(w, r)
	if !ok {
		return nil, false
	}
	if err := s.sessionStands(r.Context(), claims); err != nil {
		if !verifier.StandingRefused(err) {
			s.logStandingUnchecked(r, claims, err)
			w.Header().Set("Retry-After", "1")
			s.writePairError(w, http.StatusServiceUnavailable, codeSessionCheckUnavailable, standingUnavailableMessage)
			return nil, false
		}
		code, message := standingRefusal(err)
		s.logStandingRefused(r, claims, code)
		s.writePairError(w, http.StatusUnauthorized, code, message)
		return nil, false
	}
	return claims, true
}

// logStandingRefused records a refusal the way the verifier's middleware does
// on the other nodes: who, which session, why, and on which route.
func (s *Server) logStandingRefused(r *http.Request, claims *identity.AccessTokenClaims, code string) {
	if s == nil || s.Logger == nil || claims == nil {
		return
	}
	s.Logger.Info("identity auth: credential no longer stands",
		"subject", claims.Subject,
		"session_id", claims.SessionId,
		"reason", code,
		"path", r.URL.Path)
}

func (s *Server) logStandingUnchecked(r *http.Request, claims *identity.AccessTokenClaims, err error) {
	if s == nil || s.Logger == nil || claims == nil {
		return
	}
	s.Logger.Warn("identity auth: the session could not be checked; refusing for now",
		"subject", claims.Subject,
		"session_id", claims.SessionId,
		"path", r.URL.Path,
		"error", err.Error())
}
