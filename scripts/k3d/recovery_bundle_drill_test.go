package k3d

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// Tests for scripts/k3d/recovery-bundle-drill.sh (capability
// k3d.recoveryBundleDrill): the restore test of a recovery bundle in a
// throwaway, CRD-only k3d cluster. Hermetic: k3d, kubectl and docker are stubs
// on a PATH prefix that record their arguments; no cluster is created and
// nothing is fetched.

// drillSentinel is the one Secret value in the fixture tree; nothing the drill
// prints may carry it.
const drillSentinel = "fx-drill-sentinel-value-1f2e"

const fakeDrillK3d = `#!/usr/bin/env bash
printf 'k3d %s\n' "$*" >> "$FAKE_LOG"
case "$1 $2" in
  "cluster list")
    if [ -n "${FAKE_EXISTING:-}" ]; then echo "[{\"name\":\"$FAKE_EXISTING\"}]"; else echo '[]'; fi ;;
  "cluster create") exit "${FAKE_CREATE_EXIT:-0}" ;;
  "kubeconfig get") printf 'apiVersion: v1\nkind: Config\n' ;;
  "image import") ;;
  "cluster delete") ;;
  *) echo "fake k3d: unexpected $*" >&2; exit 9 ;;
esac
`

const fakeDrillDocker = `#!/usr/bin/env bash
printf 'docker %s\n' "$*" >> "$FAKE_LOG"
if [ "$1 $2" = "image inspect" ] && [ -z "${FAKE_NO_IMAGE:-}" ]; then exit 0; fi
exit 1
`

// The fake kubectl renders one CRD and one Deployment per install, keeps the
// CRD file and the check manifests it is given, and answers the Job's state
// and its log as FAKE_JOB_STATE and FAKE_CHECK_LINE say.
const fakeDrillKubectl = `#!/usr/bin/env python3
import os, sys, shutil
args = sys.argv[1:]
log, state = os.environ['FAKE_LOG'], os.environ['FAKE_STATE']
with open(log, 'a') as f:
    f.write('kubectl ' + ' '.join(args) + '\n')
if args[:1] == ['kustomize']:
    name = os.path.basename(os.path.dirname(args[1].rstrip('/'))) + '-' + os.path.basename(args[1].rstrip('/'))
    print('apiVersion: apiextensions.k8s.io/v1\nkind: CustomResourceDefinition\nmetadata:\n  name: %s.example.test\nspec:\n  names:\n    kind: Thing\n---\napiVersion: apps/v1\nkind: Deployment\nmetadata:\n  name: %s-operator\nspec:\n  template:\n    spec:\n      containers:\n      - name: x\n        env:\n        - name: K\n          value: "kind: CustomResourceDefinition"\n' % (name, name))
    sys.exit(0)
if args[:1] != ['--kubeconfig']:
    sys.stderr.write('fake kubectl: a call without --kubeconfig\n')
    sys.exit(9)
rest = args[2:]
if rest[:1] == ['-n']:
    rest = rest[2:]
if rest[:3] == ['apply', '--server-side', '-f']:
    shutil.copy(rest[3], os.path.join(state, 'applied-crds.yaml'))
elif rest[:1] == ['apply'] and '-R' in rest:
    d = rest[rest.index('-f') + 1]
    if os.environ.get('FAKE_APPLY_FAIL') and d.endswith('/' + os.environ['FAKE_APPLY_FAIL']):
        sys.stderr.write('Error from server (Invalid): a refusal\n')
        sys.exit(1)
elif rest[:3] == ['apply', '-f', '-']:
    with open(os.path.join(state, 'check-manifests.yaml'), 'w') as f:
        f.write(sys.stdin.read())
elif rest[:2] == ['get', 'namespace']:
    sys.exit(1)
elif rest[:2] == ['get', 'job']:
    print(os.environ.get('FAKE_JOB_STATE', '1/'), end='')
elif rest[:1] == ['logs']:
    print('recovery-bundle check: 3 result(s) for 2 Secret(s), mode strict')
    print(os.environ.get('FAKE_CHECK_LINE', '{"pass":true,"failures":0,"results":[]}'))
    if os.environ.get('FAKE_LINE_AFTER'):
        print(os.environ['FAKE_LINE_AFTER'])
elif rest[:1] in (['wait'], ['create']):
    pass
else:
    sys.stderr.write('fake kubectl: unexpected %s\n' % ' '.join(args))
    sys.exit(9)
`

