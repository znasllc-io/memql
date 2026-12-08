package knowledge

// train_specialist_gate_test.go -- who may run the Trainer (owner decision
// 2026-12-08).
//
// A direct trainSpecialist call spends model calls and the cluster's
// embeddings and writes into a domain's corpus, so a person makes one only
// holding `execute app:training/seed`, which the seeds give the owner role
// alone. The engine's own training runs need no part: the refresh cadence and
// an approved training request each open a run of the trainSpecialist
// template, whose one step calls the builtin under the run owner's stand-in
// role. The handler tells those runs apart by the run's STORED row -- the
// template it runs, what opened it, and the inputs it was opened with -- so a
// run a person derived from one (a fork, a branch, a re-run that changed an
// input) is held to the part like a direct call.
//
// The two seeders carry the part as an annotation instead; the engine's half
// is component/memql/training_seed_gate_test.go.

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/automations/workflowhost"
	"github.com/znasllc-io/memql/component/memql"
	work "github.com/znasllc-io/memql/component/work"
	"github.com/znasllc-io/memql/core/common"
)

// trainerRecordingEngine is recordingEngine with the bounded tool loop the
// handler requires, counting the Trainer turns that ran.
type trainerRecordingEngine struct {
	recordingEngine
	turns *int
}

func (e trainerRecordingEngine) InvokeAIChatWithFilteredTools(context.Context, string, map[string]any, []string) (string, error) {
	*e.turns++
	return "trained", nil
}

type trainingAttempt struct {
	calls []recordedStatement
	turns int
	err   error
}

// trainWith runs the handler once. storedRun is the row the run read answers
// with; nil answers no row.
func trainWith(t *testing.T, ctx context.Context, storedRun map[string]any, args map[string]any) trainingAttempt {
	t.Helper()
	var got trainingAttempt
	rows := map[string][]any{}
	if storedRun != nil {
		rows["workRunForOwner"] = []any{storedRun}
	}
	i := New(slog.New(slog.NewTextHandler(io.Discard, nil)))
	i.SetEngine(trainerRecordingEngine{recordingEngine: recordingEngine{calls: &got.calls, respond: rowsFor(rows)}, turns: &got.turns})
	_, got.err = i.handleTrainSpecialist(ctx, args, 0)
	return got
}

func requireSeedPartRefusal(t *testing.T, got trainingAttempt, who string) {
	t.Helper()
	require.Error(t, got.err, "%s ran the Trainer", who)
	require.True(t, strings.HasPrefix(got.err.Error(), memql.CodeCapabilityNotHeld+": "),
		"%s was refused with %q, want the capability refusal", who, got.err)
	require.Contains(t, got.err.Error(), "app:training/seed", who)
	require.Zero(t, got.turns, "%s reached the Trainer", who)
}

func trainingCaller(role auth.Role) context.Context {
	return auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: "train-caller", Role: role})
}

const trainingRunId = "v1:work:run:train-run"

// inTrainingRun is the context a training run's step executes under: the run
// owner's stand-in role (auth.ContextWithPersistedOwner, no captured grant)
// and the run restored from its journal (app/work_execution_context.go).
func inTrainingRun() context.Context {
	owner := auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: "train-owner", Role: auth.RoleWriter, RoleStandIn: true})
	return common.ContextWithRun(owner, common.RunContext{
		RunId: trainingRunId, GoalId: "v1:work:goal:train-goal", OwnerUserId: "train-owner", StepKey: "train", Mode: common.RunModeLive,
	})
}

// approvedTrainingRun is the row integrations/work/training.go writes when a
// person approves training: the template, the trigger and the input it opens
// the run with.
func approvedTrainingRun() map[string]any {
	return map[string]any{
		"id": trainingRunId, "ownerUserId": "train-owner", "status": "running",
		"automationName": "trainSpecialist",
		"triggeredBy":    work.TriggeredByApprovedTraining,
		"input": map[string]any{
			"domainId": "customer-relations", "specialistId": "support-agent", "topic": "Customer relations", "mode": "initial",
		},
	}
}

// templateArgs is what the trainSpecialist template's one step passes the
// builtin for a run's input (dsl/knowledge/automations.memql).
func templateArgs(input map[string]any) map[string]any {
	orDefault := func(key, fallback string) string {
		if s, _ := input[key].(string); strings.TrimSpace(s) != "" {
			return s
		}
		return fallback
	}
	return map[string]any{
		"domainId":     input["domainId"],
		"specialistId": orDefault("specialistId", ""),
		"topic":        orDefault("topic", ""),
		"mode":         orDefault("mode", "initial"),
	}
}

