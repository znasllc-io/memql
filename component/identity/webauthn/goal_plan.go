package webauthn

import (
	"io"

	"github.com/znasllc-io/memql/component/identity/goalproof"
)

const goalPlanCeremony = "work.goal-plan.approve.v1"

type GoalPlanBinding struct {
	Intent    goalproof.Intent
	SessionID string
}

func (c *Ceremony) BeginGoalPlanApproval(intent goalproof.Intent, sessionID string) (*LoginChallenge, error) {
	bound, err := goalproof.NewIntent(intent.Owner, intent.ApprovalID, intent.ArtifactHash, intent.Acknowledged)
	if err != nil {
		return nil, err
	}
	if sessionID == "" {
		return nil, ErrChallengeUserMismatch
	}
	return c.beginAssertion(ChallengeEntry{Ceremony: goalPlanCeremony, UserId: bound.Owner, GoalPlan: &GoalPlanBinding{Intent: bound, SessionID: sessionID}})
}

func (c *Ceremony) FinishGoalPlanApproval(handle, user, sessionID string, response io.Reader, resolve CredentialResolver) (*AssertedLogin, goalproof.Intent, error) {
	entry, err := c.challenges.Take(handle, goalPlanCeremony)
	if err != nil {
		return nil, goalproof.Intent{}, err
	}
	owner := platformSubject(user)
	if owner == "" || entry.GoalPlan == nil || entry.GoalPlan.Intent.Owner != owner || entry.UserId != owner || sessionID == "" || entry.GoalPlan.SessionID != sessionID || resolve == nil {
		return nil, goalproof.Intent{}, ErrChallengeUserMismatch
	}
	assertion, err := c.verifyAssertion(entry, response, resolve)
	if err != nil {
		return nil, goalproof.Intent{}, err
	}
	if platformSubject(assertion.Row.UserId) != owner {
		return nil, goalproof.Intent{}, ErrChallengeUserMismatch
	}
	return assertion, entry.GoalPlan.Intent, nil
}
