// Goal permissions describe the effects the engine can verify before execution.
// Their authority is the current signed plan on one owner's run. They can never
// be stored or matched as standalone "always" permissions.
package computerpermission

import (
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"

	"github.com/znasllc-io/memql/core/id"
)

const GoalContract = "workerHost.goal_machine_permission"
const GoalVersion = 1
const GoalRead = "goal_read"
const GoalReadDirectory = "goal_directory_read"
const GoalWrite = "goal_write"
const GoalRemove = "goal_remove"
const GoalPWD = "goal_pwd"

// ErrGoalReviewRequired means this owned goal has a signed execution plan
// whose current grants do not cover this request. It must never fall through
// to a broader permission created for older goals.
var ErrGoalReviewRequired = errors.New("machine action requires a revised goal plan")

// Operations whose effects depend on an external program or interactive
// session retain their own explicit, scoped permission in addition to the
// signed goal. They never inherit authority from a description.
var ErrGoalSupplementalRequired = errors.New("this operation needs its own exact permission in the current signed goal")

func SupplementalKind(req Request) string {
	if req.Tool == "workerComputer" {
		return "desktop"
	}
	if req.Tool != "workerHost" {
		return ""
	}
	switch req.Action {
	case "http_fetch":
		return "http"
	case "exec":
		if _, _, _, err := CommandInput(req.Args); err == nil {
			if _, _, _, boundedErr := GoalOperation(req, ""); boundedErr != nil {
				return "exact_command"
			}
		}
	case "fs_write":
		if _, _, _, err := GoalOperation(req, ""); err != nil {
			return "file_write"
		}
	}
	return ""
}

