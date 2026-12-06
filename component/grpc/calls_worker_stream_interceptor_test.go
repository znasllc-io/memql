package memql

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/znasllc-io/memql/component/auth"
	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
)

// streamMethod is the only method a worker credential is admitted on.
var streamMethod = &grpc.StreamServerInfo{FullMethod: memqlv1.MemqlService_Stream_FullMethodName}

// goodWorkerToken is a well-formed credential built by shape, never a literal secret.
var goodWorkerToken = auth.CallsWorkerTokenPrefix + strings.Repeat("a", auth.CallsWorkerTokenRandomLen)

func workerResolver(w auth.CallsWorker, err error) func(context.Context, string) (auth.CallsWorker, error) {
	return func(_ context.Context, token string) (auth.CallsWorker, error) {
		if token != goodWorkerToken {
			return auth.CallsWorker{}, errors.New("unknown")
		}
		return w, err
	}
}

func TestCallsWorkerInterceptorAdmitsTheSchemeAndStampsTheWorker(t *testing.T) {
	intr := NewCallsWorkerStreamInterceptor(workerResolver(auth.CallsWorker{CredentialID: "c1", OwnerUserID: "u1"}, nil), nil, nil)
	h := &captureHandler{}
	if err := intr(nil, streamWithAuthHeader("CallsWorker "+goodWorkerToken), streamMethod, h.handle); err != nil {
		t.Fatalf("a standing credential was refused: %v", err)
	}
	w, ok := auth.CallsWorkerFrom(h.gotCtx)
	if !ok || w.CredentialID != "c1" || w.OwnerUserID != "u1" {
		t.Fatalf("the stream carries no worker: %+v", w)
	}
}

func TestCallsWorkerInterceptorFallsThroughOnAnyOtherScheme(t *testing.T) {
	intr := NewCallsWorkerStreamInterceptor(workerResolver(auth.CallsWorker{CredentialID: "c1"}, nil), nil, nil)
	h := &captureHandler{}
	if err := intr(nil, streamWithAuthHeader("Bearer eyJhbGciOi"), streamMethod, h.handle); err != nil || !h.called {
		t.Fatalf("a Bearer did not fall through: called=%v err=%v", h.called, err)
	}
	if _, ok := auth.CallsWorkerFrom(h.gotCtx); ok {
		t.Fatal("a fall-through carries a worker")
	}
}

// TestBearerSchemeNeverAcceptsAWorkerToken: the credential presented as a Bearer is refused
// by this interceptor, by the chain's own (aware) layer and by the reserved-prefix list the
// other machine interceptors read.
func TestBearerSchemeNeverAcceptsAWorkerToken(t *testing.T) {
	resolve := workerResolver(auth.CallsWorker{CredentialID: "c1"}, nil)
	h := &captureHandler{}
	err := NewCallsWorkerStreamInterceptor(resolve, nil, nil)(nil, streamWithAuthHeader("Bearer "+goodWorkerToken), streamMethod, h.handle)
	if status.Code(err) != codes.Unauthenticated || h.called {
		t.Fatalf("a Bearer worker token was not refused: %v called=%v", err, h.called)
	}
	err = NewCallsWorkerAwareStreamInterceptor(fallthroughInterceptor, resolve, nil, nil)(nil, streamWithAuthHeader("Bearer "+goodWorkerToken), streamMethod, h.handle)
	if status.Code(err) != codes.Unauthenticated || h.called {
		t.Fatalf("the chain accepted a Bearer worker token: %v", err)
	}
	if !hasReservedTokenPrefix(goodWorkerToken) {
		t.Fatal("the machine interceptors do not treat mql_cwk_ as reserved")
	}
}

func TestCallsWorkerInterceptorRefusesWhatDoesNotStand(t *testing.T) {
	cases := map[string]struct {
		header string
		err    error
		code   codes.Code
	}{
		"malformed":   {"CallsWorker mql_cwk_short", nil, codes.Unauthenticated},
		"unknown":     {"CallsWorker " + auth.CallsWorkerTokenPrefix + strings.Repeat("b", 43), nil, codes.Unauthenticated},
		"lookup down": {"CallsWorker " + goodWorkerToken, fmt.Errorf("%w: db", auth.ErrCallsWorkerUnavailable), codes.Unavailable},
	}
	for name, c := range cases {
		h := &captureHandler{}
		err := NewCallsWorkerStreamInterceptor(workerResolver(auth.CallsWorker{CredentialID: "c1"}, c.err), nil, nil)(nil, streamWithAuthHeader(c.header), streamMethod, h.handle)
		if status.Code(err) != c.code || h.called {
			t.Fatalf("%s: code %v (want %v) called=%v", name, status.Code(err), c.code, h.called)
		}
		if err != nil && strings.Contains(err.Error(), goodWorkerToken) {
			t.Fatalf("%s: the token is in the error", name)
		}
	}
}

func TestCallsWorkerStreamPinsTheSurface(t *testing.T) {
	for payload, want := range map[any]bool{
		&memqlv1.MemqlClientMessage_ExecuteQuery{}: true,
		&memqlv1.MemqlClientMessage_ClientHello{}:  true,
		&memqlv1.MemqlClientMessage_Subscribe{}:    false,
		&memqlv1.MemqlClientMessage_ConceptsList{}: false,
		&memqlv1.MemqlClientMessage_RotateAuth{}:   false,
	} {
		if got := isCallsWorkerPayload(payload); got != want {
			t.Fatalf("%T admitted=%v, want %v", payload, got, want)
		}
	}
}

