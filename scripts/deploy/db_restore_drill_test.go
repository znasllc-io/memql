// Tests for scripts/deploy/db-restore-drill.sh (capability db.restoreDrill).
//
// The drill runs against a fake kubectl. It keeps the objects in a JSON file,
// records every call, and plays the operator and the backup store: a Cluster
// restored from a series comes up holding what that series holds, and never
// becomes Ready when the store would not have let it read or its disk is too
// small. No test reaches a real cluster. Names and numbers are synthetic.
package deploy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/znasllc-io/memql/core/capabilityresult"
	"gopkg.in/yaml.v3"
)

const (
	drillNamespace = "memql"
	drillServer    = "memql-db"       // the live Cluster
	drillCopy      = "memql-db-drill" // what the drill makes
	drillStore     = "memql-db-backup"
	drillSeries    = "memql-db-gen2" // the series the live server archives into
	drillUID       = "22222222-2222-4222-8222-222222222222"
	drillSystem    = "7550000000000000002"

	// The end of the last completed backup in the fixture.
	drillBackupLSN = "E2/67822958"
	drillBackupWAL = "00000001000000E200000067"

	workloadIdentityLabel = "azure.workload.identity/use"
)

// drillBackupDone is when that backup completed: last night, whatever today is.
var drillBackupDone = hoursAgo(5)

func hoursAgo(hours float64) string {
	return time.Now().UTC().Add(-time.Duration(hours * float64(time.Hour))).Format(time.RFC3339)
}

// drillKubectlFake is kubectl, as much of it as the drill uses. What a series
// holds, and which account may read the store, come from the files the fixture
// writes; everything else is an unexpected call (exit 9).
const drillKubectlFake = `#!/usr/bin/env python3
import json, os, re, signal, sys, time
from pathlib import Path
root = Path(os.environ['DRILL_TEST_STATE'])
argv = sys.argv[1:]
stdin = sys.stdin.read() if '-f' in argv else ''
with (root / 'calls').open('a') as f:
    f.write(json.dumps({'args': argv, 'stdin': stdin}) + '\n')
ns, out, sel, flags, args = 'default', '', '', [], []
it = iter(argv)
for a in it:
    if a == '--':
        args += list(it)
    elif a in ('-n', '--namespace'):
        ns = next(it)
    elif a in ('-o', '--output'):
        out = next(it)
    elif a in ('-l', '--selector'):
        sel = next(it)
    elif a in ('-f', '-c'):
        next(it)
    elif a.startswith('-') and args[:1] != ['exec']:
        flags.append(a)
    else:
        args.append(a)
objects = json.loads((root / 'objects').read_text())
def die(msg, code=1):
    sys.stderr.write(msg + '\n')
    sys.exit(code)
def save():
    (root / 'objects').write_text(json.dumps(objects))
def kind_of(t):
    t = t.split('.')[0].lower()
    return t[:-3] + 'y' if t.endswith('ies') else t.rstrip('s')
def find(kind, name=None):
    found = [o for o in objects if o['kind'].lower() == kind and (kind == 'namespace' or o['metadata'].get('namespace') == ns)]
    if name:
        found = [o for o in found if o['metadata']['name'] == name]
    for want in [s for s in sel.split(',') if s]:
        k, v = want.split('=', 1)
        found = [o for o in found if o['metadata'].get('labels', {}).get(k) == v]
    return found
def target(rest):
    kind, _, name = rest[0].partition('/')
    return kind_of(kind), name or (rest[1] if len(rest) > 1 else None)
def value(key, doc):
    m = re.search(r'^[\s{-]*%s:\s*"?([^"\s,}]+)' % re.escape(key), doc, re.M)
    return m.group(1) if m else None
def jsonpath(o, template):
    def one(m):
        if m.group(1).startswith('"'):
            return json.loads(m.group(1))
        v = o
        for k in [p for p in m.group(1).split('.') if p]:
            v = v.get(k) if isinstance(v, dict) else None
        return '' if v is None else v if isinstance(v, str) else json.dumps(v)
    return re.sub(r'\{([^}]*)\}', one, template)
def series_of(copy):
    return json.loads((root / 'series').read_text()).get('%s/%s' % (value('barmanObjectName', copy['manifest']), value('serverName', copy['manifest'])))
def restored(copy):
    s = series_of(copy)
    if not s:
        return False
    trust = json.loads((root / 'trust').read_text()) if (root / 'trust').exists() else None
    if trust and (value('serviceAccountName', copy['manifest']) != trust or value('azure.workload.identity/use', copy['manifest']) != 'true'):
        return False
    return int(re.match(r'\d+', value('size', copy['manifest'])).group(0)) >= s['sizeGi']
unplaced = os.environ.get('DRILL_TEST_UNPLACED')
verb = args[0] if args else ''
if verb == 'get':
    kind, name = target(args[1:])
    found = find(kind, name)
    if name and not found:
        if '--ignore-not-found' in flags:
            sys.exit(0)
        die('Error from server (NotFound): %s "%s" not found' % (kind, name))
    if out == 'json':
        print(json.dumps(found[0] if name else {'apiVersion': 'v1', 'kind': 'List', 'items': found}))
    elif out.startswith('jsonpath='):
        sys.stdout.write(jsonpath(found[0], out[len('jsonpath='):]))
    else:
        for o in found:
            print('%s/%s' % (kind, o['metadata']['name']))
elif verb in ('create', 'apply') and stdin:
    rival = os.environ.get('DRILL_TEST_RIVAL')
    if rival and not find('networkpolicy'):
        objects += [{'kind': k, 'metadata': {'name': rival, 'namespace': ns}} for k in ('NetworkPolicy', 'Cluster')]
        save()
    for doc in re.split(r'^---\s*$', stdin, flags=re.M):
        if not doc.strip():
            continue
        kind, name = value('kind', doc), value('name', doc)
        if find(kind.lower(), name) and verb == 'create':
            die('Error from server (AlreadyExists): %s "%s" already exists' % (kind, name))
        objects.append({'kind': kind, 'metadata': {'name': name, 'namespace': ns}, 'manifest': doc})
        if kind == 'Cluster':
            pod = {'kind': 'Pod', 'metadata': {'name': name + '-1', 'namespace': ns, 'labels': {'cnpg.io/cluster': name}}}
            if unplaced:
                pod['status'] = {'conditions': [{'type': 'PodScheduled', 'status': 'False', 'reason': 'Unschedulable', 'message': unplaced}]}
            else:
                pod['spec'] = {'nodeName': 'node-7'}
            objects.append(pod)
        save()
        print('%s/%s created' % (kind.lower(), name))
elif verb == 'create':
    kind, name = target(args[1:])
    if find(kind, name):
        die('Error from server (AlreadyExists): %s "%s" already exists' % (kind, name))
    objects.append({'kind': kind.capitalize(), 'metadata': {'name': name}})
    save()
elif verb == 'delete':
    kind, name = target(args[1:])
    gone = find(kind, name)
    if not gone and '--ignore-not-found' not in flags:
        die('Error from server (NotFound): %s "%s" not found' % (kind, name))
    objects = [o for o in objects if o not in gone]
    if kind == 'cluster' and not os.environ.get('DRILL_TEST_PODS_STAY'):
        objects = [o for o in objects if o['metadata'].get('labels', {}).get('cnpg.io/cluster') != name]
    if kind == 'namespace':
        objects = [o for o in objects if o['metadata'].get('namespace') != name]
    save()
    print('%s "%s" deleted' % (kind, name))
elif verb == 'wait' and os.environ.get('DRILL_TEST_STOP') and '--for=condition=Ready' in flags:
    os.kill(os.getpgrp(), signal.SIGTERM)  # the drill leads the group
    time.sleep(1)
    sys.exit(1)
elif verb == 'wait' and '--for=condition=Ready' in flags:
    kind, name = target(args[1:])
    copy = find(kind, name)
    if not copy or unplaced or not restored(copy[0]):
        die('error: timed out waiting for the condition on %s/%s' % (kind, name))
elif verb == 'wait' and '--for=delete' in flags:
    if find(*target(args[1:])):
        die('error: timed out waiting for the condition')
elif verb == 'exec' and 'psql' in args:
    pod = args[1].split('/')[-1]
    copy = find('cluster', pod[:-2])
    if not copy or 'manifest' not in copy[0]:
        die('fake kubectl: psql on something that is not the copy', 9)
    s, sql, name = series_of(copy[0]), args[-1], args[args.index('-d') + 1]
    # The operator adds an empty "app" to every server it recovers.
    databases = {'postgres': {'tables': '0'}, 'app': {'tables': '0'}, s['database']: s, **(s['others'] or {})}
    if name not in databases:
        die('psql: error: FATAL:  database "%s" does not exist' % name, 2)
    server = {'names': '' if s['noNames'] else '\n'.join(sorted(databases)), 'systemID': s['systemID'], 'history': s['history']}
    for mark, fact in (('pg_control_system', 'systemID'), ('.history', 'history'), ('pg_database', 'names'), ('max(', 'newestRow'),
                       ('information_schema.tables', 'tables'), ('continuous_aggregates', 'aggregates'), ('"MemoryNodes"', 'rows')):
        if mark in sql:
            answer = server[fact] if fact in server else databases[name].get(fact, '')
            if answer == '':
                die('ERROR:  the restored database would not say')
            print(answer)
            break
    else:
        die('fake kubectl: unexpected SQL: ' + sql, 9)
else:
    die('fake kubectl: unexpected call: ' + ' '.join(argv), 9)
`

