---
title: Recovery bundle -- a nightly sealed copy of what a rebuild needs
description: Every night, right after the database backup, an installation writes one file holding every Secret it runs with and the configuration a rebuild needs, sealed so that only the master key opens it, proven readable the night it is written, and restored with open, check and a drill.
audience: public
status: stable
area: operate
sinceVersion: 0.32.6
owner: znas
---

# Recovery bundle

An installation's data is backed up every night and its write-ahead log is
archived continuously, so the data can be restored to any moment of the
retention window. The data is not everything a rebuild needs. To stand the
installation up again you also need every Secret it runs with, several of
which exist nowhere but in the cluster, the configuration that ties the pieces
together (which vault entry feeds which Secret key, the database Cluster and
its backup store, the GitOps Applications and the revisions they pin), and a
way to check that what you rebuilt matches what ran.

The **recovery bundle** is that material, written every night as one sealed
file beside the backups and kept as long as they are. Only the master key
(`MEMQL_MASTER_KEY`) opens it, and the master key itself is never in it: keep
the master key offline, and that key alone recovers everything. A bundle on its
own is unreadable, which is what makes it safe to store next to the backups.

The design record is
`docs/superpowers/specs/2026-11-25-recovery-bundle-design.md`; the component,
its grants and what an installation adds are in
[`deploy/k8s/components/recovery-bundle`](https://github.com/znasllc-io/memql/tree/main/deploy/k8s/components/recovery-bundle)
(its README).

## What it is not

- **Not the data.** The rows come back from the database backups (section 3 of
  the disaster recovery runbook, `docs/internal/ops/dr-runbook.md` in the source
  repository). A bundle names the backup it pairs with and generates the
  recovery Cluster manifest; it holds no rows.
- **Not `memql backup export`**, which is a portable logical copy of graph
  rows, keyed to the same master key. The two do different jobs; an
  installation wants both.
- **Not a copy of the vault.** It holds what the cluster runs with: a vault
  entry no Secret consumes is not in it.

## What a bundle holds

- **Every Secret** of the captured namespaces (the installation's own, and any
  an installation adds), except the ones the cluster or an owner recreates:
  service-account and bootstrap tokens, Helm release records, and a Secret
  whose controller owner is not an ExternalSecret (an operator's certificates,
  CloudNativePG's CA). Each one left out is listed by namespace, name and
  reason, and `--exclude=<namespace>/<glob>` leaves out more by name.
- **A class for each Secret**, which decides where `open` puts it and when a
  restore creates it: `key-vault` (owned by an ExternalSecret, or the target of
  a `Merge` one: the vault recreates it while the vault exists, and the bundle
  records which vault entry feeds each key), `certificate` (cert-manager's:
  optional, it skips re-issuance), and `cluster-only` (everything else: these
  exist nowhere else).
- **The master key, by value, never.** The job looks for it in every captured
  byte: raw, in hex of either case, and in base64 of either, wrapped at any
  line length, with text escapes. A Secret value that is the key with only
  whitespace around it is **withheld** (the value is left out and its place
  recorded, whitespace and case included, so `open` writes the original bytes
  back). The key found anywhere else **stops the night**: no bundle is
  written, and the status names the place (with any part of it that holds the
  key redacted). A bundle that carries the key would be worse than none.
- **The restore configuration**, with server fields removed: SecretStores,
  ExternalSecrets and ClusterSecretStores; the CloudNativePG Cluster, Database,
  ScheduledBackup, Pooler and the newest Backups (with status); the backup
  ObjectStore (with its recovery window); Argo CD's Applications, AppProjects
  and ApplicationSets; ClusterIssuers, Issuers and Certificates; Ingresses;
  ServiceAccounts (their workload identity client ids); the Namespaces. A kind
  the cluster does not serve is recorded as not installed, so "none existed"
  and "not read" differ.
- **An inventory** for the person restoring: the Kubernetes version, every
  node, and every workload's images, which records the operators' versions and
  every engine digest.
- **The pairing**: the night's Backup, its id, phase and times, the Cluster's
  UID and the archive server name it writes under.
- **Fingerprints**: a SHA-256 of every Secret value and of every object. They
  are inside the sealed payload, because a plain digest of a short secret is a
  way to test guesses.

## The file

A bundle is three parts: a fixed first line (`MEMQL-RECOVERY-BUNDLE 1`), one
line of JSON naming when it was sealed, the fingerprint of the key that sealed
it and how (HKDF-SHA256 with a random salt, AES-256-GCM with a random nonce,
gzip), and the ciphertext. Both lines are authenticated with it, so neither can
be changed without the open failing. The header says only when, with which
key, and how; every name, the domain and the pairing are inside. The format is
documented exactly in the design record, section 3, so a bundle opens with any
implementation of those two primitives (OpenSSL 3, Python's `cryptography`,
WebCrypto), not only with MemQL. `seal` refuses a payload over 64 MiB, and
`open` refuses a file over 128 MiB.

A bundle's name sorts by time and names its pairing:
`2026-11-26T031640Z--20261126T030006.mrb`.

## The night

Ten minutes after the 03:00 backup, the CronJob `memql-recovery-bundle` runs
`memql recovery-bundle seal`:

1. It waits for the night's Backup (polling every 30 s, for at most two hours),
   reading no Secret until it ends, so the Secrets spend the minutes of the
   seal in the pod's memory, not the backup's.
2. It reads the Secrets and objects through the Kubernetes API with the pod's
   own token, reads the master key the same way (never from an environment
   variable or a mount), and reads the key once more after the Secrets, so a
   key changed while the cluster was read is refused rather than sealed.
3. It seals in memory, and writes the bundle with `If-None-Match: *`, so no
   run can overwrite an earlier bundle (a second run the same night writes
   under a name of its own).
4. It proves the bundle: reads it back, compares the bytes, opens it with the
   same key, checks every fingerprint and count, and renders in memory the
   restore tree `open` would write. A bundle that fails its proof is deleted.
5. It deletes bundles older than the backups' retention (the ObjectStore's
   `spec.retentionPolicy`, or `--retention`), never the one just written and
   never one of the newest seven. Only names the job writes are considered.
6. Once a week, when configured, it copies the newest bundle to a second
   provider (below).
7. It records the night in the ConfigMap `memql-recovery-bundle-status`.

A read that fails in a way that can pass (no answer, a 429, a 5xx) is asked
again twice before it ends the night; a 403 or a 404 is the API server's
considered answer.

### Knowing it ran

The ConfigMap `memql-recovery-bundle-status` in the installation's namespace is
written on every night, whatever its outcome, and holds no value:
`lastAttemptAt`, `lastSuccessAt` (advanced only by a proven bundle),
`lastBundle`, `lastBundleSha256`, `lastBundleBytes`, `keyFingerprint`,
`expectedKeyFingerprint`, `pairedBackup`, `secretsIncluded`, `secretsLeftOut`,
`issues`, `offsiteLastCopiedAt`, `offsiteLastObject`, `offsiteLastError`. It is
in no repository, so no sync resets or prunes it.

`issues` is a comma-separated list. A night can be a success with issues:

| Issue | Means |
|---|---|
| `expected-key-fingerprint-unset` | no `--expect-key-fingerprint` is configured, so nothing says the offline key opens tonight's bundle |
| `master-key-not-the-expected-one` | the cluster's master key is not the one the owner holds: sealed anyway, and retention keeps the newest seven bundles of the expected key whatever their age |
| `backup-failed`, `backup-still-running`, `backup-not-found`, `backup-unreadable`, `backup-schedule-stale` | how the night's backup stood (the bundle is written whatever it found) |
| `offsite-copy-failed`, `offsite-settings-secret-missing` | the weekly copy failed, or its settings Secret does not exist |
| `retention-unparseable`, `retention-failed` | nothing was deleted, or deleting failed; the next night tries again |
| `unproven-bundle-deleted`, `unproven-bundle-left` | a bundle failed its proof, or its write ended without an answer, and was deleted, or could not be |
| `bad-flag:<flag>` | the night was refused at a flag, named |

An installation's health check should report three things outside the
database's own verdict: `lastSuccessAt` older than 26 hours, `keyFingerprint`
different from `expectedKeyFingerprint`, and, with the copy configured,
`offsiteLastCopiedAt` older than 8 days; and treat an absent ConfigMap as
unknown, never as healthy.

`seal` prints one JSON envelope (outcome, bundle name, size, SHA-256, key
fingerprint, pairing, counts, issues, the off-site result) and exits 0 sealed
and proven, 2 bad flag, 3 refused (the key inside a value, an unsupported
backend, a payload over the limit), 4 prerequisite missing (a permission, the
ObjectStore, the master key, the container), or 5 the operation failed. To run
a night on demand:

```bash
kubectl -n <namespace> create job --from=cronjob/memql-recovery-bundle rb-$(date -u +%Y%m%d%H%M)
```

`kubectl logs` of that Job interleaves the job's stderr lines and its envelope
in no fixed order; `grep '^{'` finds the envelope.

## Is it the key you hold?

The nightly proof opens each bundle with the key that sealed it, so it cannot
notice the cluster's key changing (a re-seeded Secret, a replaced vault entry):
every bundle would pass every check and none would open with the offline key.
So an installation declares the fingerprint of the key its owner holds:

```bash
memql recovery-bundle key-fingerprint --key-file=-   # reads the key from stdin, prints {"keyFingerprint":"<16 hex>"}
```

and passes it as `--expect-key-fingerprint=<16 hex>`, a value that is safe to
commit. Commit it once the offline key has opened a real bundle, which proves
the two are the same key.

The fingerprint is of the key's canonical spelling: its 64 hex characters,
trimmed and lower-cased, so the key typed in another case still opens its
bundles. `memql backup export` fingerprints `MEMQL_MASTER_KEY` as set, so the
two agree for a lower-case key with no surrounding whitespace, which is how
keys are generated.

## Composing it

The local overlay composes the component. A cloud installation composes it in
its own layer, beside the `images:` block that pins its bff (the job runs the
bff image), pinned at the engine commit that image was built from, under an
AppProject that admits `ClusterRole` and `ClusterRoleBinding`. The engine's
shared cloud AppProject admits neither, which is why the engine's cloud
overlays do not compose it. Everything else is a `target:` patch:
`--namespaces` and one RoleBinding per extra captured namespace, the workload
identity annotation and pod label, the off-site Secret, the expected
fingerprint, a pool. The component's README has each patch.

The job writes to its own container (`--container`, default
`memql-recovery-bundles`) in the storage account the database backs up to,
with the ObjectStore's own credential mode: a connection string (the local
emulator; the job creates the container) or workload identity. With workload
identity the job uses **its own** managed identity, granted on that one
container only, so the one job that reads every Secret cannot touch the
database backups.

