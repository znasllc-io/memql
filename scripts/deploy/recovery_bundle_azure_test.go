package deploy

import (
	"bytes"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// scripts/deploy/recovery-bundle-azure.sh against a fake az that keeps its
// state in JSON files and records every call. No test reaches a signed-in Azure
// account. The values are synthetic and name nothing real.

const (
	rbSubscription = "12345678-1234-1234-1234-123456789012"
	rbAccount      = "stexamplebackup"
	rbAccountRG    = "rg-example-backup"
	rbIdentityRG   = "rg-example"
	rbIssuer       = "https://issuer.example/cluster-one/"
	rbReader       = "44444444-4444-4444-4444-444444444444"
	rbAccountID    = "/subscriptions/" + rbSubscription + "/resourceGroups/" + rbAccountRG + "/providers/Microsoft.Storage/storageAccounts/" + rbAccount
	rbScope        = rbAccountID + "/blobServices/default/containers/memql-recovery-bundles"
)

// recoveryBundleAzFake is az: account, storage account and container-rm,
// identity and federated-credential, and role assignment, each the subset of
// the real command's arguments the script uses, answering JSON as az -o json
// does. A missing resource exits 3, as az does for ResourceNotFound.
const recoveryBundleAzFake = `#!/usr/bin/env python3
import sys, os, json
from pathlib import Path
args = sys.argv[1:]
root = Path(os.environ['RB_TEST_STATE'])
with (root / 'calls').open('a') as f:
    f.write(json.dumps(args) + '\n')
def opt(k, d=''):
    return args[args.index(k) + 1] if k in args else d
def load(n, d):
    p = root / n
    return json.loads(p.read_text()) if p.exists() else d
def save(n, v):
    (root / n).write_text(json.dumps(v))
    return v
def out(v):
    print(json.dumps(v))
def missing():
    sys.stderr.write('(ResourceNotFound) not found\n')
    sys.exit(3)
if opt('--subscription') != os.environ['RB_TEST_SUBSCRIPTION'] and args[:2] != ['account', 'show']:
    sys.stderr.write('wrong or no --subscription\n')
    sys.exit(9)
key = ' '.join(args[:3]) if args[:2] in (['storage', 'account'], ['storage', 'container-rm'], ['identity', 'federated-credential'], ['role', 'assignment']) else ' '.join(args[:2])
if key == 'account show':
    if os.environ.get('RB_TEST_SIGNED_OUT'):
        sys.exit(1)
    out({'id': opt('--subscription', os.environ['RB_TEST_SUBSCRIPTION'])})
elif key == 'storage account show':
    acct = load('account', None)
    if not acct or opt('--name') != acct['name'] or opt('--resource-group') != acct['resourceGroup']:
        missing()
    out(acct)
elif key == 'storage container-rm show':
    if opt('--name') not in load('containers', []):
        missing()
    out({'name': opt('--name')})
elif key == 'storage container-rm create':
    c = load('containers', [])
    c.append(opt('--name'))
    save('containers', c)
    out({'name': opt('--name')})
elif key == 'identity show':
    i = load('identity', None)
    if not i or i['name'] != opt('--name') or opt('--resource-group') != os.environ['RB_TEST_IDENTITY_RG']:
        missing()
    out(i)
elif key == 'identity create':
    out(save('identity', {'name': opt('--name'), 'clientId': '22222222-2222-2222-2222-222222222222', 'principalId': '33333333-3333-3333-3333-333333333333'}))
elif key == 'identity federated-credential list':
    out(load('federations', []))
elif key == 'identity federated-credential create':
    f = load('federations', [])
    f.append({'name': opt('--name'), 'issuer': opt('--issuer'), 'subject': opt('--subject'), 'audiences': [opt('--audiences')]})
    save('federations', f)
    out(f[-1])
elif key == 'role assignment list':
    out([r for r in load('roles', []) if r['principalId'] == opt('--assignee') and r['scope'] == opt('--scope')])
elif key == 'role assignment create':
    r = load('roles', [])
    r.append({'principalId': opt('--assignee-object-id'), 'principalType': opt('--assignee-principal-type'), 'scope': opt('--scope'), 'roleDefinitionName': opt('--role')})
    save('roles', r)
    out(r[-1])
else:
    sys.stderr.write('fake az: unexpected call\n')
    sys.exit(9)
`

// rbFixture is one fake Azure: a directory holding the fake az and its state,
// with the backup storage account already there.
type rbFixture struct {
	t   *testing.T
	dir string
}

func newRBFixture(t *testing.T) *rbFixture {
	t.Helper()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is required for the fake az")
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is required by the script")
	}
	f := &rbFixture{t: t, dir: t.TempDir()}
	if err := os.WriteFile(filepath.Join(f.dir, "az"), []byte(recoveryBundleAzFake), 0o755); err != nil {
		t.Fatal(err)
	}
	f.save("account", map[string]string{"name": rbAccount, "resourceGroup": rbAccountRG, "id": rbAccountID})
	// The database's own container, which the script must never name.
	f.save("containers", []string{"memql-db-backups"})
	return f
}

