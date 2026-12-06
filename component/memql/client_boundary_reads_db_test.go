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

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/metrics"
)

// The client boundary on the READ path (client approval design, step 1; Task
// B2 of docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md): a judged
// person's account scope, the boundary node AND-ed into every read of a
// boundary kind, in SQL and in the row gate, and the cache keys.
// client_boundary_db_test.go holds the boundary's own functions; this file
// holds what a read returns once they are wired in.
//
// THE CAST (boundaryCast). hierarchyFixture leaves primary-owner, the cluster
// owner, a Developer of "client" (the previous owner's place after a transfer)
// and the owner of "other"; and the client's own people client-owner (the owner
// of "client"), developer-a, developer-b, member and stranger, all with the
// cluster role viewer. boundaryCast adds dev (developer) and adm (admin),
// primary staff in no account; own2, a second owner-role person in no account;
// "third", a client account owned by client-owner that nobody from the primary
// side is in; and "self", the primary account's row.

func boundaryCast(t *testing.T) *MemQLEngine {
	t.Helper()
	e, _, _ := hierarchyFixture(t)
	seedBoundaryCast(t, e)
	return e
}

// seedBoundaryCast writes boundaryCast's additions through e. It is separate so
// a test over two engines can seed through one and read through the other.
func seedBoundaryCast(t *testing.T, e *MemQLEngine) {
	t.Helper()
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	seedPrincipal(t, e, "adm", auth.RoleAdmin)
	seedPrincipal(t, e, "own2", auth.RoleOwner)
	seedAccountOwnedBy(t, e, "client-owner", clientOwnerRole, "third", "Third")
	seedGroup(t, e, "acct-third", "Third", "account", "third")
	seedAccountOwnedBy(t, e, "primary-owner", auth.RoleOwner, "self", "Primary")
}

// admitToAccount places user in account as the account would (placeStaff),
// first writing the account's own group when the fixture made none. A place is
// an approved membership of acct-<account>, and an account seeded without that
// group admits nobody (accountOwnGroup), which is how many older fixtures seed
// a client account. For tests that need a primary person to BE in an account,
// not for tests of the rule that admits them.
func admitToAccount(t *testing.T, e *MemQLEngine, account, user string, role auth.AccountRole) {
	t.Helper()
	group := "acct-" + BareShortId(account)
	if _, found, err := authorityRow(context.Background(), e.database(), conceptIdentityGroup, group); err != nil {
		t.Fatal(err)
	} else if !found {
		seedGroup(t, e, group, BareShortId(account), "account", BareShortId(account))
	}
	placeStaff(t, e, account, user, role)
}

// rootsVisibleTo is the bare ids of the rows a read returns as its own, its
// roots, leaving out what its expansion brought in.
func rootsVisibleTo(t *testing.T, e *MemQLEngine, ctx context.Context, call string) map[string]bool {
	t.Helper()
	res, err := e.Execute(ctx, call)
	require.NoError(t, err, "%s", call)
	out := map[string]bool{}
	for _, id := range res.Bundle.GetRootIds() {
		out[BareShortId(id)] = true
	}
	return out
}

// gateAdmitsStored asks the row gate of a filtered read (admitRowAuthzNode)
// about one row as it is stored, on a request of its own with the two memos a
// read installs (the read floor and the rank branch read the rank memo).
func gateAdmitsStored(t *testing.T, e *MemQLEngine, ctx context.Context, concept, id string) bool {
	t.Helper()
	row, found, err := authorityRow(context.Background(), e.database(), concept, id)
	require.NoError(t, err)
	require.True(t, found, "%s %s was not stored", concept, id)
	return admitRowAuthzNode(contextWithAccountScopeMemo(contextWithRankScopeMemo(ctx, e), e), row)
}

// userRef is a person's id as the engine stores an owner field: an outgoing
// relationship, canonical. An owner-scoped read compares that spelling in SQL.
func userRef(id string) string {
	return conceptIdentityUser + ":" + id
}

// rawRead is the unbound read of a whole concept, the generic browse a client
// sends as a query string. Only the row gate decides it.
func rawRead(concept string) string {
	return fmt.Sprintf(`concept==%s`, langparser.QuoteString(concept))
}

// accountSpellings is the set a scope holds for ids, in the order a test
// compares.
func accountSpellings(ids ...string) []string {
	set := map[string]struct{}{}
	for _, id := range ids {
		addAccountSpellings(set, id)
	}
	return sortedSetKeys(set)
}

func scopeAccounts(s *accountScope) []string {
	if s == nil {
		return nil
	}
	return sortedSetKeys(s.accounts)
}

func sortedSetKeys(set map[string]struct{}) []string {
	out := make([]string, 0, len(set))
	for key := range set {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

func TestAPrimaryPersonsScopeIsThePrimaryAccountAndTheAccountsTheyAreIn(t *testing.T) {
	e := boundaryCast(t)

	dev := e.accountScopeFor(ownSession(t, e, "dev", auth.RoleDeveloper))
	require.False(t, dev.everyAccount, "a primary person is no longer a standing member of every account")
	require.Equal(t, accountSpellings("self"), scopeAccounts(dev), "a primary person in no client account reaches the primary account and nothing else")

	owner := e.accountScopeFor(ownSession(t, e, "primary-owner", auth.RoleOwner))
	require.False(t, owner.everyAccount, "the cluster owner in their own session is judged like any primary person")
	require.Equal(t, accountSpellings("self", "client", "other"), scopeAccounts(owner),
		"the cluster owner reaches the primary account, the account that kept them as a Developer and the account they own")

	placeStaff(t, e, "client", "dev", auth.AccountViewer)
	placed := e.accountScopeFor(ownSession(t, e, "dev", auth.RoleDeveloper))
	require.Equal(t, accountSpellings("self", "client"), scopeAccounts(placed), "a place the account gave is in the scope on the next request")

	// The same person borrowed in the server's name is judged by their stored
	// role and resolves the same scope.
	require.Equal(t, accountSpellings("self", "client"), scopeAccounts(e.accountScopeFor(borrowedRequest(e, "dev"))))

	// A client's own member is not judged and keeps what their memberships give.
	member := e.accountScopeFor(ownSession(t, e, "member", clientOwnerRole))
	require.False(t, member.everyAccount)
	require.Equal(t, accountSpellings("client"), scopeAccounts(member))
}

func TestTheClusterActingKeepsEveryAccount(t *testing.T) {
	e := boundaryCast(t)
	seedSiteFor(t, e, "site-third", "client-owner", "third")

	operatorClaims := map[string]any{"sub": auth.OperatorSubject, "role": string(auth.RoleOwner), auth.OperatorClaimKey: map[string]any{"source": "operator_key"}}
	actors := []struct {
		name string
		ctx  func() context.Context
	}{
		{"the cluster acting for itself", func() context.Context {
			return auth.ContextWithSystemActor(context.Background(), "boundary-reads")
		}},
		{"the operator credential", func() context.Context {
			return auth.ContextWithAccess(auth.ContextWithClaims(context.Background(), operatorClaims), auth.FallbackFromClaims(operatorClaims))
		}},
		{"a server actor holding the owner role", func() context.Context {
			return auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: "system:edge-publish", Role: auth.RoleOwner})
		}},
	}
	for _, actor := range actors {
		ctx := contextWithAccountScopeMemo(actor.ctx(), e)
		require.False(t, e.humanContentOperator(ctx), "%s is not judged", actor.name)
		require.True(t, e.accountScopeFor(ctx).everyAccount, "%s keeps every account", actor.name)
		require.True(t, rootsVisibleTo(t, e, contextWithAccountScopeMemo(actor.ctx(), e), `query sitesAll()`)["site-third"],
			"%s still reads a client's site nobody from the primary side was admitted to", actor.name)
	}
}