func TestTrainingADomainDirectlyNeedsTheSeedPart(t *testing.T) {
	args := map[string]any{"domainId": "customer-relations", "mode": "refresh"}
	for _, role := range []auth.Role{auth.RoleDeveloper, auth.RoleAdmin, auth.RoleWriter, auth.RoleReader} {
		got := trainWith(t, trainingCaller(role), nil, args)
		requireSeedPartRefusal(t, got, string(role)+" calling directly")
		require.Empty(t, got.calls, "a %s calling directly must be refused before anything is read", role)
	}

	got := trainWith(t, trainingCaller(auth.RoleOwner), nil, args)
	require.NoError(t, got.err, "the owner holds the part")
	require.Equal(t, 1, got.turns)

	// Internal origin is trusted server-side code stamped for one call, which
	// the capability gates do not govern (requires_capability.go).
	got = trainWith(t, auth.ContextWithInternalOrigin(trainingCaller(auth.RoleWriter)), nil, args)
	require.NoError(t, got.err)
	require.Equal(t, 1, got.turns)
}

func TestTheEnginesOwnTrainingRunsNeedNoPart(t *testing.T) {
	t.Run("an approved training request", func(t *testing.T) {
		run := approvedTrainingRun()
		got := trainWith(t, inTrainingRun(), run, templateArgs(run["input"].(map[string]any)))
		require.NoError(t, got.err)
		require.Equal(t, 1, got.turns)
		require.NotEmpty(t, got.calls)
		call, _ := parseComposedCall(got.calls[0].stmt)
		require.Equal(t, "workRunForOwner", call.name, "the decision reads the run's own row first: %s", got.calls[0].stmt)
		require.Contains(t, got.calls[0].stmt, quoteString(trainingRunId))
	})

	t.Run("the refresh cadence", func(t *testing.T) {
		// The run the cadence opens is taken from the recipe that opens it
		// (dsl/knowledge/automations.memql), so a change to its template,
		// trigger or input fails here rather than stopping every refresh.
		var opened map[string]any
		_, err := workflowhost.Run(context.Background(), "knowledgeOpenRefreshWorkflow",
			map[string]any{"domainId": "customer-relations", "name": "Customer relations", "owner": "train-owner"},
			workflowhost.Options{Operations: map[string]workflowhost.Operation{
				"knowledgeDispatchRefresh": func(_ context.Context, a map[string]any) (any, error) {
					opened = a
					return nil, nil
				},
			}})
		require.NoError(t, err)
		require.NotNil(t, opened, "the recipe opened no run")
		input, _ := opened["input"].(map[string]any)
		run := map[string]any{
			"id": trainingRunId, "ownerUserId": opened["owner"], "status": "running",
			"automationName": opened["automation"], "triggeredBy": opened["triggeredBy"], "input": input,
		}
		got := trainWith(t, inTrainingRun(), run, templateArgs(input))
		require.NoError(t, got.err)
		require.Equal(t, 1, got.turns)
	})
}

func TestARunTheEngineDidNotOpenForThisTrainingNeedsThePart(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(run, args map[string]any)
	}{
		{"a person's own goal", func(run, _ map[string]any) { run["triggeredBy"] = "manual" }},
		{"a goal the planner compiled", func(run, _ map[string]any) { run["triggeredBy"] = "compiled" }},
		{"a fork of an approved training run", func(run, _ map[string]any) { run["triggeredBy"] = "fork:" + trainingRunId }},
		{"a replay of one", func(run, _ map[string]any) { run["triggeredBy"] = "replay:" + trainingRunId }},
		{"a branch of one", func(run, _ map[string]any) { run["triggeredBy"] = "branch:train-run" }},
		{"an approved run of another template", func(run, _ map[string]any) { run["automationName"] = "invokeAgent" }},
		// A re-run keeps the run's row and may replace the step's arguments
		// (common.StepOverride.Inputs), so the arguments are held to the
		// input the run was opened with.
		{"a re-run moved to another domain", func(_, args map[string]any) { args["domainId"] = "someone-elses-domain" }},
		{"a re-run turned into a refresh", func(_, args map[string]any) { args["mode"] = "refresh" }},
		{"a re-run for another specialist", func(_, args map[string]any) { args["specialistId"] = "another-agent" }},
		{"a re-run on another topic", func(_, args map[string]any) { args["topic"] = "Something else" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			run := approvedTrainingRun()
			args := templateArgs(run["input"].(map[string]any))
			tc.change(run, args)
			requireSeedPartRefusal(t, trainWith(t, inTrainingRun(), run, args), tc.name)
		})
	}

	t.Run("a run whose row cannot be read", func(t *testing.T) {
		args := templateArgs(approvedTrainingRun()["input"].(map[string]any))
		requireSeedPartRefusal(t, trainWith(t, inTrainingRun(), nil, args), "a run with no readable row")
	})
}
