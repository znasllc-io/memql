package recoverybundle

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// The check fixture: one Secret of each class as a bundle's manifest records
// it, and a cluster that holds them. Values are synthetic and named after
// nothing real; each is distinctive so a leak into the report is findable.
var (
	fxCheckClusterOnly = []byte("fx-check-cluster-only-7d1e")
	fxCheckKeyVault    = []byte("fx-check-key-vault-7d1e")
	fxCheckCertKey     = []byte("fx-check-cert-key-7d1e")
	fxCheckBinary      = []byte{0x00, 0xff, 0x7d, 0x1e}
)

// checkSecrets are the Secrets the fixture's bundle captured, as open's
// manifest.json names them.
func checkSecrets() []SecretEntry {
	return []SecretEntry{
		{Namespace: fxAppNS, Name: "memql-calls-media", Type: "Opaque", Class: ClassClusterOnly,
			Data: map[string][]byte{"API_SECRET": fxCheckClusterOnly, "DER": fxCheckBinary, "EMPTY": {}}},
		{Namespace: fxAppNS, Name: "memql-secrets", Type: "Opaque", Class: ClassKeyVault,
			Data: map[string][]byte{"DATABASE_PASSWORD": fxCheckKeyVault},
			Keys: map[string]KeySource{"DATABASE_PASSWORD": {VaultEntry: "fx-vault-db-password", ExternalSecret: "memql-secrets"}}},
		{Namespace: fxAppNS, Name: "custom-domain-tls", Type: "kubernetes.io/tls", Class: ClassCertificate,
			Data: map[string][]byte{"tls.key": fxCheckCertKey}},
		{Namespace: fxGitOpsNS, Name: "repo-instance", Type: "Opaque", Class: ClassClusterOnly,
			Data: map[string][]byte{}},
	}
}

func checkManifest() Manifest {
	p := &Payload{Format: 1, Secrets: checkSecrets()}
	return p.Manifest()
}

// newCheckCluster serves the fixture's Secrets as a rebuilt cluster holds
// them, each changed by edit first when edit is not nil.
func newCheckCluster(t *testing.T, edit func(s *SecretEntry) bool) *fakeAPI {
	t.Helper()
	f := newFakeAPI(t)
	f.serveKind("", "secrets", true)
	for _, s := range checkSecrets() {
		if edit != nil && !edit(&s) {
			continue
		}
		f.put("", "secrets", fxSecret(s.Namespace, s.Name, s.Type, s.Data, nil))
	}
	return f
}

// resultFor is the one result for a Secret key ("" for the Secret as a whole).
func resultFor(t *testing.T, r CheckReport, ns, secret, key string) CheckResult {
	t.Helper()
	var found []CheckResult
	for _, res := range r.Results {
		if res.Namespace == ns && res.Secret == secret && res.Key == key {
			found = append(found, res)
		}
	}
	if len(found) != 1 {
		t.Fatalf("%d results for %s/%s key %q, want 1", len(found), ns, secret, key)
	}
	return found[0]
}

func TestCheckStrictAllMatchPasses(t *testing.T) {
	f := newCheckCluster(t, nil)
	for _, strict := range []bool{false, true} {
		r, err := Check(context.Background(), f.api(), checkManifest(), strict)
		if err != nil {
			t.Fatalf("strict %v: Check: %v", strict, err)
		}
		if !r.Pass || r.Failures != 0 {
			t.Fatalf("strict %v: pass %v with %d failures, want a pass", strict, r.Pass, r.Failures)
		}
		// Every key is reported, and a Secret the bundle holds with no key is
		// reported as a whole, so its absence could not pass unseen.
		if len(r.Results) != 6 {
			t.Fatalf("strict %v: %d results, want 6 (5 keys and 1 Secret with none)", strict, len(r.Results))
		}
		for _, res := range r.Results {
			if res.State != CheckMatch || res.Fails {
				t.Errorf("strict %v: %s/%s %q is %s (fails %v), want match", strict, res.Namespace, res.Secret, res.Key, res.State, res.Fails)
			}
		}
		if got := resultFor(t, r, fxGitOpsNS, "repo-instance", ""); got.Class != string(ClassClusterOnly) {
			t.Errorf("the keyless Secret's class is %q", got.Class)
		}
	}
}

