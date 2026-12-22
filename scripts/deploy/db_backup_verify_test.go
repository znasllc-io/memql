// Tests for scripts/deploy/db-backup-verify.sh (capability deploy.dbBackupVerify).
//
// The check runs against the fake kubectl of db_restore_drill_test.go and a
// fake az, which lists a container the way the real one does. No test reaches
// a real store or cluster. Names and numbers are synthetic.
package deploy

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/znasllc-io/memql/core/capabilityresult"
)

const (
	verifyAccount   = "stexamplebackup"
	verifyContainer = "memql-db-backups"
)

// verifyAzFake is az, as much of it as the check uses. It lists as az 2.91.0
// was seen to list a store of 5,640 files: in the order of the names, 5,000 of
// them unless --num-results says otherwise, and no output when a query finds
// nothing. Given a connection string it reads the account the string names,
// whatever --account-name says, and quotes one it cannot read, key and all.
// Everything else is an unexpected call (exit 9).
const verifyAzFake = `#!/usr/bin/env python3
import json, os, re, sys
from pathlib import Path
root = Path(os.environ['DRILL_TEST_STATE'])
argv = sys.argv[1:]
with (root / 'calls').open('a') as f:
    f.write(json.dumps({'args': ['az'] + argv, 'stdin': ''}) + '\n')
store = json.loads((root / 'store').read_text())
def die(msg, code=1):
    sys.stderr.write(msg + '\n')
    sys.exit(code)
def answer(value):
    if value is not None:
        print(value)
    sys.exit(0)
command, opts, it = [], {}, iter(argv)
for a in it:
    if a.startswith('--'):
        opts[a] = next(it)
    else:
        command.append(a)
command, query = ' '.join(command), opts.pop('--query', '')
if opts.pop('--output', '') != 'tsv':
    die('fake az: unexpected output format', 9)
if command == 'account show' and query == 'id' and not opts:
    answer('12345678-1234-1234-1234-123456789012')
account = opts.pop('--account-name')
if opts.pop('--auth-mode', '') != 'login':
    string = os.environ['AZURE_STORAGE_CONNECTION_STRING']
    if not all('=' in part for part in string.strip(';').split(';')):
        die('ERROR: Invalid connection string: ' + string + ', err detail: Connection string is either blank or malformed.')
    account = re.search('(?:AccountName=|BlobEndpoint=https://)([^;.]*)', string).group(1)
elif store['signed_out']:
    die('ERROR: AADSTS700082: The refresh token has expired due to inactivity.')
if account != store['account']:
    die('ERROR: <urllib3.connection.HTTPSConnection>: Failed to resolve ' + account)
if command == 'storage container list' and not opts:
    wanted = re.fullmatch(r"\[\?name=='([^']*)'\] \| \[0\]\.name", query)
    answer(store['container'] if wanted and wanted.group(1) == store['container'] else None)
if command == 'storage blob list':
    if opts.pop('--container-name') != store['container']:
        die('ERROR: The specified container does not exist.', 3)
    if store['denied']:
        die('ERROR: \nYou do not have the required permissions needed to perform this operation.')
    prefix, most = opts.pop('--prefix', ''), opts.pop('--num-results', '5000')
    if store['breaks'] and prefix.startswith(store['breaks']):
        die('ERROR: Connection aborted.')
    files = sorted((n, at.replace('Z', '+00:00')) for n, at in store['files'].items() if n.startswith(prefix))
    if most != '*':
        files = files[:int(most)]
    if query == '' and not opts:
        answer('\n'.join(n for n, _ in files) or None)
    newest = re.fullmatch(r"max_by\(\[(?:\?contains\(name, '([^']*)'\))?\], &properties\.lastModified\)\.properties\.lastModified", query)
    if newest and not opts:
        answer(max((at for n, at in files if (newest.group(1) or '') in n), default=None))
    if query == "join(', ', [].name)" and opts == {'--delimiter': '/'}:
        answer(', '.join(sorted({n.split('/')[0] + '/' for n, _ in files})))
die('fake az: unexpected call: ' + ' '.join(argv), 9)
`

