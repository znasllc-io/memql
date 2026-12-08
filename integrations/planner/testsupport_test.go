package planner

// testsupport_test.go -- the shared test fixtures, and the refresh-cadence
// tests that outlived their file.
//
// fakeEngine, countContains and waitFor lived in
// train_specialist_dispatch_test.go, which memql#5051 deletes with the
// dispatcher it covered -- and half the package's tests use them. The
// RefreshCron cases moved here for the same reason: the CADENCE survives (the
// elapsed-time arithmetic has no MemQL form), only what it opens changed.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/automations/workflowhost"
	"github.com/znasllc-io/memql/component/memql"
	workintegration "github.com/znasllc-io/memql/integrations/work"
)

// fakeEngine records every Execute / InvokeAI / tool-loop call so a
// test can assert which DSL functions the dispatcher + cron invoked,
// and feed canned responses keyed by a substring of the query.
type fakeEngine struct {
	mu sync.Mutex

	execCalls []string
	aiCalls   []string
	toolCalls []string

	// execResponder returns a canned result for a query. Matched by the
	// test on a substring; nil result + nil error when unset.
	execResponder func(query string) (any, error)
	// aiResponder returns a canned result for an InvokeAI call. When
	// unset, InvokeAI returns (nil, nil) -- the legacy behavior.
	aiResponder func(templateId string, data map[string]any) (any, error)
	// toolResult is returned from InvokeAIChatWithFilteredTools.
	toolResult string
	toolErr    error
}

// constructCall is the createAuthoringConstruct call the planner sent through
// Execute before the write moved onto the engine's construct writer
// (memql#6022). A fake renders a writer call back into it, so the tests that
// read the recorded calls see the member construct exactly as before.
func constructCall(c memql.AuthoredConstructInput) string {
	args := map[string]any{
		"constructId":     c.ConstructId,
		"bundleId":        c.BundleId,
		"kind":            c.Kind,
		"name":            c.Name,
		"targetNamespace": c.TargetNamespace,
		"source":          c.Source,
	}
	if c.Origin != "" {
		args["origin"] = c.Origin
	}
	return "createAuthoringConstruct(" + encodeArgs(args) + ")"
}

// WriteAuthoredConstruct records the write the way the planner used to send
// it, stamped as the engine's writer stamps it.
func (f *fakeEngine) WriteAuthoredConstruct(ctx context.Context, c memql.AuthoredConstructInput) error {
	_, err := f.Execute(auth.ContextWithInternalOrigin(ctx), constructCall(c))
	return err
}

// bundleCall is the createAuthoringBundle call the planner sent through
// Execute before the write moved onto the engine's bundle writer
// (memql#6022). A fake renders a writer call back into it, so the tests that
// read the recorded calls see the bundle exactly as before.
func bundleCall(b memql.AuthoringBundleInput) string {
	args := map[string]any{"bundleId": b.BundleId, "title": b.Title}
	if b.Summary != "" {
		args["summary"] = b.Summary
	}
	if b.SourceRunId != "" {
		args["sourceRunId"] = b.SourceRunId
	}
	if b.ReusedConstructRefs != nil {
		args["reusedConstructRefs"] = b.ReusedConstructRefs
	}
	return "createAuthoringBundle(" + encodeArgs(args) + ")"
}

// WriteAuthoringBundle records the bundle creation the way the planner used to
// send it, stamped as the engine's writer stamps it.
func (f *fakeEngine) WriteAuthoringBundle(ctx context.Context, b memql.AuthoringBundleInput) error {
	_, err := f.Execute(auth.ContextWithInternalOrigin(ctx), bundleCall(b))
	return err
}

// validationCall is the recordBundleValidation call the planner sent through
// Execute before the write moved onto the engine's recorder (memql#6022),
// rendered back the same way.
func validationCall(v memql.BundleValidationInput) string {
	args := map[string]any{"bundleId": v.BundleId, "status": v.Status, "validationReport": v.Report}
	if v.FailureReason != "" {
		args["failureReason"] = v.FailureReason
	}
	return "recordBundleValidation(" + encodeArgs(args) + ")"
}

// RecordBundleValidation records the verdict the way the planner used to send
// it, stamped as the engine's recorder stamps it.
func (f *fakeEngine) RecordBundleValidation(ctx context.Context, v memql.BundleValidationInput) error {
	_, err := f.Execute(auth.ContextWithInternalOrigin(ctx), validationCall(v))
	return err
}

// Execute refuses the @serverOnly authoring writes the planner makes without
// internal origin, as the engine does (memql#6022) -- and only the engine's
// writers stamp it. A planner write that bypassed the writer would otherwise
// pass here and be refused in production.
func (f *fakeEngine) Execute(ctx context.Context, query string) (any, error) {
	for _, write := range []string{"createAuthoringBundle(", "createAuthoringConstruct(", "recordBundleValidation(", "recordBundleDryRun("} {
		if strings.HasPrefix(query, write) && !auth.OriginFromContext(ctx).IsInternal() {
			return nil, fmt.Errorf("fakeEngine: %s is @serverOnly; called without internal origin", strings.TrimSuffix(write, "("))
		}
	}
	f.mu.Lock()
	f.execCalls = append(f.execCalls, query)
	f.mu.Unlock()
	if f.execResponder != nil {
		return f.execResponder(query)
	}
	return nil, nil
}