### The Azure half

`scripts/deploy/recovery-bundle-azure.sh`, a capability script, creates the
container (through Azure Resource Manager, so a subscription Owner can run it),
the job's managed identity, its `Storage Blob Data Contributor` on that
container only, its federation to the job's ServiceAccount, and optionally a
reader's `Storage Blob Data Reader` on the same container (a subscription Owner
reads no blobs), and prints the client id to annotate the ServiceAccount with.
It reads everything before writing anything and refuses to repoint a federated
credential that already binds another subject or issuer.

```bash
scripts/deploy/recovery-bundle-azure.sh \
  --subscriptionId=<subscription> \
  --storageAccount=<the database's backup account> --storageResourceGroup=<its group> \
  --identityResourceGroup=<where the job's identity lives> \
  --oidcIssuer="$(az aks show -g <group> -n <cluster> --query oidcIssuerProfile.issuerUrl -o tsv)" \
  --readerPrincipalId=<your object id> \
  --dryRun            # then again without it
```

`scripts/deploy/azure-provision.sh` calls it when it provisions a backup
storage account.

### The copy outside Azure

Once a week (due when the last recorded copy is absent or more than six days
old) the job uploads the newest proven bundle to a bucket at a second provider
with S3 `PutObject`, path-style, Signature Version 4, `x-amz-content-sha256`
and `Content-MD5`, which the provider checks before it accepts the write. Use a
key that can add files and nothing else (Backblaze B2's `writeFiles` without
`deleteFiles`, `listFiles` or `readFiles`, say), and set the bucket's own
lifecycle rule to keep 90 days: the job never deletes there and never reads
back. The settings are a Secret named by `--offsite-secret` with keys
`endpoint`, `region`, `bucket`, `accessKeyId`, `secretAccessKey` and an
optional `prefix`; a Secret that does not exist turns the copy off, and says
so. A failed copy does not fail the night.

