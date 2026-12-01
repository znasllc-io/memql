package memql

import (
	"bytes"
	"context"
	"encoding/json"
	"go/ast"
	"go/parser"
	"go/token"
	"log/slog"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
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
	_, done, err := e.RunClientBoundaryPass(context.Background())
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
			_, _, err := eng.RunClientBoundaryPass(context.Background())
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

	_, outcome, err := e.runClientBoundaryPass(context.Background())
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

	_, outcome, err := e.runClientBoundaryPass(context.Background())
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
		_, done, err := e.RunClientBoundaryPass(context.Background())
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

	_, done, err := e.RunClientBoundaryPass(context.Background())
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

// clientApprovalAudits is the payloads of every audit event a run of the pass
// wrote, oldest first.
func clientApprovalAudits(t *testing.T, e *MemQLEngine) []map[string]any {
	t.Helper()
	var rows []memorynodes.MemoryNode
	require.NoError(t, e.database().NewSelect().Model(&rows).Where("concept = ?", conceptIdentityAuditEvent).
		Where("payload->>'action' = ?", clientApprovalAuditAction).OrderExpr(`"createdAt" ASC`).Scan(context.Background()))
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		out = append(out, accountRowPayload(row))
	}
	return out
}

// withoutTheRunsAudit is ids, the rows a run wrote, less its one audit event:
// the plan is what the run wrote to accounts and memberships, and the audit is
// the record of the run (TestARunRecordsWhoRanItAndWhatItChanged).
func withoutTheRunsAudit(t *testing.T, ids []string) []string {
	t.Helper()
	out, audits := []string{}, 0
	for _, id := range ids {
		if strings.HasPrefix(id, conceptIdentityAuditEvent+":") {
			audits++
			continue
		}
		out = append(out, id)
	}
	require.Equal(t, 1, audits, "the run wrote %d audit events, want one: %v", audits, ids)
	return out
}

