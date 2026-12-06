package memql

import (
	"os"
	"regexp"
	"strings"
	"testing"

	"github.com/znasllc-io/memql/component/auth"
)

// Forge pipeline + routing + query-gating contract tests (#1793).
//
// These lock the three DSL behaviours that the engine guard
// (forge_request_validation.go) cannot itself express, and cross-check
// them against the guard so the DSL and the engine can never silently
// drift apart:
//
//  1. ROUTING (dsl/forge/automations.memql:routeRequest) -- the submitter's
//     role picks the next pipeline status on submission. Since #2235 there is
//     no routeRequest logic: the role-guarded advanceRequest writes are
//     EVENT-BOUND condition steps (if event.payload.submitterRole == "<role>"
//     { advanceRequest { ... } }) -- the developer branch split into a
//     persistAdmin + persistWriter pair (one `==` each).
//  2. EVENT TRAIL (dsl/forge/automations.memql:recordTransition) -- each
//     post-creation transition appends exactly one requestEvent whose kind
//     is derived from the new status. Since #2235 there is no recordTransition
//     logic: the guarded recordRequestEvent writes are EVENT-BOUND condition
//     steps (if event.payload.status == "<status>" { recordRequestEvent { ... } }).
//  3. QUERY GATING (dsl/forge/traits.memql) -- the developer/owner tiers
//     that keep the validation + approval queues empty for non-developers.
//
// Pure logic, no database -- mirrors forge_request_validation_test.go and
// TestStepTransitionAllowed.

// forgeRoutingContract is the role -> next-status map that
// routeRequest implements on a freshly submitted request.
var forgeRoutingContract = map[string]string{
	"owner":  forgeStatusQueued,          // fast-track: self-approved
	"admin":  forgeStatusNeedsApproval,   // senior dev: skips first-line validation
	"writer": forgeStatusNeedsApproval,   // junior dev: own report skips validation
	"reader": forgeStatusNeedsValidation, // non-dev: must be validated first
}

// forgeEventKindContract is the post-creation toStatus -> requestEvent.kind
// map that recordTransition implements.
var forgeEventKindContract = map[string]string{
	forgeStatusNeedsApproval: "validated",
	forgeStatusQueued:        "approved",
	forgeStatusChangesReq:    "changes_requested",
	forgeStatusRejected:      "rejected",
}

// readForgeAutomations loads the authored routing/recording automations from
// disk so the contract maps above can be checked against what the DSL actually
// says (not just restated). Since #2235 the role/status guards + the
// status->kind writes live in the automation persist steps (the routeRequest /
// recordTransition logics are now pure projections). The test binary runs in
// the package directory, so the bundle is two levels up.
func readForgeLogic(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../dsl/forge/logic.memql")
	if err != nil {
		t.Fatalf("read dsl/forge/logic.memql: %v", err)
	}
	return string(b)
}

func readForgeAutomations(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("../../dsl/forge/automations.memql")
	if err != nil {
		t.Fatalf("read dsl/forge/automations.memql: %v", err)
	}
	return string(b)
}

// TestForgeRoutingContractMatchesGuard asserts that every role-routed
// transition the DSL performs on submission is BOTH a valid graph edge and
// role-authorized by the engine guard. If routing ever moved a reader
// straight to `queued`, this fails -- the DSL would be writing a status the
// pre-insert guard rejects.
func TestForgeRoutingContractMatchesGuard(t *testing.T) {
	for role, target := range forgeRoutingContract {
		if !forgeRequestTransitionAllowed(forgeStatusSubmitted, target, role) {
			t.Errorf("routing %s -> %q: not a valid submitted-> transition for role %s", role, target, role)
		}
		if !forgeRequestRoleAllowed(target, role, roleLadder{}) {
			t.Errorf("routing %s -> %q: role %s is not authorized to set that status (guard would reject the DSL write)", role, target, role)
		}
	}
}

