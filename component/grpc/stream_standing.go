package memql

import (
	"context"
	"errors"
	"math/rand/v2"
	"time"

	"github.com/znasllc-io/memql/component/identity/verifier"
	"github.com/znasllc-io/memql/component/metrics"
)

// stream_standing.go -- an OPEN stream keeps being asked whether the
// credential it runs on still stands.
//
// # Why an open stream needs asking at all
//
// The verifier checks a credential when a stream opens. A stream then stays
// open for as long as the client stays connected, and nothing bounds that:
// the server never ended a person's stream because its token expired. So for
// a stream that was already open, a session revoked a second later, a role
// taken away or a person deactivated changed nothing, for hours, as long as
// the socket held. The role the stream acts with is resolved once and cached
// for the stream's life (ensureAccess), which is the other half of the same
// fact.
//
// # What is checked, and when
//
// The stream's CURRENT credential, by the same decision stream open uses
// (verifier.Verifier.CheckStanding): its session row is not revoked, its
// person is active, and its token is not older than the person's last change
// of role.
//
//   - on a timer, every standingInterval (DefaultStandingRecheckInterval),
//     from a random point inside the first interval so the streams a deploy
//     reconnects together do not all read at the same instant afterwards;
//   - at every in-stream rotation, for the token being rotated in
//     (handleRotateAuth), and at once for the credential in place when a
//     rotation is refused.
//
// "Current" matters. Rotation replaces the credential and cannot touch the
// stream context, so a check that kept asking about the stream-open token
// would end every correctly rotated stream a few minutes after a role
// change: the open-time token is behind the counter and the rotated one is
// not. The session holds the credential for that reason (streamSession
// .credential), and this file is the only reader.
//
// # What happens when it fails
//
//   - The rows say the credential no longer stands: the stream ENDS, with the
//     same Unauthenticated status a new stream would get. Ending it is the
//     point for a role change too: the client refreshes, dials again, and the
//     new stream resolves the person's role from the row. "Clients reconnect
//     to pick up role changes" was true and nothing made them reconnect.
//   - The rows could not be read: the stream is NOT ended on the first
//     failure. At stream open there is nothing to fall back on, so an
//     unreadable row refuses. Here there is: this stream was checked at most
//     one interval ago. Ending every open stream because one read failed
//     would turn a slow database into every client redialing at once, each
//     redial costing more reads than the check that failed. So it is retried
//     after standingRetryDelay, and only after standingUncheckedLimit
//     consecutive failures is the stream ended, as Unavailable. That bounds
//     how long a stream can run unchecked to one interval plus the retries.
//
// # The cost
//
// Two one-row reads per open stream per interval, both by id
// (component/identity/session_standing.go). At the default interval that is
// two reads every five minutes for each open stream.
//
// # What survives a retry, a pause or a replica change
//
// Nothing is kept here. The verdict is read from the two rows each time, on
// whichever replica holds the stream, so a revocation made through any node
// reaches a stream held by any other at that stream's next check. A stream
// that reconnects to another replica is checked at open there.

// DefaultStandingRecheckInterval is how often an open stream re-checks its
// credential. It is the bound on how long a revocation, a role change or a
// deactivation can go unnoticed by a stream that simply stays connected. Five
// minutes is the value memql#106 set for the counter's periodic re-check; it
// is a third of an access token's life, and short enough that "end their
// sessions" is true within a coffee rather than within a working day.
const DefaultStandingRecheckInterval = 5 * time.Minute

const (
	// standingRetryDelay is how soon a check that could not be made is tried
	// again.
	standingRetryDelay = 30 * time.Second
	// standingUncheckedLimit is how many consecutive checks may fail to be
	// made before the stream is ended as Unavailable.
	standingUncheckedLimit = 3
)

// currentCredential returns the credential this stream currently runs on, or
// nil when the verifier admitted none: a stream admitted by the operator,
// service-account or anonymous interceptor, or on a node with no verifier.
func (s *streamSession) currentCredential() *verifier.VerifiedClaims {
	s.accessMu.Lock()
	defer s.accessMu.Unlock()
	return s.currentCredentialLocked()
}

// currentCredentialLocked is currentCredential for a caller holding accessMu.
// The stream-open credential is read off the stream context once; every later
// one arrives through rotation, which sets it directly.
func (s *streamSession) currentCredentialLocked() *verifier.VerifiedClaims {
	if !s.credentialLoaded {
		s.credentialLoaded = true
		if s.stream != nil {
			if vc, ok := verifier.VerifiedFromContext(s.stream.Context()); ok {
				s.credential = vc
			}
		}
	}
	return s.credential
}