// drillTree writes a directory shaped like one recovery-bundle open writes.
func drillTree(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "restore")
	files := map[string]string{
		"RESTORE.md":    "# Restore\n",
		"manifest.json": `{"format":1,"secrets":[{"namespace":"memql","name":"memql-secrets"},{"namespace":"argocd","name":"repo-instance"}],"objects":[{"namespace":"","name":"memql","kind":"Namespace"},{"namespace":"memql","name":"memql-db","kind":"Cluster"}]}`,
		"secrets/cluster-only/memql/memql-secrets.yaml":     "apiVersion: v1\nkind: Secret\nmetadata:\n  name: memql-secrets\n  namespace: memql\nstringData:\n  K: " + drillSentinel + "\n",
		"secrets/cluster-only/argocd/repo-instance.yaml":    "apiVersion: v1\nkind: Secret\nmetadata:\n  name: repo-instance\n  namespace: argocd\n",
		"objects/core/namespace/_cluster/memql.yaml":        "apiVersion: v1\nkind: Namespace\nmetadata:\n  name: memql\n",
		"database/memql/memql-db/recovery-cluster.yaml":     "apiVersion: postgresql.cnpg.io/v1\nkind: Cluster\nmetadata:\n  name: memql-db\n  namespace: memql\n",
		"reference/postgresql.cnpg.io/cluster/memql/x.yaml": "# never apply\n",
	}
	for name, body := range files {
		p := filepath.Join(dir, filepath.FromSlash(name))
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

type drillRun struct {
	code           int
	stdout, stderr string
	envelope       map[string]any
	log            []string
	state          string
}

// runDrill runs the real script with the three stubs first on PATH.
func runDrill(t *testing.T, env []string, args ...string) drillRun {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is required for the fake kubectl")
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is required by the script")
	}
	bin, state := t.TempDir(), t.TempDir()
	for name, body := range map[string]string{"k3d": fakeDrillK3d, "kubectl": fakeDrillKubectl, "docker": fakeDrillDocker} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	logFile := filepath.Join(state, "log")
	root := repoRoot(t)
	cmd := exec.Command("bash", append([]string{filepath.Join(root, "scripts", "k3d", "recovery-bundle-drill.sh")}, args...)...)
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "PATH="+bin+string(os.PathListSeparator)+os.Getenv("PATH"),
		"FAKE_LOG="+logFile, "FAKE_STATE="+state, "TMPDIR="+t.TempDir())
	cmd.Env = append(cmd.Env, env...)
	cmd.Stdin = strings.NewReader("")
	var out, errOut strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &errOut
	err := cmd.Run()
	r := drillRun{stdout: out.String(), stderr: errOut.String(), state: state}
	if exitErr, ok := err.(*exec.ExitError); ok {
		r.code = exitErr.ExitCode()
	} else if err != nil {
		t.Fatalf("run the drill: %v", err)
	}
	if strings.Count(r.stdout, "\n") != 1 || json.Unmarshal([]byte(r.stdout), &r.envelope) != nil {
		t.Fatalf("stdout is not one envelope: %q\nstderr: %s", r.stdout, r.stderr)
	}
	if ok, _ := r.envelope["ok"].(bool); ok != (r.code == 0) {
		t.Fatalf("envelope ok %v with exit %d", r.envelope["ok"], r.code)
	}
	if raw, err := os.ReadFile(logFile); err == nil {
		r.log = strings.Split(strings.TrimSpace(string(raw)), "\n")
	}
	return r
}

func (r drillRun) result(t *testing.T) map[string]any {
	t.Helper()
	m, ok := r.envelope["result"].(map[string]any)
	if !ok {
		t.Fatalf("no result in %v", r.envelope)
	}
	return m
}

func (r drillRun) calls(prefix string) []string {
	var out []string
	for _, l := range r.log {
		if strings.HasPrefix(l, prefix) {
			out = append(out, l)
		}
	}
	return out
}

