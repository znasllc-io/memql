package appsession

import (
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
)

func TestUTCPPreflightFailureDoesNotLaunchTheApp(t *testing.T) {
	h := newRig(t)
	marker := filepath.Join(t.TempDir(), "launched")
	fakeApp(t, "claude", "touch "+marker+"\nexit 0\n")
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Error(w, "unavailable", 503) }))
	defer server.Close()
	end := h.start(t, func(s *memqlv1.AppSessionStart) { s.UtcpEndpoint = server.URL + "/utcp" })
	if !strings.Contains(end.GetError(), "HTTP 503") {
		t.Fatalf("unexpected result: %+v", end)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatal("paid app process started without tools")
	}
	if _, err := os.Stat(filepath.Join(h.workspace, ".mcp.json")); !os.IsNotExist(err) {
		t.Fatal("preflight failure left credential config")
	}
}
