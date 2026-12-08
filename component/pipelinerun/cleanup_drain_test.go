package pipelinerun

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/znasllc-io/memql/component/events"
	"github.com/znasllc-io/memql/component/pipelines"
)

const cleanupDrainManifest = `formatVersion: 1
name: shop
pipeline:
  stages:
    - name: checks
      steps:
        - name: cluster
          image: ghcr.io/acme/toolchain@sha256:abc
          run: make check
        - name: fleet
          placement: fleet
          execution: native
          platform: darwin/arm64
          run: make check
    - name: finish
      needs: [checks]
      steps:
        - name: verify
          image: ghcr.io/acme/toolchain@sha256:abc
          run: make verify
`

// A slow foreground deletion must not abandon a concurrent Fleet result.
// The next replica sees the receipt, never a command it cannot safely replay.
func TestCleanupFailureDrainsFleetReceiptBeforeRecovery(t *testing.T) {
	for _, cancelRun := range []bool{false, true} {
		t.Run(map[bool]string{false: "recover", true: "cancel"}[cancelRun], func(t *testing.T) {
			dh := newDriveHarness(t, cleanupDrainManifest)
			dh.p.Compute = pipelines.ComputeClusterAndFleet
			dh.store.addPipeline(dh.p)
			dh.exec.ackErrors = map[string]error{"checks.cluster": errors.New("foreground deletion still pending")}
			clusterRelease, fleetRelease := make(chan struct{}), make(chan struct{})
			t.Cleanup(func() {
				select {
				case <-fleetRelease:
				default:
					close(fleetRelease)
				}
			})
			dh.exec.answer = func(ctx context.Context, req pipelines.StepRequest) (pipelines.StepResult, error) {
				var release <-chan struct{}
				switch req.StepKey {
				case "checks.cluster":
					release = clusterRelease
				case "checks.fleet":
					if !req.Step.RequiresFleet() {
						t.Error("fixture did not execute on Fleet")
					}
					release = fleetRelease
				default:
					return passed(req), nil
				}
				select {
				case <-release:
					return passed(req), nil
				case <-ctx.Done():
					return pipelines.StepResult{}, ctx.Err()
				}
			}
			run := dh.openRun(t, prOpening())
			dh.integ.HandleRunEvent(graphEvent(events.TopicGraphNodeCreated, run))
			dh.awaitEntered(t, "checks.cluster", "checks.fleet")
			lease := dh.integ.driving(run.ID)
			close(clusterRelease)
			deadline := time.Now().Add(5 * time.Second)
			for len(dh.exec.acknowledged()) == 0 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if len(dh.exec.acknowledged()) == 0 {
				t.Fatal("cleanup was never attempted")
			}
			// Let the cleanup failure return while the other command is held.
			ctx, done := context.WithTimeout(context.Background(), 50*time.Millisecond)
			err := dh.integ.waitForDrives(ctx)
			done()
			if err == nil || lease.isLost() {
				t.Fatal("cleanup failure abandoned the running Fleet command")
			}
			if cancelRun {
				if err := dh.integ.RequestCancel(context.Background(), run.ID, ownerID); err != nil {
					t.Fatal(err)
				}
				waitDrives(t, dh.integ)
				got, _ := dh.store.run(run.ID)
				if got.Conclusion != ConclusionCancelled || len(dh.exec.cancelled()) != 1 {
					t.Fatalf("draining run ignored cancellation: %+v", got)
				}
				return
			}
			close(fleetRelease)
			waitDrives(t, dh.integ)
			if got := dh.work.stepRow("checks.fleet"); got["status"] != WorkStepDone {
				t.Fatalf("Fleet receipt lost: %+v", got)
			}
			got, _ := dh.store.run(run.ID)
			if got.Status == StatusCompleted || slices.Contains(dh.exec.sentKeys(), "finish.verify") {
				t.Fatal("cleanup did not block completion and dependent work")
			}
			dh.exec.mu.Lock()
			dh.exec.ackErrors = nil
			dh.exec.mu.Unlock()
			peer := dh.peer("agent-b")
			peer.Configure(func(d *Deps) { d.Now = func() time.Time { return testNow.Add(leaseStaleAfter + time.Second) } })
			if err := peer.RecoverRuns(context.Background()); err != nil {
				t.Fatal(err)
			}
			waitDrives(t, peer)
			got, _ = dh.store.run(run.ID)
			if got.Conclusion != ConclusionSuccess || got.DriverNodeID != "agent-b" {
				t.Fatalf("recovery failed: %+v", got)
			}
			keys := dh.exec.sentKeys()
			slices.Sort(keys)
			if !slices.Equal(keys, []string{"checks.cluster", "checks.fleet", "finish.verify"}) {
				t.Fatalf("recovery repeated work: %v", keys)
			}
		})
	}
}