// verifyDate is what the date of macOS and the one of GNU have in common.
const verifyDate = `#!/bin/sh
for a in "$@"; do
  case "$a" in
    -u|+*) ;;
    *) echo "date: illegal option -- $a" >&2; exit 1 ;;
  esac
done
exec /bin/date "$@"
`

// silentKubectl is kubectl before a cluster that does not answer. The real one
// was seen to try for minutes without a time limit.
const silentKubectl = `#!/bin/sh
case "$*" in
  *--request-timeout=*) echo 'Unable to connect to the server: request canceled' >&2; exit 1 ;;
esac
echo 'fake kubectl: unexpected call without a time limit' >&2
exit 9
`

// verifyFixture is the drill's fake installation with a store that can be
// listed: the files in its container, and when each was written.
type verifyFixture struct {
	*drillFixture
	gone        bool   // the live server's Cluster does not exist
	account     string // the storage account the container is in
	destination string // where the live server's ObjectStore writes
	files       map[string]string
	denied      bool   // the identity may not read the container's files
	signedOut   bool   // the sign-in has expired, which az account show does not tell
	breaks      string // a listing below this folder breaks off
}

func newVerifyFixture(t *testing.T) *verifyFixture {
	t.Helper()
	f := &verifyFixture{drillFixture: newDrillFixture(t), account: verifyAccount, files: map[string]string{},
		destination: "https://" + verifyAccount + ".blob.core.windows.net/" + verifyContainer + "/"}
	f.program("az", verifyAzFake)
	// The generation before is still there, under the server's own name, and
	// ended in September.
	f.backup(drillServer, "2026-09-09T05:25:48Z")
	f.log(drillServer, 0x9120, "2026-09-09T05:25:40Z")
	f.backup(drillSeries, hoursAgo(29))
	f.backup(drillSeries, hoursAgo(5))
	f.log(drillSeries, 0xE010, hoursAgo(29))
	f.log(drillSeries, 0xE380, hoursAgo(1.5))
	return f
}

// program puts an executable in front of the installed one of that name.
func (f *verifyFixture) program(name, body string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.dir, name), []byte(body), 0o755); err != nil {
		f.t.Fatal(err)
	}
}

// backup adds a base backup that was finished at the given time.
func (f *verifyFixture) backup(series, at string) {
	f.files[f.attempt(series, at)+"/data.tar"] = at
}

// attempt adds a base backup that failed at the given time, and returns its
// folder. barman writes backup.info at the start and at the end, whatever the
// end is, and completes the data last, so of an attempt nothing else is seen.
func (f *verifyFixture) attempt(series, at string) string {
	folder := series + "/base/" + strings.NewReplacer("-", "", ":", "", "Z", "").Replace(at)
	f.files[folder+"/backup.info"] = at
	return folder
}

// log adds the nth file of a series' log.
func (f *verifyFixture) log(series string, n int, at string) {
	name := fmt.Sprintf("%08X%08X%08X", 1, n/256, n%256)
	f.files[series+"/wals/"+name[:16]+"/"+name] = at
}

// remove takes away every file below a folder.
func (f *verifyFixture) remove(folder string) {
	for name := range f.files {
		if strings.HasPrefix(name, folder) {
			delete(f.files, name)
		}
	}
}

// verdict is what one run of the check said.
type verdict struct {
	result object // of its envelope
	msg    string // its error, empty on success
	log    string
}

// exits runs the check once and fails the test unless it exits with code.
func (f *verifyFixture) exits(code int, args ...string) verdict {
	f.t.Helper()
	return f.runs(code, exec.Command("bash", append([]string{aksScript(f.t, "db-backup-verify.sh"), "--account=" + f.account}, args...)...))
}

