package harness

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"sync"
)

const (
	claudeReadBufBytes = 64 << 10

	// claudeMaxEventBytes caps ONE logical line before the client gives
	// up on parsing it and streams it out as stdout instead.
	//
	// It exists because nothing bounds what an app prints on a line: a
	// tool_result carrying a large file arrives as a single JSON object
	// with no newline in it, and a client that accumulates until the
	// newline is an out-of-memory kill on somebody's laptop. The value
	// mirrors appsession/process.go's maxLineBytes so the two readers
	// give up at the same size rather than at two sizes nobody wrote
	// down. Over it the bytes are still DELIVERED (as stdout, in
	// pieces); only the parse is abandoned.
	claudeMaxEventBytes = 1 << 20

	// claudeStderrKeepBytes is how much of the tail of stderr is held to
	// explain a failed turn. Claude Code puts the actionable sentence
	// there and nowhere else -- a bad --resume id prints "No
	// conversation found with session ID: ..." on stderr while stdout
	// carries only a machine-readable result event -- so an error that
	// named the exit code alone would send an operator hunting.
	claudeStderrKeepBytes = 4 << 10
)

// Claude Code stream-json event types, as claude 2.1.263 emits them
// under `-p --output-format stream-json --verbose` (verified
// 2026-09-07). Anything not named here is structure this client does
// not interpret and forwards whole; the set is open on purpose, because
// Claude Code adds event types between releases and a client that
// dropped what it did not recognise would go quiet on the new ones.
const (
	claudeTypeAssistant = "assistant"
	claudeTypeUser      = "user"
	claudeTypeResult    = "result"
	// claudeTypeSystem with subtype init opens every turn and names the
	// model the session runs on (2.1.270: `"model":"claude-haiku-4-5-..."`)
	// and the working directory it runs in, which the recording uses.
	claudeTypeSystem  = "system"
	claudeSubtypeInit = "init"
	// claudeTypeRateLimit is the app's own report of its plan's limits, and
	// claudeErrorAuthFailed the word an assistant event carries when the login
	// was refused (both as 2.1.304 printed them).
	claudeTypeRateLimit   = "rate_limit_event"
	claudeErrorAuthFailed = "authentication_failed"
)

// Content block types inside an assistant or user message. The last two
// are the recording's (claudeactions.go): a call, and its result.
const (
	claudeBlockText       = "text"
	claudeBlockThinking   = "thinking"
	claudeBlockToolUse    = "tool_use"
	claudeBlockToolResult = "tool_result"
)

// claudeHeadless is the Harness for `claude -p`.
//
// The struct holds a SESSION, not a process: the spec every turn forks
// from, and the app's own session id as it currently stands. A turn's
// mutable state lives in claudeTurn instead, so two turns cannot see
// each other's half-parsed stream.
type claudeHeadless struct {
	mu   sync.Mutex
	spec Spec
	// knobs are the session's level as this app spells it, settled once in
	// Start and passed to every turn's process -- a resumed turn included,
	// because each turn is a fresh process that knows only its own argv.
	knobs   Knobs
	ref     string
	started bool
	closed  bool
	running bool
	// rec is the session's recording. It outlives every turn's process,
	// because the action seq runs across the whole session.
	rec *recording
}

// Name implements Harness.
func (h *claudeHeadless) Name() string { return HarnessClaudeHeadless }

// Start records the spec. It forks NOTHING, because a turn is a process
// and there is no turn yet.
//
// It therefore does not check that Spec.Binary exists, and that is a
// decision rather than an omission. A probe here would be a DIFFERENT
// check from the one that matters: the launcher owns process creation
// and its environment, so a binary this package can resolve is not
// necessarily one the launcher can, nor the other way round -- and a
// Start that answered either way would still have to be re-answered at
// the first Turn. So the honest report is the one the first Turn makes,
// which carries the app's real exit status and its own stderr. What
// Start does refuse is the pair of programming errors that would
// otherwise surface far from their cause: a nil Launch (a nil-pointer
// panic inside the first turn, or worse, a silent fall back to forking
// outside the app-session supervisor) and an empty Binary (an argv[0]
// of "" that the launcher reports as a mysterious exec failure).
//
// Workspace is deliberately NOT re-validated. The session runner
// resolves and refuses it before it ever builds a Spec -- absolute,
// existing, and past this machine's own policy check -- and a second
// copy of that rule here would be a second place to keep in step with
// it.
func (h *claudeHeadless) Start(_ context.Context, spec Spec) error {
	if spec.Launch == nil {
		return errors.New("harness: claude-headless was given no Launch function; " +
			"every process must come from the app-session supervisor")
	}
	if strings.TrimSpace(spec.Binary) == "" {
		return errors.New("harness: claude-headless was given no binary to run")
	}
	// The level is settled here rather than at the first turn, so a level
	// this app cannot run at fails while the session is still starting --
	// before a process, and before a turn that would read as a bad prompt.
	knobs, err := spec.knobs(HarnessClaudeHeadless)
	if err != nil {
		return fmt.Errorf("harness: claude-headless: %w", err)
	}

	h.mu.Lock()
	defer h.mu.Unlock()
	h.spec = spec
	h.knobs = knobs
	h.ref = strings.TrimSpace(spec.ResumeRef)
	h.rec = newRecording()
	h.started = true
	h.closed = false
	return nil
}

