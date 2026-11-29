package memqlws

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
	"google.golang.org/grpc"
	"nhooyr.io/websocket"
)

// A browser that closed its tab, navigated away, or went to sleep ended the
// session; the bridge did not fail. Those ends were WARNs (5 in the
// 2026-11-29 window: two pings unanswered, one GoingAway close).
func TestClientEndedSession(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"pings unanswered", fmt.Errorf("%w: failed to ping: failed to wait for pong: %w", errPingUnanswered, context.DeadlineExceeded), true},
		{"tab closed", fmt.Errorf("failed to get reader: %w", websocket.CloseError{Code: websocket.StatusGoingAway}), true},
		{"normal close", fmt.Errorf("failed to get reader: %w", websocket.CloseError{Code: websocket.StatusNormalClosure}), true},
		{"no status", fmt.Errorf("failed to get reader: %w", websocket.CloseError{Code: websocket.StatusNoStatusRcvd}), true},
		{"connection dropped", fmt.Errorf("failed to get reader: failed to read frame header: %w", io.EOF), true},
		// THE CONTROLS: the bridge's own failures still warn.
		{"policy violation", fmt.Errorf("failed to get reader: %w", websocket.CloseError{Code: websocket.StatusPolicyViolation}), false},
		{"stream failed", errors.New("memql stream recv: rpc error: code = Internal"), false},
	} {
		if got := clientEndedSession(tc.err); got != tc.want {
			t.Errorf("%s: clientEndedSession(%v) = %v, want %v", tc.name, tc.err, got, tc.want)
		}
	}
}

type levelRecorder struct {
	mu    sync.Mutex
	lines []string
}

func (r *levelRecorder) Enabled(context.Context, slog.Level) bool { return true }
func (r *levelRecorder) Handle(_ context.Context, rec slog.Record) error {
	r.mu.Lock()
	r.lines = append(r.lines, rec.Level.String()+" "+rec.Message)
	r.mu.Unlock()
	return nil
}
func (r *levelRecorder) WithAttrs([]slog.Attr) slog.Handler { return r }
func (r *levelRecorder) WithGroup(string) slog.Handler      { return r }
func (r *levelRecorder) count(prefix string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, l := range r.lines {
		if strings.HasPrefix(l, prefix) {
			n++
		}
	}
	return n
}

// An empty origin allow-list is a configuration state, not an event: it is
// said once per process, at WARN, naming the variable the bridge actually
// reads (MEMQL_WS_ORIGIN_PATTERNS -- the old line named
// MEMQL_WEBSOCKET_ORIGIN_PATTERNS, which nothing reads).
func TestAnEmptyOriginAllowListWarnsOncePerProcess(t *testing.T) {
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	server := grpc.NewServer()
	memqlv1.RegisterMemqlServiceServer(server, &stubMemqlService{})
	go func() { _ = server.Serve(lis) }()
	defer server.Stop()

	rec := &levelRecorder{}
	handler, err := New(Options{Endpoint: lis.Addr().String(), Logger: slog.New(rec)})
	require.NoError(t, err)
	app := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		claims := map[string]any{"role": "user", "sub": "origin-user"}
		handler.ServeHTTP(w, r.WithContext(auth.ContextWithClaims(r.Context(), claims)))
	}))
	defer app.Close()

	for i := 0; i < 3; i++ {
		ctx, cancel := context.WithTimeout(context.Background(), 5e9)
		conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(app.URL, "http"), &websocket.DialOptions{
			HTTPHeader: http.Header{"Origin": []string{"https://anything.example"}},
		})
		require.NoError(t, err)
		conn.Close(websocket.StatusNormalClosure, "")
		cancel()
	}
	want := "WARN memql websocket origin allow-list empty; accepting any origin"
	if got := rec.count(want); got != 1 {
		t.Fatalf("the empty allow-list was reported %d times over three upgrades, want once", got)
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	for _, l := range rec.lines {
		if strings.HasPrefix(l, want) && !strings.Contains(l, "MEMQL_WS_ORIGIN_PATTERNS") {
			t.Errorf("the line must name the variable the bridge reads: %q", l)
		}
	}
}
