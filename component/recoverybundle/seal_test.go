package recoverybundle

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// The night (RunSeal) against the collect fixture: the fake API server holds an
// installation in two namespaces, its database Cluster, ScheduledBackup and
// Backups, and the master key; memStore stands in for the blob container. Every
// value is synthetic (collect_test.go).

var (
	// sealStart is ten minutes after the collect fixture's lastScheduleTime,
	// as the component's CronJob runs.
	sealStart = time.Date(2026, 11, 25, 3, 10, 0, 0, time.UTC)
	// The collect fixture's night: the Backup its ScheduledBackup made at
	// 2026-11-25T03:00:00Z.
	fxNightBackup   = "memql-db-nightly-20261125030000"
	fxNightBackupID = "20261125T030006"

	// The off-site settings' credentials, never in any output.
	fxOffsiteKeyID  = "FXOFFSITEKEYID4b2e"
	fxOffsiteSecret = "fx-offsite-secret-access-key-91c7"
)

func fxFingerprint(t *testing.T, keyHex string) string {
	t.Helper()
	fp, err := KeyFingerprintOf(keyHex)
	if err != nil {
		t.Fatal("a fixture key is not a master key")
	}
	return fp
}

// memStore is an in-memory Store: Put never overwrites (ErrExists), Get returns
// a copy (changed by alter, when set), List reports creation times from now,
// Delete of a missing blob is not a failure, and every Delete fails with
// deleteErr when it is set.
type memStore struct {
	mu        sync.Mutex
	now       func() time.Time
	blobs     map[string]memBlob
	ensured   int
	puts      []string
	deletes   []string
	alter     func([]byte) []byte
	deleteErr error
	// putErr, when set, is every Put's answer; putLands stores the file first,
	// as a service that committed it before the answer was lost.
	putErr   error
	putLands bool
}

type memBlob struct {
	data    []byte
	meta    map[string]string
	created time.Time
}

var _ Store = (*memStore)(nil)

func newMemStore(now func() time.Time) *memStore {
	return &memStore{now: now, blobs: map[string]memBlob{}}
}

func (s *memStore) EnsureContainer(context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.ensured++
	return nil
}

func (s *memStore) Put(_ context.Context, name string, data []byte, meta map[string]string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.puts = append(s.puts, name)
	if _, ok := s.blobs[name]; ok {
		return fmt.Errorf("%w: %s", ErrExists, name)
	}
	if s.putErr != nil && !s.putLands {
		return s.putErr
	}
	s.blobs[name] = memBlob{data: bytes.Clone(data), meta: maps.Clone(meta), created: s.now()}
	return s.putErr
}

func (s *memStore) Get(_ context.Context, name string) ([]byte, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.blobs[name]
	if !ok {
		return nil, errors.New("blob storage: reading " + name + ": 404 Not Found")
	}
	out := bytes.Clone(b.data)
	if s.alter != nil {
		out = s.alter(out)
	}
	return out, nil
}

func (s *memStore) List(context.Context) ([]BlobInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []BlobInfo{}
	for name, b := range s.blobs {
		out = append(out, BlobInfo{Name: name, Created: b.created, Metadata: maps.Clone(b.meta), Size: int64(len(b.data))})
	}
	return out, nil
}

func (s *memStore) Delete(_ context.Context, name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deletes = append(s.deletes, name)
	if s.deleteErr != nil {
		return s.deleteErr
	}
	delete(s.blobs, name)
	return nil
}

func (s *memStore) seed(name string, data []byte, meta map[string]string, created time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.blobs[name] = memBlob{data: data, meta: meta, created: created}
}

func (s *memStore) blob(name string) (memBlob, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.blobs[name]
	return b, ok
}

func (s *memStore) names() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Sorted(maps.Keys(s.blobs))
}

// sealRun is one night against the fixture.
type sealRun struct {
	f     *fakeAPI
	store *memStore
	clock *fakeClock
	logs  *bytes.Buffer
	http  *http.Client

	// What RunSeal opened the store for.
	dest Destination
	mode CredentialMode
}

// nightBackup is the fixture's Backup for 2026-11-25 in phase, as CNPG leaves
// it (labelled with its ScheduledBackup, owned by nothing).
func nightBackup(phase string) map[string]any {
	meta := fxMeta(fxAppNS, fxNightBackup, map[string]any{
		"labels": map[string]any{"cnpg.io/scheduled-backup": "memql-db-nightly"},
	})
	meta["creationTimestamp"] = "2026-11-25T03:00:01Z"
	status := map[string]any{"phase": phase, "backupId": fxNightBackupID, "startedAt": "2026-11-25T03:00:06Z"}
	if phase == "completed" || phase == "failed" {
		status["stoppedAt"] = "2026-11-25T03:07:41Z"
	}
	return map[string]any{
		"apiVersion": "postgresql.cnpg.io/v1", "kind": "Backup", "metadata": meta,
		"spec":   map[string]any{"cluster": map[string]any{"name": "memql-db"}, "method": "plugin"},
		"status": status,
	}
}

func newSealRun(t *testing.T) *sealRun {
	t.Helper()
	f := newCollectFixture(t)
	// The ObjectStore the job writes beside: the collect fixture's, with the
	// credential mode the job follows.
	f.put(groupBarman, "objectstores", map[string]any{
		"apiVersion": "barmancloud.cnpg.io/v1", "kind": "ObjectStore",
		"metadata": fxMeta(fxAppNS, "db-backups", nil),
		"spec": map[string]any{"retentionPolicy": "30d", "configuration": map[string]any{
			"destinationPath":  "https://backupaccount.blob.core.windows.net/db-backups/",
			"azureCredentials": map[string]any{"inheritFromAzureAD": true},
		}},
		"status": map[string]any{"serverRecoveryWindow": map[string]any{
			"memql-db-gen2": map[string]any{"firstRecoverabilityPoint": "2026-10-26T03:00:06Z"},
		}},
	})
	clock := &fakeClock{now: sealStart}
	return &sealRun{f: f, store: newMemStore(clock.Now), clock: clock, logs: &bytes.Buffer{}}
}

func (r *sealRun) deps() SealDeps {
	return SealDeps{
		API: r.f.api(),
		NewStore: func(_ context.Context, dest Destination, mode CredentialMode) (Store, error) {
			r.dest, r.mode = dest, mode
			return r.store, nil
		},
		HTTP:   r.http,
		Sleep:  r.clock.Sleep,
		Logger: slog.New(slog.NewTextHandler(r.logs, nil)),
	}
}

func sealOptions(t *testing.T) SealOptions {
	t.Helper()
	return SealOptions{
		Namespace:            fxAppNS,
		Namespaces:           []string{fxAppNS, fxGitOpsNS},
		Cluster:              "memql-db",
		Container:            "memql-recovery-bundles",
		MasterKey:            SecretKeyRef{Namespace: fxAppNS, Secret: "memql-secrets", Key: "MEMQL_MASTER_KEY"},
		ExpectKeyFingerprint: fxFingerprint(t, fxMasterKey),
		Wait:                 2 * time.Hour,
		Poll:                 30 * time.Second,
		EngineVersion:        "0.31.99-test",
	}
}

func (r *sealRun) run(opts SealOptions) (Envelope, int) {
	opts.Now = r.clock.Now
	return RunSeal(context.Background(), r.deps(), opts)
}

func (r *sealRun) status(t *testing.T) Status {
	t.Helper()
	s, found, err := ReadStatus(context.Background(), r.f.api(), fxAppNS)
	if err != nil || !found {
		t.Fatalf("the status record: found %v, err %v", found, err)
	}
	return s
}