func (f *verifyFixture) runs(code int, cmd *exec.Cmd) verdict {
	f.t.Helper()
	objects := []object{{"kind": "ObjectStore", "metadata": object{"name": drillStore, "namespace": f.namespace},
		"spec": object{"configuration": object{"destinationPath": f.destination}}}}
	if !f.gone {
		f.server["metadata"].(object)["namespace"] = f.namespace
		objects = append(objects, f.server)
	}
	f.write("objects", objects)
	f.write("store", object{"account": f.account, "container": verifyContainer, "files": f.files,
		"denied": f.denied, "signed_out": f.signedOut, "breaks": f.breaks})
	cmd.Env = append(os.Environ(), "PATH="+f.dir+":"+os.Getenv("PATH"), "DRILL_TEST_STATE="+f.dir,
		"KUBECONFIG=/dev/null", "AZURE_STORAGE_CONNECTION_STRING=")
	cmd.Env = append(cmd.Env, f.env...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	_ = cmd.Run() // the exit code is judged below
	got := verdict{log: stderr.String()}
	if strings.Contains(got.log, ": unexpected") {
		f.t.Fatalf("the check made a call a fake does not know:\n%s", got.log)
	}
	env, err := capabilityresult.ParseCapabilityResult(stdout.Bytes())
	if err != nil || strings.Count(stdout.String(), "\n") != 1 {
		f.t.Fatalf("stdout is not one result envelope (%v): %q\nstderr: %s", err, stdout.String(), got.log)
	}
	if err := json.Unmarshal(env.Result, &got.result); err != nil {
		f.t.Fatalf("the result is not an object: %v\n%s", err, stdout.String())
	}
	for key := range got.result {
		if n := strings.Count(stdout.String(), `"`+key+`":`); n != 1 {
			f.t.Errorf("the envelope has %q %d times: %s", key, n, stdout.String())
		}
	}
	if env.Error != nil {
		got.msg = env.Error.Message
	}
	if exit := cmd.ProcessState.ExitCode(); exit != code || env.OK != (exit == 0) {
		f.t.Fatalf("exit %d (ok %v), want %d: %s\n%s", exit, env.OK, code, got.msg, got.log)
	}
	return got
}

// reports fails the test unless the result has each of these fields.
func (v verdict) reports(t *testing.T, want object) {
	t.Helper()
	for key, value := range want {
		if v.result[key] != value {
			t.Errorf("the result says %s is %v, want %v", key, v.result[key], value)
		}
	}
}

// The answer does not depend on the machine that asks. The times were once
// read with `date -d`, which only GNU's has, and the error was hidden: on macOS
// every store looked as if nothing had ever been written to it. This date
// refuses what either platform has alone, so both faults show on both.
func TestDBBackupVerifyReadsTheTimesOnEveryPlatform(t *testing.T) {
	f := newVerifyFixture(t)
	f.program("date", verifyDate)
	base, log := hoursAgo(3), hoursAgo(1)
	f.backup(drillSeries, base)
	f.log(drillSeries, 0xE3C0, log)
	f.exits(0, "--server="+drillSeries).reports(t, object{
		"baseBackupFound": true, "baseBackupAgeHours": 3.0, "baseBackupAt": base,
		"walArchiveFound": true, "walArchiveAgeHours": 1.0, "walArchiveAt": log,
	})
}

// The check answers for the series the live server archives into. Under the
// server's own name the store holds the generation before, and looking there
// it said that backups had stopped in September.
func TestDBBackupVerifyLooksAtTheSeriesTheServerArchivesInto(t *testing.T) {
	t.Run("the server's name is an old series", func(t *testing.T) {
		newVerifyFixture(t).exits(0).reports(t, object{"server": drillSeries, "baseBackupAgeHours": 5.0})
	})
	t.Run("the server's name is another server's, and healthy", func(t *testing.T) {
		f := newVerifyFixture(t)
		f.backup(drillServer, hoursAgo(5))
		f.log(drillServer, 0x9130, hoursAgo(1))
		f.remove(drillSeries + "/base/")
		if got := f.exits(5); got.result["server"] != drillSeries || !strings.Contains(got.msg, drillSeries) {
			t.Errorf("looked at %v and said: %s", got.result["server"], got.msg)
		}
	})
	// A server whose archiver names no series archives under its own name, which
	// is the plugin's default.
	t.Run("the archiver names none", func(t *testing.T) {
		f := newVerifyFixture(t)
		delete(f.archiver(), "serverName")
		f.backup(drillServer, hoursAgo(3))
		f.log(drillServer, 0x9130, hoursAgo(1))
		f.exits(0).reports(t, object{"server": drillServer, "baseBackupAgeHours": 3.0})
	})
	t.Run("in a folder of the container", func(t *testing.T) {
		f := newVerifyFixture(t)
		f.destination += "instance-a/"
		f.backup("instance-a/"+drillSeries, hoursAgo(3))
		f.log("instance-a/"+drillSeries, 0xE380, hoursAgo(1))
		f.exits(0).reports(t, object{"server": "instance-a/" + drillSeries, "baseBackupAgeHours": 3.0})
	})
}

// With the server gone there is nobody to ask. The name then comes from one of
// the runbook's other sources, and the check needs no cluster.
func TestDBBackupVerifyTakesTheSeriesItIsGiven(t *testing.T) {
	f := newVerifyFixture(t)
	f.gone = true
	for _, given := range []string{drillSeries, drillSeries + "/"} {
		f.exits(0, "--server="+given).reports(t, object{"server": drillSeries, "baseBackupAgeHours": 5.0})
	}
}

// Without a name, and without a live server that writes to this very store, no
// series is looked at. kubectl may well point at another cluster, whose server
// has the same name and says nothing about the store that was asked about.
func TestDBBackupVerifyDoesNotGuessTheSeries(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*verifyFixture)
		says   string
	}{
		{"no server", func(f *verifyFixture) { f.gone = true }, drillServer},
		{"a server that does not answer", func(f *verifyFixture) { f.program("kubectl", silentKubectl) }, drillServer},
		{"no archiver", func(f *verifyFixture) { f.spec()["plugins"] = f.spec()["plugins"].([]any)[:1] }, drillServer},
		{"no store", func(f *verifyFixture) { f.archiver()["barmanObjectName"] = "not-there" }, "not-there"},
		{"a server of another account", func(f *verifyFixture) {
			f.destination = "https://stother.blob.core.windows.net/" + verifyContainer + "/"
		}, "stother"},
		{"a server of another container", func(f *verifyFixture) {
			f.destination = "https://" + verifyAccount + ".blob.core.windows.net/" + verifyContainer + "-2/"
		}, verifyContainer + "-2"},
		{"a local cluster's server", func(f *verifyFixture) {
			f.destination = "http://azurite:10000/devstoreaccount1/" + verifyContainer
		}, "devstoreaccount1"},
		{"a store without an account", func(f *verifyFixture) { f.destination = "azure://" + verifyContainer + "/" }, "memql#4460"},
		{"a store without an account, in a folder", func(f *verifyFixture) {
			f.destination = "azure://" + verifyContainer + "/instance-a/nightly/"
		}, "memql#4460"},
		{"a store without a container", func(f *verifyFixture) {
			f.destination = "https://" + verifyAccount + ".blob.core.windows.net/"
		}, "memql#4460"},
		{"an address with a key in it", func(f *verifyFixture) {
			f.destination = "https://user:SECRET@stother.blob.core.windows.net/" + verifyContainer + "/?sig=SECRET"
		}, "stother"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newVerifyFixture(t)
			tc.change(f)
			got := f.exits(4)
			if !strings.Contains(got.msg, tc.says) || !strings.Contains(got.msg, "--server") {
				t.Errorf("the message names neither %s nor the way on: %s", tc.says, got.msg)
			}
			if found, said := got.result["baseBackupFound"]; said {
				t.Errorf("the result says baseBackupFound is %v", found)
			}
			if strings.Contains(got.msg+got.log, "SECRET") {
				t.Errorf("the key is in the output: %s\n%s", got.msg, got.log)
			}
		})
	}
}

