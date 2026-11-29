package recoverybundle

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// Opening a bundle (OpenToDir) against the collect fixture (collect_test.go),
// with a database Cluster a restore can recover and the operators' workloads
// in the inventory, sealed with the fixture's synthetic master key. Every value
// is synthetic, and no failure message prints one.

var (
	fxDatabaseImage    = "registry.example.test/memql-db:16.15-timescaledb@sha256:" + strings.Repeat("0d", 32)
	fxDatabaseClientID = "00000000-0000-0000-0000-00000000000d"
)

const (
	fxServerName  = "memql-db-gen2"
	fxObjectStore = "db-backups"
	fxArgoImage   = "quay.example.test/argocd:v3.1.0"
)

// fxRecoverableCluster is the database Cluster as an installation runs it:
// its image, sizes, placement and workload identity, an initdb bootstrap, an
// external cluster of its own, settings a recovery drops, and the WAL archiver
// whose server name a recovery must never archive into again.
func fxRecoverableCluster() map[string]any {
	return map[string]any{
		"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster",
		"metadata": fxMeta(fxAppNS, "memql-db", map[string]any{
			"labels":      map[string]any{"app.kubernetes.io/name": "memql-db"},
			"annotations": map[string]any{"example.test/archive-cluster-uid": "uid-memql-db"},
		}),
		"spec": map[string]any{
			"instances":        2,
			"imageName":        fxDatabaseImage,
			"imagePullSecrets": []any{map[string]any{"name": "registry-pull"}},
			"enablePDB":        false,
			"storage":          map[string]any{"size": "64Gi", "storageClass": "fast-ssd"},
			"walStorage":       map[string]any{"size": "16Gi", "storageClass": "fast-ssd"},
			"tablespaces": []any{map[string]any{
				"name": "archive", "storage": map[string]any{"size": "8Gi"}, "owner": map[string]any{"name": "memql"},
			}},
			"postgresql": map[string]any{
				"shared_preload_libraries": []any{"timescaledb"},
				"parameters":               map[string]any{"max_connections": "400"},
			},
			"resources": map[string]any{"requests": map[string]any{"cpu": "1", "memory": "4Gi"}},
			"affinity": map[string]any{
				"nodeSelector": map[string]any{"example.test/pool": "database"},
				"tolerations": []any{map[string]any{
					"key": "example.test/dedicated", "operator": "Equal", "value": "database", "effect": "NoSchedule",
				}},
			},
			"serviceAccountTemplate": map[string]any{"metadata": map[string]any{"annotations": map[string]any{
				"azure.workload.identity/client-id": fxDatabaseClientID,
			}}},
			"inheritedMetadata": map[string]any{"labels": map[string]any{"azure.workload.identity/use": "true"}},
			"bootstrap": map[string]any{"initdb": map[string]any{
				"database": "memql", "owner": "memql",
				"secret":                 map[string]any{"name": "memql-db-app-creds"},
				"postInitApplicationSQL": []any{"CREATE EXTENSION IF NOT EXISTS timescaledb"},
			}},
			"externalClusters": []any{map[string]any{
				"name": "previous-source", "connectionParameters": map[string]any{"host": "old-db.example.test"},
			}},
			"plugins": []any{map[string]any{
				"name": "barman-cloud.cloudnative-pg.io", "isWALArchiver": true,
				"parameters": map[string]any{"barmanObjectName": fxObjectStore, "serverName": fxServerName},
			}},
			"monitoring":            map[string]any{"enablePodMonitor": true},
			"primaryUpdateStrategy": "unsupervised",
			"smartShutdownTimeout":  30,
		},
		"status": map[string]any{"phase": "Cluster in healthy state"},
	}
}

// fxOperatorWorkloads are the operators' Deployments the restore checklist
// lists by image (Argo CD's is the collect fixture's argocd-server). The
// CloudNativePG and Barman Cloud plugin images share a repository owner, so
// only the image's own name can tell them apart.
var fxOperatorWorkloads = []struct{ ns, name, image string }{
	{"cnpg-system", "cnpg-controller-manager", "ghcr.example.test/cloudnative-pg/cloudnative-pg:1.26.1"},
	{"cnpg-system", "barman-cloud", "ghcr.example.test/cloudnative-pg/plugin-barman-cloud:v0.5.0"},
	{"cert-manager", "cert-manager", "quay.example.test/jetstack/cert-manager-controller:v1.16.2"},
	{"external-secrets", "external-secrets", "ghcr.example.test/external-secrets/external-secrets:v0.10.7"},
	{"ingress-nginx", "ingress-nginx-controller", "registry.example.test/ingress-nginx/controller:v1.12.0"},
	{"kueue-system", "kueue-controller-manager", "registry.example.test/kueue/kueue:v0.10.1"},
}

// newOpenFixture is the collect fixture with fxRecoverableCluster in place of
// its Cluster, the night's Backup with its times, and the operators.
func newOpenFixture(t *testing.T) *fakeAPI {
	t.Helper()
	f := newCollectFixture(t)
	f.put(groupCNPG, "clusters", fxRecoverableCluster())
	f.put(groupCNPG, "backups", nightBackup("completed"))
	for _, w := range fxOperatorWorkloads {
		f.put("apps", "deployments", map[string]any{
			"metadata": fxMeta(w.ns, w.name, nil),
			"spec": map[string]any{"replicas": 1, "template": map[string]any{"spec": map[string]any{
				"containers": []any{map[string]any{"name": "manager", "image": w.image}},
			}}},
		})
	}
	return f
}

