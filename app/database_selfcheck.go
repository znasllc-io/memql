package app

import (
	"strings"
	"sync/atomic"

	"github.com/znasllc-io/memql/component/database/selfcheck"
	"github.com/znasllc-io/memql/component/metrics"
	"github.com/znasllc-io/memql/core/buildinfo"
)

// database_selfcheck.go -- the database self-check on this node
// (component/database/selfcheck; design record
// docs/superpowers/specs/2026-11-29-database-self-check-design.md).
//
// Called from the identity build only (build_identity.go), and
// TestOnlyTheIdentityNodeRunsTheDatabaseSelfCheck holds that: identity is the
// node that migrates, so its start after an install is the reading after the
// install; it runs on every installation; and the installation's monitor
// already reads identity's /metrics. More node types would multiply the
// readings and the sessions for nothing.
//
// Each reading is logged -- one INFO line with every value, and a WARN line
// naming each value past its threshold with the threshold's basis -- and
// becomes what /metrics exports (component/metrics, database_selfcheck.go).
// The reading lives in this process's memory only: the check writes no row, so
// a restart exports nothing until its next reading, ten minutes on.
func (a *App) databaseSelfCheck() {
	if a.db == nil {
		return
	}
	var latest atomic.Pointer[metrics.DatabaseSelfCheck]
	metrics.RegisterDatabaseSelfCheckSource(func() (metrics.DatabaseSelfCheck, bool) {
		if r := latest.Load(); r != nil {
			return *r, true
		}
		return metrics.DatabaseSelfCheck{}, false
	})
	cfg := selfcheck.DefaultSchedulerConfig()
	cfg.Open = a.maintenanceSessionOpener()
	cfg.Settled = a.databaseSettled
	cfg.Report = func(r selfcheck.Reading) {
		exported := selfCheckExport(r)
		latest.Store(&exported)
		a.Logger.Info("database self-check", append([]any{"component", "databaseSelfCheck"}, r.LogArgs()...)...)
		if warnings := r.WarningArgs(); len(warnings) > 0 {
			a.Logger.Warn("database self-check: values past their thresholds",
				append([]any{"component", "databaseSelfCheck", "runbook", "docs/public/operate/database-self-check.md"}, warnings...)...)
		}
	}
	scheduler, err := selfcheck.NewScheduler(cfg)
	if err != nil {
		a.fatal("database self-check could not be built", "error", err)
	}
	a.Dependencies = append(a.Dependencies, scheduler)
}

// databaseSettled is whether this node's database is up and its migrations
// have finished.
func (a *App) databaseSettled() bool {
	if a.db == nil || !a.db.IsRunning() {
		return false
	}
	return !a.db.MigrationsPending()
}

// selfCheckExport is a reading as /metrics exports it, stamped with this
// binary's version so the monitor can tell the reading after an install from
// the one before it.
func selfCheckExport(r selfcheck.Reading) metrics.DatabaseSelfCheck {
	out := metrics.DatabaseSelfCheck{
		Version: buildinfo.Version(), Reason: r.Reason, CheckedAt: r.CheckedAt,
		Unused: r.Unused, Statements: r.Statements.State,
	}
	for _, v := range r.Values {
		out.Values = append(out.Values, metrics.DatabaseSelfCheckValue{Check: v.Check, Value: v.Value, Threshold: v.Threshold, Warning: v.Warning})
	}
	for _, problem := range r.Problems {
		measurement, _, _ := strings.Cut(problem, ":")
		out.NotMeasured = append(out.NotMeasured, strings.ReplaceAll(strings.TrimSpace(measurement), " ", "_"))
	}
	return out
}
