package node

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"

	"github.com/znasllc-io/memql/component/database/dbtest"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	memqlengine "github.com/znasllc-io/memql/component/memql"
)

// The statements in stopped_node_purge.go, against real Postgres. Everything
// here is about WHICH nodes go and what goes with them, which is the half a
// fake purger cannot answer: the latest-observed-version rule over
// "MemoryNodes" and memory_liveness together, the age rule, the two guards that
// leave a node to the other purges first, the batch bound, and the per-node
// lock a writer can hold.

// stoppedNodeFixture seeds v1:cluster:node rows (versions and current
// observations) and readiness rows under a unique prefix, so parallel lanes on
// one shared database never see each other's.
//
// The purge is scoped by concept, not by prefix, so a run also removes any
// other suite's node that is stopped and older than the cutoff. That is
// correct, and it is why every assertion below is about the rows THIS fixture
// wrote; a returned count is a floor on a database anyone else is using.
type stoppedNodeFixture struct {
	db     *bun.DB
	prefix string
	ctx    context.Context
	now    time.Time
}

func newStoppedNodeFixture(t *testing.T) *stoppedNodeFixture {
	t.Helper()
	ctx := context.Background()
	db := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dbtest.DSN()))), pgdialect.New())
	t.Cleanup(func() { _ = db.Close() })
	if err := db.PingContext(ctx); err != nil {
		dbtest.Unreachable(t, "stopped node purge", dbtest.DSN(), err)
		return nil
	}
	f := &stoppedNodeFixture{
		db:     db,
		prefix: fmt.Sprintf("retention-%d", time.Now().UnixNano()),
		ctx:    ctx,
		// Whole seconds: "createdAt" is a timestamptz, and a version written at
		// a figure the column rounds would come back unequal to the one asked for.
		now: time.Now().UTC().Truncate(time.Second),
	}
	t.Cleanup(func() {
		_, _ = db.NewDelete().Model((*memorynodes.MemoryNode)(nil)).
			Where("id LIKE ?", "%"+f.prefix+"%").Exec(ctx)
		_, _ = db.ExecContext(ctx, `DELETE FROM memory_liveness WHERE id LIKE ?`, "%"+f.prefix+"%")
	})
	return f
}

// bare is the node's MEMQL_NODE_ID, which is what a readiness row's nodeId
// carries; id is its v1:cluster:node row id.
func (f *stoppedNodeFixture) bare(name string) string { return f.prefix + "-" + name }
func (f *stoppedNodeFixture) id(name string) string {
	return memorynodes.ConceptClusterNode + ":" + f.bare(name)
}

func (f *stoppedNodeFixture) payload(t *testing.T, health string, at time.Time) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"nodeType": "agent", "address": "agent:50051", "deploymentId": "deploy-" + f.prefix,
		"health": health, "lastSeen": at.Format(time.RFC3339),
	})
	require.NoError(t, err)
	return raw
}

// version writes one version of a node's row in "MemoryNodes", `ago` before the
// fixture's now: what a registration, a business change, or (with liveness
// storage off) every health write is.
func (f *stoppedNodeFixture) version(t *testing.T, name, health string, ago time.Duration) {
	t.Helper()
	at := f.now.Add(-ago)
	row := memorynodes.MemoryNode{
		ID: f.id(name), CreatedAt: at, CreatedBy: "system:test",
		Concept: memorynodes.ConceptClusterNode, Type: memorynodes.NodeTypeObject,
		Schema: json.RawMessage(`{}`), Payload: f.payload(t, health, at),
		Metadata: json.RawMessage(`{}`), Provenance: json.RawMessage(`{}`),
	}
	_, err := f.db.NewInsert().Model(&row).Exec(f.ctx)
	require.NoError(t, err)
}