func (r *sealRun) statusData(t *testing.T) []byte {
	t.Helper()
	b, err := json.Marshal(dataOf(t, r.f.stored("", "configmaps", fxAppNS, StatusConfigMap)))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func envelopeJSON(t *testing.T, e Envelope) []byte {
	t.Helper()
	b, err := json.Marshal(e)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// requireNoValueIn fails when out carries the master key in any spelling the
// scanner knows, or a fixture Secret value raw or in base64. It never prints
// what it found.
func requireNoValueIn(t *testing.T, what string, out []byte) {
	t.Helper()
	sc, err := newKeyScanner(fxMasterKey)
	if err != nil {
		t.Fatal("the fixture key is not a master key")
	}
	if sc.contains(out) {
		t.Errorf("%s carries the master key", what)
	}
	values := append(fxValues(), []byte(fxOffsiteKeyID), []byte(fxOffsiteSecret))
	for i, v := range values {
		for _, form := range [][]byte{v, []byte(base64.StdEncoding.EncodeToString(v))} {
			if len(form) > 0 && bytes.Contains(out, form) {
				t.Errorf("%s carries fixture value %d", what, i)
			}
		}
	}
}

// requireNoOutputValue checks the envelope, the log and the status record.
func (r *sealRun) requireNoOutputValue(t *testing.T, e Envelope) {
	t.Helper()
	requireNoValueIn(t, "the envelope", envelopeJSON(t, e))
	requireNoValueIn(t, "the log", r.logs.Bytes())
	if r.f.stored("", "configmaps", fxAppNS, StatusConfigMap) != nil {
		requireNoValueIn(t, "the status record", r.statusData(t))
	}
}

func hasIssue(issues []string, want string) bool {
	return slices.ContainsFunc(issues, func(s string) bool { return strings.Contains(s, want) })
}

// flagOf is the flag a *FlagError names, or "" for any other error.
func flagOf(err error) string {
	var fe *FlagError
	if errors.As(err, &fe) {
		return fe.Flag
	}
	return ""
}

func TestRunSealHappyPath(t *testing.T) {
	r := newSealRun(t)
	fp := fxFingerprint(t, fxMasterKey)
	e, code := r.run(sealOptions(t))
	if code != 0 || !e.OK || e.Outcome != OutcomeSealed || e.Error != "" {
		t.Fatalf("exit %d, ok %v, outcome %q, error %q; want a sealed night", code, e.OK, e.Outcome, e.Error)
	}

	name := BlobName(sealStart, fxNightBackupID, 1)
	b, ok := r.store.blob(name)
	if !ok {
		t.Fatalf("no blob %s; the container holds %q", name, r.store.names())
	}
	if want := map[string]string{
		MetadataKeyFingerprint: fp, MetadataBackupID: fxNightBackupID, MetadataCreatedAt: "2026-11-25T03:10:00Z",
	}; !maps.Equal(b.meta, want) {
		t.Fatalf("blob metadata = %v, want %v", b.meta, want)
	}
	sum := sha256.Sum256(b.data)
	if want := (BundleRef{Name: name, Bytes: int64(len(b.data)), SHA256: hex.EncodeToString(sum[:]), KeyFingerprint: fp}); e.Bundle == nil || *e.Bundle != want {
		t.Fatalf("envelope bundle = %+v, want %+v", e.Bundle, want)
	}
	if want := (Counts{Secrets: 5, LeftOut: 2, Withheld: 1, Objects: 18}); e.Counts != want {
		t.Fatalf("counts = %+v, want %+v", e.Counts, want)
	}
	if e.Pairing == nil || e.Pairing.Backup != fxNightBackup || e.Pairing.BackupID != fxNightBackupID || e.Pairing.Phase != "completed" {
		t.Fatalf("pairing = %+v", e.Pairing)
	}
	if len(e.Issues) != 0 {
		t.Fatalf("issues = %q, want none on a night with the expected key", e.Issues)
	}
	if e.Offsite != (OffsiteResult{State: OffsiteOff}) {
		t.Fatalf("off-site = %+v, want off (none configured)", e.Offsite)
	}
	if want := (DestinationRef{Account: "backupaccount", ServiceURL: "https://backupaccount.blob.core.windows.net/", Container: "memql-recovery-bundles"}); e.Destination == nil || *e.Destination != want {
		t.Fatalf("destination = %+v, want %+v", e.Destination, want)
	}
	if !r.mode.WorkloadIdentity || r.dest.Account != "backupaccount" || r.store.ensured != 1 {
		t.Fatalf("the store was opened for %+v with %+v and ensured %d times", r.dest, r.mode, r.store.ensured)
	}

	// The blob is a bundle the master key opens into what the cluster holds.
	h, plain, err := Open(b.data, fxMasterKey)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	p, err := DecodePayload(plain)
	if err != nil {
		t.Fatalf("DecodePayload: %v", err)
	}
	if h.KeyFingerprint != fp || len(p.Secrets) != 5 || len(p.Objects) != 18 || p.Backup.BackupID != fxNightBackupID ||
		!p.CreatedAt.Equal(sealStart) || p.EngineVersion != "0.31.99-test" {
		t.Fatalf("opened: fingerprint %q, %d Secrets, %d objects, backup %q, created %v, engine %q",
			h.KeyFingerprint, len(p.Secrets), len(p.Objects), p.Backup.BackupID, p.CreatedAt, p.EngineVersion)
	}

	// One read of the record, merged and written with that read's version.
	if gets := r.f.requestsFor(statusObject); gets != 1 {
		t.Fatalf("the night read its record %d times, want once", gets)
	}
	s := r.status(t)
	requireSameStatus(t, s, Status{
		LastAttemptAt: &sealStart, LastSuccessAt: &sealStart,
		LastBundle: name, LastBundleSha256: e.Bundle.SHA256, LastBundleBytes: e.Bundle.Bytes,
		KeyFingerprint: fp, ExpectedKeyFingerprint: fp, PairedBackup: fxNightBackup,
		SecretsIncluded: 5, SecretsLeftOut: 2,
	})

	r.requireNoOutputValue(t, e)
	// The status record holds no Secret name; the log names the ones left out,
	// with their reasons.
	data := r.statusData(t)
	for _, name := range []string{"memql-secrets", "memql-calls-media", "custom-domain-tls", "default-token-x7k2p", "memql-db-ca", "argocd-secret", "repo-instance"} {
		if bytes.Contains(data, []byte(name)) {
			t.Errorf("the status record names Secret %s", name)
		}
	}
	logs := r.logs.String()
	for _, want := range []string{"default-token-x7k2p", "minted-by-the-cluster", "memql-db-ca", "recreated-by-its-owner:Cluster/memql-db", name, e.Bundle.SHA256, fp} {
		if !strings.Contains(logs, want) {
			t.Errorf("the log does not say %q", want)
		}
	}
}

// The design record's section 4: Secrets are read only after the
// wait, so they spend the seal's seconds in memory, not the backup's minutes.
func TestRunSealReadsNoSecretBeforeTheBackupIsDone(t *testing.T) {
	r := newSealRun(t)
	r.f.put(groupCNPG, "backups", nightBackup("running"))
	done := -1
	r.clock.onSleep = func(n int) {
		if n == 2 {
			r.f.put(groupCNPG, "backups", nightBackup("completed"))
			done = len(r.f.requested())
		}
	}
	e, code := r.run(sealOptions(t))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, e.Error)
	}
	if done < 0 || len(r.clock.sleeps) != 2 {
		t.Fatalf("the wait slept %d times; the test needs it to poll the running backup twice", len(r.clock.sleeps))
	}
	requests := r.f.requested()
	for _, req := range requests[:done] {
		if strings.Contains(req, "/secrets") {
			t.Fatalf("a Secret was read while the night's backup was still running: %s", req)
		}
	}
	if !slices.ContainsFunc(requests[done:], func(req string) bool { return strings.Contains(req, "/secrets") }) {
		t.Fatal("no Secret was read after the backup completed; the test proves nothing")
	}
}

