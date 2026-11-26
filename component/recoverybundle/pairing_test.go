package recoverybundle

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// waitStart is when the fake clock starts: ten minutes after the night's
// scheduled backup time, as the component's CronJob runs.
var (
	waitStart    = time.Date(2026, 11, 26, 3, 10, 0, 0, time.UTC)
	nightlyStart = time.Date(2026, 11, 26, 3, 0, 0, 0, time.UTC)
)

type fakeClock struct {
	now     time.Time
	sleeps  []time.Duration
	onSleep func(n int)
	err     error
}

func (c *fakeClock) Now() time.Time { return c.now }

func (c *fakeClock) Sleep(_ context.Context, d time.Duration) error {
	if c.err != nil {
		return c.err
	}
	c.sleeps = append(c.sleeps, d)
	c.now = c.now.Add(d)
	if c.onSleep != nil {
		c.onSleep(len(c.sleeps))
	}
	return nil
}

func rfc3339(t time.Time) string { return t.UTC().Format(time.RFC3339) }

func archiverPlugin(store, serverName string) map[string]any {
	params := map[string]any{"barmanObjectName": store}
	if serverName != "" {
		params["serverName"] = serverName
	}
	return map[string]any{"name": "barman-cloud.cloudnative-pg.io", "isWALArchiver": true, "parameters": params}
}

func dbCluster(plugins ...any) map[string]any {
	return map[string]any{
		"apiVersion": "postgresql.cnpg.io/v1", "kind": "Cluster",
		"metadata": map[string]any{"name": "memql-db", "namespace": "memql", "uid": "11111111-2222-3333-4444-555555555555"},
		"spec":     map[string]any{"instances": 2, "plugins": plugins},
	}
}

func schedule(name, cluster string, last time.Time) map[string]any {
	status := map[string]any{}
	if !last.IsZero() {
		status["lastScheduleTime"] = rfc3339(last)
	}
	return map[string]any{
		"apiVersion": "postgresql.cnpg.io/v1", "kind": "ScheduledBackup",
		"metadata": map[string]any{"name": name, "namespace": "memql"},
		"spec":     map[string]any{"cluster": map[string]any{"name": cluster}, "schedule": "0 0 3 * * *"},
		"status":   status,
	}
}

// backupObject builds a Backup the way CNPG's default backupOwnerReference (none)
// leaves it: labelled with its ScheduledBackup and owned by nothing.
func backupObject(name, sched string, created time.Time, phase string, status map[string]any) map[string]any {
	st := map[string]any{"phase": phase}
	for k, v := range status {
		st[k] = v
	}
	labels := map[string]any{}
	if sched != "" {
		labels["cnpg.io/scheduled-backup"] = sched
	}
	return map[string]any{
		"apiVersion": "postgresql.cnpg.io/v1", "kind": "Backup",
		"metadata": map[string]any{"name": name, "namespace": "memql", "labels": labels, "creationTimestamp": rfc3339(created)},
		"spec":     map[string]any{"cluster": map[string]any{"name": "memql-db"}, "method": "plugin"},
		"status":   st,
	}
}

func objectStore(name string, windows map[string]any) map[string]any {
	return map[string]any{
		"apiVersion": "barmancloud.cnpg.io/v1", "kind": "ObjectStore",
		"metadata": map[string]any{"name": name, "namespace": "memql"},
		"spec":     map[string]any{"retentionPolicy": "30d"},
		"status":   map[string]any{"serverRecoveryWindow": windows},
	}
}

var genTwoWindow = map[string]any{
	"firstRecoverabilityPoint": "2026-10-27T03:00:06Z",
	"lastSuccessfulBackupTime": "2026-11-26T03:07:41Z",
}