// drillSeriesFacts is what one series holds, as the server restored from it
// answers: about itself, about its database called Database, and about the
// Others. An empty answer is a query that fails.
type drillSeriesFacts struct {
	SystemID string `json:"systemID"`
	History  string `json:"history"` // the timeline history file: where recovery ended
	SizeGi   int    `json:"sizeGi"`
	NoNames  bool   `json:"noNames"` // it will not say which databases it has
	Database string `json:"database"`
	drillDatabaseFacts
	Others map[string]*drillDatabaseFacts `json:"others"`
}

type drillDatabaseFacts struct {
	NewestRow  string `json:"newestRow"`
	Tables     string `json:"tables"`
	Aggregates string `json:"aggregates"`
	Rows       string `json:"rows"`
}

type object = map[string]any

// drillFixture is one fake installation: the live server, its store, its
// backup records, and what each series in the store holds.
type drillFixture struct {
	t         *testing.T
	dir       string
	namespace string
	server    object
	backups   []object
	others    []object // further objects in the namespace
	series    map[string]*drillSeriesFacts
	env       []string
}

// newDrillFixture also puts the test beside the others: each fixture is a
// directory of its own, and a drill is some twenty short processes.
func newDrillFixture(t *testing.T) *drillFixture {
	t.Helper()
	t.Parallel()
	if _, err := exec.LookPath("python3"); err != nil {
		t.Skip("python3 is required by the script and by the fake kubectl")
	}
	f := &drillFixture{t: t, dir: t.TempDir(), namespace: drillNamespace}
	if err := os.WriteFile(filepath.Join(f.dir, "kubectl"), []byte(drillKubectlFake), 0o755); err != nil {
		t.Fatal(err)
	}
	f.server = object{
		"kind":     "Cluster",
		"metadata": object{"name": drillServer, "uid": drillUID},
		"spec": object{
			"imageName": "registry.example/memql-db:16",
			"storage":   object{"size": "10Gi", "storageClass": "fast-disks"},
			"plugins": []any{
				object{"name": "metrics.example", "parameters": object{"barmanObjectName": "decoy", "serverName": "decoy"}},
				object{"name": "barman-cloud.cloudnative-pg.io", "isWALArchiver": true,
					"parameters": object{"barmanObjectName": drillStore, "serverName": drillSeries}},
			},
		},
		"status": object{"systemID": drillSystem},
	}
	// Two generations of one server name: the first one's records are still
	// here and still say memql-db, and only the UID tells them apart. Beside
	// them, newer than the last backup, one of another server, a disk snapshot
	// (which is not in the store), one that failed and one still running.
	f.backups = []object{
		drillBackup("last-night", drillServer, drillUID, drillBackupDone, drillBackupLSN, drillBackupWAL),
		drillBackup("first-generation", drillServer, "11111111-1111-4111-8111-111111111111", "2026-09-09T05:25:48Z", "91/20000100", "000000010000009100000020"),
		drillBackup("night-before", drillServer, drillUID, hoursAgo(29), "E0/11000100", "00000001000000E000000011"),
		drillBackup("other-server", "other-db", "33333333-3333-4333-8333-333333333333", hoursAgo(4), "F0/100", "00000001000000F000000000"),
	}
	failed := drillBackup("failed", drillServer, drillUID, hoursAgo(1), "", "")
	failed["status"].(object)["phase"] = "failed"
	running := drillBackup("running", drillServer, drillUID, "", "", "")
	running["status"] = object{"phase": "running", "startedAt": hoursAgo(0.1)}
	snapshot := drillBackup("snapshot", drillServer, "", hoursAgo(3), "E2/F0000000", "00000001000000E2000000F0")
	delete(snapshot["status"].(object), "pluginMetadata")
	f.backups = append(f.backups, failed, running, snapshot)
	f.series = map[string]*drillSeriesFacts{
		// The generation before: complete, restorable, and months old.
		drillStore + "/" + drillServer: {SystemID: "7550000000000000001", History: endedAt("1", "91/30000000"), SizeGi: 8, Database: "memql",
			drillDatabaseFacts: drillDatabaseFacts{NewestRow: "2026-09-09T05:20:00Z", Tables: "2", Aggregates: "3", Rows: "900"}},
		drillStore + "/" + drillSeries: {SystemID: drillSystem, History: endedAt("1", "E3/777607F0"), SizeGi: 8, Database: "memql",
			drillDatabaseFacts: drillDatabaseFacts{NewestRow: "2026-12-22T00:35:58Z", Tables: "2", Aggregates: "3", Rows: "1200"}},
	}
	return f
}