func TestRunSealEmbeddedKeyRefusesAndWritesNothing(t *testing.T) {
	r := newSealRun(t)
	r.f.put("", "secrets", fxSecret(fxAppNS, "memql-calls-media", "Opaque", map[string][]byte{
		"key": fxMediaValue, "empty": {},
	}, map[string]any{"annotations": map[string]any{"memql.example.test/note": "rotated to " + fxMasterKey}}))
	e, code := r.run(sealOptions(t))
	const place = "memql/memql-calls-media/annotation:memql.example.test/note"
	if code != 3 || e.OK || e.Outcome != OutcomeRefused || !strings.Contains(e.Error, place) {
		t.Fatalf("exit %d, ok %v, outcome %q; want exit 3, refused, naming the place", code, e.OK, e.Outcome)
	}
	if len(r.store.puts) != 0 || len(r.store.names()) != 0 {
		t.Fatalf("a refused night wrote %d blobs", len(r.store.names()))
	}
	s := r.status(t)
	if s.LastSuccessAt != nil || !hasIssue(s.Issues, place) || s.LastAttemptAt == nil {
		t.Fatalf("status: last success %v, last attempt %v, issue naming the place %v", s.LastSuccessAt, s.LastAttemptAt, hasIssue(s.Issues, place))
	}
	r.requireNoOutputValue(t, e)
}

// The final guard: the key in a field WithholdMasterKey never sees (an inventory
// image, a left-out Secret's name) stops the night too, naming the section.
func TestRunSealFinalGuardStopsAKeyOutsideTheScannedFields(t *testing.T) {
	for _, tc := range []struct {
		name, place string
		plant       func(f *fakeAPI)
	}{
		{"inventory image", "inventory workload kube-system/leaky", func(f *fakeAPI) {
			f.put("apps", "deployments", map[string]any{
				"metadata": fxMeta("kube-system", "leaky", nil),
				"spec": map[string]any{"replicas": 1, "template": map[string]any{"spec": map[string]any{
					"containers": []any{map[string]any{"name": "c", "image": "registry.example.test/x:" + fxMasterKey}}}}},
			})
		}},
		{"left-out name", "left-out secret memql/" + redacted, func(f *fakeAPI) {
			f.put("", "secrets", fxSecret(fxAppNS, "token-"+fxMasterKey, "kubernetes.io/service-account-token",
				map[string][]byte{"token": []byte(fxMintedToken)}, nil))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSealRun(t)
			tc.plant(r.f)
			e, code := r.run(sealOptions(t))
			if code != 3 || e.Outcome != OutcomeRefused || !strings.Contains(e.Error, tc.place) {
				t.Fatalf("exit %d, outcome %q, error naming %q: %v", code, e.Outcome, tc.place, strings.Contains(e.Error, tc.place))
			}
			if len(r.store.puts) != 0 {
				t.Fatal("the night wrote a bundle")
			}
			if s := r.status(t); !hasIssue(s.Issues, tc.place) {
				t.Fatal("the status record does not name the section")
			}
			r.requireNoOutputValue(t, e)
		})
	}
}

func TestRunSealPrerequisiteMissing(t *testing.T) {
	for _, tc := range []struct {
		name, says string
		change     func(r *sealRun, o *SealOptions)
		readsNoKey bool
	}{
		{"no master key Secret", "no-such-secret", func(_ *sealRun, o *SealOptions) {
			o.MasterKey = SecretKeyRef{Namespace: fxAppNS, Secret: "no-such-secret", Key: "MEMQL_MASTER_KEY"}
		}, false},
		{"no database Cluster", "no-such-db", func(_ *sealRun, o *SealOptions) { o.Cluster = "no-such-db" }, true},
		{"a captured namespace that does not exist", "namespace gone", func(_ *sealRun, o *SealOptions) {
			o.Namespaces = []string{fxAppNS, "gone"}
		}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSealRun(t)
			opts := sealOptions(t)
			tc.change(r, &opts)
			e, code := r.run(opts)
			if code != 4 || e.OK || e.Outcome != OutcomeFailed || !strings.Contains(e.Error, tc.says) {
				t.Fatalf("exit %d, ok %v, outcome %q, error %q; want exit 4 naming %q", code, e.OK, e.Outcome, e.Error, tc.says)
			}
			if len(r.store.puts) != 0 {
				t.Fatal("the night wrote a bundle")
			}
			s := r.status(t)
			if s.LastSuccessAt != nil || !hasIssue(s.Issues, tc.says) {
				t.Fatalf("status: last success %v, issues %q", s.LastSuccessAt, s.Issues)
			}
			if tc.readsNoKey && slices.ContainsFunc(r.f.requested(), func(req string) bool { return strings.Contains(req, "/secrets") }) {
				t.Fatal("a night that stopped before the backup was found read a Secret")
			}
		})
	}
}

func TestRunSealReadBackMismatchFails(t *testing.T) {
	r := newSealRun(t)
	otherFP := fxFingerprint(t, keyHexFrom(0x44))
	old := BlobName(sealStart.Add(-40*24*time.Hour), "20261016T030006", 1)
	r.store.seed(old, []byte("an old bundle"), map[string]string{MetadataKeyFingerprint: otherFP}, sealStart.Add(-40*24*time.Hour))
	r.store.alter = func(b []byte) []byte {
		b[len(b)-1] ^= 0x01
		return b
	}
	prior := fullStatus()
	if err := WriteStatus(context.Background(), r.f.api(), fxAppNS, prior); err != nil {
		t.Fatalf("WriteStatus: %v", err)
	}
	e, code := r.run(sealOptions(t))
	if code != 5 || e.OK || e.Outcome != OutcomeFailed || !strings.Contains(e.Error, "differs") {
		t.Fatalf("exit %d, ok %v, outcome %q, error %q; want exit 5, the read-back differs", code, e.OK, e.Outcome, e.Error)
	}
	// The unproven bundle is deleted, so it cannot take one of retention's
	// seven places; retention itself did not run, so the old bundle stays.
	unproven := BlobName(sealStart, fxNightBackupID, 1)
	if _, ok := r.store.blob(unproven); ok || !slices.Equal(r.store.deletes, []string{unproven}) {
		t.Fatalf("deletes %q; want only the unproven bundle's", r.store.deletes)
	}
	if _, ok := r.store.blob(old); !ok {
		t.Fatal("retention ran on a night whose bundle was not proven")
	}
	if !hasIssue(e.Issues, IssueUnprovenDeleted) {
		t.Fatalf("issues %q; want %q", e.Issues, IssueUnprovenDeleted)
	}
	s := r.status(t)
	// The record keeps the last proven bundle and its success; this night is
	// its attempt and its issues.
	requireSameTime(t, "LastSuccessAt", s.LastSuccessAt, prior.LastSuccessAt)
	requireSameTime(t, "LastAttemptAt", s.LastAttemptAt, &sealStart)
	if s.LastBundle != prior.LastBundle || s.LastBundleSha256 != prior.LastBundleSha256 ||
		!hasIssue(s.Issues, "differs") || !hasIssue(s.Issues, IssueUnprovenDeleted) {
		t.Fatalf("status: last bundle %q, issues %q", s.LastBundle, s.Issues)
	}
}