// TestForgeRoutingContractMatchesDSL asserts the role -> status map this test
// pins lives in the PURE requestRouteStatus logic (P1 #2368: the vocabulary
// moved out of the automation's orchestration into dsl/forge/logic.memql).
// Catches an edit that changes routing without updating the contract (and
// vice versa).
func TestForgeRoutingContractMatchesDSL(t *testing.T) {
	src := readForgeLogic(t)
	for role, target := range forgeRoutingContract {
		if role == "reader" {
			// reader is the decision table's ELSE arm: any non-owner,
			// non-privileged role routes to needs_validation. No per-role
			// guard exists by design; the target value must.
			if !strings.Contains(src, `"`+target+`"`) {
				t.Errorf("requestRouteStatus logic missing else-arm status %q", target)
			}
			continue
		}
		needRole := `role == "` + role + `"`
		if !strings.Contains(src, needRole) {
			t.Errorf("requestRouteStatus logic missing role predicate %q", needRole)
		}
		if !strings.Contains(src, `"`+target+`"`) {
			t.Errorf("requestRouteStatus logic missing routed status %q (for role %s)", target, role)
		}
	}
	// The before-write body stamps the approver only in the owner fast-track
	// branch, before the request's first persisted version.
	autoSrc := readForgeAutomations(t)
	queued := strings.Index(autoSrc, `if decide == "queued" {`)
	end := -1
	if queued >= 0 {
		end = strings.Index(autoSrc[queued:], "}")
	}
	if queued < 0 || end < 0 || !strings.Contains(autoSrc[queued:queued+end], "row.approvedByUserId = row.submitterUserId") {
		t.Error("routeRequest must stamp approvedByUserId in the queued (owner) before-write branch")
	}
}

// TestForgeEventKindContractMatchesDSL asserts recordTransition maps each
// whitelisted toStatus to the expected requestEvent kind, so the audit trail
// stays complete and correctly labelled.
func TestForgeEventKindContractMatchesDSL(t *testing.T) {
	src := readForgeLogic(t)
	for status, kind := range forgeEventKindContract {
		// P1 #2368: the status -> kind vocabulary lives in the PURE
		// transitionEventKind logic (dsl/forge/logic.memql); the automation
		// just switches on decide.result and persists.
		needStatus := `st == "` + status + `"`
		needKind := `"` + kind + `"`
		if !strings.Contains(src, needStatus) {
			t.Errorf("transitionEventKind logic missing predicate %q", needStatus)
		}
		if !strings.Contains(src, needKind) {
			t.Errorf("transitionEventKind logic missing event kind %q (for status %s)", needKind, status)
		}
	}
}

// TestForgePipelineWalkReaderPath walks the full non-developer pipeline the
// way it actually flows -- submit (routed to needs_validation), a developer
// validates, the owner approves -- asserting each edge is graph-valid AND
// that only the right roles can take the privileged steps.
func TestForgePipelineWalkReaderPath(t *testing.T) {
	const (
		owner  = "owner"
		writer = "writer"
		reader = "reader"
	)

	// 1. reader submits -> routed to needs_validation.
	if got := forgeRoutingContract[reader]; got != forgeStatusNeedsValidation {
		t.Fatalf("reader routing: got %q want needs_validation", got)
	}

	// 2. a developer (writer) validates: needs_validation -> validated.
	if !forgeRequestTransitionAllowed(forgeStatusNeedsValidation, forgeStatusValidated, writer) {
		t.Error("writer should be able to validate (needs_validation -> validated)")
	}
	// 3. validated -> needs_approval (queued for the owner).
	if !forgeRequestTransitionAllowed(forgeStatusValidated, forgeStatusNeedsApproval, writer) {
		t.Error("validated -> needs_approval should be allowed")
	}
	if !forgeRequestRoleAllowed(forgeStatusNeedsApproval, writer, roleLadder{}) {
		t.Error("writer (developer) should be authorized to move a request to needs_approval")
	}
	// 4. owner approves: needs_approval -> approved.
	if !forgeRequestTransitionAllowed(forgeStatusNeedsApproval, forgeStatusApproved, owner) {
		t.Error("owner should be able to approve (needs_approval -> approved)")
	}
	if !forgeRequestRoleAllowed(forgeStatusApproved, owner, roleLadder{}) {
		t.Error("owner must be authorized to set approved")
	}

	// A reader must NOT be able to approve or to move a request to approval.
	if forgeRequestRoleAllowed(forgeStatusApproved, reader, roleLadder{}) {
		t.Error("reader must NOT be authorized to approve")
	}
	if forgeRequestRoleAllowed(forgeStatusNeedsApproval, reader, roleLadder{}) {
		t.Error("reader must NOT be authorized to push a request to needs_approval (validation is a developer act)")
	}
}

