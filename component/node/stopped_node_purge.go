package node

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/uptrace/bun"

	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	memqlengine "github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/component/metrics"
)

// A NODE STOPPED FOR LONGER THAN THE RETENTION WINDOW IS DELETED, SO THE
// REGISTRY HOLDS THE NODES THAT MATTER AND NOT EVERY POD THAT EVER RAN.
//
// # What grew
//
// Every pod registers a v1:cluster:node row under its pod name, and a rollout
// replaces every pod, so every deploy adds a set of ids. Nothing removed one.
// Retiring a node -- TopologyReconciler.retire, the pruneStaleClusterNodes cron,
// the node's own terminal write -- records health = "stopped", which is a new
// version of the row, or where liveness storage is on its current observation in
// memory_liveness, and never a delete. The superseded-version purge
// (status_history_purge.go) never touches an id's latest version, on purpose. So
// a stopped node's last row stayed for good: read-only on 2026-11-29, a cluster
// running 16 engine pods held 2,258 node ids.
//
// The rows are the smaller cost. staleClusterNodes, the read behind every
// topology decision -- the reconciler on its leader every 3 s, the worker dialer
// on every bff every 30 s, the readiness pass, parent discovery -- collapses
// every id to its latest version before its health filter can drop the stopped
// ones, so each call paid for every pod there had ever been: 458 ms on average,
// about 2.65 calls a second across the cluster and some 14% of all engine query
// time, on a two-core database that was saturated. Nothing in that read can skip
// a stopped id cheaply: the stopped word is in the payload, and for a liveness
// concept the newest payload may be an observation, so the id has to be
// collapsed before it can be judged. Bounding the registry bounds the read.
//
// # What is deleted, and what is never touched
//
// A node goes -- every version in "MemoryNodes" and its observation in
// memory_liveness -- when all four hold (stoppedNodeEligibleSQL):
//
//  1. Its LATEST observed version, over both tables (memorynodes.ObservedRowsSQL),
//     records health = "stopped". Not any version: a pod name that came back
//     writes healthy versions after an old stopped one, and reading any version
//     would delete a node that is serving. And over both tables because the stop
//     is usually an observation newer than the registration version under it,
//     which on its own still reads healthy.
//  2. That version is older than the window. The version's own time, written by
//     the server, not a payload field: the rule the declared concept retention
//     (component/retention) holds to as well.
//  3. At most one version of it is left in "MemoryNodes". A node's superseded
//     versions are the status-history purge's, an hour after they were
//     superseded, so a node stopped for days has exactly one, and leaving them to
//     that purge is what holds this batch to one version per node (see "How a
//     batch stays bounded"). A node that still has history waits for it.
//  4. No readiness row it reported is left. readiness_row_purge.go's sweep finds
//     a stopped node's readiness rows THROUGH the node's stopped row and leaves a
//     node with no row alone, so deleting the node first would strand its rows
//     where no sweep looks again. That sweep runs every ten minutes, so in
//     practice this waits for nothing.
//
// A node whose latest version records anything but "stopped" is never touched,
// however old: a node nobody has recorded stopped is the reconciler's and the
// prune's to judge first, and both write "stopped" when they do.
//
// # Who reads a stopped node, and why the window is a week
//
// Every reader of the concept was checked (2026-11-29). No ENGINE reader needs a
// stopped row: staleClusterNodes excludes them (reconciler, worker dialer,
// readiness fold, parent discovery, the prune cron), the reader handshakes count
// only nodes that have not stopped (liveness.go, schema_compactor.go, account
// stamping), and the module inventory counts only live health words
// (module_registry.go). Nothing finds a node by id after it stops except its own
// return: a pod that comes back under the same name re-registers, and a heartbeat
// that finds no row inserts one (NodeStatusWriter.persistHealthTransition).
//
// The readers that do show stopped rows are for PEOPLE: MemQL OS's Cluster > Mesh
// counts the nodes it is not listing, Fleet > Workbenches > Replicas lists stopped
// workbench replicas because a workspace released node_lost lived on one, and
// nodesForDeployment / nodesNotInDeployment (SDK reads; no caller in this
// repository) return a deployment's latest rows, stopped ones included. After this
// purge a pod stopped longer than the window is absent from all three. What it
// leaves behind still answers the question: a released workspace keeps its
// replica's id and the reason, the deployment record keeps the rollout, and the
// pod's own log lines stay in the log store for 30 days by default
// (MEMQL_LOGS_RETENTION_DAYS), archived before they go.
//
// So the window is a person's, and a week is chosen for that: a pod that stopped
// on a Friday night is still on the screens the next working week, and the
// registry holds a week of rollouts rather than the installation's whole life.
// It sits far above every interval the automated paths need -- the readiness
// sweep's ten minutes, the stale prune's thirty, the history grace's hour --
// though the guards above keep the order right whatever it is set to.
// MEMQL_NODE_STOPPED_RETENTION_HOURS sets it (docs/public/operate/env-vars.md).
//
// # Why it deletes directly, why nothing is notified, and why there is no archive
//
// MemQL has no delete mutation (readiness_row_purge.go records the parser fact),
// so this is a statement against the node table, as its two siblings are. No
// graph event is published: a stopped node had already left every live list, and
// a browser holding an open Mesh page drops the row when it next reads, which is
// what the siblings' deletes do too. There is no archive: the row records that a
// pod existed and stopped, which the deployment record and the pod's log lines
// also hold, and keeping it elsewhere would move the growth, not stop it -- the
// ruling status_history_purge.go makes for superseded heartbeats.
//
// # The lock, and what a pod that comes back sees
//
// Every write of a v1:cluster:node row holds the observed-version lock,
// pg_advisory_xact_lock(1296387415, hashtext(id)), for its transaction: the
// liveness trigger takes it before it decides between an observation and a
// version (migration 20261013050000_liveness and its successors), and the
// engine's row-version fence takes the same one (row_version_fence.go). A batch
// TRIES that lock for each node it chose, skips one it cannot have, and re-reads
// the ones it holds in a fresh snapshot before deleting them. So a pod that comes
// back under the same name in that instant either commits first -- the re-read
// finds it healthy and keeps it -- or waits for the delete, and its trigger then
// finds no row and writes the read-merged row whole as a new first version.
// Without the lock, a heartbeat landing between the choice and the delete could
// have its new observation deleted, or written onto a row with no version left.
// The re-check and the deletes are one statement, so with liveness storage off,
// where the trigger takes no lock, a version written meanwhile is simply not in
// the snapshot the delete reads, and survives.
//
// Try, never wait: a writer holds the lock for milliseconds, the node is still
// eligible on the next batch, and a purge that queued behind writers would hold
// the leader's tick for as long as they took.
//
// # How a batch stays bounded
//
// A batch is one transaction of two statements under stoppedNodeStatementTimeout,
// inside the request pool's 8 s statement_timeout (the reconciler's direct handle
// takes the same session parameters). It deletes at most stoppedNodePurgeBatch
// nodes, and rule 3 makes that at most as many versions and as many observations.
// Without rule 3 a node could still carry every heartbeat it ever wrote -- on an
// installation whose history purge is failing, thousands -- and a batch that
// cannot finish inside the deadline rolls back whole and removes nothing on every
// attempt.
//
// Choosing reads the latest version of every node id. That read costs what the
// registry holds, which is what this purge keeps small, so it is paid once per
// batch rather than worked around: the backlog an upgrade finds is the one time
// it is large. On the figures above, 2,258 ids drain in 23 batches.
//
// # One statement per tick, and leader changes
//
// The sweep rides the reconciler leader's tick, and status_history_purge.go
// explains why a tick carries at most ONE purge statement: a tick held for the
// liveness grace or longer lets a node go absent, come back and go absent again
// unseen, and be retired while it serves. So the tick runs this sweep only when
// the status-history sweep issued nothing (TopologyReconciler.tick). That one
// goes first because its timing matters and this one's does not: a superseded
// version removed while its chunk still takes inserts gives its space back, and a
// node stopped for a week can wait a tick. In steady state the history sweep
// rests on all but three or four ticks in ten minutes.
//
// A round begins at most once per stoppedNodePurgeInterval, takes one batch per
// tick while batches come back full, and ends on a short batch, a failed one, or
// a full one that deleted nothing (every node it chose was held or changed), so
// the sweep never spins on busy nodes. The cutoff is fixed for the round.
//
// Run only by the reconciler's leader (one cluster-wide advisory lock), so the
// cluster pays for a round once rather than once per replica. The round lives in
// that process's memory alone, and nothing in it is needed elsewhere: what is
// eligible is read from the database on every batch. When the lease moves, the
// new leader has no round and no interval clock, so its first free tick begins a
// round of its own and finishes whatever the old one left
// (TestAnInterruptedRoundIsFinishedByTheNextLeader). A batch the old leader had
// in flight committed or rolled back with its connection, and two purgers
// overlapping across a lease loss are harmless: a node one of them deleted
// matches nothing, and a node one of them holds is skipped by the other.
//
// Tests: stopped_node_purge_db_test.go (which nodes go, the guards, the batch
// bound, the lock, the leader change) and stopped_node_purge_test.go (the sweep:
// pacing, the tick, failures, the knob).

