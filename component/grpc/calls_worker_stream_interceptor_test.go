package memql

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/znasllc-io/memql/component/auth"
	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
)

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
	intr := NewCallsWorkerStreamInterceptor(workerResolver(auth.CallsWorker{CredentialID: "c1", OwnerUserID: "u1"}, nil), nil)
	h := &captureHandler{}
	if err := intr(nil, streamWithAuthHeader("CallsWorker "+goodWorkerToken), &grpc.StreamServerInfo{}, h.handle); err != nil {
		t.Fatalf("a standing credential was refused: %v", err)
	}
	w, ok := auth.CallsWorkerFrom(h.gotCtx)
	if !ok || w.CredentialID != "c1" || w.OwnerUserID != "u1" {
		t.Fatalf("the stream carries no worker: %+v", w)
	}
}

func TestCallsWorkerInterceptorFallsThroughOnAnyOtherScheme(t *testing.T) {
	intr := NewCallsWorkerStreamInterceptor(workerResolver(auth.CallsWorker{CredentialID: "c1"}, nil), nil)
	h := &captureHandler{}
	if err := intr(nil, streamWithAuthHeader("Bearer eyJhbGciOi"), &grpc.StreamServerInfo{}, h.handle); err != nil || !h.called {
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
	err := NewCallsWorkerStreamInterceptor(resolve, nil)(nil, streamWithAuthHeader("Bearer "+goodWorkerToken), &grpc.StreamServerInfo{}, h.handle)
	if status.Code(err) != codes.Unauthenticated || h.called {
		t.Fatalf("a Bearer worker token was not refused: %v called=%v", err, h.called)
	}
	err = NewCallsWorkerAwareStreamInterceptor(fallthroughInterceptor, resolve, nil)(nil, streamWithAuthHeader("Bearer "+goodWorkerToken), &grpc.StreamServerInfo{}, h.handle)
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
		err := NewCallsWorkerStreamInterceptor(workerResolver(auth.CallsWorker{CredentialID: "c1"}, c.err), nil)(nil, streamWithAuthHeader(c.header), &grpc.StreamServerInfo{}, h.handle)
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
