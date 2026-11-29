package workbench

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	nodev1 "github.com/znasllc-io/memql/component/node/gen"
)

// routerLines records what the forward router logged and at which level.
type routerLines struct {
	mu    sync.Mutex
	lines []string
}

func (l *routerLines) Enabled(context.Context, slog.Level) bool { return true }
func (l *routerLines) Handle(_ context.Context, r slog.Record) error {
	l.mu.Lock()
	l.lines = append(l.lines, r.Level.String()+" "+r.Message)
	l.mu.Unlock()
	return nil
}
func (l *routerLines) WithAttrs([]slog.Attr) slog.Handler { return l }
func (l *routerLines) WithGroup(string) slog.Handler      { return l }
func (l *routerLines) find(substr string) (string, bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, line := range l.lines {
		if strings.Contains(line, substr) {
			return line, true
		}
	}
	return "", false
}

// A reply that arrives after the caller stopped waiting -- its deadline
// passed, so the router sent the cancel and the workbench answered the
// cancelled call -- is the protocol working, and the caller already has its
// answer (a timeout). It was a WARN, "for unknown request_id (timed out or
// never sent?)" (3 in the 2026-11-29 window, each an ack the agent had
// already retried). A reply for an id this node never sent is still a WARN:
// that one would be a routing bug.
func TestALateReplyToAnAbandonedForwardIsNotAWarning(t *testing.T) {
	hop := newPipelineHop(t)
	lines := &routerLines{}
	hop.router.logger = slog.New(lines)
	hold, entered := make(chan struct{}), make(chan struct{}, 4)
	var release sync.Once
	t.Cleanup(func() { release.Do(func() { close(hold) }) })
	hop.runner.mu.Lock()
	hop.runner.statusHold, hop.runner.statusEntered = hold, entered
	hop.runner.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	if _, _, err := hop.router.Forward(ctx,
		pipelineForward("status-late", PipelineStatusAction, `{"jobName":"mp-1"}`, systemAuthority(t)), ""); err == nil {
		t.Fatal("the held status was answered; the wait was meant to end first")
	}
	awaitCondition(t, func() bool { _, ok := lines.find("workbench forward response"); return ok },
		"the cancelled status's reply never reached the router")
	got, _ := lines.find("workbench forward response")
	if !strings.HasPrefix(got, "DEBUG ") {
		t.Errorf("a late reply to an abandoned forward logged %q, want DEBUG", got)
	}

	hop.router.Dispatch(&nodev1.WorkbenchForwardResponse{RequestId: "never-sent-here"})
	var warned bool
	lines.mu.Lock()
	for _, line := range lines.lines {
		if strings.HasPrefix(line, "WARN workbench forward response for unknown request_id") {
			warned = true
		}
	}
	lines.mu.Unlock()
	if !warned {
		t.Error("a reply for a request this node never sent must still WARN")
	}
}