## Restoring

The engine image is public, so a restore needs neither the installation nor
Azure nor a MemQL checkout:

```bash
docker run --rm -i --user "$(id -u):$(id -g)" -v "$PWD:/work" \
  <registry>/memql-bff:<version> recovery-bundle open \
  --in=/work/<bundle>.mrb --key-file=/work/master.key --out=/work/restore
```

`open` takes the key from a file or stdin (`--key-file=-`), never from a flag.
Before decrypting it prints the bundle's key fingerprint and the given key's; a
mismatch is exit 3 naming both, so a restorer holding several retired keys
knows which to use. A wrong key or a changed byte is exit 3 and writes nothing.
`--out` must not exist or must be empty; on an encrypted volume, give a new
directory inside it, never the mount point itself (open writes the tree beside
`--out` and renames it into place). Directories are 0700 and files 0600.

The tree:

| Path | What |
|---|---|
| `RESTORE.md` | the checklist, filled in with this bundle's values: what it is, what the cluster needs first, the order to create things in, the database step and its warning, GitOps, and verification |
| `manifest.json` | every name, class, vault source, file and digest, and no value: treat it like the Secrets, since a digest of a short value can be guessed |
| `secrets/<class>/<namespace>/<name>.yaml` | every Secret, the master key written back into its places: **created**, never applied, so nothing keeps a copy of a value in an annotation |
| `objects/<group>/<kind>/<namespace or _cluster>/<name>.yaml` | the configuration to apply |
| `reference/...` | the objects as they ran, for reading: **never apply them** (the Cluster among them still archives) |
| `database/<namespace>/<cluster>/` | the recovery Cluster (`bootstrap.recovery` from the backup store, **no WAL archiver**, so a recovered database cannot archive into the store it was restored from) and its ObjectStore |

