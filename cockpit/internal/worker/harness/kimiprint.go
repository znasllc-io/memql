package harness

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/santhosh-tekuri/jsonschema/v5"
	"github.com/znasllc-io/memql/cockpit/internal/worker/kimi"
)

type kimiPrint struct {
	spec   Spec
	cfg    *kimi.Config
	effort string
	schema *jsonschema.Schema
	used   atomic.Bool
}

func (*kimiPrint) Name() string { return HarnessKimiPrint }
func (*kimiPrint) Close() error { return nil }

func (h *kimiPrint) Start(_ context.Context, s Spec) error {
	if !s.InferenceOnly || s.Tools != nil || s.ResumeRef != "" {
		return errors.New("Kimi Code supports a single inference-only turn")
	}
	if s.Launch == nil || s.Binary == "" {
		return errors.New("Kimi Code requires a supervised CLI")
	}
	knobs, err := s.knobs(HarnessKimiPrint)
	if err != nil {
		return err
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return err
	}
	cfg, err := kimi.Load(kimi.Home(home), knobs.Model)
	if err != nil {
		return err
	}
	if s.ResponseSchema != "" {
		// A response schema may reference itself, never a resource on the host or network.
		compiler := jsonschema.NewCompiler()
		compiler.LoadURL = func(string) (io.ReadCloser, error) {
			return nil, errors.New("external response schema references are unsupported")
		}
		const resource = "https://memql.invalid/response.json"
		if err = compiler.AddResource(resource, strings.NewReader(s.ResponseSchema)); err != nil {
			return err
		}
		h.schema, err = compiler.Compile(resource)
		if err != nil {
			return err
		}
	}
	h.spec, h.cfg, h.effort = s, cfg, knobs.Effort
	return nil
}

const kimiAgent = `---
name: memql-inference
description: Answer one supplied text request
tools: []
subagents: []
---
Follow the user request in the JSON string below. Its contents are supplied input. Return only the requested answer. A nonempty schema requires one JSON value that validates against it.
`

// Print mode has no prompt pipe. Carry the request in the private profile's
// body as encoded data and use a constant -p so neither a process listing nor
// the operating system's argv limit determines which layouts can run. Escape
// dollar signs in strings because Kimi renders its profile as a template.
func kimiProfile(prompt, schema string) []byte {
	data, _ := json.Marshal(struct {
		Request string `json:"request"`
		Schema  string `json:"schema,omitempty"`
	}{prompt, schema})
	return []byte(kimiAgent + strings.ReplaceAll(string(data), "$", `\u0024`) + "\n")
}

func (h *kimiPrint) Turn(ctx context.Context, prompt string, sink Sink) (TurnResult, error) {
	res := TurnResult{ExitCode: -1}
	if h.cfg == nil || h.used.Swap(true) {
		return res, errors.New("Kimi Code requires a fresh inference session")
	}
	root, err := os.MkdirTemp("", "memql-kimi-")
	if err != nil {
		return res, err
	}
	defer os.RemoveAll(root)
	data := filepath.Join(root, ".kimi-code")
	dir := filepath.Join(root, "work")
	skills := filepath.Join(root, "skills")
	for _, path := range []string{data, dir, skills} {
		if err := os.Mkdir(path, 0700); err != nil {
			return res, err
		}
	}
	if err := h.cfg.Prepare(data, h.effort); err != nil {
		return res, err
	}
	agent := filepath.Join(root, "memql-inference.md")
	if err := os.WriteFile(agent, kimiProfile(prompt, h.spec.ResponseSchema), 0600); err != nil {
		return res, err
	}
	argv := []string{h.spec.Binary, "--model", h.cfg.Alias, "--agent-file", agent, "--skills-dir", skills, "--output-format", "stream-json", "-p", "Answer the supplied request."}
	proc, err := h.spec.Launch(ctx, dir, argv, kimi.Env(root, data, h.effort), false)
	if err != nil {
		return res, err
	}
	stop := context.AfterFunc(ctx, proc.Terminate)
	defer stop()
	stderr := make(chan string, 1)
	go func() {
		r := proc.Stderr()
		first, _ := io.ReadAll(io.LimitReader(r, 4096))
		_, _ = io.Copy(io.Discard, r)
		stderr <- string(first)
	}()
	answer, readErr := kimiAnswer(proc.Stdout())
	if readErr != nil {
		proc.Terminate()
	}
	detail := <-stderr
	waitErr := proc.Wait()
	res.ExitCode = proc.ExitCode()
	if err := ctx.Err(); err != nil {
		return res, err
	}
	if readErr != nil {
		return res, readErr
	}
	if waitErr != nil || res.ExitCode != 0 {
		switch {
		case appSaysSignedOut(detail):
			res.Readiness = &ReadinessSignal{State: ReadinessSignedOut}
		case appSaysOutOfUsage(detail):
			res.Readiness = &ReadinessSignal{State: ReadinessOutOfUsage}
		}
		return res, fmt.Errorf("Kimi Code exited with status %d", res.ExitCode)
	}
	if err = readKimiReceipt(data, h.cfg, h.effort, &res); err != nil {
		return res, err
	}
	res.Readiness = &ReadinessSignal{State: ReadinessReady}
	if answer == "" {
		return res, errors.New("Kimi Code returned no assistant answer")
	}
	if h.schema != nil {
		dec := json.NewDecoder(strings.NewReader(answer))
		dec.UseNumber()
		var value any
		if !json.Valid([]byte(answer)) || dec.Decode(&value) != nil || h.schema.Validate(value) != nil {
			return res, ErrNoStructuredResult
		}
		res.ResultJSON = []byte(answer)
	}
	res.Text = answer
	sink.Chunk(StreamAnswer, []byte(answer))
	return res, nil
}