func TestUnattendedWorkReachesItsOwnAccount(t *testing.T) {
	e := boundaryCast(t)

	marked := contextWithAccountScopeMemo(auth.ContextWithUnattendedAccount(auth.ContextWithUserActor(context.Background(), "dev"), "client"), e)
	scope := e.accountScopeFor(marked)
	require.True(t, scope.admits("client"), "work marked for an account reaches that account")
	require.True(t, scope.admits("self"), "the mark adds its account to the primary account, it does not replace it")
	require.False(t, scope.admits("other"), "the mark adds its own account and no other")

	unmarked := e.accountScopeFor(borrowedRequest(e, "dev"))
	require.Equal(t, accountSpellings("self"), scopeAccounts(unmarked), "the same borrow without the mark reaches the primary account alone")
}

func TestAMarkAddedInsideARequestIsSeenByItsScope(t *testing.T) {
	e := boundaryCast(t)
	seedSiteFor(t, e, "site-client", "client-owner", "client")

	// One request, borrowing dev: its scope is resolved once and memoised.
	request := borrowedRequest(e, "dev")
	require.Equal(t, accountSpellings("self"), scopeAccounts(e.accountScopeFor(request)))
	memo := request.Value(accountScopeMemoKey{}).(*accountScopeMemo)
	require.NotNil(t, memo.scope, "the request's scope is now memoised")

	// The same request marked for "client", the shape a builtin's handler makes
	// when it marks the borrow it was handed.
	marked := auth.ContextWithUnattendedAccount(request, "client")
	require.True(t, e.accountScopeFor(marked).admits("client"),
		"a mark added inside a request is seen by a scope of its own, not by the one resolved before the mark existed")
	require.True(t, rootsVisibleTo(t, e, marked, `query sitesAll()`)["site-client"],
		"a nested read on the marked context reads the marked account's site: the tier's account arm and the boundary agree")
	require.False(t, rootsVisibleTo(t, e, request, `query sitesAll()`)["site-client"], "the unmarked context of the same request still reads none")

	markedOther := e.accountScopeFor(auth.ContextWithUnattendedAccount(request, "other"))
	require.True(t, markedOther.admits("other"))
	require.False(t, markedOther.admits("client"), "each mark resolves its own scope")

	// Two marked borrows of two people for one account, on one request memo,
	// each get their own resolution.
	devMarked := auth.ContextWithUnattendedAccount(auth.ContextWithUserActor(request, "dev"), "client")
	memberMarked := auth.ContextWithUnattendedAccount(auth.ContextWithUserActor(request, "member"), "client")
	require.Equal(t, accountSpellings("self", "client"), scopeAccounts(e.accountScopeFor(devMarked)))
	memberUnmarked := e.accountScopeFor(borrowedRequest(e, "member"))
	require.Equal(t, scopeAccounts(memberUnmarked), scopeAccounts(e.accountScopeFor(memberMarked)),
		"a client's own member is not judged, and a mark changes nothing about what they reach")
	require.NotEqual(t, scopeAccounts(e.accountScopeFor(devMarked)), scopeAccounts(e.accountScopeFor(memberMarked)),
		"the two marked borrows did not share one resolution")
}

// TestANestedBorrowInsideMarkedWorkInheritsTheFirstPersonsScope is review
// item M6 of Task B2: a request whose first account scope is resolved on a
// marked context still has one request scope, the first person's, and a
// nested borrow of a second person (for whom the first person's mark does not
// hold) inherits it, as every nested borrow did before the marks were read
// (accountScopeFromContext).
func TestANestedBorrowInsideMarkedWorkInheritsTheFirstPersonsScope(t *testing.T) {
	e := boundaryCast(t)
	// Two people the boundary does not judge, at a role the catalog knows (a
	// borrowed person is resolved by the role on their row, and the cast's
	// client people carry "viewer", which a borrow does not resolve): worker,
	// a member of "client", and loner, in no account.
	seedPrincipal(t, e, "worker", auth.RoleWriter)
	seedPrincipal(t, e, "loner", auth.RoleWriter)
	admitToAccount(t, e, "client", "worker", auth.AccountViewer)
	alone := func(user string) []string {
		t.Helper()
		return scopeAccounts(e.accountScopeFor(borrowedRequest(e, user)))
	}
	require.Equal(t, accountSpellings("client"), alone("worker"))
	require.Empty(t, alone("loner"), "the two people resolve different scopes on requests of their own, or this test proves nothing")

	// The server acting for one of "client"'s rows in worker's name. This is
	// the request's first resolution.
	marked := auth.ContextWithUnattendedAccount(borrowedRequest(e, "worker"), "client")
	require.True(t, e.accountScopeFor(marked).admits("client"))

	// Inside it, the server borrows a second person. The mark is worker's, so
	// the second person's context carries none.
	nested := auth.ContextWithUserActor(marked, "loner")
	_, markedForThem := auth.UnattendedAccountFromContext(nested)
	require.False(t, markedForThem)
	require.Equal(t, alone("worker"), scopeAccounts(e.accountScopeFor(nested)),
		"the nested borrow inherits the request's scope, which is the first person's unmarked scope")
}

// The cluster-owner arm of the owned tier opens no client's rows: not in an
// account the cluster owner is not in, which the boundary cuts, and not in one
// that placed him, where he holds the role it gave
// (client_boundary_cluster_owner.go). A member's private folder is such a row.
// The pure cluster-owner tier is the one exception, for the owner role alone:
// its kinds are operator records, which stay with him in every account (the
// owner's decision "Option A"; client_boundary_operator_records_db_test.go).
func TestTheClusterOwnerEscapeDoesNotOpenAClientsRows(t *testing.T) {
	e := boundaryCast(t)
	const folder = "v1:library:folder"
	require.True(t, accountContentConcept(folder), "a composite-tier kind that records an account is a boundary kind")
	seedRowIn(t, e, folder, "f-client", "ownerUserId", userRef("member"), "client", map[string]any{"name": "In client"})
	seedRowIn(t, e, folder, "f-third", "ownerUserId", userRef("member"), "third", map[string]any{"name": "In third"})
	seedRowIn(t, e, folder, "f-self", "ownerUserId", userRef("member"), "self", map[string]any{"name": "In the primary account"})

	owner := func() context.Context { return ownSession(t, e, "primary-owner", auth.RoleOwner) }
	read := rootsVisibleTo(t, e, owner(), rawRead(folder))
	require.False(t, read["f-third"], "the cluster-owner arm does not open a member's folder in an account the cluster owner is not in")
	// Nor in one they are in: the account made him a Developer, and a
	// client's own Developer reads no member's private folder.
	require.False(t, read["f-client"], "the cluster-owner arm does not open a member's folder in an account that placed him either")
	require.True(t, read["f-self"], "the primary account's folder is read through the arm as on main")
	require.False(t, gateAdmitsStored(t, e, owner(), folder, "f-client"))
	require.False(t, gateAdmitsStored(t, e, owner(), folder, "f-third"))
	require.True(t, gateAdmitsStored(t, e, owner(), folder, "f-self"))

	// A quote is an operator record: the owner role reads it in an account
	// that has not added him.
	seedRowIn(t, e, "v1:commerce:quote", "q-third", "", "", "third", map[string]any{"status": "draft"})
	require.True(t, rootsVisibleTo(t, e, owner(), rawRead("v1:commerce:quote"))["q-third"])

	system := func() context.Context { return auth.ContextWithSystemActor(context.Background(), "boundary-reads") }
	all := rootsVisibleTo(t, e, system(), rawRead(folder))
	require.True(t, all["f-client"] && all["f-third"], "the cluster acting for itself reads both")
}

