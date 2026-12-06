package calls

import "testing"

func TestCameraWatchManualIncludesPrivateRoomsAndBoundedWatchTools(t *testing.T) {
	manual := UTCPManual("https://calls.example/_memql/calls/agent")
	if manual["manual_version"] != "2.15.0" {
		t.Fatalf("manual version = %v", manual["manual_version"])
	}
	tools := map[string]map[string]any{}
	for _, item := range manual["tools"].([]any) {
		tool := item.(map[string]any)
		tools[tool["name"].(string)] = tool
	}
	for _, name := range []string{"callkey_view", "callkey_frame", "callkey_notify", "callkey_private_lease", "callkey_resource_renew"} {
		if tools[name] == nil {
			t.Errorf("manual does not publish %s", name)
		}
	}
	for _, name := range []string{"callkey_quote", "callkey_start", "callkey_join"} {
		request := tools[name]["inputs"].(map[string]any)["properties"].(map[string]any)["request"].(map[string]any)
		if request["properties"].(map[string]any)["privateRoomId"] == nil {
			t.Errorf("%s does not publish privateRoomId", name)
		}
	}
	frame := tools["callkey_frame"]
	if frame == nil {
		return
	}
	request := frame["inputs"].(map[string]any)["properties"].(map[string]any)["request"].(map[string]any)
	if request["properties"].(map[string]any)["frame"] == nil {
		t.Fatal("frame has no typed frame request")
	}
	if got := frame["outputs"].(map[string]any)["properties"].(map[string]any)["image"].(map[string]any)["contentEncoding"]; got != "base64" {
		t.Fatalf("frame image encoding = %v", got)
	}
	lease := tools["callkey_private_lease"]
	if lease != nil {
		required := lease["outputs"].(map[string]any)["required"].([]string)
		if len(required) != 3 {
			t.Fatalf("private lease exposes more than its three fields: %v", required)
		}
	}
}

// A capacity refusal travels as the agent route's ordinary error body (the same
// callsErrorReply the human routes use), so the agent route's convention for when to ask
// again is retryAfterMs, not seconds. The manual says so on every tool that can be refused
// for capacity: start (a private-room start is the same tool), schedule, reschedule and
// join, whose queue answer also carries resource and alternatives.
func TestManualDescribesCapacityRefusalsOnTheToolsThatCanBeRefused(t *testing.T) {
	manual := UTCPManual("https://calls.example/_memql/calls/agent")
	if manual["manual_version"] != "2.15.0" {
		t.Fatalf("manual version = %v", manual["manual_version"])
	}
	tools := map[string]map[string]any{}
	for _, item := range manual["tools"].([]any) {
		tool := item.(map[string]any)
		tools[tool["name"].(string)] = tool
	}
	for _, name := range []string{"callkey_start", "callkey_schedule", "callkey_reschedule", "callkey_join"} {
		refusal, _ := tools[name]["refusal"].(map[string]any)
		if refusal == nil {
			t.Errorf("%s publishes no capacity refusal", name)
			continue
		}
		props := refusal["properties"].(map[string]any)
		for _, field := range []string{"reason", "resource", "alternatives", "fitsNowMinutes", "retryAfterMs"} {
			if props[field] == nil {
				t.Errorf("%s refusal has no %s", name, field)
			}
		}
		if props["retryAfterSeconds"] != nil {
			t.Errorf("%s refusal names retryAfterSeconds, which no agent answer carries", name)
		}
	}
	join := tools["callkey_join"]["outputs"].(map[string]any)["properties"].(map[string]any)
	for _, field := range []string{"resource", "alternatives"} {
		if join[field] == nil {
			t.Errorf("join queue answer has no %s", field)
		}
	}
}
