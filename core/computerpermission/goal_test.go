package computerpermission

import "testing"

func TestGoalOperationKeepsExactEffectsDistinct(t *testing.T) {
	req := Request{Tool: "workerHost", Action: "fs_write", MachineID: "laptop", Args: map[string]any{"path": "/work/draft", "content": "reviewed"}}
	s, op, _, err := GoalOperation(req, "")
	if err != nil || op != "write" || !s.GoalMutates() {
		t.Fatal(s, err)
	}
	s.MachineID, s.RegistrationID, s.MachineLabel = "laptop", "registration", "My laptop"
	if !s.MatchesGoal(req) {
		t.Fatal("reviewed write did not match")
	}
	for _, other := range []Request{
		{Tool: req.Tool, Action: req.Action, MachineID: "another", Args: req.Args},
		{Tool: req.Tool, Action: req.Action, Args: map[string]any{"path": "/work/draft", "content": "different"}},
		{Tool: req.Tool, Action: req.Action, Args: map[string]any{"path": "/work/other", "content": "reviewed"}},
		{Tool: req.Tool, Action: req.Action, Args: map[string]any{"path": "/work/draft", "content": "reviewed", "mode": "0755"}},
	} {
		if s.MatchesGoal(other) {
			t.Fatalf("signed write widened to %+v", other)
		}
	}
	if s.Matches(req, "always") {
		t.Fatal("goal scope became a standing permission")
	}
}

func TestGoalDeletionRequiresOneLiteralTarget(t *testing.T) {
	req := Request{Tool: "workerHost", Action: "exec", Args: map[string]any{"cmd": "/bin/rm -- ./obsolete.txt", "cwd": "/work"}}
	s, op, _, err := GoalOperation(req, "")
	if err != nil || op != "delete" || !s.GoalMutates() || s.Directory != "/work/obsolete.txt" {
		t.Fatal(s, op, err)
	}
	for _, cmd := range []string{"rm -rf *", "/bin/rm -- ./a ./b", "/bin/rm -- ./a;touch x", "/bin/rm -- ./a/b", "/bin/rm -- ./../x", "/bin/rm -- ./$TARGET", "python script.py"} {
		req.Args["cmd"] = cmd
		if _, _, _, err := GoalOperation(req, ""); err == nil {
			t.Fatalf("accepted %q", cmd)
		}
	}
}
func TestGoalDirectoryReadUsesReviewedBoundary(t *testing.T) {
	req := Request{Tool: "workerHost", Action: "fs_list", Args: map[string]any{"path": "/work"}}
	s, _, _, err := GoalOperation(req, "/work")
	if err != nil {
		t.Fatal(err)
	}
	s.MachineID, s.MachineLabel, s.RegistrationID = "id", "machine", "registration"
	for p, want := range map[string]bool{"/work/file": true, "/work-other/file": false, "/work/../other": false} {
		req.Action = "fs_read"
		req.Args = map[string]any{"path": p}
		if got := s.MatchesGoal(req); got != want {
			t.Fatalf("%s: %v", p, got)
		}
	}
	req.Action = "fs_write"
	req.Args = map[string]any{"path": "/work/file", "content": "x"}
	if s.MatchesGoal(req) {
		t.Fatal("directory read allowed a write")
	}
}

func TestGoalMachineRegistrationIdentity(t *testing.T) {
	if !SameRegistrationID("m", "v1:worker:registration:m") || !SameRegistrationID("m", "m") {
		t.Fatal("lost legitimate registration spelling")
	}
	for _, other := range []string{"", "other", "v1:identity:user:m", "v2:worker:registration:m", "fake:v1:worker:registration:m", "alias:m"} {
		if SameRegistrationID("m", other) {
			t.Fatalf("accepted unrelated registration %q", other)
		}
	}
}