func TestCleanupFailureDoesNotAdmitQueuedCommands(t *testing.T) {
	var manifest strings.Builder
	manifest.WriteString("formatVersion: 1\nname: shop\npipeline:\n  image: ghcr.io/acme/toolchain@sha256:abc\n  stages:\n    - name: checks\n      steps:\n")
	const total = maxConcurrentSteps + 5
	var activeKeys []string
	for i := range total {
		fmt.Fprintf(&manifest, "        - name: check%d\n          run: make check\n", i)
		if i < maxConcurrentSteps {
			activeKeys = append(activeKeys, fmt.Sprintf("checks.check%d", i))
		}
	}
	dh := newDriveHarness(t, manifest.String())
	firstRelease, restRelease := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() {
		select {
		case <-restRelease:
		default:
			close(restRelease)
		}
	})
	dh.exec.ackErrors = map[string]error{"checks.check0": errors.New("deletion remains pending")}
	dh.exec.answer = func(ctx context.Context, req pipelines.StepRequest) (pipelines.StepResult, error) {
		release := restRelease
		if req.StepKey == "checks.check0" {
			release = firstRelease
		}
		select {
		case <-release:
			return passed(req), nil
		case <-ctx.Done():
			return pipelines.StepResult{}, ctx.Err()
		}
	}
	run := dh.openRun(t, prOpening())
	dh.integ.HandleRunEvent(graphEvent(events.TopicGraphNodeCreated, run))
	dh.awaitEntered(t, activeKeys...)
	close(firstRelease)
	deadline := time.Now().Add(5 * time.Second)
	for len(dh.exec.acknowledged()) == 0 && time.Now().Before(deadline) {
		time.Sleep(time.Millisecond)
	}
	if len(dh.exec.acknowledged()) == 0 {
		t.Fatal("cleanup was never attempted")
	}
	close(restRelease)
	waitDrives(t, dh.integ)
	if keys := dh.exec.sentKeys(); len(keys) != maxConcurrentSteps {
		t.Fatalf("queued work started while cleanup was pending: %v", keys)
	}
	for _, key := range activeKeys {
		if row := dh.work.stepRow(key); row["status"] != WorkStepDone {
			t.Fatalf("active result was lost: %s: %+v", key, row)
		}
	}
	dh.exec.mu.Lock()
	dh.exec.ackErrors = nil
	dh.exec.mu.Unlock()
	peer := dh.peer("agent-b")
	peer.Configure(func(d *Deps) { d.Now = func() time.Time { return testNow.Add(leaseStaleAfter + time.Second) } })
	if err := peer.RecoverRuns(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitDrives(t, peer)
	got, _ := dh.store.run(run.ID)
	keys := dh.exec.sentKeys()
	slices.Sort(keys)
	if got.Conclusion != ConclusionSuccess || len(keys) != total || len(slices.Compact(keys)) != total {
		t.Fatalf("recovery lost or repeated commands: %+v; %v", got, keys)
	}
}

// admissionClosedResult is the executor's answer for an attempt it handed to no
// machine and no Job because the drive running it stopped admitting new work
// (integrations/pipelinesteps: admissionClosed): refused, nothing ran, naming no
// machine.
func admissionClosedResult() pipelines.StepResult {
	return pipelines.StepResult{Status: pipelines.OutcomeRefused, ExitCode: -1,
		Failure: &pipelines.Failure{Code: pipelines.CodeAdmissionClosed,
			Message: "The drive running the run stopped admitting new work while the step waited for a machine. Nothing was handed to any machine."},
		AttemptClass: pipelines.AttemptNothingRan, Where: pipelines.Where{Surface: pipelines.PlacementFleet}}
}

// awaitDrivesWithin is waitForDrives bounded by within: false when a drive is
// still going when it runs out.
func awaitDrivesWithin(integ *Integration, within time.Duration) bool {
	ctx, cancel := context.WithTimeout(context.Background(), within)
	defer cancel()
	return integ.waitForDrives(ctx) == nil
}