var simpleBasename = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9._-]{0,254}$`)

// GoalOperation derives both the review facts and the machine constraint from
// the concrete worker operation. Model descriptions cannot change the effect.
func GoalOperation(req Request, directory string) (s Scope, operation, description string, err error) {
	s = Scope{Version: Version, Tool: req.Tool, Action: req.Action}
	if req.Tool != "workerHost" {
		return s, "", "", fmt.Errorf("the effects of %s.%s cannot be verified for this plan; use a bounded host operation", req.Tool, req.Action)
	}
	s.ArgsHash, err = Hash(req.Tool, req.Action, req.Args)
	if err != nil {
		return
	}
	p, _ := req.Args["path"].(string)
	switch {
	case ReadAction(req.Action):
		if !CleanAbsolute(p) {
			return s, "", "", fmt.Errorf("a reviewed file read needs an exact absolute path")
		}
		if req.Action == "fs_read" {
			if _, err = ParseReadOptions(req.Args); err != nil {
				return
			}
		} else if len(req.Args) != 1 {
			return s, "", "", fmt.Errorf("file listing and metadata take only the reviewed path")
		}
		s.Kind, s.Directory, operation = GoalRead, p, "read"
		description = map[string]string{"fs_read": "Read this file", "fs_list": "List this directory", "fs_stat": "Read metadata for this path"}[req.Action]
		if directory != "" {
			if !Within(directory, p) {
				return s, "", "", fmt.Errorf("read path must be in the reviewed directory")
			}
			s.Kind, s.Directory, description = GoalReadDirectory, directory, "Read, list and inspect files within this directory"
		}
	case req.Action == "fs_write":
		content, ok := req.Args["content"].(string)
		if directory != "" || !CleanAbsolute(p) || !ok || len(req.Args) != 2 {
			return s, "", "", fmt.Errorf("reviewed file writes require an exact absolute path and content; permission changes and additional options require a different plan")
		}
		s.Kind, s.Directory, operation = GoalWrite, p, "write"
		description = fmt.Sprintf("Create or replace this file with %d bytes (operation fingerprint %.12s); existing content may be lost", len(content), s.ArgsHash)
	case req.Action == "exec":
		s.Command, s.CWD, s.TimeoutSeconds, err = CommandInput(req.Args)
		if err != nil {
			return
		}
		if directory != "" {
			return s, "", "", fmt.Errorf("a command cannot also request directory access")
		}
		if s.Command == "pwd" || s.Command == "/bin/pwd" {
			s.Kind, s.Directory, operation, description = GoalPWD, s.CWD, "read", "Report this working directory"
		} else if name, ok := strings.CutPrefix(s.Command, "/bin/rm -- ./"); ok && simpleBasename.MatchString(name) {
			// No shell syntax, flags, wildcards, recursion or directory traversal.
			// Cockpit runs the literal command from the open, reviewed parent.
			s.Kind, s.Directory, operation, description = GoalRemove, path.Join(s.CWD, name), "delete", "Permanently remove this single file or symbolic link"
		} else {
			return s, "", "", fmt.Errorf("the plan cannot establish the effects of this shell command; use bounded file operations, or /bin/rm -- ./filename in the exact parent directory for a single removal")
		}
	default:
		return s, "", "", fmt.Errorf("the plan cannot establish the effects of workerHost.%s; use a bounded operation or request human guidance", req.Action)
	}
	return
}

func (s Scope) GoalMutates() bool { return s.Kind == GoalWrite || s.Kind == GoalRemove }

func (s Scope) MatchesGoal(req Request) bool {
	if s.RegistrationID == "" || s.MachineID == "" || s.MachineLabel == "" || s.Version != Version || s.Tool != req.Tool || req.MachineID != "" && req.MachineID != s.MachineID {
		return false
	}
	directory := ""
	if s.Kind == GoalReadDirectory {
		directory = s.Directory
	}
	actual, _, _, err := GoalOperation(req, directory)
	if err != nil || actual.Kind != s.Kind || actual.Directory != s.Directory {
		return false
	}
	if s.Kind == GoalReadDirectory {
		return ReadAction(s.Action) && s.Command == ""
	}
	return actual.Action == s.Action && actual.ArgsHash == s.ArgsHash && actual.Command == s.Command && actual.CWD == s.CWD && actual.TimeoutSeconds == s.TimeoutSeconds
}

// A supplemental effect describes the independent gate the plan may request.
// MatchesGoal never recognizes these kinds, even after the plan is signed.
func SupplementalOperation(req Request, kind string) (s Scope, operation, description string, err error) {
	if kind == "" {
		kind = SupplementalKind(req)
	}
	s = Scope{Version: Version, Kind: "separate_" + kind}
	switch kind {
	case "exact_command":
		s.Tool, s.Action = req.Tool, req.Action
		s.Command, s.CWD, s.TimeoutSeconds, err = CommandInput(req.Args)
		if err != nil {
			return
		}
		s.ArgsHash, err = Hash(req.Tool, req.Action, req.Args)
		s.Directory = s.CWD
		operation = "command review"
		description = fmt.Sprintf("Request separate permission for this exact command in %s (%d seconds): %s. Its effects cannot be predicted and may include changing or deleting files", s.CWD, s.TimeoutSeconds, s.Command)
	case "desktop":
		operation, description = "desktop session review", "Request separate permission for an interactive desktop session. Input can modify or delete data in applications"
	case "http":
		operation, description = "HTTP session review", "Request separate permission for HTTP access. External requests can disclose, modify or delete remote data"
	case "file_write":
		operation, description = "file session review", "Request separate permission for a file-writing session. Existing files may be overwritten"
	default:
		return s, "", "", fmt.Errorf("no separately supported permission for this operation")
	}
	return
}

// SameRegistrationID accepts only a fleet registration's bare or canonical
// spelling. A node of another concept with the same suffix is another resource.
func SameRegistrationID(a, b string) bool {
	const concept = "v1:worker:registration"
	normalize := func(v string) string {
		c, short, err := id.ParseNodeId(v)
		if err != nil || short == "" || (c != "" && (c != concept || v != id.BuildNodeId(concept, short))) {
			return ""
		}
		return short
	}
	left := normalize(a)
	return left != "" && left == normalize(b)
}

func (s Scope) MatchesSupplemental(req Request, kind, registration, machine string) bool {
	if kind == "" || s.Version != Version || s.RegistrationID == "" || s.MachineID == "" || (registration != "" && !SameRegistrationID(registration, s.RegistrationID)) || (machine != "" && s.MachineID != machine) {
		return false
	}
	actual, _, _, err := SupplementalOperation(req, kind)
	if err != nil || actual.Kind != s.Kind {
		return false
	}
	if kind == "exact_command" {
		return s.Command == actual.Command && s.CWD == actual.CWD && s.TimeoutSeconds == actual.TimeoutSeconds && s.ArgsHash == actual.ArgsHash && s.Tool == actual.Tool && s.Action == actual.Action
	}
	return true
}
