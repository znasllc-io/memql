package identity

import (
	"context"
	"slices"
	"strings"
	"testing"

	componentAuth "github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/memql"
)

// OWNERSHIP TRANSFER (memql#4838).
//
// These cover the REFUSALS, which is where the value is. The happy path moves
// rows and is exercised end to end by the db-gated lane; every case below is a
// call that must not happen, and each one is a way the feature could quietly
// make the problem it exists to solve worse.

func ownerCtx(role componentAuth.Role) context.Context {
	return componentAuth.ContextWithAccess(context.Background(), &componentAuth.AccessContext{
		UserId: "operator", Role: role, PrimaryEmail: "op@example.com",
	})
}

// A cluster-owner action. "A rank above both parties" has no answer when both
// parties are owners -- which is the case the feature exists for -- so the
// invoker is the operator of the deployment, and the action is audited.
func TestTransferIsAClusterOwnerAction(t *testing.T) {
	i := NewIdentityIntegration()
	for _, role := range []componentAuth.Role{
		componentAuth.RoleAdmin,
		componentAuth.RoleDeveloper,
		componentAuth.RoleWriter,
		componentAuth.RoleReader,
	} {
		_, err := i.handleTransferRowOwnership(ownerCtx(role), map[string]any{
			"fromUserId": "leaver", "toUserId": "stayer",
		}, 0)
		if err == nil {
			t.Fatalf("role %q was allowed to transfer row ownership", role)
		}
		if !strings.Contains(err.Error(), "cluster-owner") {
			t.Fatalf("role %q refused with %q, which does not say why", role, err)
		}
	}
}

// An unauthenticated call is refused for the same reason and before anything
// else is read.
func TestTransferRefusesAnActorlessCall(t *testing.T) {
	i := NewIdentityIntegration()
	if _, err := i.handleTransferRowOwnership(context.Background(), map[string]any{
		"fromUserId": "leaver", "toUserId": "stayer",
	}, 0); err == nil {
		t.Fatal("a call with no access context was allowed to transfer row ownership")
	}
}

// Both principals are required. A transfer with no subject is not a transfer.
func TestTransferRequiresBothPrincipals(t *testing.T) {
	i := NewIdentityIntegration()
	ctx := ownerCtx(componentAuth.RoleOwner)
	for _, args := range []map[string]any{
		{"toUserId": "stayer"},
		{"fromUserId": "leaver"},
		{},
		{"fromUserId": "  ", "toUserId": "stayer"},
	} {
		if _, err := i.handleTransferRowOwnership(ctx, args, 0); err == nil {
			t.Fatalf("args %v were accepted; a transfer always has a subject", args)
		}
	}
}

// Transferring to the same principal is REFUSED rather than treated as a
// no-op. An operator who typed the same id twice believes they moved
// something, and an audit row agreeing with them is worse than a refusal.
func TestTransferRefusesTheSamePrincipalOnBothSides(t *testing.T) {
	i := NewIdentityIntegration()
	ctx := ownerCtx(componentAuth.RoleOwner)
	for _, pair := range [][2]string{
		{"u1", "u1"},
		// The two id spellings the row gate treats as one: bare and
		// canonical. Refusing only the literal match would let the same
		// mistake through in the spelling a client actually sends.
		{"u1", "v1:identity:user:u1"},
		{"v1:identity:user:u1", "u1"},
	} {
		_, err := i.handleTransferRowOwnership(ctx, map[string]any{
			"fromUserId": pair[0], "toUserId": pair[1],
		}, 0)
		if err == nil {
			t.Fatalf("transfer from %q to %q was accepted; they name the same principal", pair[0], pair[1])
		}
		if !strings.Contains(err.Error(), "same principal") {
			t.Fatalf("refusal for %v was %q, which does not name the reason", pair, err)
		}
	}
}