// endedAt is the timeline history file a restore leaves when recovery stopped
// at lsn on the given timeline, before which the server had failed over once
// for every earlier line.
func endedAt(timeline, lsn string, before ...string) string {
	return strings.Join(append(before, fmt.Sprintf("%s\t%s\tno recovery target specified\n", timeline, lsn)), "\n")
}

func drillBackup(name, server, uid, stopped, lsn, wal string) object {
	return object{
		"kind":     "Backup",
		"metadata": object{"name": name},
		"spec":     object{"cluster": object{"name": server}, "method": "plugin"},
		"status": object{"phase": "completed", "stoppedAt": stopped, "endLSN": lsn, "endWal": wal,
			"pluginMetadata": object{"clusterUID": uid}},
	}
}

func (f *drillFixture) spec() object { return f.server["spec"].(object) }

// archiver is the parameters of the live server's WAL archiver.
func (f *drillFixture) archiver() object {
	return f.spec()["plugins"].([]any)[1].(object)["parameters"].(object)
}

// live is what the series the server archives into holds.
func (f *drillFixture) live() *drillSeriesFacts { return f.series[drillStore+"/"+drillSeries] }

// shared puts two more databases on the live server: a second installation's,
// and one that is not MemQL's.
func (f *drillFixture) shared() *drillFixture {
	f.live().Others = map[string]*drillDatabaseFacts{
		"acme": {NewestRow: "2026-12-22T00:30:00Z", Tables: "2", Aggregates: "0", Rows: "34"},
		"wiki": {Tables: "0"},
	}
	return f
}

// trustOnly makes the store answer one service account and its workload
// identity, as Azure Blob does for the account its federated credential names.
func (f *drillFixture) trustOnly(account string) {
	f.write("trust", account)
	f.spec()["inheritedMetadata"] = object{"labels": object{workloadIdentityLabel: "true", "app": "memql-db"}}
}

func (f *drillFixture) write(name string, v any) {
	f.t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		f.t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(f.dir, name), b, 0o600); err != nil {
		f.t.Fatal(err)
	}
}

// run runs the drill once and returns its envelope, its exit code and its log.
func (f *drillFixture) run(args ...string) (capabilityresult.CapabilityResult, int, string) {
	f.t.Helper()
	return f.runAs("bash", append([]string{aksScript(f.t, "db-restore-drill.sh")}, args...)...)
}