func (f *rbFixture) save(name string, v any) {
	f.t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.dir, name), b, 0o600); err != nil {
		f.t.Fatal(err)
	}
}

// rbArgs are the required params.
func rbArgs() []string {
	return []string{
		"--subscriptionId=" + rbSubscription, "--storageAccount=" + rbAccount, "--storageResourceGroup=" + rbAccountRG,
		"--identityResourceGroup=" + rbIdentityRG, "--oidcIssuer=" + rbIssuer,
	}
}

// run runs the script and returns its one envelope, its exit code and its
// stderr. The calls recorded so far are reset first.
func (f *rbFixture) run(extraEnv []string, args ...string) (map[string]any, int, string) {
	f.t.Helper()
	_ = os.Remove(filepath.Join(f.dir, "calls"))
	cmd := exec.Command("bash", append([]string{aksScript(f.t, "recovery-bundle-azure.sh")}, args...)...)
	cmd.Env = append(os.Environ(), "PATH="+f.dir+":"+os.Getenv("PATH"), "RB_TEST_STATE="+f.dir,
		"RB_TEST_SUBSCRIPTION="+rbSubscription, "RB_TEST_IDENTITY_RG="+rbIdentityRG)
	cmd.Env = append(cmd.Env, extraEnv...)
	cmd.Stdin = strings.NewReader("")
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	code := 0
	if err := cmd.Run(); err != nil {
		code = cmd.ProcessState.ExitCode()
	}
	var envelope map[string]any
	if strings.Count(stdout.String(), "\n") != 1 || json.Unmarshal(stdout.Bytes(), &envelope) != nil {
		f.t.Fatalf("stdout is not one result envelope: %q\nstderr: %s", stdout.String(), stderr.String())
	}
	if ok, _ := envelope["ok"].(bool); ok != (code == 0) {
		f.t.Fatalf("envelope ok %v with exit %d", envelope["ok"], code)
	}
	return envelope, code, stderr.String()
}

// calls is every az call of the last run, as its argument lists.
func (f *rbFixture) calls() [][]string {
	f.t.Helper()
	raw, err := os.ReadFile(filepath.Join(f.dir, "calls"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		f.t.Fatal(err)
	}
	var out [][]string
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var c []string
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, c)
	}
	return out
}

// writes is every call of the last run that changes something.
func (f *rbFixture) writes() []string {
	var out []string
	for _, c := range f.calls() {
		for _, verb := range []string{"create", "delete", "update", "set"} {
			for _, a := range c[:min(len(c), 4)] {
				if a == verb {
					out = append(out, strings.Join(c, " "))
				}
			}
		}
	}
	return out
}

func argOf(call []string, name string) string {
	for i, a := range call {
		if a == name && i+1 < len(call) {
			return call[i+1]
		}
	}
	return ""
}

