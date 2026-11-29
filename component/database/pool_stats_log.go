package database

import (
	"log/slog"
	"sync"
	"time"
)

// pool_stats_log.go -- the level of the per-tick pool-stats lines.
//
// A SUMMARY AND THE NEWS, NOT A LINE PER TICK (2026-11-29). logPoolStats runs
// on every monitor tick so a deploy can watch connections drain (memql#1875),
// and both of its lines were INFO: 1,280 "db pool stats" and 1,280 "db gate
// pool stats" in the 40 minutes after a rollout, each a row in the log store.
// What an operator acts on is WAITING: a pool whose waitCount grew since its
// last INFO line had callers queue for a connection. So a line is INFO when
// waitCount grew since the last INFO line for that pool, and at least every
// poolStatsSummaryEvery as a periodic summary; otherwise it is DEBUG, still
// there for a node run at debug level. The counts on an INFO line are the
// pool's own cumulative ones, so a summary still says how many waits there
// have been in all. Test: TestPoolStatsLevel.

// poolStatsSummaryEvery is how often a pool with no new waits still gets an
// INFO line.
const poolStatsSummaryEvery = 10 * time.Minute

type poolStatsLog struct {
	main, gate poolStatsLevel
}

// poolStatsLevel is one pool's memory: its waitCount and the time on its
// last INFO line.
type poolStatsLevel struct {
	mu        sync.Mutex
	logged    bool
	waitCount int64
	at        time.Time
}

// level decides the next line's level for a pool now reporting waitCount.
func (p *poolStatsLevel) level(waitCount int64, now time.Time) slog.Level {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.logged && waitCount <= p.waitCount && now.Sub(p.at) < poolStatsSummaryEvery {
		return slog.LevelDebug
	}
	p.logged, p.waitCount, p.at = true, waitCount, now
	return slog.LevelInfo
}
