package memql

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/database/dbtest"
)

// THE BULK TOOLS AT THE CLIENT BOUNDARY (client approval, Task B5): who may
// handle an account's rows in bulk (AccountBulkAccess, client_boundary.go), and
// the move's two asks of it (account_move.go): the destination before anything
// is read, and the destination and each row's own account again under the
// authority lock. integrations/accounts/boundary_db_test.go holds the handlers
// that ask it first.

// The rule with no database: the request memo says who is in which account
// (boundaryTestRequest) and, for a person outside their own session, what
// their stored role is (withStoredRole).
func TestOnlyAnAccountsOwnerOrDevelopersHandleItInBulk(t *testing.T) {
	e := &MemQLEngine{}
	places := map[string]map[string]auth.AccountRole{
		"staff-dev":     {"acme": auth.AccountDeveloper, "beta": auth.AccountViewer},
		"staff-owner":   {"acme": auth.AccountOwner},
		"staff-admin":   {"acme": auth.AccountAdmin},
		"staff-viewer":  {"acme": auth.AccountViewer},
		"staff-none":    {},
		"client-owner":  {"acme": auth.AccountOwner},
		"client-dev":    {"acme": auth.AccountDeveloper},
		"client-admin":  {"acme": auth.AccountAdmin},
		"client-member": {"acme": auth.AccountMember},
		"client-viewer": {"acme": auth.AccountViewer},
	}
	// A client's own person on a context that is not their own session: the
	// boundary reads their stored role (a client's, so not judged), and the
	// rule reads clientAccountRoles for them.
	clientPerson := func(user string) context.Context {
		ctx := boundaryTestRequest(places)
		withStoredRole(t, ctx, user, auth.Role("viewer"))
		return auth.ContextWithAccess(ctx, &auth.AccessContext{UserId: user, Role: auth.Role("viewer")})
	}
	// Primary staff whose stored role is known, on a context that is not their
	// own session: judged, and read from their allowed set.
	staffBorrowed := func(user string, role auth.Role) context.Context {
		ctx := boundaryTestRequest(places)
		withStoredRole(t, ctx, user, role)
		return auth.ContextWithAccess(ctx, &auth.AccessContext{UserId: user, Role: role})
	}
	operatorClaims := map[string]any{"sub": auth.OperatorSubject, "role": string(auth.RoleOwner), auth.OperatorClaimKey: map[string]any{"source": "operator_key"}}

	// every is an account nobody placed the caller in: only the cluster acting
	// for itself and an organization operator the boundary does not judge open
	// it (unjudgedOrganizationOperator).
	cases := []struct {
		who         string
		ctx         context.Context
		acme, every bool
	}{
		{"a primary developer the account placed as its Developer", boundaryTestSession(t, "staff-dev", auth.RoleDeveloper, places), true, false},
		{"the same developer outside their own session", staffBorrowed("staff-dev", auth.RoleDeveloper), true, false},
		{"a primary owner who owns the account", boundaryTestSession(t, "staff-owner", auth.RoleOwner, places), true, false},
		{"a primary admin placed as its Admin", boundaryTestSession(t, "staff-admin", auth.RoleAdmin, places), false, false},
		{"a primary owner placed as a Viewer", boundaryTestSession(t, "staff-viewer", auth.RoleOwner, places), false, false},
		{"a primary owner the account never admitted", boundaryTestSession(t, "staff-none", auth.RoleOwner, places), false, false},
		{"the client's own owner", clientPerson("client-owner"), true, false},
		{"the client's own owner in their own session", boundaryTestSession(t, "client-owner", auth.Role("viewer"), places), true, false},
		{"the client's own developer", clientPerson("client-dev"), true, false},
		{"the client's own admin", clientPerson("client-admin"), false, false},
		{"the client's own member", clientPerson("client-member"), false, false},
		{"the client's own viewer", clientPerson("client-viewer"), false, false},
		// The engine has no database, so this person's stored role cannot be
		// read: judged, and given no account at all, although the memo knows
		// they are its Developer.
		{"a primary developer whose stored role could not be read", auth.ContextWithAccess(boundaryTestRequest(places), &auth.AccessContext{UserId: "staff-dev", Role: auth.RoleDeveloper}), false, false},
		{"the cluster acting for itself", auth.ContextWithSystemActor(boundaryTestRequest(places), "accounts"), true, true},
		// The design keeps the operator credential outside the boundary, and
		// with it the server's other owners that are no person.
		{"the operator credential", auth.ContextWithAccess(auth.ContextWithClaims(boundaryTestRequest(places), operatorClaims), auth.FallbackFromClaims(operatorClaims)), true, true},
		{"the local development shim", auth.ContextWithAccess(boundaryTestRequest(places), &auth.AccessContext{UserId: auth.LocalDevSubject, Role: auth.RoleOwner}), true, true},
		{"a server actor holding the owner role", auth.ContextWithAccess(boundaryTestRequest(places), &auth.AccessContext{UserId: "system:edge-publish", Role: auth.RoleOwner}), true, true},
		{"a connector", auth.ContextWithConnectorActor(boundaryTestRequest(places), "shopify"), false, false},
		{"nobody", boundaryTestRequest(places), false, false},
	}
	for _, c := range cases {
		require.Equal(t, c.acme, e.AccountBulkAccess(c.ctx, "acme"), "%s, the client account acme", c.who)
		require.Equal(t, c.acme, e.AccountBulkAccess(c.ctx, accountCanonicalPrefix+"acme"), "%s, acme spelled canonical", c.who)
		require.Equal(t, c.every, e.AccountBulkAccess(c.ctx, "gamma"), "%s, an account nobody placed them in", c.who)
		require.True(t, e.AccountBulkAccess(c.ctx, "self"), "%s: the primary account is the part's question, as before", c.who)
		require.True(t, e.AccountBulkAccess(c.ctx, selfAccountId), "%s: the primary account spelled canonical", c.who)
		require.False(t, e.AccountBulkAccess(c.ctx, ""), "%s: no account", c.who)
		require.False(t, e.AccountBulkAccess(c.ctx, "v1:library:file:acme"), "%s: an id that is not an account's", c.who)
	}
	// One role per account: Developer in acme does not carry to beta, where
	// the account made them a Viewer.
	require.False(t, e.AccountBulkAccess(boundaryTestSession(t, "staff-dev", auth.RoleDeveloper, places), "beta"))
}