func TestRankDoesNotOpenAClientsRows(t *testing.T) {
	e := boundaryCast(t)
	const run = "v1:pipelines:run"
	seedRowIn(t, e, run, "r-client", "ownerUserId", userRef("member"), "client", map[string]any{"status": "queued", "queuedAt": "2026-11-01T10:00:00Z"})
	seedRowIn(t, e, run, "r-self", "ownerUserId", userRef("member"), "self", map[string]any{"status": "queued", "queuedAt": "2026-11-01T11:00:00Z"})

	runs := rootsVisibleTo(t, e, ownSession(t, e, "dev", auth.RoleDeveloper), `query pipelineRunsBrowseAll()`)
	require.False(t, runs["r-client"], "the developer read floor does not open a client's runs to a developer the account did not admit")
	require.True(t, runs["r-self"], "the read floor still opens the primary account's runs")

	groups := rootsVisibleTo(t, e, ownSession(t, e, "dev", auth.RoleDeveloper), `query groupsAll(includeArchived: true)`)
	require.False(t, groups["acct-client"], "rank over the unowned floor does not open a client's group to a developer the account did not admit")
	require.False(t, groups["acct-third"])
	ownerGroups := rootsVisibleTo(t, e, ownSession(t, e, "primary-owner", auth.RoleOwner), `query groupsAll(includeArchived: true)`)
	require.True(t, ownerGroups["acct-client"] && ownerGroups["acct-other"], "the groups of the accounts the cluster owner is in")
	require.False(t, ownerGroups["acct-third"])
}

func TestTheAccountGrantDoesNotOpenAClientsRows(t *testing.T) {
	e := boundaryCast(t)
	seedSiteFor(t, e, "site-client", "client-owner", "client")

	require.False(t, rootsVisibleTo(t, e, ownSession(t, e, "dev", auth.RoleDeveloper), `query sitesAll()`)["site-client"],
		"the account grant no longer makes a developer a standing member of a client account")
	require.True(t, rootsVisibleTo(t, e, ownSession(t, e, "primary-owner", auth.RoleOwner), `query sitesAll()`)["site-client"],
		"the cluster owner, whom the account kept as a Developer, still reads it")
}

// TestRowsWithNoRecordedAccountReadAsBefore is Review Focus 3: the boundary
// takes nothing from a row that records no account. The expectations are
// main's answers, established by the same reads at 8816f9dcb.
func TestRowsWithNoRecordedAccountReadAsBefore(t *testing.T) {
	e := boundaryCast(t)
	seedSiteFor(t, e, "site-none", "member", "")
	seedRowIn(t, e, "v1:library:folder", "folder-none", "ownerUserId", userRef("member"), "", map[string]any{"name": "Untied"})
	seedRowIn(t, e, "v1:pipelines:run", "run-none", "ownerUserId", userRef("member"), "", map[string]any{"status": "queued", "queuedAt": "2026-11-01T10:00:00Z"})

	type reader struct {
		user string
		role auth.Role
		// Whether the reader reads each row on main.
		site, folder, run bool
	}
	for _, r := range []reader{
		{"dev", auth.RoleDeveloper, false, false, true},
		{"adm", auth.RoleAdmin, false, false, false},
		{"primary-owner", auth.RoleOwner, true, true, true},
	} {
		ctx := func() context.Context { return ownSession(t, e, r.user, r.role) }
		require.Equal(t, r.site, rootsVisibleTo(t, e, ctx(), `query sitesAll()`)["site-none"], "%s reading an untied site", r.user)
		require.Equal(t, r.folder, rootsVisibleTo(t, e, ctx(), rawRead("v1:library:folder"))["folder-none"], "%s reading an untied folder", r.user)
		runs, err := e.Execute(ctx(), `query pipelineRunsBrowseAll()`)
		if r.run {
			require.NoError(t, err)
			found := false
			for _, id := range runs.Bundle.GetRootIds() {
				found = found || BareShortId(id) == "run-none"
			}
			require.True(t, found, "%s reading an untied run", r.user)
		} else {
			require.Error(t, err, "%s is below the browse's developer floor", r.user)
		}
		require.Equal(t, r.site, gateAdmitsStored(t, e, ctx(), conceptPlatformSite, "site-none"), "the gate for %s on the site", r.user)
		require.Equal(t, r.folder, gateAdmitsStored(t, e, ctx(), "v1:library:folder", "folder-none"), "the gate for %s on the folder", r.user)
		require.Equal(t, r.run, gateAdmitsStored(t, e, ctx(), "v1:pipelines:run", "run-none"), "the gate for %s on the run", r.user)
	}
}

func TestPrimaryAccountRowsReadAsBefore(t *testing.T) {
	e := boundaryCast(t)
	seedSiteFor(t, e, "site-self", "member", "self")
	seedRowIn(t, e, "v1:library:folder", "folder-self", "ownerUserId", userRef("member"), "self", map[string]any{"name": "Primary"})
	seedRowIn(t, e, "v1:pipelines:run", "run-self", "ownerUserId", userRef("member"), "self", map[string]any{"status": "queued", "queuedAt": "2026-11-01T10:00:00Z"})

	type reader struct {
		user              string
		role              auth.Role
		site, folder, run bool
	}
	for _, r := range []reader{
		{"dev", auth.RoleDeveloper, true, false, true},
		{"adm", auth.RoleAdmin, true, false, true},
		{"primary-owner", auth.RoleOwner, true, true, true},
	} {
		ctx := func() context.Context { return ownSession(t, e, r.user, r.role) }
		require.Equal(t, r.site, rootsVisibleTo(t, e, ctx(), `query sitesAll()`)["site-self"], "%s reading the primary account's site", r.user)
		require.Equal(t, r.folder, rootsVisibleTo(t, e, ctx(), rawRead("v1:library:folder"))["folder-self"], "%s reading the primary account's folder", r.user)
		require.Equal(t, r.run, rootsVisibleTo(t, e, ctx(), rawRead("v1:pipelines:run"))["run-self"], "%s reading the primary account's run", r.user)
		require.Equal(t, r.site, gateAdmitsStored(t, e, ctx(), conceptPlatformSite, "site-self"), "the gate for %s on the site", r.user)
		require.Equal(t, r.folder, gateAdmitsStored(t, e, ctx(), "v1:library:folder", "folder-self"), "the gate for %s on the folder", r.user)
		require.Equal(t, r.run, gateAdmitsStored(t, e, ctx(), "v1:pipelines:run", "run-self"), "the gate for %s on the run", r.user)
	}
}

