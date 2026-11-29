# Recovery bundle: a nightly sealed copy of what a rebuild needs

Design record, 2026-11-25. Status: approved by the owner 2026-11-25, with the
calls marked "my call" below; built (the engine half, 2026-11-28: the
subcommand, the component, the Azure capability, the restore drill and the
docs). Production wiring and the first real bundle wait for the release that
carries it. Where the build departed from this record, the record now says so:
the component is composed by the local overlay only (section 8), and the
default `check` mode fails only on `cluster-only` Secrets (section 7).
Builds on the disaster recovery runbook (`docs/internal/ops/dr-runbook.md`)
and the `cnpg-db` component (`deploy/k8s/components/cnpg-db/README.md`).
Production is the first installation to use it; its facts are in memql-znas
`docs/instance.md` and `docs/database-reliability.md`.

## Intent

An installation's database is backed up every night and its write-ahead log
is archived continuously, so its data can be restored to any moment in the
last 30 days. The data is not everything a rebuild needs. To stand the
installation up again you also need every Secret it runs with, the
configuration that ties the pieces together (which Key Vault entry feeds which
Secret key, the database and its backup store, the GitOps Applications and the
exact versions they pin), and a way to check that what you rebuilt matches
what ran.

Today that material lives in three places that can each be lost: Key Vault,
the cluster itself (several Secrets exist nowhere else), and git. On
2026-11-25 the owner asked what a full recovery needs and was given a
hand-made offline copy of all of it. This design makes that copy automatic.

Every night, right after the database backup, the installation writes one
sealed file, a **recovery bundle**, beside its backups, kept as long as the
backups are. Only the master key (`MEMQL_MASTER_KEY`) opens it. The owner
keeps the master key offline, so the master key alone recovers everything, and
a bundle on its own is unreadable, which is what makes it safe to store next
to the backups. A restore command turns the master key and a bundle into
manifests ready to apply, with a checklist in the right order.

## The owner's decisions

Taken before this conversation (the task that started it, 2026-11-25):

1. Every night, right after the database backup, write a bundle beside it in
   the same backup storage with the same retention.
2. The bundle holds every Secret the installation runs with, including the
   ones that exist only in the cluster, plus the restore configuration
   (secret-store mappings; the database Cluster, its backup ObjectStore and
   schedule; the GitOps Applications and pinned versions) and fingerprints.
3. Every Secret is included EXCEPT the master key. The bundle is sealed so
   only the master key opens it, with a key derived from the master key (HKDF
   with a fixed context string) and an authenticated cipher.
4. A restore path ships too: it takes the master key and a bundle and writes
   apply-ready manifests.
5. The mechanism is generic (the engine is product-neutral), and production is
   its first user.
6. Sealing to a public key whose private half only the owner holds was heard
   and set aside: recorded below as the stronger option, not the default.

Taken in this conversation (2026-11-25), one at a time:

7. **The approach**: an engine command, `memql recovery-bundle`, whose `seal`
   half runs nightly as a CronJob from a new engine component and whose `open`
   half runs anywhere Docker runs ("Yes, this way").
8. **The copy outside Azure**: once a week the job also copies the newest
   bundle to a bucket at a second provider, with a key that can add files but
   not delete them, kept 90 days by the bucket's own rule ("Second
   provider"). The same bucket can later hold a copy of the database
   backups; that is not part of this work.
9. **The Azure grant**: the job gets its own managed identity, which can write
   only to a new container, `memql-recovery-bundles`, in the same backup
   storage account. The one job that reads every Secret then cannot touch the
   database backups ("Its own identity").
10. **How thorough the restore test is**: once production writes its first
    real bundle, open it on the owner's Mac with the master key, apply every
    Secret and object it produces into a scratch local cluster, and check
    every fingerprint matches. Restoring the data itself stays covered by the
    existing restore drill ("Open and apply locally").

