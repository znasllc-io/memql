package node

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/znasllc-io/memql/component/memql"
	nodev1 "github.com/znasllc-io/memql/component/node/gen"
)

type conflictExecutor struct {
	err   error
	calls atomic.Int32
}

func (c *conflictExecutor) Execute(context.Context, string) error {
	c.calls.Add(1)
	return c.err
}

// Every replica that monitors a peer writes that peer's transitions onto the
// same v1:cluster:node row, and the read-merge fences each write against the
// version it read. The loser of that race has nothing to report: the row
// holds a newer observation, the node's own self-status write or another
// observer's. It used to be an ERROR (10 in the 2026-11-29 rollout window).
func TestNodeStatusWriter_ALostRaceIsNotAnError(t *testing.T) {
	for name, err := range map[string]error{
		"wrapped":   fmt.Errorf("engine: %w", memql.ErrRowVersionChanged),
		"flattened": errors.New("row version changed before the write committed"),
	} {
		t.Run(name, func(t *testing.T) {
			logger, lines := newRecordingLogger()
			exec := &conflictExecutor{err: err}
			w := NewNodeStatusWriter(exec, testIdentity(), logger)
			w.Handle(context.Background(),
				&nodev1.PeerInfo{NodeId: "agent-9", NodeType: "agent", Address: "a9:50055"},
				nodev1.NodeHealthStatus_NODE_HEALTH_DEGRADED,
				nodev1.NodeHealthStatus_NODE_HEALTH_OFFLINE,
				time.Now())

			got := waitForStatusWriterLine(t, lines)
			if got.level != slog.LevelDebug {
				t.Errorf("a lost race logged %q at %v, want DEBUG", got.msg, got.level)
			}
			if exec.calls.Load() != 1 {
				t.Errorf("a lost race was retried %d times; a newer observation must win", exec.calls.Load()-1)
			}
		})
	}
}

// THE CONTROL: any other failure to persist is still an ERROR.
func TestNodeStatusWriter_AnyOtherFailureIsStillAnError(t *testing.T) {
	logger, lines := newRecordingLogger()
	w := NewNodeStatusWriter(&conflictExecutor{err: errors.New("validation failed: health")}, testIdentity(), logger)
	w.Handle(context.Background(),
		&nodev1.PeerInfo{NodeId: "agent-9", NodeType: "agent", Address: "a9:50055"},
		nodev1.NodeHealthStatus_NODE_HEALTH_DEGRADED,
		nodev1.NodeHealthStatus_NODE_HEALTH_OFFLINE,
		time.Now())
	if got := waitForStatusWriterLine(t, lines); got.level != slog.LevelError {
		t.Errorf("a real failure logged at %v, want ERROR", got.level)
	}
}

func waitForStatusWriterLine(t *testing.T, lines func() []recordedLine) recordedLine {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		for _, l := range lines() {
			if strings.HasPrefix(l.msg, "status_writer:") {
				return l
			}
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the status writer logged nothing within 2s")
	return recordedLine{}
}