// TestAPageOfAKindWithAClientsRowsComesBackFull holds the SQL half to the row
// gate. Were the boundary only in the gate, the scan's first ten rows would be
// mostly the client's, the gate would drop them after the window was cut, and
// the short page would read as exhaustion: no cursor, and the rest of the
// primary account's runs unreachable.
func TestAPageOfAKindWithAClientsRowsComesBackFull(t *testing.T) {
	e := boundaryCast(t)
	base := time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC)
	self := map[string]bool{}
	for i := 0; i < 15; i++ {
		seedRowIn(t, e, "v1:pipelines:run", fmt.Sprintf("run-client-%02d", i), "ownerUserId", userRef("member"), "client",
			map[string]any{"status": "queued", "queuedAt": base.Add(time.Duration(2*i) * time.Minute).Format(time.RFC3339)})
	}
	for i := 0; i < 12; i++ {
		id := fmt.Sprintf("run-self-%02d", i)
		self[id] = true
		seedRowIn(t, e, "v1:pipelines:run", id, "ownerUserId", userRef("member"), "self",
			map[string]any{"status": "queued", "queuedAt": base.Add(time.Duration(2*i+1) * time.Minute).Format(time.RFC3339)})
	}

	page := func(cursor string) (*ExecuteResult, []string) {
		t.Helper()
		res, err := e.Execute(ContextWithCursor(ownSession(t, e, "dev", auth.RoleDeveloper), cursor), `query pipelineRunsBrowseAll()`)
		require.NoError(t, err)
		ids := []string{}
		for _, id := range res.Bundle.GetRootIds() {
			ids = append(ids, BareShortId(id))
		}
		return res, ids
	}
	first, firstIDs := page("")
	require.Len(t, firstIDs, 10, "a full first page: the client's runs were cut in SQL, before the window")
	require.NotEmpty(t, first.GetMeta().Cursor, "a full page continues")
	second, secondIDs := page(first.GetMeta().Cursor)
	require.Len(t, secondIDs, 2, "the rest of the primary account's runs")
	require.Empty(t, second.GetMeta().Cursor, "and then the read is exhausted")
	for _, id := range append(firstIDs, secondIDs...) {
		require.True(t, self[id], "%s is not the primary account's", id)
		delete(self, id)
	}
	require.Empty(t, self, "every primary account run once")
}

func TestAPersonsOwnRowStaysTheirsWhateverAccountItRecords(t *testing.T) {
	e := boundaryCast(t)
	seedRowIn(t, e, "v1:notes:note", "note-third", "ownerUserId", userRef("dev"), "third", map[string]any{"title": "Mine", "body": "In third"})
	seedRowIn(t, e, "v1:work:goal", "goal-third", "ownerUserId", userRef("dev"), "third",
		map[string]any{"accountIds": []string{"third"}, "status": "open", "title": "Mine"})
	seedSiteFor(t, e, "site-dev-third", "dev", "third")

	dev := func() context.Context { return ownSession(t, e, "dev", auth.RoleDeveloper) }
	require.True(t, rootsVisibleTo(t, e, dev(), `query notes()`)["note-third"], "a person's own note, whatever account it records")
	require.True(t, rootsVisibleTo(t, e, dev(), `query workGoalsForOwner()`)["goal-third"], "a person's own goal, whatever account it records")
	require.True(t, gateAdmitsStored(t, e, dev(), "v1:notes:note", "note-third"))
	require.True(t, gateAdmitsStored(t, e, dev(), "v1:work:goal", "goal-third"))

	own2 := func() context.Context { return ownSession(t, e, "own2", auth.RoleOwner) }
	require.False(t, rootsVisibleTo(t, e, own2(), rawRead("v1:notes:note"))["note-third"])
	require.False(t, rootsVisibleTo(t, e, own2(), rawRead("v1:work:goal"))["goal-third"],
		"the cluster-owner tier does not open somebody else's row of an account the reader is not in")
	require.False(t, gateAdmitsStored(t, e, own2(), "v1:notes:note", "note-third"))
	require.False(t, gateAdmitsStored(t, e, own2(), "v1:work:goal", "goal-third"))

	// A site is an organization kind and has no owner arm: it is the account's,
	// whoever it names.
	require.False(t, rootsVisibleTo(t, e, dev(), `query sitesAll()`)["site-dev-third"], "a site dev built in an account dev is not in is not dev's own row")
	require.False(t, gateAdmitsStored(t, e, dev(), conceptPlatformSite, "site-dev-third"))
}

