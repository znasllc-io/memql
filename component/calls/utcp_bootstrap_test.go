package calls

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestBootstrapManualSeparatesCreationFromPendingCredential(t *testing.T) {
	manual := UTCPManual("https://calls.example/_memql/calls/agent")
	require.Equal(t, "2.16.0", manual["manual_version"])
	tools := manual["tools"].([]any)
	require.Len(t, tools, 91)
	byName := map[string]map[string]any{}
	for _, raw := range tools {
		tool := raw.(map[string]any)
		byName[tool["name"].(string)] = tool
	}
	create := byName["callkey_bootstrap"]
	status := byName["callkey_bootstrap_status"]
	require.NotNil(t, create)
	require.NotNil(t, status)
	createTemplate := create["tool_call_template"].(map[string]any)
	statusTemplate := status["tool_call_template"].(map[string]any)
	require.NotContains(t, createTemplate, "auth")
	require.Equal(t, "Bearer ${CALLKEY_AGENT_TOKEN}", statusTemplate["auth"].(map[string]any)["api_key"])
	require.NotEmpty(t, create["outputs"].(map[string]any)["properties"])
	require.NotEmpty(t, status["outputs"].(map[string]any)["properties"])
}
