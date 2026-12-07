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
