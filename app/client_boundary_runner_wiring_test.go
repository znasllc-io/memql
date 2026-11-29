package app

// client_boundary_runner_wiring_test.go -- guards the wiring of the client
// boundary runner (component/memql/client_boundary_runner.go).
//
// WHY A SOURCE-LEVEL GUARD, as account_ownership_runner_wiring_test.go: nothing
// in the repo calls app.Build(), and standing up a real App needs a database.
// The runner and the pass are tested where they live, in component/memql.
// What only this file can lose is the CONNECTION. Delete the line that builds
// and registers it, and every one of those suites still passes while no node
// ever runs the one-time pass (the boundary's preconditions never hold) or
// retries a hand-on intent a removal could not finish.

import (
	"os"
	"strings"
	"testing"
)

func TestTheClientBoundaryRunnerIsBuiltAndStartedWithTheEngine(t *testing.T) {
	src, err := os.ReadFile("engine.go")
	if err != nil {
		t.Fatalf("read engine.go: %v", err)
	}
	body := string(src)
	// Built and registered in one line: only a registered dependency is
	// started. The database getter is the app's own, resolved on every tick.
	const register = "a.Dependencies = append(a.Dependencies, memql.NewClientBoundaryRunner(a.engine, a.BunDB, a.Logger))"
	registerAt := strings.Index(body, register)
	if registerAt < 0 {
		t.Fatal("engineAndBus no longer builds and registers the client boundary runner. Without it no node runs the " +
			"client boundary's one-time pass and no open account owner hand-on is retried. Restore " + register + ".")
	}
	// Registered after the engine: at the engine's own order, the one registered
	// later is stopped first, while the database work it does is still possible.
	const engine = "a.Dependencies = append(a.Dependencies, a.engine)"
	engineAt := strings.Index(body, engine)
	if engineAt < 0 {
		t.Fatalf("could not find %q in engine.go; this guard needs updating", engine)
	}
	if registerAt < engineAt {
		t.Error("the client boundary runner must be registered AFTER the engine, so that it is stopped before it")
	}
}
