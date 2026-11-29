package memql

import (
	"context"
	"fmt"
	"os"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	langparser "github.com/znasllc-io/memql/component/language/parser"
)

// Task A3 of the client approval plan: a person removed from a client
// account, or leaving it, passes the things they built there to the account's
// owner, through an intent recorded with the removal (account_row_pass.go).

func TestOrganizationKindsAreTheSharedOwnedKinds(t *testing.T) {
	if _, err := LoadUnifiedConcepts(nil); err != nil {
		t.Fatalf("LoadUnifiedConcepts: %v", err)
	}
	for _, concept := range []string{conceptPlatformSite, conceptPlatformPackage, "v1:campaigns:campaign", "v1:pipelines:run"} {
		require.True(t, organizationKind(concept), "%s is a shared, owned kind of an account", concept)
	}
	for _, concept := range []string{
		conceptPlatformSourceConnection, conceptPlatformSourceCredential, vendorKeyConcept,
		"v1:platform:siteAccessCode", "v1:platform:siteAccessSession",
		conceptAccount, conceptIdentityGroup, conceptIdentityGroupMembership,
		"v1:library:artifact", "v1:work:goal",
	} {
		require.False(t, organizationKind(concept), "%s is not an organization kind", concept)
	}
	var kinds []string
	for _, concept := range sortedConceptNames() {
		if organizationKind(concept) {
			kinds = append(kinds, concept)
		}
	}
	t.Logf("organizationKind is true for %d kinds: %v", len(kinds), kinds)
}

func TestOnlyTheThingsPeopleBuildPassToTheOwner(t *testing.T) {
	if _, err := LoadUnifiedConcepts(nil); err != nil {
		t.Fatalf("LoadUnifiedConcepts: %v", err)
	}
	for _, concept := range []string{conceptPlatformSite, conceptPlatformPackage, "v1:pipelines:pipeline", "v1:campaigns:campaign"} {
		require.True(t, passesToAccountOwner(concept), "%s is something people build; it passes", concept)
	}
	for _, concept := range []string{"v1:campaigns:delivery", "v1:campaigns:recipient", "v1:platform:packageDeployment", "v1:pipelines:run"} {
		require.True(t, organizationKind(concept), "%s must be an organization kind, or this measures nothing", concept)
		require.False(t, passesToAccountOwner(concept), "%s is a record of what happened; it keeps who made it", concept)
	}
	t.Logf("pass: %v", accountPassKinds())
	stays := []string{}
	for name := range ownerStaysKinds {
		stays = append(stays, name)
	}
	sort.Strings(stays)
	t.Logf("stay: %v", stays)
}

// Every organization kind of the shipped corpus is decided one way or the
// other, so a kind added later is a decision and not a default.
func TestEveryOrganizationKindIsClassified(t *testing.T) {
	if _, err := LoadUnifiedConcepts(nil); err != nil {
		t.Fatalf("LoadUnifiedConcepts: %v", err)
	}
	for _, concept := range sortedConceptNames() {
		if !strings.HasPrefix(concept, "v1:campaigns:") && !strings.HasPrefix(concept, "v1:platform:") && !strings.HasPrefix(concept, "v1:pipelines:") {
			continue
		}
		if !organizationKind(concept) {
			continue
		}
		_, pass := ownerPassKinds[concept]
		_, stay := ownerStaysKinds[concept]
		if pass == stay {
			t.Errorf("%s is an organization kind and is on %s of ownerPassKinds and ownerStaysKinds "+
				"(account_row_pass.go). Decide: does somebody BUILD this (it passes to the account's owner "+
				"when its owner is removed), or is it a RECORD of something that happened (it keeps who made it)? "+
				"Put it on exactly one list, with its reason", concept, map[bool]string{true: "both", false: "neither"}[pass])
		}
	}
	for _, list := range []map[string]string{ownerPassKinds, ownerStaysKinds} {
		for concept, reason := range list {
			require.True(t, organizationKind(concept), "%s is listed but is not an organization kind; remove it from the list", concept)
			require.NotEmpty(t, strings.TrimSpace(reason), "%s is listed with no reason", concept)
		}
	}
}

