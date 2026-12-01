package memql

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/database/dbtest"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	langparser "github.com/znasllc-io/memql/component/language/parser"
)

// The client boundary's own functions against a real database
// (client_boundary.go): the stored role that judges a borrowed person, the
// allowed set read from rows on every request and on every replica, the SQL
// the shared predicate compiles to, and the questions other packages ask.
// client_boundary_test.go holds what needs no database.
//
// The fixtures below are the ones every later test of the boundary uses.

// placeStaff writes an active membership of acct-<account> for user at role,
// approved by the account's stored owner (clientApprovedBy). It inserts
// directly (seedAuthorityFixture), so it needs no session and runs no rule: a
// test of a rule uses account access management, and a test that only needs
// somebody to BE in an account uses this.
func placeStaff(t *testing.T, e *MemQLEngine, account, user string, role auth.AccountRole) {
	t.Helper()
	row, found, err := authorityRow(context.Background(), e.database(), conceptAccount, account)
	require.NoError(t, err)
	require.True(t, found, "placeStaff: account %s does not exist", account)
	owner := BareShortId(stringFromAny(accountRowPayload(row)["ownerUserId"]))
	require.NotEmpty(t, owner, "placeStaff: account %s names no owner to approve the place", account)
	account, user = BareShortId(account), BareShortId(user)
	seedAuthorityFixture(t, e, conceptIdentityGroupMembership, "acct-"+account+"-"+user, map[string]any{
		"groupId": conceptIdentityGroup + ":acct-" + account, "userId": conceptIdentityUser + ":" + user,
		"accountId": conceptAccount + ":" + account, "ownerUserId": "", "origin": "added", "status": "active",
		"organizationRole": string(role), "addedBy": owner, "clientApprovedBy": owner,
	})
}

// seedRowIn writes one row of concept directly (seedAuthorityFixture, so no
// engine rule runs and the account is stored as given, which the engine would
// not do for an engine-managed kind while account recording is off).
// ownerField names owner, accountId names account ("" writes no key), and
// extra is merged last, so a test can state any shape a stored row takes.
func seedRowIn(t *testing.T, e *MemQLEngine, concept, id, ownerField, owner, account string, extra map[string]any) {
	t.Helper()
	payload := map[string]any{}
	if ownerField != "" {
		payload[ownerField] = owner
	}
	if account != "" {
		payload[accountField] = account
	}
	for key, value := range extra {
		payload[key] = value
	}
	seedAuthorityFixture(t, e, concept, id, payload)
}

// idsVisibleTo is the bare ids a bound or raw read returns to the caller.
func idsVisibleTo(t *testing.T, e *MemQLEngine, ctx context.Context, call string) map[string]bool {
	t.Helper()
	res, err := e.Execute(ctx, call)
	require.NoError(t, err, "%s", call)
	out := map[string]bool{}
	for _, node := range res.Bundle.GetNodes() {
		out[BareShortId(node.GetId())] = true
	}
	return out
}

// ownSession is a person's own request on engine e: their own signed-in
// session at the role their sign-in resolved (ownSessionContext), and the
// request memo the engine would install. Pass the role the fixture seeded for
// the person; a session's role is read off their user row.
//
// It is NOT rankActorCtx any more. That builds a bare AccessContext, which the
// boundary judges by the person's stored role. It counts the role the actor
// carries only when that role is an operator's and no stand-in.
func ownSession(t testing.TB, e *MemQLEngine, user string, role auth.Role) context.Context {
	t.Helper()
	return contextWithAccountScopeMemo(ownSessionContext(t, context.Background(), user, role), e)
}

// borrowedRequest is a request the server makes in a person's name on engine
// e, with the request memo installed.
func borrowedRequest(e *MemQLEngine, user string) context.Context {
	return contextWithAccountScopeMemo(auth.ContextWithUserActor(context.Background(), user), e)
}