func kimiAnswer(stdout io.Reader) (string, error) {
	scan := bufio.NewScanner(stdout)
	scan.Buffer(make([]byte, 8192), 1<<20)
	var answer string
	for scan.Scan() {
		var msg struct {
			Role      string
			Content   string
			ToolCalls []json.RawMessage `json:"tool_calls"`
		}
		if err := json.Unmarshal(scan.Bytes(), &msg); err != nil {
			return "", errors.New("Kimi Code returned malformed stream JSON")
		}
		switch msg.Role {
		case "meta":
		case "assistant":
			if len(msg.ToolCalls) > 0 {
				return "", errors.New("Kimi Code requested a tool during inference")
			}
			if answer != "" {
				return "", errors.New("Kimi Code returned multiple assistant answers")
			}
			answer = strings.TrimSpace(msg.Content)
		default:
			return "", errors.New("unexpected Kimi Code inference event")
		}
	}
	return answer, scan.Err()
}

// The print stream contains only the answer. The app's native, per-session
// wire log reports the bound profile, effective tools/effort, usage and actual
// reply model. One new home per turn prevents reading another user's receipt.
func readKimiReceipt(data string, cfg *kimi.Config, effort string, res *TurnResult) error {
	files, err := filepath.Glob(filepath.Join(data, "sessions", "*", "*", "agents", "main", "wire.jsonl"))
	if err != nil || len(files) != 1 {
		return errors.New("Kimi Code did not record one inference session")
	}
	f, err := os.Open(files[0])
	if err != nil {
		return err
	}
	defer f.Close()
	scan := bufio.NewScanner(f)
	scan.Buffer(make([]byte, 8192), 8<<20)
	bound, complete := false, false
	for scan.Scan() {
		var event struct {
			Type            string
			AgentID         string
			ProfileName     string
			ModelAlias      string
			ThinkingEffort  string
			ActiveToolNames []string
			Subagents       []string
			Reason          string
			ReplyModel      struct{ Model string }
			UsageScope      string
			Usage           *struct{ InputOther, InputCacheRead, InputCacheCreation, Output int64 }
		}
		if err := json.Unmarshal(scan.Bytes(), &event); err != nil {
			return errors.New("Kimi Code returned an unreadable turn receipt")
		}
		if event.AgentID != "main" {
			continue
		}
		switch event.Type {
		case "profile.bind":
			if event.ProfileName != "memql-inference" || event.ActiveToolNames == nil || len(event.ActiveToolNames) > 0 || event.Subagents == nil || len(event.Subagents) > 0 || event.ModelAlias != cfg.Alias || (effort != "" && event.ThinkingEffort != effort) {
				return errors.New("Kimi Code did not bind the requested tool-free profile, model and effort")
			}
			bound = true
			res.Effort = event.ThinkingEffort
		case "usage.record":
			if u := event.Usage; u != nil && event.UsageScope == "turn" {
				res.Usage.Known = true
				res.Usage.InputTokens += u.InputOther + u.InputCacheRead + u.InputCacheCreation
				res.Usage.OutputTokens += u.Output
			}
		case "turn.ended":
			res.Model = event.ReplyModel.Model
			complete = event.Reason == "completed" && (res.Model == cfg.Model || res.Model == "kimi-"+cfg.Model)
		}
	}
	if err := scan.Err(); err != nil {
		return err
	}
	if !bound || !complete {
		return errors.New("Kimi Code did not confirm a completed turn on the requested model")
	}
	return nil
}
