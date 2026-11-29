package makehelp

// How a boolean make variable reaches a script.
//
// `$${PURGE:+--purge}` forwards a BARE flag whenever the variable is
// non-empty, so the script cannot tell PURGE=0 from PURGE=1: "0" is
// non-empty, and a bare flag is true. `make down PURGE=0` purged, and
// `make release ALLOW_OVERWRITE=0` allowed an overwrite of a write-once
// release tag. Every recipe that runs one of this repo's scripts forwards
// the value instead, `$${PURGE:+--purge="$${PURGE}"}`, and the script
// interprets it: a capability script with cap_bool, one that parses its own
// flags (release.sh, tag-submodules.sh) with scripts/lib/bool_flag.sh, which
// TestBoolFlagAgreesWithCapBool holds to the same vocabulary. A script that
// takes only the bare form is taught the valued one; the recipe is never the
// place to decide what "0" means.

import (
	"bufio"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
)

var (
	reRecipeScript = regexp.MustCompile(`\bbash[ \t]+(scripts/[A-Za-z0-9_./-]+\.sh)`)
	reBareForward  = regexp.MustCompile(`\$\$\{([A-Z_][A-Z0-9_]*):?\+--([a-z][a-z0-9-]*)\}`)
)

func TestRecipesForwardBooleanValues(t *testing.T) {
	root := repoRoot(t)
	f, err := os.Open(filepath.Join(root, "Makefile"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()

	scriptLines := 0
	script := "" // the script the current (possibly continued) command runs
	sc := bufio.NewScanner(f)
	for n := 1; sc.Scan(); n++ {
		line := sc.Text()
		if m := reRecipeScript.FindStringSubmatch(line); m != nil {
			script = m[1]
		}
		if script != "" {
			scriptLines++
			for _, m := range reBareForward.FindAllStringSubmatch(line, -1) {
				t.Errorf("Makefile:%d forwards %s to %s as a bare --%s, so %s=0 reads as true:\n    %s\n"+
					"Forward the value instead, $${%s:+--%s=\"$${%s}\"}, and read it in the script with "+
					"cap_bool (a capability script) or scripts/lib/bool_flag.sh.",
					n, m[1], script, m[2], m[1], strings.TrimSpace(line), m[1], m[2], m[1])
			}
		}
		if !strings.HasSuffix(line, `\`) {
			script = ""
		}
	}
	if err := sc.Err(); err != nil {
		t.Fatal(err)
	}
	if scriptLines == 0 {
		t.Fatal("found no recipe line that runs a script -- the scan stopped matching, " +
			"and it is watching nothing")
	}
}

// TestMakeDownPurgeZeroKeepsTheKubeconfigContext drives the real recipe.
//
// HERMETIC, AND IT HAS TO STAY SO. `make down` reaches three things outside the
// repository: it deletes the k3d cluster and its kubeconfig context (k3d, kubectl);
// it stops the local calls media server and removes that server's rendered
// credentials (scripts/media/local-down.sh: `docker compose down`, and
// ~/.memql/media); and on a purge it deletes the cluster's token signing key
// (~/.memql/k3d/<cluster>/service-account.key). So k3d, kubectl AND docker are
// stubs on a PATH prefix that log every call, and HOME is a temporary directory:
// the isolation scripts/k3d's own down tests use (down_purge_test.go).
//
// This test stubbed only k3d and kubectl when down.sh had only those two to reach.
// The media teardown and the signing key came later, and from then on every run of
// this package stopped the real media server of the machine it ran on and deleted
// that machine's real signing key (measured 2026-11-28: four memql-media
// containers before `go test ./scripts/make/`, none after). The assertions below
// on the stub docker and on the key under the temporary HOME are what fail if a
// stub goes missing. A step added to down.sh that reaches another tool or another
// path needs its stub here in the same change.
func TestMakeDownPurgeZeroKeepsTheKubeconfigContext(t *testing.T) {
	if _, err := exec.LookPath("make"); err != nil {
		t.Skip("make not available")
	}
	root := repoRoot(t)
	run := func(t *testing.T, purge string) (purged bool, calls string, keyKept bool) {
		t.Helper()
		dir := t.TempDir()
		home := t.TempDir()
		key := filepath.Join(home, ".memql", "k3d", "memql", "service-account.key")
		if err := os.MkdirAll(filepath.Dir(key), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(key, []byte("a test key, never a real one\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		stubs := map[string]string{
			"k3d": "#!/bin/sh\nprintf 'k3d %s\\n' \"$*\" >> \"$MAKE_DOWN_CALLS\"\n" +
				"if [ \"$1 $2\" = \"cluster list\" ]; then printf 'NAME SERVERS\\nmemql 1/1\\n'; fi\nexit 0\n",
			"kubectl": "#!/bin/sh\nprintf 'kubectl %s\\n' \"$*\" >> \"$MAKE_DOWN_CALLS\"\nexit 0\n",
			// A Docker with a running daemon, the Compose plugin and no media
			// containers: every question local-down.sh asks is answered yes, and
			// `compose down` succeeds having stopped nothing.
			"docker": "#!/bin/sh\nprintf 'docker %s\\n' \"$*\" >> \"$MAKE_DOWN_CALLS\"\nexit 0\n",
		}
		for name, body := range stubs {
			if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o755); err != nil {
				t.Fatal(err)
			}
		}
		log := filepath.Join(dir, "calls.log")
		cmd := exec.Command("make", "--no-print-directory", "-C", root, "down", "CLUSTER=memql", "PURGE="+purge)
		cmd.Env = append(os.Environ(), "PATH="+dir+string(os.PathListSeparator)+os.Getenv("PATH"), "MAKE_DOWN_CALLS="+log, "HOME="+home)
		var stdout, stderr strings.Builder
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("make down PURGE=%s: %v\n--- stdout ---\n%s--- stderr ---\n%s", purge, err, stdout.String(), stderr.String())
		}
		var env struct {
			Result struct {
				Purged bool `json:"purged"`
			} `json:"result"`
		}
		if err := json.Unmarshal([]byte(strings.TrimSpace(stdout.String())), &env); err != nil {
			t.Fatalf("stdout is not one envelope: %v\n%s", err, stdout.String())
		}
		b, _ := os.ReadFile(log)
		_, statErr := os.Stat(key)
		// The media server's teardown always runs `compose down`. Finding it in
		// the stubs' log is what shows the recipe reached the stub and not the
		// Docker of the machine running this test.
		if !strings.Contains(string(b), "docker compose --project-name memql-media down") {
			t.Errorf("make down PURGE=%s did not stop the media server through the stub docker, so it ran the real one or skipped the step:\n%s", purge, b)
		}
		return env.Result.Purged, string(b), statErr == nil
	}

	if purged, calls, keyKept := run(t, "0"); purged || strings.Contains(calls, "delete-context") || !keyKept {
		t.Errorf("make down PURGE=0 purged: the kubeconfig context or the signing key is gone (purged=%v, signing key kept=%v):\n%s", purged, keyKept, calls)
	}
	if purged, calls, keyKept := run(t, "1"); !purged || !strings.Contains(calls, "kubectl config delete-context k3d-memql") || keyKept {
		t.Errorf("make down PURGE=1 did not purge: the kubeconfig context or the signing key is still there (purged=%v, signing key kept=%v):\n%s", purged, keyKept, calls)
	}
}
