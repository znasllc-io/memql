//go:build identity

package app

import (
	"context"
	"database/sql"

	"github.com/znasllc-io/memql/component/identity"
	memqlengine "github.com/znasllc-io/memql/component/memql"
)

// startSessionAccountRetention arms the engine's daily removal of
// session_account rows whose identity session has ended (account switching,
// Task 1.9). It belongs beside identity's other retention because the end
// conditions and lifetimes are identity's; the table and sweep stay in the
// engine, which owns the session's account.
//
// Every identity replica starts the loop. SessionAccountPruner takes a
// transaction-scoped PostgreSQL lease, so only one sweeps at a time and a
// crashed holder releases automatically. The DIRECT handle is required: the
// lease and all statements of its transaction must remain on one backend.
// account_last_used is not retention data and is never touched.
func (a *App) startSessionAccountRetention(cfg identity.Config) {
	getDB := a.directDBGetter()
	if getDB == nil {
		a.Logger.Warn("identity: no database handle, so session account retention will not run; "+
			"rows of ended sessions will accumulate", "component", identity.ComponentName)
		return
	}
	pruner := &memqlengine.SessionAccountPruner{
		DB: func() *sql.DB {
			bdb := getDB()
			if bdb == nil {
				return nil
			}
			return bdb.DB
		},
		IdleTimeout: cfg.SessionIdleTimeout,
		MaxAge:      cfg.SessionMaxAge,
		Logger:      a.Logger,
	}
	// As with authActivity, the app has no shutdown context to hand the loop
	// here; it exits with the process. Run sweeps immediately, then daily.
	go pruner.Run(context.Background())
	a.Logger.Info("identity: session account retention armed",
		"idle_days", int(cfg.SessionIdleTimeout.Hours()/24),
		"max_days", int(cfg.SessionMaxAge.Hours()/24),
		"component", identity.ComponentName)
}
