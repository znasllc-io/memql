package recoverybundle

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/znasllc-io/memql/component/deploycontrol"
)

// Every value below is synthetic, named after nothing real.
var (
	fxDatabasePassword = "fx-database-password-6c1d"
	fxMediaValue       = []byte{0x00, 0x9f, 0xff, 'm', 0x80, 0x01} // not UTF-8
	fxTLSKey           = "fx-tls-private-key-2b7e"
	fxArgoSecret       = "fx-argocd-server-secret-41a0"
	fxRepoToken        = "fx-repository-token-d93f"
	fxMintedToken      = "fx-minted-sa-token-0e55"
	fxCAKey            = "fx-db-ca-private-key-7a2c"
	fxKubeSystemValue  = "fx-kube-system-signing-key-93be" // in a namespace nobody captures
)

// fxValues is every Secret value the collect fixture holds.
func fxValues() [][]byte {
	return [][]byte{
		[]byte(fxDatabasePassword), fxMediaValue, []byte(fxTLSKey), []byte(fxArgoSecret),
		[]byte(fxRepoToken), []byte(fxMintedToken), []byte(fxCAKey), []byte(fxKubeSystemValue),
	}
}

const (
	fxAppNS    = "memql"
	fxGitOpsNS = "argocd"
)

var fxMasterKey = keyHexFrom(0x31)

// fxMeta builds metadata carrying every field the API server owns, so a test
// can see them stripped. extra is merged in; its annotations join the
// last-applied one.
func fxMeta(ns, name string, extra map[string]any) map[string]any {
	m := map[string]any{
		"name": name, "uid": "uid-" + name, "resourceVersion": "4711", "generation": 3,
		"creationTimestamp": "2026-11-01T00:00:00Z", "selfLink": "/self/" + name,
		"managedFields": []any{map[string]any{"manager": "kubectl-client-side-apply"}},
		"annotations":   map[string]any{"kubectl.kubernetes.io/last-applied-configuration": `{"spec":{}}`},
	}
	if ns != "" {
		m["namespace"] = ns
	}
	for k, v := range extra {
		if k == "annotations" {
			for ak, av := range v.(map[string]any) {
				m["annotations"].(map[string]any)[ak] = av
			}
			continue
		}
		m[k] = v
	}
	return m
}

func fxSecret(ns, name, typ string, data map[string][]byte, extra map[string]any) map[string]any {
	enc := map[string]any{}
	for k, v := range data {
		enc[k] = base64.StdEncoding.EncodeToString(v)
	}
	return map[string]any{"metadata": fxMeta(ns, name, extra), "type": typ, "data": enc}
}

func owner(kind, name string) map[string]any {
	return map[string]any{"ownerReferences": []any{map[string]any{
		"apiVersion": "x/v1", "kind": kind, "name": name, "uid": "uid-owner", "controller": true,
	}}}
}

