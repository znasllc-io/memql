package verifier

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/metrics"
)

// standing.go -- whether a credential the verifier accepted STILL STANDS.
//
// # What a signature cannot say
//
// VerifyBearer proves a token was minted by identity and has not expired.
// It cannot say that, since the mint, the person signed out, an operator
// revoked the session, the person's role changed, or the person was
// deactivated. Those facts live in two rows, and a token names both:
//
//	sid  the v1:identity:authSession row. Its id is the same for every token
//	     of the session, so "is this session revoked" is asked by it.
//	sub  the v1:identity:user row. It carries revocationEpoch, a counter the
//	     store raises whenever the person's role changes
//	     (component/memql/account_authority_store.go). Every token carries
//	     the value it was minted at, as revocation_epoch.
//
// A user credential stands when its session exists and is not revoked, its
// person is active, and its counter is not behind the row's.
//
// # One decision, called from every place a session is accepted
//
// This used to be two mechanisms that had drifted apart, and neither worked:
//
//   - Session revocation looked the row up by the BEARER'S HASH
//     (component/grpc/auth_session_middleware.go). The row records the hash
//     of the session's first access token and a refresh never rewrites it, so
//     every refreshed token matched no row, and a miss was let through.
//     Revoking a session therefore stopped one token and no later one.
//   - The counter was compared by an interceptor variant
//     (StreamInterceptorWithEpoch) that no node installed. The bff installed
//     the plain one, the HTTP middleware never compared, and in-stream
//     rotation never compared. A token minted before a role change kept its
//     old authority for its whole life.
//
// So the decision is here once, and it is installed once, on the Verifier
// (SetStanding). Every seam that admits a person already holds the verifier
// and asks it (Verifier.CheckStanding): the stream interceptor at stream
// open, the HTTP middleware for the bff's HTTP routes and the UTCP endpoint,
// in-stream rotation, and the periodic re-check of an open stream
// (component/grpc/stream_standing.go). A verifier with no checker REFUSES
// every person rather than skipping the check. The identity node verifies
// the tokens it is shown itself (its /me/* and device pages, its bearer
// routes, the badge grant), so it calls SessionStanding.Check with the claims
// it verified, after refusing every class that is not a person's own session
// (identity.ErrNotAPersonsSession, below).
//
// # What a failed check does, and why
//
// Three outcomes, on purpose:
//
//  1. The rows say NO (revoked, unknown session, inactive person, counter
//     behind): the credential is refused as Unauthenticated / 401. A client
//     answers that by refreshing. A refresh mints a token at the current
//     counter and role, so a person whose role changed is back in seconds
//     with the right authority, and a revoked or deactivated one is refused
//     at the refresh too and lands on sign-in.
//  2. The rows could not be READ: the request is refused as Unavailable /
//     503, never let through. Letting it through is what made a revoked
//     session usable whenever the database was slow, and a saturated database
//     is exactly when a lookup times out. It is not Unauthenticated either:
//     that tells the client its credential is bad, and the client's answer is
//     to throw the session away, so one slow minute would sign everybody out.
//     Unavailable is what a client retries. (The node-token gate records the
//     same choice and what the other one cost: component/node
//     node_token_revocation.go.)
//  3. A session nobody can find is refused like a revoked one (case 1). Every
//     mint writes the row before it hands out the token, and nothing deletes
//     a session row, so a signed token with no row means the row was lost (a
//     database restored behind live tokens) or the token names none. Neither
//     can be shown not to be revoked.
//
// # Which credentials it covers
//
// Only a person's own session token: a JWT of class "user". The machine
// classes (service_account, app_session, node), a badge grant, a role-test
// token and a PAT have no session row and carry no counter. On the nodes this
// verifier guards they pass untouched, bounded by their own short lifetimes
// and by the interceptors that pin each class to its surfaces.
//
// The identity node has no such pinning in front of its routes, and every
// route there that asks this question acts for a person. So it refuses the
// other classes before asking (identity.IsPersonsOwnSession,
// component/identity/person_session.go) with identity.ErrNotAPersonsSession,
// which StandingRefused counts as a refusal: a caller that branches on
// StandingRefused refuses it rather than reading it as a check that could not
// be made. No seam on the other nodes produces it.

// Refusals: what the rows said. Each is a distinct reason so a log line, a
// metric and a person reading either can tell them apart.
var (
	// ErrSessionRevoked: the session row carries revokedAt.
	ErrSessionRevoked = errors.New("session revoked")
	// ErrSessionUnknown: the token carries no `sid`, or no row has that id.
	ErrSessionUnknown = errors.New("session not found")
	// ErrPersonInactive: no active person has the token's `sub`.
	ErrPersonInactive = errors.New("account not active")
	// ErrTokenSuperseded: the token was minted before the person's access
	// last changed (its revocation_epoch is behind the row's). The wire text
	// is the one the counter check has always used.
	ErrTokenSuperseded = errors.New("token revoked")
	// ErrStandingNotConfigured: the seam was built with no StandingChecker.
	ErrStandingNotConfigured = errors.New("session check not configured")
)