// runAs is run, for whatever command starts the drill.
func (f *drillFixture) runAs(name string, args ...string) (capabilityresult.CapabilityResult, int, string) {
	f.t.Helper()
	objects := append([]object{
		f.server,
		{"kind": "ObjectStore", "metadata": object{"name": drillStore}, "spec": object{}},
		{"kind": "Namespace", "metadata": object{"name": f.namespace}},
	}, append(f.backups, f.others...)...)
	for _, o := range objects {
		o["metadata"].(object)["namespace"] = f.namespace
	}
	f.write("objects", objects)
	f.write("series", f.series)
	_ = os.Remove(filepath.Join(f.dir, "calls"))
	cmd := exec.Command(name, args...)
	cmd.Env = append(os.Environ(), "PATH="+f.dir+":"+os.Getenv("PATH"), "DRILL_TEST_STATE="+f.dir, "KUBECONFIG=/dev/null")
	cmd.Env = append(cmd.Env, f.env...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	code := 0
	if err := cmd.Run(); err != nil {
		code = cmd.ProcessState.ExitCode()
	}
	env, err := capabilityresult.ParseCapabilityResult(stdout.Bytes())
	if err != nil || strings.Count(stdout.String(), "\n") != 1 {
		f.t.Fatalf("stdout is not one result envelope (exit %d): %q\nstderr: %s", code, stdout.String(), stderr.String())
	}
	if env.OK != (code == 0) {
		f.t.Fatalf("envelope ok=%v with exit %d", env.OK, code)
	}
	if strings.Contains(stderr.String(), "fake kubectl: unexpected") {
		f.t.Fatalf("the drill made a call the fake does not know:\n%s", stderr.String())
	}
	return env, code, stderr.String()
}

// passes runs the drill and fails the test unless it succeeds.
func (f *drillFixture) passes(args ...string) object {
	f.t.Helper()
	env, code, logs := f.run(args...)
	if code != 0 {
		f.t.Fatalf("exit %d: %v\n%s", code, env.Err(), logs)
	}
	return f.result(env)
}

func (f *drillFixture) result(env capabilityresult.CapabilityResult) object {
	f.t.Helper()
	var result object
	if err := json.Unmarshal(env.Result, &result); err != nil {
		f.t.Fatal(err)
	}
	return result
}

// fails runs the drill, fails the test unless it exits with code, and returns
// the message of its envelope.
func (f *drillFixture) fails(code int, args ...string) string {
	f.t.Helper()
	env, got, logs := f.run(args...)
	if got != code {
		f.t.Fatalf("exit %d, want %d: %v\n%s", got, code, env.Err(), logs)
	}
	return env.Error.Message
}

type drillCall struct {
	Args  []string `json:"args"`
	Stdin string   `json:"stdin"`
}

func (c drillCall) has(words ...string) bool {
	for _, w := range words {
		if !slices.Contains(c.Args, w) {
			return false
		}
	}
	return true
}

// calls is every kubectl call of the last run.
func (f *drillFixture) calls() []drillCall {
	f.t.Helper()
	raw, err := os.ReadFile(filepath.Join(f.dir, "calls"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		f.t.Fatal(err)
	}
	var out []drillCall
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		var c drillCall
		if err := json.Unmarshal([]byte(line), &c); err != nil {
			f.t.Fatal(err)
		}
		out = append(out, c)
	}
	return out
}

// asked is the manifest of the given kind the last run created, and the index
// of the call that created it; nil and -1 when there was none.
func (f *drillFixture) asked(kind string) (object, int) {
	f.t.Helper()
	for i, c := range f.calls() {
		if c.Stdin == "" {
			continue
		}
		dec := yaml.NewDecoder(strings.NewReader(c.Stdin))
		for {
			var m object
			if dec.Decode(&m) != nil {
				break
			}
			if m["kind"] == kind {
				return m, i
			}
		}
	}
	return nil, -1
}

// copySpec is the spec of the Cluster the last run asked for.
func (f *drillFixture) copySpec() object {
	f.t.Helper()
	m, _ := f.asked("Cluster")
	if m == nil {
		f.t.Fatal("the drill asked for no Cluster")
	}
	if name := dig(m, "metadata", "name"); name != drillCopy {
		f.t.Fatalf("the copy is called %v, want %s", name, drillCopy)
	}
	return m["spec"].(object)
}

// left is what the cluster holds after the last run, as Kind/name, beside what
// it held before.
func (f *drillFixture) left() []string {
	f.t.Helper()
	raw, err := os.ReadFile(filepath.Join(f.dir, "objects"))
	if err != nil {
		f.t.Fatal(err)
	}
	var objects []object
	if err := json.Unmarshal(raw, &objects); err != nil {
		f.t.Fatal(err)
	}
	var out []string
	for _, o := range objects {
		if name := dig(o, "metadata", "name").(string); strings.HasPrefix(name, drillCopy) {
			out = append(out, fmt.Sprintf("%s/%s", o["kind"], name))
		}
	}
	return out
}

// madeNothing fails the test if the last run wrote anything.
func (f *drillFixture) madeNothing() {
	f.t.Helper()
	for _, c := range f.calls() {
		if c.Args[0] != "get" && !c.has("get") {
			f.t.Errorf("the drill went on to %v", c.Args)
		}
	}
}

func dig(v any, path ...any) any {
	for _, p := range path {
		switch p := p.(type) {
		case string:
			m, _ := v.(object)
			v = m[p]
		case int:
			l, _ := v.([]any)
			if p >= len(l) {
				return nil
			}
			v = l[p]
		}
	}
	return v
}

// The drill restores the series the live server archives into. The store still
// holds the generation before it, complete and restorable, under the server's
// own name; a drill that restores that one says nothing about today's backups.
func TestDBRestoreDrillRestoresTheSeriesTheServerArchivesInto(t *testing.T) {
	f := newDrillFixture(t)
	result := f.passes()
	origin := dig(f.copySpec(), "externalClusters", 0, "plugin")
	want := object{"name": "barman-cloud.cloudnative-pg.io", "parameters": object{"barmanObjectName": drillStore, "serverName": drillSeries}}
	if !reflect.DeepEqual(origin, want) {
		t.Errorf("the copy is restored from %v, want %v", origin, want)
	}
	if result["serverName"] != drillSeries || result["objectStore"] != drillStore {
		t.Errorf("the result names series %v of store %v, want %s of %s", result["serverName"], result["objectStore"], drillSeries, drillStore)
	}
}

// A server whose archiver names no series archives under its own name, which
// is the plugin's default.
func TestDBRestoreDrillFallsBackToTheServersName(t *testing.T) {
	f := newDrillFixture(t)
	delete(f.archiver(), "serverName")
	f.series[drillStore+"/"+drillServer] = f.live()
	delete(f.series, drillStore+"/"+drillSeries)
	if result := f.passes(); result["serverName"] != drillServer {
		t.Errorf("the result names series %v, want %s", result["serverName"], drillServer)
	}
}

// The store is the one the archiver writes to, whatever it is called.
func TestDBRestoreDrillReadsTheStoreTheArchiverNames(t *testing.T) {
	f := newDrillFixture(t)
	f.archiver()["barmanObjectName"] = "second-region"
	f.others = []object{{"kind": "ObjectStore", "metadata": object{"name": "second-region"}}}
	f.series = map[string]*drillSeriesFacts{"second-region/" + drillSeries: f.live()}
	if result := f.passes(); result["objectStore"] != "second-region" {
		t.Errorf("the result names store %v, want second-region", result["objectStore"])
	}
}

// A server without a WAL archiver has no backups to rehearse with, and one
// that names a store which is not there cannot be restored.
func TestDBRestoreDrillNeedsAnArchive(t *testing.T) {
	t.Run("no archiver", func(t *testing.T) {
		f := newDrillFixture(t)
		f.spec()["plugins"] = f.spec()["plugins"].([]any)[:1]
		f.fails(4)
		f.madeNothing()
	})
	t.Run("no store", func(t *testing.T) {
		f := newDrillFixture(t)
		f.archiver()["barmanObjectName"] = "not-there"
		f.fails(4)
		f.madeNothing()
	})
	t.Run("no server", func(t *testing.T) {
		f := newDrillFixture(t)
		f.fails(4, "--cluster=not-there")
		f.madeNothing()
	})
}

// The copy needs room for everything the server holds, so it asks for the
// disk the server has. Not for its storage class: that one may attach only to
// the machines the server runs on.
func TestDBRestoreDrillAsksForTheDiskTheServerHas(t *testing.T) {
	f := newDrillFixture(t)
	f.spec()["storage"].(object)["size"] = "64Gi"
	f.live().SizeGi = 18
	f.passes()
	if got := f.copySpec()["storage"]; !reflect.DeepEqual(got, object{"size": "64Gi"}) {
		t.Errorf("the copy asks for storage %v, want size 64Gi and no class", got)
	}
}

// PostgreSQL stops a recovery at the first record that says the server had a
// higher limit than the copy has. The operator raises them to those of the
// base backup; one raised since then is only in the live server's definition.
// Its memory settings stay behind: the copy is no second live server.
func TestDBRestoreDrillTakesTheLimitsRecoveryNeeds(t *testing.T) {
	limits := object{"max_connections": "600", "max_worker_processes": "32", "max_wal_senders": "20",
		"max_prepared_transactions": "5", "max_locks_per_transaction": "128"}
	f := newDrillFixture(t)
	parameters := object{"shared_buffers": "2GB", "max_wal_size": "8GB"}
	maps.Copy(parameters, limits)
	f.spec()["postgresql"] = object{"parameters": parameters}
	f.passes()
	if got := dig(f.copySpec(), "postgresql", "parameters"); !reflect.DeepEqual(got, limits) {
		t.Errorf("the copy runs with %v, want %v", got, limits)
	}
}

// Whatever series was read, a copy that does not reach the end of the last
// completed backup fails the drill. Naming the right series is not enough: an
// archive can stop, and the next change of series is made by hand.
func TestDBRestoreDrillRefusesACopyOlderThanTheLastBackup(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*drillFixture)
		says   string
	}{
		{"of the generation before", func(f *drillFixture) { *f.live() = *f.series[drillStore+"/"+drillServer] }, "another database"},
		{"that ends a day early", func(f *drillFixture) { f.live().History = endedAt("1", "E0/11000200") }, "E0/11000200"},
		// 9000000 sorts after 67822958 as text.
		{"that ends early in the same log", func(f *drillFixture) { f.live().History = endedAt("1", "E2/9000000") }, "E2/9000000"},
		// A server restored into a new series keeps its system id and moves to a
		// new timeline. The one it left can be far ahead in the log.
		{"of the timeline the server left", func(f *drillFixture) {
			f.backups[0]["status"].(object)["endWal"] = "00000002000000E200000067"
			f.live().History = endedAt("1", "F0/0")
		}, "timeline 1"},
		// A copy can be ahead in the log and still lack the backup: this one left
		// the backup's timeline before the backup was finished.
		{"of a branch from before it", func(f *drillFixture) {
			f.live().History = endedAt("2", "F0/0", "1\tE2/100\tno recovery target specified\n")
		}, "E2/100"},
		{"that will not say where it ends", func(f *drillFixture) { f.live().History = "" }, "could not read"},
		{"that says something else", func(f *drillFixture) { f.live().History = "nothing here\n" }, "could not read"},
		{"that will not say whose it is", func(f *drillFixture) { f.live().SystemID = "" }, "could not read"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDrillFixture(t)
			tc.change(f)
			if msg := f.fails(5); !strings.Contains(msg, tc.says) || !strings.Contains(msg, drillSeries) {
				t.Errorf("the message says neither %q nor which series: %s", tc.says, msg)
			}
			if left := f.left(); len(left) != 0 {
				t.Errorf("the drill left %v behind", left)
			}
		})
	}
}

