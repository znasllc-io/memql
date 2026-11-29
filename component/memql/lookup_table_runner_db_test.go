package memql

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/metrics"
)

// A NODE KNOWS WHERE ITS LOOKUPS READ BEFORE IT SERVES. The runner's first
// reading copies the switch and the key states into the engine; on the database
// TestMain migrated no job has run, so the switch is off and no key is ready,
// and every lookup reads its index, as before the table existed. A node with no
// id yet advertises nothing.
func TestTheLookupRunnerCopiesTheSwitchIntoTheEngine(t *testing.T) {
	eng, db, _ := sharedReadMergeEngine(t)
	t.Cleanup(func() { eng.SetLookupTableState(nil) })
	eng.SetLookupTableState(nil)
	r, err := NewLookupTableRunner(eng, func() *bun.DB { return db }, func() string { return "" }, nil)
	require.NoError(t, err)
	require.NoError(t, r.tick(context.Background()))
	state := eng.lookupTable.Load()
	require.NotNil(t, state, "the tick did not copy the switch into the engine")
	require.False(t, state.Reads, "no job ran here, so the switch cannot be on")
	require.False(t, state.AllReady)
}

// A CHECK THAT REPAIRED ANYTHING IS COUNTED. The entries are already right; the
// count is what tells an operator a write reached "MemoryNodes" without the
// triggers.
func TestTheLookupRunnerCountsWhatACheckRepaired(t *testing.T) {
	r := &LookupTableRunner{logger: slog.New(slog.NewTextHandler(io.Discard, nil))}
	missing, extra := metrics.LookupTableRepairsValue(metrics.LookupTableMissing), metrics.LookupTableRepairsValue(metrics.LookupTableExtra)
	r.report(memorynodes.LookupTableStep{Did: "window", Concept: "v1:calls:room", Missing: 2, Extra: 1})
	require.Equal(t, missing+2, metrics.LookupTableRepairsValue(metrics.LookupTableMissing))
	require.Equal(t, extra+1, metrics.LookupTableRepairsValue(metrics.LookupTableExtra))
	r.report(memorynodes.LookupTableStep{Did: "ready", Concept: "v1:calls:room"})
	require.Equal(t, missing+2, metrics.LookupTableRepairsValue(metrics.LookupTableMissing), "a clean step counts nothing")
}
