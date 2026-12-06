package auth

import (
	"context"
	"errors"
	"strings"
)

// CallsWorker is the speech worker's own credential, resolved from `mql_cwk_<43>` (calls
// capacity Task E10; docs/public/operate/auth/calls-worker-credential.md).
//
// IT NAMES NO SITE, on the owner's decision (2026-12-06, amendment to owner decision 12): the
// worker reaches every deployable, in any account, whose calls policy has processingEnabled on,
// and nothing else. The deployable's own switch is what scopes it, read fresh on every call
// (integrations/calls processingOperator), so there is no list of sites to keep in step.
//
// OwnerUserID is the person who minted it, kept for the audit trail and the Settings list.
// It grants that person's authority to nobody: a worker context carries no rank, no role
// that a gate could widen, and the engine refuses every construct but the three processing
// builtins for it (component/memql calls_worker_pin.go).
type CallsWorker struct {
	CredentialID string
	OwnerUserID  string
}

type callsWorkerKey struct{}

// ContextWithCallsWorker stamps the resolved worker on ctx. Only the stream interceptor
// that resolved a presented credential calls it, after the stored record said the
// credential stands (component/grpc calls_worker_stream_interceptor.go).
func ContextWithCallsWorker(ctx context.Context, w CallsWorker) context.Context {
	if ctx == nil {
		ctx = context.Background()
	}
	return context.WithValue(ctx, callsWorkerKey{}, w)
}

// CallsWorkerFrom reports the worker a context carries. A blank credential id is no worker:
// a half-built value must never read as one.
func CallsWorkerFrom(ctx context.Context) (CallsWorker, bool) {
	if ctx == nil {
		return CallsWorker{}, false
	}
	w, ok := ctx.Value(callsWorkerKey{}).(CallsWorker)
	if !ok || w.CredentialID == "" {
		return CallsWorker{}, false
	}
	return w, true
}

// CallsWorkerTokenPrefix starts every worker credential. The token is the prefix and exactly
// CallsWorkerTokenRandomLen URL-safe characters (32 random bytes, unpadded base64url, the
// shape of an enrolment token). Nothing accepts it as a Bearer: the verifier and every
// bearer interceptor refuse the prefix, so a leaked worker token cannot be replayed on a
// surface that judges a person (TestBearerSchemeNeverAcceptsAWorkerToken).
const (
	CallsWorkerTokenPrefix    = "mql_cwk_"
	CallsWorkerTokenRandomLen = 43
)

// CallsWorkerTokenWellFormed reports whether token has the credential's exact shape, so a
// malformed value is refused before any digest or read is made of it.
func CallsWorkerTokenWellFormed(token string) bool {
	if len(token) != len(CallsWorkerTokenPrefix)+CallsWorkerTokenRandomLen || token[:len(CallsWorkerTokenPrefix)] != CallsWorkerTokenPrefix {
		return false
	}
	for _, c := range token[len(CallsWorkerTokenPrefix):] {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9', c == '-', c == '_':
		default:
			return false
		}
	}
	return true
}

// WithoutCallsWorker returns ctx with the worker marker cleared. The three processing
// handlers call it once they have judged the credential, so the reads and writes they make
// afterwards run as the deployment (their own borrowed contexts) and are not themselves
// refused by the engine's pin (component/memql calls_worker_pin.go): the pin guards what a
// worker may ASK for, never what the engine does to answer.
func WithoutCallsWorker(ctx context.Context) context.Context {
	if _, ok := CallsWorkerFrom(ctx); !ok {
		return ctx
	}
	return context.WithValue(ctx, callsWorkerKey{}, CallsWorker{})
}

// ErrCallsWorkerUnavailable is what a resolver wraps when the LOOKUP failed (the database was
// unreachable) as opposed to a credential that does not stand. The stream interceptor answers
// Unavailable (retryable) for it and Unauthenticated for anything else, so a database blip never
// reads to a worker as "your credential is wrong".
var ErrCallsWorkerUnavailable = errors.New("calls worker credential lookup unavailable")

// CallsWorkerScheme is the Authorization scheme a calls speech worker presents.
const CallsWorkerScheme = "CallsWorker"

// SplitAuthorization is the ONE parse of an Authorization header value into scheme and token:
// exactly two whitespace-separated fields (any run of spaces or tabs between them), or two
// empty strings, so a malformed header reads as an absent one. The gRPC stream, the HTTP query
// gateway and the WebSocket bridge all judge a worker credential through it, so a tab-separated
// value is judged the same everywhere (E10 fix round 2).
func SplitAuthorization(header string) (scheme, token string) {
	parts := strings.Fields(header)
	if len(parts) != 2 {
		return "", ""
	}
	return parts[0], parts[1]
}

// IsCallsWorkerCredentialHeader reports whether an Authorization header value carries a calls
// worker credential, under its own scheme or smuggled as a Bearer. Routes that are not the
// stream refuse such a header outright.
func IsCallsWorkerCredentialHeader(header string) bool {
	scheme, token := SplitAuthorization(header)
	return strings.EqualFold(scheme, CallsWorkerScheme) ||
		(strings.EqualFold(scheme, "Bearer") && strings.HasPrefix(token, CallsWorkerTokenPrefix))
}
