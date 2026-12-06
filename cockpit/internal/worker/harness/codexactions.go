package harness

import (
	"encoding/json"
	"net/url"
	"strings"
)

// codexItem is the part of an app-server ThreadItem the recording reads.
// A field a variant does not have decodes as its zero value, which every
// reader below takes as "not reported".
type codexItem struct {
	Type              string               `json:"type"`
	ID                string               `json:"id"`
	Status            string               `json:"status"`
	Command           string               `json:"command"`
	Cwd               string               `json:"cwd"`
	CommandActions    []codexCommandAction `json:"commandActions"`
	AggregatedOutput  *string              `json:"aggregatedOutput"`
	ExitCode          *int                 `json:"exitCode"`
	Changes           json.RawMessage      `json:"changes"`
	Server            string               `json:"server"`
	Tool              string               `json:"tool"`
	Arguments         json.RawMessage      `json:"arguments"`
	Result            json.RawMessage      `json:"result"`
	Error             *codexItemError      `json:"error"`
	Query             string               `json:"query"`
	Action            json.RawMessage      `json:"action"`
	Results           json.RawMessage      `json:"results"`
	ContentItems      json.RawMessage      `json:"contentItems"`
	Success           *bool                `json:"success"`
	Path              string               `json:"path"`
	Prompt            *string              `json:"prompt"`
	ReceiverThreadIDs []string             `json:"receiverThreadIds"`
	DurationMs        *int64               `json:"durationMs"`
	Name              string               `json:"name"`
	Namespace         *string              `json:"namespace"`
	Output            json.RawMessage      `json:"output"`
	RevisedPrompt     *string              `json:"revisedPrompt"`
	Failure           json.RawMessage      `json:"failure"`
}

// codexCommandAction is one entry of Codex's own parse of a command:
// v2 CommandAction on the app-server, ParsedCommand on the fallback. Both
// are tagged by `type`, and both call a read "read" and carry its path.
type codexCommandAction struct {
	Type string `json:"type"`
	Path string `json:"path"`
}

type codexItemError struct {
	Message string `json:"message"`
}

// codexNonCallItems are the ThreadItem types that are not tool calls: the
// conversation itself and the app's own state (v2/ThreadItem.ts, 0.153.4).
//
// Every OTHER type is recorded -- a type this build has never seen as
// `other`, whose effects are unknown -- because the two mistakes do not
// cost the same: an extra `other` only makes a replay fall back to the
// app, while a call missing from the recording is one a replay would skip.
var codexNonCallItems = map[string]bool{
	"userMessage":       true,
	"hookPrompt":        true,
	"agentMessage":      true,
	"plan":              true,
	"reasoning":         true,
	"subAgentActivity":  true,
	"enteredReviewMode": true,
	"exitedReviewMode":  true,
	"contextCompaction": true,
}

// codexItemCall builds the call half of an Action from a ThreadItem, and
// reports false for an item that is not a tool call at all -- the
// assistant's prose, its reasoning, its plan.
func codexItemCall(raw json.RawMessage, workspace string) (Action, codexItem, bool) {
	var it codexItem
	if !decodeTolerant(raw, &it) || it.Type == "" || codexNonCallItems[it.Type] {
		return Action{}, it, false
	}
	a := Action{ID: it.ID, AppTool: it.Type, Cwd: workspace}
	switch it.Type {
	case "commandExecution":
		a.Tool = ActionExec
		a.Command = it.Command
		a.Args = argsOf(map[string]any{"command": it.Command})
		if strings.TrimSpace(it.Cwd) != "" {
			a.Cwd = it.Cwd
		}
		a.Contents = codexReadContents(it.CommandActions, a.Cwd)
	case "fileChange":
		a.Tool = ActionFSWrite
		a.Args = argsOf(map[string]any{"changes": rawOrNull(it.Changes)})
		a.Contents = codexChangeContents(it.Changes, a.Cwd)
	case "dynamicToolCall":
		a.Tool = ActionUTCP
		a.Args = rawOrNull(it.Arguments)
		a.UTCP = &UTCPTarget{Server: "memql", Tool: it.Tool}
	case "webSearch":
		a.Tool = ActionFetch
		a.Args = argsOf(map[string]any{"query": it.Query, "action": rawOrNull(it.Action)})
		a.Query = it.Query
		a.URL = codexActionURL(it.Action)
	case "imageView":
		a.Tool = ActionFSRead
		a.Args = argsOf(map[string]any{"path": it.Path})
		a.Contents = contentFor(ContentRead, it.Path, a.Cwd)
	case "imageGeneration":
		a.Tool = ActionOther
		a.Args = argsOf(map[string]any{"revisedPrompt": it.RevisedPrompt})
	case "collabAgentToolCall":
		a.Tool = ActionAgent
		a.Args = argsOf(map[string]any{"tool": it.Tool, "prompt": it.Prompt, "receiverThreadIds": it.ReceiverThreadIDs})
	case "sleep":
		a.Tool = ActionAgent
		a.Args = argsOf(map[string]any{"durationMs": it.DurationMs})
	case "functionCallOutput":
		a.Tool = ActionOther
		a.Args = argsOf(map[string]any{"name": it.Name, "namespace": it.Namespace})
	default:
		// Not a type this build knows. Its arguments are not known either,
		// so the item itself stands in for them, whole.
		a.Tool = ActionOther
		a.Args = rawOrNull(raw)
	}
	return a, it, true
}