// Thirty days of log are more files than az lists unasked. It stops at 5,000,
// in the order of their names, so the ones it leaves out are the newest, and an
// archive that is minutes old looked days old.
func TestDBBackupVerifyReadsALongArchiveToItsEnd(t *testing.T) {
	f := newVerifyFixture(t)
	f.remove(drillSeries + "/wals/")
	const files = 9000
	for n := range files {
		f.log(drillSeries, 0xE400+n, hoursAgo(1+0.08*float64(files-1-n)))
	}
	f.exits(0, "--server="+drillSeries).reports(t, object{"walArchiveAgeHours": 1.0})
}

// A listing that breaks off says nothing about backups. It was taken for an
// empty one, and the check reported that no backup had ever been written.
func TestDBBackupVerifyDoesNotTakeAFailedListingForAnEmptyOne(t *testing.T) {
	for folder, field := range map[string]string{"base": "baseBackupFound", "wals": "walArchiveFound"} {
		t.Run(folder, func(t *testing.T) {
			f := newVerifyFixture(t)
			f.breaks = drillSeries + "/" + folder + "/"
			got := f.exits(5, "--server="+drillSeries)
			if found, said := got.result[field]; said {
				t.Errorf("the result says %s is %v", field, found)
			}
			if !strings.Contains(got.msg, f.breaks) || !strings.Contains(got.log, "Connection aborted") {
				t.Errorf("neither what could not be read nor why is said: %s\n%s", got.msg, got.log)
			}
		})
	}
}

