package work

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/memql"
)

// The OS browser and the personal work directory use different readers of the
// same journal.
// Keep the person and database identical while varying only their destination.
func TestDeployableHistoryAcrossMemQLOSAndADeployable(t *testing.T) {
	db, bff, planners, probe := compileDB(t)
	engine := bff.engine.(*memql.MemQLEngine)
	owner := canonicalUser("compile-alice")
	scopes := []string{"", "site:canvas:production", "site:canvas:sandbox", "site:second:production", "site:second:sandbox"}
	goals := make([]string, len(scopes))
	runs := make([]string, len(scopes))
	reader := func(scope string) context.Context {
		return auth.ContextWithAccess(actorCtx(owner), &auth.AccessContext{UserId: owner, Role: auth.RoleOwner, WorkScope: scope})
	}
	directory := func(ctx context.Context) []string {
		t.Helper()
		query, err := engine.PersonalWorkGoals(ctx, "", nil, "")
		require.NoError(t, err)
		var ids []string
		require.NoError(t, db.NewSelect().TableExpr("(?) h", query).ColumnExpr("h.id").Scan(ctx, &ids))
		return ids
	}
	for n, scope := range scopes {
		ctx := reader(scope)
		require.Empty(t, directory(ctx), "first visit to %q", scope)
		nodes, err := bff.handleCreateGoal(ctx, map[string]any{"statement": "Review receipts", "requestedVia": "ask"}, 0)
		require.NoError(t, err)
		reply := decodeReply(t, nodes)
		goals[n], runs[n] = reply["goalId"].(string), reply["runId"].(string)
		// Deliver the run without the BFF's session. A receiving replica must
		// rediscover the destination before loading or updating the journal.
		planners[0].HandleRunEvent(runEvent(runs[n], "compiling", "work.compile", owner))
		got := awaitCompile(t, probe)
		require.True(t, got.hasAuthority)
		require.Equal(t, scope, got.authority.WorkScope)
		finishCompile(t, probe)
	}
	for n, scope := range scopes {
		ctx := reader(scope)
		require.Equal(t, []string{goals[n]}, directory(ctx))
		rows, err := bff.store().query(ctx, "query workGoalsBrowse()")
		require.NoError(t, err)
		require.Len(t, rows, 1)
		require.Equal(t, goals[n], rows[0]["id"])
		for m := range scopes {
			row, err := bff.store().runForOwner(ctx, runs[m])
			require.NoError(t, err)
			if n == m {
				require.Equal(t, runs[n], row["id"])
			} else {
				require.Empty(t, row)
			}
		}
	}
}