// The measure is the position in the log, not the age of the newest row: a
// server nobody has written to since the summer has good backups too.
func TestDBRestoreDrillPassesACopyThatReachesTheLastBackup(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*drillFixture)
	}{
		{"exactly, with rows months old", func(f *drillFixture) {
			f.live().History = endedAt("1", drillBackupLSN)
			f.live().NewestRow = "2026-07-01T00:00:00Z"
		}},
		{"after a failover since", func(f *drillFixture) {
			f.live().History = endedAt("2", "E4/0", "1\tE3/0\tno recovery target specified\n")
		}},
		{"after a failover before it", func(f *drillFixture) {
			f.backups[0]["status"].(object)["endWal"] = "00000002000000E200000067"
			f.live().History = endedAt("2", "E3/1000", "1\t50/0\tno recovery target specified\n")
		}},
		// The history file counts timelines in decimal, a log file's name in hex.
		{"on timeline ten", func(f *drillFixture) {
			f.backups[0]["status"].(object)["endWal"] = "0000000A000000E200000067"
			f.live().History = endedAt("10", "E3/1000")
		}},
		{"in the next log", func(f *drillFixture) { f.live().History = endedAt("1", "100/0") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDrillFixture(t)
			tc.change(f)
			result := f.passes()
			if result["lastBackup"] != "last-night" || result["lastBackupCompletedAt"] != drillBackupDone {
				t.Errorf("measured against %v of %v, want last-night of %s", result["lastBackup"], result["lastBackupCompletedAt"], drillBackupDone)
			}
			if got := dig(result, "databases", 0, "newestRowAt"); got != f.live().NewestRow {
				t.Errorf("the newest row is reported at %v, want %s", got, f.live().NewestRow)
			}
		})
	}
}

// Without a completed backup of this very database there is nothing to measure
// a copy against, so the drill makes none.
func TestDBRestoreDrillNeedsACompletedBackup(t *testing.T) {
	for _, tc := range []struct {
		name string
		keep func(object) bool
	}{
		{"none", func(object) bool { return false }},
		{"only one that failed and one still running", func(b object) bool { return dig(b, "status", "phase") != "completed" }},
		{"only those that are not this server's", func(b object) bool { return dig(b, "status", "pluginMetadata", "clusterUID") != drillUID }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDrillFixture(t)
			f.backups = slices.DeleteFunc(f.backups, func(b object) bool { return !tc.keep(b) })
			if msg := f.fails(4); !strings.Contains(msg, "no completed backup") {
				t.Errorf("the message does not say what is missing: %s", msg)
			}
			f.madeNothing()
		})
	}
	t.Run("one that does not say where it ends", func(t *testing.T) {
		f := newDrillFixture(t)
		delete(f.backups[0]["status"].(object), "endLSN")
		f.fails(4)
		f.madeNothing()
	})
}

// When the archive stops, backups stop completing, and a copy that reaches the
// last of them is as old as that one. The same goes for a server that has been
// replaced. Such a drill must not pass for a proof of today's backups.
func TestDBRestoreDrillRefusesAnOldBackup(t *testing.T) {
	old := func(t *testing.T) *drillFixture {
		f := newDrillFixture(t)
		f.backups[0]["status"].(object)["stoppedAt"] = hoursAgo(30.5)
		f.backups[2]["status"].(object)["stoppedAt"] = hoursAgo(54.5)
		return f
	}
	t.Run("more than a night old", func(t *testing.T) {
		f := old(t)
		if msg := f.fails(5); !strings.Contains(msg, "last-night") || !strings.Contains(msg, "30 h") {
			t.Errorf("the message does not name the backup and its age: %s", msg)
		}
		f.madeNothing()
	})
	t.Run("within the limit it was given", func(t *testing.T) {
		if result := old(t).passes("--maxAgeHours=48"); result["lastBackupAgeHours"] != 30.0 {
			t.Errorf("the age is reported as %v hours, want 30", result["lastBackupAgeHours"])
		}
	})
	t.Run("past a limit with a leading zero", func(t *testing.T) {
		f := old(t)
		f.fails(5, "--maxAgeHours=08")
		f.madeNothing()
	})
	t.Run("not a number", func(t *testing.T) {
		f := newDrillFixture(t)
		f.fails(2, "--maxAgeHours=2d")
		f.madeNothing()
	})
}

// A copy of an earlier moment is measured against the last backup completed
// before that moment, not against last night's, and however old that one is.
func TestDBRestoreDrillMeasuresAPointInTimeAgainstTheBackupBeforeIt(t *testing.T) {
	summer := func(t *testing.T) *drillFixture {
		f := newDrillFixture(t)
		f.backups[0]["status"].(object)["stoppedAt"] = "2026-08-16T03:04:17Z"
		f.backups[2]["status"].(object)["stoppedAt"] = "2026-08-15T03:04:11Z"
		return f
	}
	// Read without their zones, the last two would be taken for a moment on the
	// other side of the backup of the 16th.
	for target, want := range map[string]string{
		"2026-08-15T18:00:00Z":      "night-before",
		"2026-08-15T22:30:00-05:00": "last-night",
		"2026-08-16T04:00:00+02:00": "night-before",
	} {
		t.Run(target, func(t *testing.T) {
			f := summer(t)
			f.live().History = endedAt("1", "E0/20000000")
			if want == "last-night" {
				f.live().History = endedAt("1", "E2/70000000")
			}
			result := f.passes("--recoveryTarget=" + target)
			if result["lastBackup"] != want || result["recoveryTarget"] != target {
				t.Errorf("measured %v against %v, want %s against %s", result["recoveryTarget"], result["lastBackup"], target, want)
			}
			if got := dig(f.copySpec(), "bootstrap", "recovery", "recoveryTarget", "targetTime"); got != target {
				t.Errorf("the copy recovers to %v, want %s", got, target)
			}
		})
	}
	t.Run("before the first backup", func(t *testing.T) {
		f := summer(t)
		f.fails(4, "--recoveryTarget=2026-08-01T00:00:00Z")
		f.madeNothing()
	})
	for _, bad := range []string{"yesterday", "2026-08-15", "2026-08-15T18:00:00", "2026-13-40T18:00:00Z"} {
		t.Run("not a moment: "+bad, func(t *testing.T) {
			f := newDrillFixture(t)
			f.fails(2, "--recoveryTarget="+bad)
			f.madeNothing()
		})
	}
}

// Where the store trusts a workload identity it trusts one service account in
// one namespace, the server's. The copy runs there, as that account.
func TestDBRestoreDrillReadsTheStoreAsTheServer(t *testing.T) {
	for _, tc := range []struct{ name, account string }{
		{"with the account the operator made for it", ""},
		{"with an account of its own", "database-identity"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDrillFixture(t)
			account := drillServer
			if tc.account != "" {
				account = tc.account
				f.spec()["serviceAccountName"] = account
			}
			f.trustOnly(account)
			f.passes()
			spec := f.copySpec()
			if spec["serviceAccountName"] != account {
				t.Errorf("the copy runs as %v, want %s", spec["serviceAccountName"], account)
			}
			// Only the label the identity needs: another one could put the copy
			// behind a Service meant for the server.
			if got, want := spec["inheritedMetadata"], (object{"labels": object{workloadIdentityLabel: "true"}}); !reflect.DeepEqual(got, want) {
				t.Errorf("the copy's pods inherit %v, want %v", got, want)
			}
		})
	}
	t.Run("without a workload identity", func(t *testing.T) {
		f := newDrillFixture(t)
		f.passes()
		if got := f.copySpec()["inheritedMetadata"]; got != nil {
			t.Errorf("the copy's pods inherit %v, want nothing", got)
		}
	})
}

