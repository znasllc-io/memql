package work

import "testing"

func TestGoalProposalRequiresSpecificNonSecretArguments(t *testing.T) {
	for _, p := range []GoalProposal{
		{Operation: "mutation", Target: "todos.deleteTask", Identifiers: map[string]string{"taskId": "task-32"}},
		{Operation: "deleteFile", Target: "/Users/sam/data/expired.txt"},
	} {
		if !p.Valid() {
			t.Errorf("expected proposal: %#v", p)
		}
	}
	for _, p := range []GoalProposal{
		{Operation: "mutation", Target: "deleteTask", Identifiers: map[string]string{"taskId": "task-32"}},
		{Operation: "mutation", Target: "todos.deleteTask", Identifiers: map[string]string{"taskId": "*"}},
		{Operation: "builtin", Target: "auth.rotate", Identifiers: map[string]string{"credentialId": "private"}},
		{Operation: "readFile", Target: "/Users/sam/*"},
		{Operation: "deleteFile", Target: "/Users/sam/$file", Identifiers: map[string]string{"content": "secret"}},
		{Operation: "exec", Target: "/Users/sam/tmp"},
	} {
		if p.Valid() {
			t.Errorf("unexpected proposal: %#v", p)
		}
	}
	p := GoalProposal{Operation: "deleteFile", Target: "/Users/sam/tmp/file.log"}
	op := p.MachineOperation()
	if op == nil || op["args"].(map[string]any)["cmd"] != "/bin/rm -- ./file.log" {
		t.Fatal(op)
	}
	p.Target = "/Users/sam/tmp/list;others"
	if op := p.MachineOperation(); op != nil {
		t.Fatal("cannot bind this file name to a machine removal", op)
	}
}
