package memql

import (
	"context"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
)

// THE ACCOUNT A SIGN-IN SESSION ACTS IN (account switching, Task 1.3 with
// 1.7b; design record docs/superpowers/specs/2026-12-01-account-switching-design.md,
// sections 2, 4 and 10; session_account.go). Real engines over a real Postgres:
// who is in which account is client approval's answer, read from rows, and the
// session's account is a row of its own.
//
// THE CAST is boundaryCast (client_boundary_reads_db_test.go) plus the session
// account tables: primary-owner (the cluster owner) is in the primary account by
// rule, a Developer of client by the fixture's handover and the owner of other;
// client-owner owns client and third; developer-a, developer-b and member are
// Viewers of client; dev and adm are primary staff in no client account; stranger
// is in nothing. The accounts are named Primary, Client, Other and Third.

// withSessionAccountTables creates the two session account tables in the
// engine's schema: the two-engine fixture copies only the row tables.
func withSessionAccountTables(t *testing.T, e *MemQLEngine) {
	t.Helper()
	raw, err := os.ReadFile("../database/memory-nodes/migrations/20261201100000_session_account.up.sql")
	require.NoError(t, err)
	_, err = e.database().ExecContext(context.Background(), string(raw))
	require.NoError(t, err)
}

func sessionAccountCast(t *testing.T) *MemQLEngine {
	t.Helper()
	e := boundaryCast(t)
	withSessionAccountTables(t, e)
	return e
}

// sessionAccountOnTwoEngines is the same cast written through the first of two
// engines over one schema, for the tests that read through the other.
func sessionAccountOnTwoEngines(t *testing.T) (*MemQLEngine, *MemQLEngine) {
	t.Helper()
	a, b, _, _, _ := livenessEngines(t)
	t.Cleanup(a.cache.close)
	t.Cleanup(b.cache.close)
	seedHierarchy(t, a)
	seedBoundaryCast(t, a)
	withSessionAccountTables(t, a)
	return a, b
}

func personAccountsOf(t *testing.T, e *MemQLEngine, user string) []PersonAccount {
	t.Helper()
	accounts, err := e.PersonAccounts(context.Background(), user)
	require.NoError(t, err)
	return accounts
}

func accountIDsOf(accounts []PersonAccount) []string {
	out := []string{}
	for _, a := range accounts {
		out = append(out, a.AccountID)
	}
	return out
}

func startSession(t *testing.T, e *MemQLEngine, session, user, door string) auth.SessionAccount {
	t.Helper()
	got, err := e.SessionAccountFor(context.Background(), session, user, door)
	require.NoError(t, err)
	return got
}

func switchSession(t *testing.T, e *MemQLEngine, session, user, account string) {
	t.Helper()
	_, _, err := e.SwitchSessionAccount(context.Background(), session, user, account)
	require.NoError(t, err)
}

func lastAccountOf(t *testing.T, e *MemQLEngine, user string) string {
	t.Helper()
	last, err := e.LastAccount(context.Background(), user)
	require.NoError(t, err)
	return last
}

// archiveAccountRow stores a newer version of an account's row, archived.
func archiveAccountRow(t *testing.T, e *MemQLEngine, account, owner, name string) {
	t.Helper()
	seedAuthorityFixture(t, e, conceptAccount, account, map[string]any{"ownerUserId": owner, "name": name, "status": "archived", "domainStatus": "unverified"})
}

// storedSessionAccountRow is one stored row of session_account.
type storedSessionAccountRow struct {
	UserID    string    `bun:"user_id"`
	AccountID string    `bun:"account_id"`
	SetBy     string    `bun:"set_by"`
	NodeID    string    `bun:"node_id"`
	SetAt     time.Time `bun:"set_at"`
}

func storedSessionAccountRows(t *testing.T, e *MemQLEngine, session string) []storedSessionAccountRow {
	t.Helper()
	var rows []storedSessionAccountRow
	require.NoError(t, e.database().NewRaw(`SELECT user_id, account_id, set_by, node_id, set_at FROM session_account WHERE session_id = ?`, session).Scan(context.Background(), &rows))
	return rows
}

