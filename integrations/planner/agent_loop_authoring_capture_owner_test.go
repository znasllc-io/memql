package planner

import (
	"testing"

	"github.com/znasllc-io/memql/component/events"
)

// A succeeded run with no owner is the deployment's own -- a maintenance
// sweep, a scheduled job -- and capture never transcribes one
// (runCaptureTranscript says why). It used to be claimed and logged first, then
// refused: two INFO lines per system run, 250 of each in the 2026-11-29
// window. It is now passed over before the claim, at DEBUG.
func TestHandleRunUpdated_PassesOverAnOwnerlessRunBeforeClaimingIt(t *testing.T) {
	t.Setenv("MEMQL_AUTHORING_CAPTURE_ENABLED", "1")
	fe, d := newRunCaptureFixture(t, nil)
	d.HandleRunUpdated(events.Event{Payload: map[string]any{
		"id":      "run-system",
		"payload": map[string]any{"status": "succeeded", "ownerUserId": "", "automationName": "sweepWaitingWorkRuns"},
	}})
	d.mu.Lock()
	_, claimed := d.claimed["run-system"]
	d.mu.Unlock()
	if claimed {
		t.Fatal("an ownerless run was claimed for capture")
	}
	if exec, _, _ := fe.snapshot(); len(exec) != 0 {
		t.Fatalf("an ownerless run reached the engine: %v", exec)
	}
}