// withHandOnTable creates the hand-on table in the engine's schema. The
// two-engine fixture copies only the row tables, so a test that wants the
// intent recorded says so.
func withHandOnTable(t *testing.T, e *MemQLEngine) {
	t.Helper()
	raw, err := os.ReadFile("../database/memory-nodes/migrations/20261129030000_account_hand_on.up.sql")
	require.NoError(t, err)
	_, err = e.database().ExecContext(context.Background(), string(raw))
	require.NoError(t, err)
}

// handOnFixture is the hierarchy fixture on two engines over one schema, with
// the hand-on table.
func handOnFixture(t *testing.T) (*MemQLEngine, *MemQLEngine, string) {
	t.Helper()
	e, other, _, _, _ := livenessEngines(t)
	t.Cleanup(e.cache.close)
	t.Cleanup(other.cache.close)
	withHandOnTable(t, e)
	_, revision := seedHierarchy(t, e)
	return e, other, revision
}

// plantAccountSite stores a site row directly (no engine rule runs), so a
// test can place it under any account and owner spelling.
func plantAccountSite(t *testing.T, e *MemQLEngine, id, owner, account string) {
	t.Helper()
	payload := map[string]any{
		"ownerUserId": owner, "title": id, "hostname": id + ".example.test",
		"status": "live", "kind": "spa", "bundleRef": "blob://sites/" + id + "/v1/",
	}
	if account != "" {
		payload["accountId"] = account
	}
	seedAuthorityFixture(t, e, conceptPlatformSite, id, payload)
}

func plantAccountPackage(t *testing.T, e *MemQLEngine, id, owner, account string) {
	t.Helper()
	seedAuthorityFixture(t, e, conceptPlatformPackage, id, map[string]any{
		"ownerUserId": owner, "accountId": account, "name": id, "sourceKind": "artifact", "status": "active",
	})
}

func rowOwner(t *testing.T, e *MemQLEngine, concept, id string) string {
	t.Helper()
	row, found, err := authorityRow(context.Background(), e.database(), concept, id)
	require.NoError(t, err)
	require.True(t, found, "%s %s", concept, id)
	return BareShortId(stringFromAny(accountRowPayload(row)["ownerUserId"]))
}

// clientOwnerChange runs one access change as client-owner, the owner of
// "client" in the hierarchy fixture.
func clientOwnerChange(t *testing.T, e *MemQLEngine, revision string, args map[string]any) {
	t.Helper()
	args["revision"] = revision
	_, err := hierarchyCall(t, e, "client-owner", auth.Role("viewer"), "client", args)
	require.NoError(t, err)
}

func removeDeveloperA(t *testing.T, e *MemQLEngine, revision string) {
	t.Helper()
	clientOwnerChange(t, e, revision, map[string]any{"operation": "members", "userIds": []string{"developer-a"}, "remove": true})
}

type handOnIntent struct {
	Account   string     `bun:"account_id"`
	Person    string     `bun:"from_user_id"`
	Done      *time.Time `bun:"done_at"`
	Moved     int        `bun:"rows_moved"`
	Attempts  int        `bun:"attempts"`
	NextAt    time.Time  `bun:"next_attempt_at"`
	LastError *string    `bun:"last_error"`
}

func handOnIntents(t *testing.T, e *MemQLEngine) []handOnIntent {
	t.Helper()
	var out []handOnIntent
	require.NoError(t, e.database().NewRaw(`SELECT account_id, from_user_id, done_at, rows_moved, attempts, next_attempt_at, last_error FROM account_owner_hand_on ORDER BY requested_at`).Scan(context.Background(), &out))
	return out
}

func plantHandOnIntent(t *testing.T, e *MemQLEngine, account, person string) {
	t.Helper()
	_, err := e.database().ExecContext(context.Background(), `INSERT INTO account_owner_hand_on (account_id, from_user_id) VALUES (?, ?)`, account, person)
	require.NoError(t, err)
}

