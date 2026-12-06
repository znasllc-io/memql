package work

import (
	"maps"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestRetryPlanningAdmitsOnlyOriginalOrExplicitPreplanFailures(t *testing.T) {
	const source = "e2a267e4-20b4-4949-b75c-cf281cef8033"
	goal := map[string]any{"id": "v1:work:goal:g", "ownerUserId": "u", "status": "open", "requestedVia": "ask", "origin": "user"}
	run := map[string]any{"id": source, "goalId": "g", "ownerUserId": "v1:identity:user:u", "mode": "live", "status": "failed", "errorCode": "compile_failed", "automationName": "work.compile", "triggeredBy": "manual"}
	require.True(t, CanRetryPlanning(goal, run))
	for k, v := range map[string]any{"ownerUserId": "other", "goalId": "other", "mode": "replay", "status": "running", "errorCode": "step_failed", "automationName": "realPlan", "triggeredBy": "retryPlanning:invalid", "templateFingerprint": "sealed", "parentRunId": "delegate", "cancelRequested": true, "forkedFromRunId": "branch", "routing": map[string]any{"forVisitor": true}} {
		bad := maps.Clone(run)
		bad[k] = v
		require.False(t, CanRetryPlanning(goal, bad), k)
	}
	for k, v := range map[string]any{"status": "closed", "origin": "system", "requestedVia": "nexus", "parentRunId": "delegated", "acceptance": map[string]any{"acceptedBy": "u"}} {
		bad := maps.Clone(goal)
		bad[k] = v
		require.False(t, CanRetryPlanning(bad, run), k)
	}
	retry := maps.Clone(run)
	retry["id"] = PlanningRetryRunID(source)
	retry["triggeredBy"] = PlanningRetryPrefix + source
	require.Equal(t, retry["id"], PlanningRetryRunID("v1:work:run:"+source))
	require.True(t, CanRetryPlanning(goal, retry))
	retry["id"] = source
	require.False(t, CanRetryPlanning(goal, retry))
}