func (r drillRun) index(t *testing.T, contains string) int {
	t.Helper()
	i := slices.IndexFunc(r.log, func(l string) bool { return strings.Contains(l, contains) })
	if i < 0 {
		t.Fatalf("no call contains %q:\n%s", contains, strings.Join(r.log, "\n"))
	}
	return i
}

// A cluster of the drill's name that exists is not the drill's: refused, and
// neither used nor deleted.
func TestDrillRefusesAnExistingCluster(t *testing.T) {
	r := runDrill(t, []string{"FAKE_EXISTING=memql-recovery-drill"}, "--dir="+drillTree(t))
	if r.code != 3 {
		t.Fatalf("exit %d, want 3\n%s", r.code, r.stderr)
	}
	if len(r.calls("k3d cluster create")) != 0 || len(r.calls("k3d cluster delete")) != 0 || len(r.calls("kubectl")) != 0 {
		t.Fatalf("a refused drill acted:\n%s", strings.Join(r.log, "\n"))
	}
}

// The development cluster's name is refused before any call, and the drill's
// own cluster never touches the person's kubeconfig: it is created without
// updating or switching it, and every kubectl call but the renders names the
// drill's own kubeconfig.
func TestDrillNeverTouchesTheDevelopmentCluster(t *testing.T) {
	r := runDrill(t, nil, "--dir="+drillTree(t), "--cluster=memql")
	if r.code != 2 || len(r.log) != 0 {
		t.Fatalf("--cluster=memql: exit %d, %d calls", r.code, len(r.log))
	}
	r = runDrill(t, nil, "--dir="+drillTree(t))
	if r.code != 0 {
		t.Fatalf("exit %d\n%s", r.code, r.stderr)
	}
	create := r.calls("k3d cluster create")
	if len(create) != 1 || !strings.Contains(create[0], "--kubeconfig-update-default=false") || !strings.Contains(create[0], "--kubeconfig-switch-context=false") ||
		!strings.Contains(create[0], "--servers 1 --agents 0 --no-lb") || !strings.Contains(create[0], "--disable=traefik@server:0") {
		t.Fatalf("cluster create %v", create)
	}
	for _, c := range r.calls("kubectl") {
		if !strings.HasPrefix(c, "kubectl kustomize ") && !strings.HasPrefix(c, "kubectl --kubeconfig ") {
			t.Errorf("a kubectl call without the drill's kubeconfig: %s", c)
		}
	}
}

// Only CustomResourceDefinitions are installed, from each pinned install, and
// no operator; then the namespaces, then every Secret, every apply-ready
// object and the database directory, recursively and server-side. reference/
// is never applied.
func TestDrillAppliesOnlyCRDsThenTheRestoreTree(t *testing.T) {
	dir := drillTree(t)
	r := runDrill(t, nil, "--dir="+dir)
	if r.code != 0 {
		t.Fatalf("exit %d\n%s", r.code, r.stderr)
	}
	for _, src := range []string{"deploy/cnpg/install", "deploy/external-secrets/crds", "deploy/cert-manager/install", "deploy/argocd/bootstrap"} {
		r.index(t, "kubectl kustomize "+filepath.Join(repoRoot(t), src))
	}
	crds, err := os.ReadFile(filepath.Join(r.state, "applied-crds.yaml"))
	if err != nil {
		t.Fatal("no CRD file was applied")
	}
	if got := strings.Count(string(crds), "\nkind: CustomResourceDefinition\n"); got != 4 {
		t.Errorf("%d CRDs applied, want one from each of the 4 installs", got)
	}
	if strings.Contains(string(crds), "kind: Deployment") || strings.Contains(string(crds), "-operator") {
		t.Error("an operator's Deployment was applied with the CRDs")
	}
	if r.result(t)["crds"] != float64(4) {
		t.Errorf("result crds %v", r.result(t)["crds"])
	}
	crdApply := r.index(t, "apply --server-side -f ")
	secrets := r.index(t, "-R -f "+dir+"/secrets")
	objects := r.index(t, "-R -f "+dir+"/objects")
	database := r.index(t, "-R -f "+dir+"/database")
	nsMemql, nsArgo := r.index(t, "create namespace memql"), r.index(t, "create namespace argocd")
	if !(crdApply < nsMemql && nsMemql < secrets && nsArgo < secrets && secrets < objects && objects < database) {
		t.Fatalf("order: CRDs %d, namespaces %d %d, secrets %d, objects %d, database %d", crdApply, nsMemql, nsArgo, secrets, objects, database)
	}
	for _, i := range []int{secrets, objects, database} {
		if !strings.Contains(r.log[i], "apply --server-side --force-conflicts -R -f") {
			t.Errorf("not a recursive server-side apply: %s", r.log[i])
		}
	}
	if slices.ContainsFunc(r.log, func(l string) bool { return strings.Contains(l, "/reference") }) {
		t.Fatal("reference/ was applied")
	}
}