// standingOfCurrentCredential asks whether the stream's current credential
// still stands. Nil when it does, and when there is nothing to ask about.
func (s *streamSession) standingOfCurrentCredential(ctx context.Context) error {
	if s == nil || s.service == nil || s.service.verifier == nil {
		return nil
	}
	vc := s.currentCredential()
	if vc == nil {
		return nil
	}
	return s.service.verifier.CheckStanding(ctx, vc)
}

// endForStanding ends the stream with the status a failed check maps to. It
// never blocks: the channel holds one verdict, and a stream needs only one.
func (s *streamSession) endForStanding(err error) {
	if s == nil || err == nil {
		return
	}
	verifier.RecordStandingReject(metrics.SurfaceGRPC, err)
	if s.logger != nil {
		vc := s.currentCredential()
		subject, sessionId := "", ""
		if vc != nil {
			subject, sessionId = vc.UserId, vc.SessionId
		}
		s.logger.Info("grpc auth: open stream ended, its credential no longer stands",
			"subject", subject,
			"session_id", sessionId,
			"reason", verifier.DescribeStanding(err))
	}
	select {
	case s.standingLost <- verifier.StandingStatus(err):
	default:
	}
}

// recheckStandingNow re-checks the current credential outside the timer and
// ends the stream on a refusal. A check that could not be made is left to the
// timer, which owns the retry budget.
func (s *streamSession) recheckStandingNow() {
	if s == nil || s.stream == nil {
		return
	}
	if err := s.standingOfCurrentCredential(s.stream.Context()); verifier.StandingRefused(err) {
		s.endForStanding(err)
	}
}

// watchStanding re-checks the stream's credential until the stream closes.
// One goroutine and one timer per stream; it holds nothing between checks.
func (s *streamSession) watchStanding() {
	if s == nil || s.service == nil || s.service.verifier == nil || s.stream == nil {
		// No verifier: authentication is off on this node, or this is the
		// identity binary, which admits operators only. Nothing was checked
		// at open and there is nothing to re-check.
		return
	}
	interval := s.service.standingInterval
	if interval <= 0 {
		interval = DefaultStandingRecheckInterval
	}
	retry := standingRetryDelay
	if retry > interval {
		retry = interval
	}
	ctx := s.stream.Context()
	// The first check lands at a random point in (0, interval], so no stream
	// waits longer than one interval for it and streams opened together
	// spread out.
	timer := time.NewTimer(time.Duration(rand.Int64N(int64(interval))) + 1)
	defer timer.Stop()
	unchecked := 0
	for {
		select {
		case <-s.closeChan:
			return
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		err := s.standingOfCurrentCredential(ctx)
		switch {
		case err == nil:
			unchecked = 0
			timer.Reset(interval)
		case verifier.StandingRefused(err):
			s.endForStanding(err)
			return
		default:
			// The rows could not be read (or, on a node built without a
			// checker, there is none to ask). See "What happens when it
			// fails" above for why this is not an immediate end.
			unchecked++
			if unchecked >= standingUncheckedLimit {
				s.endForStanding(err)
				return
			}
			if s.logger != nil {
				s.logger.Warn("grpc auth: open stream could not be re-checked; retrying",
					"attempt", unchecked,
					"of", standingUncheckedLimit,
					"reason", verifier.DescribeStanding(err))
			}
			timer.Reset(retry)
		}
	}
}

// rotateStandingError maps a failed standing check to the RotateAuthResult a
// client receives: a stable code it can branch on, and the sentence a person
// can read.
func rotateStandingError(err error) (code, description string) {
	switch {
	case verifier.StandingRefused(err):
		description = verifier.DescribeStanding(err)
		switch description {
		case verifier.ErrSessionRevoked.Error():
			return "session_revoked", description
		case verifier.ErrSessionUnknown.Error():
			return "session_not_found", description
		case verifier.ErrPersonInactive.Error():
			return "account_not_active", description
		default:
			return "token_revoked", description
		}
	case errors.Is(err, verifier.ErrStandingNotConfigured):
		return "session_check_unconfigured", "this node cannot check whether a session still stands; cannot honor RotateAuth"
	default:
		// Not a verdict on the token: the rows could not be read. The client
		// keeps its stream and tries the rotation again.
		return "session_check_unavailable", "the session could not be checked just now; try again"
	}
}

// currentSessionId names the session this stream currently runs on: the `sid`
// of its current credential, bare or canonical as the token carried it. Empty
// for a credential that carries no session.
//
// From the CURRENT credential, for the reason the re-check reads it: rotation
// replaces the credential without touching the stream context. A stream that
// rotated onto another session's token is on that session.
func (s *streamSession) currentSessionId() string {
	if s == nil {
		return ""
	}
	if vc := s.currentCredential(); vc != nil {
		return vc.SessionId
	}
	if s.stream == nil {
		return ""
	}
	return sessionIdFromClaims(s.stream.Context())
}
