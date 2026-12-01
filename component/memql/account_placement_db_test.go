package memql

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

// The cluster's owner placing the people who are in no account
// (account_placement.go; client approval design, step 4, D13).
//
// The cast is the day-one fixture's (accountRequiredFixture: the hierarchy on
// two engines over one schema, the primary account naming primary-owner), plus
// the notice outbox, the primary account's own group and "w", a writer in no
// account. stranger, a viewer with no membership, is in no account too. Of the
// accounts, client is owned by client-owner, a client's person, and holds
// primary-owner as a Developer; other is primary-owner's own. Each test
// installs the role catalog after its seeds, as the day-one tests do. The
// first test needs no database: it holds the wall in front of the builtins,
// which the integration's tests reach only through a catalog of their own.

// The two builtins declare the placement part, and the seeds give it to the
// owner role alone: every other predefined role is refused before a handler
// runs. Read from the embedded tree and the seeds' own catalog, the shape of
// export_capability_gate_test.go.
func TestThePlacementBuiltinsRequireThePlacementPart(t *testing.T) {
	installSeededCatalog(t)
	e := treeBuiltinEngine(t)
	require.NoError(t, e.initBuiltinExecutorHandlers())
	reached := map[string]int{}
	builtins := map[string]string{
		"accountlessPeople": "integration.accounts.accountlessPeople",
		"accountlessPlace":  "integration.accounts.accountlessPlace",
	}
	for _, executor := range builtins {
		executor := executor
		e.builtinExecutorHandlers[executor] = func(context.Context, map[string]any, int) ([]memorynodes.MemoryNode, error) {
			reached[executor]++
			return []memorynodes.MemoryNode{{ID: "accounts:answer", Concept: "integration:accounts:result"}}, nil
		}
	}
	for name, executor := range builtins {
		fn, err := e.functions.Get(name)
		require.NoError(t, err, name)
		require.NotNil(t, fn, name)
		require.Equal(t, executor, fn.Executor, name)
		require.Equal(t, CapabilityRequirement{Verb: auth.VerbExecute, Resource: "app:accounts/placement"}, fn.RequiresCapability, name)
		call := &BuiltinFunctionExpression{Name: name, Executor: executor, Args: map[string]any{"userId": "w", "accountId": "acme", "role": "member"}}
		for _, role := range []string{"developer", "admin", "user", "viewer"} {
			_, err := e.evaluateBuiltinFunctionExpression(asCaller(role), call, 0)
			require.Error(t, err, "%s answered a %s", name, role)
			require.True(t, strings.HasPrefix(err.Error(), CodeCapabilityNotHeld+": "), "%s refused a %s with %q", name, role, err)
			require.Contains(t, err.Error(), "app:accounts/placement")
		}
		require.Zero(t, reached[executor], "%s reached its handler for a refused caller", name)
		_, err = e.evaluateBuiltinFunctionExpression(asCaller("owner"), call, 0)
		require.NoError(t, err, "%s refused the owner, whom the seeds grant it", name)
		require.Equal(t, 1, reached[executor], name)
	}
}

func placementFixture(t *testing.T) (*MemQLEngine, *MemQLEngine) {
	t.Helper()
	e, other := accountRequiredFixture(t)
	withNoticeTables(t, e)
	seedGroup(t, e, "acct-self", "Primary", "account", "self")
	seedPrincipal(t, e, "w", auth.RoleWriter)
	return e, other
}

// primaryOwnerSession is the primary owner's own signed-in session on e.
func primaryOwnerSession(t *testing.T, e *MemQLEngine) context.Context {
	t.Helper()
	return ownSession(t, e, "primary-owner", auth.RoleOwner)
}

// placementWrites is evidence that nothing was written: every row version and
// every notice.
func placementWrites(t *testing.T, e *MemQLEngine) string {
	t.Helper()
	return fmt.Sprintf("%d versions, %d notices", allRowVersions(t, e), len(storedNotices(t, e)))
}

func accountRevisionOf(t *testing.T, e *MemQLEngine, account string) string {
	t.Helper()
	row, found, err := authorityRow(context.Background(), e.database(), conceptAccount, account)
	require.NoError(t, err)
	require.True(t, found, "account %s", account)
	return stringFromAny(accountRowPayload(row)["accessRevision"])
}