// Close releases nothing, because between turns this harness holds
// nothing: no process, no pipe, no file. It still latches, so that a
// follow-up arriving after the session ended is REFUSED rather than
// quietly starting an agent on somebody's machine with nobody left
// watching it.
func (h *claudeHeadless) Close() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.closed = true
	return nil
}

// Turn runs one prompt to completion in its own process.
//
// A turn that ran and failed still returns what it gathered: the real
// exit code, the session ref so the conversation stays resumable, and
// whatever the result event managed to say. The error names what
// failed.
//
// Turns are refused rather than queued while one is in flight. Two
// processes resuming a single Claude Code session id both append to the
// one transcript on disk and neither sees the other's turn, so a
// concurrent follow-up would not be a slow answer -- it would be a
// conversation that silently forgot half of itself.
func (h *claudeHeadless) Turn(ctx context.Context, prompt string, sink Sink) (TurnResult, error) {
	h.mu.Lock()
	spec, knobs, ref, started, closed, running, rec := h.spec, h.knobs, h.ref, h.started, h.closed, h.running, h.rec
	if started && !closed && !running {
		h.running = true
	}
	h.mu.Unlock()

	switch {
	case !started:
		return TurnResult{ExitCode: -1}, errors.New("harness: claude-headless was asked for a turn before Start")
	case closed:
		return TurnResult{ExitCode: -1, AppSessionRef: ref},
			errors.New("harness: claude-headless was asked for a turn after Close; the session is over")
	case running:
		return TurnResult{ExitCode: -1, AppSessionRef: ref},
			errors.New("harness: claude-headless is already running a turn; a session's turns are a sequence")
	}
	defer func() {
		h.mu.Lock()
		h.running = false
		h.mu.Unlock()
	}()
	rec.startTurn()
	if spec.Tools == nil || spec.InferenceOnly {
		return h.nativeTurn(ctx, spec, knobs, ref, prompt, sink, rec, false)
	}
	if spec.ResponseSchema != "" {
		wrapped, err := json.Marshal(map[string]any{"anyOf": []any{json.RawMessage(spec.ResponseSchema), map[string]any{"type": "object", "properties": map[string]any{"memql_utcp": map[string]string{"type": "string"}, "arguments": map[string]string{"type": "object"}}, "required": []string{"memql_utcp", "arguments"}, "additionalProperties": false}}})
		if err != nil {
			return TurnResult{}, err
		}
		spec.ResponseSchema = string(wrapped)
	}
	mediaInput := false
	total := Usage{Known: true}
	for round := 0; ; round++ {
		res, err := h.nativeTurn(ctx, spec, knobs, ref, prompt, sink, rec, mediaInput)
		total.InputTokens += res.Usage.InputTokens
		total.OutputTokens += res.Usage.OutputTokens
		total.CostUSD += res.Usage.CostUSD
		total.Known = total.Known && res.Usage.Known
		res.Usage = total
		if err != nil {
			return res, err
		}
		raw := res.ResultJSON
		if len(raw) == 0 {
			raw = []byte(res.Text)
		}
		var call struct {
			Name      string          `json:"memql_utcp"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if json.Unmarshal(raw, &call) != nil || call.Name == "" {
			return res, nil
		}
		res.ResultJSON = nil
		if round >= 32 {
			return res, errors.New("Claude reached the UTCP call limit for this turn")
		}
		if res.AppSessionRef == "" {
			return res, errors.New("Claude returned a tool request without a resumable session")
		}
		ref = res.AppSessionRef
		result, callErr := spec.Tools.Call(ctx, call.Name, call.Arguments)
		failed := callErr != nil
		id := fmt.Sprintf("utcp-%d-%d", rec.turn, round)
		action := Action{ID: id, Tool: ActionUTCP, AppTool: "utcp", Args: call.Arguments, Cwd: spec.Workspace, UTCP: &UTCPTarget{Server: "memql", Tool: call.Name}, IsError: &failed}
		var value any
		if callErr != nil {
			value = callErr.Error()
		} else {
			_ = json.Unmarshal(result, &value)
		}
		action.ResultType, action.ResultDigest = resultShape(value)
		if sink != nil {
			rec.mu.Lock()
			action = rec.stamp(action)
			rec.mu.Unlock()
			sink.Record(action)
		}
		if callErr != nil {
			return res, callErr
		}
		prompt, mediaInput = claudeToolResult(call.Name, result)
	}
}

func (h *claudeHeadless) nativeTurn(ctx context.Context, spec Spec, knobs Knobs, ref, prompt string, sink Sink, rec *recording, mediaInput bool) (TurnResult, error) {

	argv := claudeArgv(spec, knobs, ref)
	if mediaInput {
		for i, flag := range argv {
			if flag == "--input-format" {
				argv[i+1] = "stream-json"
				break
			}
		}
	}
	proc, err := spec.Launch(ctx, spec.Workspace, argv, claudeEnv(spec.Env), true)
	if err != nil {
		return TurnResult{ExitCode: -1, AppSessionRef: ref},
			fmt.Errorf("harness: could not start %s: %w", spec.Binary, err)
	}

	turn := &claudeTurn{sink: sink, rec: rec, cwd: spec.Workspace, inferenceOnly: spec.InferenceOnly}

	// The context is watched here as well as by the launcher because
	// Process.Terminate is the seam that stops the whole process GROUP.
	// A claude turn spawns tools which spawn compilers; a cancel that
	// reaped only the direct child would leave those running with
	// nothing watching them.
	watchDone := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			proc.Terminate()
		case <-watchDone:
		}
	}()

	// Text stdin carries one complete prompt, then EOF. Putting the prompt in
	// argv can exceed the host's per-argument exec limit before Claude starts.
	// This private pipe is not an interactive engine-input channel. Drain both
	// outputs while writing so a child that prints before reading cannot
	// deadlock on full pipes. A failed delivery stops the supervised group;
	// never retry a partial prompt as a second turn or accept its answer.
	inputDone := make(chan error, 1)
	go func() {
		err := writeClaudePrompt(proc.Stdin(), prompt)
		if err != nil {
			proc.Terminate()
		}
		inputDone <- err
	}()

	var pumps sync.WaitGroup
	pumps.Add(1)
	go func() {
		defer pumps.Done()
		turn.pumpStderr(proc.Stderr())
	}()
	turn.pumpStdout(proc.Stdout())
	pumps.Wait()

	// A call begun in this turn and never answered never will be: the next
	// turn is a new process with no memory of this one's ids. It is
	// recorded as incomplete rather than dropped (recording.flush).
	for _, a := range rec.flush() {
		turn.record(a)
	}

	waitErr := proc.Wait()
	inputErr := <-inputDone
	close(watchDone)

	code := proc.ExitCode()
	res := TurnResult{ExitCode: code, AppSessionRef: turn.sessionID}
	if res.AppSessionRef == "" {
		res.AppSessionRef = ref
	}
	h.rememberRef(res.AppSessionRef)

	ev := turn.result
	if ev != nil {
		res.Text = ev.Result
		res.Usage = ev.usage()
	}
	// What the app says served this turn -- for a failed turn too, since a
	// run that spent tokens on a model before it failed still ran on it.
	// Effort is left empty on purpose: Claude Code states none anywhere in
	// its stream (2.1.270), so the only value that could go here is the
	// --effort this client passed, and a request is not a report.
	res.Model = turn.servedModel()
	res.Readiness = turn.readiness()

	// A turn stopped because MemQL's server could not serve it failed for
	// THAT reason, whatever status the stopped process exited with: the
	// signal is this client's doing, and naming it would send an operator
	// looking for a crash.

	// The exit status is the first question -- but a failed turn can still
	// carry the structured answer the schema asked for, and it goes back
	// beside the failure rather than being dropped with it: Claude Code can
	// answer and still exit non-zero, and AppSessionEnd keeps result_json
	// apart from the error precisely so the one readable part of such a run
	// survives. structured() accepts only a JSON object or array, so an
	// error message in `result` is never mistaken for one.
	ctxErr := ctx.Err()
	if inputErr != nil || ctxErr != nil || code != 0 || waitErr != nil || (ev != nil && ev.IsError) {
		if ev != nil && strings.TrimSpace(spec.ResponseSchema) != "" {
			if structured, ok := ev.structured(); ok {
				res.ResultJSON = structured
			}
		}
		if ctxErr != nil {
			return res, fmt.Errorf("harness: claude-headless turn stopped: %w", ctxErr)
		}
		if inputErr != nil {
			return res, fmt.Errorf("harness: could not deliver the complete Claude prompt: %w", inputErr)
		}
		return res, turn.failure(spec, code, waitErr)
	}
	if ev == nil {
		return res, fmt.Errorf("harness: the %s turn ended with status 0 but printed no result event, "+
			"so nothing is known about what it answered or spent", spec.Binary)
	}
	if strings.TrimSpace(spec.ResponseSchema) == "" {
		return res, nil
	}
	structured, ok := ev.structured()
	if !ok {
		return res, ErrNoStructuredResult
	}
	res.ResultJSON = structured
	return res, nil
}

// rememberRef carries the app's session id into the next turn.
func (h *claudeHeadless) rememberRef(ref string) {
	if strings.TrimSpace(ref) == "" {
		return
	}
	h.mu.Lock()
	h.ref = ref
	h.mu.Unlock()
}

// writeClaudePrompt owns this turn's finite input. Closing even on failure
// makes EOF explicit; a short write or failed close is not a delivered prompt.
// The supervisor's group termination unblocks a write during cancellation.
func writeClaudePrompt(stdin io.WriteCloser, prompt string) error {
	if stdin == nil {
		return errors.New("the supervised process has no prompt pipe")
	}
	n, err := io.WriteString(stdin, prompt)
	if err == nil && n != len(prompt) {
		err = io.ErrShortWrite
	}
	return errors.Join(err, stdin.Close())
}

func claudeArgv(spec Spec, knobs Knobs, ref string) []string {
	argv := []string{spec.Binary, "-p", "--input-format", "text", "--output-format", "stream-json", "--verbose"}
	if knobs.Model != "" {
		argv = append(argv, "--model", knobs.Model)
	}
	if knobs.Effort != "" {
		argv = append(argv, "--effort", knobs.Effort)
	}
	if spec.InferenceOnly {
		argv = append(argv, "--tools", "", "--strict-mcp-config", "--include-partial-messages", "--system-prompt", "Follow the supplied prompt and return its requested answer.")
	} else {
		argv = append(argv, claudeGrantArgs(spec.DenyPaths)...)
		if spec.Tools != nil {
			tools, _ := json.Marshal(spec.Tools.Tools())
			argv = append(argv, "--append-system-prompt", "The worker hosts the following authenticated UTCP tools. To call one, return a single JSON object with memql_utcp set to the tool name and arguments set to its input object. Resume with the result supplied by the worker. Otherwise return the requested final answer.\n"+string(tools))
		}
	}
	if r := strings.TrimSpace(ref); r != "" {
		argv = append(argv, "--resume", r)
	}
	// A schema the caller did not ask for changes what the app says, so
	// the flag appears only when Spec carries one.
	if schema := strings.TrimSpace(spec.ResponseSchema); schema != "" {
		argv = append(argv, "--json-schema", schema)
	}
	return append(argv, "--")
}

// claudeGrantArgs confines native tools to the session workspace. UTCP calls execute in the host.
func claudeGrantArgs(deny []string) []string {
	args := []string{
		"--setting-sources=",
		"--strict-mcp-config",
		"--permission-mode", "dontAsk",
		"--allowedTools", "Edit(/**) Read(/**)",
	}
	if rules := claudeDenyRules(deny); rules != "" {
		args = append(args, "--disallowedTools", rules)
	}
	return append(args, "--settings", claudeSandboxSettings(deny))
}

// claudeDenyRules is the file tools' half of the deny list: a Read and an
// Edit rule for every path, space-separated as --disallowedTools takes them.
//
// `//` is an absolute path in a rule (a single `/` would be the working
// directory). The path is written BARE, not as `path/**`: a rule matches the
// way a gitignore entry does, so a directory's rule covers everything under
// it and a file's covers the file -- and a glob rule is what the Linux
// sandbox cannot use (it merges these rules into its own lists, and skips or
// expands a glob there).
//
// A path the rule syntax would misread gets NO rule rather than a wrong
// one: a parenthesis ends the rule early (Claude Code splits the list on
// spaces and commas outside parentheses, 2.1.283), and a glob character
// matches more or less than the path. Such a path is still denied to every
// shell command by the sandbox's own list, which is JSON and carries any
// path whole; that the file tools could reach it depends on the workspace
// overlapping it, which the session refuses.
func claudeDenyRules(deny []string) string {
	var rules []string
	for _, path := range deny {
		if !strings.HasPrefix(path, "/") || strings.ContainsAny(path, "()*?[]\\") {
			continue
		}
		rules = append(rules, "Read(/"+path+")", "Edit(/"+path+")")
	}
	return strings.Join(rules, " ")
}

func claudeSandboxSettings(deny []string) string {
	type filesystem struct {
		DenyRead  []string `json:"denyRead"`
		DenyWrite []string `json:"denyWrite"`
	}
	type sandbox struct {
		Enabled                  bool        `json:"enabled"`
		FailIfUnavailable        bool        `json:"failIfUnavailable"`
		AutoAllowBashIfSandboxed bool        `json:"autoAllowBashIfSandboxed"`
		AllowUnsandboxedCommands bool        `json:"allowUnsandboxedCommands"`
		Filesystem               *filesystem `json:"filesystem,omitempty"`
	}
	sb := sandbox{Enabled: true, FailIfUnavailable: true, AutoAllowBashIfSandboxed: true}
	if len(deny) > 0 {
		sb.Filesystem = &filesystem{DenyRead: deny, DenyWrite: deny}
	}
	// Strings and booleans only, which Marshal cannot fail on.
	body, _ := json.Marshal(struct {
		Sandbox sandbox `json:"sandbox"`
	}{sb})
	return string(body)
}

const claudeCertStoreEnv = "CLAUDE_CODE_CERT_STORE=bundled,system"

// claudeEnv is the environment one turn's process adds to the worker's:
// the session's own entries, then the pinned certificate store.
func claudeEnv(env []string) []string {
	return append(append([]string(nil), env...), claudeCertStoreEnv)
}

// claudeTurn is one turn's mutable state.
//
// Only sinkMu is a mutex, and it guards the Sink alone: two goroutines
// (stdout and stderr) call it, and interleaving two chunks would
// scramble a transcript a person reads. Everything else here is written
// by exactly one goroutine and read only after both have been joined,
// which is a cheaper guarantee than a lock and a stricter one than a
// comment.
type claudeTurn struct {
	inferenceOnly bool
	sink          Sink
	sinkMu        sync.Mutex
	// rec is the session's recording, shared by every turn.
	rec *recording

	// Written by the stdout pump only.
	sessionID string
	result    *claudeResultEvent
	// initModel is the model the turn's init event says the session runs
	// on. It is not a report on its own -- it is a setting, printed before
	// anything has run -- and servedModel uses it only to pick the
	// session's own model out of a result that names several.
	initModel string
	// cwd is the working directory every call this turn makes is recorded
	// in: the workspace, until the app's own init event names it.
	cwd string
	// apiKeySource is what the init event says is paying: "none" for a
	// subscription login. stopUnlessSubscription, set only on a ping, stops the
	// process when it says anything else, and billingStopped records that it did.
	apiKeySource           string
	stopUnlessSubscription func()
	billingStopped         bool
	// rateLimit is the app's last rate_limit_event and authFailed its assistant
	// event naming authentication_failed: its own statements about this turn,
	// which readiness reads (readiness.go).
	rateLimit  *claudeRateLimitEvent
	authFailed bool
	// Written by the stderr pump only.
	stderrTail []byte
}

func (t *claudeTurn) emit(stream string, data []byte) {
	if len(data) == 0 || t.sink == nil {
		return
	}
	t.sinkMu.Lock()
	defer t.sinkMu.Unlock()
	t.sink.Chunk(stream, data)
}

// record hands one finished call to the sink, under the lock every chunk
// takes, so an action never lands between two halves of something else.
func (t *claudeTurn) record(a Action) {
	if t.sink == nil {
		return
	}
	t.sinkMu.Lock()
	defer t.sinkMu.Unlock()
	t.sink.Record(a)
}

// pumpStdout reads the stream-json protocol to EOF.
func (t *claudeTurn) pumpStdout(src io.Reader) {
	if src == nil {
		return
	}
	readClaudeLines(src,
		t.route,
		func(part []byte) { t.emit(StreamStdout, part) },
	)
}

// pumpStderr forwards stderr verbatim and keeps its tail.
//
// The tail is kept because it is the only place the app explains itself
// when it fails: stdout's result event carries a machine-readable
// subtype and, for some failures, nothing else at all.
func (t *claudeTurn) pumpStderr(src io.Reader) {
	if src == nil {
		return
	}
	keep := func(line []byte) {
		t.stderrTail = append(t.stderrTail, line...)
		if over := len(t.stderrTail) - claudeStderrKeepBytes; over > 0 {
			t.stderrTail = append(t.stderrTail[:0], t.stderrTail[over:]...)
		}
		t.emit(StreamStderr, line)
	}
	readClaudeLines(src, keep, keep)
}

// route classifies one complete stdout line onto a Sink stream.
//
// The mapping, and the reason behind each part of it:
//
//   - An assistant or user message is unwrapped to its content blocks.
//     Text and thinking become StreamText, because they are what a
//     person reads. An envelope carrying anything else -- a tool_use, a
//     tool_result, or whatever block type Claude Code adds next -- goes
//     out WHOLE on StreamTool, because the envelope is where
//     `parent_tool_use_id` lives and that field is the only link
//     between a subagent's tool call and the call that spawned it.
//   - Every other event type is structure the engine turns into a
//     progress event, so it goes out verbatim on StreamEvent. Verbatim
//     rather than summarised: a live view that is confidently wrong
//     about what the agent did is worse than a plain one.
//   - A line that is not stream-json goes to StreamStdout rather than
//     being dropped. An app that dies while printing a stack trace, or
//     a package manager that warns on the way up, prints it there.
func (t *claudeTurn) route(line []byte) {
	trimmed := bytes.TrimSpace(line)
	if len(trimmed) == 0 {
		return
	}
	var ev claudeEvent
	if trimmed[0] != '{' || json.Unmarshal(trimmed, &ev) != nil || ev.Type == "" {
		t.emit(StreamStdout, line)
		return
	}
	if id := strings.TrimSpace(ev.SessionID); id != "" {
		t.sessionID = id
	}
	if ev.Type == claudeTypeSystem {
		var init claudeInitEvent
		if json.Unmarshal(trimmed, &init) == nil && init.Subtype == claudeSubtypeInit {
			if m := strings.TrimSpace(init.Model); m != "" {
				t.initModel = m
			}
			t.apiKeySource = strings.TrimSpace(init.APIKeySource)
			if t.stopUnlessSubscription != nil && t.apiKeySource != "none" {
				t.billingStopped = true
				t.stopUnlessSubscription()
			}
		}
		// The app names its working directory once, on init, and every
		// call it makes is recorded there (see Action.Cwd for what that
		// does and does not promise).
		var env claudeRecordEnvelope
		if decodeTolerant(trimmed, &env) && env.Subtype == claudeSubtypeInit && strings.TrimSpace(env.Cwd) != "" {
			t.cwd = env.Cwd
		}
	}

	switch ev.Type {
	case "stream_event":
		if t.inferenceOnly {
			var partial struct {
				Event struct {
					Type  string `json:"type"`
					Delta struct {
						Type string `json:"type"`
						Text string `json:"text"`
					} `json:"delta"`
				} `json:"event"`
			}
			if json.Unmarshal(trimmed, &partial) == nil && partial.Event.Type == "content_block_delta" && partial.Event.Delta.Type == "text_delta" {
				t.emit(StreamAnswer, []byte(partial.Event.Delta.Text))
			}
		}
		t.emit(StreamEvent, line)
	case claudeTypeRateLimit:
		var limit claudeRateLimitEvent
		if json.Unmarshal(trimmed, &limit) == nil {
			t.rateLimit = &limit
		}
		t.emit(StreamEvent, line)
	case claudeTypeAssistant, claudeTypeUser:
		var env claudeRecordEnvelope
		_ = decodeTolerant(trimmed, &env)
		var apiError struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(trimmed, &apiError) == nil && apiError.Error == claudeErrorAuthFailed {
			t.authFailed = true
		}
		if t.routeBlocks(ev.Message, env, line) {
			return
		}
		t.emit(StreamEvent, line)
	case claudeTypeResult:
		var res claudeResultEvent
		if json.Unmarshal(trimmed, &res) == nil {
			t.result = &res
		}
		t.emit(StreamEvent, line)
	default:
		t.emit(StreamEvent, line)
	}
}

// routeBlocks splits a message's content across the streams and reports
// whether it understood the shape.
//
// A false return means the caller forwards the whole envelope instead:
// `content` is a plain string in some message shapes, and guessing a
// stream for a shape this client does not recognise is how a chunk ends
// up on the wrong side of the text / structure split.
//
// It is also where the RECORDING is fed: a tool_use block opens a call, a
// tool_result block closes it, and a call that closed goes to the sink as
// an Action right after the envelope that reported it.
func (t *claudeTurn) routeBlocks(msg json.RawMessage, env claudeRecordEnvelope, line []byte) bool {
	if len(msg) == 0 {
		return false
	}
	var message claudeMessage
	if err := json.Unmarshal(msg, &message); err != nil || len(message.Content) == 0 {
		return false
	}
	var raws []json.RawMessage
	if err := json.Unmarshal(message.Content, &raws); err != nil || len(raws) == 0 {
		return false
	}
	blocks := make([]*claudeContentBlock, len(raws))
	results := 0
	for i, raw := range raws {
		var b claudeContentBlock
		if !decodeTolerant(raw, &b) {
			continue
		}
		blocks[i] = &b
		if b.Type == claudeBlockToolResult {
			results++
		}
	}
	parent := ""
	if env.ParentToolUseID != nil {
		parent = strings.TrimSpace(*env.ParentToolUseID)
	}
	// The envelope's structured record belongs to ONE result. With several
	// on one message nothing says which it describes, so none of them
	// reads it -- which costs a Bash call its exit status of 0 and never
	// invents one.
	var record json.RawMessage
	if results == 1 {
		record = env.ToolUseResult
	}

	structural := false
	var finished []Action
	for _, b := range blocks {
		if b == nil {
			structural = true
			continue
		}
		switch b.Type {
		case claudeBlockText:
			t.emit(StreamText, []byte(b.Text))
		case claudeBlockThinking:
			// The block's `signature` is an opaque blob with no reader
			// on this side and a length that would dominate a
			// transcript, so only the prose leaves.
			t.emit(StreamText, []byte(b.Thinking))
		case claudeBlockToolUse:
			structural = true
			t.rec.begin(claudeCall(b.ID, b.Name, b.Input, parent, t.cwd))
		case claudeBlockToolResult:
			structural = true
			if a, ok := t.rec.complete(b.ToolUseID, func(a *Action) {
				if a.ParentID == "" {
					a.ParentID = parent
				}
				if a.Cwd == "" {
					a.Cwd = t.cwd
				}
				claudeFinish(a, b.Content, b.IsError, record)
			}); ok {
				finished = append(finished, a)
			}
		default:
			structural = true
		}
	}
	if structural {
		t.emit(StreamTool, line)
	}
	// After the app's own report of the call, never before: a reader of
	// the transcript sees the call, then what the recording made of it.
	for _, a := range finished {
		t.record(a)
	}
	return true
}

func (t *claudeTurn) failure(spec Spec, code int, waitErr error) error {
	detail := ""
	if t.result != nil && len(t.result.Errors) > 0 {
		detail = strings.Join(t.result.Errors, "; ")
	}
	if detail == "" && t.result != nil && t.result.IsError {
		// Quota refusals can say subtype=success, is_error=true and carry
		// their only explanation in result (no errors array or stderr).
		detail = strings.TrimSpace(t.result.Result)
	}
	if detail == "" {
		detail = strings.TrimSpace(string(t.stderrTail))
	}
	if detail == "" && waitErr != nil {
		detail = waitErr.Error()
	}

	// An app that exits 0 and then declares its own failure is not the
	// same event as one that died, and saying "exited 0" alone would
	// read as a success somebody has to reconcile against a failed
	// session.
	what := fmt.Sprintf("exited %d", code)
	if code == 0 && t.result != nil && t.result.IsError {
		what = fmt.Sprintf("exited 0 and then reported %s", t.result.Subtype)
	}
	if detail == "" {
		return fmt.Errorf("harness: the %s turn %s and printed no reason", spec.Binary, what)
	}
	return fmt.Errorf("harness: the %s turn %s: %s", spec.Binary, what, detail)
}

// readClaudeLines cuts src into newline-terminated lines.
//
// bufio.Scanner is not used because its answer to a line longer than
// its buffer is to STOP, which would silently truncate the rest of a
// run at the first big tool result. ReadSlice reports a full buffer as
// a recoverable condition instead, so an oversize line can be streamed
// out through onOversize and the reader can carry on with the next one
// -- including the result event that follows it.
//
// Both callbacks receive a slice they OWN and nothing here reads again.
// That is what lets a Sink hold a chunk past the call: a reader that
// handed out a window onto its own buffer would corrupt whatever the
// session had queued, in a way that shows up as a garbled transcript
// long after the read that caused it.
func readClaudeLines(src io.Reader, onLine, onOversize func([]byte)) {
	r := bufio.NewReaderSize(src, claudeReadBufBytes)
	var line []byte
	oversize := false

	for {
		frag, err := r.ReadSlice('\n')
		complete := err == nil
		if errors.Is(err, bufio.ErrBufferFull) {
			err = nil
		}
		if len(frag) > 0 {
			switch {
			case oversize:
				onOversize(bytes.Clone(frag))
			case len(line)+len(frag) > claudeMaxEventBytes:
				oversize = true
				if len(line) > 0 {
					onOversize(line)
					line = nil
				}
				onOversize(bytes.Clone(frag))
			default:
				line = append(line, frag...)
			}
		}
		if complete || err != nil {
			if !oversize && len(line) > 0 {
				onLine(line)
			}
			line = nil
			oversize = false
		}
		if err != nil {
			return
		}
	}
}

// claudeEvent is the envelope every stream-json line shares.
//
// Only the three fields this client routes on are declared. The rest is
// forwarded verbatim rather than modelled, so a Claude Code release that
// adds a field costs this package nothing.
//
// `message` stays RAW so that an unfamiliar shape inside it cannot fail
// the whole envelope: a decode error on the outer object would send a
// perfectly good event to stdout as unrecognised narration, which is the
// one classification an operator cannot tell from a crash. The init
// event's model is read in a second pass (claudeInitEvent) for the same
// reason: declaring it here would put every line at the mercy of a later
// release that gave some other event a `model` that is not a string.
type claudeEvent struct {
	Type      string          `json:"type"`
	SessionID string          `json:"session_id"`
	Message   json.RawMessage `json:"message"`
}

// claudeInitEvent is the init event's statement of the model the session
// runs on (2.1.270: `{"type":"system","subtype":"init","model":...}`),
// decoded only from system lines.
type claudeInitEvent struct {
	Subtype      string `json:"subtype"`
	Model        string `json:"model"`
	APIKeySource string `json:"apiKeySource"`
}

// claudeMessage keeps `content` raw for the same reason one level down:
// its shape varies, an array of blocks on the messages this client
// splits and a plain string on some synthetic ones.
type claudeMessage struct {
	Content json.RawMessage `json:"content"`
}

type claudeContentBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	Thinking string `json:"thinking"`
	// A call (tool_use) and its result (tool_result), for the recording.
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
}

// claudeRecordEnvelope is what the recording reads off an envelope. It is
// decoded APART from claudeEvent, so that a field of an unexpected type
// here can cost the recording a fact but can never cost a line its route.
type claudeRecordEnvelope struct {
	Subtype         string          `json:"subtype"`
	Cwd             string          `json:"cwd"`
	ParentToolUseID *string         `json:"parent_tool_use_id"`
	ToolUseResult   json.RawMessage `json:"tool_use_result"`
}

// claudeResultEvent is the last line of a turn: the app's own statement
// of what it answered, what it spent and which session it was.
//
// `result` is the app's final answer, and it is what TurnResult.Text
// carries even when a schema was asked for -- Claude Code sets it to
// the SERIALISED structured value in that case, so taking Text from the
// last assistant text block instead would make this client disagree
// with the app about what the app said.
type claudeResultEvent struct {
	Subtype          string          `json:"subtype"`
	IsError          bool            `json:"is_error"`
	Result           string          `json:"result"`
	StructuredOutput json.RawMessage `json:"structured_output"`
	TotalCostUSD     float64         `json:"total_cost_usd"`
	Errors           []string        `json:"errors"`
	Usage            *struct {
		InputTokens  int64 `json:"input_tokens"`
		OutputTokens int64 `json:"output_tokens"`
	} `json:"usage"`
	// ModelUsage is the app's own account of which models SPENT this
	// turn's tokens, keyed by model id (2.1.270:
	// `{"claude-haiku-4-5-20251001":{"inputTokens":909,"outputTokens":284,
	// "costUSD":0.02,...}}`). It is the report servedModel reads: a key here
	// is a model that ran, where the init event's model is only the one the
	// session was set up with.
	ModelUsage map[string]claudeModelUsage `json:"modelUsage"`
}

// claudeModelUsage is the one figure of a modelUsage entry this client
// reads: the output that model produced, which decides between several.
type claudeModelUsage struct {
	OutputTokens int64 `json:"outputTokens"`
}

// servedModel is the model the app REPORTED this turn running on.
//
// A turn can spend on more than one model -- a subagent, or the small model
// Claude Code uses for its own housekeeping -- so the session's OWN model,
// the one the init event names, wins when it is among them. Otherwise the
// model that produced the most output is the best statement there is, with
// the name as the tie-break so the answer never depends on map order.
//
// No modelUsage, or an empty one, is NO report. The recorded failed resume
// says `"modelUsage":{}` because no model ran, and naming the init event's
// model for it would report a model that never did; a result from a Claude
// Code that printed no modelUsage at all is the same silence.
func (t *claudeTurn) servedModel() string {
	if t.result == nil || len(t.result.ModelUsage) == 0 {
		return ""
	}
	// The init event may name the model with the context suffix it was
	// asked for (`claude-sonnet-5[1m]`) where modelUsage keys the model
	// itself, so the bare name is tried too -- and what is reported is the
	// key, the name the app used for the tokens.
	for _, own := range []string{t.initModel, strings.SplitN(t.initModel, "[", 2)[0]} {
		if _, ok := t.result.ModelUsage[own]; ok && own != "" {
			return own
		}
	}
	best, most := "", int64(-1)
	for id, u := range t.result.ModelUsage {
		if u.OutputTokens > most || (u.OutputTokens == most && id < best) {
			best, most = id, u.OutputTokens
		}
	}
	return best
}

// usage returns what the app STATED about its own spend.
//
// Nothing here is computed from event counts, model names or elapsed
// time. A result event that carried neither a usage object nor a cost
// is not a report, and Known stays false -- the engine records that as
// billing "unknown", which is true, where zeroes with Known true would
// be recorded as a free run. The same test appsession/chunks.go applies,
// on purpose: the two paths feed one ledger and must not disagree about
// what silence means.
func (e *claudeResultEvent) usage() Usage {
	if e.Usage == nil && e.TotalCostUSD == 0 {
		return Usage{}
	}
	u := Usage{CostUSD: e.TotalCostUSD, Known: true}
	if e.Usage != nil {
		u.InputTokens = e.Usage.InputTokens
		u.OutputTokens = e.Usage.OutputTokens
	}
	return u
}

// structured returns the turn's structured final answer, and whether
// there was one at all.
//
// `structured_output` is the documented home of a --json-schema answer
// and is what claude 2.1.263 emits on the stream-json result event
// (verified 2026-09-07). The `result` fallback is for an older Claude
// Code that only serialised it there; it is safe ONLY because this is
// reached solely when a schema was asked for, so the app was
// constrained to answer in JSON and prose that happens to look like an
// object is not a case that arises.
//
// Nothing is synthesised when both are absent. An empty object handed
// back here reads downstream as "the app answered nothing", which bills
// and retries differently from "the app answered in prose".
func (e *claudeResultEvent) structured() ([]byte, bool) {
	if out, ok := claudeJSONValue(e.StructuredOutput); ok {
		return out, true
	}
	return claudeJSONValue([]byte(e.Result))
}

// claudeJSONValue accepts a JSON object or array and nothing else.
//
// A bare string or number would satisfy json.Valid and then arrive at
// the engine as a structured result that no schema describes.
func claudeJSONValue(raw []byte) ([]byte, bool) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || (trimmed[0] != '{' && trimmed[0] != '[') {
		return nil, false
	}
	var compact bytes.Buffer
	if err := json.Compact(&compact, trimmed); err != nil {
		return nil, false
	}
	return compact.Bytes(), true
}