// The same rule read from the rows that place a person: the account's owner
// reference, an approved membership, the previous owner's place after a
// transfer, and a client's own membership written by account access
// management. Each person is asked in their own session, on a bare context
// (their stored role) and with no request memo at all.
func TestBulkAccessIsReadFromTheRowsThatPlaceAPerson(t *testing.T) {
	e, account, revision := hierarchyFixture(t)
	state, err := hierarchyCall(t, e, "client-owner", auth.Role("viewer"), account, map[string]any{"revision": revision, "operation": "members", "userIds": []string{"developer-a"}, "role": "developer"})
	require.NoError(t, err)
	_, err = hierarchyCall(t, e, "client-owner", auth.Role("viewer"), account, map[string]any{"revision": state["revision"], "operation": "members", "userIds": []string{"member"}, "role": "admin"})
	require.NoError(t, err)
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	seedPrincipal(t, e, "adm", auth.RoleAdmin)
	seedPrincipal(t, e, "dev2", auth.RoleDeveloper)
	placeStaff(t, e, account, "dev", auth.AccountDeveloper)
	placeStaff(t, e, account, "adm", auth.AccountAdmin)

	cases := []struct {
		user          string
		role          auth.Role
		client, other bool
	}{
		// The previous owner's Developer place after the fixture's transfer,
		// and the owner of `other`.
		{"primary-owner", auth.RoleOwner, true, true},
		{"dev", auth.RoleDeveloper, true, false},
		{"adm", auth.RoleAdmin, false, false},
		{"dev2", auth.RoleDeveloper, false, false},
		{"client-owner", auth.Role("viewer"), true, false},
		{"developer-a", auth.Role("viewer"), true, false},
		{"member", auth.Role("viewer"), false, false},
		{"stranger", auth.Role("viewer"), false, false},
	}
	for _, c := range cases {
		for how, ctx := range map[string]context.Context{
			"own session": ownSession(t, e, c.user, c.role),
			"bare":        contextWithAccountScopeMemo(rankActorCtx(c.user, c.role), e),
			"no memo":     rankActorCtx(c.user, c.role),
		} {
			require.Equal(t, c.client, e.AccountBulkAccess(ctx, account), "%s (%s), %s", c.user, how, account)
			require.Equal(t, c.other, e.AccountBulkAccess(ctx, "other"), "%s (%s), other", c.user, how)
			require.True(t, e.AccountBulkAccess(ctx, "self"), "%s (%s), self", c.user, how)
		}
	}
}

