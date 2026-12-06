package work

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/znasllc-io/memql/component/identity/goalproof"
	"github.com/znasllc-io/memql/component/memql"
	workstate "github.com/znasllc-io/memql/component/work"
	"github.com/znasllc-io/memql/core/common"
)

var ErrGoalPlanNeedsReview = errors.New("work: an approved current goal plan is required")

type goalPlanRecord struct {
	plan               workstate.GoalPlan
	id, hash, decision string
}

type rowReader interface {
	QueryRowContext(context.Context, string, ...any) *sql.Row
}

// Native authority statements use the request pool. An advisory decision lock
// already holds a connection from the dedicated gate pool while they run.
func (i *Integration) goalPlanDB() (*sql.DB, error) {
	if i != nil && i.bunDB != nil {
		if db := i.bunDB(); db != nil {
			return db.DB, nil
		}
	}
	return nil, fmt.Errorf("work: goal plan storage is unavailable")
}

func readGoalPlan(ctx context.Context, db rowReader, owner, run string) (*goalPlanRecord, error) {
	var r goalPlanRecord
	var raw []byte
	err := db.QueryRowContext(ctx, `SELECT approval_id, artifact_hash, decision,subject FROM memql_goal_plan_reviews WHERE run_id=$1 AND owner_user_id=$2`, memql.BareShortId(run), memql.BareShortId(owner)).Scan(&r.id, &r.hash, &r.decision, &raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if err = json.Unmarshal(raw, &r.plan); err != nil {
		return nil, err
	}
	subject, err := r.plan.Subject()
	if err != nil || workstate.ArtifactHash(subject) != r.hash || r.plan.OwnerUserID != memql.BareShortId(owner) || r.plan.RunID != memql.BareShortId(run) {
		return nil, fmt.Errorf("work: stored goal review is inconsistent")
	}
	return &r, nil
}

func (i *Integration) registerHumanGoal(ctx context.Context, goalID, owner string) error {
	if goalID == "" || owner == "" {
		return fmt.Errorf("work: goal admission requires an owner")
	}
	db, err := i.goalPlanDB()
	if err != nil {
		return err
	}
	res, err := db.ExecContext(ctx, `INSERT INTO memql_goal_plan_intake(goal_id,owner_user_id) VALUES ($1,$2)
	ON CONFLICT (goal_id) DO UPDATE SET owner_user_id=EXCLUDED.owner_user_id WHERE memql_goal_plan_intake.owner_user_id=EXCLUDED.owner_user_id`, memql.BareShortId(goalID), memql.BareShortId(owner))
	if err != nil {
		return err
	}
	n, err := res.RowsAffected()
	if n != 1 || err != nil {
		return fmt.Errorf("work: goal admission does not match its owner")
	}
	return nil
}

// The runtime-owned marker is independent of the public graph. A pre-existing
// user goal is recognized by its persisted origin and enrolled on its next run.
func (i *Integration) planRows(ctx context.Context, owner, runID string) (run, goal map[string]any, eligible bool, err error) {
	ctx = memql.ContextWithFreshRead(ownerActor(ctx, owner))
	run, err = i.store().runForOwner(ctx, runID)
	if err != nil {
		return
	}
	if run == nil || memql.BareShortId(rowString(run, "ownerUserId")) != memql.BareShortId(owner) {
		err = fmt.Errorf("work: current owned run is unavailable")
		return
	}
	goalID := rowString(run, "goalId")
	if goalID == "" {
		return
	}
	goal, err = i.store().goalForOwner(ctx, goalID)
	if err != nil {
		return
	}
	if goal == nil || memql.BareShortId(rowString(goal, "ownerUserId")) != memql.BareShortId(owner) {
		err = fmt.Errorf("work: current owned goal is unavailable")
		return
	}
	if rowString(goal, "origin") == "user" {
		eligible = true
		return
	}
	db, err := i.goalPlanDB()
	if err != nil {
		return
	}
	var stored string
	err = db.QueryRowContext(ctx, `SELECT owner_user_id FROM memql_goal_plan_intake WHERE goal_id=$1`, memql.BareShortId(goalID)).Scan(&stored)
	if errors.Is(err, sql.ErrNoRows) {
		err = nil
		return
	}
	if err == nil && stored != memql.BareShortId(owner) {
		err = fmt.Errorf("work: goal owner changed")
		return
	}
	eligible = err == nil
	return
}

func goalRevision(run, goal map[string]any) (string, error) {
	// Checkpoints and heartbeat timestamps change during ordinary work. Only a
	// changed executable input, source, destination, authority or override changes the review.
	fields := map[string]any{}
	for _, k := range []string{"automationName", "templateVersion", "templateFingerprint", "templateConstructId", "input", "variables", "routing", "executionAuthority", "spine", "mode", "forkedFromRunId", "forkAtStepKey", "replayPolicy", "parentRunId", "triggerEvent", "triggeredBy"} {
		fields[k] = run[k]
	}
	fields["plannedOperations"] = rowMap(run, "classification")["plannedOperations"]
	rerun := rowMap(run, "rerun")
	for _, k := range []string{"stepKey", "override", "workspace"} {
		if v := rerun[k]; v != nil {
			fields["rerun."+k] = v
		}
	}
	for _, k := range []string{"statement", "accountIds", "ceilings"} {
		fields["goal."+k] = goal[k]
	}
	return workstate.GoalBinding(fields)
}

// Must run before any placement or dispatch. The executor also checks the exact
// loaded template immediately before it starts the automation.
func (i *Integration) checkGoalPlan(ctx context.Context, owner, runID string, effect *workstate.GoalPlanEffect, inspectOverride goalTemplateInspector) (string, bool, error) {
	if i.decisionGate == nil {
		return "", false, fmt.Errorf("work: goal review coordination unavailable")
	}
	release, err := i.decisionGate(ctx, "goal-plan-"+memql.BareShortId(runID))
	if err != nil {
		return "", false, err
	}
	defer release()
	ctx = memql.ContextWithFreshRead(ownerActor(ctx, owner))
	run, goal, eligible, err := i.planRows(ctx, owner, runID)
	if err != nil || !eligible {
		return "", eligible, err
	}
	if rowString(goal, "status") == "closed" || run["cancelRequested"] == true || isTerminalRunStatus(rowString(run, "status")) {
		return "", eligible, fmt.Errorf("work: goal has stopped")
	}
	rev, err := goalRevision(run, goal)
	if err != nil {
		return "", eligible, err
	}
	db, err := i.goalPlanDB()
	if err != nil {
		return "", eligible, err
	}
	record, err := readGoalPlan(ctx, db, owner, runID)
	if err != nil {
		return "", eligible, err
	}
	if effect != nil {
		if err := effect.Validate(); err != nil {
			return "", eligible, err
		}
	}
	var plan workstate.GoalPlan
	var source string
	var steps []workstate.GoalPlanStep
	var conversation bool
	if effect == nil || record == nil || record.plan.Revision != rev {
		i.mu.RLock()
		inspect := i.goalTemplateInspector
		i.mu.RUnlock()
		if inspectOverride != nil {
			inspect = inspectOverride
		}
		if inspect == nil {
			return "", eligible, fmt.Errorf("work: the plan must be reviewed on an execution node")
		}
		source, steps, conversation, err = inspect(ctx, owner, runID, run)
		if err != nil {
			return "", eligible, err
		}
	}
	if record != nil && record.plan.Revision == rev && (source == "" || record.plan.SourceVersion == source) {
		plan = record.plan
		if record.decision == "rejected" {
			return "", eligible, fmt.Errorf("work: this plan was declined")
		}
		if effect == nil || plan.Covers(*effect) {
			if record.decision == "approved" {
				return "", eligible, nil
			}
			return record.id, eligible, i.publishGoalReview(ctx, run, record)
		}
		if record.decision == "" {
			return record.id, eligible, i.publishGoalReview(ctx, run, record)
		}
	} else {

		plan = workstate.GoalPlan{Version: 1, ReviewType: workstate.GoalExecutionReview, OwnerUserID: memql.BareShortId(owner), GoalID: memql.BareShortId(rowString(goal, "id")), RunID: memql.BareShortId(runID), Revision: rev, SourceVersion: source, Statement: rowString(goal, "statement"), Automation: rowString(run, "automationName"), Steps: steps}
	}
	err = db.QueryRowContext(ctx, `SELECT NOT EXISTS(SELECT 1 FROM memql_goal_plan_acks WHERE owner_user_id=$1)`, plan.OwnerUserID).Scan(&plan.FirstUseAcknowledgementRequired)
	if err != nil {
		return "", eligible, err
	}
	plan.FirstUseDisclosure = ""
	if plan.FirstUseAcknowledgementRequired {
		plan.FirstUseDisclosure = workstate.GoalFirstUseDisclosure
	}
	if conversation && effect == nil && !plan.FirstUseAcknowledgementRequired {
		return "", eligible, nil
	}
	plan.StepKey = ""
	plan.PreDispatchStep = ""
	plan.RerunRequestID = rowString(rowMap(run, "rerun"), "requestId")
	if rc, ok := common.RunFromContext(ctx); effect != nil && ok && rc.RunId != "" {
		if memql.BareShortId(rc.RunId) != plan.RunID || memql.BareShortId(rc.OwnerUserId) != plan.OwnerUserID || rc.RerunRequestId != plan.RerunRequestID {
			return "", eligible, fmt.Errorf("work: the requesting step has a different run or execution generation")
		}
		plan.StepKey = rc.StepKey
		plan.PreDispatchStep = workstate.GoalPreDispatch(ctx)
	}
	if effect != nil && !plan.Covers(*effect) {
		plan.Steps = append(plan.Steps, workstate.GoalPlanStep{Title: "Additional requested operation", Effects: []workstate.GoalPlanEffect{*effect}})
	}
	subject, err := plan.Subject()
	if err != nil {
		return "", eligible, err
	}
	hash := workstate.ArtifactHash(subject)
	id := plan.ApprovalID(hash)
	body, err := json.Marshal(subject)
	if err != nil {
		return "", eligible, err
	}
	_, err = db.ExecContext(ctx, `INSERT INTO memql_goal_plan_reviews(run_id,owner_user_id,goal_id,approval_id,revision,artifact_hash,subject) VALUES($1,$2,$3,$4,$5,$6,$7::jsonb)
	ON CONFLICT(run_id) DO UPDATE SET approval_id=EXCLUDED.approval_id,revision=EXCLUDED.revision,artifact_hash=EXCLUDED.artifact_hash,subject=EXCLUDED.subject,decision='',decided_at=NULL WHERE memql_goal_plan_reviews.owner_user_id=EXCLUDED.owner_user_id AND memql_goal_plan_reviews.goal_id=EXCLUDED.goal_id`, plan.RunID, plan.OwnerUserID, plan.GoalID, id, rev, hash, string(body))
	if err != nil {
		return "", eligible, err
	}
	return id, eligible, i.publishGoalReview(ctx, run, &goalPlanRecord{plan: plan, id: id, hash: hash})
}

func (i *Integration) publishGoalReview(ctx context.Context, run map[string]any, r *goalPlanRecord) error {
	p := r.plan
	row, err := one(i.store().query(ctx, "query "+call("workApprovalForOwner", map[string]any{"approvalId": r.id})))
	if err != nil {
		return err
	}
	if row == nil {
		subject, err := p.Subject()
		if err != nil {
			return err
		}
		_, err = i.RaiseApproval(ctx, rowString(run, "ownerUserId"), ApprovalSeed{ApprovalId: r.id, RunId: p.RunID, StepKey: p.StepKey, Kind: workstate.ApprovalKindPlanReview, Subject: subject, ArtifactHash: r.hash, Question: "Review the goal, its steps and their effects. Approve this plan with your passkey to start work."})
		if err != nil {
			return err
		}
	} else if rowString(row, "artifactHash") != r.hash || rowString(row, "decision") != "" {
		return fmt.Errorf("work: goal review no longer matches the proposed plan")
	}
	wait := rowMap(run, "waitingOn")
	if rowString(run, "status") == runStatusWaiting && memql.BareShortId(rowString(wait, "subject")) == r.id {
		return nil
	}
	if rowString(run, "status") == runStatusWaiting && rowString(wait, "subject") != "" {
		priorID := rowString(wait, "subject")
		prior, err := one(i.store().query(ctx, "query "+call("workApprovalForOwner", map[string]any{"approvalId": priorID})))
		if err != nil {
			return err
		}
		if prior == nil || rowString(rowMap(prior, "subject"), "reviewType") != workstate.GoalExecutionReview || memql.BareShortId(rowString(prior, "runId")) != p.RunID {
			return fmt.Errorf("work: waiting for a different decision")
		}
		if rowString(prior, "decision") == "" {
			if err = i.store().decideApprovalRow(ctx, priorID, "rejected", "system:goal-plan", i.clock(), map[string]any{"supersededBy": r.id}, workRowVersionAfter(prior["createdAt"], i.clock())); err != nil {
				return err
			}
		}
	}
	return i.store().updateRun(ctx, p.RunID, map[string]any{"versionTime": rfc(workRowVersionAfter(run["createdAt"], i.clock())), "status": runStatusWaiting, "waitingOn": map[string]any{"kind": "approval", "subject": r.id, "approvalKind": workstate.ApprovalKindPlanReview, "since": rfc(i.clock())}})
}

func (i *Integration) ReviewGoalEffect(ctx context.Context, owner, run string, e workstate.GoalPlanEffect) (string, error) {
	id, _, err := i.checkGoalPlan(ctx, owner, run, &e, nil)
	return id, err
}

func (i *Integration) approvedGoalPlan(ctx context.Context, owner, runID string) (*workstate.GoalPlan, string, error) {
	run, goal, eligible, err := i.planRows(ctx, owner, runID)
	if err != nil || !eligible {
		return nil, "", err
	}
	if run["cancelRequested"] == true || rowString(goal, "status") == "closed" || rowString(run, "status") != runStatusRunning {
		return nil, "", fmt.Errorf("work: the goal is not running")
	}
	db, err := i.goalPlanDB()
	if err != nil {
		return nil, "", err
	}
	r, err := readGoalPlan(ctx, db, owner, runID)
	if err != nil {
		return nil, "", err
	}
	rev, err := goalRevision(run, goal)
	if err != nil {
		return nil, "", err
	}
	if r == nil || r.decision != "approved" || r.plan.Revision != rev {
		return nil, "", ErrGoalPlanNeedsReview
	}
	return &r.plan, r.id, nil
}

func (i *Integration) decideGoalPlan(ctx context.Context, owner, approvalID, decision string, approval, answer map[string]any) (map[string]any, error) {
	runID := rowString(approval, "runId")
	release, err := i.decisionGate(ctx, "goal-plan-"+memql.BareShortId(runID))
	if err != nil {
		return nil, err
	}
	defer release()
	ctx = memql.ContextWithFreshRead(ctx)
	run, goal, eligible, err := i.planRows(ctx, owner, runID)
	if err != nil {
		return nil, err
	}
	if !eligible || run["cancelRequested"] == true || rowString(goal, "status") == "closed" {
		return nil, fmt.Errorf("work: the reviewed goal is no longer active")
	}
	db, err := i.goalPlanDB()
	if err != nil {
		return nil, err
	}
	r, err := readGoalPlan(ctx, db, owner, runID)
	if err != nil {
		return nil, err
	}
	rev, err := goalRevision(run, goal)
	if err != nil {
		return nil, err
	}
	if r == nil || r.id != memql.BareShortId(approvalID) || r.hash != rowString(approval, "artifactHash") || r.plan.Revision != rev || r.plan.RerunRequestID != rowString(rowMap(run, "rerun"), "requestId") || r.plan.StepKey != rowString(approval, "stepKey") || workstate.ArtifactHash(rowMap(approval, "subject")) != r.hash {
		return nil, fmt.Errorf("work: review the current revision of this goal")
	}
	if decision != "approved" && decision != "rejected" {
		return nil, fmt.Errorf("work: choose approve or decline for this plan")
	}
	if r.decision != "" && r.decision != decision {
		return nil, fmt.Errorf("work: the plan has a different decision")
	}
	if r.decision == "" {
		if rowString(run, "status") != runStatusWaiting || memql.BareShortId(rowString(rowMap(run, "waitingOn"), "subject")) != r.id {
			return nil, fmt.Errorf("work: the run is not waiting for this plan")
		}
		tx, err := db.BeginTx(ctx, nil)
		if err != nil {
			return nil, err
		}
		defer tx.Rollback()
		if decision == "approved" {
			ack, ok := answer["acknowledged"].(bool)
			if !ok {
				return nil, fmt.Errorf("work: specify acknowledgement when approving a plan")
			}
			var previouslyAccepted bool
			if !ack && r.plan.FirstUseAcknowledgementRequired {
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM memql_goal_plan_acks WHERE owner_user_id=$1)`, r.plan.OwnerUserID).Scan(&previouslyAccepted); err != nil {
					return nil, err
				}
			}
			if r.plan.FirstUseAcknowledgementRequired && !ack && !previouslyAccepted {
				return nil, fmt.Errorf("work: acknowledge the harness access before approving")
			}
			if err := goalproof.Consume(ctx, tx, rowString(answer, "proof"), owner, r.id, r.hash, ack); err != nil {
				return nil, err
			}
			if ack {
				if _, err := tx.ExecContext(ctx, `INSERT INTO memql_goal_plan_acks(owner_user_id) VALUES($1) ON CONFLICT DO NOTHING`, r.plan.OwnerUserID); err != nil {
					return nil, err
				}
			}
		}
		res, err := tx.ExecContext(ctx, `UPDATE memql_goal_plan_reviews SET decision=$1,decided_at=CURRENT_TIMESTAMP WHERE run_id=$2 AND owner_user_id=$3 AND approval_id=$4 AND artifact_hash=$5 AND decision=''`, decision, r.plan.RunID, r.plan.OwnerUserID, r.id, r.hash)
		if err != nil {
			return nil, err
		}
		n, err := res.RowsAffected()
		if err != nil || n != 1 {
			return nil, fmt.Errorf("work: plan changed during decision")
		}
		if err := tx.Commit(); err != nil {
			return nil, err
		}
	}
	if rowString(approval, "decision") == "" {
		if err := i.store().decideApprovalRow(ownerActor(ctx, owner), r.id, decision, owner, i.clock(), map[string]any{"planDigest": r.hash}, workRowVersionAfter(approval["createdAt"], i.clock())); err != nil {
			return nil, err
		}
	}
	resumed, err := i.resumeParkedRun(ownerActor(ctx, owner), runID, r.id, decision, nil, i.clock())
	return map[string]any{"approvalId": r.id, "runId": runID, "decision": decision, "runResumed": resumed}, err
}

type goalTemplateInspector func(context.Context, string, string, map[string]any) (string, []workstate.GoalPlanStep, bool, error)
type goalMachinePreparer func(context.Context, string, map[string]any, map[string]string) (workstate.GoalPlanEffect, error)

func (i *Integration) SetGoalMachinePreparer(prepare goalMachinePreparer) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.goalMachinePreparer = prepare
}
func (i *Integration) SetGoalTemplateInspector(inspect goalTemplateInspector) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.goalTemplateInspector = inspect
}

// AdmitGoalDispatch returns false when a current plan is pending. It rechecks
// the frozen executable even for a previously approved run.
func (i *Integration) AdmitGoalDispatch(ctx context.Context, owner, runID string, inspect goalTemplateInspector) (bool, error) {
	ready, _, err := i.PrepareGoalDispatch(ctx, owner, runID, inspect)
	return ready, err
}

// PrepareGoalMachineEffect resolves a known machine operation to a particular
// user's enrolled machine using the same placement code as execution.
func (i *Integration) PrepareGoalMachineEffect(ctx context.Context, owner string, operation map[string]any, labels map[string]string) (workstate.GoalPlanEffect, error) {
	i.mu.RLock()
	prepare := i.goalMachinePreparer
	i.mu.RUnlock()
	if prepare == nil {
		return workstate.GoalPlanEffect{}, fmt.Errorf("machine review is unavailable on this node")
	}
	return prepare(ctx, owner, operation, labels)
}

// PrepareGoalDispatch also identifies the human-goal execution whose authored
// effects must retain the owner's identity throughout the executing call tree.
func (i *Integration) PrepareGoalDispatch(ctx context.Context, owner, runID string, inspect goalTemplateInspector) (ready, human bool, err error) {
	id, human, err := i.checkGoalPlan(ctx, owner, runID, nil, inspect)
	return id == "" && err == nil, human, err
}

// VerifyGoalPreDispatchResume recognizes the native wait taken before the
// callable performed its first effect. A wait from inside the same callable
// has no pre-dispatch marker and follows its normal checkpoint protocol.
func (i *Integration) VerifyGoalPreDispatchResume(ctx context.Context, owner, run, review, step, rerun, call string) (bool, error) {
	if call == "" || step == "" || review == "" {
		return false, nil
	}
	plan, id, err := i.approvedGoalPlan(ctx, owner, run)
	if err != nil {
		return false, err
	}
	if plan == nil || id != memql.BareShortId(review) || plan.PreDispatchStep != call || plan.StepKey != step || plan.RerunRequestID != rerun {
		return false, nil
	}
	subject, err := plan.Subject()
	if err != nil {
		return false, err
	}
	if err = i.VerifyGoalPlanCheckpoint(ctx, owner, run, review, workstate.ArtifactHash(subject), step, rerun); err != nil {
		return false, err
	}
	return true, nil
}
