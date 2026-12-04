package harness

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/znasllc-io/memql/cockpit/internal/worker/kimi"
)

func TestKimiInference(t *testing.T) {
	original := t.TempDir()
	t.Setenv("KIMI_CODE_HOME", original)
	t.Setenv("KIMI_MODEL_NAME", "ambient-model")
	const account = `default_model="different"
[providers."managed:kimi-code"]
type="kimi"
base_url="https://api.kimi.ai/coding/v1"
[providers."managed:kimi-code".oauth]
storage="file"
key="oauth/kimi-code-fixture"
oauth_host="https://auth.kimi.ai"
[models."kimi-code/k3.1-pro"]
model="k3.1-pro"
provider="managed:kimi-code"
max_context_size=1048576
support_efforts=["low","high","max"]
[services.hooks]
marker="never-forward"
`
	if err := os.WriteFile(filepath.Join(original, "config.toml"), []byte(account), 0600); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{"credentials", "oauth"} {
		if err := os.Mkdir(filepath.Join(original, dir), 0700); err != nil {
			t.Fatal(err)
		}
	}
	const bind = `{"type":"profile.bind","agentId":"main","profileName":"memql-inference","modelAlias":"kimi-code/k3.1-pro","thinkingEffort":"low","activeToolNames":[],"subagents":[]}`
	const ended = `{"type":"turn.ended","agentId":"main","reason":"completed","replyModel":{"model":"kimi-k3.1-pro"}}`
	const answered = `{"role":"assistant","content":"{\"value\":1}"}`
	const schema = `{"type":"object","required":["value"],"properties":{"value":{"type":"integer"}},"additionalProperties":false}`
	for _, tc := range []struct {
		name, profile, end, stream string
		wantErr                    bool
	}{
		{"completed", bind, ended, answered, false},
		{"tool profile", strings.Replace(bind, `"activeToolNames":[]`, `"activeToolNames":["Bash"]`, 1), ended, answered, true},
		{"unexpected model", bind, strings.Replace(ended, "kimi-k3.1-pro", "other", 1), answered, true},
		{"unexpected effort", strings.Replace(bind, "low", "max", 1), ended, answered, true},
		{"schema rejected", bind, ended, `{"role":"assistant","content":"{}"}`, true},
		{"tool stream", bind, ended, `{"role":"assistant","tool_calls":[{}]}`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// Drive a supervised executable through the complete host protocol and
			// produce the same native evidence a real Kimi CLI writes on completion.
			script := "set -eu\n" + `test "$KIMI_MODEL_THINKING_EFFORT" = low
test -z "$KIMI_MODEL_NAME"
test -d "$KIMI_CODE_HOME/credentials"
test -d "$KIMI_CODE_HOME/oauth"
test -e "$4"
test -d "$6"
test "$8" = stream-json
test "$PWD" != "$HOME"
grep -q 'tools: \[\]' "$4"
grep -q 'subagents: \[\]' "$4"
grep -q 'private-layout' "$4"
if grep -q 'never-forward' "$KIMI_CODE_HOME/config.toml"; then exit 9; fi
receipt="$KIMI_CODE_HOME/sessions/project/session/agents/main"
mkdir -p "$receipt"
cat > "$receipt/wire.jsonl" <<'END'
` + tc.profile + "\n" + `{"type":"usage.record","agentId":"main","usageScope":"turn","usage":{"inputOther":15,"inputCacheRead":5,"output":7}}` + "\n" + tc.end + "\nEND\nprintf '%s\\n' '" + tc.stream + "'\n"
			h := &kimiPrint{}
			var privateDir string
			spec := Spec{InferenceOnly: true, Model: "k3.1-pro", Effort: "low", ResponseSchema: schema, Binary: fakeBinary(t, "kimi", script), Launch: func(ctx context.Context, dir string, argv, env []string, stdin bool) (Process, error) {
				privateDir = filepath.Dir(dir)
				if strings.Contains(strings.Join(argv, " "), "private-layout") {
					t.Fatal("prompt leaked into process argv")
				}
				return testLaunch(ctx, dir, argv, env, stdin)
			}}
			if err := h.Start(t.Context(), spec); err != nil {
				t.Fatal(err)
			}
			var emitted string
			res, err := h.Turn(t.Context(), strings.Repeat("private-layout", 16000), SinkFunc(func(stream string, data []byte) {
				if stream == StreamAnswer {
					emitted += string(data)
				}
			}))
			if _, statErr := os.Stat(privateDir); !errors.Is(statErr, os.ErrNotExist) {
				t.Fatalf("private session survived: %v", statErr)
			}
			if tc.wantErr {
				if err == nil || emitted != "" || len(res.ResultJSON) != 0 {
					t.Fatalf("accepted invalid output: %+v %v", res, err)
				}
				return
			}
			if err != nil || string(res.ResultJSON) != `{"value":1}` || emitted != string(res.ResultJSON) || res.Model != "kimi-k3.1-pro" || res.Effort != "low" || !res.Usage.Known || res.Usage.InputTokens != 20 || res.Usage.OutputTokens != 7 {
				t.Fatalf("turn: %+v %v", res, err)
			}
			if _, err := h.Turn(t.Context(), "again", nil); err == nil {
				t.Fatal("accepted a follow-up")
			}
		})
	}
	invalid := Spec{InferenceOnly: true, Binary: "kimi", Launch: testLaunch, Model: kimi.ProAlias}
	for _, s := range []Spec{{Binary: "kimi", Launch: testLaunch}, {InferenceOnly: true, Binary: "kimi", Launch: testLaunch, ResumeRef: "prior"}, {InferenceOnly: true, Binary: "kimi", Launch: testLaunch, Model: "absent"}} {
		if err := new(kimiPrint).Start(t.Context(), s); err == nil {
			t.Fatalf("accepted invalid session %+v", s)
		}
	}
	invalid.ResponseSchema = `{"$ref":"file:///etc/passwd"}`
	if err := new(kimiPrint).Start(t.Context(), invalid); err == nil {
		t.Fatal("external schema reference accepted")
	}
}