const (
	// defaultStoppedNodeRetention is how long a stopped node's row is kept. See
	// "Who reads a stopped node, and why the window is a week".
	defaultStoppedNodeRetention = 7 * 24 * time.Hour

	// stoppedNodeRetentionEnv is the operator knob for the window, in whole
	// hours (docs/public/operate/env-vars.md).
	stoppedNodeRetentionEnv = "MEMQL_NODE_STOPPED_RETENTION_HOURS"

	// maxStoppedNodeRetention bounds the knob. A figure past about 292 years
	// overflows a time.Duration into a NEGATIVE window: a cutoff in the future,
	// which would delete every stopped node at once. Clamped rather than refused,
	// because a large figure is an operator saying "keep them", and falling back
	// to the default would do the opposite.
	maxStoppedNodeRetention = 100 * 365 * 24 * time.Hour

	// stoppedNodePurgeInterval is how long the sweep rests between rounds,
	// counted from when the last round began. The window is days long, so an
	// hour's lateness is under one percent of it, and a round costs a read of
	// the registry.
	stoppedNodePurgeInterval = time.Hour

	// stoppedNodePurgeBatch is the most nodes one batch deletes, and with rule 3
	// the most versions and the most observations. A hundred keeps the advisory
	// locks a batch holds well inside the shared lock table, and drains a
	// backlog of thousands in a minute or two of free ticks.
	stoppedNodePurgeBatch = 100

	// stoppedNodeStatementTimeout is the deadline of each batch, and so the most
	// it can hold the leader's tick. Below the reconciler's liveness grace and
	// the server's 8 s statement_timeout, as statusHistoryStatementTimeout is.
	stoppedNodeStatementTimeout = 7 * time.Second

	// observedVersionLockClass is the first key of the observed-version lock
	// every v1:cluster:node writer holds (the liveness trigger's
	// pg_advisory_xact_lock(1296387415, hashtext(NEW.id)), and
	// row_version_fence.go). The same number, or the lock protects nothing.
	observedVersionLockClass = 1296387415
)

