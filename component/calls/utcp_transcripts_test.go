package calls

import (
	"encoding/json"
	"strings"
	"testing"
)

// TestManualDescribesTranscripts pins the agent contract of call transcripts (design
// 2026-11-29-transcripts, decisions 3 and 6): manual 2.11.0 brought them (the manual is
// 2.12.0 since signals and catalog categories), the transcription setting on
// quote, start and schedule, no transcription in processing consent, the transcripts scope
// and its one tool, the agreement the grant carries, and the host's stop control.
func TestManualDescribesTranscripts(t *testing.T) {
	manual := UTCPManual("https://calls.example/_memql/calls/agent")
	if manual["manual_version"] != "2.13.0" {
		t.Fatalf("manual version %v", manual["manual_version"])
	}
	tools := map[string]map[string]any{}
	for _, raw := range manual["tools"].([]any) {
		tool := raw.(map[string]any)
		tools[tool["name"].(string)] = tool
	}
	request := func(name string) (map[string]any, map[string]any) {
		tool := tools[name]
		if tool == nil {
			t.Fatalf("no tool %s", name)
		}
		r := tool["inputs"].(map[string]any)["properties"].(map[string]any)["request"].(map[string]any)
		return r["properties"].(map[string]any), tool
	}
	quoteProps, _ := request("callkey_quote")
	if f, _ := quoteProps["transcription"].(map[string]any); f == nil || f["type"] != "boolean" {
		t.Error("quote does not accept transcription")
	}
	for _, name := range []string{"callkey_start", "callkey_schedule"} {
		props, _ := request(name)
		if props["transcription"] != nil {
			t.Errorf("%s offers transcription; the call takes it from its quote", name)
		}
	}
	for _, name := range []string{"callkey_join", "callkey_request_join", "callkey_guest_join", "callkey_start", "callkey_schedule"} {
		_, tool := request(name)
		if !strings.Contains(tool["description"].(string), "transcriptNotice") {
			t.Errorf("%s does not name the agreement", name)
		}
	}
	processing, tool := request("callkey_processing_consent")
	_ = processing
	data, _ := json.Marshal(tool["inputs"])
	if strings.Contains(string(data), `"transcription"`) {
		t.Error("processing consent still offers transcription")
	}
	transcript, tool := request("callkey_transcript")
	if tool["tool_call_template"].(map[string]any)["body_field"] != "request" {
		t.Error("transcript tool does not use the agent route's request body")
	}
	if transcript["action"].(map[string]any)["const"] != "transcript" || transcript["id"].(map[string]any)["pattern"] != "^[0-9a-f]{64}$" || transcript["cursor"] == nil || len(transcript) != 3 {
		t.Errorf("transcript tool fields %v", transcript)
	}
	req := tool["inputs"].(map[string]any)["properties"].(map[string]any)["request"].(map[string]any)
	if required := req["required"].([]string); len(required) != 2 || required[1] != "id" {
		t.Errorf("transcript tool requires %v", required)
	}
	if !strings.Contains(tool["description"].(string), "transcripts") || !strings.Contains(tool["description"].(string), "transcript_not_reader") {
		t.Error("transcript tool does not name its scope and refusal")
	}
	_, auth := request("callkey_authority")
	grant := auth["outputs"].(map[string]any)["properties"].(map[string]any)["grant"].(map[string]any)["properties"].(map[string]any)
	notice, _ := grant["transcriptNotice"].(map[string]any)
	if notice == nil || notice["maxLength"] != TranscriptNoticeMaxRunes {
		t.Errorf("grant transcriptNotice %v", notice)
	}
	scopes := grant["scopes"].(map[string]any)["items"].(map[string]any)["enum"].([]string)
	found := false
	for _, s := range scopes {
		found = found || s == "transcripts"
	}
	if !found {
		t.Error("scope enum lacks transcripts")
	}
	_, host := request("callkey_host")
	if !strings.Contains(host["description"].(string), "stop_transcription") {
		t.Error("host controls do not name stop_transcription")
	}
}