// newBackupFixture serves a Cluster archiving through the Barman plugin to
// ObjectStore db-backups under server name memql-db-gen2, and its nightly
// ScheduledBackup last run at last. Secrets are served too, so a read of one
// would succeed and be seen.
func newBackupFixture(t *testing.T, last time.Time) *fakeAPI {
	t.Helper()
	f := newFakeAPI(t)
	f.serveGroup(groupCNPG, "v1")
	f.serveGroup(groupBarman, "v1")
	for _, p := range []string{"clusters", "scheduledbackups", "backups"} {
		f.serveKind(groupCNPG, p, true)
	}
	f.serveKind(groupBarman, "objectstores", true)
	f.serveKind("", "secrets", true)
	f.put(groupCNPG, "clusters", dbCluster(archiverPlugin("db-backups", "memql-db-gen2")))
	f.put(groupCNPG, "scheduledbackups", schedule("memql-db-nightly", "memql-db", last))
	f.put(groupBarman, "objectstores", objectStore("db-backups", map[string]any{
		"memql-db-gen2": genTwoWindow,
		"memql-db":      map[string]any{"firstRecoverabilityPoint": "2026-09-01T00:00:00Z"},
	}))
	return f
}

func waitOptions(c *fakeClock) WaitOptions {
	return WaitOptions{
		Namespace: "memql", Cluster: "memql-db", Now: c.Now, Sleep: c.Sleep,
		Logger: slog.New(slog.NewTextHandler(&bytes.Buffer{}, nil)),
	}
}

func requireNoSecretRead(t *testing.T, f *fakeAPI) {
	t.Helper()
	for _, r := range f.requested() {
		if strings.Contains(r, "/secrets") {
			t.Fatalf("the wait read a Secret: %s", r)
		}
	}
}

func TestWaitCompleted(t *testing.T) {
	f := newBackupFixture(t, nightlyStart)
	const name = "memql-db-nightly-20261126030000"
	created := nightlyStart.Add(time.Second)
	f.put(groupCNPG, "backups", backupObject(name, "memql-db-nightly", created, "running", map[string]any{
		"backupId": "20261126T030006", "startedAt": "2026-11-26T03:00:06Z",
	}))
	clock := &fakeClock{now: waitStart}
	clock.onSleep = func(n int) {
		if n == 2 {
			f.put(groupCNPG, "backups", backupObject(name, "memql-db-nightly", created, "completed", map[string]any{
				"backupId": "20261126T030006", "startedAt": "2026-11-26T03:00:06Z", "stoppedAt": "2026-11-26T03:07:41Z",
			}))
		}
	}
	p, err := WaitForBackup(context.Background(), f.api(), waitOptions(clock))
	if err != nil {
		t.Fatalf("WaitForBackup: %v", err)
	}
	started := time.Date(2026, 11, 26, 3, 0, 6, 0, time.UTC)
	stopped := time.Date(2026, 11, 26, 3, 7, 41, 0, time.UTC)
	want := Pairing{
		Backup: name, BackupID: "20261126T030006", Phase: "completed", StartedAt: &started, StoppedAt: &stopped,
		ClusterUID: "11111111-2222-3333-4444-555555555555", ServerName: "memql-db-gen2", ObjectStore: "db-backups",
		RecoveryWindow: genTwoWindow,
	}
	if !reflect.DeepEqual(p, want) {
		t.Fatalf("pairing =\n%+v\nwant\n%+v", p, want)
	}
	if !slices.Equal(clock.sleeps, []time.Duration{DefaultBackupPoll, DefaultBackupPoll}) {
		t.Fatalf("slept %v, want two polls of %v", clock.sleeps, DefaultBackupPoll)
	}
	requireNoSecretRead(t, f)
}

func TestWaitFailedIsFlaggedNotFatal(t *testing.T) {
	f := newBackupFixture(t, nightlyStart)
	f.put(groupCNPG, "backups", backupObject("memql-db-nightly-20261126030000", "memql-db-nightly",
		nightlyStart.Add(time.Second), "failed", map[string]any{"error": "upload failed"}))
	clock := &fakeClock{now: waitStart}
	p, err := WaitForBackup(context.Background(), f.api(), waitOptions(clock))
	if err != nil {
		t.Fatalf("WaitForBackup: %v", err)
	}
	if !slices.Equal(p.Flags, []string{FlagBackupFailed}) || p.Phase != "failed" || p.Backup != "memql-db-nightly-20261126030000" {
		t.Fatalf("pairing = %+v", p)
	}
	if len(clock.sleeps) != 0 {
		t.Fatalf("slept %v after a terminal phase", clock.sleeps)
	}
	requireNoSecretRead(t, f)
}