func sortedIDs(set map[string]bool) []string {
	keys := make([]string, 0, len(set))
	for key := range set {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

// boundaryRowsSelectedBySQL compiles the caller's boundary predicate for
// concept the way a read does (library_directory_rows.go) and returns the bare
// ids, among stored, the compiled filter selects.
func boundaryRowsSelectedBySQL(t *testing.T, e *MemQLEngine, ctx context.Context, concept string, stored []string) map[string]bool {
	t.Helper()
	filter, ok := e.tryCompileCombinedFilter(ctx, e.scopedContentPredicate(ctx, concept), concept)
	require.True(t, ok, "the boundary predicate for %s must compile to one SQL filter, or a page of rows is cut after the scan and comes back short", concept)
	ids := make([]string, 0, len(stored))
	for _, id := range stored {
		ids = append(ids, concept+":"+id)
	}
	var rows []memorynodes.MemoryNode
	q := e.database().NewSelect().Model(&rows).Where("concept = ?", concept).Where("id IN (?)", bun.In(ids))
	if filter.sql != "" {
		q = q.Where(filter.sql, filter.args...)
	}
	require.NoError(t, q.Scan(ctx))
	out := map[string]bool{}
	for _, row := range rows {
		out[BareShortId(row.ID)] = true
	}
	return out
}

// boundaryRowsAdmittedByTheGate is the bare ids, among stored, the row gate's
// half (contentRowAllowed) admits, over the rows as they are stored.
func boundaryRowsAdmittedByTheGate(t *testing.T, e *MemQLEngine, ctx context.Context, concept string, stored []string) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	for _, id := range stored {
		row, found, err := authorityRow(context.Background(), e.database(), concept, id)
		require.NoError(t, err)
		require.True(t, found, "%s %s was not stored", concept, id)
		if contentRowAllowed(ctx, concept, row.ID, row.Payload) {
			out[id] = true
		}
	}
	return out
}

func TestTheBoundarySqlMatchesTheRowGate(t *testing.T) {
	e, _, _ := hierarchyFixture(t)
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	// primary-owner is a Developer of "client" and the owner of "other". "third"
	// is a client account nobody from the primary side is in.
	seedAccountOwnedBy(t, e, "client-owner", clientOwnerRole, "third", "Third")

	type shape struct {
		id, owner, account string
		extra              map[string]any
		// notByList: refused by a kind that reads accountIds when accountId
		// records nothing. refused: refused by every kind.
		refused, notByList bool
	}
	shapes := []shape{
		{id: "none", owner: "member"},
		{id: "null", owner: "member", extra: map[string]any{"accountId": nil}},
		{id: "empty", owner: "member", extra: map[string]any{"accountId": ""}},
		// BLANK is no account either, in both halves: whitespace of the runes
		// strings.TrimSpace removes (accountBlankRunes), as recordedAccounts
		// reads it (review R1, finding F3; final fix wave FW-A, item 3).
		{id: "blank", owner: "member", extra: map[string]any{"accountId": "   "}},
		{id: "blank-runes", owner: "member", extra: map[string]any{"accountId": "\t\n 　"}},
		{id: "blank-listed-third", owner: "member", extra: map[string]any{"accountId": " ", "accountIds": []string{"third"}}, notByList: true},
		{id: "client", owner: "member", account: "client"},
		{id: "client-canonical", owner: "member", account: "v1:accounts:account:client"},
		{id: "self", owner: "member", account: "self"},
		{id: "third", owner: "member", account: "third", refused: true},
		{id: "third-canonical", owner: "member", account: "v1:accounts:account:third", refused: true},
		// The identity domain's spelling, which an invitation stores: its
		// accountId relationship names `account`, which binds
		// v1:identity:account in that file. One account in three spellings, one
		// answer in both halves (Task C3's finding; final fix wave FW-A, item 4).
		{id: "client-identity", owner: "member", account: "v1:identity:account:client"},
		{id: "self-identity", owner: "member", account: "v1:identity:account:self"},
		{id: "third-identity", owner: "member", account: "v1:identity:account:third", refused: true},
		{id: "list-empty", owner: "member", extra: map[string]any{"accountIds": []string{}}},
		{id: "list-third", owner: "member", extra: map[string]any{"accountIds": []string{"third"}}, notByList: true},
		{id: "list-client", owner: "member", extra: map[string]any{"accountIds": []string{"client"}}},
		{id: "list-both", owner: "member", extra: map[string]any{"accountIds": []string{"third", "client"}}},
		{id: "third-listed-client", owner: "member", account: "third", extra: map[string]any{"accountIds": []string{"client"}}, refused: true},
		{id: "client-listed-third", owner: "member", account: "client", extra: map[string]any{"accountIds": []string{"third"}}},
		{id: "empty-listed-third", owner: "member", extra: map[string]any{"accountId": "", "accountIds": []string{"third"}}, notByList: true},
		// A person's own row passes whatever account it records, in either
		// spelling of the owner.
		{id: "own-third", owner: "primary-owner", account: "third"},
		{id: "own-third-canonical", owner: "v1:identity:user:primary-owner", account: "third"},
		{id: "own-list-third", owner: "primary-owner", extra: map[string]any{"accountIds": []string{"third"}}},
	}

	for _, kind := range []struct {
		concept string
		list    bool
	}{
		// An owned kind with no account= argument: the recorded account
		// decides alone, and the list is not read.
		{"v1:library:folder", false},
		// A kind whose account= names the list, so the list arms reach SQL,
		// the empty list among them.
		{"v1:work:goal", true},
	} {
		prefix := map[bool]string{false: "f-", true: "g-"}[kind.list]
		var stored []string
		want := map[string]bool{}
		for _, s := range shapes {
			id := prefix + s.id
			seedRowIn(t, e, kind.concept, id, "ownerUserId", s.owner, s.account, s.extra)
			stored = append(stored, id)
			if !s.refused && !(kind.list && s.notByList) {
				want[id] = true
			}
		}

		// A judged person who is in "client" and "other" and not in "third".
		owner := ownSession(t, e, "primary-owner", auth.RoleOwner)
		bySQL := boundaryRowsSelectedBySQL(t, e, owner, kind.concept, stored)
		byGate := boundaryRowsAdmittedByTheGate(t, e, owner, kind.concept, stored)
		require.Equal(t, sortedIDs(byGate), sortedIDs(bySQL), "%s: the SQL filter and the row gate disagree, so a page would come back short or a row would leak", kind.concept)
		require.Equal(t, sortedIDs(want), sortedIDs(bySQL), "%s: the rows a judged person in client and other is shown", kind.concept)

		// A judged person in no client account: the primary account, rows that
		// record none, and nothing else. None of these rows is theirs.
		dev := ownSession(t, e, "dev", auth.RoleDeveloper)
		devSQL := boundaryRowsSelectedBySQL(t, e, dev, kind.concept, stored)
		require.Equal(t, sortedIDs(boundaryRowsAdmittedByTheGate(t, e, dev, kind.concept, stored)), sortedIDs(devSQL), "%s for a person in nothing", kind.concept)
		for _, id := range []string{prefix + "client", prefix + "client-canonical", prefix + "client-identity", prefix + "list-client", prefix + "own-third", prefix + "third"} {
			if id == prefix+"list-client" && !kind.list {
				continue // a kind that does not read the list is not cut by it
			}
			require.False(t, devSQL[id], "%s %s was shown to a person who is in no client account", kind.concept, id)
		}
		require.True(t, devSQL[prefix+"none"] && devSQL[prefix+"self"] && devSQL[prefix+"list-empty"], "%s: rows with no account and the primary account's rows", kind.concept)
		require.True(t, devSQL[prefix+"blank"] && devSQL[prefix+"blank-runes"], "%s: a blank account is no account", kind.concept)
		require.True(t, devSQL[prefix+"self-identity"], "%s: the primary account in the identity domain's spelling", kind.concept)

		// The same person borrowed by the server is judged by the stored role
		// and is cut the same way.
		borrowed := borrowedRequest(e, "primary-owner")
		require.Equal(t, sortedIDs(want), sortedIDs(boundaryRowsSelectedBySQL(t, e, borrowed, kind.concept, stored)), "%s under borrowed authority", kind.concept)
		require.Equal(t, sortedIDs(want), sortedIDs(boundaryRowsAdmittedByTheGate(t, e, borrowed, kind.concept, stored)), "%s under borrowed authority", kind.concept)

		// Marked unattended for "third", the account's rows are added.
		marked := auth.ContextWithUnattendedAccount(borrowedRequest(e, "primary-owner"), "third")
		markedSQL := boundaryRowsSelectedBySQL(t, e, marked, kind.concept, stored)
		require.Equal(t, sortedIDs(boundaryRowsAdmittedByTheGate(t, e, marked, kind.concept, stored)), sortedIDs(markedSQL), "%s under a mark", kind.concept)
		require.Len(t, markedSQL, len(stored), "%s: a mark for third admits every row here", kind.concept)

		// Nobody the boundary does not judge is cut: the predicate is the
		// constant true and selects every row.
		member := ownSession(t, e, "member", clientOwnerRole)
		require.Len(t, boundaryRowsSelectedBySQL(t, e, member, kind.concept, stored), len(stored), "%s for a client's own member", kind.concept)
		require.Len(t, boundaryRowsAdmittedByTheGate(t, e, member, kind.concept, stored), len(stored), "%s for a client's own member", kind.concept)
	}
}

// TestABlankAccountIsNoAccountToEveryPartOfTheBoundary is review R1's third
// finding (final fix wave FW-A, item 3). A row whose accountId is whitespace
// was a client account nobody is in to the boundary's predicate, in SQL and in
// the row gate alike, and no account to everything that reads recordedAccounts:
// the trigger gate, PersonMayReadRow and the placement. So a judged person was
// refused the row on every read, handed its fields by every event, told by the
// share path they may read it, and let file a row with that value. It is no
// account to all of them now. The organization node shares the untied arm, so
// a blank organization row is untied in its SQL too, as the row gate's member
// arm (organizationReadAllows) has always read it.
func TestABlankAccountIsNoAccountToEveryPartOfTheBoundary(t *testing.T) {
	e := boundaryCast(t)
	const folder = "v1:library:folder"
	seedRowIn(t, e, folder, "f-blank", "ownerUserId", userRef("member"), "", map[string]any{"accountId": "   ", "name": "Blank"})
	seedRowIn(t, e, folder, "f-none", "ownerUserId", userRef("member"), "", map[string]any{"name": "None"})
	seedRowIn(t, e, folder, "f-third", "ownerUserId", userRef("member"), "third", map[string]any{"name": "Third"})
	stored := []string{"f-blank", "f-none", "f-third"}
	dev := func() context.Context { return ownSession(t, e, "dev", auth.RoleDeveloper) }

	// The read: both halves read the blank row as they read the untied one.
	require.Equal(t, []string{"f-blank", "f-none"}, sortedIDs(boundaryRowsSelectedBySQL(t, e, dev(), folder, stored)), "the SQL half")
	require.Equal(t, []string{"f-blank", "f-none"}, sortedIDs(boundaryRowsAdmittedByTheGate(t, e, dev(), folder, stored)), "the row gate")

	// Everything that reads the accounts a row records gives the same answer.
	blank := map[string]any{"ownerUserId": userRef("member"), "accountId": "   ", "name": "Blank"}
	require.Empty(t, recordedAccounts(folder, blank), "recordedAccounts records no account")
	require.True(t, e.AuthoredTriggerAllowed(context.Background(), "dev", "", folder, folder+":f-blank", blank), "the trigger gate hands it on as a row with no account")
	may, err := e.PersonMayReadRow(context.Background(), "dev", folder, "f-blank", blank)
	require.NoError(t, err)
	require.True(t, may, "the share path's answer")
	require.NoError(t, e.validateContentPlacement(dev(), folder, blank, nil), "the placement files it under no account")

	// The organization node: a blank site is read as an untied one, in SQL and
	// in the row gate, by the cluster owner, who reads untied sites as on main.
	site := func(id string, extra map[string]any) {
		payload := map[string]any{"title": id, "hostname": id + ".example.test", "status": "live", "kind": "spa", "bundleRef": "blob://sites/" + id + "/v1/"}
		for k, v := range extra {
			payload[k] = v
		}
		seedRowIn(t, e, conceptPlatformSite, id, "ownerUserId", userRef("member"), "", payload)
	}
	site("site-blank", map[string]any{"accountId": " \t "})
	site("site-none", nil)
	owner := func() context.Context { return ownSession(t, e, "primary-owner", auth.RoleOwner) }
	read := rootsVisibleTo(t, e, owner(), `query sitesAll()`)
	require.True(t, read["site-none"], "precondition: the cluster owner reads an untied site")
	require.True(t, read["site-blank"], "a bound read selects the blank site in SQL as the untied one")
	require.True(t, gateAdmitsStored(t, e, owner(), conceptPlatformSite, "site-blank"), "and the row gate admits it")
}

func TestABorrowedPrimaryPersonIsJudgedByTheirStoredRole(t *testing.T) {
	// Two engines over one database: the role is written through one and the
	// other must answer from the row, on its next request, with no restart.
	a, b, _, _, _ := livenessEngines(t)
	t.Cleanup(a.cache.close)
	t.Cleanup(b.cache.close)
	seedHierarchy(t, a)
	seedPrincipal(t, a, "dev", auth.RoleDeveloper)
	seedPrincipal(t, a, "adm", auth.RoleAdmin)
	seedAuthorityFixture(t, a, conceptIdentityUser, "gone", map[string]any{
		"displayName": "gone", "primaryEmail": "gone@example.test", "role": string(auth.RoleDeveloper), "active": false,
	})

	for user, judged := range map[string]bool{
		"dev":                    true,
		"v1:identity:user:dev":   true,
		"adm":                    true,
		"primary-owner":          true,
		"member":                 false, // stored viewer
		"client-owner":           false, // owns a client account and is not primary staff
		"gone":                   false, // an inactive person holds no role
		"nobody-with-such-an-id": false,
	} {
		require.Equal(t, judged, b.humanContentOperator(borrowedRequest(b, user)), "borrowed %s", user)
		// With no request memo the answer is the same, computed each time.
		require.Equal(t, judged, b.humanContentOperator(auth.ContextWithUserActor(context.Background(), user)), "borrowed %s, no memo", user)
	}

	// Work restored for its owner asserts writer for them whatever they hold
	// (RoleStandIn without Unranked): the stored role decides there too.
	standIn := func(user string) context.Context {
		return contextWithAccountScopeMemo(auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: user, Role: auth.RoleWriter, RoleStandIn: true}), b)
	}
	require.True(t, b.humanContentOperator(standIn("dev")))
	require.False(t, b.humanContentOperator(standIn("member")))

	// A badge's role is its terminal's ceiling. A developer badged into a
	// reader kiosk is still primary staff, and a client's person is not.
	badge := func(user string) context.Context {
		ac := auth.FallbackFromClaims(map[string]any{"sub": user, "class": "badge", "role": "owner", "role_ceiling": "reader"})
		require.Equal(t, auth.RoleReader, ac.Role)
		return contextWithAccountScopeMemo(auth.ContextWithAccess(context.Background(), ac), b)
	}
	require.True(t, b.humanContentOperator(badge("dev")), "a badge hid a developer behind its ceiling")
	require.False(t, b.humanContentOperator(badge("member")))

	// The answer is one request's: a request that already asked keeps it, and
	// the next request reads the row again.
	open := borrowedRequest(b, "dev")
	require.True(t, b.humanContentOperator(open))
	seedPrincipal(t, a, "dev", auth.Role("viewer"))
	require.True(t, b.humanContentOperator(open), "one request must give one answer")
	require.False(t, b.humanContentOperator(borrowedRequest(b, "dev")), "a person demoted through one replica was still judged as staff on the other")
	seedPrincipal(t, a, "member", auth.RoleDeveloper)
	require.True(t, b.humanContentOperator(borrowedRequest(b, "member")), "a person promoted through one replica was not judged on the other")
}