func result(t *testing.T, envelope map[string]any) map[string]any {
	t.Helper()
	r, ok := envelope["result"].(map[string]any)
	if !ok {
		t.Fatalf("no result object in %v", envelope)
	}
	return r
}

// A first run creates the container, the identity, its federation to the
// job's ServiceAccount and the container-scoped grant, once each, and reports
// the client id the installation annotates the ServiceAccount with. A second
// run reads everything and creates nothing.
func TestRecoveryBundleAzureCreatesEachThingOnce(t *testing.T) {
	f := newRBFixture(t)
	envelope, code, logs := f.run(nil, rbArgs()...)
	if code != 0 || envelope["changed"] != true {
		t.Fatalf("first run: exit %d, changed %v\n%s", code, envelope["changed"], logs)
	}
	r := result(t, envelope)
	for k, want := range map[string]string{
		"clientId": "22222222-2222-2222-2222-222222222222", "principalId": "33333333-3333-3333-3333-333333333333",
		"container": "memql-recovery-bundles", "scope": rbScope, "subject": "system:serviceaccount:memql:memql-recovery-bundle",
	} {
		if r[k] != want {
			t.Errorf("result %s = %v, want %s", k, r[k], want)
		}
	}
	var containers, identities, federations, roles int
	for _, c := range f.calls() {
		switch strings.Join(c[:min(len(c), 3)], " ") {
		case "storage container-rm create":
			containers++
			if argOf(c, "--name") != "memql-recovery-bundles" || argOf(c, "--storage-account") != rbAccount || argOf(c, "--resource-group") != rbAccountRG {
				t.Errorf("container create %v", c)
			}
		case "identity create --name":
			identities++
			if argOf(c, "--name") != "id-memql-recovery-bundle" || argOf(c, "--resource-group") != rbIdentityRG {
				t.Errorf("identity create %v", c)
			}
		case "identity federated-credential create":
			federations++
			if argOf(c, "--subject") != "system:serviceaccount:memql:memql-recovery-bundle" || argOf(c, "--issuer") != rbIssuer ||
				argOf(c, "--audiences") != "api://AzureADTokenExchange" || argOf(c, "--identity-name") != "id-memql-recovery-bundle" {
				t.Errorf("federated credential create %v", c)
			}
		case "role assignment create":
			roles++
			if argOf(c, "--role") != "Storage Blob Data Contributor" || argOf(c, "--scope") != rbScope ||
				argOf(c, "--assignee-object-id") != "33333333-3333-3333-3333-333333333333" || argOf(c, "--assignee-principal-type") != "ServicePrincipal" {
				t.Errorf("role assignment create %v", c)
			}
		}
	}
	if containers != 1 || identities != 1 || federations != 1 || roles != 1 {
		t.Fatalf("created %d containers, %d identities, %d federations, %d roles; want one each", containers, identities, federations, roles)
	}

	envelope, code, logs = f.run(nil, rbArgs()...)
	if code != 0 || envelope["changed"] != false {
		t.Fatalf("second run: exit %d, changed %v\n%s", code, envelope["changed"], logs)
	}
	if w := f.writes(); len(w) != 0 {
		t.Fatalf("the second run changed something: %v", w)
	}
	if result(t, envelope)["clientId"] != "22222222-2222-2222-2222-222222222222" {
		t.Fatal("the second run does not report the client id")
	}
}

// The job's identity reaches its own container and nothing else: no call
// names the database's container, and every grant and every grant lookup is
// scoped to the bundles' container, never to the account.
func TestRecoveryBundleAzureNeverTouchesOtherContainers(t *testing.T) {
	f := newRBFixture(t)
	if _, code, logs := f.run(nil, append(rbArgs(), "--readerPrincipalId="+rbReader)...); code != 0 {
		t.Fatalf("exit %d\n%s", code, logs)
	}
	for _, c := range f.calls() {
		joined := strings.Join(c, " ")
		if strings.Contains(joined, "memql-db-backups") {
			t.Errorf("a call names the database's container: %v", c)
		}
		if s := argOf(c, "--scope"); s != "" && s != rbScope {
			t.Errorf("a call is scoped to %s, not the bundles' container", s)
		}
	}
}

