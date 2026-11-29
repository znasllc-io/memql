package node

import (
	"errors"
	"log/slog"
	"testing"
	"time"

	nodev1 "github.com/znasllc-io/memql/component/node/gen"
)

var errDialRefused = errors.New("dial tcp 10.0.0.9:50055: connect: no route to host")

func lastLevel(t *testing.T, lines func() []recordedLine) slog.Level {
	t.Helper()
	got := lines()
	if len(got) == 0 {
		t.Fatal("nothing was logged")
	}
	return got[len(got)-1].level
}

// A peer that advertised DRAINING on its last heartbeat is being replaced on
// purpose. The stream it leaves behind ending, and every re-dial of an
// address no pod answers any more, is the rollout working -- the 2026-11-29
// rollout logged 44 WARNs of it, all about pods of the old ReplicaSet.
func TestPeerConnection_ALeavingPeersLossIsNotAWarning(t *testing.T) {
	for _, h := range []nodev1.NodeHealthStatus{
		nodev1.NodeHealthStatus_NODE_HEALTH_DRAINING,
		nodev1.NodeHealthStatus_NODE_HEALTH_STOPPED,
	} {
		logger, lines := newRecordingLogger()
		pc := newPeerConnection(testIdentity(), "agent-old", "10.0.0.9:50055", logger)
		pc.notePeerHealth(buildServerHeartbeat(h))

		pc.logReconnect(errDialRefused, time.Second, true)
		if got := lastLevel(t, lines); got != slog.LevelInfo {
			t.Errorf("%v: the loss of a leaving peer logged at %v, want INFO once", h, got)
		}
		for i := 0; i < 4; i++ {
			pc.logReconnect(errDialRefused, 2*time.Second, false)
			if got := lastLevel(t, lines); got != slog.LevelDebug {
				t.Errorf("%v: re-dial %d logged at %v, want DEBUG", h, i+1, got)
			}
		}
	}
}

// THE CONTROL: a peer that said nothing before it went away is a loss to
// report. The first failure of a run warns; the re-dials that follow are the
// same news and stay quiet, until the run has lasted long enough to say again
// that it has not ended; and a stream that came back and was lost again is a
// new loss.
func TestPeerConnection_AnUnannouncedLossWarnsOncePerRun(t *testing.T) {
	logger, lines := newRecordingLogger()
	pc := newPeerConnection(testIdentity(), "agent-live", "10.0.0.8:50055", logger)
	pc.notePeerHealth(buildServerHeartbeat(nodev1.NodeHealthStatus_NODE_HEALTH_HEALTHY))

	pc.logReconnect(errDialRefused, time.Second, true)
	if got := lastLevel(t, lines); got != slog.LevelWarn {
		t.Fatalf("first loss logged at %v, want WARN", got)
	}
	pc.logReconnect(errDialRefused, 2*time.Second, false)
	if got := lastLevel(t, lines); got != slog.LevelDebug {
		t.Errorf("a re-dial inside the run logged at %v, want DEBUG", got)
	}

	// The run has outlasted the reminder interval: say so once more.
	pc.mu.Lock()
	pc.lastLossWarn = time.Now().Add(-reconnectWarnEvery - time.Second)
	pc.mu.Unlock()
	pc.logReconnect(errDialRefused, 30*time.Second, false)
	if got := lastLevel(t, lines); got != slog.LevelWarn {
		t.Errorf("a run past the reminder interval logged at %v, want WARN", got)
	}

	// Established, then lost again: a new loss.
	pc.logReconnect(errDialRefused, time.Second, true)
	if got := lastLevel(t, lines); got != slog.LevelWarn {
		t.Errorf("a second loss after the stream came back logged at %v, want WARN", got)
	}
}

// A peer that drained and then answered again as HEALTHY (a Service address
// now reaching a new pod) is no longer leaving.
func TestPeerConnection_AHealthyHeartbeatClearsLeaving(t *testing.T) {
	logger, lines := newRecordingLogger()
	pc := newPeerConnection(testIdentity(), "bff-active", "bff-active:50058", logger)
	pc.notePeerHealth(buildServerHeartbeat(nodev1.NodeHealthStatus_NODE_HEALTH_DRAINING))
	pc.notePeerHealth(buildServerHeartbeat(nodev1.NodeHealthStatus_NODE_HEALTH_HEALTHY))
	pc.logReconnect(errDialRefused, time.Second, true)
	if got := lastLevel(t, lines); got != slog.LevelWarn {
		t.Errorf("loss after a HEALTHY heartbeat logged at %v, want WARN", got)
	}
}