func handOnWrites(t *testing.T, e *MemQLEngine, concept, id string) int {
	t.Helper()
	var n int
	require.NoError(t, e.database().NewRaw(`SELECT count(*) FROM "MemoryNodes" WHERE concept = ? AND id = ? AND "createdBy" = ?`,
		concept, concept+":"+id, "system:"+accountRowPassActor).Scan(context.Background(), &n))
	return n
}

func TestARemovedMembersSiteAndPackagePassToTheAccountOwner(t *testing.T) {
	e, _, revision := handOnFixture(t)
	plantAccountSite(t, e, "a3-site", "developer-a", "client")
	plantAccountPackage(t, e, "a3-package", "developer-a", "client")
	removeDeveloperA(t, e, revision)
	require.Equal(t, "client-owner", rowOwner(t, e, conceptPlatformSite, "a3-site"))
	require.Equal(t, "client-owner", rowOwner(t, e, conceptPlatformPackage, "a3-package"))
}

func TestARemovedMembersRecordsKeepTheirOwner(t *testing.T) {
	e, _, revision := handOnFixture(t)
	plantAccountSite(t, e, "a3-built", "developer-a", "client")
	seedAuthorityFixture(t, e, "v1:campaigns:delivery", "a3-delivery", map[string]any{"ownerUserId": "developer-a", "accountId": "client"})
	seedAuthorityFixture(t, e, "v1:pipelines:run", "a3-run", map[string]any{"ownerUserId": "developer-a", "accountId": "client"})
	removeDeveloperA(t, e, revision)
	require.Equal(t, "client-owner", rowOwner(t, e, conceptPlatformSite, "a3-built"), "positive control: the site passed")
	require.Equal(t, "developer-a", rowOwner(t, e, "v1:campaigns:delivery", "a3-delivery"))
	require.Equal(t, "developer-a", rowOwner(t, e, "v1:pipelines:run", "a3-run"))
}

func TestTheRemovedMembersRowsElsewhereStay(t *testing.T) {
	e, _, revision := handOnFixture(t)
	plantAccountSite(t, e, "a3-other", "developer-a", "other")
	plantAccountSite(t, e, "a3-none", "developer-a", "")
	plantAccountSite(t, e, "a3-peer", "developer-b", "client")
	removeDeveloperA(t, e, revision)
	require.Equal(t, "developer-a", rowOwner(t, e, conceptPlatformSite, "a3-other"), "a row under another account stays")
	require.Equal(t, "developer-a", rowOwner(t, e, conceptPlatformSite, "a3-none"), "a row with no account stays")
	require.Equal(t, "developer-b", rowOwner(t, e, conceptPlatformSite, "a3-peer"), "a member who stays keeps their rows")
}

func TestTheRemovedMembersSourceConnectionStays(t *testing.T) {
	e, _, revision := handOnFixture(t)
	seedAuthorityFixture(t, e, conceptPlatformSourceConnection, "a3-connection", map[string]any{
		"ownerUserId": "developer-a", "accountId": "client", "credentialId": "cred-a3", "installationId": "1",
		"providerAccountId": "1", "accountLogin": "developer-a", "accountType": "User", "status": "active",
	})
	removeDeveloperA(t, e, revision)
	require.Equal(t, "developer-a", rowOwner(t, e, conceptPlatformSourceConnection, "a3-connection"))
}

func TestAMemberWhoLeavesPassesTheirThingsToo(t *testing.T) {
	e, _, _ := handOnFixture(t)
	plantAccountSite(t, e, "a3-leaver", "developer-a", "client")
	_, err := hierarchyCall(t, e, "developer-a", auth.Role("viewer"), "client", map[string]any{"operation": "leave", "groupId": "acct-client"})
	require.NoError(t, err)
	require.Equal(t, "client-owner", rowOwner(t, e, conceptPlatformSite, "a3-leaver"))
}

func TestBothSpellingsOfTheIdsAreFound(t *testing.T) {
	e, _, revision := handOnFixture(t)
	plantAccountSite(t, e, "a3-canonical", conceptIdentityUser+":developer-a", accountCanonicalPrefix+"client")
	plantAccountSite(t, e, "a3-bare", "developer-a", "client")
	removeDeveloperA(t, e, revision)
	require.Equal(t, "client-owner", rowOwner(t, e, conceptPlatformSite, "a3-canonical"))
	require.Equal(t, "client-owner", rowOwner(t, e, conceptPlatformSite, "a3-bare"))
}