// A bundle the proof passes must open, so the proof renders the
// restore tree open writes. A Secret whose name no file system path can hold
// (a backslash, which no Kubernetes name has, from an API server that served
// one anyway) seals and opens, but open could not write it: the night is not
// proven, the bundle is deleted, and nothing the night records names it.
func TestRunSealProofRendersTheRestoreTree(t *testing.T) {
	r := newSealRun(t)
	const badName = `fx-back\slash-6e1f`
	r.f.put("", "secrets", fxSecret(fxAppNS, badName, "Opaque", map[string][]byte{"k": []byte("fx-unwritable-value-0b7d")}, nil))
	e, code := r.run(sealOptions(t))
	if code != 5 || e.OK || !strings.Contains(e.Error, "proving the bundle: it opens, but open could not make the restore tree's file of one of its Secrets") {
		t.Fatalf("exit %d, ok %v, error %q; want exit 5, the restore tree does not render", code, e.OK, e.Error)
	}
	unproven := BlobName(sealStart, fxNightBackupID, 1)
	if _, ok := r.store.blob(unproven); ok || !hasIssue(e.Issues, IssueUnprovenDeleted) {
		t.Fatalf("the unproven bundle is still there, or issues %q do not say it was deleted", e.Issues)
	}
	if s := r.status(t); s.LastSuccessAt != nil {
		t.Fatal("a night whose bundle does not open is recorded as a success")
	}
	recorded := string(envelopeJSON(t, e)) + string(r.statusData(t))
	if strings.Contains(recorded, "slash-6e1f") {
		t.Fatal("the envelope or the status record names the Secret open could not write")
	}
	if strings.Contains(recorded+r.logs.String(), "fx-unwritable-value-0b7d") {
		t.Fatal("the night's output carries the Secret's value")
	}
	r.requireNoOutputValue(t, e)
}

// The other half: a Secret with a 253-character name, which
// Kubernetes allows, is proven and opens, under its shortened file name.
func TestRunSealProvesALongNameThatOpens(t *testing.T) {
	r := newSealRun(t)
	long := strings.Repeat("n", 253)
	r.f.put("", "secrets", fxSecret(fxAppNS, long, "Opaque", map[string][]byte{"k": []byte("fx-long-name-value-3a9c")}, nil))
	if e, code := r.run(sealOptions(t)); code != 0 {
		t.Fatalf("exit %d: %s", code, e.Error)
	}
	b, ok := r.store.blob(BlobName(sealStart, fxNightBackupID, 1))
	if !ok {
		t.Fatal("no bundle was written")
	}
	out := filepath.Join(t.TempDir(), "out")
	if _, err := OpenToDir(b.data, fxMasterKey, OpenOptions{OutDir: out}); err != nil {
		t.Fatalf("a proven bundle does not open: %v", err)
	}
	file := SecretEntry{Class: ClassClusterOnly, Namespace: fxAppNS, Name: long}.FileName()
	if _, err := os.Stat(filepath.Join(out, filepath.FromSlash(file))); err != nil {
		t.Fatal("the long-named Secret was not written under its shortened file name")
	}
}

func TestRunSealUnprovenBundleLeftWhenItsDeleteFails(t *testing.T) {
	r := newSealRun(t)
	r.store.alter = func(b []byte) []byte {
		b[len(b)-1] ^= 0x01
		return b
	}
	r.store.deleteErr = errors.New("blob storage: deleting x: 403 Forbidden")
	e, code := r.run(sealOptions(t))
	if code != 5 || e.Outcome != OutcomeFailed {
		t.Fatalf("exit %d, outcome %q; want exit 5", code, e.Outcome)
	}
	unproven := BlobName(sealStart, fxNightBackupID, 1)
	if _, ok := r.store.blob(unproven); !ok {
		t.Fatal("the bundle whose delete failed is gone")
	}
	if !hasIssue(e.Issues, IssueUnprovenLeft) || hasIssue(e.Issues, IssueUnprovenDeleted) {
		t.Fatalf("issues %q; want %q", e.Issues, IssueUnprovenLeft)
	}
	if s := r.status(t); !hasIssue(s.Issues, IssueUnprovenLeft) || s.LastSuccessAt != nil {
		t.Fatalf("status: issues %q, last success %v", s.Issues, s.LastSuccessAt)
	}
}

func TestRunSealNameTakenUsesNextAttempt(t *testing.T) {
	r := newSealRun(t)
	first, second := BlobName(sealStart, fxNightBackupID, 1), BlobName(sealStart, fxNightBackupID, 2)
	r.store.seed(first, []byte("an earlier run's bundle"), nil, sealStart)
	r.store.seed(second, []byte("a second earlier run's bundle"), nil, sealStart)
	e, code := r.run(sealOptions(t))
	if code != 0 {
		t.Fatalf("exit %d: %s", code, e.Error)
	}
	third := BlobName(sealStart, fxNightBackupID, 3)
	if e.Bundle == nil || e.Bundle.Name != third || !slices.Equal(r.store.puts, []string{first, second, third}) {
		t.Fatalf("bundle %+v after puts %q; want the third attempt's name", e.Bundle, r.store.puts)
	}
	for name, want := range map[string]string{first: "an earlier run's bundle", second: "a second earlier run's bundle"} {
		if b, _ := r.store.blob(name); string(b.data) != want {
			t.Fatalf("%s was overwritten", name)
		}
	}
	if s := r.status(t); s.LastBundle != third {
		t.Fatalf("status last bundle %q, want %q", s.LastBundle, third)
	}
}

func TestRunSealEveryNameTakenFails(t *testing.T) {
	r := newSealRun(t)
	var taken []string
	for attempt := 1; attempt <= 5; attempt++ {
		name := BlobName(sealStart, fxNightBackupID, attempt)
		taken = append(taken, name)
		r.store.seed(name, []byte("taken"), nil, sealStart)
	}
	e, code := r.run(sealOptions(t))
	if code != 5 || e.Outcome != OutcomeFailed || !slices.Equal(r.store.puts, taken) {
		t.Fatalf("exit %d, outcome %q, puts %q; want exit 5 after five names", code, e.Outcome, r.store.puts)
	}
	for _, name := range taken {
		if b, _ := r.store.blob(name); string(b.data) != "taken" {
			t.Fatalf("%s was overwritten", name)
		}
	}
}

