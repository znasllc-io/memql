package calls

import "reflect"

func phoneUTCPTool(endpoint string) map[string]any {
	account := map[string]any{"type": "string", "minLength": 1, "maxLength": 128, "pattern": "^[A-Za-z0-9_-]+$"}
	id := map[string]any{"type": "string", "minLength": 1, "maxLength": 128, "pattern": "^[A-Za-z0-9_-]+$"}
	operation := map[string]any{"type": "string", "minLength": 16, "maxLength": 128, "pattern": "^[A-Za-z0-9_-]+$"}
	address := map[string]any{"type": "string", "pattern": "^\\+[1-9][0-9]{7,14}$"}
	variant := func(action string, properties map[string]any, required ...string) map[string]any {
		props := map[string]any{"action": map[string]any{"type": "string", "const": action}, "accountId": account}
		for name, schema := range properties {
			props[name] = schema
		}
		return map[string]any{"type": "object", "properties": props, "required": append([]string{"action", "accountId"}, required...), "additionalProperties": false}
	}
	request := map[string]any{"oneOf": []any{
		variant("snapshot", nil),
		variant("message_send", map[string]any{"numberId": id, "to": address, "text": map[string]any{"type": "string", "maxLength": PhoneMaxMessageBytes}, "mediaUrls": map[string]any{"type": "array", "maxItems": PhoneMaxMediaItems, "uniqueItems": true, "items": map[string]any{"type": "string", "format": "uri", "pattern": "^https://", "maxLength": 2048}}, "idempotencyKey": operation}, "numberId", "to", "text", "idempotencyKey"),
		variant("call_start", map[string]any{"numberId": id, "to": address, "maxMinutes": map[string]any{"type": "integer", "minimum": 1, "maximum": PhoneMaxCallMinutes}, "idempotencyKey": operation}, "numberId", "to", "idempotencyKey"),
		variant("call_join", map[string]any{"callId": id}, "callId"),
		variant("call_end", map[string]any{"callId": id, "idempotencyKey": operation}, "callId", "idempotencyKey"),
	}}
	return map[string]any{
		"name":               "callkey_phone",
		"description":        "Read this Callkey's phone records, or use its separately approved phone_read, phone_message or phone_call authority. Sending needs a recorded opted-in recipient; calls require an exact approved recipient and agents cannot opt in unknown recipients. Reuse the same idempotencyKey and identical details for ambiguous retries. Number purchase/release, consent changes, number search and porting stay with a verified person. Phone audio is microphone-only. Media credentials are short-lived, never stored, and a pass is not proof of an answered or completed call. Phone charges and duration remain bounded by the account, grant, and server's returned limits; no emergency calling or live-delivery claim is implied.",
		"inputs":             map[string]any{"type": "object", "properties": map[string]any{"request": request}, "required": []string{"request"}, "additionalProperties": false},
		"outputs":            dtoSchema(reflect.TypeOf(PhoneResult{})),
		"tool_call_template": map[string]any{"call_template_type": "http", "url": endpoint, "http_method": "POST", "content_type": "application/json", "body_field": "request", "auth": map[string]any{"auth_type": "api_key", "api_key": "Bearer ${CALLKEY_AGENT_TOKEN}", "var_name": "Authorization", "location": "header"}},
	}
}
