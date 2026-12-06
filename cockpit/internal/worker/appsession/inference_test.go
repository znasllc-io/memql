package appsession

import (
	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
)

func TestInferenceSessionRunsWithoutUTCPButDelegatedSessionStillRequiresIt(t *testing.T) {
	fakeApp(t, "claude", `echo '{"type":"result","result":"Hello","session_id":"inference"}'`)
	for _, inference := range []bool{true, false} {
		t.Run(map[bool]string{true: "inference", false: "delegated"}[inference], func(t *testing.T) {
			var requests atomic.Int32
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				http.Error(w, "unavailable", http.StatusServiceUnavailable)
			}))
			defer server.Close()
			h := newRig(t)
			h.manager.opts.HTTPClient = http.DefaultClient
			end := h.start(t, func(start *memqlv1.AppSessionStart) {
				start.InferenceOnly = inference
				start.UtcpEndpoint = server.URL + "/utcp"
			})
			if inference {
				if end.GetExitCode() != 0 || requests.Load() != 0 {
					t.Fatalf("model call depended on UTCP: end=%v requests=%d", end, requests.Load())
				}
			} else if end.GetExitCode() == 0 || requests.Load() == 0 {
				t.Fatalf("delegated session bypassed UTCP readiness: %v", end)
			}
		})
	}
}