// The reader is optional: without one, nobody but the job's identity is
// granted anything; with one, the reader gets Storage Blob Data Reader on the
// same container (a subscription Owner reads no blobs), as the principal type
// it is.
func TestRecoveryBundleAzureReaderIsOptional(t *testing.T) {
	f := newRBFixture(t)
	if _, code, logs := f.run(nil, rbArgs()...); code != 0 {
		t.Fatalf("exit %d\n%s", code, logs)
	}
	for _, c := range f.calls() {
		if argOf(c, "--role") == "Storage Blob Data Reader" {
			t.Fatalf("no reader was named, and one was granted: %v", c)
		}
	}
	envelope, code, logs := f.run(nil, append(rbArgs(), "--readerPrincipalId="+rbReader)...)
	if code != 0 || envelope["changed"] != true || result(t, envelope)["reader"] != rbReader {
		t.Fatalf("with a reader: exit %d, changed %v, result %v\n%s", code, envelope["changed"], envelope["result"], logs)
	}
	readers := 0
	for _, c := range f.calls() {
		if strings.Join(c[:min(len(c), 3)], " ") == "role assignment create" {
			readers++
			if argOf(c, "--role") != "Storage Blob Data Reader" || argOf(c, "--assignee-object-id") != rbReader ||
				argOf(c, "--scope") != rbScope || argOf(c, "--assignee-principal-type") != "User" {
				t.Errorf("reader assignment %v", c)
			}
		}
	}
	if readers != 1 {
		t.Fatalf("%d assignments on the run that added the reader, want 1", readers)
	}
	if _, code, _ := f.run(nil, append(rbArgs(), "--readerPrincipalId="+rbReader, "--readerPrincipalType=Group")...); code != 0 {
		t.Fatal("a group reader is refused")
	}
}

// A reader granted before the script first ran (by hand, say) is found and
// not granted again, even on the run that creates the identity: a second
// create of one assignment is an error from Azure.
func TestRecoveryBundleAzureFindsAReaderGrantedBefore(t *testing.T) {
	f := newRBFixture(t)
	f.save("roles", []map[string]string{{"principalId": rbReader, "principalType": "User", "scope": rbScope, "roleDefinitionName": "Storage Blob Data Reader"}})
	if _, code, logs := f.run(nil, append(rbArgs(), "--readerPrincipalId="+rbReader)...); code != 0 {
		t.Fatalf("exit %d\n%s", code, logs)
	}
	for _, c := range f.calls() {
		if strings.Join(c[:min(len(c), 3)], " ") == "role assignment create" && argOf(c, "--role") == "Storage Blob Data Reader" {
			t.Fatalf("the reader's existing grant was created again: %v", c)
		}
	}
}

// A dry run reads what exists, says what it would do, and changes nothing.
func TestRecoveryBundleAzureDryRunWritesNothing(t *testing.T) {
	f := newRBFixture(t)
	envelope, code, logs := f.run(nil, append(rbArgs(), "--readerPrincipalId="+rbReader, "--dryRun")...)
	if code != 0 || envelope["changed"] != false {
		t.Fatalf("dry run: exit %d, changed %v\n%s", code, envelope["changed"], logs)
	}
	if w := f.writes(); len(w) != 0 {
		t.Fatalf("the dry run changed something: %v", w)
	}
	if !strings.Contains(logs, "DRY RUN: would create container memql-recovery-bundles") ||
		!strings.Contains(logs, "DRY RUN: would create managed identity id-memql-recovery-bundle") {
		t.Fatalf("the dry run does not say what it would do:\n%s", logs)
	}
	if r := result(t, envelope); r["dryRun"] != "true" || r["clientId"] != "" {
		t.Fatalf("dry run result %v", r)
	}
	// --dryRun=false is a real run, not a second spelling of a dry one.
	if envelope, code, _ := f.run(nil, append(rbArgs(), "--dryRun=false")...); code != 0 || envelope["changed"] != true {
		t.Fatalf("--dryRun=false: exit %d, changed %v", code, envelope["changed"])
	}
}