func storedSessionAccount(t *testing.T, e *MemQLEngine, session string) storedSessionAccountRow {
	t.Helper()
	rows := storedSessionAccountRows(t, e, session)
	require.Len(t, rows, 1, "session %s has no row", session)
	return rows[0]
}

func sessionIn(account, setBy string) auth.SessionAccount {
	return auth.SessionAccount{Account: account, SetBy: setBy}
}

// The list a person sees at sign-in and in Profile: every account they are in,
// the primary account first and then by name, then by id; in a client account
// the role it gave them, in the primary account their cluster role.
func TestPersonAccountsListsTheRoleInEachAccount(t *testing.T) {
	e := sessionAccountCast(t)
	// An account whose name sorts after its id, and two that share a name.
	seedAccountOwnedBy(t, e, "primary-owner", auth.RoleOwner, "a-last", "Zeta")
	seedAccountOwnedBy(t, e, "client-owner", clientOwnerRole, "same-b", "Same")
	seedAccountOwnedBy(t, e, "client-owner", clientOwnerRole, "same-a", "Same")
	// A person who is not primary staff is in the primary account through its
	// own group.
	seedGroup(t, e, "acct-self", "Primary", "account", "self")
	seedMembership(t, e, "acct-self", "member", "active")

	require.Equal(t, []PersonAccount{
		{AccountID: "self", Name: "Primary", Primary: true, Role: "owner"},
		{AccountID: "client", Name: "Client", Role: "developer"},
		{AccountID: "other", Name: "Other", Role: "owner"},
		{AccountID: "a-last", Name: "Zeta", Role: "owner"},
	}, personAccountsOf(t, e, "primary-owner"))
	require.Equal(t, []PersonAccount{
		{AccountID: "client", Name: "Client", Role: "owner"},
		{AccountID: "same-a", Name: "Same", Role: "owner"},
		{AccountID: "same-b", Name: "Same", Role: "owner"},
		{AccountID: "third", Name: "Third", Role: "owner"},
	}, personAccountsOf(t, e, "client-owner"))
	require.Equal(t, []PersonAccount{
		{AccountID: "self", Name: "Primary", Primary: true, Role: "viewer"},
		{AccountID: "client", Name: "Client", Role: "viewer"},
	}, personAccountsOf(t, e, "member"))
	require.Equal(t, []PersonAccount{{AccountID: "self", Name: "Primary", Primary: true, Role: "developer"}}, personAccountsOf(t, e, "dev"))
	require.Equal(t, []PersonAccount{{AccountID: "client", Name: "Client", Role: "viewer"}}, personAccountsOf(t, e, "developer-a"))
	require.Empty(t, personAccountsOf(t, e, "stranger"))
	// The canonical spelling of a person is the same person.
	require.Equal(t, personAccountsOf(t, e, "developer-a"), personAccountsOf(t, e, conceptIdentityUser+":developer-a"))

	// A person who is no longer active is in no account, whatever their rows say.
	seedAuthorityFixture(t, e, conceptIdentityUser, "developer-b", map[string]any{
		"displayName": "developer-b", "primaryEmail": "developer-b@example.test", "role": "viewer", "active": false,
	})
	require.Empty(t, personAccountsOf(t, e, "developer-b"))
}

// A primary person is in a client account only when the account admitted them
// (client approval): an active membership of its own group that nobody in it
// gave places nobody, and the same row places a client's own person.
func TestPersonAccountsLeavesOutAPlaceThatDoesNotCount(t *testing.T) {
	e := sessionAccountCast(t)
	// Written around account access management, as a row from before client
	// approval would stand.
	seedMembership(t, e, "acct-client", "dev", "active")
	require.Equal(t, []PersonAccount{{AccountID: "self", Name: "Primary", Primary: true, Role: "developer"}}, personAccountsOf(t, e, "dev"))
	require.Equal(t, auth.AccountRole(""), inAccountOf(t, e, "client", "dev"), "precondition: client approval agrees")

	// A place the account approved counts.
	placeStaff(t, e, "client", "adm", auth.AccountAdmin)
	require.Equal(t, []PersonAccount{
		{AccountID: "self", Name: "Primary", Primary: true, Role: "admin"},
		{AccountID: "client", Name: "Client", Role: "admin"},
	}, personAccountsOf(t, e, "adm"))

	// The rule is about primary staff: the same unapproved row places a client's
	// own person.
	seedMembership(t, e, "acct-client", "stranger", "active")
	require.Equal(t, []PersonAccount{{AccountID: "client", Name: "Client", Role: "viewer"}}, personAccountsOf(t, e, "stranger"))
}

