package work

import (
	"context"
	"fmt"
	"github.com/znasllc-io/memql/component/memql"
	workstate "github.com/znasllc-io/memql/component/work"
)

// VerifyGoalPlanCheckpoint reads the grant consumed from a registered passkey.
// The graph review alone cannot authorize another replica to resume execution.
func (i *Integration) VerifyGoalPlanCheckpoint(ctx context.Context, owner, run, review, hash, step, rerun string) error {
	plan, id, err := i.approvedGoalPlan(ctx, owner, run)
	if err != nil {
		return err
	}
	if plan == nil || id != memql.BareShortId(review) || plan.StepKey != step || plan.RerunRequestID != rerun {
		return fmt.Errorf("work: the current signed plan does not cover this checkpoint")
	}
	subject, err := plan.Subject()
	if err != nil {
		return err
	}
	if workstate.ArtifactHash(subject) != hash || plan.ApprovalID(hash) != id {
		return fmt.Errorf("work: the approved plan changed")
	}
	return nil
}