func storedUserPayload(t *testing.T, e *MemQLEngine, user string) map[string]any {
	t.Helper()
	row, found, err := authorityRow(context.Background(), e.database(), conceptIdentityUser, user)
	require.NoError(t, err)
	require.True(t, found, "user %s", user)
	return accountRowPayload(row)
}

// placementAudits is every account_person_placed audit row, oldest first.
func placementAudits(t *testing.T, e *MemQLEngine) []map[string]any {
	t.Helper()
	var rows []memorynodes.MemoryNode
	require.NoError(t, e.database().NewSelect().Model(&rows).
		Where("concept = ?", "v1:identity:auditEvent").Where("payload->>'action' = ?", "account_person_placed").
		OrderExpr(`"createdAt" ASC`).Scan(context.Background()))
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		out = append(out, accountRowPayload(row))
	}
	return out
}

func noticeFactsOf(t *testing.T, n noticeRecord) AccountNoticeFacts {
	t.Helper()
	var facts AccountNoticeFacts
	require.NoError(t, json.Unmarshal(n.Facts, &facts))
	return facts
}

// The primary account: the person's cluster role becomes the one the account
// role means there, an acct-self membership holds the role, the act is audited
// and the account's revision moves. Nobody is told: the primary account is the
// primary owner's own.
func TestTheOwnerPlacesAPersonInThePrimaryAccount(t *testing.T) {
	e, _ := placementFixture(t)
	seedPrincipal(t, e, "w2", auth.RoleWriter)
	installAccountRequiredCatalog(t, nil)
	owner := primaryOwnerSession(t, e)
	revision := accountRevisionOf(t, e, "self")

	require.NoError(t, e.PlaceAccountlessPerson(owner, "w", "self", auth.AccountMember))
	require.Equal(t, "user", storedUserPayload(t, e, "w")["role"], "a Member of the primary account holds the cluster role user")
	m := membershipRow(t, e, "acct-self", "w")
	require.NotNil(t, m, "no acct-self membership was written")
	require.Equal(t, "active", m["status"])
	require.Equal(t, "member", m["organizationRole"])
	require.Equal(t, "added", m["origin"])
	require.Equal(t, "primary-owner", m["addedBy"], "the primary owner wrote the place")
	require.Equal(t, auth.AccountMember, inAccountOf(t, e, "self", "w"))
	require.NotContains(t, accountlessIDs(accountlessPeople(t, e)), "w", "a placed person leaves the list")
	require.NotEqual(t, revision, accountRevisionOf(t, e, "self"), "the primary account's people changed, so its revision moves")

	audits := placementAudits(t, e)
	require.Len(t, audits, 1)
	a := audits[0]
	for key, want := range map[string]any{
		"category": "admin", "action": "account_person_placed", "outcome": "success",
		"actorUserId": "v1:identity:user:primary-owner", "actorEmail": "primary-owner@example.test", "actorRole": "owner",
		"targetType": "account", "targetId": "self", "targetEmail": "w@example.test",
		"detail": map[string]any{"userId": "w", "role": "member"},
	} {
		require.Equal(t, want, a[key], "audit %s", key)
	}
	occurred, err := time.Parse(time.RFC3339Nano, stringFromAny(a["occurredAt"]))
	require.NoError(t, err)
	require.WithinDuration(t, time.Now(), occurred, time.Minute)
	require.Empty(t, storedNotices(t, e), "a place in the primary account tells nobody")

	// A Developer of the primary account is primary staff by their role.
	require.NoError(t, e.PlaceAccountlessPerson(owner, "w2", "v1:accounts:account:self", auth.AccountDeveloper))
	require.Equal(t, "developer", storedUserPayload(t, e, "w2")["role"])
	require.Equal(t, "developer", membershipRow(t, e, "acct-self", "w2")["organizationRole"])
	require.Equal(t, auth.AccountDeveloper, inAccountOf(t, e, "self", "w2"))
	require.Equal(t, []string{"stranger"}, accountlessIDs(accountlessPeople(t, e)))
	require.Len(t, placementAudits(t, e), 2)
}