// sameOwnerId is the comparison the refusal above rests on, and it must agree
// with the row gate about what "the same principal" means -- bare against
// canonical, in either order.
func TestSameOwnerIdMatchesBothIdSpellings(t *testing.T) {
	cases := []struct {
		a, b string
		same bool
	}{
		{"u1", "u1", true},
		{"u1", "v1:identity:user:u1", true},
		{"v1:identity:user:u1", "u1", true},
		{"v1:identity:user:u1", "v1:identity:user:u1", true},
		{"u1", "u2", false},
		{"v1:identity:user:u1", "v1:identity:user:u2", false},
	}
	for _, c := range cases {
		if got := sameOwnerId(c.a, c.b); got != c.same {
			t.Fatalf("sameOwnerId(%q, %q) = %v, want %v", c.a, c.b, got, c.same)
		}
	}
}

// A node with no engine or database refuses rather than reporting a transfer
// of zero rows. Zero rows moved and "this node cannot move rows" are different
// answers, and only one of them is safe to believe.
func TestTransferRefusesWhenTheNodeCannotWrite(t *testing.T) {
	i := NewIdentityIntegration()
	_, err := i.handleTransferRowOwnership(ownerCtx(componentAuth.RoleOwner), map[string]any{
		"fromUserId": "leaver", "toUserId": "stayer",
	}, 0)
	if err == nil {
		t.Fatal("a node with no engine reported a successful transfer")
	}
	if !strings.Contains(err.Error(), "engine") {
		t.Fatalf("refusal was %q, which does not say the node cannot write", err)
	}
}

// The self-owned tier is excluded from the transferable set. Its "owner field"
// is the row's own id, so a transfer would mean RENAMING the row -- a
// different and much worse operation than changing who owns it.
func TestSelfOwnedConceptsAreNotTransferable(t *testing.T) {
	// transferableConcepts reads the live registry; with no concepts loaded it
	// returns nothing, which is the honest answer and not an assertion. The
	// property under test is the FILTER, so it is asserted on the predicate
	// the filter applies rather than on a registry this test would have to
	// build to say anything at all.
	for _, name := range transferableConcepts("") {
		decl := conceptRowAuthz(name)
		if decl == nil {
			t.Fatalf("%s was listed as transferable but declares no tier", name)
		}
		if strings.TrimSpace(decl.Owner) == "id" {
			t.Fatalf("%s declares the self-owned tier and must not be transferable: its owner "+
				"field is the row's own id, so a transfer would rename the row", name)
		}
		if strings.TrimSpace(decl.Owner) == "" {
			t.Fatalf("%s was listed as transferable with no owner field to rewrite", name)
		}
	}
}

// TestTransferSkipsEvidenceBearingConcepts pins the exclusion.
//
// `v1:identity:authActivity` declares `@rowAuthz(owner="actorUserId",
// clusterOwner)`. The tier is correct -- a person reads their own activity --
// but the field records WHO ACTED, and a transfer that rewrote it would
// re-attribute another principal's session refreshes and PAT authentications
// to the recipient. That log is what refresh-token reuse detection reads.
func TestTransferSkipsEvidenceBearingConcepts(t *testing.T) {
	if !isEvidenceOwnerField("actorUserId") {
		t.Fatal("actorUserId is not recognised as an actor record, so authActivity would be " +
			"rewritten by a transfer -- silently falsifying the audit trail reuse detection reads")
	}
	// The reachable positive: an ordinary owner field is still transferable,
	// or this exclusion would be a way of transferring nothing.
	for _, ordinary := range []string{"ownerUserId", "userId", "requestedBy"} {
		if isEvidenceOwnerField(ordinary) {
			t.Fatalf("%q was excluded from transfer; only fields that record WHO ACTED are", ordinary)
		}
	}
	// And nothing listed as transferable may carry one.
	for _, name := range transferableConcepts("") {
		decl := conceptRowAuthz(name)
		if decl != nil && isEvidenceOwnerField(decl.Owner) {
			t.Fatalf("%s is listed as transferable but its owner field records who ACTED", name)
		}
	}
}