// observation writes the node's one current observation in memory_liveness:
// what a heartbeat, a retirement or a node's own terminal write is once
// liveness storage is on (only health, lastSeen and mesh changed). Written
// directly, as the liveness trigger would, so the test does not depend on the
// cluster-wide storage switch.
func (f *stoppedNodeFixture) observation(t *testing.T, name, health string, ago time.Duration) {
	t.Helper()
	at := f.now.Add(-ago)
	_, err := f.db.ExecContext(f.ctx,
		`INSERT INTO memory_liveness (id, "createdAt", "createdBy", concept, type, schema, payload, metadata, provenance)
		 VALUES (?, ?, 'system:test', ?, 'object', '{}', ?, '{}', '{}')
		 ON CONFLICT (id) DO UPDATE SET "createdAt" = excluded."createdAt", payload = excluded.payload`,
		f.id(name), at, memorynodes.ConceptClusterNode, string(f.payload(t, health, at)))
	require.NoError(t, err)
}

// readiness writes one v1:platform:moduleReadiness row reported by the node.
func (f *stoppedNodeFixture) readiness(t *testing.T, name string) {
	t.Helper()
	at := f.now.Add(-8 * 24 * time.Hour)
	payload, err := json.Marshal(map[string]any{
		"module": "ai", "nodeId": f.bare(name), "nodeType": "agent",
		"state": "configured", "core": true, "reportedAt": at.Format(time.RFC3339),
	})
	require.NoError(t, err)
	row := memorynodes.MemoryNode{
		ID: memqlengine.ModuleReadinessConcept + ":ai--" + f.bare(name), CreatedAt: at, CreatedBy: "system:test",
		Concept: memqlengine.ModuleReadinessConcept, Type: memorynodes.NodeTypeObject,
		Schema: json.RawMessage(`{}`), Payload: payload,
		Metadata: json.RawMessage(`{}`), Provenance: json.RawMessage(`{}`),
	}
	_, err = f.db.NewInsert().Model(&row).Exec(f.ctx)
	require.NoError(t, err)
}

// left answers how many versions of the node remain in "MemoryNodes" and
// whether its observation remains in memory_liveness.
func (f *stoppedNodeFixture) left(t *testing.T, name string) (versions, observations int) {
	t.Helper()
	require.NoError(t, f.db.QueryRowContext(f.ctx,
		`SELECT count(*) FROM "MemoryNodes" WHERE concept = ? AND id = ?`,
		memorynodes.ConceptClusterNode, f.id(name)).Scan(&versions))
	require.NoError(t, f.db.QueryRowContext(f.ctx,
		`SELECT count(*) FROM memory_liveness WHERE concept = ? AND id = ?`,
		memorynodes.ConceptClusterNode, f.id(name)).Scan(&observations))
	return versions, observations
}

func (f *stoppedNodeFixture) readinessLeft(t *testing.T, name string) int {
	t.Helper()
	var n int
	require.NoError(t, f.db.QueryRowContext(f.ctx,
		`SELECT count(*) FROM "MemoryNodes" WHERE concept = ? AND payload->>'nodeId' = ?`,
		memqlengine.ModuleReadinessConcept, f.bare(name)).Scan(&n))
	return n
}

// cutoff is the default window before the fixture's now.
func (f *stoppedNodeFixture) cutoff() time.Time { return f.now.Add(-defaultStoppedNodeRetention) }

// purge runs the statement the way a round does, batch after batch until one
// comes back short, and answers how many nodes went in all.
func (f *stoppedNodeFixture) purge(t *testing.T) int64 {
	t.Helper()
	p := sqlStoppedNodePurger{db: f.db}
	var total int64
	for i := 0; i < 1000; i++ {
		res, err := p.purgeStopped(f.ctx, f.cutoff(), stoppedNodePurgeBatch)
		require.NoError(t, err)
		total += res.nodes
		if res.found < stoppedNodePurgeBatch {
			return total
		}
	}
	t.Fatal("a stopped-node purge did not converge in 1000 batches")
	return total
}

