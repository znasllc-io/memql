package recoverybundle

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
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
	if s.FileName() != "secrets/key-vault/ns/n.yaml" {
		t.Fatal(s.FileName())
	}
	o := ObjectEntry{Kind: "ClusterRole", Group: "rbac.authorization.k8s.io", Name: "r", Set: SetApply}
	if o.FileName() != "objects/rbac.authorization.k8s.io/clusterrole/_cluster/r.yaml" {
		t.Fatal(o.FileName())
	}
	o = ObjectEntry{Kind: "Cluster", Group: "postgresql.cnpg.io", Namespace: "db", Name: "pg", Set: SetReference}
	if o.FileName() != "reference/postgresql.cnpg.io/cluster/db/pg.yaml" {
		t.Fatal(o.FileName())
	}
	o = ObjectEntry{Kind: "ConfigMap", Namespace: "x", Name: "c", Set: SetApply}
	if o.FileName() != "objects/core/configmap/x/c.yaml" {
		t.Fatal(o.FileName())
	}
}

func TestFileNamesNeverCollide(t *testing.T) {
	obj := func(g, k, ns, n string) string {
		return ObjectEntry{Group: g, Kind: k, Namespace: ns, Name: n, Set: SetApply}.FileName()
	}
	sec := func(ns, n string) string {
		return SecretEntry{Class: ClassClusterOnly, Namespace: ns, Name: n}.FileName()
	}
	pairs := [][2]string{
		{obj("a.io", "Backup", "ns", "x"), obj("b.io", "Backup", "ns", "x")},
		{obj("", "Role", "cluster", "x"), obj("", "Role", "", "x")},
		{obj("", "Role", "a--b", "c"), obj("", "Role", "a", "b--c")},
		{sec("a--b", "c"), sec("a", "b--c")},
	}
	for i, p := range pairs {
		if p[0] == p[1] {
			t.Fatalf("pair %d collides: %s", i, p[0])
		}
	}
	seen := map[string]bool{}
	for _, p := range pairs {
		for _, f := range p {
			if seen[f] {
				t.Fatalf("duplicate %s", f)
			}
			seen[f] = true
		}
	}
}

// Ruling R20: a Kubernetes name may be 253 characters, and a file name 255
// bytes, so a name that would not fit with ".yaml" is shortened to its first
// 200 bytes, a hyphen and 16 hex characters of the whole name's SHA-256.
func TestFileNamesShortenALongName(t *testing.T) {
	last := func(path string) string { return path[strings.LastIndexByte(path, '/')+1:] }
	shortened := func(name string) string {
		sum := sha256.Sum256([]byte(name))
		return name[:200] + "-" + hex.EncodeToString(sum[:])[:16] + ".yaml"
	}
	fits := strings.Repeat("a", 250) // 250 + ".yaml" is 255 bytes exactly
	for _, tc := range []struct {
		name, want string
	}{
		{fits, fits + ".yaml"},
		{fits + "b", shortened(fits + "b")},
		{strings.Repeat("n", 253), shortened(strings.Repeat("n", 253))},
	} {
		for _, path := range []string{
			SecretEntry{Class: ClassClusterOnly, Namespace: "ns", Name: tc.name}.FileName(),
			ObjectEntry{Group: "argoproj.io", Kind: "Application", Namespace: "ns", Name: tc.name, Set: SetApply}.FileName(),
			ObjectEntry{Kind: "Namespace", Name: tc.name, Set: SetReference}.FileName(),
		} {
			got := last(path)
			if got != tc.want {
				t.Errorf("a name of %d bytes is written as %q (%d bytes), want %d bytes", len(tc.name), got[:min(len(got), 40)]+"...", len(got), len(tc.want))
			}
			if len(got) > 255 {
				t.Errorf("a name of %d bytes makes a file name of %d bytes", len(tc.name), len(got))
			}
		}
	}

	// Two long names that agree in their first 200 bytes still get two files,
	// and neither is the file a name that fits would get.
	a, b := strings.Repeat("x", 200)+strings.Repeat("a", 53), strings.Repeat("x", 200)+strings.Repeat("b", 53)
	fa := SecretEntry{Class: ClassClusterOnly, Namespace: "ns", Name: a}.FileName()
	fb := SecretEntry{Class: ClassClusterOnly, Namespace: "ns", Name: b}.FileName()
	if fa == fb {
		t.Fatal("two long names sharing their first 200 bytes are written to one file")
	}
	if len(last(fa)) != 222 {
		t.Fatalf("a shortened file name is %d bytes, want 200 + 1 + 16 + 5", len(last(fa)))
	}
}

func TestDecodeObjectKeepsFloatLiterals(t *testing.T) {
	obj, err := DecodeObject([]byte(`{"a":1.5,"b":1e3}`))
	if err != nil {
		t.Fatal(err)
	}
	b, _ := json.Marshal(obj)
	if string(b) != `{"a":1.5,"b":1e3}` {
		t.Fatal(string(b))
	}
}

func TestDecodePayloadKeepsObjectFingerprints(t *testing.T) {
	obj, err := DecodeObject([]byte(`{"big":9007199254740993,"f":1.5}`))
	if err != nil {
		t.Fatal(err)
	}
	fp, _ := ObjectFingerprint(obj)
	p := Payload{Format: 1, Objects: []ObjectEntry{{Kind: "ConfigMap", Name: "c", Set: SetApply, Object: obj, Fingerprint: fp}}}
	b, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	got, err := DecodePayload(b)
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range got.Objects {
		f, _ := ObjectFingerprint(o.Object)
		if f != fp || o.Fingerprint != fp {
			t.Fatal("fingerprint changed after DecodePayload")
		}
	}
	if _, err := DecodePayload(append(b, []byte(` {}`)...)); err == nil {
		t.Fatal("trailing data accepted")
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
	if !strings.Contains(s, "entry") || !strings.Contains(s, "objects/core/configmap/ns/c.yaml") {
		t.Fatal("manifest lacks source or object file")
	}
}
