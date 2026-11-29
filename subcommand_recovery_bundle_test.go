package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"gopkg.in/yaml.v3"

	"github.com/znasllc-io/memql/component/backup"
	"github.com/znasllc-io/memql/component/deploycontrol"
	"github.com/znasllc-io/memql/component/recoverybundle"
)

// The night itself is tested in component/recoverybundle. What is tested here
// is the part a CronJob and an operator read: that the binary routes to it,
// what its flags mean, the one JSON line on stdout, and the exit code.

// fxRecoveryKey is a synthetic master key, named after nothing real.
var fxRecoveryKey = strings.Repeat("4f1c", 16)

func envOf(vars map[string]string) func(string) string {
	return func(name string) string { return vars[name] }
}

// noAPI is the API constructor every test passes unless it serves its own: a
// test binary may run inside a pod, and nothing here may reach that cluster.
func noAPI() (recoverybundle.API, error) {
	return nil, errors.New("no Kubernetes API in this test")
}

func runRecoveryBundleForTest(args []string, stdin string, env map[string]string) (code int, stdout, stderr string) {
	return runRecoveryBundleWith(args, stdin, env, noAPI)
}

func runRecoveryBundleWith(args []string, stdin string, env map[string]string, newAPI newAPIFunc) (code int, stdout, stderr string) {
	var out, errOut bytes.Buffer
	code = runRecoveryBundle(context.Background(), args, strings.NewReader(stdin), &out, &errOut, envOf(env), newAPI)
	return code, out.String(), errOut.String()
}

// A binary built without the routing case would treat this name as a start-up
// argument and boot a whole node under a ServiceAccount that reads every
// Secret. Run under both build variants (`go test` and `go test -tags
// identity`), this proves each table has the case. The routed command writes
// to the process's own stderr, which is captured here.
func TestRecoveryBundleSubcommandIsRouted(t *testing.T) {
	captured, err := os.CreateTemp(t.TempDir(), "stderr")
	if err != nil {
		t.Fatal(err)
	}
	realStderr := os.Stderr
	os.Stderr = captured
	// Restored however the test ends, so no later test writes into the file.
	t.Cleanup(func() { os.Stderr = realStderr })
	handled, code := dispatchSubcommand([]string{"recovery-bundle", "--help"})
	os.Stderr = realStderr
	if err := captured.Close(); err != nil {
		t.Fatal(err)
	}
	if !handled {
		t.Fatal("`memql recovery-bundle` is not routed; it would fall through to the server bootstrap")
	}
	if code != 0 {
		t.Fatalf("`recovery-bundle --help` exited %d, want 0", code)
	}
	if usage, err := os.ReadFile(captured.Name()); err != nil || !strings.Contains(string(usage), "usage: memql recovery-bundle") {
		t.Fatalf("the routed command printed no usage (%v)", err)
	}
}

func TestRecoveryBundleUnknownVerbIsExit2(t *testing.T) {
	for _, tc := range []struct {
		args []string
		why  string
	}{
		{nil, "no verb"},
		{[]string{"nonsense"}, "unknown verb"},
		{[]string{"--nonsense"}, "unknown verb"},
		{[]string{fxRecoveryKey}, "unknown verb"},
	} {
		code, stdout, stderr := runRecoveryBundleForTest(tc.args, "", nil)
		if code != 2 {
			t.Errorf("%d args: exit %d, want 2", len(tc.args), code)
		}
		if want := `{"ok":false,"outcome":"refused","error":"` + tc.why + `"}` + "\n"; stdout != want {
			t.Errorf("%d args: stdout %q, want %q", len(tc.args), redactedCase([]string{stdout}, fxRecoveryKey), want)
		}
		if strings.Contains(stdout+stderr, fxRecoveryKey) {
			t.Error("the refusal of an unknown verb echoes it")
		}
	}
	for _, verb := range []string{"--help", "-h", "help"} {
		if code, _, stderr := runRecoveryBundleForTest([]string{verb}, "", nil); code != 0 || !strings.Contains(stderr, "seal") {
			t.Errorf("%s: exit %d, usage naming the verbs %v", verb, code, strings.Contains(stderr, "seal"))
		}
	}
}

// oneJSONLine decodes stdout, which must be exactly one line of JSON.
func oneJSONLine(t *testing.T, stdout string) map[string]any {
	t.Helper()
	if strings.Count(stdout, "\n") != 1 || !strings.HasSuffix(stdout, "\n") {
		t.Fatalf("stdout is %d lines, want exactly one JSON line", strings.Count(stdout, "\n"))
	}
	var v map[string]any
	if err := json.Unmarshal([]byte(stdout), &v); err != nil {
		t.Fatalf("stdout is not one JSON object: %v", err)
	}
	return v
}

