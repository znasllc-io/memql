---
title: Disaster recovery runbook (deployment-v2 Phase 5, #703)
audience: ops
status: stable
area: ops
sinceVersion: 0.9.0
owner: znas
---

# Disaster recovery runbook (deployment-v2 Phase 5, #703)

Rehearsed recovery for the MemQL + product stack on AKS. Three independent
recovery domains — **deploy/config**, **secrets**, **database** — each with a
rehearsal you can run on staging without risk, and a fourth path for when the
cluster, or the cluster and the vault, are gone: **rebuilding from a recovery
bundle** (section 4).

> Convention: rollback is **`git revert` + reconcile**, never imperative
> `kubectl rollout undo` (deployment-v2 Phase 1, #699). Argo CD (Phase 2)
> reconciles; the digest overlay is the source of truth.

## 1. Deploy / config rollback (git revert)

A bad release (regression, failed gate) is recovered by reverting the overlay
commit; Argo CD reconciles the previous digests back.

**Rehearsal (staging, safe):**
```bash
# Pick the previous good overlay commit:
git log --oneline -- deploy/k8s/overlays/cloud
# Revert the bad change and push; Argo reconciles (or apply manually pre-Argo):
git revert --no-edit <bad-commit> && git push
# Verify convergence:
scripts/deploy/drift-check.sh --live     # -> converged
```
Recovery time = one reconcile cycle. No image rebuild, no `rollout undo`.

`scripts/deploy/revert-overlay.sh` (`--overlayPath=`, `--toDeploymentId=`,
`--dryRun=`; refs #2222/#2221) is the owner-gated, automation-driven
alternative for the same rollback placement step -- it restores an overlay's
pinned digests to a prior deployment id under the capability-script contract,
without a human running the `git revert` by hand.

Under a progressive Rollout (Phase 3), a failed `AnalysisRun` **auto-aborts** to
the stable ReplicaSet — recovery is automatic and needs no human step.

## 2. Secret recovery (Key Vault → ESO)

The master key + operator key + identity signing seed + DSN live in **Key Vault**
(`kv-<install>`); External Secrets (Phase 5) reconciles them into
`memql-secrets`. Losing the in-cluster Secret is recovered by re-sync, not by
hunting for the values.

**Rehearsal (staging — do in a window; pods re-read on restart):**
```bash
# Simulate loss of the in-cluster Secret material (ESO restores it):
kubectl -n memql annotate externalsecret memql-secrets force-sync=$(date +%s) --overwrite
kubectl -n memql get externalsecret memql-secrets -w        # -> SecretSynced
# Confirm the keys are present (not the values):
kubectl -n memql get secret memql-secrets -o jsonpath='{.data}' | tr ',' '\n' | sed 's/:.*//'
```
If ESO is unavailable, the manual fallback is DEPLOYMENT_STRATEGY §4 (re-seal →
`az keyvault secret set` → `kubectl patch`). **Key Vault is the durable source**;
the cluster Secret is a cache.

> Signing-key compromise: rotate the Ed25519 seed (re-seal into the envelope,
> push to Key Vault, roll identity). This invalidates every outstanding JWT of
> every class — clients re-auth. See identity-service.md + service-account-jwt.md.

## 3. Database recovery (self-hosted CloudNativePG)

The database is **self-hosted CloudNativePG** (epic memql#3842), with continuous
WAL archiving and nightly base backups to Azure Blob. Recovery is a **new
Cluster bootstrapped from the object store** — never an in-place operation on
the damaged one, which is what makes it safe to attempt while the incident is
still being understood.

> This section replaced a Tiger Cloud console/CLI procedure. The mechanism is
> now entirely in-cluster and declarative, so the recovery path and the drill
> are the same manifests with different names.

### What recovery looks like

```yaml
# A NEW Cluster. The damaged one is left alone -- it is evidence, and it may
# still be serving reads.
apiVersion: postgresql.cnpg.io/v1
kind: Cluster
metadata:
  name: memql-db-recovered
  namespace: memql
spec:
  # Take over what the damaged Cluster has of these: imagePullSecrets,
  # walStorage, tablespaces, postgresql.parameters, resources, affinity,
  # enablePDB. The recovery itself needs the parameters: it halts for good where
  # max_connections, or a limit like it, was raised after the backup and this
  # Cluster does not have the higher value. Do not take serviceAccountTemplate:
  # the API refuses it beside serviceAccountName.
  instances: 3
  imageName: <the SAME image the source ran>
  # The store trusts one identity, the damaged server's. Its ServiceAccount and
  # this label are what let the new pods read the backups.
  serviceAccountName: memql-db
  inheritedMetadata:
    labels:
      azure.workload.identity/use: "true"
  postgresql:
    shared_preload_libraries: [timescaledb]
  storage: { size: <no less than the damaged server's> }
  # NO WAL ARCHIVER while recovering -- see the warning below.
  plugins: []
  bootstrap:
    recovery:
      source: origin
      # Omit recoveryTarget to restore to the LATEST available point.
      recoveryTarget:
        targetTime: "<the moment before the damage, as in 2026-08-16T04:30:00Z>"
  externalClusters:
    - name: origin
      plugin:
        name: barman-cloud.cloudnative-pg.io
        parameters:
          barmanObjectName: memql-db-backup
          serverName: <the series the damaged server archived into, see below>
```

**Read the series' name; never assume it.** The store keeps one series of
backups per server name (`serverName`; section 4 calls it an archive
generation). A server rebuilt under the same Cluster name must archive into a
new one, and the old series stays in the store, complete. Restore that by
mistake and nothing fails: you get a healthy database that ends on the day the
old series did. Take the name from the first of these you still have:

1. The damaged Cluster: `serverName` of the plugin that has `isWALArchiver`.
   When that plugin names none, the series is called after the Cluster,
   `memql-db`. When no plugin has `isWALArchiver`, the Cluster says nothing about
   the series: take the next source.

   ```bash
   kubectl -n memql get clusters.postgresql.cnpg.io memql-db \
     -o jsonpath='{.spec.plugins}{"\n"}'
   ```

2. The instance's repository, where the database Cluster has the same plugin.
3. The `RESTORE.md` of a recovery bundle (section 4).
4. The store's own record. It lists every series with the time of its last
   backup; the live one is the newest:

   ```bash
   kubectl -n memql get objectstores.barmancloud.cnpg.io memql-db-backup \
     -o jsonpath='{.status.serverRecoveryWindow}{"\n"}'
   ```

**If the damaged Cluster no longer exists**, its ServiceAccount went with it, and
a Cluster that names that account does not start. Give the new Cluster the old
name, `memql-db`, and leave out `serviceAccountName`. Take over
`serviceAccountTemplate` instead, from the instance's repository: the operator
then makes the account again, with the identity the store trusts. A recovery
bundle has this Cluster ready to apply (section 4).

> **The recovered cluster must not archive into the store it was restored
> from.** Given the Barman plugin as its WAL archiver it will write its own
> timeline into the same object store, and the corruption is invisible until the
> *next* recovery picks the wrong one. Bring it up with `plugins: []`, confirm
> the data, and only then attach an archiver — pointed at a fresh
> `serverName`, or after the old cluster is retired.

Then:

1. **Verify before you switch.** `psql` into the recovered primary and confirm
   the critical schema (`"MemoryNodes"`, `automation_execution_claims` — the
   #657 `/readyz` assertion) and the continuous aggregates
   (`timescaledb_information.continuous_aggregates`), plus a row count that
   matches expectations, and a newest row (`max("createdAt")` in
   `"MemoryNodes"`) from the day you expect. A database that accepts connections
   is not a restored database, and a complete one can still be the wrong one.
2. **Swap the DSN** in Key Vault (`memory-nodes-database-dsn`) to the recovered
   cluster's `-rw` Service; ESO propagates it.
3. **Roll the mesh, identity first** — pods read their environment once, at
   start: `kubectl rollout restart deploy/identity -n <ns>` then the rest.
4. **Confirm** `/readyz` is green across the mesh.

On an installation whose secrets are seeded directly, update both
`MEMQL_DATABASE_DSN` and `MEMORY_NODES_DATABASE_DIRECT_DSN` in `memql-secrets`,
preserving the credentials and connection options. The direct connection must
point at the recovered primary even when the application connection uses a
pooler. Routine `make secrets` preserves the stored pair; it refuses a partial
or unreadable pair before making changes. Only a new installation, or an
existing Secret with neither field, receives the default database destination.
Keep the damaged Cluster until its later data has been assessed, and verify a
new base backup plus continuous archiving under the recovered server's name.

**Before you delete the damaged Cluster, cut the recovered one loose from it.**
The recovered server runs under the damaged server's ServiceAccount, and reaches
the store by the permission the plugin gave that server. Both belong to the
damaged Cluster, so Kubernetes deletes them with it. The recovered server would
go on answering, but archive nothing from that moment, and not start again the
next time its pod restarts.

```bash
# The account stays when the damaged Cluster goes.
kubectl -n memql patch serviceaccount memql-db --type=json \
  -p '[{"op":"remove","path":"/metadata/ownerReferences"}]'
# It may use the store for the recovered Cluster. The plugin gives that right
# only to an account named after the Cluster.
kubectl -n memql create rolebinding memql-db-recovered-store \
  --role=memql-db-recovered-barman-cloud --serviceaccount=memql:memql-db
```

After the deletion, look at `pg_stat_archiver` on the recovered primary once
more: `last_archived_time` must move on and `failed_count` must not. No alert
tells you: they watch the pods of `memql-db` only
(`deploy/k8s/monitoring/podmonitor-database.yaml`).

### Point-in-time recovery

`recoveryTarget.targetTime` restores to any moment inside the retention window
(**30 days** in staging and production). Continuous WAL archiving is what makes
that continuous rather than a nightly granularity.

**Retrieval from Cool-tier Blob is ~$0.01/GB**, which is stated here so nobody
economises on drills. The cost of a rehearsal is rounding error against the cost
of discovering the restore path is broken during an incident.

### Before the drill: prove there is something to restore

```bash
make db-backup-verify ACCOUNT=<storage-account>
```

It asks the live server which series it archives into, as the drill does, and
reports how old that series' newest base backup and newest log file are. So
`kubectl` has to point at the live server. If the server it finds archives into
another account or container, the check stops and names both. After a recovery
the live server has another name: give it as `CLUSTER_NAME`. When the Cluster is
gone, take the series' name from one of the other sources above and give it as
`SERVER=<series>`; the check then needs no cluster. If the store's address ends
in a folder, that comes first: `SERVER=<folder>/<series>`. When there is nothing
under the name, the check says what the container holds instead.

A restore drill that fails because **no backup was ever written** looks, from
the transcript, very like a broken restore path — and the two need completely
different fixes. Settle it first. This check reads the container rather than the
configuration, which is the distinction that matters: an `ObjectStore` reports
whether it parsed, never whether a byte was written, and one live instance ran
its whole life with a valid-looking one and an empty container (memql#4460 →
memql#4468).

A base backup counts once its data is complete. An attempt that failed leaves
only its `backup.info`, and that does not count. (Above 100 GB the data comes in
parts, and the first part of a failed attempt does.) The backup also needs the
log written while it was taken: the check fails when the archive has no log at
all, and warns when the newest log file is older than the newest base backup. It
opens no file, though, so a check that passes does not replace the drill.

It also refuses to guess. Azure storage RBAC is **data-plane**, so subscription
Owner grants no read on blobs; a refused listing exits 3 saying so, rather than
reporting a missing backup.

There is no Prometheus equivalent, deliberately —
`cnpg_collector_last_available_backup_timestamp` and its siblings do not update
under plugin-based backups (CNPG v1.26 deprecation), which is the mode we run
in, so they are pinned at zero here.

### Rehearsal — scripted, and safe by construction

```bash
make db-restore-drill
```

`scripts/deploy/db-restore-drill.sh` restores the live server's backups into a
**temporary copy**, asserts the restored data is current and genuinely usable,
reports the measured RTO, and removes the copy — including on failure, unless
`KEEP=1` is passed for a post-mortem. It reads the store, the series, the image,
the disk size and the identity from the live Cluster. It never changes the live
server and never repoints a DSN. After a recovery the live server has another
name, so give it: `make db-restore-drill CLUSTER_NAME=memql-db-recovered`.

The copy runs in the live server's namespace as `<cluster>-drill`, under the live
server's ServiceAccount, because the store trusts no other. It is a second copy
of all the data, so a NetworkPolicy lets nobody but the CloudNativePG operator
connect to it, from before its first pod until after its last. A cluster without
a network policy engine (AKS as `azure-provision.sh` creates it) ignores that
rule, and the copy is then as reachable as the live server.

The scheduler picks the copy's machine, and it may well pick one that runs the
live services. To keep the copy off those, give the label of other nodes and its
value:

```bash
make db-restore-drill NODE_POOL=example.com/pool=spare
```

The copy then runs on nodes with that label and on no others, past a taint of the
same key and value. It also waits for a pool that starts its machines on demand;
that wait counts towards the time limit (`TIMEOUT`, 1800 seconds) and towards the
measured RTO. When no node takes the copy in time, the drill fails with that
reason (code 4), because it has learned nothing about the backups. The result
names the node the copy ran on, because the RTO depends on it.

Several installations can share a server, and nothing in its Cluster lists their
databases. So the drill looks in the copy, checks every database that has a
critical table, and fails if one of them does. `DATABASE=example` checks that one
alone, which then has to be there.

It asserts, the last three for each database it checks:

| Assertion | What it catches |
|---|---|
| the last completed backup is no older than 26 hours (`MAX_AGE_HOURS`) | backups that **stopped**, or a server that was replaced. Everything below would pass, on old data. A point-in-time drill skips this one |
| the cluster reaches Ready from a recovery bootstrap | the restore path itself. **This is the measured RTO.** |
| the copy is the live server's database and holds that backup to its end | an **old series**, or one with a gap: a complete and healthy database of some earlier day |
| the critical schema is present | a database that answers connections but would fail `/readyz` |
| the continuous aggregates survived | TSL-only objects — exactly what a restore onto the wrong image loses while everything else looks fine |
| the rows can be counted, and their number is reported | a table that cannot be read, and an **empty-but-valid** restore, which a schema check alone waves through. No rows at all is a warning, because a new server has none |

The drill cluster carries `plugins: []` for the reason in the warning above: a
routine drill must not be able to pollute the backups it exists to validate.

### Schedule it

**Quarterly, minimum**, and after any change to the backup path (a new storage
account, an operator upgrade, a credential rotation). A backup's existence
proves nothing; its restore proves everything — and the interval between drills
is exactly how stale your belief about recoverability is allowed to get.

The drill emits a single JSON envelope on stdout, so a CI schedule or a cron
automation can consume it directly and alert on `ok: false`.

## 4. Rebuilding from a recovery bundle

Sections 2 and 3 assume pieces survive: Key Vault for the Secrets, the cluster
for the Secrets that live only there. The recovery bundle covers losing them.
Every night, ten minutes after the database backup, the CronJob
`memql-recovery-bundle` (`deploy/k8s/components/recovery-bundle`) writes one
sealed file beside the backups: every Secret of the captured namespaces except
the master key, the restore configuration (vault mappings, the database Cluster
and its backup store, the GitOps Applications and their revisions), an
inventory of operator versions and engine digests, the backup it pairs with,
and a digest of every value. Only the master key opens it; the operator guide
is [`docs/public/operate/recovery-bundle.md`](../../public/operate/recovery-bundle.md).

**Before anything: the master key, offline.** The bundle is worth nothing
without it, and the master key is the one thing a bundle never holds. Keep it,
and every retired key for 90 days after a rotation, labelled with its
fingerprint.

**The order.** `open` writes a `RESTORE.md` filled in with the bundle's own
values; follow it. In short:

1. Download a bundle from the backup account's `memql-recovery-bundles`
   container (or the off-site bucket), and open it on an encrypted volume:

   ```bash
   docker run --rm -i --user "$(id -u):$(id -g)" -v "$PWD:/work" \
     <registry>/memql-bff:<version> recovery-bundle open \
     --in=/work/<bundle>.mrb --key-file=/work/master.key --out=/work/restore
   ```

2. A cluster with the operators at the recorded versions, the workload
   identities and federated credentials RESTORE.md lists, and DNS.
3. The namespaces, then `kubectl create -R -f secrets/cluster-only/` and
   (optionally) `secrets/certificate/`; `secrets/key-vault/` only if Key Vault
   is lost, then refill the vault from the list RESTORE.md gives.
4. **The database, before any GitOps sync**: create `database/`, wait for
   Ready, run the section 3 verification, then record the new archive
   generation (a new `serverName`, the new Cluster UID) in the instance
   repository before the archiver is attached. A sync first re-enables
   archiving into the old server name, which is the September 15 outage.
5. GitOps: Argo CD at the recorded version, its repository Secrets, then the
   AppProjects and Applications at the recorded revisions, then sync.
6. Verify: `memql recovery-bundle check --manifest=manifest.json` as a one-off
   Job in the rebuilt cluster (it fails on a `cluster-only` Secret missing or
   different), compare the images with the inventory, and delete the opened
   directory.

**Rehearsing it.** `make recovery-bundle-drill DIR=<opened dir>` applies every
file of the tree to a throwaway k3d cluster holding only the operators' CRDs
(so nothing acts on it), runs `check --strict` there and deletes the cluster.
It proves the files apply and every Secret comes back byte for byte; restoring
the data stays the section 3 drill's job. A drill run on 2026-11-28 against a
night sealed by the component's own CronJob in a throwaway cluster (real CRDs,
real RBAC, the emulator as its store) passed with 44 CRDs, 7 Secrets and 17
objects.

**Knowing the bundles are there.** The ConfigMap
`memql-recovery-bundle-status` records every night. An installation's health
check reports `lastSuccessAt` older than 26 hours, a key that is not the
expected one, and an off-site copy older than 8 days, outside the database's
own verdict, so a broken bundle job never blocks the release that fixes it.

## Recovery objectives (staging targets; tighten for prod)

| Domain | Mechanism | RTO (target) | RPO |
|---|---|---|---|
| Deploy/config | git revert + reconcile / Rollout auto-abort | minutes | 0 (git) |
| Secrets | ESO re-sync from Key Vault | minutes | 0 (KV durable) |
| Database — **instance loss** | CNPG promotes a replica | **seconds**, measured by `make db-failover-litmus` | 0 for committed writes |
| Database — **zone loss** | promotion within the surviving zones; no restore | seconds | 0 for committed writes |
| Database — **data loss / corruption** | new Cluster from the object store + PITR | measured by the restore drill; scales with data size | **≤ 5 min** (continuous WAL archiving; tighter with `archive_timeout`) |
| Secrets and configuration — **cluster or vault lost** | the nightly recovery bundle, opened with the offline master key (section 4) | hours: a rebuild by RESTORE.md, the database restore inside it | **≤ 24 h** for Secrets (one bundle a night; a Secret changed since the last bundle comes back at its earlier value) |

The database now has **three** rows rather than one because it now has three
distinct failure modes with three different answers. Conflating them is how an
instance loss gets treated as a restore — turning a seconds-long promotion into
an hours-long recovery for no reason.

## Pre-prod checklist

- [x] §1 git-revert rollback rehearsed on staging (#712). `aks-rollback.sh --to`
      prints the revert; a scratch revert restored prior pinned digests
      (`drift-check --rendered` OK). The progressive-Rollout **auto-abort** path
      was also proven live: a failed deploy-gate auto-rolled-back to the stable
      color with zero human step and zero dropped streams.
- [x] §2 ESO secret re-sync rehearsed (#712). Forced `force-sync` on the
      `memql-secrets` ExternalSecret -> `SecretSynced`; the Secret recovered
      **byte-identical** from Key Vault (sha256 match) -- KV is the durable source.
- [x] §3 Tiger PITR fork rehearsed (#712) -- **superseded**. Kept as the record
      of the last rehearsal on the managed service: the fork came up `READY`
      with both critical-schema tables present and 77,945 `MemoryNodes` rows
      intact. That mechanism no longer exists; the rows below replace it.
- [x] §3 CNPG restore drill SCRIPTED and proven (memql#3849). The drill restores
      the latest backup into a scratch namespace, asserts the critical schema,
      the continuous aggregates and a non-zero row count, reports the measured
      RTO, and tears down. Exercised end to end against a real cluster with real
      backups; the source cluster's archiving was confirmed unaffected
      afterwards, which is the property `plugins: []` on the drill cluster
      exists to protect.
- [x] §3 the drill restores the series the live server archives into, and passes
      on no other (2026-12-22). It had taken the Cluster's name for the series, so
      after a rebuild it restored the database before the live one, and passed.
      Both shown on a local cluster with the real operator and plugin and an
      emulated store: the old drill passed on the old series; this one restored
      the live one in 37 s, refused the old one, and left nothing behind.
- [x] §3 the drill runs its copy on the nodes it is given, and checks every
      database of a shared server (2026-12-22). It had asked only the first
      installation's, so once that was dropped it failed on good backups. Shown
      on a local cluster of two nodes: the copy ran on the tainted one it was
      given, the drill passed after the first database was dropped, and a label
      that no node has was reported as that.
- [x] §3 CNPG failover proven (memql#3850). `make db-failover-litmus` killed the
      primary of a two-instance cluster: promoted in **2s**, the write committed
      before the kill survived, and both instances were back at **17s**.
- [x] §3 recovery from **real Azure Blob backups**, by hand (2026-12-22): a
      nightly backup of a live 18 GB server, restored beside it with a manifest
      like the one above and rolled forward through 21 hours of log. It answered
      after **9 min 13 s** and matched the live database in every table.
- [ ] The restore **drill** run against real Blob backups, and its timings
      recorded here. The script is ready; `NODE_POOL` keeps its copy off the
      machines of the live services.
- [ ] Quarterly drill scheduled (CI schedule or cron automation consuming the
      drill's JSON envelope and alerting on `ok: false`).
- [ ] Prod RTO/RPO targets agreed with the owner; prod Key Vault + the 30-day
      Blob retention window confirmed against the table above.
- [x] §4 recovery bundle drilled locally (2026-11-28): a night sealed by the
      component's CronJob in a throwaway cluster, opened with its key, applied
      to a CRD-only cluster, `check --strict` passing; a changed byte and a
      wrong key both refused with nothing written.
- [ ] §4 the first production bundle opened with the owner's OFFLINE master
      key and drilled (`make recovery-bundle-drill`, `"pass":true`), and only
      then `--expect-key-fingerprint` committed: the proof that the key held
      offline opens what the installation writes.
- [ ] §4 the weekly off-site copy seen in the second provider's bucket, with
      its 90-day lifecycle rule.