// A primary developer's own session carries an organization operator's role,
// and the boundary judges it. So the opening the operator credential is given
// is not theirs: a client account they are not in is refused them in bulk, as
// to anybody the account did not make its Owner or a Developer, until the
// account places them.
func TestAJudgedPrimaryDeveloperIsRefusedAnAccountTheyAreNotIn(t *testing.T) {
	e, account, _ := hierarchyFixture(t)
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	own := ownSession(t, e, "dev", auth.RoleDeveloper)
	require.True(t, organizationOperator(own), "fixture: a developer's own session carries an operator's role")
	require.True(t, e.humanContentOperator(own), "fixture: the boundary judges it")
	require.False(t, e.AccountBulkAccess(own, account), "a judged developer opened a client account they are not in")
	require.False(t, e.AccountBulkAccess(own, "other"))
	require.True(t, e.AccountBulkAccess(own, "self"))

	operatorClaims := map[string]any{"sub": auth.OperatorSubject, "role": string(auth.RoleOwner), auth.OperatorClaimKey: map[string]any{"source": "operator_key"}}
	operator := contextWithAccountScopeMemo(auth.ContextWithAccess(auth.ContextWithClaims(context.Background(), operatorClaims), auth.FallbackFromClaims(operatorClaims)), e)
	require.True(t, e.AccountBulkAccess(operator, account), "fixture: the operator credential, on the same rows, may")

	placeStaff(t, e, account, "dev", auth.AccountDeveloper)
	require.True(t, e.AccountBulkAccess(ownSession(t, e, "dev", auth.RoleDeveloper), account), "the account's Developer may")
}

// A place is read from rows on every request: one taken away through account
// access management on one replica ends the person's bulk access on the next
// request to another, with nothing to invalidate.
func TestARemovalOnOneReplicaEndsBulkAccessOnTheOther(t *testing.T) {
	a, b, _, _, _ := livenessEngines(t)
	t.Cleanup(a.cache.close)
	t.Cleanup(b.cache.close)
	account, _ := seedHierarchy(t, a)
	seedPrincipal(t, a, "dev", auth.RoleDeveloper)
	placeStaff(t, a, account, "dev", auth.AccountDeveloper)
	require.True(t, b.AccountBulkAccess(ownSession(t, b, "dev", auth.RoleDeveloper), account), "fixture: the account's Developer")

	state, err := hierarchyCall(t, a, "client-owner", auth.Role("viewer"), account, nil)
	require.NoError(t, err)
	_, err = hierarchyCall(t, a, "client-owner", auth.Role("viewer"), account, map[string]any{"revision": state["revision"], "operation": "members", "userIds": []string{"dev"}, "remove": true})
	require.NoError(t, err)
	require.False(t, b.AccountBulkAccess(ownSession(t, b, "dev", auth.RoleDeveloper), account), "the other replica still let a removed person handle the account")
}

// bulkMoveCast is the move tests' people and account, on the shared tables the
// move writes (account_row_moves and account_follow_tasks are not in the
// isolated schema hierarchyFixture builds): a client account owned by its own
// person, a primary developer it placed as its Developer, and an owner-role
// person in no account. Every row is the test's own and leaves with it.
type bulkMoveCast struct {
	s, acme, cowner, dev, outsider string
	membership                     string // dev's place in acme
}