// Backups that never ran and backups that no longer run are different faults,
// and neither may pass.
func TestDBBackupVerifyTellsNeverFromStopped(t *testing.T) {
	t.Run("never", func(t *testing.T) {
		f := newVerifyFixture(t)
		f.remove(drillSeries + "/base/")
		got := f.exits(5, "--server="+drillSeries)
		got.reports(t, object{"baseBackupFound": false, "walArchiveFound": true})
		if !strings.Contains(got.msg, drillSeries+"/base/") || strings.Contains(got.msg, "name may be wrong") {
			t.Errorf("the message does not say where it looked, or doubts the name of a series that has a log: %s", got.msg)
		}
	})
	t.Run("never, and tonight's failed", func(t *testing.T) {
		f := newVerifyFixture(t)
		f.remove(drillSeries + "/base/")
		f.attempt(drillSeries, hoursAgo(5))
		f.exits(5, "--server="+drillSeries).reports(t, object{"baseBackupFound": false, "walArchiveFound": true})
	})
	stopped := func(t *testing.T) *verifyFixture {
		f := newVerifyFixture(t)
		f.remove(drillSeries + "/base/")
		f.backup(drillSeries, hoursAgo(30.5))
		return f
	}
	t.Run("stopped", func(t *testing.T) {
		got := stopped(t).exits(5, "--server="+drillSeries)
		got.reports(t, object{"baseBackupFound": true, "baseBackupAgeHours": 30.0})
		if !strings.Contains(got.msg, "30h") || !strings.Contains(got.msg, drillSeries) {
			t.Errorf("the message names neither the age nor the series: %s", got.msg)
		}
	})
	t.Run("stopped, and every night since failed", func(t *testing.T) {
		f := stopped(t)
		f.attempt(drillSeries, hoursAgo(5))
		f.exits(5, "--server="+drillSeries).reports(t, object{"baseBackupFound": true, "baseBackupAgeHours": 30.0})
	})
	t.Run("neither, compressed", func(t *testing.T) {
		f := stopped(t)
		f.files[f.attempt(drillSeries, hoursAgo(5))+"/data.tar.gz"] = hoursAgo(5)
		f.exits(0, "--server="+drillSeries).reports(t, object{"baseBackupAgeHours": 5.0})
	})
	t.Run("within the limit it was given", func(t *testing.T) {
		stopped(t).exits(0, "--server="+drillSeries, "--max-age-hours=48").reports(t, object{"maxAgeHours": 48.0})
	})
	t.Run("past a limit with a leading zero", func(t *testing.T) {
		stopped(t).exits(5, "--server="+drillSeries, "--max-age-hours=08").reports(t, object{"maxAgeHours": 8.0})
	})
}