func TestWaitStillRunningAtDeadline(t *testing.T) {
	t.Run("the defaults: every 30 s for 2 h", func(t *testing.T) {
		f := newBackupFixture(t, nightlyStart)
		f.put(groupCNPG, "backups", backupObject("memql-db-nightly-20261126030000", "memql-db-nightly",
			nightlyStart.Add(time.Second), "running", nil))
		clock := &fakeClock{now: waitStart}
		p, err := WaitForBackup(context.Background(), f.api(), waitOptions(clock))
		if err != nil {
			t.Fatalf("WaitForBackup: %v", err)
		}
		if !slices.Equal(p.Flags, []string{FlagBackupStillRunning}) || p.Phase != "running" || p.Backup == "" {
			t.Fatalf("pairing = %+v", p)
		}
		if got := clock.now.Sub(waitStart); got != 2*time.Hour {
			t.Fatalf("waited %v, want 2h", got)
		}
		if len(clock.sleeps) != 240 {
			t.Fatalf("slept %d times, want 240", len(clock.sleeps))
		}
		for _, d := range clock.sleeps {
			if d != 30*time.Second {
				t.Fatalf("slept %v, want 30s", d)
			}
		}
		// One look at the start, one after each sleep: the last at the deadline.
		if n := f.requestsFor("/apis/postgresql.cnpg.io/v1/namespaces/memql/backups"); n != 241 {
			t.Fatalf("looked %d times, want 241", n)
		}
		requireNoSecretRead(t, f)
	})
	t.Run("the last sleep ends at the deadline", func(t *testing.T) {
		f := newBackupFixture(t, nightlyStart)
		f.put(groupCNPG, "backups", backupObject("memql-db-nightly-20261126030000", "memql-db-nightly",
			nightlyStart.Add(time.Second), "running", nil))
		clock := &fakeClock{now: waitStart}
		opts := waitOptions(clock)
		opts.Poll, opts.Deadline = 30*time.Second, 75*time.Second
		if _, err := WaitForBackup(context.Background(), f.api(), opts); err != nil {
			t.Fatalf("WaitForBackup: %v", err)
		}
		if want := []time.Duration{30 * time.Second, 30 * time.Second, 15 * time.Second}; !slices.Equal(clock.sleeps, want) {
			t.Fatalf("slept %v, want %v", clock.sleeps, want)
		}
	})
}

func TestWaitStaleSchedule(t *testing.T) {
	cases := map[string]func(f *fakeAPI){
		"last run 27 h ago": func(f *fakeAPI) {
			f.put(groupCNPG, "scheduledbackups", schedule("memql-db-nightly", "memql-db", waitStart.Add(-27*time.Hour)))
		},
		"never ran": func(f *fakeAPI) {
			f.put(groupCNPG, "scheduledbackups", schedule("memql-db-nightly", "memql-db", time.Time{}))
		},
		"no schedule for this Cluster": func(f *fakeAPI) {
			f.put(groupCNPG, "scheduledbackups", schedule("memql-db-nightly", "another-db", nightlyStart))
		},
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			f := newBackupFixture(t, nightlyStart)
			mutate(f)
			// A Backup that would pair if the schedule were looked past.
			f.put(groupCNPG, "backups", backupObject("memql-db-nightly-20261126030000", "memql-db-nightly",
				nightlyStart.Add(time.Second), "completed", nil))
			clock := &fakeClock{now: waitStart}
			p, err := WaitForBackup(context.Background(), f.api(), waitOptions(clock))
			if err != nil {
				t.Fatalf("WaitForBackup: %v", err)
			}
			if !slices.Equal(p.Flags, []string{FlagBackupScheduleStale}) || p.Backup != "" || p.Phase != "" {
				t.Fatalf("pairing = %+v, want no Backup and the stale flag", p)
			}
			// Where the bundle is written still comes from the Cluster.
			if p.ObjectStore != "db-backups" || p.ServerName != "memql-db-gen2" || p.ClusterUID == "" || p.RecoveryWindow == nil {
				t.Fatalf("pairing lost the Cluster's archive: %+v", p)
			}
			if len(clock.sleeps) != 0 {
				t.Fatalf("waited %v on a stale schedule", clock.sleeps)
			}
			requireNoSecretRead(t, f)
		})
	}
}