// The default mode is for a real rebuild (design record section 7, the check
// table): only a cluster-only Secret or key that is missing or different
// fails, because nothing else holds those values. A re-issued certificate, a
// value the vault holds newer, and keys the live Secret has beyond the
// bundle's are reported and pass.
func TestCheckDefaultModeTolerance(t *testing.T) {
	for _, tc := range []struct {
		name            string
		edit            func(s *SecretEntry) bool
		ns, secret, key string
		state           string
		fails           bool
		wantPass        bool
	}{
		{name: "a cluster-only value differs", edit: changeValue("memql-calls-media", "API_SECRET"),
			ns: fxAppNS, secret: "memql-calls-media", key: "API_SECRET", state: CheckDiffers, fails: true},
		{name: "a cluster-only binary value differs", edit: changeValue("memql-calls-media", "DER"),
			ns: fxAppNS, secret: "memql-calls-media", key: "DER", state: CheckDiffers, fails: true},
		{name: "a cluster-only key is missing", edit: dropKey("memql-calls-media", "EMPTY"),
			ns: fxAppNS, secret: "memql-calls-media", key: "EMPTY", state: CheckMissing, fails: true},
		{name: "a cluster-only Secret is missing", edit: dropSecret("memql-calls-media"),
			ns: fxAppNS, secret: "memql-calls-media", key: "API_SECRET", state: CheckMissing, fails: true},
		{name: "a keyless cluster-only Secret is missing", edit: dropSecret("repo-instance"),
			ns: fxGitOpsNS, secret: "repo-instance", key: "", state: CheckMissing, fails: true},
		{name: "a certificate differs (re-issued)", edit: changeValue("custom-domain-tls", "tls.key"),
			ns: fxAppNS, secret: "custom-domain-tls", key: "tls.key", state: CheckDiffers, wantPass: true},
		{name: "a certificate is missing (not applied, re-issuance pending)", edit: dropSecret("custom-domain-tls"),
			ns: fxAppNS, secret: "custom-domain-tls", key: "tls.key", state: CheckMissing, wantPass: true},
		{name: "a key-vault value differs (the vault holds a newer one)", edit: changeValue("memql-secrets", "DATABASE_PASSWORD"),
			ns: fxAppNS, secret: "memql-secrets", key: "DATABASE_PASSWORD", state: CheckDiffers, wantPass: true},
		{name: "an extra live key", edit: addKey("memql-calls-media", "ADDED_LATER"),
			ns: fxAppNS, secret: "memql-calls-media", key: "ADDED_LATER", state: CheckExtra, wantPass: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCheckCluster(t, tc.edit)
			r, err := Check(context.Background(), f.api(), checkManifest(), false)
			if err != nil {
				t.Fatalf("Check: %v", err)
			}
			got := resultFor(t, r, tc.ns, tc.secret, tc.key)
			if got.State != tc.state || got.Fails != tc.fails {
				t.Fatalf("%s/%s %q is %s (fails %v), want %s (fails %v)", tc.ns, tc.secret, tc.key, got.State, got.Fails, tc.state, tc.fails)
			}
			if r.Pass != tc.wantPass {
				t.Fatalf("pass %v, want %v", r.Pass, tc.wantPass)
			}
			if want := countFailing(r); r.Failures != want || (r.Failures == 0) != r.Pass {
				t.Fatalf("failures %d with %d failing results, pass %v", r.Failures, want, r.Pass)
			}
		})
	}
}

// --strict is for a restore test: every captured Secret and key must be there
// with the value it was sealed with, in every class; extra live keys still
// pass, because a bundle cannot know what a later write added.
func TestCheckStrictFailsOnAnyDifference(t *testing.T) {
	for _, tc := range []struct {
		name            string
		edit            func(s *SecretEntry) bool
		ns, secret, key string
		state           string
		fails           bool
	}{
		{"a certificate differs", changeValue("custom-domain-tls", "tls.key"), fxAppNS, "custom-domain-tls", "tls.key", CheckDiffers, true},
		{"a certificate is missing", dropSecret("custom-domain-tls"), fxAppNS, "custom-domain-tls", "tls.key", CheckMissing, true},
		{"a key-vault value differs", changeValue("memql-secrets", "DATABASE_PASSWORD"), fxAppNS, "memql-secrets", "DATABASE_PASSWORD", CheckDiffers, true},
		{"a key-vault key is missing", dropKey("memql-secrets", "DATABASE_PASSWORD"), fxAppNS, "memql-secrets", "DATABASE_PASSWORD", CheckMissing, true},
		{"a cluster-only value differs", changeValue("memql-calls-media", "API_SECRET"), fxAppNS, "memql-calls-media", "API_SECRET", CheckDiffers, true},
		{"an extra live key", addKey("memql-secrets", "ADDED_LATER"), fxAppNS, "memql-secrets", "ADDED_LATER", CheckExtra, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newCheckCluster(t, tc.edit)
			r, err := Check(context.Background(), f.api(), checkManifest(), true)
			if err != nil {
				t.Fatalf("Check: %v", err)
			}
			got := resultFor(t, r, tc.ns, tc.secret, tc.key)
			if got.State != tc.state || got.Fails != tc.fails {
				t.Fatalf("%s/%s %q is %s (fails %v), want %s (fails %v)", tc.ns, tc.secret, tc.key, got.State, got.Fails, tc.state, tc.fails)
			}
			if r.Pass == tc.fails {
				t.Fatalf("pass %v with %d failures", r.Pass, r.Failures)
			}
		})
	}
}

