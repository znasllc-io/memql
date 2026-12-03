package steps

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/actions"
	"github.com/znasllc-io/memql/component/actions/pin"
	"github.com/znasllc-io/memql/component/automations"
	"github.com/znasllc-io/memql/component/memql"
)

func TestReviewedGoalCannotUseClusterEventOrAmbientCapability(t *testing.T) {
	ctx := memql.WithReviewedGoalExecution(context.Background())
	_, err := (&EventExecutor{}).Execute(ctx, &automations.Step{Event: &automations.EventStepConfig{Topic: "test.record"}}, &Context{})
	require.ErrorContains(t, err, "owner-authorized connector")
	action := &actions.Action{Name: "readLocal", Version: 1, Capability: "fs.readFile", Enabled: true}
	_, err = (&ActionExecutor{}).executeAuthored(ctx, &Context{}, action, pin.Ref{ID: "readLocal", Version: 1}, nil, "")
	require.ErrorContains(t, err, "owner-scoped connector")
}