// A federated credential of the job's name that binds another subject or
// issuer is refused, not repointed: someone made it, and the identity may be
// in use.
func TestRecoveryBundleAzureRefusesToRepointAFederation(t *testing.T) {
	for _, tc := range []struct{ name, subject, issuer string }{
		{"another subject", "system:serviceaccount:other:someone", rbIssuer},
		{"another issuer", "system:serviceaccount:memql:memql-recovery-bundle", "https://issuer.example/cluster-two/"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRBFixture(t)
			f.save("identity", map[string]string{"name": "id-memql-recovery-bundle", "clientId": "22222222-2222-2222-2222-222222222222", "principalId": "33333333-3333-3333-3333-333333333333"})
			f.save("federations", []map[string]any{{"name": "fc-memql-recovery-bundle", "subject": tc.subject, "issuer": tc.issuer, "audiences": []string{"api://AzureADTokenExchange"}}})
			envelope, code, logs := f.run(nil, rbArgs()...)
			if code != 3 {
				t.Fatalf("exit %d, want 3\n%s", code, logs)
			}
			// Every read comes before any write, so the refusal changed nothing,
			// not even the container that did not exist yet.
			if w := f.writes(); len(w) != 0 {
				t.Fatalf("the refused run wrote %v", w)
			}
			if msg, _ := envelope["error"].(map[string]any)["message"].(string); !strings.Contains(msg, "refusing to repoint") {
				t.Fatalf("error %v", envelope["error"])
			}
		})
	}
}

// What the script cannot do anything about is a prerequisite (exit 4), and a
// param of the wrong shape is refused before any call (exit 2).
func TestRecoveryBundleAzureRefusals(t *testing.T) {
	f := newRBFixture(t)
	for _, tc := range []struct {
		name  string
		env   []string
		args  []string
		code  int
		calls bool // whether az may have been called
	}{
		{"a storage account that does not exist", nil, append(rbArgs(), "--storageAccount=stnothere"), 4, true},
		{"not signed in", []string{"RB_TEST_SIGNED_OUT=1"}, rbArgs(), 4, true},
		{"no oidcIssuer", nil, rbArgs()[:4], 2, false},
		{"an issuer over http", nil, append(rbArgs(), "--oidcIssuer=http://issuer.example/x/"), 2, false},
		{"a container that is not a container name", nil, append(rbArgs(), "--container=Memql_Bundles"), 2, false},
		{"the database's container", nil, append(rbArgs(), "--container=memql-db-backups"), 2, false},
		{"a storage account name with capitals", nil, append(rbArgs(), "--storageAccount=StExample"), 2, false},
		{"a subscription that is not an id", nil, append(rbArgs(), "--subscriptionId=prod"), 2, false},
		{"a reader that is not an object id", nil, append(rbArgs(), "--readerPrincipalId=me@example.com"), 2, false},
		{"an unknown reader type", nil, append(rbArgs(), "--readerPrincipalId="+rbReader, "--readerPrincipalType=Robot"), 2, false},
		{"a namespace that is not one", nil, append(rbArgs(), "--namespace=Memql"), 2, false},
		{"an unknown flag", nil, append(rbArgs(), "--storageAcount=x"), 2, false},
		{"a dry run spelt badly", nil, append(rbArgs(), "--dryRun=maybe"), 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			envelope, code, logs := f.run(tc.env, tc.args...)
			if code != tc.code {
				t.Fatalf("exit %d, want %d\n%s", code, tc.code, logs)
			}
			if !tc.calls && len(f.calls()) != 0 {
				t.Fatalf("a refused param reached az: %v", f.calls())
			}
			if len(f.writes()) != 0 {
				t.Fatalf("a refusal wrote %v", f.writes())
			}
			if envelope["changed"] != false {
				t.Fatal("a refusal reports a change")
			}
		})
	}
}

