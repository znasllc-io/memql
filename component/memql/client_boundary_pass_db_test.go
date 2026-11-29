package memql

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
)

// The one-time pass that readies what already exists for the client boundary
// (client_boundary_pass.go).

// withBoundaryTables creates the pass's two tables in the engine's schema.
// The two-engine fixture copies only the row tables.
func withBoundaryTables(t *testing.T, e *MemQLEngine) {
	t.Helper()
	raw, err := os.ReadFile("../database/memory-nodes/migrations/20261129050000_client_boundary.up.sql")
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

// plantClientMembership stores a membership row of acct-client directly, the
// way somebody outside the account (or the account, long ago) left it: origin
// added, no approval. role "" stores no role at all.
func plantClientMembership(t *testing.T, e *MemQLEngine, userID, status, role string) {
	t.Helper()
	payload := map[string]any{
		"groupId": conceptIdentityGroup + ":acct-client", "userId": conceptIdentityUser + ":" + userID, "accountId": conceptAccount + ":client",
		"ownerUserId": "", "origin": "added", "status": status, "addedBy": "primary-owner",
	}
	if role != "" {
		payload["organizationRole"] = role
	}
	seedAuthorityFixture(t, e, conceptIdentityGroupMembership, "acct-client-"+userID, payload)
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

func TestThePassPlacesABuilderWithNoRowAsADeveloper(t *testing.T) {
	e, _, _ := boundaryFixture(t)
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	plantAccountSite(t, e, "a5-site", "dev", "client")
	require.Equal(t, auth.AccountRole(""), boundaryState(t, e, "client").inAccount("dev"), "precondition: dev is in no account")
	_, found := membershipPayload(t, e, "acct-client", "dev")
	require.False(t, found, "precondition: dev has no membership row there")

	require.True(t, runBoundaryPass(t, e))

	require.Equal(t, auth.AccountDeveloper, boundaryState(t, e, "client").inAccount("dev"))
	p, found := membershipPayload(t, e, "acct-client", "dev")
	require.True(t, found)
	require.Equal(t, membershipOriginBoundary, p["origin"])
	require.Equal(t, "developer", p["organizationRole"])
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
	require.Equal(t, "client-owner", p["clientApprovedBy"], "the account's own approval is left as it was")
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
	// Something a second pass would act on: a site dev built in another account.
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

	outcome, err := e.runClientBoundaryPass(context.Background())
	require.NoError(t, err)
	require.Equal(t, clientBoundaryNoOwner, outcome, "a cluster with no owner is waited for, and the caller can say why")
	require.Equal(t, versions, allRowVersions(t, e), "nothing is written while waiting")
	var completed int
	require.NoError(t, e.database().NewRaw(`SELECT count(*) FROM client_boundary_state WHERE pass_completed_at IS NOT NULL`).Scan(context.Background(), &completed))
	require.Zero(t, completed)

	seedPrincipal(t, e, "boss", auth.RoleOwner)
	require.True(t, runBoundaryPass(t, e))
	require.Equal(t, "boss", rowOwner(t, e, conceptAccount, "self"))
	require.Equal(t, auth.AccountDeveloper, boundaryState(t, e, "client").inAccount("dev"))
}

// The person the primary account names must hold the owner role. One who
// does not is primary staff below the owner, or nobody: exactly who must not
// be given a client account. The pass waits, as for no owner at all.
func TestThePassWaitsWhenThePrimaryAccountNamesSomebodyWhoIsNotAnOwner(t *testing.T) {
	e, _, _ := hierarchyOnTwoEngines(t)
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	seedSelfAccount(t, e, "dev")
	seedAccountOwnedBy(t, e, "adm", auth.RoleAdmin, "built", "Built")
	versions := allRowVersions(t, e)

	outcome, err := e.runClientBoundaryPass(context.Background())
	require.NoError(t, err)
	require.Equal(t, clientBoundaryNoOwner, outcome)
	require.Equal(t, versions, allRowVersions(t, e), "nothing is written while waiting")
	require.Equal(t, "adm", rowOwner(t, e, conceptAccount, "built"), "no account was given to somebody who is not the owner")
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

// An active membership somebody outside the account wrote counts after the
// pass exactly as it stands: the same role, the same writer, the same apps.
// The pass records the place a person has; it does not choose one, so a
// builder who holds a Viewer place stays a Viewer.
func TestThePassCountsAnActiveMembershipAsItStands(t *testing.T) {
	e, _, _ := boundaryFixture(t)
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	seedPrincipal(t, e, "adm", auth.RoleAdmin)
	seedPrincipal(t, e, "dev2", auth.RoleDeveloper)
	plantClientMembership(t, e, "dev", "active", "viewer")
	plantAccountSite(t, e, "a5-uncounted", "dev", "client")
	// No role at all, and nothing built: the place still counts, as a Viewer.
	plantClientMembership(t, e, "adm", "active", "")
	// And a builder with no row, so one notice carries both kinds of person.
	plantAccountSite(t, e, "a5-builder", "dev2", "client")
	for _, person := range []string{"dev", "adm"} {
		require.Equal(t, auth.AccountRole(""), boundaryState(t, e, "client").inAccount(person), "precondition: %s's row does not count", person)
	}

	require.True(t, runBoundaryPass(t, e))

	p, _ := membershipPayload(t, e, "acct-client", "dev")
	require.Equal(t, membershipOriginBoundary, p["origin"])
	require.Equal(t, "viewer", p["organizationRole"], "the role is not raised, although dev built something here")
	require.Equal(t, "primary-owner", p["addedBy"], "who added them is kept")
	require.Equal(t, "active", p["status"])
	require.NotContains(t, p, "clientApprovedBy")
	require.Equal(t, 2, boundaryMembershipVersions(t, e, "acct-client", "dev"), "the same row, appended once")
	require.Equal(t, auth.AccountViewer, boundaryState(t, e, "client").inAccount("dev"))

	p, _ = membershipPayload(t, e, "acct-client", "adm")
	require.Equal(t, membershipOriginBoundary, p["origin"])
	require.NotContains(t, p, "organizationRole", "a row with no role is not given one")
	require.Equal(t, auth.AccountViewer, boundaryState(t, e, "client").inAccount("adm"), "and counts as Viewer, as role() reads it")

	require.Equal(t, auth.AccountDeveloper, boundaryState(t, e, "client").inAccount("dev2"))
	require.Equal(t, []string{"adm", "dev", "dev2"}, noticePeople(t, e, "client"), "the notice lists who was made to count and who was placed")
}

// Whether a membership counts is asked of the row's own evidence, not of
// inAccount. The two agree wherever the account's own group row is there. For
// an account whose group row is missing (its group automation never ran)
// inAccount answers nobody at all, and a pass that went by it would write over
// a row the account itself approved and erase who approved it. Such a row is
// left exactly as it is, and a row nobody in the account gave is still made to
// count; both answer once the group exists.
func TestThePassLeavesAnApprovalAloneWhereTheAccountsGroupIsMissing(t *testing.T) {
	e, _, _ := boundaryFixture(t)
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	seedPrincipal(t, e, "adm", auth.RoleAdmin)
	seedAccountOwnedBy(t, e, "client-owner", auth.Role("viewer"), "groupless", "Groupless")
	member := func(user string, extra map[string]any) {
		payload := map[string]any{
			"groupId": conceptIdentityGroup + ":acct-groupless", "userId": conceptIdentityUser + ":" + user, "accountId": conceptAccount + ":groupless",
			"ownerUserId": "", "origin": "added", "status": "active", "addedBy": "client-owner", "organizationRole": "admin",
		}
		for k, v := range extra {
			payload[k] = v
		}
		seedAuthorityFixture(t, e, conceptIdentityGroupMembership, "acct-groupless-"+user, payload)
	}
	member("dev", map[string]any{"clientApprovedBy": "client-owner"})
	member("adm", nil)
	for _, person := range []string{"dev", "adm"} {
		require.Equal(t, auth.AccountRole(""), boundaryState(t, e, "groupless").inAccount(person), "precondition: with no group row inAccount answers nobody")
	}

	require.True(t, runBoundaryPass(t, e))

	require.Equal(t, 1, boundaryMembershipVersions(t, e, "acct-groupless", "dev"), "a row the account approved was written over")
	p, _ := membershipPayload(t, e, "acct-groupless", "dev")
	require.Equal(t, "client-owner", p["clientApprovedBy"])
	require.Equal(t, "added", p["origin"])
	p, _ = membershipPayload(t, e, "acct-groupless", "adm")
	require.Equal(t, membershipOriginBoundary, p["origin"], "a row nobody in the account gave is made to count")
	require.Equal(t, "admin", p["organizationRole"])
	require.Equal(t, []string{"adm"}, noticePeople(t, e, "groupless"))

	seedGroup(t, e, "acct-groupless", "Groupless", "account", "groupless")
	require.Equal(t, auth.AccountAdmin, boundaryState(t, e, "groupless").inAccount("dev"))
	require.Equal(t, auth.AccountAdmin, boundaryState(t, e, "groupless").inAccount("adm"))
}

// On main an ownership transfer leaves the previous owner a Developer row of
// origin added that nobody in the account approved. Under client approval
// that row does not count, so without the pass the previous owner of every
// account transferred before this release would fall out of it.
func TestThePassKeepsThePreviousOwnerOfATransferMadeBeforeIt(t *testing.T) {
	e, _, _ := boundaryFixture(t)
	plantClientMembership(t, e, "primary-owner", "active", "developer")
	require.Equal(t, auth.AccountRole(""), boundaryState(t, e, "client").inAccount("primary-owner"), "precondition: main's row does not count")

	require.True(t, runBoundaryPass(t, e))

	p, _ := membershipPayload(t, e, "acct-client", "primary-owner")
	require.Equal(t, membershipOriginBoundary, p["origin"])
	require.Equal(t, "developer", p["organizationRole"])
	require.Equal(t, auth.AccountDeveloper, boundaryState(t, e, "client").inAccount("primary-owner"))
	require.Contains(t, noticePeople(t, e, "client"), "primary-owner")
}

// thePassWaitsOnTheAuthorityLock reports whether the pass's writing
// transaction is waiting for the account authority lock: a session of this
// database that holds the pass's own lock (key 1) and is not yet granted the
// authority lock (key 0). Only the pass takes the first, so no other writer
// waiting on the authority lock can be mistaken for it.
func thePassWaitsOnTheAuthorityLock(t *testing.T, e *MemQLEngine) bool {
	t.Helper()
	var waiting int
	require.NoError(t, e.database().NewRaw(`SELECT count(*) FROM pg_locks waits JOIN pg_locks holds ON holds.pid = waits.pid
		WHERE waits.locktype = 'advisory' AND waits.classid = 1297173610 AND waits.objid = 0 AND NOT waits.granted
		AND holds.locktype = 'advisory' AND holds.classid = 1297173610 AND holds.objid = 1 AND holds.granted
		AND waits.database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(context.Background(), &waiting))
	return waiting > 0
}

// The walk that finds who built something needs no lock, so it comes before
// the locks: the account authority lock, which every identity write waits on,
// is held for the writes and not for the walk. Shown with no hook in the
// pass: the test holds the authority lock, lets the pass run up to it, and
// changes the rows behind its back. A pass that walked after taking the lock
// would see the changed rows and place nobody.
//
// The second half of the rule is shown the same way: a person the walk found
// who has a membership row by the time the pass holds the lock is judged by
// that row, here a removal, and is not placed over it.
func TestThePassReadsRowsBeforeItLocks(t *testing.T) {
	e, _, _ := boundaryFixture(t)
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	seedPrincipal(t, e, "dev2", auth.RoleDeveloper)
	plantAccountSite(t, e, "a5-early", "dev", "client")
	plantAccountSite(t, e, "a5-early-2", "dev2", "client")

	held, err := e.database().BeginTx(context.Background(), nil)
	require.NoError(t, err)
	released := false
	t.Cleanup(func() {
		if !released {
			_ = held.Rollback()
		}
	})
	_, err = held.ExecContext(context.Background(), accountAuthorityLock)
	require.NoError(t, err)

	type answer struct {
		done bool
		err  error
	}
	finished := make(chan answer, 1)
	go func() {
		done, err := e.RunClientBoundaryPass(context.Background())
		finished <- answer{done, err}
	}()
	require.Eventually(t, func() bool { return thePassWaitsOnTheAuthorityLock(t, e) }, 20*time.Second, 20*time.Millisecond,
		"the pass never reached the account authority lock")

	// Behind the pass's back, while it waits: dev's site gets another owner,
	// and dev2 gets a membership row the account's removal left.
	plantAccountSite(t, e, "a5-early", "client-owner", "client")
	plantClientMembership(t, e, "dev2", "removed", "developer")

	require.NoError(t, held.Rollback())
	released = true
	got := <-finished
	require.NoError(t, got.err)
	require.True(t, got.done)

	require.Equal(t, auth.AccountDeveloper, boundaryState(t, e, "client").inAccount("dev"),
		"dev was found by the walk made before the lock, and placed")
	p, _ := membershipPayload(t, e, "acct-client", "dev2")
	require.Equal(t, "removed", p["status"], "dev2 has a row by the time the pass holds the lock, and is judged by it")
	require.Equal(t, 1, boundaryMembershipVersions(t, e, "acct-client", "dev2"))
	require.Equal(t, []string{"dev"}, noticePeople(t, e, "client"))
}

// Everything the pass writes commits together or not at all. The failure here
// is a real one from the middle of a pass: by the time account "client" is
// reached the pass has already named the primary account's owner, and then it
// meets a membership the concept's schema refuses (a role no engine write could
// have stored). Nothing of the pass survives, the primary account's naming
// included, and it is not recorded as done.
func TestAPassThatFailsHalfWayLeavesNothing(t *testing.T) {
	e, _, _ := hierarchyOnTwoEngines(t)
	seedSelfAccount(t, e, "")
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	seedPrincipal(t, e, "dev2", auth.RoleDeveloper)
	plantClientMembership(t, e, "dev", "active", "owner")
	plantAccountSite(t, e, "a5-half", "dev2", "client")
	versions := allRowVersions(t, e)

	done, err := e.RunClientBoundaryPass(context.Background())
	require.ErrorContains(t, err, "client_boundary: account client")
	require.False(t, done)

	require.Equal(t, versions, allRowVersions(t, e), "a failed pass left row versions behind")
	named, err := namedPrimaryOwner(context.Background(), e.database())
	require.NoError(t, err)
	require.Empty(t, named, "the primary account was named by a pass that did not commit")
	_, found := membershipPayload(t, e, "acct-client", "dev2")
	require.False(t, found)
	require.Empty(t, boundaryNotices(t, e))
	var completed int
	require.NoError(t, e.database().NewRaw(`SELECT count(*) FROM client_boundary_state WHERE pass_completed_at IS NOT NULL`).Scan(context.Background(), &completed))
	require.Zero(t, completed)

	// Repaired, the same pass runs from the start and finishes.
	plantClientMembership(t, e, "dev", "active", "viewer")
	require.True(t, runBoundaryPass(t, e))
	require.Equal(t, auth.AccountViewer, boundaryState(t, e, "client").inAccount("dev"))
	require.Equal(t, auth.AccountDeveloper, boundaryState(t, e, "client").inAccount("dev2"))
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

// One line says what a run did, in counts: an operator reading the logs learns
// how much changed without the log carrying anybody's name.
func TestThePassSaysWhatItDid(t *testing.T) {
	e, _, _ := boundaryFixture(t)
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	seedPrincipal(t, e, "dev2", auth.RoleDeveloper)
	seedPrincipal(t, e, "adm", auth.RoleAdmin)
	plantAccountSite(t, e, "a5-said", "dev", "client")
	plantClientMembership(t, e, "dev2", "active", "viewer")
	seedAccountOwnedBy(t, e, "adm", auth.RoleAdmin, "built", "Built")
	var logs bytes.Buffer
	previous := e.Logger
	e.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	t.Cleanup(func() { e.Logger = previous })

	require.True(t, runBoundaryPass(t, e))

	var said map[string]any
	found := 0
	for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
		var entry map[string]any
		if json.Unmarshal(line, &entry) == nil && entry["msg"] == "client boundary pass ran" {
			said = entry
			found++
		}
	}
	require.Equal(t, 1, found, "one line for the run: %s", logs.String())
	require.EqualValues(t, 1, said["accountsMovedToThePrimaryOwner"])
	require.EqualValues(t, 1, said["membershipsMadeToCount"])
	require.EqualValues(t, 1, said["peoplePlaced"])
	require.EqualValues(t, 1, said["noticesWritten"])
	for _, name := range []string{"dev", "dev2", "adm", "client-owner", "primary-owner"} {
		require.NotContains(t, logs.String(), `"`+name+`"`, "the line carries counts, never who")
	}

	// A second call changes nothing and says nothing.
	logs.Reset()
	require.True(t, runBoundaryPass(t, e))
	require.NotContains(t, logs.String(), "client boundary pass ran")
}
