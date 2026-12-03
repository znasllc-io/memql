package work

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/znasllc-io/memql/component/memql"
	workstate "github.com/znasllc-io/memql/component/work"
	permission "github.com/znasllc-io/memql/core/computerpermission"
)

// Match only data included in the signed review. Prose and the operation
// label alone cannot authorize calls. Claim also checks the connected machine.
func goalMachineGrant(plan *workstate.GoalPlan, approval string, req permission.Request) (*permission.Grant, error) {
	for _, step := range plan.Steps {
		for _, effect := range step.Effects {
			if len(effect.ComputerPermission) == 0 {
				continue
			}
			var s permission.Scope
			b, err := json.Marshal(effect.ComputerPermission)
			if err != nil || json.Unmarshal(b, &s) != nil || !s.MatchesGoal(req) {
				continue
			}
			directory := ""
			if s.Kind == permission.GoalReadDirectory {
				directory = s.Directory
			}
			_, verb, _, err := permission.GoalOperation(req, directory)
			if err == nil && effect.Operation == verb && effect.Target == s.Directory && effect.Destructive == s.GoalMutates() {
				return &permission.Grant{ID: approval, Scope: s}, nil
			}
		}
	}
	return nil, permission.ErrGoalReviewRequired
}

func planAllowsSupplement(plan *workstate.GoalPlan, req permission.Request, registration, machine string) bool {
	kind := permission.SupplementalKind(req)
	if kind == "" {
		return false
	}
	for _, step := range plan.Steps {
		for _, e := range step.Effects {
			if len(e.ComputerPermission) == 0 || !e.Destructive {
				continue
			}
			var s permission.Scope
			b, err := json.Marshal(e.ComputerPermission)
			if err != nil || json.Unmarshal(b, &s) != nil || !s.MatchesSupplemental(req, kind, registration, machine) {
				continue
			}
			_, verb, _, err := permission.SupplementalOperation(req, kind)
			target := s.Directory
			if target == "" {
				target = s.MachineID
			}
			if err == nil && e.Operation == verb && e.Target == target {
				return true
			}
		}
	}
	return false
}

// The same run gate serializes claims with presenting a replacement review.
// A destructive command can finish after its caller disconnects. Reserve it
// durably before dispatch and never automatically repeat it after uncertainty.
func (i *Integration) claimGoalMachine(ctx context.Context, id string, req permission.Request, registration, machine string) (*permission.Scope, error) {
	release, verify, err := i.computerPermissionDecisionGate(ctx, "goal-plan-"+memql.BareShortId(req.RunID))
	if err != nil {
		return nil, err
	}
	defer release()
	ctx = memql.ContextWithFreshRead(ctx)
	plan, approval, err := i.approvedGoalPlan(ctx, req.OwnerID, req.RunID)
	if err != nil {
		return nil, err
	}
	if plan == nil || !samePermissionID(approval, id) {
		return nil, fmt.Errorf("the signed plan changed; review the current goal before executing")
	}
	if err := i.permissionRun(ctx, req, true); err != nil {
		return nil, err
	}
	grant, err := goalMachineGrant(plan, approval, req)
	if err != nil {
		return nil, err
	}
	s := grant.Scope
	if !permission.SameRegistrationID(registration, s.RegistrationID) || machine != s.MachineID {
		return nil, fmt.Errorf("the signed plan belongs to a different machine enrollment")
	}
	if s.GoalMutates() {
		key := workstate.ArtifactHash(map[string]any{"registration": memql.BareShortId(s.RegistrationID), "machine": s.MachineID, "kind": s.Kind, "args": s.ArgsHash})
		write, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
		defer cancel()
		if err = verify(write); err != nil {
			return nil, err
		}
		db, err := i.goalPlanDB()
		if err != nil {
			return nil, err
		}
		s.GoalClaim = rand.Text()
		res, err := db.ExecContext(write, `INSERT INTO memql_goal_machine_claims(run_id,owner_user_id,effect_digest,attempt_token)
			SELECT run_id,owner_user_id,$4,$5 FROM memql_goal_plan_reviews
			WHERE run_id=$1 AND owner_user_id=$2 AND approval_id=$3 AND decision='approved'
			ON CONFLICT (run_id,effect_digest) DO NOTHING`, memql.BareShortId(req.RunID), memql.BareShortId(req.OwnerID), memql.BareShortId(approval), key, s.GoalClaim)
		if err != nil {
			return nil, err
		}
		count, err := res.RowsAffected()
		if err != nil {
			return nil, err
		}
		if count != 1 {
			return nil, fmt.Errorf("this reviewed machine change was already reserved or the plan changed; inspect its result before attempting another change")
		}
	}
	return &s, nil
}