// StandingUnavailableError reports that the rows could not be read. It is
// never a verdict on the credential.
type StandingUnavailableError struct{ Err error }

func (e *StandingUnavailableError) Error() string {
	return "session check unavailable: " + e.Err.Error()
}

func (e *StandingUnavailableError) Unwrap() error { return e.Err }

// StandingRefused reports whether err is a verdict that the credential no
// longer stands, as opposed to a check that could not be made. A credential
// that is not a person's own session at all (identity.ErrNotAPersonsSession)
// is such a verdict too: nothing about it changes on a retry.
func StandingRefused(err error) bool {
	return errors.Is(err, ErrSessionRevoked) || errors.Is(err, ErrSessionUnknown) ||
		errors.Is(err, ErrPersonInactive) || errors.Is(err, ErrTokenSuperseded) ||
		errors.Is(err, identity.ErrNotAPersonsSession)
}

// StandingSource is the two reads the decision is made from. *identity.Store
// provides both (component/identity/session_standing.go); the methods return
// plain values so that package does not have to import this one.
type StandingSource interface {
	// SessionRevocation reports the session row with this id. found is false
	// when the id is empty or no row has it.
	SessionRevocation(ctx context.Context, sessionId string) (found, revoked bool, reason string, err error)
	// PersonStanding reports whether an active person has this id, and their
	// current revocation counter.
	PersonStanding(ctx context.Context, userId string) (active bool, epoch int64, err error)
}

// StandingChecker is what a seam that admits credentials is built with.
type StandingChecker interface {
	// CheckStanding returns nil when vc may be admitted. A refusal satisfies
	// StandingRefused; any other error means the check could not be made.
	CheckStanding(ctx context.Context, vc *VerifiedClaims) error
}

// SessionCredential is the part of a verified user token the decision reads.
// It exists so a caller that verified a token by another route (identity's
// own cookie pages hold identity.AccessTokenClaims, not VerifiedClaims) asks
// the same question in the same words.
type SessionCredential struct {
	UserId          string // the token's sub
	SessionId       string // the token's sid, bare or canonical
	RevocationEpoch int64  // the token's revocation_epoch
}

// SessionStanding is the production StandingChecker: the decision, over a
// StandingSource.
type SessionStanding struct {
	Source StandingSource
}

// CheckStanding applies the decision to a verified credential. Credentials
// that carry no session (every class but a person's own, and every source but
// a JWT) pass: see "Which credentials it covers" above.
func (s SessionStanding) CheckStanding(ctx context.Context, vc *VerifiedClaims) error {
	if vc == nil {
		return &StandingUnavailableError{Err: errors.New("no verified claims")}
	}
	if !CarriesSession(vc) {
		return nil
	}
	return s.Check(ctx, SessionCredential{UserId: vc.UserId, SessionId: vc.SessionId, RevocationEpoch: vc.RevocationEpoch})
}

// Check is the decision itself.
//
// The session is read first: a revoked session is the common refusal and the
// one a person asked for, so it is the reason they should be given. The
// person is read second, and both reads are always made for a credential
// that stands: there is no cheaper answer to "has anything changed" than
// reading the two rows that would have changed.
func (s SessionStanding) Check(ctx context.Context, c SessionCredential) error {
	if s.Source == nil {
		return &StandingUnavailableError{Err: errors.New("no standing source")}
	}
	if strings.TrimSpace(c.SessionId) == "" {
		// Every token identity mints for a person carries its session. One
		// that does not names nothing that could be revoked, so it is
		// refused rather than trusted for its whole life.
		return ErrSessionUnknown
	}
	found, revoked, _, err := s.Source.SessionRevocation(ctx, c.SessionId)
	if err != nil {
		return &StandingUnavailableError{Err: err}
	}
	if !found {
		return ErrSessionUnknown
	}
	if revoked {
		return ErrSessionRevoked
	}
	active, epoch, err := s.Source.PersonStanding(ctx, c.UserId)
	if err != nil {
		return &StandingUnavailableError{Err: err}
	}
	if !active {
		return ErrPersonInactive
	}
	if c.RevocationEpoch < epoch {
		return ErrTokenSuperseded
	}
	return nil
}

// CarriesSession reports whether vc is a person's own session token, the one
// kind of credential the standing check applies to.
func CarriesSession(vc *VerifiedClaims) bool {
	return vc != nil && vc.Source == SourceJWT && vc.Class == ClassUser
}

