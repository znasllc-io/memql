package worker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	memqlengine "github.com/znasllc-io/memql/component/memql"
)

// conflictingEngine answers the first `conflicts` writes it is given with
// ErrRowVersionChanged, wrapped as the engine wraps it, and every later one
// with success.
type conflictingEngine struct {
	mu        sync.Mutex
	conflicts int
	calls     []string
}

func (e *conflictingEngine) Execute(_ context.Context, q string) (*memqlengine.ExecuteResult, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.calls = append(e.calls, q)
	if len(e.calls) <= e.conflicts {
		return nil, fmt.Errorf("mutation updateWorkerLastSeen: %w", memqlengine.ErrRowVersionChanged)
	}
	return &memqlengine.ExecuteResult{}, nil
}

func (e *conflictingEngine) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.calls)
}

func heartbeatFlush() HeartbeatFlush {
	return HeartbeatFlush{
		RegistrationId:  "v1:worker:registration:a685ce464938b19df1e45d99",
		OwnerUserId:     "v1:identity:user:owner",
		LastSeenAt:      time.Now(),
		ConnectedNodeId: "agent-1",
	}
}

// The heartbeat flush shares its registration row with the router's
// lastSelectedAt stamp and the sharing-activity publisher, each a read-merge of
// its own fields. Losing that race used to drop the beat (15 WARNs in the
// 2026-11-29 window), and two dropped beats in a row read as a machine gone
// offline (OnlineWindow is two batch intervals). The flush re-asserts nothing
// but this stream's current facts, so writing it once more onto the newer
// version loses nobody's fields.
func TestUpdateLastSeen_RetriesOnceWhenAnotherWriterMovedTheRow(t *testing.T) {
	eng := &conflictingEngine{conflicts: 1}
	store := &EngineStore{Engine: eng}
	if err := store.UpdateLastSeen(context.Background(), heartbeatFlush()); err != nil {
		t.Fatalf("one lost race must be retried, got %v", err)
	}
	if got := eng.count(); got != 2 {
		t.Fatalf("writes = %d, want the flush and one retry", got)
	}
}

// Bounded: a row that keeps moving is the next beat's to write, and the error
// still says it was a lost race so the caller can tell it from a failure.
func TestUpdateLastSeen_GivesUpAfterOneRetry(t *testing.T) {
	eng := &conflictingEngine{conflicts: 10}
	store := &EngineStore{Engine: eng}
	err := store.UpdateLastSeen(context.Background(), heartbeatFlush())
	if !memqlengine.IsRowVersionChanged(err) {
		t.Fatalf("err = %v, want the lost race", err)
	}
	if got := eng.count(); got != 2 {
		t.Fatalf("writes = %d, want exactly one retry", got)
	}
}

// THE CONTROL: any other failure is not retried.
func TestUpdateLastSeen_DoesNotRetryOtherFailures(t *testing.T) {
	eng := &failingEngine{err: errors.New("validation failed: lastSeenAt")}
	store := &EngineStore{Engine: eng}
	err := store.UpdateLastSeen(context.Background(), heartbeatFlush())
	if err == nil || !strings.Contains(err.Error(), "validation failed") {
		t.Fatalf("err = %v", err)
	}
	if eng.calls != 1 {
		t.Fatalf("writes = %d, want 1", eng.calls)
	}
}

type failingEngine struct {
	err   error
	calls int
}

func (e *failingEngine) Execute(context.Context, string) (*memqlengine.ExecuteResult, error) {
	e.calls++
	return nil, e.err
}