func TestWaitFindsBackupByLabelWithoutOwner(t *testing.T) {
	f := newBackupFixture(t, nightlyStart)
	const want = "memql-db-nightly-20261126030000"
	f.put(groupCNPG, "backups", backupObject(want, "memql-db-nightly", nightlyStart.Add(time.Second), "completed", nil))
	f.put(groupCNPG, "backups", backupObject("memql-db-nightly-20261125030000", "memql-db-nightly",
		nightlyStart.Add(-24*time.Hour+time.Second), "completed", nil))
	f.put(groupCNPG, "backups", backupObject("other-20261126030000", "other", nightlyStart.Add(time.Second), "completed", nil))
	p, err := WaitForBackup(context.Background(), f.api(), waitOptions(&fakeClock{now: waitStart}))
	if err != nil {
		t.Fatalf("WaitForBackup: %v", err)
	}
	if p.Backup != want || len(p.Flags) != 0 {
		t.Fatalf("pairing = %+v, want %s and no flags", p, want)
	}
	asked := false
	for _, r := range f.requested() {
		if strings.Contains(r, "/backups?") && strings.Contains(r, "labelSelector=cnpg.io%2Fscheduled-backup%3Dmemql-db-nightly") {
			asked = true
		}
	}
	if !asked {
		t.Fatalf("the Backups were not asked for by the schedule's label: %v", f.requested())
	}

	// The label decides even when the server returns more than it was asked
	// for: an owned Backup without the label, and another schedule's, are not
	// the night's.
	owned := backupObject("owned-not-labelled", "", nightlyStart.Add(time.Second), "completed", nil)
	owned["metadata"].(map[string]any)["ownerReferences"] = []any{map[string]any{"kind": "ScheduledBackup", "name": "memql-db-nightly"}}
	items := []map[string]any{owned, backupObject("other-1", "other", nightlyStart.Add(time.Second), "completed", nil)}
	if b := backupFor(items, "memql-db-nightly", nightlyStart); b != nil {
		t.Fatalf("picked %v, which the label does not name", b["metadata"])
	}
}

func TestWaitAcceptsABackupStampedJustBeforeItsScheduleTime(t *testing.T) {
	// lastScheduleTime is the cron time CNPG computed; creationTimestamp is the
	// API server's clock truncated to the second. A second of skew between the
	// two must not lose the night's Backup.
	f := newBackupFixture(t, nightlyStart)
	f.put(groupCNPG, "backups", backupObject("memql-db-nightly-20261126030000", "memql-db-nightly",
		nightlyStart.Add(-time.Second), "completed", nil))
	p, err := WaitForBackup(context.Background(), f.api(), waitOptions(&fakeClock{now: waitStart}))
	if err != nil {
		t.Fatalf("WaitForBackup: %v", err)
	}
	if p.Backup != "memql-db-nightly-20261126030000" {
		t.Fatalf("pairing = %+v", p)
	}
}

func TestWaitPicksTheNewestSchedule(t *testing.T) {
	f := newBackupFixture(t, nightlyStart)
	f.put(groupCNPG, "scheduledbackups", schedule("memql-db-weekly", "memql-db", nightlyStart.Add(-72*time.Hour)))
	f.put(groupCNPG, "scheduledbackups", schedule("another-db-nightly", "another-db", nightlyStart.Add(time.Minute)))
	f.put(groupCNPG, "backups", backupObject("memql-db-nightly-20261126030000", "memql-db-nightly", nightlyStart.Add(time.Second), "completed", nil))
	f.put(groupCNPG, "backups", backupObject("memql-db-weekly-20261123030000", "memql-db-weekly", nightlyStart.Add(-72*time.Hour+time.Second), "completed", nil))
	f.put(groupCNPG, "backups", backupObject("another-db-nightly-20261126030100", "another-db-nightly", nightlyStart.Add(time.Minute+time.Second), "completed", nil))
	p, err := WaitForBackup(context.Background(), f.api(), waitOptions(&fakeClock{now: waitStart}))
	if err != nil {
		t.Fatalf("WaitForBackup: %v", err)
	}
	if p.Backup != "memql-db-nightly-20261126030000" {
		t.Fatalf("paired with %q", p.Backup)
	}
}

