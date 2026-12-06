package work

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestGoalOperationBindsAllArgumentsAndDisclosesDestruction(t *testing.T) {
	makeEffect := func(args map[string]any) GoalPlanEffect {
		effect, err := GoalOperationEffect("mutation", "users.removeMember", args)
		require.NoError(t, err)
		return effect
	}
	reviewed := makeEffect(map[string]any{"userId": "Maya", "accessToken": "private", "document": "private contents"})
	require.True(t, reviewed.Destructive)
	require.Contains(t, reviewed.Description, "Maya")
	require.NotContains(t, reviewed.Description, "private")
	require.NoError(t, reviewed.Validate())
	plan := GoalPlan{Steps: []GoalPlanStep{{Effects: []GoalPlanEffect{reviewed}}}}
	require.True(t, plan.Covers(makeEffect(map[string]any{"document": "private contents", "accessToken": "private", "userId": "Maya"})))
	require.False(t, plan.Covers(makeEffect(map[string]any{"document": "different", "accessToken": "private", "userId": "Maya"})))
	require.False(t, plan.Covers(makeEffect(map[string]any{"document": "private contents", "accessToken": "private", "userId": "Alex"})))
}

func TestGoalOperationDisclosesWorkbenchAndHTTPImpact(t *testing.T) {
	for _, tc := range []struct {
		action      string
		args        map[string]any
		destructive bool
		text        string
	}{
		{"exec", map[string]any{"command": "private script contents"}, true, "delete or overwrite"},
		{"fs_write", map[string]any{"path": "release.txt", "content": "private contents"}, true, "release.txt"},
		{"http_fetch", map[string]any{"url": "https://example.com/private?token=private", "method": "PATCH"}, true, "example.com"},
		{"fs_read", map[string]any{"path": "release.txt"}, false, "release.txt"},
	} {
		e, err := GoalOperationEffect("builtin", "workbench.workbenchDispatchHost", map[string]any{"action": tc.action, "args": tc.args})
		require.NoError(t, err)
		require.Equal(t, tc.destructive, e.Destructive)
		require.Contains(t, e.Description, tc.text)
		require.NotContains(t, e.Description, "private")
	}
}