// newCollectFixture serves an installation in two namespaces with every kind
// the bundle captures, an inventory, and the master key in memql-secrets with
// a trailing newline (how a key pasted into a vault often arrives).
func newCollectFixture(t *testing.T) *fakeAPI {
	t.Helper()
	f := newFakeAPI(t)
	for g, v := range map[string]string{
		groupExternalSecrets: "v1", groupCNPG: "v1", groupBarman: "v1", groupArgo: "v1alpha1",
		"cert-manager.io": "v1", "networking.k8s.io": "v1", "apps": "v1", "batch": "v1",
	} {
		f.serveGroup(g, v)
	}
	for _, k := range capturedKinds {
		f.serveKind(k.Group, k.Plural, k.Namespaced)
	}
	f.serveKind("", "secrets", true)
	f.serveKind("", "configmaps", true)
	f.serveKind("", "nodes", false)
	for _, p := range []string{"deployments", "statefulsets", "daemonsets"} {
		f.serveKind("apps", p, true)
	}
	f.serveKind("batch", "cronjobs", true)

	f.answerJSON("/version", map[string]any{"major": "1", "minor": "32", "gitVersion": "v1.32.2"})
	for _, ns := range []string{fxAppNS, fxGitOpsNS} {
		f.put("", "namespaces", map[string]any{
			"metadata": fxMeta("", ns, map[string]any{"labels": map[string]any{"kubernetes.io/metadata.name": ns}}),
			"spec":     map[string]any{"finalizers": []any{"kubernetes"}},
			"status":   map[string]any{"phase": "Active"},
		})
	}
	f.put("", "configmaps", map[string]any{
		"metadata": fxMeta(fxAppNS, "memql-domain", nil),
		"data":     map[string]any{"MEMQL_DOMAIN": "example.test"},
	})

	// Secrets: two kept classes and two left out in the first namespace, two
	// cluster-only ones in the second.
	f.put("", "secrets", fxSecret(fxAppNS, "memql-secrets", "Opaque", map[string][]byte{
		"MEMQL_MASTER_KEY":  []byte(fxMasterKey + "\n"),
		"DATABASE_PASSWORD": []byte(fxDatabasePassword),
	}, owner("ExternalSecret", "memql-secrets")))
	f.put("", "secrets", fxSecret(fxAppNS, "memql-calls-media", "Opaque", map[string][]byte{
		"key": fxMediaValue, "empty": {},
	}, nil))
	f.put("", "secrets", fxSecret(fxAppNS, "custom-domain-tls", "kubernetes.io/tls", map[string][]byte{
		"tls.key": []byte(fxTLSKey),
	}, map[string]any{"annotations": map[string]any{"cert-manager.io/certificate-name": "custom-domain"}}))
	f.put("", "secrets", fxSecret(fxAppNS, "default-token-x7k2p", "kubernetes.io/service-account-token", map[string][]byte{
		"token": []byte(fxMintedToken),
	}, nil))
	f.put("", "secrets", fxSecret(fxAppNS, "memql-db-ca", "Opaque", map[string][]byte{
		"ca.key": []byte(fxCAKey),
	}, owner("Cluster", "memql-db")))
	f.put("", "secrets", fxSecret(fxGitOpsNS, "argocd-secret", "Opaque", map[string][]byte{
		"server.secretkey": []byte(fxArgoSecret),
	}, nil))
	f.put("", "secrets", fxSecret(fxGitOpsNS, "repo-instance", "Opaque", map[string][]byte{
		"password": []byte(fxRepoToken),
	}, map[string]any{"labels": map[string]any{"argocd.argoproj.io/secret-type": "repository"}}))
	// A namespace the bundle does not capture: never read.
	f.put("", "secrets", fxSecret("kube-system", "bootstrap-signer", "Opaque", map[string][]byte{
		"key": []byte(fxKubeSystemValue),
	}, nil))

	// external-secrets.io
	f.put(groupExternalSecrets, "externalsecrets", map[string]any{
		"apiVersion": "external-secrets.io/v1", "kind": "ExternalSecret",
		"metadata": fxMeta(fxAppNS, "memql-secrets", nil),
		"spec": map[string]any{
			"secretStoreRef": map[string]any{"name": "vault", "kind": "SecretStore"},
			"target":         map[string]any{"name": "memql-secrets", "creationPolicy": "Owner"},
			"data": []any{
				map[string]any{"secretKey": "DATABASE_PASSWORD", "remoteRef": map[string]any{"key": "vault-database-password"}},
				map[string]any{"secretKey": "MEMQL_MASTER_KEY", "remoteRef": map[string]any{"key": "vault-master-key"}},
			},
		},
		"status": map[string]any{"refreshTime": "2026-11-25T03:00:00Z"},
	})
	f.put(groupExternalSecrets, "secretstores", map[string]any{
		"apiVersion": "external-secrets.io/v1", "kind": "SecretStore",
		"metadata": fxMeta(fxAppNS, "vault", nil),
		"spec":     map[string]any{"provider": map[string]any{"azurekv": map[string]any{"vaultUrl": "https://vault.example.test"}}},
	})
	f.put(groupExternalSecrets, "clustersecretstores", map[string]any{
		"apiVersion": "external-secrets.io/v1", "kind": "ClusterSecretStore",
		"metadata": fxMeta("", "cluster-vault", nil),
		"spec":     map[string]any{"provider": map[string]any{"fake": map[string]any{}}},
	})

	// postgresql.cnpg.io and barmancloud.cnpg.io
	f.put(groupCNPG, "clusters", map[string]any{
		"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster",
		"metadata": fxMeta(fxAppNS, "memql-db", nil),
		"spec": map[string]any{"instances": 2, "plugins": []any{map[string]any{
			"name": "barman-cloud.cloudnative-pg.io", "isWALArchiver": true,
			"parameters": map[string]any{"barmanObjectName": "db-backups", "serverName": "memql-db-gen2"},
		}}},
		"status": map[string]any{"phase": "Cluster in healthy state"},
	})
	f.put(groupCNPG, "scheduledbackups", map[string]any{
		"apiVersion": "postgresql.cnpg.io/v1", "kind": "ScheduledBackup",
		"metadata": fxMeta(fxAppNS, "memql-db-nightly", nil),
		"spec":     map[string]any{"cluster": map[string]any{"name": "memql-db"}, "schedule": "0 0 3 * * *"},
		"status":   map[string]any{"lastScheduleTime": "2026-11-25T03:00:00Z"},
	})
	for _, day := range []string{"22", "23", "24", "25"} {
		meta := fxMeta(fxAppNS, "memql-db-nightly-202611"+day+"030000", map[string]any{
			"labels": map[string]any{"cnpg.io/scheduled-backup": "memql-db-nightly"},
		})
		meta["creationTimestamp"] = "2026-11-" + day + "T03:00:01Z"
		f.put(groupCNPG, "backups", map[string]any{
			"apiVersion": "postgresql.cnpg.io/v1", "kind": "Backup", "metadata": meta,
			"spec":   map[string]any{"cluster": map[string]any{"name": "memql-db"}, "method": "plugin"},
			"status": map[string]any{"phase": "completed", "backupId": "202611" + day + "T030006"},
		})
	}
	f.put(groupBarman, "objectstores", map[string]any{
		"apiVersion": "barmancloud.cnpg.io/v1", "kind": "ObjectStore",
		"metadata": fxMeta(fxAppNS, "db-backups", nil),
		"spec": map[string]any{"retentionPolicy": "30d", "configuration": map[string]any{
			"destinationPath": "https://backupaccount.blob.core.windows.net/db-backups/",
		}},
		"status": map[string]any{"serverRecoveryWindow": map[string]any{
			"memql-db-gen2": map[string]any{"firstRecoverabilityPoint": "2026-10-26T03:00:06Z"},
		}},
	})

	// argoproj.io: the Application carries the pins and an operation in flight.
	f.put(groupArgo, "applications", map[string]any{
		"apiVersion": "argoproj.io/v1alpha1", "kind": "Application",
		"metadata": fxMeta(fxGitOpsNS, "memql", nil),
		"spec": map[string]any{"project": "memql", "source": map[string]any{
			"repoURL": "https://git.example.test/instance.git", "path": "deploy/k8s/instance", "targetRevision": "main",
		}},
		"operation": map[string]any{"sync": map[string]any{"revision": "main"}},
		"status": map[string]any{
			"sync":    map[string]any{"status": "Synced", "revision": "0123456789abcdef"},
			"summary": map[string]any{"images": []any{"registry.example.test/memql-bff@sha256:aa", "registry.example.test/memql-agent@sha256:bb"}},
		},
	})
	f.put(groupArgo, "appprojects", map[string]any{
		"apiVersion": "argoproj.io/v1alpha1", "kind": "AppProject",
		"metadata": fxMeta(fxGitOpsNS, "memql", nil),
		"spec":     map[string]any{"sourceRepos": []any{"*"}},
	})

	// cert-manager.io and networking.k8s.io
	f.put("cert-manager.io", "clusterissuers", map[string]any{
		"apiVersion": "cert-manager.io/v1", "kind": "ClusterIssuer",
		"metadata": fxMeta("", "letsencrypt", nil),
		"spec":     map[string]any{"acme": map[string]any{"server": "https://acme.example.test/directory"}},
	})
	f.put("cert-manager.io", "certificates", map[string]any{
		"apiVersion": "cert-manager.io/v1", "kind": "Certificate",
		"metadata": fxMeta(fxAppNS, "custom-domain", nil),
		"spec":     map[string]any{"secretName": "custom-domain-tls", "dnsNames": []any{"shop.example.test"}},
		"status":   map[string]any{"notAfter": "2027-02-01T00:00:00Z"},
	})
	f.put("networking.k8s.io", "ingresses", map[string]any{
		"metadata": fxMeta(fxAppNS, "api-front-door", nil),
		"spec":     map[string]any{"rules": []any{map[string]any{"host": "api.example.test"}}},
		"status":   map[string]any{"loadBalancer": map[string]any{}},
	})

	// core ServiceAccounts: the workload identity client id is what a restore
	// checklist lists.
	f.put("", "serviceaccounts", map[string]any{"metadata": fxMeta(fxAppNS, "memql-recovery-bundle", map[string]any{
		"annotations": map[string]any{"azure.workload.identity/client-id": "00000000-0000-0000-0000-00000000000a"},
	})})
	f.put("", "serviceaccounts", map[string]any{"metadata": fxMeta(fxGitOpsNS, "argocd-server", nil)})

	// Inventory.
	f.put("", "nodes", map[string]any{
		"metadata": fxMeta("", "node-b", map[string]any{"labels": map[string]any{
			"agentpool": "builds", "node.kubernetes.io/instance-type": "Standard_E8as",
			"topology.kubernetes.io/zone": "zone-2",
		}}),
		"status": map[string]any{"nodeInfo": map[string]any{"kubeletVersion": "v1.32.2"}},
	})
	f.put("", "nodes", map[string]any{
		"metadata": fxMeta("", "node-a", map[string]any{"labels": map[string]any{
			"kubernetes.azure.com/agentpool": "system", "agentpool": "ignored-when-the-azure-label-is-set",
			"beta.kubernetes.io/instance-type": "Standard_D4s", "failure-domain.beta.kubernetes.io/zone": "zone-1",
		}}),
		"status": map[string]any{"nodeInfo": map[string]any{"kubeletVersion": "v1.32.1"}},
	})
	podSpec := func(images ...string) map[string]any {
		var cs []any
		for _, img := range images {
			cs = append(cs, map[string]any{"name": "c", "image": img})
		}
		return map[string]any{"initContainers": []any{map[string]any{"name": "init", "image": "registry.example.test/migrate:1"}}, "containers": cs}
	}
	f.put("apps", "deployments", map[string]any{
		"metadata": fxMeta(fxAppNS, "bff", nil),
		"spec": map[string]any{"replicas": 2, "template": map[string]any{"spec": podSpec(
			"registry.example.test/memql-bff@sha256:aa", "registry.example.test/migrate:1")}},
	})
	f.put("apps", "deployments", map[string]any{
		"metadata": fxMeta(fxGitOpsNS, "argocd-server", nil),
		"spec": map[string]any{"replicas": 1, "template": map[string]any{"spec": map[string]any{
			"containers": []any{map[string]any{"name": "s", "image": "quay.example.test/argocd:v3.1.0"}}}}},
	})
	f.put("apps", "statefulsets", map[string]any{
		"metadata": fxMeta(fxAppNS, "redis", nil),
		"spec": map[string]any{"replicas": 1, "template": map[string]any{"spec": map[string]any{
			"containers": []any{map[string]any{"name": "r", "image": "registry.example.test/redis:7"}}}}},
	})
	f.put("apps", "daemonsets", map[string]any{
		"metadata": fxMeta("kube-system", "node-agent", nil),
		"spec": map[string]any{"template": map[string]any{"spec": map[string]any{
			"containers": []any{map[string]any{"name": "a", "image": "registry.example.test/agent:2"}}}}},
	})
	f.put("batch", "cronjobs", map[string]any{
		"metadata": fxMeta(fxAppNS, "memql-recovery-bundle", nil),
		"spec": map[string]any{"jobTemplate": map[string]any{"spec": map[string]any{"template": map[string]any{
			"spec": map[string]any{"containers": []any{map[string]any{"name": "seal", "image": "registry.example.test/memql-bff@sha256:aa"}}}}}}},
	})
	return f
}

