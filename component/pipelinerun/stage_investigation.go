package pipelinerun

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/memql"
)

// A rule grants one read of failed-step receipts for one exact stage. The report
// template has no tools, agent, shell, model, repository or repair execution.
type StageInvestigations struct {
	Database func() *sql.DB
	Admits   func(context.Context, string) bool
	Open     func(context.Context, InvestigationGoal) (string, string, error)
}
type InvestigationGoal struct{ Key, Owner, Account, Parent, Pipeline, Run, Stage, Finding string }
type InvestigationState struct {
	Accepted   int    `json:"accepted"`
	Enabled    bool   `json:"enabled"`
	Suppressed bool   `json:"suppressed"`
	Eligible   bool   `json:"eligible"`
	Goal       string `json:"goalId,omitempty"`
	Work       string `json:"workRunId,omitempty"`
	Finding    string `json:"finding,omitempty"`
}

var ErrInvestigationScope = errors.New("This failed pipeline stage is unavailable")
var ErrInvestigationThreshold = errors.New("Investigate two distinct failed runs of this stage before enabling automatic investigation")

func failedStage(run *Run, stage string) bool {
	if run == nil || !run.Finished() || run.Conclusion != ConclusionFailure || stage == "" || len(stage) > 256 || strings.TrimSpace(stage) != stage {
		return false
	}
	for _, s := range run.Stages {
		if s.Name == stage && s.Status == "failed" {
			return true
		}
	}
	return false
}

func investigationKey(run *Run, stage string) string {
	raw, _ := json.Marshal([]string{bareID(run.AccountID), bareID(run.OwnerUserID), bareID(run.PipelineID), stage, "investigate", bareID(run.ID)})
	digest := sha256.Sum256(raw)
	return "pipeline-stage/" + hex.EncodeToString(digest[:])
}
func evidenceText(steps []WorkStep, stage string) string {
	var lines []string
	for _, s := range steps {
		if s.Stage != stage || (s.Status != "failed" && s.Status != "refused" && s.Status != "error" && s.Status != "blocked") {
			continue
		}
		reason := strings.TrimSpace(s.ErrorMessage)
		if reason == "" {
			reason = strings.TrimSpace(s.Reason)
		}
		if reason == "" {
			reason = s.ErrorCode
		}
		name := s.Name
		if name == "" {
			name = s.Key
		}
		if reason == "" {
			reason = "The executor reported " + s.Status + " without a reason."
		}
		if utf8.RuneCountInString(reason) > 480 {
			reason = string([]rune(reason)[:480]) + "…"
		}
		lines = append(lines, name+" — "+reason)
		if len(lines) == 12 {
			break
		}
	}
	if len(lines) == 0 {
		return stage + " failed. No failed-step receipt with a recorded reason was available."
	}
	return strings.Join(lines, "\n")
}

const scopeWhere = "account_id=$1 AND owner_id=$2 AND pipeline_id=$3 AND stage=$4 AND action='investigate'"

func scopeArgs(r *Run, stage string) []any {
	return []any{bareID(r.AccountID), bareID(r.OwnerUserID), bareID(r.PipelineID), stage}
}
func investigationState(ctx context.Context, db *sql.DB, r *Run, stage string) (out InvestigationState, err error) {
	args := append(scopeArgs(r, stage), bareID(r.ID))
	err = db.QueryRowContext(ctx, `SELECT
 (SELECT COUNT(*) FROM memql_pipeline_stage_investigations WHERE `+scopeWhere+` AND manual AND work_run_id<>''),
 COALESCE((SELECT enabled FROM memql_pipeline_stage_rules WHERE `+scopeWhere+`),false),
 COALESCE((SELECT suppressed FROM memql_pipeline_stage_rules WHERE `+scopeWhere+`),false),
 COALESCE((SELECT goal_id FROM memql_pipeline_stage_investigations WHERE `+scopeWhere+` AND source_run=$5),''),
 COALESCE((SELECT work_run_id FROM memql_pipeline_stage_investigations WHERE `+scopeWhere+` AND source_run=$5),''),
 COALESCE((SELECT finding FROM memql_pipeline_stage_investigations WHERE `+scopeWhere+` AND source_run=$5),'')`, args...).Scan(&out.Accepted, &out.Enabled, &out.Suppressed, &out.Goal, &out.Work, &out.Finding)
	out.Eligible = out.Accepted >= 2
	return
}

