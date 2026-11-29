package work

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/znasllc-io/memql/component/auth"
)

type sweepLines struct {
	mu    sync.Mutex
	lines []string
}

func (l *sweepLines) Enabled(context.Context, slog.Level) bool { return true }
func (l *sweepLines) Handle(_ context.Context, r slog.Record) error {
	l.mu.Lock()
	l.lines = append(l.lines, r.Level.String()+" "+r.Message)
	l.mu.Unlock()
	return nil
}
func (l *sweepLines) WithAttrs([]slog.Attr) slog.Handler { return l }
func (l *sweepLines) WithGroup(string) slog.Handler      { return l }
func (l *sweepLines) matching(substr string) []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, line := range l.lines {
		if strings.Contains(line, substr) {
			out = append(out, line)
		}
	}
	return out
}

// A run whose owner is a role-test persona carries the test's grant, which
// expires with the test. After that nothing may act as the persona, so the
// sweep can neither resume nor close the run -- and it said so at WARN on
// every pass, every two minutes, forever: 80 WARNs for four such runs in the
// 40 minutes after the 2026-11-29 rollout. The run is stranded whether it is
// said once or a thousand times; once per run per process is the news.
func TestSweepReportsAStrandedRunsAuthorityOncePerRun(t *testing.T) {
	i, eng := newTestIntegration(t)
	lines := &sweepLines{}
	i.logger = slog.New(lines)

	persona := "v1:identity:user:role-test-a90c5338-08c3-45d0-89b8-5fd779cd706a"
	expired := map[string]any{
		"credentialClass":   auth.RoleTestClass,
		"roleCeiling":       "reader",
		"roleTestSessionId": "ended-session",
		"expiresAt":         time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano),
	}
	runs := []map[string]any{
		{"id": "v1:work:run:stranded-a", "ownerUserId": persona, "goalId": "v1:work:goal:g", "status": runStatusRunning,
			"heartbeatAt": testNow.Add(-time.Hour).Format(time.RFC3339), "executionAuthority": expired},
		{"id": "v1:work:run:stranded-b", "ownerUserId": persona, "goalId": "v1:work:goal:g", "status": runStatusWaiting,
			"waitingOn": map[string]any{"kind": "approval", "subject": "v1:work:approval:a"}, "executionAuthority": expired},
	}
	eng.replyWhen("workRunById", "stranded-a", runs[0])
	eng.replyWhen("workRunById", "stranded-b", runs[1])
	i.rowsInFlight = (&stubRowSource{rows: runs}).read

	maintenance := auth.ContextWithAccess(context.Background(), auth.MaintenanceActor(auth.AutomationOriginEngine, "sweepWaitingWorkRuns"))
	for pass := 0; pass < 4; pass++ {
		if _, err := i.SweepWaiting(maintenance, time.Minute); err != nil {
			t.Fatalf("pass %d: %v", pass, err)
		}
	}

	all := lines.matching("could not restore intake authority")
	warns := lines.matching("WARN work sweep: could not restore intake authority")
	if len(all) != 8 {
		t.Fatalf("logged %d authority lines over 4 passes of 2 runs, want 8: %v", len(all), all)
	}
	if len(warns) != 2 {
		t.Fatalf("WARNed %d times, want once per run: %v", len(warns), warns)
	}
}
