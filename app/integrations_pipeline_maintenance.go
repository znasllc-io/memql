package app

import (
	"context"
	"database/sql"
	"fmt"

	"github.com/znasllc-io/memql/component/pipelinerun"
	workspine "github.com/znasllc-io/memql/integrations/work"
)

func (a *App) wirePipelineMaintenance(pipeline *pipelinerun.Integration) {
	if a.engine == nil || pipeline == nil {
		return
	}
	pipeline.Configure(func(d *pipelinerun.Deps) {
		d.Investigations = &pipelinerun.StageInvestigations{
			Admits: func(c context.Context, account string) bool {
				return a.engine.OrganizationCapable(c, account, "read", "app:pipelines")
			},
			Database: func() *sql.DB {
				if db := a.directDBGetter()(); db != nil {
					return db.DB
				}
				return nil
			},
			Open: func(ctx context.Context, request pipelinerun.InvestigationGoal) (string, string, error) {
				work, ok := a.engine.IntegrationByName("work").(*workspine.Integration)
				if !ok || work == nil {
					return "", "", fmt.Errorf("pipeline work service unavailable")
				}
				var accounts []string
				if request.Account != "" {
					accounts = []string{request.Account}
				}
				receipt, err := work.OpenAnalysisGoal(ctx, request.Key, workspine.DirectGoal{OwnerUserId: request.Owner, AccountIds: accounts, ParentRunID: request.Parent, Statement: "Investigate failed stage " + request.Stage, AutomationName: "reportPipelineStageInvestigation", Input: map[string]any{"pipelineId": request.Pipeline, "runId": request.Run, "stage": request.Stage, "finding": request.Finding}, RequestedVia: "pipeline", TriggeredBy: "stage-investigation"})
				return receipt.GoalID, receipt.RunID, err
			},
		}
		d.OpenSecurityGoal = func(ctx context.Context, r pipelinerun.SecurityGoalRequest) (string, error) {
			work, ok := a.engine.IntegrationByName("work").(*workspine.Integration)
			if !ok || work == nil {
				return "", fmt.Errorf("pipeline security goal service is unavailable")
			}
			goal := workspine.DirectGoal{OwnerUserId: r.OwnerUserID, Statement: r.Statement, Input: r.Input, AccountIds: r.AccountIDs,
				BeforeRun: func(c context.Context, _, _ string) error { return r.Check(c) }}
			receipt, err := work.OpenPipelineSecurityGoal(ctx, r.Key, goal)
			return receipt.GoalID, err
		}
		d.OpenMaintenanceGoal = func(ctx context.Context, r pipelinerun.MaintenanceRequest) (string, error) {
			work, ok := a.engine.IntegrationByName("work").(*workspine.Integration)
			if !ok || work == nil {
				return "", fmt.Errorf("pipeline analysis goal service is unavailable")
			}
			receipt, err := work.OpenAnalysisGoal(ctx, r.Key, workspine.DirectGoal{
				OwnerUserId: r.OwnerUserID, Statement: r.Statement, AutomationName: r.Template, Input: r.Input,
				RequestedVia: "pipeline", TriggeredBy: "pipeline-maintenance",
			})
			return receipt.GoalID, err
		}
	})
}