Every object file is checked against the fingerprint it was sealed with before
it is written. `--target-time=<RFC 3339>` recovers the database to a moment
instead of the latest.

RESTORE.md orders the database before any GitOps sync and says why: a sync
first would re-enable archiving into the old server name. Record the new
archive generation (a new server name, the new Cluster UID) in the instance
repository before the archiver is attached.

### Checking a rebuilt cluster

```bash
memql recovery-bundle check --manifest=manifest.json [--strict]
```

runs **in the rebuilt cluster** as a one-off Job whose ServiceAccount may get
Secrets in the captured namespaces and nothing else. It reads each Secret the
manifest names once, compares every live value's digest with the one sealed,
and prints, by name only, whether each key matches, differs, is missing or is
extra:

| Mode | Fails on | Reported and passing |
|---|---|---|
| default, a real rebuild | a `cluster-only` Secret or key that is missing or different | a `certificate` that differs or is missing (re-issued), a `key-vault` value that differs or is missing (the vault may hold a newer one), extra live keys |
| `--strict`, a restore test | any captured Secret or key that is missing or different, in every class | extra live keys |

It exits 0 on a pass, 1 otherwise, 2 bad flags, 3 not a manifest this engine
reads, 4 prerequisite missing (the manifest, the API, a 403), 5 the API server
did not answer. It compares Secrets only: objects cannot match after a real
rebuild, because the recovery Cluster is generated and controllers rewrite
what they own.

### The restore drill

```bash
make recovery-bundle-drill DIR=<the directory open wrote> [IMAGE=<engine image>] [KEEP=1]
```

applies the whole tree, every class, to a throwaway k3d cluster that holds only
the operators' CustomResourceDefinitions (so nothing acts on what is applied:
no recovery starts, nothing syncs or issues), runs `check --strict` there as a
Job, and deletes the cluster. It never changes your kubeconfig or current
context, refuses a cluster name that exists or is the development cluster's,
and never prints a file of the tree. Run it once with an installation's first
real bundle and the offline key; that is the proof the key you hold opens what
the installation writes.

## Rotating the master key

A bundle opens only with the key that sealed it, and bundles live as long as
the backups (and 90 days off-site). After a rotation, **keep the retired key
for 90 days**, labelled with its fingerprint; `open` names the fingerprint a
bundle needs. Commit the new key's fingerprint as `--expect-key-fingerprint`
with the rotation: until then every night reports the mismatch and retention
keeps the newest seven bundles of the retired key, which is the safe side of
forgetting. The first bundle sealed after the rotation is the first the new key
opens.

## Limits

- The bundle recovers credentials and configuration, not data.
- Azure Blob only, for the primary copy.
- One installation per cluster: the component's cluster-scoped objects have
  fixed names and its inventory reads the whole cluster, so MemQL Cloud tenants
  do not compose it.
- A vault entry no Secret consumes is not captured. An ExternalSecret whose
  `creationPolicy` is `Orphan` or `None` leaves its Secret classed
  `cluster-only`, so its keys get no vault source in the refill list.
- The master key scan does not search nested encodings (base64 of base64, an
  escape of an escape), escapes other than `\n`, `\r`, `\t` and `\/`, base64 of
  mixed-case hex, or hex split by anything but whitespace (colon-separated hex,
  for one). A whole value holding the key in mixed case stops the night: it
  cannot be withheld exactly without recording its case pattern.
- A bundle whose restore tree cannot be rendered fails its proof without
  naming the Secret at fault, because the status names no Secret a list
  discovered; the same cluster fails the same way each night, so the cause is
  found from the cluster.
- `open` refuses an `--out` on its own volume by device number; a bind mount of
  the same file system passes that check and fails cleanly at the rename.
- A multi-source Application's pins are recorded per source; an
  ApplicationSet's generated Applications are captured as the Applications they
  are.
- `open` needs Docker, or a Go toolchain and the source; the format is
  documented for anyone with neither.