// The copy is a whole second copy of the data beside the live server, so
// nobody but the operator may connect to it, from before its first pod until
// after its last.
func TestDBRestoreDrillClosesTheCopyOff(t *testing.T) {
	f := newDrillFixture(t)
	f.passes()
	rule, ruled := f.asked("NetworkPolicy")
	if rule == nil {
		t.Fatal("the drill made no NetworkPolicy")
	}
	want := object{
		"podSelector": object{"matchLabels": object{"cnpg.io/cluster": drillCopy}},
		"policyTypes": []any{"Ingress"},
		"ingress": []any{object{"from": []any{object{"namespaceSelector": object{
			"matchLabels": object{"kubernetes.io/metadata.name": "cnpg-system"}}}}}},
	}
	if !reflect.DeepEqual(rule["spec"], want) {
		t.Errorf("the rule is %v, want %v", rule["spec"], want)
	}
	if _, copied := f.asked("Cluster"); copied < ruled {
		t.Errorf("the copy was asked for (call %d) before the rule (call %d)", copied, ruled)
	}
	gone, opened := -1, -1
	for i, c := range f.calls() {
		if !c.has("delete") {
			continue
		}
		if strings.Contains(strings.Join(c.Args, " "), "networkpolic") {
			opened = i
		} else {
			gone = i
		}
	}
	if gone < 0 || opened < gone {
		t.Errorf("the rule went at call %d and the copy at call %d; the rule must go last", opened, gone)
	}
	if left := f.left(); len(left) != 0 {
		t.Errorf("the drill left %v behind", left)
	}
}

// A copy that will not go is a second copy of all the data that nobody asked
// for. The drill fails and says so, its rule stays, and the log says how to
// finish.
func TestDBRestoreDrillFailsWhileTheCopyWillNotGo(t *testing.T) {
	f := newDrillFixture(t)
	f.env = []string{"DRILL_TEST_PODS_STAY=1"}
	env, code, logs := f.run()
	if code != 5 || !strings.Contains(env.Error.Message, drillCopy) {
		t.Errorf("exit %d (%v), want 5 and the name of the copy", code, env.Err())
	}
	if left := f.left(); !slices.Contains(left, "NetworkPolicy/"+drillCopy) {
		t.Errorf("the copy's pod still runs and its rule is gone: %v", left)
	}
	if !strings.Contains(logs, "delete networkpolicy "+drillCopy) {
		t.Errorf("the log does not say how to remove the rule:\n%s", logs)
	}
}

// Given a WAL archiver, the copy would write its own timeline into the store
// it was read from.
func TestDBRestoreDrillNeverArchives(t *testing.T) {
	f := newDrillFixture(t)
	f.passes()
	spec := f.copySpec()
	if plugins, ok := spec["plugins"].([]any); !ok || len(plugins) != 0 {
		t.Errorf("the copy has plugins %v, want an empty list", spec["plugins"])
	}
	if spec["backup"] != nil {
		t.Errorf("the copy has a backup section: %v", spec["backup"])
	}
}

// Whether it passes or fails, the drill creates and deletes the copy and its
// rule, by name, and nothing else.
func TestDBRestoreDrillTouchesOnlyWhatItMade(t *testing.T) {
	for name, series := range map[string]string{"a drill that passes": drillSeries, "a copy that never comes up": "empty-series"} {
		t.Run(name, func(t *testing.T) {
			f := newDrillFixture(t)
			f.archiver()["serverName"] = series
			want := 5
			if series == drillSeries {
				want = 0
			}
			if _, code, logs := f.run(); code != want {
				t.Fatalf("exit %d, want %d\n%s", code, want, logs)
			}
			for _, c := range f.calls() {
				line := strings.Join(c.Args, " ")
				switch {
				case c.has("get"), c.has("wait"), c.has("exec"):
				case c.Stdin != "":
					var m object
					if err := yaml.Unmarshal([]byte(c.Stdin), &m); err != nil || dig(m, "metadata", "name") != drillCopy {
						t.Errorf("the drill created something that is not the copy:\n%s", c.Stdin)
					}
				case c.has("delete") && strings.Contains(line, drillCopy) && !strings.Contains(line, "namespace") && !strings.Contains(line, "--all"):
				default:
					t.Errorf("the drill ran kubectl %s", line)
				}
			}
			if left := f.left(); len(left) != 0 {
				t.Errorf("the drill left %v behind", left)
			}
		})
	}
}

// The drill took a namespace once, and deleted it when it was done, also one
// it had not made. Neither kind of store can be read from another namespace,
// so the option is gone.
func TestDBRestoreDrillTakesNoOtherNamespace(t *testing.T) {
	f := newDrillFixture(t)
	f.others = []object{{"kind": "Namespace", "metadata": object{"name": "someone-elses"}}}
	f.fails(2, "--scratchNamespace=someone-elses")
	if calls := f.calls(); len(calls) != 0 {
		t.Errorf("the drill made %d calls, the last %v", len(calls), calls[len(calls)-1].Args)
	}
}

// --keep leaves the copy for a post-mortem, still closed off, and says how to
// remove both.
func TestDBRestoreDrillKeepsBothOnRequest(t *testing.T) {
	f := newDrillFixture(t)
	_, code, logs := f.run("--keep")
	if code != 0 {
		t.Fatalf("exit %d\n%s", code, logs)
	}
	if left, want := f.left(), []string{"NetworkPolicy/" + drillCopy, "Cluster/" + drillCopy, "Pod/" + drillCopy + "-1"}; !reflect.DeepEqual(left, want) {
		t.Errorf("--keep left %v, want %v", left, want)
	}
	for _, want := range []string{"delete clusters.postgresql.cnpg.io " + drillCopy, "delete networkpolicy " + drillCopy} {
		if !strings.Contains(logs, want) {
			t.Errorf("the log does not say to %s:\n%s", want, logs)
		}
	}
}

// What another drill left, or kept on purpose, is not this one's to replace or
// remove.
func TestDBRestoreDrillLeavesAnEarlierCopyAlone(t *testing.T) {
	for _, kind := range []string{"Cluster", "NetworkPolicy"} {
		t.Run(kind, func(t *testing.T) {
			f := newDrillFixture(t)
			f.others = []object{{"kind": kind, "metadata": object{"name": drillCopy}}}
			if msg := f.fails(4); !strings.Contains(msg, drillCopy) {
				t.Errorf("the message does not name it: %s", msg)
			}
			f.madeNothing()
			if left := f.left(); !reflect.DeepEqual(left, []string{kind + "/" + drillCopy}) {
				t.Errorf("the cluster holds %v, want the earlier %s alone", left, kind)
			}
		})
	}
}

