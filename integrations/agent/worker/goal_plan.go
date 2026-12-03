package worker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"

	"github.com/znasllc-io/memql/component/memql"
	workstate "github.com/znasllc-io/memql/component/work"
	workerservice "github.com/znasllc-io/memql/component/worker"
	permission "github.com/znasllc-io/memql/core/computerpermission"
)

// PrepareGoalMachineEffect binds review to the enrollment the usual owner fleet
// router selected. Choosing an online replacement after a review would put an
// effect on a machine whose owner never reviewed it.
func (d *Dispatcher) PrepareGoalMachineEffect(ctx context.Context, owner string, operation map[string]any, labels map[string]string) (workstate.GoalPlanEffect, error) {
	var effect workstate.GoalPlanEffect
	if d == nil || d.router == nil || owner == "" {
		return effect, fmt.Errorf("the owner's fleet router is unavailable")
	}
	tool, _ := operation["tool"].(string)
	action, _ := operation["action"].(string)
	args, _ := operation["args"].(map[string]any)
	directory, _ := operation["directory"].(string)
	req := permission.Request{Tool: tool, Action: action, Args: args}
	s, verb, detail, err := permission.GoalOperation(req, directory)
	separate := false
	if err != nil {
		session, _ := operation["sessionKind"].(string)
		if session == "" && permission.SupplementalKind(req) == "" {
			return effect, err
		}
		if session != "" && (tool != "" || action != "" || args != nil) {
			return effect, fmt.Errorf("review a specific operation or an explicit session")
		}
		s, verb, detail, err = permission.SupplementalOperation(req, session)
		if err != nil {
			return effect, err
		}
		separate = true
	}
	plan, err := d.router.Plan(ctx, owner, workerservice.CapabilityHeadless, labels, nil)
	if err != nil {
		return effect, err
	}
	if err = requireSingleComputerTarget(plan); err != nil {
		return effect, err
	}
	if !separate {
		plan.RequireActionContract(permission.GoalContract, permission.GoalVersion)
	}
	if len(plan.Candidates) != 1 || plan.Candidates[0].MachineId == "" {
		return effect, fmt.Errorf("connect the selected computer with an updated MemQL Cockpit to review this action")
	}
	candidate := plan.Candidates[0]
	s.MachineID, s.RegistrationID, s.MachineLabel = candidate.MachineId, candidate.RegistrationId, candidate.Label()
	target := s.Directory
	if target == "" {
		target = s.MachineID
	}
	effect = workstate.GoalPlanEffect{Operation: verb, Target: target, Description: fmt.Sprintf("%s on %s (machine %s).", detail, s.MachineLabel, s.MachineID), Destructive: s.GoalMutates() || separate, ComputerPermission: s.Map()}
	return effect, nil
}

type goalMachineReviewer interface {
	ReviewGoalEffect(context.Context, string, string, workstate.GoalPlanEffect) (string, error)
}

// An unmatched signed plan is a separate decision from a missing legacy grant.
// Only the former can revise a signed goal; a failed lookup must fail closed.
func (d *Dispatcher) reviewMissingMachineEffect(ctx context.Context, err error, req Request, operation map[string]any) (string, error) {
	if !errors.Is(err, permission.ErrGoalReviewRequired) {
		return "", err
	}
	reviewer, ok := d.permissions.(goalMachineReviewer)
	if !ok {
		return "", fmt.Errorf("machine plan review is unavailable")
	}
	effect, prepErr := d.PrepareGoalMachineEffect(ctx, req.OwnerUserId, operation, req.RequireLabels)
	if prepErr != nil {
		return "", prepErr
	}
	id, reviewErr := reviewer.ReviewGoalEffect(ctx, req.OwnerUserId, req.RunId, effect)
	if reviewErr == nil && id == "" {
		return "", fmt.Errorf("the plan changed while this action was checked; retry against the current review")
	}
	return id, reviewErr
}

type goalMachineChecker interface {
	GoalMachinePlanID(context.Context, string, string) (string, error)
	GoalMachineSessionScope(context.Context, permission.Request, string, map[string]string) (string, error)
}

// A machine refusal from these local checks establishes that the action did
// not start. Transport failure, timeout and any failure inside the operation
// are uncertain and retain the reservation for the person's inspection.
func releaseRefusedGoalClaim(ctx context.Context, authority permission.Authority, req Request, out Result, dispatchErr error) error {
	if req.computerConstraint == nil || req.computerConstraint.GoalClaim == "" {
		return nil
	}
	if !refusedBeforeSend(dispatchErr) && (dispatchErr != nil || out.OK || (out.ErrorCode != "consent_required" && out.ErrorCode != "fs_denied" && out.ErrorCode != "denied_by_policy" && out.ErrorCode != "computer_permission_refused")) {
		return nil
	}
	return releaseUnsentGoalClaim(ctx, authority, req)
}