func TestKeyFingerprintPrintsOneJSONLine(t *testing.T) {
	want := backup.KeyFingerprint(fxRecoveryKey)

	code, stdout, stderr := runRecoveryBundleForTest([]string{"key-fingerprint", "--key-file=-"}, fxRecoveryKey+"\n", nil)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	if stdout != `{"keyFingerprint":"`+want+`"}`+"\n" {
		t.Fatalf("stdout = %q, want the fingerprint backup.KeyFingerprint gives", stdout)
	}
	if strings.Contains(stdout+stderr, fxRecoveryKey) {
		t.Fatal("key-fingerprint echoes the key")
	}

	// From a file, in the other case: the same key, the same fingerprint (the
	// canonical form the bundle header carries).
	path := filepath.Join(t.TempDir(), "master.key")
	if err := os.WriteFile(path, []byte(strings.ToUpper(fxRecoveryKey)), 0o600); err != nil {
		t.Fatal(err)
	}
	code, stdout, _ = runRecoveryBundleForTest([]string{"key-fingerprint", "--key-file=" + path}, "", nil)
	if code != 0 || oneJSONLine(t, stdout)["keyFingerprint"] != want {
		t.Fatalf("exit %d: the key read from a file in upper case has another fingerprint", code)
	}

	for _, tc := range []struct {
		name  string
		args  []string
		stdin string
		code  int
	}{
		{"no key file", []string{"key-fingerprint"}, "", 2},
		{"a key file that does not exist", []string{"key-fingerprint", "--key-file=" + filepath.Join(t.TempDir(), "absent")}, "", 4},
		{"not a key", []string{"key-fingerprint", "--key-file=-"}, "fx-not-a-master-key-7d3e\n", 2},
		{"a key and more", []string{"key-fingerprint", "--key-file=-"}, fxRecoveryKey + fxRecoveryKey, 2},
		{"an argument", []string{"key-fingerprint", "--key-file=-", fxRecoveryKey}, fxRecoveryKey, 2},
		{"an unknown flag", []string{"key-fingerprint", "--key=" + fxRecoveryKey}, "", 2},
		{"a key as a flag", []string{"key-fingerprint", "--" + fxRecoveryKey}, "", 2},
		{"a malformed flag", []string{"key-fingerprint", "--=" + fxRecoveryKey}, "", 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, stdout, stderr := runRecoveryBundleForTest(tc.args, tc.stdin, nil)
			if code != tc.code {
				t.Fatalf("exit %d, want %d", code, tc.code)
			}
			if _, ok := oneJSONLine(t, stdout)["error"].(string); !ok {
				t.Fatal("a refusal's JSON line names no error")
			}
			if strings.Contains(stdout+stderr, fxRecoveryKey) || strings.Contains(stdout+stderr, "fx-not-a-master-key") {
				t.Fatal("a refusal echoes what it was given")
			}
			if strings.Contains(stdout+stderr, "got ") {
				t.Fatal("a refusal says how long the input was")
			}
		})
	}
}

func TestSealFlagsDefaultFromPodNamespace(t *testing.T) {
	opts, err := parseSealFlags(nil, envOf(map[string]string{"POD_NAMESPACE": "memql"}))
	if err != nil {
		t.Fatalf("parseSealFlags: %v", err)
	}
	want := recoverybundle.SealOptions{
		Namespace:     "memql",
		Namespaces:    []string{"memql"},
		Cluster:       "memql-db",
		Container:     "memql-recovery-bundles",
		MasterKey:     recoverybundle.SecretKeyRef{Namespace: "memql", Secret: "memql-secrets", Key: "MEMQL_MASTER_KEY"},
		Wait:          2 * time.Hour,
		EngineVersion: resolveVersionFn(),
	}
	if !sameSealOptions(opts, want) {
		t.Fatalf("defaults =\n%+v\nwant\n%+v", opts, want)
	}

	// --namespace wins over the environment, and the defaults follow it.
	opts, err = parseSealFlags([]string{"--namespace=tenant-a"}, envOf(map[string]string{"POD_NAMESPACE": "memql"}))
	if err != nil || opts.Namespace != "tenant-a" || !slices.Equal(opts.Namespaces, []string{"tenant-a"}) || opts.MasterKey.Namespace != "tenant-a" {
		t.Fatalf("with --namespace: %+v, %v", opts, err)
	}

	// Neither: there is no namespace to run in.
	if _, err := parseSealFlags(nil, envOf(nil)); err == nil {
		t.Fatal("parseSealFlags took no namespace from anywhere")
	}
}

func sameSealOptions(a, b recoverybundle.SealOptions) bool {
	return a.Namespace == b.Namespace && a.Cluster == b.Cluster && a.Container == b.Container &&
		a.OffsiteSecret == b.OffsiteSecret && a.ExpectKeyFingerprint == b.ExpectKeyFingerprint &&
		a.Retention == b.Retention && slices.Equal(a.Namespaces, b.Namespaces) && slices.Equal(a.Exclude, b.Exclude) &&
		a.MasterKey == b.MasterKey && a.Wait == b.Wait && a.Poll == b.Poll && a.EngineVersion == b.EngineVersion
}

func TestSealFlagsParseEveryFlag(t *testing.T) {
	opts, err := parseSealFlags([]string{
		"--namespace=memql", "--namespaces=memql, argocd", "--cluster=memql-db-2", "--container=bundles-x",
		"--master-key=memql/keys/MASTER_KEY", "--exclude=argocd/argocd-redis*", "--exclude=memql/scratch-?",
		"--offsite-secret=memql-recovery-offsite", "--expect-key-fingerprint=0123456789abcdef",
		"--retention=14d", "--wait=90m", "--engine-version=1.2.3",
	}, envOf(nil))
	if err != nil {
		t.Fatalf("parseSealFlags: %v", err)
	}
	want := recoverybundle.SealOptions{
		Namespace: "memql", Namespaces: []string{"memql", "argocd"}, Cluster: "memql-db-2", Container: "bundles-x",
		MasterKey: recoverybundle.SecretKeyRef{Namespace: "memql", Secret: "keys", Key: "MASTER_KEY"},
		Exclude:   []string{"argocd/argocd-redis*", "memql/scratch-?"}, OffsiteSecret: "memql-recovery-offsite",
		ExpectKeyFingerprint: "0123456789abcdef", Retention: "14d", Wait: 90 * time.Minute, EngineVersion: "1.2.3",
	}
	if !sameSealOptions(opts, want) {
		t.Fatalf("parsed =\n%+v\nwant\n%+v", opts, want)
	}
}