func newBulkMoveCast(t *testing.T, e *MemQLEngine) bulkMoveCast {
	t.Helper()
	s := fmt.Sprintf("%x", time.Now().UnixNano())
	c := bulkMoveCast{s: s, acme: "b5acme-" + s, cowner: "b5cowner-" + s, dev: "b5dev-" + s, outsider: "b5out-" + s}
	seedPrincipal(t, e, c.dev, auth.RoleDeveloper)
	seedPrincipal(t, e, c.outsider, auth.RoleOwner)
	seedAccountOwnedBy(t, e, c.cowner, auth.Role("viewer"), c.acme, "Acme "+s)
	seedAuthorityFixture(t, e, conceptIdentityGroup, "acct-"+c.acme, map[string]any{
		"name": "Acme " + s, "ownerUserId": "", "kind": "account", "accountId": conceptAccount + ":" + c.acme, "status": "active",
	})
	placeStaff(t, e, c.acme, c.dev, auth.AccountDeveloper)
	c.membership = conceptIdentityGroupMembership + ":acct-" + c.acme + "-" + c.dev
	return c
}

// goal writes one goal of the cast's developer, an hour old, recording account
// ("" records none), and removes it, its ledger lines and its change records
// when the test ends.
func (c bulkMoveCast) goal(t *testing.T, db *bun.DB, name, account string) string {
	t.Helper()
	id := "v1:work:goal:b5" + name + "-" + c.s
	p := map[string]any{"ownerUserId": conceptIdentityUser + ":" + c.dev, "title": name}
	if account != "" {
		p["accountId"] = account
	}
	seedRawRow(t, context.Background(), db, "v1:work:goal", id, time.Now().Add(-time.Hour), "b5-move-test", p)
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = db.ExecContext(ctx, `DELETE FROM "MemoryNodes" WHERE id = ?`, id)
		_, _ = db.ExecContext(ctx, `DELETE FROM account_row_moves WHERE row_id = ?`, id)
		_, _ = db.ExecContext(ctx, `DELETE FROM account_follow_tasks WHERE parent_id = ?`, id)
	})
	return id
}