// TestCallsWorkerSchemeIsAdmittedOnTheMemqlStreamOnly: the chain is the one server's chain, so a
// worker credential on any other method (WorkerService among them) is refused before the
// resolver is asked and before the handler runs (task review I1).
func TestCallsWorkerSchemeIsAdmittedOnTheMemqlStreamOnly(t *testing.T) {
	asked := false
	resolve := func(ctx context.Context, token string) (auth.CallsWorker, error) {
		asked = true
		return auth.CallsWorker{CredentialID: "c1"}, nil
	}
	for _, method := range []string{"/znasllc.memql.v1.WorkerService/Stream", "/znasllc.memql.v1.NodeService/Stream", "", "/x/y"} {
		for name, intr := range map[string]grpc.StreamServerInterceptor{
			"bare":  NewCallsWorkerStreamInterceptor(resolve, nil, nil),
			"aware": NewCallsWorkerAwareStreamInterceptor(fallthroughInterceptor, resolve, nil, nil),
		} {
			h := &captureHandler{}
			err := intr(nil, streamWithAuthHeader("CallsWorker "+goodWorkerToken), &grpc.StreamServerInfo{FullMethod: method}, h.handle)
			if status.Code(err) != codes.Unauthenticated || h.called || asked {
				t.Fatalf("%s on %q: code=%v called=%v resolverAsked=%v", name, method, status.Code(err), h.called, asked)
			}
		}
	}
	h := &captureHandler{}
	if err := NewCallsWorkerStreamInterceptor(resolve, nil, nil)(nil, streamWithAuthHeader("CallsWorker "+goodWorkerToken), streamMethod, h.handle); err != nil || !h.called {
		t.Fatalf("the stream method was refused: %v", err)
	}
}

// TestGatewayRefusesTheCallsWorkerCredential: the HTTP query gateway forwards the raw
// Authorization header, so it must refuse the credential itself (security review M1).
func TestGatewayRefusesTheCallsWorkerCredential(t *testing.T) {
	for _, header := range []string{"CallsWorker " + goodWorkerToken, "callsworker " + goodWorkerToken, "Bearer " + goodWorkerToken} {
		req := httptest.NewRequest(http.MethodPost, "/healthz/memql/query", strings.NewReader(`{"query":"x"}`))
		req.Header.Set("Authorization", header)
		rec := httptest.NewRecorder()
		(&Gateway{}).handleQuery(rec, req)
		if rec.Code != http.StatusUnauthorized {
			t.Fatalf("%q: status %d", header[:12], rec.Code)
		}
	}
}

// blockingHandler holds the stream open until released, like a real stream's receive loop.
type blockingHandler struct{ release chan struct{} }

func (h *blockingHandler) handle(any, grpc.ServerStream) error {
	<-h.release
	return nil
}

func withFastRecheck(t *testing.T) {
	oldRecheck, oldRetry := callsWorkerRecheck, callsWorkerRetry
	callsWorkerRecheck, callsWorkerRetry = 20*time.Millisecond, 5*time.Millisecond
	t.Cleanup(func() { callsWorkerRecheck, callsWorkerRetry = oldRecheck, oldRetry })
}

// TestOpenWorkerStreamIsCheckedOnATimerAndEndsWhenItNoLongerStands: no frame arrives on the
// stream, yet it is ended once the record says the credential is gone, and not before.
func TestOpenWorkerStreamIsCheckedOnATimerAndEndsWhenItNoLongerStands(t *testing.T) {
	withFastRecheck(t)
	var gone atomic.Bool
	var checks atomic.Int32
	stands := func(context.Context, auth.CallsWorker) (bool, error) {
		checks.Add(1)
		return !gone.Load(), nil
	}
	h := &blockingHandler{release: make(chan struct{})}
	defer close(h.release)
	result := make(chan error, 1)
	go func() {
		result <- NewCallsWorkerStreamInterceptor(workerResolver(auth.CallsWorker{CredentialID: "c1"}, nil), stands, nil)(
			nil, streamWithAuthHeader("CallsWorker "+goodWorkerToken), streamMethod, h.handle)
	}()
	deadline := time.Now().Add(5 * time.Second)
	for checks.Load() < 3 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	select {
	case err := <-result:
		t.Fatalf("a standing credential's stream ended: %v", err)
	default:
	}
	gone.Store(true)
	select {
	case err := <-result:
		if status.Code(err) != codes.Unauthenticated {
			t.Fatalf("ended with %v, want Unauthenticated", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the stream was not ended after the credential stopped standing")
	}
}

// TestOpenWorkerStreamFailsClosedAfterARunOfUnreadableChecks: a failed read is retried and does
// not end the stream at once, but a bounded run of them does, as Unavailable.
func TestOpenWorkerStreamFailsClosedAfterARunOfUnreadableChecks(t *testing.T) {
	withFastRecheck(t)
	var calls atomic.Int32
	stands := func(context.Context, auth.CallsWorker) (bool, error) {
		calls.Add(1)
		return false, errors.New("read failed")
	}
	h := &blockingHandler{release: make(chan struct{})}
	defer close(h.release)
	err := NewCallsWorkerStreamInterceptor(workerResolver(auth.CallsWorker{CredentialID: "c1"}, nil), stands, nil)(
		nil, streamWithAuthHeader("CallsWorker "+goodWorkerToken), streamMethod, h.handle)
	if status.Code(err) != codes.Unavailable || calls.Load() != callsWorkerUncheckedLimit {
		t.Fatalf("code=%v after %d checks, want Unavailable after %d", status.Code(err), calls.Load(), callsWorkerUncheckedLimit)
	}
}