// The check runs as a Job under a ServiceAccount that may get and list
// Secrets in the bundle's namespaces and nothing else, with the image given,
// already imported (never pulled), and --strict.
func TestDrillRunsCheckStrictWithReadOnlySecretGrants(t *testing.T) {
	r := runDrill(t, nil, "--dir="+drillTree(t), "--image=example.test/memql-bff:drill")
	if r.code != 0 {
		t.Fatalf("exit %d\n%s", r.code, r.stderr)
	}
	if len(r.calls("k3d image import example.test/memql-bff:drill -c memql-recovery-drill")) != 1 {
		t.Fatal("the image was not imported into the drill cluster")
	}
	raw, err := os.ReadFile(filepath.Join(r.state, "check-manifests.yaml"))
	if err != nil {
		t.Fatal("no check manifests were applied")
	}
	m := string(raw)
	for _, want := range []string{
		`command: ["/app/memql", "recovery-bundle", "check", "--manifest=/manifest/manifest.json", "--strict"]`,
		"image: example.test/memql-bff:drill", "imagePullPolicy: Never", "backoffLimit: 0",
		"configMap: { name: recovery-drill-manifest }",
	} {
		if !strings.Contains(m, want) {
			t.Errorf("the check manifests do not hold %q", want)
		}
	}
	if strings.Count(m, "\nkind: Role\n") != 2 || strings.Count(m, "verbs: [get, list]") != 2 || strings.Count(m, "resources: [secrets]") != 2 {
		t.Errorf("want one secrets-only get/list Role per namespace (2):\n%s", m)
	}
	for _, forbidden := range []string{"ClusterRole", "create", "update", "patch", "delete", "*"} {
		if strings.Contains(strings.SplitN(m, "kind: Job", 2)[0], forbidden) {
			t.Errorf("the check's grants hold %q", forbidden)
		}
	}
}

// The cluster is deleted when the drill ends, whether it passed, failed its
// check or failed partway, unless --keep.
func TestDrillDeletesTheClusterUnlessKept(t *testing.T) {
	for _, tc := range []struct {
		name    string
		env     []string
		args    []string
		code    int
		deleted bool
	}{
		{"a pass", nil, nil, 0, true},
		{"a check that fails", []string{`FAKE_CHECK_LINE={"pass":false,"failures":1,"results":[]}`}, nil, 6, true},
		{"an apply that fails", []string{"FAKE_APPLY_FAIL=objects"}, nil, 5, true},
		{"kept", nil, []string{"--keep"}, 0, false},
		{"kept through a failure", []string{"FAKE_APPLY_FAIL=secrets"}, []string{"--keep=true"}, 5, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runDrill(t, tc.env, append([]string{"--dir=" + drillTree(t)}, tc.args...)...)
			if r.code != tc.code {
				t.Fatalf("exit %d, want %d\n%s", r.code, tc.code, r.stderr)
			}
			if got := len(r.calls("k3d cluster delete memql-recovery-drill")) == 1; got != tc.deleted {
				t.Fatalf("deleted %v, want %v", got, tc.deleted)
			}
			if r.result(t)["kept"] != !tc.deleted {
				t.Errorf("result kept %v", r.result(t)["kept"])
			}
		})
	}
}