func TestPersonAccountsLeavesOutAnArchivedAccount(t *testing.T) {
	e := sessionAccountCast(t)
	require.Equal(t, []string{"self", "client", "other"}, accountIDsOf(personAccountsOf(t, e, "primary-owner")))

	archiveAccountRow(t, e, "other", "primary-owner", "Other")
	require.Equal(t, []string{"self", "client"}, accountIDsOf(personAccountsOf(t, e, "primary-owner")))

	archiveAccountRow(t, e, "client", "client-owner", "Client")
	require.Equal(t, []string{"self"}, accountIDsOf(personAccountsOf(t, e, "primary-owner")))
	require.Equal(t, []string{"third"}, accountIDsOf(personAccountsOf(t, e, "client-owner")))
	require.Empty(t, personAccountsOf(t, e, "developer-a"))
}

// A role scoped to one account bounds its holder to that account: the list
// offers no other, and nothing at all while they are not in it.
func TestAScopedRolesPersonHasOnlyTheirAccount(t *testing.T) {
	e := sessionAccountCast(t)
	seedGroup(t, e, "acct-self", "Primary", "account", "self")
	// Seeded before the catalog below is installed.
	for _, who := range []string{"scoped-in", "scoped-out"} {
		seedPrincipal(t, e, who, auth.Role("client-lead"))
		seedMembership(t, e, "acct-other", who, "active")
		seedMembership(t, e, "acct-self", who, "active")
	}
	seedMembership(t, e, "acct-client", "scoped-in", "active")

	// The control: while the role names no account, the memberships decide.
	require.Equal(t, []string{"self", "client", "other"}, accountIDsOf(personAccountsOf(t, e, "scoped-in")))
	require.Equal(t, []string{"self", "other"}, accountIDsOf(personAccountsOf(t, e, "scoped-out")))

	installScopedRole(t, "client-lead", "client")
	require.Equal(t, []PersonAccount{{AccountID: "client", Name: "Client", Role: "viewer"}}, personAccountsOf(t, e, "scoped-in"))
	require.Empty(t, personAccountsOf(t, e, "scoped-out"))
	require.Equal(t, sessionIn("client", auth.SessionAccountDefault), startSession(t, e, "scoped-in-session", "scoped-in", ""))
	require.Equal(t, sessionIn("", auth.SessionAccountDefault), startSession(t, e, "scoped-out-session", "scoped-out", ""))
}

// Rule 2 of section 2: a session with no row starts in the person's last
// account. primary-owner is in three accounts, and without a last account the
// call's rule would start the session in the primary account.
func TestASessionStartsInThePersonsLastAccount(t *testing.T) {
	e := sessionAccountCast(t)
	switchSession(t, e, "earlier", "primary-owner", "other")
	require.Equal(t, "other", lastAccountOf(t, e, "primary-owner"))

	require.Equal(t, sessionIn("other", auth.SessionAccountDefault), startSession(t, e, "later", "primary-owner", ""))
	row := storedSessionAccount(t, e, "later")
	require.Equal(t, "primary-owner", row.UserID)
	require.Equal(t, "other", row.AccountID)
	require.Equal(t, auth.SessionAccountDefault, row.SetBy)

	// The next request reads the row and writes nothing.
	require.Equal(t, sessionIn("other", auth.SessionAccountDefault), startSession(t, e, "later", "primary-owner", ""))
	require.Equal(t, row.SetAt, storedSessionAccount(t, e, "later").SetAt, "a request of a session whose row stands rewrote it")
}