func TestRunSealExpectedKeyMismatchSealsAndFlags(t *testing.T) {
	r := newSealRun(t)
	clusterFP := fxFingerprint(t, fxMasterKey)
	ownerFP := fxFingerprint(t, keyHexFrom(0x32))
	otherFP := fxFingerprint(t, keyHexFrom(0x33))
	// Bundles past the 30-day retention: two the owner's key opens, one it does
	// not. The owner's stay while the mismatch stands; the other ages out.
	day := 24 * time.Hour
	ownerOld := BlobName(sealStart.Add(-60*day), "20260926T030006", 1)
	ownerOlder := BlobName(sealStart.Add(-61*day), "20260925T030006", 1)
	otherOld := BlobName(sealStart.Add(-40*day), "20261016T030006", 1)
	r.store.seed(ownerOld, []byte("o1"), map[string]string{MetadataKeyFingerprint: ownerFP}, sealStart.Add(-60*day))
	r.store.seed(ownerOlder, []byte("o2"), map[string]string{MetadataKeyFingerprint: ownerFP}, sealStart.Add(-61*day))
	r.store.seed(otherOld, []byte("x"), map[string]string{MetadataKeyFingerprint: otherFP}, sealStart.Add(-40*day))

	opts := sealOptions(t)
	opts.ExpectKeyFingerprint = ownerFP
	e, code := r.run(opts)
	if code != 0 || !e.OK {
		t.Fatalf("exit %d: %s; a mismatch still seals", code, e.Error)
	}
	if !slices.Equal(e.Issues, []string{IssueKeyNotExpected}) {
		t.Fatalf("issues = %q, want only %q", e.Issues, IssueKeyNotExpected)
	}
	if b, _ := r.store.blob(e.Bundle.Name); b.meta[MetadataKeyFingerprint] != clusterFP || e.Bundle.KeyFingerprint != clusterFP {
		t.Fatal("the bundle is not labelled with the key that sealed it")
	}
	if got, want := r.store.names(), slices.Sorted(slices.Values([]string{ownerOld, ownerOlder, e.Bundle.Name})); !slices.Equal(got, want) {
		t.Fatalf("after retention the container holds %q, want %q", got, want)
	}
	s := r.status(t)
	if s.KeyFingerprint != clusterFP || s.ExpectedKeyFingerprint != ownerFP || s.LastSuccessAt == nil || !slices.Equal(s.Issues, []string{IssueKeyNotExpected}) {
		t.Fatalf("status: key %q, expected %q, last success %v, issues %q", s.KeyFingerprint, s.ExpectedKeyFingerprint, s.LastSuccessAt, s.Issues)
	}

	t.Run("unset", func(t *testing.T) {
		r := newSealRun(t)
		opts := sealOptions(t)
		opts.ExpectKeyFingerprint = ""
		e, code := r.run(opts)
		if code != 0 || !slices.Equal(e.Issues, []string{IssueExpectedKeyUnset}) {
			t.Fatalf("exit %d, issues %q; want only %q", code, e.Issues, IssueExpectedKeyUnset)
		}
		if s := r.status(t); s.ExpectedKeyFingerprint != "" || s.KeyFingerprint != clusterFP || !slices.Equal(s.Issues, []string{IssueExpectedKeyUnset}) {
			t.Fatalf("status: key %q, expected %q, issues %q", s.KeyFingerprint, s.ExpectedKeyFingerprint, s.Issues)
		}
	})
}

// A failed night's backup is recorded, not fatal: the bundle does not depend
// on it.
func TestRunSealBackupFlagIsAnIssueNotAFailure(t *testing.T) {
	r := newSealRun(t)
	r.f.put(groupCNPG, "backups", nightBackup("failed"))
	e, code := r.run(sealOptions(t))
	if code != 0 || !e.OK || !slices.Equal(e.Issues, []string{FlagBackupFailed}) {
		t.Fatalf("exit %d, issues %q; want a sealed night flagged %q", code, e.Issues, FlagBackupFailed)
	}
	if e.Pairing == nil || !slices.Equal(e.Pairing.Flags, []string{FlagBackupFailed}) {
		t.Fatalf("pairing flags = %+v", e.Pairing)
	}
	if s := r.status(t); !slices.Equal(s.Issues, []string{FlagBackupFailed}) || s.LastSuccessAt == nil {
		t.Fatalf("status issues %q, last success %v", s.Issues, s.LastSuccessAt)
	}
}

// offsiteServer is an S3-compatible endpoint answering every PUT with code,
// echoing the request's headers in a refusal (as some gateways do), and
// recording what it was sent.
type offsiteServer struct {
	srv    *httptest.Server
	mu     sync.Mutex
	puts   []string
	bodies [][]byte
}

func newOffsiteServer(t *testing.T, code int) *offsiteServer {
	t.Helper()
	o := &offsiteServer{}
	o.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		body, _ := io.ReadAll(req.Body)
		o.mu.Lock()
		o.puts = append(o.puts, req.Method+" "+req.URL.Path)
		o.bodies = append(o.bodies, body)
		o.mu.Unlock()
		w.WriteHeader(code)
		if code/100 != 2 {
			fmt.Fprintf(w, "refused: ")
			_ = req.Header.Write(w)
		}
	}))
	t.Cleanup(o.srv.Close)
	return o
}

func (o *offsiteServer) requests() ([]string, [][]byte) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return slices.Clone(o.puts), slices.Clone(o.bodies)
}

// withOffsite configures the off-site copy against o: the settings Secret in
// the installation's namespace and the flag naming it.
func (r *sealRun) withOffsite(o *offsiteServer, opts *SealOptions) {
	r.http = o.srv.Client()
	r.f.put("", "secrets", fxSecret(fxAppNS, "memql-recovery-offsite", "Opaque", map[string][]byte{
		"endpoint": []byte(strings.TrimPrefix(o.srv.URL, "https://")), "region": []byte("us-west-004"),
		"bucket": []byte("bundles"), "prefix": []byte("nightly/"),
		"accessKeyId": []byte(fxOffsiteKeyID), "secretAccessKey": []byte(fxOffsiteSecret),
	}, nil))
	opts.OffsiteSecret = "memql-recovery-offsite"
}

// priorCopy records an earlier night's off-site copy at copiedAt.
func (r *sealRun) priorCopy(t *testing.T, copiedAt time.Time) Status {
	t.Helper()
	prior := Status{OffsiteLastCopiedAt: &copiedAt, OffsiteLastObject: "nightly/earlier.mrb"}
	if err := WriteStatus(context.Background(), r.f.api(), fxAppNS, prior); err != nil {
		t.Fatalf("WriteStatus: %v", err)
	}
	return prior
}

func TestRunSealOffsiteCopiesWhenDue(t *testing.T) {
	r := newSealRun(t)
	o := newOffsiteServer(t, http.StatusOK)
	opts := sealOptions(t)
	r.withOffsite(o, &opts)
	r.priorCopy(t, sealStart.Add(-7*24*time.Hour))
	e, code := r.run(opts)
	if code != 0 || e.Offsite.State != OffsiteCopied || e.Offsite.Object != "nightly/"+e.Bundle.Name || e.Offsite.Error != "" {
		t.Fatalf("exit %d, off-site %+v; want a copy of the night's bundle", code, e.Offsite)
	}
	puts, bodies := o.requests()
	b, _ := r.store.blob(e.Bundle.Name)
	if len(puts) != 1 || puts[0] != "PUT /bundles/nightly/"+e.Bundle.Name || !bytes.Equal(bodies[0], b.data) {
		t.Fatalf("off-site requests %q; want one PUT of the proven bundle", puts)
	}
	s := r.status(t)
	requireSameTime(t, "OffsiteLastCopiedAt", s.OffsiteLastCopiedAt, &sealStart)
	if s.OffsiteLastObject != "nightly/"+e.Bundle.Name || s.OffsiteLastError != "" || len(s.Issues) != 0 {
		t.Fatalf("status: off-site object %q, error %q, issues %q", s.OffsiteLastObject, s.OffsiteLastError, s.Issues)
	}
	r.requireNoOutputValue(t, e)
}