// Results come in one order whatever the cluster's answers, so two runs can
// be compared line by line: by namespace, Secret, then key.
func TestCheckResultsAreSorted(t *testing.T) {
	f := newCheckCluster(t, addKey("memql-calls-media", "AAA_ADDED"))
	r, err := Check(context.Background(), f.api(), checkManifest(), true)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	if !slices.IsSortedFunc(r.Results, func(a, b CheckResult) int {
		return strings.Compare(a.Namespace+"\x00"+a.Secret+"\x00"+a.Key, b.Namespace+"\x00"+b.Secret+"\x00"+b.Key)
	}) {
		t.Fatal("the results are not sorted by namespace, Secret and key")
	}
}

// The report names Secrets and keys and says how they compare. It never holds
// a value, a digest of one, or a piece of either: check runs as a Job whose
// log anyone with pod-log access in the rebuilt cluster reads.
func TestCheckOutputHasNoValues(t *testing.T) {
	m := checkManifest()
	f := newCheckCluster(t, func(s *SecretEntry) bool {
		changeValue("memql-calls-media", "API_SECRET")(s)
		addKey("memql-secrets", "LIVE_ONLY")(s)
		return true
	})
	r, err := Check(context.Background(), f.api(), m, true)
	if err != nil {
		t.Fatalf("Check: %v", err)
	}
	out, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	values := [][]byte{fxCheckClusterOnly, fxCheckKeyVault, fxCheckCertKey, fxCheckBinary, []byte("fx-check-changed-7d1e"), []byte("fx-check-added-7d1e")}
	for _, v := range values {
		if bytes.Contains(out, v) || bytes.Contains(out, []byte(base64.StdEncoding.EncodeToString(v))) {
			t.Fatal("the report holds a value, or its base64")
		}
		if fp := ValueFingerprint(v); bytes.Contains(out, []byte(strings.TrimPrefix(fp, "sha256:"))) {
			t.Fatal("the report holds a value's digest")
		}
	}
	for _, s := range m.Secrets {
		for _, k := range s.Keys {
			if bytes.Contains(out, []byte(strings.TrimPrefix(k.Fingerprint, "sha256:"))) {
				t.Fatal("the report holds a digest from the manifest")
			}
		}
	}
	if bytes.Contains(out, []byte("fx-vault-db-password")) {
		t.Fatal("the report names a vault entry; it reports names and states only")
	}
}

// A Secret that cannot be read for a reason other than its absence is not a
// result: a 403 is a grant the check Job lacks, which says nothing about the
// rebuild, so it stops the check as a prerequisite, naming the Secret and not
// passing.
func TestCheckForbiddenIsAPrerequisite(t *testing.T) {
	f := newCheckCluster(t, nil)
	f.answer("/api/v1/namespaces/"+fxGitOpsNS+"/secrets/repo-instance", http.StatusForbidden, `{"kind":"Status","code":403,"message":"fx-body-7d1e"}`)
	_, err := Check(context.Background(), f.api(), checkManifest(), false)
	var pe *PrerequisiteError
	if !errors.As(err, &pe) || !strings.Contains(err.Error(), fxGitOpsNS+"/repo-instance") {
		t.Fatalf("Check: %v, want a *PrerequisiteError naming the Secret", err)
	}
	if strings.Contains(err.Error(), "fx-body-7d1e") {
		t.Fatal("the error carries the API server's answer body")
	}

	f = newCheckCluster(t, nil)
	f.answer("/api/v1/namespaces/"+fxAppNS+"/secrets/memql-secrets", http.StatusInternalServerError, `{"kind":"Status","code":500,"message":"fx-body-7d1e"}`)
	if _, err := Check(context.Background(), f.api(), checkManifest(), false); err == nil || strings.Contains(err.Error(), "fx-body-7d1e") {
		t.Fatalf("a 500 is %v, want an error without the answer's body", err)
	}
}