// The last account counts only while the person is in it and it is active.
func TestALastAccountThePersonLeftIsNotUsed(t *testing.T) {
	e := sessionAccountCast(t)
	seedMembership(t, e, "acct-other", "developer-a", "active")
	switchSession(t, e, "before", "developer-a", "other")
	seedMembership(t, e, "acct-other", "developer-a", "removed")
	require.Equal(t, "other", lastAccountOf(t, e, "developer-a"), "precondition: the last account is still recorded")
	require.Equal(t, sessionIn("client", auth.SessionAccountDefault), startSession(t, e, "after", "developer-a", ""))

	// An archived last account is not used either.
	seedMembership(t, e, "acct-third", "member", "active")
	switchSession(t, e, "member-before", "member", "third")
	archiveAccountRow(t, e, "third", "client-owner", "Third")
	require.Equal(t, sessionIn("client", auth.SessionAccountDefault), startSession(t, e, "member-after", "member", ""))
}

// Rule 3: the only account the person is in. stranger is in client by its own
// group, and in an older custom group of other, which the call's rule counts and
// client approval does not: without rule 3 the session would start in no
// account.
func TestASessionStartsInTheOnlyAccount(t *testing.T) {
	e := sessionAccountCast(t)
	require.Equal(t, sessionIn("client", auth.SessionAccountDefault), startSession(t, e, "only", "developer-a", ""))

	seedGroup(t, e, "team-other", "Other team", "custom", "other")
	seedMembership(t, e, "team-other", "stranger", "active")
	betweenMembershipWrites()
	seedMembership(t, e, "acct-client", "stranger", "active")
	require.Equal(t, "other", e.CallAccount(rankActorCtx("stranger", clientOwnerRole)), "precondition: the call's rule answers the older custom group's account")
	require.Equal(t, []PersonAccount{{AccountID: "client", Name: "Client", Role: "viewer"}}, personAccountsOf(t, e, "stranger"))
	require.Equal(t, sessionIn("client", auth.SessionAccountDefault), startSession(t, e, "only-stranger", "stranger", ""))
}

// Rule 4: primary staff in several accounts with no last account start where
// the call's rule puts them, the primary account; in one account, rule 3 does.
func TestPrimaryStaffWithNoLastAccountStartInThePrimaryAccount(t *testing.T) {
	e := sessionAccountCast(t)
	require.Len(t, personAccountsOf(t, e, "primary-owner"), 3, "precondition: in three accounts, so only the call's rule picks one")
	require.Equal(t, sessionIn("self", auth.SessionAccountDefault), startSession(t, e, "owner-session", "primary-owner", ""))
	require.Equal(t, sessionIn("self", auth.SessionAccountDefault), startSession(t, e, "dev-session", "dev", ""))

	placeStaff(t, e, "client", "adm", auth.AccountAdmin)
	require.Equal(t, sessionIn("self", auth.SessionAccountDefault), startSession(t, e, "adm-session", "adm", ""))

	// A caller's context may already carry a session account for the person (a
	// stream re-reading its row at a token rotation). The call's rule answers a
	// bound account first, so it is asked here with that binding set aside, or
	// the default would be the binding itself.
	bound := auth.ContextWithSessionAccount(rankActorCtx("primary-owner", auth.RoleOwner), "primary-owner", sessionIn("other", auth.SessionAccountChosen))
	require.Equal(t, "other", e.CallAccount(bound), "precondition: the call's rule answers the bound account")
	got, err := e.SessionAccountFor(bound, "bound-session", "primary-owner", "")
	require.NoError(t, err)
	require.Equal(t, sessionIn("self", auth.SessionAccountDefault), got)
}

// Rule 1: the account whose front door the request came through, when the
// person is in it, written `door`; it outranks the last account, and the row
// then answers every request of the session.
func TestASessionThroughAFrontDoorStartsInItsAccount(t *testing.T) {
	e := sessionAccountCast(t)
	switchSession(t, e, "earlier", "primary-owner", "other")

	require.Equal(t, sessionIn("client", auth.SessionAccountDoor), startSession(t, e, "through-door", "primary-owner", "client"))
	row := storedSessionAccount(t, e, "through-door")
	require.Equal(t, "client", row.AccountID)
	require.Equal(t, auth.SessionAccountDoor, row.SetBy)
	for _, door := range []string{"other", ""} {
		require.Equal(t, sessionIn("client", auth.SessionAccountDoor), startSession(t, e, "through-door", "primary-owner", door))
	}
	require.Equal(t, sessionIn("client", auth.SessionAccountDoor), startSession(t, e, "canonical-door", "primary-owner", conceptAccount+":client"))
	// A door is where the person came in, not a choice among their accounts:
	// only a choice, a switch or an invitation's place writes the last account.
	require.Equal(t, "other", lastAccountOf(t, e, "primary-owner"))
}

