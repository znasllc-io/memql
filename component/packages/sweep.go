package packages

import (
	"context"
	"fmt"
	"os"
	"strings"
	"time"

	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/memql"
)

// sweep.go is the abandoned-run half of epic memql#4900 (task memql#4902).
//
// ===========================================================================
// THE COST THE PIPELINE ALREADY NAMED, NOW PAID
// ===========================================================================
// pipeline.go states it plainly: the whole run is one call on one node, and a
// node lost mid-deploy strands its row at a non-terminal status. What the run
// left behind depends on the stage it reached (abandonedMessage), but the row
// does not advance again on its own, and the person watching sees a rail that
// says "building" forever.
//
// Two pieces close it. A HEARTBEAT the running pipeline writes on a fixed
// cadence, and a SWEEP that closes a row whose heartbeat stopped. The sweep is
// the one writer allowed to close a stranded row, and it closes it with a
// status of its own.
//
// ===========================================================================
// WHY `abandoned` AND NOT `failed`
// ===========================================================================
// `failed` is a verdict, and this sweep has no evidence for one. It does not
// know whether the build was about to succeed; it knows the heartbeat stopped.
// Writing `failed` would put a claim about somebody's package into an
// append-only record that cannot be corrected -- and it would be the wrong claim
// in the most common case, which is a rolling restart landing on the replica
// that happened to be deploying.
//
// AND NOT "THE NODE WAS LOST", for the same reason. A rolling restart is one way
// a heartbeat stops. A stage stuck past the run's budget is another, and so is a
// node that cannot reach the database for a while, and in both the node is fine.
// This sentence once said a node was lost about a run a dropped websocket had
// cancelled, on a node that went on working (2026-11-02).
//
// So the status says what is known, and the error says the rest: which node
// was running it, and when it was last heard from.

const (
	// HeartbeatIntervalEnv tunes how often a running pipeline says it is
	// alive. Named beside the threshold because the two are a PAIR: the
	// threshold must be a multiple of this, or a healthy run gets swept.
	HeartbeatIntervalEnv = "MEMQL_PACKAGES_HEARTBEAT_SECONDS"
	// AbandonedAfterEnv is how old a heartbeat must be before the sweep
	// closes the row.
	AbandonedAfterEnv = "MEMQL_PACKAGES_ABANDONED_AFTER_SECONDS"
)

const (
	// DefaultHeartbeatSeconds is 15s, the fleet's own heartbeat cadence. A
	// deploy is minutes long, so this costs a handful of writes per run.
	DefaultHeartbeatSeconds = 15
	// DefaultAbandonedAfterSeconds is 90s: SIX heartbeats, not two.
	//
	// The margin is the point. A run that misses one heartbeat is a run whose
	// node had a slow moment -- a GC pause, a database hiccup, a saturated
	// mesh -- and closing it would turn a transient into a permanent record
	// nothing can amend. Six missed heartbeats in a row is a node that is
	// gone. The cost of waiting is ninety seconds of a rail that says
	// "building"; the cost of not waiting is a deploy declared lost while it
	// was still running, which then PUBLISHES -- because the sweep closes the
	// row and the node, still alive, carries on to a publish it can no longer
	// record.
	DefaultAbandonedAfterSeconds = 90
)

// HeartbeatInterval is how often a running pipeline writes heartbeatAt.
func HeartbeatInterval() time.Duration {
	return time.Duration(envInt64(HeartbeatIntervalEnv, DefaultHeartbeatSeconds)) * time.Second
}

// AbandonedAfter is how stale a heartbeat must be for the sweep to act.
//
// CLAMPED to at least three heartbeats. An operator who sets the threshold
// below the cadence has configured a cluster that sweeps its own healthy
// deploys, and the failure is invisible from the value alone: every run would
// simply end `abandoned` a minute in, looking like a broken build surface.
func AbandonedAfter() time.Duration {
	after := time.Duration(envInt64(AbandonedAfterEnv, DefaultAbandonedAfterSeconds)) * time.Second
	if floor := 3 * HeartbeatInterval(); after < floor {
		return floor
	}
	return after
}