func TestAPersonAddedIsInTheAllowedSetOnTheNextRequest(t *testing.T) {
	a, b, _, _, _ := livenessEngines(t)
	t.Cleanup(a.cache.close)
	t.Cleanup(b.cache.close)
	seedHierarchy(t, a)
	seedPrincipal(t, a, "dev", auth.RoleDeveloper)

	before := ownSession(t, b, "dev", auth.RoleDeveloper)
	require.Equal(t, []string{"self"}, b.approvedOperatorAccounts(before))
	require.False(t, b.MayAccessAccountContent(before, "client"))
	require.Equal(t, []string{"self"}, b.approvedOperatorAccounts(borrowedRequest(b, "dev")))
	fingerprint := b.clientBoundaryFingerprint(before)

	// The account's owner adds dev, through the OTHER engine.
	placeStaff(t, a, "client", "dev", auth.AccountDeveloper)

	after := ownSession(t, b, "dev", auth.RoleDeveloper)
	require.Equal(t, []string{"client", "self"}, b.approvedOperatorAccounts(after), "a place given through one replica was not seen by the next request on the other")
	require.True(t, b.MayAccessAccountContent(after, "client"))
	require.False(t, b.MayAccessAccountContent(after, "other"))
	require.Equal(t, []string{"client", "self"}, b.approvedOperatorAccounts(borrowedRequest(b, "dev")))
	require.Equal(t, auth.AccountDeveloper, b.InClientAccount(after, "dev", "client"))
	require.NotEqual(t, fingerprint, b.clientBoundaryFingerprint(after), "the cache key must move when a person is added")
	// The request that asked before keeps the answer it was given.
	require.Equal(t, []string{"self"}, b.approvedOperatorAccounts(before))

	// The primary owner is in the account he was transferred out of and in the
	// one he owns, with no membership row for the second.
	require.Equal(t, []string{"client", "other", "self"}, b.approvedOperatorAccounts(ownSession(t, b, "primary-owner", auth.RoleOwner)))

	// Removed through account access management on one replica, gone on the
	// next request to the other.
	_, err := accessChange(t, a, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"dev"}, "remove": true})
	require.NoError(t, err)
	gone := ownSession(t, b, "dev", auth.RoleDeveloper)
	require.Equal(t, []string{"self"}, b.approvedOperatorAccounts(gone))
	require.False(t, b.MayAccessAccountContent(gone, "client"))
	require.Equal(t, fingerprint, b.clientBoundaryFingerprint(gone), "the same set and roles are the same key again")

	// Nobody is in an archived account: its rows are behind the boundary for
	// everybody from the primary side.
	archived, found, err := authorityRow(context.Background(), a.database(), conceptAccount, "other")
	require.NoError(t, err)
	require.True(t, found)
	payload := accountRowPayload(archived)
	payload["status"] = "archived"
	seedAuthorityFixture(t, a, conceptAccount, "other", payload)
	require.Equal(t, []string{"client", "self"}, b.approvedOperatorAccounts(ownSession(t, b, "primary-owner", auth.RoleOwner)))
}