// GoalMachinePlanID lets the legacy request API route a governed run to
// exact plan review without accidentally asking for a broad desktop session.
func (i *Integration) GoalMachinePlanID(ctx context.Context, owner, run string) (string, error) {
	_, id, err := i.approvedGoalPlan(ctx, owner, run)
	if errors.Is(err, ErrGoalPlanNeedsReview) {
		return "", permission.ErrGoalReviewRequired
	}
	return id, err
}

func supplementsGoal(row map[string]any, planID string, req permission.Request) bool {
	return samePermissionID(rowString(row, "runId"), req.RunID) && samePermissionID(rowString(rowMap(row, "subject"), "goalPlanApprovalId"), planID)
}

// GoalMachineSessionScope rechecks the separate interactive session grant
// where the stream is actually held, against its live enrollment. A legacy
// full-access row, or a decision on another version of this plan, cannot match.
func (i *Integration) GoalMachineSessionScope(ctx context.Context, req permission.Request, registration string, labels map[string]string) (string, error) {
	if err := i.permissionRun(ctx, req, true); err != nil {
		return "", err
	}
	plan, id, err := i.approvedGoalPlan(ctx, req.OwnerID, req.RunID)
	if err != nil {
		return "", err
	}
	if plan == nil {
		return "", nil
	}
	kind := permission.SupplementalKind(req)
	machine := labels["machineId"]
	if !planAllowsSupplement(plan, req, registration, machine) || machine == "" || (kind != "desktop" && kind != "http" && kind != "file_write") {
		return "", permission.ErrGoalSupplementalRequired
	}
	rows, err := i.store().query(memql.ContextWithFreshRead(ctx), "query "+call("workComputerScopesForOwnerRun", map[string]any{"runId": req.RunID}))
	if err != nil {
		return "", err
	}
	requestedAgent, _, err := computerPermissionAgentIDs(req.AgentID)
	if err != nil {
		return "", err
	}
	for _, row := range rows {
		s := rowMap(row, "subject")
		storedAgent, _, agentErr := computerPermissionAgentIDs(rowString(s, "agentId"))
		expires, ok := rowTime(row, "expiresAt")
		if !ok || !i.clock().Before(expires) || rowString(row, "decision") != "approved" || !samePermissionID(rowString(row, "decidedBy"), req.OwnerID) || !samePermissionID(rowString(row, "ownerUserId"), req.OwnerID) || !supplementsGoal(row, id, req) || workstate.ArtifactHash(s) != rowString(row, "artifactHash") || rowString(s, "sessionKind") != kind || (agentErr != nil || storedAgent != requestedAgent) {
			continue
		}
		if rowString(s, "registrationId") == "" || (registration != "" && !permission.SameRegistrationID(rowString(s, "registrationId"), registration)) || rowString(rowMap(s, "requireLabels"), "machineId") != machine {
			continue
		}
		matches := true
		for key, value := range rowMap(s, "requireLabels") {
			if text, ok := value.(string); !ok || text == "" || labels[key] != text {
				matches = false
				break
			}
		}
		if scope := rowString(s, "sessionScope"); matches && (scope == "observe" || scope == "full") {
			return scope, nil
		}
	}
	return "", permission.ErrGoalSupplementalRequired
}

// ReleaseGoalMachineClaim is only called by the stream holder after a proven
// pre-execution refusal. A late duplicate response cannot free a later attempt
// because each reservation includes its own random token.
func (i *Integration) ReleaseGoalMachineClaim(ctx context.Context, owner, runID, claim string) error {
	if !samePermissionID(callerUserId(ctx), owner) || claim == "" {
		return fmt.Errorf("invalid machine reservation")
	}
	db, err := i.goalPlanDB()
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `DELETE FROM memql_goal_machine_claims WHERE run_id=$1 AND owner_user_id=$2 AND attempt_token=$3`, memql.BareShortId(runID), memql.BareShortId(owner), claim)
	return err
}

// A signed effect naming the actual computer also resolves Auto placement for
// that effect. An explicit Workbench selection retains its destination review.
func (i *Integration) GoalMachineAutoPlacement(ctx context.Context, req permission.Request, registration, machine string) (bool, error) {
	if err := i.permissionRun(ctx, req, false); err != nil {
		return false, err
	}
	plan, id, err := i.approvedGoalPlan(ctx, req.OwnerID, req.RunID)
	if errors.Is(err, ErrGoalPlanNeedsReview) {
		return false, permission.ErrGoalReviewRequired
	}
	if err != nil || plan == nil {
		return false, err
	}
	req.MachineID = machine
	g, err := goalMachineGrant(plan, id, req)
	if err == nil && (registration == "" || permission.SameRegistrationID(registration, g.Scope.RegistrationID)) {
		return true, nil
	}
	if planAllowsSupplement(plan, req, registration, machine) {
		return true, nil
	}
	return false, permission.ErrGoalReviewRequired
}
