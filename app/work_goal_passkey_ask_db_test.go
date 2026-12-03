//go:build agent

package app

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/automations"
	"github.com/znasllc-io/memql/component/identity/goalproof"
	"github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
	workstate "github.com/znasllc-io/memql/component/work"
	"github.com/znasllc-io/memql/core/common"
	"github.com/znasllc-io/memql/core/id"
	"github.com/znasllc-io/memql/integrations/work"
)

// A real Ask submission, owner-private compiled template, native Work decision
// and the authored mutation entry share one database. Identity's mounted-route
// tests exercise the ceremony that provides the scoped proof used here.
func TestWorkDBSubmittedAskGoalRequiresExactApprovedPlan(t *testing.T) {
	e, db := workTemplateDBEngineAndDB(t)
	w := work.New(e, e.Logger, func() *bun.DB { return db })
	w.SetGateDB(func() *sql.DB { return db.DB })
	w.EnableCompileViaEvent()
	require.NoError(t, e.RegisterIntegration(w))
	app := &App{engine: e, Logger: e.Logger, automationLoader: automations.NewLoader(automations.LoaderOptions{Logger: e.Logger})}
	w.SetGoalTemplateInspector(app.inspectGoalTemplate)
	previous := auth.InstalledCapabilityCatalog()
	auth.SetCapabilityCatalog(nil)
	defer auth.SetCapabilityCatalog(previous)
	owner := "v1:identity:user:" + id.NewShortId()
	ctx, cancel := context.WithTimeout(auth.ContextWithAccess(auth.ContextWithToken(context.Background(), &auth.TokenInfo{Subject: owner}), &auth.AccessContext{UserId: owner, Role: auth.RoleWriter}), 30*time.Second)
	defer cancel()
	execute := func(c context.Context, kind, name string, args map[string]any) ([]map[string]any, error) {
		q, err := parser.RenderCall(name, args)
		if err != nil {
			return nil, err
		}
		r, err := e.Execute(memql.ContextWithFreshRead(c), kind+" "+q)
		if err != nil {
			return nil, err
		}
		return memql.MaterializeRows(r.OutputPayload()), nil
	}
	rows, err := execute(ctx, "mutation", "createAskConversation", map[string]any{"requestId": id.NewShortId(), "title": "Review test"})
	require.NoError(t, err)
	conversation := fmt.Sprint(rows[0]["id"])
	events := make(chan memql.WorkEvent, 10)
	done := make(chan error, 1)
	go func() {
		defer close(done)
		_, err := e.RunAsk(ctx, conversation, id.NewShortId(), "Create a test conversation titled approved goal effect.", "", memql.AskRoute{}, nil, nil, func(evt memql.WorkEvent) {
			if evt.Kind == "run" && evt.Arguments["runId"] != nil {
				select {
				case events <- evt:
				default:
				}
			}
		})
		done <- err
	}()
	defer func() {
		cancel()
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			t.Error("Ask follower did not release after cancellation")
		}
	}()
	var event memql.WorkEvent
	select {
	case event = <-events:
	case err := <-done:
		t.Fatalf("Ask did not intake: %v", err)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	run := memql.BareShortId(fmt.Sprint(event.Arguments["runId"]))
	goal := memql.BareShortId(fmt.Sprint(event.Arguments["goalId"]))
	rows, err = execute(ctx, "query", "workGoalForOwner", map[string]any{"goalId": goal})
	require.NoError(t, err)
	require.Equal(t, "ask", rows[0]["requestedVia"])
	title := "Approved goal effect " + id.NewShortId()
	targetID := id.NewShortId()
	name := "reviewedGoal" + strings.ReplaceAll(id.NewShortId(), "-", "")
	bundle, construct := id.NewShortId(), id.NewShortId()
	// Supply deterministic planner output. The production template loader must
	// parse and fingerprint this source before the plan inspector sees a step.
	call, err := parser.RenderCall("createAskConversation", map[string]any{"requestId": targetID, "title": title})
	require.NoError(t, err)
	source := fmt.Sprintf("@template\nautomation %s {\n created := mutation %s\n}", name, call)
	internal := auth.ContextWithInternalOrigin(ctx)
	templateMutation(t, e, internal, "createAuthoringBundle", map[string]any{"bundleId": bundle, "title": "Controlled compiler output", "sourceRunId": run})
	templateMutation(t, e, internal, "createAuthoringConstruct", map[string]any{"constructId": construct, "bundleId": bundle, "kind": "automation", "name": name, "targetNamespace": "work", "source": source})
	templateMutation(t, e, internal, "recordBundleValidation", map[string]any{"bundleId": bundle, "status": "validated", "validationReport": map[string]any{"ok": true}})
	version := memql.WorkBundleVersion([]memql.SandboxConstruct{{Kind: "automation", Name: name, Source: source}})
	tmpl, err := loadWorkTemplate(ctx, e, app.automationLoader, &automations.RunJournal{RunId: run, GoalId: goal, OwnerUserId: owner, AutomationName: name, TemplateConstructId: construct, TemplateVersion: version})
	require.NoError(t, err)
	fingerprint := tmpl.automation.DefinitionFingerprint(id.NewUntracked())
	require.NoError(t, w.RecordCompileOutcome(ctx, owner, run, map[string]any{"status": "running", "automationName": name, "templateConstructId": construct, "templateVersion": version, "templateFingerprint": fingerprint, "classification": map[string]any{"workload": "action", "workTitle": "Create reviewed test conversation", "acknowledgement": "Checking the plan."}}))
	admitted, err := w.AdmitGoalDispatch(ctx, owner, run, nil)
	require.NoError(t, err)
	require.False(t, admitted)
	rows, err = execute(ctx, "query", "workApprovalsForRuns", map[string]any{"runIds": []string{run, "v1:work:run:" + run}})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	approvalRow := rows[0]
	approval := fmt.Sprint(approvalRow["id"])
	rows, err = execute(ctx, "query", "workRunForOwner", map[string]any{"runId": run})
	require.NoError(t, err)
	require.Equal(t, "waiting", rows[0]["status"])
	count := func(expectedTitle string) int {
		var n int
		require.NoError(t, db.DB.QueryRowContext(ctx, `SELECT count(*) FROM "MemoryNodes" WHERE concept='v1:os:askConversation' AND payload->>'title'=$1`, expectedTitle).Scan(&n))
		return n
	}
	require.Zero(t, count(title))
	digest, ok := approvalRow["artifactHash"].(string)
	require.True(t, ok)
	intent, err := goalproof.NewIntent(owner, approval, digest, true)
	require.NoError(t, err)
	proof, err := goalproof.Issue(ctx, db.DB, intent)
	require.NoError(t, err)
	answer := map[string]any{"proof": proof, "acknowledged": true}
	stranger := auth.ContextWithAccess(auth.ContextWithToken(context.Background(), &auth.TokenInfo{Subject: "v1:identity:user:stranger"}), &auth.AccessContext{UserId: "v1:identity:user:stranger", Role: auth.RoleWriter})
	decision := map[string]any{"approvalId": approval, "decision": "approved", "answer": answer}
	_, err = execute(stranger, "builtin", "work.decideApproval", decision)
	require.Error(t, err)
	rows, err = execute(ctx, "builtin", "work.decideApproval", decision)
	require.NoError(t, err)
	require.Equal(t, true, rows[0]["runResumed"])
	admitted, err = w.AdmitGoalDispatch(ctx, owner, run, nil)
	require.NoError(t, err)
	require.True(t, admitted)
	rows, err = execute(ctx, "query", "workRunForOwner", map[string]any{"runId": run})
	require.NoError(t, err)
	require.Equal(t, "running", rows[0]["status"])
	runCtx := memql.WithReviewedGoalExecution(common.ContextWithRun(ctx, common.RunContext{OwnerUserId: owner, GoalId: goal, RunId: run, StepKey: "created"}))
	rows, err = execute(memql.AuthoredGoalFunctionContext(runCtx), "mutation", "createAskConversation", map[string]any{"requestId": targetID, "title": title})
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, 1, count(title))
	_, err = execute(memql.AuthoredGoalFunctionContext(runCtx), "mutation", "createAskConversation", map[string]any{"requestId": targetID, "title": title + " changed"})
	var wait *workstate.HumanWait
	require.ErrorAs(t, err, &wait)
	require.NotEqual(t, memql.BareShortId(approval), memql.BareShortId(wait.ApprovalID))
	require.Equal(t, 1, count(title))
	require.Zero(t, count(title+" changed"))
}
