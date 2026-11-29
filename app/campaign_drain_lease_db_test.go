package app

// campaign_drain_lease_db_test.go -- the campaign drain lease across replicas,
// over one real PostgreSQL. Each replica is wired the way engineAndBus wires
// every node (wireCampaignDrainLease): its own pool and so its own lease
// session, its own cron leader, its own campaigns worker. What only a real
// database shows is the hop: exactly one replica drains, a surviving replica
// takes the drain over when the holder's session ends, and a node with
// campaigns disabled never takes the lease from one that would drain. The
// worker's own half -- a pass without the lease reads and sends nothing -- is
// component/campaigns/drain_lease_test.go.

import (
	"context"
	"database/sql"
	"io"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"

	"github.com/znasllc-io/memql/component/automations"
	"github.com/znasllc-io/memql/component/campaigns"
	"github.com/znasllc-io/memql/component/database/dbtest"
)

// drainProbe is a campaigns engine that answers every read empty and keeps the
// text of each call, so a pass that drained is told from one that did not by
// whether it asked for the send-job queue.
type drainProbe struct {
	mu    sync.Mutex
	calls []string
}

func (p *drainProbe) Execute(_ context.Context, q string) (any, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, q)
	return nil, nil
}

func (p *drainProbe) OrganizationCapable(context.Context, string, string, string) bool { return false }

// drainReplica is one engine pod as far as the campaign drain is concerned.
type drainReplica struct {
	leader *automations.CronLeader
	worker *campaigns.Worker
	probe  *drainProbe
}

// leaseDatabase is the DSN the replicas share, or a skip (a failure under
// MEMQL_REQUIRE_DB=1) when no PostgreSQL answers there.
func leaseDatabase(t *testing.T) string {
	t.Helper()
	dsn := dbtest.DSN()
	db := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dsn))), pgdialect.New())
	defer func() { _ = db.Close() }()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ctx); err != nil {
		dbtest.Unreachable(t, "campaign drain lease across replicas", dsn, err)
	}
	return dsn
}

// startDrainReplica boots one replica's lease and worker. The worker reads
// MEMQL_CAMPAIGNS_* when it is built, as on a node, so a test that sets the
// environment first decides whether this replica's drain runs.
func startDrainReplica(t *testing.T, dsn string) *drainReplica {
	t.Helper()
	db := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dsn))), pgdialect.New())
	t.Cleanup(func() { _ = db.Close() })
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	r := &drainReplica{probe: &drainProbe{}}
	r.worker = campaigns.NewWorker(r.probe, nil, nil, logger)
	r.leader = automations.NewCronLeader(func() *bun.DB { return db }, logger)
	wireCampaignDrainLease(r.worker, r.leader)
	r.leader.Start(context.Background())
	t.Cleanup(func() { r.leader.Stop(context.Background()) })
	select {
	case <-r.leader.Ready():
	case <-time.After(15 * time.Second):
		t.Fatal("the replica's cron leader never became ready")
	}
	return r
}

// drains runs one pass and reports whether it was the drain.
func (r *drainReplica) drains() bool {
	r.probe.mu.Lock()
	r.probe.calls = nil
	r.probe.mu.Unlock()
	r.worker.DrainOnce(context.Background())
	r.probe.mu.Lock()
	defer r.probe.mu.Unlock()
	for _, q := range r.probe.calls {
		if strings.HasPrefix(q, "query drainableSendJobs(") {
			return true
		}
	}
	return false
}

// eventually polls cond until it holds or within has passed. The leaders poll
// every 10 s and a loaded machine can miss one, so a change of holder is waited
// for rather than assumed to have happened.
func eventually(t *testing.T, within time.Duration, failure string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(within)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal(failure)
		}
		time.Sleep(200 * time.Millisecond)
	}
}

// TestOneReplicaDrainsCampaignsAndASurvivorTakesOver: of two replicas, one
// drains and the other reads nothing; when the holder goes away, its session
// ends with it and the surviving replica drains without a restart.
func TestOneReplicaDrainsCampaignsAndASurvivorTakesOver(t *testing.T) {
	dsn := leaseDatabase(t)
	first, second := startDrainReplica(t, dsn), startDrainReplica(t, dsn)

	var holder, survivor *drainReplica
	eventually(t, 30*time.Second, "neither replica took the campaign drain lease", func() bool {
		firstDrains, secondDrains := first.drains(), second.drains()
		if firstDrains && secondDrains {
			t.Fatal("both replicas drained in the same round: the drain's cost would still multiply by the pod count")
		}
		switch {
		case firstDrains:
			holder, survivor = first, second
		case secondDrains:
			holder, survivor = second, first
		}
		return holder != nil
	})
	if survivor.drains() {
		t.Fatal("the replica without the lease drained beside its holder")
	}

	holder.leader.Stop(context.Background())
	if holder.drains() {
		t.Fatal("a replica whose lease session ended kept draining")
	}
	eventually(t, 30*time.Second, "the surviving replica never took the drain over after the holder left", survivor.drains)
}

// TestAReplicaWithCampaignsDisabledNeverTakesTheDrainLease: a node whose
// worker does not run the loop (MEMQL_CAMPAIGNS_ENABLED=false) must not compete.
// It boots first here, so if it competed it would hold the lease and the one
// replica that drains would never get it: campaign sending would stop on every
// node with nothing to say why.
func TestAReplicaWithCampaignsDisabledNeverTakesTheDrainLease(t *testing.T) {
	dsn := leaseDatabase(t)
	t.Setenv("MEMQL_CAMPAIGNS_ENABLED", "false")
	disabled := startDrainReplica(t, dsn)
	if disabled.worker.DrainRunsHere() {
		t.Fatal("fixture: the disabled replica's worker reports that its drain runs")
	}
	t.Setenv("MEMQL_CAMPAIGNS_ENABLED", "true")
	enabled := startDrainReplica(t, dsn)

	eventually(t, 30*time.Second, "the replica that drains never got the lease: the disabled replica is holding it", enabled.drains)
}
