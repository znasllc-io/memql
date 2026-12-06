package harness

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/znasllc-io/memql/cockpit/internal/worker/utcp"
)

func sessionTools(t *testing.T) (*utcp.Client, *atomic.Int32) {
	t.Helper()
	var posts atomic.Int32
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer secret" {
			t.Error("lost credential")
		}
		if r.Method == "GET" && r.URL.Path == "/utcp" {
			var tools []any
			for _, name := range []string{"next_task", "submit"} {
				tools = append(tools, map[string]any{"name": name, "description": name, "inputs": map[string]any{"properties": map[string]any{"request": map[string]any{"type": "object"}}}, "tool_call_template": map[string]string{"call_template_type": "http", "http_method": "POST", "body_field": "request", "url": "/utcp/tools/" + name}})
			}
			json.NewEncoder(w).Encode(map[string]any{"utcp_version": "1.1.0", "manual_version": "1.0.0", "tools": tools})
			return
		}
		raw, _ := io.ReadAll(r.Body)
		if string(raw) != "{}" || r.Method != "POST" || r.URL.Path != "/utcp/tools/next_task" {
			t.Errorf("unexpected native call: %s %s", r.URL.Path, raw)
		}
		posts.Add(1)
		io.WriteString(w, `{"release":"today"}`)
	}))
	t.Cleanup(s.Close)
	client, err := utcp.Discover(t.Context(), s.Client(), s.URL+"/utcp", "secret")
	if err != nil {
		t.Fatal(err)
	}
	return client, &posts
}

func TestCodexSessionCallsNativeUTCP(t *testing.T) {
	client, posts := sessionTools(t)
	binary, log := fakeCodexAppServer(t, `
printf '{"id":%s,"result":{"turn":{"id":"turn_1"}}}\n' "$id"
printf '{"id":999,"method":"item/tool/call","params":{"threadId":"THREAD","turnId":"turn_1","callId":"call_1","tool":"next_task","arguments":{}}}\n'
IFS= read -r reply
case "$reply" in *today*) ;; *) exit 8;; esac
printf '{"method":"turn/completed","params":{"threadId":"THREAD","turn":{"id":"turn_1","status":"completed"}}}\n'
`)
	spec := codexSpec(t, binary)
	spec.Tools = client
	h := startCodexAppServer(t, spec)
	if _, err := h.Turn(t.Context(), "look", nil); err != nil {
		t.Fatal(err)
	}
	raw, _ := os.ReadFile(log)
	if posts.Load() != 1 || !strings.Contains(string(raw), `"dynamicTools"`) || strings.Contains(string(raw), "Bearer secret") {
		t.Fatalf("missing dynamic tool invocation: posts %d", posts.Load())
	}
}
func TestClaudeSessionCallsNativeUTCP(t *testing.T) {
	client, posts := sessionTools(t)
	binary, _ := fakeClaude(t, `
case " $* " in
 *" --resume "*) echo '{"type":"result","result":"release checked","session_id":"session1","usage":{"input_tokens":7,"output_tokens":1}}';;
 *) echo '{"type":"result","result":"{\"memql_utcp\":\"next_task\",\"arguments\":{}}","session_id":"session1","usage":{"input_tokens":5,"output_tokens":2}}';;
esac
`)
	spec := claudeSpec(t, binary)
	spec.Tools = client
	h := &claudeHeadless{}
	if err := h.Start(t.Context(), spec); err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	rec := &recorder{}
	res, err := h.Turn(context.Background(), "look", rec)
	if err != nil || posts.Load() != 1 || res.Text != "release checked" || res.Usage.InputTokens != 12 || res.Usage.OutputTokens != 3 || len(rec.recorded()) != 1 || rec.recorded()[0].Tool != ActionUTCP {
		t.Fatalf("posts %d result %+v error %v", posts.Load(), res, err)
	}
}

func TestNativeImageResultsKeepTheirModality(t *testing.T) {
	raw := json.RawMessage(`[{"type":"text","text":"receipt"},{"type":"image","mimeType":"image/png","data":"iVBORw=="}]`)
	codex, _ := json.Marshal(codexToolResult(raw))
	if !strings.Contains(string(codex), `"imageUrl":"data:image/png;base64,iVBORw=="`) {
		t.Fatal(string(codex))
	}
	event, media := claudeToolResult("workerComputer", raw)
	if !media || !strings.Contains(event, `"media_type":"image/png"`) || !strings.Contains(event, `"type":"image"`) {
		t.Fatal(event)
	}
}
