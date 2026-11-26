package recoverybundle

import (
	"testing"
)

func TestSelectLeavesOutMintedAndOwnerRecreated(t *testing.T) {
	raw := []RawSecret{
		{Namespace: "memql", Name: "tok", Type: "kubernetes.io/service-account-token"},
		{Namespace: "memql", Name: "x-db-ca", Type: "Opaque", Owners: []OwnerRef{{Kind: "Cluster", Name: "x-db", Controller: true}}},
		{Namespace: "memql", Name: "dep", Type: "Opaque", Owners: []OwnerRef{{Kind: "Deployment", Name: "web", Controller: true}}},
		{Namespace: "memql", Name: "keep", Type: "Opaque"},
	}
	kept, left := SelectSecrets(raw, nil, SelectOptions{})
	if len(kept) != 1 || kept[0].Name != "keep" {
		t.Fatalf("kept = %+v", kept)
	}
	want := map[string]string{
		"tok":     "minted-by-the-cluster",
		"x-db-ca": "recreated-by-its-owner:Cluster/x-db",
		"dep":     "recreated-by-its-owner:Deployment/web",
	}
	if len(left) != 3 {
		t.Fatalf("left = %+v", left)
	}
	for _, l := range left {
		if want[l.Name] != l.Reason {
			t.Errorf("%s reason = %q, want %q", l.Name, l.Reason, want[l.Name])
		}
	}
}

func TestSelectMintedTypes(t *testing.T) {
	raw := []RawSecret{
		{Namespace: "a", Name: "b", Type: "bootstrap.kubernetes.io/token"},
		{Namespace: "a", Name: "h", Type: "helm.sh/release.v1"},
	}
	kept, left := SelectSecrets(raw, nil, SelectOptions{})
	if len(kept) != 0 || len(left) != 2 || left[0].Reason != "minted-by-the-cluster" || left[1].Reason != "minted-by-the-cluster" {
		t.Fatalf("kept=%+v left=%+v", kept, left)
	}
}

func TestSelectKeepsExternalSecretOwned(t *testing.T) {
	raw := []RawSecret{{Namespace: "memql", Name: "s", Type: "Opaque",
		Owners: []OwnerRef{{Kind: "ExternalSecret", Name: "x", Controller: true}}}}
	kept, left := SelectSecrets(raw, nil, SelectOptions{})
	if len(left) != 0 || len(kept) != 1 || kept[0].Class != ClassKeyVault {
		t.Fatalf("kept=%+v left=%+v", kept, left)
	}
}

func TestSelectMergeTargetIsKeyVaultWithKeySources(t *testing.T) {
	raw := []RawSecret{{Namespace: "memql", Name: "t", Type: "Opaque",
		Data: map[string][]byte{"A": []byte("1"), "T": []byte("2"), "Z": []byte("3")}}}
	ext := []ExternalSecretRef{
		{Namespace: "memql", Name: "es-a", Target: "t", CreationPolicy: "Merge", Keys: []ExternalKey{{SecretKey: "A", VaultEntry: "vault-a"}}},
		{Namespace: "memql", Name: "es-t", Target: "t", CreationPolicy: "Merge", Keys: []ExternalKey{{SecretKey: "T", FromTemplate: true}}},
		{Namespace: "other", Name: "es-o", Target: "t", CreationPolicy: "Merge", Keys: []ExternalKey{{SecretKey: "Z", VaultEntry: "no"}}},
	}
	kept, _ := SelectSecrets(raw, ext, SelectOptions{})
	if len(kept) != 1 || kept[0].Class != ClassKeyVault {
		t.Fatalf("kept=%+v", kept)
	}
	k := kept[0].Keys
	if k["A"].VaultEntry != "vault-a" || k["A"].ExternalSecret != "es-a" {
		t.Errorf("A = %+v", k["A"])
	}
	if !k["T"].FromTemplate || k["T"].ExternalSecret != "es-t" {
		t.Errorf("T = %+v", k["T"])
	}
	if _, ok := k["Z"]; ok {
		t.Errorf("Z must have no source")
	}
}

func TestSelectLaterExternalSecretWinsSameKey(t *testing.T) {
	raw := []RawSecret{{Namespace: "n", Name: "t", Type: "Opaque"}}
	ext := []ExternalSecretRef{
		{Namespace: "n", Name: "one", Target: "t", CreationPolicy: "Merge", Keys: []ExternalKey{{SecretKey: "A", VaultEntry: "first"}}},
		{Namespace: "n", Name: "two", Target: "t", CreationPolicy: "Merge", Keys: []ExternalKey{{SecretKey: "A", VaultEntry: "second"}}},
	}
	kept, _ := SelectSecrets(raw, ext, SelectOptions{})
	if kept[0].Keys["A"].VaultEntry != "second" {
		t.Fatalf("got %+v", kept[0].Keys["A"])
	}
}

