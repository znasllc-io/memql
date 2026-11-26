# Recovery Bundle Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Every night, after the database backup, an installation writes a bundle beside its backups. The bundle is sealed so only the master key opens it, and holds every Secret except the master key, plus the restore configuration and fingerprints. A restore command turns the master key and a bundle into apply-ready manifests.

**Architecture:** A new root-module package, `component/recoverybundle`, holds the file format, the payload model, the Kubernetes reads (over `deploycontrol.ClusterAPI`, no client-go), the storage clients (Azure Blob through azblob, S3 through a stdlib Signature V4 signer), the seal orchestration, `open` and `check`. The engine binary exposes them as `memql recovery-bundle seal|open|check|key-fingerprint` on every node type. A kustomize component, `deploy/k8s/components/recovery-bundle`, runs `seal` as a CronJob and is composed by the local, cloud and cloud-entry overlays. A capability script, `scripts/deploy/recovery-bundle-azure.sh`, does the Azure half. Production (memql-znas) adds its values and a `database-health` report.

**Tech Stack:** Go 1.26 (`crypto/hkdf`, `crypto/aes`, `crypto/cipher`, `compress/gzip`), `github.com/Azure/azure-sdk-for-go/sdk/storage/azblob` v1.8.2 (already direct), `github.com/Azure/azure-sdk-for-go/sdk/azidentity` v1.14.1 (already in go.sum), kustomize, bash with `scripts/lib/capability.sh`, Python 3 (memql-znas `database-health`).

**Spec:** `docs/superpowers/specs/2026-11-25-recovery-bundle-design.md` (approved 2026-11-25). Section numbers below ("spec §4") refer to its Design sections.

## Global Constraints

