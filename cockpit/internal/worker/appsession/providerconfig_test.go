package appsession

import (
	"github.com/znasllc-io/memql/core/repowalk"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/znasllc-io/memql/cockpit/internal/worker/apps"
)

const testBearer = "eyJhbGciOiJSUzI1NiJ9.test-session-bearer.signature"

func TestSweep_RestoresLegacyProjectConfig(t *testing.T) {
	ws, state := t.TempDir(), t.TempDir()
	path := filepath.Join(ws, ".mcp.json")
	for name, body := range map[string]string{path: testBearer, path + backupSuffix: "original project config"} {
		if err := os.WriteFile(name, []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	legacy := &providerConfig{sessionID: "legacy", configPath: path, ledger: filepath.Join(state, ledgerDirName, "legacy.json")}
	if err := legacy.writeLedger(); err != nil {
		t.Fatal(err)
	}
	if removed := Sweep(state); removed != 1 {
		t.Fatalf("swept %d files", removed)
	}
	body, err := os.ReadFile(path)
	if err != nil || string(body) != "original project config" {
		t.Fatal("legacy project config not restored", err)
	}
}
func TestSanitizeLedgerName(t *testing.T) {
	cases := map[string]string{
		"sess-abc123":          "sess-abc123",
		"../../etc/passwd":     "______etc_passwd",
		"a/b":                  "a_b",
		"":                     "unnamed",
		"with space and:colon": "with_space_and_colon",
	}
	for in, want := range cases {
		if got := sanitizeLedgerName(in); got != want {
			t.Errorf("sanitizeLedgerName(%q) = %q, want %q", in, got, want)
		}
	}
	if got := sanitizeLedgerName(strings.Repeat("x", 500)); len(got) != 128 {
		t.Errorf("length = %d, want 128", len(got))
	}
}
func grepTree(t *testing.T, root, needle string) []string {
	t.Helper()
	var found []string
	_ = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err == nil && d.IsDir() && repowalk.SkipDir(d.Name()) {
			return filepath.SkipDir
		}
		if err != nil || d.IsDir() {
			return nil
		}
		data, readErr := os.ReadFile(path)
		if readErr != nil {
			return nil
		}
		if strings.Contains(string(data), needle) {
			found = append(found, path)
		}
		return nil
	})
	return found
}

func TestProviderSandboxAndCredentialIsolation(t *testing.T) {
	for _, app := range []string{apps.IDClaudeCode, apps.IDCodex} {
		workspace := t.TempDir()
		cfg, err := writeProviderConfig(app, workspace, "id", t.TempDir(), providerSettings{DenyPaths: []string{"/private/worker-state"}})
		if err != nil {
			t.Fatal(err)
		}
		defer cfg.Remove()
		p, _ := cfg.paths()
		if app == apps.IDClaudeCode {
			if p != "" {
				t.Fatal("unexpected credential file", p)
			}
			continue
		}
		body, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{`default_permissions = "memql_session"`, `":root" = "deny"`, `"/private/worker-state" = "deny"`, `".memql-session" = "deny"`, "enabled = false"} {
			if !strings.Contains(string(body), want) {
				t.Errorf("missing %s", want)
			}
		}
		if strings.Contains(string(body), "Bearer") {
			t.Fatal("provider received cluster credential")
		}
	}
}