// The whole of what goes for a node past the window: its versions AND its
// current observation, in each of the shapes a stopped node can be stored in.
func TestStoppedNodePurgeDeletesANodeStoppedPastTheWindow(t *testing.T) {
	f := newStoppedNodeFixture(t)
	if f == nil {
		return
	}
	day := 24 * time.Hour
	// Liveness storage on: the registration is the one version, and the stop is
	// the current observation, NEWER than it. The version alone reads healthy,
	// which is why the decision is made over both tables.
	f.version(t, "observed", "healthy", 9*day)
	f.observation(t, "observed", "stopped", 8*day)
	// Liveness storage off: the stop is itself the latest version.
	f.version(t, "versioned", "stopped", 8*day)
	// An observation with no version under it. Nothing in the engine writes one,
	// but nothing would ever remove one either: the prune trigger fires only on
	// a delete from "MemoryNodes".
	f.observation(t, "orphan", "stopped", 8*day)

	deleted := f.purge(t)

	require.GreaterOrEqual(t, deleted, int64(3), "the three nodes are counted")
	for _, name := range []string{"observed", "versioned", "orphan"} {
		versions, observations := f.left(t, name)
		require.Zero(t, versions, "%s: every version goes", name)
		require.Zero(t, observations, "%s: the observation goes with the node", name)
	}
}

// Every shape of a node that may still matter, each kept, on every pass.
func TestStoppedNodePurgeKeepsEveryNodeThatMayStillMatter(t *testing.T) {
	f := newStoppedNodeFixture(t)
	if f == nil {
		return
	}
	day := 24 * time.Hour
	// Running: registered long ago, heartbeating now.
	f.version(t, "live", "healthy", 9*day)
	f.observation(t, "live", "healthy", time.Minute)
	// Stopped, but inside the window.
	f.version(t, "recent", "healthy", 3*day)
	f.observation(t, "recent", "stopped", 2*day)
	// Old and never retired. It is the reconciler's and the prune's to record
	// stopped first; deleting on age would delete a node nobody has judged.
	f.version(t, "unretired", "healthy", 30*day)
	// Old and offline: not the terminal word.
	f.version(t, "offline", "healthy", 20*day)
	f.observation(t, "offline", "offline", 10*day)
	// Stopped long ago, then back under the same name. The LATEST version
	// decides; reading any version would delete a node that is serving now.
	f.version(t, "returned", "stopped", 10*day)
	f.observation(t, "returned", "healthy", time.Minute)

	for pass := 0; pass < 3; pass++ {
		f.purge(t)
		for _, name := range []string{"live", "recent", "offline", "returned"} {
			versions, observations := f.left(t, name)
			require.Equal(t, 1, versions, "pass %d: %s keeps its version", pass, name)
			require.Equal(t, 1, observations, "pass %d: %s keeps its observation", pass, name)
		}
		versions, _ := f.left(t, "unretired")
		require.Equal(t, 1, versions, "pass %d: a node never recorded stopped is kept however old", pass)
	}
}

// readiness_row_purge.go's sweep finds a stopped node's readiness rows THROUGH
// the node's stopped row, and deliberately leaves alone a node that has no row.
// So the node may only go once its readiness rows have: the other order would
// strand them where no sweep looks again.
func TestStoppedNodePurgeWaitsForTheReadinessSweep(t *testing.T) {
	f := newStoppedNodeFixture(t)
	if f == nil {
		return
	}
	day := 24 * time.Hour
	f.version(t, "reported", "healthy", 9*day)
	f.observation(t, "reported", "stopped", 8*day)
	f.readiness(t, "reported")

	f.purge(t)
	versions, observations := f.left(t, "reported")
	require.Equal(t, 1, versions, "a node whose readiness rows still stand is kept")
	require.Equal(t, 1, observations)
	require.Equal(t, 1, f.readinessLeft(t, "reported"))

	// The readiness sweep collects the rows, because the node's latest says
	// stopped -- and only because its row is still there to say so.
	_, err := sqlReadinessRowPurger{db: f.db}.purgeForStoppedNodes(f.ctx)
	require.NoError(t, err)
	require.Zero(t, f.readinessLeft(t, "reported"))

	f.purge(t)
	versions, observations = f.left(t, "reported")
	require.Zero(t, versions, "with its readiness rows gone, the node goes")
	require.Zero(t, observations)
}