// A client account, from inside it and from outside it: at Admin, Member or
// Viewer, written by the primary owner, and its owner is told in the same
// transaction. Developer is refused where the primary owner is not the owner
// (D8), with nothing written. An Accounts screen opened before the placement
// cannot save over it.
func TestTheOwnerPlacesAPersonInAClientAccountAndItsOwnerIsTold(t *testing.T) {
	e, _ := placementFixture(t)
	seedPrincipal(t, e, "w2", auth.RoleWriter)
	seedAccountOwnedBy(t, e, "client-owner", clientOwnerRole, "third", "Third")
	seedGroup(t, e, "acct-third", "Third", "account", "third")
	installAccountRequiredCatalog(t, nil)
	owner := primaryOwnerSession(t, e)
	require.Equal(t, auth.AccountDeveloper, inAccountOf(t, e, "client", "primary-owner"), "fixture: the primary owner is a Developer of client")

	untouched := placementWrites(t, e)
	err := e.PlaceAccountlessPerson(owner, "w", "client", auth.AccountDeveloper)
	require.Error(t, err)
	require.Contains(t, err.Error(), "account_placement_refused: only this account's owner can make somebody a Developer of it")
	require.Equal(t, untouched, placementWrites(t, e), "a refused placement wrote something")

	revision := accountRevisionOf(t, e, "client")
	require.NoError(t, e.PlaceAccountlessPerson(owner, "w", "client", auth.AccountAdmin))
	m := membershipRow(t, e, "acct-client", "w")
	require.NotNil(t, m)
	require.Equal(t, "active", m["status"])
	require.Equal(t, "admin", m["organizationRole"])
	require.Equal(t, "added", m["origin"])
	require.Equal(t, "primary-owner", m["addedBy"])
	require.Equal(t, auth.AccountAdmin, inAccountOf(t, e, "client", "w"))
	require.Equal(t, "writer", storedUserPayload(t, e, "w")["role"], "a place in a client account leaves the cluster role alone")

	notices := storedNotices(t, e)
	require.Len(t, notices, 1, "the account's owner is told")
	require.Equal(t, AccountNoticePersonPlaced, notices[0].Kind)
	require.Equal(t, "client", notices[0].Account)
	require.Equal(t, "client-owner", notices[0].Recipient)
	facts := noticeFactsOf(t, notices[0])
	require.Equal(t, "Client", facts.AccountName)
	require.Equal(t, &NoticePerson{ID: "primary-owner", Name: "primary-owner", Email: "primary-owner@example.test"}, facts.By)
	require.Equal(t, &NoticePerson{ID: "w", Name: "w", Email: "w@example.test", Role: "admin"}, facts.Person)
	require.WithinDuration(t, time.Now(), facts.At, time.Minute)

	require.NotEqual(t, revision, accountRevisionOf(t, e, "client"))
	_, err = hierarchyCall(t, e, "client-owner", clientOwnerRole, "client", map[string]any{
		"revision": revision, "operation": "members", "userIds": []string{"member"}, "role": "member",
	})
	require.ErrorContains(t, err, "account_access_changed", "a screen opened before the placement saved over it")

	// From outside: nobody from the primary side is in third.
	require.Equal(t, auth.AccountRole(""), inAccountOf(t, e, "third", "primary-owner"))
	require.NoError(t, e.PlaceAccountlessPerson(owner, "w2", "third", auth.AccountMember))
	require.Equal(t, auth.AccountMember, inAccountOf(t, e, "third", "w2"))
	notices = storedNotices(t, e)
	require.Len(t, notices, 2)
	require.Equal(t, "third", notices[1].Account)
	require.Equal(t, "client-owner", notices[1].Recipient)
	require.Equal(t, "Third", noticeFactsOf(t, notices[1]).AccountName)

	audits := placementAudits(t, e)
	require.Len(t, audits, 2)
	require.Equal(t, "client", audits[0]["targetId"])
	require.Equal(t, map[string]any{"userId": "w", "role": "admin"}, audits[0]["detail"])
	require.Equal(t, "third", audits[1]["targetId"])
	require.Equal(t, "w2@example.test", audits[1]["targetEmail"])
}