func (f *fakeEngine) InvokeAI(_ context.Context, templateId string, data map[string]any) (any, error) {
	f.mu.Lock()
	f.aiCalls = append(f.aiCalls, templateId)
	responder := f.aiResponder
	f.mu.Unlock()
	if responder != nil {
		return responder(templateId, data)
	}
	return nil, nil
}

func (f *fakeEngine) InvokeAIChatWithFilteredTools(_ context.Context, templateId string, _ map[string]any, toolNames []string) (string, error) {
	f.mu.Lock()
	f.toolCalls = append(f.toolCalls, templateId+":"+strings.Join(toolNames, ","))
	f.mu.Unlock()
	return f.toolResult, f.toolErr
}

func (f *fakeEngine) snapshot() ([]string, []string, []string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.execCalls...),
		append([]string(nil), f.aiCalls...),
		append([]string(nil), f.toolCalls...)
}

func countContains(calls []string, sub string) int {
	n := 0
	for _, c := range calls {
		if strings.Contains(c, sub) {
			n++
		}
	}
	return n
}

func TestRefreshCron_DomainIsDue(t *testing.T) {
	c := NewRefreshCron(&fakeEngine{}, nil)
	now := time.Now().UTC()

	cases := []struct {
		name string
		row  map[string]any
		want bool
	}{
		{
			name: "never seeded -> due",
			row:  map[string]any{"refreshCadenceDays": float64(90)},
			want: true,
		},
		{
			name: "seeded yesterday, 90d cadence -> not due",
			row: map[string]any{
				"refreshCadenceDays": float64(90),
				"lastSeededAt":       now.Add(-24 * time.Hour).Format(time.RFC3339),
			},
			want: false,
		},
		{
			name: "seeded 100d ago, 90d cadence -> due",
			row: map[string]any{
				"refreshCadenceDays": float64(90),
				"lastSeededAt":       now.Add(-100 * 24 * time.Hour).Format(time.RFC3339),
			},
			want: true,
		},
		{
			name: "unparseable stamp -> due",
			row: map[string]any{
				"refreshCadenceDays": float64(30),
				"lastSeededAt":       "not-a-date",
			},
			want: true,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := c.domainIsDue(tc.row, now); got != tc.want {
				t.Errorf("domainIsDue = %v; want %v", got, tc.want)
			}
		})
	}
}

// Two controller instances share a durable-claim seam, rather than a local timestamp map.
func TestRefreshCron_RespawnGuard(t *testing.T) {
	claims := &fakeWorkflowClaims{now: time.Now(), until: map[string]time.Time{}}
	goals := &fakeWorkGoals{}
	row := map[string]any{"id": "d1", "name": "D", "refreshCadenceDays": 90}
	for range 2 {
		c := NewRefreshCron(&fakeEngine{}, nil)
		c.claims = claims
		c.SetWorkGoals(goals)
		if err := c.refreshCandidate(context.Background(), row, claims.now); err != nil {
			t.Fatal(err)
		}
	}
	if len(goals.opened()) != 1 {
		t.Fatal("replica duplicated refresh")
	}
	claims.now = claims.now.Add(6*time.Hour + time.Minute)
	c := NewRefreshCron(&fakeEngine{}, nil)
	c.claims = claims
	c.SetWorkGoals(goals)
	if err := c.refreshCandidate(context.Background(), row, claims.now); err != nil {
		t.Fatal(err)
	}
	if len(goals.opened()) != 2 {
		t.Fatal("expired DSL cooldown did not reopen")
	}
}

type fakeWorkflowClaims struct {
	mu    sync.Mutex
	now   time.Time
	until map[string]time.Time
}

func (c *fakeWorkflowClaims) ClaimWithTTL(_ context.Context, name, key string, ttl time.Duration) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	key = name + ":" + key
	if c.now.Before(c.until[key]) {
		return false
	}
	c.until[key] = c.now.Add(ttl)
	return true
}

// fakeWorkGoals records the goals a caller opened, and satisfies the
// responsibilityGoals seam.
type fakeWorkGoals struct {
	mu     sync.Mutex
	direct []workintegration.DirectGoal
	err    error
}

func (f *fakeWorkGoals) HasLiveGoalForResponsibility(context.Context, string, string) (bool, error) {
	return false, nil
}

func (f *fakeWorkGoals) OpenResponsibilityGoal(context.Context, workintegration.ResponsibilityGoal) (string, string, error) {
	return "v1:work:goal:g1", "v1:work:run:r1", nil
}

func (f *fakeWorkGoals) OpenDirectGoal(_ context.Context, g workintegration.DirectGoal) (string, string, error) {
	if f.err != nil {
		return "", "", f.err
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	f.direct = append(f.direct, g)
	return "v1:work:goal:g1", "v1:work:run:r1", nil
}

func (f *fakeWorkGoals) opened() []workintegration.DirectGoal {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]workintegration.DirectGoal(nil), f.direct...)
}