func fxOptions() CollectOptions {
	return CollectOptions{
		Namespaces:    []string{fxAppNS, fxGitOpsNS},
		MasterKey:     SecretKeyRef{Namespace: fxAppNS, Secret: "memql-secrets", Key: "MEMQL_MASTER_KEY"},
		EngineVersion: "0.31.99-test",
		Logger:        slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
	}
}

type objectID struct{ Group, Kind, Namespace, Name string }

func TestCollectReadsSecretsObjectsAndInventory(t *testing.T) {
	f := newCollectFixture(t)
	p, key, err := Collect(context.Background(), f.api(), fxOptions())
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if key != fxMasterKey {
		t.Fatal("Collect did not return the master key it read, trimmed")
	}
	if p.Format != 1 || p.EngineVersion != "0.31.99-test" {
		t.Fatalf("format %d, engine version %q", p.Format, p.EngineVersion)
	}
	if want := (Installation{Namespace: fxAppNS, Domain: "example.test", KubernetesVersion: "v1.32.2"}); p.Installation != want {
		t.Fatalf("installation = %+v, want %+v", p.Installation, want)
	}

	// Secrets: five kept, two left out, sorted, the master key withheld.
	var kept []string
	for _, s := range p.Secrets {
		kept = append(kept, s.Namespace+"/"+s.Name+":"+string(s.Class))
	}
	wantKept := []string{
		"argocd/argocd-secret:cluster-only", "argocd/repo-instance:cluster-only",
		"memql/custom-domain-tls:certificate", "memql/memql-calls-media:cluster-only",
		"memql/memql-secrets:key-vault",
	}
	if !slices.Equal(kept, wantKept) {
		t.Fatalf("kept = %v, want %v", kept, wantKept)
	}
	wantLeft := []LeftOutSecret{
		{Namespace: fxAppNS, Name: "default-token-x7k2p", Reason: "minted-by-the-cluster"},
		{Namespace: fxAppNS, Name: "memql-db-ca", Reason: "recreated-by-its-owner:Cluster/memql-db"},
	}
	if !reflect.DeepEqual(p.LeftOut, wantLeft) {
		t.Fatalf("left out = %+v, want %+v", p.LeftOut, wantLeft)
	}
	secret := func(ns, name string) SecretEntry {
		for _, s := range p.Secrets {
			if s.Namespace == ns && s.Name == name {
				return s
			}
		}
		t.Fatalf("no Secret %s/%s", ns, name)
		return SecretEntry{}
	}
	ms := secret(fxAppNS, "memql-secrets")
	if _, ok := ms.Data["MEMQL_MASTER_KEY"]; ok {
		t.Fatal("the master key's value is still in memql-secrets")
	}
	if string(ms.Data["DATABASE_PASSWORD"]) != fxDatabasePassword {
		t.Fatal("DATABASE_PASSWORD is not the value the API held")
	}
	if got := ms.Keys["DATABASE_PASSWORD"]; got.VaultEntry != "vault-database-password" || got.ExternalSecret != "memql-secrets" {
		t.Fatalf("DATABASE_PASSWORD source = %+v", got)
	}
	media := secret(fxAppNS, "memql-calls-media")
	if !bytes.Equal(media.Data["key"], fxMediaValue) {
		t.Fatal("a binary value did not come through byte for byte")
	}
	if v, ok := media.Data["empty"]; !ok || len(v) != 0 {
		t.Fatal("an empty value did not come through as an empty value")
	}
	if _, ok := secret(fxAppNS, "custom-domain-tls").Annotations[lastApplied]; ok {
		t.Fatal("a Secret kept the last-applied annotation")
	}
	wantWithheld := []WithheldPlace{{Namespace: fxAppNS, Secret: "memql-secrets", Key: "MEMQL_MASTER_KEY", Suffix: []byte("\n"), Form: "hex-lower"}}
	if !reflect.DeepEqual(p.MasterKey.Withheld, wantWithheld) {
		t.Fatal("withheld places differ from the one hex-lower place with a trailing newline")
	}
	if fp, _ := KeyFingerprintOf(fxMasterKey); p.MasterKey.Fingerprint != fp {
		t.Fatalf("master key fingerprint %q, want %q", p.MasterKey.Fingerprint, fp)
	}

	// Objects: exactly these, in group, kind, namespace, name order.
	var ids []objectID
	for _, o := range p.Objects {
		ids = append(ids, objectID{o.Group, o.Kind, o.Namespace, o.Name})
	}
	wantIDs := []objectID{
		{"", "Namespace", "", "argocd"}, {"", "Namespace", "", "memql"},
		{"", "ServiceAccount", "argocd", "argocd-server"}, {"", "ServiceAccount", "memql", "memql-recovery-bundle"},
		{"argoproj.io", "AppProject", "argocd", "memql"}, {"argoproj.io", "Application", "argocd", "memql"},
		{"barmancloud.cnpg.io", "ObjectStore", "memql", "db-backups"},
		{"cert-manager.io", "Certificate", "memql", "custom-domain"}, {"cert-manager.io", "ClusterIssuer", "", "letsencrypt"},
		{"external-secrets.io", "ClusterSecretStore", "", "cluster-vault"},
		{"external-secrets.io", "ExternalSecret", "memql", "memql-secrets"},
		{"external-secrets.io", "SecretStore", "memql", "vault"},
		{"networking.k8s.io", "Ingress", "memql", "api-front-door"},
		{"postgresql.cnpg.io", "Backup", "memql", "memql-db-nightly-20261123030000"},
		{"postgresql.cnpg.io", "Backup", "memql", "memql-db-nightly-20261124030000"},
		{"postgresql.cnpg.io", "Backup", "memql", "memql-db-nightly-20261125030000"},
		{"postgresql.cnpg.io", "Cluster", "memql", "memql-db"},
		{"postgresql.cnpg.io", "ScheduledBackup", "memql", "memql-db-nightly"},
	}
	if !slices.Equal(ids, wantIDs) {
		t.Fatalf("objects =\n%v\nwant\n%v", ids, wantIDs)
	}
	wantSet := map[string]ObjectSet{
		"Namespace": SetApply, "ServiceAccount": SetReference, "AppProject": SetApply, "Application": SetApply,
		"ObjectStore": SetReference, "Certificate": SetReference, "ClusterIssuer": SetApply,
		"ClusterSecretStore": SetApply, "ExternalSecret": SetApply, "SecretStore": SetApply,
		"Ingress": SetReference, "Backup": SetReference, "Cluster": SetReference, "ScheduledBackup": SetReference,
	}
	keepsStatus := map[string]bool{"Backup": true, "ObjectStore": true}
	for _, o := range p.Objects {
		if o.Set != wantSet[o.Kind] {
			t.Errorf("%s set %q, want %q", o.Kind, o.Set, wantSet[o.Kind])
		}
		if gv := groupVersion(o.Group, o.Version); o.Object["apiVersion"] != gv || o.Object["kind"] != o.Kind {
			t.Errorf("%s %s: apiVersion %v kind %v, want %s %s", o.Kind, o.Name, o.Object["apiVersion"], o.Object["kind"], gv, o.Kind)
		}
		meta, _ := o.Object["metadata"].(map[string]any)
		for _, k := range []string{"uid", "resourceVersion", "generation", "creationTimestamp", "managedFields", "selfLink", "ownerReferences"} {
			if _, ok := meta[k]; ok {
				t.Errorf("%s %s kept metadata.%s", o.Kind, o.Name, k)
			}
		}
		if ann, _ := meta["annotations"].(map[string]any); ann[lastApplied] != nil {
			t.Errorf("%s %s kept the last-applied annotation", o.Kind, o.Name)
		}
		if _, ok := o.Object["status"]; ok != keepsStatus[o.Kind] {
			t.Errorf("%s %s: status kept = %v", o.Kind, o.Name, ok)
		}
		if fp, _ := ObjectFingerprint(o.Object); fp != o.Fingerprint {
			t.Errorf("%s %s: fingerprint does not match its object", o.Kind, o.Name)
		}
		if o.Kind == "Application" {
			if _, ok := o.Object["operation"]; ok {
				t.Error("the Application kept its in-flight operation, which a restore would start as a sync")
			}
		}
	}

	// Inventory.
	wantNodes := []NodeInfo{
		{Name: "node-a", Pool: "system", InstanceType: "Standard_D4s", Zone: "zone-1", Kubelet: "v1.32.1"},
		{Name: "node-b", Pool: "builds", InstanceType: "Standard_E8as", Zone: "zone-2", Kubelet: "v1.32.2"},
	}
	if !reflect.DeepEqual(p.Inventory.Nodes, wantNodes) {
		t.Fatalf("nodes = %+v", p.Inventory.Nodes)
	}
	two, one := 2, 1
	wantWorkloads := []WorkloadInfo{
		{Namespace: "argocd", Kind: "Deployment", Name: "argocd-server", Replicas: &one, Images: []string{"quay.example.test/argocd:v3.1.0"}},
		{Namespace: "kube-system", Kind: "DaemonSet", Name: "node-agent", Images: []string{"registry.example.test/agent:2"}},
		{Namespace: "memql", Kind: "CronJob", Name: "memql-recovery-bundle", Images: []string{"registry.example.test/memql-bff@sha256:aa"}},
		{Namespace: "memql", Kind: "Deployment", Name: "bff", Replicas: &two, Images: []string{"registry.example.test/migrate:1", "registry.example.test/memql-bff@sha256:aa"}},
		{Namespace: "memql", Kind: "StatefulSet", Name: "redis", Replicas: &one, Images: []string{"registry.example.test/redis:7"}},
	}
	if !reflect.DeepEqual(p.Inventory.Workloads, wantWorkloads) {
		t.Fatalf("workloads = %+v", p.Inventory.Workloads)
	}
	wantPins := []AppPin{{
		Namespace: "argocd", Name: "memql", RepoURL: "https://git.example.test/instance.git",
		Path: "deploy/k8s/instance", TargetRevision: "main", SyncedRevision: "0123456789abcdef",
		Images: []string{"registry.example.test/memql-bff@sha256:aa", "registry.example.test/memql-agent@sha256:bb"},
	}}
	if !reflect.DeepEqual(p.Inventory.Applications, wantPins) {
		t.Fatalf("applications = %+v", p.Inventory.Applications)
	}
}

