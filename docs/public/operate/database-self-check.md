---
title: Database self-check
audience: public
status: stable
area: operate
sinceVersion: 0.32.5
owner: znas
description: What the identity node measures about the installation's database every day and after every start, the threshold of each value and what it was set from, where the readings go, and the build gate that holds the same costs before a change lands.
---

# Database self-check

The identity node measures, read-only, what the installation's database spends
planning the engine's reads: once after the process starts and every day. Each
value has a threshold, and a value past it is a warning in the engine's log, on
`/metrics` and, where an installation routes it, in front of its owner. The
check reports; it never adds or drops an index, changes a setting or writes a
row.

It exists because of 2026-11-29. A two-vCPU production database ran at 64-82%
CPU with almost no user traffic, and the cause had to be reconstructed by hand:
the engine's own background reads, query **planning** over every chunk (14)
times every index (45) of `"MemoryNodes"`, and connection churn (182 new
connections in 89 seconds). Engine 0.31.40 had added about 17 lookup indexes on
2026-11-25, and database CPU rose from 40-45% that day. Nothing measured it. The
design record is
`docs/superpowers/specs/2026-11-29-database-self-check-design.md`.

## When and where it runs

- **On the identity node only**, on every installation. Identity is the node
  that migrates, so its start after an install is the reading of the new
  release. Each identity replica measures on its own and exports its own
  reading; nothing crosses a node.
- **Ten minutes after the process starts**, once its migrations have settled
  (it waits up to 30 minutes more for them, then measures anyway and says so).
  After an install this is the first reading of the new version. Other node
  types may still be rolling then, so its planning time and new-connection
  count can carry the rollout's load; its counts (buffers, chunks, indexes) do
  not.
- **Daily at 05:10 UTC**, after the nightly maintenance on the cron leader, at
  the same minute every day so two days compare like with like.

One run holds one dedicated database session (the maintenance session) for
about a minute, the window of its new-connection count; the
[connection budget](db-connection-budget.md) counts it.

## What it measures

| Value (`check`) | How | Warns above | Set from |
|---|---|---:|---|
| `planning_warm_ms` | The yardstick read planned 7 times after its first plan on the session; the median | 4 ms | production planned it in 4-8 ms warm during the saturation; 1.1-1.5 ms locally with the 13 indexes the lookup-table work leaves |
| `planning_first_ms` | The yardstick's first plan on a new session, which loads the catalog for every chunk and index | 40 ms | production: 25-57 ms on 2026-11-29 |
| `planning_buffers` | Shared buffers the warm plan touched | 1,000 | 1,470-1,658 on a local copy of production's shape (17 chunks, 44 indexes), 484-614 with 13 indexes |
| `chunks` | Chunks of `"MemoryNodes"` | 30 | planning grew from 3.9 ms at 16 chunks to 49 ms at 54 |
| `indexes_per_chunk` | The most indexes any chunk carries | 32 | 28 before 0.31.40, 45 after |
| `unused_indexes` | Indexes with no scan on any chunk (below) | 0 | the metadata GIN index: 134 MB, no scan on 14 chunks |
| `new_connections_per_minute` | `pg_stat_database.sessions` counted over one minute | 30 | 123 a minute at the incident, 3 a minute on a local cluster at rest |
| `planning_share_percent` | `pg_stat_statements` planning time over planning and execution, all statements | 50% | planning, not execution, was the cost |

Each line's full basis is in `component/database/selfcheck/thresholds.go`, and
the WARN line carries it, so a warning can be judged without the source.

**The yardstick** is the read the investigation timed on production that day: a
latest-row read by id in the shape the engine sent for every read by id before
`d081bbb7f` (a `DISTINCT ON` over `"MemoryNodes"` and a payload probe joined to
it), and still sends for a membership of one id and for relationship lookups.
It names every chunk, so planning it prices what any read naming the table pays.
It is fixed text, so a before and after of an install compares the same
statement; the engine's current reads are the build gate's to hold.

**Planning time is wall clock**, so on a saturated database it rises with the
contention it is part of. **Planning buffers are a count**: the same schema and
data give the same number however busy the machine is, which is why both are
kept and why buffers are the better before-and-after comparison.

**An index counts as unused** only when all of these hold: no scan on any of its
chunk copies since the statistics began; the statistics are at least seven days
old (PostgreSQL drops them after a crash and `pg_stat_reset()` clears them); the
index provably existed seven days ago (a chunk created at least seven days ago
has a higher object id than the index); every chunk's copy of it was counted;
it enforces no constraint; and it is not rare by design. Indexes with no scans
that fail one of these are listed as **unjudged** rather than unused. Rare by
design is one index today, `memory_nodes_auth_activity_retired_hash_idx`:
refresh-token reuse detection, read only when a retired token is presented
again, which on a healthy installation is never. The reasoning for every other
index is in `component/database/selfcheck/rare.go`.

## Reading it