// A node's superseded versions are the status-history purge's to remove, an
// hour after they were superseded. Leaving them to it is what holds a batch
// to one version per node, so a node that still has history waits for it.
func TestStoppedNodePurgeLeavesSupersededVersionsToTheHistoryPurge(t *testing.T) {
	f := newStoppedNodeFixture(t)
	if f == nil {
		return
	}
	day := 24 * time.Hour
	f.version(t, "history", "healthy", 10*day)
	f.version(t, "history", "stopped", 9*day)

	f.purge(t)
	versions, _ := f.left(t, "history")
	require.Equal(t, 2, versions, "a node with superseded versions is left to the history purge")

	history := sqlStatusHistoryPurger{db: f.db}
	for {
		n, err := history.purgeSuperseded(f.ctx, memorynodes.ConceptClusterNode, f.now.Add(-statusHistoryGrace), statusHistoryBatch)
		require.NoError(t, err)
		if n < statusHistoryBatch {
			break
		}
	}
	versions, _ = f.left(t, "history")
	require.Equal(t, 1, versions, "the history purge keeps the latest version")

	f.purge(t)
	versions, _ = f.left(t, "history")
	require.Zero(t, versions, "with one version left, the node goes")
}

// The LIMIT is what keeps one statement inside the serving timeout on a
// registry with a backlog, so it is tested as a bound and not only as a
// convention: a batch deletes at most `limit` nodes, and so at most `limit`
// versions and `limit` observations.
func TestStoppedNodePurgeNeverDeletesMoreThanTheBatch(t *testing.T) {
	f := newStoppedNodeFixture(t)
	if f == nil {
		return
	}
	day := 24 * time.Hour
	names := []string{"b0", "b1", "b2", "b3", "b4"}
	for _, name := range names {
		f.version(t, name, "healthy", 9*day)
		f.observation(t, name, "stopped", 8*day)
	}
	gone := func() int {
		n := 0
		for _, name := range names {
			if versions, observations := f.left(t, name); versions == 0 && observations == 0 {
				n++
			}
		}
		return n
	}

	p := sqlStoppedNodePurger{db: f.db}
	res, err := p.purgeStopped(f.ctx, f.cutoff(), 2)
	require.NoError(t, err)
	require.Equal(t, 2, res.found, "five nodes are eligible and the batch is two")
	require.LessOrEqual(t, res.nodes, int64(2))
	require.LessOrEqual(t, res.versions, int64(2))
	require.LessOrEqual(t, res.observations, int64(2))
	require.LessOrEqual(t, gone(), 2, "at most two of the five went")

	// Drained batch by batch, it converges and stops; a further pass with
	// nothing left to remove is not an error.
	for i := 0; i < 100 && gone() < len(names); i++ {
		_, err := p.purgeStopped(f.ctx, f.cutoff(), 2)
		require.NoError(t, err)
	}
	require.Equal(t, len(names), gone())
	_, err = p.purgeStopped(f.ctx, f.cutoff(), 2)
	require.NoError(t, err)
}