// In an account he owns the primary owner gives Developer, and nobody is told:
// the account is his. An account primary staff own, from before the stand-in,
// takes Admin and tells nobody, because the primary side needs no notice of
// its own act, and refuses Developer, because the primary owner is not its
// owner.
func TestTheOwnerMakesADeveloperOfAnAccountHeOwns(t *testing.T) {
	e, _ := placementFixture(t)
	seedPrincipal(t, e, "w2", auth.RoleWriter)
	seedAccountOwnedBy(t, e, "dev", auth.RoleDeveloper, "devs", "Devs")
	seedGroup(t, e, "acct-devs", "Devs", "account", "devs")
	installAccountRequiredCatalog(t, nil)
	owner := primaryOwnerSession(t, e)

	require.NoError(t, e.PlaceAccountlessPerson(owner, "w", "other", auth.AccountDeveloper))
	require.Equal(t, auth.AccountDeveloper, inAccountOf(t, e, "other", "w"))
	require.Empty(t, storedNotices(t, e), "other is the primary owner's: nobody is told")

	err := e.PlaceAccountlessPerson(owner, "w2", "devs", auth.AccountDeveloper)
	require.Error(t, err)
	require.Contains(t, err.Error(), "only this account's owner can make somebody a Developer of it")
	require.NoError(t, e.PlaceAccountlessPerson(owner, "w2", "devs", auth.AccountAdmin))
	require.Equal(t, auth.AccountAdmin, inAccountOf(t, e, "devs", "w2"))
	require.Empty(t, storedNotices(t, e), "an account a primary developer owns: nobody is told")
	require.Len(t, placementAudits(t, e), 2)
}

// An account's owner who holds no membership row is in no account (the account
// scope reads memberships, account_required.go), and placing them in their own
// account tells nobody: the notice would tell them about themselves.
func TestAnOwnerPlacedInTheirOwnAccountIsNotToldAboutThemselves(t *testing.T) {
	e, _ := placementFixture(t)
	seedAccountOwnedBy(t, e, "boss2", clientOwnerRole, "own", "Own")
	seedGroup(t, e, "acct-own", "Own", "account", "own")
	installAccountRequiredCatalog(t, nil)
	require.Contains(t, accountlessIDs(accountlessPeople(t, e)), "boss2", "fixture: an owner with no membership row is in no account")

	require.NoError(t, e.PlaceAccountlessPerson(primaryOwnerSession(t, e), "boss2", "own", auth.AccountViewer))
	require.Equal(t, auth.AccountOwner, inAccountOf(t, e, "own", "boss2"))
	require.NotContains(t, accountlessIDs(accountlessPeople(t, e)), "boss2")
	require.Empty(t, storedNotices(t, e))
}

// Only the primary owner, and only in his own session. A developer, a second
// owner-role person and a client's owner are refused, and so is the primary
// owner when the context only names him: borrowed authority, a bare actor, the
// operator credential. The list is refused to the same people. Once the
// primary account names nobody while two people hold the owner role, nobody is
// the primary owner. Every refusal writes nothing.
func TestOnlyThePrimaryOwnerPlaces(t *testing.T) {
	e, _ := placementFixture(t)
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	seedPrincipal(t, e, "own2", auth.RoleOwner)
	installAccountRequiredCatalog(t, nil)
	untouched := placementWrites(t, e)

	for _, who := range []struct {
		id   string
		role auth.Role
	}{{"dev", auth.RoleDeveloper}, {"own2", auth.RoleOwner}, {"client-owner", clientOwnerRole}} {
		session := ownSession(t, e, who.id, who.role)
		err := e.PlaceAccountlessPerson(session, "w", "other", auth.AccountMember)
		require.Error(t, err, "%s placed somebody", who.id)
		require.Contains(t, err.Error(), "account_placement_refused: only the cluster's owner places people who are in no account", who.id)
		_, err = e.AccountlessPeopleToPlace(session)
		require.Error(t, err, "%s read the list", who.id)
		require.Contains(t, err.Error(), "account_placement_refused: only the cluster's owner", who.id)
	}

	operator := auth.ContextWithAccess(auth.ContextWithClaims(context.Background(), map[string]any{"sub": auth.OperatorSubject, "role": "owner"}),
		&auth.AccessContext{UserId: auth.OperatorSubject, Role: auth.RoleOwner})
	for what, ctx := range map[string]context.Context{
		"borrowed authority":      borrowedRequest(e, "primary-owner"),
		"a bare actor":            rankActorCtx("primary-owner", auth.RoleOwner),
		"the operator credential": operator,
	} {
		err := e.PlaceAccountlessPerson(ctx, "w", "other", auth.AccountMember)
		require.Error(t, err, "placed under %s", what)
		require.Contains(t, err.Error(), auth.PersonSessionRequired, what)
		_, err = e.AccountlessPeopleToPlace(ctx)
		require.Error(t, err, "listed under %s", what)
		require.Contains(t, err.Error(), auth.PersonSessionRequired, what)
	}
	require.Equal(t, untouched, placementWrites(t, e), "a refused caller wrote something")

	owner := primaryOwnerSession(t, e)
	people, err := e.AccountlessPeopleToPlace(owner)
	require.NoError(t, err)
	require.Equal(t, accountlessPeople(t, e), people, "the owner reads the people in no account")

	seedSelfAccount(t, e, "")
	untouched = placementWrites(t, e)
	err = e.PlaceAccountlessPerson(owner, "w", "other", auth.AccountMember)
	require.Error(t, err, "with two owner-role people and a primary account naming nobody, somebody placed")
	require.Contains(t, err.Error(), "only the cluster's owner")
	require.Equal(t, untouched, placementWrites(t, e))
}