// A removal from a custom group is not a removal from the account: the person
// still belongs to it, so their rows stay theirs and no intent is written.
func TestRemovingFromACustomGroupPassesNothing(t *testing.T) {
	e, _, revision := handOnFixture(t)
	plantAccountSite(t, e, "a3-grouped", "developer-a", "client")
	state, err := hierarchyCall(t, e, "client-owner", auth.Role("viewer"), "client", map[string]any{"revision": revision, "operation": "createGroup", "name": "Reviewers"})
	require.NoError(t, err)
	groupID := fmt.Sprint(state["groupId"])
	revision = fmt.Sprint(state["revision"])
	state, err = hierarchyCall(t, e, "client-owner", auth.Role("viewer"), "client", map[string]any{"revision": revision, "operation": "groupMembers", "groupId": groupID, "userIds": []string{"developer-a"}})
	require.NoError(t, err)
	clientOwnerChange(t, e, fmt.Sprint(state["revision"]), map[string]any{"operation": "groupMembers", "groupId": groupID, "userIds": []string{"developer-a"}, "remove": true})
	require.Equal(t, "developer-a", rowOwner(t, e, conceptPlatformSite, "a3-grouped"))
	require.Empty(t, handOnIntents(t, e))
}

func TestRemovingFromThePrimaryAccountPassesNothing(t *testing.T) {
	e, _, _, _, _ := livenessEngines(t)
	t.Cleanup(e.cache.close)
	withHandOnTable(t, e)
	seedPrincipal(t, e, "primary-owner", auth.RoleOwner)
	seedPrincipal(t, e, "staffer", auth.Role("user"))
	seedAccountOwnedBy(t, e, "primary-owner", auth.RoleOwner, "self", "Primary")
	seedGroup(t, e, "acct-self", "Primary", "account", "self")
	seedMembership(t, e, "acct-self", "staffer", "active")
	plantAccountSite(t, e, "a3-primary", "staffer", "self")
	state, err := hierarchyCall(t, e, "primary-owner", auth.RoleOwner, "self", nil)
	require.NoError(t, err)
	_, err = hierarchyCall(t, e, "primary-owner", auth.RoleOwner, "self", map[string]any{"revision": state["revision"], "operation": "members", "userIds": []string{"staffer"}, "remove": true})
	require.NoError(t, err)
	row, _, err := authorityRow(context.Background(), e.database(), conceptIdentityGroupMembership, "acct-self-staffer")
	require.NoError(t, err)
	require.Equal(t, "removed", accountRowPayload(row)["status"], "the removal itself happened")
	require.Equal(t, "staffer", rowOwner(t, e, conceptPlatformSite, "a3-primary"))
	require.Empty(t, handOnIntents(t, e))
}

// The mark lets only the cluster acting past the owner restore: a person's
// context carrying it, with internal origin, still has the stored owner put
// back.
func TestAPersonCarryingTheHandOnMarkDoesNotChangeTheOwner(t *testing.T) {
	e, _, _ := handOnFixture(t)
	plantAccountSite(t, e, "a3-marked", "developer-a", "client")
	ctx := contextWithOwnerHandOn(auth.ContextWithInternalOrigin(clusterOwnerCtx("primary-owner")))
	_, err := e.Execute(ctx, fmt.Sprintf(`insert(%s, id=%s, payload={"ownerUserId": "client-owner"})`,
		langparser.QuoteString(conceptPlatformSite), langparser.QuoteString(conceptPlatformSite+":a3-marked")))
	require.NoError(t, err)
	require.Equal(t, "developer-a", rowOwner(t, e, conceptPlatformSite, "a3-marked"))
}

