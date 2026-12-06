package utcp

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
)

func manual(urlFor func(string) string) any {
	var tools []any
	for _, name := range []string{"next_task", "submit"} {
		tools = append(tools, map[string]any{
			"name": name, "inputs": map[string]any{"properties": map[string]any{"request": map[string]any{"type": "object"}}},
			"tool_call_template": map[string]string{"call_template_type": "http", "http_method": "POST", "body_field": "request", "url": urlFor(name)},
		})
	}
	return map[string]any{"manual_version": "1.0.0", "utcp_version": "1.1.0", "tools": tools}
}

func TestSessionManualAndNativeCalls(t *testing.T) {
	posts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/utcp":
			if r.Method != "GET" || r.Header.Get("Authorization") != "Bearer first" {
				t.Errorf("bad discovery request")
			}
			json.NewEncoder(w).Encode(manual(func(name string) string { return "/utcp/tools/" + name }))
		case "/utcp/tools/submit":
			raw, _ := io.ReadAll(r.Body)
			if r.Method != "POST" || r.Header.Get("Authorization") != "Bearer renewed" || string(raw) != `{"ok":true}` {
				t.Error("bad native request", string(raw))
			}
			posts++
			io.WriteString(w, `{"receipt":17}`)
		default:
			t.Errorf("unexpected path: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	client, err := Discover(t.Context(), server.Client(), server.URL+"/utcp", "first")
	if err != nil {
		t.Fatal(err)
	}
	client.Renew("renewed")
	if _, err := client.Call(t.Context(), "other", json.RawMessage(`{}`)); err == nil {
		t.Fatal("accepted unauthorized tool")
	}
	raw, err := client.Call(t.Context(), "submit", json.RawMessage(`{"ok":true}`))
	if err != nil || string(raw) != `{"receipt":17}` || posts != 1 {
		t.Fatal(posts, string(raw), err)
	}
}
func TestRefusesForeignTemplatesAndRedirects(t *testing.T) {
	foreign := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { t.Error("contacted untrusted origin") }))
	defer foreign.Close()
	for _, redirect := range []bool{false, true} {
		s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if redirect {
				http.Redirect(w, r, foreign.URL+"/utcp", 307)
				return
			}
			json.NewEncoder(w).Encode(manual(func(name string) string { return foreign.URL + "/utcp/tools/" + name }))
		}))
		_, err := Discover(context.Background(), s.Client(), s.URL+"/utcp", "session-bearer")
		s.Close()
		if err == nil {
			t.Fatal("accepted foreign tool origin", redirect)
		}
	}
}