// A typo must never fail open, and no refusal quotes what it refused: a key
// pasted into the wrong flag would otherwise reach the job's log. Each refusal
// names its flag, in the error and as the bad-flag issue.
func TestSealFlagsRefuseWhatCannotWork(t *testing.T) {
	key := fxRecoveryKey
	for _, tc := range []struct {
		args []string
		flag string
	}{
		{[]string{"--namespace=Memql"}, "namespace"},
		{[]string{"--namespaces=memql,,argocd"}, "namespaces"},
		{[]string{"--namespaces=argocd,memql"}, "namespaces"},
		{[]string{"--namespaces=memql,Bad"}, "namespaces"},
		{[]string{"--cluster=Bad_Name"}, "cluster"},
		{[]string{"--container=ab"}, "container"},
		{[]string{"--container=Bundles"}, "container"},
		{[]string{"--container=a--b"}, "container"},
		{[]string{"--master-key=memql/memql-secrets"}, "master-key"},
		{[]string{"--exclude=memql"}, "exclude"},
		{[]string{"--exclude=memql/a["}, "exclude"},
		{[]string{"--exclude=memql/a/b"}, "exclude"},
		{[]string{"--exclude=kube-system/x"}, "exclude"},
		{[]string{"--exclude=Bad/x"}, "exclude"},
		{[]string{"--offsite-secret=Bad_Name"}, "offsite-secret"},
		{[]string{"--expect-key-fingerprint=0123"}, "expect-key-fingerprint"},
		{[]string{"--expect-key-fingerprint=0123456789ABCDEF"}, "expect-key-fingerprint"},
		{[]string{"--wait=0"}, "wait"},
		{[]string{"--wait=-1h"}, "wait"},
		{[]string{"--wait=forever"}, "wait"},

		// A master key pasted into a flag, whole or inside a name.
		{[]string{"--namespace=" + key}, "namespace"},
		{[]string{"--namespaces=memql," + key}, "namespaces"},
		{[]string{"--cluster=" + key}, "cluster"},
		{[]string{"--cluster=db-" + key}, "cluster"},
		{[]string{"--container=" + key}, "container"},
		{[]string{"--master-key=" + key}, "master-key"},
		{[]string{"--master-key=memql/s-" + key + "/K"}, "master-key"},
		{[]string{"--exclude=memql/" + key}, "exclude"},
		{[]string{"--exclude=" + key + "/x"}, "exclude"},
		{[]string{"--offsite-secret=" + key}, "offsite-secret"},
		{[]string{"--offsite-secret=off-" + key}, "offsite-secret"},
		{[]string{"--expect-key-fingerprint=" + key}, "expect-key-fingerprint"},
		{[]string{"--wait=" + key}, "wait"},

		// A flag given an empty value is not a flag left out.
		{[]string{"--namespace="}, "namespace"},
		{[]string{"--namespaces="}, "namespaces"},
		{[]string{"--cluster="}, "cluster"},
		{[]string{"--container="}, "container"},
		{[]string{"--master-key="}, "master-key"},
		{[]string{"--exclude="}, "exclude"},
		{[]string{"--exclude=memql/x", "--exclude= "}, "exclude"},
		{[]string{"--offsite-secret="}, "offsite-secret"},
		{[]string{"--expect-key-fingerprint="}, "expect-key-fingerprint"},
		{[]string{"--retention="}, "retention"},
		{[]string{"--wait="}, "wait"},
		{[]string{"--engine-version="}, "engine-version"},

		// What no flag names.
		{[]string{"--nonsense"}, "nonsense"},
		{[]string{"--" + key}, recoverybundle.UnknownFlag},
		{[]string{"--=" + key}, recoverybundle.UnknownFlag},
		{[]string{"-" + key + "=x"}, recoverybundle.UnknownFlag},
		{[]string{"positional"}, recoverybundle.ArgumentsFlag},
		{[]string{key}, recoverybundle.ArgumentsFlag},
	} {
		name := redactedCase(tc.args, key)
		env := envOf(map[string]string{"POD_NAMESPACE": "memql"})
		_, err := parseSealFlags(tc.args, env)
		var fe *sealFlagError
		switch {
		case err == nil:
			t.Errorf("parseSealFlags accepted case %q", name)
			continue
		case !errors.As(err, &fe) || fe.flag != tc.flag:
			t.Errorf("case %q: the refusal names flag %q, want %q", name, flagOfSeal(err), tc.flag)
		case strings.Contains(err.Error(), key):
			t.Errorf("the refusal of case %q quotes the value", name)
		case tc.flag != recoverybundle.UnknownFlag && tc.flag != recoverybundle.ArgumentsFlag && !strings.Contains(err.Error(), "-"+tc.flag):
			t.Errorf("case %q: the refusal's text does not name the flag", name)
		}

		code, stdout, stderr := runRecoveryBundleForTest(append([]string{"seal"}, tc.args...), "", map[string]string{"POD_NAMESPACE": "memql"})
		if code != 2 {
			t.Errorf("case %q: exit %d, want 2", name, code)
			continue
		}
		e := oneJSONLine(t, stdout)
		if e["ok"] != false || e["outcome"] != recoverybundle.OutcomeRefused {
			t.Errorf("case %q: the envelope is not a refusal", name)
		}
		issues, _ := e["issues"].([]any)
		if len(issues) == 0 || issues[0] != "bad-flag:"+tc.flag {
			t.Errorf("case %q: issues %v, want bad-flag:%s first", name, issues, tc.flag)
		}
		if strings.Contains(stdout+stderr, key) {
			t.Errorf("case %q: the output quotes the value", name)
		}
	}
}

func flagOfSeal(err error) string {
	var fe *sealFlagError
	if errors.As(err, &fe) {
		return fe.flag
	}
	return ""
}