// stoppedNodePurgeResult is what one batch did.
type stoppedNodePurgeResult struct {
	// found is how many nodes the batch chose, at most the limit. A batch that
	// found the limit may have left more behind.
	found int
	// nodes is how many it deleted; versions and observations what that took
	// from "MemoryNodes" and memory_liveness.
	nodes        int64
	versions     int64
	observations int64
}

// stoppedNodePurger is the one storage operation this file performs. An
// interface so the sweep is testable without Postgres; what the statements
// delete is covered by stopped_node_purge_db_test.go against a real database.
type stoppedNodePurger interface {
	// purgeStopped deletes up to limit nodes whose latest version records
	// health "stopped" and was written before olderThan, with their versions
	// and their observations.
	purgeStopped(ctx context.Context, olderThan time.Time, limit int) (stoppedNodePurgeResult, error)
}

// sqlStoppedNodePurger is the production purger, over the direct (non-pooled)
// handle the reconciler already holds for its lease.
type sqlStoppedNodePurger struct {
	db *bun.DB
}

// staged-data: MUST-NOT-GATE -- this is the ONLY thing that removes a stopped
// node's row (the DSL has no delete mutation), so a row the gate hides is one
// nothing removes again, and the growth this file exists to stop resumes while
// the counter reports work done. It has worse failures than that one. The
// sub-select takes each node's LATEST version to read its current health:
// gated, latest would mean latest-among-visible, and a hidden newer version
// reading healthy would leave an older stopped one deciding, so a node that is
// serving would be deleted. And the two guards count what is left: a hidden
// version or readiness row reads as none, and the node goes with rows still
// standing that no sweep finds again.
func (p sqlStoppedNodePurger) purgeStopped(ctx context.Context, olderThan time.Time, limit int) (stoppedNodePurgeResult, error) {
	var res stoppedNodePurgeResult
	// The refusals come FIRST, before the nil-db shortcut, so they are refusals
	// on every build rather than only on one with a database. A zero cutoff is a
	// window nobody computed, and a limit that is not positive is not a batch.
	if limit <= 0 {
		return res, fmt.Errorf("stopped node purge: batch limit %d is not positive", limit)
	}
	if olderThan.IsZero() {
		return res, fmt.Errorf("stopped node purge: no cutoff")
	}
	if p.db == nil {
		return res, nil
	}
	err := p.db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		// 1. Choose up to limit eligible nodes and TRY each one's lock. The
		// LIMIT sits inside the sub-select, so no more than limit locks are
		// ever tried.
		eligible, args := stoppedNodeEligibleSQL(olderThan, nil)
		rows, err := tx.QueryContext(ctx,
			`SELECT c.id, pg_try_advisory_xact_lock(`+strconv.Itoa(observedVersionLockClass)+`, hashtext(c.id))
			   FROM (`+eligible+` LIMIT ?) AS c`,
			append(args, limit)...)
		if err != nil {
			return err
		}
		var held []string
		for rows.Next() {
			var id string
			var locked bool
			if err := rows.Scan(&id, &locked); err != nil {
				_ = rows.Close()
				return err
			}
			res.found++
			if locked {
				held = append(held, id)
			}
		}
		if err := rows.Close(); err != nil {
			return err
		}
		if err := rows.Err(); err != nil {
			return err
		}
		if len(held) == 0 {
			return nil
		}
		// 2. Re-read the held nodes in this statement's own snapshot, taken
		// after the locks, and delete exactly those still eligible: their
		// versions and their observations, in the same statement, so the
		// re-check and the deletes read one snapshot. The prune trigger
		// (memory_node_prune_liveness) would remove an observation once its
		// node's last version goes; deleting it here as well also removes one
		// that has no version under it, which that trigger can never see.
		eligible, args = stoppedNodeEligibleSQL(olderThan, held)
		args = append(args, memorynodes.ConceptClusterNode, memorynodes.ConceptClusterNode)
		return tx.QueryRowContext(ctx,
			`WITH doomed AS (`+eligible+`),
			 versions AS (
			   DELETE FROM "MemoryNodes" m USING doomed d
			    WHERE m.concept = ? AND m.id = d.id
			   RETURNING 1),
			 observations AS (
			   DELETE FROM memory_liveness obs USING doomed d
			    WHERE obs.concept = ? AND obs.id = d.id
			   RETURNING 1)
			 SELECT (SELECT count(*) FROM doomed), (SELECT count(*) FROM versions), (SELECT count(*) FROM observations)`,
			args...).Scan(&res.nodes, &res.versions, &res.observations)
	})
	if err != nil {
		return stoppedNodePurgeResult{}, fmt.Errorf("stopped node purge: %w", err)
	}
	return res, nil
}

