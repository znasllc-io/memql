package calls

import (
	"encoding/json"
	"reflect"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestPhoneManualKeepsHumanControlsOutAndAgentActionsStrict(t *testing.T) {
	manual := UTCPManual("https://calls.example/_memql/calls/agent")
	require.Equal(t, "2.16.0", manual["manual_version"])
	var tool map[string]any
	for _, raw := range manual["tools"].([]any) {
		candidate := raw.(map[string]any)
		if candidate["name"] == "callkey_phone" {
			tool = candidate
		}
	}
	require.NotNil(t, tool)
	require.Equal(t, dtoSchema(reflect.TypeOf(PhoneResult{})), tool["outputs"])
	inputs := tool["inputs"].(map[string]any)
	require.Equal(t, false, inputs["additionalProperties"])
	request := inputs["properties"].(map[string]any)["request"].(map[string]any)
	variants := request["oneOf"].([]any)
	require.Len(t, variants, 5)
	seen := map[string]bool{}
	for _, raw := range variants {
		variant := raw.(map[string]any)
		require.Equal(t, false, variant["additionalProperties"])
		props := variant["properties"].(map[string]any)
		action := props["action"].(map[string]any)["const"].(string)
		seen[action] = true
		for _, required := range variant["required"].([]string) {
			require.Contains(t, props, required)
		}
	}
	require.Equal(t, map[string]bool{"snapshot": true, "message_send": true, "call_start": true, "call_join": true, "call_end": true}, seen)
	encoded, err := json.Marshal(tool)
	require.NoError(t, err)
	for _, forbidden := range []string{"port_create", "port_submit", "consent_set", `"order"`, `"release"`, "allowAnyPhoneRecipient"} {
		require.NotContains(t, string(encoded), forbidden)
	}
	template := tool["tool_call_template"].(map[string]any)
	require.Equal(t, "https://calls.example/_memql/calls/agent", template["url"])
	require.Equal(t, "Bearer ${CALLKEY_AGENT_TOKEN}", template["auth"].(map[string]any)["api_key"])
}