// For a caller the boundary does not judge, access to an account's content is
// what the account stamp asked before the boundary existed: their account
// scope.
func TestTheBoundaryLeavesAnAccountsOwnPeopleTheirAccessToItsContent(t *testing.T) {
	e, _, _ := hierarchyFixture(t)
	member := ownSession(t, e, "member", clientOwnerRole)
	require.False(t, e.humanContentOperator(member))
	require.True(t, e.MayAccessAccountContent(member, "client"))
	require.True(t, e.MayAccessAccountContent(member, "v1:accounts:account:client"))
	require.False(t, e.MayAccessAccountContent(member, "other"))
	require.False(t, e.MayAccessAccountContent(member, "self"))
	// On an operator record as on any other kind: the owner role's answer
	// there (ownerKeepsOperatorRecord) is for nobody the boundary does not judge.
	for _, concept := range []string{conceptNote, "v1:commerce:quote"} {
		require.Equal(t, e.callerMayWriteAccount(member, concept, "client"), e.MayAccessAccountContent(member, "client"), "%s", concept)
		require.Equal(t, e.callerMayWriteAccount(member, concept, "other"), e.MayAccessAccountContent(member, "other"), "%s", concept)
	}

	stranger := ownSession(t, e, "stranger", clientOwnerRole)
	require.False(t, e.MayAccessAccountContent(stranger, "client"))

	// The cluster acting is an organization operator the boundary does not
	// judge, and may name any account, as before.
	system := contextWithAccountScopeMemo(auth.ContextWithSystemActor(context.Background(), "sweep"), e)
	require.True(t, e.MayAccessAccountContent(system, "client"))
	require.Equal(t, e.callerMayWriteAccount(system, conceptNote, "client"), e.MayAccessAccountContent(system, "client"))
}

func TestManagingAClientsPerson(t *testing.T) {
	e := approvalFixture(t)
	manages := func(ctx context.Context, target string) bool {
		t.Helper()
		ok, err := e.MayManageClientPerson(ctx, target)
		require.NoError(t, err)
		return ok
	}
	owner := func() context.Context { return ownSession(t, e, "primary-owner", auth.RoleOwner) }
	dev := func() context.Context { return ownSession(t, e, "dev", auth.RoleDeveloper) }

	// primary-owner is a Developer of client, where member is a Viewer.
	require.True(t, manages(owner(), "member"))
	require.True(t, manages(owner(), "v1:identity:user:member"))
	// Nobody manages the account's owner: a Developer is not above an Owner.
	require.False(t, manages(owner(), "client-owner"))
	// A primary person who is in nothing manages nobody a client account holds.
	require.False(t, manages(dev(), "member"))
	require.False(t, manages(borrowedRequest(e, "dev"), "member"), "borrowed, the stored role judges the same way")
	// A client's own person is not judged by the boundary; the rules they
	// already answer to decide.
	require.True(t, manages(ownSession(t, e, "client-owner", clientOwnerRole), "member"))
	require.True(t, manages(ownSession(t, e, "client-owner", clientOwnerRole), "primary-owner"))
	// Primary staff are not a client's people, whoever asks.
	require.True(t, manages(owner(), "dev"))
	require.True(t, manages(dev(), "adm"))
	require.True(t, manages(dev(), "primary-owner"), "a primary person in a client account is still primary staff")
	// Somebody in no client account belongs to none.
	require.True(t, manages(dev(), "stranger"))
	require.True(t, manages(dev(), "nobody-with-such-an-id"))
	// A blank target names nobody, and is not "somebody in no client account".
	require.False(t, manages(dev(), ""))
	require.False(t, manages(owner(), "  "))

	// At Admin or above AND strictly above the target's role there.
	placeStaff(t, e, "client", "dev", auth.AccountAdmin)
	require.True(t, manages(dev(), "member"), "an Admin of the account manages its Viewer")
	placeStaff(t, e, "client", "developer-a", auth.AccountAdmin)
	require.False(t, manages(dev(), "developer-a"), "an Admin is not above an Admin")
	require.True(t, manages(owner(), "developer-a"), "a Developer is above an Admin")
	placeStaff(t, e, "client", "dev", auth.AccountMember)
	require.False(t, manages(dev(), "member"), "a Member manages nobody, whoever is below them")

	// In EVERY client account the target is in. member joins "other", which
	// primary-owner owns and dev is not in.
	placeStaff(t, e, "client", "dev", auth.AccountDeveloper)
	require.True(t, manages(dev(), "member"))
	placeStaff(t, e, "other", "member", auth.AccountViewer)
	require.False(t, manages(dev(), "member"), "dev manages member in client and is not in other")
	require.True(t, manages(owner(), "member"), "primary-owner is above member in both")

	// A read that failed is an answer of its own, never "no client account".
	cancelled, cancel := context.WithCancel(owner())
	cancel()
	ok, err := e.MayManageClientPerson(cancelled, "member")
	require.Error(t, err)
	require.False(t, ok)
}