// In a series that holds nothing at all, it may be the name that is wrong. So
// the names that are there are given.
func TestDBBackupVerifySaysWhatElseIsThere(t *testing.T) {
	t.Run("other series", func(t *testing.T) {
		got := newVerifyFixture(t).exits(5, "--server=memql-db-gen-2")
		got.reports(t, object{"baseBackupFound": false, "walArchiveFound": false})
		if !strings.Contains(got.msg, "memql-db-gen-2/base/") || !strings.Contains(got.msg, drillSeries+"/, "+drillServer+"/") {
			t.Errorf("the message names neither where it looked nor the series that are there: %s", got.msg)
		}
	})
	t.Run("nothing", func(t *testing.T) {
		f := newVerifyFixture(t)
		f.remove("")
		if got := f.exits(5); !strings.Contains(got.msg, "holds nothing") {
			t.Errorf("the message does not say that the container is empty: %s", got.msg)
		}
	})
}

// A base backup is a copy of a server that kept writing. Without the log of
// those minutes, which only the archive has, it cannot be restored at all. That
// was a warning, which spoke of a recovery to the base itself. A log that ends
// before the backup is one now: archiving may have stopped, or nothing may have
// been written, and a backup taken from a standby does not wait for its log.
func TestDBBackupVerifyWantsTheLogOfTheNewestBaseBackup(t *testing.T) {
	for _, tc := range []struct {
		name  string
		log   []string // when its files were written; the base backup is 5.9 hours old
		code  int
		want  object
		msg   string
		warns bool
	}{
		{"none at all", nil, 5, object{"baseBackupFound": true, "walArchiveFound": false}, "CANNOT BE RESTORED", false},
		{"it ended before", []string{hoursAgo(72)}, 0, object{"baseBackupAgeHours": 5.0, "walArchiveAgeHours": 72.0}, "", true},
		// The log is archived some minutes before the data is complete, and here the
		// full hour lies between the two.
		{"it ended with the backup", []string{hoursAgo(72), hoursAgo(6.1)}, 0, object{"baseBackupAgeHours": 5.0, "walArchiveAgeHours": 6.0}, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newVerifyFixture(t)
			f.remove(drillSeries + "/")
			f.backup(drillSeries, hoursAgo(5.9))
			for n, at := range tc.log {
				f.log(drillSeries, 0xE000+n, at)
			}
			got := f.exits(tc.code, "--server="+drillSeries)
			got.reports(t, tc.want)
			if !strings.Contains(got.msg, tc.msg) {
				t.Errorf("the message does not say what the backup is worth: %s", got.msg)
			}
			if strings.Contains(got.log, "WARN:") != tc.warns {
				t.Errorf("a warning is wanted: %v; the log:\n%s", tc.warns, got.log)
			}
		})
	}
}