func TestCollectKindNotInstalledIsRecordedNotFatal(t *testing.T) {
	f := newCollectFixture(t)
	f.dropGroup(groupExternalSecrets)
	var logs bytes.Buffer
	opts := fxOptions()
	opts.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	p, _, err := Collect(context.Background(), f.api(), opts)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	for _, o := range p.Objects {
		if o.Group == groupExternalSecrets {
			t.Fatalf("captured %s %s from a group that is not installed", o.Kind, o.Name)
		}
	}
	for _, r := range f.requested() {
		if strings.Contains(r, "/apis/external-secrets.io/") {
			t.Fatalf("listed a kind of a group that is not installed: %s", r)
		}
	}
	// The Secret its ExternalSecret owns is still the vault's copy, just with
	// no per-key sources to record.
	for _, s := range p.Secrets {
		if s.Name == "memql-secrets" && s.Class != ClassKeyVault {
			t.Fatalf("memql-secrets class %q, want key-vault", s.Class)
		}
	}
	if !strings.Contains(logs.String(), "ExternalSecret") {
		t.Fatal("the absent kind was not recorded in the log")
	}
}

func TestCollectKindServedByNoListIsAbsent(t *testing.T) {
	// The group exists (Argo Rollouts installs argoproj.io) but Argo CD's
	// kinds are not served: a 404 on the list is absent, not a failure.
	f := newCollectFixture(t)
	for _, plural := range []string{"applications", "appprojects", "applicationsets"} {
		f.mu.Lock()
		delete(f.kinds, groupArgo+"/"+plural)
		f.mu.Unlock()
	}
	p, _, err := Collect(context.Background(), f.api(), fxOptions())
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if len(p.Inventory.Applications) != 0 {
		t.Fatalf("applications = %+v", p.Inventory.Applications)
	}
	if n := f.requestsFor("/apis/argoproj.io/v1alpha1/namespaces/argocd/applications"); n != 0 {
		t.Fatalf("listed applications again in the second namespace after a 404 (%d requests)", n)
	}
}

func requirePrerequisite(t *testing.T, p *Payload, key string, err error, mentions ...string) {
	t.Helper()
	var pe *PrerequisiteError
	if !errors.As(err, &pe) {
		t.Fatalf("error = %v, want *PrerequisiteError", err)
	}
	for _, m := range mentions {
		if !strings.Contains(pe.What, m) {
			t.Fatalf("What = %q, want it to name %q", pe.What, m)
		}
	}
	if p != nil || key != "" {
		t.Fatal("a payload or a key came back with the error")
	}
}

func TestCollectForbiddenNamespaceIsPrerequisiteError(t *testing.T) {
	f := newCollectFixture(t)
	f.answer("/api/v1/namespaces/argocd/secrets", http.StatusForbidden,
		`{"kind":"Status","code":403,"message":"secrets is forbidden: cannot list resource \"secrets\" in the namespace \"argocd\""}`)
	p, key, err := Collect(context.Background(), f.api(), fxOptions())
	requirePrerequisite(t, p, key, err, "argocd", "403")
}

func TestCollectMissingNamespaceIsPrerequisiteError(t *testing.T) {
	t.Run("the namespace does not exist", func(t *testing.T) {
		// A real API server lists Secrets in a namespace that does not exist as
		// an empty list, so the namespace's own GET is what notices.
		f := newCollectFixture(t)
		opts := fxOptions()
		opts.Namespaces = append(opts.Namespaces, "ghost")
		p, key, err := Collect(context.Background(), f.api(), opts)
		requirePrerequisite(t, p, key, err, "ghost")
	})
	t.Run("the Secrets list answers 404", func(t *testing.T) {
		f := newCollectFixture(t)
		f.answer("/api/v1/namespaces/argocd/secrets", http.StatusNotFound, `{"kind":"Status","code":404}`)
		p, key, err := Collect(context.Background(), f.api(), fxOptions())
		requirePrerequisite(t, p, key, err, "argocd")
	})
	t.Run("the namespace may not be read", func(t *testing.T) {
		f := newCollectFixture(t)
		f.answer("/api/v1/namespaces/argocd", http.StatusForbidden, `{"kind":"Status","code":403}`)
		p, key, err := Collect(context.Background(), f.api(), fxOptions())
		requirePrerequisite(t, p, key, err, "argocd", "403")
	})
}

func TestCollectMissingMasterKeyIsPrerequisiteError(t *testing.T) {
	// notAKey is the whole refusal for a value that is not a key: the place, and
	// nothing about the value. A password named by mistake must not have even
	// its length reach stderr, the status record and the owner's alert.
	notAKey := func(ref string) string { return ref + " is not a 64-hex-character master key" }
	other := func(key string, v []byte) func(f *fakeAPI) {
		return func(f *fakeAPI) {
			f.answerJSON("/api/v1/namespaces/memql/secrets/other", fxSecret(fxAppNS, "other", "Opaque", map[string][]byte{key: v}, nil))
		}
	}
	cases := []struct {
		name     string
		mutate   func(f *fakeAPI)
		ref      SecretKeyRef
		mentions []string
		exactly  string
	}{
		{name: "no such Secret", ref: SecretKeyRef{fxAppNS, "no-such-secret", "MEMQL_MASTER_KEY"}, mentions: []string{"memql/no-such-secret"}},
		{name: "no such key", ref: SecretKeyRef{fxAppNS, "memql-secrets", "NO_SUCH_KEY"}, mentions: []string{"memql/memql-secrets", "NO_SUCH_KEY"}},
		{name: "a password", ref: SecretKeyRef{fxAppNS, "memql-secrets", "DATABASE_PASSWORD"},
			exactly: notAKey("memql/memql-secrets/DATABASE_PASSWORD")},
		{name: "64 characters, not hex", ref: SecretKeyRef{fxAppNS, "other", "K"},
			mutate: other("K", []byte(strings.Repeat("z", 64))), exactly: notAKey("memql/other/K")},
		{name: "empty", ref: SecretKeyRef{fxAppNS, "other", "K"},
			mutate: other("K", nil), exactly: notAKey("memql/other/K")},
		{name: "forbidden", ref: SecretKeyRef{fxAppNS, "memql-secrets", "MEMQL_MASTER_KEY"}, mentions: []string{"memql/memql-secrets", "403"},
			mutate: func(f *fakeAPI) {
				f.answer("/api/v1/namespaces/memql/secrets/memql-secrets", http.StatusForbidden, `{"kind":"Status","code":403}`)
			}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newCollectFixture(t)
			if tc.mutate != nil {
				tc.mutate(f)
			}
			opts := fxOptions()
			opts.MasterKey = tc.ref
			p, key, err := Collect(context.Background(), f.api(), opts)
			requirePrerequisite(t, p, key, err, tc.mentions...)
			if strings.Contains(err.Error(), fxDatabasePassword) || strings.Contains(err.Error(), fxMasterKey) {
				t.Fatal("the error carries a Secret value")
			}
			var pe *PrerequisiteError
			if errors.As(err, &pe) && tc.exactly != "" && pe.What != tc.exactly {
				t.Fatalf("What = %q, want exactly %q", pe.What, tc.exactly)
			}
		})
	}
}

