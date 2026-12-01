package worktrace

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/znasllc-io/memql/component/database/dbtest"
)

// TestMain is what lets this package join the "db-tests" lane (memql#2551):
// trace_db_test.go (client approval, Task B2) decides who may read a run's
// trace through the engine's row gate over a real database.
//
// The lane runs per-package test binaries as PARALLEL PROCESSES against ONE
// shared database, so without this the suites race each other's migration and
// fail intermittently with `relation "MemoryNodes" does not exist`. When no
// database is reachable EnsureSchema is a no-op and the tests self-skip; the
// lane sets MEMQL_REQUIRE_DB=1, so a skip there is a failure.
func TestMain(m *testing.M) {
	if _, err := dbtest.EnsureSchema(context.Background()); err != nil {
		fmt.Fprintf(os.Stderr, "dbtest.EnsureSchema: %v\n", err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}