// openPayload is what a night seals from f: the cluster read with the master
// key withheld, paired with the night's backup, at sealStart.
func openPayload(t *testing.T, f *fakeAPI) *Payload {
	t.Helper()
	ctx := context.Background()
	clock := &fakeClock{now: sealStart}
	pairing, err := WaitForBackup(ctx, f.api(), WaitOptions{
		Namespace: fxAppNS, Cluster: "memql-db", Now: clock.Now, Sleep: clock.Sleep,
		Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatalf("WaitForBackup: %v", err)
	}
	p, _, err := Collect(ctx, f.api(), fxOptions())
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	p.CreatedAt = sealStart
	p.Backup = pairing
	return p
}

func sealForOpen(t *testing.T, p *Payload) []byte {
	t.Helper()
	plain, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	file, _, err := Seal(fxMasterKey, plain, sealStart)
	if err != nil {
		t.Fatal(err)
	}
	return file
}

// fxBundle is the open fixture's payload and the bundle it seals into.
func fxBundle(t *testing.T) (*Payload, []byte) {
	t.Helper()
	p := openPayload(t, newOpenFixture(t))
	return p, sealForOpen(t, p)
}

// openedFiles lists every file under root, slash-separated and sorted, and
// fails on anything that is neither a file nor a directory.
func openedFiles(t *testing.T, root string) []string {
	t.Helper()
	var files []string
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		switch {
		case d.IsDir():
		case d.Type().IsRegular():
			files = append(files, filepath.ToSlash(rel))
		default:
			t.Errorf("%s is neither a file nor a directory", rel)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.Sort(files)
	return files
}

// decodeOpenedManifest reads one written manifest the way kubectl does: JSON
// when it opens with a brace, else YAML. The YAML is decoded independently of
// open's own check, through yaml.v3 into Go values and then JSON.
func decodeOpenedManifest(t *testing.T, root, rel string) map[string]any {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.HasPrefix(bytes.TrimSpace(b), []byte("{")) {
		obj, err := DecodeObject(b)
		if err != nil {
			t.Fatalf("%s is not one JSON object", rel)
		}
		return obj
	}
	var v any
	if err := yaml.Unmarshal(b, &v); err != nil {
		t.Fatalf("%s does not parse as YAML", rel)
	}
	j, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("%s holds YAML with no JSON form", rel)
	}
	obj, err := DecodeObject(j)
	if err != nil {
		t.Fatalf("%s is not one object", rel)
	}
	return obj
}

// openedSecret is a written Secret manifest.
type openedSecret struct {
	APIVersion string `yaml:"apiVersion"`
	Kind       string `yaml:"kind"`
	Metadata   struct {
		Name        string            `yaml:"name"`
		Namespace   string            `yaml:"namespace"`
		Labels      map[string]string `yaml:"labels"`
		Annotations map[string]string `yaml:"annotations"`
	} `yaml:"metadata"`
	Type string            `yaml:"type"`
	Data map[string]string `yaml:"data"`
}

// readOpenedSecret reads a written Secret and its values, base64-decoded.
func readOpenedSecret(t *testing.T, root, rel string) (openedSecret, map[string][]byte) {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
	if err != nil {
		t.Fatal(err)
	}
	var s openedSecret
	if err := yaml.Unmarshal(b, &s); err != nil {
		t.Fatalf("%s does not parse as a Secret", rel)
	}
	values := map[string][]byte{}
	for k, enc := range s.Data {
		v, err := base64.StdEncoding.DecodeString(enc)
		if err != nil {
			t.Fatalf("%s: data key %s is not standard base64", rel, k)
		}
		values[k] = v
	}
	return s, values
}

// requireEmptyDir fails unless dir holds nothing: no output directory and no
// temporary one beside it.
func requireEmptyDir(t *testing.T, dir string) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		var names []string
		for _, e := range entries {
			names = append(names, e.Name())
		}
		t.Fatalf("%d entries were left in the directory: %v", len(entries), names)
	}
}