// Two drills that start together both find the name free. The one that comes
// second to the rule gives up, and the first one's copy is not its to remove.
func TestDBRestoreDrillLeavesTheCopyOfADrillThatWasFaster(t *testing.T) {
	f := newDrillFixture(t)
	f.env = []string{"DRILL_TEST_RIVAL=" + drillCopy}
	f.fails(5)
	if left, want := f.left(), []string{"NetworkPolicy/" + drillCopy, "Cluster/" + drillCopy}; !reflect.DeepEqual(left, want) {
		t.Errorf("the faster drill is left with %v, want %v", left, want)
	}
}

// Stopped while it waits, the drill still removes the copy, still says so in
// its log, and still gives its result on stdout (run checks that one).
func TestDBRestoreDrillCleansUpWhenItIsStopped(t *testing.T) {
	f := newDrillFixture(t)
	f.env = []string{"DRILL_TEST_STOP=1"}
	_, code, logs := f.run()
	if code == 0 || !strings.Contains(logs, "Removing the copy") {
		t.Errorf("exit %d, and the log does not say that the copy goes:\n%s", code, logs)
	}
	if left := f.left(); len(left) != 0 {
		t.Errorf("the drill left %v behind", left)
	}
}

// The limit is in seconds. "30m" would reach kubectl as 30ms, and the drill
// would blame the backups after no time at all.
func TestDBRestoreDrillWaitsAsLongAsItIsTold(t *testing.T) {
	t.Run("seconds", func(t *testing.T) {
		f := newDrillFixture(t)
		f.passes("--timeout=90")
		if !slices.ContainsFunc(f.calls(), func(c drillCall) bool { return c.has("wait", "--for=condition=Ready", "--timeout=90s") }) {
			t.Error("the drill did not wait 90 seconds for the copy")
		}
	})
	t.Run("anything else", func(t *testing.T) {
		f := newDrillFixture(t)
		f.fails(2, "--timeout=30m")
		f.madeNothing()
	})
}

// The data files belong to one build of PostgreSQL and TimescaleDB.
func TestDBRestoreDrillRunsTheImageTheServerRuns(t *testing.T) {
	f := newDrillFixture(t)
	f.passes()
	if got, want := f.copySpec()["imageName"], f.spec()["imageName"]; got != want {
		t.Errorf("the copy runs %v, want %v", got, want)
	}
}

func TestDBRestoreDrillWorksInTheServersNamespace(t *testing.T) {
	f := newDrillFixture(t)
	f.namespace = "databases"
	f.passes("--sourceNamespace=databases")
	for _, c := range f.calls() {
		if !reflect.DeepEqual(c.Args[:2], []string{"-n", "databases"}) {
			t.Errorf("the drill ran kubectl %s", strings.Join(c.Args, " "))
		}
	}
}

// A check that finds nothing, or gets no answer, fails the drill and says
// which one it was.
func TestDBRestoreDrillSaysWhichCheckFailed(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*drillSeriesFacts)
		says   string
	}{
		{"no critical tables", func(s *drillSeriesFacts) { s.Tables = "0" }, "critical tables"},
		{"no answer about the tables", func(s *drillSeriesFacts) { s.Tables = "" }, "critical tables"},
		{"no TimescaleDB", func(s *drillSeriesFacts) { s.Aggregates = "" }, "TimescaleDB"},
		{"rows that cannot be read", func(s *drillSeriesFacts) { s.Rows = "" }, "MemoryNodes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDrillFixture(t)
			tc.change(f.live())
			if msg := f.fails(5); !strings.Contains(msg, tc.says) {
				t.Errorf("the message does not mention %s: %s", tc.says, msg)
			}
			if left := f.left(); len(left) != 0 {
				t.Errorf("the drill left %v behind", left)
			}
		})
	}
}

// Left alone, the copy goes wherever ordinary pods go, which is beside the live
// site. Given a pool it goes there and nowhere else, past the taint that keeps
// others out.
func TestDBRestoreDrillRunsOnThePoolItIsGiven(t *testing.T) {
	pool := func(label, value string) any {
		return object{"nodeSelector": object{label: value},
			"tolerations": []any{object{"key": label, "operator": "Equal", "value": value}}}
	}
	for name, tc := range map[string]struct {
		args []string
		want any
	}{
		"no pool":        {nil, nil},
		"a pool":         {[]string{"--nodePool=example.com/pool=spare"}, pool("example.com/pool", "spare")},
		"without prefix": {[]string{"--nodePool=pool=Spare_2.b"}, pool("pool", "Spare_2.b")},
		// Both have to reach Kubernetes as text.
		"a number for a value": {[]string{"--nodePool=pool=1"}, pool("pool", "1")},
		"no value":             {[]string{"--nodePool=node-role.example.com/spare="}, pool("node-role.example.com/spare", "")},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDrillFixture(t)
			f.passes(tc.args...)
			if got := f.copySpec()["affinity"]; !reflect.DeepEqual(got, tc.want) {
				t.Errorf("the copy asks for %v, want %v", got, tc.want)
			}
		})
	}
	for _, bad := range []string{
		"spare", "=spare", "/pool=spare", "Example.com/pool=spare", "a/b/pool=spare", "pool=-spare", "pool==spare",
		"pool=spare,zone=1", "pool=two words", `pool=spare"`, "pool=spare\nplugins=x", strings.Repeat("p", 64) + "=spare", "pool=" + strings.Repeat("s", 64),
	} {
		t.Run("not a label: "+bad, func(t *testing.T) {
			f := newDrillFixture(t)
			if msg := f.fails(2, "--nodePool="+bad); !strings.Contains(msg, "--nodePool") {
				t.Errorf("the message does not name the option: %s", msg)
			}
			f.madeNothing()
		})
	}
}

// How long a restore takes depends on the machine, so the result says which one
// it was.
func TestDBRestoreDrillSaysWhereItRan(t *testing.T) {
	if result := newDrillFixture(t).passes(); result["node"] != "node-7" {
		t.Errorf("the result names node %v, want node-7", result["node"])
	}
}

// A pool that does not exist, or is full, leaves the copy waiting for a node
// until the time is up. That says nothing about the backups, and the drill must
// not say it does.
func TestDBRestoreDrillDoesNotBlameTheBackupsForAMissingNode(t *testing.T) {
	const why = "0/4 nodes are available: 4 node(s) didn't match Pod's node affinity/selector."
	f := newDrillFixture(t)
	f.env = []string{"DRILL_TEST_UNPLACED=" + why}
	if msg := f.fails(4, "--nodePool=example.com/pool=typo"); !strings.Contains(msg, why) || strings.Contains(msg, "no working database") {
		t.Errorf("the message does not say why no node took the copy, or blames the backups: %s", msg)
	}
	if left := f.left(); len(left) != 0 {
		t.Errorf("the drill left %v behind", left)
	}
}