**The log.** One INFO line per reading, `database self-check`, with every value,
the unused and unjudged index names, the statistics' start, the query
statistics' state and the top statements, and what could not be measured. When
a value warns, a WARN line `database self-check: values past their thresholds`
follows with each value, its line and the line's basis. Both are in MemQL OS
Logs. A reading of a local cluster at rest, 7 chunks of 44 indexes:

```text
reason                       start
planning_warm_ms             2.217
planning_first_ms            17.993
planning_buffers             432
chunks                       7
indexes_per_chunk            44
unused_indexes               0
new_connections_per_minute   2.9997946932012556
warnings                     indexes_per_chunk
unjudgedIndexes              idx_memorynodes_account,idx_memorynodes_provenance,...
statisticsSince              2026-11-28T08:42:35Z
statements                   not_created
```

**Metrics**, on identity's `/metrics` only, absent until its first reading:

| Series | Labels | Value |
|---|---|---|
| `memql_database_selfcheck_last_run_timestamp_seconds` | `version`, `reason` | when the latest reading finished |
| `memql_database_selfcheck_value` | `check` | the value |
| `memql_database_selfcheck_threshold` | `check` | its line |
| `memql_database_selfcheck_warning` | `check` | 1 past the line, else 0 |
| `memql_database_selfcheck_unused_index` | `index` | 1 per unused index |
| `memql_database_selfcheck_statements` | `state` | 1 for the `pg_stat_statements` state |
| `memql_database_selfcheck_not_measured` | `measurement` | 1 per measurement that failed |

**Alerts.** `deploy/k8s/monitoring/prometheusrule-database.yaml` carries
`MemqlDatabaseSelfCheckWarning` (a warning on any identity pod for 15 minutes)
and `MemqlDatabaseSelfCheckStale` (no reading for 26 hours), for an installation
whose Prometheus reads it. An installation's own monitor may read the same
series instead: the ZNAS installation's `database-health` job posts warnings,
and the before and after of every install, to its owner's Discord channel. It
judges an install by the values a busy minute does not move and shows the
others beside them.

## What it never does

It runs on its own session, closed when the reading is done, and sends every
statement in a read-only transaction of its own with a five-second statement
timeout and a two-second lock timeout set for that transaction alone, so
nothing it sets outlives the transaction, even behind a transaction-mode
pooler. It changes no schema, no setting and no row. It never creates the
`pg_stat_statements` extension it reads. It names an unused index and never
drops one: an index with few scans is not an unneeded one, and the engine's
code expects every index it declares.

## Acting on a warning

- **Planning time, planning buffers, indexes per chunk.** Something added
  indexes to `"MemoryNodes"` or chunks grew. Compare the reading before and
  after the last install; `indexes_per_chunk` names the cause when it moved. The
  remedy is the engine's (moving lookups off the table, see the lookup-table
  design record), not a setting.
- **Chunks.** `"MemoryNodes"` keeps its history, so chunks only grow. Merging old
  chunks is an owner's decision with a maintenance window.
- **Unused indexes.** Decide with the engine's owners whether the index serves
  anything on any installation; a feature lookup with no scans means the
  feature is not used here. Never drop one by hand on a live installation: the
  next migration expects it.
- **New connections.** Read the pool settings (`memql-db-pool`, idle should
  equal open) and which pods restarted; a new connection plans cold.
- **Planning share.** The INFO line's `statement1` to `statement5` name the
  statements that cost the most and how much of it was planning.

## Query statistics

`pg_stat_statements` is read when it is there, and its absence is said plainly
(`not_created`, `not_loaded`) and fails nothing. An installation turns it on in
its database cluster's parameters; on CloudNativePG any `pg_stat_statements.*`
parameter adds the library to `shared_preload_libraries` and creates the
extension in every database, and **that restarts the database once**, so apply
it by itself at a quiet moment, never inside an engine install. Set
`pg_stat_statements.track_planning` to `on`, or every planning time it reports
is zero and `planning_share_percent` is not reported.

## The build gate

`component/memql/planning_budget_db_test.go` holds the same costs before a
change lands. It builds a hypertable of the real migrated schema with 17 chunks,
runs four standard reads through the engine (a read by id as the named queries
make it, the same read as a membership of one id, a concept scan and a lookup
read) and plans the statement each one scans with: the best of 21 warm plans
against a time budget, and the warm planning buffers against a buffer budget.
Buffers are exact on any machine, so their budget sits about 11% over the
measurement; time budgets are four times it, because the lane runs on shared
machines. The same test adds seventeen lookup indexes shaped like 0.31.40's and
requires every read that names the table to go over its buffer budget, so a
budget too loose to catch that release fails too. It runs in the `db-tests`
lane with `component/memql`. The measurements and how to change a budget are in
the file's header.

## Limits

- The yardstick is one statement. The real workload's planning cost is
  `pg_stat_statements`', when an installation turns it on.
- Planning time is measured on the database as it is at 05:10 UTC; a burst at
  another hour shows only in `pg_stat_statements` and in CPU.
- The database container's CPU is not readable from SQL without a superuser;
  an installation's monitor reads it from Kubernetes.
- A new index waits up to a chunk's width (four weeks) plus seven days before
  it can be judged unused.