// statusAPI is a Kubernetes API server holding nothing but status records: a
// GET answers 404 until a POST creates one, and every write is kept.
type statusAPI struct {
	srv    *httptest.Server
	mu     sync.Mutex
	writes []statusWrite
}

type statusWrite struct {
	method, path string
	body         []byte
}

func newStatusAPI(t *testing.T) *statusAPI {
	t.Helper()
	s := &statusAPI{}
	s.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		s.mu.Lock()
		defer s.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch r.Method {
		case http.MethodGet:
			for _, wr := range s.writes {
				if wr.path+"/"+recoverybundle.StatusConfigMap == r.URL.Path {
					_, _ = w.Write(wr.body)
					return
				}
			}
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"kind":"Status","code":404}`))
		case http.MethodPost:
			s.writes = append(s.writes, statusWrite{method: r.Method, path: r.URL.Path, body: body})
			w.WriteHeader(http.StatusCreated)
			_, _ = w.Write(body)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(s.srv.Close)
	return s
}

func (s *statusAPI) newAPI() (recoverybundle.API, error) {
	return deploycontrol.NewClusterAPIWith(s.srv.URL, "", s.srv.Client()), nil
}

func (s *statusAPI) written() []statusWrite {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.writes)
}

// A seal its flags stopped is still recorded, as bad-flag:<flag>: in
// --namespace when that is valid, else in $POD_NAMESPACE, else nowhere.
func TestSealRefusedFlagIsRecorded(t *testing.T) {
	key := fxRecoveryKey
	for _, tc := range []struct {
		name      string
		args      []string
		pod       string
		namespace string // where the record goes; "" for nowhere
		issue     string
	}{
		{"a bad cluster", []string{"--namespace=tenant-a", "--cluster=db-" + key}, "memql", "tenant-a", "bad-flag:cluster"},
		{"a bad namespace falls back to the pod's", []string{"--namespace=" + key}, "memql", "memql", "bad-flag:namespace"},
		{"an unknown flag", []string{"--nonsense"}, "memql", "memql", "bad-flag:nonsense"},
		{"neither namespace valid", []string{"--namespace=Bad"}, "Bad_Too", "", "bad-flag:namespace"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			api := newStatusAPI(t)
			code, stdout, stderr := runRecoveryBundleWith(append([]string{"seal"}, tc.args...), "", map[string]string{"POD_NAMESPACE": tc.pod}, api.newAPI)
			if code != 2 {
				t.Fatalf("exit %d, want 2", code)
			}
			e := oneJSONLine(t, stdout)
			issues, _ := e["issues"].([]any)
			writes := api.written()
			if tc.namespace == "" {
				if len(writes) != 0 || !slices.Contains(issues, any(recoverybundle.IssueStatusNotWritten)) {
					t.Fatalf("%d records written, issues %v; want none, and status-not-written", len(writes), issues)
				}
				return
			}
			if len(writes) != 1 || writes[0].path != "/api/v1/namespaces/"+tc.namespace+"/configmaps" {
				t.Fatalf("records written %d (first at %v); want one in namespace %s", len(writes), writes, tc.namespace)
			}
			var cm struct {
				Data map[string]string `json:"data"`
			}
			if err := json.Unmarshal(writes[0].body, &cm); err != nil {
				t.Fatal(err)
			}
			if cm.Data["issues"] != tc.issue || cm.Data["lastAttemptAt"] == "" || cm.Data["lastSuccessAt"] != "" {
				t.Fatalf("record: issues %q, lastAttemptAt %q, lastSuccessAt %q", cm.Data["issues"], cm.Data["lastAttemptAt"], cm.Data["lastSuccessAt"])
			}
			if !slices.Equal(issues, []any{tc.issue}) {
				t.Fatalf("envelope issues %v, want only %q", issues, tc.issue)
			}
			if strings.Contains(stdout+stderr+string(writes[0].body), key) {
				t.Fatal("the refused value reached the output or the record")
			}
		})
	}
}

// redactedCase names a test case without the key it carries.
func redactedCase(args []string, key string) string {
	return strings.ReplaceAll(strings.Join(args, " "), key, "<key>")
}

// Outside a pod there is no API server to read: exit 4, with the envelope. The
// production constructor runs here, kept from any cluster the test binary runs
// in by the empty KUBERNETES_SERVICE_HOST it checks first.
func TestRecoveryBundleSealOutsideAClusterIsExit4(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	code, stdout, _ := runRecoveryBundleWith([]string{"seal"}, "", map[string]string{"POD_NAMESPACE": "memql"}, inClusterAPI)
	if code != 4 {
		t.Fatalf("exit %d, want 4", code)
	}
	if e := oneJSONLine(t, stdout); e["ok"] != false || e["outcome"] != recoverybundle.OutcomeFailed {
		t.Fatal("the envelope is not a failure")
	}
}

// The open verb: a bundle and the master key to a restore tree. What open
// writes is tested in component/recoverybundle; here, the flags, the
// fingerprints printed before decrypting, the one JSON line and the exit code.

// fxOpenPassword is the small bundle's one ordinary Secret value.
const fxOpenPassword = "fx-open-password-5e2a"

// openTestBundle is a small bundle sealed with fxRecoveryKey: a Secret whose
// master key place was withheld (the key was stored with a trailing newline),
// a Secret with a value that is not UTF-8, and one Namespace.
func openTestBundle(t *testing.T) []byte {
	t.Helper()
	ns, err := recoverybundle.DecodeObject([]byte(`{"apiVersion":"v1","kind":"Namespace","metadata":{"name":"memql"}}`))
	if err != nil {
		t.Fatal(err)
	}
	fp, err := recoverybundle.ObjectFingerprint(ns)
	if err != nil {
		t.Fatal(err)
	}
	p := recoverybundle.Payload{
		Format: 1, CreatedAt: time.Date(2026, 11, 25, 3, 10, 0, 0, time.UTC), EngineVersion: "0.31.99-test",
		Installation: recoverybundle.Installation{Namespace: "memql"},
		MasterKey: recoverybundle.MasterKeyInfo{
			Fingerprint: backup.KeyFingerprint(fxRecoveryKey),
			Withheld: []recoverybundle.WithheldPlace{{
				Namespace: "memql", Secret: "memql-secrets", Key: "MEMQL_MASTER_KEY", Suffix: []byte("\n"), Form: "hex-lower",
			}},
		},
		Secrets: []recoverybundle.SecretEntry{
			{Namespace: "memql", Name: "media", Type: "Opaque", Class: recoverybundle.ClassClusterOnly,
				Data: map[string][]byte{"key": {0x00, 0x9f, 0xff}}},
			{Namespace: "memql", Name: "memql-secrets", Type: "Opaque", Class: recoverybundle.ClassClusterOnly,
				Data: map[string][]byte{"DATABASE_PASSWORD": []byte(fxOpenPassword)}},
		},
		LeftOut: []recoverybundle.LeftOutSecret{},
		Objects: []recoverybundle.ObjectEntry{{
			Kind: "Namespace", Version: "v1", Name: "memql", Set: recoverybundle.SetApply, Object: ns, Fingerprint: fp,
		}},
		Inventory: recoverybundle.Inventory{Nodes: []recoverybundle.NodeInfo{}, Workloads: []recoverybundle.WorkloadInfo{}, Applications: []recoverybundle.AppPin{}},
	}
	plain, err := json.Marshal(p)
	if err != nil {
		t.Fatal(err)
	}
	file, _, err := recoverybundle.Seal(fxRecoveryKey, plain, p.CreatedAt)
	if err != nil {
		t.Fatal(err)
	}
	return file
}

// openInputs writes the small bundle, and the key with a trailing newline, to
// files in a new directory.
func openInputs(t *testing.T) (bundle, keyFile, dir string) {
	t.Helper()
	dir = t.TempDir()
	bundle = filepath.Join(dir, "night.mrb")
	if err := os.WriteFile(bundle, openTestBundle(t), 0o600); err != nil {
		t.Fatal(err)
	}
	keyFile = filepath.Join(dir, "master.key")
	if err := os.WriteFile(keyFile, []byte(fxRecoveryKey+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return bundle, keyFile, dir
}

// openedValue reads one value of a Secret open wrote.
func openedValue(t *testing.T, path, key string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var s struct {
		Data map[string]string `yaml:"data"`
	}
	if err := yaml.Unmarshal(b, &s); err != nil {
		t.Fatal("a written Secret does not parse")
	}
	v, err := base64.StdEncoding.DecodeString(s.Data[key])
	if err != nil {
		t.Fatal("a written value is not base64")
	}
	return v
}

func TestRecoveryBundleOpenWritesTheTree(t *testing.T) {
	bundle, keyFile, dir := openInputs(t)
	out := filepath.Join(dir, "restore")
	code, stdout, stderr := runRecoveryBundleForTest([]string{"open", "--in=" + bundle, "--key-file=" + keyFile, "--out=" + out}, "", nil)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, redactedCase([]string{stderr}, fxRecoveryKey))
	}
	fp := backup.KeyFingerprint(fxRecoveryKey)
	e := oneJSONLine(t, stdout)
	if want := map[string]any{"ok": true, "out": out, "files": float64(5), "keyFingerprint": fp, "withheld": float64(1)}; !maps.Equal(e, want) {
		t.Fatalf("stdout = %v, want %v", e, want)
	}
	if !strings.HasPrefix(stdout, `{"ok":true,"out":`) {
		t.Fatal("the JSON line's fields are not in the documented order")
	}
	// Both fingerprints are printed, and printed before anything is written.
	if !strings.Contains(stderr, "fingerprint is "+fp) || !strings.Contains(stderr, "--key-file has fingerprint "+fp) {
		t.Fatalf("stderr does not name the bundle's and the key's fingerprints:\n%s", stderr)
	}
	if strings.Index(stderr, fp) > strings.Index(stderr, "wrote ") {
		t.Fatal("the fingerprints are printed after the tree was written")
	}

	if got := openedValue(t, filepath.Join(out, "secrets", "cluster-only", "memql", "memql-secrets.yaml"), "MEMQL_MASTER_KEY"); !bytes.Equal(got, []byte(fxRecoveryKey+"\n")) {
		t.Fatal("the master key is not written back byte for byte")
	}
	if got := openedValue(t, filepath.Join(out, "secrets", "cluster-only", "memql", "media.yaml"), "key"); !bytes.Equal(got, []byte{0x00, 0x9f, 0xff}) {
		t.Fatal("a value that is not UTF-8 is not written back byte for byte")
	}
	for _, name := range []string{"RESTORE.md", "manifest.json", "objects/core/namespace/_cluster/memql.yaml"} {
		if _, err := os.Stat(filepath.Join(out, filepath.FromSlash(name))); err != nil {
			t.Errorf("%s was not written", name)
		}
	}
	if strings.Contains(stdout+stderr, fxRecoveryKey) || strings.Contains(stdout+stderr, fxOpenPassword) {
		t.Fatal("the output carries the key or a value")
	}
}

func TestRecoveryBundleOpenReadsTheKeyFromStdin(t *testing.T) {
	bundle, _, dir := openInputs(t)
	out := filepath.Join(dir, "restore")
	code, stdout, stderr := runRecoveryBundleForTest([]string{"open", "--in=" + bundle, "--key-file=-", "--out=" + out, "--target-time=2026-11-25T02:30:00Z"},
		"  "+strings.ToUpper(fxRecoveryKey)+"\n", nil)
	if code != 0 {
		t.Fatalf("exit %d: %s", code, redactedCase([]string{stderr}, strings.ToUpper(fxRecoveryKey)))
	}
	if e := oneJSONLine(t, stdout); e["ok"] != true {
		t.Fatal("the JSON line is not a success")
	}
	if got := openedValue(t, filepath.Join(out, "secrets", "cluster-only", "memql", "memql-secrets.yaml"), "MEMQL_MASTER_KEY"); !bytes.Equal(got, []byte(fxRecoveryKey+"\n")) {
		t.Fatal("the master key typed in upper case is not written back as it was stored")
	}
}

func TestRecoveryBundleOpenWrongKeyIsExit3NamingBoth(t *testing.T) {
	bundle, _, dir := openInputs(t)
	other := strings.Repeat("7b2e", 16)
	out := filepath.Join(dir, "restore")
	code, stdout, stderr := runRecoveryBundleForTest([]string{"open", "--in=" + bundle, "--key-file=-", "--out=" + out}, other+"\n", nil)
	if code != 3 {
		t.Fatalf("exit %d, want 3", code)
	}
	e := oneJSONLine(t, stdout)
	msg, _ := e["error"].(string)
	for _, fp := range []string{backup.KeyFingerprint(fxRecoveryKey), backup.KeyFingerprint(other)} {
		if !strings.Contains(msg, fp) || !strings.Contains(stderr, fp) {
			t.Fatalf("the refusal does not name fingerprint %s in both the JSON line and stderr", fp)
		}
	}
	if e["ok"] != false || e["keyFingerprint"] != backup.KeyFingerprint(fxRecoveryKey) {
		t.Fatalf("the JSON line: ok %v, keyFingerprint %v; want a failure naming the bundle's key", e["ok"], e["keyFingerprint"])
	}
	if _, err := os.Stat(out); !errors.Is(err, fs.ErrNotExist) {
		t.Fatal("a refused open wrote --out")
	}
	if entries, _ := os.ReadDir(dir); len(entries) != 2 {
		t.Fatalf("a refused open left %d entries beside the inputs", len(entries)-2)
	}
	if strings.Contains(stdout+stderr, fxRecoveryKey) || strings.Contains(stdout+stderr, other) {
		t.Fatal("the refusal prints a key")
	}
}

// Every refusal is one JSON line naming no value: no key, no key's length, no
// file's contents.
func TestRecoveryBundleOpenRefusals(t *testing.T) {
	bundle, keyFile, dir := openInputs(t)
	key := fxRecoveryKey
	write := func(name string, b []byte) string {
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, b, 0o600); err != nil {
			t.Fatal(err)
		}
		return p
	}
	notAKey := write("not-a-key", []byte("fx-not-a-master-key-7d3e\n"))
	notABundle := write("not-a-bundle.mrb", []byte("fx-not-a-bundle-81c4\n"))
	sealed := openTestBundle(t)
	sealed[len(sealed)-20] ^= 0x01
	tampered := write("tampered.mrb", sealed)
	huge := filepath.Join(dir, "huge.mrb")
	f, err := os.Create(huge)
	if err != nil {
		t.Fatal(err)
	}
	if err := f.Truncate(recoverybundle.MaxFileBytes + 1); err != nil {
		t.Fatal(err)
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}
	full := filepath.Join(dir, "full")
	if err := os.Mkdir(full, 0o700); err != nil {
		t.Fatal(err)
	}
	write("full/kept.txt", []byte("kept"))
	fresh := func() string { return "--out=" + filepath.Join(t.TempDir(), "restore") }
	in, kf := "--in="+bundle, "--key-file="+keyFile

	for _, tc := range []struct {
		name  string
		args  []string
		stdin string
		code  int
		says  string // in the JSON line's error: the refusal is for this reason
	}{
		{"no flags", nil, "", 2, "--in is required"},
		{"no --in", []string{kf, fresh()}, "", 2, "--in is required"},
		{"no --key-file", []string{in, fresh()}, "", 2, "--key-file is required"},
		{"no --out", []string{in, kf}, "", 2, "--out is required"},
		{"an empty flag", []string{in, kf, fresh(), "--target-time="}, "", 2, "--target-time is set to an empty value"},
		{"a target time that is not one", []string{in, kf, fresh(), "--target-time=yesterday"}, "", 2, "--target-time is not an RFC 3339 time"},
		{"the bundle from stdin", []string{"--in=-", kf, fresh()}, "", 2, "stdin (-) is for --key-file"},
		{"the key as --key-file", []string{in, "--key-file=" + key, fresh()}, "", 2, "--key-file names a file"},
		{"the key as --in", []string{"--in=" + key, kf, fresh()}, "", 2, "--in names a file"},
		{"the key in --out", []string{in, kf, "--out=" + filepath.Join(t.TempDir(), "r-"+key)}, "", 2, "--out holds the form of a master key"},
		{"the key as a target time", []string{in, kf, fresh(), "--target-time=" + key}, "", 2, "--target-time is not an RFC 3339 time"},
		{"an unknown flag", []string{"--key=" + key}, "", 2, "flag provided but not defined"},
		{"a key as a flag", []string{"--" + key}, "", 2, "a name no flag has"},
		{"an argument", []string{in, kf, fresh(), key}, "", 2, "open takes flags only"},
		{"a key file holding no key", []string{in, "--key-file=" + notAKey, fresh()}, "", 2, "does not hold a master key"},
		{"stdin holding a key and more", []string{in, "--key-file=-", fresh()}, key + key, 2, "does not hold a master key"},
		{"a key file that does not exist", []string{in, "--key-file=" + filepath.Join(dir, "absent"), fresh()}, "", 4, "the key file cannot be read"},
		{"a bundle that does not exist", []string{"--in=" + filepath.Join(dir, "absent.mrb"), kf, fresh()}, "", 4, "the bundle file (--in) cannot be read"},
		{"a bundle that is a directory", []string{"--in=" + full, kf, fresh()}, "", 4, "the bundle file (--in) cannot be read"},
		{"not a bundle", []string{"--in=" + notABundle, kf, fresh()}, "", 3, "not a recovery bundle"},
		{"a changed byte", []string{"--in=" + tampered, kf, fresh()}, "", 3, "failed authentication"},
		{"over 128 MiB", []string{"--in=" + huge, kf, fresh()}, "", 3, "is over 128 MiB"},
		{"--out not empty", []string{in, kf, "--out=" + full}, "", 3, "--out is a directory that is not empty"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, stdout, stderr := runRecoveryBundleForTest(append([]string{"open"}, tc.args...), tc.stdin, nil)
			if code != tc.code {
				t.Fatalf("exit %d, want %d", code, tc.code)
			}
			e := oneJSONLine(t, stdout)
			if msg, ok := e["error"].(string); e["ok"] != false || !ok || !strings.Contains(msg, tc.says) {
				t.Fatalf("the JSON line is not a failure saying %q", tc.says)
			}
			if strings.Contains(stdout+stderr, key) || strings.Contains(stdout+stderr, "fx-not-a-master-key") ||
				strings.Contains(stdout+stderr, "fx-not-a-bundle") {
				t.Fatal("a refusal echoes what it was given")
			}
			if strings.Contains(stdout+stderr, "got ") {
				t.Fatal("a refusal says how long the input was")
			}
		})
	}
	if names, _ := os.ReadDir(full); len(names) != 1 {
		t.Fatal("the refused --out was changed")
	}
}

func TestRecoveryBundleOpenHelp(t *testing.T) {
	code, _, stderr := runRecoveryBundleForTest([]string{"open", "--help"}, "", nil)
	if code != 0 || !strings.Contains(stderr, "usage: memql recovery-bundle open") {
		t.Fatalf("open --help: exit %d, usage printed %v", code, strings.Contains(stderr, "usage: memql recovery-bundle open"))
	}
	if _, _, stderr := runRecoveryBundleForTest([]string{"--help"}, "", nil); !strings.Contains(stderr, "  open ") {
		t.Fatal("the verbs' usage does not list open")
	}
}

// openedClusterAPI is a rebuilt cluster holding the Secrets open wrote into
// out, as `kubectl create -R -f secrets/` leaves them: it answers a GET of each
// by namespace and name, and 404 for anything else. edit, when set, changes a
// Secret's data before it is served.
func openedClusterAPI(t *testing.T, out string, edit func(ns, name string, data map[string]any)) newAPIFunc {
	t.Helper()
	served := map[string][]byte{}
	err := filepath.WalkDir(filepath.Join(out, "secrets"), func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		var obj map[string]any
		if err := yaml.Unmarshal(b, &obj); err != nil {
			return errors.New("a Secret open wrote does not parse")
		}
		meta, _ := obj["metadata"].(map[string]any)
		ns, _ := meta["namespace"].(string)
		name, _ := meta["name"].(string)
		data, _ := obj["data"].(map[string]any)
		if edit != nil {
			if data == nil {
				data = map[string]any{}
				obj["data"] = data
			}
			edit(ns, name, data)
		}
		served["/api/v1/namespaces/"+ns+"/secrets/"+name], err = json.Marshal(obj)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if b, ok := served[r.URL.Path]; ok && r.Method == http.MethodGet && r.URL.RawQuery == "" {
			_, _ = w.Write(b)
			return
		}
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"kind":"Status","code":404}`))
	}))
	t.Cleanup(srv.Close)
	return func() (recoverybundle.API, error) {
		return deploycontrol.NewClusterAPIWith(srv.URL, "", srv.Client()), nil
	}
}