// The move asks before it reads, and asks each row's own account: a caller who
// may not handle the destination is refused the whole act, a preview
// included, and a row of an account they may not handle reads as a row that
// does not exist.
func TestAMoveIsRefusedWhereTheCallerMayNotHandleTheAccount(t *testing.T) {
	e, db := recordingEngine(t)
	c := newBulkMoveCast(t, e)
	inSelf := c.goal(t, db, "self", "self")
	inAcme := c.goal(t, db, "acme", c.acme)
	loose := c.goal(t, db, "loose", "")
	missing := "v1:work:goal:b5missing-" + c.s
	outsider := ownSession(t, e, c.outsider, auth.RoleOwner)
	ref := func(id string) []AccountRowRef { return []AccountRowRef{{Concept: "v1:work:goal", ID: id}} }

	for _, preview := range []bool{true, false} {
		_, err := e.MoveAccountRows(outsider, db, MoveRequest{Rows: ref(inSelf), To: c.acme, By: c.outsider, Preview: preview})
		require.ErrorIs(t, err, ErrOrganizationRowForbidden, "preview=%v: a move into a client account the caller is not in", preview)
		// An account that does not exist is refused the same, so the refusal
		// says nothing about which accounts exist.
		_, err = e.MoveAccountRows(outsider, db, MoveRequest{Rows: ref(inSelf), To: "b5nobody-" + c.s, By: c.outsider, Preview: preview})
		require.ErrorIs(t, err, ErrOrganizationRowForbidden, "preview=%v: a move into no account", preview)

		res, err := e.MoveAccountRows(outsider, db, MoveRequest{Rows: append(ref(inAcme), ref(missing)...), To: "self", By: c.outsider, Preview: preview})
		require.NoError(t, err)
		require.Empty(t, res.Moved, "preview=%v", preview)
		require.Equal(t, []MoveRefusal{
			{Concept: "v1:work:goal", ID: inAcme, Reason: "not_found"},
			{Concept: "v1:work:goal", ID: missing, Reason: "not_found"},
		}, res.Refused, "preview=%v: a client's row must read exactly as a row that does not exist", preview)
	}
	require.Equal(t, "self", newestPayload(t, db, inSelf)["accountId"])
	require.Equal(t, c.acme, newestPayload(t, db, inAcme)["accountId"])
	require.Empty(t, moveLedger(t, db, inSelf, inAcme))

	// A row in no account is placed as it was before the rule.
	res, err := e.MoveAccountRows(outsider, db, MoveRequest{Rows: ref(loose), To: "self", By: c.outsider})
	require.NoError(t, err)
	require.Equal(t, []MoveLine{{Concept: "v1:work:goal", Rows: 1}}, res.Moved)
	require.Equal(t, "self", newestPayload(t, db, loose)["accountId"])

	// The account's own Developer moves its rows both ways.
	dev := ownSession(t, e, c.dev, auth.RoleDeveloper)
	res, err = e.MoveAccountRows(dev, db, MoveRequest{Rows: ref(inSelf), To: c.acme, By: c.dev})
	require.NoError(t, err)
	require.Equal(t, []MoveLine{{Concept: "v1:work:goal", Rows: 1}}, res.Moved, "refused: %v", res.Refused)
	res, err = e.MoveAccountRows(dev, db, MoveRequest{Rows: ref(inAcme), To: "self", By: c.dev})
	require.NoError(t, err)
	require.Equal(t, []MoveLine{{Concept: "v1:work:goal", Rows: 1}}, res.Moved, "refused: %v", res.Refused)
	require.Equal(t, c.acme, newestPayload(t, db, inSelf)["accountId"])
	require.Equal(t, "self", newestPayload(t, db, inAcme)["accountId"])

	// The cluster acting for itself moves any row anywhere.
	cluster := auth.ContextWithSystemActor(context.Background(), "b5-move-test")
	res, err = e.MoveAccountRows(cluster, db, MoveRequest{Rows: ref(inSelf), To: "self", By: "cluster"})
	require.NoError(t, err)
	require.Equal(t, []MoveLine{{Concept: "v1:work:goal", Rows: 1}}, res.Moved, "refused: %v", res.Refused)
}

// moveOutcome is what a move run in a goroutine answered.
type moveOutcome struct {
	res MoveResult
	err error
}

// removalHeldOpen writes, on a connection of its own, the removal of a
// person's place (a newer version of their membership, status removed) inside
// a transaction that holds the authority lock, and leaves it uncommitted:
// account access management writes every membership under that lock
// (changeAccountAccess, insertAuthorityNode). The returned commit ends it; the
// test's end rolls back whatever was not committed and removes the version.
func removalHeldOpen(t *testing.T, db *bun.DB, membershipID string) (commit func()) {
	t.Helper()
	ctx := context.Background()
	row, found, err := authorityRow(ctx, db, conceptIdentityGroupMembership, membershipID)
	require.NoError(t, err)
	require.True(t, found, "fixture: %s is not stored", membershipID)
	p := accountRowPayload(row)
	p["status"] = "removed"
	payload, err := json.Marshal(p)
	require.NoError(t, err)
	at := time.Now().UTC().Truncate(time.Microsecond)
	tx, err := db.BeginTx(ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() {
		_ = tx.Rollback()
		_, _ = db.ExecContext(context.Background(), `DELETE FROM "MemoryNodes" WHERE id = ? AND "createdAt" = ?`, row.ID, at)
	})
	_, err = tx.ExecContext(ctx, accountAuthorityLock)
	require.NoError(t, err)
	_, err = tx.ExecContext(ctx, `INSERT INTO "MemoryNodes" (id, "createdAt", "createdBy", concept, type, schema, payload) VALUES (?, ?, 'b5-move-test', ?, 'object', '{}', ?)`,
		row.ID, at, conceptIdentityGroupMembership, string(payload))
	require.NoError(t, err)
	return func() { require.NoError(t, tx.Commit()) }
}

