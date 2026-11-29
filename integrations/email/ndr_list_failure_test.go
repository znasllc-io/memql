package email

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

type ndrLogLines struct {
	mu    sync.Mutex
	lines []string
}

func (l *ndrLogLines) Enabled(context.Context, slog.Level) bool { return true }
func (l *ndrLogLines) Handle(_ context.Context, r slog.Record) error {
	l.mu.Lock()
	l.lines = append(l.lines, r.Level.String()+" "+r.Message)
	l.mu.Unlock()
	return nil
}
func (l *ndrLogLines) WithAttrs([]slog.Attr) slog.Handler { return l }
func (l *ndrLogLines) WithGroup(string) slog.Handler      { return l }
func (l *ndrLogLines) take() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []string
	for _, line := range l.lines {
		if strings.Contains(line, "email ndr:") && !strings.Contains(line, "email ndr: started") {
			out = append(out, line)
		}
	}
	l.lines = nil
	return out
}

// A mailbox the application may not read is a state, not an event: the
// permission is missing until an operator grants it. The 2026-11-29 window
// logged the same Graph 403 (the app holds Mail.Send only) on every pass. It
// is now said once when it starts, quietly while it lasts, and once when the
// mailbox can be read again -- and again if it breaks again.
func TestNDRReportsAListingFailureOncePerStateChange(t *testing.T) {
	var mu sync.Mutex
	denied := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		deny := denied
		mu.Unlock()
		switch {
		case strings.Contains(r.URL.Path, "/oauth2/"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"test-token","token_type":"Bearer","expires_in":3600}`))
		case strings.HasSuffix(r.URL.Path, "/mailFolders/inbox/messages") && deny:
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":"ErrorAccessDenied","message":"Access is denied. Check credentials and try again."}}`))
		case strings.HasSuffix(r.URL.Path, "/mailFolders/inbox/messages"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"value": []any{}})
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	t.Setenv(NDRPollSecondsEnv, "60")
	sender := NewGraphSender(GraphConfig{
		TenantId: "tenant", ClientId: "client", ClientSecret: "secret-value",
		SenderAddr: "no-reply@example.test", FromName: "MemQL",
	}, graphRoutedClient(srv), nil)
	log := &ndrLogLines{}
	p := NewNDRPoller(&recordingEngine{}, nil, func() Sender { return sender }, true, slog.New(log))

	pass := func() []string { p.PollOnce(context.Background()); return log.take() }

	if got := pass(); len(got) != 1 || !strings.HasPrefix(got[0], "WARN email ndr: could not list the mailbox") {
		t.Fatalf("first refused pass: %v, want one WARN", got)
	}
	for i := 0; i < 3; i++ {
		got := pass()
		if len(got) != 1 || !strings.HasPrefix(got[0], "DEBUG ") {
			t.Fatalf("refused pass %d: %v, want DEBUG only", i+2, got)
		}
	}

	mu.Lock()
	denied = false
	mu.Unlock()
	if got := pass(); len(got) != 1 || !strings.HasPrefix(got[0], "INFO email ndr: the mailbox can be read again") {
		t.Fatalf("recovered pass: %v, want one INFO", got)
	}
	if got := pass(); len(got) != 0 {
		t.Fatalf("a healthy pass after recovery: %v, want nothing above DEBUG", got)
	}

	mu.Lock()
	denied = true
	mu.Unlock()
	if got := pass(); len(got) != 1 || !strings.HasPrefix(got[0], "WARN email ndr: could not list the mailbox") {
		t.Fatalf("refused again: %v, want the WARN again", got)
	}
}
