package identity

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/znasllc-io/memql/component/database/dbtest"
)

// Share the database lane's migration lock before any test runs. The lane runs
// each package's test binary as a separate process against one database, and
// without this the transfer's database tests would race the other packages'
// migration (memql#2551, scripts/cidb).
func TestMain(m *testing.M) {
	if _, err := dbtest.EnsureSchema(context.Background()); err != nil {
		fmt.Fprintf(os.Stderr, "dbtest.EnsureSchema: %v\n", err)
		os.Exit(1)
	}
	os.Exit(m.Run())
}
