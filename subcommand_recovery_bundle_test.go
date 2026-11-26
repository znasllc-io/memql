package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/znasllc-io/memql/component/backup"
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

func runRecoveryBundleForTest(args []string, stdin string, env map[string]string) (code int, stdout, stderr string) {
	var out, errOut bytes.Buffer
	code = runRecoveryBundle(context.Background(), args, strings.NewReader(stdin), &out, &errOut, envOf(env))
	return code, out.String(), errOut.String()
}

// A binary built without the routing case would treat this name as a start-up
// argument and boot a whole node under a ServiceAccount that reads every
// Secret. Run under both build variants (`go test` and `go test -tags
// identity`), this proves each table has the case.
func TestRecoveryBundleSubcommandIsRouted(t *testing.T) {
	handled, code := dispatchSubcommand([]string{"recovery-bundle", "--help"})
	if !handled {
		t.Fatal("`memql recovery-bundle` is not routed; it would fall through to the server bootstrap")
	}
	if code != 0 {
		t.Fatalf("`recovery-bundle --help` exited %d, want 0", code)
	}
}

func TestRecoveryBundleUnknownVerbIsExit2(t *testing.T) {
	for _, args := range [][]string{nil, {"nonsense"}, {"--nonsense"}, {fxRecoveryKey}} {
		code, stdout, stderr := runRecoveryBundleForTest(args, "", nil)
		if code != 2 {
			t.Errorf("%d args: exit %d, want 2", len(args), code)
		}
		if stdout != "" {
			t.Errorf("%d args: an unknown verb wrote to stdout", len(args))
		}
		if strings.Contains(stderr, fxRecoveryKey) {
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
// pasted into the wrong flag would otherwise reach the job's log.
func TestSealFlagsRefuseWhatCannotWork(t *testing.T) {
	key := fxRecoveryKey
	for _, args := range [][]string{
		{"--namespace=Memql"},
		{"--namespace=" + key},
		{"--namespaces=memql,,argocd"},
		{"--namespaces=argocd,memql"},
		{"--namespaces=memql,Bad"},
		{"--cluster=Bad_Name"},
		{"--container=ab"},
		{"--container=Bundles"},
		{"--container=a--b"},
		{"--master-key=memql/memql-secrets"},
		{"--master-key=" + key},
		{"--exclude=memql"},
		{"--exclude=memql/"},
		{"--exclude=memql/a["},
		{"--exclude=kube-system/x"},
		{"--exclude=Bad/x"},
		{"--offsite-secret=Bad_Name"},
		{"--expect-key-fingerprint=0123"},
		{"--expect-key-fingerprint=0123456789ABCDEF"},
		{"--expect-key-fingerprint=" + key},
		{"--wait=0"},
		{"--wait=-1h"},
		{"--wait=forever"},
		{"--wait=" + key},
		{"--nonsense"},
		{"--" + key},
		{"--=" + key},
		{"-" + key + "=x"},
		{"positional"},
		{key},
	} {
		env := envOf(map[string]string{"POD_NAMESPACE": "memql"})
		if _, err := parseSealFlags(args, env); err == nil {
			t.Errorf("parseSealFlags accepted %d flag(s) it should refuse (case %q)", len(args), redactedCase(args, key))
			continue
		} else if strings.Contains(err.Error(), key) {
			t.Errorf("the refusal of case %q quotes the value", redactedCase(args, key))
		}

		code, stdout, stderr := runRecoveryBundleForTest(append([]string{"seal"}, args...), "", map[string]string{"POD_NAMESPACE": "memql"})
		if code != 2 {
			t.Errorf("case %q: exit %d, want 2", redactedCase(args, key), code)
			continue
		}
		e := oneJSONLine(t, stdout)
		if e["ok"] != false || e["outcome"] != recoverybundle.OutcomeRefused {
			t.Errorf("case %q: the envelope is not a refusal", redactedCase(args, key))
		}
		if strings.Contains(stdout+stderr, key) {
			t.Errorf("case %q: the output quotes the value", redactedCase(args, key))
		}
	}
}

// redactedCase names a test case without the key it carries.
func redactedCase(args []string, key string) string {
	return strings.ReplaceAll(strings.Join(args, " "), key, "<key>")
}

// Outside a pod there is no API server to read: exit 4, with the envelope.
func TestRecoveryBundleSealOutsideAClusterIsExit4(t *testing.T) {
	t.Setenv("KUBERNETES_SERVICE_HOST", "")
	code, stdout, _ := runRecoveryBundleForTest([]string{"seal"}, "", map[string]string{"POD_NAMESPACE": "memql"})
	if code != 4 {
		t.Fatalf("exit %d, want 4", code)
	}
	if e := oneJSONLine(t, stdout); e["ok"] != false || e["outcome"] != recoverybundle.OutcomeFailed {
		t.Fatal("the envelope is not a failure")
	}
}
