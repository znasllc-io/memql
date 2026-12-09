package memql

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
)

// The allowlist is exactly three constructs, the full registry key only (a bare name, or the same name under another namespace, is refused), and a context with
// no worker is not judged here. (The pin through the real engine is
// integrations/calls TestWorkerStreamRefusesEveryOtherConstruct.)
func TestCallsWorkerPinAdmitsOnlyTheThreeProcessingConstructs(t *testing.T) {
	worker := auth.ContextWithCallsWorker(context.Background(), auth.CallsWorker{CredentialID: "cred"})
	builtin := func(origin, name string) *Function {
		return &Function{Name: name, Origin: origin, Type: FunctionTypeBuiltin}
	}
	for _, name := range []string{"callsProcessingRooms", "callsProcessingLease", "callsProcessingPublish"} {
		admitted, err := refuseCallsWorkerOffSurface(worker, builtin("calls/builtins.memql", name), name)
		require.NoError(t, err, name)
		require.True(t, admitted, name)
	}
	refused := map[string]*Function{
		"another namespace, same name":     builtin("foo/builtins.memql", "callsProcessingRooms"),
		"another namespace, lease":         builtin("foo/builtins.memql", "callsProcessingLease"),
		"no namespace at all":              builtin("", "callsProcessingPublish"),
		"a name that only starts the same": builtin("calls/builtins.memql", "callsProcessingLeaseX"),
		"another builtin of calls":         builtin("calls/builtins.memql", "callsWorkerCredentialCreate"),
		"a query of the same name":         {Name: "callsProcessingRooms", Origin: "calls/queries.memql", Type: FunctionTypeUserDefined},
		"no construct":                     nil,
	}
	for name, fn := range refused {
		admitted, err := refuseCallsWorkerOffSurface(worker, fn, "callsProcessingRooms")
		require.ErrorContains(t, err, CodeCapabilityNotHeld, name)
		require.False(t, admitted, name)
	}
	admitted, err := refuseCallsWorkerOffSurface(context.Background(), builtin("calls/builtins.memql", "callsWorkerCredentialCreate"), "x")
	require.NoError(t, err)
	require.False(t, admitted, "a context with no worker is not judged by the pin")
	blank := auth.ContextWithCallsWorker(context.Background(), auth.CallsWorker{})
	admitted, err = refuseCallsWorkerOffSurface(blank, nil, "anything")
	require.NoError(t, err)
	require.False(t, admitted, "a blank credential id is no worker")
}