func TestARecordAPersonMadeInAClientAccountIsNotTheirOwnRow(t *testing.T) {
	e := boundaryCast(t)
	seedRowIn(t, e, "v1:campaigns:delivery", "delivery-third", "ownerUserId", userRef("dev"), "third",
		map[string]any{"campaignId": "v1:campaigns:campaign:campaign-third", "status": "sent", "email": "someone@example.test"})
	seedRowIn(t, e, "v1:pipelines:run", "run-third", "ownerUserId", userRef("dev"), "third",
		map[string]any{"status": "queued", "queuedAt": "2026-11-01T10:00:00Z"})
	seedRowIn(t, e, "v1:notes:note", "note-third", "ownerUserId", userRef("dev"), "third", map[string]any{"title": "Mine", "body": "In third"})
	// Under a site dev built in "third": a call's room, which the server
	// writes under the site owner's borrowed authority and which is therefore
	// the site's record (serverRecordOfAnOrganizationRow), and a preview grant
	// dev minted for themselves, which stays dev's own row.
	seedSiteFor(t, e, "site-dev-third", "dev", "third")
	site := conceptPlatformSite + ":site-dev-third"
	seedRowIn(t, e, "v1:calls:room", "room-third", "ownerUserId", userRef("dev"), "third",
		map[string]any{"siteId": site, "status": "open", "mediaRoom": "room-third"})
	seedRowIn(t, e, "v1:platform:sitePreviewGrant", "grant-third", "ownerUserId", userRef("dev"), "third", map[string]any{
		"siteId": site, "tokenHash": strings.Repeat("a", 64), "candidateRef": "blob://sites/site-dev-third/v2/",
		"issuedAt": "2026-11-01T10:00:00Z", "expiresAt": "2026-11-01T10:30:00Z",
	})

	type answer struct{ note, delivery, run, room, grant bool }
	reads := func(ctx func() context.Context, withBrowse bool) answer {
		t.Helper()
		// No client reads a call's rows (clientUnreadableConcepts): the calls
		// store reads them at internal origin, under the actor it was handed,
		// and that is where the boundary decides them.
		store := func() context.Context { return auth.ContextWithInternalOrigin(ctx()) }
		got := answer{
			note:     rootsVisibleTo(t, e, ctx(), `query notes()`)["note-third"],
			delivery: rootsVisibleTo(t, e, ctx(), `query deliveriesForCampaign(campaignId: "campaign-third")`)["delivery-third"],
			run:      rootsVisibleTo(t, e, ctx(), `query pipelineRunsForOwner()`)["run-third"],
			room:     rootsVisibleTo(t, e, store(), rawRead("v1:calls:room"))["room-third"],
			grant:    rootsVisibleTo(t, e, ctx(), `query sitePreviewGrantById(grantId: "grant-third")`)["grant-third"],
		}
		// Every other path gives the same answer.
		require.Equal(t, got.note, rootsVisibleTo(t, e, ctx(), rawRead("v1:notes:note"))["note-third"], "a raw read of the note")
		require.Equal(t, got.delivery, rootsVisibleTo(t, e, ctx(), rawRead("v1:campaigns:delivery"))["delivery-third"], "a raw read of the delivery")
		require.Equal(t, got.run, rootsVisibleTo(t, e, ctx(), rawRead("v1:pipelines:run"))["run-third"], "a raw read of the run")
		require.Equal(t, got.grant, rootsVisibleTo(t, e, ctx(), rawRead("v1:platform:sitePreviewGrant"))["grant-third"], "a raw read of the grant")
		if withBrowse {
			require.Equal(t, got.run, rootsVisibleTo(t, e, ctx(), `query pipelineRunsBrowseAll()`)["run-third"], "the developer browse")
		}
		require.Equal(t, got.note, gateAdmitsStored(t, e, ctx(), "v1:notes:note", "note-third"), "the gate on the note")
		require.Equal(t, got.delivery, gateAdmitsStored(t, e, ctx(), "v1:campaigns:delivery", "delivery-third"), "the gate on the delivery")
		require.Equal(t, got.run, gateAdmitsStored(t, e, ctx(), "v1:pipelines:run", "run-third"), "the gate on the run")
		require.Equal(t, got.room, gateAdmitsStored(t, e, store(), "v1:calls:room", "room-third"), "the gate on the room")
		require.Equal(t, got.grant, gateAdmitsStored(t, e, ctx(), "v1:platform:sitePreviewGrant", "grant-third"), "the gate on the grant")
		return got
	}

	own := func() context.Context { return ownSession(t, e, "dev", auth.RoleDeveloper) }
	require.Equal(t, answer{note: true, grant: true}, reads(own, true),
		"dev's own note and own preview grant; no record of an account dev is not in, the call's room among them")

	// How the server reads in a row owner's name (Task B9): the same answers.
	borrowed := func() context.Context { return borrowedRequest(e, "dev") }
	require.Equal(t, answer{note: true, grant: true}, reads(borrowed, false), "the server reading in dev's name")

	// Marked as the server's own work for the account, every record is read.
	marked := func() context.Context { return auth.ContextWithUnattendedAccount(borrowedRequest(e, "dev"), "third") }
	require.Equal(t, answer{note: true, delivery: true, run: true, room: true, grant: true}, reads(marked, false), "the server's own work for the account's rows")

	placeStaff(t, e, "third", "dev", auth.AccountViewer)
	require.Equal(t, answer{note: true, delivery: true, run: true, room: true, grant: true}, reads(own, true), "once the account admits dev")
}

func TestAnUndeclaredKindIsCutForAJudgedReaderOnly(t *testing.T) {
	e := boundaryCast(t)
	const agent = "v1:agents:agent"
	require.Nil(t, rowAuthzDeclFor(agent), "the agent kind declares no tier")
	require.True(t, accountContentConcept(agent), "and is a boundary kind all the same")
	seedRowIn(t, e, agent, "agent-third", "ownerUserId", "agent-builder", "third", map[string]any{"name": "Third", "kind": "specialist", "active": true})
	seedRowIn(t, e, agent, "agent-self", "ownerUserId", "agent-builder", "self", map[string]any{"name": "Primary", "kind": "specialist", "active": true})

	const call = `query allAgents()`
	hits := func() float64 { return metrics.ResultCacheQueryReadValue("allAgents", true) }

	before := hits()
	member := rootsVisibleTo(t, e, ownSession(t, e, "member", clientOwnerRole), call)
	require.True(t, member["agent-third"] && member["agent-self"], "a client's own member reads every agent, as on main")
	require.Equal(t, before, hits(), "the first read fills the entry")
	// Ristretto admits new entries asynchronously. Exercise a warm cache for
	// both readers regardless of when its worker runs on the CI host.
	e.cache.cache.Wait()

	stranger := rootsVisibleTo(t, e, ownSession(t, e, "stranger", clientOwnerRole), call)
	require.True(t, stranger["agent-third"] && stranger["agent-self"], "so does a stranger")
	require.Equal(t, before+1, hits(), "the member's and the stranger's reads share one cache entry: nobody the boundary does not judge gains a term")

	dev := rootsVisibleTo(t, e, ownSession(t, e, "dev", auth.RoleDeveloper), call)
	require.False(t, dev["agent-third"], "a judged reader does not read an agent of an account they are not in")
	require.True(t, dev["agent-self"], "and reads the primary account's")
	require.Equal(t, before+1, hits(), "the judged reader's read was not answered from the shared entry")
}

// TestAPageOfAnUndeclaredKindWithAClientsRowsComesBackFull is
// TestAPageOfAKindWithAClientsRowsComesBackFull for a kind that declares no
// tier (review item M1 of Task B2). Such a kind gets no tier predicate to
// carry the boundary, so the boundary node is ANDed onto the plan's root by
// itself (enforceRowAuthzOnPlan). Were it left to the row gate, the newest
// ten agents would be half the client's, the gate would drop them after the
// window was cut, and the short page would read as exhaustion.
func TestAPageOfAnUndeclaredKindWithAClientsRowsComesBackFull(t *testing.T) {
	e := boundaryCast(t)
	const agent = "v1:agents:agent"
	require.Nil(t, rowAuthzDeclFor(agent), "the agent kind declares no tier")
	self := map[string]bool{}
	// Written alternately, so the newest-first order interleaves the two
	// accounts all the way down.
	for i := 0; i < 15; i++ {
		seedRowIn(t, e, agent, fmt.Sprintf("agent-client-%02d", i), "ownerUserId", "agent-builder", "client",
			map[string]any{"name": fmt.Sprintf("Client %02d", i), "kind": "specialist", "active": true})
		if i < 12 {
			id := fmt.Sprintf("agent-self-%02d", i)
			self[id] = true
			seedRowIn(t, e, agent, id, "ownerUserId", "agent-builder", "self",
				map[string]any{"name": fmt.Sprintf("Primary %02d", i), "kind": "specialist", "active": true})
		}
	}

	page := func(cursor string) (*ExecuteResult, []string) {
		t.Helper()
		res, err := e.Execute(ContextWithCursor(ownSession(t, e, "dev", auth.RoleDeveloper), cursor), `query allAgents()`)
		require.NoError(t, err)
		ids := []string{}
		for _, id := range res.Bundle.GetRootIds() {
			ids = append(ids, BareShortId(id))
		}
		return res, ids
	}
	first, firstIDs := page("")
	require.Len(t, firstIDs, 10, "a full first page: the client's agents were cut in SQL, before the window")
	require.NotEmpty(t, first.GetMeta().Cursor, "a full page continues")
	second, secondIDs := page(first.GetMeta().Cursor)
	require.Len(t, secondIDs, 2, "the rest of the primary account's agents")
	require.Empty(t, second.GetMeta().Cursor, "and then the read is exhausted")
	for _, id := range append(firstIDs, secondIDs...) {
		require.True(t, self[id], "%s is not the primary account's", id)
		delete(self, id)
	}
	require.Empty(t, self, "every primary account agent once")
}

