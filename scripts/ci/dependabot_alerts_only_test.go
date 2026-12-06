package ci

// dependabot_alerts_only_test.go -- Dependabot raises alerts and proposes no
// updates while pull requests are off (the owner's decision, 2026-12-05).
//
// THE FAILURE THIS PREVENTS. With pull requests off, a Dependabot update can
// only push a branch whose pull request never opens. Nothing announces that
// branch, no pipeline runs on it (classifyPush in component/pipelines ignores
// a push to any branch but the default one), and nothing supersedes or
// deletes it. Fourteen piled up between 2026-11-14 and 2026-12-01, every one
// already superseded on main by the commits that fixed the same advisories.
// Security updates made most of them: one branch per go.work module for a
// single advisory.
//
// WHY A TEST AS WELL AS THE COMMENT. "Nothing bumps our dependencies, so
// configure Dependabot" is the intuitive fix, and it brings the pile-up back
// for whoever has not read .github/dependabot.yml. That file's comment says
// how bumps land instead, which version a refresh skips, and what to know
// before turning updates back on.
//
// This replaces dependabot_gomod_test.go, which held the gomod entry to one,
// at the workspace root (memql#3300); that lesson is in the same comment.

import (
	"os"
	"path/filepath"
	"testing"

	"gopkg.in/yaml.v3"
)

func TestDependabotProposesNoUpdatesWhilePullRequestsAreOff(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRootFromTest(t), ".github", "dependabot.yml"))
	if err != nil {
		t.Fatalf("read .github/dependabot.yml: %v", err)
	}
	var cfg map[string]any
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		t.Fatalf("parse .github/dependabot.yml: %v", err)
	}
	if cfg["version"] != 2 {
		t.Errorf(".github/dependabot.yml has version %v, want 2", cfg["version"])
	}
	updates, ok := cfg["updates"].([]any)
	if !ok {
		t.Fatalf(".github/dependabot.yml has updates %#v, want an empty list: GitHub requires "+
			"the key, so an alerts-only file keeps it with nothing in it", cfg["updates"])
	}
	if len(updates) > 0 {
		t.Fatalf(".github/dependabot.yml declares %d update entries, want none.\n\n"+
			"Pull requests are off on this repository, so a Dependabot update can only push a "+
			"branch whose pull request never opens: nothing announces it, no pipeline runs on it, "+
			"and nothing supersedes or deletes it (fourteen piled up by 2026-12-05). Dependabot "+
			"raises alerts only, and bumps are pushed to main as tested commits; the comment in "+
			"that file says how.\n\n"+
			"If pull requests are back on and updates are wanted again, change this test in the "+
			"same commit and say why.", len(updates))
	}
}