// TestForgeOwnerFastTrack asserts the owner self-approve short-circuit
// (submitted -> queued) is owner-only.
func TestForgeOwnerFastTrack(t *testing.T) {
	if !forgeRequestTransitionAllowed(forgeStatusSubmitted, forgeStatusQueued, "owner") {
		t.Error("owner fast-track submitted -> queued should be allowed")
	}
	if !forgeRequestRoleAllowed(forgeStatusQueued, "owner", roleLadder{}) {
		t.Error("owner must be authorized to set queued")
	}
	for _, role := range []string{"admin", "writer", "reader"} {
		if forgeRequestRoleAllowed(forgeStatusQueued, role, roleLadder{}) {
			t.Errorf("%s must NOT be authorized to fast-track to queued (owner-only)", role)
		}
	}
}

// TestForgeQueueGatingTiers locks the two gating tiers against the engine
// role-authority, so the surface a reader can reach stays empty of other
// people's work:
//
//   - approver tier (forgeApprover) == owner only: only the owner may
//     reach the terminal approve/queue statuses.
//   - developer tier == forgeDeveloperFloor and above: developers may reach
//     needs_approval (the validation act); a reader may not. `developer` is a
//     literal cluster role and was missing from BOTH this authority and the
//     old forgeDeveloper spec until memql#4112 -- a gap that presented as an
//     empty queue, not as a refusal, because the UTCP tool gate admitted the
//     call and the row filter then matched nothing. The tier is a rank floor
//     now (memql#5438), and TestForgeDeveloperTierIsOneFloor holds the tools,
//     the queue and this rule to the same one.
func TestForgeQueueGatingTiers(t *testing.T) {
	developerTier := map[string]bool{
		string(auth.RoleOwner):     true,
		string(auth.RoleAdmin):     true,
		string(auth.RoleDeveloper): true,
		string(auth.RoleWriter):    true,
		string(auth.RoleReader):    false,
	}
	for role, isDev := range developerTier {
		// needs_approval is the developer-gated validation act.
		if got := forgeRequestRoleAllowed(forgeStatusNeedsApproval, role, roleLadder{}); got != isDev {
			t.Errorf("developer tier mismatch for %s: needs_approval allowed=%v want %v", role, got, isDev)
		}
	}

	// Approval stays owner-only by design (forge.md): `developer` is engineering
	// power, not release authority, so it is deliberately absent here.
	approverTier := map[string]bool{
		string(auth.RoleOwner):     true,
		string(auth.RoleAdmin):     false,
		string(auth.RoleDeveloper): false,
		string(auth.RoleWriter):    false,
		string(auth.RoleReader):    false,
	}
	for role, isApprover := range approverTier {
		if got := forgeRequestRoleAllowed(forgeStatusApproved, role, roleLadder{}); got != isApprover {
			t.Errorf("approver tier mismatch for %s: approved allowed=%v want %v", role, got, isApprover)
		}
		if got := forgeRequestRoleAllowed(forgeStatusQueued, role, roleLadder{}); got != isApprover {
			t.Errorf("approver tier mismatch for %s: queued allowed=%v want %v", role, got, isApprover)
		}
	}

	// And the approval queue's spec exists with the owner-only role set.
	specs, err := os.ReadFile("../../dsl/forge/specs.memql")
	if err != nil {
		t.Fatalf("read dsl/forge/specs.memql: %v", err)
	}
	ss := string(specs)
	for _, must := range []string{"forgeApprover", `actor.role == "owner"`} {
		if !strings.Contains(ss, must) {
			t.Errorf("specs.memql missing expected fragment %q", must)
		}
	}
}