func TestRunSealOffsiteNotDue(t *testing.T) {
	r := newSealRun(t)
	o := newOffsiteServer(t, http.StatusOK)
	opts := sealOptions(t)
	r.withOffsite(o, &opts)
	prior := r.priorCopy(t, sealStart.Add(-2*24*time.Hour))
	e, code := r.run(opts)
	if code != 0 || e.Offsite != (OffsiteResult{State: OffsiteNotDue}) || len(e.Issues) != 0 {
		t.Fatalf("exit %d, off-site %+v, issues %q; want not due", code, e.Offsite, e.Issues)
	}
	if puts, _ := o.requests(); len(puts) != 0 {
		t.Fatalf("the off-site endpoint was called %d times before a copy was due", len(puts))
	}
	s := r.status(t)
	requireSameTime(t, "OffsiteLastCopiedAt", s.OffsiteLastCopiedAt, prior.OffsiteLastCopiedAt)
	if s.OffsiteLastObject != prior.OffsiteLastObject || s.LastSuccessAt == nil {
		t.Fatalf("status: off-site object %q, last success %v", s.OffsiteLastObject, s.LastSuccessAt)
	}
}

func TestRunSealOffsiteFailureIsAnIssueNotAFailure(t *testing.T) {
	r := newSealRun(t)
	o := newOffsiteServer(t, http.StatusForbidden)
	opts := sealOptions(t)
	r.withOffsite(o, &opts)
	e, code := r.run(opts)
	if code != 0 || !e.OK || e.Offsite.State != OffsiteFailed || e.Offsite.Error == "" || !slices.Equal(e.Issues, []string{IssueOffsiteCopyFailed}) {
		t.Fatalf("exit %d, ok %v, off-site state %q, issues %q; want a sealed night with a failed copy", code, e.OK, e.Offsite.State, e.Issues)
	}
	s := r.status(t)
	if s.LastSuccessAt == nil || s.OffsiteLastCopiedAt != nil || s.OffsiteLastObject != "" || s.OffsiteLastError == "" ||
		!slices.Equal(s.Issues, []string{IssueOffsiteCopyFailed}) {
		t.Fatalf("status: last success %v, copied %v, object %q, error set %v, issues %q",
			s.LastSuccessAt, s.OffsiteLastCopiedAt, s.OffsiteLastObject, s.OffsiteLastError != "", s.Issues)
	}
	if strings.ContainsAny(s.OffsiteLastError, "\r\n") {
		t.Fatal("the recorded off-site error is not one line")
	}
	r.requireNoOutputValue(t, e)
}

// --offsite-secret naming a Secret that does not exist turns the copy off, and
// the status says so (design record section 6).
func TestRunSealOffsiteSettingsSecretMissingIsOffAndSaidSo(t *testing.T) {
	r := newSealRun(t)
	opts := sealOptions(t)
	opts.OffsiteSecret = "memql-recovery-offsite"
	e, code := r.run(opts)
	if code != 0 || e.Offsite != (OffsiteResult{State: OffsiteOff}) || !slices.Equal(e.Issues, []string{IssueOffsiteSettingsMissing}) {
		t.Fatalf("exit %d, off-site %+v, issues %q", code, e.Offsite, e.Issues)
	}
	if s := r.status(t); !slices.Equal(s.Issues, []string{IssueOffsiteSettingsMissing}) {
		t.Fatalf("status issues %q", s.Issues)
	}
}

// The payload limit is the format's (64 MiB before compression); the night
// refuses rather than writing a bundle open would refuse.
func TestRunSealOverLimitIsRefused(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a payload over 64 MiB")
	}
	r := newSealRun(t)
	// Nine Secrets of 6 MB each: every list page stays under the client's 8 MiB
	// read cap, and the payload, base64 in JSON, passes 64 MiB.
	value := bytes.Repeat([]byte("fx-bulk-"), 6_000_000/8)
	for i := range 9 {
		r.f.put("", "secrets", fxSecret(fxAppNS, fmt.Sprintf("bulk-%d", i), "Opaque", map[string][]byte{"v": value}, nil))
	}
	r.f.capPages("/api/v1/namespaces/"+fxAppNS+"/secrets", 1)
	e, code := r.run(sealOptions(t))
	if code != 3 || e.Outcome != OutcomeRefused || !strings.Contains(e.Error, "too large") {
		t.Fatalf("exit %d, outcome %q, error %q; want exit 3, refused as too large", code, e.Outcome, e.Error)
	}
	if len(r.store.puts) != 0 {
		t.Fatal("an oversized night wrote a bundle")
	}
	if s := r.status(t); s.LastSuccessAt != nil || !hasIssue(s.Issues, "too large") {
		t.Fatalf("status: last success %v, issues %q", s.LastSuccessAt, s.Issues)
	}
}

// A failed status write is reported and does not change the night's outcome.
func TestRunSealStatusWriteFailureKeepsTheExitCode(t *testing.T) {
	r := newSealRun(t)
	r.f.intercept = func(w http.ResponseWriter, req *http.Request) bool {
		if req.Method != http.MethodGet && strings.Contains(req.URL.Path, "/configmaps") {
			writeStatus(w, http.StatusForbidden, "Forbidden")
			return true
		}
		return false
	}
	e, code := r.run(sealOptions(t))
	if code != 0 || !e.OK || !slices.Equal(e.Issues, []string{IssueStatusNotWritten}) {
		t.Fatalf("exit %d, ok %v, issues %q; want a sealed night reporting the unwritten status", code, e.OK, e.Issues)
	}
	if !strings.Contains(r.logs.String(), StatusConfigMap) {
		t.Fatal("the log does not say the status record was not written")
	}
}