func TestWaitBackupNeverAppearsIsFlagged(t *testing.T) {
	f := newBackupFixture(t, nightlyStart)
	clock := &fakeClock{now: waitStart}
	opts := waitOptions(clock)
	opts.Deadline = time.Minute
	p, err := WaitForBackup(context.Background(), f.api(), opts)
	if err != nil {
		t.Fatalf("WaitForBackup: %v", err)
	}
	if !slices.Equal(p.Flags, []string{FlagBackupNotFound}) || p.Backup != "" {
		t.Fatalf("pairing = %+v", p)
	}
	if clock.now.Sub(waitStart) != time.Minute {
		t.Fatalf("gave up after %v, want the deadline", clock.now.Sub(waitStart))
	}
}

func TestPairingReadsServerNameFromArchiverPlugin(t *testing.T) {
	t.Run("the archiver's parameters", func(t *testing.T) {
		f := newBackupFixture(t, nightlyStart)
		f.put(groupCNPG, "clusters", dbCluster(
			map[string]any{"name": "decoy.example.test", "isWALArchiver": false,
				"parameters": map[string]any{"barmanObjectName": "decoy-store", "serverName": "decoy"}},
			archiverPlugin("db-backups", "memql-db-gen2"),
		))
		f.put(groupCNPG, "backups", backupObject("memql-db-nightly-20261126030000", "memql-db-nightly", nightlyStart.Add(time.Second), "completed", nil))
		p, err := WaitForBackup(context.Background(), f.api(), waitOptions(&fakeClock{now: waitStart}))
		if err != nil {
			t.Fatalf("WaitForBackup: %v", err)
		}
		if p.ServerName != "memql-db-gen2" || p.ObjectStore != "db-backups" || p.ClusterUID != "11111111-2222-3333-4444-555555555555" {
			t.Fatalf("pairing = %+v", p)
		}
		if !reflect.DeepEqual(p.RecoveryWindow, genTwoWindow) {
			t.Fatalf("recovery window = %v, want the archiver's server name's", p.RecoveryWindow)
		}
	})
	t.Run("no serverName means the Cluster's name", func(t *testing.T) {
		f := newBackupFixture(t, nightlyStart)
		f.put(groupCNPG, "clusters", dbCluster(archiverPlugin("db-backups", "")))
		f.put(groupCNPG, "backups", backupObject("memql-db-nightly-20261126030000", "memql-db-nightly", nightlyStart.Add(time.Second), "completed", nil))
		p, err := WaitForBackup(context.Background(), f.api(), waitOptions(&fakeClock{now: waitStart}))
		if err != nil {
			t.Fatalf("WaitForBackup: %v", err)
		}
		if p.ServerName != "memql-db" || p.RecoveryWindow["firstRecoverabilityPoint"] != "2026-09-01T00:00:00Z" {
			t.Fatalf("pairing = %+v", p)
		}
	})
}