// moveWhileTheLockIsHeld runs the move on a pool of its own, named so that the
// test can see it wait, and returns once the move is waiting on the authority
// lock. It fails the test when the move finishes first: a move that did not
// wait for a removal holding the lock cannot have seen it.
func moveWhileTheLockIsHeld(t *testing.T, e *MemQLEngine, ctx context.Context, req MoveRequest, app string) <-chan moveOutcome {
	t.Helper()
	pool := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dbtest.DSN()), pgdriver.WithApplicationName(app))), pgdialect.New())
	t.Cleanup(func() { _ = pool.Close() })
	done := make(chan moveOutcome, 1)
	go func() {
		res, err := e.MoveAccountRows(ctx, pool, req)
		done <- moveOutcome{res: res, err: err}
	}()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		select {
		case out := <-done:
			t.Fatalf("the move finished without waiting for the removal that held the authority lock: %+v, %v", out.res, out.err)
		default:
		}
		var waiting int
		require.NoError(t, e.database().QueryRowContext(context.Background(), `SELECT count(*) FROM pg_stat_activity
			WHERE datname = current_database() AND application_name = ? AND wait_event_type = 'Lock' AND wait_event = 'advisory'`, app).Scan(&waiting))
		if waiting > 0 {
			return done
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("the move neither waited on the authority lock nor finished")
	return nil
}

func awaitMove(t *testing.T, done <-chan moveOutcome) moveOutcome {
	t.Helper()
	select {
	case out := <-done:
		return out
	case <-time.After(30 * time.Second):
		t.Fatal("the move did not finish once the removal committed")
		return moveOutcome{}
	}
}

// A person removed from an account while their move waited for the authority
// lock is judged as removed: the move asks again under the lock, on a request
// memo of its own, so neither the answer its first ask memoised nor a removal
// that committed while it waited is lost.
func TestAMoveSeesARemovalMadeWhileItWaited(t *testing.T) {
	e, db := recordingEngine(t)

	t.Run("into the account the move is refused whole", func(t *testing.T) {
		c := newBulkMoveCast(t, e)
		g := c.goal(t, db, "into", "self")
		var wrote atomic.Bool
		accountMoveBeforeWrite = func() { wrote.Store(true) }
		t.Cleanup(func() { accountMoveBeforeWrite = nil })

		// The developer's own request, with the memo Execute installs: the
		// move's first ask memoises "Developer of acme" in it.
		ctx := ownSession(t, e, c.dev, auth.RoleDeveloper)
		commit := removalHeldOpen(t, db, c.membership)
		done := moveWhileTheLockIsHeld(t, e, ctx, MoveRequest{Rows: []AccountRowRef{{Concept: "v1:work:goal", ID: g}}, To: c.acme, By: c.dev}, "b5-into-"+c.s)
		commit()
		out := awaitMove(t, done)
		require.ErrorIs(t, out.err, ErrOrganizationRowForbidden, "a removal committed while the move waited was not seen")
		require.False(t, wrote.Load(), "the move reached its writes")
		require.Equal(t, "self", newestPayload(t, db, g)["accountId"])
		require.Empty(t, moveLedger(t, db, g))
		require.False(t, e.AccountBulkAccess(ownSession(t, e, c.dev, auth.RoleDeveloper), c.acme), "fixture: the removal landed")
	})

	t.Run("out of the account the row reads as not found", func(t *testing.T) {
		c := newBulkMoveCast(t, e)
		g := c.goal(t, db, "out", c.acme)
		ctx := ownSession(t, e, c.dev, auth.RoleDeveloper)
		commit := removalHeldOpen(t, db, c.membership)
		done := moveWhileTheLockIsHeld(t, e, ctx, MoveRequest{Rows: []AccountRowRef{{Concept: "v1:work:goal", ID: g}}, To: "self", By: c.dev}, "b5-out-"+c.s)
		commit()
		out := awaitMove(t, done)
		require.NoError(t, out.err)
		require.Empty(t, out.res.Moved)
		require.Equal(t, []MoveRefusal{{Concept: "v1:work:goal", ID: g, Reason: "not_found"}}, out.res.Refused)
		require.Equal(t, c.acme, newestPayload(t, db, g)["accountId"])
		require.Empty(t, moveLedger(t, db, g))
	})
}