// RunSeal's own budget ending, or its caller giving up, still leaves the night
// on record: the status write has a context of its own.
func TestRunSealWritesTheStatusAfterItsContextEnds(t *testing.T) {
	r := newSealRun(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	opts := sealOptions(t)
	opts.Now = r.clock.Now
	e, code := RunSeal(ctx, r.deps(), opts)
	if code != 5 || e.Outcome != OutcomeFailed || !strings.Contains(e.Error, "context canceled") {
		t.Fatalf("exit %d, outcome %q, error %q; want a failed night", code, e.Outcome, e.Error)
	}
	if s := r.status(t); s.LastAttemptAt == nil || !hasIssue(s.Issues, "context canceled") {
		t.Fatalf("status: last attempt %v, issues %q", s.LastAttemptAt, s.Issues)
	}
}

func TestSealOptionsValidate(t *testing.T) {
	key := keyHexFrom(0x5a)
	for _, tc := range []struct {
		name, flag string
		change     func(o *SealOptions)
	}{
		{"namespace", "namespace", func(o *SealOptions) { o.Namespace = "Memql" }},
		{"a captured namespace", "namespaces", func(o *SealOptions) { o.Namespaces = []string{fxAppNS, "Bad_NS"} }},
		{"captured namespaces not beginning with the namespace", "namespaces", func(o *SealOptions) { o.Namespaces = []string{fxGitOpsNS, fxAppNS} }},
		{"cluster", "cluster", func(o *SealOptions) { o.Cluster = "Bad_Name" }},
		{"container too short", "container", func(o *SealOptions) { o.Container = "ab" }},
		{"container with a double hyphen", "container", func(o *SealOptions) { o.Container = "a--b" }},
		{"container upper case", "container", func(o *SealOptions) { o.Container = "Bundles" }},
		{"master key reference", "master-key", func(o *SealOptions) { o.MasterKey = SecretKeyRef{Namespace: fxAppNS, Secret: "Bad_Name", Key: "K"} }},
		{"off-site Secret", "offsite-secret", func(o *SealOptions) { o.OffsiteSecret = "Bad_Name" }},
		{"exclude without a glob", "exclude", func(o *SealOptions) { o.Exclude = []string{"memql/"} }},
		{"exclude without a namespace", "exclude", func(o *SealOptions) { o.Exclude = []string{"scratch-*"} }},
		{"exclude with a bad glob", "exclude", func(o *SealOptions) { o.Exclude = []string{"memql/a["} }},
		{"exclude with a '/' in its glob", "exclude", func(o *SealOptions) { o.Exclude = []string{"memql/a/b"} }},
		{"exclude of a namespace not captured", "exclude", func(o *SealOptions) { o.Exclude = []string{"kube-system/x"} }},
		{"expected fingerprint too short", "expect-key-fingerprint", func(o *SealOptions) { o.ExpectKeyFingerprint = "0123" }},
		{"expected fingerprint upper case", "expect-key-fingerprint", func(o *SealOptions) { o.ExpectKeyFingerprint = "0123456789ABCDEF" }},
		{"expected fingerprint that is a key", "expect-key-fingerprint", func(o *SealOptions) { o.ExpectKeyFingerprint = key }},
		{"negative wait", "wait", func(o *SealOptions) { o.Wait = -time.Minute }},
		{"negative poll", "poll", func(o *SealOptions) { o.Poll = -time.Second }},

		// A master key pasted into any name, whole or inside it: a name that
		// passed would reach a request path and the error quoting it.
		{"namespace holding a key", "namespace", func(o *SealOptions) { o.Namespace = key }},
		{"cluster holding a key", "cluster", func(o *SealOptions) { o.Cluster = key }},
		{"cluster holding a key inside it", "cluster", func(o *SealOptions) { o.Cluster = "db-" + key }},
		{"cluster holding a key in upper case", "cluster", func(o *SealOptions) { o.Cluster = strings.ToUpper(key) }},
		{"container holding a key", "container", func(o *SealOptions) { o.Container = key }},
		{"captured namespace holding a key", "namespaces", func(o *SealOptions) { o.Namespaces = []string{fxAppNS, key} }},
		{"master key namespace holding a key", "master-key", func(o *SealOptions) { o.MasterKey = SecretKeyRef{Namespace: key, Secret: "s", Key: "K"} }},
		{"master key Secret holding a key", "master-key", func(o *SealOptions) { o.MasterKey = SecretKeyRef{Namespace: fxAppNS, Secret: key, Key: "K"} }},
		{"master key Secret holding a key inside it", "master-key", func(o *SealOptions) { o.MasterKey = SecretKeyRef{Namespace: fxAppNS, Secret: "s-" + key, Key: "K"} }},
		{"master key key holding a key", "master-key", func(o *SealOptions) { o.MasterKey = SecretKeyRef{Namespace: fxAppNS, Secret: "s", Key: "K_" + key} }},
		{"off-site Secret holding a key", "offsite-secret", func(o *SealOptions) { o.OffsiteSecret = key }},
		{"off-site Secret holding a key inside it", "offsite-secret", func(o *SealOptions) { o.OffsiteSecret = "off-" + key }},
		{"exclude glob holding a key", "exclude", func(o *SealOptions) { o.Exclude = []string{"memql/" + key} }},
		{"exclude namespace holding a key", "exclude", func(o *SealOptions) { o.Exclude = []string{key + "/x"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			o := sealOptions(t)
			tc.change(&o)
			err := o.Validate()
			if err == nil {
				t.Fatal("Validate accepted it")
			}
			if strings.Contains(strings.ToLower(err.Error()), key) {
				t.Fatal("the refusal quotes the value")
			}
			var fe *FlagError
			if !errors.As(err, &fe) || fe.Flag != tc.flag {
				t.Fatalf("the refusal names flag %q, want %q", flagOf(err), tc.flag)
			}
			if !strings.Contains(err.Error(), "--"+tc.flag) && tc.flag != "poll" {
				t.Fatal("the refusal's text does not name the flag")
			}
		})
	}
	if err := sealOptions(t).Validate(); err != nil {
		t.Fatalf("Validate refused the fixture's options: %v", err)
	}
	o := sealOptions(t)
	o.Exclude = []string{"argocd/argocd-redis*", "memql/scratch-?"}
	if err := o.Validate(); err != nil {
		t.Fatalf("Validate refused valid exclusions: %v", err)
	}
}

// Options a caller leaves empty take the subcommand's defaults. A bad one is
// exit 2: the night reads nothing, and is recorded as bad-flag:<flag> when the
// record's namespace is itself valid, every other field as it was.
func TestRunSealDefaultsAndBadOptions(t *testing.T) {
	r := newSealRun(t)
	e, code := r.run(SealOptions{Namespace: fxAppNS, Namespaces: []string{fxAppNS, fxGitOpsNS}, Poll: time.Second})
	if code != 0 || e.Destination == nil || e.Destination.Container != DefaultContainer {
		t.Fatalf("exit %d with defaults (%s)", code, e.Error)
	}

	// The namespace itself is bad: there is nowhere to record the night.
	r = newSealRun(t)
	e, code = r.run(SealOptions{Namespace: "Bad"})
	if code != 2 || e.OK || e.Outcome != OutcomeRefused || len(r.f.requested()) != 0 {
		t.Fatalf("exit %d, outcome %q, %d requests; want exit 2 before any request", code, e.Outcome, len(r.f.requested()))
	}
	if !slices.Equal(e.Issues, []string{"bad-flag:namespace", IssueStatusNotWritten}) {
		t.Fatalf("issues %q", e.Issues)
	}

	// A bad cluster in a good namespace: only the record is touched.
	r = newSealRun(t)
	prior := fullStatus()
	if err := WriteStatus(context.Background(), r.f.api(), fxAppNS, prior); err != nil {
		t.Fatalf("WriteStatus: %v", err)
	}
	before := len(r.f.requested())
	opts := sealOptions(t)
	opts.Cluster = "db-" + keyHexFrom(0x5b)
	e, code = r.run(opts)
	if code != 2 || e.Outcome != OutcomeRefused || !slices.Equal(e.Issues, []string{"bad-flag:cluster"}) {
		t.Fatalf("exit %d, outcome %q, issues %q; want exit 2 recorded as bad-flag:cluster", code, e.Outcome, e.Issues)
	}
	for _, req := range r.f.requested()[before:] {
		if !strings.Contains(req, "/configmaps/"+StatusConfigMap) {
			t.Fatalf("a refused night made a request other than its record's: %s", req)
		}
	}
	s := r.status(t)
	requireSameTime(t, "LastAttemptAt", s.LastAttemptAt, &sealStart)
	requireSameTime(t, "LastSuccessAt", s.LastSuccessAt, prior.LastSuccessAt)
	if !slices.Equal(s.Issues, []string{"bad-flag:cluster"}) || s.LastBundle != prior.LastBundle ||
		s.ExpectedKeyFingerprint != prior.ExpectedKeyFingerprint || s.KeyFingerprint != prior.KeyFingerprint {
		t.Fatalf("status after a refused night: issues %q, last bundle %q, expected %q", s.Issues, s.LastBundle, s.ExpectedKeyFingerprint)
	}
	if bytes.Contains(r.statusData(t), []byte(keyHexFrom(0x5b))) || strings.Contains(e.Error, keyHexFrom(0x5b)) {
		t.Fatal("the refused value reached the envelope or the record")
	}
}

func TestRecordRefusedFlag(t *testing.T) {
	at := sealStart
	f := newStatusFixture(t)
	prior := fullStatus()
	if err := WriteStatus(context.Background(), f.api(), "memql", prior); err != nil {
		t.Fatalf("WriteStatus: %v", err)
	}

	// The first candidate that is a valid namespace is the record's: here the
	// second, after a key-shaped one and an invalid one.
	written, err := RecordRefusedFlag(context.Background(), f.api(),
		[]string{keyHexFrom(0x5c), "Bad_NS", "memql"}, "container", at)
	if err != nil || !written {
		t.Fatalf("RecordRefusedFlag: written %v, err %v", written, err)
	}
	got, _, err := ReadStatus(context.Background(), f.api(), "memql")
	if err != nil {
		t.Fatalf("ReadStatus: %v", err)
	}
	want := prior
	want.LastAttemptAt = &at
	want.Issues = []string{"bad-flag:container"}
	requireSameStatus(t, got, want)

	// A name that is not a flag's, which may be what was typed, is recorded as
	// unknown.
	if _, err := RecordRefusedFlag(context.Background(), f.api(), []string{"memql"}, keyHexFrom(0x5c), at); err != nil {
		t.Fatalf("RecordRefusedFlag: %v", err)
	}
	if got, _, _ := ReadStatus(context.Background(), f.api(), "memql"); !slices.Equal(got.Issues, []string{"bad-flag:unknown"}) {
		t.Fatalf("issues %q, want bad-flag:unknown", got.Issues)
	}

	// No valid candidate, or no API: nothing is written.
	before := len(f.requested())
	if written, err := RecordRefusedFlag(context.Background(), f.api(), []string{"", "Bad"}, "cluster", at); written || err != nil {
		t.Fatalf("with no valid namespace: written %v, err %v", written, err)
	}
	if written, err := RecordRefusedFlag(context.Background(), nil, []string{"memql"}, "cluster", at); written || err != nil {
		t.Fatalf("with no API: written %v, err %v", written, err)
	}
	if len(f.requested()) != before {
		t.Fatal("a skipped record made a request")
	}
}

// The record is merged within one read (updateStatus): a write that crossed
// another run's is merged once more, and a second crossing is reported.
func TestRunSealStatusConflictIsMergedAgainOnce(t *testing.T) {
	for _, tc := range []struct {
		name      string
		conflicts int
		written   bool
	}{
		{"one crossing", 1, true},
		{"two crossings", 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSealRun(t)
			var writes atomic.Int32
			r.f.intercept = func(w http.ResponseWriter, req *http.Request) bool {
				if req.Method == http.MethodGet || !strings.Contains(req.URL.Path, "/configmaps") {
					return false
				}
				if writes.Add(1) <= int32(tc.conflicts) {
					writeStatus(w, http.StatusConflict, "Conflict")
					return true
				}
				return false
			}
			e, code := r.run(sealOptions(t))
			if code != 0 {
				t.Fatalf("exit %d: %s", code, e.Error)
			}
			n := int(writes.Load())
			if n != min(tc.conflicts+1, 2) {
				t.Fatalf("%d status writes, want %d", n, min(tc.conflicts+1, 2))
			}
			if got := hasIssue(e.Issues, IssueStatusNotWritten); got == tc.written {
				t.Fatalf("issues %q", e.Issues)
			}
			if gets := r.f.requestsFor(statusObject); gets != n {
				t.Fatalf("%d reads of the record for %d writes; each write must carry its own read", gets, n)
			}
		})
	}
}

// A read that fails in a way that can pass is asked again, twice, so one bad
// answer from the API server does not end the night; a 403 is the server's
// considered answer and is not asked again, and a read that keeps failing
// still fails the night after its three tries.
func TestRunSealRetriesAReadThatCanPass(t *testing.T) {
	clusterPath := "/apis/" + groupCNPG + "/v1/namespaces/" + fxAppNS + "/clusters/memql-db"
	for _, tc := range []struct {
		name     string
		fail     int // how many GETs of the Cluster fail
		code     int
		wantExit int
		wantGets int
	}{
		{"one 503", 1, http.StatusServiceUnavailable, 0, 2},
		{"two 429s", 2, http.StatusTooManyRequests, 0, 3},
		{"a 503 that stays", 99, http.StatusServiceUnavailable, 5, 3},
		{"a 403", 99, http.StatusForbidden, 4, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSealRun(t)
			var gets atomic.Int32
			r.f.intercept = func(w http.ResponseWriter, req *http.Request) bool {
				if req.Method != http.MethodGet || req.URL.Path != clusterPath {
					return false
				}
				if gets.Add(1) <= int32(tc.fail) {
					writeStatus(w, tc.code, http.StatusText(tc.code))
					return true
				}
				return false
			}
			e, code := r.run(sealOptions(t))
			if code != tc.wantExit {
				t.Fatalf("exit %d (%s), want %d", code, e.Error, tc.wantExit)
			}
			if n := int(gets.Load()); n != tc.wantGets {
				t.Fatalf("the Cluster was read %d times, want %d", n, tc.wantGets)
			}
		})
	}
}