// The primary owner is read under the account authority lock, in the
// transaction that writes the place: a change of who the primary account names
// that commits while a placement waits for the lock decides that placement. A
// check made before the lock would have passed the person who was the owner
// when they asked, and placed somebody once they no longer were.
func TestAPlacementReadsThePrimaryOwnerUnderTheLock(t *testing.T) {
	e, _ := placementFixture(t)
	seedPrincipal(t, e, "own2", auth.RoleOwner)
	installAccountRequiredCatalog(t, nil)
	owner := primaryOwnerSession(t, e)
	ctx := context.Background()

	self, found, err := authorityRow(ctx, e.database(), conceptAccount, "self")
	require.NoError(t, err)
	require.True(t, found, "fixture: the primary account")
	payload := accountRowPayload(self)
	payload["ownerUserId"] = "own2"
	encoded, err := json.Marshal(payload)
	require.NoError(t, err)
	at := time.Now().UTC().Truncate(time.Microsecond)
	row := memorynodes.MemoryNode{ID: self.ID, Concept: conceptAccount, Type: memorynodes.NodeTypeObject, CreatedAt: at, CreatedBy: "test-fixture", Schema: json.RawMessage(`{}`), Payload: encoded}
	t.Cleanup(func() {
		_, _ = e.database().NewDelete().Model((*memorynodes.MemoryNode)(nil)).Where(`id = ? AND concept = ? AND "createdAt" = ?`, row.ID, conceptAccount, at).Exec(context.Background())
		e.InvalidateCacheForConcept(conceptAccount)
	})

	// The primary account changes hands inside a transaction that holds the
	// lock, and commits only once the placement is waiting for it.
	tx, err := e.database().BeginTx(ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = tx.Rollback() })
	_, err = tx.ExecContext(ctx, accountAuthorityLock)
	require.NoError(t, err)
	_, err = tx.NewInsert().Model(&row).Exec(ctx)
	require.NoError(t, err)
	done := make(chan error, 1)
	go func() { done <- e.PlaceAccountlessPerson(owner, "w", "other", auth.AccountMember) }()
	waitForAccountAuthorityWaiter(t, e)
	require.NoError(t, tx.Commit())
	e.InvalidateCacheForConcept(conceptAccount)
	select {
	case err = <-done:
	case <-time.After(30 * time.Second):
		t.Fatal("the placement did not finish once the lock was released")
	}
	require.Error(t, err, "the placement was decided by who the primary account named before it waited")
	require.Contains(t, err.Error(), "account_placement_refused: only the cluster's owner places people who are in no account")
	require.Nil(t, membershipRow(t, e, "acct-other", "w"), "a refused placement wrote a membership")
	require.Empty(t, placementAudits(t, e))

	// The person the primary account names now places.
	require.NoError(t, e.PlaceAccountlessPerson(ownSession(t, e, "own2", auth.RoleOwner), "w", "other", auth.AccountMember))
	require.Equal(t, auth.AccountMember, inAccountOf(t, e, "other", "w"))
}

// waitForAccountAuthorityWaiter returns once a connection of e's database is
// waiting for the account authority lock (accountAuthorityLock's two keys).
// Advisory locks are the database's, not a schema's, so a waiter from another
// test of the same database can satisfy it early; the placement then reads the
// committed change outright, which the test refuses just the same.
func waitForAccountAuthorityWaiter(t *testing.T, e *MemQLEngine) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		var waiting int
		require.NoError(t, e.database().QueryRowContext(context.Background(), `SELECT count(*) FROM pg_locks
			 WHERE locktype = 'advisory' AND classid = 1297173610 AND objid = 0 AND objsubid = 2 AND NOT granted
			   AND database = (SELECT oid FROM pg_database WHERE datname = current_database())`).Scan(&waiting))
		if waiting > 0 {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("the placement never waited for the account authority lock")
}