// TestForgeDeveloperTierIsOneFloor is memql#4112's invariant made structural
// (memql#5438): the forge developer tier is named by the developer tools'
// @requiresRank, the validation queue's @requiresRank and the transition
// rule's forgeDeveloperFloor, and all three must be the SAME floor. When they
// disagreed the caller got an empty queue rather than an error. A spec
// comparing role slugs cannot see a custom role the floor admits, which is why
// forgeDeveloper is gone rather than kept beside the floor.
func TestForgeDeveloperTierIsOneFloor(t *testing.T) {
	floor := `@requiresRank("` + forgeDeveloperFloor + `")`

	queries, err := os.ReadFile("../../dsl/forge/queries.memql")
	if err != nil {
		t.Fatal(err)
	}
	if !regexp.MustCompile(regexp.QuoteMeta(floor) + `\s*\nquery request validationQueue\b`).Match(queries) {
		t.Errorf("validationQueue does not declare %s, the floor the transition rule reads", floor)
	}

	tools, err := os.ReadFile("../../dsl/forge/tools.memql")
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range []string{
		"forgeRegisterProject", "forgeRequestHistory", "forgeValidationQueue",
		"forgeValidateRequest", "forgeApprovalQueue", "forgeApproveRequest", "forgeRequestChanges",
	} {
		// The tool's own annotation run: the lines between its /// block and
		// its header.
		m := regexp.MustCompile(`(?s)((?:@[^\n]*\n)+)tool ` + tool + `\b`).FindSubmatch(tools)
		if m == nil {
			t.Errorf("tool %s is not declared in dsl/forge/tools.memql", tool)
			continue
		}
		if !strings.Contains(string(m[1]), floor) {
			t.Errorf("developer tool %s does not declare %s:\n%s", tool, floor, m[1])
		}
	}
	if regexp.MustCompile(`(?m)^\s*@allowedRoles\(`).Match(tools) {
		t.Error("dsl/forge/tools.memql still gates on @allowedRoles, whose slug lists this floor replaced")
	}

	specs, err := os.ReadFile("../../dsl/forge/specs.memql")
	if err != nil {
		t.Fatal(err)
	}
	if regexp.MustCompile(`spec\s+\w+\s+forgeDeveloper\b`).Match(specs) {
		t.Error("dsl/forge/specs.memql declares forgeDeveloper again: a slug list cannot agree with a rank floor")
	}

	// The transition rule reads the ladder the floors are judged on, so a role
	// the CATALOG ranks into the tier -- the member slug `user`, a custom role
	// -- is admitted exactly where the tool and the queue admit it.
	ladder := roleLadder{ranks: map[string]int{
		"owner": 400, "developer": 300, "admin": 200, "user": 100, "writer": 100,
		"viewer": 50, "reader": 50, "lead": 150, "intern": 75,
	}}
	for role, want := range map[string]bool{
		"owner": true, "developer": true, "admin": true, "writer": true, "user": true, "lead": true,
		"intern": false, "viewer": false, "reader": false, "": false, "nobody": false,
	} {
		if got := forgeRequestRoleAllowed(forgeStatusNeedsApproval, role, ladder); got != want {
			t.Errorf("needs_approval for %q = %v, want %v on the catalog ladder", role, got, want)
		}
	}
}
