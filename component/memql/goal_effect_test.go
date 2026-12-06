package memql

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/language/ast"
	"github.com/znasllc-io/memql/component/work"
	"github.com/znasllc-io/memql/core/common"
)

type goalEffectCheck func(context.Context, string, string, work.GoalPlanEffect) (string, error)

func (f goalEffectCheck) ReviewGoalEffect(ctx context.Context, owner, run string, effect work.GoalPlanEffect) (string, error) {
	return f(ctx, owner, run, effect)
}

func TestDynamicGoalEffectsParkOnlyOwnedWorkAndPreserveTheReview(t *testing.T) {
	ctx := auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: "maya"})
	owned := withDynamicGoalAction(common.ContextWithRun(ctx, common.RunContext{RunId: "run", GoalId: "goal", OwnerUserId: "maya"}))
	engine := &MemQLEngine{}
	const target = "users.removeUserFromGroup"
	args := map[string]any{"userId": "maya", "groupId": "client"}
	require.NoError(t, engine.reviewDynamicGoalAction(withDynamicGoalAction(ctx), "mutation", target, args))
	require.ErrorContains(t, engine.reviewDynamicGoalAction(owned, "mutation", target, args), "unavailable")
	accepted := false
	engine.goalEffectReviewer = goalEffectCheck(func(c context.Context, owner, id string, effect work.GoalPlanEffect) (string, error) {
		require.False(t, dynamicGoalAction(c), "review journal writes cannot recursively request permission")
		require.Equal(t, "maya", owner)
		require.Equal(t, "run", id)
		expected, err := work.GoalOperationEffect("mutation", target, args)
		require.NoError(t, err)
		require.Equal(t, expected, effect)
		if accepted {
			return "", nil
		}
		return "change", nil
	})
	err := engine.reviewDynamicGoalAction(owned, "mutation", target, args)
	var wait *work.HumanWait
	require.ErrorAs(t, err, &wait)
	require.Equal(t, "change", wait.ApprovalID)
	accepted = true
	require.NoError(t, engine.reviewDynamicGoalAction(owned, "mutation", target, args))
	other := auth.ContextWithAccess(owned, &auth.AccessContext{UserId: "someone-else"})
	require.ErrorContains(t, engine.reviewDynamicGoalAction(other, "mutation", target, args), "owner")
}

func TestGoalMutationEffectUsesCompiledWriteKind(t *testing.T) {
	fn := &Function{Name: "setNickname", MutationTemplate: &FunctionMutationTemplate{Kind: ast.MutationKindUpdate, Concept: "v1:users:profile"}}
	args := map[string]any{"userId": "user-a"}
	update, err := GoalMutationEffect(fn, args)
	require.NoError(t, err)
	require.True(t, update.Destructive)
	require.Contains(t, update.Description, "replace existing values")
	fn.MutationTemplate.Kind = ast.MutationKindInsert
	insert, err := GoalMutationEffect(fn, args)
	require.NoError(t, err)
	require.False(t, insert.Destructive)
	require.NotEqual(t, update.Binding, insert.Binding)
	fn.MutationTemplate.IDTemplate = "args.userId"
	keyed, err := GoalMutationEffect(fn, args)
	require.NoError(t, err)
	require.True(t, keyed.Destructive)
	require.NotEqual(t, insert.Binding, keyed.Binding)
}

func TestRawGoalMutationIdentifiesTheRecordAndBindsItsPayload(t *testing.T) {
	m := MutationNode{Kind: ast.MutationKindUpdate, Concept: "v1:users:profile", ID: "maya", PayloadRaw: `{"nickname":"private input"}`}
	a, err := rawGoalMutationEffect(m)
	require.NoError(t, err)
	require.True(t, a.Destructive)
	require.Contains(t, a.Description, "maya")
	require.NotContains(t, a.Description, "private input")
	m.PayloadRaw = "{}"
	b, err := rawGoalMutationEffect(m)
	require.NoError(t, err)
	require.NotEqual(t, a.Binding, b.Binding)
}
