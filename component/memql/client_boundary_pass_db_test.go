package memql

import (
	"context"
	"encoding/json"
	"os"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
)

// Task A5 of the client approval plan: the one-time pass that makes the
// boundary's preconditions true for what already exists
// (client_boundary_pass.go).

// withBoundaryTables creates the pass's two tables in the engine's schema.
// The two-engine fixture copies only the row tables.
func withBoundaryTables(t *testing.T, e *MemQLEngine) {
	t.Helper()
	raw, err := os.ReadFile("../database/memory-nodes/migrations/20261129040000_client_boundary.up.sql")
	require.NoError(t, err)
	_, err = e.database().ExecContext(context.Background(), string(raw))
	require.NoError(t, err)
}

// seedSelfAccount stores the primary account row directly, naming owner, or
// nobody when owner is "".
func seedSelfAccount(t *testing.T, e *MemQLEngine, owner string) {
	t.Helper()
	payload := map[string]any{"name": "Primary", "status": "active", "domainStatus": "unverified"}
	if owner != "" {
		payload["ownerUserId"] = owner
	}
	seedAuthorityFixture(t, e, conceptAccount, "self", payload)
}

// hierarchyOnTwoEngines is the hierarchy fixture written through the first of
// two engines over one schema, with the pass's tables. The primary account is
// left to the test.
func hierarchyOnTwoEngines(t *testing.T) (*MemQLEngine, *MemQLEngine, string) {
	t.Helper()
	e, other, _, _, _ := livenessEngines(t)
	t.Cleanup(e.cache.close)
	t.Cleanup(other.cache.close)
	withBoundaryTables(t, e)
	_, revision := seedHierarchy(t, e)
	return e, other, revision
}

// boundaryFixture is hierarchyOnTwoEngines with a primary account naming
// primary-owner.
func boundaryFixture(t *testing.T) (*MemQLEngine, *MemQLEngine, string) {
	t.Helper()
	e, other, revision := hierarchyOnTwoEngines(t)
	seedSelfAccount(t, e, "primary-owner")
	return e, other, revision
}

func runBoundaryPass(t *testing.T, e *MemQLEngine) bool {
	t.Helper()
	done, err := e.RunClientBoundaryPass(context.Background())
	require.NoError(t, err)
	return done
}

func boundaryState(t *testing.T, e *MemQLEngine, account string) *accountAccessState {
	t.Helper()
	s, err := loadAccountAccess(context.Background(), e.database(), account)
	require.NoError(t, err)
	return s
}

func membershipPayload(t *testing.T, e *MemQLEngine, groupID, userID string) (map[string]any, bool) {
	t.Helper()
	row, found, err := authorityRow(context.Background(), e.database(), conceptIdentityGroupMembership, groupID+"-"+userID)
	require.NoError(t, err)
	return accountRowPayload(row), found
}

func boundaryMembershipVersions(t *testing.T, e *MemQLEngine, groupID, userID string) int {
	t.Helper()
	var n int
	require.NoError(t, e.database().NewRaw(`SELECT count(*) FROM "MemoryNodes" WHERE concept = ? AND id IN (?, ?)`,
		conceptIdentityGroupMembership, groupID+"-"+userID, conceptIdentityGroupMembership+":"+groupID+"-"+userID).Scan(context.Background(), &n))
	return n
}

func allRowVersions(t *testing.T, e *MemQLEngine) int {
	t.Helper()
	var n int
	require.NoError(t, e.database().NewRaw(`SELECT count(*) FROM "MemoryNodes"`).Scan(context.Background(), &n))
	return n
}

type boundaryNotice struct {
	Account string          `bun:"account_id"`
	Owner   string          `bun:"owner_user_id"`
	People  json.RawMessage `bun:"people"`
}

func boundaryNotices(t *testing.T, e *MemQLEngine) []boundaryNotice {
	t.Helper()
	var out []boundaryNotice
	require.NoError(t, e.database().NewRaw(`SELECT account_id, owner_user_id, people FROM client_boundary_notice ORDER BY account_id`).Scan(context.Background(), &out))
	return out
}

