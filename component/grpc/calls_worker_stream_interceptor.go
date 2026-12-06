package memql

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/znasllc-io/memql/component/auth"
	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
)

// CallsWorkerScheme is the Authorization scheme the speech worker presents:
// `Authorization: CallsWorker mql_cwk_<43>` (calls capacity Task E10).
const CallsWorkerScheme = "CallsWorker"

// callsWorkerRecheck is how often an OPEN stream asks the stored record again whether its
// credential still stands. The per-call check inside the three processing builtins is the
// exact one (integrations/calls processingOperator re-reads the record on every call, so a
// revoked worker is refused at its very next call); this one ends the STREAM itself, so a
// revoked worker's connection does not linger idle. Five seconds bounds the read load of a
// worker polling many rooms at one point read per stream per interval.
const callsWorkerRecheck = 5 * time.Second

// NewCallsWorkerStreamInterceptor wraps `base` and admits a stream presenting a speech
// worker credential. It follows NewOperatorAwareStreamInterceptor's shape: any other scheme
// hands the stream on untouched (NewCallsWorkerAwareStreamInterceptor chains it before the
// node's base auth, which a worker stream skips: its credential is not a person's).
//
// WHY A SEPARATE SCHEME AND NOT A BEARER. A bearer is judged by the verifier as a person's
// or a machine's identity; this credential is neither. It names no person's authority, so
// presenting it as a Bearer is refused outright (hasReservedTokenPrefix, and the verifier),
// and the scheme here is the only door.
//
// WHAT AN ADMITTED STREAM IS. The credential is resolved FRESH from its stored record
// (resolve), so a credential revoked or expired between two dials is refused at the next
// dial. The context then carries auth.CallsWorker and a synthetic machine actor; nothing a
// person's role would widen applies, because the engine refuses every construct but the
// three processing builtins for a worker context (component/memql calls_worker_pin.go) and
// this stream accepts only query execution and the stream's control frames (the same
// pin, one layer out, as the service-account stream).
//
// The resolver's error says whether the credential is unknown or the lookup failed:
// a failed lookup answers Unavailable (retryable, never "your credential is wrong"), a
// credential that does not stand answers Unauthenticated, and neither carries the token.
func NewCallsWorkerStreamInterceptor(
	resolve func(ctx context.Context, token string) (auth.CallsWorker, error),
	logger *slog.Logger,
) grpc.StreamServerInterceptor {
	return func(srv interface{}, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		scheme, token := schemeAndTokenFromMetadata(ss.Context())
		if !strings.EqualFold(scheme, CallsWorkerScheme) {
			// THE BEARER DOOR IS SHUT TO THIS CREDENTIAL. Refused here too, ahead of whatever
			// chain this wraps, so no future change to that chain can start accepting it.
			if strings.EqualFold(scheme, "Bearer") && strings.HasPrefix(token, auth.CallsWorkerTokenPrefix) {
				return status.Error(codes.Unauthenticated, "calls worker credentials are not bearer tokens")
			}
			// Any other scheme is not this interceptor's to judge: on to the next layer, exactly
			// as the operator-aware interceptor hands a Bearer on.
			return handler(srv, ss)
		}
		if resolve == nil || !auth.CallsWorkerTokenWellFormed(token) {
			return status.Error(codes.Unauthenticated, "calls worker auth: invalid credential")
		}
		w, err := resolve(ss.Context(), token)
		if err != nil {
			if logger != nil {
				// The token is never logged, nor is any part of it.
				logger.Warn("calls worker auth: refused", "method", info.FullMethod, "error", err)
			}
			if errors.Is(err, auth.ErrCallsWorkerUnavailable) {
				return status.Error(codes.Unavailable, "calls worker auth temporarily unavailable")
			}
			return status.Error(codes.Unauthenticated, "calls worker auth: invalid credential")
		}
		ctx := withCallsWorkerClaims(ss.Context(), w)
		return handler(srv, &callsWorkerStream{ServerStream: ss, ctx: ctx, token: token, resolve: resolve, logger: logger, checked: time.Now()})
	}
}