// A writer of a v1:cluster:node row holds the observed-version lock for its
// transaction (the liveness trigger takes it). The purge tries that lock and
// never waits for it: a held node is skipped this batch, the statement returns
// at once, and the node goes on a later batch once it is free.
func TestStoppedNodePurgeSkipsANodeAWriterHoldsWithoutWaiting(t *testing.T) {
	f := newStoppedNodeFixture(t)
	if f == nil {
		return
	}
	day := 24 * time.Hour
	f.version(t, "held", "healthy", 9*day)
	f.observation(t, "held", "stopped", 8*day)

	writer, err := f.db.BeginTx(f.ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = writer.Rollback() })
	_, err = writer.ExecContext(f.ctx, `SELECT pg_advisory_xact_lock(?, hashtext(?))`, observedVersionLockClass, f.id("held"))
	require.NoError(t, err)

	ctx, cancel := context.WithTimeout(f.ctx, stoppedNodeStatementTimeout)
	defer cancel()
	_, err = sqlStoppedNodePurger{db: f.db}.purgeStopped(ctx, f.cutoff(), stoppedNodePurgeBatch)
	require.NoError(t, err, "a held node is skipped, not waited for")
	versions, observations := f.left(t, "held")
	require.Equal(t, 1, versions, "the node a writer holds is kept")
	require.Equal(t, 1, observations)

	require.NoError(t, writer.Rollback())
	f.purge(t)
	versions, observations = f.left(t, "held")
	require.Zero(t, versions, "once the writer is done, the node goes")
	require.Zero(t, observations)
}

// THE HOP. The purge runs on whichever bff replica holds the reconciler lease,
// and its round lives in that process alone. A leader that is replaced partway
// through a round loses that state; the next leader starts its own round from
// nothing, and the work still finishes, because what is eligible is read from
// the database every time and never carried in memory.
func TestAnInterruptedRoundIsFinishedByTheNextLeader(t *testing.T) {
	f := newStoppedNodeFixture(t)
	if f == nil {
		return
	}
	day := 24 * time.Hour
	// More than one batch, so the first leader cannot finish in one statement.
	count := stoppedNodePurgeBatch + 20
	rows := make([]memorynodes.MemoryNode, 0, count)
	for i := 0; i < count; i++ {
		name := fmt.Sprintf("fleet-%03d", i)
		at := f.now.Add(-9 * day)
		rows = append(rows, memorynodes.MemoryNode{
			ID: f.id(name), CreatedAt: at, CreatedBy: "system:test",
			Concept: memorynodes.ConceptClusterNode, Type: memorynodes.NodeTypeObject,
			Schema: json.RawMessage(`{}`), Payload: f.payload(t, "stopped", at),
			Metadata: json.RawMessage(`{}`), Provenance: json.RawMessage(`{}`),
		})
	}
	_, err := f.db.NewInsert().Model(&rows).Exec(f.ctx)
	require.NoError(t, err)
	f.version(t, "serving", "healthy", 9*day)
	f.observation(t, "serving", "healthy", time.Minute)
	remaining := func() int {
		var n int
		require.NoError(t, f.db.QueryRowContext(f.ctx,
			`SELECT count(*) FROM "MemoryNodes" WHERE concept = ? AND id LIKE ?`,
			memorynodes.ConceptClusterNode, memorynodes.ConceptClusterNode+":"+f.prefix+"-fleet-%").Scan(&n))
		return n
	}

	clock := f.now
	leader := func() *TopologyReconciler {
		r := newTestReconciler(&fakeReconcileEngine{}, fakeMesh{}, &clock)
		r.dbGetter = func() *bun.DB { return f.db }
		return r
	}

	first := leader()
	require.True(t, first.sweepStoppedNodes(f.ctx), "the first leader's tick carries a statement")
	require.True(t, first.stoppedRound.active, "a full batch leaves the round open")
	require.Greater(t, remaining(), 0, "one batch cannot take them all")
	require.Less(t, remaining(), count, "the first leader's batch landed")

	// The lease moves. Nothing of the first leader's round comes with it.
	second := leader()
	for i := 0; i < 100 && second.sweepStoppedNodes(f.ctx); i++ {
		clock = clock.Add(defaultReconcileInterval)
	}
	require.Zero(t, remaining(), "the next leader finished the round the first one began")
	versions, observations := f.left(t, "serving")
	require.Equal(t, 1, versions, "a serving node survives both leaders")
	require.Equal(t, 1, observations)
}