func TestAFrontDoorAccountThePersonIsNotInIsNotUsed(t *testing.T) {
	e := sessionAccountCast(t)
	require.Equal(t, sessionIn("client", auth.SessionAccountDefault), startSession(t, e, "door-third", "developer-a", "third"))
	require.Equal(t, sessionIn("client", auth.SessionAccountDefault), startSession(t, e, "door-nowhere", "developer-a", "nowhere"))
	require.Equal(t, sessionIn("self", auth.SessionAccountDefault), startSession(t, e, "dev-door-client", "dev", "client"))

	// Nor the door of an account that is no longer active.
	archiveAccountRow(t, e, "third", "client-owner", "Third")
	require.Equal(t, sessionIn("client", auth.SessionAccountDefault), startSession(t, e, "owner-door-third", "client-owner", "third"))
}

// Two replicas serving a session's first requests at once, each choosing a
// different account (two doors): one row is written, and both answer it.
func TestTwoReplicasStartingOneSessionWriteOneRow(t *testing.T) {
	a, b := sessionAccountOnTwoEngines(t)
	ctx := context.Background()
	for i := 0; i < 10; i++ {
		session := fmt.Sprintf("raced-%d", i)
		start := make(chan struct{})
		var wg sync.WaitGroup
		answers := make([]auth.SessionAccount, 2)
		errs := make([]error, 2)
		for j, side := range []struct {
			engine *MemQLEngine
			door   string
		}{{a, "client"}, {b, "other"}} {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				answers[j], errs[j] = side.engine.SessionAccountFor(ctx, session, "primary-owner", side.door)
			}()
		}
		close(start)
		wg.Wait()
		require.NoError(t, errs[0])
		require.NoError(t, errs[1])
		require.Equal(t, answers[0], answers[1], "two replicas answered %s with different accounts", session)
		rows := storedSessionAccountRows(t, b, session)
		require.Len(t, rows, 1)
		require.Equal(t, answers[0], sessionIn(rows[0].AccountID, rows[0].SetBy))
		require.Equal(t, auth.SessionAccountDoor, rows[0].SetBy)
	}
}

// Record section 10: a session whose account the person left, or which was
// archived, starts again by the defaults, written `default` so the shell asks.
func TestASessionWhoseAccountThePersonLeftStartsAgainByDefault(t *testing.T) {
	e := sessionAccountCast(t)
	seedMembership(t, e, "acct-other", "developer-a", "active")
	require.Equal(t, sessionIn("client", auth.SessionAccountDefault), startSession(t, e, "s", "developer-a", ""))
	switchSession(t, e, "s", "developer-a", "other")
	require.Equal(t, sessionIn("other", auth.SessionAccountChosen), startSession(t, e, "s", "developer-a", ""))

	seedMembership(t, e, "acct-other", "developer-a", "removed")
	require.Equal(t, sessionIn("client", auth.SessionAccountDefault), startSession(t, e, "s", "developer-a", ""))
	row := storedSessionAccount(t, e, "s")
	require.Equal(t, "client", row.AccountID)
	require.Equal(t, auth.SessionAccountDefault, row.SetBy)

	// An account archived under a session.
	seedMembership(t, e, "acct-third", "member", "active")
	switchSession(t, e, "s2", "member", "third")
	archiveAccountRow(t, e, "third", "client-owner", "Third")
	require.Equal(t, sessionIn("client", auth.SessionAccountDefault), startSession(t, e, "s2", "member", ""))
	require.Equal(t, "client", storedSessionAccount(t, e, "s2").AccountID)
}