// codexItemFinish writes what a completed item reported onto its call.
//
// ONLY WHAT THE ITEM REPORTED. `completed` is the one status that means
// the call did what it was asked; failed and declined are the two that do
// not, and anything newer is read the same way, because a status this
// build has not heard of is not evidence of success. An item with no
// status at all -- a web search, an image view, a sleep -- reported no
// verdict, and none is recorded. An item with no result reported no
// result: a null there is recorded as absent, never as the digest of
// null, which would give two different searches one identity.
func codexItemFinish(a *Action, it codexItem) {
	var failed *bool
	verdict := func(f bool) { failed = &f }
	statusFailed := it.Status != "completed"
	var result any
	known := false
	value := func(raw json.RawMessage) {
		if v, ok := decodeValue(raw); ok && v != nil {
			result, known = v, true
		}
	}
	switch it.Type {
	case "commandExecution":
		verdict(statusFailed || (it.ExitCode != nil && *it.ExitCode != 0))
		if it.Status == "declined" {
			// The command never ran: an exit code or an output on the item
			// is not a result of it (the fallback reads its events the same
			// way, in codexCoreFinish).
			break
		}
		a.ExitCode = it.ExitCode
		switch {
		case it.AggregatedOutput != nil:
			result, known = *it.AggregatedOutput, true
		case it.ExitCode != nil:
			// A command that ran and printed nothing reports null, and its
			// result is the empty text it produced -- recorded 2026-09-13
			// from a `printf ... > out.txt` that completed with exitCode 0
			// and aggregatedOutput null. One that never ran (declined) has
			// no exit code and so no result.
			result, known = "", true
		}
	case "fileChange", "collabAgentToolCall":
		verdict(statusFailed)
	case "dynamicToolCall":
		verdict(statusFailed || (it.Success != nil && !*it.Success))
		value(it.ContentItems)
	case "imageGeneration":
		switch {
		case !isNull(it.Failure):
			verdict(true)
		case it.Status == "completed":
			verdict(false)
		}
		// The image as the app returned it: digested, never carried.
		value(it.Result)
	case "webSearch":
		value(it.Results)
	case "functionCallOutput":
		value(it.Output)
	}
	a.IsError = failed
	if known {
		a.ResultType, a.ResultDigest = resultShape(result)
	}
	if failed != nil && *failed {
		a.Contents = nil
		return
	}
	// A command whose own parse names exactly one read reported that
	// file's bytes as its output, when it printed the whole file (`cat`)
	// -- and nothing like them when it printed a line of it (`head -1`).
	if it.Type == "commandExecution" && len(a.Contents) == 1 && it.AggregatedOutput != nil {
		a.Contents[0].Seen = []byte(*it.AggregatedOutput)
	}
}

// codexReadContents names the files Codex's own parse of a command says
// it reads. The parse is Codex's, "best-effort" in its own words, and a
// command it could not parse reads nothing here rather than something
// guessed.
func codexReadContents(actions []codexCommandAction, cwd string) []Content {
	var out []Content
	seen := map[string]bool{}
	for _, act := range actions {
		if act.Type != "read" {
			continue
		}
		for _, c := range contentFor(ContentRead, act.Path, cwd) {
			if !seen[c.Path] {
				seen[c.Path] = true
				out = append(out, c)
			}
		}
	}
	return out
}

