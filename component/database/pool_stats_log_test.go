package database

import (
	"log/slog"
	"testing"
	"time"
)

// The pool-stats lines are INFO when callers have waited for a connection
// since the last INFO line, and as a summary every poolStatsSummaryEvery;
// a tick with nothing new is DEBUG (pool_stats_log.go).
func TestPoolStatsLevel(t *testing.T) {
	var p poolStatsLevel
	t0 := time.Date(2026, 11, 29, 1, 0, 0, 0, time.UTC)
	steps := []struct {
		at        time.Duration
		waitCount int64
		want      slog.Level
	}{
		{0, 0, slog.LevelInfo},                  // the first line says where the pool stands
		{30 * time.Second, 0, slog.LevelDebug},  // nothing new
		{60 * time.Second, 0, slog.LevelDebug},  // nothing new
		{90 * time.Second, 3, slog.LevelInfo},   // callers waited: news
		{120 * time.Second, 3, slog.LevelDebug}, // no NEW waits
		{11 * time.Minute, 3, slog.LevelDebug},  // 9m30s after the last INFO: not yet
		{12 * time.Minute, 3, slog.LevelInfo},   // the periodic summary, 10m30s after it
		{12*time.Minute + 30*time.Second, 3, slog.LevelDebug},
	}
	for i, s := range steps {
		if got := p.level(s.waitCount, t0.Add(s.at)); got != s.want {
			t.Errorf("step %d (at %v, waitCount %d): %v, want %v", i, s.at, s.waitCount, got, s.want)
		}
	}
}