// TestRefreshCron_OpensARefreshGoal replaces the old
// TestRefreshCron_SpawnRefreshPlanCallShape (memql#5051): the cadence opens a
// work goal naming the trainSpecialist template instead of minting a Plan.
func TestRefreshCron_OpensARefreshGoal(t *testing.T) {
	c := NewRefreshCron(&fakeEngine{}, nil)
	goals := &fakeWorkGoals{}
	c.SetWorkGoals(goals)

	row := map[string]any{
		"id":      "default:v1:knowledge:knowledgeDomain:physics_qm",
		"name":    "Quantum Mechanics",
		"ownerId": "",
	}
	if err := c.spawnRefreshPlan(context.Background(), row); err != nil {
		t.Fatalf("spawnRefreshPlan: %v", err)
	}
	got := goals.opened()
	if len(got) != 1 {
		t.Fatalf("expected one goal opened; got %d", len(got))
	}
	g := got[0]
	if g.AutomationName != "trainSpecialist" {
		t.Errorf("goal named %q, want trainSpecialist", g.AutomationName)
	}
	if g.Input["mode"] != "refresh" {
		t.Errorf("mode = %v, want refresh", g.Input["mode"])
	}
	if !strings.Contains(g.Input["domainId"].(string), "physics_qm") {
		t.Errorf("domainId = %v", g.Input["domainId"])
	}
	if g.OwnerUserId != "system" {
		t.Errorf("owner = %q, want the system sentinel for an unowned domain", g.OwnerUserId)
	}
}

// TestRefreshCron_RefusesWithNoGoalSurface: a cadence that finds due domains
// and opens nothing looks exactly like a cadence with nothing due, so the
// absence is reported rather than skipped.
func TestRefreshCron_RefusesWithNoGoalSurface(t *testing.T) {
	c := NewRefreshCron(&fakeEngine{}, nil)
	// deliberately no SetWorkGoals

	err := c.spawnRefreshPlan(context.Background(), map[string]any{"id": "d1", "name": "D"})
	if err == nil {
		t.Fatal("spawnRefreshPlan reported success with no goal surface installed")
	}
	if !strings.Contains(err.Error(), "work-goal surface") {
		t.Errorf("the refusal does not name what is missing: %v", err)
	}
}

// TestRefreshCron_AStaleSignalAloneOpensNoRefresh: a refresh opens on the
// cadence alone. The candidate workflow had a second path, opened by a domain
// update whose staleSignalCount reached three; nothing subscribed to the
// update and nothing in this repository raises the count, so the owner had it
// removed (2026-12-08). A domain seeded yesterday on a 90-day cadence is not
// due, whatever its count and whatever a caller says about staleness; the
// same facts a hundred days on open exactly one refresh, which shows the
// operations are wired and the first half is not passing by accident.
func TestRefreshCron_AStaleSignalAloneOpensNoRefresh(t *testing.T) {
	claimed, opened := 0, 0
	ops := workflowhost.Options{Operations: map[string]workflowhost.Operation{
		"knowledgeClaimRefresh": func(context.Context, map[string]any) (any, error) { claimed++; return true, nil },
		"knowledgeOpenRefresh":  func(context.Context, map[string]any) (any, error) { opened++; return nil, nil },
	}}
	facts := func(ageDays float64) map[string]any {
		return map[string]any{
			"cadence": float64(90), "ageDays": ageDays, "validSeedTime": true,
			"staleSignalCount": float64(9), "staleEvent": true,
		}
	}

	if _, err := workflowhost.Run(context.Background(), "knowledgeRefreshCandidateWorkflow", facts(1), ops); err != nil {
		t.Fatalf("candidate workflow: %v", err)
	}
	if claimed != 0 || opened != 0 {
		t.Fatalf("a domain that is not due took %d claims and opened %d refreshes on its stale count", claimed, opened)
	}

	if _, err := workflowhost.Run(context.Background(), "knowledgeRefreshCandidateWorkflow", facts(100), ops); err != nil {
		t.Fatalf("candidate workflow: %v", err)
	}
	if claimed != 1 || opened != 1 {
		t.Fatalf("a due domain took %d claims and opened %d refreshes, want one of each", claimed, opened)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not met within timeout")
}

// discardWriter is a no-op io.Writer for a test logger. It lived in
// agent_loop_triage_test.go, which went with the plan-routing half of triage
// (memql#5052); the authoring tests still want a silent logger.
type discardWriter struct{}

func (discardWriter) Write(p []byte) (int, error) { return len(p), nil }

func (f *fakeEngine) InvokeAIStructured(ctx context.Context, name string, data map[string]any, schemaName string, schema json.RawMessage, strict bool) (string, error) {
	return structuredTestResponse(f.InvokeAI(ctx, name, data))
}

func structuredTestResponse(response any, err error) (string, error) {
	if err != nil {
		return "", err
	}
	if text, ok := response.(string); ok {
		return text, nil
	}
	raw, err := json.Marshal(response)
	return string(raw), err
}