// A write that ended without the service's answer, or with a 5xx, may have
// been stored all the same; never read back, it would be an unproven bundle
// among the newest seven, so it is deleted like one. After a 4xx, the
// service's considered refusal, nothing was written and nothing is deleted.
func TestRunSealDropsAWriteThatMayHaveLanded(t *testing.T) {
	for _, tc := range []struct {
		name    string
		err     error
		lands   bool
		deleted bool
	}{
		{"no answer", &blobError{op: "writing", detail: "connection reset by peer"}, true, true},
		{"a 503", &blobError{op: "writing", status: http.StatusServiceUnavailable}, true, true},
		{"a 403", &blobError{op: "writing", status: http.StatusForbidden}, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSealRun(t)
			r.store.putErr, r.store.putLands = tc.err, tc.lands
			e, code := r.run(sealOptions(t))
			if code != 5 || e.OK {
				t.Fatalf("exit %d, ok %v; want a failed night", code, e.OK)
			}
			if got := len(r.store.deletes) == 1; got != tc.deleted {
				t.Fatalf("deleted %v (%q), want %v", got, r.store.deletes, tc.deleted)
			}
			if hasIssue(e.Issues, IssueUnprovenDeleted) != tc.deleted {
				t.Fatalf("issues %q", e.Issues)
			}
			if blobs, _ := r.store.List(context.Background()); len(blobs) != 0 {
				t.Fatalf("%d blobs left in the container", len(blobs))
			}
			if s := r.status(t); s.LastSuccessAt != nil {
				t.Fatal("a failed write recorded a success")
			}
		})
	}
}

// Every flag's value is checked for a key's form, --retention and
// --engine-version among them: they are printed in the envelope and the log.
func TestSealOptionsRefuseAKeyInEveryFlag(t *testing.T) {
	k := keyHexFrom(0x44)
	for _, tc := range []struct {
		flag string
		edit func(o *SealOptions)
	}{
		{"retention", func(o *SealOptions) { o.Retention = k }},
		{"engine-version", func(o *SealOptions) { o.EngineVersion = k }},
	} {
		o := sealOptions(t)
		tc.edit(&o)
		err := o.Validate()
		var fe *FlagError
		if !errors.As(err, &fe) || fe.Flag != tc.flag || strings.Contains(err.Error(), k) {
			t.Errorf("--%s holding a key: %v, want a FlagError naming the flag and not the value", tc.flag, err != nil)
		}
	}
}
