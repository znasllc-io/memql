# The database watches its own planning cost (2026-11-29)

## Why

On 2026-11-29 production's 2-vCPU database was CPU-saturated with almost no
user traffic. The cause had to be reconstructed by hand, read-only, because
query statistics were off: the engine's own background reads, query PLANNING
over every chunk (14) times every index (45) of `"MemoryNodes"`, and connection
churn (182 new connections in 89 s). Engine 0.31.40 had added about 17 lookup
indexes on 2026-11-25 without anyone measuring the effect, and database CPU
went from 40-45% to 64-82% from that day. The fixes are on memql main
(`6069fc3f6`, `d081bbb7f`).

The owner asked for the system to watch itself so this does not happen again,
and approved "a scheduled self-check that reports and alerts" and "a build
gate". They were advised against, and did not ask for, a system that adds or
drops indexes by itself: an index with few scans is not an unneeded index (the
refresh-token reuse index has zero scans and is a security path), the engine's
code expects its declared indexes, and building an index on a 17 GB table is
heavy. So nothing here changes the schema, a setting or a row.

## Goals, non-goals

- Goal: a release or a slow drift that makes planning, indexes, chunks or
  connection churn worse is named to the owner in Discord, with the numbers
  before and after an install.
- Goal: a change that pushes the planning cost of the engine's standard reads
  over a budget fails the build before it lands.
- Non-goal: remediation. No index is added or dropped, no setting changed, no
  row written, by the check or by anything it feeds.
- Non-goal: the rule against new indexes on `"MemoryNodes"`. It belongs to the
  lookup-table work (`2026-11-29-memory-nodes-lookup-table-design.md`).
- Anti-goal: an alert that refuses the release that fixes it. The check never
  enters database-health's verdict or exit code, which the release gates read.

## Approaches considered

1. **All of it in memql-znas's database-health monitor.** It already alerts the
   owner. But it holds no SQL credential by design ("independent, bounded
   checks; no engine or SQL credentials"), it is the one route to the owner that
   works with the engine down, and only this installation has it. Giving it a
   SQL role changes its security posture and still leaves every other
   installation blind. The SQL it would run (the standard read, the rare-index
   list) would also be a copy of the engine's knowledge, drifting from it.
2. **Measure in the engine, route in the monitor (chosen).** The engine knows
   its own schema, its reads and which indexes are rare by design, holds the
   credential already, and runs on every installation; it logs every reading and
   exports it on `/metrics`. The monitor reads those series from identity's
   `/metrics` (as it already reads the migration-lock gauge), keeps the reading
   of each engine version in its Event, and posts warnings and the before/after
   of an install to Discord the way it posts everything else.
3. **CPU pressure from SQL, or by exec into the database.** PostgreSQL cannot
   read its own container's cgroup without superuser, and the CloudNativePG
   exporter's queries run as `cnpg_metrics_exporter` (a `pg_monitor` member, not
   a superuser), so neither the engine nor a custom exporter query can read
   `cpu.pressure`. Exec into the database pod or the kubelet's node proxy would
   grant far more than a monitor should hold. So the monitor reads the database
   pod's CPU use from the metrics API and divides by the database node's CPUs,
   given to it as `--database-cpus` and held by a test to the node pool's size
   in memql-znas `docs/instance.md` (the job holds no cluster-scoped read, so it
   cannot read the node). That is utilisation rather than pressure-stall time;
   at the incident they agreed (node CPU 81-82%, PSI `some` 31-36%).

## What runs where

- **Engine, identity node only** (`component/database/selfcheck`, wired in
  `app/build_identity.go`): once 10 minutes after the process starts (after its
  migrations settle; this is the reading "after an install") and daily at 05:10
  UTC. One dedicated session (`OpenMaintenanceSession`); every statement in a
  read-only transaction of its own with its timeouts set by `SET LOCAL`, so
  nothing outlives a transaction even behind a transaction-mode pooler. Identity because it is the node that
  migrates, it runs on every installation, and the monitor already scrapes it.
  Each identity replica measures on its own; nothing crosses a node.
- **Monitor, memql-znas** (`deploy/k8s/instance/database-health/monitor.py`):
  reads the series, adds CPU, alerts beside the database verdict, keeps the
  last reading per engine version, and says the before and after of an install.
- **Build gate, memql** (`component/memql/planning_budget_db_test.go`, in the
  db-tests lane): a 17-chunk hypertable with the real migrated schema, the
  engine's own SQL for four standard reads, warm planning time and planning
  buffers against budgets.

## Values and thresholds (engine)

Each threshold's measured basis is beside it in `selfcheck/thresholds.go`.

| Value | Warn above | Basis |
|---|---:|---|
| Planning of the yardstick read, warm (median of 7, ms) | 4 | production 4-8 ms during the saturation |
| Planning of the yardstick read, first on a new session (ms) | 40 | production 25-57 ms |
| Planning buffers of the yardstick read, warm | 1,000 | 1,470-1,658 locally at production's shape, 484-614 with 13 indexes |
| Chunks of `"MemoryNodes"` | 30 | planning grew from 3.9 ms at 16 chunks to 49 ms at 54 |
| Indexes per chunk | 32 | 28 before 0.31.40, 45 after |
| Indexes with no scans, not rare by design | 0 | production's metadata GIN index: 134 MB, 0 scans |
| New connections per minute | 30 | 123 a minute at the incident |
| Planning share of statement time (pg_stat_statements) | 50% | planning, not execution, was the cost |

The yardstick is the latest-row read by id the investigation timed on
production, so the first production reading compares directly with that day.
It is fixed text, not the engine's current SQL: a before and after compares the
same statement. The build gate holds the engine's current SQL.

An index counts as unused only when the statistics have run for 7 days and the
index provably existed 7 days ago (a chunk created at least 7 days ago has a
higher OID than the index); a newer one is listed as too new to judge.

## Monitor rules

- A warning stands for three polls before it pings, exactly like an issue, and
  clears the same way. It is said beside the verdict, never in `issues`,
  `unknown`, `healthy` or the exit code.
- A reading older than 26 hours is "cannot tell" (no ping); no reading at all
  (an engine that predates the check) is said once a day in the healthy line.
- CPU: the database pod's CPU use over its node's allocatable CPU above 70%.
- Install: the first reading under a new engine version is compared with the
  last reading under the previous one, value by value. A value that crossed its
  threshold, or rose past its margin, is named with the release, and pings.
  On a start reading, taken ten minutes after identity starts and so possibly
  inside the rollout, only the values a busy minute does not move are judged
  (planning buffers, indexes per chunk, unused indexes, the planning share,
  chunks past their line); planning time and new connections are shown, and
  the daily readings judge them against their thresholds. A start reading of
  the version before the current one is a rollback and is compared too; a daily
  reading of it is a pod the roll has not replaced yet and is ignored.

## Left to the builder (decided in the code)

Margins of the before/after comparison, the exact series names, and how the
monitor picks between two identity replicas (the newest reading).

## Known limitations

- Planning time on production is wall clock and rises with CPU contention;
  planning buffers do not, which is why both are reported.
- The yardstick is one statement; the real workload's planning share needs
  `pg_stat_statements`, prepared on memql-znas branch `prod/pg-stat-statements`
  and not applied (applying it restarts the database).
- CPU is utilisation of the node's allocatable CPU, not pressure-stall time.