// AN ACCESS CODE AND ITS SESSIONS STAY WHERE THEY WERE STAMPED (deployable access codes,
// design record 2026-10-29). The registry is loaded here because the filter is the point:
// with nothing loaded every list is empty, and this would pass for the wrong reason. The
// reachable positive is the site, whose own owner IS transferred.
func TestTransferLeavesAccessCodesWhereTheyWereStamped(t *testing.T) {
	if _, err := memql.LoadUnifiedConcepts(nil); err != nil {
		t.Fatalf("LoadUnifiedConcepts: %v", err)
	}
	listed := transferableConcepts("")
	if !slices.Contains(listed, "v1:platform:site") {
		t.Fatalf("the site is not transferable, so this filter is not what is being measured: %v", listed)
	}
	for _, concept := range []string{"v1:platform:siteAccessCode", "v1:platform:siteAccessSession"} {
		if decl := conceptRowAuthz(concept); decl == nil || decl.Owner != "ownerUserId" {
			t.Fatalf("%s no longer declares an owner field, so nothing here is excluding it: %+v", concept, decl)
		}
		if slices.Contains(listed, concept) {
			t.Errorf("%s is transferable: a whole-user transfer would move it while a tied site keeps its owner", concept)
		}
		if named := transferableConcepts(concept); len(named) != 0 {
			t.Errorf("naming %s is a way around the exclusion: %v", concept, named)
		}
		if reason := stampedAtBirth[concept]; strings.TrimSpace(reason) == "" {
			t.Errorf("%s is excluded with no reason beside it", concept)
		}
	}
}

// A PERSON'S API KEY NEVER CHANGES HANDS (vendor accounts design, K5 and K16). A key spends the
// money of the person who added it. A transfer that moved it would let a cluster owner take a
// developer's key by naming it, and would hand a leaver's keys to their heir during an ordinary
// offboarding, still active and still their default. A leaver's keys stay theirs and stop serving
// because their owner is no longer an active user. The state row stays beside the key it is about.
func TestTransferLeavesAPersonsApiKeysWhereTheyAre(t *testing.T) {
	if _, err := memql.LoadUnifiedConcepts(nil); err != nil {
		t.Fatalf("LoadUnifiedConcepts: %v", err)
	}
	listed := transferableConcepts("")
	if !slices.Contains(listed, "v1:platform:site") {
		t.Fatalf("the site is not transferable, so this filter is not what is being measured: %v", listed)
	}
	for _, concept := range []string{"v1:router:vendorKey", "v1:router:vendorKeyState"} {
		if decl := conceptRowAuthz(concept); decl == nil || decl.Owner != "ownerUserId" {
			t.Fatalf("%s no longer declares an owner field, so nothing here is excluding it: %+v", concept, decl)
		}
		if slices.Contains(listed, concept) {
			t.Errorf("%s is transferable: a whole-user transfer would hand a person's API key to somebody else", concept)
		}
		if named := transferableConcepts(concept); len(named) != 0 {
			t.Errorf("naming %s is a way to take somebody's API key: %v", concept, named)
		}
		if reason := stampedAtBirth[concept]; strings.TrimSpace(reason) == "" {
			t.Errorf("%s is excluded with no reason beside it", concept)
		}
	}
}

// A PERSON'S SOURCE ACCESS NEVER CHANGES HANDS (owner decision 2026-11-22). A source credential
// is one person's sealed access to their repositories at GitHub, and a source connection is a
// selection they made from it. A transfer that moved them let an heir fetch as the person who
// left. The package IS transferred, and stops fetching until its new owner connects their own
// access: that is the reachable positive here.
func TestTransferLeavesAPersonsSourceAccessWhereItIs(t *testing.T) {
	if _, err := memql.LoadUnifiedConcepts(nil); err != nil {
		t.Fatalf("LoadUnifiedConcepts: %v", err)
	}
	listed := transferableConcepts("")
	if !slices.Contains(listed, "v1:platform:package") {
		t.Fatalf("the package is not transferable, so this filter is not what is being measured: %v", listed)
	}
	for _, concept := range []string{"v1:platform:sourceCredential", "v1:platform:sourceConnection"} {
		if decl := conceptRowAuthz(concept); decl == nil || decl.Owner != "ownerUserId" {
			t.Fatalf("%s no longer declares an owner field, so nothing here is excluding it: %+v", concept, decl)
		}
		if slices.Contains(listed, concept) {
			t.Errorf("%s is transferable: a whole-user transfer would hand a person's source access to somebody else", concept)
		}
		if named := transferableConcepts(concept); len(named) != 0 {
			t.Errorf("naming %s is a way to take somebody's source access: %v", concept, named)
		}
		if reason := stampedAtBirth[concept]; strings.TrimSpace(reason) == "" {
			t.Errorf("%s is excluded with no reason beside it", concept)
		}
	}
}