// staged-data: MUST-NOT-GATE -- the predicate purgeStopped deletes by, and the
// reason is that method's: gated, the latest version, the version count and the
// readiness guard would each be judged on visible rows only, which deletes a
// serving node or strands rows.
//
// stoppedNodeEligibleSQL selects the ids of the nodes that may go, by the four
// rules of "What is deleted". One text for both statements of a batch, the
// choice and the re-check under the locks, so the two cannot disagree. restrict,
// when non-nil, limits it to those ids.
//
// The rules' sub-selects run per candidate: the version count stops at two
// index entries, and the readiness guard is planned as an anti-join over the
// readiness rows, a few per running pod.
func stoppedNodeEligibleSQL(olderThan time.Time, restrict []string) (string, []any) {
	scope := `o.concept = ?`
	args := []any{memorynodes.ConceptClusterNode}
	if restrict != nil {
		scope += ` AND o.id IN (?)`
		args = append(args, bun.In(restrict))
	}
	// clusterNodeIDPrefix composes a readiness row's bare nodeId into the node's
	// row id, the direction readiness_row_purge.go joins in and for its reason.
	query := `SELECT l.id
	  FROM (SELECT DISTINCT ON (o.id) o.id, o."createdAt", o.payload
	          FROM ` + memorynodes.ObservedRowsSQL + ` AS o
	         WHERE ` + scope + `
	         ORDER BY o.id, o."createdAt" DESC) AS l
	 WHERE l.payload->>'health' = 'stopped'
	   AND l."createdAt" < ?
	   AND (SELECT count(*) FROM (SELECT 1 FROM "MemoryNodes" v
	                               WHERE v.concept = ? AND v.id = l.id LIMIT 2) AS two) <= 1
	   AND NOT EXISTS (SELECT 1 FROM "MemoryNodes" r
	                    WHERE r.concept = ? AND (? || (r.payload->>'nodeId')) = l.id)`
	args = append(args, olderThan, memorynodes.ConceptClusterNode,
		memqlengine.ModuleReadinessConcept, clusterNodeIDPrefix)
	return query, args
}