// --print-spec lists every param, required ones marked, so the action
// executor and a person read the same surface.
func TestRecoveryBundleAzurePrintsSpec(t *testing.T) {
	out, err := exec.Command("bash", aksScript(t, "recovery-bundle-azure.sh"), "--print-spec").Output()
	if err != nil {
		t.Fatalf("--print-spec: %v", err)
	}
	var spec struct {
		Capability string
		Params     []struct{ Name, Description string }
	}
	if err := json.Unmarshal(out, &spec); err != nil {
		t.Fatalf("--print-spec is not JSON: %v", err)
	}
	if spec.Capability != "deploy.recoveryBundleAzure" {
		t.Errorf("capability %q", spec.Capability)
	}
	got := map[string]bool{}
	for _, p := range spec.Params {
		got[p.Name] = true
	}
	for _, name := range []string{"subscriptionId", "storageAccount", "storageResourceGroup", "identityResourceGroup", "oidcIssuer",
		"container", "identityName", "namespace", "serviceAccount", "readerPrincipalId", "readerPrincipalType", "dryRun"} {
		if !got[name] {
			t.Errorf("--print-spec does not list %s", name)
		}
	}
}

// provisionAzFake is az for azure-provision.sh against a substrate that
// already exists: every show succeeds, every query answers as a converged
// installation would, and every call is recorded. A converged run asks the
// recovery bundle's capability for its part and creates nothing itself.
const provisionAzFake = `#!/usr/bin/env python3
import sys, os, json
from pathlib import Path
args = sys.argv[1:]
root = Path(os.environ['RB_TEST_STATE'])
with (root / 'provision-calls').open('a') as f:
    f.write(json.dumps(args) + '\n')
def opt(k, d=''):
    return args[args.index(k) + 1] if k in args else d
q = opt('--query')
if args[:2] == ['account', 'show']:
    print(os.environ['RB_TEST_SUBSCRIPTION'])
elif args[:2] == ['vm', 'list-skus']:
    print(json.dumps([{'name': opt('--size'), 'restrictions': [], 'capabilities': [{'name': 'CpuArchitectureType', 'value': 'x64'}]}]))
elif args[:2] == ['group', 'exists']:
    print('true')
elif q == 'oidcIssuerProfile.issuerUrl':
    print(os.environ['RB_TEST_ISSUER'])
elif q == 'storageProfile.blobCsiDriver.enabled':
    print('true')
elif q == 'name':
    print('db')
elif q in ('id', 'principalId', 'clientId', 'identityProfile.kubeletidentity.objectId'):
    print('fake-' + q)
elif "eso-memql" in q:
    print('system:serviceaccount:memql:external-secrets-kv')
elif "fc-memql-db" in q:
    print('system:serviceaccount:memql:memql-db')
elif 'roleDefinitionName' in q:
    print('fake-assignment')
elif any(a in ('create', 'add', 'update', 'set') for a in args[:3]):
    sys.stderr.write('a converged substrate needs no write\n')
    sys.exit(9)
`

// recoveryBundleStub stands in for recovery-bundle-azure.sh in a copied tree:
// it records its arguments and answers one envelope, as the real one does.
const recoveryBundleStub = `#!/usr/bin/env bash
printf '%s\n' "$@" > "$RB_TEST_STATE/stub-args"
echo '{"ok":true,"capability":"deploy.recoveryBundleAzure","changed":true,"result":{"clientId":"55555555-5555-5555-5555-555555555555"},"error":null}'
`