func TestCollectPagesThroughContinue(t *testing.T) {
	f := newCollectFixture(t)
	f.capPages("/api/v1/namespaces/memql/secrets", 3) // five Secrets: two pages
	p, _, err := Collect(context.Background(), f.api(), fxOptions())
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	n := 0
	for _, s := range p.Secrets {
		if s.Namespace == fxAppNS {
			n++
		}
	}
	for _, l := range p.LeftOut {
		if l.Namespace == fxAppNS {
			n++
		}
	}
	if n != 5 {
		t.Fatalf("read %d of the 5 Secrets in %s", n, fxAppNS)
	}
	var pages []string
	for _, r := range f.requested() {
		if strings.HasPrefix(r, "GET /api/v1/namespaces/memql/secrets?") {
			pages = append(pages, r)
		}
	}
	// Page one ends at memql-calls-media (names in order: custom-domain-tls,
	// default-token-x7k2p, memql-calls-media, ...), which its token names.
	want := []string{
		"GET /api/v1/namespaces/memql/secrets?limit=500",
		"GET /api/v1/namespaces/memql/secrets?limit=500&continue=" + url.QueryEscape(fakeContinueToken("memql-calls-media", 3)),
	}
	if !strings.Contains(want[1], "%2B") || !strings.Contains(want[1], "%2F") || !strings.Contains(want[1], "%3D") {
		t.Fatal("the fake's token no longer needs escaping, so this proves nothing about escaping")
	}
	if !slices.Equal(pages, want) {
		t.Fatalf("pages requested = %v, want %v", pages, want)
	}
}

func TestListAllAsksAgainForLessWhenAPageIsCutAtTheReadLimit(t *testing.T) {
	// deploycontrol.ClusterAPI reads at most 8 MiB of an answer and cuts the
	// rest without saying so: the page must be asked for again, smaller.
	// 600 Secrets of 16 KiB: 500 of them pass 8 MiB, 250 do not.
	f := newFakeAPI(t)
	f.serveKind("", "secrets", true)
	value := []byte(strings.Repeat("v", 16<<10))
	for i := range 600 {
		f.put("", "secrets", fxSecret(fxAppNS, fmt.Sprintf("s-%03d", i), "Opaque", map[string][]byte{"v": value}, nil))
	}
	items, err := listAll(context.Background(), f.api(), "/api/v1/namespaces/memql/secrets")
	if err != nil {
		t.Fatalf("listAll: %v", err)
	}
	if len(items) != 600 {
		t.Fatalf("read %d items, want 600", len(items))
	}
	want := []string{
		"GET /api/v1/namespaces/memql/secrets?limit=500",
		"GET /api/v1/namespaces/memql/secrets?limit=250",
		"GET /api/v1/namespaces/memql/secrets?limit=250&continue=" + url.QueryEscape(fakeContinueToken("s-249", 250)),
		"GET /api/v1/namespaces/memql/secrets?limit=250&continue=" + url.QueryEscape(fakeContinueToken("s-499", 500)),
	}
	if r := f.requested(); !slices.Equal(r, want) {
		t.Fatalf("requests = %v, want %v", r, want)
	}
}

func TestListAllRefusesARepeatedContinueToken(t *testing.T) {
	f := newFakeAPI(t)
	f.answer("/api/v1/namespaces/memql/secrets", http.StatusOK,
		`{"kind":"List","metadata":{"continue":"same"},"items":[]}`)
	_, err := listAll(context.Background(), f.api(), "/api/v1/namespaces/memql/secrets")
	if err == nil || !strings.Contains(err.Error(), "continue") {
		t.Fatalf("error = %v, want a refusal naming the repeated continue token", err)
	}
}

func TestCollectDeduplicatesNamespaces(t *testing.T) {
	f := newCollectFixture(t)
	opts := fxOptions()
	opts.Namespaces = []string{fxAppNS, fxGitOpsNS, fxAppNS}
	p, _, err := Collect(context.Background(), f.api(), opts)
	if err != nil {
		t.Fatalf("Collect with a repeated namespace: %v", err)
	}
	if len(p.Secrets) != 5 {
		t.Fatalf("kept %d Secrets, want 5", len(p.Secrets))
	}
	if n := f.requestsFor("/api/v1/namespaces/memql/secrets"); n != 1 {
		t.Fatalf("listed memql's Secrets %d times, want once", n)
	}
}

func TestCollectForbiddenKindListIsPrerequisiteError(t *testing.T) {
	t.Run("namespaced", func(t *testing.T) {
		f := newCollectFixture(t)
		f.answer("/apis/postgresql.cnpg.io/v1/namespaces/argocd/clusters", http.StatusForbidden, `{"kind":"Status","code":403}`)
		p, key, err := Collect(context.Background(), f.api(), fxOptions())
		requirePrerequisite(t, p, key, err, "Cluster", "argocd", "403")
	})
	t.Run("cluster scoped", func(t *testing.T) {
		f := newCollectFixture(t)
		f.answer("/apis/cert-manager.io/v1/clusterissuers", http.StatusForbidden, `{"kind":"Status","code":403}`)
		p, key, err := Collect(context.Background(), f.api(), fxOptions())
		requirePrerequisite(t, p, key, err, "ClusterIssuer", "403")
	})
}

func TestCollectInventoryForbiddenIsRecordedNotFatal(t *testing.T) {
	f := newCollectFixture(t)
	f.answer("/api/v1/nodes", http.StatusForbidden, `{"kind":"Status","code":403}`)
	f.answer("/apis/batch/v1/cronjobs", http.StatusForbidden, `{"kind":"Status","code":403}`)
	var logs bytes.Buffer
	opts := fxOptions()
	opts.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	p, _, err := Collect(context.Background(), f.api(), opts)
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	if len(p.Inventory.Nodes) != 0 || p.Inventory.Nodes == nil {
		t.Fatalf("nodes = %#v, want an empty section", p.Inventory.Nodes)
	}
	for _, w := range p.Inventory.Workloads {
		if w.Kind == "CronJob" {
			t.Fatal("a CronJob came from a list that answered 403")
		}
	}
	if len(p.Inventory.Workloads) != 4 {
		t.Fatalf("workloads = %+v", p.Inventory.Workloads)
	}
	if !strings.Contains(logs.String(), "/api/v1/nodes") || !strings.Contains(logs.String(), "/apis/batch/v1/cronjobs") {
		t.Fatal("the refused inventory lists were not recorded in the log")
	}
}

func TestCollectEmbeddedKeyErrorComesBackUnchanged(t *testing.T) {
	f := newCollectFixture(t)
	f.put("", "secrets", fxSecret(fxGitOpsNS, "argocd-secret", "Opaque", map[string][]byte{
		"server.secretkey": []byte("prefix-" + fxMasterKey),
	}, nil))
	p, key, err := Collect(context.Background(), f.api(), fxOptions())
	var ek *EmbeddedKeyError
	if !errors.As(err, &ek) || ek.Place != "argocd/argocd-secret/server.secretkey" {
		t.Fatal("want the *EmbeddedKeyError naming argocd/argocd-secret/server.secretkey")
	}
	if p != nil || key != "" {
		t.Fatal("a payload or a key came back with the error")
	}
}