// The person must still be in no account when the placement is written: one
// placed a moment ago, one in an account already, primary staff, the primary
// owner himself, somebody inactive, a role test's persona and nobody at all
// are refused, and nothing is written.
func TestAPersonAlreadyPlacedIsNotPlacedAgain(t *testing.T) {
	e, _ := placementFixture(t)
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	seedInactivePerson(t, e, "gone", auth.RoleWriter)
	seedPrincipal(t, e, auth.RoleTestUserPrefix+"x", auth.RoleWriter)
	installAccountRequiredCatalog(t, nil)
	owner := primaryOwnerSession(t, e)

	require.NoError(t, e.PlaceAccountlessPerson(owner, "w", "client", auth.AccountMember))
	untouched := placementWrites(t, e)
	for _, c := range []struct{ user, account string }{
		{"w", "other"},
		{"w", "client"},
		{"v1:identity:user:w", "self"},
		{"member", "other"},
		{"dev", "other"},
		{"primary-owner", "other"},
		{"gone", "other"},
		{auth.RoleTestUserPrefix + "x", "other"},
		{"nobody", "other"},
		{"", "other"},
	} {
		err := e.PlaceAccountlessPerson(owner, c.user, c.account, auth.AccountMember)
		require.Error(t, err, "%q placed in %s", c.user, c.account)
		require.Contains(t, err.Error(), "account_placement_refused: this person is no longer waiting for an account", "%q in %s", c.user, c.account)
	}
	require.Equal(t, untouched, placementWrites(t, e), "a refused placement wrote something")
}

// Owner is never a placement's role, and neither is anything that is not one
// of the four: ownership is changed by its own operation.
func TestThePlacementGivesNoOwnerAndNoRoleItDoesNotKnow(t *testing.T) {
	e, _ := placementFixture(t)
	installAccountRequiredCatalog(t, nil)
	owner := primaryOwnerSession(t, e)
	untouched := placementWrites(t, e)
	for _, role := range []auth.AccountRole{auth.AccountOwner, "", "Member", "superuser"} {
		for _, account := range []string{"self", "client", "other"} {
			err := e.PlaceAccountlessPerson(owner, "w", account, role)
			require.Error(t, err, "%q in %s", role, account)
			require.Contains(t, err.Error(), "account_role_invalid: choose Developer, Admin, Member or Viewer", "%q in %s", role, account)
		}
	}
	require.Equal(t, untouched, placementWrites(t, e))
}