The choices marked **(builder's call)** or **(my call)** below were not the
owner's; they are proposals he can correct.

## Goals

- A bundle is written every night after the database backup, automatically,
  and the night is recorded where the existing health check can tell the
  owner when one is missed.
- The bundle is complete for a rebuild of the installation's credentials and
  configuration: every Secret in the installation's namespaces, each one left
  out listed by name with the reason, so "everything" is checkable.
- Nothing but the master key opens a bundle, and the master key itself is
  never in one.
- A restore works without the installation, without Azure and without a MemQL
  checkout: the engine image is public on GHCR, and the file format is
  documented well enough to open with standard tools.
- Every bundle is proven readable the night it is written: the job reads the
  file back and opens it.
- Any installation can compose it; production is wired as the first.

## Non-goals

- Restoring data. The database comes back from the CNPG backups
  (`dr-runbook.md` section 3). The bundle names which backup it pairs with and
  generates the recovery Cluster manifest; it does not hold rows.
- Replacing `memql backup export`, which is a portable logical copy of graph
  rows. Different job; both docs say how they differ.
- A copy of the database backups outside Azure (decision 8 leaves room for it
  later).
- Reading Key Vault directly. The bundle holds what the cluster runs with; a
  vault entry no Secret consumes (today `memql-hetzner-cloud-token`) is not in
  it. **(my call)**: reading the vault would need a second Azure grant for a
  job that already holds everything the installation uses.
- Rotating the master key. The engine has no rotation procedure; this design
  only says what rotation means for bundles.
- Object stores other than Azure Blob for the primary copy. The job refuses
  any other ObjectStore backend by name.

## Anti-goals: what would make this a failure even if it ran

- A bundle that carries the master key, in any encoding, anywhere.
- Plaintext secrets on disk or in logs at any point of a nightly run.
- A job that silently stops: a bundle nobody can prove was written last night
  is the failure this repository keeps meeting (an empty backup container that
  looked fine for its whole life, memql#4468).
- A restore path that re-creates the September 15 outage: a recovered
  database archiving into the old generation's server name.
- A job whose permissions let it damage what it protects: it must not be able
  to delete or overwrite the database backups, write any Secret, or change
  any object it reads.
- Anything that needs the owner to remember a step every night or every week.

## Constraints

- **Product-neutral engine.** No installation's names in engine code or
  manifests (`TestEngineIsProductNeutral`). Production's values live in
  memql-znas.
- **Positioning.** Public docs describe the storage layer precisely and never
  call MemQL a database (`TestNoDatabaseProductClaims`).
- **No client-go.** The workspace has no `k8s.io` dependency on purpose; the
  engine reaches the Kubernetes API over plain HTTP with the pod's own token
  (`component/deploycontrol.ClusterAPI`, see the reasoning in
  `component/deploycontrol/k8sapi.go`). This job does the same.
- **Every engine binary.** Like `pipeline-deadline-priority` and `dsl-fetch`,
  the subcommand needs no database, mesh or node boot, so it is in every node
  binary with no build tag.
- **Environment parity.** The local cluster composes the same component;
  only values differ (the storage emulator's connection string, a 7-day
  retention, no off-site copy). No `if env == ...` branch: the credential mode
  is read from the ObjectStore, which already differs by value.
- **Production's AppProject.** `AppProject/memql` permits the namespaces
  `memql`, `memql-pipelines`, `memql-build-system` and `argocd`, and the
  cluster kinds `ClusterRole` and `ClusterRoleBinding` among others. A
  RoleBinding in any other namespace (`cert-manager`, say) cannot be synced
  without widening the project, which is applied by hand from upstream.
- **Release path.** The job runs the engine image, so production gets it
  with the first release cut after this lands (0.31.41 is being released
  while this is written and does not carry it). Releases are cut by the owner
  in MemQL OS; production syncs by hand.
- **Never print a Secret value**, in code, tests, logs or while building this.

## Approaches considered

| Approach | Verdict |
|---|---|
| **A. Engine command plus engine component.** `memql recovery-bundle seal` as a nightly CronJob in a new kustomize component any installation composes; `open` and `check` for the restore. | **Chosen** (decision 7). Reusable by every installation, tested in the engine's own suites, restore runs from the public image. Cost: reaches production only with the next release. |
| B. A script in memql-znas only (bash or Python in a stock kubectl + az image), restore by a documented script. | Rejected: serves no other installation, sits outside the engine's tests, and the restore then depends on tool images that must still be found during a disaster. |
| C. Inside the engine's own pods (a cron automation on the bff's cron leader). | Rejected: gives the most exposed, always-running pods read access to every Secret in the namespace and in `argocd`. |
| D. A third-party tool (Velero, for example). | Rejected: seals with its own repository key, not the master key, so decision 3 cannot hold; and it is a new operator to install and recover. |

## Design

### 1. Overview

```
03:00  ScheduledBackup memql-db-nightly  -> Backup (6-12 min)
03:10  CronJob memql-recovery-bundle     -> memql recovery-bundle seal
         wait for that night's Backup (up to 2 h, reading no Secret yet)
         read Secrets + objects + inventory     (Kubernetes API, read-only)
         seal with HKDF(master key) + AES-256-GCM, in memory
         write   <account>/memql-recovery-bundles/<name>   (never overwrite)
         read it back, compare SHA-256, open it, re-check every fingerprint
         delete bundles past retention (never the newest 7)
         weekly: PUT a copy to the second provider (add-only key)
         record the night in ConfigMap memql-recovery-bundle-status
database-health (every 5 min, memql-znas) reads that ConfigMap -> Discord

Restore (anywhere Docker runs):
  docker run ... ghcr.io/znasllc-io/memql-bff:<version> recovery-bundle open
    --in=<bundle> --key-file=<master key> --out=<dir>
  -> secrets/, objects/, database/recovery-cluster.yaml, RESTORE.md, manifest.json
  memql recovery-bundle check   (in the rebuilt cluster) -> every fingerprint matches
```

Four subcommands, one engine package, one kustomize component, one Azure
capability script:

- `memql recovery-bundle seal`: the nightly run (section 4).
- `memql recovery-bundle open`: bundle plus master key to apply-ready files
  (section 7).
- `memql recovery-bundle check`: compares a cluster's Secrets with a bundle's
  fingerprints without printing a value (section 7).
- `memql recovery-bundle key-fingerprint`: prints a key's fingerprint, to
  check an offline copy (section 2).
- `deploy/k8s/components/recovery-bundle/`: the CronJob, its ServiceAccount and
  its grants (section 8).
- `scripts/deploy/recovery-bundle-azure.sh`: the container, identity, grant and
  federation in Azure (section 5).

### 2. What a bundle holds

#### Secrets

The job lists every Secret in the namespaces it is given (`--namespaces`,
default: its own namespace). Production gives `memql,argocd` **(my call)**:
`memql-pipelines` holds only pipeline-run markers (614 today), and
`cert-manager` holds two ACME account keys and a webhook CA that cert-manager
recreates on its own, and a binding there is outside the AppProject.

Every Secret is included except these, and each one left out is recorded by
namespace, name and reason:

| Left out | Why |
|---|---|
| type `kubernetes.io/service-account-token`, `bootstrap.kubernetes.io/token`, `helm.sh/release.v1` | the cluster mints them; restoring one is wrong |
| a controller `ownerReference` whose kind is not `ExternalSecret` | its owner recreates it: CNPG's `memql-db-ca`, `memql-db-server`, `memql-db-replication`; an operator's webhook certificate |
| a name matching `--exclude=<namespace>/<glob>` | an installation's own noise; production sets none |

A Secret owned by an `ExternalSecret` is kept: it is Key Vault's copy, and
the vault can be lost too.

Each included Secret carries a **class**, which decides where `open` puts it
and when the checklist applies it:

| Class | Rule | Restore |
|---|---|---|
| `key-vault` | owned by an ExternalSecret, or the target of a `Merge` ExternalSecret | let External Secrets recreate it while Key Vault exists; apply it only when the vault is lost |
| `certificate` | carries `cert-manager.io/certificate-name` | optional: applying it skips re-issuance and ACME rate limits |
| `cluster-only` | everything else | always apply; these exist nowhere else |

For a `key-vault` Secret the bundle also records, per key, which vault entry
feeds it or that a template in git does (read from the ExternalSecret specs),
so a lost vault can be refilled by name. In production today all 27 keys of
`memql-secrets` come from 21 vault entries or from template literals in
`github-connect.yaml`.

Production's `cluster-only` set today: `memql-calls-media`,
`memql-installation-registry`, `memql-installation-verifier`, `memql-ca`,
`memql-ca-issuer`, and in `argocd` the repository and renderer Secrets
(`memql-engine-repository`, `memql-product-repo-creds`,
`memql-product-repository`, `repo-instance`, `memql-installation-renderer-ca`)
plus ArgoCD's own (`argocd-secret` and its siblings).

The `kubectl.kubernetes.io/last-applied-configuration` annotation is dropped
from every captured Secret: it repeats the data, and it is one more place the
master key could hide.

#### The master key

The job reads the master key from the Secret and key it is given
(`--master-key=<namespace>/<secret>/<key>`, default
`<own namespace>/memql-secrets/MEMQL_MASTER_KEY`) through the same API read,
never through an environment variable or a mounted file, so nothing in the
pod spec shows it. It must decode to 32 bytes from 64 hex characters, the
rule `component/secret` already enforces.

Then the job looks for the key **by value**, in every captured byte: each
Secret value, every label and annotation, and every captured object. It looks
for the raw 32 bytes, the hex form in either case, base64 of the raw bytes
(standard and URL alphabets, padded or not), and base64 of the hex string
(which is how a Secret's own `data` field and an applied manifest spell it).

- A whole Secret value equal to the key is **withheld**: the value is not
  written, and its place (namespace, Secret, key) is recorded. `open` writes
  the key back into every recorded place.
- The key found anywhere else, inside a longer value, an annotation or an
  object, **stops the run**: no bundle is written, and the status names the
  place. A bundle that carries the key is worse than none, and the owner fixes
  that Secret.

**Is it the key the owner holds?** **(my call)** The nightly proof opens each
bundle with the key that sealed it, so it cannot notice the cluster's key
changing: a re-seeded Secret, a replaced vault entry or an unrecorded rotation
would leave every bundle passing every check and none of them openable with
the owner's offline key (blind overwrites of this key have happened before,
`scripts/k3d/seed-secrets.sh` cites #2958). So an installation declares the
fingerprint of the key its owner holds, `--expect-key-fingerprint=<16 hex>`, a
value that is safe to commit. On a mismatch the job still seals with the
cluster's key (that key may be the right one), flags
`master-key-not-the-expected-one`, and retention keeps the newest seven bundles
sealed with the expected key whatever their age (section 4), so the last
bundles the owner can open are never deleted while the mismatch stands. With
no expected fingerprint configured the status says
`expected-key-fingerprint-unset`. `memql recovery-bundle key-fingerprint
--key-file=-` prints a key's fingerprint, so the owner can check his offline
copy against the value the job reports.

#### Objects

Captured as manifests with server fields removed (`uid`, `resourceVersion`,
`generation`, `creationTimestamp`, `managedFields`, `selfLink`,
`ownerReferences`, the last-applied annotation), and `status` removed except
where noted. A kind that is not installed in the cluster (the API answers 404
for its list) is recorded as absent, not an error.

| Group | Kinds | Where | Notes |
|---|---|---|---|
| `external-secrets.io` | SecretStore, ExternalSecret | the given namespaces | the vault mappings |
| `external-secrets.io` | ClusterSecretStore | cluster | |
| `postgresql.cnpg.io` | Cluster, Database, ScheduledBackup, Pooler | the given namespaces | the Cluster as it ran, for reference and to generate the recovery Cluster |
| `postgresql.cnpg.io` | Backup | the given namespaces | the newest three, **status kept**: what exists to restore from |
| `barmancloud.cnpg.io` | ObjectStore | the given namespaces | **status kept**: `serverRecoveryWindow` per server name |
| `argoproj.io` | Application, AppProject, ApplicationSet | the given namespaces | Applications keep `status.sync.revision` and `status.summary.images`: the pinned versions |
| `cert-manager.io` | ClusterIssuer | cluster | `letsencrypt-prod` exists in no repository |
| `cert-manager.io` | Certificate, Issuer | the given namespaces | the custom-domain certificates are created at runtime |
| `networking.k8s.io` | Ingress | the given namespaces | reference only: the runtime custom-domain hosts |
| core | Namespace | the given namespaces | labels and annotations |

#### Inventory

Not applied by a restore; read by the person doing it:

- the Kubernetes server version (`/version`);
- every node's name, pool label, instance type, zone and kubelet version;
- every Deployment, StatefulSet, DaemonSet and CronJob in the cluster: namespace,
  name, replicas and container images, which records the operators' versions
  (ArgoCD, cert-manager, External Secrets, CNPG and its Barman plugin,
  ingress-nginx, Kueue) and every engine digest;
- the engine version that sealed the bundle.

#### The backup it pairs with

The bundle names the night's backup (section 4): the Backup object, its
`backupId`, phase, start and stop times, the Cluster's UID, and the archive
server name read from the Cluster's Barman plugin parameters (`serverName`,
`memql-db-20260909` in production).

#### Fingerprints

Inside the sealed payload: `sha256:<hex>` of every included Secret value, per
key, and of each captured object's canonical JSON. `check` compares a cluster
against these. They stay inside because a plain digest of a short secret is a
way to test guesses.

### 3. File format

Documented exactly, so a bundle can be opened by any implementation of the
two standard primitives, not only by MemQL **(builder must keep this section
true)**:

```
line 1   MEMQL-RECOVERY-BUNDLE 1\n
line 2   header: one line of compact JSON, UTF-8, then \n (at most 64 KiB)
rest     ciphertext: AES-256-GCM(key, nonce, gzip(payload JSON), aad = line 1 + line 2)
```

Header fields:

```json
{"createdAt":"2026-11-26T03:16:40Z",
 "keyFingerprint":"<16 hex>",
 "kdf":{"name":"HKDF-SHA256","salt":"<base64, 32 random bytes>","info":"memql.recovery-bundle.v1"},
 "aead":{"name":"AES-256-GCM","nonce":"<base64, 12 random bytes>"},
 "compression":"gzip"}
```

- **Key**: HKDF-SHA256 with input key material = the master key's 32 raw
  bytes, the header's salt, info `memql.recovery-bundle.v1`, 32 bytes out. The
  info string is the fixed context of decision 3; the salt makes every bundle
  key different, so a random 12-byte nonce is used once per key.
- **Associated data**: lines 1 and 2 byte for byte, so the header cannot be
  altered without the open failing.
- **Layout of the rest**: the ciphertext followed by the 16-byte GCM tag
  (what Go's `Seal` returns, and what OpenSSL's EVP API needs split off).
  The salt and nonce in the header are standard base64 with padding
  (RFC 4648 section 4).
- **Fingerprint**: `component/backup.KeyFingerprint`, the HMAC-SHA256 of a
  fixed label, keyed with the master key's canonical form: its 64 hex
  characters, trimmed and lower-cased, so the same key typed in another case
  still opens its bundles. `memql backup export` writes the same function of
  the variable as set, so the two agree for a lower-case key with no
  surrounding whitespace, which is how keys are generated. It tells a
  restorer which key a bundle needs without revealing anything about it.
- **Why AES-256-GCM and not XChaCha20-Poly1305** **(my call)**: it is in Go's
  standard library and in OpenSSL 3, Python's `cryptography` and WebCrypto,
  so the format stays openable without MemQL; with a fresh key per bundle its
  short nonce is not a concern.
- **Limits**: `seal` refuses a payload over 64 MiB before compression; `open`
  refuses a file over 128 MiB or a header line over 64 KiB, before reading
  further.
- **Everything else is inside**: Secret names, the installation's domain, the
  paired backup. The header says only when, with which key, and how.

The payload is one JSON document with `"format": 1` and the sections of
section 2: `installation` (namespace, domain from the `memql-domain`
ConfigMap when present, Kubernetes version), `engineVersion`, `masterKey`
(fingerprint and withheld places), `backup`, `secrets`, `excludedSecrets`,
`objects`, `inventory`, `fingerprints`.

### 4. The nightly run (`seal`)

**Schedule.** The component's CronJob runs at `10 3 * * *` UTC; an
installation sets its own beside its ScheduledBackup. Kubernetes CronJobs take
five fields; the ScheduledBackup's six (seconds first) are a different
grammar, and the job does not try to derive one from the other.

**Waiting for the backup, before reading any Secret.** The job reads the
ScheduledBackup for its Cluster (`--cluster=memql-db`), takes its
`status.lastScheduleTime`, and finds the Backup it created for that time: the
one labelled `cnpg.io/scheduled-backup=<its name>` and created at or after that
time, less a minute (CNPG records the schedule time, and the API server
truncates the Backup's creation time to the second). (CNPG's default `backupOwnerReference: none` gives these Backups no
owner, so the label is the link; production's carry it.) It polls every 30
seconds until
that Backup is `completed` or `failed`, for at most two hours. Secrets are read
only after the wait, so the time they spend in the pod's memory is the time
the seal takes, not the time a backup takes.

| What the wait finds | What the bundle records | The night |
|---|---|---|
| the Backup completed | the pairing | ok |
| the Backup failed | the pairing, flagged `backup-failed` | the bundle is still written: its contents do not depend on the backup |
| still running at two hours | the pairing, flagged `backup-still-running` | written |
| no run in the last 26 hours | no pairing, flagged `backup-schedule-stale` | written |
| a run in the last 26 hours but no Backup labelled for it by the deadline | no pairing, flagged `backup-not-found` | written |
| every poll failed with a passing error (a 5xx, a 429, a timeout) until the deadline | no pairing, flagged `backup-unreadable` | written: a 403 or 404 still stops the run, because a permission or a missing kind does not pass |

**Reading.** Secrets and objects through `component/deploycontrol.ClusterAPI`
(or a sibling built on it), using the pod's token. Every value stays in process
memory; the pod has no writable volume and a read-only root filesystem.

**Sealing and writing.** Seal as section 3, then write the blob with
`If-None-Match: *`, so a run can never overwrite an earlier bundle. Blob names
sort by time and name the pairing, for example
`2026-11-26T031640Z--20261126T030006.mrb` **(builder's call on the exact
spelling)**.

**Proving it.** Download the blob just written, compare its SHA-256 with what
was sent, open it with the same key, and check the payload's counts and every
fingerprint against what was read. Only then is the night a success.

Each blob carries its key fingerprint and its pairing as blob metadata too, so
retention can sort bundles by key without opening them.

**Retention.** List the container; delete bundles older than the retention,
never the one just written, and never any of the newest seven sealed with the
expected key (section 2), or of the newest seven overall when no expected key
is configured. The retention is the ObjectStore's own `spec.retentionPolicy`
(`30d` in production, `7d` locally) unless `--retention` overrides it; a value
the job cannot parse deletes nothing and is reported. Outside a key mismatch
this is exactly the backups' retention, as decision 1 asks.

**Status.** Section 9.

**Output and exit codes**, the capability-script convention: one JSON
envelope on stdout (outcome, blob name, size, SHA-256, key fingerprint,
pairing, counts, issues, off-site result), human lines on stderr, no value
ever. Exit 0 ok; 2 bad flag; 3 refused (the master key found inside a value,
an unsupported backend); 4 prerequisite missing (no permission, no ObjectStore,
no master key); 5 the operation failed (write, read-back or open failed).

**Budget.** The CronJob's `activeDeadlineSeconds` covers the two-hour wait
plus the run; the subcommand ends itself before it, so a stuck API server
still gets its envelope out. `concurrencyPolicy: Forbid`, `backoffLimit: 0`:
the next night repeats nothing.

### 5. Where it is written, and with which credential

**Same storage account, its own container** (decision 9). The account comes
from the ObjectStore's `destinationPath`: the host on real Azure
(`https://<account>.blob.core.windows.net/...`), the first path segment on the
emulator (`http://azurite:10000/<account>/...`), the same rule the `cnpg-db`
component documents. The container is `--container`, default
`memql-recovery-bundles`. Where the credential allows it (the emulator) the
job creates a missing container; where it does not (production) a missing
container is exit 4 naming the setup step.

**The credential mode is the ObjectStore's**, so there is no environment
branch:

- `azureCredentials.connectionString` (local): the job reads the named Secret
  key through the API, the same `memql-secrets` / `AZURE_BLOB_CONNECTION_STRING`
  the database uses.
- `azureCredentials.inheritFromAzureAD: true` (production): the job uses the
  workload identity of **its own** ServiceAccount, which the installation
  annotates with its own managed identity's client id. The token exchange is a
  standard client-assertion grant with the projected token the Azure webhook
  mounts **(builder's call: `azidentity`'s workload identity credential, which
  is already in the module graph, or a small credential of our own; either way
  the blob client takes an `azcore.TokenCredential`)**.
- Any other ObjectStore backend (S3, Google Cloud Storage): exit 3, named.

**The Azure half is an engine capability too** **(my call)**: a new
`scripts/deploy/recovery-bundle-azure.sh` under the capability-script
contract, so every installation gets it and not only production. It takes the
storage account and its resource group, the container, the identity's name and
resource group, the namespace and ServiceAccount, the cluster's OIDC issuer,
and an optional reader principal, and it:

1. creates the container (default `memql-recovery-bundles`) in the backup
   storage account;
2. creates a managed identity for the job;
3. gives it `Storage Blob Data Contributor` scoped to that container only;
4. federates it to `system:serviceaccount:<namespace>:memql-recovery-bundle`
   on the cluster's OIDC issuer;
5. gives the reader principal, when named, `Storage Blob Data Reader` on that
   container, so the owner can download bundles (a subscription Owner reads
   no blobs);

and prints the identity's client id. The engine's `azure-provision.sh` calls
it when it provisions a backup storage account, after the cluster and its
issuer exist (that script already orders federated credentials last for this
reason). Production, which was not built by `azure-provision.sh`, runs the new
script alone with its own values, on the owner's word, and memql-znas records
the invocation. The database's identity is not touched, and the job's identity
cannot reach `memql-db-backups`.

### 6. The copy outside Azure

Decision 8. Once a week the job also uploads the newest bundle, the one it
just proved, to a bucket at a second provider.

- **Protocol**: S3 `PutObject`, signed with AWS Signature Version 4, written
  against the standard library **(builder's call)**. S3 makes the provider a
  setting: Backblaze B2 is suggested **(my call)** because its application keys
  can be limited to adding files (`writeFiles` without `deleteFiles`,
  `listFiles` or `readFiles`); Cloudflare R2 or AWS S3 would also work.
- **Settings**: an optional Secret named by `--offsite-secret` (production:
  `memql-recovery-offsite`, from Key Vault through an ExternalSecret), with
  keys `endpoint`, `region`, `bucket`, `prefix` (optional), `accessKeyId`,
  `secretAccessKey`. No Secret means the copy is off, and the status says so.
- **Cadence**: due when the last successful copy recorded in the status is
  absent or more than six days old, so a missed night is caught up the next
  night and the weekly rhythm holds.
- **Proof**: the key cannot read, so the job verifies the upload by what the
  provider checks before it accepts a write: the payload hash the request
  signs (`x-amz-content-sha256`) and `Content-MD5`, both supported by every
  S3-compatible provider named here. It does not read the copy back.
- **Addressing**: path-style (`https://<endpoint>/<bucket>/<prefix><name>`),
  which Backblaze B2, Cloudflare R2 and AWS S3 all accept.
- **Retention**: the bucket's own lifecycle rule, 90 days, set by the owner;
  the job never deletes there.
- **A failure** does not fail the night (the Azure bundle is written and
  proven); it is recorded as an issue and reaches the owner (section 9).

### 7. Restoring: `open` and `check`

**Running it.** The engine binary is on no operator machine; it ships in the
images, and they are public on GHCR, which survives losing Azure:

```bash
docker run --rm --user "$(id -u):$(id -g)" -v "$PWD:/work" \
  ghcr.io/znasllc-io/memql-bff:<version> recovery-bundle open \
  --in=/work/<bundle>.mrb --key-file=/work/master.key --out=/work/restore
```

**`open`**:

- takes the master key from a file or stdin (`--key-file=-`), never a flag
  value, which would land in shell history and the process list;
- refuses an `--out` that exists and is not empty;
- before decrypting, prints the bundle's key fingerprint and the given key's;
  a mismatch is exit 3 naming both, so a restorer holding several retired keys
  knows which one to use;
- a failed open (tampered file or wrong key) is exit 3 and writes nothing;
- writes directories 0700 and files 0600, and writes the master key back into
  every withheld place.

Output:

```
restore/
  RESTORE.md                  the checklist, filled in with this bundle's values
  manifest.json               everything but values: inventory, pairing, included and
                              left-out Secrets, classes, vault sources, fingerprints
  secrets/cluster-only/<ns>/<name>.yaml   apply always
  secrets/certificate/<ns>/<name>.yaml    apply to skip re-issuance
  secrets/key-vault/<ns>/<name>.yaml      apply only if Key Vault is lost
  objects/<group>/<kind>/<ns or _cluster>/<name>.yaml
                              SecretStores, ExternalSecrets, ClusterIssuers,
                              ClusterSecretStores, AppProjects, Applications, Namespaces
  reference/<group>/<kind>/<ns or _cluster>/<name>.yaml
                              the Cluster as it ran, ScheduledBackup, Database, Backups,
                              ObjectStore with status, Certificates, Ingresses,
                              ServiceAccounts (never apply these)
  database/<ns>/<cluster>/recovery-cluster.yaml
  database/<ns>/<cluster>/objectstore.yaml
```

**The recovery Cluster** is generated, not copied. It keeps the captured
Cluster's name, image (digest included), instances, storage and WAL sizes,
storage class, PostgreSQL parameters, resources and affinity, and replaces
three things:

- `bootstrap: { recovery: { source: origin } }` (with `recoveryTarget.targetTime`
  when `--target-time` is given);
- `externalClusters: [{ name: origin, plugin: { name: barman-cloud.cloudnative-pg.io,
  parameters: { barmanObjectName: <ObjectStore>, serverName: <captured serverName> } } }]`;
- `plugins: []`: **no archiver**. The dr-runbook's warning, enforced by
  construction and by a test: the recovered database must not archive into
  the store it was restored from.

**`RESTORE.md`**, generated with the bundle's own values:

1. What this bundle is: when it was sealed, by which engine, with which key
   fingerprint, which backup it pairs with and that backup's recovery window.
2. Before anything: a cluster with the operators at the recorded versions
   (listed), the workload identities and federated credentials the Secrets and
   ObjectStore expect (listed by client id), DNS for the recorded hosts.
3. Namespaces, then `secrets/cluster-only/` and `secrets/certificate/`;
   `secrets/key-vault/` only if the vault is lost, followed by the list of
   vault entry names to refill.
4. The database, BEFORE any GitOps sync: apply `database/`, wait for Ready,
   run the dr-runbook's verification (critical schema, continuous aggregates,
   non-zero row counts). Then, in the instance repository, record the new
   archive generation (a new `serverName` and the new Cluster UID annotation,
   memql-znas `database-reliability.md`, "Archive generation and recovery
   procedure") before the archiver is attached. A GitOps sync before this
   step would re-enable archiving into the old server name, which is the
   September 15 outage.
5. GitOps: install ArgoCD at the recorded version, apply its repository
   Secrets, the AppProjects and Applications at the recorded revisions, sync.
6. Verify: run `check`; compare the Applications' images with the inventory.

**`check`** (`memql recovery-bundle check --manifest=<manifest.json>`) runs in
the rebuilt cluster as a one-off Job with read access to the Secrets of the
captured namespaces and nothing else, hashes every live value, and prints per
Secret and key whether it matches, differs or is missing, by name only.
**(my call)** It compares **Secrets only**. Objects cannot match after a real
rebuild: the recovery Cluster is generated rather than copied, and API
defaulting and controllers rewrite Applications, ExternalSecrets and
Certificates. Object fingerprints have a different job: `open` checks every
file it writes against them, so the opened files are provably what was sealed.

What counts as a pass:

| Mode | Fails on | Reported without failing |
|---|---|---|
| default, for a real rebuild | a `cluster-only` Secret or key missing or different | a `certificate` that differs or is missing (re-issued, or its optional Secret not created), a `key-vault` value that differs or is missing (the vault holds a newer one, or External Secrets has not synced it), keys the live Secret has and the bundle does not |
| `--strict`, for a restore test | any captured Secret or key missing or different, in every class | keys the live Secret has and the bundle does not |

Exit 0 on a pass, 1 otherwise. In-cluster only, like the rest of the engine's
Kubernetes access **(my call)**: parsing kubeconfigs is what client-go is for,
and the workspace does not carry it.

### 8. The engine component

`deploy/k8s/components/recovery-bundle/`, composed like `pipelines-capacity`:
the local overlay composes it, and a cloud installation composes it in its own
layer, pinned by commit (section 11). The engine's cloud overlays do not: they
deploy under the shared AppProject, which admits no ClusterRole or
ClusterRoleBinding, so Argo CD would refuse their whole sync (a render gate,
`TestTheSharedAppProjectAllowsEveryClusterScopedKindTheCloudOverlaysRender`,
holds that).

- **ServiceAccount** `memql-recovery-bundle` with
  `automountServiceAccountToken: false`; the CronJob's pod turns it on.
- **ClusterRole `memql-recovery-bundle-read`**: `get`, `list` on `secrets`,
  on `serviceaccounts` (their workload identity client ids go in the restore
  checklist) and on the namespaced kinds of section 2; `get` on the one
  ConfigMap `memql-domain`; `get` on the namespace itself (the job reads each
  captured namespace by name first, because a Secrets list in a namespace
  that does not exist answers empty rather than not found); nothing else. It
  is bound by
  a **RoleBinding in each captured namespace**: the component ships the one for
  its own namespace, and an installation adds one per extra namespace.
  Production adds `argocd`, which its AppProject permits.
- **ClusterRole `memql-recovery-bundle-inventory`** with a ClusterRoleBinding:
  `list` on nodes, deployments, statefulsets, daemonsets and cronjobs; `list` on
  clusterissuers and clustersecretstores; `get` on the
  non-resource URL `/version`. No Secret at cluster scope.
- **Role `memql-recovery-bundle-status`** in its own namespace: `create`
  configmaps, `get` and `update` on `memql-recovery-bundle-status` by name.
- **CronJob** `memql-recovery-bundle`: the engine image under the placeholder
  name the overlays already retarget, `acrmemql.azurecr.io/memql-bff` (an
  installation's `images:` block points it at its release digest, as it does
  for the bff), `command: ["/app/memql", "recovery-bundle",
  "seal"]` with its flags as `args` an installation appends to, `envFrom` the
  `memql-domain` ConfigMap (optional), user 65532, read-only root filesystem,
  every capability dropped, no volumes, `GOMEMLIMIT` under a small memory
  limit, `concurrencyPolicy: Forbid`, `backoffLimit: 0`, short history.

Nothing in it can write a Secret, patch an object it reads, or delete
anything in the cluster. The engine's README for the component lists every
grant and why.

### 9. Knowing it ran

**The status record** is the ConfigMap `memql-recovery-bundle-status` in the
job's namespace. The job creates it on its first run; it is in no repository
and carries no GitOps tracking label, so no sync resets or prunes it. It holds
no value, and names no Secret it discovered by listing (except the redacted
place of an embedded master key, section 2); it may name the Secrets the
installation's own configuration names, such as the master key reference,
because those names already sit in the CronJob and ObjectStore manifests: `lastAttemptAt`, `lastSuccessAt`, `lastBundle`,
`lastBundleSha256`, `lastBundleBytes`, `keyFingerprint`,
`expectedKeyFingerprint`, `pairedBackup`, `secretsIncluded`,
`secretsLeftOut`, `issues`, `offsiteLastCopiedAt`, `offsiteLastObject`,
`offsiteLastError`.

**Production's alert** is the existing `database-health` CronJob in
memql-znas, which already pings the owner on Discord. It gets `get` on that
ConfigMap by name and reports:

| What it reads | Report |
|---|---|
| `lastSuccessAt` older than 26 hours | `recovery-bundle-missing-or-older-than-26h` |
| `keyFingerprint` differs from `expectedKeyFingerprint` | `recovery-bundle-key-not-the-expected-one` |
| the off-site copy configured and `offsiteLastCopiedAt` older than 8 days | `recovery-bundle-offsite-older-than-8d` |
| the ConfigMap absent | `recovery-bundle-status-unavailable` (unknown, never healthy) |

These follow the stalled-replica rule already in `database-health`: reported
and pinged, but **outside the database's verdict**, so neither the release
preflight nor `argocd-sync.sh` refuses on them. A release can be the fix for a
broken job, and it must not be blocked by it.

### 10. The local cluster

The local overlay composes the component. Its ObjectStore points at the
storage emulator with a connection string and keeps seven days, so the job
writes to `devstoreaccount1/memql-recovery-bundles`, creates the container on
its first run, keeps seven days, and has no off-site copy. `make up`
exercises the same manifests; a run on demand is
`kubectl -n memql create job --from=cronjob/memql-recovery-bundle <name>`.

### 11. Production wiring (memql-znas)

1. Compose the component in `deploy/k8s/instance`, pinned by commit like
   `pipelines-capacity`, with the release's `memql-bff` digest.
2. `--namespaces=memql,argocd`, the RoleBinding in `argocd`, the schedule
   `10 3 * * *` UTC.
3. Annotate the ServiceAccount with the job's managed identity's client id and
   label the pod `azure.workload.identity/use: "true"`.
4. The engine's `recovery-bundle-azure.sh` (section 5), run on the owner's
   word, with the owner's account as the reader principal.
5. The second provider: the owner creates the account, the bucket (lifecycle
   90 days) and an add-only key; the key goes into Key Vault and an
   ExternalSecret writes `memql-recovery-offsite`.
6. `database-health`: the ConfigMap grant and the four reports of section 9.
7. `--expect-key-fingerprint`: committed once the owner's offline key has
   opened a production bundle (verification step 5), which proves the two are
   the same key. Until then the status reads `expected-key-fingerprint-unset`.
8. Docs: `docs/instance.md` (the Azure table, the new container and identity,
   the out-of-band list now captured nightly), `docs/database-reliability.md`
   (the bundle and its report).

### 12. Rotating the master key

A bundle can only be opened with the key that sealed it, and bundles live 30
days in Azure and 90 days off-site. So after rotating the master key, **keep
the retired key for 90 days**, labelled with its fingerprint; `open` names the
fingerprint a bundle needs. The public docs and the dr-runbook say so. The
first bundle sealed after a rotation is the first one the new key opens.

A rotation also changes the expected fingerprint (section 2): commit the new
key's fingerprint with the rotation. Until it is committed the job reports the
mismatch every night and keeps the newest seven bundles of the retired key,
which is the safe side of forgetting.

### 13. Security notes

- **What the job can read**: every Secret in the namespaces it is given, which
  includes the master key. That is the point of it, and why it runs for a few
  minutes a night from a pinned, released image, with no shell, no volume and
  a dedicated ServiceAccount that nothing else mounts.
- **What it can write**: one container in the backup account (not the
  backups), one ConfigMap, and the off-site bucket with a key that cannot
  delete. Nothing in the cluster.
- **What is in the clear**: the header (time, key fingerprint, the KDF and
  cipher parameters) and the blob name (time and backup id). Nothing else.
- **What a stolen bundle is worth**: nothing without the master key. With the
  master key, everything; but the master key already decrypts every secret
  the engine stores (`v1:platform:globalSecret` and its siblings).

### 14. The stronger option, set aside

Sealing to a public key whose private half only the owner holds offline (an
X25519 recipient, as the `age` tool or HPKE do). It is stronger in three ways:
the job would need only the public key, so the key that opens bundles would
never be in the cluster; a leaked master key would not open past bundles; and
rotating the master key would not strand them. Its cost is a second offline
secret: lose the private key and every bundle is unreadable, master key or
not. Not the default (decision 6). The header names its KDF and cipher, so a
format 2 can add a recipient mode without breaking format 1.

## Testing

Unit, in the engine package:

- Seal and open round trip; a wrong key; one changed byte in line 1, in the
  header, in the ciphertext; a truncated file; an oversized header; a file
  over the limit.
- The master key found in each encoding of section 2, in a value, in an
  annotation and in an object: a whole value withheld and written back by
  `open`, anything else stopping the run with the place named.
- Selection: each rule that leaves a Secret out, an ExternalSecret-owned Secret
  kept, classes assigned, vault sources recorded from ExternalSecret specs.
- Server fields and the last-applied annotation stripped.
- The recovery Cluster: `plugins` empty, `source: origin`, the captured server
  name in `externalClusters`, the same image; and a test that no generated
  manifest names the old server name as an archiver.
- Retention: the window, the newest seven kept, the newest seven of the
  expected key kept through a mismatch, an unparseable retention deleting
  nothing.
- The expected key: a match, a mismatch (sealed, flagged, status and report),
  none configured.
- Pairing: completed, failed, still running at the deadline, no recent run,
  found by the label with no owner reference.
- `check`: each class in the default mode and in `--strict`, extra live keys,
  a missing Secret; `open` refusing a file whose objects do not match their
  fingerprints.
- The off-site cadence; the Signature Version 4 signer against AWS's published
  test vectors.
- The Kubernetes reads against a fake API server, including a kind that is not
  installed.

Component render tests (`deploy/k8s/components/recovery-bundle/component_test.go`):
the grants are exactly those of section 8 (no Secret write, no wildcard, no
Secret at cluster scope), the security context, the five-field schedule, the
image retargetable by name, the local overlay's render.

Repository gates: `TestEngineIsProductNeutral`, `TestNoDatabaseProductClaims`,
the docs gates, `make test`, go-checks.

End to end, local: `make up` and `make dev`, a run on demand, the bundle in the
emulator, `open` with the local master key, the files applied into a scratch
cluster, `check` passing, a tampered copy refused.

## Verification (done means)

1. This document approved by the owner.
2. The engine change built with the tests above, on `main`.
3. A release carrying it, cut by the owner.
4. Production wired (section 11); a sealed bundle beside the next nightly
   backup, and the status record and the health report reading it.
5. Decision 10: that first production bundle downloaded to the owner's Mac,
   opened with the master key (the owner runs `open`, or tells this session to
   read the key from Key Vault for that one step), its Secrets and objects
   applied into a throwaway local cluster that has only the operators' CRDs
   (so nothing acts on them, and CNPG does not try to restore), `check
   --strict` passing there, then the throwaway cluster and the opened files
   deleted. The sealed bundle is what is kept. That the owner's key opened it
   is what lets `--expect-key-fingerprint` be committed (section 11).
6. Docs and runbooks updated (below).

## Docs to update

Engine: a public operator guide, `docs/public/operate/recovery-bundle.md`
(what it is, composing it, restoring, rotation, limitations); the dr-runbook
(a new "Rebuilding from a recovery bundle" section, its row in the recovery
objectives table, the checklist); the component's README; `GLOSSARY.md`; a
line in the `cnpg-db` README and in `memql backup`'s usage pointing at the
other. memql-znas: `docs/instance.md`, `docs/database-reliability.md`. The
project memory's recovery map.

## Left to the builder

- Package layout and the module boundaries (`scripts/ci/module-integrity.sh`);
  where the blob and S3 clients live relative to `integrations/azureblob`.
- The workload identity credential (section 5).
- The exact blob name (section 4).
- The Signature Version 4 implementation (section 6).
- Whether the egress the job needs (the API server, Entra ID's token endpoint,
  the blob endpoint, the second provider) is open from the `memql` namespace;
  `database-health` already reaches Discord from there.

## Known limitations

- The bundle recovers credentials and configuration, not data; the data
  comes back from the CNPG backups, which still live only in Azure.
- Soft delete, versioning and immutability are off on `stmemqlznasbackup`
  (read 2026-11-25), so whoever can write the backup container can erase it.
  Turning on blob soft delete is a separate decision for the owner.
- Key Vault entries no Secret consumes are not captured.
- Azure Blob only for the primary copy.
- `open` needs Docker (or a Go toolchain and the public source); the format is
  documented for anyone who has neither.
- A cluster where the job never ran has no status record; `database-health`
  reports that as unknown, not as healthy.
- **One installation per cluster** **(my call)**, which is the shape of every
  live installation. MemQL Cloud tenants (`deploy/k8s/components/tenant/`,
  several namespaces under one ArgoCD) do not compose this component: its
  cluster-scoped grants have fixed names, its inventory reads the whole
  cluster, and nobody has yet decided who holds a tenant's key offline. A
  tenant version needs per-tenant names, an inventory narrowed to the
  tenant's namespaces, and that decision.
