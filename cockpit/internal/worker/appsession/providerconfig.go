package appsession

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"

	"github.com/znasllc-io/memql/cockpit/internal/worker/apps"
)

// Provider configuration keeps sandbox settings and resumable provider state local to each session.
const (
	configFileMode os.FileMode = 0o600
	// configDirMode is 0700 for the same reason.
	configDirMode os.FileMode = 0o700

	// ledgerDirName is where the write ledger lives under the worker's
	// state directory.
	ledgerDirName = "appsessions"

	// backupSuffix marks a file moved aside so a pre-existing one is not
	// destroyed.
	backupSuffix = ".memql-session-backup"
)

type providerSettings struct {
	ResumeRef    string
	DenyPaths    []string
	RuntimePaths []string
}

type providerConfig struct {
	settings  providerSettings
	app       string
	workspace string
	sessionID string
	ledger    string

	mu         sync.Mutex
	configPath string
	// backupPath is set when a pre-existing config was moved aside.
	backupPath string
	// created are private directories and auth links this made. Remove in
	// reverse order; directories are removed only when empty.
	created []string
	// env are extra environment entries the child process needs.
	env []string
	// removed guards against a double cleanup racing itself.
	removed bool
	// releaseHome excludes simultaneous writers to one resumed conversation.
	releaseHome func()
}

// Env returns the environment entries the app must run with. Empty for
// apps configured purely by a file in the workspace.
func (m *providerConfig) Env() []string {
	if m == nil {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]string(nil), m.env...)
}
func (m *providerConfig) paths() (config, backup string) {
	if m == nil {
		return "", ""
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.configPath, m.backupPath
}

// writeProviderConfig creates the Codex sandbox profile under an isolated provider home.
func writeProviderConfig(app, workspace, sessionID, stateDir string, settings ...providerSettings) (*providerConfig, error) {
	if strings.TrimSpace(workspace) == "" {
		return nil, errors.New("provider config: workspace required")
	}
	m := &providerConfig{
		app:       app,
		workspace: workspace,
		sessionID: sessionID,
	}
	if len(settings) > 0 {
		m.settings = settings[0]
	}
	if strings.TrimSpace(stateDir) != "" {
		m.ledger = filepath.Join(stateDir, ledgerDirName, sanitizeLedgerName(sessionID)+".json")
	}

	var err error
	switch app {
	case apps.IDClaudeCode, apps.IDKimiCode:
		return m, nil
	case apps.IDCodex:
		// Codex starts sandboxed filesystem helpers with its own executable.
		// User-installed binaries need an exact read grant beyond :minimal.
		if binary, lookupErr := exec.LookPath("codex"); lookupErr == nil {
			m.settings.RuntimePaths = append(m.settings.RuntimePaths, pathForms(binary)...)
		}
		err = m.layoutCodex()
	default:
		return nil, fmt.Errorf("provider config: no writer for app %q", app)
	}
	if err != nil {
		m.Remove()
		return nil, err
	}
	if err := m.writeLedger(); err != nil {
		m.Remove()
		return nil, err
	}
	if err := writeFileAtomic(m.configPath, codexConfigBody(m.settings), configFileMode); err != nil {
		m.Remove()
		return nil, err
	}
	return m, nil
}

func (m *providerConfig) layoutCodex() error {
	dir := filepath.Join(m.workspace, sessionScaffoldDir)
	if err := os.MkdirAll(dir, configDirMode); err != nil {
		return fmt.Errorf("provider config: session directory: %w", err)
	}
	home, err := m.codexHome(dir)
	if err != nil {
		return fmt.Errorf("provider config: codex home: %w", err)
	}
	m.created = append(m.created, dir)
	m.configPath = filepath.Join(home, "config.toml")
	m.env = []string{"CODEX_HOME=" + home}

	if userHome, err := os.UserHomeDir(); err == nil {
		auth := filepath.Join(userHome, ".codex", "auth.json")
		if _, err := os.Stat(auth); err == nil {
			link := filepath.Join(home, "auth.json")
			// A failed link is not fatal: the app simply runs
			// signed-out, which detection already reported and which the
			// engine already refuses to route to.
			if os.Symlink(auth, link) == nil {
				m.created = append(m.created, link)
			}
		}
	}
	return nil
}
func (m *providerConfig) Remove() {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.removed {
		return
	}
	m.removed = true

	if m.configPath != "" {
		_ = os.Remove(m.configPath)
	}
	if m.backupPath != "" {
		// Put the user's own config back. If this fails, the backup is
		// still on disk under a name that says what it is, which is
		// recoverable; silently discarding it would not be.
		_ = os.Rename(m.backupPath, m.configPath)
	}
	// Deepest first, and only if empty -- these are inside the
	// workspace, which may hold the run's actual output.
	for i := len(m.created) - 1; i >= 0; i-- {
		_ = os.Remove(m.created[i])
	}
	if m.ledger != "" {
		_ = os.Remove(m.ledger)
	}
	if m.releaseHome != nil {
		m.releaseHome()
		m.releaseHome = nil
	}
}

type ledgerEntry struct {
	SessionID string   `json:"sessionId"`
	Paths     []string `json:"paths"`
	Dirs      []string `json:"dirs"`
}

func (m *providerConfig) writeLedger() error {
	if m.ledger == "" {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(m.ledger), configDirMode); err != nil {
		return fmt.Errorf("provider config: ledger dir: %w", err)
	}
	entry := ledgerEntry{SessionID: m.sessionID, Dirs: m.created}
	if m.configPath != "" {
		entry.Paths = append(entry.Paths, m.configPath)
	}
	body, err := json.Marshal(entry)
	if err != nil {
		return fmt.Errorf("provider config: ledger: %w", err)
	}
	return writeFileAtomic(m.ledger, body, configFileMode)
}

// Sweep clears interrupted runs and restores backups from older credential-file layouts.
func Sweep(stateDir string) int {
	if strings.TrimSpace(stateDir) == "" {
		return 0
	}
	dir := filepath.Join(stateDir, ledgerDirName)
	entries, err := os.ReadDir(dir)
	if err != nil {
		return 0
	}
	removed := 0
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		path := filepath.Join(dir, e.Name())
		data, err := os.ReadFile(path)
		if err != nil {
			// Unreadable ledger: drop it. Leaving it means sweeping it
			// again on every boot forever, and it names nothing this can
			// act on.
			_ = os.Remove(path)
			continue
		}
		var entry ledgerEntry
		if err := json.Unmarshal(data, &entry); err != nil {
			_ = os.Remove(path)
			continue
		}
		for _, p := range entry.Paths {
			if err := os.Remove(p); err == nil {
				removed++
			}
			// Restore a config that was moved aside, if the crash
			// happened while ours was in place.
			backup := p + backupSuffix
			if _, err := os.Lstat(backup); err == nil {
				_ = os.Rename(backup, p)
			}
		}
		for i := len(entry.Dirs) - 1; i >= 0; i-- {
			_ = os.Remove(entry.Dirs[i])
		}
		_ = os.Remove(path)
	}
	return removed
}

