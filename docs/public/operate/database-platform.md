---
title: Database platform (CloudNativePG) -- operator guide
audience: public
status: stable
area: operate
sinceVersion: 0.9.0
owner: znas
---

# Database platform (CloudNativePG)

MemQL runs its own PostgreSQL 16 + TimescaleDB Community + pgvector, managed by
**CloudNativePG**, on every deploy target — local k3d and the cloud alike.
One operator, one operand image, one set of manifests; what differs per
environment is numbers and endpoints.

Epic memql#3842.

## The pieces

| Layer | Where | What it is |
|---|---|---|
| Operator stack | [`deploy/cnpg/`](../../../deploy/cnpg/README.md) | CloudNativePG + the Barman Cloud plugin + cert-manager, reconciled by ArgoCD |
| Operand image | [`deploy/db-image/`](../../../deploy/db-image/README.md) | PG16 + TimescaleDB Community + pgvector, built by the MemQL native pipeline |
| The database itself | [`deploy/k8s/components/cnpg-db/`](../../../deploy/k8s/components/cnpg-db/README.md) | a kustomize component: Cluster + Database + ObjectStore + ScheduledBackup |
| Monitoring | [`deploy/k8s/monitoring/`](../../../deploy/k8s/monitoring/README.md) | PodMonitor on :9187 + the alerts below |

Local dev, including taking a backup and restoring into a scratch cluster:
[reproduce-the-cloud-locally.md](reproduce-the-cloud-locally.md#database-backups-and-a-restore-drill-local).

---

## What an operator must provision (per cloud environment)

None of this can live in a manifest, and each item is load-bearing.

### 1. A backup storage account — **in its own resource group**

| Setting | Value | Why |
|---|---|---|
| Redundancy | **ZRS** | zone-redundant: the backups must survive the zone the database is in |
| Access tier | **Cool** | backups are written once and read almost never. Retrieval is ~$0.01/GB, which is worth stating explicitly so nobody economises on restore drills |
| Blob versioning | **on** | an overwrite is recoverable |
| Soft delete (blobs + containers) | **on**, ≥ 30 days | a delete is recoverable, and matches the PITR window |
| Container | `memql-db-backups` | the overlay names it |

**Put the account name into the overlay's `destinationPath`, in the HOST.** Both
cloud overlays ship
`https://REPLACE-WITH-STORAGE-ACCOUNT.blob.core.windows.net/memql-db-backups/`;
substitute the account you created above. This is not cosmetic and it is not
optional — barman decides which code path a destination takes from the host
alone, before it reads any credential, and a host that is a bare container name
is read as an **emulator** which then demands a connection string that workload
identity deliberately does not provide. The overlays carried the bare-container
form until memql#4460 and archived nothing for an instance's entire lifetime,
with a Ready `Cluster` and healthy pods throughout.
`TestBackupDestinationSurvivesBarmansEmulatorBranch` refuses the bare form now.

**The cluster identity gets write, not purge.** Grant the federated managed
identity `Storage Blob Data Contributor` on this account and **do not** grant
delete/purge rights at the account level, and put the account in a resource
group the cluster's identity cannot manage.

The reasoning is the one that makes backups worth having: the identity that
writes the backups is exactly the credential an attacker who owns the cluster
holds. A backup that credential can delete is not a backup. Soft delete plus a
separate resource group is what turns "we have backups" into "we have backups
an intruder cannot remove".

### 2. A Premium SSD v2 StorageClass named `managed-csi-premium-v2`

AKS ships no PSSDv2 class by default; the cloud overlay names
this one for both the data and WAL volumes.

**PSSDv2 is LRS/zonal-only, and that is correct here rather than a compromise.**
Zone redundancy comes from Postgres replication across zones — the instances are
spread by the preset's anti-affinity — so ZRS disks underneath would buy the same
property a second time and pay for it twice.

### 3. A federated managed identity for the database ServiceAccount

The instance pods authenticate to Blob as a workload identity, so **no storage
key exists in the cluster** to leak or rotate. Fill its client id into the
`azure.workload.identity/client-id` annotation in the environment's overlay —
both currently carry a `REPLACE-WITH-…` placeholder.

### 4. The operand image, built and pinned

Build the operand through the native `tests.database-image` step, which selects
`deploy/db-image/Dockerfile`'s `verified` target and runs its smoke checks before
exporting an unpublished OCI archive. Prepare and approve a release candidate,
publish the exact archive, then pin the verified tag and digest in the instance
overlay. The tag must begin with the PostgreSQL major; the independent operand
version comes from `deploy/db-image/VERSION`.

`scripts/deploy/pin-overlay-digests.sh` resolves the image pins, and
`scripts/deploy/drift-check.sh --rendered` rejects unpinned database images as
well as service images. Publication does not roll the database or upgrade its
extensions: those remain reviewed instance changes.

---

## What is deployed, per target

| | local | cloud |
|---|---|---|
| Preset | *(none — see below)* | `top` |
| Instances | 1 | 3, one per zone |
| Resources | 100m / 512Mi | 4 vCPU / 16 GiB |
| Storage (data + WAL) | 10 + 2 GiB | 256 + 64 GiB |
| `max_connections` | 400 | 400 |
| Backups | Azurite, 7d | Azure Blob, 30d |
| HA / PDB | off | on |

Local composes the component but **no preset**: the presets describe what a
customer buys, and a developer laptop is not a tier. It sets its own values over
the component, `max_connections` among them: 400, so that two replicas of every
node (`make scale N=2`) fit. The component's own 200 is the entry preset's.

`max_connections` is ours to set now. Tiger Cloud's per-tier ceiling (~59 usable
slots) is what the [connection-budget standard](db-connection-budget.md) was
written around and what produced the 53300 storm; that constraint is gone.

---

## Measure query latency before increasing resources

Every engine exports `memql_query_duration_seconds` with `query` and `outcome`
labels. The query label is the registered construct name; raw statements and
parse failures use `<adhoc>`. Arguments, record IDs and error text are excluded.
The measurement includes parsing, authorization, database calls and shaping,
including cache hits. Nested engine executions are separate samples, so their
summed duration is not database CPU time.