// NewCallsWorkerAwareStreamInterceptor is NewCallsWorkerStreamInterceptor as a layer over
// base, the way the operator-aware interceptor is installed.
func NewCallsWorkerAwareStreamInterceptor(
	base grpc.StreamServerInterceptor,
	resolve func(ctx context.Context, token string) (auth.CallsWorker, error),
	logger *slog.Logger,
) grpc.StreamServerInterceptor {
	worker := NewCallsWorkerStreamInterceptor(resolve, logger)
	return func(srv interface{}, ss grpc.ServerStream, info *grpc.StreamServerInfo, handler grpc.StreamHandler) error {
		scheme, token := schemeAndTokenFromMetadata(ss.Context())
		isWorker := strings.EqualFold(scheme, CallsWorkerScheme)
		isBearerWorker := strings.EqualFold(scheme, "Bearer") && strings.HasPrefix(token, auth.CallsWorkerTokenPrefix)
		if isWorker || isBearerWorker {
			return worker(srv, ss, info, handler)
		}
		if base == nil {
			return status.Error(codes.Internal, "auth not configured")
		}
		return base(srv, ss, info, handler)
	}
}

// withCallsWorkerClaims builds the context a worker stream runs under: a synthetic machine
// actor (role system, class calls_worker, subject worker:<credentialId>) that grants
// nothing by itself, plus the worker marker the engine's pin reads.
func withCallsWorkerClaims(ctx context.Context, w auth.CallsWorker) context.Context {
	claims := map[string]any{
		"sub":   "worker:" + w.CredentialID,
		"email": "calls-worker@memql.internal",
		"role":  "system",
		"class": "calls_worker",
		"label": w.CredentialID,
	}
	ctx = auth.ContextWithClaims(ctx, claims)
	ctx = auth.ContextWithToken(ctx, auth.BuildTokenInfo(claims))
	return auth.ContextWithCallsWorker(ctx, w)
}

// callsWorkerStream pins the surface and re-asks the record at an interval.
type callsWorkerStream struct {
	grpc.ServerStream
	ctx     context.Context
	token   string
	resolve func(ctx context.Context, token string) (auth.CallsWorker, error)
	logger  *slog.Logger

	mu      sync.Mutex
	checked time.Time
}

func (s *callsWorkerStream) Context() context.Context { return s.ctx }

func (s *callsWorkerStream) RecvMsg(m any) error {
	if err := s.ServerStream.RecvMsg(m); err != nil {
		return err
	}
	envelope, ok := m.(*memqlv1.MemqlClientMessage)
	if !ok {
		return nil
	}
	if !isCallsWorkerPayload(envelope.GetPayload()) {
		return status.Error(codes.PermissionDenied, "calls worker credentials may only execute the processing builtins")
	}
	s.mu.Lock()
	due := time.Since(s.checked) >= callsWorkerRecheck
	if due {
		s.checked = time.Now()
	}
	s.mu.Unlock()
	if due {
		// A revoked or expired credential ends the stream; a failed lookup does not end a
		// stream that was admitted, and the next processing call decides again.
		if _, err := s.resolve(s.ctx, s.token); err != nil && !errors.Is(err, auth.ErrCallsWorkerUnavailable) {
			return status.Error(codes.Unauthenticated, "calls worker credential no longer stands")
		}
	}
	return nil
}

// isCallsWorkerPayload is the surface pin: query execution (a builtin call travels as one)
// and the control frames every stream needs. The engine's own pin narrows ExecuteQuery to
// the three processing builtins, so this list is the outer wall and that one the inner.
func isCallsWorkerPayload(payload any) bool {
	switch payload.(type) {
	case *memqlv1.MemqlClientMessage_ClientHello,
		*memqlv1.MemqlClientMessage_Ack,
		*memqlv1.MemqlClientMessage_CancelRequest,
		*memqlv1.MemqlClientMessage_ExecuteQuery:
		return true
	}
	return false
}
