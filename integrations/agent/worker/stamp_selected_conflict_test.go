package worker

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"testing"

	memqlengine "github.com/znasllc-io/memql/component/memql"
	workerservice "github.com/znasllc-io/memql/component/worker"
)

// stampStore answers the first `conflicts` stamps with a lost race and the
// rest with success, or every stamp with err when it is set.
type stampStore struct {
	mu        sync.Mutex
	conflicts int
	err       error
	stamps    int
}

func (s *stampStore) WorkersForOwner(context.Context, string) ([]Candidate, error) { return nil, nil }
func (s *stampStore) RoutingPolicyForOwner(context.Context, string) (*Policy, error) {
	return nil, nil
}
func (s *stampStore) TouchWorkerSelected(context.Context, string, string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stamps++
	if s.err != nil {
		return s.err
	}
	if s.stamps <= s.conflicts {
		return fmt.Errorf("touchWorkerSelected: %w", memqlengine.ErrRowVersionChanged)
	}
	return nil
}
func (s *stampStore) UserPreferences(context.Context, string) (Preferences, error) {
	return Preferences{}, nil
}
func (s *stampStore) AgentAuthorization(context.Context, string, string) (*Authorization, error) {
	return nil, nil
}
func (s *stampStore) WriteInvocation(context.Context, workerservice.InvocationRow) error { return nil }

type levelLog struct {
	mu     sync.Mutex
	levels []slog.Level
}

func (l *levelLog) Enabled(context.Context, slog.Level) bool { return true }
func (l *levelLog) Handle(_ context.Context, r slog.Record) error {
	l.mu.Lock()
	l.levels = append(l.levels, r.Level)
	l.mu.Unlock()
	return nil
}
func (l *levelLog) WithAttrs([]slog.Attr) slog.Handler { return l }
func (l *levelLog) WithGroup(string) slog.Handler      { return l }
func (l *levelLog) warned() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, lv := range l.levels {
		if lv >= slog.LevelWarn {
			return true
		}
	}
	return false
}

// lastSelectedAt shares its registration row with the heartbeat flush, each a
// read-merge of its own fields, so the stamp often loses the race to a beat
// (35 WARNs in the 2026-11-29 window). The stamp is "now" for one field, and
// writing it once more onto the newer version is exactly what it meant.
func TestStampSelected_RetriesALostRaceOnce(t *testing.T) {
	log := &levelLog{}
	store := &stampStore{conflicts: 1}
	d := &Dispatcher{logger: slog.New(log), store: store}
	d.stampSelected(context.Background(), "owner", "v1:worker:registration:r1")
	if store.stamps != 2 {
		t.Fatalf("stamps = %d, want the stamp and one retry", store.stamps)
	}
	if log.warned() {
		t.Fatal("a race the retry won must not warn")
	}
}

// A row that keeps moving costs a stickier rotation for one pick, not an
// operator's attention.
func TestStampSelected_ARowThatKeepsMovingIsNotAWarning(t *testing.T) {
	log := &levelLog{}
	store := &stampStore{conflicts: 10}
	d := &Dispatcher{logger: slog.New(log), store: store}
	d.stampSelected(context.Background(), "owner", "v1:worker:registration:r1")
	if store.stamps != 2 {
		t.Fatalf("stamps = %d, want exactly one retry", store.stamps)
	}
	if log.warned() {
		t.Fatal("contention on the stamp must not warn")
	}
}

// THE CONTROL: a stamp that failed for any other reason still warns.
func TestStampSelected_OtherFailuresStillWarn(t *testing.T) {
	log := &levelLog{}
	store := &stampStore{err: errors.New("validation failed")}
	d := &Dispatcher{logger: slog.New(log), store: store}
	d.stampSelected(context.Background(), "owner", "v1:worker:registration:r1")
	if store.stamps != 1 || !log.warned() {
		t.Fatalf("stamps = %d warned = %v, want one attempt and a WARN", store.stamps, log.warned())
	}
}