func TestSelectCertificateClass(t *testing.T) {
	raw := []RawSecret{{Namespace: "n", Name: "c", Type: "kubernetes.io/tls",
		Annotations: map[string]string{"cert-manager.io/certificate-name": "c"}}}
	kept, _ := SelectSecrets(raw, nil, SelectOptions{})
	if kept[0].Class != ClassCertificate {
		t.Fatalf("class = %s", kept[0].Class)
	}
}

func TestSelectClusterOnlyDefault(t *testing.T) {
	raw := []RawSecret{{Namespace: "n", Name: "c", Type: "Opaque"}}
	kept, _ := SelectSecrets(raw, nil, SelectOptions{})
	if kept[0].Class != ClassClusterOnly {
		t.Fatalf("class = %s", kept[0].Class)
	}
}

func TestSelectExcludeGlob(t *testing.T) {
	raw := []RawSecret{
		{Namespace: "memql-pipelines", Name: "mp-a-retired", Type: "Opaque"},
		{Namespace: "memql-pipelines", Name: "mp-a-live", Type: "Opaque"},
		{Namespace: "memql", Name: "mp-b-retired", Type: "Opaque"},
	}
	kept, left := SelectSecrets(raw, nil, SelectOptions{Exclude: []string{"memql-pipelines/mp-*-retired"}})
	if len(left) != 1 || left[0].Name != "mp-a-retired" || left[0].Reason != "excluded-by-installation" {
		t.Fatalf("left=%+v", left)
	}
	if len(kept) != 2 {
		t.Fatalf("kept=%+v", kept)
	}
}

func TestSelectDropsLastAppliedAnnotation(t *testing.T) {
	ann := map[string]string{"kubectl.kubernetes.io/last-applied-configuration": "x", "keep": "y"}
	raw := []RawSecret{{Namespace: "n", Name: "c", Type: "Opaque", Annotations: ann}}
	kept, _ := SelectSecrets(raw, nil, SelectOptions{})
	if _, ok := kept[0].Annotations["kubectl.kubernetes.io/last-applied-configuration"]; ok || kept[0].Annotations["keep"] != "y" {
		t.Fatalf("annotations = %+v", kept[0].Annotations)
	}
	if _, ok := ann["kubectl.kubernetes.io/last-applied-configuration"]; !ok {
		t.Fatal("input mutated")
	}
}

func TestSelectSortedOutput(t *testing.T) {
	raw := []RawSecret{
		{Namespace: "b", Name: "a", Type: "Opaque"},
		{Namespace: "a", Name: "z", Type: "Opaque"},
		{Namespace: "a", Name: "b", Type: "Opaque"},
	}
	kept, _ := SelectSecrets(raw, nil, SelectOptions{})
	got := kept[0].Namespace + "/" + kept[0].Name + " " + kept[1].Namespace + "/" + kept[1].Name + " " + kept[2].Namespace + "/" + kept[2].Name
	if got != "a/b a/z b/a" {
		t.Fatalf("order = %s", got)
	}
}

func TestParseExternalSecret(t *testing.T) {
	for _, api := range []string{"external-secrets.io/v1", "external-secrets.io/v1beta1"} {
		obj := map[string]any{
			"apiVersion": api,
			"metadata":   map[string]any{"name": "es", "namespace": "memql"},
			"spec": map[string]any{
				"target": map[string]any{
					"name":           "tgt",
					"creationPolicy": "Merge",
					"template":       map[string]any{"data": map[string]any{"T": "github"}},
				},
				"data": []any{
					map[string]any{"secretKey": "A", "remoteRef": map[string]any{"key": "vault-a"}},
				},
			},
		}
		ref, err := ParseExternalSecret(obj)
		if err != nil {
			t.Fatal(err)
		}
		if ref.Namespace != "memql" || ref.Name != "es" || ref.Target != "tgt" || ref.CreationPolicy != "Merge" {
			t.Fatalf("ref = %+v", ref)
		}
		got := map[string]ExternalKey{}
		for _, k := range ref.Keys {
			got[k.SecretKey] = k
		}
		if got["A"].VaultEntry != "vault-a" || got["A"].FromTemplate || !got["T"].FromTemplate || len(ref.Keys) != 2 {
			t.Fatalf("keys = %+v", ref.Keys)
		}
	}
}

func TestParseExternalSecretDefaultsAndDataFrom(t *testing.T) {
	obj := map[string]any{
		"metadata": map[string]any{"name": "es", "namespace": "n"},
		"spec":     map[string]any{"dataFrom": []any{map[string]any{"extract": map[string]any{"key": "k"}}}},
	}
	ref, err := ParseExternalSecret(obj)
	if err != nil {
		t.Fatal(err)
	}
	if ref.Target != "es" || len(ref.Keys) != 0 {
		t.Fatalf("ref = %+v", ref)
	}
	if _, err := ParseExternalSecret(map[string]any{"spec": map[string]any{}}); err == nil {
		t.Fatal("expected error for missing name")
	}
}