// AN EVENT OF A SHARED ACCOUNT CALENDAR KEEPS ITS AUTHOR (component/memql account_calendar.go).
// The engine fixes an event's author for every writer: it puts the stored author back on an
// edit and refuses the edit to anybody without Calendar in the event's account, so a transfer
// run from outside that account would stop at the first event. The reachable positive is the
// person's own agenda, whose events ARE transferred.
func TestTransferLeavesSharedCalendarEventsWithTheirAuthor(t *testing.T) {
	if _, err := memql.LoadUnifiedConcepts(nil); err != nil {
		t.Fatalf("LoadUnifiedConcepts: %v", err)
	}
	listed := transferableConcepts("")
	if !slices.Contains(listed, "v1:calendar:calendarEvent") {
		t.Fatalf("a person's own calendar events are not transferable, so this filter is not what is being measured: %v", listed)
	}
	const concept = "v1:calendar:accountCalendarEvent"
	if decl := conceptRowAuthz(concept); decl == nil || decl.Owner != "ownerUserId" {
		t.Fatalf("%s no longer declares an owner field, so nothing here is excluding it: %+v", concept, decl)
	}
	if slices.Contains(listed, concept) {
		t.Errorf("%s is transferable: a whole-user transfer would stop at the first event of an account its runner has no Calendar in", concept)
	}
	if named := transferableConcepts(concept); len(named) != 0 {
		t.Errorf("naming %s is a way around the exclusion: %v", concept, named)
	}
	if reason := stampedAtBirth[concept]; strings.TrimSpace(reason) == "" {
		t.Errorf("%s is excluded with no reason beside it", concept)
	}
}

// THE ENGINE A NODE WIRES CAN BE ASKED THE TRANSFER'S TWO QUESTIONS (client approval
// design, Task B8 for the client boundary, and the rule for rows with no account of step 3).
// The transfer asks each through an interface of its own, and an engine without the method
// is asked nothing. So a renamed method, or a changed signature, would make every node ask
// nothing, silently, and a transfer would stop again at the first row recorded under a
// client account that has not admitted the person running it, or at the first leftover row
// with no account. The plug-in hands every node the engine itself (app/plugins.go,
// pluginContext).
func TestTheEngineCanBeAskedTheTransfersQuestions(t *testing.T) {
	var engine memql.IntegrationEngineAccess = (*memql.MemQLEngine)(nil)
	if _, asks := engine.(workDestination); !asks {
		t.Fatal("the engine no longer answers WorkDestinationWriteRefusal as the transfer asks it, so every " +
			"transfer would stop at the leaver's first row of Work kept in an installed deployable")
	}
	if _, asks := engine.(clientBoundary); !asks {
		t.Fatal("the engine no longer answers ClientBoundaryWriteRefusal as the transfer asks it, so every " +
			"transfer would skip nothing and stop at the first row the boundary refuses its caller")
	}
	if _, asks := engine.(unplacedRule); !asks {
		t.Fatal("the engine no longer answers UnplacedRowWriteRefusal as the transfer asks it, so every " +
			"transfer would stop at the first row with no account the rule refuses its caller")
	}
}

// THE TRANSFER SKIPS EVERY CONCEPT WHOSE OWNER THE ENGINE HOLDS. The engine refuses to change
// the owner of these rows for any writer (component/memql owner_held_write_guard.go). A concept
// on that list and not on this one would make a whole-user transfer fail partway, on the first
// such row, with everything before it already moved.
func TestTransferSkipsEveryConceptWhoseOwnerTheEngineHolds(t *testing.T) {
	held := memql.OwnerHeldConcepts()
	if len(held) == 0 {
		t.Fatal("the engine holds no concept's owner, so this parity is not being measured")
	}
	for _, concept := range held {
		if reason := stampedAtBirth[concept]; strings.TrimSpace(reason) == "" {
			t.Errorf("the engine refuses to change the owner of %s, and the transfer does not skip it: "+
				"an offboarding would fail on its first row", concept)
		}
	}
}