// valueForms are the spellings of a fixture value a log or an error could
// carry: as is, and as the API's base64.
func valueForms(v []byte) [][]byte {
	return [][]byte{v, []byte(base64.StdEncoding.EncodeToString(v))}
}

func TestCollectNeverLogsValues(t *testing.T) {
	keyForms, err := KeyForms(fxMasterKey)
	if err != nil {
		t.Fatal(err)
	}
	forbidden := keyForms
	for _, v := range fxValues() {
		forbidden = append(forbidden, valueForms(v)...)
	}
	check := func(t *testing.T, logs []byte) {
		t.Helper()
		if len(logs) == 0 {
			t.Fatal("nothing was logged, so this proves nothing")
		}
		for i, v := range forbidden {
			if bytes.Contains(logs, v) {
				t.Fatalf("the log carries fixture value form #%d", i)
			}
		}
	}
	t.Run("a full run", func(t *testing.T) {
		var logs bytes.Buffer
		f := newCollectFixture(t)
		f.dropGroup(groupExternalSecrets) // the absent-kind line
		f.answer("/api/v1/nodes", http.StatusForbidden, `{"kind":"Status","code":403}`)
		opts := fxOptions()
		opts.Logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
		if _, _, err := Collect(context.Background(), f.api(), opts); err != nil {
			t.Fatalf("Collect: %v", err)
		}
		check(t, logs.Bytes())
	})
	t.Run("a run stopped by the key", func(t *testing.T) {
		var logs bytes.Buffer
		f := newCollectFixture(t)
		f.put("", "secrets", fxSecret(fxGitOpsNS, "argocd-secret", "Opaque", map[string][]byte{
			"server.secretkey": []byte(fxArgoSecret + fxMasterKey),
		}, nil))
		opts := fxOptions()
		opts.Logger = slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
		if _, _, err := Collect(context.Background(), f.api(), opts); err == nil {
			t.Fatal("Collect sealed a bundle around an embedded key")
		}
		check(t, logs.Bytes())
	})
}

func TestCollectErrorsCarryNoAnswerBody(t *testing.T) {
	// A Secrets read's answer body is the one place a value could ride into an
	// error, and from there into stderr and the status record.
	cases := []struct{ path, body string }{
		{"/api/v1/namespaces/argocd/secrets", `{"kind":"Status","message":"` + fxArgoSecret + `"}`},
		{"/api/v1/namespaces/memql/secrets/memql-secrets", `{"kind":"Status","message":"` + fxMasterKey + `"}`},
		{"/apis/postgresql.cnpg.io/v1/namespaces/memql/clusters", `{"kind":"Status","message":"` + fxDatabasePassword + `"}`},
	}
	for _, tc := range cases {
		t.Run(tc.path, func(t *testing.T) {
			f := newCollectFixture(t)
			f.answer(tc.path, http.StatusInternalServerError, tc.body)
			p, key, err := Collect(context.Background(), f.api(), fxOptions())
			if err == nil || p != nil || key != "" {
				t.Fatal("Collect went on past a 500")
			}
			for _, v := range [][]byte{[]byte(fxArgoSecret), []byte(fxMasterKey), []byte(fxDatabasePassword)} {
				if strings.Contains(err.Error(), string(v)) {
					t.Fatal("the error carries the answer's body")
				}
			}
			if !strings.Contains(err.Error(), "500") || !strings.Contains(err.Error(), tc.path) {
				t.Fatalf("error %q does not name the status and the path", err)
			}
		})
	}
}

func TestParseSecretKeyRef(t *testing.T) {
	got, err := ParseSecretKeyRef("memql/memql-secrets/MEMQL_MASTER_KEY")
	if err != nil || got != (SecretKeyRef{Namespace: "memql", Secret: "memql-secrets", Key: "MEMQL_MASTER_KEY"}) {
		t.Fatalf("ParseSecretKeyRef = %+v, %v", got, err)
	}
	if got.String() != "memql/memql-secrets/MEMQL_MASTER_KEY" {
		t.Fatalf("String() = %q", got.String())
	}
	// Inputs are named by their index in failure messages: three are
	// key-shaped, and a test message must not print one.
	k := keyHexFrom(0x52)
	for i, in := range []string{
		"", "memql", "memql/memql-secrets", "memql/memql-secrets/KEY/extra", "memql//KEY", "/s/KEY", "memql/s/",
		"Memql/s/KEY", "memql/S_1/KEY", "memql/s/KEY with space",
		k, "memql/memql-secrets/" + k, "memql/" + k + "/KEY",
	} {
		_, err := ParseSecretKeyRef(in)
		if err == nil {
			t.Errorf("ParseSecretKeyRef accepted input #%d", i)
			continue
		}
		if in != "" && strings.Contains(err.Error(), in) {
			t.Errorf("the error for input #%d quotes the input", i)
		}
		if strings.Contains(err.Error(), k) {
			t.Errorf("the error for input #%d quotes a key", i)
		}
	}
}

func TestCollectRefusesBadNamespacesWithoutQuotingThem(t *testing.T) {
	f := newCollectFixture(t)
	for _, ns := range [][]string{nil, {""}, {"memql", "Bad_NS"}, {keyHexFrom(0x52)}} {
		opts := fxOptions()
		opts.Namespaces = ns
		_, _, err := Collect(context.Background(), f.api(), opts)
		if err == nil {
			t.Errorf("Collect accepted namespaces %d", len(ns))
			continue
		}
		if strings.Contains(err.Error(), keyHexFrom(0x52)) || strings.Contains(err.Error(), "Bad_NS") {
			t.Error("the error quotes the namespace it refused")
		}
	}
	if len(f.requested()) != 0 {
		t.Fatal("Collect read the cluster before checking its options")
	}
}

func TestCollectReadsSecretsOnlyInTheCapturedNamespaces(t *testing.T) {
	f := newCollectFixture(t) // it holds a Secret in kube-system, which nobody captures
	p, _, err := Collect(context.Background(), f.api(), fxOptions())
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	for _, r := range f.requested() {
		path := strings.TrimPrefix(r, "GET ")
		if i := strings.IndexByte(path, '?'); i >= 0 {
			path = path[:i]
		}
		if path == "/api/v1/secrets" || strings.HasPrefix(path, "/api/v1/namespaces/kube-system/") {
			t.Fatalf("read %s, outside the captured namespaces", path)
		}
	}
	for _, s := range p.Secrets {
		if s.Namespace == "kube-system" {
			t.Fatal("a Secret of a namespace nobody captures is in the bundle")
		}
	}
	for _, l := range p.LeftOut {
		if l.Namespace == "kube-system" {
			t.Fatal("a Secret of a namespace nobody captures is listed as left out")
		}
	}
}

func TestCollectForbiddenDiscoveryIsPrerequisiteError(t *testing.T) {
	// Discovery refused says nothing about whether the kinds are installed, so
	// it is never read as "absent", which would drop them without a word.
	f := newCollectFixture(t)
	f.answer("/apis/external-secrets.io", http.StatusForbidden, `{"kind":"Status","code":403}`)
	p, key, err := Collect(context.Background(), f.api(), fxOptions())
	requirePrerequisite(t, p, key, err, "external-secrets.io", "403")
}

func TestListAllRefusesAnAnswerThatIsNotAList(t *testing.T) {
	// A 200 with no items array would read as an empty collection: a
	// namespace's Secrets sealed as none, without a word.
	const path = "/api/v1/namespaces/memql/secrets"
	for i, body := range []string{`{}`, `null`, `{"items":null}`, `{"items":{}}`, `{"kind":"SecretList","metadata":{}}`} {
		f := newFakeAPI(t)
		f.answer(path, http.StatusOK, body)
		if _, err := listAll(context.Background(), f.api(), path); err == nil {
			t.Errorf("answer #%d read as a list", i)
		}
	}
	f := newFakeAPI(t)
	f.answer(path, http.StatusOK, `{"kind":"SecretList","metadata":{},"items":[]}`)
	if items, err := listAll(context.Background(), f.api(), path); err != nil || len(items) != 0 {
		t.Fatalf("an empty list read as %d items, %v", len(items), err)
	}

	f = newCollectFixture(t)
	f.answer("/api/v1/namespaces/argocd/secrets", http.StatusOK, `{}`)
	if p, key, err := Collect(context.Background(), f.api(), fxOptions()); err == nil || p != nil || key != "" {
		t.Fatal("Collect read a Secrets answer without items as an empty namespace")
	}
}

