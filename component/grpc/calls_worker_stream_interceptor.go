package memql

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/znasllc-io/memql/component/auth"
	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
)

// CallsWorkerScheme is the Authorization scheme the speech worker presents:
// `Authorization: CallsWorker mql_cwk_<43>` (calls capacity Task E10).
const CallsWorkerScheme = auth.CallsWorkerScheme

// CallsWorkerStanding asks the stored record, by credential id and fresh, whether a worker
// credential still stands: (true, nil) it does, (false, nil) it is revoked, expired or gone, and
// an error means the record could not be read. It is the open-stream re-check's question and
// reads no pepper and no digest (integrations/calls Integration.CheckWorkerStanding).
type CallsWorkerStanding func(ctx context.Context, w auth.CallsWorker) (bool, error)

// callsWorkerRecheck is how often an OPEN stream asks the stored record again whether its
// credential still stands, and callsWorkerRetry how soon a check that could not be made is
// tried again. They are atomics only as a test seam (SetCallsWorkerRecheckForTest, used by
// calls_worker_stream_interceptor_test.go and app/calls_worker_chain_db_test.go), so a test
// that shortens them while a stream's watcher reads them is race-free.
//
// WHAT THIS ADDS TO THE PER-CALL CHECK. Every processing call re-reads the record and refuses a
// revoked worker at its very next call (integrations/calls processingOperator); this check ends
// the STREAM itself, on a TIMER, so a revoked or expired worker's connection does not linger
// and an IDLE stream (no frame arriving) is still ended. It follows stream_standing.go: the
// rows say it no longer stands, the stream ends Unauthenticated; the rows cannot be read, it is
// retried after callsWorkerRetry and ended Unavailable after callsWorkerUncheckedLimit
// consecutive failures, so a failed read fails CLOSED within a bound.
//
// The first version of this check re-resolved the TOKEN under the worker's own marker on
// receipt; the engine's pin refused its pepper and digest reads, the refusal was read as
// "lookup unavailable, keep the stream", and a revoked stream was never ended (security review
// I1 of E10, regression test TestOpenWorkerStreamEndsAfterRevocationAndExpiry).
var (
	callsWorkerRecheck atomic.Int64 // nanoseconds
	callsWorkerRetry   atomic.Int64 // nanoseconds
)

func init() {
	callsWorkerRecheck.Store(int64(5 * time.Second))
	callsWorkerRetry.Store(int64(time.Second))
}

const callsWorkerUncheckedLimit = 3

// isCallsWorkerCredentialHeader is auth.IsCallsWorkerCredentialHeader: the one parse the
// gateway, the WebSocket bridge and the stream interceptors share.
func isCallsWorkerCredentialHeader(header string) bool {
	return auth.IsCallsWorkerCredentialHeader(header)
}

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
// WHY ONE METHOD. The chain this joins is the one server's chain: other services registered
// on the same gRPC server (WorkerService) pass through it too. The scheme is admitted for
// MemqlService.Stream only and refused on every other method, so a worker credential cannot
// reach a handler that would read the synthetic claims (role system) as something.
//
// WHAT AN ADMITTED STREAM IS. The credential is resolved FRESH from its stored record
// (resolve), so a credential revoked or expired between two dials is refused at the next
// dial. The context then carries auth.CallsWorker and a synthetic machine actor; nothing a
// person's role would widen applies, because the engine refuses every construct but the
// three processing builtins for a worker context (component/memql calls_worker_pin.go) and
// this stream accepts only query execution and the stream's control frames (the same
// pin, one layer out, as the service-account stream). While it stays open `stands` is asked
// on a timer (see callsWorkerRecheck). A nil `stands` is a misconfiguration and FAILS CLOSED: every
// worker stream is refused (Unavailable), never admitted without its re-check
// (TestNilStandingRefusesEveryWorkerStream).
//
// The resolver's error says whether the credential is unknown or the lookup failed:
// a failed lookup answers Unavailable (retryable, never "your credential is wrong"), a
// credential that does not stand answers Unauthenticated, and neither carries the token.
func NewCallsWorkerStreamInterceptor(
	resolve func(ctx context.Context, token string) (auth.CallsWorker, error),
	stands CallsWorkerStanding,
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
		if info == nil || info.FullMethod != memqlv1.MemqlService_Stream_FullMethodName {
			return status.Error(codes.Unauthenticated, "calls worker credentials are accepted on MemqlService.Stream only")
		}
		if stands == nil {
			// Without the re-check a revoked worker's stream would never end; refuse rather
			// than run without it.
			if logger != nil {
				logger.Error("calls worker auth: no standing check is configured, worker streams are refused")
			}
			return status.Error(codes.Unavailable, "calls worker auth is not configured")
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
		return runWatched(ss, w, stands, logger, func(ctx context.Context) error {
			return handler(srv, &callsWorkerStream{ServerStream: ss, ctx: withCallsWorkerClaims(ctx, w)})
		})
	}
}

