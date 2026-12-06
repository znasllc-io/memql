//go:build agent

package app

import (
	"testing"

	"github.com/znasllc-io/memql/component/automations"
	workstate "github.com/znasllc-io/memql/component/work"
)

func TestHumanResumeReceiptRequiresTheAuthorizedGeneration(t *testing.T) {
	for _, tc := range []struct {
		name, status, reason, request string
		version, attempt, next        int
		want                          bool
	}{
		{"paused invocation", "waiting", "", "", 1, 1, 0, true},
		{"failed receipt before retry", "failed", "rerun", "request", 1, 1, 2, true},
		{"still unwinding", "running", "rerun", "request", 1, 1, 2, false},
		{"already completed", "done", "rerun", "request", 1, 1, 2, false},
		{"retry already failed", "failed", "rerun", "request", 2, 2, 2, false},
		{"attempt already ran", "failed", "rerun", "request", 1, 2, 2, false},
		{"no version authorization", "failed", "rerun", "request", 1, 1, 0, false},
		{"no request identity", "failed", "rerun", "", 1, 1, 2, false},
		{"another recovery kind", "failed", "replan", "request", 1, 1, 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			j := &automations.RunJournal{FailedStep: "deliver", StepStates: map[string]automations.StepState{"deliver": {Status: tc.status, Version: tc.version, Attempt: tc.attempt}}, Rerun: &automations.RerunSpec{Reason: tc.reason, RequestId: tc.request, StepKey: "deliver", Versions: map[string]int{"deliver": tc.next}}}
			if got := humanResumeReceiptReady(j); got != tc.want {
				t.Fatalf("ready=%v, want %v", got, tc.want)
			}
		})
	}
}

func TestOutcomeRecoveryDispatchRequiresFailedReceiptAndSavedAnswer(t *testing.T) {
	for _, status := range []string{"failed", "running", "done"} {
		for _, answer := range []string{"", "recorded-retry"} {
			j := &automations.RunJournal{FailedStep: "finish", OutcomeRecovery: true, HumanResumeId: answer, StepStates: map[string]automations.StepState{"finish": {Status: status}}}
			if got := humanResumeReceiptReady(j); got != (status == "failed" && answer != "") {
				t.Fatalf("%s answer=%q ready=%v", status, answer, got)
			}
		}
	}
}

func TestGoalPlanCanStartBeforeFirstStepAndResumeOnlyAfterStepSettlement(t *testing.T) {
	plan := workstate.GoalPlan{RunID: "run"}
	j := &automations.RunJournal{HumanResumeId: plan.ApprovalID("digest")}
	if !humanResumeReceiptReady(j) {
		t.Fatal("initial goal review did not start a run with no step receipts")
	}
	j.HasRunningStep = true
	if humanResumeReceiptReady(j) {
		t.Fatal("pre-dispatch approval could overlap a running step")
	}
	plan.StepKey = "edit"
	j.HumanResumeId, j.HasRunningStep = plan.ApprovalID("new-digest"), false
	if humanResumeReceiptReady(j) {
		t.Fatal("in-step review resumed without its waiting step")
	}
	j.FailedStep, j.StepStates = "edit", map[string]automations.StepState{"edit": {Status: "waiting"}}
	if !humanResumeReceiptReady(j) {
		t.Fatal("signed revision did not resume its waiting step")
	}
}