Compare the same workload before and after a release. For example, per-query
95th percentile latency and call rate over fifteen minutes:

```promql
histogram_quantile(0.95,
  sum by (le, query) (rate(memql_query_duration_seconds_bucket{outcome="success"}[15m])))
```

```promql
topk(10, sum by (query) (rate(memql_query_duration_seconds_count[15m])))
```

Read these alongside database CPU, I/O wait, disk latency, connection-pool
waits and PostgreSQL wait events. Use representative SELECT plans with
`EXPLAIN (ANALYZE, BUFFERS, TIMING OFF)` to distinguish planning overhead,
metadata scans and payload reads. An idle disk does not explain a busy CPU;
additional connections can increase lock contention without increasing capacity.

Library folder/run lookups and chronological pages have dedicated partial
indexes. Migration `20261127010000` builds and verifies them on the hypertable
and its chunks through the normal resumable migration path.

### Reads of one row reuse a plan

A statement that names the row table is planned across every chunk and every
index of every chunk, and the engine sends each statement with its values
inlined, so PostgreSQL plans it again on every call. For a read of one row that
planning costs more than running it, and it grows with the number of chunks.
Such reads go through `memql_latest_node`, installed by migration
`20261127020000` and given its present key read by `20261129030000`: the
statement names no table, the function keeps one plan for finding the row's
newest version, and it plans the payload read with that version's own
timestamp, which is one chunk. Finding the newest version probes every chunk
once, through an index the row id leads, so a read of a row that does not
exist costs those probes and nothing more.

Two reads use it:

- **A query whose filter requires one row id**: an equality on the id beside
  its concept, as in `emailConnectionStateById`, `clientAccountById` and
  `workRunById`. The whole filter, row authorization and the staged-data gate
  included, is applied in the same statement to the row the function returns.
- **The check every read makes of a single returned row** against its latest
  version.

Everything else plans the row table as before: a list, a membership
(`id in [...]`, one id included), a read of several ids, and an id under `||`
or `!`.

Measured on a local hypertable of one-day chunks with 44 indexes at
production's planner settings: `todoById` for a row with fifty versions a day,
read by its owner past the result cache, on a connection that had run the
statement before.

| Chunks | Scan, before | Scan, after | Whole read, before | Whole read, after |
|---:|---:|---:|---:|---:|
| 16 | 4.1 ms | 0.3 ms | 5.4 ms | 1.5 ms |
| 20 | 4.8 ms | 0.35 ms | 6.5 ms | 1.5 ms |
| 54 | 26 ms | 0.5 ms | 28 ms | 2.0 ms |

The scan is the one statement that changed. The whole read is what a caller
waits for when the result cache does not answer: the scan and the check of the
returned row.

The function is read-only and uses one statement snapshot, including mutable
observations. It caches query plans on its connection, never row values, so a
read made after a write returns that write. The first read on a new connection
builds those plans (about 24 ms at 20 chunks locally, what a first plan of the
old statement cost there), so a pool that opens connections often pays that
each time.

Apply these through the normal engine release/migration lifecycle before
comparing latency; no PostgreSQL resource or global planner setting change is
required by these optimizations. Compare `memql_query_duration_seconds` for the
by-id queries on the same workload before and after the release that carries
the change. `EXPLAIN (ANALYZE, BUFFERS)` of such a read shows one Function
Scan with almost no planning time: what the function plans and reads is inside
that node's execution time and buffers.

### The database checks its own planning cost

The identity node takes a reading of these costs ten minutes after it starts and
daily at 05:10 UTC: the planning time and buffers of a fixed latest-row read
over every chunk, the chunks and indexes per chunk of `"MemoryNodes"`, the
indexes no read uses, new connections a minute and, when `pg_stat_statements`
is loaded, the share of statement time spent planning. Each value has a
threshold set from the 2026-11-29 measurements, and a build gate holds the
engine's standard reads to planning budgets before a change lands. Read-only;
it changes nothing. See [Database self-check](database-self-check.md).

---

## Alerts

Three failures, all of which leave the database **serving traffic perfectly**
while they are true — which is exactly why they need to page rather than be
noticed:

| Alert | Fires when | Why it is silent otherwise |
|---|---|---|
| `MemqlDatabaseWALArchivingFailing` | the archiver failed more recently than it succeeded, 5m | this one loses **data**, not availability. The first sign without it is a restore that cannot go back far enough |
| `MemqlDatabaseWALNeverArchived` | a cluster 30m old has never archived | the day-one case: a wrong `destinationPath` produces exactly this, and the alert above cannot see it (neither timestamp is set) |
| `MemqlDatabaseVolumeFillingUp` / `AlmostFull` | < 20% / < 10% free | Postgres **stops** rather than degrades when a volume fills |
| `MemqlDatabaseReplicaLagging` | > 5m behind, 10m | your failover target is worse than you think |
| `MemqlDatabaseReplicaNotStreaming` | in recovery with the WAL receiver down, 10m | not lagging — not replicating. Lag would read flat, so the rule above cannot see it |
| `MemqlMigrationLockStuck` | a migrating node has found the same stalled holder of the migration lock for 15m: a migration session running no statement, or a row an engine that locks by row left in `bun_migration_locks` | no later migration or post-migration hook runs while every pod stays Ready ([recovery](env-vars.md#database-tuning)) |
| `MemqlDatabaseSelfCheckWarning` | identity's latest [self-check](database-self-check.md) reading has a value past its threshold, 15m | planning cost grows with every index and chunk while every read still succeeds, only slower and at more CPU |
| `MemqlDatabaseSelfCheckStale` | no self-check reading newer than 26h on any identity pod, 1h | a check that stopped reads exactly like one that finds nothing |

A stalled archiver becomes a full WAL volume within hours: WAL is *retained*
rather than recycled while archiving is broken. Fix the archiver before resizing.
That sequence is not hypothetical — it is memql#4459 exactly, and it is why the
`entry` tier's WAL volume is 32 GiB rather than 16.

**A full WAL volume does not degrade the database, it prevents it from
starting.** CNPG has a free-space guard that refuses to launch Postgres at all
rather than start an instance that will wedge:

```
Not enough WAL disk space, avoid starting PostgreSQL
error: no free disk space for WALs
```

So the recovery is not "restart it" — the pod will `CrashLoopBackOff`
indefinitely, and on memql#4459 it did so 225 times over ~18 hours. Expand the
PVC first (online for both storage classes in use), confirm the reported
capacity has actually grown, and only then delete the pod. Everything that
depends on the database crashloops behind it, so the visible symptom is the
front door serving 503s rather than anything naming Postgres.

### Verifying a backup actually landed

**No alert here covers backup age, deliberately.** The CNPG metrics that would
carry one (`cnpg_collector_last_available_backup_timestamp` and its two
siblings) were deprecated in v1.26 and **do not update at all under
plugin-based backups**, which is the mode MemQL runs in everywhere — so they sit
at zero forever and a rule built on one fires permanently or never.

An `ObjectStore` reports whether it *parsed*, never whether a byte was written.
The check that means something reads the container:

```bash
make db-backup-verify ACCOUNT=<storage-account>
make db-backup-verify ACCOUNT=<storage-account> MAX_AGE_HOURS=48
make db-backup-verify ACCOUNT=<storage-account> CLUSTER_NAME=<cluster>
make db-backup-verify ACCOUNT=<storage-account> SERVER=<series>
```

The store keeps one series of backups per server name, and a database rebuilt
under the same Cluster name writes into a new one. The check reads from the live
Cluster which series that is, so `kubectl` has to point at it: `memql-db` in the
namespace `memql`, unless you give `CLUSTER_NAME` or `NAMESPACE`. If that Cluster
archives into another account or container, the check stops and names both. When
the Cluster is gone, name the series with `SERVER`; the check then needs no
cluster. If the store's address ends in a folder, that comes first:
`SERVER=<folder>/<series>`.

It reports base-backup and WAL-archive ages separately (they fail
independently), and it distinguishes *"no backup was ever completed"* from
*"I was not allowed to look"* — Azure storage RBAC is data-plane, so
subscription **Owner grants no read on blobs**, and a refused listing must
never be reported as a missing backup.

A base backup counts once its data is complete. An attempt that failed leaves
only its `backup.info`, and that does not count. (Above 100 GB the data comes in
parts, and the first part of a failed attempt does.) The backup also needs the
WAL written while it was taken: the check fails when the archive has no WAL at
all, and warns when the newest WAL file is older than the newest base backup. It
opens no file, though: whether a backup can really be restored is what
`make db-restore-drill` proves.

### Grafana dashboard

CloudNativePG publishes and maintains a dashboard; it is **imported rather than
vendored**, because it is large, upstream-maintained, and re-fetching it is a
one-liner — a stale 100 KB copy in this repo would be worse than a URL:

```bash
curl -sSLO https://raw.githubusercontent.com/cloudnative-pg/grafana-dashboards/main/charts/cluster/grafana-dashboard.json

kubectl create configmap cnpg-grafana-dashboard \
  --from-file=grafana-dashboard.json -n monitoring \
  --dry-run=client -o yaml \
| kubectl label -f- --local -o yaml grafana_dashboard=1 \
| kubectl apply -f -
```

The `grafana_dashboard=1` label is what the kube-prometheus-stack sidecar
watches. Panels are fed by the same `cnpg_*` metrics the alerts use, scraped via
[`podmonitor-database.yaml`](../../../deploy/k8s/monitoring/podmonitor-database.yaml).

---

## Cutover from Tiger Cloud

The one-time migration off the managed service. Written to be executed rather
than read: every step has a check, and the rollback is one command until the
soak ends.

**Why a maintenance-window dump/restore rather than replication.** The cluster held
~78k `MemoryNodes` rows at the last DR rehearsal and production does not exist
yet, so the data is small enough that a window costs less than the machinery of
logical replication — and a dump/restore has a rollback that is *doing nothing*,
which replication does not.

### Before the window

1. **The new cluster is running and healthy.** `make status` shows the database
   litmus green: phase, extensions applied, archiving OK.
2. **A backup has completed** on the new cluster, and
   `make db-restore-drill` passes. Do not migrate onto a database
   whose recovery path is unproven.
3. **Record the source counts** — these are what step 6 compares against:

   ```bash
   psql "$TIGER_DSN" -c 'SELECT count(*) FROM "MemoryNodes";'
   psql "$TIGER_DSN" -c 'SELECT count(*) FROM timescaledb_information.continuous_aggregates;'
   psql "$TIGER_DSN" -c 'SELECT count(*) FROM timescaledb_information.hypertables;'
   ```

### The window

4. **Quiesce.** `make scale N=0`. Nothing should be writing while
   the dump runs; a dump taken under writes is a dump whose row counts will not
   match and whose consistency you then have to reason about.

5. **Dump and restore.**

   ```bash
   pg_dump --format=custom --no-owner --no-privileges "$TIGER_DSN" > staging.dump

   # TimescaleDB REQUIRES the pre/post restore bracket. Without it the restore
   # replays the extension's own catalog rows as ordinary data and the
   # hypertables come back as plain tables -- which restores "successfully" and
   # silently loses every hypertable, chunk and continuous aggregate.
   kubectl exec -n memql memql-db-1 -c postgres -- \
     psql -U postgres -d memql -c "SELECT timescaledb_pre_restore();"

   pg_restore --no-owner --no-privileges --dbname "$CNPG_DSN" staging.dump

   kubectl exec -n memql memql-db-1 -c postgres -- \
     psql -U postgres -d memql -c "SELECT timescaledb_post_restore();"
   ```

6. **Spot-check against step 3.** Row count, hypertable count, and continuous
   aggregate count must all match. A mismatch in the *third* number with the
   first two correct is the pre/post bracket having been skipped.

7. **Swap the DSNs in Key Vault** — `memory-nodes-database-dsn` and the direct
   DSN — to `memql-db-rw`. ESO propagates on its refresh interval; force it
   with `kubectl -n memql annotate externalsecret memql-secrets
   force-sync=$(date +%s) --overwrite`.

8. **Roll the mesh, identity first.** Pods read their environment once, at
   start: `kubectl rollout restart deploy/identity -n memql`, wait for
   it, then the rest. Mind that ArgoCD's image sync re-applies replicas —
   `make scale N=2` brings the mesh back to its committed width.

9. **Confirm.** `/readyz` green across the mesh; the three database alerts
   quiet; `make status` litmus green.

### Rollback, until the soak ends

**Swap the Key Vault DSNs back and roll identity first.** That is the whole
procedure. Tiger stays running and untouched through the soak precisely so this
stays a one-command answer — which is why deprovisioning is a *separate,
later* step rather than part of the cutover.

### Ending it

Soak **1–2 weeks** with the alerts quiet. Then deprovision the Tiger service
(`xahn9ru4v6`) and accept the data purge. Note that `teardown-staging.sh` no
longer has a `--database` tier: there is nothing left for it to deprovision.

## Proving HA: the failover litmus

**HA is a property you either measure or merely believe.** A CNPG cluster
reports `instances: 3` and *"Cluster in healthy state"* whether or not a
promotion would actually work — a replica in recovery with a dead WAL receiver
counts toward that number. The only way to know is to take the primary away and
watch.

```bash
make db-failover-litmus CONFIRM=kill-the-primary
```

`ENV` defaults to **local** for the same reason it does on `make scale`: this
target deletes a pod, and a remote default would aim a habit at production. The
phrase is typed at the make level *and* passed through to the capability script,
so neither layer is the one that made a destructive act easy.

It asserts three separate things:

| # | Assertion | Why it is separate |
|---|---|---|
| 1 | a **new primary** is promoted within the timeout | the property HA is bought for. Timed, because "eventually" is not failover |
| 2 | a row **committed before** the kill is present after it | a replica far enough behind is promoted just as readily, and the cluster looks equally healthy afterwards. This is the outcome that would make the promotion worthless |
| 3 | every instance returns to ready, streaming again | a cluster that promoted but never rebuilt its replica has spent its redundancy and now **reports HA while having none** |

It **refuses** a single-instance cluster with exit 4 rather than failing it:
there is nothing to promote to, so killing the primary is not a failover test —
it is an outage with a script watching.

**Run it on production bring-up acceptance, and after every operator upgrade.**
An operator upgrade rolls every database pod, which is exactly when you want
promotion proven rather than assumed.

## Tabletop: losing a whole availability zone

Production runs three instances, one per zone. **No restore is needed** — this
is the case the third instance exists for.

**Expected behaviour.** The zone's instance disappears. If it held the primary,
CNPG promotes one of the two survivors; writes pause for the promotion window
and resume. If it held a replica, nothing pauses. The cluster runs degraded
(2/3) until the zone returns or Kubernetes reschedules onto a surviving zone —
and it can reschedule, because the storage is per-instance rather than shared.

**Verification steps.**

1. `kubectl get cluster memql-db -n memql` — expect `2/3 ready` and a
   `currentPrimary` in a surviving zone.
2. Confirm the application recovered: `/readyz` green, no sustained error rate.
3. `MemqlDatabaseReplicaNotStreaming` should be **quiet** — the two survivors
   must still be replicating to each other. If it fires, the cluster has one
   working instance and no redundancy.
4. Confirm WAL archiving is unaffected (`MemqlDatabaseWALArchivingFailing`
   quiet). The backup account is ZRS, so it survives the zone independently.
5. When the zone returns, the third instance rejoins and rebuilds. Watch
   `readyInstances` return to 3 before treating the incident as closed.

**What would make this go wrong.** The `top` preset sets
`whenUnsatisfiable: DoNotSchedule` on the zone spread deliberately: it is better
for the third instance to sit `Pending` than for two instances to land in one
zone while the cluster reports three. A cluster that quietly co-located two
instances would fail this tabletop *at the moment of the outage*, having looked
correct until then.

## Cost

Recorded here because "cheaper" was the premise of the whole epic and a premise
nobody measures stops being true quietly.

| | Tiger Cloud (list) | Self-hosted (list) |
|---|---|---|
| Production, 4 CPU HA | ~$1,606/mo | ~$322–454/mo |
| Per-client instance | ~$393/mo | ~$65–91/mo |

Verified against live Tiger and Azure pricing on 2026-08-14; the epic's target
is **≤ ~$460/mo list** for production (~$330 on a savings plan) and **≤ ~$40/mo**
for the cluster.

Two things to note when checking the actual bill:

- **The savings-plan purchase for the database node pool is a billing action,
  not a manifest change.** Nothing in this repository can make it happen.
- **Storage grows forever.** `MemoryNodes` never evicts, and the storage line is
  the one that moves without anybody changing anything. That was true on Tiger
  too — at $0.883/GB-month, 11× Azure disk — which is part of why this epic
  exists.

## Connection pooling

**Not deployed, deliberately.** A PgBouncer `Pooler` is ready as an opt-in
component ([`cnpg-db/optional/pooler`](../../../deploy/k8s/components/cnpg-db/optional/pooler/kustomization.yaml))
and no overlay composes it.

Self-hosting removed the reason a pooler was mandatory. Adding one "for safety"
against a ceiling that no longer exists would make the system *less* reliable: a
second network hop, a second thing to fail over, a second place a connection can
be held.

Reach for it when `cnpg_backends_total` approaches `max_connections` in steady
state — particularly during a rollout, when old and new pods overlap and the
count roughly doubles. Pool rather than raise the ceiling: every Postgres
backend is a process with its own memory.

If you do enable it, point `MEMQL_DATABASE_DSN` at the pooler and leave
`MEMORY_NODES_DATABASE_DIRECT_DSN` on `memql-db-rw`. **Transaction-mode pooling
must never carry the migrations** — they take advisory locks, and a lock
acquired in one transaction and released in another is, on a pooled connection,
released by whoever holds that backend next.

## MemoryNodes compression

`MemoryNodes` is meant to compress its cold tail. The document version history
migration (`20260609000000`) asks for compression segmented by `concept`,
ordered by `"createdAt" DESC`, and a policy that compresses a chunk once it is
90 days old. **No instance has ever had it** (memql#5421), for three independent
reasons, each measured on TimescaleDB 2.29:

- On a fresh install the table is not yet a hypertable when that migration
  runs, so the migration skipped it.
- On an older install, where it was, the migration's policy call named the
  table unquoted, failed, and rolled the whole block back with a notice.
- Since the work spine's recovery heads (`20260926020000_work_run_heads`), the
  table carries `work_run_head_delete`: an `AFTER DELETE` trigger with a
  transition table. TimescaleDB refuses compression on a hypertable with a
  DELETE trigger of that kind, in both directions — compression cannot be
  enabled while it exists, and it cannot be created on a compressed table.

**What a node does about it.** On every boot, after the post-migration hook
makes `MemoryNodes` a hypertable, the node applies exactly those settings and
that policy — but only when the table has no compression settings and carries
no DELETE trigger with a transition table. It records what it decided on the
hook's status row, as `payload.compression.MemoryNodes`: `enabled`,
`already enabled`, `blocked: DELETE trigger with a transition table: <names>`,
`skipped: ...`, or `failed: ...` (a failure is retried by the next boot). It
waits at most two seconds for the table lock and gives up rather than hold
other queries behind it.

**Today every instance reports `blocked`**, and nothing about it changes. The
block lifts when the work spine captures deletes some other way: a row-level
`AFTER DELETE` trigger coexists with compression, and fires for rows deleted
out of a compressed chunk (measured). `SecretMemoryNodes` is not compressed, and
nothing intends it to be.

### Checking an instance

```sql
-- What the node decided at its last boot
SELECT payload->'compression'->>'MemoryNodes' AS compression
  FROM "MemoryNodes"
 WHERE id = 'system.timescaledb.status'
 ORDER BY "createdAt" DESC
 LIMIT 1;

-- The catalog's own answer
SELECT hypertable_name, compression_enabled
  FROM timescaledb_information.hypertables
 WHERE hypertable_schema = 'public'
   AND hypertable_name IN ('MemoryNodes', 'SecretMemoryNodes');

-- The policy, and whether it has run
SELECT j.job_id, j.schedule_interval, j.config->>'compress_after' AS compress_after,
       s.last_run_status, s.last_successful_finish, s.next_start
  FROM timescaledb_information.jobs AS j
  LEFT JOIN timescaledb_information.job_stats AS s ON s.job_id = j.job_id
 WHERE j.hypertable_schema = 'public'
   AND j.hypertable_name = 'MemoryNodes'
   AND j.config->>'compress_after' IS NOT NULL;

-- What blocks it, if anything
SELECT tgname
  FROM pg_trigger
 WHERE tgrelid = '"MemoryNodes"'::regclass
   AND NOT tgisinternal
   AND (tgtype & 8) <> 0
   AND tgoldtable IS NOT NULL;

-- How much of the table is compressed
SELECT count(*) FILTER (WHERE is_compressed) AS compressed_chunks, count(*) AS chunks
  FROM timescaledb_information.chunks
 WHERE hypertable_schema = 'public'
   AND hypertable_name = 'MemoryNodes';
```

### When the block lifts: plan that first boot

The first boot after the block lifts enables compression on every instance,
fresh or years old, with no migration. The policy job then runs **within
seconds**, not at its 12-hour interval, and compresses every chunk more than 90
days old. On an instance with a long history that is one background job over
the whole cold tail — CPU and I/O on the database for as long as it takes — so
treat that release like scheduled maintenance.

- **Reads** keep their meaning: a compressed chunk is decompressed
  transparently. Reads that reach the cold tail are slower, which is the trade
  the migration chose.
- **Ordinary writes** are appends: a mutation writes a new version and never
  rewrites an old one.
- **Anything that `UPDATE`s or `DELETE`s old rows decompresses what it
  touches**, and TimescaleDB caps that per transaction
  (`timescaledb.max_tuples_decompressed_per_dml_transaction`, 100000 by
  default; measured to refuse a 150000-row statement outright). The migration
  runner's connections lift the cap, because a concept-scoped repair migration
  is exactly that shape. Request-serving connections keep it, and the runtime
  paths that delete or rewrite old rows run there: the retention sweeps
  (authActivity, the work journal), the readiness purge, knowledge seed
  cleanup, and the Shopify compliance jobs. A batched sweep stays under the
  cap; a single statement over a large, cold, compressed set does not, and has
  to batch or lift the cap for its own transaction
  (`SET LOCAL timescaledb.max_tuples_decompressed_per_dml_transaction = 0`).
- A later migration that adds a DELETE trigger with a transition table to
  `MemoryNodes` **fails** on an instance where compression is on.

### Stopping it

Remove the policy and keep the settings:

```sql
SELECT remove_compression_policy('"MemoryNodes"'::regclass);
```

A node leaves a table that has compression settings alone, so the policy stays
removed across boots. Do **not** turn compression itself off
(`ALTER TABLE ... SET (timescaledb.compress = false)`): the next boot would put
it back.

## MemoryNodes chunk interval

`MemoryNodes` is kept in **four-week chunks**. TimescaleDB's default, which
every installation had until 2026-11-29, is seven days.

Almost every read of `MemoryNodes` asks for the latest version of a row, which
no time bound narrows, so it plans across every chunk, and every chunk carries
every index of the table. Planning time grows faster than the chunk count.
Measured on TimescaleDB 2.27.1 with this schema's indexes, for the same
latest-row read by id on a warm connection:

| Chunks | Planning time |
|---:|---:|
| 5 | 1.4 ms |
| 16 | 3.9 ms |
| 54 (a year of weekly chunks) | 49 ms |

With weekly chunks every read gets slower every week, whether or not anybody
uses the installation. With four-week chunks a year adds 13 chunks instead of
52.

**What a node does at boot.** The post-migration hook sets the interval to 28
days when it finds exactly the TimescaleDB default. It changes one catalog row:
chunks that already exist keep their ranges and their rows, and only chunks
created from then on are four weeks wide. It records what it decided on the
hook's status row and never fails a boot.

```sql
-- What the node decided at its last boot: "set to 28 days", "already 28 days",
-- "left at <interval>: not the default", or "failed: ..." (retried next boot)
SELECT payload->'chunkInterval'->>'MemoryNodes' AS chunk_interval
  FROM "MemoryNodes"
 WHERE id = 'system.timescaledb.status'
 ORDER BY "createdAt" DESC
 LIMIT 1;

-- The catalog's own answer, and the chunks with their ranges
SELECT time_interval FROM timescaledb_information.dimensions
 WHERE hypertable_schema = 'public' AND hypertable_name = 'MemoryNodes';
SELECT chunk_name, range_start, range_end FROM timescaledb_information.chunks
 WHERE hypertable_schema = 'public' AND hypertable_name = 'MemoryNodes'
 ORDER BY range_start;
```

**Choosing another width.** Set it once and it stays: a node replaces only the
default and leaves any other value alone.

```sql
SELECT set_chunk_time_interval('"MemoryNodes"', INTERVAL '90 days');
```

**The cost of a wider chunk.** A four-week chunk and its indexes are four times
the size of a weekly one, so a [closed-chunk compaction](#closed-chunk-compaction)
pass rewrites a larger chunk, less often, and needs room for it (twice the
chunk's live data and indexes). The same width also means less to reclaim: a
row deleted while its chunk is still the open one leaves space the next inserts
reuse, and a chunk open for four weeks covers every retention window shorter
than that. `SecretMemoryNodes` keeps its seven-day interval; nothing was
decided for it.

The existing weekly chunks are not merged. Merging rewrites them, which is a
maintenance operation to plan for separately if the chunk count of an older
installation still matters after this change.

## MemoryNodes lookups

A feature that finds rows by a payload field (a call key by its digest, the
runs of a goal, the failed deliveries) reads **one shared table**,
`memory_lookup`, not an index of its own on `MemoryNodes`. Every index of the
hypertable is copied to every chunk, and every read of the hypertable is planned
against every index of every chunk it could touch, whatever the read is for. On
production on 2026-11-29 that was 14 chunks times 45 indexes, 29 of them
single-field lookups, and the database was saturated by planning. Measured
locally on a copy shaped like production, planning a read by id took 2.28 ms
with the 45 indexes and 0.75 ms with the 13 left after this change. Design
record: `docs/superpowers/specs/2026-11-29-memory-nodes-lookup-table-design.md`.

- **What an entry is.** One row per stored version per lookup key whose field
  that version carries: `(key, value, id, created_at)`. The keys are in
  `memory_lookup_keys`, one field of one concept each: 32 from the migration
  that created the table, then one per later migration, each of which only
  inserts its key (33, a call room's code digest; 34, a run's Work
  destination). A lookup finds candidate ids there and the engine reads each at
  its latest version, where the whole filter, row authorization included,
  decides, as it did through the indexes.
- **Who writes it.** The database, through row triggers on `MemoryNodes`, in
  the same transaction as the version. Every writer is covered: the engine,
  maintenance jobs, restores and an older engine still running in a rollout.
  A `TRUNCATE` of `MemoryNodes` empties the table and sends every key back to
  filling, because it is not always the end of the rows: converting a plain
  table to a hypertable, as an installation that gains TimescaleDB later does
  at its next start, copies the rows into chunks and then truncates the table.
- **Two lookups stay indexes**, because readers outside the engine need their
  answer exact: the work journal (`memory_nodes_work_journal_lookup_idx`) and
  the sign-in session (`memory_nodes_auth_session_hash_lookup_idx`).

### What happens at install

Nothing needs an operator. The migration
`20261129040000_memory_lookup_table` creates the tables, the triggers and the
keys, and reads no row, so it is quick. Then, on one node at a time, the lookup
job:

1. drops five indexes nothing needs: the two JSON-search indexes on `metadata`
   and `provenance`, `memory_nodes_work_recovery_idx`,
   `memory_nodes_auth_activity_created_at_idx` and, where an installation has
   it, TimescaleDB's default `MemoryNodes_createdAt_idx`;
2. fills the table for the rows already stored, concept by concept, checks each
   concept once, and marks its keys ready;
3. once every key is ready and every running node has said it reads the table,
   the switch turns on, one way, and every node reads the lookups from the
   table within five seconds;
4. a minute later, drops the 27 lookup indexes the table replaces.

Locally the fill wrote 714,336 entries in 10 seconds. On production the three
lookups on runs read every run version twice, once to fill and once to check:
minutes after the last pod is up. If a step fails, nothing is dropped: keys
that are not ready keep the switch off and reads on the indexes, and the job
logs an error and tries again. A drop waits at most half a second for the
table, because every read and write of it waits behind the drop meanwhile;
when one times out, every drop waits 30 seconds, so a long transaction on the
table (an export, a slow read) costs one short pause per half minute. A drop
that fails for another reason is logged as an error and set aside for ten
minutes, and the job goes on. Once a day the job checks the versions written
in the last two days and repairs any entry that is missing or extra.

Nothing here deletes or rewrites a row of `MemoryNodes`. Every index it drops
can be rebuilt from the rows, and the table can be rewritten from the rows at
any time (below). This work never blocks installing a later release.

**A key added later** is filled the same way, by itself. Its migration inserts
the key as `filling` under a lock of at most five seconds on `MemoryNodes`; the
job fills and checks that concept while its other keys stay ready, and reads
use the new key only once it is ready, so nothing reads it half filled. Key 34,
a run's Work destination (2026-12-08), reads every run version twice, as the
run lookups did at install. Until it is ready, a deployable's run feed reads as
it did before: it walks the owner's runs in every destination, which for a
person whose Work is mostly in MemQL OS can reach the statement timeout. Once
it is ready, the feed reads the deployable's own runs. MemQL OS runs carry no
destination and get no entry.

### Checking an instance

```sql
-- The switch (enabled), when the job first saw it on, the last daily check,
-- and which node holds the job
SELECT enabled, reads_since, checked_at, lease_node, lease_until
  FROM memory_lookup_storage;

-- The keys: filling (the job is writing and checking them) or ready
SELECT state, count(*) FROM memory_lookup_keys GROUP BY state;

-- What is left of the indexes the job drops (none once it has finished)
SELECT indexname FROM pg_indexes
 WHERE schemaname = 'public' AND tablename = 'MemoryNodes'
 ORDER BY indexname;
```

Log lines start `lookup table:`. A dropped index, a drop that waits for the
table and a concept made ready are Info lines; a check that repaired entries is
a Warn line; a drop that failed, and a job paused because a lookup trigger is
missing or disabled on some chunk, are Error lines. Metrics:
`memql_lookup_table_reads` is 1 on a node that reads the table, and
`memql_lookup_table_repairs_total{kind="missing|extra"}` counts entries the
job repaired. Repairs at every daily check mean writes reach `MemoryNodes`
without the triggers, for example from a session that switched triggers off
(`session_replication_role = replica`), and deserve a look. A few during the
fill can be versions deleted or rewritten in place while the check read them,
whose entries it put back; such an entry is never returned.

### Refilling the table

One statement. The job then rewrites those keys' entries from the stored
versions, adding the missing and removing the wrong, checks them and marks them
ready by itself; until it has, those lookups read the whole concept, slow for a
small concept and a timeout for the three run lookups, for the minutes it takes.

```sql
UPDATE memory_lookup_keys SET state = 'filling', generation = generation + 1 WHERE concept = 'v1:calls:room';
```

Leave out the `WHERE` clause to refill every key. Do not empty the table
first: each node goes on reading a key as ready until it next reads the switch
(every five seconds, or a minute after a failed reading), and an emptied key
answers nothing meanwhile. Never turn the switch
(`memory_lookup_storage.enabled`) off by hand: the indexes the lookups would go
back to are gone.

Refill every key after anything that changed `MemoryNodes` without firing its
row triggers, such as a session with `session_replication_role = replica`: its
versions have no entries, so lookups miss them, and the daily check repairs only
the last two days. A refill reads the versions that are stored, so it leaves the
entries of versions that are gone, which an administrative `drop_chunks` leaves
behind. Every candidate is read again, so they are never returned, but they take
space. This removes them and nothing else; narrow it to the range the drop
removed, for example `AND l.created_at < '2026-01-01'`, to read less:

```sql
DELETE FROM memory_lookup l
 WHERE NOT EXISTS (SELECT 1 FROM "MemoryNodes" n WHERE n.id = l.id AND n."createdAt" = l.created_at);
```

If the trigger function ever failed writes, dropping the four triggers
(`memory_lookup_insert`, `_update`, `_delete`, `_truncate` on `MemoryNodes`)
restores writes at once. Within seconds the job sends every key back to
filling, so lookups read whole concepts (slow, never wrong) rather than a table
that misses every row written since, and it pauses with an error until the
triggers are back, from the `CREATE TRIGGER` statements in the migration file.
Then it refills every key by itself. A trigger disabled, or enabled for replica
sessions only, counts as missing.

### Rolling back to an older engine

An engine older than the lookup table, started after the job has dropped the
27 lookup indexes, answers those lookups by reading whole concepts. Rebuild the
indexes first. Each is
`((payload->>'<field>'), concept, id, "createdAt" DESC)`, partial on its
concepts, and the migrations that built them have the exact definitions
(`component/database/2026*lookup_index*.go`); build them one at a time with
`WITH (timescaledb.transaction_per_chunk)` and a `lock_timeout`, as the
migration-lock runbook describes.

### A new lookup

A new lookup is a key of the table, never a new index on `MemoryNodes`:
`TestMemoryNodesCarriesOnlyTheReviewedIndexes` fails the build on an index
outside the 13 reviewed ones. Add the key to `memorynodes.LookupKeys`
(`component/database/memory-nodes/lookup_table.go`) and insert its row in a new
migration that holds `SHARE ROW EXCLUSIVE` on `MemoryNodes` while it does, so no
write in flight misses it. The job fills and checks it by itself.

---

## Closed-chunk compaction

`MemoryNodes` and `SecretMemoryNodes` are append-only hypertables chunked on
`"createdAt"` (`MemoryNodes` in four-week chunks since 2026-11-29, in 7-day
chunks before; see [above](#memorynodes-chunk-interval)), and inserts only ever reach the newest chunk. Space a
`DELETE` frees in a **closed** chunk is therefore reused by nothing and never
returned to the volume: every retention whose window is longer than a chunk
(declared `@retention` TTLs, the work journal's 30 days, pipeline runs) deletes
rows without giving back disk, and so did the October 14 schema conversion,
whose updates shrank rows. Production measured five closed chunks holding about
7.1 GB free, one of them 7.7 GB with 3.3 GB live.

**Deletes in closed chunks return space only through this job.** The nightly
`reclaimClosedChunkSpace` automation (04:20 UTC, on the cron leader, after the
03:20 log and 03:40 work-journal retention) calls the cluster-owner builtin
`closedChunkCompaction`, which rewrites **at most one** closed chunk per night
with TimescaleDB's `reorder_chunk` and then runs `VACUUM (ANALYZE)` on it (a
rewrite does not set the visibility map index-only reads need). No row is
changed: `reorder_chunk` swaps a finished copy in or discards it.

### How a pass decides

1. **Closed chunks only:** the chunk's range ended at least a day ago, and it is
   not compressed.
2. **Measure, once per change.** A pass scans the heap of a chunk that has no
   current measurement, summing `pg_column_size` of every column (a TOASTed
   value's stored size is read off its pointer, not fetched) plus 44 bytes a
   row. At most 4 chunks a pass, none started after 15 minutes, chunks never
   measured first and then the oldest measurement, so none is starved. Measurements
   live in `chunk_compaction_progress` and are reused while the chunk's size and
   its insert/update/delete counter (`pg_stat_user_tables`) still read what they
   read then, for at most 30 days; a retention delete moves the counter, so the
   next pass measures that chunk again.
3. **Worth it:** the chunk would give back at least 256 MiB **and** 30% of its
   size (the automation's arguments; the handler's floors are 16 MiB and 5%).
4. **Room, twice over.** The pass needs room for the chunk's live data plus its
   indexes, twice (the second copy covers a sort spilling to disk). Capacity
   comes from the `database-health` report (the one `clusterStorageStatus`
   reads) when it was observed within 15 minutes; usage is the larger of the
   report's and the live sum of `pg_database_size`. Without a fresh report the
   pass uses `MEMQL_CHUNK_COMPACTION_VOLUME_BYTES`, if set, against the live
   sizes; with neither it rewrites nothing (`room_unknown`), and a real pass
   stops before measuring anything. 5% of the volume is
   treated as unusable (ext4's root reserve). With a fresh report the WAL volume
   must also hold the rewrite's WAL once. Of the chunks that are worth it, the
   pass takes the one giving back most **that fits**: a smaller chunk rewritten
   tonight is room for a larger one later.
5. **Owner:** `reorder_chunk` requires the chunk's owner. The engine's role
   creates `MemoryNodes` in its migrations, so it owns the hypertable and every
   chunk; a pass that finds otherwise answers `not_owner`, naming both roles.
6. **WAL archive keeping up.** A rewrite writes WAL roughly the size of what it
   rewrites, and `database-health` fails above 64 segments awaiting archiving.
   The pass reads `pg_stat_archiver` and the current WAL position (the engine's
   role cannot call `pg_ls_archive_statusdir()`, which needs `pg_monitor`) and
   refuses when more than 4 segments wait, when the archiver's latest attempt
   failed, when segments wait and nothing was archived for 10 minutes, or when
   the backlog cannot be read; a fresh report naming an `archive-*` problem
   refuses too.

### What a rewrite does to readers and writers

`reorder_chunk` copies the chunk while reads carry on, holding an
`ExclusiveLock` that makes a `DELETE` into that chunk wait. The swap at the end
needs an `AccessExclusive` lock; the pass runs with `lock_timeout = 1s`, so a
reader in the way makes the rewrite fail within a second, with the chunk intact,
instead of queueing every later reader behind the swap. A lock timeout is
retried up to three times in a pass, 30 s apart, re-reading the WAL guard
first. A rewrite is bounded at 40 minutes and a pass at 55; anything that ends
a rewrite leaves the chunk as it was, and the chunk then waits a day before the
next attempt, doubling to at most 16 days while it keeps failing. The hourly
declared-retention sweep at `:40` can see one batch end at its own statement
timeout while a long rewrite holds the chunk; it retries the next hour.

A pass takes one extra database connection for its duration, cluster-wide: an
advisory lock admits one pass at a time, and the session is opened on the
direct endpoint without the request pool's statement timeout
([connection budget](db-connection-budget.md)).

### Reading what it did

The builtin answers `{ outcome, reason, detail, chunk, measured, eligible,
room, wal }`. `outcome` is `compacted`, `planned` (a dry run that would
rewrite), `skipped` or `failed`; `reason` names why nothing was rewritten
(`disabled`, `already_running`, `reorder_unavailable`, `no_candidate`,
`room_unknown`, `no_room`, `not_owner`, `wal_backlog`, `wal_unknown`,
`no_reorder_index`, `out_of_time`) or why a rewrite failed (`lock_timeout`,
`statement_timeout`, `cancelled`, `error`). A failure is logged at `WARN`
naming the chunk; a pass that rewrites nothing logs its reason at `INFO`.
`memql_database_chunk_compaction_runs_total{outcome}` and
`memql_database_chunk_compaction_reclaimed_bytes_total` count passes and bytes
given back.

```sql
-- What the passes measured and did, newest first
SELECT chunk, live_bytes, measured_total_bytes, measured_at,
       outcome, failures, attempted_at, compacted_at, detail
  FROM chunk_compaction_progress
 ORDER BY coalesce(attempted_at, measured_at) DESC;
```

### Running it, and stopping it

- **Preview** as a cluster owner: `closedChunkCompaction(dryRun: true)`
  measures, judges room, ownership and WAL, and reports what a pass would do,
  writing nothing (no rewrite, no progress row).
- **Run now:** `closedChunkCompaction()` takes the nightly thresholds by default
  and holds the call until the pass ends. A run started from the automation's
  Run button is bounded at five minutes at most, and a rewrite is only started
  with five minutes of the pass left, so such a run measures and answers
  `out_of_time`; call the builtin instead.
- **Stop the nightly rewrites:** set `MEMQL_CHUNK_COMPACTION_ENABLED=false` in
  the installation's overlay and roll the pods. Each pass then answers
  `disabled`; dry runs still report.
- **Stop a rewrite in progress:** cancel its backend. The statement rolls back
  and the chunk stays as it was:

  ```sql
  SELECT pg_cancel_backend(pid)
    FROM pg_stat_activity
   WHERE query LIKE '%reorder_chunk(%' AND pid <> pg_backend_pid();
  ```

  Restarting the pod running the pass has the same effect within ten seconds
  (the session sets `client_connection_check_interval`).

---

## Related

- [Operator stack + upgrade procedure](../../../deploy/cnpg/README.md) — an
  operator upgrade rolls every database pod; treat it as scheduled maintenance
- [Operand image](../../../deploy/db-image/README.md) — the two-`.so` TimescaleDB
  upgrade choreography and the tag constraint
- [DR runbook](../../internal/ops/dr-runbook.md) — recovery from the object store
- [TimescaleDB licence compliance](../../internal/ops/timescaledb-license-compliance.md)
  — why Community edition, and the positioning it obliges