// An account that cannot take the person writes nothing: one that is not
// active, one whose own group has not been written yet, where the place would
// count for nothing, and none named at all. Each of the two answers the
// placement asks afterwards refuses a case of its own: a row at the group's id
// that is not the account's own group (written around the engine) places
// nobody by the boundary's answer, and an account's owner is in it by the
// owner reference while a call reads no account for them until the group
// stands. Without its own group the primary account still takes a Developer,
// who is in it by their role, and not a Member.
func TestAPlacementThatWouldPlaceNobodyWritesNothing(t *testing.T) {
	e, _ := accountRequiredFixture(t)
	withNoticeTables(t, e)
	seedPrincipal(t, e, "w", auth.RoleWriter)
	seedPrincipal(t, e, "w2", auth.RoleWriter)
	seedAccountOwnedBy(t, e, "client-owner", clientOwnerRole, "fresh", "Fresh")
	seedAuthorityFixture(t, e, conceptAccount, "old", map[string]any{"ownerUserId": "client-owner", "name": "Old", "status": "archived", "domainStatus": "unverified"})
	seedAccountOwnedBy(t, e, "client-owner", clientOwnerRole, "odd", "Odd")
	plantGroup(t, e, "acct-odd", "custom", "odd", "active")
	seedAccountOwnedBy(t, e, "boss3", clientOwnerRole, "bare", "Bare")
	installAccountRequiredCatalog(t, nil)
	owner := primaryOwnerSession(t, e)
	untouched := placementWrites(t, e)

	err := e.PlaceAccountlessPerson(owner, "w", "fresh", auth.AccountMember)
	require.Error(t, err)
	require.Contains(t, err.Error(), "this account's own group is not there yet")
	err = e.PlaceAccountlessPerson(owner, "w", "self", auth.AccountMember)
	require.Error(t, err)
	require.Contains(t, err.Error(), "this account's own group is not there yet")
	err = e.PlaceAccountlessPerson(owner, "w", "odd", auth.AccountMember)
	require.Error(t, err, "a group row that is not the account's own placed somebody")
	require.Contains(t, err.Error(), "this account's own group is not there yet")
	require.Contains(t, accountlessIDs(accountlessPeople(t, e)), "boss3", "fixture: an owner with no membership row is in no account")
	err = e.PlaceAccountlessPerson(owner, "boss3", "bare", auth.AccountViewer)
	require.Error(t, err, "an owner was placed in an account with no group")
	require.Contains(t, err.Error(), "this account's own group is not there yet")
	err = e.PlaceAccountlessPerson(owner, "w", "old", auth.AccountMember)
	require.ErrorIs(t, err, errAccountUnavailable)
	err = e.PlaceAccountlessPerson(owner, "w", "missing", auth.AccountMember)
	require.ErrorIs(t, err, errAccountUnavailable)
	err = e.PlaceAccountlessPerson(owner, "w", " ", auth.AccountMember)
	require.Error(t, err, "placed with no account named")
	require.Contains(t, err.Error(), "account_required: choose the account to place this person in")
	require.Equal(t, untouched, placementWrites(t, e), "a placement that placed nobody wrote something")
	require.Contains(t, accountlessIDs(accountlessPeople(t, e)), "w")

	require.NoError(t, e.PlaceAccountlessPerson(owner, "w2", "self", auth.AccountDeveloper))
	require.Equal(t, auth.AccountDeveloper, inAccountOf(t, e, "self", "w2"))
}

// An account whose row names no owner takes nobody, as account access
// management changes none of its people: the store fills the account row the
// placement writes with the one owner-role person, so a place would make the
// primary owner the account's owner on the side. The refusal says so before
// the Developer rule can answer for it, nothing is written, and the account
// still names nobody.
func TestAPlacementInAnAccountThatNamesNoOwnerIsRefused(t *testing.T) {
	e, _ := placementFixture(t)
	seedAuthorityFixture(t, e, conceptAccount, "unowned", map[string]any{"name": "Unowned", "status": "active", "domainStatus": "unverified"})
	seedGroup(t, e, "acct-unowned", "Unowned", "account", "unowned")
	installAccountRequiredCatalog(t, nil)
	owner := primaryOwnerSession(t, e)
	untouched := placementWrites(t, e)

	for _, role := range []auth.AccountRole{auth.AccountMember, auth.AccountDeveloper} {
		err := e.PlaceAccountlessPerson(owner, "w", "unowned", role)
		require.Error(t, err, "placed as %s in an account that names no owner", role)
		require.Contains(t, err.Error(), "account_owner_required: this account has no unambiguous owner", role)
	}
	require.Equal(t, untouched, placementWrites(t, e), "a refused placement wrote something")
	row, found, err := authorityRow(context.Background(), e.database(), conceptAccount, "unowned")
	require.NoError(t, err)
	require.True(t, found)
	require.Empty(t, stringFromAny(accountRowPayload(row)["ownerUserId"]), "the account was given an owner")
	require.Contains(t, accountlessIDs(accountlessPeople(t, e)), "w")
}

// A person whose role is scoped to another account is in no account once that
// account is gone, and a client account's place would reach none of its rows
// (the account scope narrows them to the account their role names), so it is
// refused. The primary account replaces the role, and places them.
func TestAPersonWhoseRoleBelongsToAnotherAccountIsPlacedOnlyInThePrimaryAccount(t *testing.T) {
	e, _ := placementFixture(t)
	seedAuthorityFixture(t, e, conceptAccount, "gone", map[string]any{"ownerUserId": "client-owner", "name": "Gone", "status": "archived", "domainStatus": "unverified"})
	seedPrincipal(t, e, "lead", auth.Role("gone-lead"))
	installAccountRequiredCatalog(t, map[string]string{"gone-lead": "gone"})
	owner := primaryOwnerSession(t, e)
	require.Contains(t, accountlessIDs(accountlessPeople(t, e)), "lead", "fixture: a role whose account is gone names no account")

	untouched := placementWrites(t, e)
	err := e.PlaceAccountlessPerson(owner, "lead", "client", auth.AccountMember)
	require.Error(t, err)
	require.Contains(t, err.Error(), "account_placement_refused: this person's role belongs to another account")
	require.Equal(t, untouched, placementWrites(t, e))

	require.NoError(t, e.PlaceAccountlessPerson(owner, "lead", "self", auth.AccountViewer))
	require.Equal(t, "viewer", storedUserPayload(t, e, "lead")["role"])
	require.Equal(t, auth.AccountViewer, inAccountOf(t, e, "self", "lead"))
}