func TestGetObjectRefusesANullAnswer(t *testing.T) {
	f := newFakeAPI(t)
	f.answer("/version", http.StatusOK, "null")
	if obj, err := getObject(context.Background(), f.api(), "/version"); err == nil {
		t.Fatalf("a null answer read as %v", obj)
	}
}

func TestListErrorsNameThePageNotItsToken(t *testing.T) {
	// A real continue token is base64url JSON whose start key is the last name
	// its page returned: for a Secrets list, a Secret's name, which the status
	// record must not hold. A failed page is named by its number instead.
	const visible = "fx-visible-secret-name"
	token := fakeContinueToken(visible, 2)
	forbidden := []string{visible, token, url.QueryEscape(token), strings.TrimPrefix(token, fakeContinuePrefix)}
	requireNoToken := func(t *testing.T, err error, path string) {
		t.Helper()
		if err == nil {
			t.Fatal("the read went on past a failed page")
		}
		msg := err.Error()
		for i, v := range forbidden {
			if strings.Contains(msg, v) {
				t.Fatalf("the error carries the page's token or the name it holds (form #%d)", i)
			}
		}
		if !strings.Contains(msg, path) || !strings.Contains(msg, "page 2") {
			t.Fatalf("error %q does not name the collection and the page", msg)
		}
	}
	failures := map[string]func(w http.ResponseWriter){
		"500":     func(w http.ResponseWriter) { writeStatus(w, http.StatusInternalServerError, "InternalError") },
		"410":     func(w http.ResponseWriter) { writeStatus(w, http.StatusGone, "Expired") },
		"429":     func(w http.ResponseWriter) { writeStatus(w, http.StatusTooManyRequests, "TooManyRequests") },
		"hung up": hangUp,
	}
	for name, fail := range failures {
		t.Run(name, func(t *testing.T) {
			const path = "/api/v1/namespaces/memql/secrets"
			f := newFakeAPI(t)
			f.serveKind("", "secrets", true)
			for _, n := range []string{"aa-first", visible, "zz-third"} {
				f.put("", "secrets", fxSecret(fxAppNS, n, "Opaque", map[string][]byte{"v": []byte("x")}, nil))
			}
			f.capPages(path, 2) // page one ends at the visible name
			f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
				if r.URL.Query().Get("continue") == "" {
					return false
				}
				fail(w)
				return true
			}
			_, err := listAll(context.Background(), f.api(), path)
			requireNoToken(t, err, path)
		})
	}
	t.Run("through Collect", func(t *testing.T) {
		const path = "/api/v1/namespaces/argocd/secrets"
		f := newCollectFixture(t)
		// argocd holds argocd-secret, the visible name, repo-instance: two a page.
		f.put("", "secrets", fxSecret(fxGitOpsNS, visible, "Opaque", map[string][]byte{"v": []byte("x")}, nil))
		f.capPages(path, 2)
		f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != path || r.URL.Query().Get("continue") == "" {
				return false
			}
			writeStatus(w, http.StatusServiceUnavailable, "ServiceUnavailable")
			return true
		}
		_, _, err := Collect(context.Background(), f.api(), fxOptions())
		requireNoToken(t, err, path)
	})
}

func TestErrorsAnswerDeploycontrolsHelpers(t *testing.T) {
	// Callers branch with deploycontrol.IsNotFound and IsConflict on this
	// package's errors; the StatusError they reach carries no body, and a list
	// page's carries no continue token.
	f := newFakeAPI(t)
	f.serveKind("", "secrets", true)
	body := `{"kind":"Status","message":"` + fxCAKey + `"}`
	f.answer("/api/v1/namespaces/memql/secrets/gone", http.StatusNotFound, body)
	f.answer("/api/v1/namespaces/memql/configmaps/taken", http.StatusConflict, body)
	f.answer("/api/v1/namespaces/gone/secrets", http.StatusNotFound, body)
	for _, n := range []string{"a", "b", "c"} {
		f.put("", "secrets", fxSecret(fxAppNS, n, "Opaque", map[string][]byte{"v": []byte("x")}, nil))
	}
	f.capPages("/api/v1/namespaces/memql/secrets", 2)
	f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Query().Get("continue") == "" {
			return false
		}
		writeRaw(w, http.StatusConflict, body)
		return true
	}
	api := f.api()
	ctx := context.Background()
	_, getMissing := getObject(ctx, api, "/api/v1/namespaces/memql/secrets/gone")
	_, getTaken := getObject(ctx, api, "/api/v1/namespaces/memql/configmaps/taken")
	_, listMissing := listAll(ctx, api, "/api/v1/namespaces/gone/secrets")
	_, listTaken := listAll(ctx, api, "/api/v1/namespaces/memql/secrets")
	for _, tc := range []struct {
		name               string
		err                error
		notFound, conflict bool
		path               string
	}{
		{"get 404", getMissing, true, false, "/api/v1/namespaces/memql/secrets/gone"},
		{"get 409", getTaken, false, true, "/api/v1/namespaces/memql/configmaps/taken"},
		{"list 404", listMissing, true, false, "/api/v1/namespaces/gone/secrets"},
		{"list page 2 409", listTaken, false, true, "/api/v1/namespaces/memql/secrets"},
	} {
		if deploycontrol.IsNotFound(tc.err) != tc.notFound || deploycontrol.IsConflict(tc.err) != tc.conflict {
			t.Errorf("%s: IsNotFound %v, IsConflict %v", tc.name, deploycontrol.IsNotFound(tc.err), deploycontrol.IsConflict(tc.err))
			continue
		}
		var se *deploycontrol.StatusError
		if !errors.As(tc.err, &se) {
			t.Errorf("%s: no StatusError to unwrap to", tc.name)
			continue
		}
		if se.Body != "" || strings.Contains(tc.err.Error(), fxCAKey) || strings.Contains(se.Error(), fxCAKey) {
			t.Errorf("%s: the answer's body came through", tc.name)
		}
		if se.Path != tc.path {
			t.Errorf("%s: StatusError path %q, want %q (no limit, no continue token)", tc.name, se.Path, tc.path)
		}
	}
}

func TestWithoutBodyKeepsTheMethod(t *testing.T) {
	// A caller writing (a status record's PUT, say) gets its own method back,
	// and still no body.
	err := withoutBody(&deploycontrol.StatusError{Method: http.MethodPut, Path: "/api/v1/namespaces/memql/configmaps/x",
		Code: http.StatusConflict, Status: "409 Conflict", Body: fxCAKey})
	if got := err.Error(); got != "PUT /api/v1/namespaces/memql/configmaps/x: 409 Conflict" {
		t.Fatalf("error = %q", got)
	}
	if !deploycontrol.IsConflict(err) {
		t.Fatal("IsConflict does not see the 409")
	}
}

func TestCollectRefusesAMasterKeyThatChangedDuringTheRead(t *testing.T) {
	// The master key is read by its own GET, then its Secret is listed with
	// the rest. A key rotated in between would be listed in the clear, and
	// WithholdMasterKey, looking for the value the GET returned, would not
	// see it.
	rotated := keyHexFrom(0x77)
	secretWithKey := func(key string) map[string]any {
		return fxSecret(fxAppNS, "memql-secrets", "Opaque", map[string][]byte{
			"MEMQL_MASTER_KEY": []byte(key + "\n"), "DATABASE_PASSWORD": []byte(fxDatabasePassword),
		}, owner("ExternalSecret", "memql-secrets"))
	}
	rotateMidRead := func(f *fakeAPI) {
		f.answerJSON("/api/v1/namespaces/memql/secrets/memql-secrets", secretWithKey(fxMasterKey))
		f.put("", "secrets", secretWithKey(rotated))
	}
	t.Run("refused", func(t *testing.T) {
		f := newCollectFixture(t)
		rotateMidRead(f)
		p, key, err := Collect(context.Background(), f.api(), fxOptions())
		requirePrerequisite(t, p, key, err, "memql/memql-secrets/MEMQL_MASTER_KEY", "changed", "next run")
		if strings.Contains(err.Error(), fxMasterKey) || strings.Contains(err.Error(), rotated) {
			t.Fatal("the refusal carries a key")
		}
	})
	t.Run("a Secret the bundle leaves out is not guarded", func(t *testing.T) {
		f := newCollectFixture(t)
		rotateMidRead(f)
		opts := fxOptions()
		opts.Exclude = []string{"memql/memql-secrets"}
		p, _, err := Collect(context.Background(), f.api(), opts)
		if err != nil {
			t.Fatal("Collect refused a run whose changed key the bundle does not hold")
		}
		for _, s := range p.Secrets {
			if s.Name == "memql-secrets" {
				t.Fatal("an excluded Secret is in the bundle")
			}
		}
	})
}

