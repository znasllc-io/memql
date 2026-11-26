package recoverybundle

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"
)

func TestPayloadJSONRoundTripKeepsBinaryValues(t *testing.T) {
	p := Payload{Format: 1, Secrets: []SecretEntry{{
		Namespace: "ns", Name: "n", Class: ClassClusterOnly,
		Data: map[string][]byte{"bin": {0x00, 0xff, 0xfe}, "empty": {}, "utf": []byte("héllo ✓")},
	}}}
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	var got Payload
	if err := json.Unmarshal(b, &got); err != nil {
		t.Fatal(err)
	}
	for k, want := range p.Secrets[0].Data {
		if g, ok := got.Secrets[0].Data[k]; !ok || !bytes.Equal(g, want) {
			t.Fatalf("key %q did not round-trip", k)
		}
	}
}

func TestValueFingerprint(t *testing.T) {
	if got := ValueFingerprint([]byte("abc")); got != "sha256:ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad" {
		t.Fatal(got)
	}
}

func TestObjectFingerprintIgnoresKeyOrder(t *testing.T) {
	a := map[string]any{"a": 1, "b": map[string]any{"x": "1", "y": "2"}}
	b := map[string]any{"b": map[string]any{"y": "2", "x": "1"}, "a": 1}
	fa, _ := ObjectFingerprint(a)
	fb, _ := ObjectFingerprint(b)
	if fa != fb {
		t.Fatal("fingerprints differ")
	}
}

func TestObjectFingerprintStableAcrossUseNumberRoundTrip(t *testing.T) {
	obj, err := DecodeObject([]byte(`{"big":9007199254740993,"f":1.5,"e":1e3}`))
	if err != nil {
		t.Fatal(err)
	}
	f1, _ := ObjectFingerprint(obj)
	b, _ := json.Marshal(obj)
	if !strings.Contains(string(b), "9007199254740993") {
		t.Fatalf("large integer lost digits: %s", b)
	}
	again, err := DecodeObject(b)
	if err != nil {
		t.Fatal(err)
	}
	f2, _ := ObjectFingerprint(again)
	if f1 != f2 {
		t.Fatal("fingerprint changed across round trip")
	}
}

func TestDecodeObjectRefusesTrailingData(t *testing.T) {
	if _, err := DecodeObject([]byte(`{"a":1} {"b":2}`)); err == nil {
		t.Fatal("want error")
	}
	if _, err := DecodeObject([]byte(`{"a":1}  `)); err != nil {
		t.Fatal(err)
	}
}

func TestFileNames(t *testing.T) {
	s := SecretEntry{Namespace: "ns", Name: "n", Class: ClassKeyVault}
	if s.FileName() != "secrets/key-vault/ns--n.yaml" {
		t.Fatal(s.FileName())
	}
	o := ObjectEntry{Kind: "ClusterRole", Name: "r", Set: SetApply}
	if o.FileName() != "objects/clusterrole--cluster--r.yaml" {
		t.Fatal(o.FileName())
	}
	o = ObjectEntry{Kind: "Cluster", Namespace: "db", Name: "pg", Set: SetReference}
	if o.FileName() != "reference/cluster--db--pg.yaml" {
		t.Fatal(o.FileName())
	}
}

func TestManifestCarriesNoValues(t *testing.T) {
	p := Payload{Format: 1, Secrets: []SecretEntry{{
		Namespace: "ns", Name: "n", Class: ClassKeyVault,
		Data: map[string][]byte{"k": []byte("SENTINEL-VALUE-ONE"), "j": []byte("SENTINEL-VALUE-TWO")},
		Keys: map[string]KeySource{"k": {VaultEntry: "entry"}},
	}}, Objects: []ObjectEntry{{Kind: "ConfigMap", Namespace: "ns", Name: "c", Set: SetApply, Fingerprint: "sha256:abc"}}}
	b, err := json.Marshal(p.Manifest())
	if err != nil {
		t.Fatal(err)
	}
	s := string(b)
	for _, bad := range []string{"SENTINEL-VALUE-ONE", "SENTINEL-VALUE-TWO"} {
		if strings.Contains(s, bad) {
			t.Fatal("manifest carries a value")
		}
	}
	for _, v := range p.Secrets[0].Data {
		if !strings.Contains(s, ValueFingerprint(v)) {
			t.Fatal("manifest lacks a fingerprint")
		}
	}
	if !strings.Contains(s, "entry") || !strings.Contains(s, "objects/configmap--ns--c.yaml") {
		t.Fatal("manifest lacks source or object file")
	}
}
