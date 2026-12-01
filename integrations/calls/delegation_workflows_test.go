package calls

import (
	callrules "github.com/znasllc-io/memql/component/calls"
	"testing"
)

func TestAgentRequestScopeRejectsMissingAndMixedEnvelopes(t *testing.T) {
	for _, r := range []callrules.AgentRequest{
		{Action: "invite"}, {Action: "workflow"}, {Action: "resource"},
		{Action: "invite", Invitation: &callrules.InviteRequest{}, Workflow: &callrules.WorkflowRequest{Action: "snapshot"}},
		{Action: "workflow", Workflow: &callrules.WorkflowRequest{Action: "start"}, Resource: &callrules.ResourceRequest{Action: "start"}},
	} {
		if got := agentRequestScope(r); got != "" {
			t.Fatalf("unbounded or incomplete envelope accepted: %s", r.Action)
		}
	}
	if agentRequestScope(callrules.AgentRequest{Action: "invite", Invitation: &callrules.InviteRequest{}}) != "invite" {
		t.Fatal("valid explicit invitation envelope rejected")
	}
}

// TestAgentTranscriptScopeCarriesOnlyItsOwnFields: decision 3 of the transcripts design. The
// transcript action needs the transcripts scope and its history entry id; a history entry id
// or a cursor on any other action is malformed, whatever envelope it rides in.
func TestAgentTranscriptScopeCarriesOnlyItsOwnFields(t *testing.T) {
	if got := agentRequestScope(callrules.AgentRequest{Action: "transcript", ID: "entry"}); got != "transcripts" {
		t.Fatalf("the transcript action asked %q, not the transcripts scope", got)
	}
	if got := agentRequestScope(callrules.AgentRequest{Action: "transcript", ID: "entry", Cursor: "201"}); got != "transcripts" {
		t.Fatalf("a cursor changed the transcript action's scope to %q", got)
	}
	for _, r := range []callrules.AgentRequest{
		{Action: "transcript"},
		{Action: "transcript", Cursor: "201"},
		{Action: "history", ID: "entry"},
		{Action: "rename", Cursor: "1"},
		{Action: "message", Message: &callrules.MessageRequest{}, ID: "entry"},
		{Action: "workflow", Workflow: &callrules.WorkflowRequest{Action: "snapshot"}, Cursor: "1"},
		{Action: "invite", Invitation: &callrules.InviteRequest{}, ID: "entry"},
	} {
		if got := agentRequestScope(r); got != "" {
			t.Fatalf("%+v was given the scope %q", r, got)
		}
	}
}