// A session of a person in no account acts in none, and its row stays so while
// they are in none; once they are placed it starts again by the defaults.
func TestASessionInNoAccountStaysThereUntilThePersonIsPlaced(t *testing.T) {
	e := sessionAccountCast(t)
	require.Equal(t, sessionIn("", auth.SessionAccountDefault), startSession(t, e, "s", "stranger", ""))
	row := storedSessionAccount(t, e, "s")
	require.Equal(t, "", row.AccountID)
	require.Equal(t, sessionIn("", auth.SessionAccountDefault), startSession(t, e, "s", "stranger", ""))
	require.Equal(t, row.SetAt, storedSessionAccount(t, e, "s").SetAt, "a row that stands was rewritten")

	seedMembership(t, e, "acct-client", "stranger", "active")
	require.Equal(t, sessionIn("client", auth.SessionAccountDefault), startSession(t, e, "s", "stranger", ""))
}

// Rule 5 for a person in several accounts: with no last account, and a call's
// rule that names an account they are not in (an older custom group of other),
// the session starts in no account for the shell to ask, and its row is not
// rewritten on every request until they choose.
func TestASessionTheRulesCannotPlaceIsNotRewrittenOnEveryRequest(t *testing.T) {
	e := sessionAccountCast(t)
	seedGroup(t, e, "team-other", "Other team", "custom", "other")
	seedMembership(t, e, "team-other", "stranger", "active")
	betweenMembershipWrites()
	seedMembership(t, e, "acct-client", "stranger", "active")
	seedMembership(t, e, "acct-third", "stranger", "active")
	require.Equal(t, "other", e.CallAccount(rankActorCtx("stranger", clientOwnerRole)), "precondition: the call's rule answers an account the person is not in")
	require.Equal(t, []string{"client", "third"}, accountIDsOf(personAccountsOf(t, e, "stranger")))

	require.Equal(t, sessionIn("", auth.SessionAccountDefault), startSession(t, e, "s", "stranger", ""))
	row := storedSessionAccount(t, e, "s")
	require.Equal(t, sessionIn("", auth.SessionAccountDefault), startSession(t, e, "s", "stranger", ""))
	require.Equal(t, row.SetAt, storedSessionAccount(t, e, "s").SetAt, "the same default was written again")

	switchSession(t, e, "s", "stranger", "third")
	require.Equal(t, sessionIn("third", auth.SessionAccountChosen), startSession(t, e, "s", "stranger", ""))
}

// A session is one person's: another person's ask is refused, and so is their
// switch, and neither changes the row.
func TestASessionOfAnotherPersonIsRefused(t *testing.T) {
	e := sessionAccountCast(t)
	ctx := context.Background()
	require.Equal(t, sessionIn("client", auth.SessionAccountDefault), startSession(t, e, "theirs", "developer-a", ""))

	_, err := e.SessionAccountFor(ctx, "theirs", "developer-b", "")
	require.ErrorIs(t, err, ErrSessionAccountMismatch)
	require.True(t, strings.HasPrefix(err.Error(), "session_account_mismatch:"), err.Error())
	_, _, err = e.SwitchSessionAccount(ctx, "theirs", "developer-b", "client")
	require.ErrorIs(t, err, ErrSessionAccountMismatch)

	row := storedSessionAccount(t, e, "theirs")
	require.Equal(t, "developer-a", row.UserID)
	require.Equal(t, "client", row.AccountID)
	require.Equal(t, auth.SessionAccountDefault, row.SetBy)
	require.Equal(t, "", lastAccountOf(t, e, "developer-b"), "a refused switch wrote a last account")
	// The same person in the canonical spelling is the same person.
	require.Equal(t, sessionIn("client", auth.SessionAccountDefault), startSession(t, e, "theirs", conceptIdentityUser+":developer-a", ""))
}

