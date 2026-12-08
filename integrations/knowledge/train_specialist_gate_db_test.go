package knowledge

// train_specialist_gate_db_test.go -- mayTrain against a real database
// (MEMQL_REQUIRE_DB=1 makes a missing one a failure).
//
// train_specialist_gate_test.go fakes the one read the gate makes, the run
// row through workRunForOwner. This case writes the run with createWorkRun, as
// the goal opener does, and has the gate read it back on another replica under
// the context a run step executes in (auth.ContextWithPersistedOwner with no
// captured grant, then the run; app/work_execution_context.go). A shape that
// stopped projecting the template, the trigger or the input, an owner filter
// that missed the stand-in, or a destination cut that hid the row would refuse
// every training run the engine opens, and fails here instead.

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	work "github.com/znasllc-io/memql/component/work"
	"github.com/znasllc-io/memql/core/common"
)

func TestTheGateReadsTheEnginesTrainingRunFromTheDatabaseDB(t *testing.T) {
	f := newSeedReplicas(t)
	prefix := fmt.Sprintf("train-gate-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = f.db.ExecContext(context.Background(), `DELETE FROM "MemoryNodes" WHERE concept='v1:work:run' AND id LIKE $1`, "%"+prefix+"%")
	})

	// openRun writes the run as the goal opener does: under the owner, with
	// internal origin for the server-only write.
	openRun := func(owner, runId, triggeredBy string, input map[string]any) {
		t.Helper()
		call, err := langparser.RenderCall("createWorkRun", map[string]any{
			"runId": runId, "automationName": trainSpecialistTemplate, "templateFingerprint": "test",
			"input": input, "triggeredBy": triggeredBy, "status": "running",
			"startedAt": time.Now().UTC().Format(time.RFC3339),
		})
		require.NoError(t, err)
		opener := auth.ContextWithInternalOrigin(auth.ContextWithUserActor(context.Background(), owner))
		_, err = f.ea.Execute(opener, "mutation "+call)
		require.NoError(t, err)
	}
	// inStep is the context the run's step executes under on another replica.
	inStep := func(owner, runId string) context.Context {
		t.Helper()
		ctx, err := auth.ContextWithPersistedOwner(context.Background(), owner, nil, nil)
		require.NoError(t, err)
		return common.ContextWithRun(ctx, common.RunContext{RunId: runId, OwnerUserId: owner, StepKey: "train", Mode: common.RunModeLive})
	}

	t.Run("AnApprovedTrainingRequest", func(t *testing.T) {
		owner, runId := prefix+"-person", prefix+"-approved"
		openRun(owner, runId, work.TriggeredByApprovedTraining, map[string]any{
			"domainId": "customer-relations", "specialistId": "support-agent", "topic": "Customer relations", "mode": "initial",
		})
		step := inStep(owner, runId)
		require.NoError(t, f.b.mayTrain(step, "customer-relations", "support-agent", "Customer relations", "initial"),
			"the stored run is the engine's own training run for these inputs")
		requireSeedPartRefusal(t, trainingAttempt{err: f.b.mayTrain(step, "another-domain", "support-agent", "Customer relations", "initial")},
			"the same run asked to train another domain")
	})

	// The refresh cadence opens an ownerless domain's run as the bare id
	// "system" (knowledgeOpenRefreshWorkflow), and the run's step acts as that
	// id under a stand-in role.
	t.Run("TheRefreshCadenceForAnOwnerlessDomain", func(t *testing.T) {
		runId := prefix + "-cadence"
		openRun("system", runId, trainingOpenedByCadence, map[string]any{
			"domainId": "customer-relations", "specialistId": "", "topic": "Customer Relations", "mode": "refresh",
		})
		require.NoError(t, f.b.mayTrain(inStep("system", runId), "customer-relations", "", "Customer Relations", "refresh"))
	})
}
