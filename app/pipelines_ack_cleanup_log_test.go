package app

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"testing"
)

type ackLog struct {
	mu     sync.Mutex
	levels []slog.Level
}

func (l *ackLog) Enabled(context.Context, slog.Level) bool { return true }
func (l *ackLog) Handle(_ context.Context, r slog.Record) error {
	l.mu.Lock()
	l.levels = append(l.levels, r.Level)
	l.mu.Unlock()
	return nil
}
func (l *ackLog) WithAttrs([]slog.Attr) slog.Handler { return l }
func (l *ackLog) WithGroup(string) slog.Handler      { return l }
func (l *ackLog) last() slog.Level {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.levels[len(l.levels)-1]
}

// An ack's cleanup that ran out of time -- the agent stopped waiting and sent
// the cancel, or the runner's own quick-call bound passed on a slow API server
// -- is retried by the agent (ackAttempts), and the Job's TTL collects what no
// retry reaches. It is still answered ack_failed so the agent retries, but it
// is not a WARN (3 in the 2026-11-29 window). Any other cleanup failure is.
func TestAnAckCleanupThatRanOutOfTimeIsNotAWarning(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want slog.Level
	}{
		"cancelled":     {fmt.Errorf("pipelinesteps: cleanup of mp-1 remains unconfirmed: %w", context.Canceled), slog.LevelInfo},
		"deadline":      {fmt.Errorf("GET secrets/mp-1-env: %w", context.DeadlineExceeded), slog.LevelInfo},
		"forbidden":     {errors.New("secrets \"mp-1-env\" is forbidden"), slog.LevelWarn},
		"not a step id": {errors.New("pipelinesteps: \"x\" is not the name of a step's Job, so nothing was deleted"), slog.LevelWarn},
	} {
		log := &ackLog{}
		adapter := &pipelinesRunnerAdapter{runner: &pipelinesFakeStepRunner{ackErr: tc.err}, logger: slog.New(log)}
		if code := adapter.Ack(context.Background(), []byte(`{"jobName":"mp-1"}`)); code != pipelineAckFailed {
			t.Errorf("%s: code = %q, want %q so the agent asks again", name, code, pipelineAckFailed)
		}
		if got := log.last(); got != tc.want {
			t.Errorf("%s: logged at %v, want %v", name, got, tc.want)
		}
	}
}
