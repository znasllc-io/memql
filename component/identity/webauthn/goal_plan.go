package webauthn

import (
	"io"
	"slices"

	"github.com/znasllc-io/memql/component/identity/goalproof"
)

// Older replicas must not finish an origin-bound challenge using their
// previous verification rules during a rolling upgrade.
const goalPlanCeremony = "work.goal-plan.approve.v2"

type GoalPlanBinding struct {
	Intent        goalproof.Intent
	SessionID     string
	RequestOrigin string
}

func (c *Ceremony) BeginGoalPlanApproval(intent goalproof.Intent, sessionID string) (*LoginChallenge, error) {
	return c.BeginGoalPlanApprovalFrom(intent, sessionID, c.defaultPlanOrigin)
}

// BeginGoalPlanApprovalFrom binds the browser that reviewed this plan to the
// challenge shared by the identity replicas.
func (c *Ceremony) BeginGoalPlanApprovalFrom(intent goalproof.Intent, sessionID, origin string) (*LoginChallenge, error) {
	if origin == "" || (!slices.Contains(c.rp.Config.RPOrigins, origin) && (c.planFrameRP == nil || !slices.Contains(c.planFrameRP.Config.RPTopOrigins, origin))) {
		return nil, ErrChallengeUserMismatch
	}
	bound, err := goalproof.NewIntent(intent.Owner, intent.ApprovalID, intent.ArtifactHash, intent.Acknowledged)
	if err != nil {
		return nil, err
	}
	if sessionID == "" {
		return nil, ErrChallengeUserMismatch
	}
	return c.beginAssertion(ChallengeEntry{Ceremony: goalPlanCeremony, UserId: bound.Owner, GoalPlan: &GoalPlanBinding{Intent: bound, SessionID: sessionID, RequestOrigin: origin}})
}

func (c *Ceremony) FinishGoalPlanApproval(handle, user, sessionID string, response io.Reader, resolve CredentialResolver) (*AssertedLogin, goalproof.Intent, error) {
	return c.FinishGoalPlanApprovalFrom(handle, user, sessionID, c.defaultPlanOrigin, response, resolve)
}

// FinishGoalPlanApprovalFrom requires the same browser origin and human
// session that prepared the single-use challenge.
func (c *Ceremony) FinishGoalPlanApprovalFrom(handle, user, sessionID, origin string, response io.Reader, resolve CredentialResolver) (*AssertedLogin, goalproof.Intent, error) {
	entry, err := c.challenges.Take(handle, goalPlanCeremony)
	if err != nil {
		return nil, goalproof.Intent{}, err
	}
	owner := platformSubject(user)
	if owner == "" || entry.GoalPlan == nil || entry.GoalPlan.Intent.Owner != owner || entry.UserId != owner || sessionID == "" || entry.GoalPlan.SessionID != sessionID || origin == "" || entry.GoalPlan.RequestOrigin != origin || resolve == nil {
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