func TestManagingAClientAccount(t *testing.T) {
	e := approvalFixture(t)
	owner := func() context.Context { return ownSession(t, e, "primary-owner", auth.RoleOwner) }
	dev := func() context.Context { return ownSession(t, e, "dev", auth.RoleDeveloper) }

	require.True(t, e.MayManageClientAccount(owner(), "client"), "a Developer of the account")
	require.True(t, e.MayManageClientAccount(owner(), "v1:accounts:account:other"), "its Owner")
	require.False(t, e.MayManageClientAccount(dev(), "client"), "a primary person the account has not added")
	// The primary account and no account are not a client's: the cluster
	// role's own rules decide them, as before.
	require.True(t, e.MayManageClientAccount(dev(), "self"))
	require.True(t, e.MayManageClientAccount(dev(), ""))
	// A client's own people are not judged here.
	require.True(t, e.MayManageClientAccount(ownSession(t, e, "member", clientOwnerRole), "client"))
	require.True(t, e.MayManageClientAccount(ownSession(t, e, "stranger", clientOwnerRole), "other"))

	placeStaff(t, e, "client", "dev", auth.AccountMember)
	require.False(t, e.MayManageClientAccount(dev(), "client"), "a Member does not manage")
	placeStaff(t, e, "client", "dev", auth.AccountAdmin)
	require.True(t, e.MayManageClientAccount(dev(), "client"), "an Admin manages")
	require.False(t, e.MayManageClientAccount(dev(), "other"))
	require.True(t, e.MayManageClientAccount(borrowedRequest(e, "dev"), "client"), "borrowed, the stored role judges and the place is the same")
	require.False(t, e.MayManageClientAccount(borrowedRequest(e, "dev"), "other"))
}

func TestTheBoundarysExportedQuestionsAnswerFromTheResolver(t *testing.T) {
	e := approvalFixture(t)
	ctx := ownSession(t, e, "adm", auth.RoleAdmin)

	require.Equal(t, auth.AccountDeveloper, e.InClientAccount(ctx, "primary-owner", "client"))
	require.Equal(t, auth.AccountDeveloper, e.InClientAccount(ctx, "v1:identity:user:primary-owner", "v1:accounts:account:client"))
	require.Equal(t, auth.AccountOwner, e.InClientAccount(ctx, "primary-owner", "other"))
	require.Equal(t, auth.AccountOwner, e.InClientAccount(ctx, "client-owner", "client"))
	require.Equal(t, auth.AccountRole(""), e.InClientAccount(ctx, "dev", "client"))
	// The primary account keeps its cluster-role meaning and is never a place.
	require.Equal(t, auth.AccountRole(""), e.InClientAccount(ctx, "primary-owner", "self"))
	require.Equal(t, auth.AccountRole(""), e.InClientAccount(ctx, "primary-owner", ""))
	require.Equal(t, auth.AccountRole(""), e.InClientAccount(ctx, "", "client"))

	want := map[string]auth.AccountRole{"client": auth.AccountDeveloper, "other": auth.AccountOwner}
	got := e.ClientAccountsOf(ctx, "primary-owner")
	require.Equal(t, want, got)
	// The map is the caller's own: writing to it changes nobody's answer.
	got["client"] = auth.AccountOwner
	got["invented"] = auth.AccountOwner
	require.Equal(t, want, e.ClientAccountsOf(ctx, "primary-owner"))
	require.Equal(t, want, e.clientAccountRoles(ctx, "primary-owner"))
	require.Empty(t, e.ClientAccountsOf(ctx, "dev"))
	require.NotNil(t, e.ClientAccountsOf(ctx, "dev"))
}

// PersonMayReadRow is the boundary asked about somebody other than the caller
// (Task B10): the person a Library file is shared with, and the person opening
// it through the share. The answer is the one a read of the row by that person
// would give, read under a memo of its own; a row that records no client
// account costs no read; and a read that failed is an error, never a yes.
func TestWouldTheBoundaryLetThisPersonReadThisRow(t *testing.T) {
	e := boundaryCast(t)
	logStatements(e.database())
	// may asks about one row and answers with the statements the answer cost.
	may := func(ctx context.Context, user, concept, id string, payload map[string]any) (bool, int) {
		t.Helper()
		log := &statementLog{}
		ok, err := e.PersonMayReadRow(context.WithValue(ctx, statementLogKey{}, log), user, concept, id, payload)
		require.NoError(t, err, "%s asked about %s %s", user, concept, id)
		log.mu.Lock()
		defer log.mu.Unlock()
		return ok, len(log.statements)
	}
	site := func(account string) map[string]any {
		return map[string]any{"ownerUserId": userRef("client-owner"), "accountId": account, "hostname": "shop.memql.localhost"}
	}
	bg := context.Background()

	// A client's row: not for a primary person the account never added, and
	// yes for the account's own people and for primary people it added.
	ok, _ := may(bg, "dev", conceptPlatformSite, "site-third", site("third"))
	require.False(t, ok, "dev is in no client account")
	ok, _ = may(bg, "member", conceptPlatformSite, "site-third", site("third"))
	require.True(t, ok, "a client's own person is not judged")
	ok, _ = may(bg, "primary-owner", conceptPlatformSite, "site-client", site("client"))
	require.True(t, ok, "primary-owner is in client")
	ok, _ = may(bg, "primary-owner", conceptPlatformSite, "site-third", site("third"))
	require.False(t, ok, "primary-owner is not in third")

	// A person's own row passes wherever it is recorded, as on their own read.
	note := map[string]any{"ownerUserId": userRef("dev"), "accountId": "third", "title": "Mine"}
	ok, _ = may(bg, "dev", "v1:notes:note", "note-third", note)
	require.True(t, ok, "dev's own note, recorded under an account dev is not in")
	ok, _ = may(bg, "own2", "v1:notes:note", "note-third", note)
	require.False(t, ok, "dev's note is not own2's, and own2 is not in third")

	// A row that records no client account is anybody's to read as it was,
	// and nothing is read to say so: no account, or only the primary account.
	for name, payload := range map[string]map[string]any{
		"no account":                     {"ownerUserId": userRef("client-owner")},
		"the primary account":            site("self"),
		"the primary account, canonical": site(conceptAccount + ":self"),
	} {
		ok, statements := may(bg, "dev", conceptPlatformSite, "site-untied", payload)
		require.True(t, ok, name)
		require.Zero(t, statements, "%s: the answer read nothing", name)
	}
	// Nor is anything read for a kind the boundary does not cover.
	ok, statements := may(bg, "dev", conceptAccount, "third", map[string]any{"ownerUserId": "client-owner", "accountId": "third"})
	require.True(t, ok)
	require.Zero(t, statements, "an account row is not a boundary kind")

	// Asked on a request whose memo another person's reads resolved, the
	// answer is the asked person's own, and that memo is left as it was.
	req := ownSession(t, e, "primary-owner", auth.RoleOwner)
	require.Equal(t, []string{"client", "other", "self"}, e.approvedOperatorAccounts(req))
	require.NotNil(t, e.accountScopeFor(req))
	memo := req.Value(accountScopeMemoKey{}).(*accountScopeMemo)
	before := memoFootprint(memo)
	ok, _ = may(req, "dev", conceptPlatformSite, "site-client", site("client"))
	require.False(t, ok, "dev's own answer, not that of primary-owner, whose request it is")
	ok, _ = may(req, "member", conceptPlatformSite, "site-client", site("client"))
	require.True(t, ok)
	require.Equal(t, before, memoFootprint(memo), "the request's memo is unchanged")
	// A mark the caller's work carries is the caller's, and gives the person
	// asked about nothing.
	ok, _ = may(auth.ContextWithUnattendedAccount(req, "third"), "dev", conceptPlatformSite, "site-third", site("third"))
	require.False(t, ok, "work marked for third in primary-owner's name gives dev nothing")

	// A read that failed is an error, never a yes. The stored role first:
	// member is not judged when it can be read.
	ended, cancel := context.WithCancel(bg)
	cancel()
	ok, err := e.PersonMayReadRow(ended, "member", conceptPlatformSite, "site-third", site("third"))
	require.Error(t, err, "the stored role could not be read")
	require.False(t, ok)
	// Then where the person is placed, which the tolerant reader answers as
	// "in nothing" and only notes (auth.NoteReadFailure): the stored role is
	// read, and the request ends before anything else is.
	ends, stop := context.WithCancel(bg)
	defer stop()
	hook := &stopAfterTheStoredRole{stop: stop}
	e.database().AddQueryHook(hook)
	ok, err = e.PersonMayReadRow(context.WithValue(ends, stopAfterTheStoredRoleKey{}, hook), "primary-owner", conceptPlatformSite, "site-client", site("client"))
	require.True(t, hook.stopped, "the stored role was read before the request ended")
	require.Error(t, err, "where primary-owner is placed could not be read")
	require.False(t, ok)

	// A role test's session keeps its persona when it borrows anybody else
	// (auth.ContextWithUserActor), so it cannot ask about another person: the
	// answer would be the persona's.
	persona := auth.ContextWithAccess(bg, &auth.AccessContext{UserId: auth.RoleTestUserPrefix + "primary-owner-viewer", Role: auth.RoleReader})
	ok, err = e.PersonMayReadRow(persona, "dev", conceptPlatformSite, "site-third", site("third"))
	require.Error(t, err, "a role test asking about somebody else")
	require.False(t, ok)
}

