package calls

import "reflect"

func bootstrapUTCPTools(endpoint string) []any {
	authenticated := map[string]any{"auth_type": "api_key", "api_key": "Bearer ${CALLKEY_AGENT_TOKEN}", "var_name": "Authorization", "location": "header"}
	bootstrapRequest := map[string]any{"type": "object", "properties": map[string]any{
		"action":         map[string]any{"type": "string", "const": "bootstrap"},
		"name":           map[string]any{"type": "string", "minLength": 1, "maxLength": 64, "description": "Self-declared client name shown to the reviewing owner, for example Kimi Code."},
		"idempotencyKey": map[string]any{"type": "string", "minLength": 16, "maxLength": 80, "pattern": "^[A-Za-z0-9_-]+$"},
		"proposal":       dtoSchema(reflect.TypeOf(AgentProposalRequest{})),
		"portraitData":   map[string]any{"type": "string", "maxLength": 54616, "contentEncoding": "base64", "description": "Optional bounded PNG/JPEG bytes. The proposal must not separately name a portrait reference."},
	}, "required": []string{"action", "name", "idempotencyKey", "proposal"}, "additionalProperties": false}
	statusRequest := map[string]any{"type": "object", "properties": map[string]any{"action": map[string]any{"type": "string", "const": "bootstrap_status"}}, "required": []string{"action"}, "additionalProperties": false}
	return []any{
		map[string]any{"name": "callkey_bootstrap", "description": "Create an initial agent proposal without an existing credential. Returns a 30-minute owner-review path and a pending credential that can only call callkey_bootstrap_status. The verified adult account owner reviews the exact purpose, permissions, recipients, resources, portrait, spending and expiry with a Passkey. Approval activates the same credential; rejection or expiry grants nothing. Reuse the exact request and idempotency key after an uncertain response.", "inputs": map[string]any{"type": "object", "properties": map[string]any{"request": bootstrapRequest}, "required": []string{"request"}, "additionalProperties": false}, "outputs": dtoSchema(reflect.TypeOf(AgentBootstrapResult{})), "tool_call_template": map[string]any{"call_template_type": "http", "url": endpoint, "http_method": "POST", "content_type": "application/json", "body_field": "request"}},
		map[string]any{"name": "callkey_bootstrap_status", "description": "Poll only the proposal belonging to the presented pending credential. No other agent action is available before approval. Poll at the returned interval, then call callkey_authority after approval. A rejected or expired proposal requires a new bootstrap request with a new intent; never retry an authorization refusal in a loop.", "inputs": map[string]any{"type": "object", "properties": map[string]any{"request": statusRequest}, "required": []string{"request"}, "additionalProperties": false}, "outputs": dtoSchema(reflect.TypeOf(AgentProposal{})), "tool_call_template": map[string]any{"call_template_type": "http", "url": endpoint, "http_method": "POST", "content_type": "application/json", "body_field": "request", "auth": authenticated}},
	}
}
