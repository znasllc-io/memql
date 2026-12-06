package pipelinerun

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/uptrace/bun/driver/pgdriver"
	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/database/dbtest"
	"github.com/znasllc-io/memql/core/id"
)

func TestStageInvestigationEvidenceStaysInsideExactStage(t *testing.T) {
	rows := []WorkStep{{Stage: "integration", Name: "planner tests", Status: "failed", ErrorCode: "exit_1", ErrorMessage: "expected two rows, received one"}, {Stage: "build", Name: "private build evidence", Status: "failed", ErrorMessage: "other stage"}, {Stage: "integration", Name: "already passed", Status: "completed"}}
	if got := evidenceText(rows, "integration"); got != "planner tests — expected two rows, received one" {
		t.Fatalf("wrong scoped evidence: %q", got)
	}
	if got := evidenceText(nil, "integration"); !strings.Contains(got, "No failed-step receipt") {
		t.Fatal(got)
	}
	r := &Run{ID: "one", WorkRunID: "work", OwnerUserID: "a", AccountID: "acme", PipelineID: "p", Status: StatusCompleted, Conclusion: ConclusionFailure, Stages: []StageSummary{{Name: "integration", Status: "failed"}, {Name: "build", Status: "passed"}}}
	if !failedStage(r, "integration") || failedStage(r, "Integration") || failedStage(r, "build") || investigationKey(r, "integration", "") == investigationKey(r, "build", "") {
		t.Fatal("stage matching is not exact")
	}
	a := *r
	a.AccountID = "other"
	if investigationKey(&a, "integration", "") == investigationKey(r, "integration", "") {
		t.Fatal("account lookup should be isolated")
	}
}

