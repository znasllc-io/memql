package memql

import (
	"context"
	"fmt"

	"github.com/znasllc-io/memql/component/auth"
)

const workGoalConcept = "v1:work:goal"

// People can edit their goal's statement and sharing. Only a native writer
// can attribute a goal to a system or responsibility, move its owner, or
// record the outcome of the interactive acceptance/cancellation flow.
func validateWorkGoalWrite(ctx context.Context, prior, final map[string]any) error {
	if auth.OriginFromContext(ctx).IsInternal() {
		return nil
	}
	if prior == nil {
		if final["origin"] != "user" || final["status"] != "open" {
			return fmt.Errorf("a goal created directly by a person must be an open user goal")
		}
	} else {
		if prior["origin"] != "user" || registrationOwnerChanged(prior, final) || payloadFieldChanged(prior, final, "origin") {
			return fmt.Errorf("goal ownership and execution origin are set by the work runtime")
		}
		if payloadFieldChanged(prior, final, "status") {
			return fmt.Errorf("goal status is set by its lifecycle handler")
		}
	}
	for _, field := range []string{"responsibilityId", "requestFingerprint", "acceptance", "closedAt", "closeReason", "requestedVia"} {
		if payloadFieldChanged(prior, final, field) {
			return fmt.Errorf("goal %s is set by the work runtime", field)
		}
	}
	return nil
}
