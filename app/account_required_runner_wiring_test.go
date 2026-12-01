package app

// account_required_runner_wiring_test.go -- guards the wiring of the required
// accounts runner (component/memql/account_required_runner.go).
//
// A SOURCE-LEVEL GUARD, as account_ownership_runner_wiring_test.go is, for the
// same reason: nothing in the repo calls app.Build(), and standing up a real
// App needs a database. The pass and the runner's loop are tested where they
// live, in component/memql. What only this file can lose is the CONNECTION.
// Delete the construction, or the line that registers it, and every one of
// those suites still passes while no node ever records the day-one list or
// places the people whose role names their account, and nothing says so.

import (
	"os"
	"strings"
	"testing"
)

func TestTheAccountRequiredRunnerIsBuiltAndStartedRightAfterTheAccountOwnershipRunner(t *testing.T) {
	src, err := os.ReadFile("engine.go")
	if err != nil {
		t.Fatalf("read engine.go: %v", err)
	}
	body := string(src)

	const build = "memql.NewAccountRequiredRunner(a.engine, a.BunDB, a.Logger)"
	buildAt := strings.Index(body, build)
	if buildAt < 0 {
		t.Fatal("engineAndBus no longer builds the required accounts runner. Without it nothing records the day-one " +
			"list, and nobody whose role names their account is placed in it. Restore " + build + ".")
	}
	// Built is not started: only a registered dependency is.
	const register = "a.Dependencies = append(a.Dependencies, accountRequired)"
	registerAt := strings.Index(body, register)
	if registerAt < 0 {
		t.Fatalf("the required accounts runner is built but never registered as a dependency, so its loop never runs. Restore %q.", register)
	}
	if buildAt > registerAt {
		t.Error("the runner is registered before it is built")
	}
	// Registered after the engine, so that at the engine's own order it is
	// stopped before it, while the database the pass writes through is still up.
	const engine = "a.Dependencies = append(a.Dependencies, a.engine)"
	engineAt := strings.Index(body, engine)
	if engineAt < 0 {
		t.Fatalf("could not find %q in engine.go; this guard needs updating", engine)
	}
	if registerAt < engineAt {
		t.Error("the required accounts runner must be registered AFTER the engine, so that it is stopped before it")
	}
	// Directly after the account ownership runner: both are the account
	// hierarchy's own background work on every node type, and nothing else is
	// registered between them.
	const ownership = "a.Dependencies = append(a.Dependencies, accountOwnership)"
	ownershipAt := strings.Index(body, ownership)
	if ownershipAt < 0 {
		t.Fatalf("could not find %q in engine.go; this guard needs updating", ownership)
	}
	if registerAt < ownershipAt {
		t.Fatal("the required accounts runner must be registered after the account ownership runner")
	}
	if between := body[ownershipAt+len(ownership) : registerAt]; strings.Contains(between, "a.Dependencies = append(") {
		t.Errorf("another dependency is registered between the account ownership runner and the required accounts runner:\n%s", between)
	}
}
