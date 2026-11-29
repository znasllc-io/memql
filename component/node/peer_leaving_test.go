package node

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	nodev1 "github.com/znasllc-io/memql/component/node/gen"
)

// recordedLine is one log line a recordingHandler kept.
type recordedLine struct {
	level slog.Level
	msg   string
}

// recordingHandler keeps every line at Debug and above, so a test can assert
// what a code path said and at which level.
type recordingHandler struct {
	mu    *sync.Mutex
	lines *[]recordedLine
}

func newRecordingLogger() (*slog.Logger, func() []recordedLine) {
	var mu sync.Mutex
	var lines []recordedLine
	h := recordingHandler{mu: &mu, lines: &lines}
	return slog.New(h), func() []recordedLine {
		mu.Lock()
		defer mu.Unlock()
		return append([]recordedLine(nil), lines...)
	}
}

func (h recordingHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h recordingHandler) Handle(_ context.Context, r slog.Record) error {
	h.mu.Lock()
	*h.lines = append(*h.lines, recordedLine{level: r.Level, msg: r.Message})
	h.mu.Unlock()
	return nil
}
func (h recordingHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h recordingHandler) WithGroup(string) slog.Handler      { return h }

func linesAtOrAbove(lines []recordedLine, level slog.Level) []recordedLine {
	var out []recordedLine
	for _, l := range lines {
		if l.level >= level {
			out = append(out, l)
		}
	}
	return out
}

// A peer that advertised DRAINING or STOPPED and then went silent did what a
// rollout asks of it. It must leave the table without a WARN and without a
// health transition: STOPPED is terminal and the node wrote it itself, so an
// observer that wrote "degraded" or "offline" over it was rewriting the truth
// (the 2026-11-29 rollout: 9 degraded and 26 offline WARNs, and 10 ERRORs
// from the observers' writes colliding on the same row).
func TestPeerManager_ALeavingPeerIsRemovedWithoutWarnings(t *testing.T) {
	for _, last := range []nodev1.NodeHealthStatus{
		nodev1.NodeHealthStatus_NODE_HEALTH_DRAINING,
		nodev1.NodeHealthStatus_NODE_HEALTH_STOPPED,
	} {
		t.Run(last.String(), func(t *testing.T) {
			logger, lines := newRecordingLogger()
			pm := NewPeerManager(testIdentity(), logger)
			pm.SetTimings(5*time.Millisecond, 20*time.Millisecond, 40*time.Millisecond)
			pm.RegisterMonitored(&nodev1.PeerInfo{
				NodeId:   "old-pod",
				NodeType: string(NodeTypeAgent),
				Address:  "old:50055",
				Health:   nodev1.NodeHealthStatus_NODE_HEALTH_HEALTHY,
			})
			pm.UpdatePeerHealth("old-pod", last)

			var fired []string
			var mu sync.Mutex
			pm.SetStatusChangeHandler(func(_ context.Context, p *nodev1.PeerInfo, old, new nodev1.NodeHealthStatus, _ time.Time) {
				mu.Lock()
				fired = append(fired, old.String()+"->"+new.String())
				mu.Unlock()
			})

			// Past the liveness window: a leaving peer is never DEGRADED.
			time.Sleep(25 * time.Millisecond)
			pm.checkLiveness()
			entry := pm.Get("old-pod")
			if entry == nil {
				t.Fatal("removed before the offline window")
			}
			if entry.Info.Health != last {
				t.Fatalf("health = %v, want it left at %v", entry.Info.Health, last)
			}

			// Past the offline window: gone from the table.
			time.Sleep(25 * time.Millisecond)
			pm.checkLiveness()
			if pm.Get("old-pod") != nil {
				t.Fatal("a silent leaving peer must leave the routing table")
			}
			if got := pm.ByType(NodeTypeAgent); len(got) != 0 {
				t.Fatalf("type index still holds it: %d", len(got))
			}

			mu.Lock()
			defer mu.Unlock()
			if len(fired) != 0 {
				t.Errorf("a leaving peer's silence must write no transition, fired %v", fired)
			}
			if loud := linesAtOrAbove(lines(), slog.LevelWarn); len(loud) != 0 {
				t.Errorf("a leaving peer's silence must not warn, got %+v", loud)
			}
		})
	}
}

// THE CONTROL: a peer that went silent while it still said HEALTHY is a
// loss nobody planned, and keeps both WARNs and both transitions.
func TestPeerManager_ASilentHealthyPeerStillWarns(t *testing.T) {
	logger, lines := newRecordingLogger()
	pm := NewPeerManager(testIdentity(), logger)
	pm.SetTimings(5*time.Millisecond, 20*time.Millisecond, 40*time.Millisecond)
	pm.RegisterMonitored(&nodev1.PeerInfo{
		NodeId:   "crashed-pod",
		NodeType: string(NodeTypeAgent),
		Address:  "crashed:50055",
		Health:   nodev1.NodeHealthStatus_NODE_HEALTH_HEALTHY,
	})
	var fired []string
	var mu sync.Mutex
	pm.SetStatusChangeHandler(func(_ context.Context, p *nodev1.PeerInfo, old, new nodev1.NodeHealthStatus, _ time.Time) {
		mu.Lock()
		fired = append(fired, new.String())
		mu.Unlock()
	})

	time.Sleep(25 * time.Millisecond)
	pm.checkLiveness()
	time.Sleep(25 * time.Millisecond)
	pm.checkLiveness()

	if pm.Get("crashed-pod") != nil {
		t.Fatal("a silent peer must leave the routing table")
	}
	mu.Lock()
	got := strings.Join(fired, ",")
	mu.Unlock()
	if got != "NODE_HEALTH_DEGRADED,NODE_HEALTH_OFFLINE" {
		t.Errorf("transitions = %q, want degraded then offline", got)
	}
	if loud := linesAtOrAbove(lines(), slog.LevelWarn); len(loud) != 2 {
		t.Errorf("want the degraded and offline WARNs, got %+v", loud)
	}
}

// Reaping a gossiped sibling is table hygiene with no routing effect, and it
// happens to every sibling of every rollout: it is not an INFO line.
func TestPeerManager_ReapingAGossipedPeerIsDebug(t *testing.T) {
	logger, lines := newRecordingLogger()
	pm := NewPeerManager(testIdentity(), logger)
	pm.SetTimings(time.Hour, time.Hour, time.Hour)
	pm.SetStaleGossipTimeout(5 * time.Millisecond)
	pm.Register(&nodev1.PeerInfo{
		NodeId:   "gossiped",
		NodeType: string(NodeTypeWorkbench),
		Address:  "g:50052",
		Health:   nodev1.NodeHealthStatus_NODE_HEALTH_HEALTHY,
	})
	time.Sleep(10 * time.Millisecond)
	pm.checkLiveness()
	if pm.Get("gossiped") != nil {
		t.Fatal("stale gossiped peer was not reaped")
	}
	for _, l := range lines() {
		if strings.Contains(l.msg, "stale unmonitored peer reaped") && l.level != slog.LevelDebug {
			t.Errorf("reap logged at %v, want DEBUG", l.level)
		}
	}
}