// openForCheck opens the small bundle through the verb and returns the tree.
func openForCheck(t *testing.T) string {
	t.Helper()
	bundle, keyFile, dir := openInputs(t)
	out := filepath.Join(dir, "restore")
	if code, _, stderr := runRecoveryBundleForTest([]string{"open", "--in=" + bundle, "--key-file=" + keyFile, "--out=" + out}, "", nil); code != 0 {
		t.Fatalf("open: exit %d: %s", code, redactedCase([]string{stderr}, fxRecoveryKey))
	}
	return out
}

// What open writes, created into a cluster, passes check --strict: the
// manifest open wrote is the one check reads, and the master key's place
// (written back by open) matches too. One changed value fails it, by name.
func TestRecoveryBundleCheckPassesOnWhatOpenWrote(t *testing.T) {
	out := openForCheck(t)
	manifest := "--manifest=" + filepath.Join(out, "manifest.json")

	code, stdout, stderr := runRecoveryBundleWith([]string{"check", manifest, "--strict"}, "", nil, openedClusterAPI(t, out, nil))
	if code != 0 {
		t.Fatalf("check --strict of what open wrote: exit %d\n%s", code, stderr)
	}
	e := oneJSONLine(t, stdout)
	if e["pass"] != true || e["failures"] != float64(0) {
		t.Fatalf("stdout = %v, want a pass with no failures", e)
	}
	if !strings.HasPrefix(stdout, `{"pass":true,"failures":0,"results":[`) {
		t.Fatal("the JSON line's fields are not in the documented order")
	}
	if results, _ := e["results"].([]any); len(results) != 3 {
		t.Fatalf("%d results, want 3 (one per captured key)", len(results))
	}

	changed := openedClusterAPI(t, out, func(ns, name string, data map[string]any) {
		if name == "memql-secrets" {
			data["DATABASE_PASSWORD"] = base64.StdEncoding.EncodeToString([]byte("fx-check-rotated-77aa"))
		}
	})
	code, stdout, stderr = runRecoveryBundleWith([]string{"check", manifest, "--strict"}, "", nil, changed)
	if code != 1 {
		t.Fatalf("check --strict with a changed value: exit %d, want 1", code)
	}
	e = oneJSONLine(t, stdout)
	if e["pass"] != false || e["failures"] != float64(1) {
		t.Fatalf("stdout = %v, want one failure", e)
	}
	if !strings.Contains(stderr, "memql/memql-secrets DATABASE_PASSWORD: differs") {
		t.Fatalf("stderr does not name the key that differs:\n%s", stderr)
	}
	for _, v := range []string{fxRecoveryKey, fxOpenPassword, "fx-check-rotated-77aa"} {
		if strings.Contains(stdout+stderr, v) || strings.Contains(stdout+stderr, base64.StdEncoding.EncodeToString([]byte(v))) {
			t.Fatal("check prints a value")
		}
	}
}

