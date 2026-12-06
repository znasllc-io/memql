// Package workbench implements the agent-node-side handler for the
// workbenchHost tool. It manages per-run isolated working
// directories on the local filesystem and dispatches the six action
// verbs (exec / fs_read / fs_write / fs_list / fs_stat / http_fetch)
// against them.
//
// The directory lives on the disk of whichever node serves the call: the
// agent node in single-node mode, a workbench replica in cluster mode
// (MEMQL_WORKBENCH_REMOTE, the deployed default).
//
// Which one that is, is RECORDED rather than implied. v1:workbench:workspace
// rows are written from Go by workspace_store.go (memql#4354), stamped with the
// serving node's id, and the agent's forward router prefers that replica on
// every subsequent call. Before that, selection was any-fit against a base
// manifest running two replicas, so one plan got a directory on each disk and a
// file written by one call was missing from the next -- with every layer
// reporting success. This package doc used to say the rows were "defined in the
// DSL but not yet written from Go", which is what the split was downstream of.
package workbench

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// rootEnvVar names the env var that overrides the default workspace
// root directory. Useful for dev (point at a project-local path),
// Docker volumes (point at a mounted /var/lib/...), and tests.
const rootEnvVar = "MEMQL_WORKBENCH_ROOT"

// defaultRoot is the production default. The workbench Deployment mounts
// an emptyDir there (deploy/k8s/base/workbench.yaml), so a workspace lives
// and dies with its pod: one whose replica is lost is provisioned fresh,
// and its files are not migrated (memql#4354).
const defaultRoot = "/var/lib/memql/workbenches"

// workspace is the in-memory handle for a single run's workspace.
type workspace struct {
	runId      string
	rootPath   string
	createdAt  time.Time
	lastUsedAt time.Time
	mu         sync.Mutex // serializes per-workspace state changes
}

// Manager owns the workspace lifecycle: lazy provisioning on first
// access, lookup by runId, future teardown hooks.
type Manager struct {
	root  string
	mu    sync.Mutex
	cache map[string]*workspace
	clock func() time.Time
}

// NewManager constructs a Manager with the configured (or default)
// root directory. Does not create the root -- the first
// provisionForPlan call lazily mkdir's it.
func NewManager() *Manager {
	root := strings.TrimSpace(os.Getenv(rootEnvVar))
	if root == "" {
		root = defaultRoot
	}
	return &Manager{
		root:  root,
		cache: make(map[string]*workspace),
		clock: time.Now,
	}
}

// Root returns the manager's configured root directory.
func (m *Manager) Root() string { return m.root }

// provisionForPlan returns the workspace for runId, creating its
// directory tree lazily on first request. Idempotent.
func (m *Manager) provisionForPlan(runId string) (*workspace, error) {
	if strings.TrimSpace(runId) == "" {
		return nil, errors.New("workbench: runId is required")
	}
	if !safePlanId(runId) {
		return nil, fmt.Errorf("workbench: runId %q has disallowed characters", runId)
	}
	m.mu.Lock()
	ws, ok := m.cache[runId]
	if !ok {
		ws = &workspace{
			runId:     runId,
			rootPath:  filepath.Join(m.root, runId),
			createdAt: m.clock(),
		}
		m.cache[runId] = ws
	}
	m.mu.Unlock()

	ws.mu.Lock()
	defer ws.mu.Unlock()
	if err := os.MkdirAll(ws.rootPath, 0o755); err != nil {
		return nil, fmt.Errorf("workbench: mkdir workspace root: %w", err)
	}
	ws.lastUsedAt = m.clock()
	return ws, nil
}

// safePlanId guards against directory-traversal and shell-metachar
// injection via the runId path component. Plan ids in this codebase
// follow the partition:concept:hash convention -- alphanumerics +
// `:` + `-` only. We accept that plus `_` and `.` and reject the
// rest.
func safePlanId(runId string) bool {
	if runId == "" || runId == "." || runId == ".." {
		return false
	}
	for _, r := range runId {
		switch {
		case r >= 'a' && r <= 'z':
		case r >= 'A' && r <= 'Z':
		case r >= '0' && r <= '9':
		case r == ':' || r == '-' || r == '_' || r == '.':
		default:
			return false
		}
	}
	return true
}

// tearDownForPlan removes the on-disk workspace directory for a
// Plan and drops the in-memory cache entry. Idempotent: returns
// (0, nil) when no workspace was ever provisioned for the runId.
// Returns the byte-size of the removed tree on success (best-effort;
// failure to compute size is non-fatal, returns 0 with no error).
func (m *Manager) tearDownForPlan(runId string) (int64, error) {
	if strings.TrimSpace(runId) == "" {
		return 0, errors.New("workbench: runId is required")
	}
	if !safePlanId(runId) {
		return 0, fmt.Errorf("workbench: runId %q has disallowed characters", runId)
	}
	m.mu.Lock()
	ws, cached := m.cache[runId]
	if cached {
		delete(m.cache, runId)
	}
	m.mu.Unlock()

	// Resolve the directory path. Even if the in-memory cache was
	// empty (e.g. agent node restarted mid-Plan), we still check the
	// on-disk path so an orphaned tree from a previous process gets
	// cleaned up.
	var rootPath string
	if cached && ws != nil {
		rootPath = ws.rootPath
	} else {
		rootPath = filepath.Join(m.root, runId)
	}

	info, err := os.Stat(rootPath)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, fmt.Errorf("workbench: stat workspace root: %w", err)
	}
	var size int64
	if info.IsDir() {
		size, _ = treeSize(rootPath)
	}
	if rmErr := os.RemoveAll(rootPath); rmErr != nil {
		return size, fmt.Errorf("workbench: remove workspace root: %w", rmErr)
	}
	return size, nil
}

// treeSize sums the byte size of all regular files under root.
// Best-effort: walk errors are returned alongside whatever was
// summed so far. Callers may ignore the error.
func treeSize(root string) (int64, error) {
	var total int64
	err := filepath.Walk(root, func(_ string, info os.FileInfo, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !info.IsDir() {
			total += info.Size()
		}
		return nil
	})
	return total, err
}

// safeJoin resolves a user-supplied path relative to the workspace
// root, rejecting anything that escapes the root (absolute paths,
// `..` traversal). Returns the absolute path inside the workspace.
func (w *workspace) safeJoin(relPath string) (string, error) {
	if relPath == "" {
		return w.rootPath, nil
	}
	if filepath.IsAbs(relPath) {
		return "", fmt.Errorf("workbench: absolute paths not permitted (got %q)", relPath)
	}
	cleaned := filepath.Clean(filepath.Join(w.rootPath, relPath))
	rootClean := filepath.Clean(w.rootPath)
	// Ensure cleaned is rootClean OR a descendant of rootClean.
	if cleaned != rootClean && !strings.HasPrefix(cleaned, rootClean+string(filepath.Separator)) {
		return "", fmt.Errorf("workbench: path %q escapes workspace root", relPath)
	}
	return cleaned, nil
}