// memoFootprint is everything a request memo holds, as one string a test
// compares before and after.
func memoFootprint(memo *accountScopeMemo) string {
	var keys []string
	memo.access.Range(func(key, _ any) bool {
		keys = append(keys, fmt.Sprintf("%T %v", key, key))
		return true
	})
	sort.Strings(keys)
	memo.mu.Lock()
	defer memo.mu.Unlock()
	return fmt.Sprintf("%s | scope %p | marked %d | members %d | client roles %d | primary staff %d",
		strings.Join(keys, ", "), memo.scope, len(memo.marked), len(memo.members), len(memo.clientRoles), len(memo.primaryStaff))
}

// stopAfterTheStoredRole ends a request's context once a statement reading a
// person's user row has run under it, so every read after it fails.
type stopAfterTheStoredRole struct {
	stop    context.CancelFunc
	stopped bool
}

type stopAfterTheStoredRoleKey struct{}

func (h *stopAfterTheStoredRole) BeforeQuery(ctx context.Context, _ *bun.QueryEvent) context.Context {
	return ctx
}

func (h *stopAfterTheStoredRole) AfterQuery(ctx context.Context, event *bun.QueryEvent) {
	if ctx.Value(stopAfterTheStoredRoleKey{}) != h || h.stopped || !strings.Contains(event.Query, "'"+conceptIdentityUser+"'") {
		return
	}
	h.stopped = true
	h.stop()
}

func TestTheResolverStillAgreesAfterItReadsLess(t *testing.T) {
	e := approvalFixture(t)
	_, err := accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"dev"}, "role": "developer"})
	require.NoError(t, err)
	// An active row nobody in the account gave, which account access
	// management no longer writes (Task B4): planted, as a row from before
	// that rule would stand.
	seedMembership(t, e, "acct-client", "dev2", "active")

	// One membership stored with the canonical userId and groupId, as the
	// engine writes it, and one stored bare, as a direct insert or a row from
	// before the references were canonical. Both must be found.
	placeStaff(t, e, "client", "adm", auth.AccountAdmin)
	stored := membershipRow(t, e, "acct-client", "adm")
	require.Equal(t, conceptIdentityUser+":adm", stored["userId"])
	require.Equal(t, conceptIdentityGroup+":acct-client", stored["groupId"])
	seedAuthorityFixture(t, e, conceptIdentityGroupMembership, "acct-other-stranger", map[string]any{
		"groupId": "acct-other", "userId": "stranger", "accountId": "other", "ownerUserId": "",
		"origin": "added", "status": "active", "organizationRole": "member", "addedBy": "primary-owner",
	})

	people := []string{"primary-owner", "client-owner", "developer-a", "developer-b", "member", "stranger", "dev", "dev2", "adm"}
	for _, memo := range []bool{false, true} {
		for _, p := range people {
			for _, spelled := range []string{p, conceptIdentityUser + ":" + p} {
				ctx := context.Background()
				if memo {
					ctx = contextWithAccountScopeMemo(ctx, e)
				}
				roles := e.clientAccountRoles(ctx, spelled)
				require.NotContains(t, roles, "self")
				for _, account := range []string{"client", "other"} {
					require.Equal(t, inAccountOf(t, e, account, p), roles[account], "%s in %s (memo %v)", spelled, account, memo)
				}
			}
		}
	}
	// Spot checks, so agreement cannot hide a shared mistake.
	roles := func(user string) map[string]auth.AccountRole { return e.clientAccountRoles(context.Background(), user) }
	require.Equal(t, auth.AccountDeveloper, roles("dev")["client"])
	require.NotContains(t, roles("dev2"), "client")
	require.Equal(t, auth.AccountOwner, roles("primary-owner")["other"])
	require.Equal(t, auth.AccountDeveloper, roles("primary-owner")["client"])
	require.Equal(t, auth.AccountAdmin, roles("adm")["client"], "the membership stored with canonical ids")
	require.Equal(t, auth.AccountMember, roles("stranger")["other"], "the membership stored bare")
	require.Equal(t, auth.AccountViewer, roles("member")["client"])
	require.Empty(t, roles("nobody-with-such-an-id"))
}

// membershipVersion stores one membership row directly under the id and at
// the time given, so a test can state both spellings of one row and which of
// them is newer. Nothing else writes a bare id: the engine stores the
// canonical spelling.
func membershipVersion(t *testing.T, e *MemQLEngine, storedID string, at time.Time, payload map[string]any) {
	t.Helper()
	encoded, err := json.Marshal(payload)
	require.NoError(t, err)
	at = at.UTC().Truncate(time.Microsecond)
	row := memorynodes.MemoryNode{ID: storedID, Concept: conceptIdentityGroupMembership, Type: memorynodes.NodeTypeObject, CreatedAt: at, CreatedBy: "test-fixture", Schema: json.RawMessage(`{}`), Payload: encoded}
	_, err = e.database().NewInsert().Model(&row).Exec(context.Background())
	require.NoError(t, err)
	e.InvalidateCacheForConcept(conceptIdentityGroupMembership)
	t.Cleanup(func() {
		_, err := e.database().NewDelete().Model((*memorynodes.MemoryNode)(nil)).Where(`id = ? AND concept = ? AND "createdAt" = ?`, storedID, conceptIdentityGroupMembership, at).Exec(context.Background())
		if err != nil {
			t.Error(err)
		}
		e.InvalidateCacheForConcept(conceptIdentityGroupMembership)
	})
}