func TestThePassPlacesAPrimaryPersonWhoBuiltAClientsSite(t *testing.T) {
	e, _, _ := boundaryFixture(t)
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	plantAccountSite(t, e, "a5-site", "dev", "client")
	require.Equal(t, auth.AccountRole(""), boundaryState(t, e, "client").inAccount("dev"), "precondition: dev is in no account")

	require.True(t, runBoundaryPass(t, e))

	require.Equal(t, auth.AccountDeveloper, boundaryState(t, e, "client").inAccount("dev"))
	p, found := membershipPayload(t, e, "acct-client", "dev")
	require.True(t, found)
	require.Equal(t, membershipOriginBoundary, p["origin"])
	require.Empty(t, stringFromAny(p["addedBy"]), "the engine placed them; no person did")
	notices := boundaryNotices(t, e)
	require.Len(t, notices, 1)
	require.Equal(t, "client", notices[0].Account)
	require.Equal(t, "client-owner", notices[0].Owner)
	var people []map[string]string
	require.NoError(t, json.Unmarshal(notices[0].People, &people))
	require.Equal(t, []map[string]string{{"id": "dev", "name": "dev", "email": "dev@example.test"}}, people)
	require.Equal(t, "dev", rowOwner(t, e, conceptPlatformSite, "a5-site"), "the pass changes no built row's owner")
}

func TestThePassLeavesAPersonWhoBuiltNothing(t *testing.T) {
	e, _, _ := boundaryFixture(t)
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	require.True(t, runBoundaryPass(t, e))
	_, found := membershipPayload(t, e, "acct-client", "dev")
	require.False(t, found)
	require.Empty(t, boundaryNotices(t, e))
}

func TestThePassLeavesAPersonTheAccountAlreadyAdded(t *testing.T) {
	e, _, revision := boundaryFixture(t)
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	clientOwnerChange(t, e, revision, map[string]any{"operation": "members", "userIds": []string{"dev"}, "role": "developer"})
	require.Equal(t, auth.AccountDeveloper, boundaryState(t, e, "client").inAccount("dev"), "precondition: the account admitted dev")
	plantAccountSite(t, e, "a5-admitted", "dev", "client")
	before := boundaryMembershipVersions(t, e, "acct-client", "dev")

	require.True(t, runBoundaryPass(t, e))

	require.Equal(t, before, boundaryMembershipVersions(t, e, "acct-client", "dev"), "no second row version for a person already in")
	p, _ := membershipPayload(t, e, "acct-client", "dev")
	require.Equal(t, "added", p["origin"])
	require.Empty(t, boundaryNotices(t, e))
}

func TestThePassMovesADeveloperOwnedAccountToTheOwner(t *testing.T) {
	e, _, _ := boundaryFixture(t)
	seedAccountOwnedBy(t, e, "dev", auth.RoleDeveloper, "built", "Built")
	seedGroup(t, e, "acct-built", "Built", "account", "built")
	beforeRevision := stringFromAny(accountRowPayload(boundaryState(t, e, "built").account)["accessRevision"])

	require.True(t, runBoundaryPass(t, e))

	require.Equal(t, "primary-owner", rowOwner(t, e, conceptAccount, "built"))
	s := boundaryState(t, e, "built")
	require.Equal(t, auth.AccountDeveloper, s.inAccount("dev"))
	p, found := membershipPayload(t, e, "acct-built", "dev")
	require.True(t, found)
	require.Equal(t, membershipOriginBoundary, p["origin"])
	require.NotEqual(t, beforeRevision, stringFromAny(accountRowPayload(s.account)["accessRevision"]), "an open Accounts screen must not save over the pass")
	for _, notice := range boundaryNotices(t, e) {
		require.NotEqual(t, "built", notice.Account, "the primary owner needs no notice of their own account")
	}
}

