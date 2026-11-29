package recoverybundle

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Which database backup a bundle belongs with (design record section 4,
// "Waiting for the backup, before reading any Secret"). The job starts after
// the night's ScheduledBackup has fired and waits here for that run's Backup,
// reading only the Cluster, its ScheduledBackups, their Backups and the
// ObjectStore: never a Secret. The bundle is written whatever the wait finds,
// because its contents do not depend on the backup; the Flags say what it
// found.

const (
	// FlagBackupFailed: the night's Backup ended in phase failed.
	FlagBackupFailed = "backup-failed"
	// FlagBackupStillRunning: the night's Backup had not finished at the
	// deadline. The pairing names it and the phase it was in.
	FlagBackupStillRunning = "backup-still-running"
	// FlagBackupNotFound: the schedule ran recently, but no Backup labelled
	// for that run appeared before the deadline (deleted, or made by an
	// operator that does not label its Backups). The pairing names none. The
	// design record's table has no row for this; it is not backup-schedule-
	// stale, because the schedule is not.
	FlagBackupNotFound = "backup-not-found"
	// FlagBackupUnreadable: every poll of the Backups failed, with anything
	// but a 403 or a 404 (a 429, a 5xx, a per-call timeout, a dropped
	// connection, an answer that does not decode as a list), until the
	// deadline, so the wait never saw the night's Backup. The pairing names none. Distinct from backup-still-running,
	// which says a read saw the Backup unfinished: this says nothing was
	// read. The night still seals, because the bundle does not depend on the
	// backup.
	FlagBackupUnreadable = "backup-unreadable"
	// FlagBackupScheduleStale: no ScheduledBackup for the Cluster ran in the
	// last BackupScheduleStaleAfter. The pairing names no Backup.
	FlagBackupScheduleStale = "backup-schedule-stale"

	DefaultBackupPoll     = 30 * time.Second
	DefaultBackupDeadline = 2 * time.Hour
	// BackupScheduleStaleAfter: a nightly schedule whose last run is older
	// than a day and two hours has missed a night.
	BackupScheduleStaleAfter = 26 * time.Hour

	// scheduledBackupLabel is how CNPG ties a Backup to the ScheduledBackup
	// that made it. Its default backupOwnerReference (none) leaves the Backup
	// no owner, so the label is the only link.
	scheduledBackupLabel = "cnpg.io/scheduled-backup"
	// backupCreationSkew: lastScheduleTime is the cron time the operator
	// computed, creationTimestamp the API server's clock truncated to the
	// second, so a Backup created at the scheduled second can read a second
	// early. A minute is far below any nightly interval, so it cannot reach
	// the previous run's Backup.
	backupCreationSkew = time.Minute
)

// WaitOptions says which Cluster's backup to wait for and how. Zero Poll and
// Deadline are DefaultBackupPoll and DefaultBackupDeadline; nil Now and Sleep
// are the wall clock and a sleep that ends with ctx. Logger, nil meaning
// slog.Default(), receives object names and phases, never a value.
type WaitOptions struct {
	Namespace, Cluster string
	Poll, Deadline     time.Duration
	Now                func() time.Time
	Sleep              func(context.Context, time.Duration) error
	Logger             *slog.Logger
}

// WaitForBackup finds the newest run of the Cluster's ScheduledBackup and
// waits, polling, until that run's Backup completes or fails, for at most
// Deadline. Errors are a Cluster, schedule list or ObjectStore that is missing
// or may not be read (*PrerequisiteError), or ctx ending; the night's backup
// failing, running long, being missing or never being readable are Flags, not
// errors.
//
// The pairing always carries the Cluster's UID, its archive server name and
// its ObjectStore (the bundle is written beside that store's backups) and the
// ObjectStore's recovery window for that server name, read after the wait.
func WaitForBackup(ctx context.Context, api API, opts WaitOptions) (Pairing, error) {
	o := opts
	if o.Poll <= 0 {
		o.Poll = DefaultBackupPoll
	}
	if o.Deadline <= 0 {
		o.Deadline = DefaultBackupDeadline
	}
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Sleep == nil {
		o.Sleep = sleepContext
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	if !validNamespace(o.Namespace) || !validName(o.Cluster) {
		return Pairing{}, errors.New("the namespace or the Cluster to wait for is not a valid name")
	}
	cnpg, err := requireGroup(ctx, api, groupCNPG, "the CNPG operator, which runs the database Cluster")
	if err != nil {
		return Pairing{}, err
	}
	barman, err := requireGroup(ctx, api, groupBarman, "the Barman Cloud plugin, whose ObjectStore holds the backups")
	if err != nil {
		return Pairing{}, err
	}
	where := o.Namespace + "/" + o.Cluster
	cluster, err := getObject(ctx, api, collectionPath(groupCNPG, cnpg, "clusters", o.Namespace)+"/"+o.Cluster)
	if err != nil {
		return Pairing{}, prerequisite(err,
			"the database Cluster "+where+" does not exist",
			"the database Cluster "+where+" cannot be read (403 Forbidden)")
	}
	p, err := pairingFromCluster(cluster, where, o.Cluster)
	if err != nil {
		return Pairing{}, err
	}

	schedules, err := listAll(ctx, api, collectionPath(groupCNPG, cnpg, "scheduledbackups", o.Namespace))
	if err != nil {
		return Pairing{}, prerequisite(err,
			"ScheduledBackups cannot be listed in namespace "+o.Namespace+": the API answers 404 Not Found",
			"ScheduledBackups cannot be listed in namespace "+o.Namespace+" (403 Forbidden)")
	}
	sched, last := latestSchedule(schedules, o.Cluster)
	start := o.Now()
	if sched == "" || last.IsZero() || start.Sub(last) > BackupScheduleStaleAfter {
		o.Logger.Warn("recovery bundle: no backup of the Cluster ran recently; the bundle pairs with none",
			"cluster", where, "scheduledBackup", sched, "lastScheduleTime", last)
		p.Flags = append(p.Flags, FlagBackupScheduleStale)
	} else if err := waitForRun(ctx, api, o, cnpg, sched, last, start, &p); err != nil {
		return Pairing{}, err
	}

	store, err := getObject(ctx, api, collectionPath(groupBarman, barman, "objectstores", o.Namespace)+"/"+url.PathEscape(p.ObjectStore))
	if err != nil {
		return Pairing{}, prerequisite(err,
			"the ObjectStore "+o.Namespace+"/"+p.ObjectStore+" that Cluster "+where+" archives to does not exist",
			"the ObjectStore "+o.Namespace+"/"+p.ObjectStore+" cannot be read (403 Forbidden)")
	}
	if w := mapOf(field(store, "status", "serverRecoveryWindow", p.ServerName)); w != nil {
		p.RecoveryWindow = deepCopyMap(w)
	}
	return p, nil
}

// requireGroup is preferredVersion for a group the wait cannot do without.
func requireGroup(ctx context.Context, api API, group, what string) (string, error) {
	v, installed, err := preferredVersion(ctx, api, group)
	if err != nil {
		return "", prerequisite(err, "", "API group "+group+" cannot be read (403 Forbidden)")
	}
	if !installed {
		return "", &PrerequisiteError{What: "API group " + group + " is not installed: " + what}
	}
	return v, nil
}

// pairingFromCluster reads the Cluster's archive from its WAL archiver plugin:
// the ObjectStore it writes to (parameters.barmanObjectName) and the server
// name it writes under (parameters.serverName, which the plugin defaults to
// the Cluster's name). Without that plugin there is no ObjectStore to write
// the bundle beside, which is a prerequisite.
func pairingFromCluster(cluster map[string]any, where, name string) (Pairing, error) {
	p := Pairing{ClusterUID: str(field(cluster, "metadata", "uid"))}
	for _, pl := range listOf(field(cluster, "spec", "plugins")) {
		plugin := mapOf(pl)
		if archiver, _ := plugin["isWALArchiver"].(bool); !archiver {
			continue
		}
		params := mapOf(plugin["parameters"])
		p.ObjectStore = str(params["barmanObjectName"])
		if p.ServerName = str(params["serverName"]); p.ServerName == "" {
			p.ServerName = name
		}
		if p.ObjectStore == "" {
			return Pairing{}, &PrerequisiteError{What: "the WAL archiver plugin of Cluster " + where + " names no barmanObjectName"}
		}
		if !validName(p.ObjectStore) {
			return Pairing{}, &PrerequisiteError{What: "the WAL archiver plugin of Cluster " + where + " names a barmanObjectName that is not an object name"}
		}
		return p, nil
	}
	return Pairing{}, &PrerequisiteError{What: "Cluster " + where +
		" has no WAL archiver plugin (spec.plugins[] with isWALArchiver), so there is no ObjectStore to pair with"}
}

// latestSchedule is the ScheduledBackup for the Cluster that ran last, and
// when; an empty name when none targets it.
func latestSchedule(items []map[string]any, cluster string) (string, time.Time) {
	name, last := "", time.Time{}
	for _, it := range items {
		if str(field(it, "spec", "cluster", "name")) != cluster {
			continue
		}
		n := str(field(it, "metadata", "name"))
		t, _ := timeOf(field(it, "status", "lastScheduleTime"))
		if name == "" || t.After(last) || (t.Equal(last) && n < name) {
			name, last = n, t
		}
	}
	return name, last
}

// backupFor picks, among the Backups labelled for the ScheduledBackup sched,
// the earliest created at or after last (less backupCreationSkew): the one
// that run created. A later run's Backup during a long wait does not replace
// it. Unlabelled Backups are never the night's, owner or not.
func backupFor(items []map[string]any, sched string, last time.Time) map[string]any {
	var best map[string]any
	var bestAt time.Time
	for _, it := range items {
		meta := mapOf(it["metadata"])
		if stringMap(meta["labels"])[scheduledBackupLabel] != sched {
			continue
		}
		at, ok := timeOf(meta["creationTimestamp"])
		if !ok || at.Before(last.Add(-backupCreationSkew)) {
			continue
		}
		if best == nil || at.Before(bestAt) ||
			(at.Equal(bestAt) && cmp.Less(str(meta["name"]), str(field(best, "metadata", "name")))) {
			best, bestAt = it, at
		}
	}
	return best
}

// waitForRun polls the run's Backup until it completes or fails, or the
// deadline passes, recording it in p as it goes. The last look is at the
// deadline itself: the last sleep is cut short to end there.
//
// A poll that fails with a 403 or a 404 ends the wait: the grant is missing or
// CNPG no longer serves Backups, and neither passes. Any other failure (a
// 429, a 5xx, a timeout, a dropped connection) is logged and the next poll
// goes ahead: one bad answer in up to 241 must not lose the night, since the
// bundle does not depend on the backup. At the deadline the last successful
// read decides the flag: a Backup seen unfinished is backup-still-running,
// reads that found none are backup-not-found, and no successful read at all is
// backup-unreadable. Only the context ending stops the wait early.
func waitForRun(ctx context.Context, api API, o WaitOptions, version, sched string, last, start time.Time, p *Pairing) error {
	deadline := start.Add(o.Deadline)
	path := collectionPath(groupCNPG, version, "backups", o.Namespace) +
		"?labelSelector=" + url.QueryEscape(scheduledBackupLabel+"="+sched)
	o.Logger.Info("recovery bundle: waiting for the night's backup",
		"scheduledBackup", sched, "scheduledFor", last, "deadline", deadline)
	seen, read := "", false
	for {
		items, err := listAll(ctx, api, path)
		switch code := statusCode(err); {
		case code == http.StatusNotFound || code == http.StatusForbidden:
			return prerequisite(err,
				"Backups cannot be listed in namespace "+o.Namespace+": the API answers 404 Not Found",
				"Backups cannot be listed in namespace "+o.Namespace+" (403 Forbidden)")
		case err != nil && ctx.Err() != nil:
			return ctx.Err()
		case err != nil:
			// listAll's errors carry no answer body and no continue token.
			o.Logger.Warn("recovery bundle: the night's Backups could not be read; polling on", "error", err.Error())
		default:
			read = true
			b := backupFor(items, sched, last)
			if b == nil {
				break
			}
			recordBackup(p, b)
			if state := p.Backup + " " + p.Phase; state != seen {
				seen = state
				o.Logger.Info("recovery bundle: the night's backup", "backup", p.Backup, "phase", p.Phase)
			}
			switch strings.ToLower(p.Phase) {
			case "completed":
				return nil
			case "failed":
				p.Flags = append(p.Flags, FlagBackupFailed)
				o.Logger.Warn("recovery bundle: the night's backup failed; the bundle is written and flagged", "backup", p.Backup)
				return nil
			}
		}
		remaining := deadline.Sub(o.Now())
		if remaining <= 0 {
			flag := FlagBackupStillRunning
			switch {
			case p.Backup != "":
			case !read:
				flag = FlagBackupUnreadable
			default:
				flag = FlagBackupNotFound
			}
			p.Flags = append(p.Flags, flag)
			o.Logger.Warn("recovery bundle: stopped waiting for the night's backup", "flag", flag, "backup", p.Backup, "phase", p.Phase)
			return nil
		}
		if err := o.Sleep(ctx, min(o.Poll, remaining)); err != nil {
			return err
		}
	}
}

func recordBackup(p *Pairing, b map[string]any) {
	p.Backup = str(field(b, "metadata", "name"))
	p.BackupID = str(field(b, "status", "backupId"))
	p.Phase = str(field(b, "status", "phase"))
	p.StartedAt, p.StoppedAt = nil, nil
	if t, ok := timeOf(field(b, "status", "startedAt")); ok {
		p.StartedAt = &t
	}
	if t, ok := timeOf(field(b, "status", "stoppedAt")); ok {
		p.StoppedAt = &t
	}
}

// sleepContext sleeps for d or until ctx ends, whichever is first.
func sleepContext(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