func TestBothSpellingsOfAnIdAreOnePlace(t *testing.T) {
	approved := func(user, group string) map[string]any {
		return map[string]any{
			"groupId": group, "userId": user, "accountId": "client", "ownerUserId": "", "origin": "added",
			"status": "active", "organizationRole": "developer", "addedBy": "client-owner", "clientApprovedBy": "client-owner",
		}
	}
	removed := func(user, group string) map[string]any {
		return map[string]any{
			"groupId": group, "userId": user, "accountId": "client", "ownerUserId": "", "origin": "added",
			"status": "removed", "organizationRole": "developer", "addedBy": "client-owner", "removedBy": "client-owner",
		}
	}
	const (
		bareUser, bareGroup = "dev", "acct-client"
		fullUser, fullGroup = conceptIdentityUser + ":dev", conceptIdentityGroup + ":acct-client"
		// One row id in its two spellings.
		bareID = "acct-client-dev"
		fullID = conceptIdentityGroupMembership + ":acct-client-dev"
		// A second row for the same person and group, as a writer that
		// derived the id from the canonical user id would have left.
		otherID = conceptIdentityGroupMembership + ":acct-client-v1-identity-user-dev"
	)
	both := func(t *testing.T, e *MemQLEngine) (state, rows auth.AccountRole) {
		t.Helper()
		state = inAccountOf(t, e, "client", "dev")
		rows = e.clientAccountRoles(context.Background(), "dev")["client"]
		require.Equal(t, state, rows, "inAccount and clientAccountRoles disagree about one person in one account")
		require.Equal(t, rows, e.clientAccountRoles(contextWithAccountScopeMemo(context.Background(), e), fullUser)["client"], "the canonical spelling of the person")
		return state, rows
	}
	older := time.Now().UTC().Add(-2 * time.Minute)
	newer := older.Add(time.Minute)
	// One fixture for every case: each case stores its own rows for "dev",
	// who is in nothing, and removes them when it ends.
	e := approvalFixture(t)

	t.Run("approved bare, then removed canonical", func(t *testing.T) {
		membershipVersion(t, e, bareID, older, approved(bareUser, bareGroup))
		state, _ := both(t, e)
		require.Equal(t, auth.AccountDeveloper, state, "a membership stored bare places the person")
		membershipVersion(t, e, fullID, newer, removed(fullUser, fullGroup))
		state, _ = both(t, e)
		require.Equal(t, auth.AccountRole(""), state, "the newer row removed the person, and the older spelling still placed them")
	})

	t.Run("removed bare, then approved canonical", func(t *testing.T) {
		membershipVersion(t, e, bareID, older, removed(bareUser, bareGroup))
		state, _ := both(t, e)
		require.Equal(t, auth.AccountRole(""), state)
		membershipVersion(t, e, fullID, newer, approved(fullUser, fullGroup))
		state, _ = both(t, e)
		require.Equal(t, auth.AccountDeveloper, state, "the newer row places the person")
	})

	// Two rows under two ids for one person in one group: the newer decides,
	// whichever spelling each uses and whatever the older one says.
	t.Run("two rows, the newer removes", func(t *testing.T) {
		membershipVersion(t, e, fullID, older, approved(bareUser, bareGroup))
		membershipVersion(t, e, otherID, newer, removed(fullUser, fullGroup))
		state, _ := both(t, e)
		require.Equal(t, auth.AccountRole(""), state)
	})
	t.Run("two rows, the newer places", func(t *testing.T) {
		membershipVersion(t, e, otherID, older, removed(fullUser, fullGroup))
		membershipVersion(t, e, fullID, newer, approved(bareUser, bareGroup))
		state, _ := both(t, e)
		require.Equal(t, auth.AccountDeveloper, state)
	})
	t.Run("two active rows, the newer is not approved", func(t *testing.T) {
		membershipVersion(t, e, fullID, older, approved(fullUser, fullGroup))
		unapproved := approved(bareUser, bareGroup)
		delete(unapproved, "clientApprovedBy")
		membershipVersion(t, e, otherID, newer, unapproved)
		state, _ := both(t, e)
		require.Equal(t, auth.AccountRole(""), state, "the newer row is the place, and nobody in the account gave it")
	})

	// The loaded account state keeps one row for an id stored in both
	// spellings, the canonical one (loadAccountAccess keys its rows by bare
	// id in id order). The engine stores only that spelling, so it is the
	// newer of the two unless a bare row was inserted around the engine
	// afterwards. The resolver keeps the same row, so even then the two
	// answers are one answer.
	t.Run("a bare row inserted after its canonical twin", func(t *testing.T) {
		membershipVersion(t, e, fullID, older, approved(fullUser, fullGroup))
		membershipVersion(t, e, bareID, newer, removed(bareUser, bareGroup))
		both(t, e)
	})
}

func TestSeedClientAccountPlacesItsOwner(t *testing.T) {
	e := hierarchyTestEngine(t)
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	account := uniqueSuffix("acme")
	dbtest.SeedClientAccount(t, e.database().DB, account, "Acme", "dev", "app:deployables")

	roles := e.clientAccountRoles(context.Background(), "dev")
	require.Equal(t, auth.AccountOwner, roles[account], "the fixture's owner is in the account as its Owner")
	require.Equal(t, auth.AccountOwner, inAccountOf(t, e, account, "dev"))
	// The owner's membership of the account's own group is there too, which is
	// what the account scope and the grant resolver read.
	member := membershipRow(t, e, "acct-"+account, "dev")
	require.Equal(t, "active", member["status"])
	require.Equal(t, "added", member["origin"])
	group, found, err := authorityRow(context.Background(), e.database(), conceptIdentityGroup, "acct-"+account)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "account", accountRowPayload(group)["kind"])
	stored, found, err := authorityRow(context.Background(), e.database(), conceptAccount, account)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, []any{"app:deployables"}, accountRowPayload(stored)["allowedApps"])
	// The user row is the test's own to seed.
	_, found, err = authorityRow(context.Background(), e.database(), conceptIdentityUser, "somebody-the-fixture-never-wrote")
	require.NoError(t, err)
	require.False(t, found)

	// The row carries only fields the concept declares: an engine update
	// read-merges and validates the stored payload, so an undeclared key would
	// refuse this rename.
	_, err = e.Execute(rankActorCtx("dev", auth.RoleDeveloper), `mutation updateClientAccount(accountId: `+langparser.QuoteString(account)+`, name: "Acme Renamed")`)
	require.NoError(t, err)
	renamed, found, err := authorityRow(context.Background(), e.database(), conceptAccount, account)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "Acme Renamed", accountRowPayload(renamed)["name"])
	require.Equal(t, auth.AccountOwner, e.clientAccountRoles(context.Background(), "dev")[account])

	// With no apps the list is stored empty, never absent: an absent list
	// means "whatever the group's old grants say".
	bare := uniqueSuffix("bare")
	dbtest.SeedClientAccount(t, e.database().DB, "v1:accounts:account:"+bare, "Bare", "v1:identity:user:dev")
	stored, found, err = authorityRow(context.Background(), e.database(), conceptAccount, bare)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, []any{}, accountRowPayload(stored)["allowedApps"])
	require.Equal(t, auth.AccountOwner, e.clientAccountRoles(context.Background(), "dev")[bare])
}

