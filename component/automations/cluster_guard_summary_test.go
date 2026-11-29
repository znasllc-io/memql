package automations

import (
	"sync"
	"testing"
)

// summaryLog records which level each line of the guard's summary used.
type summaryLog struct {
	mu    sync.Mutex
	lines []string
}

func (l *summaryLog) add(level, msg string) {
	l.mu.Lock()
	l.lines = append(l.lines, level+" "+msg)
	l.mu.Unlock()
}
func (l *summaryLog) Debug(msg string, _ ...any) { l.add("DEBUG", msg) }
func (l *summaryLog) Info(msg string, _ ...any)  { l.add("INFO", msg) }
func (l *summaryLog) Warn(msg string, _ ...any)  { l.add("WARN", msg) }
func (l *summaryLog) take() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := l.lines
	l.lines = nil
	return out
}

// The summary is the guard's at-a-glance double-fire signal. A prevented
// duplicate is the guard WORKING, so it is INFO; only a claim the guard could
// not decide is a WARN, and only when there is a new one. A summary whose
// counts did not move since the last one is no news and is not logged: the
// 2026-11-29 rollout logged 64 WARN summaries with claimErrors=0.
func TestClusterGuardSummary_WarnsOnlyOnNewClaimErrors(t *testing.T) {
	log := &summaryLog{}
	g := NewClusterExecutionGuard(nil, log)
	log.take()

	g.claimed.Add(3)
	g.prevented.Add(102)
	g.logSummary()
	if got := log.take(); len(got) != 1 || got[0] != "INFO automation cluster guard summary" {
		t.Fatalf("prevented duplicates with no claim errors: %v, want one INFO summary", got)
	}

	g.logSummary()
	if got := log.take(); len(got) != 0 {
		t.Fatalf("unchanged counts: %v, want no line", got)
	}

	g.prevented.Add(1)
	g.logSummary()
	if got := log.take(); len(got) != 1 || got[0] != "INFO automation cluster guard summary" {
		t.Fatalf("more prevented duplicates: %v, want one INFO summary", got)
	}

	g.errors.Add(1)
	g.logSummary()
	if got := log.take(); len(got) != 1 || got[0] != "WARN automation cluster guard summary" {
		t.Fatalf("a new claim error: %v, want one WARN summary", got)
	}

	g.claimed.Add(1)
	g.logSummary()
	if got := log.take(); len(got) != 1 || got[0] != "INFO automation cluster guard summary" {
		t.Fatalf("no new claim error since the last summary: %v, want INFO", got)
	}
}
