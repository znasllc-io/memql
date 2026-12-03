package work

import (
	"path"
	"regexp"
	"strings"
	"unicode"

	permission "github.com/znasllc-io/memql/core/computerpermission"
)

// GoalProposal is a planning hint from triage. Only native template inspection
// can turn one into a reviewed effect. Arbitrary commands and payloads never
// enter the journal or the review from a planning suggestion.
type GoalProposal struct {
	Operation   string            `json:"operation"`
	Target      string            `json:"target"`
	Identifiers map[string]string `json:"identifiers,omitempty"`
}

var qualifiedGoalTarget = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]*(\.[a-zA-Z][a-zA-Z0-9_]*)+$`)
var goalIDKey = regexp.MustCompile(`^(id|[a-z][a-zA-Z0-9]*Id)$`)
var goalIDValue = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/-]{0,199}$`)

func (p GoalProposal) Valid() bool {
	if p.Operation == "mutation" || p.Operation == "builtin" {
		if len(p.Target) > 200 || !qualifiedGoalTarget.MatchString(p.Target) || len(p.Identifiers) == 0 || len(p.Identifiers) > 8 {
			return false
		}
		for key, id := range p.Identifiers {
			k := strings.ToLower(key)
			if !goalIDKey.MatchString(key) || !goalIDValue.MatchString(id) || strings.Contains(k, "secret") || strings.Contains(k, "credential") || strings.Contains(k, "token") || strings.Contains(k, "password") {
				return false
			}
		}
		return true
	}
	if len(p.Identifiers) != 0 || !permission.CleanAbsolute(p.Target) || len(p.Target) > 1024 || strings.ContainsAny(p.Target, "*?[]") || strings.ContainsFunc(p.Target, unicode.IsControl) {
		return false
	}
	switch p.Operation {
	case "readFile", "listDirectory", "inspectPath", "deleteFile":
		return true
	default:
		return false
	}
}

// MachineOperation derives an operation from an exact path. Check it against
// the same constrained native contract that runs on the enrolled machine.
func (p GoalProposal) MachineOperation() map[string]any {
	if !p.Valid() {
		return nil
	}
	action := map[string]string{"readFile": "fs_read", "listDirectory": "fs_list", "inspectPath": "fs_stat", "deleteFile": "exec"}[p.Operation]
	if action == "" {
		return nil
	}
	args := map[string]any{"path": p.Target}
	if p.Operation == "deleteFile" {
		args = map[string]any{"cmd": "/bin/rm -- ./" + path.Base(p.Target), "cwd": path.Dir(p.Target)}
	}
	req := permission.Request{Tool: "workerHost", Action: action, Args: args}
	if _, _, _, err := permission.GoalOperation(req, ""); err != nil {
		return nil
	}
	return map[string]any{"tool": req.Tool, "action": req.Action, "args": req.Args}
}