// heartbeat keeps a run's heartbeatAt current until ctx is done.
//
// It writes ONCE IMMEDIATELY and then on the cadence, so a run that dies in
// its first seconds is still swept: without the first write, heartbeatAt would
// be whatever openPackageDeployment stamped, which is the same instant the row
// was created, and the sweep would be judging the wrong clock.
//
// A failed write is logged and the loop continues. The alternative -- failing
// the deploy because a bookkeeping write did not land -- would make a database
// hiccup destroy a build that was going fine.
// # It also carries the cancel signal (epic memql#4937, D3)
//
// `onCancelRequested` fires the first time the row's cancelRequested flag is
// seen set. RIDING THE HEARTBEAT rather than polling separately is what lets a
// long SINGLE stage learn about a cancel: the build is one call that can run
// for minutes, so a check that only ran at stage boundaries would leave
// somebody watching a Cancel they had already pressed. One read per beat, on a
// loop that already exists, costs nothing extra.
//
// A FAILED READ IS SILENCE, NOT A CANCEL. "We could not ask" and "nobody asked
// to stop" are different facts, and treating a database hiccup as a stop
// request would kill a build that was going fine -- the same reasoning the
// failed WRITE above already follows.
func (d *Deps) heartbeat(ctx context.Context, deploymentId string, onCancelRequested func()) func() {
	interval := HeartbeatInterval()
	fired := false
	beat := func() {
		if err := d.Store.heartbeatDeployment(ctx, deploymentId, d.now()); err != nil {
			d.log().Debug("packages: the deployment heartbeat could not be written",
				"component", "packages.pipeline", "deployment", deploymentId, "err", err)
		}
		if fired || onCancelRequested == nil {
			return
		}
		asked, err := d.Store.cancelRequestedFor(ctx, deploymentId)
		if err != nil {
			d.log().Debug("packages: could not read the cancel flag",
				"component", "packages.pipeline", "deployment", deploymentId, "err", err)
			return
		}
		if asked {
			fired = true
			onCancelRequested()
		}
	}
	beat()
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-stop:
				return
			case <-ctx.Done():
				return
			case <-ticker.C:
				beat()
			}
		}
	}()
	return func() {
		close(stop)
		<-done
	}
}

// SweepResult is what one pass found.
type SweepResult struct {
	Checked   int `json:"checked"`
	Abandoned int `json:"abandoned"`
}

// SweepAbandoned closes every run whose heartbeat has stopped.
//
// The read is every in-flight run in the cluster, which the composite tier
// admits only to a cluster owner -- so this runs under the maintenance actor
// (component/auth/maintenance_actor.go names it and says why). Under the
// default automation reader the read answers zero rows and no error, and a
// sweep that closes nothing looks exactly like a cluster with nothing
// stranded.
func SweepAbandoned(ctx context.Context, d *Deps) (SweepResult, error) {
	rows, err := d.Store.deploymentsInFlight(ctx)
	if err != nil {
		return SweepResult{}, err
	}
	res := SweepResult{Checked: len(rows)}
	cutoff := d.now().Add(-AbandonedAfter())
	for _, row := range rows {
		id := rowString(row, "id")
		if id == "" {
			continue
		}
		last, ok := lastHeartbeat(row)
		if !ok {
			// A row with no heartbeat AND no start time cannot be judged, so
			// it is left alone. Sweeping on an absent timestamp would close
			// every row written before this field existed the moment this
			// shipped -- including ones a person is looking at.
			continue
		}
		if last.After(cutoff) {
			continue
		}
		// The initial list is only a candidate set. Confirmation may have
		// claimed this row since that read; recheck under its shared gate.
		abandoned := false
		err := d.Store.withDeploymentOpeningGate(ctx, rowString(row, "packageId"), func(ctx context.Context) error {
			latest, err := d.Store.deploymentById(memql.ContextWithFreshRead(ctx), id)
			if err != nil {
				return err
			}
			if latest == nil || !sameShortId(rowString(latest, "packageId"), rowString(row, "packageId")) || IsTerminal(rowString(latest, "status")) || rowString(latest, "status") == StatusAwaitingConfirm {
				return nil
			}
			freshLast, ok := lastHeartbeat(latest)
			if !ok || freshLast.After(cutoff) {
				return nil
			}
			problem := &Problem{Code: CodeDeploymentAbandoned, Message: abandonedMessage(latest, freshLast), Fatal: true}
			if err := d.Store.abandonDeployment(ctx, id, rowString(latest, "status"), problem, d.now()); err != nil {
				return err
			}
			row, last, abandoned = latest, freshLast, true
			return nil
		})
		if err != nil {
			d.log().Warn("packages: could not close an abandoned deployment", "component", "packages.sweep", "deployment", id, "err", err)
			continue
		}
		if !abandoned {
			continue
		}
		d.log().Info("packages: closed a deployment that stopped reporting progress",
			"component", "packages.sweep", "deployment", id,
			"lastHeartbeat", last.UTC().Format(time.RFC3339),
			"node", rowString(row, "nodeId"))
		res.Abandoned++
		if d.Auditor != nil {
			// AUDITED under package_deploy, beside the run's own outcome: the
			// trail's question is "what happened to this deploy", and "the
			// cluster gave up on it" is an answer to that question.
			d.Auditor.Deploy(ctx, DeployAuditEvent{
				PackageId:     rowString(row, "packageId"),
				DeploymentId:  id,
				SourceVersion: rowString(row, "sourceVersion"),
				Status:        StatusAbandoned,
				FailureReason: CodeDeploymentAbandoned,
			})
		}
	}
	return res, nil
}