// codexChangeContents names the files an app-server fileChange touched:
// v2 FileUpdateChange, {path, kind: {type, move_path}, diff}.
func codexChangeContents(raw json.RawMessage, cwd string) []Content {
	var changes []struct {
		Path string `json:"path"`
		Kind struct {
			Type     string `json:"type"`
			MovePath string `json:"move_path"`
		} `json:"kind"`
	}
	if !decodeTolerant(raw, &changes) {
		return nil
	}
	var out []Content
	for _, ch := range changes {
		out = append(out, changeContents(ch.Path, ch.Kind.Type, ch.Kind.MovePath, cwd)...)
	}
	return out
}

// changeContents is one file change as Contents: an add or an update
// writes the file, a delete removes it, and a move is both -- the old path
// is gone and the new one written.
func changeContents(path, kind, movePath, cwd string) []Content {
	switch kind {
	case "delete":
		return contentFor(ContentDelete, path, cwd)
	case "update":
		if strings.TrimSpace(movePath) != "" {
			return append(contentFor(ContentDelete, path, cwd), contentFor(ContentWrite, movePath, cwd)...)
		}
	}
	return contentFor(ContentWrite, path, cwd)
}

// codexActionURL is the page a web-search action opened, when it opened
// one: WebSearchAction's openPage and findInPage carry a url.
func codexActionURL(raw json.RawMessage) string {
	var act struct {
		URL *string `json:"url"`
	}
	if !decodeTolerant(raw, &act) || act.URL == nil {
		return ""
	}
	return *act.URL
}

func codexPath(s string) string {
	s = strings.TrimSpace(s)
	if !strings.HasPrefix(s, "file://") {
		return s
	}
	u, err := url.Parse(s)
	if err != nil || (u.Host != "" && u.Host != "localhost") {
		return ""
	}
	return u.Path
}

func deref(s *string) string {
	if s == nil {
		return ""
	}
	return *s
}

// shellJoin renders an argv as one command line a POSIX shell reads back
// as the same argv.
//
// Only the fallback needs it: its exec events carry the argv as a list,
// where the app-server carries one string and Claude Code's Bash tool is
// handed one. A word made only of characters no shell treats specially
// stays bare, so `bash -lc 'ls -1'` reads the way a person would type it;
// anything else is single-quoted, the one quoting that means the same
// thing in every POSIX shell. FuzzShellJoinRoundTrips holds it to that.
func shellJoin(argv []string) string {
	words := make([]string, len(argv))
	for i, a := range argv {
		words[i] = shellWord(a)
	}
	// The FIRST word is the command, and a shell reads two kinds of bare
	// first word as something else: NAME=value is an assignment that runs
	// nothing, and a reserved word opens its own grammar (`if`, `time`).
	// Quoted, either is only a name.
	if len(argv) > 0 && words[0] == argv[0] && (strings.Contains(argv[0], "=") || shellReserved[argv[0]]) {
		words[0] = "'" + argv[0] + "'"
	}
	return strings.Join(words, " ")
}

// shellReserved are the bare words a shell reads as grammar when they
// open a command: POSIX's, and those bash and zsh add. The ones spelled
// with a character shellSafe rejects -- `!`, `{`, `[[` -- are quoted
// already.
var shellReserved = map[string]bool{
	"case": true, "do": true, "done": true, "elif": true, "else": true,
	"esac": true, "fi": true, "for": true, "if": true, "in": true,
	"then": true, "until": true, "while": true,
	"function": true, "select": true, "time": true, "coproc": true,
	"foreach": true, "end": true, "repeat": true, "nocorrect": true, "noglob": true,
}

func shellWord(s string) string {
	if s == "" {
		return "''"
	}
	// A leading `=` is an expansion in zsh, the default shell on a Mac.
	bare := s[0] != '='
	for _, r := range s {
		if !shellSafe(r) {
			bare = false
			break
		}
	}
	if bare {
		return s
	}
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func shellSafe(r rune) bool {
	switch {
	case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
		return true
	}
	return strings.ContainsRune("-_./=:,+@%", r)
}