func releaseUnsentGoalClaim(ctx context.Context, authority permission.Authority, req Request) error {
	if req.computerConstraint == nil || req.computerConstraint.GoalClaim == "" {
		return nil
	}
	releaser, ok := authority.(interface {
		ReleaseGoalMachineClaim(context.Context, string, string, string) error
	})
	if !ok {
		return fmt.Errorf("could not release the machine operation reservation")
	}
	write, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	return releaser.ReleaseGoalMachineClaim(write, req.OwnerUserId, req.RunId, req.computerConstraint.GoalClaim)
}

// Verify against the live receiver after the capacity wait. A scoped decision
// cannot outlive revoked enrollment or the owner's computer-use kill switch.
func checkGoalMachineAdmission(ctx context.Context, a permission.Authority, store FleetStore, req Request, w *workerservice.Worker, capability string) error {
	if req.Purpose != "" || (req.Tool != "workerHost" && req.Tool != "workerComputer") {
		return nil
	}
	if req.RunId == "" || req.AgentId == "" {
		return fmt.Errorf("computer access requires its originating run and agent")
	}
	if a == nil {
		// A graph-backed Fleet deployment needs Work to identify governed
		// runs. Embedded dispatchers can supply their own authorization.
		if _, governed := store.(*EngineStore); governed {
			return fmt.Errorf("work authorization for computer access is unavailable")
		}
	}
	checker, ok := a.(goalMachineChecker)
	if !ok {
		return nil
	}
	id, err := checker.GoalMachinePlanID(ctx, req.OwnerUserId, req.RunId)
	if err != nil || id == "" {
		return err
	}
	ctx = memql.ContextWithFreshRead(ctx)
	required := actionRequiredScope(req.Tool, req.Action)
	if required.Capability == "" || required.Capability != capability || required.Scope == "" {
		return fmt.Errorf("the capability does not match this reviewed machine action")
	}
	labels := w.LabelsSnapshot()
	registered, err := ownedMachineRegistration(ctx, store, req.OwnerUserId, w.RegistrationId)
	if err != nil {
		return err
	}
	if !permission.SameRegistrationID(w.RegistrationId, registered.RegistrationId) || labels["machineId"] == "" || registered.MachineId != labels["machineId"] || !sameSubject(w.OwnerUserId, req.OwnerUserId) {
		return fmt.Errorf("the live computer no longer matches its owner's enrollment")
	}
	prefsStore, ok := store.(interface {
		UserPreferences(context.Context, string) (Preferences, error)
	})
	if !ok {
		return fmt.Errorf("computer use preferences are unavailable")
	}
	prefs, err := prefsStore.UserPreferences(ctx, req.OwnerUserId)
	if err != nil {
		return err
	}
	if prefs.KillSwitchEngaged {
		return fmt.Errorf("computer use is currently disabled by the owner")
	}
	if req.computerPermission != nil {
		return nil // The actual typed receipt is claimed immediately after this check.
	}
	scope, err := checker.GoalMachineSessionScope(ctx, permissionRequest(req), w.RegistrationId, labels)
	if err != nil {
		return err
	}
	if !scopeAllows(scope, required.Scope) {
		return fmt.Errorf("the separate computer session permission does not cover this action")
	}
	return nil
}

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
func goalMachineStatusResult(status, id, run, target string, labels map[string]string) []memorynodes.MemoryNode {
	payload, _ := json.Marshal(map[string]any{"status": status, "approvalId": id, "runId": run, "target": target, "requireLabels": labels})
	return []memorynodes.MemoryNode{{ID: "goal-machine-review:" + id, Concept: "integration:worker:scopeElevation", Type: memorynodes.NodeTypeObject, CreatedAt: time.Now().UTC(), Payload: payload}}
}

func checkMachineDestination(ctx context.Context, checker destinationChecker, req Request, registration, machine string) error {
	err := checker.CheckExecutionDestination(ctx, req.RunId, "computer")
	var required *memql.ExecutionDestinationRequired
	if err == nil || !errors.As(err, &required) || required.From != "auto" || required.To != "computer" {
		return err
	}
	placer, ok := checker.(interface {
		GoalMachineAutoPlacement(context.Context, permission.Request, string, string) (bool, error)
	})
	if !ok {
		return err
	}
	if match, placementErr := placer.GoalMachineAutoPlacement(ctx, permissionRequest(req), registration, machine); placementErr != nil {
		return placementErr
	} else if match {
		return nil
	}
	return err
}

func (d *Dispatcher) waitForMachineReview(ctx context.Context, req Request) Result {
	operation := map[string]any{"tool": req.Tool, "action": req.Action, "args": req.Args}
	id, err := d.reviewMissingMachineEffect(ctx, permission.ErrGoalReviewRequired, req, operation)
	if err != nil {
		return Result{ErrorCode: "goal_machine_review_required", ErrorMessage: err.Error(), RefusedBeforeStart: true, RefusedByGate: true}
	}
	return Result{ErrorCode: "goal_machine_review_pending", ErrorMessage: "This action is waiting for a passkey decision on the revised goal plan (" + id + ").", RefusedBeforeStart: true, RefusedByGate: true}
}