// A fleet step whose first attempt is still waiting for one of the owner's
// machines has handed nothing to any machine, so a cleanup that goes unconfirmed
// must not keep the drive waiting for it. The push run of 2026-12-08 waited five
// and a half hours that way for a busy Mac (cockpit.computeruse): its drive
// admitted nothing, kept renewing its lease, so recovery could not take the run
// over, never asked about the cleanup again, and held main's push lane; had the
// machine freed, the wait would have started the command during the drain.
//
// The drive stops admitting work, the wait ends at once (the executor answers
// pipeline_admission_closed, nothing ran), and the attempt is TAKEN BACK: no
// record, no receipt, and a row that names attempt 1 with no record of it and a
// nextAttemptAt, which reads as taken back (attemptsOfRow). The replica that
// carries the run on sends attempt 1 again, new -- not as a recovery, which the
// fleet can only answer pipeline_execution_uncertain, failing a step that never
// ran.
func TestCleanupFailureTakesBackAFleetStepStillWaitingForAMachine(t *testing.T) {
	dh := newDriveHarness(t, cleanupDrainManifest)
	dh.p.Compute = pipelines.ComputeClusterAndFleet
	dh.store.addPipeline(dh.p)
	dh.exec.ackErrors = map[string]error{"checks.cluster": errors.New("foreground deletion still pending")}
	clusterRelease, testOver := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(testOver) })
	var machineFree atomic.Bool
	dh.exec.answer = func(ctx context.Context, req pipelines.StepRequest) (pipelines.StepResult, error) {
		switch req.StepKey {
		case "checks.cluster":
			select {
			case <-clusterRelease:
				return passed(req), nil
			case <-ctx.Done():
				return pipelines.StepResult{}, ctx.Err()
			}
		case "checks.fleet":
			if machineFree.Load() {
				return onMachine(passed(req), "mac-mini"), nil
			}
			// The fleet's capacity wait (Fleet.dispatchWhenCapacityAvailable): the
			// one machine that can take the step stays busy, so nothing is
			// dispatched, until the run's ceiling or until the drive stops
			// admitting work.
			select {
			case <-pipelines.AdmissionStopped(ctx):
				return admissionClosedResult(), nil
			case <-ctx.Done():
				return pipelines.StepResult{}, ctx.Err()
			case <-testOver:
				return pipelines.StepResult{}, errors.New("the test ended with the step still waiting for a machine")
			}
		}
		return passed(req), nil
	}
	run := dh.openRun(t, prOpening())
	dh.integ.HandleRunEvent(graphEvent(events.TopicGraphNodeCreated, run))
	dh.awaitEntered(t, "checks.cluster", "checks.fleet")
	close(clusterRelease)

	// The cluster step's cleanup goes unconfirmed, and nothing else has started
	// anything: the drive ends now, for recovery -- not when a machine frees, and
	// not at the run's ceiling.
	if !awaitDrivesWithin(dh.integ, 5*time.Second) {
		t.Fatal("after a cleanup went unconfirmed, the drive kept waiting for a fleet step that had handed nothing to any machine")
	}
	if got, _ := dh.store.run(run.ID); got.Status == StatusCompleted || slices.Contains(dh.exec.sentKeys(), "finish.verify") {
		t.Fatalf("the unconfirmed cleanup did not hold the run for recovery: %+v, sent %v", got, dh.exec.sentKeys())
	}
	row := dh.work.stepRow("checks.fleet")
	records, next := attemptsFromBinding(argObject(row, "binding"))
	if row["status"] != WorkStepRunning || fmt.Sprint(row["attempt"]) != "1" || len(records) != 0 || next.IsZero() ||
		row["errorCode"] != nil || row["finishedAt"] != nil {
		t.Fatalf("the taken-back step's row = %v; want attempt 1 running with no record, no receipt, and the time it may be sent again", row)
	}
	if at, ok := attemptsOfRow(WorkStep{Key: "checks.fleet", Status: WorkStepRunning, Attempt: 1, Binding: argObject(row, "binding")}); !ok || !at.takenBack || at.ended {
		t.Fatalf("the row reads as %+v (ok %v); want attempt 1 taken back, not ended", at, ok)
	}

	// The replica that carries the run on confirms the cleanup and sends attempt
	// 1 again, new, where the manifest placed it.
	dh.exec.mu.Lock()
	dh.exec.ackErrors = nil
	dh.exec.mu.Unlock()
	machineFree.Store(true)
	peer := dh.peer("agent-b")
	peer.Configure(func(d *Deps) { d.Now = func() time.Time { return testNow.Add(leaseStaleAfter + time.Second) } })
	if err := peer.RecoverRuns(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitDrives(t, peer)
	got, _ := dh.store.run(run.ID)
	if got.Conclusion != ConclusionSuccess || got.DriverNodeID != "agent-b" {
		t.Fatalf("recovery: %+v", got)
	}
	var fleet []pipelines.StepRequest
	for _, req := range dh.exec.sent() {
		if req.StepKey == "checks.fleet" {
			fleet = append(fleet, req)
		}
	}
	if len(fleet) != 2 || fleet[1].RecoverOnly || fleet[1].Attempt != 1 || fleet[1].Placement != nil {
		t.Fatalf("the fleet step was handed over %d time(s); want attempt 1 sent again, new, where its manifest placed it: %+v", len(fleet), fleet)
	}
	row = dh.work.stepRow("checks.fleet")
	records, next = attemptsFromBinding(argObject(row, "binding"))
	if row["status"] != WorkStepDone || len(records) > 1 || !next.IsZero() {
		t.Fatalf("the step's receipt = %v; the attempt taken back leaves no record and no next attempt", row)
	}
}