// What integrations/identity's whole-user transfer does today to a site
// recorded under an account. Its write is reassignRow's, reproduced here
// exactly (that package imports this one and has no database harness): a raw
// insert naming only the owner field, under the calling cluster owner's
// context with internal origin. Measured on this branch:
//   - a site recorded under an account: the write SUCCEEDS, so the transfer
//     counts the row as moved, and the engine's organization owner restore
//     puts the stored owner back, so nothing moved;
//   - a site with no account: the write is REFUSED (organization_required),
//     which fails the whole transfer partway.
//
// This pins the finding for the owner; Task A3 does not change the transfer.
func TestTheWholeUserTransfersWriteLeavesAnAccountSitesOwner(t *testing.T) {
	e, _, _ := handOnFixture(t)
	plantAccountSite(t, e, "a3-transfer", "developer-a", "client")
	plantAccountSite(t, e, "a3-transfer-untied", "developer-a", "")
	transfer := func(id string) error {
		_, err := e.Execute(auth.ContextWithInternalOrigin(clusterOwnerCtx("primary-owner")), fmt.Sprintf(`insert(%s, id=%s, payload={"ownerUserId": "client-owner"})`,
			langparser.QuoteString(conceptPlatformSite), langparser.QuoteString(conceptPlatformSite+":"+id)))
		return err
	}
	require.NoError(t, transfer("a3-transfer"), "the write succeeds, so the transfer counts the row as moved")
	require.Equal(t, "developer-a", rowOwner(t, e, conceptPlatformSite, "a3-transfer"), "and the account-recorded site keeps its owner")
	require.ErrorContains(t, transfer("a3-transfer-untied"), "organization_required", "a site with no account refuses the transfer's write")
	require.Equal(t, "developer-a", rowOwner(t, e, conceptPlatformSite, "a3-transfer-untied"))
}

func TestTheHandOnIntentIsWrittenWithTheRemovalAndDone(t *testing.T) {
	e, _, revision := handOnFixture(t)
	plantAccountSite(t, e, "a3-intent", "developer-a", "client")
	removeDeveloperA(t, e, revision)
	intents := handOnIntents(t, e)
	require.Len(t, intents, 1)
	require.Equal(t, "client", intents[0].Account)
	require.Equal(t, "developer-a", intents[0].Person)
	require.NotNil(t, intents[0].Done)
	require.Equal(t, 1, intents[0].Moved)
}

// Before the migration has run, the removal records no intent and hands the
// rows on directly after its commit.
func TestARemovalWithTheTableMissingStillHandsTheRowsOn(t *testing.T) {
	e, _, revision := hierarchyFixture(t)
	plantAccountSite(t, e, "a3-notable", "developer-a", "client")
	removeDeveloperA(t, e, revision)
	row, _, err := authorityRow(context.Background(), e.database(), conceptIdentityGroupMembership, "acct-client-developer-a")
	require.NoError(t, err)
	require.Equal(t, "removed", accountRowPayload(row)["status"])
	require.Equal(t, "client-owner", rowOwner(t, e, conceptPlatformSite, "a3-notable"))
	done, err := e.RunPendingAccountHandOns(context.Background())
	require.NoError(t, err, "a missing table answers nothing to do")
	require.Zero(t, done)
}

func handOnIntentFor(t *testing.T, e *MemQLEngine, account, person string) handOnIntent {
	t.Helper()
	for _, in := range handOnIntents(t, e) {
		if in.Account == account && in.Person == person {
			return in
		}
	}
	t.Fatalf("no hand-on intent for %s/%s", account, person)
	return handOnIntent{}
}

