package common

// UnexecutedWorkToolResult pairs a proposed native tool call before it starts.
// Checkpoint readers use this exact protocol marker; it is not an effect receipt.
const UnexecutedWorkToolResult = "Not executed before the saved checkpoint. Inspect recorded results and any human answer before continuing."

// A batch may contain calls after the question. Record them as unexecuted so
// every tool-call ID has a result and a resumed model can plan the remaining work.
func ClosePendingWorkCalls(messages []ChatMessage) []ChatMessage {
	out := append([]ChatMessage(nil), messages...)
	answered := map[string]bool{}
	for _, m := range out {
		if m.Role == "tool" {
			answered[m.ToolCallId] = true
		}
	}
	for _, m := range messages {
		for _, c := range m.ToolCalls {
			if !answered[c.ID] {
				out = append(out, ChatMessage{Role: "tool", Name: c.Name, ToolCallId: c.ID, Content: UnexecutedWorkToolResult})
				answered[c.ID] = true
			}
		}
	}
	return out
}
