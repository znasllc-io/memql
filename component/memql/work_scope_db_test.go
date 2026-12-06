package memql

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/language/parser"
)

func TestWorkScopeSeparatesOneOwnersConversationHistory(t *testing.T) {
	e, _, _ := sharedReadMergeEngine(t)
	owner := askTestActor()
	actor, _ := auth.AccessFromContext(owner)
	const create = `mutation createAskConversation(requestId:"same-intake",title:"Scope test")`
	scopes := []string{"", "site:canvas:production", "site:canvas:sandbox"}
	var ids []string
	call := func(ctx context.Context, q string) []map[string]any {
		t.Helper()
		res, err := e.Execute(ctx, q)
		require.NoError(t, err)
		return MaterializeRows(res)
	}
	for _, scope := range scopes {
		ac := *actor
		ac.WorkScope = scope
		ctx := auth.ContextWithAccess(owner, &ac)
		// The same request is idempotent in one environment and distinct across them.
		id := fmt.Sprint(call(ctx, create)[0]["id"])
		require.Equal(t, id, call(ctx, create)[0]["id"])
		require.NotContains(t, ids, id)
		ids = append(ids, id)
	}
	require.Len(t, ids, len(scopes))
	for i, scope := range scopes {
		ac := *actor
		ac.WorkScope = scope
		ctx := auth.ContextWithAccess(owner, &ac)
		history := call(ctx, `query myAskConversationsBrowse()`)
		require.Len(t, history, 1)
		require.Equal(t, ids[i], history[0]["id"])
		other := ids[(i+1)%len(ids)]
		require.Empty(t, call(ctx, fmt.Sprintf(`query askConversationById(conversationId:%s)`, parser.QuoteString(other))))
		_, _, err := e.executeWrite(ctx, MutationNode{Concept: "v1:os:askConversation", ID: other, PayloadRaw: `{"title":"Another scope"}`}, true)
		require.ErrorContains(t, err, errWorkScope.Error())
		require.Equal(t, SubscriptionDeny, AdmitSubscriptionRow(owner, &ac, "v1:os:askConversation", other, subPayload(t, map[string]any{"workScope": scopes[(i+1)%len(ids)], "ownerUserId": ac.UserId})))
		_, _, err = e.executeWrite(ctx, MutationNode{Concept: "v1:os:askConversation", ID: ids[i], PayloadRaw: `{"workScope":"another","title":"Another scope"}`}, true)
		require.Error(t, err)
	}
}

func TestWorkScopeChecksChangedWorkParents(t *testing.T) {
	e, _, _ := sharedReadMergeEngine(t)
	owner := askTestActor()
	prod, _ := auth.AccessFromContext(owner)
	prod.WorkScope = "site:canvas:production"
	other := *prod
	other.WorkScope = "site:canvas:sandbox"
	ctx := auth.ContextWithInternalOrigin(owner)
	sandbox := auth.ContextWithAccess(ctx, &other)
	call := func(ctx context.Context, name string, args map[string]any) error {
		t.Helper()
		query, err := parser.RenderCall(name, args)
		require.NoError(t, err)
		_, err = e.Execute(ctx, "mutation "+query)
		return err
	}
	fresh := fmt.Sprint(time.Now().UnixNano())
	goal, run := "scope-goal-"+fresh, "scope-run-"+fresh
	require.NoError(t, call(ctx, "createWorkGoal", map[string]any{"goalId": goal, "statement": "Exercise the Work journal", "origin": "user"}))
	args := map[string]any{"runId": run, "goalId": goal, "automationName": "scope", "templateFingerprint": "test", "triggeredBy": "manual", "status": "running", "startedAt": time.Now().UTC().Format(time.RFC3339Nano)}
	require.ErrorContains(t, call(sandbox, "createWorkRun", args), errWorkScope.Error())
	require.NoError(t, call(ctx, "createWorkRun", args))
	child := map[string]any{"goalId": "scope-child-" + fresh, "parentRunId": run, "statement": "Delegated job", "origin": "user"}
	require.ErrorContains(t, call(sandbox, "createWorkGoal", child), errWorkScope.Error())
	require.NoError(t, call(ctx, "createWorkGoal", child))
	args["goalId"] = "scope-absent-" + fresh
	args["runId"] = "scope-orphan-" + fresh
	require.ErrorContains(t, call(sandbox, "createWorkRun", args), errWorkScope.Error())
}