// A failing intent backs off and does not hold up a newer intent for another
// account; once its time has come and its cause is repaired, it completes.
func TestAFailingHandOnBacksOffAndBlocksNothing(t *testing.T) {
	e, _, _ := handOnFixture(t)
	// An account whose row names no owner: the pass has nobody to hand to.
	seedAuthorityFixture(t, e, conceptAccount, "ownerless", map[string]any{"name": "Ownerless", "status": "active", "domainStatus": "unverified", "allowedApps": []string{"app:deployables"}})
	plantAccountSite(t, e, "a3-ownerless", "stranger", "ownerless")
	plantHandOnIntent(t, e, "ownerless", "stranger")
	plantAccountSite(t, e, "a3-fine", "stranger", "client")
	plantHandOnIntent(t, e, "client", "stranger")
	before := time.Now()
	done, err := e.RunPendingAccountHandOns(context.Background())
	require.Error(t, err)
	require.Equal(t, 1, done, "the other account's intent is done in the same call")
	require.NotNil(t, handOnIntentFor(t, e, "client", "stranger").Done)
	require.Equal(t, "client-owner", rowOwner(t, e, conceptPlatformSite, "a3-fine"))
	failed := handOnIntentFor(t, e, "ownerless", "stranger")
	require.Nil(t, failed.Done)
	require.Equal(t, 1, failed.Attempts)
	require.True(t, failed.NextAt.After(before.Add(20*time.Second)), "the next attempt is pushed out: %s", failed.NextAt)
	require.NotNil(t, failed.LastError)
	require.Contains(t, *failed.LastError, "account_owner_required")

	// Not due yet: a run leaves it alone.
	done, err = e.RunPendingAccountHandOns(context.Background())
	require.NoError(t, err)
	require.Zero(t, done)
	require.Equal(t, 1, handOnIntentFor(t, e, "ownerless", "stranger").Attempts)

	// Its time comes and the cause is repaired: it completes.
	_, err = e.database().ExecContext(context.Background(), `UPDATE account_owner_hand_on SET next_attempt_at = now() - interval '1 second' WHERE account_id = 'ownerless'`)
	require.NoError(t, err)
	seedAuthorityFixture(t, e, conceptAccount, "ownerless", map[string]any{"name": "Ownerless", "status": "active", "ownerUserId": "client-owner", "domainStatus": "unverified", "allowedApps": []string{"app:deployables"}})
	done, err = e.RunPendingAccountHandOns(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, done)
	require.NotNil(t, handOnIntentFor(t, e, "ownerless", "stranger").Done)
	require.Equal(t, "client-owner", rowOwner(t, e, conceptPlatformSite, "a3-ownerless"))
}

// An intent that has failed for a long time still backs off by at most an
// hour, and its bookkeeping does not error (an uncapped 30s * 2^attempts is
// out of interval range from attempts 39), so it blocks nothing.
func TestALongFailingHandOnStillBacksOffAnHour(t *testing.T) {
	e, _, _ := handOnFixture(t)
	seedAuthorityFixture(t, e, conceptAccount, "ownerless", map[string]any{"name": "Ownerless", "status": "active", "domainStatus": "unverified", "allowedApps": []string{"app:deployables"}})
	plantHandOnIntent(t, e, "ownerless", "stranger")
	_, err := e.database().ExecContext(context.Background(), `UPDATE account_owner_hand_on SET attempts = 40 WHERE account_id = 'ownerless'`)
	require.NoError(t, err)
	plantAccountSite(t, e, "a3-after-long", "stranger", "client")
	plantHandOnIntent(t, e, "client", "stranger")
	before := time.Now()
	done, err := e.RunPendingAccountHandOns(context.Background())
	require.Error(t, err, "the ownerless intent fails again")
	require.NotContains(t, err.Error(), "out of range")
	require.Equal(t, 1, done, "the other account's intent is done in the same call")
	require.NotNil(t, handOnIntentFor(t, e, "client", "stranger").Done)
	failed := handOnIntentFor(t, e, "ownerless", "stranger")
	require.Equal(t, 41, failed.Attempts)
	require.WithinDuration(t, before.Add(time.Hour), failed.NextAt, 2*time.Minute)
}

// An archived account's intent completes with nothing moved.
func TestAnArchivedAccountsHandOnCompletesWithNothingMoved(t *testing.T) {
	e, _, _ := handOnFixture(t)
	seedAuthorityFixture(t, e, conceptAccount, "archived", map[string]any{"name": "Archived", "status": "archived", "ownerUserId": "client-owner", "domainStatus": "unverified"})
	plantAccountSite(t, e, "a3-archived", "stranger", "archived")
	plantHandOnIntent(t, e, "archived", "stranger")
	done, err := e.RunPendingAccountHandOns(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, done)
	in := handOnIntentFor(t, e, "archived", "stranger")
	require.NotNil(t, in.Done)
	require.Zero(t, in.Moved)
	require.Equal(t, "stranger", rowOwner(t, e, conceptPlatformSite, "a3-archived"))
}