// runWatched runs the stream's handler ON THE INTERCEPTOR'S OWN GOROUTINE (so a handler panic
// unwinds with its own stack through the outer panic-recovery interceptor, and none is dropped
// after a verdict) and, beside it, a watcher asks `stands` on a timer. The handler runs under
// a context the watcher can cancel, as stream_standing.go does: a credential that no longer
// stands, or reads that keep failing, record a verdict and cancel it, which unblocks the
// handler's receive; the verdict, not the handler's cancellation error, is then what the RPC
// ends with.
func runWatched(ss grpc.ServerStream, w auth.CallsWorker, stands CallsWorkerStanding, logger *slog.Logger, run func(ctx context.Context) error) error {
	ctx, cancel := context.WithCancel(ss.Context())
	var (
		mu      sync.Mutex
		verdict error
	)
	finish := func(err error) {
		mu.Lock()
		if verdict == nil {
			verdict = err
		}
		mu.Unlock()
		cancel()
	}
	watcherDone := make(chan struct{})
	go func() {
		defer close(watcherDone)
		watchStanding(ctx, w, stands, logger, finish)
	}()
	// Runs on every exit, a panic included: the watcher is stopped and waited for.
	defer func() {
		cancel()
		<-watcherDone
	}()
	err := run(ctx)
	mu.Lock()
	defer mu.Unlock()
	if verdict != nil {
		return verdict
	}
	return err
}

// safeStands asks `stands` under a 10 s bound. The watcher runs on a goroutine of its own, where
// a panic would take the process down with no recovery above it, so a panic is recovered here
// and reported as a failed read: the check then fails closed through the same unchecked-limit
// path (the stream ends Unavailable). The panic value is logged without the token.
func safeStands(ctx context.Context, w auth.CallsWorker, stands CallsWorkerStanding, logger *slog.Logger) (ok bool, err error) {
	checkCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	defer func() {
		if r := recover(); r != nil {
			if logger != nil {
				logger.Error("calls worker auth: the standing check panicked", "credentialId", w.CredentialID, "panic", r)
			}
			ok, err = false, errors.New("calls worker standing check panicked")
		}
	}()
	return stands(checkCtx, w)
}

// watchStanding is the timer loop: it returns when ctx ends or after calling finish with a
// verdict.
func watchStanding(ctx context.Context, w auth.CallsWorker, stands CallsWorkerStanding, logger *slog.Logger, finish func(error)) {
	timer := time.NewTimer(time.Duration(callsWorkerRecheck.Load()))
	defer timer.Stop()
	unchecked := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}
		ok, err := safeStands(ctx, w, stands, logger)
		if ctx.Err() != nil {
			return
		}
		switch {
		case err != nil:
			unchecked++
			if logger != nil {
				logger.Warn("calls worker auth: the open stream's credential could not be re-checked", "credentialId", w.CredentialID, "attempt", unchecked)
			}
			if unchecked >= callsWorkerUncheckedLimit {
				finish(status.Error(codes.Unavailable, "calls worker credential could not be re-checked"))
				return
			}
			timer.Reset(time.Duration(callsWorkerRetry.Load()))
		case !ok:
			if logger != nil {
				logger.Info("calls worker auth: open stream ended, its credential no longer stands", "credentialId", w.CredentialID)
			}
			finish(status.Error(codes.Unauthenticated, "calls worker credential no longer stands"))
			return
		default:
			unchecked = 0
			timer.Reset(time.Duration(callsWorkerRecheck.Load()))
		}
	}
}

// NewCallsWorkerAwareStreamInterceptor is NewCallsWorkerStreamInterceptor as a layer over
// base, the way the operator-aware interceptor is installed.
func NewCallsWorkerAwareStreamInterceptor(
	base grpc.StreamServerInterceptor,
	resolve func(ctx context.Context, token string) (auth.CallsWorker, error),
	stands CallsWorkerStanding,
	logger *slog.Logger,
) grpc.StreamServerInterceptor {
	worker := NewCallsWorkerStreamInterceptor(resolve, stands, logger)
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

// callsWorkerStream pins the surface: the context carries the worker, and only the frames a
// worker needs are read (the standing re-check is runWatched's, on a timer).
type callsWorkerStream struct {
	grpc.ServerStream
	ctx context.Context
}

func (s *callsWorkerStream) Context() context.Context { return s.ctx }

// RecvMsg returns as soon as the stream's context (the one runWatched cancels on a verdict)
// ends, even while the transport read is still blocked: the handler's receive loop is what the
// verdict must unblock, and a derived context alone does not wake a transport read. The read
// that is left behind finishes when the RPC does (the interceptor returns the verdict), and
// its message is never used.
func (s *callsWorkerStream) RecvMsg(m any) error {
	// A call after the stream ended must not start another read behind the one left over.
	if err := s.ctx.Err(); err != nil {
		return status.FromContextError(err).Err()
	}
	read := make(chan error, 1)
	go func() { read <- s.ServerStream.RecvMsg(m) }()
	select {
	case err := <-read:
		if err != nil {
			return err
		}
	case <-s.ctx.Done():
		return status.FromContextError(s.ctx.Err()).Err()
	}
	envelope, ok := m.(*memqlv1.MemqlClientMessage)
	if !ok {
		return nil
	}
	if !isCallsWorkerPayload(envelope.GetPayload()) {
		return status.Error(codes.PermissionDenied, "calls worker credentials may only execute the processing builtins")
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
