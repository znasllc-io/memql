package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

// unattendedAccountCall is the CALL form of the function this gate watches. A
// comment naming the function is not a call, and neither is a mention without
// the parenthesis.
const unattendedAccountCall = "ContextWithUnattendedAccount("

// unattendedCallSites returns the 1-based lines of data that call
// ContextWithUnattendedAccount, skipping a match that sits inside a line
// comment. It is its own function so the negative control below can feed it a
// file that does not exist in the tree.
func unattendedCallSites(data string) []int {
	var lines []int
	for i, line := range strings.Split(data, "\n") {
		at := strings.Index(line, unattendedAccountCall)
		if at < 0 {
			continue
		}
		if c := strings.Index(line, "//"); c >= 0 && c < at {
			continue
		}
		lines = append(lines, i+1)
	}
	return lines
}

// TestOnlyTheServersOwnEntryPointsMarkUnattendedWork: the unattended mark
// (component/auth/unattended.go) is placed by exactly three entry points, and a
// fourth is a decision for the owner, not a refactor.
//
// The mark says "the server is doing this for one account's row and nobody is
// reading". The client boundary will not judge marked work as the person whose
// authority it borrows. That makes every caller a way for primary staff's
// borrowed authority to reach a client account's rows without that account
// having admitted anyone, which is the one thing the boundary exists to stop.
// Two places that mark are a shopper's form and an access-code call, both on a
// deployable, both in the site's own account, both with no person behind them.
// The third is the record of a provider bounce, in the delivery's own account,
// for a sender who may have lost their place in it since. Everything else that
// borrows an owner's authority with nobody watching
// (a package fetching its own source, a pipeline's own writes) is not marked
// yet; the doc comment on ContextWithUnattendedAccount says what the second
// half of the client approval work does about it.
//
// The walk is `git ls-files`, this repository's convention for a gate:
// untracked files are invisible to it, so a new file must be `git add`ed before
// this test can see it. Test files are skipped, because a test of the mark
// calls it by necessity and runs nowhere a client's rows live.
func TestOnlyTheServersOwnEntryPointsMarkUnattendedWork(t *testing.T) {
	allowed := map[string]bool{
		"component/auth/unattended.go":        true, // the definition
		"component/server/shopper_handler.go": true, // a shopper's form on a deployable
		"component/server/access_handler.go":  true, // an access-code call on a deployable
		"integrations/library/share.go":       true, // a recipient's notice of a share they may read
		// Task B9 (part B9a), decided for the owner and reported to him: a
		// pipeline's and a package's own work in its owner's name, each
		// through its component's one borrow (ownerContext), which lists every
		// caller and where its account comes from.
		"component/pipelinerun/store_dsl.go": true,
		"component/packages/store.go":        true,
		// Task B9 (part B9b), decided for the owner and reported to him: a
		// campaign's, a series', a journey's, a welcome's and a sent email's
		// own work in its owner's name, through the package's one borrow
		// (ownerActorContext), which lists every caller and where its account
		// comes from. The record of a provider bounce, which Task B4 marked in
		// azure_feedback.go, now marks through it too.
		"component/campaigns/worker.go": true,
		// Task B9 (part B9b), decided for the owner and reported to him: an
		// email rule's own firing and the record of its breaker's pause, for
		// the account the rule's row records, through the package's one mark
		// (ruleContext), which lists both callers.
		"component/emailrules/fire.go": true,
		// merchantContext, the wholesale pack's one borrow of a store's merchant
		// for the pack's own work on a row of the store (Task B9, row 27).
		"packs/wholesalepack/entitlement.go": true,
		// merchantContext, the reviews pack's one borrow of a store's merchant
		// for the pack's own work on a buyer's link (Task B9, row 28).
		"packs/reviewspack/request.go": true,
		// Task B9c, decided by the controller for the owner and reported to him: the
		// read of a deployable's own row by its three public surfaces, and the store
		// borrows behind access codes and calls, each the row's own work for the site's
		// account. Task B9e rewrites this list with counts.
		"app/transport_site_owner.go":      true, // readSiteAsOwner
		"integrations/siteaccess/store.go": true, // asOwner: a code's and a session's creates
		"integrations/calls/store.go":      true, // ownerContext: every calls row of a site
	}

	out, err := exec.Command("git", "ls-files", "--", "*.go").Output()
	if err != nil {
		t.Fatalf("git ls-files: %v", err)
	}

	type hit struct {
		path string
		line int
	}
	var hits []hit
	seen := map[string]bool{}

	for _, path := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		path = filepath.ToSlash(strings.TrimSpace(path))
		if path == "" || !strings.HasSuffix(path, ".go") || strings.HasSuffix(path, "_test.go") {
			continue
		}
		if skipUnattendedGatePath(path) {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			// A path git knows about that cannot be read is a broken checkout,
			// not a passing gate.
			t.Fatalf("read %s: %v", path, err)
		}
		lines := unattendedCallSites(string(data))
		if len(lines) > 0 {
			seen[path] = true
		}
		if allowed[path] {
			continue
		}
		for _, n := range lines {
			hits = append(hits, hit{path: path, line: n})
		}
	}

	// The allowed list names callers, not hopes. An entry whose file stopped
	// calling the function is a stale exemption that would admit the next
	// caller placed there without anybody deciding it.
	var stale []string
	for path := range allowed {
		if !seen[path] {
			stale = append(stale, path)
		}
	}
	sort.Strings(stale)
	for _, path := range stale {
		t.Errorf("%s is on this gate's allowed list but no longer calls %s. Remove it from the list in unattended_callers_test.go.",
			path, strings.TrimSuffix(unattendedAccountCall, "("))
	}

	if len(hits) == 0 {
		return
	}
	sort.Slice(hits, func(i, j int) bool {
		if hits[i].path != hits[j].path {
			return hits[i].path < hits[j].path
		}
		return hits[i].line < hits[j].line
	})

	var b strings.Builder
	b.WriteString("auth.ContextWithUnattendedAccount is called outside the server's own entry points.\n\n")
	b.WriteString("The mark tells the client boundary that nobody is reading, so the boundary does not judge the work " +
		"as the person whose authority it borrows. A new caller is therefore a new way around the client boundary: " +
		"primary staff's borrowed authority would reach a client account's rows without that account admitting them. " +
		"That needs the owner's decision, not a code review. If the owner agrees, add the file to `allowed` in " +
		"unattended_callers_test.go and say in ContextWithUnattendedAccount's doc comment why it marks. Otherwise " +
		"remove the call; work that borrows an owner's authority with nobody watching normally relies on the " +
		"ownership rule described there instead.\n\n")
	for _, h := range hits {
		b.WriteString("  " + h.path + ":" + strconv.Itoa(h.line) + "\n")
	}
	t.Fatal(b.String())
}

// TestTheUnattendedWorkGateSeesACallAndNotAComment is the gate's negative
// control: a gate that matched nothing would pass forever.
func TestTheUnattendedWorkGateSeesACallAndNotAComment(t *testing.T) {
	src := strings.Join([]string{
		"package x",
		"// auth.ContextWithUnattendedAccount(ctx, id) is described here",
		"var _ = auth.ContextWithUnattendedAccount(ctx, site.AccountID)",
		"x := 1 // ContextWithUnattendedAccount( in a trailing comment",
		"// ContextWithUnattendedAccount without the call form",
	}, "\n")
	got := unattendedCallSites(src)
	if len(got) != 1 || got[0] != 3 {
		t.Fatalf("unattendedCallSites found lines %v, want [3]", got)
	}
}

// skipUnattendedGatePath leaves out code that is not this repository's own:
// vendored trees, node_modules, Claude Code state and any worktree checked in
// by accident.
func skipUnattendedGatePath(path string) bool {
	for _, part := range strings.Split(path, "/") {
		switch part {
		case "vendor", "node_modules", ".claude", "worktrees":
			return true
		}
	}
	return false
}