// Not being allowed to look is not a missing backup, and a missing container
// is not a missing permission. When neither can be told, neither is claimed.
func TestDBBackupVerifySaysWhyItCannotLook(t *testing.T) {
	t.Run("no permission", func(t *testing.T) {
		f := newVerifyFixture(t)
		f.denied = true
		f.exits(3).reports(t, object{"containerExists": true})
	})
	t.Run("no container", func(t *testing.T) {
		f := newVerifyFixture(t)
		f.exits(5, "--server="+drillSeries, "--container=not-there").reports(t, object{"containerExists": false})
	})
	for _, tc := range []struct {
		name string
		env  string
		args []string
		says string // the way on, in the message
		log  string // what of az's own words has to be in the log
	}{
		{"an expired sign-in", "", nil, "az login", "refresh token has expired"},
		{"a connection string that was cut off", "AZURE_STORAGE_CONNECTION_STRING=AccountName=" + verifyAccount + ";AccountKey=SECRET;Shared",
			[]string{"--auth=connection-string"}, "connection string", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newVerifyFixture(t)
			f.signedOut, f.env = true, []string{tc.env}
			got := f.exits(5, append(tc.args, "--server="+drillSeries)...)
			if exists, said := got.result["containerExists"]; said || strings.Contains(got.msg, "does not exist") {
				t.Errorf("the result says containerExists is %v, and the message: %s", exists, got.msg)
			}
			if !strings.Contains(got.msg, tc.says) || !strings.Contains(got.log, tc.log) {
				t.Errorf("neither the way on nor what az said is shown: %s\n%s", got.msg, got.log)
			}
			if strings.Contains(got.msg+got.log, "SECRET") {
				t.Errorf("the key is in the output: %s\n%s", got.msg, got.log)
			}
		})
	}
}

// Given a connection string, az reads the account the string names, whatever
// account the check was asked about.
func TestDBBackupVerifyReadsTheAccountItNames(t *testing.T) {
	emulated := func(t *testing.T, account string) *verifyFixture {
		f := newVerifyFixture(t)
		f.account = "devstoreaccount1"
		f.destination = "http://azurite:10000/devstoreaccount1/" + verifyContainer
		f.env = []string{"AZURE_STORAGE_CONNECTION_STRING=DefaultEndpointsProtocol=http;AccountName=" + account + ";AccountKey=none;"}
		return f
	}
	t.Run("the string's own", func(t *testing.T) {
		emulated(t, "devstoreaccount1").exits(0, "--auth=connection-string").reports(t, object{"account": "devstoreaccount1", "server": drillSeries})
	})
	t.Run("another one", func(t *testing.T) {
		if got := emulated(t, "stother").exits(2, "--auth=connection-string"); !strings.Contains(got.msg, "devstoreaccount1") {
			t.Errorf("the message does not name the account it was asked about: %s", got.msg)
		}
	})
	// A string with a signature names the account in its address alone.
	signed := func(t *testing.T, account string) *verifyFixture {
		f := newVerifyFixture(t)
		f.env = []string{"AZURE_STORAGE_CONNECTION_STRING=BlobEndpoint=https://" + account + ".blob.core.windows.net/;SharedAccessSignature=sv=2022-11-02&sig=none"}
		return f
	}
	t.Run("the signed string's own", func(t *testing.T) {
		signed(t, verifyAccount).exits(0, "--auth=connection-string").reports(t, object{"account": verifyAccount, "server": drillSeries})
	})
	t.Run("another one, signed", func(t *testing.T) {
		if got := signed(t, "stother").exits(2, "--auth=connection-string"); !strings.Contains(got.msg, verifyAccount) {
			t.Errorf("the message does not name the account it was asked about: %s", got.msg)
		}
	})
}

// After a recovery the live server has another name, and may be in another
// namespace. The make target hands both on.
func TestMakeDBBackupVerifyAsksTheServerItIsGiven(t *testing.T) {
	if _, err := exec.LookPath("make"); err != nil {
		t.Skip("make not available")
	}
	f := newVerifyFixture(t)
	f.namespace = "databases"
	f.server["metadata"].(object)["name"] = "memql-db-recovered"
	f.runs(0, exec.Command("make", "--no-print-directory", "-C", filepath.Join("..", ".."), "db-backup-verify",
		"ACCOUNT="+verifyAccount, "NAMESPACE=databases", "CLUSTER_NAME=memql-db-recovered")).reports(t, object{"server": drillSeries})
}