func TestASwitchToAnAccountThePersonIsNotInIsRefused(t *testing.T) {
	e := sessionAccountCast(t)
	ctx := context.Background()
	require.Equal(t, sessionIn("client", auth.SessionAccountDefault), startSession(t, e, "s", "developer-a", ""))
	for _, account := range []string{"other", "nowhere", ""} {
		_, _, err := e.SwitchSessionAccount(ctx, "s", "developer-a", account)
		require.ErrorIs(t, err, ErrAccountSwitchRefused, "account %q", account)
		require.True(t, strings.HasPrefix(err.Error(), "account_switch_refused:"), err.Error())
	}

	// Primary staff, through a membership the client did not approve.
	seedMembership(t, e, "acct-client", "dev", "active")
	_, _, err := e.SwitchSessionAccount(ctx, "dev-session", "dev", "client")
	require.ErrorIs(t, err, ErrAccountSwitchRefused)

	// An archived account.
	archiveAccountRow(t, e, "third", "client-owner", "Third")
	_, _, err = e.SwitchSessionAccount(ctx, "owner-session", "client-owner", "third")
	require.ErrorIs(t, err, ErrAccountSwitchRefused)

	row := storedSessionAccount(t, e, "s")
	require.Equal(t, "client", row.AccountID)
	require.Equal(t, auth.SessionAccountDefault, row.SetBy)
	require.Empty(t, storedSessionAccountRows(t, e, "dev-session"))
	require.Empty(t, storedSessionAccountRows(t, e, "owner-session"))
	for _, who := range []string{"developer-a", "dev", "client-owner"} {
		require.Equal(t, "", lastAccountOf(t, e, who), "a refused switch wrote %s's last account", who)
	}
}

// A switch writes the session's row as chosen and the person's last account,
// and another replica answers both on its next read.
func TestASwitchWritesTheSessionAndTheLastAccount(t *testing.T) {
	a, b := sessionAccountOnTwoEngines(t)
	a.SetReadinessIdentity("replica-a", "bff")
	ctx := context.Background()
	require.Equal(t, sessionIn("self", auth.SessionAccountDefault), startSession(t, a, "s1", "primary-owner", ""))

	from, to, err := a.SwitchSessionAccount(ctx, "s1", "primary-owner", "client")
	require.NoError(t, err)
	require.Equal(t, sessionIn("self", auth.SessionAccountDefault), from)
	require.Equal(t, sessionIn("client", auth.SessionAccountChosen), to)
	row := storedSessionAccount(t, a, "s1")
	require.Equal(t, "client", row.AccountID)
	require.Equal(t, auth.SessionAccountChosen, row.SetBy)
	require.Equal(t, "replica-a", row.NodeID)
	require.Equal(t, "client", lastAccountOf(t, b, "primary-owner"))

	// The other replica answers the switch, and a new session of the person
	// starts in the account they chose last.
	require.Equal(t, sessionIn("client", auth.SessionAccountChosen), startSession(t, b, "s1", "primary-owner", ""))
	require.Equal(t, sessionIn("client", auth.SessionAccountDefault), startSession(t, b, "s2", "primary-owner", ""))

	// Choosing the account the session already acts in is a choice.
	from, to, err = b.SwitchSessionAccount(ctx, "s2", "primary-owner", "client")
	require.NoError(t, err)
	require.Equal(t, sessionIn("client", auth.SessionAccountDefault), from)
	require.Equal(t, sessionIn("client", auth.SessionAccountChosen), to)
	require.Equal(t, auth.SessionAccountChosen, storedSessionAccount(t, a, "s2").SetBy)

	// A session with no row yet: the switch writes it.
	from, to, err = b.SwitchSessionAccount(ctx, "s3", "primary-owner", "other")
	require.NoError(t, err)
	require.Equal(t, auth.SessionAccount{}, from)
	require.Equal(t, sessionIn("other", auth.SessionAccountChosen), to)
	require.Equal(t, "other", lastAccountOf(t, a, "primary-owner"))
	require.Equal(t, sessionIn("other", auth.SessionAccountChosen), startSession(t, a, "s3", "primary-owner", ""))

	// The canonical spelling of an account is the same account.
	_, to, err = a.SwitchSessionAccount(ctx, "s3", "primary-owner", conceptAccount+":client")
	require.NoError(t, err)
	require.Equal(t, sessionIn("client", auth.SessionAccountChosen), to)
	require.Equal(t, "client", storedSessionAccount(t, b, "s3").AccountID)
}