// StandingUnchecked admits every credential without reading anything.
//
// It exists so that leaving the check out is something a caller WRITES. A
// verifier with no checker refuses every person; one given this says, in the
// source that built it, that it accepts sessions it cannot revoke. Tests of
// the verifier's other behaviour use it. No node does.
var StandingUnchecked StandingChecker = uncheckedStanding{}

type uncheckedStanding struct{}

func (uncheckedStanding) CheckStanding(context.Context, *VerifiedClaims) error { return nil }

// checkStanding is Verifier.CheckStanding without the verifier.
//
// A NIL CHECKER REFUSES. The counter check was an option nobody switched on,
// which is how a role change came to mean nothing to a signed-in session. A
// verifier with no checker now admits no person at all, which a single
// request in any test or on any cluster shows at once. Credentials that carry
// no session are not persons' sessions and are unaffected either way.
func checkStanding(ctx context.Context, checker StandingChecker, vc *VerifiedClaims) error {
	if checker == nil {
		if CarriesSession(vc) {
			return ErrStandingNotConfigured
		}
		return nil
	}
	return checker.CheckStanding(ctx, vc)
}

// StandingStatus maps a failed check to what a stream caller is told. See
// "What a failed check does" above for why the two codes differ.
func StandingStatus(err error) error {
	switch {
	case err == nil:
		return nil
	case StandingRefused(err):
		return status.Error(codes.Unauthenticated, standingWireMessage(err))
	case errors.Is(err, ErrStandingNotConfigured):
		return status.Error(codes.Internal, ErrStandingNotConfigured.Error())
	default:
		return status.Error(codes.Unavailable, "session check unavailable")
	}
}

// StandingHTTPStatus is StandingStatus for an HTTP caller: the status code and
// the one-line body.
func StandingHTTPStatus(err error) (int, string) {
	switch {
	case err == nil:
		return http.StatusOK, ""
	case StandingRefused(err):
		return http.StatusUnauthorized, standingWireMessage(err)
	case errors.Is(err, ErrStandingNotConfigured):
		return http.StatusInternalServerError, ErrStandingNotConfigured.Error()
	default:
		return http.StatusServiceUnavailable, "session check unavailable"
	}
}

// standingWireMessage is the refusal's own sentence. It is specific where the
// verifier's own refusals are deliberately vague, and the difference is the
// caller: this one presented a token identity really signed, so naming what
// happened to its session tells an attacker nothing a forgery could use and
// tells the person holding it what to do next.
func standingWireMessage(err error) string {
	for _, known := range []error{ErrSessionRevoked, ErrSessionUnknown, ErrPersonInactive, ErrTokenSuperseded, identity.ErrNotAPersonsSession} {
		if errors.Is(err, known) {
			return known.Error()
		}
	}
	return "session no longer valid"
}

// standingRejectLabels is the (reason, code) pair a failed check is counted
// under on memql_auth_rejects_total.
func standingRejectLabels(err error) (reason, code string) {
	switch {
	case errors.Is(err, ErrSessionRevoked):
		return metrics.ReasonSessionRevoked, metrics.CodeUnauthenticated
	case errors.Is(err, ErrSessionUnknown):
		return metrics.ReasonSessionUnknown, metrics.CodeUnauthenticated
	case errors.Is(err, ErrPersonInactive):
		return metrics.ReasonPersonInactive, metrics.CodeUnauthenticated
	case errors.Is(err, ErrTokenSuperseded):
		return metrics.ReasonTokenRevoked, metrics.CodeUnauthenticated
	case errors.Is(err, identity.ErrNotAPersonsSession):
		return metrics.ReasonWrongClass, metrics.CodeUnauthenticated
	case errors.Is(err, ErrStandingNotConfigured):
		return metrics.ReasonRevocationCheckError, metrics.CodeInternal
	default:
		return metrics.ReasonRevocationCheckError, metrics.CodeUnavailable
	}
}

// RecordStandingReject counts one failed check on the given surface. Exported
// for the seams outside this package (in-stream rotation and the periodic
// re-check), so every surface counts the same refusal under the same labels.
func RecordStandingReject(surface string, err error) {
	if err == nil {
		return
	}
	reason, code := standingRejectLabels(err)
	metrics.AuthReject(surface, reason, code)
}

// describeStanding is the log field for a failed check: the refusal's name,
// or the read error when the check could not be made.
func describeStanding(err error) string {
	switch {
	case err == nil:
		return ""
	case StandingRefused(err):
		return standingWireMessage(err)
	case errors.Is(err, ErrStandingNotConfigured):
		return ErrStandingNotConfigured.Error()
	default:
		return fmt.Sprintf("unavailable: %v", err)
	}
}

// DescribeStanding is describeStanding for the seams outside this package.
func DescribeStanding(err error) string { return describeStanding(err) }