// lastHeartbeat reads the newest evidence that a run was alive.
//
// heartbeatAt when there is one, and startedAt otherwise -- because a run
// written by an engine older than this field, or one that died before its
// first beat, still has a start time, and "it started nine days ago and never
// finished" is enough to act on.
func lastHeartbeat(row map[string]any) (time.Time, bool) {
	for _, key := range []string{"heartbeatAt", "startedAt", "createdAt"} {
		if v := rowString(row, key); v != "" {
			if t, err := time.Parse(time.RFC3339, v); err == nil {
				return t, true
			}
			if t, err := time.Parse(time.RFC3339Nano, v); err == nil {
				return t, true
			}
		}
	}
	return time.Time{}, false
}

// abandonedMessage is the sentence the OS renders verbatim on the rail.
//
// It says the three things a person needs and nothing it cannot know: that the
// run stopped reporting, what the stage it reached can have changed, and when
// it was last heard from. It does NOT say the deploy failed or that its node was
// lost, because the sweep knows neither.
//
// THE STAGE DECIDES THE MIDDLE CLAUSE. Everything before the roll changes nothing
// a visitor can see, so the strong sentence is true there. A run lost at
// `rolling` may already have moved the DSL pointer, and a package's own DSL
// restarting the bff that runs it is the usual way to lose one there. A run lost
// at `publishing` can stop between two sites. Saying "nothing was published" of
// those would send somebody to the wrong conclusion about what is live.
func abandonedMessage(row map[string]any, last time.Time) string {
	node := rowString(row, "nodeId")
	where := ""
	if node != "" {
		where = fmt.Sprintf(" (%s)", node)
	}
	changed := "nothing was published, and every site is still serving what it was serving"
	switch rowString(row, "status") {
	case StatusRolling:
		changed = "no site was published, but the DSL it carried may already be live"
	case StatusSeedingEmail:
		changed = "no site was published, but the DSL it carried may already be live, and some of its emails may already be in the organization (a seeded email is a draft or a version that waits, and seeding again finishes the rest)"
	case StatusPublishing:
		changed = "the DSL it carried may already be live, and some sites may already be serving the new version"
	}
	return fmt.Sprintf(
		"this deploy stopped reporting progress%s, and this cluster cannot say why; %s. It was last heard from at %s. Retry starts a fresh run from the same source.",
		where, changed, last.UTC().Format(time.RFC3339))
}

// selfNodeId names this replica, for the row and the log line.
func selfNodeId() string {
	if v := strings.TrimSpace(os.Getenv("MEMQL_NODE_ID")); v != "" {
		return v
	}
	if host, err := os.Hostname(); err == nil {
		return strings.TrimSpace(host)
	}
	return ""
}

// handleSweepAbandoned is the automation's entry.
func (i *Integration) handleSweepAbandoned(ctx context.Context, _ map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	deps, err := i.resolve()
	if err != nil {
		return nil, err
	}
	res, serr := SweepAbandoned(ctx, deps)
	if serr != nil {
		return nil, serr
	}
	return resultNode(map[string]any{"checked": res.Checked, "abandoned": res.Abandoned}), nil
}