- File: line 1 is exactly `MEMQL-RECOVERY-BUNDLE 1\n`; line 2 is one line of compact JSON ending `\n`, at most 64 KiB; the rest is AES-256-GCM ciphertext of the gzip'd payload JSON, with associated data = lines 1 and 2 byte for byte.
- Key: HKDF-SHA256(secret = the master key's 32 raw bytes, salt = 32 random bytes from the header, info = `memql.recovery-bundle.v1`, length 32). Nonce: 12 random bytes. The header names `"HKDF-SHA256"`, `"AES-256-GCM"`, `"gzip"`.
- Limits: `seal` refuses a payload over 64 MiB before compression; `open` refuses a file over 128 MiB or a header over 64 KiB before reading further, and stops decompressing at 64 MiB.
- Key fingerprint: `backup.KeyFingerprint(<64-char hex as configured>)` from `component/backup` (16 hex characters). No second fingerprint scheme.
- Master key: 64 hex characters decoding to 32 bytes after trimming surrounding whitespace, the same rule `component/secret` applies. Read only through the Kubernetes API, never through an env var or mount.
- Names: CronJob and ServiceAccount `memql-recovery-bundle`; ConfigMap `memql-recovery-bundle-status`; default container `memql-recovery-bundles`; ClusterRoles `memql-recovery-bundle-read` and `memql-recovery-bundle-inventory`; ClusterRoleBinding `memql-recovery-bundle-inventory`; Role and RoleBinding `memql-recovery-bundle-status`; RoleBinding `memql-recovery-bundle-read` (one per captured namespace).
- Schedule `10 3 * * *`, `timeZone: Etc/UTC`. Backup wait: poll every 30 s, at most 2 h. A backup schedule counts as stale after 26 h.
- Retention: the ObjectStore's `spec.retentionPolicy` (barman grammar `^[1-9][0-9]*[dwm]$`; m counts 31 days), unless `--retention` overrides it. Never delete the bundle just written, nor the newest 7 sealed with the expected key (the newest 7 overall when no expected key is set).
- Off-site: due when the last recorded copy is absent or older than 6 days. S3 `PutObject`, path-style, Signature V4, `x-amz-content-sha256` = the payload's hash, plus `Content-MD5`. Settings Secret keys: `endpoint`, `region`, `bucket`, `prefix` (optional), `accessKeyId`, `secretAccessKey`.
- Subcommand output: exactly one JSON line on stdout, human lines on stderr. Exit 0 ok, 2 bad flag, 3 refused, 4 prerequisite missing, 5 operation failed. No Secret value ever appears in output, logs, test failure messages or fixtures named after real values.
- No `k8s.io` dependency. The only new module requirement is azidentity v1.14.1 in the root `go.mod`.
- Engine stays product-neutral: no `znas`, no production hostnames or Azure resource names in engine code, manifests or tests (`TestEngineIsProductNeutral`). Public docs never call MemQL a database (`TestNoDatabaseProductClaims`).
- Stage files by explicit path (`git add <file>`), never `-A` or `.`. Commit on this branch. Never push, run an Azure write, or read a production Secret value without the owner's word in this session.

## Review Focus

- A master key value stored with surrounding whitespace (a trailing newline is common): withheld as a whole value, and `open` writes back the original bytes exactly, so `check --strict` matches. Test: Task 4.
- Binary Secret values (DER keys, keystores, values that are not UTF-8, an empty value): byte-exact through seal, open and the written manifests, with identical fingerprints. Test: Tasks 2 and 9.
- A captured namespace that does not exist, or whose Secrets list answers 403: the run fails with exit 4 naming the namespace and writes no partial bundle. Only a kind's 404 counts as "not installed". Test: Task 5.
- A second run the same night (`kubectl create job --from=cronjob/...`), or a name that already exists: nothing is overwritten, and the run still succeeds under a distinct name. Test: Tasks 6 and 8.
- A bundle from a later format, or a header naming an unknown KDF, cipher or compression: refused with exit 3 naming what is unsupported, and no panic. Test: Task 1.

---

### Task 1: The sealed file format

**Files:**
- Create: `component/recoverybundle/format.go`
- Test: `component/recoverybundle/format_test.go`

**Interfaces:**
- Produces:
  - `const Magic = "MEMQL-RECOVERY-BUNDLE 1\n"`, `const HKDFInfo = "memql.recovery-bundle.v1"`, `const MaxHeaderBytes = 64 << 10`, `const MaxPayloadBytes = 64 << 20`, `const MaxFileBytes = 128 << 20`
  - `type Header struct { CreatedAt time.Time; KeyFingerprint string; KDF KDFParams; AEAD AEADParams; Compression string }` with JSON tags `createdAt`, `keyFingerprint`, `kdf{name,salt,info}`, `aead{name,nonce}`, `compression`; salt and nonce are `[]byte` (base64 in JSON)
  - `func ParseMasterKey(hexKey string) ([]byte, error)`: trims whitespace, requires 64 hex characters / 32 bytes
  - `func Seal(masterKeyHex string, payload []byte, now time.Time) ([]byte, Header, error)`
  - `func ReadHeader(file []byte) (Header, error)`: parses lines 1 and 2 only
  - `func Open(file []byte, masterKeyHex string) (Header, []byte, error)`: returns the decompressed payload
  - Errors, matched with `errors.Is`: `ErrNotABundle`, `ErrUnsupported`, `ErrWrongKey` (fingerprint differs), `ErrTampered` (AEAD open failed), `ErrTooLarge`

- [ ] **Step 1: Write the failing tests** in `format_test.go`, with a test key built from a fixed 32-byte pattern (never a real key):
  - `TestSealOpenRoundTrip`: `Open(Seal(k, p))` returns `p`, and the header's `KeyFingerprint == backup.KeyFingerprint(k)`
  - `TestSealedFileStartsWithMagicAndOneHeaderLine`: `bytes.HasPrefix(file, []byte(Magic))`; line 2 parses as JSON with `kdf.name == "HKDF-SHA256"`, `kdf.info == HKDFInfo`, `len(salt) == 32`, `aead.name == "AES-256-GCM"`, `len(nonce) == 12`, `compression == "gzip"`
  - `TestTwoSealsOfOnePayloadDiffer`: different salt, nonce and ciphertext
  - `TestOpenWithAnotherKeyIsErrWrongKey`: `errors.Is(err, ErrWrongKey)`, with no plaintext returned
  - `TestAnyChangedByteIsErrTampered`: flip one byte in line 1, one in the header (keeping the JSON valid, e.g. a digit of `createdAt`), one in the ciphertext; each gives `ErrTampered` (a magic change may give `ErrNotABundle`)
  - `TestTruncatedFileIsRefused`, `TestHeaderOverLimitIsErrTooLarge`, `TestFileOverLimitIsErrTooLarge`, `TestSealRefusesPayloadOverLimit`
  - `TestUnknownFormatOrAlgorithmIsErrUnsupported`: magic `MEMQL-RECOVERY-BUNDLE 2\n`, `kdf.name "scrypt"`, `aead.name "ChaCha20"` and `compression "zstd"` each give `ErrUnsupported`, with the unsupported name in the error text
  - `TestParseMasterKey`: accepts 64 hex characters with surrounding whitespace, and refuses 63 characters, non-hex input and the empty string

- [ ] **Step 2: Run the tests and see them fail**

Run: `go test ./component/recoverybundle/ -run 'TestSeal|TestOpen|TestAny|TestTruncated|TestHeader|TestFile|TestUnknown|TestParseMasterKey|TestTwoSeals' -count=1`
Expected: FAIL (package does not compile: `Seal` undefined).

- [ ] **Step 3: Implement `format.go`.** Use `hkdf.Key(sha256.New, raw, salt, HKDFInfo, 32)`, `aes.NewCipher`, `cipher.NewGCM`, and `crypto/rand` for the salt and nonce. Marshal the header compactly with `encoding/json`. Associated data is `Magic + headerLine + "\n"`. `Open` checks the fingerprint before decrypting, so a wrong key gives `ErrWrongKey`, not `ErrTampered`. Decompress through `io.LimitReader(MaxPayloadBytes+1)` and refuse anything over the limit.

- [ ] **Step 4: Run the tests and see them pass** (same command). Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add component/recoverybundle/format.go component/recoverybundle/format_test.go
git commit -m "recovery bundle: sealed file format (HKDF-SHA256, AES-256-GCM)"
```

### Task 2: Payload model, fingerprints and cleaned objects

**Files:**
- Create: `component/recoverybundle/payload.go`, `component/recoverybundle/clean.go`
- Test: `component/recoverybundle/payload_test.go`, `component/recoverybundle/clean_test.go`

**Interfaces:**
- Produces:
  - `type Payload struct { Format int; CreatedAt time.Time; EngineVersion string; Installation Installation; MasterKey MasterKeyInfo; Backup Pairing; Secrets []SecretEntry; LeftOut []LeftOutSecret; Objects []ObjectEntry; Inventory Inventory }`, with JSON field names in lowerCamelCase as spec §3 lists. `Format` is always `1`.
  - `type Installation struct { Namespace, Domain, KubernetesVersion string }`
  - `type MasterKeyInfo struct { Fingerprint string; Withheld []WithheldPlace }`
  - `type WithheldPlace struct { Namespace, Secret, Key string; Prefix, Suffix []byte }`: Prefix and Suffix hold the whitespace that surrounded the key, so it can be restored exactly
  - `type SecretEntry struct { Namespace, Name, Type string; Class Class; Labels, Annotations map[string]string; Data map[string][]byte; Keys map[string]KeySource }`
  - `type Class string` with `ClassClusterOnly = "cluster-only"`, `ClassKeyVault = "key-vault"`, `ClassCertificate = "certificate"`
  - `type KeySource struct { VaultEntry string; FromTemplate bool; ExternalSecret string }`
  - `type LeftOutSecret struct { Namespace, Name, Reason string }`
  - `type ObjectEntry struct { Group, Version, Kind, Namespace, Name string; Set ObjectSet; Object map[string]any; Fingerprint string }`, with `type ObjectSet string` taking the values `SetApply = "apply"` and `SetReference = "reference"`
  - `type Pairing struct { Backup, BackupID, Phase string; StartedAt, StoppedAt *time.Time; ClusterUID, ServerName, ObjectStore string; RecoveryWindow map[string]any; Flags []string }`
  - `type Inventory struct { Nodes []NodeInfo; Workloads []WorkloadInfo; Applications []AppPin }`, where `NodeInfo{Name, Pool, InstanceType, Zone, Kubelet}`, `WorkloadInfo{Namespace, Kind, Name string; Replicas *int; Images []string}` and `AppPin{Namespace, Name, RepoURL, Path, TargetRevision, SyncedRevision string; Images []string}`
  - `func ValueFingerprint(v []byte) string`: returns `"sha256:" + hex`
  - `func ObjectFingerprint(obj map[string]any) (string, error)`: sha256 of `json.Marshal(obj)` (map keys sort, so the JSON is canonical)
  - `func CleanObject(obj map[string]any, keepStatus bool) map[string]any`: returns a deep copy without `metadata.{uid,resourceVersion,generation,creationTimestamp,managedFields,selfLink,ownerReferences}`, without the annotation `kubectl.kubernetes.io/last-applied-configuration`, and without `status` unless keepStatus. It drops an annotations map left empty.
  - `func (s SecretEntry) FileName() string`, which gives `secrets/<class>/<namespace>/<name>.yaml`, and `func (o ObjectEntry) FileName() string`, which gives `objects/<group or "core">/<lower-case kind>/<namespace or "_cluster">/<name>.yaml` for `SetApply` and the same under `reference/` for `SetReference` (ruling R7: one directory level per part, so no separator can collide, the group keeps two kinds of one name apart, and `_cluster` cannot be a namespace name). These are the one naming rule `open` and the manifest share.
  - `func (p *Payload) Manifest() Manifest`, where:
    - `type Manifest struct { Format int; CreatedAt time.Time; EngineVersion string; Installation Installation; MasterKey MasterKeyInfo; Backup Pairing; Secrets []ManifestSecret; LeftOut []LeftOutSecret; Objects []ManifestObject; Inventory Inventory }`
    - `type ManifestSecret struct { Namespace, Name, Type string; Class Class; File string; Keys map[string]ManifestKey }`
    - `type ManifestKey struct { Fingerprint string; Source *KeySource }`
    - `type ManifestObject struct { Group, Kind, Namespace, Name string; Set ObjectSet; File, Fingerprint string }`

    It is the payload with every value replaced by its fingerprint and every object by its fingerprint and file. `open` writes it to `manifest.json`, and `check` reads it.

- [ ] **Step 1: Write the failing tests**
  - `TestPayloadJSONRoundTripKeepsBinaryValues`: a Secret holding `[]byte{0x00, 0xff, 0xfe}`, an empty value and a UTF-8 value round-trips through `json.Marshal`/`Unmarshal` with `bytes.Equal` (`[]byte` is base64 in JSON)
  - `TestValueFingerprint`: `ValueFingerprint([]byte("abc")) == "sha256:ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad"`
  - `TestObjectFingerprintIgnoresKeyOrder`: two maps with the same content built in a different order give the same fingerprint
  - `TestCleanObjectStripsServerFields`: every field listed above is gone, `spec` is untouched, the input map is unchanged, `status` is kept only when `keepStatus` is true, and the last-applied annotation is removed while other annotations stay
  - `TestManifestCarriesNoValues`: `json.Marshal(p.Manifest())` contains no `Data` byte sequence from a payload with recognisable sentinel values, and contains each key's fingerprint

- [ ] **Step 2: Run the tests and see them fail.** Run: `go test ./component/recoverybundle/ -run 'TestPayload|TestValueFingerprint|TestObjectFingerprint|TestCleanObject|TestManifest' -count=1`. Expected: FAIL (undefined).

- [ ] **Step 3: Implement `payload.go` and `clean.go`** with the types and functions above.

- [ ] **Step 4: Run the tests and see them pass.** Expected: PASS.

- [ ] **Step 5: Commit**

```bash
git add component/recoverybundle/payload.go component/recoverybundle/payload_test.go component/recoverybundle/clean.go component/recoverybundle/clean_test.go
git commit -m "recovery bundle: payload model, fingerprints, cleaned objects"
```

### Task 3: Which Secrets go in, and their classes

**Files:**
- Create: `component/recoverybundle/select.go`
- Test: `component/recoverybundle/select_test.go`

**Interfaces:**
- Consumes: `SecretEntry`, `LeftOutSecret`, `Class`, `KeySource` (Task 2).
- Produces:
  - `type RawSecret struct { Namespace, Name, Type string; Labels, Annotations map[string]string; Data map[string][]byte; Owners []OwnerRef }`, `type OwnerRef struct { Kind, Name string; Controller bool }`
  - `type ExternalSecretRef struct { Namespace, Name, Target, CreationPolicy string; Keys []ExternalKey }`, `type ExternalKey struct { SecretKey, VaultEntry string; FromTemplate bool }`: parsed from ExternalSecret specs (`spec.target.name`, `spec.target.creationPolicy`, `spec.data[].secretKey` / `remoteRef.key`, and `spec.target.template.data` keys as `FromTemplate`)
  - `func ParseExternalSecret(obj map[string]any) (ExternalSecretRef, error)`
  - `type SelectOptions struct { Exclude []string }`: each entry is `<namespace>/<glob>`, matched with `path.Match`
  - `func SelectSecrets(raw []RawSecret, externals []ExternalSecretRef, opts SelectOptions) ([]SecretEntry, []LeftOutSecret)`

Rules (spec §2, "Secrets"), with the left-out reasons as fixed strings:

| Condition | Reason / Class |
|---|---|
| type `kubernetes.io/service-account-token`, `bootstrap.kubernetes.io/token` or `helm.sh/release.v1` | reason `minted-by-the-cluster` |
| a controller owner whose kind is not `ExternalSecret` | reason `recreated-by-its-owner:<Kind>/<name>` |
| matches `--exclude` | reason `excluded-by-installation` |
| owned by an ExternalSecret, or the target of a `Merge` ExternalSecret in its namespace | class `key-vault`; `Keys` filled from that ExternalSecret |
| annotation `cert-manager.io/certificate-name` present | class `certificate` |
| anything else | class `cluster-only` |

Every kept Secret loses the `kubectl.kubernetes.io/last-applied-configuration` annotation. Output is sorted by namespace, then name.

- [ ] **Step 1: Write the failing tests**
  - `TestSelectLeavesOutMintedAndOwnerRecreated`: a service-account-token, a CNPG-owned `x-db-ca` (Owner kind `Cluster`, controller) and a Deployment-owned Secret are left out with the reasons above
  - `TestSelectKeepsExternalSecretOwned`: owned by `ExternalSecret/x` gives class `key-vault`
  - `TestSelectMergeTargetIsKeyVaultWithKeySources`: two Merge ExternalSecrets targeting one Secret give `Keys["A"].VaultEntry == "vault-a"` and `Keys["T"].FromTemplate == true`, and a key nothing feeds has no `KeySource`
  - `TestSelectCertificateClass`, `TestSelectClusterOnlyDefault`
  - `TestSelectExcludeGlob`: `memql-pipelines/mp-*-retired` leaves out a matching name with `excluded-by-installation` and keeps a non-matching one
  - `TestSelectDropsLastAppliedAnnotation`
  - `TestParseExternalSecret` against a fixture shaped like `{spec:{target:{name,creationPolicy,template:{data:{T:"github"}}},data:[{secretKey:"A",remoteRef:{key:"vault-a"}}]}}`

- [ ] **Step 2: Run and see them fail.** `go test ./component/recoverybundle/ -run 'TestSelect|TestParseExternalSecret' -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement `select.go`.**
- [ ] **Step 4: Run and see them pass.** Expected: PASS.
- [ ] **Step 5: Commit**

```bash
git add component/recoverybundle/select.go component/recoverybundle/select_test.go
git commit -m "recovery bundle: secret selection, classes and vault sources"
```

### Task 4: The master key, by value

**Files:**
- Create: `component/recoverybundle/masterkey.go`
- Test: `component/recoverybundle/masterkey_test.go`

**Interfaces:**
- Consumes: `SecretEntry`, `ObjectEntry`, `WithheldPlace` (Task 2); `ParseMasterKey` (Task 1).
- Produces:
  - `func KeyForms(masterKeyHex string) ([][]byte, error)`: the raw 32 bytes, lower-case and upper-case hex, base64 of the raw bytes (`StdEncoding`, `RawStdEncoding`, `URLEncoding`, `RawURLEncoding`), and base64 (`StdEncoding`) of the lower-case and upper-case hex
  - `func WithholdMasterKey(masterKeyHex string, secrets []SecretEntry, objects []ObjectEntry) ([]WithheldPlace, error)`: removes, in place, every Data value that is a key form with only whitespace around it, records its place with that whitespace as Prefix/Suffix, and returns the places sorted. Returns `*EmbeddedKeyError{Place string}` when a key form appears anywhere else: inside a longer value, a label, an annotation, or the JSON of any object.
  - `type EmbeddedKeyError struct { Place string }` with `Error()` = `"the master key appears inside " + Place + "; a bundle would carry it"`. Place is `<ns>/<secret>/<key>`, `<ns>/<secret>/annotation:<name>`, `<ns>/<secret>/label:<name>`, or `object:<Kind>/<ns>/<name>`; it names a location, never a value.
  - `func ReinsertMasterKey(secrets []SecretEntry, places []WithheldPlace, masterKeyHex string) error`: writes `Prefix + <hex exactly as it was withheld> + Suffix` back. The withheld form is the hex form that was found, so record which of lower or upper case in `WithheldPlace.Form string` (`"hex-lower"` or `"hex-upper"`; any other form found as a whole value is an `EmbeddedKeyError`, because the engine reads only hex).

- [ ] **Step 1: Write the failing tests**, with a test key built from a fixed pattern:
  - `TestWithholdWholeValue`: Secret `ns/s` key `MEMQL_MASTER_KEY` equal to the hex: the value is gone and `places == [{ns,s,MEMQL_MASTER_KEY,"","","hex-lower"}]`
  - `TestWithholdKeepsSurroundingWhitespace`: value `hex + "\n"` gives `Suffix == []byte("\n")`; after `ReinsertMasterKey` the value is byte-identical to the original
  - `TestEmbeddedKeyStopsTheRun`: in a table, each `KeyForms` form placed inside `"prefix-"+form+"-suffix"`, inside an annotation, inside a label and inside an object's spec gives `*EmbeddedKeyError` whose Place names that location and whose message holds no key form
  - `TestSecondWholeValueCopyIsWithheldToo`: the same key in two Secrets gives two places
  - `TestUpperCaseHexWholeValueRoundTrips`
  - `TestNoKeyNoPlaces`: secrets without the key are unchanged and give no error

- [ ] **Step 2: Run and see them fail.** `go test ./component/recoverybundle/ -run 'TestWithhold|TestEmbedded|TestSecondWhole|TestUpperCase|TestNoKey' -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement `masterkey.go`** with `bytes.Contains` over every form, and a whole-value check of `bytes.TrimSpace(v)` equal to a hex form. Add `Form string` to `WithheldPlace` in `payload.go`.
- [ ] **Step 4: Run and see them pass.**
- [ ] **Step 5: Commit**

```bash
git add component/recoverybundle/masterkey.go component/recoverybundle/masterkey_test.go component/recoverybundle/payload.go
git commit -m "recovery bundle: find the master key by value, withhold and restore it"
```

### Task 5: Reading the cluster, and pairing with the night's backup

**Files:**
- Create: `component/recoverybundle/kube.go`, `component/recoverybundle/collect.go`, `component/recoverybundle/pairing.go`
- Test: `component/recoverybundle/collect_test.go`, `component/recoverybundle/pairing_test.go`, `component/recoverybundle/fakeapi_test.go` (a test helper: an `httptest.Server` serving canned JSON per path and recording requests)

**Interfaces:**
- Consumes: `deploycontrol.ClusterAPI` (`Do`), `deploycontrol.IsNotFound`; Tasks 2 to 4.
- Produces:
  - `type API interface { Do(ctx context.Context, method, path, contentType string, body []byte) ([]byte, error) }`, which `*deploycontrol.ClusterAPI` satisfies
  - `func listAll(ctx context.Context, api API, path string) ([]map[string]any, error)`: pages with `limit=500` and `continue`
  - `func preferredVersion(ctx context.Context, api API, group string) (version string, installed bool, err error)`: GET `/apis/<group>`, where a 404 means not installed
  - `var capturedKinds = []kindSpec{...}`, with `kindSpec{Group, Plural, Kind string; Namespaced, KeepStatus bool; Set ObjectSet; Newest int}`. Contents (spec §2, "Objects"): `external-secrets.io` secretstores and externalsecrets (apply, namespaced), clustersecretstores (apply, cluster); `postgresql.cnpg.io` clusters, databases, scheduledbackups and poolers (reference), backups (reference, KeepStatus, Newest 3); `barmancloud.cnpg.io` objectstores (reference, KeepStatus); `argoproj.io` applications, appprojects and applicationsets (apply); `cert-manager.io` clusterissuers (apply, cluster), certificates and issuers (reference); `networking.k8s.io` ingresses (reference); core serviceaccounts (reference: their `azure.workload.identity/client-id` annotations are what the checklist lists); core namespaces (apply, `get` per captured namespace)
  - `type CollectOptions struct { Namespaces []string; MasterKey SecretKeyRef; Exclude []string; EngineVersion string }` and `type SecretKeyRef struct { Namespace, Secret, Key string }`, with `func ParseSecretKeyRef(s string) (SecretKeyRef, error)` for `<ns>/<secret>/<key>`
  - `func Collect(ctx context.Context, api API, opts CollectOptions) (*Payload, string, error)`: returns the payload with the master key already withheld (Task 4), and the master key hex string for sealing. A Secrets list answering 404 or 403 for a captured namespace returns `*PrerequisiteError{What}` (exit 4). `Installation.Domain` comes from ConfigMap `memql-domain` key `MEMQL_DOMAIN` in the first namespace, left empty if absent. `KubernetesVersion` comes from `/version` `gitVersion`. The inventory lists `/api/v1/nodes` and the cluster-wide `/apis/apps/v1/{deployments,statefulsets,daemonsets}` and `/apis/batch/v1/cronjobs`. Applications become `AppPin` from `spec.source` and `status.sync.revision` / `status.summary.images`.
  - `type PrerequisiteError struct { What string }`
  - `type WaitOptions struct { Namespace, Cluster string; Poll, Deadline time.Duration; Now func() time.Time; Sleep func(context.Context, time.Duration) error }`
  - `func WaitForBackup(ctx context.Context, api API, opts WaitOptions) (Pairing, error)`: per spec §4, "Waiting for the backup". It finds the ScheduledBackup with `spec.cluster.name == Cluster` (the newest `status.lastScheduleTime` if several), then the Backup labelled `cnpg.io/scheduled-backup=<name>` created at or after that time. It returns the Flags `backup-failed`, `backup-still-running` or `backup-schedule-stale`. `ServerName` and `ObjectStore` come from the Cluster's `spec.plugins[]` entry whose `isWALArchiver` is true (`parameters.serverName`, `parameters.barmanObjectName`); `ClusterUID` from its `metadata.uid`; `RecoveryWindow` from the ObjectStore's `status.serverRecoveryWindow[serverName]`.

- [ ] **Step 1: Write the failing tests** against the fake API server:
  - `TestCollectReadsSecretsObjectsAndInventory`: two namespaces with fixtures give the expected Secret count, left-out count, objects per kind with server fields stripped, an inventory with nodes, workloads and app pins, and the master key withheld
  - `TestCollectKindNotInstalledIsRecordedNotFatal`: `/apis/external-secrets.io` answers 404, and Collect succeeds with no ExternalSecret objects
  - `TestCollectForbiddenNamespaceIsPrerequisiteError` and `TestCollectMissingNamespaceIsPrerequisiteError`: the Secrets list answers 403 or 404, giving `*PrerequisiteError` whose `What` names the namespace and no payload
  - `TestCollectMissingMasterKeyIsPrerequisiteError`
  - `TestCollectPagesThroughContinue`: a Secrets list split over two pages is read whole
  - `TestCollectNeverLogsValues`: run with a `slog` handler writing to a buffer; the buffer contains no fixture value
  - `TestWaitCompleted`, `TestWaitFailedIsFlaggedNotFatal`, `TestWaitStillRunningAtDeadline` (a fake clock; `Sleep` advances it), `TestWaitStaleSchedule` (lastScheduleTime 27 h ago), `TestWaitFindsBackupByLabelWithoutOwner`, `TestPairingReadsServerNameFromArchiverPlugin`

- [ ] **Step 2: Run and see them fail.** `go test ./component/recoverybundle/ -run 'TestCollect|TestWait|TestPairing' -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement `kube.go`, `collect.go` and `pairing.go`.** Read Secrets with `Do(GET, "/api/v1/namespaces/<ns>/secrets?limit=500")` and decode `data` with base64. Wait before reading any Secret: the caller (Task 8) calls `WaitForBackup` first, so `Collect` does no waiting.
- [ ] **Step 4: Run and see them pass.**
- [ ] **Step 5: Commit**

```bash
git add component/recoverybundle/kube.go component/recoverybundle/collect.go component/recoverybundle/pairing.go component/recoverybundle/collect_test.go component/recoverybundle/pairing_test.go component/recoverybundle/fakeapi_test.go
git commit -m "recovery bundle: read secrets, objects and inventory; pair with the night's backup"
```

### Task 6: Where it is written: destination, Azure Blob store, retention

**Files:**
- Create: `component/recoverybundle/destination.go`, `component/recoverybundle/store.go`, `component/recoverybundle/store_azure.go`, `component/recoverybundle/retention.go`
- Modify: `go.mod`, `go.sum` (`go get github.com/Azure/azure-sdk-for-go/sdk/azidentity@v1.14.1`, then `go mod tidy`)
- Test: `component/recoverybundle/destination_test.go`, `component/recoverybundle/retention_test.go`, `component/recoverybundle/store_azurite_test.go` (gated on `MEMQL_AZURITE_TEST_CONNECTION_STRING`, as `integrations/azureblob/blocks_azurite_test.go` is)

**Interfaces:**
- Consumes: `API`, `PrerequisiteError` (Task 5).
- Produces:
  - `type Destination struct { Account, ServiceURL string; Emulator bool }`
  - `func ParseDestination(destinationPath string) (Destination, error)`: for `https://<account>.blob.core.windows.net/<container>/`, the account is from the host and ServiceURL is `https://<account>.blob.core.windows.net/`; for `http://<host>:<port>/<account>/<container>`, the account is the first path segment, ServiceURL is `http://<host>:<port>/<account>/` and `Emulator` is true. Anything else, `s3://`, `gs://` and `azure://<container>/` included, is an error naming the form.
  - `type CredentialMode struct { ConnectionString *SecretKeyRef; WorkloadIdentity bool }`
  - `func ReadObjectStore(ctx context.Context, api API, namespace, name string) (destinationPath string, mode CredentialMode, retention string, err error)`: reads `spec.configuration.{destinationPath, azureCredentials}` and `spec.retentionPolicy`. Any `s3Credentials` or `googleCredentials` gives `*RefusedError{Why}` (exit 3).
  - `type RefusedError struct { Why string }`
  - `type BlobInfo struct { Name string; Created time.Time; Metadata map[string]string; Size int64 }`
  - `type Store interface { EnsureContainer(ctx context.Context) error; Put(ctx context.Context, name string, data []byte, meta map[string]string) error; Get(ctx context.Context, name string) ([]byte, error); List(ctx context.Context) ([]BlobInfo, error); Delete(ctx context.Context, name string) error }`, with `var ErrExists`, which Put returns when the name is taken (it uses `If-None-Match: *`)
  - `func NewAzureStore(ctx context.Context, api API, namespace string, dest Destination, mode CredentialMode, container string) (Store, error)`. With a connection string, the value is read through the API and `azblob.NewClientFromConnectionString` is used. With workload identity it uses `azidentity.NewWorkloadIdentityCredential(nil)`; a missing `AZURE_CLIENT_ID`, `AZURE_TENANT_ID` or `AZURE_FEDERATED_TOKEN_FILE` gives `*PrerequisiteError{"workload identity is not set up for this ServiceAccount"}`. `EnsureContainer` creates the container when the credential allows; a 403 on create while the container is absent gives `*PrerequisiteError` naming the container and the Azure setup step.
  - Blob metadata keys: `keyfingerprint`, `backupid`, `createdat`.
  - `func BlobName(createdAt time.Time, backupID string, attempt int) string`: `2006-01-02T150405Z--<backupID>.mrb` (`--none` when there is no pairing), with `-<attempt>` before `.mrb` when attempt > 1
  - `func ParseRetention(s string) (time.Duration, error)`
  - `func PlanRetention(blobs []BlobInfo, now time.Time, retention time.Duration, expectedFingerprint, justWritten string) []string`: the names to delete (rules in Global Constraints)

- [ ] **Step 1: Write the failing tests**
  - `TestParseDestination`, as a table: the two valid forms above; `azure://memql-db-backups/` (error that names the host-first rule); `https://x.blob.core.windows.net` with no container (error); `s3://b/`
  - `TestParseRetention`: `30d` is 720 h, `7d` is 168 h, `2w` is 336 h, `1m` is 744 h; `0d`, `30`, `30h` and `""` are errors
  - `TestPlanRetentionWindow`: 40 daily blobs with retention 30 d give the 10 oldest; `TestPlanRetentionKeepsNewestSeven`: 10 blobs all 60 days old give only the 3 oldest, and never the just-written one
  - `TestPlanRetentionKeepsExpectedKeysNewestSeven`: 20 old blobs of fingerprint A and 5 new ones of B, expected A, keep the newest 7 of A and every B within the window
  - `TestBlobNameSortsByTime`, `TestBlobNameAttemptSuffix`
  - `TestAzureStoreRoundTrip` (Azurite-gated): EnsureContainer twice, Put, a second Put of the same name returning `ErrExists`, Get byte-equal, List with metadata, Delete
  - `TestWorkloadIdentityWithoutEnvIsPrerequisiteError`
  - `TestReadObjectStoreRefusesOtherBackends`

- [ ] **Step 2: Run and see them fail.** `go test ./component/recoverybundle/ -run 'TestParseDestination|TestParseRetention|TestPlanRetention|TestBlobName|TestAzureStore|TestWorkloadIdentity|TestReadObjectStore' -count=1`. Expected: FAIL.
- [ ] **Step 3: Add azidentity and implement** the four files. In `store_azure.go`, use `UploadBuffer` with `AccessConditions.ModifiedAccessConditions.IfNoneMatch = azcore.ETagAny` and map `BlobAlreadyExists`/412 to `ErrExists`. List with `Include: azblob.ListBlobsInclude{Metadata: true}`.
- [ ] **Step 4: Run and see them pass**, including the Azurite test with a local Azurite (the command is in the comment at the top of `integrations/azureblob/blocks_azurite_test.go`). Then run `scripts/ci/module-integrity.sh`. Expected: PASS, with no go.mod or go.sum drift.
- [ ] **Step 5: Commit**

```bash
git add go.mod go.sum component/recoverybundle/destination.go component/recoverybundle/store.go component/recoverybundle/store_azure.go component/recoverybundle/retention.go component/recoverybundle/destination_test.go component/recoverybundle/retention_test.go component/recoverybundle/store_azurite_test.go
git commit -m "recovery bundle: blob destination, Azure store, retention"
```

### Task 7: The copy outside Azure

**Files:**
- Create: `component/recoverybundle/offsite.go`, `component/recoverybundle/sigv4.go`
- Test: `component/recoverybundle/offsite_test.go`, `component/recoverybundle/sigv4_test.go`

**Interfaces:**
- Consumes: `API`, `SecretKeyRef` (Task 5).
- Produces:
  - `type OffsiteTarget struct { Endpoint, Region, Bucket, Prefix, AccessKeyID, SecretAccessKey string }`
  - `func ReadOffsiteTarget(ctx context.Context, api API, namespace, secret string) (*OffsiteTarget, error)`: returns `nil, nil` when the Secret is absent (404), which turns the copy off, and an error naming the missing key when one of the five required keys is absent
  - `func SignV4(req *http.Request, payloadSHA256Hex, accessKeyID, secretAccessKey, region, service string, now time.Time)`: sets `x-amz-date`, `x-amz-content-sha256` and `Authorization`
  - `func PutOffsite(ctx context.Context, client *http.Client, t OffsiteTarget, name string, body []byte, now time.Time) (string, error)`: a path-style PUT of `https://<endpoint host>/<bucket>/<prefix><name>` with `Content-MD5`; returns the object key; a non-2xx status is an error carrying the status code and no body text over 512 bytes
  - `func OffsiteDue(lastCopiedAt *time.Time, now time.Time) bool`: true when lastCopiedAt is nil or older than 6 days

- [ ] **Step 1: Write the failing tests**
  - `TestSignV4MatchesAWSPutObjectExample`: AWS's published S3 example ("Signature Calculations for the Authorization Header: Transferring Payload in a Single Chunk", the PUT Object example). Use access key `AKIAIOSFODNN7EXAMPLE`, secret `wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY`, region `us-east-1`, time `20130524T000000Z`, `PUT /test$file.text` on host `examplebucket.s3.amazonaws.com` with `x-amz-storage-class: REDUCED_REDUNDANCY` and `Date: Fri, 24 May 2013 00:00:00 GMT`, body `Welcome to Amazon S3.`. The expected signature is the one that page gives, `98ad721746da40c64f1a55b78f14c238d841ea1380cd77a1b5971af0ece108bd`; check it against the page before relying on it.
  - `TestPutOffsiteSendsSignedPathStyleRequest`: an httptest server asserts the method PUT, the path `/bucket/prefix/name.mrb`, a `Content-MD5` equal to base64(md5(body)), an `x-amz-content-sha256` equal to hex(sha256(body)), and an Authorization header starting `AWS4-HMAC-SHA256 Credential=<id>/`
  - `TestPutOffsiteNon2xxIsError`, `TestReadOffsiteTargetAbsentIsOff`, `TestReadOffsiteTargetMissingKeyNamesIt`
  - `TestOffsiteDue`: nil gives true, 5 days 23 hours gives false, 6 days 1 minute gives true

- [ ] **Step 2: Run and see them fail.** `go test ./component/recoverybundle/ -run 'TestSignV4|TestPutOffsite|TestReadOffsite|TestOffsiteDue' -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement `sigv4.go` and `offsite.go`**, standard library only. The canonical request is: method, URI-encoded path, sorted query, sorted lower-case headers, the signed-headers list, then the payload hash.
- [ ] **Step 4: Run and see them pass.**
- [ ] **Step 5: Commit**

```bash
git add component/recoverybundle/offsite.go component/recoverybundle/sigv4.go component/recoverybundle/offsite_test.go component/recoverybundle/sigv4_test.go
git commit -m "recovery bundle: weekly off-site copy over S3 (Signature V4)"
```

### Task 8: The night: status record, `seal`, `key-fingerprint`, and the subcommand

**Files:**
- Create: `component/recoverybundle/status.go`, `component/recoverybundle/seal.go`, `subcommand_recovery_bundle.go`
- Modify: `subcommand_stub.go`, `subcommand_identity.go` (add `case "recovery-bundle": return true, runRecoveryBundleSubcommand(args[1:])`, with the "Available on EVERY node binary" comment the neighbouring cases carry)
- Test: `component/recoverybundle/status_test.go`, `component/recoverybundle/seal_test.go`, `subcommand_recovery_bundle_test.go`

**Interfaces:**
- Consumes: everything from Tasks 1 to 7.
- Produces:
  - `const StatusConfigMap = "memql-recovery-bundle-status"`
  - `type Status struct { LastAttemptAt, LastSuccessAt *time.Time; LastBundle, LastBundleSha256 string; LastBundleBytes int64; KeyFingerprint, ExpectedKeyFingerprint, PairedBackup string; SecretsIncluded, SecretsLeftOut int; Issues []string; OffsiteLastCopiedAt *time.Time; OffsiteLastObject, OffsiteLastError string }`, stored as ConfigMap `data` under exactly the lowerCamelCase field names of spec §9, with times in RFC 3339 and `issues` comma-separated
  - `func ReadStatus(ctx context.Context, api API, namespace string) (Status, bool, error)` and `func WriteStatus(ctx context.Context, api API, namespace string, s Status) error`: GET, then PUT with the read `resourceVersion`, or POST when absent. The ConfigMap carries labels `app.kubernetes.io/name: memql-recovery-bundle` and `app.kubernetes.io/part-of: memql`, and no `app.kubernetes.io/instance`.
  - `type SealOptions struct { Namespace, Cluster, Container, OffsiteSecret, ExpectKeyFingerprint, Retention string; Namespaces, Exclude []string; MasterKey SecretKeyRef; Wait time.Duration; Poll time.Duration; EngineVersion string; Now func() time.Time }`
  - `type SealDeps struct { API API; NewStore func(ctx context.Context, dest Destination, mode CredentialMode) (Store, error); HTTP *http.Client; Sleep func(context.Context, time.Duration) error }`
  - `type Envelope struct { OK bool; Outcome string; Bundle *BundleRef; Pairing *Pairing; Counts Counts; Issues []string; Offsite OffsiteResult; Error string }`, with `Outcome` one of `sealed`, `refused`, `failed`; `BundleRef{Name string; Bytes int64; SHA256, KeyFingerprint string}`; `Counts{Secrets, LeftOut, Withheld, Objects int}`; `OffsiteResult{State string; Object, Error string}` where State is one of `copied`, `not-due`, `off`, `failed`
  - `func RunSeal(ctx context.Context, deps SealDeps, opts SealOptions) (Envelope, int)`. The order is: the backup wait, then the ObjectStore read, the store, Collect, the expected-key check (issue `master-key-not-the-expected-one`, or `expected-key-fingerprint-unset`), Seal, Put (on `ErrExists`, retry with attempt 2 up to 5), Get, a byte compare, Open and a re-check of counts and fingerprints, retention, the off-site copy when due, and last the status write. Exit codes: 0, 3 (`*EmbeddedKeyError`, `*RefusedError`, payload `ErrTooLarge`), 4 (`*PrerequisiteError`), 5 (any other failure). An off-site failure is an issue, not a failure. The status is written on every outcome, with `LastSuccessAt` advanced only on exit 0. `RunSeal` bounds itself with `context.WithTimeout(ctx, opts.Wait+20*time.Minute)`, which is inside the CronJob's 9000-second deadline, so a stuck API server still leaves its envelope and a status write.
  - `func runRecoveryBundleSubcommand(args []string) int` in `main`. `seal` takes the flags `--namespace` (default `$POD_NAMESPACE`), `--namespaces` (comma list, default the namespace), `--cluster` (default `memql-db`), `--container` (default `memql-recovery-bundles`), `--master-key` (default `<ns>/memql-secrets/MEMQL_MASTER_KEY`), `--exclude` (repeatable), `--offsite-secret`, `--expect-key-fingerprint`, `--retention`, `--wait` (default `2h`) and `--engine-version` (default the binary's). It builds `deploycontrol.NewClusterAPI()`, prints the envelope as one JSON line, and logs to stderr. `key-fingerprint` takes `--key-file` (`-` is stdin) and prints `{"keyFingerprint":"<16 hex>"}`.

- [ ] **Step 1: Write the failing tests**
  - `TestWriteStatusCreatesThenUpdates` (fake API: a 404 GET leads to a POST; a second write is a PUT carrying the resourceVersion); `TestStatusRoundTrip`
  - In `seal_test.go`, with the fake API and an in-memory `Store`:
    - `TestRunSealHappyPath`: exit 0, a blob present with metadata, the envelope counts right, the status `LastSuccessAt` set
    - `TestRunSealEmbeddedKeyRefusesAndWritesNothing`: exit 3, no blob, status issue names the place
    - `TestRunSealPrerequisiteMissing`: exit 4
    - `TestRunSealReadBackMismatchFails`: the store returns altered bytes on Get, giving exit 5 and no `LastSuccessAt`
    - `TestRunSealNameTakenUsesNextAttempt`
    - `TestRunSealExpectedKeyMismatchSealsAndFlags`
    - `TestRunSealOffsiteFailureIsAnIssueNotAFailure`
    - `TestRunSealOffsiteNotDue`
    - `TestRunSealOverLimitIsRefused`
    - `TestRunSealReadsNoSecretBeforeTheBackupIsDone`: the fake API records that no `/secrets` path was requested before the Backup phase turned completed
  - In `subcommand_recovery_bundle_test.go`:
    - `TestRecoveryBundleUnknownVerbIsExit2`
    - `TestKeyFingerprintPrintsOneJSONLine`: stdin key gives `backup.KeyFingerprint`
    - `TestSealFlagsDefaultFromPodNamespace`: parse only, through a `parseSealFlags(args []string, env func(string) string) (recoverybundle.SealOptions, error)` helper

- [ ] **Step 2: Run and see them fail.** `go test ./component/recoverybundle/ -run 'TestWriteStatus|TestStatusRoundTrip|TestRunSeal' -count=1 && go test . -run 'TestRecoveryBundle|TestKeyFingerprint|TestSealFlags' -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement** `status.go`, `seal.go`, the subcommand and the two dispatch cases.
- [ ] **Step 4: Run and see them pass**, then build every node type: `go build . && go build -tags identity . && go build -tags agent . && go build -tags workbench .`. Expected: PASS and four builds.
- [ ] **Step 5: Commit**

```bash
git add component/recoverybundle/status.go component/recoverybundle/seal.go component/recoverybundle/status_test.go component/recoverybundle/seal_test.go subcommand_recovery_bundle.go subcommand_recovery_bundle_test.go subcommand_stub.go subcommand_identity.go
git commit -m "recovery bundle: nightly seal, status record, key-fingerprint subcommand"
```

### Task 9: Restore: `open`

**Files:**
- Create: `component/recoverybundle/open.go`, `component/recoverybundle/recovery_cluster.go`, `component/recoverybundle/checklist.go`, `component/recoverybundle/checklist.md.tmpl` (embedded with `//go:embed`)
- Modify: `subcommand_recovery_bundle.go` (the `open` verb)
- Test: `component/recoverybundle/open_test.go`, `component/recoverybundle/recovery_cluster_test.go`

**Interfaces:**
- Consumes: `Open`, `ReadHeader` (Task 1); `Payload`, `Manifest`, `CleanObject` (Task 2); `ReinsertMasterKey` (Task 4).
- Produces:
  - `type OpenOptions struct { OutDir, TargetTime string }`
  - `type OpenReport struct { KeyFingerprint string; Files int; Withheld int }`
  - `func OpenToDir(file []byte, masterKeyHex string, opts OpenOptions) (OpenReport, error)`. It refuses an existing non-empty OutDir (`*RefusedError`) and writes nothing before the bundle opens. It writes the tree of spec §7 (`RESTORE.md`, `manifest.json`, `secrets/<class>/<ns>/<name>.yaml`, `objects/<group>/<kind>/<ns or _cluster>/<name>.yaml`, `reference/...` (the `FileName` rule of Task 2), `database/recovery-cluster.yaml`, `database/objectstore.yaml`), with directories at 0700 and files at 0600. Secrets are written as `v1` Secret YAML with `data` base64, the master key reinserted. Before writing each object file it checks that `ObjectFingerprint` of the object equals the stored fingerprint, and refuses on a mismatch.
  - `func RecoveryCluster(captured map[string]any, objectStore, serverName, targetTime string) (map[string]any, error)`: per spec §7, "The recovery Cluster". It keeps name, namespace, `imageName`, `instances`, `storage`, `walStorage`, `postgresql`, `resources`, `affinity`, `serviceAccountTemplate` and `enablePDB`; sets `bootstrap.recovery.source: origin` (plus `recoveryTarget.targetTime` when given), `externalClusters` with the barman plugin naming `barmanObjectName` and `serverName`, and `plugins: []`; drops every other bootstrap form and any other `externalClusters`.
  - `func RenderChecklist(p *Payload) (string, error)`: the six steps of spec §7, `RESTORE.md`, with the bundle's own values: sealed time, engine version, key fingerprint, pairing and recovery window, operator images from the inventory, workload identity client ids (from the captured ServiceAccounts' annotations and the Cluster's `serviceAccountTemplate`), vault entry names for `key-vault` Secrets, Applications and revisions. It names `manifest.json` as holding digests of every value, to be treated like the secrets.
  - The `open` verb takes `--in`, `--key-file` (`-` is stdin, no flag carries a key), `--out` and `--target-time`. Before decrypting it prints the bundle's fingerprint and the given key's to stderr; a mismatch is exit 3, naming both.

- [ ] **Step 1: Write the failing tests**
  - `TestOpenToDirWritesTheTree`: seal a payload built from fixtures, open it into `t.TempDir()/out`, and assert every listed path exists with mode 0600 or 0700, and that each Secret YAML decodes to the original bytes, binary values included
  - `TestOpenReinsertsTheMasterKeyExactly`: a withheld value with a trailing newline comes back byte-identical in `secrets/.../*.yaml`
  - `TestOpenRefusesNonEmptyOut`: nothing written; `TestOpenWrongKeyWritesNothing`
  - `TestOpenRefusesObjectFingerprintMismatch`: a payload whose object was altered after fingerprinting
  - `TestRecoveryClusterHasNoArchiver`: `plugins` is empty, `bootstrap` has only `recovery.source == "origin"`, `externalClusters[0].plugin.parameters.serverName == captured serverName`, and the image is unchanged
  - `TestRecoveryClusterNeverArchivesIntoTheOldServerName`: across every file `open` writes, no `plugins` entry with `isWALArchiver` names the captured server name
  - `TestRecoveryClusterTargetTime`
  - `TestChecklistNamesThisBundlesValues`: the rendered text contains the fingerprint, backup id, server name, an operator image and the step that orders the new archive generation before any GitOps sync

- [ ] **Step 2: Run and see them fail.** `go test ./component/recoverybundle/ -run 'TestOpen|TestRecoveryCluster|TestChecklist' -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement** the files, using `gopkg.in/yaml.v3` (already a root dependency) for YAML.
- [ ] **Step 4: Run and see them pass.**
- [ ] **Step 5: Commit**

```bash
git add component/recoverybundle/open.go component/recoverybundle/recovery_cluster.go component/recoverybundle/checklist.go component/recoverybundle/checklist.md.tmpl component/recoverybundle/open_test.go component/recoverybundle/recovery_cluster_test.go subcommand_recovery_bundle.go
git commit -m "recovery bundle: open into apply-ready manifests and a restore checklist"
```

### Task 10: Restore: `check`

**Files:**
- Create: `component/recoverybundle/check.go`
- Modify: `subcommand_recovery_bundle.go` (the `check` verb)
- Test: `component/recoverybundle/check_test.go`

**Interfaces:**
- Consumes: `Manifest` (Task 2); `API`, `listAll` (Task 5).
- Produces:
  - `type CheckResult struct { Namespace, Secret, Key, Class, State string }`, with State one of `match`, `differs`, `missing`, `extra`
  - `type CheckReport struct { Pass bool; Results []CheckResult; Failures int }`
  - `func Check(ctx context.Context, api API, m Manifest, strict bool) (CheckReport, error)`: pass rules per spec §7, the `check` table
  - The `check` verb takes `--manifest` and `--strict`. It prints one JSON line `{"pass":bool,"failures":N,"results":[...]}` (names and states only) and exits 0 on a pass, 1 otherwise, or 4 when the API cannot be reached.

- [ ] **Step 1: Write the failing tests**
  - `TestCheckDefaultModeTolerance`, a table: `cluster-only` differs fails, `cluster-only` missing fails, `certificate` differs passes and is reported, `key-vault` differs passes and is reported, an extra key passes
  - `TestCheckStrictFailsOnAnyDifference`, `TestCheckStrictAllMatchPasses`
  - `TestCheckOutputHasNoValues`: the marshalled report contains no fixture value

- [ ] **Step 2: Run and see them fail.** `go test ./component/recoverybundle/ -run TestCheck -count=1`. Expected: FAIL.
- [ ] **Step 3: Implement `check.go` and the verb.**
- [ ] **Step 4: Run and see them pass.**
- [ ] **Step 5: Commit**

```bash
git add component/recoverybundle/check.go component/recoverybundle/check_test.go subcommand_recovery_bundle.go
git commit -m "recovery bundle: check a rebuilt cluster's secrets against a bundle"
```

### Task 11: The kustomize component and the overlays

**Files:**
- Create: `deploy/k8s/components/recovery-bundle/kustomization.yaml` (`kind: Component`), `rbac.yaml`, `cronjob.yaml`, `README.md`, `component_test.go` (package `recoverybundlecomponent`)
- Modify: `deploy/k8s/overlays/local/kustomization.yaml`, `deploy/k8s/overlays/cloud/kustomization.yaml`, `deploy/k8s/overlays/cloud-entry/kustomization.yaml` (add `../../components/recovery-bundle` right after the `cnpg-db` lines; local also patches `imagePullPolicy: IfNotPresent` as it does for `pipeline-deadline-priority`)

**Interfaces:**
- Consumes: the subcommand flags (Task 8).
- Produces the objects of spec §8 with the Global Constraints names:
  - ServiceAccount, `automountServiceAccountToken: false`
  - ClusterRole `memql-recovery-bundle-read`:
    - `get` and `list` on `secrets` and `serviceaccounts` (the ServiceAccounts for the checklist's client ids)
    - `get` and `list` on the namespaced kinds of Task 5, by group: `external-secrets.io` (secretstores, externalsecrets), `postgresql.cnpg.io` (clusters, databases, scheduledbackups, poolers, backups), `barmancloud.cnpg.io` (objectstores), `argoproj.io` (applications, appprojects, applicationsets), `cert-manager.io` (certificates, issuers), `networking.k8s.io` (ingresses)
    - `get` on `namespaces`
    - `get` on `configmaps` with resourceNames `[memql-domain]`
  - RoleBinding `memql-recovery-bundle-read` in the component's namespace, binding that ClusterRole
  - ClusterRole and ClusterRoleBinding `memql-recovery-bundle-inventory`: `list` on nodes, `apps` deployments, statefulsets and daemonsets, `batch` cronjobs, `cert-manager.io` clusterissuers and `external-secrets.io` clustersecretstores; `get` on the nonResourceURL `/version`
  - Role and RoleBinding `memql-recovery-bundle-status`: `create` on configmaps; `get` and `update` on configmaps with resourceNames `[memql-recovery-bundle-status]`
  - The CronJob, per spec §8: image `acrmemql.azurecr.io/memql-bff`; `command: ["/app/memql","recovery-bundle","seal"]`; `args: [--cluster=memql-db, --container=memql-recovery-bundles]`; env `POD_NAMESPACE` from `metadata.namespace` and `GOMEMLIMIT: 400MiB`; `envFrom` the `memql-domain` ConfigMap with `optional: true`; `concurrencyPolicy: Forbid`; `startingDeadlineSeconds: 600`; `successfulJobsHistoryLimit: 2`; `failedJobsHistoryLimit: 3`; job `activeDeadlineSeconds: 9000`, `backoffLimit: 0`, `ttlSecondsAfterFinished: 86400`; pod `automountServiceAccountToken: true` and `restartPolicy: Never`; the security context of `deploy/k8s/components/pipelines-capacity/deadline-priority.yaml` (65532, `RuntimeDefault`, read-only root filesystem, every capability dropped, no privilege escalation); requests `20m`/`64Mi`, limits `500m`/`512Mi` (ruling R18: during the proof the sealed file, the opened payload and its decoded form are live at once); no volumes; pod label `app.kubernetes.io/name: memql-recovery-bundle` only

- [ ] **Step 1: Write the failing render tests** in `component_test.go`, reusing the render approach of `deploy/k8s/components/pipelines-capacity/component_test.go`:
  - `TestRecoveryBundleRendersInEveryOverlay`: local, cloud and cloud-entry each render the CronJob once with the security context above
  - `TestRecoveryBundleGrantsAreExactlyTheDocumentedOnes`: every rule equals the list above; no verb outside `get`, `list`, `create` and `update`; no `*`; no Secret at cluster scope (the inventory role has no `secrets`); no `create` or `update` on anything but configmaps
  - `TestRecoveryBundleScheduleIsFiveFieldUTC`
  - `TestRecoveryBundleImageFollowsTheBffImage`: the rendered CronJob image equals the overlay's rendered bff image
  - `TestTenantTemplateDoesNotComposeRecoveryBundle`: rendering `deploy/k8s/components/tenant/template` gives no `memql-recovery-bundle` object

- [ ] **Step 2: Run and see them fail.** `go test ./deploy/k8s/components/recovery-bundle/ -count=1`. Expected: FAIL.
- [ ] **Step 3: Write the manifests** and the README, which lists every grant and why, says how an installation adds a namespace (one RoleBinding, plus `--namespaces`), and states the one-installation-per-cluster limit. Then add the overlay lines.
- [ ] **Step 4: Run them and see them pass**, then run the existing overlay gates: `go test ./deploy/k8s/... -count=1`. Expected: PASS.
- [ ] **Step 5: Commit**

```bash
git add deploy/k8s/components/recovery-bundle/kustomization.yaml deploy/k8s/components/recovery-bundle/rbac.yaml deploy/k8s/components/recovery-bundle/cronjob.yaml deploy/k8s/components/recovery-bundle/README.md deploy/k8s/components/recovery-bundle/component_test.go deploy/k8s/overlays/local/kustomization.yaml deploy/k8s/overlays/cloud/kustomization.yaml deploy/k8s/overlays/cloud-entry/kustomization.yaml
git commit -m "recovery bundle: nightly CronJob component, composed by local, cloud and cloud-entry"
```

### Task 12: The Azure half, as a capability script

**Files:**
- Create: `scripts/deploy/recovery-bundle-azure.sh` (executable), `scripts/deploy/recovery_bundle_azure_test.go`
- Modify: `scripts/deploy/azure-provision.sh` (call the new script from `main` after the federated credentials are written, when `backupStorageAccount` is given)

**Interfaces:**
- Produces: `cap_init "deploy.recoveryBundleAzure"`. Required params: `subscriptionId`, `storageAccount`, `storageResourceGroup`, `identityResourceGroup`, `oidcIssuer`. Optional params, with their defaults: `container` (`memql-recovery-bundles`), `identityName` (`id-memql-recovery-bundle`), `namespace` (`memql`), `serviceAccount` (`memql-recovery-bundle`), `readerPrincipalId` (empty, meaning skip), `dryRun`. The result is `{"clientId":..., "principalId":..., "container":..., "scope":...}`. It is idempotent: each step reads before it writes, as `ensure_identity`, `ensure_federated_credential` and `ensure_role_assignment` do in `azure-provision.sh`. The role assignment is `Storage Blob Data Contributor` with scope `<account id>/blobServices/default/containers/<container>`; the reader's is `Storage Blob Data Reader` at the same scope.

- [ ] **Step 1: Write the failing tests** with the fake `az` harness of `scripts/deploy/configure_azure_email_test.go`:
  - `TestRecoveryBundleAzureCreatesEachThingOnce`: a first run records container create, identity create, federated credential create (subject `system:serviceaccount:memql:memql-recovery-bundle`, the given issuer, audience `api://AzureADTokenExchange`) and a role assignment at the container scope; a second run creates nothing
  - `TestRecoveryBundleAzureNeverTouchesOtherContainers`: no recorded call names `memql-db-backups` or the account scope without the container
  - `TestRecoveryBundleAzureReaderIsOptional`
  - `TestRecoveryBundleAzureDryRunWritesNothing`
  - `TestRecoveryBundleAzurePrintsSpec`: `--print-spec` lists the params
- [ ] **Step 2: Run and see them fail.** `go test ./scripts/deploy/ -run TestRecoveryBundleAzure -count=1`. Expected: FAIL.
- [ ] **Step 3: Write the script** under `docs/internal/design/capability-script-contract.md`: functions, `main` at the bottom, `cap_bool` for booleans. Add the call in `azure-provision.sh`.
- [ ] **Step 4: Run them and the contract gates:** `go test ./scripts/deploy/ ./scripts/lib/ -count=1`. Expected: PASS.
- [ ] **Step 5: Commit**

```bash
git add scripts/deploy/recovery-bundle-azure.sh scripts/deploy/recovery_bundle_azure_test.go scripts/deploy/azure-provision.sh
git commit -m "recovery bundle: Azure container, identity, grant and federation as a capability"
```

### Task 13: Local end to end, and the restore drill script

**Files:**
- Create: `scripts/k3d/recovery-bundle-drill.sh` (executable, capability contract), `scripts/k3d/recovery_bundle_drill_test.go`
- Modify: `Makefile` (a one-line `recovery-bundle-drill` target that calls the script, with `DIR=` passed through)

**Interfaces:**
- Produces: `cap_init "k3d.recoveryBundleDrill"`, with params `dir` (required: an `open` output directory), `image` (default `memql-bff:local`), `cluster` (default `memql-recovery-drill`) and `keep` (default false). The steps:
  1. Refuse when a cluster with that name already exists (exit 3).
  2. `k3d cluster create <cluster> --servers 1 --agents 0 --no-lb --k3s-arg "--disable=traefik@server:0"`.
  3. Install only the CustomResourceDefinitions rendered from `deploy/cnpg/install`, `deploy/external-secrets/crds`, `deploy/cert-manager/install` and the ArgoCD install that `deploy/argocd/bootstrap` references (render with `kubectl kustomize`, keep `kind: CustomResourceDefinition`); no operator runs.
  4. Create the namespaces the manifest names, then `kubectl apply --server-side -R -f` on `secrets/`, `objects/` and `database/` (recursive: the tree is nested by Task 2's `FileName` rule), every class.
  5. `k3d image import <image>`; create ConfigMap `recovery-drill-manifest` from `manifest.json`, a ServiceAccount with get and list on secrets in those namespaces, and a Job running `/app/memql recovery-bundle check --manifest=/manifest/manifest.json --strict`.
  6. Wait for the Job, then read only its last stdout line (the check JSON).
  7. Delete the cluster unless `keep`, and report `{"pass":...,"failures":...,"cluster":...,"kept":...}`.

  It never prints a file from `dir`.

- [ ] **Step 1: Write the failing tests** with fake `k3d` and `kubectl` on PATH (the harness pattern of `scripts/k3d/*_test.go`):
  - `TestDrillRefusesAnExistingCluster`
  - `TestDrillAppliesOnlyCRDsThenTheRestoreTree`: CRDs first, no operator Deployment applied, then the three directories
  - `TestDrillDeletesTheClusterUnlessKept`
  - `TestDrillNeverCatsTheRestoreFiles`: no recorded command reads a file under `dir` except through `kubectl apply` or `create configmap`
- [ ] **Step 2: Run and see them fail.** `go test ./scripts/k3d/ -run TestDrill -count=1`. Expected: FAIL.
- [ ] **Step 3: Write the script and the Makefile target.**
- [ ] **Step 4: Run them and see them pass.**
- [ ] **Step 5: The local run.** These steps use only the local cluster's own master key (`make secrets` made it) and change nothing outside k3d:
  1. `make up` (or reuse a running stack), then `make dev`.
  2. `kubectl -n memql create job --from=cronjob/memql-recovery-bundle rb-local-1`, then wait for it.
  3. Expected: the job's stdout envelope shows `"ok":true`. The blob appears in `devstoreaccount1/memql-recovery-bundles`, and `kubectl -n memql get configmap memql-recovery-bundle-status` shows `lastSuccessAt`.
  4. Copy the blob out of the emulator to the scratchpad. Write the local master key to a 0600 file in the scratchpad, using a pipe that never prints it. Run `open` from the `memql-bff:local` image into a scratchpad directory. Then run `make recovery-bundle-drill DIR=<that dir>`.
  5. Expected: `"pass":true`.
  6. Flip one ciphertext byte in a copy and run `open` on it. Expected: exit 3.
  7. Delete the scratchpad key and the opened directory.
- [ ] **Step 6: Commit**

```bash
git add scripts/k3d/recovery-bundle-drill.sh scripts/k3d/recovery_bundle_drill_test.go Makefile
git commit -m "recovery bundle: local restore drill (CRD-only throwaway cluster, check --strict)"
```

### Task 14: Engine docs, gates and the branch verification

**Files:**
- Create: `docs/public/operate/recovery-bundle.md` (front matter: `audience: public`, `status: stable`, `area: operate`, `sinceVersion:` the next patch after `VERSION`, `owner: znas`, plus a `description`)
- Modify:
  - `docs/internal/ops/dr-runbook.md`: a new section "4. Rebuilding from a recovery bundle"; a row in the recovery objectives table; checklist items for the first production bundle opened and drilled
  - `GLOSSARY.md`: an entry "Recovery bundle"
  - `deploy/k8s/components/cnpg-db/README.md`: a line in "Related"
  - `subcommand_backup.go`: one sentence in `printBackupUsage` saying credentials and configuration are the recovery bundle's job
  - `docs/superpowers/specs/2026-11-25-recovery-bundle-design.md`: the status line, once built

**Interfaces:** none. The public doc covers what the bundle is and is not (data stays with the CNPG backups); composing the component and adding a namespace; the Azure capability; the off-site copy; reading the status; restoring with `docker run ... open`, the checklist and `check`; rotation (keep a retired key 90 days, commit the new expected fingerprint); limitations. It contains no installation's names.

- [ ] **Step 1: Write the docs.**
- [ ] **Step 2: Run the docs and positioning gates.** They live in the root package (`database_positioning_test.go`, `product_neutrality_test.go`, `docs_public_boundary_test.go`): `go test . -run 'TestNoDatabaseProductClaims|TestEngineIsProductNeutral|TestClientsDirectoryIsAllowlisted|Boundary|FrontMatter' -count=1`. Expected: PASS.
- [ ] **Step 3: Verify the branch as main's pipeline will.** Run each; all must pass:
  - `make test`
  - `MEMQL_REQUIRE_DB=1 MEMQL_DATABASE_DSN='postgres://memql:memql_dev@127.0.0.1:55432/memql?sslmode=disable' go test -count=1 ./component/backup/...` (the test database container `memql-testdb`; this package's fingerprint function is reused)
  - `scripts/ci/module-integrity.sh`
  - `go vet . ./component/recoverybundle/ ./deploy/k8s/components/recovery-bundle/`
  - the four tagged builds of Task 8
  - `gitleaks git --log-opts="origin/main..HEAD"`
- [ ] **Step 4: Commit**

```bash
git add docs/public/operate/recovery-bundle.md docs/internal/ops/dr-runbook.md GLOSSARY.md deploy/k8s/components/cnpg-db/README.md subcommand_backup.go docs/superpowers/specs/2026-11-25-recovery-bundle-design.md
git commit -m "docs: recovery bundle operator guide and DR runbook"
```

- [ ] **Step 5: Ask the owner before pushing.** Pull `main`, merge with `--no-ff`, run `make test` again, and push only on his word. Watch the `MemQL / memql / push` run. The release that carries this is his to cut in MemQL OS, and not during another release.

### Task 15: Production wiring in memql-znas (repository `~/projects/memql-znas`)

**Files:**
- Create: `deploy/k8s/instance/recovery-bundle.yaml`, containing:
  - RoleBinding `memql-recovery-bundle-read` in `argocd`, bound to ClusterRole `memql-recovery-bundle-read` for `memql/memql-recovery-bundle`
  - ExternalSecret `memql-recovery-offsite` (store `keyvault`, `creationPolicy: Owner`), mapping keys `endpoint`, `region`, `bucket`, `prefix`, `accessKeyId` and `secretAccessKey` from vault entries `memql-recovery-offsite-endpoint`, `-region`, `-bucket`, `-prefix`, `-access-key-id` and `-secret-access-key`
- Modify:
  - `deploy/k8s/instance/kustomization.yaml`: add the resource, and patch the CronJob with `nodeSelector: {agentpool: mesh}`, the pod label `azure.workload.identity/use: "true"` and args `--namespaces=memql,argocd` and `--offsite-secret=memql-recovery-offsite`. Patch the ServiceAccount with annotation `azure.workload.identity/client-id: <clientId from Task 16 step 1>`. Arrange the CronJob's image under the same `images:` entry as the bff.
  - `deploy/k8s/instance/database-health/monitor.py`, `deploy/k8s/instance/database-health/resources.yaml` (get on configmaps `memql-recovery-bundle-status` by name) and `scripts/dev/database_test.py`
  - `docs/instance.md` and `docs/database-reliability.md`

**Interfaces:**
- `def read_recovery_bundle(client, now)` in monitor.py returns `{"issues": [...], "unknown": [...], "status": {...counts and times, no values}}` per spec §9: `recovery-bundle-missing-or-older-than-26h`, `recovery-bundle-key-not-the-expected-one`, `recovery-bundle-offsite-older-than-8d` and `recovery-bundle-status-unavailable` (under `unknown`).
- `collect` sets `result["recoveryBundle"]` outside the database `issues`, the way it sets `result["rolls"]`, so the exit code and both gates ignore it, while the notices ping on it as they do for a stalled replica.

- [ ] **Step 1: Write the failing tests** in `scripts/dev/database_test.py`:
  - `test_recovery_bundle_fresh_is_clear`
  - `test_recovery_bundle_older_than_26h_is_reported_and_pings`
  - `test_recovery_bundle_key_mismatch_is_reported`
  - `test_recovery_bundle_offsite_older_than_8_days`
  - `test_recovery_bundle_absent_is_unknown_not_healthy`
  - `test_recovery_bundle_never_changes_the_exit_code`
  - `test_recovery_bundle_read_failure_does_not_hide_database_issues`
- [ ] **Step 2: Run and see them fail.** `python3 -m unittest scripts/dev/database_test.py -v`. Expected: FAIL.
- [ ] **Step 3: Implement**, and add the render pieces.
- [ ] **Step 4: Run the tests, the render and the repository's own checks.** `python3 -m unittest scripts/dev/database_test.py`, then `kubectl kustomize deploy/k8s/instance > /dev/null` with the engine ref at a commit that has the component, then `scripts/dev/database-budget.py` (the CronJob holds no database connection). Expected: PASS.
- [ ] **Step 5: Commit in memql-znas** (stage by path). Do not push: the push waits for the release pin (Task 16).

### Task 16: Production activation and the restore test (each write on the owner's word)

**Files:** memql-znas `docs/instance.md` (record what ran and when); the project memory `production-recovery-map.md`.

- [ ] **Step 1: Azure (owner's word).** Show him the exact command. `scripts/deploy/recovery-bundle-azure.sh` with:
  - `--storageAccount=stmemqlznasbackup --storageResourceGroup=rg-memql-backup --identityResourceGroup=rg-memql`
  - the cluster's OIDC issuer from `az aks show -g rg-memql -n aks-memql --query oidcIssuerProfile.issuerUrl`
  - `--readerPrincipalId=<his object id>`

  Run `--dryRun=true` first, then the real run. Record the client id in Task 15's ServiceAccount patch.
- [ ] **Step 2: The second provider (owner).** He creates the bucket with a 90-day lifecycle and an add-only key, and puts the six vault entries of Task 15 into `kv-memql-znas` himself.
- [ ] **Step 3: Release and sync.** He cuts the release carrying Tasks 1 to 14. Then follow memql-znas `docs/instance.md`, "Releasing and deploying by hand": pin it, add Task 15, push, and sync on his word.
- [ ] **Step 4: Prove the wiring the same day.** `kubectl create job --from=cronjob/memql-recovery-bundle rb-first` (production write: on his word). Read the envelope, the status ConfigMap and `database-health`'s next report. Expected: `"ok":true`, `issues` containing only `expected-key-fingerprint-unset`, and the blob in `memql-recovery-bundles`.
- [ ] **Step 5: The restore test (decision 10).**
  1. Download that bundle with his account.
  2. `open` it, with the master key supplied by his own command or by his word for this session to read `memql-master-key` from Key Vault into a 0600 scratchpad file through a pipe that never prints it.
  3. `make recovery-bundle-drill DIR=<opened dir>`. Expected: `"pass":true`.
  4. Delete the opened directory, the key file and the drill cluster.
- [ ] **Step 6: Commit the expected fingerprint.** `--expect-key-fingerprint=<the fingerprint open printed>` in memql-znas, pushed and synced on his word. The next night's status has no issues.
- [ ] **Step 7: Records.** memql-znas `docs/instance.md`: what ran, the client id and the first bundle's name. The memory file `production-recovery-map.md`: the nightly bundle, where it lives, how to open it. The executed plan: delete `docs/superpowers/plans/2026-11-25-recovery-bundle.md` in the last engine commit, as `docs/CLAUDE.md` asks.