func TestBeingAddedOpensTheClientsRowsOnAnotherReplica(t *testing.T) {
	a, b, _, _, _ := livenessEngines(t)
	t.Cleanup(a.cache.close)
	t.Cleanup(b.cache.close)
	seedHierarchy(t, a)
	seedBoundaryCast(t, a)
	seedSiteFor(t, a, "site-client", "client-owner", "client")

	readOnB := func() bool {
		t.Helper()
		return rootsVisibleTo(t, b, ownSession(t, b, "dev", auth.RoleDeveloper), `query sitesAll()`)["site-client"]
	}
	require.False(t, readOnB(), "dev reads no site of an account dev is not in")

	_, err := accessChange(t, a, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"dev"}, "role": "developer"})
	require.NoError(t, err)
	require.True(t, readOnB(), "the next read on the other replica, with no wait and no restart, opens the account's site")

	_, err = accessChange(t, a, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"dev"}, "remove": true})
	require.NoError(t, err)
	require.False(t, readOnB(), "and the next read after the removal closes it again: no cached answer outlives it")
}

// TestAClientsDenyOnItsOwnGroupBindsAPlacedPrimaryPersonsReads is review item
// I1 of Task B2: the four places where a person the boundary judges stops
// being answered as an organization operator. The boundary predicate cuts a
// client account a person is not in, so those four are seen only when the
// person IS in the account and the account's own decision refuses them. A
// client's deny on its own group binds a primary person it placed, in
// decisions about that account (TestAClientGroupsDenyBindsThePrimaryOwnerInThatAccountAndNowhereElse);
// here it must bind their reads too:
//
//	(a) a page of sitesAll leaves the account's sites out in SQL, so every
//	    page but the last comes back full (accountScopeComparisonBase's member
//	    path, which asks organizationReadAllows per account);
//	(b) the row gate refuses the account's site (rowAuthzAdmitsMode's
//	    organization arm, the same organizationReadAllows);
//	(c) a page read before the deny is not answered from the cache after it,
//	    because the key carries the person's decision per account
//	    (organizationAuthorizationFingerprint).
//
// Over two engines: the deny is written on A and every read is made on B,
// whose cache nothing written on A invalidates. The capability catalog is the
// compiled one, under which the cluster owner reads data and Deployables by
// role (clientGroupWorld's fake catalog grants no data read, so nobody reads
// a site there).
func TestAClientsDenyOnItsOwnGroupBindsAPlacedPrimaryPersonsReads(t *testing.T) {
	a, b, _, _, _ := livenessEngines(t)
	t.Cleanup(a.cache.close)
	t.Cleanup(b.cache.close)
	seedHierarchy(t, a)
	previousGrants, previousMembers := auth.InstalledGrantSource(), auth.InstalledMembershipSource()
	b.InstallGrantResolution()
	t.Cleanup(func() { auth.SetGrantSource(previousGrants); auth.SetMembershipSource(previousMembers) })
	seedAccountOwnedBy(t, a, "primary-owner", auth.RoleOwner, "self", "Primary")
	// Hostnames alternate between the two accounts in sitesAll's order.
	self := map[string]bool{}
	for i := 0; i < 15; i++ {
		seedSiteFor(t, a, fmt.Sprintf("h%02d-client", 2*i), "client-owner", "client")
		if i < 12 {
			id := fmt.Sprintf("h%02d-self", 2*i+1)
			self[id] = true
			seedSiteFor(t, a, id, "primary-owner", "self")
		}
	}
	// A page of ten, so that the read is paginated over the rows above.
	b.config.MaxWindow = 10
	admit(t, a, "primary-owner")
	reader := func() context.Context { return ownSession(t, b, "primary-owner", auth.RoleOwner) }
	page := func(cursor string) (ids []string, next string) {
		t.Helper()
		res, err := b.Execute(ContextWithCursor(reader(), cursor), `query sitesAll()`)
		require.NoError(t, err)
		for _, id := range res.Bundle.GetRootIds() {
			ids = append(ids, BareShortId(id))
		}
		return ids, res.GetMeta().Cursor
	}
	hasClientSite := func(ids []string) bool {
		for _, id := range ids {
			if strings.HasSuffix(id, "-client") {
				return true
			}
		}
		return false
	}
	hits := func() float64 { return metrics.ResultCacheQueryReadValue("sitesAll", true) }

	// Before the deny the placed person reads the account's sites, and the
	// first page is cached on B.
	first, _ := page("")
	require.True(t, hasClientSite(first), "precondition: the account the person is placed in shows them its sites")
	require.True(t, gateAdmitsStored(t, b, reader(), conceptPlatformSite, "h00-client"), "precondition: the gate admits the account's site")
	before := hits()
	page("")
	require.Equal(t, before+1, hits(), "precondition: the first page is answered from B's cache")

	// The client denies Deployables to its own group, on A.
	writeGrant(t, a, auth.SubjectKindGroup, "acct-client", auth.VerbRead, clientGroupApp, auth.GrantDeny)
	require.False(t, decideAbout(t, b, "primary-owner", auth.RoleOwner, "client", auth.VerbRead, clientGroupApp).Held,
		"precondition: on B the account's deny keeps the placed person out of its Deployables")

	// (c) The page cached before the deny is not the answer after it.
	before = hits()
	page("")
	require.Equal(t, before, hits(), "(c) the first page read before the deny was answered from the cache after it")

	// (b) The gate refuses the account's site.
	require.False(t, gateAdmitsStored(t, b, reader(), conceptPlatformSite, "h00-client"), "(b) the row gate admits a site of an account whose own decision refuses the person")

	// (a) Every page leaves the account's sites out and every page but the
	// last is full.
	cursor, pages := "", 0
	for {
		ids, next := page(cursor)
		pages++
		require.False(t, hasClientSite(ids), "(a) page %d carries a site of the account that denied the person: %v", pages, ids)
		for _, id := range ids {
			delete(self, id)
		}
		if next == "" {
			break
		}
		require.Len(t, ids, 10, "(a) page %d is short but continues: the account's sites were cut after the window", pages)
		cursor = next
	}
	require.Empty(t, self, "(a) a primary account site was never listed")
}