// A read that fails starts no session: a default chosen without the person's
// last account would be written for good.
func TestAFailedReadStartsNoSession(t *testing.T) {
	e := sessionAccountCast(t)
	_, err := e.database().ExecContext(context.Background(), `DROP TABLE account_last_used`)
	require.NoError(t, err)
	_, err = e.SessionAccountFor(context.Background(), "unread", "primary-owner", "")
	require.Error(t, err)
	require.Empty(t, storedSessionAccountRows(t, e, "unread"), "a default chosen on a failed read was written")
}

// Task 1.7b: accepting an invitation that places the person makes its account
// their last account, so their first sign-in afterwards starts there; a lapse
// that places nobody writes none, and the write never decides whether the
// acceptance happens.
func TestAcceptingAnInvitationMakesItsAccountTheLastAccount(t *testing.T) {
	e := boundaryCast(t)
	ctx := context.Background()
	seedGroup(t, e, "acct-self", "Primary", "account", "self")

	// On a database the migration has not reached, the acceptance still places
	// the person.
	seedPrincipal(t, e, "early-invitee", clientOwnerRole)
	seedAcceptedInvitation(t, e, "early-invite", "client", auth.AccountMember, "client-owner", "early-invitee", nil)
	require.NoError(t, e.AcceptAccountInvitation(ctx, "early-invite", "early-invitee"))
	require.Equal(t, auth.AccountMember, inAccountOf(t, e, "client", "early-invitee"))

	withSessionAccountTables(t, e)
	require.Equal(t, "", lastAccountOf(t, e, "early-invitee"))

	// A place, over an older last account.
	seedPrincipal(t, e, "invited-admin", clientOwnerRole)
	_, err := e.database().ExecContext(ctx, upsertLastAccountSQL, "invited-admin", "third")
	require.NoError(t, err)
	seedAcceptedInvitation(t, e, "admin-invite", "client", auth.AccountAdmin, "client-owner", "invited-admin", nil)
	require.NoError(t, e.AcceptAccountInvitation(ctx, "admin-invite", "invited-admin"))
	require.Equal(t, auth.AccountAdmin, inAccountOf(t, e, "client", "invited-admin"))
	require.Equal(t, "client", lastAccountOf(t, e, "invited-admin"))
	require.Equal(t, sessionIn("client", auth.SessionAccountDefault), startSession(t, e, "after-invite", "invited-admin", ""))

	// The primary owner's invitation of a new owner places them too.
	seedPrincipal(t, e, "new-owner", clientOwnerRole)
	seedAcceptedInvitation(t, e, "owner-invite", "client", auth.AccountOwner, "primary-owner", "new-owner", nil)
	require.NoError(t, e.AcceptAccountInvitation(ctx, "owner-invite", "new-owner"))
	require.Equal(t, auth.AccountOwner, inAccountOf(t, e, "client", "new-owner"))
	require.Equal(t, "client", lastAccountOf(t, e, "new-owner"))

	// An invitation into the primary account.
	seedPrincipal(t, e, "invited-member", auth.Role("user"))
	seedAcceptedInvitation(t, e, "member-invite", "self", auth.AccountMember, "primary-owner", "invited-member",
		map[string]any{"groupIds": []string{}, "inviteeRole": "user"})
	require.NoError(t, e.AcceptAccountInvitation(ctx, "member-invite", "invited-member"))
	require.Equal(t, "self", lastAccountOf(t, e, "invited-member"))

	// A lapse places nobody and writes no last account.
	seedPrincipal(t, e, "invited-by-dev", clientOwnerRole)
	seedAcceptedInvitation(t, e, "dev-invite", "client", auth.AccountViewer, "dev", "invited-by-dev", nil)
	require.NoError(t, e.AcceptAccountInvitation(ctx, "dev-invite", "invited-by-dev"))
	require.Nil(t, membershipRow(t, e, "acct-client", "invited-by-dev"))
	require.Equal(t, "", lastAccountOf(t, e, "invited-by-dev"))

	// A second call of a settled invitation writes nothing, so a later choice
	// stands.
	_, err = e.database().ExecContext(ctx, upsertLastAccountSQL, "invited-admin", "other")
	require.NoError(t, err)
	require.NoError(t, e.AcceptAccountInvitation(ctx, "admin-invite", "invited-admin"))
	require.Equal(t, "other", lastAccountOf(t, e, "invited-admin"))
}
