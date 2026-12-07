package memql

// work_stored_jobs_retire_test.go -- a stored job is STOPPED from MemQL OS too
// (work_stored_jobs.go).
//
// Turning an automation off is the other half of managing it. An automation
// armed in MemQL OS is MemQL OS work, so a call acting in a deployable does
// not switch it off, for the reason it does not switch one on: the person
// manages their standing work where it runs.
//
// Internal (package memql) for the engine's store seam and the arm test store
// (authoring_arm_propagate_test.go).

import (
	"context"
	"errors"
	"testing"

	"github.com/znasllc-io/memql/component/auth"
)

// bundleReadCounter counts the retiring node's bundle reads, so a test can say
// a refusal came before any of them.
type bundleReadCounter struct {
	*armTestStore
	reads int
}

func (s *bundleReadCounter) LoadBundle(ctx context.Context, id string) (AuthoringBundleRow, error) {
	s.reads++
	return s.armTestStore.LoadBundle(ctx, id)
}

func TestRetiringAnAutomationForACallActingInADeployableIsRefusedBeforeAnythingIsRead(t *testing.T) {
	for _, destination := range deployableDestinations {
		t.Run(destination, func(t *testing.T) {
			store := &bundleReadCounter{armTestStore: newArmTestStore()}
			bundleId := store.addBundle("v1:authoring:bundle:standing", 1, "", BundleDryRunPassed,
				[2]string{"logic", "standingLogic"})
			registry := NewAuthoredRuntimeRegistry()
			deps := AuthoredRuntimeDeps{Registry: registry}
			eng := &MemQLEngine{}
			inMemQLOS := auth.ContextWithUserActor(context.Background(), armTestOwner)
			if _, err := eng.activateApprovedBundleWithStore(inMemQLOS, store, armTestOwner, bundleId, deps); err != nil {
				t.Fatalf("arming in MemQL OS: %v", err)
			}
			store.reads = 0

			err := eng.retireActiveBundleWithStore(inDeployable(armTestOwner, destination), store, armTestOwner, bundleId, deps)
			if !errors.Is(err, ErrStoredJobInMemQLOS) {
				t.Fatalf("err = %v, want the refusal that says where a stored job is managed", err)
			}
			if store.reads != 0 {
				t.Errorf("the store was read %d time(s) for a call that stops nothing", store.reads)
			}
			if got := store.bundleStatus(bundleId); got != BundleActive {
				t.Errorf("a refused retire left the bundle %q, want active", got)
			}
			if _, ok := registry.Resolve(armTestOwner, "logic", "standingLogic"); !ok {
				t.Error("a refused retire took the logic out of the runtime")
			}

			// The same person in MemQL OS turns it off, as before.
			if err := eng.retireActiveBundleWithStore(inMemQLOS, store, armTestOwner, bundleId, deps); err != nil {
				t.Fatalf("retiring in MemQL OS: %v", err)
			}
			if got := store.bundleStatus(bundleId); got != BundleRetired {
				t.Errorf("after the owner's retire in MemQL OS the bundle reads %q, want retired", got)
			}
		})
	}
}
