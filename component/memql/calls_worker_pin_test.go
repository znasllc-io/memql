package memql

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
)

// The allowlist is exactly three constructs, a bare name or a registry key, and a context with
// no worker is not judged here. (The pin through the real engine is
// integrations/calls TestWorkerStreamRefusesEveryOtherConstruct.)
func TestCallsWorkerPinAdmitsOnlyTheThreeProcessingConstructs(t *testing.T) {
	worker := auth.ContextWithCallsWorker(context.Background(), auth.CallsWorker{CredentialID: "cred"})
	for _, name := range []string{"callsProcessingRooms", "callsProcessingLease", "callsProcessingPublish", "calls.callsProcessingLease"} {
		admitted, err := refuseCallsWorkerOffSurface(worker, name)
		require.NoError(t, err, name)
		require.True(t, admitted, name)
	}
	for _, name := range []string{"", "callsWorkerCredentialCreate", "callsProcessingLeaseX", "createCallsWorkerCredential", "calls.callsMediaServerById", "xcallsProcessingRooms"} {
		admitted, err := refuseCallsWorkerOffSurface(worker, name)
		require.ErrorContains(t, err, CodeCapabilityNotHeld, name)
		require.False(t, admitted, name)
	}
	admitted, err := refuseCallsWorkerOffSurface(context.Background(), "callsWorkerCredentialCreate")
	require.NoError(t, err)
	require.False(t, admitted, "a context with no worker is not judged by the pin")
	blank := auth.ContextWithCallsWorker(context.Background(), auth.CallsWorker{})
	admitted, err = refuseCallsWorkerOffSurface(blank, "anything")
	require.NoError(t, err)
	require.False(t, admitted, "a blank credential id is no worker")
}