// A context the server builds to write as an author is not the author's own
// session, whatever sign-in sits under it. The boundary therefore judges the
// author by their STORED role. A primary person is judged and given the
// allowed set their rows answer. A client's own person is not judged.
func TestAnAuthorsWriterContextIsJudgedByTheirStoredRole(t *testing.T) {
	e, _, _ := hierarchyFixture(t)
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)

	// The authoring writes (authoring_staged.go, authoring_promote_durable.go
	// and their siblings) build it on whatever context they are handed: here
	// one that carries nobody's sign-in.
	author := func(user string) context.Context {
		return contextWithAccountScopeMemo(auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: user, Role: auth.RoleWriter}), e)
	}
	// From the wire (component/grpc authoring_handlers.go) the context handed
	// in is the caller's own stream context, so the writer sits over their own
	// sign-in. RequirePersonSession admits that context.
	overOwnSignIn := func(user string, role auth.Role) context.Context {
		own := ownSessionContext(t, context.Background(), user, role)
		return contextWithAccountScopeMemo(auth.ContextWithAccess(own, &auth.AccessContext{UserId: conceptIdentityUser + ":" + user, Role: auth.RoleWriter}), e)
	}
	_, err := auth.RequirePersonSession(overOwnSignIn("dev", auth.RoleDeveloper))
	require.NoError(t, err, "the case is the one RequirePersonSession cannot tell from a session")

	for name, ctx := range map[string]context.Context{
		"over no sign-in":               author("dev"),
		"over the author's own sign-in": overOwnSignIn("dev", auth.RoleDeveloper),
	} {
		require.True(t, e.humanContentOperator(ctx), "dev %s", name)
		require.Equal(t, []string{"self"}, e.approvedOperatorAccounts(ctx), "dev %s", name)
		require.False(t, e.MayAccessAccountContent(ctx, "client"), "dev %s", name)
	}
	// The primary owner is judged by the stored role, and their rows place
	// them in client and other.
	require.True(t, e.humanContentOperator(overOwnSignIn("primary-owner", auth.RoleOwner)))
	require.Equal(t, []string{"client", "other", "self"}, e.approvedOperatorAccounts(overOwnSignIn("primary-owner", auth.RoleOwner)))
	// A client's own person, stored as a viewer, is not judged, however the
	// context is built.
	for name, ctx := range map[string]context.Context{
		"over no sign-in":        author("member"),
		"over their own sign-in": overOwnSignIn("member", clientOwnerRole),
	} {
		require.False(t, e.humanContentOperator(ctx), "member %s", name)
		require.Empty(t, e.approvedOperatorAccounts(ctx), "member %s", name)
	}
}

// A person's own session is judged by the role its sign-in resolved, and the
// judged test reads nothing to answer it, for a primary person and a client's
// own person alike. Any other actor costs one read of the stored role per
// request, however often the request asks.
func TestAPersonsOwnSessionReadsNoStoredRole(t *testing.T) {
	e, _, _ := hierarchyFixture(t)
	counter := &identityReadCounter{}
	e.database().AddQueryHook(counter)
	// reads is how many statements naming a user, group, membership,
	// invitation or grant the judged test makes when it is asked twice on one
	// request.
	reads := func(ctx context.Context, judged bool) int {
		t.Helper()
		return counter.counted(ctx, func(ctx context.Context) {
			require.Equal(t, judged, e.humanContentOperator(ctx))
			require.Equal(t, judged, e.humanContentOperator(ctx), "asked again on the same request")
		})
	}

	own := ownSession(t, e, "primary-owner", auth.RoleOwner)
	require.Zero(t, reads(own, true), "a person's own session read their stored role")
	// The allowed set reads where the person is placed (clientAccountRoles),
	// and never asks for the stored role.
	require.Equal(t, []string{"client", "other", "self"}, e.approvedOperatorAccounts(own))
	require.False(t, storedRoleAsked(own, "primary-owner"))
	require.Zero(t, reads(ownSession(t, e, "member", clientOwnerRole), false), "a client's own person in their own session")

	id := conceptIdentityUser + ":primary-owner"
	// An authenticated HTTP route builds its actor from the token's claims
	// (FallbackFromClaims). The claimed role is not a user row's.
	claims := map[string]any{"sub": id, "role": string(auth.RoleOwner)}
	fallback := contextWithAccountScopeMemo(auth.ContextWithAccess(auth.ContextWithClaims(context.Background(), claims), auth.FallbackFromClaims(claims)), e)
	require.Equal(t, 1, reads(fallback, true), "an actor built from the token's claims")
	// A mesh receiver binds an actor built from the origin node's.
	a, err := auth.ForwardedAuthorityForUser(&auth.AccessContext{UserId: id, Role: auth.RoleOwner}, auth.ForwardedClassUser, "", time.Time{}, time.Now())
	require.NoError(t, err)
	verified, err := auth.VerifyForwardedAuthority(a, time.Now())
	require.NoError(t, err)
	forwarded := contextWithAccountScopeMemo(auth.BindForwardedContext(context.Background(), a.Principal().Claims, verified, a), e)
	require.Equal(t, 1, reads(forwarded, true), "a forwarded hop")
	// The allowed set asks for the stored role again, and the request memo
	// answers it.
	require.Equal(t, []string{"client", "other", "self"}, e.approvedOperatorAccounts(forwarded))
}

// A role that outlived its row, against real rows. member's row says viewer,
// and newcomer has no row at all, while their tokens still say operator. Both
// are judged and held to what their rows place them in. A client's person
// whose token agrees with their row, and the same person borrowed, are not
// judged.
func TestAStaleOperatorRoleIsJudgedAgainstTheRealRow(t *testing.T) {
	e, _, _ := hierarchyFixture(t)
	tokenActor := func(user string, claimed auth.Role) context.Context {
		claims := map[string]any{"sub": conceptIdentityUser + ":" + user, "role": string(claimed)}
		return contextWithAccountScopeMemo(auth.ContextWithAccess(auth.ContextWithClaims(context.Background(), claims), auth.FallbackFromClaims(claims)), e)
	}

	require.True(t, e.humanContentOperator(tokenActor("member", auth.RoleDeveloper)), "a viewer whose token still says developer")
	require.Equal(t, []string{"client", "self"}, e.approvedOperatorAccounts(tokenActor("member", auth.RoleDeveloper)), "held to the account their row places them in")
	require.False(t, e.MayAccessAccountContent(tokenActor("member", auth.RoleDeveloper), "other"))
	require.True(t, e.humanContentOperator(tokenActor("newcomer", auth.RoleOwner)), "a first sign-in with no user row whose token says owner")
	require.Equal(t, []string{"self"}, e.approvedOperatorAccounts(tokenActor("newcomer", auth.RoleOwner)))

	require.False(t, e.humanContentOperator(tokenActor("member", clientOwnerRole)), "a viewer whose token says viewer")
	require.False(t, e.humanContentOperator(tokenActor("newcomer", auth.RoleWriter)), "a first sign-in whose token says writer")
	require.False(t, e.humanContentOperator(borrowedRequest(e, "member")), "a client's person borrowed")
}