// The tree reaches the cluster through kubectl apply and the manifest through
// create configmap, and nothing else names a file of it; no Secret value is
// printed.
func TestDrillNeverCatsTheRestoreFiles(t *testing.T) {
	dir := drillTree(t)
	r := runDrill(t, nil, "--dir="+dir)
	if r.code != 0 {
		t.Fatalf("exit %d\n%s", r.code, r.stderr)
	}
	for _, c := range r.log {
		if !strings.Contains(c, dir) {
			continue
		}
		allowed := strings.Contains(c, " apply --server-side --force-conflicts -R -f "+dir+"/") ||
			strings.Contains(c, " create configmap recovery-drill-manifest --from-file=manifest.json="+dir+"/manifest.json")
		if !allowed {
			t.Errorf("a call reads the tree otherwise: %s", c)
		}
	}
	if strings.Contains(r.stdout+r.stderr, drillSentinel) {
		t.Fatal("the drill printed a Secret value")
	}
}

// The result is check's own answer: a pass, or exit 6 naming what failed,
// and exit 5 for a Job that printed no check result.
func TestDrillReportsTheCheck(t *testing.T) {
	r := runDrill(t, nil, "--dir="+drillTree(t))
	if r.code != 0 || r.result(t)["pass"] != true || r.result(t)["failures"] != float64(0) || r.result(t)["cluster"] != "memql-recovery-drill" {
		t.Fatalf("a pass: exit %d, result %v", r.code, r.result(t))
	}

	line := `{"pass":false,"failures":1,"results":[{"namespace":"memql","secret":"memql-secrets","key":"K","class":"cluster-only","state":"differs","fails":true},{"namespace":"memql","secret":"memql-secrets","key":"L","class":"cluster-only","state":"match"}]}`
	r = runDrill(t, []string{"FAKE_CHECK_LINE=" + line, "FAKE_JOB_STATE=/1"}, "--dir="+drillTree(t))
	if r.code != 6 {
		t.Fatalf("a failing check: exit %d, want 6\n%s", r.code, r.stderr)
	}
	failing, _ := r.result(t)["failing"].([]any)
	if r.result(t)["pass"] != false || len(failing) != 1 || failing[0].(map[string]any)["key"] != "K" {
		t.Fatalf("a failing check's result %v", r.result(t))
	}

	// kubectl logs interleaves the two streams in no fixed order: a stderr line
	// (or a stray JSON line of another shape) after check's own does not hide it.
	r = runDrill(t, []string{"FAKE_LINE_AFTER=recovery-bundle check: PASSED", "FAKE_CHECK_LINE={\"pass\":true,\"failures\":0,\"results\":[]}"}, "--dir="+drillTree(t))
	if r.code != 0 || r.result(t)["pass"] != true {
		t.Fatalf("a stderr line after the result: exit %d, result %v", r.code, r.result(t))
	}
	r = runDrill(t, []string{`FAKE_LINE_AFTER={"level":"info"}`}, "--dir="+drillTree(t))
	if r.code != 0 || r.result(t)["pass"] != true {
		t.Fatalf("a JSON line of another shape after the result: exit %d, result %v", r.code, r.result(t))
	}

	r = runDrill(t, []string{"FAKE_CHECK_LINE=started a server instead"}, "--dir="+drillTree(t))
	if r.code != 5 || !strings.Contains(r.envelope["error"].(map[string]any)["message"].(string), "printed no check result") {
		t.Fatalf("no check result: exit %d, %v", r.code, r.envelope["error"])
	}
}

// What cannot run is refused before anything is made.
func TestDrillRefusals(t *testing.T) {
	empty := t.TempDir()
	for _, tc := range []struct {
		name string
		env  []string
		args []string
		code int
	}{
		{"no dir", nil, nil, 2},
		{"a dir open did not write", nil, []string{"--dir=" + empty}, 2},
		{"a bad cluster name", nil, []string{"--dir=" + drillTree(t), "--cluster=Drill_1"}, 2},
		{"a bad timeout", nil, []string{"--dir=" + drillTree(t), "--timeout=soon"}, 2},
		{"a keep that is not a boolean", nil, []string{"--dir=" + drillTree(t), "--keep=maybe"}, 2},
		{"no image", []string{"FAKE_NO_IMAGE=1"}, []string{"--dir=" + drillTree(t)}, 4},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runDrill(t, tc.env, tc.args...)
			if r.code != tc.code {
				t.Fatalf("exit %d, want %d\n%s", r.code, tc.code, r.stderr)
			}
			if len(r.calls("k3d cluster create")) != 0 {
				t.Fatal("a refused drill created a cluster")
			}
		})
	}
}
