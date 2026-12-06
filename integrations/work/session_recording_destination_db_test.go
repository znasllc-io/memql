package work

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
	workerservice "github.com/znasllc-io/memql/component/worker"
)

// AN APP SESSION'S RECORDING IS KEPT WHERE ITS CALL ACTS.
//
// A tool-free turn made from a deployable is answered by the person's app
// (component/memql AppDoorForDeployableWork), and the session that answers it
// is recorded like any other: a goal, a run, and the answer as a step. The
// replica holding the machine writes those under the context the call arrived
// on (component/worker SessionRunner.Run), which for a forwarded call is the
// caller's verified authority, its Work destination included. So the
// recording is the deployable's: readable there, and not from MemQL OS or from
// the deployable's other destination.
//
// The writer does nothing of its own to make that so. It borrows the owner's
// actor on the context it is handed (ownerActor), which keeps the destination
// of the same person's actor, and the engine stamps what is written from that
// actor. This test is what fails if either stops being true, and it is why the
// app door could be opened to such a turn without the recording moving the
// deployable's work into MemQL OS.
func TestAnAppSessionsRecordingIsKeptWhereItsCallActs(t *testing.T) {
	_, bff, _, _ := compileDB(t)
	owner := canonicalUser("compile-alice")
	writer := NewSessionWriter(bff.engine, testLogger())
	standing := func(scope string) context.Context {
		return auth.ContextWithAccess(actorCtx(owner), &auth.AccessContext{UserId: owner, Role: auth.RoleOwner, WorkScope: scope})
	}
	scopes := []string{"", "site:canvas:production", "site:canvas:sandbox"}
	runs := make([]string, len(scopes))
	for n, scope := range scopes {
		ctx := standing(scope)
		sessionId := fmt.Sprintf("v1:worker:appSession:recorded-%d", n)
		runId, err := writer.OpenRecording(ctx, workerservice.RecordingOpen{
			SessionId: sessionId, OwnerUserId: owner, App: "claude-code", Prompt: "classify", ModelCall: true,
		})
		require.NoError(t, err, "open the recording in %q", scope)
		require.NotEmpty(t, runId)
		runs[n] = runId
		// The answer is written by the same writer under the same context,
		// and it updates the run: a recording opened in one destination and
		// closed from another would not find the run to close.
		require.NoError(t, writer.CloseRecording(ctx, workerservice.RecordingClose{
			SessionId: sessionId, OwnerUserId: owner, RunId: runId, Seq: 1,
			Status: workerservice.AppSessionStatusEnded, Answer: []byte(`{"complexity":"trivial"}`),
		}), "close the recording in %q", scope)
	}
	for n, scope := range scopes {
		ctx := standing(scope)
		for m := range scopes {
			row, err := bff.store().runForOwner(ctx, runs[m])
			require.NoError(t, err)
			if n != m {
				require.Empty(t, row, "the recording made in %q is readable from %q", scopes[m], scope)
				continue
			}
			require.Equal(t, runs[n], row["id"], "the recording made in %q is not readable there", scope)
			require.Equal(t, "succeeded", row["status"], "the answer closed the run where it was opened")
		}
	}
}