func TestWaitPrerequisites(t *testing.T) {
	cases := []struct {
		name    string
		mutate  func(f *fakeAPI)
		mention string
	}{
		{"no CNPG", func(f *fakeAPI) { f.dropGroup(groupCNPG) }, groupCNPG},
		{"no Barman plugin API", func(f *fakeAPI) { f.dropGroup(groupBarman) }, groupBarman},
		{"no Cluster", func(f *fakeAPI) {
			f.answer("/apis/postgresql.cnpg.io/v1/namespaces/memql/clusters/memql-db", http.StatusNotFound, `{"kind":"Status","code":404}`)
		}, "memql/memql-db"},
		{"Cluster forbidden", func(f *fakeAPI) {
			f.answer("/apis/postgresql.cnpg.io/v1/namespaces/memql/clusters/memql-db", http.StatusForbidden, `{"kind":"Status","code":403}`)
		}, "403"},
		{"no archiver", func(f *fakeAPI) { f.put(groupCNPG, "clusters", dbCluster()) }, "isWALArchiver"},
		{"archiver names no ObjectStore", func(f *fakeAPI) {
			f.put(groupCNPG, "clusters", dbCluster(map[string]any{"name": "x", "isWALArchiver": true, "parameters": map[string]any{}}))
		}, "barmanObjectName"},
		{"schedules forbidden", func(f *fakeAPI) {
			f.answer("/apis/postgresql.cnpg.io/v1/namespaces/memql/scheduledbackups", http.StatusForbidden, `{"kind":"Status","code":403}`)
		}, "ScheduledBackup"},
		{"Backups forbidden", func(f *fakeAPI) {
			f.answer("/apis/postgresql.cnpg.io/v1/namespaces/memql/backups", http.StatusForbidden, `{"kind":"Status","code":403}`)
		}, "Backup"},
		{"Backups not served", func(f *fakeAPI) {
			f.answer("/apis/postgresql.cnpg.io/v1/namespaces/memql/backups", http.StatusNotFound, `{"kind":"Status","code":404}`)
		}, "Backups cannot be listed"},
		{"CNPG discovery forbidden", func(f *fakeAPI) {
			f.answer("/apis/postgresql.cnpg.io", http.StatusForbidden, `{"kind":"Status","code":403}`)
		}, groupCNPG + " cannot be read (403"},
		{"Barman discovery forbidden", func(f *fakeAPI) {
			f.answer("/apis/barmancloud.cnpg.io", http.StatusForbidden, `{"kind":"Status","code":403}`)
		}, groupBarman + " cannot be read (403"},
		{"no ObjectStore", func(f *fakeAPI) {
			f.answer("/apis/barmancloud.cnpg.io/v1/namespaces/memql/objectstores/db-backups", http.StatusNotFound, `{"kind":"Status","code":404}`)
		}, "memql/db-backups"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newBackupFixture(t, nightlyStart)
			f.put(groupCNPG, "backups", backupObject("memql-db-nightly-20261126030000", "memql-db-nightly", nightlyStart.Add(time.Second), "completed", nil))
			tc.mutate(f)
			_, err := WaitForBackup(context.Background(), f.api(), waitOptions(&fakeClock{now: waitStart}))
			var pe *PrerequisiteError
			if !errors.As(err, &pe) || !strings.Contains(pe.What, tc.mention) {
				t.Fatalf("error = %v, want a *PrerequisiteError naming %q", err, tc.mention)
			}
		})
	}
}

const backupsPath = "/apis/postgresql.cnpg.io/v1/namespaces/memql/backups"

func TestWaitKeepsPollingThroughTransientErrors(t *testing.T) {
	// A 503, a 429 or a 500 on one poll says nothing about the backup, and the
	// bundle does not depend on the backup: the wait goes on.
	f := newBackupFixture(t, nightlyStart)
	f.put(groupCNPG, "backups", backupObject("memql-db-nightly-20261126030000", "memql-db-nightly",
		nightlyStart.Add(time.Second), "completed", nil))
	polls := 0
	f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path != backupsPath {
			return false
		}
		polls++
		switch polls {
		case 1:
			writeStatus(w, http.StatusServiceUnavailable, "ServiceUnavailable")
		case 2:
			writeStatus(w, http.StatusTooManyRequests, "TooManyRequests")
		case 3:
			writeRaw(w, http.StatusInternalServerError, `{"kind":"Status","message":"etcdserver: request timed out"}`)
		default:
			return false
		}
		return true
	}
	var logs bytes.Buffer
	clock := &fakeClock{now: waitStart}
	opts := waitOptions(clock)
	opts.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	p, err := WaitForBackup(context.Background(), f.api(), opts)
	if err != nil {
		t.Fatalf("WaitForBackup: %v", err)
	}
	if p.Backup != "memql-db-nightly-20261126030000" || p.Phase != "completed" || len(p.Flags) != 0 {
		t.Fatalf("pairing = %+v", p)
	}
	if len(clock.sleeps) != 3 {
		t.Fatalf("slept %d times, want one after each failed poll", len(clock.sleeps))
	}
	if n := strings.Count(logs.String(), "could not be read"); n != 3 {
		t.Fatalf("%d failed polls logged, want 3", n)
	}
	if strings.Contains(logs.String(), "etcdserver") {
		t.Fatal("a failed poll's answer body reached the log")
	}
}