// The caller must use the actual signed-in session. Only this UI seam can
// create standing consent. No model-callable builtin can reach this method.
func (i *Integration) StageInvestigation(ctx context.Context, runID, stage, decision string) (InvestigationState, error) {
	var empty InvestigationState
	owner, err := personFrom(ctx)
	if err != nil {
		return empty, ErrInvestigationScope
	}
	d := i.snapshot()
	if d.Store == nil || d.Investigations == nil || d.Investigations.Database() == nil {
		return empty, fmt.Errorf("pipeline investigations unavailable")
	}
	db := d.Investigations.Database()
	r, err := d.Store.RunForOwner(memql.ContextWithFreshRead(ctx), runID)
	if err != nil {
		return empty, err
	}
	if !failedStage(r, stage) || !sameID(owner, r.OwnerUserID) || !d.Investigations.Admits(ctx, r.AccountID) {
		return empty, ErrInvestigationScope
	}
	p, err := d.Store.PipelineForOwner(memql.ContextWithFreshRead(ctx), r.PipelineID)
	if err != nil {
		return empty, err
	}
	if p == nil || !sameID(p.OwnerUserID, owner) || bareID(p.AccountID) != bareID(r.AccountID) {
		return empty, ErrInvestigationScope
	}
	if decision == "state" {
		return investigationState(ctx, db, r, stage)
	}
	var answered InvestigationState
	err = d.gate(ctx, investigationScopeLock(r, stage), func(ctx context.Context) error {
		var err error
		answered, err = changeStageInvestigation(ctx, d, db, r, stage, decision)
		return err
	})
	return answered, err
}
func investigationScopeLock(r *Run, stage string) string {
	copy := *r
	copy.ID = ""
	return investigationKey(&copy, stage)
}
func changeStageInvestigation(ctx context.Context, d Deps, db *sql.DB, r *Run, stage, decision string) (InvestigationState, error) {
	var empty InvestigationState
	state, err := investigationState(ctx, db, r, stage)
	if err != nil {
		return empty, err
	}
	switch decision {
	case "state":
		return state, nil
	case "investigate":
		if err := startStageInvestigation(ctx, d, db, r, stage, true); err != nil {
			return empty, err
		}
	case "enable", "disable", "dismiss":
		if decision == "enable" && !state.Eligible {
			return empty, ErrInvestigationThreshold
		}
		args := append(scopeArgs(r, stage), decision == "enable", decision != "enable")
		_, err = db.ExecContext(ctx, `INSERT INTO memql_pipeline_stage_rules(account_id,owner_id,pipeline_id,stage,action,enabled,suppressed) VALUES ($1,$2,$3,$4,'investigate',$5,$6) ON CONFLICT(account_id,owner_id,pipeline_id,stage,action) DO UPDATE SET enabled=EXCLUDED.enabled,suppressed=EXCLUDED.suppressed,changed_at=clock_timestamp() WHERE memql_pipeline_stage_rules.enabled IS DISTINCT FROM EXCLUDED.enabled OR memql_pipeline_stage_rules.suppressed IS DISTINCT FROM EXCLUDED.suppressed`, args...)
		if err != nil {
			return empty, err
		}
	default:
		return empty, ErrInvestigationScope
	}
	return investigationState(ctx, db, r, stage)
}