// A taken-back attempt after the first goes again where its own attempt was
// placed: chooseNext recomputes that place from the records before it, as it
// does for an attempt in flight, so a retry pinned to the machine whose fetch
// failed stays pinned to it, with the same wait.
func TestATakenBackRetryIsSentAgainWhereItWasPlaced(t *testing.T) {
	rh := newRetryHarness(t, cleanupDrainManifest, true)
	rh.exec.ackErrors = map[string]error{"checks.cluster": errors.New("foreground deletion still pending")}
	clusterRelease, testOver := make(chan struct{}), make(chan struct{})
	t.Cleanup(func() { close(testOver) })
	var machineFree atomic.Bool
	rh.exec.answer = func(ctx context.Context, req pipelines.StepRequest) (pipelines.StepResult, error) {
		switch req.StepKey {
		case "checks.cluster":
			select {
			case <-clusterRelease:
				return passed(req), nil
			case <-ctx.Done():
				return pipelines.StepResult{}, ctx.Err()
			}
		case "checks.fleet":
			switch {
			case req.Attempt == 1:
				return onMachine(nothingRanResult(pipelines.CodeCloneFailed, "The machine's git fetch failed before the command ran."), "msi-raider"), nil
			case machineFree.Load():
				return onMachine(passed(req), "msi-raider"), nil
			}
			select {
			case <-pipelines.AdmissionStopped(ctx):
				return admissionClosedResult(), nil
			case <-ctx.Done():
				return pipelines.StepResult{}, ctx.Err()
			case <-testOver:
				return pipelines.StepResult{}, errors.New("the test ended with the step still waiting for a machine")
			}
		}
		return passed(req), nil
	}
	run := rh.openRun(t, prOpening())
	rh.integ.HandleRunEvent(graphEvent(events.TopicGraphNodeCreated, run))
	rh.awaitEntered(t, "checks.cluster", "checks.fleet", "checks.fleet")
	close(clusterRelease)
	if !awaitDrivesWithin(rh.integ, 5*time.Second) {
		t.Fatal("after a cleanup went unconfirmed, the drive kept waiting for a retry that had handed nothing to any machine")
	}
	row := rh.work.stepRow("checks.fleet")
	records, next := attemptsFromBinding(argObject(row, "binding"))
	if row["status"] != WorkStepRunning || fmt.Sprint(row["attempt"]) != "2" || len(records) != 1 || records[0].Code != pipelines.CodeCloneFailed || next.IsZero() {
		t.Fatalf("the taken-back retry's row = %v; want attempt 2 running, attempt 1's record only, and the time it may be sent again", row)
	}

	rh.exec.mu.Lock()
	rh.exec.ackErrors = nil
	rh.exec.mu.Unlock()
	machineFree.Store(true)
	peer := rh.replica("agent-b", func() time.Time { return testNow.Add(leaseStaleAfter + time.Second) }, nil)
	if err := peer.RecoverRuns(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitDrives(t, peer)
	if got, _ := rh.store.run(run.ID); got.Conclusion != ConclusionSuccess {
		t.Fatalf("recovery: %+v", got)
	}
	var fleet []pipelines.StepRequest
	for _, req := range rh.exec.sent() {
		if req.StepKey == "checks.fleet" {
			fleet = append(fleet, req)
		}
	}
	if len(fleet) != 3 || fleet[2].Attempt != 2 || fleet[2].RecoverOnly || !reflect.DeepEqual(fleet[2].Placement, fleet[1].Placement) ||
		!reflect.DeepEqual(fleet[2].Placement, pinnedTo("msi-raider", 120)) {
		t.Fatalf("the fleet step's attempts were %+v; want attempt 2 sent again, new, pinned to msi-raider with its 120 s wait", fleet)
	}
	row = rh.work.stepRow("checks.fleet")
	if records, _ := attemptsFromBinding(argObject(row, "binding")); row["status"] != WorkStepDone || len(records) != 2 {
		t.Fatalf("the step's receipt = %v; want attempts 1 and 2 recorded, and nothing of the attempt taken back", row)
	}
}

const drainRetryManifest = `formatVersion: 1
name: shop
pipeline:
  image: ghcr.io/acme/toolchain@sha256:abc
  stages:
    - name: checks
      steps:
        - name: vet
          run: go vet ./...
        - name: lint
          run: make lint
    - name: finish
      needs: [checks]
      steps:
        - name: verify
          run: make verify
`

// A step waiting out the delay before its next attempt has nothing running: its
// last attempt's resources were confirmed gone before the wait began. So a
// cleanup that goes unconfirmed elsewhere ends the wait at once, not at its end.
// The row already says the attempt ended and when the next is due, for the drive
// that carries the run on.
func TestCleanupFailureEndsAWaitBetweenTwoAttempts(t *testing.T) {
	rh := newRetryHarness(t, drainRetryManifest, false)
	rh.exec.ackErrors = map[string]error{"checks.lint": errors.New("foreground deletion still pending")}
	lintRelease, waiting := make(chan struct{}), make(chan struct{})
	var once sync.Once
	rh.mu.Lock()
	rh.timer = func(time.Duration) <-chan time.Time {
		once.Do(func() { close(waiting) })
		return nil // the delay is still running when the cleanup fails
	}
	rh.mu.Unlock()
	rh.exec.answer = func(ctx context.Context, req pipelines.StepRequest) (pipelines.StepResult, error) {
		switch {
		case req.StepKey == "checks.vet" && req.Attempt == 1:
			return noRouteResult(), nil
		case req.StepKey == "checks.lint":
			select {
			case <-lintRelease:
			case <-ctx.Done():
				return pipelines.StepResult{}, ctx.Err()
			}
		}
		return onTheCluster(passed(req), req), nil
	}
	run := rh.openRun(t, prOpening())
	rh.integ.HandleRunEvent(graphEvent(events.TopicGraphNodeCreated, run))
	select {
	case <-waiting:
	case <-time.After(10 * time.Second):
		t.Fatal("checks.vet never began waiting for its next attempt")
	}
	close(lintRelease)
	if !awaitDrivesWithin(rh.integ, 5*time.Second) {
		t.Fatal("after a cleanup went unconfirmed, the drive kept waiting out another step's delay before its next attempt")
	}
	row := rh.work.stepRow("checks.vet")
	records, next := attemptsFromBinding(argObject(row, "binding"))
	if row["status"] != WorkStepRunning || fmt.Sprint(row["attempt"]) != "1" || len(records) != 1 || next.IsZero() {
		t.Fatalf("the waiting step's row = %v; want attempt 1 ended, its record, and when attempt 2 is due", row)
	}
	if n := len(rh.intentsOf("checks.vet")); n != 1 {
		t.Fatalf("checks.vet has %d intents; attempt 2 must not begin once the drive admits no new work", n)
	}

	rh.exec.mu.Lock()
	rh.exec.ackErrors = nil
	rh.exec.mu.Unlock()
	peer := rh.replica("agent-b", func() time.Time { return testNow.Add(leaseStaleAfter + time.Second) }, nil)
	if err := peer.RecoverRuns(context.Background()); err != nil {
		t.Fatal(err)
	}
	waitDrives(t, peer)
	if got, _ := rh.store.run(run.ID); got.Conclusion != ConclusionSuccess {
		t.Fatalf("recovery: %+v", got)
	}
	keys := rh.exec.sentKeys()
	slices.Sort(keys)
	if !slices.Equal(keys, []string{"checks.lint", "checks.vet", "checks.vet", "finish.verify"}) {
		t.Fatalf("recovery sent %v; want vet's attempt 2 and verify, and nothing run twice", keys)
	}
}