// A person's removal works only the intents of the account it changed.
func TestTheRequestPathLeavesAnotherAccountsIntent(t *testing.T) {
	e, _, revision := handOnFixture(t)
	plantAccountSite(t, e, "a3-elsewhere", "stranger", "other")
	plantHandOnIntent(t, e, "other", "stranger")
	removeDeveloperA(t, e, revision)
	require.NotNil(t, handOnIntentFor(t, e, "client", "developer-a").Done)
	require.Nil(t, handOnIntentFor(t, e, "other", "stranger").Done, "another account's backlog is not this request's")
	require.Equal(t, "stranger", rowOwner(t, e, conceptPlatformSite, "a3-elsewhere"))
}

// An intent a run could not finish stays open, and the other replica
// finishes it.
func TestAnOpenHandOnIsFinishedOnTheOtherEngine(t *testing.T) {
	e, other, _ := handOnFixture(t)
	plantAccountSite(t, e, "a3-open", "stranger", "client")
	plantHandOnIntent(t, e, "client", "stranger")
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := e.RunPendingAccountHandOns(cancelled)
	require.Error(t, err)
	intents := handOnIntents(t, e)
	require.Len(t, intents, 1)
	require.Nil(t, intents[0].Done, "a failed run leaves the intent open")
	require.Equal(t, "stranger", rowOwner(t, e, conceptPlatformSite, "a3-open"))
	done, err := other.RunPendingAccountHandOns(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, done)
	require.Equal(t, "client-owner", rowOwner(t, e, conceptPlatformSite, "a3-open"))
	intents = handOnIntents(t, e)
	require.NotNil(t, intents[0].Done)
	require.Equal(t, 1, intents[0].Moved)
}

// A person back in the account before the run keeps their rows, and the
// intent completes with nothing moved.
func TestAPersonAddedBackBeforeTheRunKeepsTheirRows(t *testing.T) {
	e, _, _ := handOnFixture(t)
	plantAccountSite(t, e, "a3-back", "developer-a", "client")
	plantHandOnIntent(t, e, "client", "developer-a")
	done, err := e.RunPendingAccountHandOns(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, done)
	require.Equal(t, "developer-a", rowOwner(t, e, conceptPlatformSite, "a3-back"))
	intents := handOnIntents(t, e)
	require.NotNil(t, intents[0].Done)
	require.Zero(t, intents[0].Moved)
}

func TestTwoEnginesHandOnEachRowOnce(t *testing.T) {
	e, other, _ := handOnFixture(t)
	plantAccountSite(t, e, "a3-race-1", "stranger", "client")
	plantAccountSite(t, e, "a3-race-2", "stranger", "client")
	plantHandOnIntent(t, e, "client", "stranger")
	var wg sync.WaitGroup
	errs := make([]error, 2)
	totals := make([]int, 2)
	for i, eng := range []*MemQLEngine{e, other} {
		wg.Add(1)
		go func(i int, eng *MemQLEngine) {
			defer wg.Done()
			totals[i], errs[i] = eng.RunPendingAccountHandOns(context.Background())
		}(i, eng)
	}
	wg.Wait()
	require.NoError(t, errs[0])
	require.NoError(t, errs[1])
	require.Equal(t, 1, totals[0]+totals[1], "one engine completes the intent")
	for _, id := range []string{"a3-race-1", "a3-race-2"} {
		require.Equal(t, "client-owner", rowOwner(t, e, conceptPlatformSite, id))
		require.Equal(t, 1, handOnWrites(t, e, conceptPlatformSite, id), "%s is handed on once", id)
	}
}

func sortedConceptNames() []string {
	names := []string{}
	for name := range memorynodes.All() {
		names = append(names, name)
	}
	sort.Strings(names)
	return names
}