func TestAnExpansionNamesNoRowOfAClientThePersonIsNotIn(t *testing.T) {
	e := boundaryCast(t)
	const pkg = "v1:platform:package"
	seedRowIn(t, e, pkg, "package-client", "ownerUserId", userRef("client-owner"), "client", map[string]any{"name": "Client package", "status": "active"})
	seedRowIn(t, e, conceptPlatformSite, "site-self", "ownerUserId", userRef("dev"), "self", map[string]any{
		"title": "Primary site", "hostname": "site-self.example.test", "status": "live", "kind": "spa",
		"bundleRef": "blob://sites/site-self/v1/", "packageId": pkg + ":package-client",
	})

	read := func(user string, role auth.Role) (nodes, edges, roots map[string]bool) {
		t.Helper()
		res, err := e.Execute(ownSession(t, e, user, role), `query sitesAll()`)
		require.NoError(t, err)
		nodes, edges, roots = map[string]bool{}, map[string]bool{}, map[string]bool{}
		for _, n := range res.Bundle.GetNodes() {
			nodes[BareShortId(n.GetId())] = true
		}
		for _, edge := range res.Bundle.GetEdges() {
			edges[BareShortId(edge.GetFromId())] = true
			edges[BareShortId(edge.GetToId())] = true
		}
		for _, id := range res.Bundle.GetRootIds() {
			roots[BareShortId(id)] = true
		}
		return nodes, edges, roots
	}

	// Control: a person in the account is shown the package the site expands to.
	ownerNodes, ownerEdges, _ := read("primary-owner", auth.RoleOwner)
	require.True(t, ownerNodes["site-self"] && ownerNodes["package-client"] && ownerEdges["package-client"],
		"the expansion reaches the package for a person in its account, so the cut below is the boundary's")

	nodes, edges, roots := read("dev", auth.RoleDeveloper)
	require.True(t, nodes["site-self"], "dev reads their own site of the primary account")
	require.False(t, nodes["package-client"], "the bundle holds no node of an account dev is not in")
	require.False(t, edges["package-client"], "nor an edge naming it")
	require.False(t, roots["package-client"], "nor a root id naming it")
}

func TestAuthoredAutomationsOfAClientAreStillRearmed(t *testing.T) {
	e := boundaryCast(t)
	seedRowIn(t, e, "v1:authoring:bundle", "bundle-client", "ownerUserId", userRef("client-owner"), "client", map[string]any{"status": "active", "name": "Client automations"})

	rows, err := (&engineRearmStore{engine: e}).LoadSystemActiveBundles(context.Background())
	require.NoError(t, err)
	found := false
	for _, row := range rows {
		found = found || BareShortId(row.Id) == "bundle-client"
	}
	require.True(t, found, "the boot re-arm enumerates a client's active bundle: the re-arm envelope is the cluster acting, not a person the boundary judges")
}

// Nobody is in an archived client account (clientAccountRoles counts active
// accounts only), so a place it gave stops opening its rows when it is
// archived. Stated here so the documents can say it.
func TestAnArchivedClientAccountsRowsAreReadByNobodyFromThePrimarySide(t *testing.T) {
	e := boundaryCast(t)
	placeStaff(t, e, "third", "primary-owner", auth.AccountViewer)
	// A site, which the account's people read through the tier's account arm:
	// a private row of client-owner's is no row of a Viewer's, the cluster
	// owner included (client_boundary_cluster_owner.go).
	seedSiteFor(t, e, "site-third", "client-owner", "third")
	owner := func() context.Context { return ownSession(t, e, "primary-owner", auth.RoleOwner) }
	require.True(t, rootsVisibleTo(t, e, owner(), rawRead(conceptPlatformSite))["site-third"],
		"while the account is active, the cluster owner it admitted reads its site")

	// The account's row, stored again as archived.
	time.Sleep(2 * time.Millisecond)
	seedAuthorityFixture(t, e, conceptAccount, "third", map[string]any{"ownerUserId": "client-owner", "name": "Third", "status": "archived", "domainStatus": "unverified"})

	for _, person := range []struct {
		user string
		role auth.Role
	}{{"dev", auth.RoleDeveloper}, {"primary-owner", auth.RoleOwner}, {"own2", auth.RoleOwner}} {
		ctx := func() context.Context { return ownSession(t, e, person.user, person.role) }
		require.False(t, rootsVisibleTo(t, e, ctx(), rawRead(conceptPlatformSite))["site-third"], "%s reads a row of an archived client account", person.user)
		require.False(t, gateAdmitsStored(t, e, ctx(), conceptPlatformSite, "site-third"), "the gate for %s", person.user)
	}
	require.True(t, rootsVisibleTo(t, e, auth.ContextWithSystemActor(context.Background(), "boundary-reads"), rawRead(conceptPlatformSite))["site-third"],
		"the cluster acting for itself still reads it")
}

// THE NEW READ PATHS (main, 2026-11-29). A read that pins one row id is scanned
// through memql_latest_node, and one that requires a payload field a lookup
// serves enumerates its ids from the lookup. Both apply the whole compiled
// filter to what they find, so the boundary node holds there as on the
// enumeration it replaced.

func TestAOneRowReadByIdOfAClientsRowIsRefusedOutsideTheAccount(t *testing.T) {
	e := boundaryCast(t)
	seedSiteFor(t, e, "site-client", "client-owner", "client")
	logStatements(e.database())
	const id = conceptPlatformSite + ":site-client"
	query := `query siteById(siteId: "site-client")`

	refused, statements := readNaming(t, e, ownSession(t, e, "dev", auth.RoleDeveloper), id, query)
	requireFunctionScan(t, statements, id, "")
	require.Empty(t, refused.Bundle.GetRootIds(), "a judged person outside the account reads nothing through the one-row path")
	require.Len(t, statements, 1, "the refusal is the scan's own WHERE clause: no candidate came back to be rechecked")

	admitted, statements := readNaming(t, e, ownSession(t, e, "primary-owner", auth.RoleOwner), id, query)
	requireFunctionScan(t, statements, id, "")
	require.Equal(t, []string{id}, admitted.Bundle.GetRootIds(), "a person in the account reads it through the same path")
}

