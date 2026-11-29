package procedure

import (
	"testing"
)

// The owner sweeps (learn, reuse, ladder) run as the cluster's maintenance
// principal and read each owner's rows under that owner's borrowed actor. A
// role-test persona cannot be borrowed: nothing may act as one without its
// live, bounded test session (auth.ValidateRoleTestContext). The ladder sweep
// asked anyway and failed every pass, "test personas require a bounded
// role-test authority" (3 WARNs in the 2026-11-29 window). A persona's
// procedures move only inside its own test, so the sweeps leave it out.
func TestOwnerSweepsLeaveOutTestPersonas(t *testing.T) {
	eng := newFakeEngine()
	eng.reply("usersForSeedSweep",
		map[string]any{"id": testOwner},
		map[string]any{"id": "v1:identity:user:role-test-a90c5338-08c3-45d0-89b8-5fd779cd706a"},
		map[string]any{"id": "role-test-bare-id"},
		map[string]any{"id": "v1:identity:user:bob"},
	)
	owners, err := newTestIntegration(eng).ownerIds(maintenanceCtx("procedureLadderSweep"))
	if err != nil {
		t.Fatal(err)
	}
	if len(owners) != 2 || owners[0] != testOwner || owners[1] != "v1:identity:user:bob" {
		t.Fatalf("owners = %v, want only the two people", owners)
	}
}
