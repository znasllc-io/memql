//go:build agent

package pipelinesteps

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	pl "github.com/znasllc-io/memql/component/pipelines"
	worker "github.com/znasllc-io/memql/integrations/agent/worker"
	"github.com/znasllc-io/memql/integrations/workbench"
)

// admission_test.go -- the drive's word that it admits no new work
// (pl.WithAdmission), read at every point where the executor would hand an
// attempt to a machine or create a Job for it. The driver's half, taking such an
// attempt back so the drive that carries the run on sends it again, is
// component/pipelinerun's (TestCleanupFailureTakesBackAFleetStepStillWaitingForAMachine).

// A fleet step's first attempt waits for one of the owner's machines until its
// run's ceiling. Once the drive running it stops admitting work, the wait ends
// at once, nothing ran, and no machine is asked again: the push run of
// 2026-12-08 waited about five hours for a busy Mac after its cleanup went
// unconfirmed, holding a drive that admitted nothing, and the next free moment
// of that Mac would have started the command during the drain.
func TestAFleetWaitForAMachineEndsWhenTheDriveStopsAdmitting(t *testing.T) {
	var calls atomic.Int32
	asked := make(chan struct{}, 8)
	d := &fakeDispatcher{answer: func(context.Context, worker.Request) (worker.Result, error) {
		calls.Add(1)
		asked <- struct{}{}
		return worker.Result{ErrorCode: "pipeline_capacity_busy", ErrorMessage: "another pipeline command holds the machine",
			RefusedBeforeStart: true, WorkerId: "reg-1", MachineName: "Mac mini", NodeId: "agent-b"}, nil
	}}
	f, _, _, _ := newTestFleet(t, d)
	// The next ask would be an hour away: only the drive's word can end the wait.
	f.capacityRetry = time.Hour
	stopped := make(chan struct{})
	ctx, cancel := context.WithCancel(pl.WithAdmission(context.Background(), stopped))
	t.Cleanup(cancel)
	req := fleetReq()
	run := fleetRun(req)
	run.RunDeadline = exNow.Add(2 * time.Hour).Format(time.RFC3339)
	type answer struct {
		res pl.StepResult
		err error
	}
	answered := make(chan answer, 1)
	go func() {
		res, err := f.RunStep(ctx, req, run)
		answered <- answer{res, err}
	}()
	select {
	case <-asked:
	case <-time.After(5 * time.Second):
		t.Fatal("the fleet never asked for a machine")
	}
	close(stopped)
	select {
	case a := <-answered:
		if a.err != nil {
			t.Fatal(a.err)
		}
		wantFailure(t, a.res, pl.OutcomeRefused, pl.CodeAdmissionClosed)
		if a.res.AttemptClass != pl.AttemptNothingRan || a.res.NotRetriedHere || a.res.Where.WorkerID != "" {
			t.Errorf("class %q, not retried here %v, machine %q; want nothing ran, naming no machine",
				a.res.AttemptClass, a.res.NotRetriedHere, a.res.Where.WorkerID)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the fleet kept waiting for a machine after the drive stopped admitting work")
	}
	if n := calls.Load(); n != 1 {
		t.Errorf("the fleet asked for a machine %d times; want once, and never after the drive stopped admitting work", n)
	}
}

// A pool step's first attempt goes on to the cluster when the fleet stays full
// through the installation's preference: a new Job, which a drive that admits
// no new work must not create. The fleet's answer stands for the attempt, and
// it is taken back as one that started nothing.
func TestAPoolStepGoesToNoClusterOnceTheDriveStopsAdmitting(t *testing.T) {
	now := exNow
	stopped := make(chan struct{})
	d := &fakeDispatcher{answer: func(context.Context, worker.Request) (worker.Result, error) {
		// The fleet stays full past the preference's 30 seconds, and the drive
		// stops admitting work while the last ask is answered.
		now = now.Add(31 * time.Second)
		select {
		case <-stopped:
		default:
			close(stopped)
		}
		return worker.Result{ErrorCode: "pipeline_capacity_busy", RefusedBeforeStart: true}, nil
	}}
	f, _, _, _ := newTestFleet(t, d)
	f.now = func() time.Time { return now }
	f.capacityRetry = time.Millisecond
	wb := clusterSucceeds()
	res, err := newTestExecutor(wb, f).Execute(pl.WithAdmission(context.Background(), stopped), placedPoolRequest())
	if err != nil {
		t.Fatal(err)
	}
	if n := len(wb.sent(workbench.PipelineStepAction)); n != 0 {
		t.Fatalf("the pool step went on to the cluster (%d Job(s)) after the drive stopped admitting work", n)
	}
	wantFailure(t, res, pl.OutcomeRefused, pl.CodeAdmissionClosed)
	if res.AttemptClass != pl.AttemptNothingRan {
		t.Errorf("class %q; want nothing ran", res.AttemptClass)
	}
}

// An attempt handed to the executor after the drive stopped admitting work --
// the drive checks before each attempt, and stops in between -- goes nowhere,
// whatever its route. A recovery is not new work: it asks after an attempt a
// previous driver may have started, and is answered as it always was.
func TestNothingIsRoutedOnceTheDriveHasStoppedAdmitting(t *testing.T) {
	stopped := make(chan struct{})
	close(stopped)
	ctx := pl.WithAdmission(context.Background(), stopped)
	for _, c := range []struct {
		name string
		req  pl.StepRequest
	}{
		{"a cluster step", exRequest()},
		{"a fleet step", fleetReq()},
		{"a pool step", placedPoolRequest()},
	} {
		t.Run(c.name, func(t *testing.T) {
			d := &fakeDispatcher{}
			f, _, _, _ := newTestFleet(t, d)
			wb := clusterSucceeds()
			res, err := newTestExecutor(wb, f).Execute(ctx, c.req)
			if err != nil {
				t.Fatal(err)
			}
			wantFailure(t, res, pl.OutcomeRefused, pl.CodeAdmissionClosed)
			if res.AttemptClass != pl.AttemptNothingRan {
				t.Errorf("class %q; want nothing ran", res.AttemptClass)
			}
			d.mu.Lock()
			machines := len(d.reqs)
			d.mu.Unlock()
			if jobs := len(wb.sent(workbench.PipelineStepAction)); machines != 0 || jobs != 0 {
				t.Errorf("asked %d machine(s) and made %d Job(s); want neither", machines, jobs)
			}
		})
	}
	t.Run("a recovery", func(t *testing.T) {
		f, _, _, _ := newTestFleet(t, &fakeDispatcher{})
		req := fleetReq()
		req.RecoverOnly = true
		res, err := newTestExecutor(clusterSucceeds(), f).Execute(ctx, req)
		if err != nil {
			t.Fatal(err)
		}
		wantFailure(t, res, pl.OutcomeFailed, pl.CodeExecutionUncertain)
	})
}
