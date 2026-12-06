package utcp

import (
	"context"
	"testing"
)

func TestUTCPManualHasDirectNativeTemplate(t *testing.T) {
	srv := NewServer(nil, "memql", "1", newFakeEngine(), Config{ActingUser: "reader", ActingRole: "reader", Tier: TierSealed})
	manual, err := srv.Manual(context.Background(), "https://example.org")
	if err != nil {
		t.Fatal(err)
	}
	if manual["utcp_version"] != "1.1.0" || manual["manual_version"] == nil {
		t.Fatal(manual)
	}
	for _, tool := range manual["tools"].([]map[string]any) {
		if tool["name"] == "define" {
			t.Fatal("sealed reader offered define")
		}
		template := tool["tool_call_template"].(map[string]any)
		if template["url"] != "https://example.org/utcp/tools/"+tool["name"].(string) || template["http_method"] != "POST" || template["body_field"] != "request" || tool["inputs"] == nil || template["auth"] == nil {
			t.Fatal(tool)
		}
	}
}