// WHO RAN IT (Task FX1, Task B11's concern 7). A run that commits writes one
// audit event of the decision kind in its own transaction: the cluster owner
// who ran it, and what it changed in the counts its log line gives. The
// preview, a run after the run, and a run that did not commit write none.
func TestARunRecordsWhoRanItAndWhatItChanged(t *testing.T) {
	e, _, _ := boundaryFixture(t)
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	seedPrincipal(t, e, "dev2", auth.RoleDeveloper)
	seedPrincipal(t, e, "adm", auth.RoleAdmin)
	plantAccountSite(t, e, "fx1-audit", "dev", "client")
	plantClientMembership(t, e, "dev2", "active", "viewer")
	seedAccountOwnedBy(t, e, "adm", auth.RoleAdmin, "built", "Built")
	owner := ownSession(t, e, "primary-owner", auth.RoleOwner)

	_, err := e.PreviewClientBoundaryPass(owner)
	require.NoError(t, err)
	require.Empty(t, clientApprovalAudits(t, e), "the preview recorded a run")

	// A run that fails at its last write, the completion record, records
	// nothing: the audit event commits with the run or not at all.
	ctx := context.Background()
	_, err = e.database().ExecContext(ctx, `ALTER TABLE client_boundary_state ADD CONSTRAINT client_boundary_test_refusal CHECK (pass_completed_at IS NULL)`)
	require.NoError(t, err)
	_, done, err := e.RunClientBoundaryPass(owner)
	require.Error(t, err)
	require.False(t, done)
	require.Empty(t, clientApprovalAudits(t, e), "a run that did not commit left its audit event behind")
	_, err = e.database().ExecContext(ctx, `ALTER TABLE client_boundary_state DROP CONSTRAINT client_boundary_test_refusal`)
	require.NoError(t, err)

	_, done, err = e.RunClientBoundaryPass(owner)
	require.NoError(t, err)
	require.True(t, done)
	audits := clientApprovalAudits(t, e)
	require.Len(t, audits, 1)
	audit := audits[0]
	require.Equal(t, "admin", audit["category"])
	require.Equal(t, clientApprovalAuditAction, audit["action"])
	require.Equal(t, conceptIdentityUser+":primary-owner", audit["actorUserId"])
	require.Equal(t, "primary-owner@example.test", audit["actorEmail"])
	require.Equal(t, "owner", audit["actorRole"])
	require.Equal(t, "account", audit["targetType"])
	require.Equal(t, "self", audit["targetId"])
	require.Equal(t, "success", audit["outcome"])
	require.NotEmpty(t, audit["occurredAt"])
	require.Equal(t, map[string]any{
		"primaryOwnerNamed":              false,
		"accountsMovedToThePrimaryOwner": float64(1),
		"membershipsMadeToCount":         float64(1),
		"peoplePlaced":                   float64(1),
		"noticesWritten":                 float64(1),
	}, audit["detail"], "the counts the run's log line gives")
	keys := make([]string, 0, len(audit))
	for key := range audit {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	require.Equal(t, []string{"action", "actorEmail", "actorRole", "actorUserId", "category", "detail", "occurredAt", "outcome", "targetId", "targetType"}, keys,
		"the audit names who ran it and what changed in counts, never who was placed")

	_, done, err = e.RunClientBoundaryPass(owner)
	require.NoError(t, err)
	require.True(t, done)
	require.Len(t, clientApprovalAudits(t, e), 1, "a run after the run recorded another")
}

// ---------------------------------------------------------------------------
// The placement as the cluster owner's action: previewed, then run (client approval step 1,
// docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md). The preview and
// the run ask one decision (decideClientBoundaryPass); these tests hold that the
// preview writes nothing, that the run writes exactly what it answers, and that
// its answer is what the preview showed while the rows stood still.

// boundaryPerson is how a plan names a fixture person: seedPrincipal stores the
// id as the display name and <id>@example.test as the email.
func boundaryPerson(id string) ClientBoundaryPerson {
	return ClientBoundaryPerson{ID: id, Name: id, Email: id + "@example.test"}
}

func boundaryPersonRef(id string) *ClientBoundaryPerson {
	p := boundaryPerson(id)
	return &p
}

func previewBoundaryPass(t *testing.T, e *MemQLEngine) ClientBoundaryPlan {
	t.Helper()
	plan, err := e.PreviewClientBoundaryPass(context.Background())
	require.NoError(t, err)
	return plan
}

// newestVersions is the newest version time of every row id in the engine's
// schema. Every write appends a version, so two equal maps are "nothing was
// written", and the ids whose time moved are exactly what was written.
func newestVersions(t *testing.T, e *MemQLEngine) map[string]time.Time {
	t.Helper()
	var rows []struct {
		ID string    `bun:"id"`
		At time.Time `bun:"at"`
	}
	require.NoError(t, e.database().NewRaw(`SELECT id, max("createdAt") AS at FROM "MemoryNodes" GROUP BY id`).Scan(context.Background(), &rows))
	out := make(map[string]time.Time, len(rows))
	for _, row := range rows {
		out[row.ID] = row.At
	}
	return out
}

// changedSince answers the ids with a version newer than before, sorted.
func changedSince(before, after map[string]time.Time) []string {
	var out []string
	for id, at := range after {
		if was, seen := before[id]; !seen || at.After(was) {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// passCompletedAt reads the completion record.
func passCompletedAt(t *testing.T, e *MemQLEngine) (time.Time, bool) {
	t.Helper()
	var at []time.Time
	require.NoError(t, e.database().NewRaw(`SELECT pass_completed_at FROM client_boundary_state WHERE pass_completed_at IS NOT NULL`).Scan(context.Background(), &at))
	if len(at) == 0 {
		return time.Time{}, false
	}
	return at[0], true
}

// inSomeClientAccount answers, from the stored rows, whether person is in any
// active client account: the account states' own inAccount, the one answer
// the boundary asks.
func inSomeClientAccount(t *testing.T, e *MemQLEngine, person string) bool {
	t.Helper()
	accounts, err := authorityRows(context.Background(), e.database(), conceptAccount)
	require.NoError(t, err)
	for _, account := range accounts {
		id := BareShortId(account.ID)
		if id == "self" || stringFromAny(accountRowPayload(account)["status"]) != "active" {
			continue
		}
		if boundaryState(t, e, id).inAccount(person) != "" {
			return true
		}
	}
	return false
}

// The preview reads; the run writes exactly what the preview showed. One
// fixture holds an account in every state the rules tell apart: owned by a
// primary developer ("built"); owned by a client's own person ("client") with
// an active Viewer place of a primary person that does not count (dev2), a
// primary person who built a site there and has no row (dev3) and a primary
// person whose row the account removed (adm, who built there too); and owned
// by a client's own person with nothing to change ("third").
func TestThePreviewWritesNothingAndTheRunDoesWhatItShowed(t *testing.T) {
	e, _, _ := boundaryFixture(t)
	for _, person := range []string{"dev", "dev2", "dev3"} {
		seedPrincipal(t, e, person, auth.RoleDeveloper)
	}
	seedPrincipal(t, e, "adm", auth.RoleAdmin)
	seedAccountOwnedBy(t, e, "dev", auth.RoleDeveloper, "built", "Built")
	seedGroup(t, e, "acct-built", "Built", "account", "built")
	plantClientMembership(t, e, "dev2", "active", "viewer")
	plantAccountSite(t, e, "b11-show-site", "dev3", "client")
	plantClientMembership(t, e, "adm", "removed", "viewer")
	plantAccountSite(t, e, "b11-show-removed", "adm", "client")
	seedAccountOwnedBy(t, e, "client-owner", auth.Role("viewer"), "third", "Third")
	seedGroup(t, e, "acct-third", "Third", "account", "third")
	revisions := map[string]string{}
	for _, account := range []string{"built", "client", "third", "other"} {
		revisions[account] = accessRevisionOf(t, e, account)
	}
	before := newestVersions(t, e)

	plan := previewBoundaryPass(t, e)

	require.Equal(t, ClientBoundaryPlan{
		Accounts: []ClientBoundaryAccountPlan{
			{AccountID: "built", Name: "Built", OwnerFrom: boundaryPersonRef("dev"), OwnerTo: boundaryPersonRef("primary-owner")},
			{
				AccountID: "client", Name: "Client",
				Counted: []ClientBoundaryPlace{{Person: boundaryPerson("dev2"), Role: auth.AccountViewer}},
				Placed:  []ClientBoundaryPerson{boundaryPerson("dev3")},
				Told:    boundaryPersonRef("client-owner"),
			},
		},
		InNoAccount: []ClientBoundaryPerson{boundaryPerson("adm")},
	}, plan, "the plan names each change, only accounts where something changes, in id order")
	require.Equal(t, before, newestVersions(t, e), "the preview wrote a row version")
	_, completed := passCompletedAt(t, e)
	require.False(t, completed, "the preview recorded the pass as done")
	require.Empty(t, boundaryNotices(t, e), "the preview wrote a notice")

	answer, done, err := e.RunClientBoundaryPass(context.Background())
	require.NoError(t, err)
	require.True(t, done)
	require.Equal(t, plan, answer, "the run answers what it wrote, which is what the preview showed")

	// The stored rows are exactly the plan: these rows and no other got a
	// version, besides the run's one audit event.
	require.Equal(t, []string{
		conceptAccount + ":built",
		conceptAccount + ":client",
		conceptIdentityGroupMembership + ":acct-built-dev",
		conceptIdentityGroupMembership + ":acct-client-dev2",
		conceptIdentityGroupMembership + ":acct-client-dev3",
	}, withoutTheRunsAudit(t, changedSince(before, newestVersions(t, e))))
	require.Equal(t, "primary-owner", rowOwner(t, e, conceptAccount, "built"))
	p, _ := membershipPayload(t, e, "acct-built", "dev")
	require.Equal(t, membershipOriginBoundary, p["origin"])
	require.Equal(t, "developer", p["organizationRole"], "the previous owner keeps a Developer place")
	p, _ = membershipPayload(t, e, "acct-client", "dev2")
	require.Equal(t, membershipOriginBoundary, p["origin"])
	require.Equal(t, "viewer", p["organizationRole"], "a place counts at the role it holds")
	require.Equal(t, "primary-owner", p["addedBy"], "and with every other field kept")
	p, _ = membershipPayload(t, e, "acct-client", "dev3")
	require.Equal(t, membershipOriginBoundary, p["origin"])
	require.Equal(t, "developer", p["organizationRole"])
	p, _ = membershipPayload(t, e, "acct-client", "adm")
	require.Equal(t, "removed", p["status"], "somebody the account removed is left out")
	require.Equal(t, "client-owner", rowOwner(t, e, conceptAccount, "client"))
	require.NotEqual(t, revisions["built"], accessRevisionOf(t, e, "built"))
	require.NotEqual(t, revisions["client"], accessRevisionOf(t, e, "client"))
	require.Equal(t, revisions["third"], accessRevisionOf(t, e, "third"))
	require.Equal(t, revisions["other"], accessRevisionOf(t, e, "other"))
	notices := boundaryNotices(t, e)
	require.Len(t, notices, 1)
	require.Equal(t, "client", notices[0].Account)
	require.Equal(t, "client-owner", notices[0].Owner)
	require.Equal(t, []string{"dev2", "dev3"}, noticePeople(t, e, "client"))
	_, completed = passCompletedAt(t, e)
	require.True(t, completed)

	// InNoAccount is what the boundary's own answer says once the rows are
	// written, for every primary person.
	for _, person := range []string{"primary-owner", "dev", "dev2", "dev3", "adm"} {
		require.Equal(t, person != "adm", inSomeClientAccount(t, e, person), "%s", person)
	}
	after := previewBoundaryPass(t, e)
	require.True(t, after.Done)
	require.Equal(t, plan.InNoAccount, after.InNoAccount, "the done preview reads the same people from the stored rows")
}

// Design D1: a client account can exist before it has an owner of its own, and
// the primary owner stands in for it. The pass gives such an account to the
// primary owner, and keeps nobody a place for owning it, since nobody did.
func TestThePassGivesAnOwnerlessClientAccountToThePrimaryOwner(t *testing.T) {
	e, _, _ := boundaryFixture(t)
	seedAuthorityFixture(t, e, conceptAccount, "orphan", map[string]any{"name": "Orphan", "status": "active", "domainStatus": "unverified"})
	seedGroup(t, e, "acct-orphan", "Orphan", "account", "orphan")
	revision := accessRevisionOf(t, e, "orphan")
	before := newestVersions(t, e)

	plan := previewBoundaryPass(t, e)
	require.Equal(t, []ClientBoundaryAccountPlan{{AccountID: "orphan", Name: "Orphan", OwnerTo: boundaryPersonRef("primary-owner")}}, plan.Accounts)

	answer, done, err := e.RunClientBoundaryPass(context.Background())
	require.NoError(t, err)
	require.True(t, done)
	require.Equal(t, plan, answer)
	require.Equal(t, []string{conceptAccount + ":orphan"}, withoutTheRunsAudit(t, changedSince(before, newestVersions(t, e))), "only the account row changes")
	require.Equal(t, "primary-owner", rowOwner(t, e, conceptAccount, "orphan"))
	require.NotEqual(t, revision, accessRevisionOf(t, e, "orphan"), "an open Accounts screen must not save over the pass")
	require.Equal(t, auth.AccountOwner, boundaryState(t, e, "orphan").inAccount("primary-owner"))
	require.Empty(t, boundaryNotices(t, e), "the primary owner needs no notice of their own account")
}

// InNoAccount is the people a deploy of the boundary leaves with the primary
// account only: here a primary admin with no place and nothing built anywhere.
// A builder the pass places is not among them, and neither is the primary
// owner, who owns a client account of the fixture.
func TestThePreviewNamesThePrimaryPeopleWhoEndUpInNoClientAccount(t *testing.T) {
	e, _, _ := boundaryFixture(t)
	seedPrincipal(t, e, "adm", auth.RoleAdmin)
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	plantAccountSite(t, e, "b11-nowhere", "dev", "client")

	plan := previewBoundaryPass(t, e)
	require.Equal(t, []ClientBoundaryPerson{boundaryPerson("adm")}, plan.InNoAccount)
	require.False(t, inSomeClientAccount(t, e, "dev"), "precondition: dev is in no client account before the run")

	answer, done, err := e.RunClientBoundaryPass(context.Background())
	require.NoError(t, err)
	require.True(t, done)
	require.Equal(t, []ClientBoundaryPerson{boundaryPerson("adm")}, answer.InNoAccount)

	after := previewBoundaryPass(t, e)
	require.True(t, after.Done)
	require.Equal(t, []ClientBoundaryPerson{boundaryPerson("adm")}, after.InNoAccount, "as it stands after the run")
}

// The pass runs once per installation: a second run writes nothing and answers
// when the first one was made, and so does the preview.
func TestARunAfterTheRunWritesNothing(t *testing.T) {
	e, _, _ := boundaryFixture(t)
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	plantAccountSite(t, e, "b11-once", "dev", "client")
	_, done, err := e.RunClientBoundaryPass(context.Background())
	require.NoError(t, err)
	require.True(t, done)
	at, completed := passCompletedAt(t, e)
	require.True(t, completed)
	// Something a second run would act on: a site dev built in another account.
	plantAccountSite(t, e, "b11-once-later", "dev", "other")
	before := newestVersions(t, e)

	second, done, err := e.RunClientBoundaryPass(context.Background())
	require.NoError(t, err)
	require.True(t, done)
	require.True(t, second.Done)
	require.True(t, second.CompletedAt.Equal(at), "the second call answers the first run's time: %s, want %s", second.CompletedAt, at)
	require.Empty(t, second.Accounts)
	require.Equal(t, before, newestVersions(t, e), "the second call wrote a row version")

	preview := previewBoundaryPass(t, e)
	require.True(t, preview.Done)
	require.True(t, preview.CompletedAt.Equal(at))
	require.Empty(t, preview.Accounts)
}

// Two replicas pressed at the same moment: one run does the work and answers
// its plan; the other answers that it was done or that another node is running
// it, and nothing is written twice.
func TestTwoReplicasRunItOnce(t *testing.T) {
	e, other, _ := boundaryFixture(t)
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	seedPrincipal(t, e, "dev2", auth.RoleDeveloper)
	plantAccountSite(t, e, "b11-race", "dev", "client")
	plantClientMembership(t, e, "dev2", "active", "viewer")

	type answer struct {
		plan ClientBoundaryPlan
		done bool
		err  error
	}
	start := make(chan struct{})
	var wg sync.WaitGroup
	answers := make(chan answer, 2)
	for _, eng := range []*MemQLEngine{e, other} {
		wg.Add(1)
		go func(eng *MemQLEngine) {
			defer wg.Done()
			<-start
			plan, done, err := eng.RunClientBoundaryPass(context.Background())
			answers <- answer{plan, done, err}
		}(eng)
	}
	close(start)
	wg.Wait()
	close(answers)

	worked := 0
	for a := range answers {
		require.NoError(t, a.err)
		switch {
		case a.done && !a.plan.Done:
			worked++
			require.Equal(t, []ClientBoundaryAccountPlan{{
				AccountID: "client", Name: "Client",
				Counted: []ClientBoundaryPlace{{Person: boundaryPerson("dev2"), Role: auth.AccountViewer}},
				Placed:  []ClientBoundaryPerson{boundaryPerson("dev")},
				Told:    boundaryPersonRef("client-owner"),
			}}, a.plan.Accounts)
		case a.done:
			require.Empty(t, a.plan.Accounts, "a call that found the pass done answers no plan")
		default:
			require.Equal(t, ClientBoundaryPlan{}, a.plan, "a call that found another node running answers nothing else")
		}
	}
	require.Equal(t, 1, worked, "exactly one call does the work")
	require.Len(t, clientApprovalAudits(t, e), 1, "and one audit event records it")
	require.Equal(t, 1, boundaryMembershipVersions(t, e, "acct-client", "dev"), "the placement has one version")
	require.Equal(t, 2, boundaryMembershipVersions(t, e, "acct-client", "dev2"), "the planted row and one new version")
	require.Len(t, boundaryNotices(t, e), 1)
	for _, eng := range []*MemQLEngine{e, other} {
		require.True(t, previewBoundaryPass(t, eng).Done)
	}
}

// With nobody to give a client account to -- here the primary account names
// nobody and two people hold the owner role, so it cannot be told which one --
// the plan is Blocked with a sentence that says so, and a run writes nothing.
func TestWithNoNamedOwnerThePlanIsBlockedAndARunWritesNothing(t *testing.T) {
	e, _, _ := hierarchyOnTwoEngines(t)
	seedSelfAccount(t, e, "")
	seedPrincipal(t, e, "own2", auth.RoleOwner)
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	seedAccountOwnedBy(t, e, "dev", auth.RoleDeveloper, "built", "Built")
	plantAccountSite(t, e, "b11-blocked", "dev", "client")
	before := newestVersions(t, e)

	plan := previewBoundaryPass(t, e)
	require.NotEmpty(t, plan.Blocked)
	require.Contains(t, plan.Blocked, "owner")
	require.Equal(t, ClientBoundaryPlan{Blocked: plan.Blocked}, plan, "a blocked plan names nothing else")

	answer, done, err := e.RunClientBoundaryPass(context.Background())
	require.NoError(t, err)
	require.False(t, done)
	require.Equal(t, plan, answer)
	require.Equal(t, before, newestVersions(t, e), "a blocked run wrote a row version")
	_, completed := passCompletedAt(t, e)
	require.False(t, completed)
	require.Empty(t, boundaryNotices(t, e))
	require.Equal(t, "dev", rowOwner(t, e, conceptAccount, "built"))
}

// The run decides again from the rows it reads under its locks, so a change
// made after the preview is not undone by it: here the account's owner admits
// the builder themselves, and the run leaves that place exactly as the account
// gave it instead of placing them.
func TestTheRunSeesAChangeMadeAfterThePreview(t *testing.T) {
	e, _, revision := boundaryFixture(t)
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	plantAccountSite(t, e, "b11-seen", "dev", "client")
	plan := previewBoundaryPass(t, e)
	require.Equal(t, []ClientBoundaryAccountPlan{{
		AccountID: "client", Name: "Client",
		Placed: []ClientBoundaryPerson{boundaryPerson("dev")},
		Told:   boundaryPersonRef("client-owner"),
	}}, plan.Accounts, "precondition: the preview places dev")

	clientOwnerChange(t, e, revision, map[string]any{"operation": "members", "userIds": []string{"dev"}, "role": "developer"})
	versions := boundaryMembershipVersions(t, e, "acct-client", "dev")

	answer, done, err := e.RunClientBoundaryPass(context.Background())
	require.NoError(t, err)
	require.True(t, done)
	require.Empty(t, answer.Accounts, "the run no longer places dev")
	require.Equal(t, versions, boundaryMembershipVersions(t, e, "acct-client", "dev"))
	p, _ := membershipPayload(t, e, "acct-client", "dev")
	require.Equal(t, "added", p["origin"], "the stored row is the account's own approval")
	require.Equal(t, "client-owner", p["clientApprovedBy"])
	require.Empty(t, boundaryNotices(t, e))
}

// NOTHING STARTS THE PASS: no runner, automation or boot step. It changes
// account owners and memberships, so it runs only when the cluster owner runs
// it from Accounts, through the one builtin handler in
// integrations/accounts/approval.go. A second caller of RunClientBoundaryPass,
// or a caller of the unexported halves outside this file, fails the build.
//
// The walk is the index (`git ls-files`, trackedGoFiles), this repository's
// convention for such a gate: untracked files are invisible to it. Test files
// are skipped, because a test of the pass calls it by necessity and runs
// nowhere a client's rows live. Any selector naming the function counts, so a
// method value handed to a scheduler counts like a call.
func TestNothingStartsThePass(t *testing.T) {
	allowed := map[string]string{
		"RunClientBoundaryPass":       "integrations/accounts/approval.go",
		"runClientBoundaryPass":       "component/memql/client_boundary_pass.go",
		"writeClientBoundaryDecision": "component/memql/client_boundary_pass.go",
		"writeClientBoundaryAccount":  "component/memql/client_boundary_pass.go",
	}
	files := trackedGoFiles(t)
	if len(files) < 200 {
		t.Fatalf("the walk found only %d tracked .go files; a gate that examines almost nothing passes for the wrong reason", len(files))
	}
	found := map[string][]string{}
	for _, path := range files {
		if strings.HasSuffix(path, "_test.go") || strings.Contains(path, "/gen/") || strings.HasSuffix(path, ".pb.go") {
			continue
		}
		for name, sites := range passCallSites(t, path, nil) {
			found[name] = append(found[name], sites...)
		}
	}
	for name, file := range allowed {
		sites := found[name]
		if len(sites) != 1 || !strings.HasPrefix(sites[0], file+":") {
			t.Errorf("%s is reached from %v; the one place allowed is %s.\n\n"+
				"The client boundary pass changes client accounts' owners and memberships, once per installation, so "+
				"nothing may start it but the cluster owner's clientApprovalRun (integrations/accounts/approval.go). A "+
				"runner, an automation or a boot step that calls it makes it a side effect of a release. If the owner "+
				"decided otherwise, change this list and the header of client_boundary_pass.go together.",
				name, sites, file)
		}
	}
}

// TestTheNothingStartsGateSeesACall is the gate's negative control: a detector
// that matched nothing would pass forever.
func TestTheNothingStartsGateSeesACall(t *testing.T) {
	src := strings.Join([]string{
		"package app",
		"// e.RunClientBoundaryPass(ctx) is only described here",
		"func boot(e *memql.MemQLEngine) {",
		"	_, _, _ = e.RunClientBoundaryPass(ctx)",
		"	later(e.RunClientBoundaryPass)",
		"	msg := \"RunClientBoundaryPass(\"",
		"}",
	}, "\n")
	got := passCallSites(t, "app/boot.go", []byte(src))
	require.Equal(t, map[string][]string{"RunClientBoundaryPass": {"app/boot.go:4", "app/boot.go:5"}}, got)
}

// passCallSites answers, per watched name, the path:line of every selector in
// the file that names it (a call or a method value), parsed with go/parser so a
// comment or a string is never one. src nil reads the tracked file.
func passCallSites(t *testing.T, path string, src []byte) map[string][]string {
	t.Helper()
	watched := map[string]bool{"RunClientBoundaryPass": true, "runClientBoundaryPass": true, "writeClientBoundaryDecision": true, "writeClientBoundaryAccount": true}
	fset := token.NewFileSet()
	var file *ast.File
	var err error
	if src == nil {
		file, err = parser.ParseFile(fset, repoPath(path), nil, parser.SkipObjectResolution)
	} else {
		file, err = parser.ParseFile(fset, path, src, parser.SkipObjectResolution)
	}
	if err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	out := map[string][]string{}
	ast.Inspect(file, func(n ast.Node) bool {
		sel, ok := n.(*ast.SelectorExpr)
		if ok && watched[sel.Sel.Name] {
			out[sel.Sel.Name] = append(out[sel.Sel.Name], path+":"+strconv.Itoa(fset.Position(sel.Pos()).Line))
		}
		return true
	})
	return out
}

// A person's NEWEST row in the account's own group speaks for them, as it does
// for inAccount: here an older active row nobody approved stands behind a
// newer removal under another id. Appending the older row "as it stands" would
// make it the newest and undo the account's removal, so the person is left
// out, and the site they built there places nobody either. A builder whose
// only row is a removal under an id other than the one a place is written
// under (dev2) has a row all the same, and is not placed beside it.
func TestThePassJudgesAPersonByTheirNewestRow(t *testing.T) {
	e, _, _ := boundaryFixture(t)
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	seedPrincipal(t, e, "dev2", auth.RoleDeveloper)
	legacy := func(user, status string) {
		seedAuthorityFixture(t, e, conceptIdentityGroupMembership, "acct-client-"+user+"-legacy", map[string]any{
			"groupId": conceptIdentityGroup + ":acct-client", "userId": conceptIdentityUser + ":" + user, "accountId": conceptAccount + ":client",
			"ownerUserId": "", "origin": "added", "status": status, "addedBy": "primary-owner", "organizationRole": "viewer",
		})
	}
	legacy("dev", "active")
	legacy("dev2", "removed")
	time.Sleep(2 * time.Millisecond)
	plantClientMembership(t, e, "dev", "removed", "viewer")
	plantAccountSite(t, e, "b11-newest", "dev", "client")
	plantAccountSite(t, e, "b11-newest-2", "dev2", "client")
	before := newestVersions(t, e)

	plan := previewBoundaryPass(t, e)
	require.Empty(t, plan.Accounts, "the account's removal is the person's place: nothing to do")

	_, done, err := e.RunClientBoundaryPass(context.Background())
	require.NoError(t, err)
	require.True(t, done)
	require.Empty(t, withoutTheRunsAudit(t, changedSince(before, newestVersions(t, e))), "a row was written for somebody the account removed")
	require.Equal(t, auth.AccountRole(""), boundaryState(t, e, "client").inAccount("dev"))
	require.Equal(t, auth.AccountRole(""), boundaryState(t, e, "client").inAccount("dev2"))
}

// An account row stored under both spellings of its id is one account, and the
// pass decides about it once: deciding per stored row would list it twice and
// write its places twice.
func TestThePassDecidesOnceForAnAccountStoredUnderBothSpellings(t *testing.T) {
	e, _, _ := boundaryFixture(t)
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	payload, err := json.Marshal(map[string]any{"name": "Twice", "status": "active", "domainStatus": "unverified", "ownerUserId": conceptIdentityUser + ":client-owner"})
	require.NoError(t, err)
	at := time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)
	bareRow := memorynodes.MemoryNode{ID: "twice", Concept: conceptAccount, Type: memorynodes.NodeTypeObject, CreatedAt: at, CreatedBy: "test-fixture", Schema: json.RawMessage(`{}`), Payload: payload}
	_, err = e.database().NewInsert().Model(&bareRow).Exec(context.Background())
	require.NoError(t, err)
	seedAuthorityFixture(t, e, conceptAccount, "twice", map[string]any{"name": "Twice", "status": "active", "domainStatus": "unverified", "ownerUserId": conceptIdentityUser + ":client-owner"})
	seedGroup(t, e, "acct-twice", "Twice", "account", "twice")
	plantAccountSite(t, e, "b11-twice", "dev", "twice")

	plan := previewBoundaryPass(t, e)
	require.Equal(t, []ClientBoundaryAccountPlan{{
		AccountID: "twice", Name: "Twice",
		Placed: []ClientBoundaryPerson{boundaryPerson("dev")},
		Told:   boundaryPersonRef("client-owner"),
	}}, plan.Accounts)

	answer, done, err := e.RunClientBoundaryPass(context.Background())
	require.NoError(t, err)
	require.True(t, done)
	require.Equal(t, plan, answer)
	require.Equal(t, 1, boundaryMembershipVersions(t, e, "acct-twice", "dev"), "the place was written once")
}

// The answer is what was written. A notice row this run did not write (one an
// earlier completion left after this installation's record of it was lost) is
// not reported as a notice of the run's own.
func TestARunReportsOnlyTheNoticeItWrote(t *testing.T) {
	e, _, _ := boundaryFixture(t)
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	plantAccountSite(t, e, "b11-told", "dev", "client")
	_, err := e.database().ExecContext(context.Background(), `INSERT INTO client_boundary_notice (account_id, owner_user_id, people) VALUES ('client', 'client-owner', '[]'::jsonb)`)
	require.NoError(t, err)

	plan := previewBoundaryPass(t, e)
	require.Len(t, plan.Accounts, 1)
	require.Equal(t, boundaryPersonRef("client-owner"), plan.Accounts[0].Told, "the preview cannot know of the row")

	answer, done, err := e.RunClientBoundaryPass(context.Background())
	require.NoError(t, err)
	require.True(t, done)
	require.Len(t, answer.Accounts, 1)
	require.Nil(t, answer.Accounts[0].Told, "the run reported a notice it did not write")
	require.Equal(t, []ClientBoundaryPerson{boundaryPerson("dev")}, answer.Accounts[0].Placed)
	require.Empty(t, noticePeople(t, e, "client"), "the row already there stands as it was")
}