// The default mode is a real rebuild's: here every captured Secret is
// cluster-only, so a missing one fails it too.
func TestRecoveryBundleCheckDefaultModeFailsOnAMissingClusterOnlySecret(t *testing.T) {
	out := openForCheck(t)
	if err := os.Remove(filepath.Join(out, "secrets", "cluster-only", "memql", "media.yaml")); err != nil {
		t.Fatal(err)
	}
	code, stdout, stderr := runRecoveryBundleWith([]string{"check", "--manifest=" + filepath.Join(out, "manifest.json")}, "", nil, openedClusterAPI(t, out, nil))
	if code != 1 {
		t.Fatalf("exit %d, want 1", code)
	}
	if e := oneJSONLine(t, stdout); e["pass"] != false {
		t.Fatalf("stdout = %v, want no pass", e)
	}
	if !strings.Contains(stderr, "memql/media key: missing") {
		t.Fatalf("stderr does not name the missing key:\n%s", stderr)
	}
}

// Every refusal is one JSON line with pass false, naming no value.
func TestRecoveryBundleCheckRefusals(t *testing.T) {
	out := openForCheck(t)
	manifest := filepath.Join(out, "manifest.json")
	dir := t.TempDir()
	notAManifest := filepath.Join(dir, "not-a-manifest.json")
	if err := os.WriteFile(notAManifest, []byte(`{"format":7,"secrets":[]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	key := fxRecoveryKey
	forbidden := func() (recoverybundle.API, error) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"kind":"Status","code":403,"message":"fx-check-body-90b1"}`))
		}))
		t.Cleanup(srv.Close)
		return deploycontrol.NewClusterAPIWith(srv.URL, "", srv.Client()), nil
	}
	for _, tc := range []struct {
		name   string
		args   []string
		newAPI newAPIFunc
		code   int
		says   string
	}{
		{"no flags", nil, noAPI, 2, "--manifest is required"},
		{"an empty --manifest", []string{"--manifest="}, noAPI, 2, "--manifest is set to an empty value"},
		{"the key as --manifest", []string{"--manifest=" + key}, noAPI, 2, "--manifest names a file"},
		{"an argument", []string{"--manifest=" + manifest, key}, noAPI, 2, "check takes flags only"},
		{"an unknown flag", []string{"--key=" + key}, noAPI, 2, "flag provided but not defined"},
		{"a bad --strict", []string{"--manifest=" + manifest, "--strict=" + key}, noAPI, 2, "a flag is malformed"},
		{"a manifest that does not exist", []string{"--manifest=" + filepath.Join(dir, "absent.json")}, noAPI, 4, "the manifest (--manifest) cannot be read"},
		{"a manifest that is a directory", []string{"--manifest=" + dir}, noAPI, 4, "the manifest (--manifest) cannot be read"},
		{"not a manifest", []string{"--manifest=" + notAManifest}, noAPI, 3, "manifest format 7"},
		{"no API", []string{"--manifest=" + manifest}, noAPI, 4, "no Kubernetes API in this process"},
		{"a forbidden Secret", []string{"--manifest=" + manifest}, forbidden, 4, "403 Forbidden"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, stdout, stderr := runRecoveryBundleWith(append([]string{"check"}, tc.args...), "", nil, tc.newAPI)
			if code != tc.code {
				t.Fatalf("exit %d, want %d", code, tc.code)
			}
			e := oneJSONLine(t, stdout)
			if msg, ok := e["error"].(string); e["pass"] != false || !ok || !strings.Contains(msg, tc.says) {
				t.Fatalf("the JSON line is not a failure saying %q", tc.says)
			}
			if strings.Contains(stdout+stderr, key) || strings.Contains(stdout+stderr, "fx-check-body-90b1") {
				t.Fatal("a refusal echoes what it was given, or the API server's answer")
			}
		})
	}
}

func TestRecoveryBundleCheckHelp(t *testing.T) {
	code, _, stderr := runRecoveryBundleForTest([]string{"check", "--help"}, "", nil)
	if code != 0 || !strings.Contains(stderr, "usage: memql recovery-bundle check") {
		t.Fatalf("check --help: exit %d", code)
	}
	if _, _, stderr := runRecoveryBundleForTest([]string{"--help"}, "", nil); !strings.Contains(stderr, "  check ") {
		t.Fatal("the verbs' usage does not list check")
	}
}