// ReadManifest takes only what open writes: format 1, and names and digests
// in the shapes a bundle holds. A name that is not a Kubernetes name would
// build a request path of its own, so it is refused before any request.
func TestReadManifestRefusesWhatOpenNeverWrites(t *testing.T) {
	good, err := json.Marshal(checkManifest())
	if err != nil {
		t.Fatal(err)
	}
	if m, err := ReadManifest(good); err != nil || len(m.Secrets) != 4 {
		t.Fatalf("ReadManifest of open's manifest: %d Secrets, %v", len(m.Secrets), err)
	}
	for _, tc := range []struct {
		name string
		edit func(m *Manifest)
	}{
		{"a later format", func(m *Manifest) { m.Format = 2 }},
		{"no format", func(m *Manifest) { m.Format = 0 }},
		{"a namespace that is a path", func(m *Manifest) { m.Secrets[0].Namespace = "memql/secrets/x" }},
		{"a name that walks up", func(m *Manifest) { m.Secrets[0].Name = "../../nodes" }},
		{"an empty name", func(m *Manifest) { m.Secrets[0].Name = "" }},
		{"an unknown class", func(m *Manifest) { m.Secrets[0].Class = "vault" }},
		{"a key that is no Secret key", func(m *Manifest) {
			m.Secrets[0].Keys["a/b"] = m.Secrets[0].Keys["API_SECRET"]
		}},
		{"a digest of another shape", func(m *Manifest) {
			k := m.Secrets[0].Keys["API_SECRET"]
			k.Fingerprint = "md5:00"
			m.Secrets[0].Keys["API_SECRET"] = k
		}},
		{"a Secret twice", func(m *Manifest) { m.Secrets = append(m.Secrets, m.Secrets[0]) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := checkManifest()
			tc.edit(&m)
			b, err := json.Marshal(m)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := ReadManifest(b); !errors.Is(err, ErrUnsupported) {
				t.Fatalf("ReadManifest: %v, want ErrUnsupported", err)
			}
		})
	}
	for _, bad := range []string{"", "null", "[]", `{"format":1}trailing`, "not json"} {
		if _, err := ReadManifest([]byte(bad)); !errors.Is(err, ErrUnsupported) {
			t.Errorf("ReadManifest(%q): %v, want ErrUnsupported", bad, err)
		}
	}
}

// check reads exactly the Secrets the manifest names, one GET each, and lists
// nothing: the Job's grant can then be get on secrets in those namespaces.
func TestCheckReadsOnlyTheManifestsSecrets(t *testing.T) {
	f := newCheckCluster(t, nil)
	f.put("", "secrets", fxSecret(fxAppNS, "not-in-the-bundle", "Opaque", map[string][]byte{"k": []byte("x")}, nil))
	if _, err := Check(context.Background(), f.api(), checkManifest(), true); err != nil {
		t.Fatalf("Check: %v", err)
	}
	var got []string
	for _, r := range f.requested() {
		got = append(got, r)
		if !strings.HasPrefix(r, "GET /api/v1/namespaces/") || strings.Contains(r, "?") || strings.Contains(r, "not-in-the-bundle") {
			t.Errorf("check asked %q", r)
		}
	}
	if len(got) != 4 {
		t.Fatalf("check made %d requests, want one GET per Secret (4)", len(got))
	}
}

func countFailing(r CheckReport) int {
	n := 0
	for _, res := range r.Results {
		if res.Fails {
			n++
		}
	}
	return n
}

// The edits newCheckCluster applies. Each returns false to leave the Secret
// out of the cluster.

func changeValue(secret, key string) func(s *SecretEntry) bool {
	return func(s *SecretEntry) bool {
		if s.Name == secret {
			s.Data = cloneData(s.Data)
			s.Data[key] = []byte("fx-check-changed-7d1e")
		}
		return true
	}
}

func dropKey(secret, key string) func(s *SecretEntry) bool {
	return func(s *SecretEntry) bool {
		if s.Name == secret {
			s.Data = cloneData(s.Data)
			delete(s.Data, key)
		}
		return true
	}
}

func addKey(secret, key string) func(s *SecretEntry) bool {
	return func(s *SecretEntry) bool {
		if s.Name == secret {
			s.Data = cloneData(s.Data)
			s.Data[key] = []byte("fx-check-added-7d1e")
		}
		return true
	}
}

func dropSecret(secret string) func(s *SecretEntry) bool {
	return func(s *SecretEntry) bool { return s.Name != secret }
}

func cloneData(d map[string][]byte) map[string][]byte {
	out := make(map[string][]byte, len(d))
	for k, v := range d {
		out[k] = v
	}
	return out
}