func TestWaitUnreadableToTheDeadline(t *testing.T) {
	failEveryPoll := func(fail func(w http.ResponseWriter)) func(w http.ResponseWriter, r *http.Request) bool {
		return func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != backupsPath {
				return false
			}
			fail(w)
			return true
		}
	}
	for name, fail := range map[string]func(w http.ResponseWriter){
		"every poll answers 500": func(w http.ResponseWriter) { writeStatus(w, http.StatusInternalServerError, "InternalError") },
		"every poll hangs up":    hangUp,
	} {
		t.Run(name, func(t *testing.T) {
			f := newBackupFixture(t, nightlyStart)
			f.put(groupCNPG, "backups", backupObject("memql-db-nightly-20261126030000", "memql-db-nightly",
				nightlyStart.Add(time.Second), "completed", nil))
			f.intercept = failEveryPoll(fail)
			clock := &fakeClock{now: waitStart}
			opts := waitOptions(clock)
			opts.Deadline = 2 * time.Minute
			p, err := WaitForBackup(context.Background(), f.api(), opts)
			if err != nil {
				t.Fatalf("WaitForBackup lost the night to unreadable polls: %v", err)
			}
			if !slices.Equal(p.Flags, []string{FlagBackupUnreadable}) || p.Backup != "" {
				t.Fatalf("pairing = %+v, want no Backup and the unreadable flag", p)
			}
			if clock.now.Sub(waitStart) != 2*time.Minute {
				t.Fatalf("gave up after %v, want the deadline", clock.now.Sub(waitStart))
			}
			if p.ObjectStore != "db-backups" || p.ServerName != "memql-db-gen2" {
				t.Fatalf("pairing lost where the bundle is written: %+v", p)
			}
		})
	}
	t.Run("seen running, then unreadable", func(t *testing.T) {
		// What the last read saw decides: the Backup was running.
		f := newBackupFixture(t, nightlyStart)
		f.put(groupCNPG, "backups", backupObject("memql-db-nightly-20261126030000", "memql-db-nightly",
			nightlyStart.Add(time.Second), "running", nil))
		polls := 0
		f.intercept = func(w http.ResponseWriter, r *http.Request) bool {
			if r.URL.Path != backupsPath {
				return false
			}
			if polls++; polls == 1 {
				return false
			}
			writeStatus(w, http.StatusServiceUnavailable, "ServiceUnavailable")
			return true
		}
		clock := &fakeClock{now: waitStart}
		opts := waitOptions(clock)
		opts.Deadline = 2 * time.Minute
		p, err := WaitForBackup(context.Background(), f.api(), opts)
		if err != nil {
			t.Fatalf("WaitForBackup: %v", err)
		}
		if !slices.Equal(p.Flags, []string{FlagBackupStillRunning}) || p.Phase != "running" || p.Backup == "" {
			t.Fatalf("pairing = %+v", p)
		}
	})
}

func TestWaitStopsWhenTheContextEnds(t *testing.T) {
	f := newBackupFixture(t, nightlyStart)
	f.put(groupCNPG, "backups", backupObject("memql-db-nightly-20261126030000", "memql-db-nightly", nightlyStart.Add(time.Second), "running", nil))
	clock := &fakeClock{now: waitStart, err: context.Canceled}
	if _, err := WaitForBackup(context.Background(), f.api(), waitOptions(clock)); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
}

func TestWaitDefaultSleepHonoursTheContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	start := time.Now()
	if err := sleepContext(ctx, time.Hour); !errors.Is(err, context.Canceled) {
		t.Fatalf("error = %v, want context.Canceled", err)
	}
	if time.Since(start) > 5*time.Second {
		t.Fatal("the default sleep did not return when its context ended")
	}
}