// The shared engine rather than hierarchyFixture: the lookup table and the
// triggers that fill it are created by the migrations in the public schema, and
// the isolated copy of "MemoryNodes" a hierarchy fixture reads carries neither,
// so the table path could not be read there. The cast is built with suffixed
// names instead.
func TestALookupReadOfAClientsRowsIsRefusedOutsideTheAccount(t *testing.T) {
	eng, db, _ := sharedReadMergeEngine(t)
	previousGrants, previousMembers := auth.InstalledGrantSource(), auth.InstalledMembershipSource()
	eng.InstallGrantResolution()
	t.Cleanup(func() { auth.SetGrantSource(previousGrants); auth.SetMembershipSource(previousMembers) })
	t.Cleanup(func() { eng.SetLookupTableState(nil) })
	hook := &latestPlanCapture{}
	db.AddQueryHook(hook)

	sfx := uniqueSuffix("boundary-lookup")
	account, owner, outside, inside := "lookup-client-"+sfx, "lookup-owner-"+sfx, "lookup-outside-"+sfx, "lookup-inside-"+sfx
	seedPrincipal(t, eng, outside, auth.RoleDeveloper)
	seedPrincipal(t, eng, inside, auth.RoleDeveloper)
	seedAccountOwnedBy(t, eng, owner, clientOwnerRole, account, "Lookup client")
	seedGroup(t, eng, "acct-"+account, "Lookup client", "account", account)
	placeStaff(t, eng, account, inside, auth.AccountViewer)

	digest := lookupDigest("subscriber@" + sfx)
	seed := func(id, account string) {
		t.Helper()
		payload := map[string]any{"ownerUserId": owner, "emailDigest": digest, "kind": "grant", "source": "signup", "occurredAt": "2026-03-01T00:00:00Z", "accountId": account}
		encoded, err := json.Marshal(payload)
		require.NoError(t, err)
		_, err = eng.Execute(groupSeedCtx(), fmt.Sprintf(`insert(%s, id=%s, payload=%s)`,
			langparser.QuoteString("v1:campaigns:consentEvent"), langparser.QuoteString(id), string(encoded)))
		require.NoError(t, err)
	}
	inClient, inSelf := "ce-client-"+sfx, "ce-self-"+sfx
	seed(inClient, account)
	seed(inSelf, "self")

	query := fmt.Sprintf(`query consentEventsBySubscriber(emailDigest: %s)`, langparser.QuoteString(digest))
	roots := func(result *ExecuteResult) []string {
		out := []string{}
		for _, id := range result.Bundle.GetRootIds() {
			out = append(out, BareShortId(id))
		}
		return out
	}
	for _, place := range []struct {
		name  string
		state *memorynodes.LookupTableState
		sql   string
	}{
		{"the lookup index, before the switch", nil, digestLookupSQL},
		{"the lookup table, after it", allLookupKeysReady(), "memory_lookup"},
	} {
		read := func(ctx context.Context) []string {
			t.Helper()
			eng.SetLookupTableState(place.state)
			result, scans := capturedScans(t, eng, hook, ctx, query)
			require.NotEmpty(t, scans)
			require.Contains(t, scans[0], place.sql, "%s: the read must enumerate its ids through the lookup", place.name)
			collapsed, _ := collapsedScans(t, eng, hook, ctx, query)
			require.ElementsMatch(t, roots(collapsed), roots(result), "%s: the lookup returns exactly what the concept-wide collapse returns", place.name)
			return roots(result)
		}
		require.ElementsMatch(t, []string{inSelf}, read(ownSession(t, eng, outside, auth.RoleDeveloper)),
			"%s: a judged person outside the account reads the primary account's row and not the client's", place.name)
		require.ElementsMatch(t, []string{inSelf, inClient}, read(ownSession(t, eng, inside, auth.RoleDeveloper)),
			"%s: a judged person the account admitted reads both", place.name)
	}
}

// TestAnInvitationRecordedUnderAnAccountIsReadThroughBothHalves is Task C3's
// finding (final fix wave FW-A, item 4). An invitation's accountId
// relationship names `account`, which in the identity concepts' file binds
// v1:identity:account, so the engine stores the account an invitation is for
// as v1:identity:account:<id>. The boundary's SQL half matched only the bare
// id and v1:accounts:account:<id>, while the row gate compared bare ids: every
// invitation recorded under an account, the primary account's included, was cut
// in SQL from a judged reader and admitted by the gate. Primary staff's own
// lists of pending invitations lost them.
func TestAnInvitationRecordedUnderAnAccountIsReadThroughBothHalves(t *testing.T) {
	e := boundaryCast(t)
	const invitation = "v1:identity:invitation"
	issue := func(ctx context.Context, id, account string) {
		t.Helper()
		call, err := langparser.RenderCall("createUserInvitation", map[string]any{
			"invitationId": id, "email": id + "@example.test", "tokenHash": "hash-" + id, "expiresAt": "2030-01-01T00:00:00Z",
			"inviterId": "primary-owner", "inviterName": "primary-owner@example.test", "role": "viewer",
			"groupIds": []string{"acct-" + account}, "accountId": account,
		})
		require.NoError(t, err)
		_, err = e.Execute(ctx, "mutation "+call)
		require.NoError(t, err, "issuing %s", id)
	}
	// As the identity node issues them: the inviter's own session, stamped
	// internal origin for the one write (createUserInvitation is @serverOnly).
	// "third" has not placed the primary owner, so its invitation is filed by
	// the deployment, as adminops files an owner invitation (Task C3).
	owner := func() context.Context { return ownSession(t, e, "primary-owner", auth.RoleOwner) }
	issue(auth.ContextWithInternalOrigin(owner()), "inv-self", "self")
	issue(auth.ContextWithInternalOrigin(owner()), "inv-client", "client")
	issue(auth.ContextWithInternalOrigin(auth.ContextWithSystemActor(context.Background(), "account-owner-invitation")), "inv-third", "third")
	require.Equal(t, "v1:identity:account:client", storedVersionOf(t, e, invitation, "inv-client")["accountId"],
		"precondition: the engine stores the identity domain's spelling")

	stored := []string{"inv-self", "inv-client", "inv-third"}
	want := map[string]bool{"inv-self": true, "inv-client": true}
	for _, reader := range []struct {
		name string
		ctx  func() context.Context
	}{
		{"the primary owner in their own session", owner},
		{"the primary owner borrowed", func() context.Context { return borrowedRequest(e, "primary-owner") }},
	} {
		ctx := reader.ctx
		require.Equal(t, want, boundaryRowsSelectedBySQL(t, e, ctx(), invitation, stored), "%s: the SQL half", reader.name)
		require.Equal(t, want, boundaryRowsAdmittedByTheGate(t, e, ctx(), invitation, stored), "%s: the row gate", reader.name)
	}

	// The reads primary staff make: the pending list and the one by id are
	// bound reads, cut in SQL; the raw read has only the row gate.
	pending := rootsVisibleTo(t, e, owner(), `query pendingUserInvitations()`)
	require.Equal(t, want, pending, "the pending list holds the invitations of the accounts the primary owner is in, and no other")
	for _, id := range stored {
		byID := rootsVisibleTo(t, e, owner(), fmt.Sprintf(`query invitationById(invitationId: %s)`, langparser.QuoteString(invitation+":"+id)))
		require.Equal(t, want[id], byID[id], "invitationById %s", id)
	}
	raw := rootsVisibleTo(t, e, owner(), rawRead(invitation))
	for _, id := range stored {
		require.Equal(t, want[id], raw[id], "the raw read of %s", id)
	}

	// A judged person in no client account reads the primary account's only.
	devPending := rootsVisibleTo(t, e, ownSession(t, e, "dev", auth.RoleDeveloper), `query pendingUserInvitations()`)
	require.Equal(t, map[string]bool{"inv-self": true}, devPending, "a primary developer in no client account")

	// Nobody the boundary does not judge is cut: the kind declares no tier, and
	// a client's own member reads every invitation, as before.
	member := rootsVisibleTo(t, e, ownSession(t, e, "member", clientOwnerRole), rawRead(invitation))
	require.True(t, member["inv-self"] && member["inv-client"] && member["inv-third"], "a client's own member")
}