func TestThePassRunsOnce(t *testing.T) {
	e, _, _ := boundaryFixture(t)
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	plantAccountSite(t, e, "a5-once", "dev", "client")
	require.True(t, runBoundaryPass(t, e))
	versions := allRowVersions(t, e)
	// Take the place away again: a second pass that ran would put it back.
	seedAuthorityFixture(t, e, conceptPlatformSite, "a5-once-later", map[string]any{
		"ownerUserId": "dev", "accountId": "other", "title": "later", "hostname": "later.example.test", "status": "live", "kind": "spa", "bundleRef": "blob://sites/later/v1/",
	})
	versions++
	require.True(t, runBoundaryPass(t, e))
	require.Equal(t, versions, allRowVersions(t, e), "the second call writes no row version")
	_, found := membershipPayload(t, e, "acct-other", "dev")
	require.False(t, found)
}

func TestTwoNodesRunningThePassPlaceEachPersonOnce(t *testing.T) {
	e, other, _ := boundaryFixture(t)
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	plantAccountSite(t, e, "a5-race", "dev", "client")
	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, eng := range []*MemQLEngine{e, other} {
		wg.Add(1)
		go func(eng *MemQLEngine) {
			defer wg.Done()
			<-start
			_, err := eng.RunClientBoundaryPass(context.Background())
			errs <- err
		}(eng)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	require.True(t, runBoundaryPass(t, e))
	require.True(t, runBoundaryPass(t, other))
	require.Equal(t, 1, boundaryMembershipVersions(t, e, "acct-client", "dev"))
	require.Len(t, boundaryNotices(t, e), 1)
}

func TestThePassSkipsThePrimaryAccount(t *testing.T) {
	e, _, _ := boundaryFixture(t)
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	plantAccountSite(t, e, "a5-primary", "dev", "self")
	require.True(t, runBoundaryPass(t, e))
	_, found := membershipPayload(t, e, "acct-self", "dev")
	require.False(t, found)
	require.Equal(t, "primary-owner", rowOwner(t, e, conceptAccount, "self"))
	require.Empty(t, boundaryNotices(t, e))
}

func TestThePassWaitsForAClusterWithNoOwner(t *testing.T) {
	e, other, _, _, _ := livenessEngines(t)
	t.Cleanup(e.cache.close)
	t.Cleanup(other.cache.close)
	withBoundaryTables(t, e)
	seedSelfAccount(t, e, "")
	seedAccountOwnedBy(t, e, "client-person", auth.Role("viewer"), "client", "Client")
	seedGroup(t, e, "acct-client", "Client", "account", "client")
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	plantAccountSite(t, e, "a5-wait", "dev", "client")
	versions := allRowVersions(t, e)

	done, err := e.RunClientBoundaryPass(context.Background())
	require.NoError(t, err)
	require.False(t, done, "a cluster with no owner is waited for")
	require.Equal(t, versions, allRowVersions(t, e), "nothing is written while waiting")
	var completed int
	require.NoError(t, e.database().NewRaw(`SELECT count(*) FROM client_boundary_state WHERE pass_completed_at IS NOT NULL`).Scan(context.Background(), &completed))
	require.Zero(t, completed)

	seedPrincipal(t, e, "boss", auth.RoleOwner)
	require.True(t, runBoundaryPass(t, e))
	require.Equal(t, "boss", rowOwner(t, e, conceptAccount, "self"))
	require.Equal(t, auth.AccountDeveloper, boundaryState(t, e, "client").inAccount("dev"))
}

func TestThePassNamesThePrimaryAccountsOwner(t *testing.T) {
	e, _, _ := hierarchyOnTwoEngines(t)
	seedSelfAccount(t, e, "")
	named, err := namedPrimaryOwner(context.Background(), e.database())
	require.NoError(t, err)
	require.Empty(t, named, "precondition: self names nobody")

	require.True(t, runBoundaryPass(t, e))

	named, err = namedPrimaryOwner(context.Background(), e.database())
	require.NoError(t, err)
	require.Equal(t, "primary-owner", named)
}

// plantClientMembership stores a membership row of acct-client directly, the
// way somebody outside the account (or the account, long ago) left it.
func plantClientMembership(t *testing.T, e *MemQLEngine, userID, status, role string) {
	t.Helper()
	seedAuthorityFixture(t, e, conceptIdentityGroupMembership, "acct-client-"+userID, map[string]any{
		"groupId": conceptIdentityGroup + ":acct-client", "userId": conceptIdentityUser + ":" + userID, "accountId": conceptAccount + ":client",
		"ownerUserId": "", "origin": "added", "status": status, "addedBy": "primary-owner", "organizationRole": role,
	})
}

func noticePeople(t *testing.T, e *MemQLEngine, account string) []string {
	t.Helper()
	ids := []string{}
	for _, notice := range boundaryNotices(t, e) {
		if notice.Account != account {
			continue
		}
		var people []map[string]string
		require.NoError(t, json.Unmarshal(notice.People, &people))
		for _, p := range people {
			ids = append(ids, p["id"])
		}
	}
	return ids
}

// A person the account removed is left exactly as the account left them: not
// put back, not told about, and still the owner of what they built there.
func TestThePassLeavesOutSomebodyTheAccountRemoved(t *testing.T) {
	e, _, _ := boundaryFixture(t)
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	plantClientMembership(t, e, "dev", "removed", "viewer")
	plantAccountSite(t, e, "a5-removed", "dev", "client")

	require.True(t, runBoundaryPass(t, e))

	require.Equal(t, 1, boundaryMembershipVersions(t, e, "acct-client", "dev"), "the account's removal stands: no new version")
	p, _ := membershipPayload(t, e, "acct-client", "dev")
	require.Equal(t, "removed", p["status"])
	require.Equal(t, auth.AccountRole(""), boundaryState(t, e, "client").inAccount("dev"))
	require.NotContains(t, noticePeople(t, e, "client"), "dev")
	require.Equal(t, "dev", rowOwner(t, e, conceptPlatformSite, "a5-removed"), "what they built keeps them as its owner")
}

func TestThePassCountsAnActiveMembershipNobodyInTheAccountGave(t *testing.T) {
	e, _, _ := boundaryFixture(t)
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	plantClientMembership(t, e, "dev", "active", "viewer")
	plantAccountSite(t, e, "a5-uncounted", "dev", "client")
	require.Equal(t, auth.AccountRole(""), boundaryState(t, e, "client").inAccount("dev"), "precondition: the row does not count")

	require.True(t, runBoundaryPass(t, e))

	p, _ := membershipPayload(t, e, "acct-client", "dev")
	require.Equal(t, "developer", p["organizationRole"])
	require.Equal(t, membershipOriginBoundary, p["origin"])
	require.Equal(t, auth.AccountDeveloper, boundaryState(t, e, "client").inAccount("dev"))
	require.Contains(t, noticePeople(t, e, "client"), "dev")
}

func TestThePassTellsNobodyWhenTheOwnerIsPrimaryStaff(t *testing.T) {
	e, _, _ := boundaryFixture(t)
	seedPrincipal(t, e, "adm", auth.RoleAdmin)
	plantAccountSite(t, e, "a5-staff", "adm", "other")

	require.True(t, runBoundaryPass(t, e))

	require.Equal(t, auth.AccountDeveloper, boundaryState(t, e, "other").inAccount("adm"), "the person is placed")
	for _, notice := range boundaryNotices(t, e) {
		require.NotEqual(t, "other", notice.Account, "an account the primary owner owns gets no notice")
	}
}

func TestThePassAdvancesTheRevisionOfAnAccountItChanged(t *testing.T) {
	e, _, _ := boundaryFixture(t)
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	plantAccountSite(t, e, "a5-revision", "dev", "client")
	revision := func(account string) string {
		return stringFromAny(accountRowPayload(boundaryState(t, e, account).account)["accessRevision"])
	}
	clientBefore, otherBefore := revision("client"), revision("other")

	require.True(t, runBoundaryPass(t, e))

	require.NotEqual(t, clientBefore, revision("client"), "the account the pass placed somebody in")
	require.Equal(t, otherBefore, revision("other"), "an account the pass did not touch")
}