// requireModes fails unless every directory under root (root too) is 0700 and
// every file 0600.
func requireModes(t *testing.T, root string) {
	t.Helper()
	err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		want := fs.FileMode(0o600)
		if d.IsDir() {
			want = 0o700
		}
		if got := info.Mode().Perm(); got != want {
			rel, _ := filepath.Rel(root, path)
			t.Errorf("%s has mode %o, want %o", rel, got, want)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

// expectedFiles is every file a payload opens into: the checklist, the
// manifest, each Secret and object by its FileName, and the recovery Cluster
// and ObjectStore of the fixture's one archiving Cluster.
func expectedFiles(p *Payload) []string {
	files := []string{"RESTORE.md", "manifest.json",
		"database/memql/memql-db/objectstore.yaml", "database/memql/memql-db/recovery-cluster.yaml"}
	for _, s := range p.Secrets {
		files = append(files, s.FileName())
	}
	for _, o := range p.Objects {
		files = append(files, o.FileName())
	}
	slices.Sort(files)
	return files
}

func TestOpenToDirWritesTheTree(t *testing.T) {
	p, file := fxBundle(t)
	out := filepath.Join(t.TempDir(), "out")
	report, err := OpenToDir(file, fxMasterKey, OpenOptions{OutDir: out})
	if err != nil {
		t.Fatalf("OpenToDir: %v", err)
	}
	want := expectedFiles(p)
	if len(want) != 27 {
		t.Fatalf("the fixture opens into %d files, want 27 (5 Secrets, 18 objects, 2 database files, RESTORE.md, manifest.json)", len(want))
	}
	if got := openedFiles(t, out); !slices.Equal(got, want) {
		t.Fatalf("written files:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	if report != (OpenReport{KeyFingerprint: fxFingerprint(t, fxMasterKey), Files: len(want), Withheld: 1}) {
		t.Fatalf("report = %+v", report)
	}
	requireModes(t, out)

	// Every Secret is a v1 Secret whose values are the cluster's bytes exactly:
	// a value that is not UTF-8, an empty value, and the withheld master key
	// written back with its trailing newline.
	values := map[string]map[string][]byte{
		"secrets/key-vault/memql/memql-secrets.yaml": {
			"MEMQL_MASTER_KEY": []byte(fxMasterKey + "\n"), "DATABASE_PASSWORD": []byte(fxDatabasePassword),
		},
		"secrets/cluster-only/memql/memql-calls-media.yaml": {"key": fxMediaValue, "empty": {}},
		"secrets/certificate/memql/custom-domain-tls.yaml":  {"tls.key": []byte(fxTLSKey)},
		"secrets/cluster-only/argocd/argocd-secret.yaml":    {"server.secretkey": []byte(fxArgoSecret)},
		"secrets/cluster-only/argocd/repo-instance.yaml":    {"password": []byte(fxRepoToken)},
	}
	for _, s := range p.Secrets {
		rel := s.FileName()
		got, data := readOpenedSecret(t, out, rel)
		if got.APIVersion != "v1" || got.Kind != "Secret" || got.Metadata.Name != s.Name || got.Metadata.Namespace != s.Namespace || got.Type != s.Type {
			t.Errorf("%s: apiVersion %q, kind %q, %s/%s, type %q", rel, got.APIVersion, got.Kind, got.Metadata.Namespace, got.Metadata.Name, got.Type)
		}
		wantValues, ok := values[rel]
		if !ok {
			t.Fatalf("no expected values for %s", rel)
		}
		if g, w := slices.Sorted(maps.Keys(data)), slices.Sorted(maps.Keys(wantValues)); !slices.Equal(g, w) {
			t.Errorf("%s holds keys %v, want %v", rel, g, w)
		}
		for k, v := range wantValues {
			if !bytes.Equal(data[k], v) {
				t.Errorf("%s: key %s is not the bytes the cluster held", rel, k)
			}
		}
		if !maps.Equal(got.Metadata.Labels, s.Labels) || !maps.Equal(got.Metadata.Annotations, s.Annotations) {
			t.Errorf("%s: labels or annotations differ from the bundle's", rel)
		}
	}
	if s, _ := readOpenedSecret(t, out, "secrets/cluster-only/argocd/repo-instance.yaml"); s.Metadata.Labels["argocd.argoproj.io/secret-type"] != "repository" {
		t.Error("the repository Secret lost the label Argo CD finds it by")
	}
	if s, _ := readOpenedSecret(t, out, "secrets/certificate/memql/custom-domain-tls.yaml"); s.Type != "kubernetes.io/tls" ||
		s.Metadata.Annotations["cert-manager.io/certificate-name"] != "custom-domain" {
		t.Error("the certificate Secret lost its type or its certificate annotation")
	}

	// Every object file decodes to the object that was sealed; apply-set files
	// carry no status, and the reference Backups and ObjectStore keep theirs.
	for _, o := range p.Objects {
		obj := decodeOpenedManifest(t, out, o.FileName())
		if fp, err := ObjectFingerprint(obj); err != nil || fp != o.Fingerprint {
			t.Errorf("%s does not decode to the object that was sealed", o.FileName())
		}
		_, hasStatus := obj["status"]
		switch {
		case o.Set == SetApply && hasStatus:
			t.Errorf("%s is applied and carries a status", o.FileName())
		case o.Kind == "Backup" || o.Kind == "ObjectStore":
			if !hasStatus {
				t.Errorf("%s lost the status it was captured with", o.FileName())
			}
		}
	}

	// The ObjectStore beside the recovery Cluster is the captured one, ready to
	// apply: no status.
	store := decodeOpenedManifest(t, out, "database/memql/memql-db/objectstore.yaml")
	if _, ok := store["status"]; ok || str(field(store, "metadata", "name")) != fxObjectStore ||
		str(field(store, "spec", "configuration", "destinationPath")) != "https://backupaccount.blob.core.windows.net/db-backups/" {
		t.Fatalf("objectstore.yaml: name %q, status present %v", str(field(store, "metadata", "name")), ok)
	}
	rc := decodeOpenedManifest(t, out, "database/memql/memql-db/recovery-cluster.yaml")
	if plugins, ok := field(rc, "spec", "plugins").([]any); !ok || len(plugins) != 0 {
		t.Fatal("the written recovery Cluster has a WAL archiver")
	}

	// manifest.json is the payload without values, read back as written.
	var m Manifest
	b, err := os.ReadFile(filepath.Join(out, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal("manifest.json is not a Manifest")
	}
	if len(m.Secrets) != len(p.Secrets) || len(m.Objects) != len(p.Objects) || m.Backup.BackupID != fxNightBackupID {
		t.Fatalf("manifest.json: %d Secrets, %d objects, backup %q", len(m.Secrets), len(m.Objects), m.Backup.BackupID)
	}
	for _, ms := range m.Secrets {
		if _, err := os.Stat(filepath.Join(out, filepath.FromSlash(ms.File))); err != nil {
			t.Errorf("manifest.json names %s, which was not written", ms.File)
		}
	}
	requireNoValueIn(t, "manifest.json", b)
	restore, err := os.ReadFile(filepath.Join(out, "RESTORE.md"))
	if err != nil {
		t.Fatal(err)
	}
	requireNoValueIn(t, "RESTORE.md", restore)
}

// What a night writes is what open reads: the bundle RunSeal wrote and proved
// opens into the tree.
func TestOpenToDirOpensANightsBundle(t *testing.T) {
	r := newSealRun(t)
	r.f.put(groupCNPG, "clusters", fxRecoverableCluster())
	if e, code := r.run(sealOptions(t)); code != 0 {
		t.Fatalf("the night: exit %d, %s", code, e.Error)
	}
	names := r.store.names()
	if len(names) != 1 {
		t.Fatalf("the container holds %d bundles", len(names))
	}
	b, _ := r.store.blob(names[0])
	out := filepath.Join(t.TempDir(), "out")
	report, err := OpenToDir(b.data, fxMasterKey, OpenOptions{OutDir: out})
	if err != nil {
		t.Fatalf("OpenToDir: %v", err)
	}
	if report.Withheld != 1 || report.Files != 27 {
		t.Fatalf("report = %+v, want 27 files and the master key in one place", report)
	}
	if _, err := os.Stat(filepath.Join(out, "database", fxAppNS, "memql-db", "recovery-cluster.yaml")); err != nil {
		t.Fatal("no recovery Cluster was written")
	}
}

func TestOpenReinsertsTheMasterKeyExactly(t *testing.T) {
	_, file := fxBundle(t)
	const rel = "secrets/key-vault/memql/memql-secrets.yaml"
	want := []byte(fxMasterKey + "\n")

	// The key as an operator may hold it: in upper case, with whitespace
	// around it. The value written back is the one the Secret held.
	for _, typed := range []string{fxMasterKey, "  " + strings.ToUpper(fxMasterKey) + "\r\n"} {
		out := filepath.Join(t.TempDir(), "out")
		if _, err := OpenToDir(file, typed, OpenOptions{OutDir: out}); err != nil {
			t.Fatalf("OpenToDir: %v", err)
		}
		_, data := readOpenedSecret(t, out, rel)
		if !bytes.Equal(data["MEMQL_MASTER_KEY"], want) {
			t.Fatal("the withheld master key is not written back byte for byte, trailing newline included")
		}

		// manifest.json fingerprints the value written, so check --strict can
		// match the live Secret against it.
		var m Manifest
		b, err := os.ReadFile(filepath.Join(out, "manifest.json"))
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(b, &m); err != nil {
			t.Fatal("manifest.json is not a Manifest")
		}
		found := false
		for _, s := range m.Secrets {
			if s.Namespace == fxAppNS && s.Name == "memql-secrets" {
				found = s.Keys["MEMQL_MASTER_KEY"].Fingerprint == ValueFingerprint(want)
			}
		}
		if !found {
			t.Fatal("manifest.json does not fingerprint the master key's place as written")
		}

		requireKeyOnlyAtItsPlace(t, out, rel, "MEMQL_MASTER_KEY")
	}
}

// requireKeyOnlyAtItsPlace fails unless the master key, in any spelling the
// scanner knows, appears in exactly one file of the tree, the Secret holding
// its withheld place, and in that file only under that key.
func requireKeyOnlyAtItsPlace(t *testing.T, root, secretFile, key string) {
	t.Helper()
	sc, err := newKeyScanner(fxMasterKey)
	if err != nil {
		t.Fatal("the fixture key is not a master key")
	}
	for _, rel := range openedFiles(t, root) {
		b, err := os.ReadFile(filepath.Join(root, filepath.FromSlash(rel)))
		if err != nil {
			t.Fatal(err)
		}
		if hit := sc.contains(b); hit != (rel == secretFile) {
			t.Errorf("%s: carries the master key %v, want %v", rel, hit, rel == secretFile)
		}
	}
	s, data := readOpenedSecret(t, root, secretFile)
	delete(s.Data, key)
	delete(data, key)
	rest, err := json.Marshal(struct {
		S openedSecret
		D map[string][]byte
	}{s, data})
	if err != nil {
		t.Fatal(err)
	}
	if sc.contains(rest) {
		t.Errorf("%s carries the master key outside %s", secretFile, key)
	}
}

func TestOpenRefusesNonEmptyOut(t *testing.T) {
	_, file := fxBundle(t)
	var re *RefusedError

	// A directory with something in it is left exactly as it was.
	parent := t.TempDir()
	out := filepath.Join(parent, "out")
	if err := os.Mkdir(out, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(out, "keep.txt"), []byte("kept"), 0o644); err != nil {
		t.Fatal(err)
	}
	// Refused before the bundle is opened: a wrong key is not even asked about.
	for _, key := range []string{fxMasterKey, keyHexFrom(0x52)} {
		if _, err := OpenToDir(file, key, OpenOptions{OutDir: out}); !errors.As(err, &re) {
			t.Fatalf("a non-empty --out: %v, want a *RefusedError", err)
		}
	}
	if got := openedFiles(t, out); !slices.Equal(got, []string{"keep.txt"}) {
		t.Fatalf("the refused directory now holds %v", got)
	}
	if entries, _ := os.ReadDir(parent); len(entries) != 1 {
		t.Fatalf("the refusal left %d entries beside --out", len(entries)-1)
	}

	// A file, and a symbolic link (even to an empty directory), are refused.
	plain := filepath.Join(t.TempDir(), "out")
	if err := os.WriteFile(plain, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenToDir(file, fxMasterKey, OpenOptions{OutDir: plain}); !errors.As(err, &re) {
		t.Fatalf("--out naming a file: %v, want a *RefusedError", err)
	}
	linkDir := t.TempDir()
	target := filepath.Join(linkDir, "target")
	if err := os.Mkdir(target, 0o700); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(linkDir, "out")
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenToDir(file, fxMasterKey, OpenOptions{OutDir: link}); !errors.As(err, &re) {
		t.Fatalf("--out naming a symbolic link: %v, want a *RefusedError", err)
	}
	requireEmptyDir(t, target)

	// The current directory, a parent and the root cannot be renamed onto.
	for _, dir := range []string{".", "..", "sub/..", "/"} {
		var fe *FlagError
		if _, err := OpenToDir(file, fxMasterKey, OpenOptions{OutDir: dir}); !errors.As(err, &fe) || fe.Flag != "out" {
			t.Fatalf("--out %s: %v, want a *FlagError naming out", dir, err)
		}
	}

	// An empty directory is replaced by the tree, at 0700 whatever it had.
	empty := filepath.Join(t.TempDir(), "out")
	if err := os.Mkdir(empty, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenToDir(file, fxMasterKey, OpenOptions{OutDir: empty}); err != nil {
		t.Fatalf("an empty --out: %v", err)
	}
	requireModes(t, empty)
	if _, err := os.Stat(filepath.Join(empty, "RESTORE.md")); err != nil {
		t.Fatal("the empty directory was not filled")
	}
}

func TestOpenWrongKeyWritesNothing(t *testing.T) {
	_, file := fxBundle(t)
	tampered := bytes.Clone(file)
	tampered[len(tampered)-20] ^= 0x01
	for _, tc := range []struct {
		name string
		file []byte
		key  string
		want error
	}{
		{"another key", file, keyHexFrom(0x52), ErrWrongKey},
		{"a changed byte", tampered, fxMasterKey, ErrTampered},
		{"not a bundle", []byte("fx-not-a-bundle-81c4\n"), fxMasterKey, ErrNotABundle},
	} {
		t.Run(tc.name, func(t *testing.T) {
			parent := t.TempDir()
			_, err := OpenToDir(tc.file, tc.key, OpenOptions{OutDir: filepath.Join(parent, "out")})
			if !errors.Is(err, tc.want) {
				t.Fatalf("OpenToDir: %v, want %v", err, tc.want)
			}
			requireEmptyDir(t, parent)
		})
	}

	// A key that is not one is refused without its length.
	_, err := OpenToDir(file, "fx-not-a-key", OpenOptions{OutDir: filepath.Join(t.TempDir(), "out")})
	if err == nil || strings.Contains(err.Error(), "got") || strings.Contains(err.Error(), "fx-not-a-key") {
		t.Fatalf("a key that is not one: %v", err)
	}
}

func TestOpenRefusesObjectFingerprintMismatch(t *testing.T) {
	p := openPayload(t, newOpenFixture(t))
	i := slices.IndexFunc(p.Objects, func(o ObjectEntry) bool { return o.Kind == "ExternalSecret" })
	if i < 0 {
		t.Fatal("the fixture has no ExternalSecret")
	}
	// Altered after it was fingerprinted: what would be written is not what
	// was sealed.
	mapOf(field(p.Objects[i].Object, "spec", "target"))["name"] = "another-secret"
	file := sealForOpen(t, p)

	parent := t.TempDir()
	_, err := OpenToDir(file, fxMasterKey, OpenOptions{OutDir: filepath.Join(parent, "out")})
	var re *RefusedError
	if !errors.As(err, &re) || !strings.Contains(err.Error(), "ExternalSecret memql/memql-secrets") {
		t.Fatalf("OpenToDir: %v, want a *RefusedError naming the object", err)
	}
	requireEmptyDir(t, parent)
}

// A write that fails partway leaves nothing: no output directory, and no
// temporary one beside it. The third file needs the second to be a directory,
// so its write fails after two files were written. renderTree never makes such
// a pair (a file name ends in .yaml, a directory's never does); writeTree is
// given one to reach its own failure path.
func TestWriteTreeFailurePartwayLeavesNothing(t *testing.T) {
	parent := t.TempDir()
	out := filepath.Join(parent, "out")
	err := writeTree(out, false, []restoreFile{
		{path: "RESTORE.md", data: []byte("checklist")},
		{path: "a/b.yaml", data: []byte("fx-partway-value-3a9c")},
		{path: "a/b.yaml/c.yaml", data: []byte("x")},
	})
	if err == nil {
		t.Fatal("writeTree wrote a file under another file")
	}
	var re *RefusedError
	if errors.As(err, &re) {
		t.Fatalf("a failed write is reported as a refusal: %v", err)
	}
	requireEmptyDir(t, parent)
}

// A Secret and an object with 253-character names (the most a
// Kubernetes name may have) open, under their shortened file names, and
// manifest.json names those files.
func TestOpenWritesALongName(t *testing.T) {
	p := openPayload(t, newOpenFixture(t))
	long := strings.Repeat("n", 253)
	p.Secrets = append(p.Secrets, SecretEntry{
		Namespace: fxAppNS, Name: long, Type: "Opaque", Class: ClassClusterOnly,
		Data: map[string][]byte{"k": []byte("fx-long-name-value-3a9c")},
	})
	sa, err := DecodeObject([]byte(`{"apiVersion":"v1","kind":"ServiceAccount","metadata":{"name":"` + long + `","namespace":"` + fxAppNS + `"}}`))
	if err != nil {
		t.Fatal(err)
	}
	fp, err := ObjectFingerprint(sa)
	if err != nil {
		t.Fatal(err)
	}
	p.Objects = append(p.Objects, ObjectEntry{Kind: "ServiceAccount", Version: "v1", Namespace: fxAppNS, Name: long, Set: SetReference, Object: sa, Fingerprint: fp})
	out := filepath.Join(t.TempDir(), "out")
	if _, err := OpenToDir(sealForOpen(t, p), fxMasterKey, OpenOptions{OutDir: out}); err != nil {
		t.Fatalf("OpenToDir: %v", err)
	}
	secretFile := p.Secrets[len(p.Secrets)-1].FileName()
	objectFile := p.Objects[len(p.Objects)-1].FileName()
	if _, data := readOpenedSecret(t, out, secretFile); string(data["k"]) != "fx-long-name-value-3a9c" {
		t.Fatal("the long-named Secret is not its value")
	}
	if got := decodeOpenedManifest(t, out, objectFile); str(field(got, "metadata", "name")) != long {
		t.Fatal("the long-named object is not itself")
	}
	b, err := os.ReadFile(filepath.Join(out, "manifest.json"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(b, []byte(`"file": "`+secretFile+`"`)) || !bytes.Contains(b, []byte(`"file": "`+objectFile+`"`)) {
		t.Fatal("manifest.json does not name the shortened files")
	}
}

// An encrypted volume mounted as --out: the tree would be written beside it,
// on the parent's volume, so it is refused before the bundle is decrypted (a
// wrong key is not even asked about), and nothing is written. deviceOf stands
// in for the mount, which a test cannot make.
func TestOpenRefusesAMountPoint(t *testing.T) {
	_, file := fxBundle(t)
	parent := t.TempDir()
	out := filepath.Join(parent, "out")
	if err := os.Mkdir(out, 0o700); err != nil {
		t.Fatal(err)
	}
	saved := deviceOf
	t.Cleanup(func() { deviceOf = saved })
	deviceOf = func(path string) (uint64, bool) {
		if filepath.Clean(path) == out {
			return 2, true
		}
		return 1, true
	}
	for _, key := range []string{fxMasterKey, keyHexFrom(0x52)} {
		_, err := OpenToDir(file, key, OpenOptions{OutDir: out})
		var re *RefusedError
		if !errors.As(err, &re) || !strings.Contains(err.Error(), "mount point") || !strings.Contains(err.Error(), "--out=/Volumes/Vault/restore") {
			t.Fatalf("--out on a volume of its own: %v, want a *RefusedError saying to give a directory inside it", err)
		}
	}
	if entries, _ := os.ReadDir(parent); len(entries) != 1 {
		t.Fatalf("the refusal left %d entries beside --out", len(entries)-1)
	}
	requireEmptyDir(t, out)

	// A new directory inside the volume opens: its tree is written beside it,
	// inside the volume.
	if _, err := OpenToDir(file, fxMasterKey, OpenOptions{OutDir: filepath.Join(out, "restore")}); err != nil {
		t.Fatalf("a new directory inside the volume: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out, "restore", "RESTORE.md")); err != nil {
		t.Fatal("the directory inside the volume was not written")
	}
}

// Objects are written exactly: strings YAML would read as something else, a
// literal block, numbers past float64's integers, and a string yaml.v3 cannot
// write in YAML (a leading line break), which open writes as JSON instead.
func TestOpenWritesEveryObjectExactly(t *testing.T) {
	p := openPayload(t, newOpenFixture(t))
	add := func(name string, spec map[string]any) {
		obj := map[string]any{
			"apiVersion": "argoproj.io/v1alpha1", "kind": "AppProject",
			"metadata": map[string]any{"name": name, "namespace": fxGitOpsNS},
			"spec":     spec,
		}
		b, err := json.Marshal(obj)
		if err != nil {
			t.Fatal(err)
		}
		obj, err = DecodeObject(b)
		if err != nil {
			t.Fatal(err)
		}
		fp, err := ObjectFingerprint(obj)
		if err != nil {
			t.Fatal(err)
		}
		p.Objects = append(p.Objects, ObjectEntry{
			Group: groupArgo, Version: "v1alpha1", Kind: "AppProject", Namespace: fxGitOpsNS, Name: name,
			Set: SetApply, Object: obj, Fingerprint: fp,
		})
	}
	tricky := map[string]any{}
	for i, s := range []string{
		"yes", "on", "Off", "y", "n", "0777", "1e3", "null", "~", "true", "2026-11-25T03:00:00Z", "1:20",
		"multi\nline\n", "trail\n\n", "a\r\nb", "  leading", "a: b", "# c", "", " ", "\t", "é ü", "-", "--- x",
		"@at", "`tick`", "%pct", "!bang", "&amp", "*star", "|pipe", ">gt", "[x]", "{x}", "<b>&</b>",
	} {
		tricky[fmt.Sprintf("s%02d", i)] = s
	}
	b, err := json.Marshal(map[string]any{"strings": tricky, "big": json.RawMessage("9007199254740993"),
		"half": json.RawMessage("1.5"), "exp": json.RawMessage("1e3"), "neg": json.RawMessage("-0"),
		"list": []any{}, "map": map[string]any{}, "none": nil, "yes": true})
	if err != nil {
		t.Fatal(err)
	}
	spec, err := DecodeObject(b)
	if err != nil {
		t.Fatal(err)
	}
	add("tricky", spec)
	add("unwritable-in-yaml", map[string]any{"leading": "\nlead", "merge": "<<", "keyed": map[string]any{"<<": "x"}})
	file := sealForOpen(t, p)

	out := filepath.Join(t.TempDir(), "out")
	if _, err := OpenToDir(file, fxMasterKey, OpenOptions{OutDir: out}); err != nil {
		t.Fatalf("OpenToDir: %v", err)
	}
	read := func(name string) []byte {
		b, err := os.ReadFile(filepath.Join(out, "objects", groupArgo, "appproject", fxGitOpsNS, name+".yaml"))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	if bytes.HasPrefix(read("tricky"), []byte("{")) {
		t.Fatal("an object YAML can carry exactly was written as JSON")
	}
	if !bytes.HasPrefix(read("unwritable-in-yaml"), []byte("{")) {
		t.Fatal("an object yaml.v3 cannot write exactly was written as YAML anyway")
	}
	// Through the production decoder for the exact numbers.
	for _, name := range []string{"tricky", "unwritable-in-yaml"} {
		i := slices.IndexFunc(p.Objects, func(o ObjectEntry) bool { return o.Name == name })
		got, err := manifestFingerprint(read(name))
		if err != nil || got != p.Objects[i].Fingerprint {
			t.Errorf("%s does not decode to the object that was sealed", name)
		}
	}
	// And through yaml.v3's ordinary decoding, the way a reader without open's
	// decoder sees the strings.
	obj := decodeOpenedManifest(t, out, "objects/"+groupArgo+"/appproject/"+fxGitOpsNS+"/tricky.yaml")
	for k, v := range tricky {
		if got, ok := mapOf(field(obj, "spec", "strings"))[k]; !ok || got != v {
			t.Errorf("string %q does not read back as itself", v)
		}
	}
	if !bytes.Contains(read("tricky"), []byte("exp: 1e3")) {
		t.Error("the number 1e3 was not written with the digits it was sealed with")
	}
	// yaml.v3 reads a bare yes, on or y back as a string, so the read-back above
	// cannot tell; kubectl's YAML 1.1 reader would take them for booleans, and
	// numbers, nulls and times for what they spell. The bytes must quote them.
	written := read("tricky")
	for k, v := range tricky {
		switch v {
		case "yes", "on", "Off", "y", "n", "0777", "1e3", "null", "~", "true", "2026-11-25T03:00:00Z", "1:20":
			if !bytes.Contains(written, []byte(k+": \""+v.(string)+"\"")) {
				t.Errorf("the string %q is not written quoted", v)
			}
		}
	}
}

// A payload with no archiving Cluster writes no database/ directory, and
// RESTORE.md says so.
func TestOpenWithoutAnArchivingClusterWritesNoDatabase(t *testing.T) {
	f := newOpenFixture(t)
	p := openPayload(t, f)
	i := slices.IndexFunc(p.Objects, func(o ObjectEntry) bool { return o.Kind == "Cluster" })
	delete(mapOf(p.Objects[i].Object["spec"]), "plugins")
	fp, err := ObjectFingerprint(p.Objects[i].Object)
	if err != nil {
		t.Fatal(err)
	}
	p.Objects[i].Fingerprint = fp
	out := filepath.Join(t.TempDir(), "out")
	report, err := OpenToDir(sealForOpen(t, p), fxMasterKey, OpenOptions{OutDir: out})
	if err != nil {
		t.Fatalf("OpenToDir: %v", err)
	}
	if _, err := os.Stat(filepath.Join(out, "database")); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("a database/ directory was written with no Cluster to recover")
	}
	if report.Files != 25 {
		t.Fatalf("%d files written, want 25", report.Files)
	}
	restore, err := os.ReadFile(filepath.Join(out, "RESTORE.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"no `database/` directory", "Cluster memql/memql-db has no WAL archiver"} {
		if !strings.Contains(oneSpaced(string(restore)), want) {
			t.Errorf("RESTORE.md does not say %q", want)
		}
	}
}

// oneSpaced is text with every run of white space one space: RESTORE.md wraps
// its prose, and a phrase is checked wherever its lines break.
func oneSpaced(text string) string { return strings.Join(strings.Fields(text), " ") }

func TestChecklistNamesThisBundlesValues(t *testing.T) {
	p := openPayload(t, newOpenFixture(t))
	text, err := RenderChecklist(p)
	if err != nil {
		t.Fatalf("RenderChecklist: %v", err)
	}
	for _, want := range []struct{ what, text string }{
		{"the key fingerprint", fxFingerprint(t, fxMasterKey)},
		{"the sealed time", "2026-11-25T03:10:00Z"},
		{"the engine version", "0.31.99-test"},
		{"the paired backup", fxNightBackup},
		{"the backup id", fxNightBackupID},
		{"the server name", fxServerName},
		{"the Cluster's UID", "uid-memql-db"},
		{"the recovery window", "firstRecoverabilityPoint 2026-10-26T03:00:06Z"},
		{"an operator image", fxArgoImage},
		{"the CloudNativePG image", "ghcr.example.test/cloudnative-pg/cloudnative-pg:1.26.1"},
		{"the Barman Cloud plugin image", "ghcr.example.test/cloudnative-pg/plugin-barman-cloud:v0.5.0"},
		{"Kueue's image", "registry.example.test/kueue/kueue:v0.10.1"},
		{"a ServiceAccount's client id", "00000000-0000-0000-0000-00000000000a"},
		{"the database's client id", fxDatabaseClientID},
		{"the database's ServiceAccount", "system:serviceaccount:memql:memql-db"},
		{"a vault entry", "vault-database-password"},
		{"the master key's vault entry", "vault-master-key"},
		{"an Application's repository", "https://git.example.test/instance.git"},
		{"an Application's revision", "0123456789abcdef"},
		{"an Application's image", "registry.example.test/memql-agent@sha256:bb"},
		{"a host", "api.example.test"},
		{"the repository Secret", "secrets/cluster-only/argocd/repo-instance.yaml"},
		{"the recovery Cluster", "database/memql/memql-db/recovery-cluster.yaml"},
		{"the ObjectStore", "database/memql/memql-db/objectstore.yaml"},
		{"the database step", "## 4. The database, before any GitOps sync"},
		{"the new archive generation", "new archive generation"},
		{"why", "would re-enable archiving into the old server name `" + fxServerName + "`"},
		{"manifest.json", "`manifest.json` holds a digest of every value"},
		{"the clear text", "holds the installation's Secrets in the clear"},
		{"the warning on reference/", "never apply `reference/`"},
		{"the cluster-only Secrets created", "kubectl create -R -f secrets/cluster-only/"},
		{"the certificate Secrets created", "kubectl create -R -f secrets/certificate/"},
		{"the key-vault Secrets created", "kubectl create -R -f secrets/key-vault/"},
		{"the ObjectStore created", "kubectl create -f database/memql/memql-db/objectstore.yaml"},
		{"the recovery Cluster created", "kubectl create -f database/memql/memql-db/recovery-cluster.yaml"},
		{"why Secrets are created", "`create` refuses a Secret that already exists"},
		{"why the database is created", "`create` refuses a Cluster that already exists"},
		{"why objects are applied", "`objects/` is applied"},
		{"the vault's other way", "Create `secrets/key-vault/` instead only if Key Vault is lost"},
		{"revisions, not pins", "at these revisions"},
		{"a branch moves", "A target that is a branch moves"},
	} {
		if !strings.Contains(oneSpaced(text), want.text) {
			t.Errorf("RESTORE.md does not name %s (%q)", want.what, want.text)
		}
	}

	// The six steps, in order, and the new archive generation inside step 4,
	// before GitOps.
	last := -1
	for i := 1; i <= 6; i++ {
		at := strings.Index(text, "\n## "+string(rune('0'+i))+". ")
		if at <= last {
			t.Fatalf("step %d is missing or out of order", i)
		}
		last = at
	}
	gen := strings.Index(text, "new archive generation")
	if gen < strings.Index(text, "\n## 4. ") || gen > strings.Index(text, "\n## 5. ") {
		t.Fatal("the new archive generation is not recorded in step 4, before GitOps")
	}

	// Operators are matched by the image's own name: the plugin's image is not
	// CloudNativePG's, and Argo CD's line names its workload.
	lines := map[string]string{}
	for _, line := range strings.Split(text, "\n") {
		if name, rest, ok := strings.Cut(strings.TrimSpace(line), ": "); ok && strings.HasPrefix(name, "- ") {
			lines[strings.TrimPrefix(name, "- ")] = rest
		}
	}
	if cnpg, ok := lines["CloudNativePG"]; !ok || strings.Contains(cnpg, "plugin-barman-cloud") || !strings.Contains(cnpg, "cloudnative-pg:1.26.1") {
		t.Fatalf("the CloudNativePG line = %q, want its own image alone", cnpg)
	}
	if argo := lines["Argo CD"]; !strings.Contains(argo, fxArgoImage) || !strings.Contains(argo, "argocd/Deployment/argocd-server") {
		t.Fatalf("the Argo CD line = %q, want its image and its workload", argo)
	}

	// Secrets and the database are never applied: apply would patch a Cluster
	// that exists into one with no archiver and no recovery, and keep a copy of
	// every Secret's data in an annotation.
	for _, line := range strings.Split(text, "\n") {
		if strings.Contains(line, "kubectl apply") && (strings.Contains(line, "secrets/") || strings.Contains(line, "database/")) {
			t.Errorf("RESTORE.md applies Secrets or the database: %q", line)
		}
	}

	requireNoValueIn(t, "RESTORE.md", []byte(text))
}

// An Application's repoURL can carry a token pasted into it; RESTORE.md, the
// file most likely to be shown to someone, prints the URL without it.
func TestChecklistPrintsNoRepositoryCredential(t *testing.T) {
	p := openPayload(t, newOpenFixture(t))
	p.Inventory.Applications[0].RepoURL = "https://fx-user:fx-repo-url-token-77aa@git.example.test/instance.git"
	text, err := RenderChecklist(p)
	if err != nil {
		t.Fatalf("RenderChecklist: %v", err)
	}
	if strings.Contains(text, "fx-repo-url-token-77aa") || strings.Contains(text, "fx-user") {
		t.Fatal("RESTORE.md prints the credential in an Application's repoURL")
	}
	if !strings.Contains(text, "`https://git.example.test/instance.git`") {
		t.Fatal("RESTORE.md does not name the repository without its credential")
	}
}

// With no ExternalSecret in the bundle nothing would recreate the key-vault
// Secrets from the vault, so the checklist creates them, and says so without
// an "instead" that would have nothing to refer to.
func TestChecklistKeyVaultWithoutExternalSecrets(t *testing.T) {
	p := openPayload(t, newOpenFixture(t))
	p.Objects = slices.DeleteFunc(p.Objects, func(o ObjectEntry) bool { return o.Group == groupExternalSecrets })
	text, err := RenderChecklist(p)
	if err != nil {
		t.Fatalf("RenderChecklist: %v", err)
	}
	flat := oneSpaced(text)
	if strings.Contains(flat, "instead") || strings.Contains(flat, "objects/external-secrets.io/") {
		t.Fatal("RESTORE.md offers the vault's mappings, or an alternative to them, that the bundle does not hold")
	}
	if !strings.Contains(flat, "holds no ExternalSecret that would recreate the `key-vault` Secrets") ||
		!strings.Contains(flat, "kubectl create -R -f secrets/key-vault/") {
		t.Fatal("RESTORE.md does not create the key-vault Secrets when nothing else would")
	}
}

func TestChecklistNamesAFlaggedPairing(t *testing.T) {
	p := openPayload(t, newOpenFixture(t))
	p.Backup.Flags = []string{FlagBackupFailed}
	text, err := RenderChecklist(p)
	if err != nil {
		t.Fatalf("RenderChecklist: %v", err)
	}
	if !strings.Contains(text, "`"+FlagBackupFailed+"`") {
		t.Fatal("RESTORE.md does not name the pairing's flag")
	}

	p.Backup = Pairing{Flags: []string{FlagBackupScheduleStale}}
	text, err = RenderChecklist(p)
	if err != nil {
		t.Fatalf("RenderChecklist: %v", err)
	}
	if !strings.Contains(text, "pairs with no backup") || !strings.Contains(text, FlagBackupScheduleStale) {
		t.Fatal("RESTORE.md does not say the bundle pairs with no backup, and why")
	}
}

// A reference copy that yaml.v3 cannot write exactly is written as JSON, and
// keeps its never-apply line in front, a YAML comment before a JSON flow
// document; the pair reads back to the fingerprint it was sealed with.
func TestReferenceWrittenAsJSONKeepsItsNeverApplyLine(t *testing.T) {
	p := openPayload(t, newOpenFixture(t))
	b, err := json.Marshal(map[string]any{
		"apiVersion": "cert-manager.io/v1", "kind": "Certificate",
		"metadata": map[string]any{"name": "awkward", "namespace": fxAppNS, "annotations": map[string]any{"note": "\nleading line break", "merge": "<<"}},
		"spec":     map[string]any{"secretName": "awkward-tls", "keyed": map[string]any{"<<": "x"}},
	})
	if err != nil {
		t.Fatal(err)
	}
	obj, err := DecodeObject(b)
	if err != nil {
		t.Fatal(err)
	}
	fp, err := ObjectFingerprint(obj)
	if err != nil {
		t.Fatal(err)
	}
	e := ObjectEntry{Group: "cert-manager.io", Version: "v1", Kind: "Certificate", Namespace: fxAppNS, Name: "awkward", Set: SetReference, Object: obj, Fingerprint: fp}
	p.Objects = append(p.Objects, e)
	out := filepath.Join(t.TempDir(), "out")
	if _, err := OpenToDir(sealForOpen(t, p), fxMasterKey, OpenOptions{OutDir: out}); err != nil {
		t.Fatalf("OpenToDir: %v", err)
	}
	written, err := os.ReadFile(filepath.Join(out, filepath.FromSlash(e.FileName())))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.HasPrefix(written, []byte(referenceHeader)) {
		t.Fatal("the reference copy written as JSON lost its never-apply line")
	}
	if !bytes.Contains(written, []byte("\n{\n")) {
		t.Fatal("the reference copy is not the JSON form after its line: the YAML form was expected to fail here")
	}
	if got, err := manifestFingerprint(written); err != nil || got != fp {
		t.Fatal("the reference copy does not read back to the object that was sealed")
	}
}