// The durable receipt is written after the harness returns its stable goal and
// run. A lost response or competing reconciler reopens that same work identity.
func startStageInvestigation(ctx context.Context, d Deps, db *sql.DB, r *Run, stage string, manual bool) error {
	if !failedStage(r, stage) || r.WorkRunID == "" {
		return ErrInvestigationScope
	}
	state, err := investigationState(ctx, db, r, stage)
	if err != nil {
		return err
	}
	if state.Work != "" {
		return nil
	}
	if !manual {
		var admitted bool
		err = db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM memql_pipeline_stage_rules WHERE `+scopeWhere+` AND enabled AND changed_at <= $5)`, append(scopeArgs(r, stage), r.FinishedAt)...).Scan(&admitted)
		if err != nil || !admitted {
			return err
		}
		// Re-read under the source person's present account before collecting evidence.
		visible, err := d.Store.RunForOwner(memql.ContextWithFreshRead(ctx), r.ID)
		if err != nil {
			return err
		}
		if !failedStage(visible, stage) || !sameID(visible.OwnerUserID, r.OwnerUserID) || bareID(visible.AccountID) != bareID(r.AccountID) {
			return nil
		}
	}
	finding := state.Finding
	if finding == "" {
		rows, err := d.Store.WorkSteps(memql.ContextWithFreshRead(ctx), r.WorkRunID)
		if err != nil {
			return err
		}
		finding = evidenceText(rows, stage)
		args := append(scopeArgs(r, stage), bareID(r.ID), manual, finding)
		if _, err = db.ExecContext(ctx, `INSERT INTO memql_pipeline_stage_investigations(account_id,owner_id,pipeline_id,stage,action,source_run,manual,goal_id,work_run_id,finding) VALUES ($1,$2,$3,$4,'investigate',$5,$6,'','',$7) ON CONFLICT DO NOTHING`, args...); err != nil {
			return err
		}
	}
	goal, work, err := d.Investigations.Open(ctx, InvestigationGoal{Key: investigationKey(r, stage), Owner: r.OwnerUserID, Account: r.AccountID, Parent: r.WorkRunID, Pipeline: r.PipelineID, Run: r.ID, Stage: stage, Finding: finding})
	if err != nil {
		return err
	}
	if goal == "" || work == "" {
		return fmt.Errorf("pipeline investigation did not return a work receipt")
	}
	args := append(scopeArgs(r, stage), bareID(r.ID), goal, work)
	_, err = db.ExecContext(ctx, `UPDATE memql_pipeline_stage_investigations SET goal_id=$6,work_run_id=$7 WHERE `+scopeWhere+` AND source_run=$5`, args...)
	return err
}

func reconcileStageInvestigations(ctx context.Context, d Deps, r *Run) error {
	if d.Investigations == nil {
		return nil
	}
	db := d.Investigations.Database()
	if db == nil {
		return fmt.Errorf("pipeline investigation storage unavailable")
	}
	if r == nil || strings.TrimSpace(r.OwnerUserID) == "" {
		return ErrInvestigationScope
	}
	// A standing investigation is the owner's instruction. Both the access
	// decision and evidence read use the person's current client boundary.
	ownerCtx := auth.ContextWithUserActor(auth.ContextWithoutUnattendedAccount(ctx), r.OwnerUserID)
	for _, s := range r.Stages {
		if !failedStage(r, s.Name) {
			continue
		}
		// No inferred permission. Cheap indexed lookup before reading the work spine.
		var enabled bool
		err := db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM memql_pipeline_stage_rules WHERE `+scopeWhere+` AND enabled AND changed_at <= $5)`, append(scopeArgs(r, s.Name), r.FinishedAt)...).Scan(&enabled)
		if err != nil {
			return err
		}
		if !enabled {
			continue
		}
		if !d.Investigations.Admits(ownerCtx, r.AccountID) {
			continue
		}
		if err = d.gate(ownerCtx, investigationScopeLock(r, s.Name), func(c context.Context) error { return startStageInvestigation(c, d, db, r, s.Name, false) }); err != nil {
			return err
		}
	}
	return nil
}