// Without the role catalog a role scoped to an account reads as unscoped, so
// who is in no account cannot be told yet: the placement waits, as the day-one
// list does.
func TestThePlacementWaitsForTheRoleCatalog(t *testing.T) {
	e, _ := placementFixture(t)
	previous := auth.InstalledCapabilityCatalog()
	auth.SetCapabilityCatalog(nil)
	t.Cleanup(func() { auth.SetCapabilityCatalog(previous) })
	untouched := placementWrites(t, e)
	err := e.PlaceAccountlessPerson(primaryOwnerSession(t, e), "w", "client", auth.AccountMember)
	require.Error(t, err)
	require.Contains(t, err.Error(), "required_accounts_unavailable")
	require.Equal(t, untouched, placementWrites(t, e))
}

// The notice commits with the placement or not at all: with the outbox
// unwritable the placement fails, and no membership, account version or audit
// row is left. The refusal names the notice. Postgres aborts the transaction
// at the failed insert, so the next write would fail too and roll the
// placement back even if the notice's error were dropped; the words are what
// show the notice's own failure is the one returned, and they tell the owner
// what went wrong instead of an aborted-transaction error about the audit row.
func TestAPlacementIsOneTransaction(t *testing.T) {
	e, _ := placementFixture(t)
	installAccountRequiredCatalog(t, nil)
	ctx := context.Background()
	_, err := e.database().ExecContext(ctx, `ALTER TABLE account_notice RENAME TO account_notice_away`)
	require.NoError(t, err)
	renamed := true
	t.Cleanup(func() {
		if renamed {
			_, _ = e.database().ExecContext(context.Background(), `ALTER TABLE account_notice_away RENAME TO account_notice`)
		}
	})
	versions := allRowVersions(t, e)

	err = e.PlaceAccountlessPerson(primaryOwnerSession(t, e), "w", "client", auth.AccountMember)
	require.Error(t, err, "a placement whose notice could not be written was made")
	require.Contains(t, err.Error(), "account_placement: telling the account's owner", "the refusal does not say the notice failed")
	require.Equal(t, versions, allRowVersions(t, e), "a placement whose notice failed left rows")
	require.Nil(t, membershipRow(t, e, "acct-client", "w"))
	require.Empty(t, placementAudits(t, e))

	_, err = e.database().ExecContext(ctx, `ALTER TABLE account_notice_away RENAME TO account_notice`)
	require.NoError(t, err)
	renamed = false
	require.NoError(t, e.PlaceAccountlessPerson(primaryOwnerSession(t, e), "w", "client", auth.AccountMember))
	require.Len(t, storedNotices(t, e), 1)
}

// A place given through one replica is read from rows on the other, on its next
// request: the person's client accounts, the list, and a second placement made
// there, which finds the person no longer waiting.
func TestAPlacementIsSeenOnAnotherReplica(t *testing.T) {
	e, other := placementFixture(t)
	installAccountRequiredCatalog(t, nil)
	request := func() context.Context { return contextWithAccountScopeMemo(context.Background(), other) }
	require.Empty(t, other.clientAccountRoles(request(), "w"))
	require.Contains(t, accountlessIDs(accountlessPeople(t, other)), "w")

	require.NoError(t, e.PlaceAccountlessPerson(primaryOwnerSession(t, e), "w", "client", auth.AccountAdmin))
	require.Equal(t, map[string]auth.AccountRole{"client": auth.AccountAdmin}, other.clientAccountRoles(request(), "w"))
	require.NotContains(t, accountlessIDs(accountlessPeople(t, other)), "w")
	err := other.PlaceAccountlessPerson(ownSession(t, other, "primary-owner", auth.RoleOwner), "w", "other", auth.AccountMember)
	require.Error(t, err)
	require.Contains(t, err.Error(), "this person is no longer waiting for an account")
}
