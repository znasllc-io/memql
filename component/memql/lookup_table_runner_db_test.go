package memql

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"

	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/metrics"
)

// A NODE KNOWS WHERE ITS LOOKUPS READ BEFORE IT SERVES. The runner's first
// reading copies the switch and the key states into the engine before it reports
// started; on the database TestMain migrated no job has run, so the switch is
// off and no key is ready, and every lookup reads its index, as before the table
// existed. A tick then gives the node's word in the handshake.
func TestTheLookupRunnerCopiesTheSwitchIntoTheEngine(t *testing.T) {
	eng, db, _ := sharedReadMergeEngine(t)
	t.Cleanup(func() { eng.SetLookupTableState(nil) })
	eng.SetLookupTableState(nil)
	node := "lookup-runner-" + uniqueSuffix("node")
	t.Cleanup(func() {
		_, _ = db.ExecContext(context.Background(), `DELETE FROM memory_lookup_readers WHERE node_id = ?`, node)
	})
	r, err := NewLookupTableRunner(eng, func() *bun.DB { return db }, func() string { return node }, nil)
	require.NoError(t, err)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var readBeforeStarted bool
	done := make(chan error, 1)
	go func() {
		done <- r.run(ctx, func() {
			readBeforeStarted = eng.lookupTable.Load() != nil
			cancel()
		})
	}()
	require.NoError(t, <-done)
	require.True(t, readBeforeStarted, "the node reported started before it had read the switch")
	state := eng.lookupTable.Load()
	require.False(t, state.Reads, "no job ran here, so the switch cannot be on")
	require.False(t, state.AllReady)

	require.NoError(t, r.tick(context.Background()))
	var advertised int
	require.NoError(t, db.QueryRowContext(context.Background(), `SELECT count(*) FROM memory_lookup_readers WHERE node_id = ?`, node).Scan(&advertised))
	require.Equal(t, 1, advertised, "a tick did not advertise that this node reads the table")
}

// A NODE THAT HAS NEVER READ THE SWITCH TRIES AGAIN AT THE NEXT TICK. Until a
// first reading succeeds its lookups go to the indexes, which the job drops once
// the switch is on, and an index-shaped lookup with no index reads every
// version's payload of its concept. A node that has read the switch once can
// wait out the backoff: what it last read is at worst a few seconds old.
func TestALookupRunnerThatHasNeverReadTheSwitchTriesAgainAtTheNextTick(t *testing.T) {
	unreachable := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithAddr("127.0.0.1:1"), pgdriver.WithDialTimeout(time.Second))), pgdialect.New())
	t.Cleanup(func() { _ = unreachable.Close() })
	e := &MemQLEngine{}
	r, err := NewLookupTableRunner(e, func() *bun.DB { return unreachable }, func() string { return "" }, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.NoError(t, err)
	now := time.Now()
	require.True(t, r.pass(context.Background(), now, r.readState).IsZero(),
		"a node that has never read the switch waited out the backoff after a failed reading")
	e.SetLookupTableState(&memorynodes.LookupTableState{})
	t.Cleanup(func() { e.SetLookupTableState(nil) })
	require.Equal(t, now.Add(lookupTableBackoff), r.pass(context.Background(), now, r.readState),
		"a node that has read the switch once retried at once after a failed reading")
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
