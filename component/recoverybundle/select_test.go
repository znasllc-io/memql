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
	raw := []RawSecret{{Namespace: "n", Name: "t", Type: "Opaque", Data: map[string][]byte{"A": []byte("x")}}}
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

// The class rules are in order: an ExternalSecret's Secret is key-vault even
// when cert-manager also annotates it, an exclusion beats being a vault
// target, and an owner that is not the controller recreates nothing, so its
// Secret is kept.
func TestSelectRuleOrder(t *testing.T) {
	raw := []RawSecret{
		{Namespace: "memql", Name: "both", Type: "kubernetes.io/tls",
			Annotations: map[string]string{"cert-manager.io/certificate-name": "c"},
			Owners:      []OwnerRef{{Kind: "ExternalSecret", Name: "es-both", Controller: true}}},
		{Namespace: "memql", Name: "excluded-target", Type: "Opaque", Data: map[string][]byte{"A": []byte("1")}},
		{Namespace: "memql", Name: "shared", Type: "Opaque", Owners: []OwnerRef{{Kind: "Deployment", Name: "web", Controller: false}}},
	}
	ext := []ExternalSecretRef{{Namespace: "memql", Name: "es-x", Target: "excluded-target", CreationPolicy: "Merge", Keys: []ExternalKey{{SecretKey: "A", VaultEntry: "v"}}}}
	kept, left := SelectSecrets(raw, ext, SelectOptions{Exclude: []string{"memql/excluded-*"}})
	classes := map[string]Class{}
	for _, e := range kept {
		classes[e.Name] = e.Class
	}
	if classes["both"] != ClassKeyVault {
		t.Errorf("an ExternalSecret's Secret with a certificate annotation is %q, want key-vault", classes["both"])
	}
	if classes["shared"] != ClassClusterOnly {
		t.Errorf("a Secret with a non-controller owner is %q, want kept as cluster-only", classes["shared"])
	}
	if len(left) != 1 || left[0].Name != "excluded-target" || left[0].Reason != "excluded-by-installation" {
		t.Errorf("left out %+v, want the excluded vault target, excluded", left)
	}
}

// An entry holds maps of its own: withholding the master key deletes from an
// entry's Data, which must not reach the caller's RawSecret. A Secret whose
// only annotation was the last-applied one keeps no annotations map.
func TestSelectSharesNoMapWithItsInput(t *testing.T) {
	raw := []RawSecret{{Namespace: "memql", Name: "s", Type: "Opaque",
		Labels:      map[string]string{"l": "1"},
		Annotations: map[string]string{"kubectl.kubernetes.io/last-applied-configuration": "{}"},
		Data:        map[string][]byte{"K": []byte("v")}}}
	kept, _ := SelectSecrets(raw, nil, SelectOptions{})
	if len(kept) != 1 {
		t.Fatalf("kept %+v", kept)
	}
	delete(kept[0].Data, "K")
	kept[0].Labels["l"] = "changed"
	if _, ok := raw[0].Data["K"]; !ok || raw[0].Labels["l"] != "1" {
		t.Fatal("changing an entry's maps changed the RawSecret")
	}
	if kept[0].Annotations != nil {
		t.Fatalf("annotations %v, want none: the only one was last-applied", kept[0].Annotations)
	}
}

// Key sources are recorded only for keys the Secret holds: a key an
// ExternalSecret feeds but the Secret lacks has no value in the bundle, so
// naming its vault entry in the refill list would promise one.
func TestSelectRecordsSourcesOnlyForHeldKeys(t *testing.T) {
	raw := []RawSecret{{Namespace: "memql", Name: "t", Type: "Opaque", Data: map[string][]byte{"A": []byte("1")}},
		{Namespace: "memql", Name: "u", Type: "Opaque", Data: map[string][]byte{"X": []byte("1")}}}
	ext := []ExternalSecretRef{
		{Namespace: "memql", Name: "es", Target: "t", CreationPolicy: "Merge", Keys: []ExternalKey{{SecretKey: "A", VaultEntry: "va"}, {SecretKey: "B", VaultEntry: "vb"}}},
		{Namespace: "memql", Name: "es-u", Target: "u", CreationPolicy: "Merge", Keys: []ExternalKey{{SecretKey: "Y", VaultEntry: "vy"}}},
	}
	kept, _ := SelectSecrets(raw, ext, SelectOptions{})
	if len(kept) != 2 {
		t.Fatalf("kept %+v", kept)
	}
	if _, ok := kept[0].Keys["B"]; ok || kept[0].Keys["A"].VaultEntry != "va" {
		t.Fatalf("keys %+v, want A's source and none for B, which the Secret does not hold", kept[0].Keys)
	}
	if kept[1].Class != ClassKeyVault || kept[1].Keys != nil {
		t.Fatalf("a vault target none of whose fed keys it holds: class %q, keys %+v", kept[1].Class, kept[1].Keys)
	}
}

// A data entry naming no remote key records no source: an empty vault entry
// name is nothing a restorer could refill by.
func TestParseExternalSecretSkipsAnEntryWithNoRemoteKey(t *testing.T) {
	ref, err := ParseExternalSecret(map[string]any{
		"metadata": map[string]any{"name": "es", "namespace": "memql"},
		"spec": map[string]any{"data": []any{
			map[string]any{"secretKey": "A", "remoteRef": map[string]any{"key": "vault-a"}},
			map[string]any{"secretKey": "B", "remoteRef": map[string]any{"property": "p"}},
			map[string]any{"secretKey": "C"},
		}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(ref.Keys) != 1 || ref.Keys[0].SecretKey != "A" || ref.Keys[0].VaultEntry != "vault-a" {
		t.Fatalf("keys %+v, want only A", ref.Keys)
	}
}