func TestCapturedKindsMatchTheDesign(t *testing.T) {
	// Design record section 2, "Objects"; the component's ClusterRoles grant
	// exactly these (deploy/k8s/components/recovery-bundle).
	want := []string{
		"external-secrets.io/secretstores SecretStore namespaced apply",
		"external-secrets.io/externalsecrets ExternalSecret namespaced apply",
		"external-secrets.io/clustersecretstores ClusterSecretStore cluster apply",
		"postgresql.cnpg.io/clusters Cluster namespaced reference",
		"postgresql.cnpg.io/databases Database namespaced reference",
		"postgresql.cnpg.io/scheduledbackups ScheduledBackup namespaced reference",
		"postgresql.cnpg.io/poolers Pooler namespaced reference",
		"postgresql.cnpg.io/backups Backup namespaced reference status newest=3",
		"barmancloud.cnpg.io/objectstores ObjectStore namespaced reference status",
		"argoproj.io/applications Application namespaced apply",
		"argoproj.io/appprojects AppProject namespaced apply",
		"argoproj.io/applicationsets ApplicationSet namespaced apply",
		"cert-manager.io/clusterissuers ClusterIssuer cluster apply",
		"cert-manager.io/certificates Certificate namespaced reference",
		"cert-manager.io/issuers Issuer namespaced reference",
		"networking.k8s.io/ingresses Ingress namespaced reference",
		"/serviceaccounts ServiceAccount namespaced reference",
		"/namespaces Namespace cluster apply",
	}
	var got []string
	for _, k := range capturedKinds {
		s := fmt.Sprintf("%s/%s %s", k.Group, k.Plural, k.Kind)
		if k.Namespaced {
			s += " namespaced"
		} else {
			s += " cluster"
		}
		s += " " + string(k.Set)
		if k.KeepStatus {
			s += " status"
		}
		if k.Newest > 0 {
			s += fmt.Sprintf(" newest=%d", k.Newest)
		}
		got = append(got, s)
	}
	if !slices.Equal(got, want) {
		t.Fatalf("capturedKinds =\n%s\nwant\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A master key rotated while the cluster is read is refused, not sealed: the
// key is read before the Secrets lists and again after them, and a copy of the
// new key in another captured namespace (where the reference's own place check
// cannot see it) would otherwise be kept in the clear.
func TestCollectRefusesAKeyRotatedWhileItReads(t *testing.T) {
	f := newCollectFixture(t)
	rotated := keyHexFrom(0x62)
	f.put("", "secrets", fxSecret(fxGitOpsNS, "copied-key", "Opaque", map[string][]byte{"K": []byte(rotated)}, nil))
	keyPath := "/api/v1/namespaces/" + fxAppNS + "/secrets/memql-secrets"
	gets := 0
	f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method != http.MethodGet || r.URL.Path != keyPath {
			return false
		}
		gets++
		if gets == 1 {
			return false
		}
		writeJSON(w, http.StatusOK, fxSecret(fxAppNS, "memql-secrets", "Opaque", map[string][]byte{"MEMQL_MASTER_KEY": []byte(rotated + "\n")}, nil))
		return true
	}
	p, key, err := Collect(context.Background(), f.api(), fxOptions())
	var pe *PrerequisiteError
	if !errors.As(err, &pe) || !strings.Contains(err.Error(), "changed while the cluster was read") || p != nil || key != "" {
		t.Fatalf("a key rotated while the cluster was read: payload %v, error %v; want a prerequisite refusal and nothing", p != nil, err)
	}
	if strings.Contains(err.Error(), rotated) || strings.Contains(err.Error(), fxMasterKey) {
		t.Fatal("the refusal carries a key")
	}
	if gets != 2 {
		t.Fatalf("the key was read %d times, want twice", gets)
	}
}

// A kind the cluster does not serve is recorded as absent, by kind and group,
// in the payload and in the manifest, so "none existed" and "not read" differ.
func TestCollectRecordsKindsNotInstalled(t *testing.T) {
	f := newCollectFixture(t)
	f.dropGroup(groupExternalSecrets)
	p, _, err := Collect(context.Background(), f.api(), fxOptions())
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	want := []string{"ClusterSecretStore (external-secrets.io)", "ExternalSecret (external-secrets.io)", "SecretStore (external-secrets.io)"}
	if !slices.Equal(p.KindsNotInstalled, want) {
		t.Fatalf("kinds not installed %q, want %q", p.KindsNotInstalled, want)
	}
	if m := p.Manifest(); !slices.Equal(m.KindsNotInstalled, want) {
		t.Fatalf("the manifest's kinds not installed %q", m.KindsNotInstalled)
	}
	full, _, err := Collect(context.Background(), newCollectFixture(t).api(), fxOptions())
	if err != nil || full.KindsNotInstalled == nil || len(full.KindsNotInstalled) != 0 {
		t.Fatalf("a cluster serving every kind: %q, %v; want an empty list", full.KindsNotInstalled, err)
	}
}

// The reference copy keeps the newest three Backups, and the newest completed
// one too when those three all failed: it is there to say what exists to
// restore from.
func TestCollectKeepsTheNewestCompletedBackup(t *testing.T) {
	f := newCollectFixture(t)
	for _, day := range []string{"23", "24", "25"} {
		name := "memql-db-nightly-202611" + day + "030000"
		b := f.stored(groupCNPG, "backups", fxAppNS, name)
		mapOf(b["status"])["phase"] = "failed"
		f.put(groupCNPG, "backups", b)
	}
	p, _, err := Collect(context.Background(), f.api(), fxOptions())
	if err != nil {
		t.Fatalf("Collect: %v", err)
	}
	var names []string
	for _, o := range p.Objects {
		if o.Kind == "Backup" {
			names = append(names, o.Name)
		}
	}
	slices.Sort(names)
	want := []string{"memql-db-nightly-20261122030000", "memql-db-nightly-20261123030000", "memql-db-nightly-20261124030000", "memql-db-nightly-20261125030000"}
	if !slices.Equal(names, want) {
		t.Fatalf("Backups captured %q, want the three failed ones and the completed one before them", names)
	}
}

// A multi-source Application's pin names each source and the revision each
// synced at, and the restore checklist lists them.
func TestAppPinRecordsEverySource(t *testing.T) {
	pin := appPin(map[string]any{
		"metadata": map[string]any{"namespace": "argocd", "name": "multi"},
		"spec": map[string]any{"sources": []any{
			map[string]any{"repoURL": "https://example.test/a.git", "path": "deploy", "targetRevision": "v1"},
			map[string]any{"repoURL": "https://charts.example.test", "chart": "thing", "targetRevision": "1.2.3"},
		}},
		"status": map[string]any{"sync": map[string]any{"revisions": []any{"abc123", "1.2.3"}}},
	})
	if len(pin.Sources) != 2 || pin.Sources[1].Chart != "thing" || !slices.Equal(pin.SyncedRevisions, []string{"abc123", "1.2.3"}) || pin.RepoURL != "" {
		t.Fatalf("pin %+v", pin)
	}
	p := &Payload{Format: 1, Inventory: Inventory{Applications: []AppPin{pin}}}
	text, err := RenderChecklist(p)
	if err != nil {
		t.Fatalf("RenderChecklist: %v", err)
	}
	for _, want := range []string{"`argocd/multi`, 2 sources:", "repository `https://example.test/a.git`, path `deploy`, target `v1`, last synced `abc123`",
		"path `thing`, target `1.2.3`, last synced `1.2.3`"} {
		if !strings.Contains(oneSpaced(text), want) {
			t.Errorf("RESTORE.md does not hold %q", want)
		}
	}
}