// Several installations can share a server, and none of its definitions lists
// their databases. The drill finds them in the copy, checks each, and says what
// each one holds.
func TestDBRestoreDrillChecksEveryDatabaseOfMemQL(t *testing.T) {
	result := newDrillFixture(t).shared().passes()
	want := []any{
		object{"name": "acme", "criticalTables": 2.0, "continuousAggregates": 0.0, "memoryNodeRows": 34.0, "newestRowAt": "2026-12-22T00:30:00Z"},
		object{"name": "memql", "criticalTables": 2.0, "continuousAggregates": 3.0, "memoryNodeRows": 1200.0, "newestRowAt": "2026-12-22T00:35:58Z"},
	}
	if !reflect.DeepEqual(result["databases"], want) {
		t.Errorf("the drill checked %v, want %v", result["databases"], want)
	}
}

// The installation a server was made for can be retired, and its database
// dropped. The others' backups are as good as before.
func TestDBRestoreDrillNeedsNoDatabaseCalledMemql(t *testing.T) {
	f := newDrillFixture(t)
	f.live().Database = "acme"
	if result := f.passes(); dig(result, "databases", 0, "name") != "acme" {
		t.Errorf("the drill checked %v, want acme", result["databases"])
	}
}

// One good database does not make up for another that is not, and one that will
// not answer is not taken for somebody else's.
func TestDBRestoreDrillFailsOnOneBadDatabaseOfSeveral(t *testing.T) {
	for name, change := range map[string]func(*drillDatabaseFacts){
		"whose rows cannot be read":            func(d *drillDatabaseFacts) { d.Rows = "" },
		"without TimescaleDB":                  func(d *drillDatabaseFacts) { d.Aggregates = "" },
		"that will not say what tables it has": func(d *drillDatabaseFacts) { d.Tables = "" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newDrillFixture(t).shared()
			change(f.live().Others["acme"])
			if msg := f.fails(5); !strings.Contains(msg, "acme") {
				t.Errorf("the message does not name the database: %s", msg)
			}
			if left := f.left(); len(left) != 0 {
				t.Errorf("the drill left %v behind", left)
			}
		})
	}
	t.Run("when it will not say which it has", func(t *testing.T) {
		f := newDrillFixture(t)
		f.live().NoNames = true
		if msg := f.fails(5); !strings.Contains(msg, "which databases") {
			t.Errorf("the message does not say what could not be read: %s", msg)
		}
	})
}

// Given one database the drill checks that one and no other, and is strict
// about it: it has to be there, under its whole name, with its schema.
func TestDBRestoreDrillChecksTheDatabaseItIsGiven(t *testing.T) {
	t.Run("and no other", func(t *testing.T) {
		f := newDrillFixture(t).shared()
		f.live().Rows = ""
		result := f.passes("--database=acme")
		if got, _ := result["databases"].([]any); len(got) != 1 || dig(got, 0, "name") != "acme" {
			t.Errorf("the drill checked %v, want acme alone", result["databases"])
		}
	})
	for given, says := range map[string]string{"nowhere": "acme, app, memql, postgres, wiki", "mem": "acme, app, memql, postgres, wiki", "wiki": "critical tables"} {
		t.Run(given, func(t *testing.T) {
			f := newDrillFixture(t).shared()
			if msg := f.fails(5, "--database="+given); !strings.Contains(msg, given) || !strings.Contains(msg, says) {
				t.Errorf("the message does not name %s and say %q: %s", given, says, msg)
			}
			if left := f.left(); len(left) != 0 {
				t.Errorf("the drill left %v behind", left)
			}
		})
	}
}

// The make target hands both options on, whatever is in them.
func TestMakePassesTheRestoreDrillItsPoolAndDatabase(t *testing.T) {
	if _, err := exec.LookPath("make"); err != nil {
		t.Skip("make not available")
	}
	f := newDrillFixture(t)
	f.live().Others = map[string]*drillDatabaseFacts{"two words": {NewestRow: "2026-12-22T00:30:00Z", Tables: "2", Aggregates: "0", Rows: "34"}}
	env, code, logs := f.runAs("make", "--no-print-directory", "-C", filepath.Join("..", ".."), "db-restore-drill",
		"NODE_POOL=example.com/pool=spare", "DATABASE=two words")
	if code != 0 {
		t.Fatalf("exit %d: %v\n%s", code, env.Err(), logs)
	}
	if got := dig(f.copySpec(), "affinity", "nodeSelector"); !reflect.DeepEqual(got, object{"example.com/pool": "spare"}) {
		t.Errorf("the copy runs on nodes with %v, want example.com/pool=spare", got)
	}
	if got, _ := f.result(env)["databases"].([]any); len(got) != 1 || dig(got, 0, "name") != "two words" {
		t.Errorf("the drill checked %v, want the database it was given", got)
	}
}

// A server that holds nothing yet has good backups too. By the time rows are
// counted the copy is known to be that server's, so none is only pointed out.
func TestDBRestoreDrillPointsOutAnEmptyDatabase(t *testing.T) {
	f := newDrillFixture(t)
	f.live().Rows, f.live().NewestRow = "0", ""
	_, code, logs := f.run()
	if code != 0 || !strings.Contains(logs, "ZERO MemoryNodes rows") {
		t.Errorf("exit %d, want 0 and a warning:\n%s", code, logs)
	}
}

// The runbook's recovery example is what someone copies in an emergency. It
// reads the store the way the drill does, and leaves the series to be filled
// in: a name that looks right is how a September backup gets restored in
// December.
func TestRunbookRecoveryExampleReadsTheStoreAsTheDrillDoes(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "docs", "internal", "ops", "dr-runbook.md"))
	if err != nil {
		t.Fatal(err)
	}
	_, section, found := strings.Cut(string(raw), "### What recovery looks like\n")
	if !found {
		t.Fatal("the runbook has no section on what recovery looks like")
	}
	section, _, _ = strings.Cut(section, "\n### ")
	_, example, _ := strings.Cut(section, "```yaml\n")
	example, _, _ = strings.Cut(example, "\n```")
	var m object
	if err := yaml.Unmarshal([]byte(example), &m); err != nil || m["kind"] != "Cluster" {
		t.Fatalf("the example is not a Cluster (%v):\n%s", err, example)
	}
	spec, _ := m["spec"].(object)

	f := newDrillFixture(t)
	f.trustOnly(drillServer)
	f.passes()
	drill := f.copySpec()
	for _, path := range [][]any{
		{"plugins"}, {"serviceAccountName"}, {"inheritedMetadata"}, {"bootstrap", "recovery", "source"},
		{"externalClusters", 0, "name"}, {"externalClusters", 0, "plugin", "name"},
		{"externalClusters", 0, "plugin", "parameters", "barmanObjectName"},
	} {
		if got, want := dig(spec, path...), dig(drill, path...); !reflect.DeepEqual(got, want) {
			t.Errorf("the example's %v is %v, the drill's is %v", path, got, want)
		}
	}
	if series, _ := dig(spec, "externalClusters", 0, "plugin", "parameters", "serverName").(string); !strings.HasPrefix(series, "<") {
		t.Errorf("the example names series %q as if it were always that one", series)
	}
	if !strings.Contains(section, "{.spec.plugins}") || !strings.Contains(section, "serverRecoveryWindow") {
		t.Error("the runbook does not say where to read the series' name, with the server still there and without it")
	}
}