func codexConfigBody(settings providerSettings) []byte {
	var b strings.Builder
	fmt.Fprintln(&b, `default_permissions = "memql_session"`)
	// App consent grants this workspace. Keep Codex's baseline protected
	// directories and confine command reads to runtime paths + the workspace.
	fmt.Fprintln(&b, `[permissions.memql_session]
extends = ":workspace"
[permissions.memql_session.filesystem]
":root" = "deny"
":minimal" = "read"`)
	for _, path := range settings.RuntimePaths {
		fmt.Fprintf(&b, "%q = \"read\"\n", path)
	}
	for _, path := range settings.DenyPaths {
		fmt.Fprintf(&b, "%q = \"deny\"\n", path)
	}
	fmt.Fprintln(&b, `[permissions.memql_session.filesystem.":workspace_roots"]
".memql-session" = "deny"
[permissions.memql_session.network]
enabled = false`)
	return []byte(b.String())
}
func writeFileAtomic(path string, body []byte, mode os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, configDirMode); err != nil {
		return fmt.Errorf("provider config: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".memql-config-*")
	if err != nil {
		return fmt.Errorf("provider config: temp file: %w", err)
	}
	tmpName := tmp.Name()
	defer func() {
		_ = os.Remove(tmpName)
	}()
	if err := tmp.Chmod(mode); err != nil {
		return fmt.Errorf("provider config: chmod: %w", errors.Join(err, tmp.Close()))
	}
	if _, err := tmp.Write(body); err != nil {
		return fmt.Errorf("provider config: write: %w", errors.Join(err, tmp.Close()))
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("provider config: close: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("provider config: rename: %w", err)
	}
	return nil
}

// sanitizeLedgerName keeps a server-minted session id from naming a path
// outside the ledger directory.
func sanitizeLedgerName(id string) string {
	cleaned := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			return r
		case r == '-', r == '_':
			return r
		}
		return '_'
	}, id)
	if cleaned == "" {
		return "unnamed"
	}
	if len(cleaned) > 128 {
		cleaned = cleaned[:128]
	}
	return cleaned
}