// azure-provision.sh, given a backup storage account, hands it to the
// recovery bundle's capability after the issuer is read, with the subscription,
// the backup account and its resource group, the cluster's resource group for
// the identity, the issuer and the namespace, and reports the client id it
// answers. The child's change is the run's change. Without a backup account it
// is not called, and a dry run only says it would be.
func TestAzureProvisionHandsTheBackupAccountToTheRecoveryBundle(t *testing.T) {
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is required for the fake az")
	}
	if _, err := exec.LookPath("jq"); err != nil {
		t.Skip("jq is required by the script")
	}
	tree := t.TempDir()
	for _, dir := range []string{"scripts/deploy", "scripts/lib"} {
		if err := os.MkdirAll(filepath.Join(tree, dir), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	copyFile := func(from, to string, mode os.FileMode) {
		b, err := os.ReadFile(from)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(tree, to), b, mode); err != nil {
			t.Fatal(err)
		}
	}
	copyFile(aksScript(t, "azure-provision.sh"), "scripts/deploy/azure-provision.sh", 0o755)
	copyFile(filepath.Join(filepath.Dir(aksScript(t, "azure-provision.sh")), "..", "lib", "capability.sh"), "scripts/lib/capability.sh", 0o644)
	if err := os.WriteFile(filepath.Join(tree, "scripts/deploy/recovery-bundle-azure.sh"), []byte(recoveryBundleStub), 0o755); err != nil {
		t.Fatal(err)
	}
	state := t.TempDir()
	if err := os.WriteFile(filepath.Join(state, "az"), []byte(provisionAzFake), 0o755); err != nil {
		t.Fatal(err)
	}
	run := func(args ...string) (map[string]any, int, string) {
		t.Helper()
		_ = os.Remove(filepath.Join(state, "stub-args"))
		base := []string{filepath.Join(tree, "scripts/deploy/azure-provision.sh"), "--subscriptionId=" + rbSubscription,
			"--resourceGroup=" + rbIdentityRG, "--clusterName=aks-example", "--registryName=acrexample", "--keyVaultName=kv-example"}
		cmd := exec.Command("bash", append(base, args...)...)
		cmd.Env = append(os.Environ(), "PATH="+state+":"+os.Getenv("PATH"), "RB_TEST_STATE="+state,
			"RB_TEST_SUBSCRIPTION="+rbSubscription, "RB_TEST_ISSUER="+rbIssuer)
		cmd.Stdin = strings.NewReader("")
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		code := 0
		if err := cmd.Run(); err != nil {
			code = cmd.ProcessState.ExitCode()
		}
		var envelope map[string]any
		if json.Unmarshal(stdout.Bytes(), &envelope) != nil {
			t.Fatalf("stdout is not one envelope: %q\n%s", stdout.String(), stderr.String())
		}
		return envelope, code, stderr.String()
	}
	stubArgs := func() []string {
		b, err := os.ReadFile(filepath.Join(state, "stub-args"))
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			t.Fatal(err)
		}
		return strings.Split(strings.TrimSpace(string(b)), "\n")
	}

	envelope, code, logs := run("--backupStorageAccount="+rbAccount, "--backupResourceGroup="+rbAccountRG)
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, logs)
	}
	want := []string{"--subscriptionId=" + rbSubscription, "--storageAccount=" + rbAccount, "--storageResourceGroup=" + rbAccountRG,
		"--identityResourceGroup=" + rbIdentityRG, "--oidcIssuer=" + rbIssuer, "--namespace=memql"}
	if got := stubArgs(); strings.Join(got, " ") != strings.Join(want, " ") {
		t.Fatalf("the recovery bundle's capability was called with %v, want %v", got, want)
	}
	if envelope["changed"] != true || result(t, envelope)["recoveryBundleClientId"] != "55555555-5555-5555-5555-555555555555" {
		t.Fatalf("changed %v, result %v: the child's change and client id must reach the envelope", envelope["changed"], envelope["result"])
	}

	if _, code, logs := run(); code != 0 || stubArgs() != nil {
		t.Fatalf("without a backup account: exit %d, called %v\n%s", code, stubArgs(), logs)
	}
	if _, code, logs := run("--backupStorageAccount="+rbAccount, "--dryRun"); code != 0 || stubArgs() != nil ||
		!strings.Contains(logs, "DRY RUN: would set up the recovery bundle's container") {
		t.Fatalf("a dry run: exit %d, called %v\n%s", code, stubArgs(), logs)
	}
}
