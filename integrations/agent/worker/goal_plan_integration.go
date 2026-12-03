//go:build agent || utcp

package worker

import (
	"context"
	"errors"
	"fmt"

	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/memql"
)

func (i *Integration) goalMachineReviewResult(ctx context.Context, req Request, operation map[string]any, target string, labels map[string]string) ([]memorynodes.MemoryNode, error) {
	grant, err := i.dispatcher.permissions.Find(ctx, permissionRequest(req))
	status, id := "approved", ""
	if err != nil {
		id, err = i.dispatcher.reviewMissingMachineEffect(ctx, err, req, operation)
		if err != nil {
			return nil, err
		}
		status = "awaiting_user"
	} else if grant != nil {
		id = grant.ID
	} else {
		return nil, fmt.Errorf("the signed plan changed; retry this machine request")
	}
	if status == "approved" && i.dispatcher.destination != nil {
		err := checkMachineDestination(ctx, i.dispatcher.destination, req, grant.Scope.RegistrationID, grant.Scope.MachineID)
		var dest *memql.ExecutionDestinationRequired
		if errors.As(err, &dest) {
			// The owner explicitly selected another destination. Preserve that
			// decision until they approve moving this goal to the reviewed machine.
			subject := map[string]any{"agentId": req.AgentId, "summary": fmt.Sprintf("Move this work from %s to %s for the reviewed %s action.", dest.From, grant.Scope.MachineLabel, req.Action), "executionDestination": dest.Subject(), "goalPlanApprovalId": grant.ID}
			id, err = i.ScopeRequester(ctx, req.OwnerUserId, req.RunId, subject)
			if err != nil {
				return nil, err
			}
			status = "awaiting_user"
		} else if err != nil {
			return nil, err
		}
	}
	return goalMachineStatusResult(status, id, req.RunId, target, labels), nil
}
