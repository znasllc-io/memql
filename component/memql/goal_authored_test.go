package memql

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/work"
	"github.com/znasllc-io/memql/core/common"
)

func TestGoalWebhookPreflightChecksAuthorityAndDestinationWithoutSending(t *testing.T) {
	var deliveries, reviews atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { deliveries.Add(1); w.WriteHeader(http.StatusNoContent) }))
	defer srv.Close()
	engine := newTestEngineForWebhook()
	engine.tools = newToolRegistry()
	tool := &Tool{Name: "postReview", Handler: &ToolHandler{Type: "webhook", URL: fixedURL(srv.URL), Method: "POST"}}
	require.NoError(t, engine.tools.Upsert(tool))
	engine.goalEffectReviewer = goalEffectCheck(func(ctx context.Context, owner, run string, e work.GoalPlanEffect) (string, error) {
		reviews.Add(1)
		require.Equal(t, "action:send", work.GoalPreDispatch(ctx))
		require.True(t, e.Destructive)
		return "pending", nil
	})
	owned := WithReviewedGoalExecution(common.ContextWithRun(auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: "owner"}), common.RunContext{OwnerUserId: "owner", RunId: "run", GoalId: "goal", StepKey: "send"}))
	_, err := engine.GoalToolEffect(owned, tool.Name, nil)
	require.ErrorContains(t, err, "agent-only")
	require.ErrorContains(t, engine.PreflightGoalTool(owned, tool.Name, "action:send", nil), "agent-only")
	actor := WithActingAgentRole(owned, "specialist")
	_, err = engine.GoalToolEffect(actor, tool.Name, nil)
	require.ErrorContains(t, err, "blocked")
	require.ErrorContains(t, engine.PreflightGoalTool(actor, tool.Name, "action:send", nil), "blocked")
	require.Zero(t, reviews.Load())
	require.Zero(t, deliveries.Load())
	engine.config.WebhookAllowedHosts = []string{hostOf(srv)}
	e, err := engine.GoalToolEffect(actor, tool.Name, nil)
	require.NoError(t, err)
	require.NotNil(t, e)
	var wait *work.HumanWait
	require.ErrorAs(t, engine.PreflightGoalTool(actor, tool.Name, "action:send", nil), &wait)
	require.EqualValues(t, 1, reviews.Load())
	require.Zero(t, deliveries.Load())
}
