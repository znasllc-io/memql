package selfcheck

import (
	"context"
	"database/sql"
	"errors"
	"time"

	"github.com/znasllc-io/memql/core/common"
	"github.com/znasllc-io/memql/core/component"
)

// schedule.go -- when the check runs.
//
// ONCE AFTER START, THEN DAILY. A new engine version starts every process, so
// the reading a process takes after it starts is the reading after an install;
// the installation's monitor compares it with the last reading the previous
// version took (memql-znas database-health). It waits AfterStart (10 minutes)
// first, so the rest of a rollout has finished and the reading is of the
// installation at rest, and then for this node's migrations to settle, so it
// is of the installed schema. A start that is not an install (a node drain, a
// restart) takes the same reading, which compares with nothing because the
// version did not change. Then it runs daily at DailyAt (05:10 UTC), after the
// nightly maintenance on the cron leader (03:20 log retention, 03:25 memory
// index retention, 03:40 work-journal retention, 04:20 chunk compaction), at
// the same minute every day so two days compare like with like.
//
// WHERE. The engine wires it on the identity node only (app/build_identity.go):
// identity is the node that migrates, so its start is the install; it runs on
// every installation; and the installation's monitor already reads identity's
// /metrics. Each identity replica measures on its own session and exports its
// own reading; nothing crosses a node, and the monitor takes the newest.
//
// COST. One session per replica, opened per run and closed after it: about a
// minute (the connection count's window) of one idle-most connection, a dozen
// catalog reads, eight plans of one statement. db-connection-budget.md counts
// it.

// ComponentName names the scheduler in logs and the dependency list.
const ComponentName = common.ComponentName("databaseSelfCheck")

// SchedulerConfig is what the scheduler runs the check with.
type SchedulerConfig struct {
	// Open opens the check's own session; the func it returns closes it.
	Open func(context.Context) (*sql.Conn, func(), error)
	// Settled reports whether this node's database is up and its migrations
	// have finished. A node that does not migrate is settled once it is up.
	Settled func() bool
	// Report receives every reading: the engine logs it and exports it.
	Report  func(Reading)
	Options Options
	// AfterStart is how long after the process starts the first reading waits.
	AfterStart time.Duration
	// SettleWait bounds the wait for Settled after AfterStart. Past it the
	// check runs anyway and names the unsettled migrations in Problems: a
	// reading of a half-migrated schema says more than none.
	SettleWait time.Duration
	// DailyAt is the daily reading's offset from midnight UTC.
	DailyAt time.Duration
	// RunBudget bounds one whole check, opening its session included.
	RunBudget time.Duration
}

// DefaultSchedulerConfig is the engine's schedule, without the functions the
// app supplies.
func DefaultSchedulerConfig() SchedulerConfig {
	return SchedulerConfig{
		Options:    DefaultOptions(),
		AfterStart: 10 * time.Minute,
		SettleWait: 30 * time.Minute,
		DailyAt:    5*time.Hour + 10*time.Minute,
		RunBudget:  5 * time.Minute,
	}
}

// settlePoll is how often the scheduler asks whether migrations settled. A
// variable so the scheduler's own test need not wait fifteen seconds a poll.
var settlePoll = 15 * time.Second

// Scheduler runs the check on its schedule for as long as the process runs.
type Scheduler struct {
	*component.Component
	cfg SchedulerConfig
}

// NewScheduler builds the scheduler. Open, Settled and Report are required.
func NewScheduler(cfg SchedulerConfig) (*Scheduler, error) {
	if cfg.Open == nil || cfg.Settled == nil || cfg.Report == nil {
		return nil, errors.New("database self-check: Open, Settled and Report are required")
	}
	comp, err := component.New(ComponentName)
	if err != nil {
		return nil, err
	}
	s := &Scheduler{Component: comp, cfg: cfg}
	if err := s.ConfigureLifecycle(component.WithRunHook(s.run)); err != nil {
		return nil, err
	}
	return s, nil
}

func (s *Scheduler) run(ctx context.Context, markStarted func()) error {
	markStarted()
	s.Logger.Info("database self-check scheduled: read-only, once after start and then daily",
		"afterStart", s.cfg.AfterStart.String(), "dailyAtUTC", time.Time{}.Add(s.cfg.DailyAt).Format("15:04"))
	if !sleep(ctx, s.cfg.AfterStart) {
		return nil
	}
	settled := s.waitSettled(ctx)
	if ctx.Err() != nil {
		return nil
	}
	s.RunOnce(ctx, ReasonStart, settled)
	for {
		if !sleep(ctx, time.Until(nextDaily(time.Now(), s.cfg.DailyAt))) {
			return nil
		}
		s.RunOnce(ctx, ReasonDaily, s.cfg.Settled())
	}
}

// waitSettled waits, at most SettleWait, for the node's migrations to settle,
// and says whether they did.
func (s *Scheduler) waitSettled(ctx context.Context) bool {
	deadline := time.Now().Add(s.cfg.SettleWait)
	for !s.cfg.Settled() {
		if !time.Now().Before(deadline) || !sleep(ctx, settlePoll) {
			return false
		}
	}
	return true
}

// RunOnce takes one reading and reports it.
func (s *Scheduler) RunOnce(ctx context.Context, reason string, settled bool) {
	runCtx, cancel := context.WithTimeout(ctx, s.cfg.RunBudget)
	defer cancel()
	opts := s.cfg.Options.withDefaults()
	var r Reading
	conn, closeSession, err := s.cfg.Open(runCtx)
	if err != nil {
		now := opts.Now().UTC()
		r = Reading{Reason: reason, StartedAt: now, CheckedAt: now, Problems: []string{"session: " + oneLine(err)}}
	} else {
		r = Check(runCtx, conn, reason, opts)
		closeSession()
	}
	if !settled {
		r.Problems = append(r.Problems, "migrations: this node's migrations had not finished when the check ran")
	}
	s.cfg.Report(r)
}

// nextDaily is the first instant strictly after now that is at offset from a
// UTC midnight.
func nextDaily(now time.Time, at time.Duration) time.Time {
	utc := now.UTC()
	next := time.Date(utc.Year(), utc.Month(), utc.Day(), 0, 0, 0, 0, time.UTC).Add(at)
	if !next.After(utc) {
		next = next.Add(24 * time.Hour)
	}
	return next
}

// sleep waits d, or until ctx ends; it says whether the wait completed.
func sleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
