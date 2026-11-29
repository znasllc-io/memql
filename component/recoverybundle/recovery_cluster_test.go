package recoverybundle

import (
	"encoding/json"
	"errors"
	"maps"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// The recovery Cluster (design record section 7, and the warning in
// docs/internal/ops/dr-runbook.md section 3): generated from the Cluster as it
// ran, with no WAL archiver, reading the old archive as its source. Every value
// is synthetic.

// capturedCluster is fxRecoverableCluster as a payload holds it: cleaned the
// way Collect cleans a reference object (no status, no server fields) and
// decoded with UseNumber, as DecodePayload decodes an opened bundle.
func capturedCluster(t *testing.T) map[string]any {
	t.Helper()
	b, err := json.Marshal(CleanObject(fxRecoverableCluster(), false))
	if err != nil {
		t.Fatal(err)
	}
	obj, err := DecodeObject(b)
	if err != nil {
		t.Fatal(err)
	}
	return obj
}

// recoveryKeptFields is what a recovery keeps from the Cluster as it ran:
// the design record's list (section 7); inheritedMetadata, whose pod label is what makes the
// workload identity in serviceAccountTemplate reach the recovery's pods;
// imagePullSecrets, without which a private registry's image never pulls; and
// tablespaces, which CloudNativePG needs declared to restore a backup holding
// them.
var recoveryKeptFields = []string{
	"imageName", "imagePullSecrets", "instances", "storage", "walStorage", "tablespaces",
	"postgresql", "resources", "affinity", "serviceAccountTemplate", "enablePDB", "inheritedMetadata",
}

func TestRecoveryClusterHasNoArchiver(t *testing.T) {
	captured := capturedCluster(t)
	rc, err := RecoveryCluster(captured, fxObjectStore, fxServerName, "")
	if err != nil {
		t.Fatalf("RecoveryCluster: %v", err)
	}
	spec := mapOf(rc["spec"])

	plugins, ok := spec["plugins"].([]any)
	if !ok || len(plugins) != 0 {
		t.Fatalf("spec.plugins = %v, want present and empty: a recovering database has no WAL archiver", spec["plugins"])
	}
	bootstrap := mapOf(spec["bootstrap"])
	if len(bootstrap) != 1 || mapOf(bootstrap["recovery"]) == nil {
		t.Fatalf("spec.bootstrap holds %v, want recovery alone", slices.Sorted(maps.Keys(bootstrap)))
	}
	if got := str(field(bootstrap, "recovery", "source")); got != "origin" {
		t.Fatalf("bootstrap.recovery.source = %q, want origin", got)
	}
	if _, ok := mapOf(bootstrap["recovery"])["recoveryTarget"]; ok {
		t.Fatal("a recovery with no target time names a recoveryTarget; it recovers to the latest point")
	}

	external := listOf(spec["externalClusters"])
	if len(external) != 1 {
		t.Fatalf("spec.externalClusters has %d entries, want origin alone", len(external))
	}
	origin := mapOf(external[0])
	if got := str(origin["name"]); got != "origin" {
		t.Fatalf("externalClusters[0].name = %q, want origin", got)
	}
	if got := str(field(origin, "plugin", "name")); got != "barman-cloud.cloudnative-pg.io" {
		t.Fatalf("externalClusters[0].plugin.name = %q, want the Barman Cloud plugin", got)
	}
	if got := str(field(origin, "plugin", "parameters", "serverName")); got != fxServerName {
		t.Fatalf("externalClusters[0].plugin.parameters.serverName = %q, want the captured %q", got, fxServerName)
	}
	if got := str(field(origin, "plugin", "parameters", "barmanObjectName")); got != fxObjectStore {
		t.Fatalf("externalClusters[0].plugin.parameters.barmanObjectName = %q, want %q", got, fxObjectStore)
	}
	if got := len(mapOf(field(origin, "plugin", "parameters"))); got != 2 {
		t.Fatalf("the origin's plugin parameters hold %d entries, want barmanObjectName and serverName", got)
	}
	if got := str(spec["imageName"]); got != fxDatabaseImage {
		t.Fatalf("spec.imageName = %q, want the image the Cluster ran, digest included", got)
	}
}

func TestRecoveryClusterKeepsWhatARecoveryNeeds(t *testing.T) {
	captured := capturedCluster(t)
	rc, err := RecoveryCluster(captured, fxObjectStore, fxServerName, "")
	if err != nil {
		t.Fatalf("RecoveryCluster: %v", err)
	}
	if rc["apiVersion"] != "postgresql.cnpg.io/v1" || rc["kind"] != "Cluster" {
		t.Fatalf("apiVersion %v, kind %v; want a postgresql.cnpg.io/v1 Cluster", rc["apiVersion"], rc["kind"])
	}
	if want := map[string]any{"name": "memql-db", "namespace": fxAppNS}; !reflect.DeepEqual(rc["metadata"], want) {
		t.Fatalf("metadata = %v, want the name and namespace alone (the old UID annotation names the old Cluster)", rc["metadata"])
	}

	spec, capturedSpec := mapOf(rc["spec"]), mapOf(captured["spec"])
	for _, k := range recoveryKeptFields {
		if _, ok := capturedSpec[k]; !ok {
			t.Fatalf("the fixture has no spec.%s to keep", k)
		}
		if !reflect.DeepEqual(spec[k], capturedSpec[k]) {
			t.Errorf("spec.%s differs from the Cluster as it ran", k)
		}
	}
	want := append(slices.Clone(recoveryKeptFields), "bootstrap", "externalClusters", "plugins")
	if got := slices.Sorted(maps.Keys(spec)); !slices.Equal(got, slices.Sorted(slices.Values(want))) {
		t.Fatalf("spec holds %v, want %v: every other field is dropped", got, slices.Sorted(slices.Values(want)))
	}

	// The recovered owner keeps the password the DSNs carry: database, owner
	// and secret come from the captured bootstrap.
	recovery := mapOf(field(spec, "bootstrap", "recovery"))
	if str(recovery["database"]) != "memql" || str(recovery["owner"]) != "memql" ||
		str(field(recovery, "secret", "name")) != "memql-db-app-creds" {
		t.Fatalf("bootstrap.recovery = %v, want the initdb's database, owner and secret", recovery)
	}
	if got := slices.Sorted(maps.Keys(recovery)); !slices.Equal(got, []string{"database", "owner", "secret", "source"}) {
		t.Fatalf("bootstrap.recovery holds %v; nothing else of initdb belongs to a recovery", got)
	}

	// The captured object is left as it was, and the result shares none of it.
	if !reflect.DeepEqual(captured, capturedCluster(t)) {
		t.Fatal("RecoveryCluster changed the captured Cluster")
	}
	mapOf(spec["storage"])["size"] = "1Gi"
	if str(field(captured, "spec", "storage", "size")) != "64Gi" {
		t.Fatal("the recovery Cluster shares a map with the captured one")
	}
}

// A Cluster bootstrapped by a recovery (an earlier restore) or by
// pg_basebackup names the same three fields there; the owner's credentials
// come from whichever form it was created with.
func TestRecoveryClusterCredentialsFromAnyBootstrapForm(t *testing.T) {
	for _, form := range []string{"recovery", "pg_basebackup"} {
		captured := capturedCluster(t)
		bootstrap := map[string]any{"source": "earlier", "database": "app2", "owner": "owner2", "secret": map[string]any{"name": "creds2"}}
		mapOf(captured["spec"])["bootstrap"] = map[string]any{form: bootstrap}
		rc, err := RecoveryCluster(captured, fxObjectStore, fxServerName, "")
		if err != nil {
			t.Fatalf("%s: RecoveryCluster: %v", form, err)
		}
		recovery := mapOf(field(rc, "spec", "bootstrap", "recovery"))
		if str(recovery["source"]) != "origin" || str(recovery["database"]) != "app2" ||
			str(recovery["owner"]) != "owner2" || str(field(recovery, "secret", "name")) != "creds2" {
			t.Fatalf("%s: bootstrap.recovery = %v, want source origin and that form's database, owner and secret", form, recovery)
		}
	}

	// No bootstrap at all: CNPG's defaults, and nothing copied.
	captured := capturedCluster(t)
	delete(mapOf(captured["spec"]), "bootstrap")
	rc, err := RecoveryCluster(captured, fxObjectStore, fxServerName, "")
	if err != nil {
		t.Fatalf("RecoveryCluster: %v", err)
	}
	if got := mapOf(field(rc, "spec", "bootstrap", "recovery")); !reflect.DeepEqual(got, map[string]any{"source": "origin"}) {
		t.Fatalf("bootstrap.recovery = %v, want source origin alone", got)
	}
}

func TestRecoveryClusterTargetTime(t *testing.T) {
	captured := capturedCluster(t)
	for _, at := range []string{"2026-11-25T02:30:00Z", "2026-11-25T03:30:00.25+01:00"} {
		rc, err := RecoveryCluster(captured, fxObjectStore, fxServerName, at)
		if err != nil {
			t.Fatalf("%s: RecoveryCluster: %v", at, err)
		}
		target := mapOf(field(rc, "spec", "bootstrap", "recovery", "recoveryTarget"))
		if !reflect.DeepEqual(target, map[string]any{"targetTime": at}) {
			t.Fatalf("recoveryTarget = %v, want targetTime %s alone, as given", target, at)
		}
	}
	for _, bad := range []string{"yesterday", "2026-11-24 01:15:00", "2026-11-24T01:15:00", "fx-target-6d1e"} {
		_, err := RecoveryCluster(captured, fxObjectStore, fxServerName, bad)
		if err == nil {
			t.Fatalf("RecoveryCluster accepted target time %q", bad)
		}
		if strings.Contains(err.Error(), bad) {
			t.Fatalf("the refusal of target time %q quotes it", bad)
		}
	}

	// Through open: the written recovery Cluster stops at the given time.
	_, file := fxBundle(t)
	out := filepath.Join(t.TempDir(), "out")
	if _, err := OpenToDir(file, fxMasterKey, OpenOptions{OutDir: out, TargetTime: "2026-11-25T02:30:00Z"}); err != nil {
		t.Fatalf("OpenToDir: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(out, "database", fxAppNS, "memql-db", "recovery-cluster.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var written map[string]any
	if err := yaml.Unmarshal(b, &written); err != nil {
		t.Fatalf("recovery-cluster.yaml does not parse: %v", err)
	}
	if got := str(field(written, "spec", "bootstrap", "recovery", "recoveryTarget", "targetTime")); got != "2026-11-25T02:30:00Z" {
		t.Fatalf("the written recoveryTarget.targetTime = %q", got)
	}

	// A target time that is not RFC 3339 is a bad flag, before anything opens.
	parent := t.TempDir()
	_, err = OpenToDir(file, fxMasterKey, OpenOptions{OutDir: filepath.Join(parent, "out"), TargetTime: "fx-target-6d1e"})
	var fe *FlagError
	if !errors.As(err, &fe) || fe.Flag != "target-time" {
		t.Fatalf("a bad target time: %v, want a *FlagError naming target-time", err)
	}
	if strings.Contains(err.Error(), "fx-target-6d1e") {
		t.Fatal("the refusal quotes the target time")
	}
	requireEmptyDir(t, parent)
}

func TestRecoveryClusterRefusesWhatCannotBeRecovered(t *testing.T) {
	notNamed := capturedCluster(t)
	delete(mapOf(notNamed["metadata"]), "name")
	notACluster := capturedCluster(t)
	notACluster["kind"] = "ConfigMap"
	otherGroup := capturedCluster(t)
	otherGroup["apiVersion"] = "example.test/v1"
	for _, tc := range []struct {
		name                    string
		captured                map[string]any
		objectStore, serverName string
	}{
		{"nothing", nil, fxObjectStore, fxServerName},
		{"no name", notNamed, fxObjectStore, fxServerName},
		{"not a Cluster", notACluster, fxObjectStore, fxServerName},
		{"another group's Cluster", otherGroup, fxObjectStore, fxServerName},
		{"no ObjectStore", capturedCluster(t), "", fxServerName},
		{"an ObjectStore that is not a name", capturedCluster(t), "Bad_Name", fxServerName},
		{"no server name", capturedCluster(t), fxObjectStore, ""},
	} {
		if _, err := RecoveryCluster(tc.captured, tc.objectStore, tc.serverName, ""); err == nil {
			t.Errorf("%s: RecoveryCluster accepted it", tc.name)
		}
	}
}

// The design record's test: no file open writes for a restore to apply names
// the captured server name as an archiver. The one file that does is the
// reference copy of the Cluster as it ran, kept for reading (section 7,
// reference/), which RESTORE.md and its own first line say never to apply.
// Every manifest open writes is walked, the reference copies included, so a
// generated or applied file that archives into the old server name, or a
// reference copy that lost its archiver, fails here.
func TestRecoveryClusterNeverArchivesIntoTheOldServerName(t *testing.T) {
	_, file := fxBundle(t)
	out := filepath.Join(t.TempDir(), "out")
	if _, err := OpenToDir(file, fxMasterKey, OpenOptions{OutDir: out}); err != nil {
		t.Fatalf("OpenToDir: %v", err)
	}
	var archiving []string
	manifests := 0
	for _, rel := range openedFiles(t, out) {
		if !strings.HasSuffix(rel, ".yaml") {
			continue // RESTORE.md is prose, manifest.json holds no object
		}
		manifests++
		obj := decodeOpenedManifest(t, out, rel)
		if archivesInto(obj, fxServerName) {
			archiving = append(archiving, rel)
		}
	}
	if manifests < 20 {
		t.Fatalf("walked %d manifests; the tree should hold every Secret, object and database file", manifests)
	}
	if want := []string{"reference/postgresql.cnpg.io/cluster/memql/memql-db.yaml"}; !slices.Equal(archiving, want) {
		t.Fatalf("files naming %s as a WAL archiver: %v, want only %v", fxServerName, archiving, want)
	}
	ref, err := os.ReadFile(filepath.Join(out, "reference", "postgresql.cnpg.io", "cluster", fxAppNS, "memql-db.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(ref), "# ") || !strings.Contains(strings.SplitN(string(ref), "\n", 2)[0], "never apply") {
		t.Fatal("the reference copy of the Cluster does not open with the line that says never to apply it")
	}
}

// archivesInto says whether obj, anywhere in it, holds a plugins entry that is
// a WAL archiver writing under server name: its parameters.serverName, or,
// when that is absent, the name of the Cluster it belongs to (the plugin's
// default).
func archivesInto(obj any, server string) bool {
	var walk func(v any, clusterName string) bool
	walk = func(v any, clusterName string) bool {
		switch x := v.(type) {
		case map[string]any:
			if n := str(field(x, "metadata", "name")); n != "" {
				clusterName = n
			}
			for _, p := range listOf(x["plugins"]) {
				plugin := mapOf(p)
				if archiver, _ := plugin["isWALArchiver"].(bool); !archiver {
					continue
				}
				name := str(field(plugin, "parameters", "serverName"))
				if name == "" {
					name = clusterName
				}
				if name == server {
					return true
				}
			}
			for _, e := range x {
				if walk(e, clusterName) {
					return true
				}
			}
		case []any:
			for _, e := range x {
				if walk(e, clusterName) {
					return true
				}
			}
		}
		return false
	}
	return walk(obj, "")
}