// Run the permission threshold, loss of a work response, durable opt-in,
// event replay and revocation against PostgreSQL's actual constraints.
func TestStageInvestigationStandingScope(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	reachable, err := dbtest.EnsureSchema(ctx)
	if !reachable {
		dbtest.Unreachable(t, "scoped pipeline investigations", dbtest.DSN(), err)
	}
	if err != nil {
		t.Fatal(err)
	}
	db := sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dbtest.DSN())))
	defer db.Close()
	prefix := id.NewShortId()
	t.Cleanup(func() {
		pool := sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dbtest.DSN())))
		defer pool.Close()
		for _, table := range []string{"memql_pipeline_stage_investigations", "memql_pipeline_stage_rules", "memql_deployable_stage_investigations", "memql_deployable_stage_rules"} {
			if _, e := pool.Exec("DELETE FROM "+table+" WHERE owner_id=$1", prefix); e != nil {
				t.Error(e)
			}
		}
	})
	store := newMemStore()
	pipeline := testPipeline(DeliveryWebhook)
	pipeline.ID = "scoped-p-" + prefix
	pipeline.OwnerUserID = prefix
	pipeline.AccountID = "acct-" + prefix
	store.addPipeline(pipeline)
	var opened []InvestigationGoal
	admitted := true
	lost := true
	integration := New(Deps{Store: store, Gate: newKeyedGate(t).run, Investigations: &StageInvestigations{Database: func() *sql.DB { return db }, Admits: func(c context.Context, account string) bool {
		if owner, err := personFrom(c); err != nil || !sameID(owner, pipeline.OwnerUserID) {
			t.Fatalf("investigation checked account access for %q: %v", owner, err)
		}
		if _, marked := auth.UnattendedAccountFromContext(c); marked {
			t.Fatal("investigation borrowed the pipeline row's unattended account")
		}
		return admitted && account == pipeline.AccountID
	}, Open: func(_ context.Context, g InvestigationGoal) (string, string, error) {
		opened = append(opened, g)
		if lost {
			lost = false
			return "", "", errors.New("receipted response lost")
		}
		return "goal-" + g.Key, "work-" + g.Key, nil
	}}})
	add := func(n string) Run {
		r := queuedRun(pipeline, shaA)
		r.AccountID = pipeline.AccountID
		r.ID = n + "-" + prefix
		r.WorkRunID = "work-" + r.ID
		r.Status = StatusCompleted
		r.Conclusion = ConclusionFailure
		r.FinishedAt = time.Now()
		r.Stages = []StageSummary{{Name: "integration", Status: "failed"}, {Name: "build", Status: "failed"}}
		store.addRun(r)
		return r
	}
	one, two := add("one"), add("two")
	signed := personCtx(prefix)
	call := func(r Run, stage, op string) InvestigationState {
		t.Helper()
		v, e := integration.StageInvestigation(signed, r.ID, stage, op)
		if e != nil {
			t.Fatal(e)
		}
		return v
	}
	if _, e := integration.StageInvestigation(signed, one.ID, "integration", "enable"); !errors.Is(e, ErrInvestigationThreshold) {
		t.Fatalf("enabled without prior acceptance: %v", e)
	}
	if _, e := integration.StageInvestigation(personCtx("someone-else"), one.ID, "integration", "investigate"); !errors.Is(e, ErrInvestigationScope) {
		t.Fatal("different owner was not refused", e)
	}
	if _, e := integration.StageInvestigation(signed, one.ID, "integration", "investigate"); e == nil {
		t.Fatal("lost response not surfaced")
	}
	if v := call(one, "integration", "state"); v.Accepted != 0 {
		t.Fatal("unconfirmed work counted", v)
	}
	if v := call(one, "integration", "investigate"); v.Accepted != 1 || v.Work == "" {
		t.Fatal(v)
	}
	if len(opened) != 2 || opened[0].Key != opened[1].Key {
		t.Fatal("retry duplicated goal identity", opened)
	}
	if v := call(one, "integration", "investigate"); v.Accepted != 1 || v.Eligible {
		t.Fatal("duplicate acceptance", v)
	}
	if v := call(two, "integration", "investigate"); v.Accepted != 2 || !v.Eligible || v.Enabled {
		t.Fatal("expected invitation only", v)
	}
	if v := call(two, "build", "state"); v.Eligible || v.Enabled {
		t.Fatal("learning widened to a sibling stage", v)
	}
	if v := call(two, "integration", "enable"); !v.Enabled {
		t.Fatal(v)
	}
	before := len(opened)
	three := add("three")
	three.FinishedAt = three.FinishedAt.Add(time.Second)
	for n := 0; n < 2; n++ {
		// The surrounding driver can already be working the owner's row.
		marked := auth.ContextWithUnattendedAccount(auth.ContextWithUserActor(ctx, prefix), pipeline.AccountID)
		if e := reconcileStageInvestigations(marked, integration.snapshot(), &three); e != nil {
			t.Fatal(e)
		}
	}
	if len(opened) != before+1 || opened[before].Stage != "integration" || opened[before].Parent != three.WorkRunID || opened[before].Account != pipeline.AccountID {
		t.Fatalf("event scope or idempotence: %+v", opened)
	}
	admitted = false
	revoked := add("revoked")
	revoked.FinishedAt = revoked.FinishedAt.Add(time.Second)
	marked := auth.ContextWithUnattendedAccount(auth.ContextWithUserActor(ctx, prefix), pipeline.AccountID)
	if err := reconcileStageInvestigations(marked, integration.snapshot(), &revoked); err != nil {
		t.Fatal(err)
	}
	if len(opened) != before+1 {
		t.Fatal("an enabled investigation ran after the owner lost account access")
	}
	admitted = true
	if v := call(three, "integration", "state"); v.Accepted != 2 || v.Work == "" {
		t.Fatal("automatic work counted as consent", v)
	}
	if v := call(two, "integration", "disable"); v.Enabled {
		t.Fatal(v)
	}
	four := add("four")
	four.FinishedAt = four.FinishedAt.Add(time.Second)
	if e := reconcileStageInvestigations(ctx, integration.snapshot(), &four); e != nil {
		t.Fatal(e)
	}
	if len(opened) != before+1 {
		t.Fatal("revoked grant ran a goal")
	}
	admitted = false
	if _, e := integration.StageInvestigation(signed, four.ID, "integration", "investigate"); !errors.Is(e, ErrInvestigationScope) {
		t.Fatalf("revoked app scope: %v", e)
	}

	admitted = true
	prod := auth.ContextWithAccess(signed, &auth.AccessContext{UserId: prefix, Role: auth.RoleWriter, WorkScope: "site:canvas:production"})
	sandbox := auth.ContextWithAccess(signed, &auth.AccessContext{UserId: prefix, Role: auth.RoleWriter, WorkScope: "site:canvas:sandbox"})
	for _, dest := range []context.Context{prod, sandbox} {
		state, err := integration.StageInvestigation(dest, one.ID, "integration", "state")
		if err != nil || state.Accepted != 0 || state.Goal != "" || state.Enabled {
			t.Fatalf("first visit inherited a prior receipt or rule: %+v %v", state, err)
		}
	}
	check := func(dest context.Context, r Run, decision string) InvestigationState {
		t.Helper()
		state, err := integration.StageInvestigation(dest, r.ID, "integration", decision)
		if err != nil {
			t.Fatal(err)
		}
		return state
	}
	prodGoal := check(prod, one, "investigate").Goal
	if prodGoal == check(sandbox, one, "investigate").Goal || prodGoal == check(signed, one, "state").Goal {
		t.Fatal("two destinations opened the same investigation goal")
	}
	check(prod, two, "investigate")
	check(prod, two, "enable")
	five := add("five")
	five.FinishedAt = five.FinishedAt.Add(time.Second)
	if err := reconcileStageInvestigations(ctx, integration.snapshot(), &five); err != nil {
		t.Fatal(err)
	}
	if check(prod, five, "state").Goal == "" || check(sandbox, five, "state").Goal != "" || check(signed, five, "state").Goal != "" {
		t.Fatal("automatic investigation did not follow its destination's consent")
	}

	// The reconciler can run on a context where the owner already acts in a
	// deployable. Each standing instruction still runs where it was granted,
	// MemQL OS included: an actor built for the owner with no destination is
	// otherwise given the one they were just acting in (auth.ContextWithAccess),
	// which would run the MemQL OS instruction a second time in the deployable
	// and never in MemQL OS.
	check(signed, two, "enable")
	six := add("six")
	six.FinishedAt = six.FinishedAt.Add(time.Second)
	if err := reconcileStageInvestigations(prod, integration.snapshot(), &six); err != nil {
		t.Fatal(err)
	}
	osGoal, prodGoal := check(signed, six, "state").Goal, check(prod, six, "state").Goal
	if osGoal == "" || prodGoal == "" || osGoal == prodGoal || check(sandbox, six, "state").Goal != "" {
		t.Fatalf("reconciled from a deployable's context: MemQL OS goal %q, production goal %q, sandbox goal %q; want one each for MemQL OS and production and none for the sandbox",
			osGoal, prodGoal, check(sandbox, six, "state").Goal)
	}
}