// nodePurger builds the purger from the reconciler's own db handle, or nil when
// there is none (a DB-less binary or a test's no-op loop). The same handle its
// two siblings are built from.
func (r *TopologyReconciler) nodePurger() stoppedNodePurger {
	if r.stoppedPurger != nil {
		return r.stoppedPurger
	}
	if r.dbGetter == nil {
		return nil
	}
	db := r.dbGetter()
	if db == nil {
		return nil
	}
	return sqlStoppedNodePurger{db: db}
}

// stoppedNodeWindow is the retention window. A reconciler built without
// NewTopologyReconciler has none set, and that means the default: a zero
// window would be a cutoff of now, and every stopped node would go at once.
func (r *TopologyReconciler) stoppedNodeWindow() time.Duration {
	if r.stoppedRetention > 0 {
		return r.stoppedRetention
	}
	return defaultStoppedNodeRetention
}

// stoppedNodeRound is one round of the purge, spread over as many free leader
// ticks as it takes, one batch per tick.
type stoppedNodeRound struct {
	active bool
	// startedAt is when the round began, and paces the next one.
	startedAt time.Time
	// olderThan is the cutoff, fixed for the whole round: a node that crosses
	// it while the round runs is simply the next round's.
	olderThan time.Time
	// What the round removed, and how many batches it took.
	nodes, versions, observations int64
	statements                    int
}

// sweepStoppedNodes runs the retention. Called from the leader's tick on a tick
// that carries no status-history statement, it issues at most one batch per
// call and answers whether it issued one. Between rounds it returns at once.
func (r *TopologyReconciler) sweepStoppedNodes(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	now := r.now()
	round := &r.stoppedRound
	if !round.active && !r.lastStoppedNodePurge.IsZero() && now.Sub(r.lastStoppedNodePurge) < stoppedNodePurgeInterval {
		return false
	}
	p := r.nodePurger()
	if p == nil {
		return false
	}
	if !round.active {
		// Stamped when the round begins, as its siblings stamp theirs: a round
		// that fails is retried at the next interval, not on the next tick.
		r.lastStoppedNodePurge = now
		*round = stoppedNodeRound{active: true, startedAt: now, olderThan: now.Add(-r.stoppedNodeWindow())}
	}

	pctx, cancel := context.WithTimeout(ctx, stoppedNodeStatementTimeout)
	defer cancel()
	res, err := p.purgeStopped(pctx, round.olderThan, stoppedNodePurgeBatch)
	round.statements++
	if err != nil {
		r.warn("topology reconciler: stopped node purge failed; retrying next interval", "error", err)
		r.finishStoppedNodeRound()
		return true
	}
	// Counted per batch, as each commits: a batch that landed is gone from the
	// table whether or not the next one fails.
	metrics.ClusterNodesPurged(res.nodes)
	round.nodes += res.nodes
	round.versions += res.versions
	round.observations += res.observations
	// More may be left only after a full batch. A full batch that deleted
	// nothing -- every node it chose was held by a writer or changed under it --
	// ends the round too, so the sweep never spins on the same busy nodes.
	if res.found < stoppedNodePurgeBatch || res.nodes == 0 {
		r.finishStoppedNodeRound()
	}
	return true
}

// finishStoppedNodeRound ends the round and, when it removed anything, says so
// once.
func (r *TopologyReconciler) finishStoppedNodeRound() {
	round := &r.stoppedRound
	round.active = false
	if round.nodes == 0 {
		return
	}
	r.info("topology reconciler purged nodes stopped longer than the retention window",
		"nodes", round.nodes,
		"versions", round.versions,
		"observations", round.observations,
		"statements", round.statements,
		"window", r.stoppedNodeWindow().String(),
		"elapsed", r.now().Sub(round.startedAt).Round(time.Millisecond).String())
}

// envRetentionHours reads a whole-hours env var for a retention window:
// default when unset, default with a warning when it is not a positive
// integer (as envDurationSeconds treats the reconciler's other knobs), and
// clamped to max with a warning above it (see maxStoppedNodeRetention).
func envRetentionHours(envVar string, def, max time.Duration, logger *slog.Logger) time.Duration {
	raw := strings.TrimSpace(os.Getenv(envVar))
	if raw == "" {
		return def
	}
	hours, err := strconv.ParseInt(raw, 10, 64)
	if err != nil || hours <= 0 {
		if logger != nil {
			logger.Warn("topology reconciler: invalid retention env var; using default",
				"env", envVar, "value", raw, "default", def.String())
		}
		return def
	}
	if hours > int64(max/time.Hour) {
		if logger != nil {
			logger.Warn("topology reconciler: retention env var above its maximum; clamped",
				"env", envVar, "value", raw, "max", max.String())
		}
		return max
	}
	return time.Duration(hours) * time.Hour
}
