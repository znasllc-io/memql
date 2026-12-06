package work

import (
	"context"
	"encoding/json"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/common"
)

func TestPlanningRetryDB(t *testing.T) {
	a, b := freshActsDBPair(t, openActsDB(t), openActsDB(t))
	require.NoError(t, a.eng.RegisterIntegration(a.i))
	require.NoError(t, b.eng.RegisterIntegration(b.i))
	a.i.EnableCompileViaEvent()
	b.i.EnableCompileViaEvent()
	person := func(owner string) context.Context {
		ctx := auth.ContextWithClaims(context.Background(), map[string]any{"sub": owner, "role": "owner"})
		return auth.ContextWithAccess(ctx, &auth.AccessContext{UserId: owner, Role: auth.RoleOwner})
	}
	input := map[string]any{"conversation": map[string]any{"id": "saved-conversation", "turnId": "original-turn"}}
	seed := func(t *testing.T) (string, string) {
		t.Helper()
		goal, run := newRowId(goalConcept), newRowId(runConcept)
		a.write(t, "createWorkGoal", map[string]any{"goalId": goal, "statement": "Check the fleet inventory", "origin": "user", "requestedVia": "ask", "input": input, "ceilings": map[string]any{"maxModelCalls": 9}})
		a.write(t, "createWorkRun", map[string]any{"runId": run, "goalId": goal, "mode": modeLive, "triggeredBy": "manual",
			"automationName": compilingAutomationName, "templateFingerprint": "", "status": runStatusCompiling, "startedAt": rfc(time.Now()), "input": input,
			"routing": map[string]any{"noPaidProviders": true, "destination": "auto"}})
		a.write(t, "updateWorkRun", map[string]any{"runId": run, "status": runStatusFailed, "errorCode": "compile_failed", "finishedAt": rfc(time.Now())})
		return goal, run
	}
	t.Run("one retry across replicas and one receipt across lost replies", func(t *testing.T) {
		goal, run := seed(t)
		args := map[string]any{"runId": run, "source": "app:codex"}
		var wg sync.WaitGroup
		errs := make([]error, 2)
		reply := make([]string, 2)
		for n, peer := range []actsDB{a, b} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				result, err := peer.eng.Execute(person(a.owner), "builtin "+call("retryWorkPlanning", args))
				errs[n] = err
				if err == nil {
					raw, encodeErr := json.Marshal(memql.MaterializeRows(result)[0]["payload"])
					errs[n] = encodeErr
					reply[n] = string(raw)
				}
			}()
		}
		wg.Wait()
		for _, err := range errs {
			require.NoError(t, err)
		}
		require.JSONEq(t, reply[0], reply[1])
		runs := a.query(t, a.owner, "query "+call("workRunsForGoal", map[string]any{"goalId": goal}))
		require.Len(t, runs, 2)
		retry := runs[0]
		require.Equal(t, runStatusCompiling, rowString(retry, "status"))
		require.Equal(t, input, rowMap(retry, "input"))
		route := common.RouteChoiceFrom(retry["routing"])
		require.True(t, route.NoPaidProviders)
		require.Equal(t, "auto", route.Destination)
		require.Equal(t, "app:codex", route.Source)
		require.Equal(t, runStatusFailed, rowString(a.runRow(t, run), "status"))
		_, err := a.i.handleRetryWorkPlanning(person(a.owner), map[string]any{"runId": run, "source": "app:claude-code"}, 0)
		require.Error(t, err)
	})
	t.Run("a journaled step or another owner cannot retry", func(t *testing.T) {
		goal, run := seed(t)
		args := map[string]any{"runId": run, "source": "app:codex"}
		_, err := a.i.handleRetryWorkPlanning(person(newRowId("v1:identity:user")), args, 0)
		require.Error(t, err)
		_, err = a.i.handleRetryWorkPlanning(common.ContextWithRun(person(a.owner), common.RunContext{RunId: "another-run", GoalId: goal}), args, 0)
		require.Error(t, err)
		a.writeVersion(t, run, run, "inventory", 0, 1, nil, "inventory recorded", nil)
		_, err = a.i.handleRetryWorkPlanning(person(a.owner), args, 0)
		require.Error(t, err)
		require.Len(t, a.query(t, a.owner, "query "+call("workRunsForGoal", map[string]any{"goalId": goal})), 1)
	})
}
