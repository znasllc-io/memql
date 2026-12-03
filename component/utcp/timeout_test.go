package utcp

import (
	"bytes"
	"context"
	"github.com/znasllc-io/memql/component/memql"
	"log/slog"
	"strings"
	"testing"
	"time"
)

type hangEngine struct {
	*fakeEngine
}

func newHangEngine() *hangEngine { return &hangEngine{fakeEngine: newFakeEngine()} }

func (e *hangEngine) ExecuteAuthored(ctx context.Context, query, owner string, reg *memql.AuthoredRuntimeRegistry) (*memql.ExecuteResult, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func TestNativeDeadlineAndPrivateAudit(t *testing.T) {
	var log bytes.Buffer
	s := NewServer(slog.New(slog.NewJSONHandler(&log, nil)), "utcp", "1", newHangEngine(), Config{ActingUser: "owner", ActingRole: "owner", Tier: TierAuthoring, ToolTimeout: 30 * time.Millisecond})
	_, err := s.Call(context.Background(), "run_query", map[string]any{"name": "currentUser", "args": map[string]any{"secret": "do-not-log"}})
	if err == nil || !strings.Contains(err.Error(), "timed out") {
		t.Fatal(err)
	}
	if strings.Contains(log.String(), "do-not-log") || !strings.Contains(log.String(), "run_query") {
		t.Fatal(log.String())
	}
	if _, err = s.Manual(context.Background(), "https://example.org"); err != nil {
		t.Fatal(err)
	}
}
