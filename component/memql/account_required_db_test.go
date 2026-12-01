package memql

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"log/slog"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/events"
)

// Required accounts' day-one list, and the placement of people whose role
// names their account (account_required.go; client approval design, step 4).
//
// Every test runs on a schema of its own (livenessEngines, through
// hierarchyOnTwoEngines): the pass reads every person on the installation,
// and the shared test database holds the people of every other test.
//
// The cast is the hierarchy fixture's, with the primary account naming
// primary-owner. Of its people only stranger, a viewer with no membership, is
// in no account: primary-owner is primary staff, and client-owner,
// developer-a, developer-b and member are in client.

// accountRequiredFixture is the hierarchy on two engines over one schema, the
// primary account naming primary-owner, and the day-one list's two tables.
// The role catalog is the test's to install, after its own seeds
// (installAccountRequiredCatalog).
func accountRequiredFixture(t *testing.T) (*MemQLEngine, *MemQLEngine) {
	t.Helper()
	e, other, _ := boundaryFixture(t)
	withAccountRequiredTables(t, e)
	return e, other
}

// withAccountRequiredTables creates the day-one list's two tables in the
// engine's schema. The two-engine fixture copies only the row tables.
func withAccountRequiredTables(t *testing.T, e *MemQLEngine) {
	t.Helper()
	applyAccountRequiredMigration(t, e, "up")
}

func applyAccountRequiredMigration(t *testing.T, e *MemQLEngine, direction string) {
	t.Helper()
	raw, err := os.ReadFile("../database/memory-nodes/migrations/20261129070000_account_required." + direction + ".sql")
	require.NoError(t, err)
	_, err = e.database().ExecContext(context.Background(), string(raw))
	require.NoError(t, err)
}

// installAccountRequiredCatalog installs a role catalog for the rest of the
// test: the seeded rungs, plus each role of scoped, scoped to the account it
// names. A scoped role ranks above admin, so only its scope keeps its holder
// from being primary staff. Install it after the test's seeds: a seed written
// through the engine is judged by the catalog, and these roles hold nothing.
func installAccountRequiredCatalog(t *testing.T, scoped map[string]string) {
	t.Helper()
	canonical := map[string]string{}
	for role, account := range scoped {
		canonical[role] = conceptAccount + ":" + account
	}
	installCallAccountCatalog(t, callAccountCatalog{scoped: canonical})
}

func runAccountRequiredPass(t *testing.T, e *MemQLEngine) bool {
	t.Helper()
	done, err := e.RunAccountRequiredPass(context.Background())
	require.NoError(t, err)
	return done
}

// dayOneList is the user ids the day-one list holds, sorted.
func dayOneList(t *testing.T, e *MemQLEngine) []string {
	t.Helper()
	ids := []string{}
	require.NoError(t, e.database().NewRaw(`SELECT user_id FROM account_required_list ORDER BY user_id`).Scan(context.Background(), &ids))
	return ids
}

// dayOneListedAt is when the day-one list was recorded, nil before it is.
func dayOneListedAt(t *testing.T, e *MemQLEngine) *time.Time {
	t.Helper()
	var at sql.NullTime
	require.NoError(t, e.database().QueryRowContext(context.Background(), `SELECT listed_at FROM account_required_state WHERE id`).Scan(&at))
	if !at.Valid {
		return nil
	}
	return &at.Time
}

func accountlessPeople(t *testing.T, e *MemQLEngine) []AccountlessPerson {
	t.Helper()
	people, err := e.AccountlessPeople(context.Background())
	require.NoError(t, err)
	return people
}

func accountlessIDs(people []AccountlessPerson) []string {
	ids := make([]string, 0, len(people))
	for _, person := range people {
		ids = append(ids, person.ID)
	}
	return ids
}

// seedInactivePerson stores a user row whose person is not active.
func seedInactivePerson(t *testing.T, e *MemQLEngine, id string, role auth.Role) {
	t.Helper()
	seedAuthorityFixture(t, e, conceptIdentityUser, id, map[string]any{
		"displayName": id, "primaryEmail": id + "@example.test", "role": string(role), "active": false,
	})
}

// plantGroup stores a group row directly. account "" stores no accountId.
func plantGroup(t *testing.T, e *MemQLEngine, id, kind, account, status string) {
	t.Helper()
	payload := map[string]any{"ownerUserId": "", "name": id, "kind": kind, "status": status}
	if account != "" {
		payload["accountId"] = account
	}
	seedAuthorityFixture(t, e, conceptIdentityGroup, id, payload)
}

// plantMembership stores one membership row directly, at its derived id and
// in the shape the engine writes one.
func plantMembership(t *testing.T, e *MemQLEngine, groupID, userID, status string) {
	t.Helper()
	seedAuthorityFixture(t, e, conceptIdentityGroupMembership, groupID+"-"+userID, map[string]any{
		"groupId": conceptIdentityGroup + ":" + groupID, "userId": conceptIdentityUser + ":" + userID,
		"ownerUserId": "", "origin": "added", "status": status, "addedBy": "client-owner",
	})
}

// The day-one list is everybody in no account on the day the pass runs, and
// nobody else. Recording it writes no graph row when nobody's role names their
// account: the list is a record, not a placement.
func TestThePassListsThePeopleInNoAccountAndPlacesNobodyElse(t *testing.T) {
	e, _ := accountRequiredFixture(t)
	seedPrincipal(t, e, "dev", auth.RoleDeveloper) // primary staff, in no account
	seedPrincipal(t, e, "w", auth.RoleWriter)      // in nothing
	seedInactivePerson(t, e, "gone", auth.RoleWriter)
	seedPrincipal(t, e, auth.RoleTestUserPrefix+"x", auth.Role("viewer")) // a role test's persona, in nothing
	require.Equal(t, auth.AccountViewer, boundaryState(t, e, "client").inAccount("member"), "precondition: member is a viewer placed in client")
	installAccountRequiredCatalog(t, nil)
	require.Nil(t, dayOneListedAt(t, e), "precondition: the list is not recorded")
	versions := allRowVersions(t, e)

	require.True(t, runAccountRequiredPass(t, e))

	require.Equal(t, []string{"stranger", "w"}, dayOneList(t, e), "exactly the writer and the viewer who are in no account")
	require.NotNil(t, dayOneListedAt(t, e))
	require.Equal(t, versions, allRowVersions(t, e), "no membership, nor any other row, was written for anybody")
}

// membershipEvents counts the graph events published for membership rows on
// e's own bus, by row id.
func membershipEvents(t *testing.T, e *MemQLEngine) func() map[string]int {
	t.Helper()
	bus := events.NewBus()
	e.SetEventBus(bus)
	t.Cleanup(bus.Close)
	var mu sync.Mutex
	seen := map[string]int{}
	// "#", not "*": a graph write's topic carries its concept as a fourth
	// segment, and "*" matches exactly one.
	t.Cleanup(bus.Subscribe("graph.node.#", func(ev events.Event) {
		if !strings.HasSuffix(ev.Topic, conceptIdentityGroupMembership) {
			return
		}
		mu.Lock()
		defer mu.Unlock()
		seen[BareShortId(stringFromAny(ev.Payload["id"]))]++
	}))
	return func() map[string]int {
		mu.Lock()
		defer mu.Unlock()
		out := map[string]int{}
		for id, n := range seen {
			out[id] = n
		}
		return out
	}
}

// A person whose stored role is scoped to a client account is placed in it:
// a Viewer place the engine writes, with no role of its own, which is the
// place an invitation into a client's group gives. They are then in an
// account, so they are not listed. The place is announced like any other
// membership written by account access management.
func TestAPersonWhoseRoleNamesTheirAccountIsPlacedInIt(t *testing.T) {
	e, _ := accountRequiredFixture(t)
	seedPrincipal(t, e, "scoped", auth.Role("client-lead"))
	installAccountRequiredCatalog(t, map[string]string{"client-lead": "client"})
	require.False(t, auth.IsClusterOperator(auth.Role("client-lead")), "fixture: a scoped role is not primary staff, whatever its rank")
	_, found := membershipPayload(t, e, "acct-client", "scoped")
	require.False(t, found, "precondition: no membership row")
	announced := membershipEvents(t, e)

	require.True(t, runAccountRequiredPass(t, e))

	require.Eventually(t, func() bool { return announced()["acct-client-scoped"] == 1 }, 10*time.Second, 10*time.Millisecond,
		"the place was not announced: %v", announced())
	p, found := membershipPayload(t, e, "acct-client", "scoped")
	require.True(t, found)
	require.Equal(t, "active", p["status"])
	require.Equal(t, "added", p["origin"])
	require.NotContains(t, p, "organizationRole", "the place carries no role, so it reads as Viewer")
	require.Empty(t, stringFromAny(p["addedBy"]), "the engine placed them; no person did")
	require.NotContains(t, p, "clientApprovedBy")
	require.Equal(t, auth.AccountViewer, boundaryState(t, e, "client").inAccount("scoped"))
	require.Equal(t, auth.AccountViewer, e.clientAccountRoles(context.Background(), "scoped")["client"], "the resolver reads the place from rows")
	require.Equal(t, []string{"stranger"}, dayOneList(t, e), "the person placed is not listed")
}

// A place is a change of the account's people, so the pass advances the
// account's access revision, as step 1's pass and the owner's placement do
// (Task FX1): an Accounts screen opened before the pass must read the account
// again before it saves, or it would write over the new place. An account the
// pass placed nobody in keeps its revision, and nothing else about the account
// row changes.
func TestAPlaceByRoleAdvancesTheAccountsRevision(t *testing.T) {
	e, _ := accountRequiredFixture(t)
	seedPrincipal(t, e, "scoped", auth.Role("client-lead"))
	installAccountRequiredCatalog(t, map[string]string{"client-lead": "client"})
	clientBefore, otherBefore := accessRevisionOf(t, e, "client"), accessRevisionOf(t, e, "other")
	accountBefore := storedVersionOf(t, e, conceptAccount, "client")

	require.True(t, runAccountRequiredPass(t, e))

	require.NotEqual(t, clientBefore, accessRevisionOf(t, e, "client"), "the account the pass placed somebody in")
	require.Equal(t, otherBefore, accessRevisionOf(t, e, "other"), "an account the pass placed nobody in")
	accountAfter := storedVersionOf(t, e, conceptAccount, "client")
	delete(accountBefore, "accessRevision")
	delete(accountAfter, "accessRevision")
	require.Equal(t, accountBefore, accountAfter, "the revision is all that changed on the account's row")
	_, err := hierarchyCall(t, e, "client-owner", clientOwnerRole, "client", map[string]any{
		"revision": clientBefore, "operation": "members", "userIds": []string{"scoped"}, "remove": true,
	})
	require.ErrorContains(t, err, "account_access_changed", "a screen opened before the pass saved over the place it wrote")
	require.Equal(t, auth.AccountViewer, boundaryState(t, e, "client").inAccount("scoped"))
}

// Two accounts the pass places people in without advancing their revision,
// because appending their row would do more than advance it, and no screen
// can save over either: an account whose row names no owner (the store would
// make the one active owner-role person its owner, an owner change a place
// never makes), and one whose owner is no longer an active person (the store
// refuses the row, which would stop the pass every time). Account access
// management refuses every change of both accounts' people, whatever revision
// it is handed. The people are placed all the same, and the pass finishes.
func TestAPlaceByRoleInAnAccountWithNoActiveOwnerLeavesItsRowAlone(t *testing.T) {
	e, _ := accountRequiredFixture(t)
	seedAuthorityFixture(t, e, conceptAccount, "orphan", map[string]any{"name": "Orphan", "status": "active", "domainStatus": "unverified"})
	seedGroup(t, e, "acct-orphan", "Orphan", "account", "orphan")
	seedInactivePerson(t, e, "gone-owner", auth.Role("viewer"))
	seedAuthorityFixture(t, e, conceptAccount, "stuck", map[string]any{"name": "Stuck", "status": "active", "domainStatus": "unverified", "ownerUserId": conceptIdentityUser + ":gone-owner"})
	seedGroup(t, e, "acct-stuck", "Stuck", "account", "stuck")
	seedPrincipal(t, e, "orphaned", auth.Role("orphan-lead"))
	seedPrincipal(t, e, "stuck-person", auth.Role("stuck-lead"))
	installAccountRequiredCatalog(t, map[string]string{"orphan-lead": "orphan", "stuck-lead": "stuck"})
	orphan, stuck := storedVersionOf(t, e, conceptAccount, "orphan"), storedVersionOf(t, e, conceptAccount, "stuck")

	require.True(t, runAccountRequiredPass(t, e))

	require.Equal(t, orphan, storedVersionOf(t, e, conceptAccount, "orphan"), "the ownerless account's row was written")
	require.Equal(t, stuck, storedVersionOf(t, e, conceptAccount, "stuck"), "the account of an inactive owner was written")
	for account, person := range map[string]string{"orphan": "orphaned", "stuck": "stuck-person"} {
		p, found := membershipPayload(t, e, "acct-"+account, person)
		require.True(t, found, "%s was not placed in %s", person, account)
		require.Equal(t, "active", p["status"])
	}
	require.Equal(t, []string{"stranger"}, dayOneList(t, e))
}

// A role names an account only while that account's own group stands: the
// group is made with the account and archived with it. A role scoped to an
// archived account, to one that does not exist, or to an account whose group
// has not been made places its holder nowhere, so they are in no account and
// listed, and nothing is written for them.
func TestAPersonWhoseRoleNamesAnAccountThatIsGoneIsListed(t *testing.T) {
	e, _ := accountRequiredFixture(t)
	seedAuthorityFixture(t, e, conceptAccount, "gone", map[string]any{"name": "Gone", "status": "archived", "ownerUserId": "client-owner", "domainStatus": "unverified"})
	plantGroup(t, e, "acct-gone", "account", "gone", "archived")
	seedAuthorityFixture(t, e, conceptAccount, "ungrouped", map[string]any{"name": "Ungrouped", "status": "active", "ownerUserId": "client-owner", "domainStatus": "unverified"})
	seedPrincipal(t, e, "orphan", auth.Role("gone-lead"))
	seedPrincipal(t, e, "lost", auth.Role("lost-lead"))
	seedPrincipal(t, e, "early", auth.Role("ungrouped-lead"))
	installAccountRequiredCatalog(t, map[string]string{"gone-lead": "gone", "lost-lead": "nowhere", "ungrouped-lead": "ungrouped"})
	versions := allRowVersions(t, e)

	require.True(t, runAccountRequiredPass(t, e))

	require.Equal(t, []string{"early", "lost", "orphan", "stranger"}, dayOneList(t, e))
	require.Equal(t, versions, allRowVersions(t, e), "nobody was placed in an account that is gone or has no group")
}

// The pass puts nobody back and nobody into the primary account. A person an
// account removed stays removed: that is the account's decision, and their
// role still names the account, so they are not listed either. An account
// that is archived while its group still stands (its cascade has not run)
// places nobody. And a role scoped to the primary account is that person's
// account by rule, as primary staff are in it by rule: nothing lands in the
// primary account by itself, because its membership opens its shared rows.
func TestThePassPutsNobodyBackAndNobodyIntoThePrimaryAccount(t *testing.T) {
	e, _ := accountRequiredFixture(t)
	seedPrincipal(t, e, "removed", auth.Role("client-lead"))
	plantClientMembership(t, e, "removed", "removed", "viewer")
	seedAuthorityFixture(t, e, conceptAccount, "stale", map[string]any{"name": "Stale", "status": "archived", "ownerUserId": "client-owner", "domainStatus": "unverified"})
	plantGroup(t, e, "acct-stale", "account", "stale", "active")
	seedPrincipal(t, e, "stale-person", auth.Role("stale-lead"))
	plantGroup(t, e, "acct-self", "account", "self", "active")
	seedPrincipal(t, e, "own-staff", auth.Role("self-lead"))
	installAccountRequiredCatalog(t, map[string]string{"client-lead": "client", "stale-lead": "stale", "self-lead": "self"})
	versions := allRowVersions(t, e)

	require.True(t, runAccountRequiredPass(t, e))

	require.Equal(t, versions, allRowVersions(t, e), "the pass wrote a place")
	p, _ := membershipPayload(t, e, "acct-client", "removed")
	require.Equal(t, "removed", p["status"], "the account's removal stands")
	require.Equal(t, []string{"stranger"}, dayOneList(t, e))
}

// The pass runs once per installation. A person in no account, or one whose
// role names their account, who arrives after it has run is not on the day-one
// list and is not placed by it: neither the pass nor its locked half, on any
// node, writes anything again.
func TestTheAccountRequiredPassRunsOnce(t *testing.T) {
	e, _ := accountRequiredFixture(t)
	seedPrincipal(t, e, "w", auth.RoleWriter)
	installAccountRequiredCatalog(t, map[string]string{"client-lead": "client"})
	require.True(t, runAccountRequiredPass(t, e))
	recordedAt := dayOneListedAt(t, e)
	require.NotNil(t, recordedAt)

	seedPrincipal(t, e, "late", auth.RoleWriter)
	seedPrincipal(t, e, "late-scoped", auth.Role("client-lead"))
	versions := allRowVersions(t, e)

	require.True(t, runAccountRequiredPass(t, e))
	// The locked half on its own: a node that read "not recorded" just before
	// another node committed the list reads it again under the locks.
	done, err := e.recordAccountRequiredList(context.Background(), e.database())
	require.NoError(t, err)
	require.True(t, done)

	require.Equal(t, versions, allRowVersions(t, e), "a second call wrote a row")
	require.Equal(t, []string{"stranger", "w"}, dayOneList(t, e), "a second call listed somebody")
	require.True(t, recordedAt.Equal(*dayOneListedAt(t, e)), "a second call recorded the list again")
	_, found := membershipPayload(t, e, "acct-client", "late-scoped")
	require.False(t, found, "a second call placed somebody")
}

// The places, the list and the record commit together or not at all, and a
// pass that did not commit announces nothing. The failure here comes after
// the places are written: the record of the list is refused, so a place
// committed or announced on its own would be seen.
func TestAPassThatFailsHalfWayRecordsNothing(t *testing.T) {
	e, _ := accountRequiredFixture(t)
	seedPrincipal(t, e, "scoped", auth.Role("client-lead"))
	installAccountRequiredCatalog(t, map[string]string{"client-lead": "client"})
	announced := membershipEvents(t, e)
	ctx := context.Background()
	_, err := e.database().ExecContext(ctx, `ALTER TABLE account_required_state ADD CONSTRAINT account_required_test_refusal CHECK (listed_at IS NULL)`)
	require.NoError(t, err)
	versions := allRowVersions(t, e)

	done, err := e.RunAccountRequiredPass(ctx)
	require.Error(t, err)
	require.False(t, done)

	require.Equal(t, versions, allRowVersions(t, e), "a place written by a pass that failed survived it")
	require.Empty(t, dayOneList(t, e), "the list of a pass that failed survived it")
	require.Nil(t, dayOneListedAt(t, e))
	time.Sleep(100 * time.Millisecond) // the bus delivers on goroutines
	require.Empty(t, announced(), "a pass that did not commit announced a place")

	_, err = e.database().ExecContext(ctx, `ALTER TABLE account_required_state DROP CONSTRAINT account_required_test_refusal`)
	require.NoError(t, err)
	require.True(t, runAccountRequiredPass(t, e))
	require.Equal(t, auth.AccountViewer, boundaryState(t, e, "client").inAccount("scoped"))
	require.Equal(t, []string{"stranger"}, dayOneList(t, e))
}

// A row at a person's derived place that names somebody else (left by a write
// around the engine) is never written over: the store refuses the place, so
// the pass fails naming the account, writes nothing, and stays not done until
// the row is repaired.
func TestARowAtAPersonsPlaceThatNamesSomebodyElseStopsThePass(t *testing.T) {
	e, _ := accountRequiredFixture(t)
	seedPrincipal(t, e, "scoped", auth.Role("client-lead"))
	seedAuthorityFixture(t, e, conceptIdentityGroupMembership, "acct-client-scoped", map[string]any{
		"groupId": conceptIdentityGroup + ":acct-client", "userId": conceptIdentityUser + ":stranger",
		"ownerUserId": "", "origin": "added", "status": "removed", "addedBy": "client-owner",
	})
	installAccountRequiredCatalog(t, map[string]string{"client-lead": "client"})
	versions := allRowVersions(t, e)

	done, err := e.RunAccountRequiredPass(context.Background())
	require.ErrorContains(t, err, "account client")
	require.ErrorContains(t, err, "account_membership_immutable")
	require.False(t, done)
	require.Equal(t, versions, allRowVersions(t, e))
	require.Empty(t, dayOneList(t, e))
	require.Nil(t, dayOneListedAt(t, e))
}

// Two nodes running the pass at once record one list and place each person
// once. What one of them recorded is read from rows on the other.
func TestTwoNodesRecordOneList(t *testing.T) {
	e, other := accountRequiredFixture(t)
	seedPrincipal(t, e, "w", auth.RoleWriter)
	seedPrincipal(t, e, "scoped", auth.Role("client-lead"))
	installAccountRequiredCatalog(t, map[string]string{"client-lead": "client"})

	start := make(chan struct{})
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, eng := range []*MemQLEngine{e, other} {
		wg.Add(1)
		go func(eng *MemQLEngine) {
			defer wg.Done()
			<-start
			_, err := eng.RunAccountRequiredPass(context.Background())
			errs <- err
		}(eng)
	}
	close(start)
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}

	require.True(t, runAccountRequiredPass(t, e))
	require.True(t, runAccountRequiredPass(t, other))
	require.Equal(t, []string{"stranger", "w"}, dayOneList(t, e))
	require.Equal(t, 1, boundaryMembershipVersions(t, e, "acct-client", "scoped"), "the person was placed twice")
	listed, recorded, err := other.dayOneListed(context.Background(), "w")
	require.NoError(t, err)
	require.True(t, recorded)
	require.True(t, listed)
}

// While another node holds the pass's lock, the pass answers "not done" at
// once, writes nothing, and does not queue behind the account authority lock.
func TestAPassThatFindsItsLockTakenAnswersNotDone(t *testing.T) {
	e, other := accountRequiredFixture(t)
	seedPrincipal(t, e, "w", auth.RoleWriter)
	installAccountRequiredCatalog(t, nil)
	ctx := context.Background()
	holder, err := other.database().BeginTx(ctx, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = holder.Rollback() })
	var locked bool
	require.NoError(t, holder.QueryRowContext(ctx, accountRequiredPassLock).Scan(&locked))
	require.True(t, locked, "precondition: the other node holds the pass's lock")

	done, err := e.RunAccountRequiredPass(ctx)
	require.NoError(t, err)
	require.False(t, done)
	require.Empty(t, dayOneList(t, e))
	require.Nil(t, dayOneListedAt(t, e))

	require.NoError(t, holder.Rollback())
	require.True(t, runAccountRequiredPass(t, e))
	require.Equal(t, []string{"stranger", "w"}, dayOneList(t, e))
}

// Without a role catalog a role scoped to an account cannot be told from an
// unscoped one, so the pass writes nothing and answers "not done" until the
// catalog is installed, and the live list is refused rather than answered
// wrong.
func TestThePassWaitsForTheRoleCatalog(t *testing.T) {
	e, _ := accountRequiredFixture(t)
	seedPrincipal(t, e, "w", auth.RoleWriter)
	previous := auth.InstalledCapabilityCatalog()
	auth.SetCapabilityCatalog(nil)
	t.Cleanup(func() { auth.SetCapabilityCatalog(previous) })
	versions := allRowVersions(t, e)

	done, err := e.RunAccountRequiredPass(context.Background())
	require.NoError(t, err)
	require.False(t, done)
	require.Empty(t, dayOneList(t, e))
	require.Nil(t, dayOneListedAt(t, e))
	require.Equal(t, versions, allRowVersions(t, e))
	_, err = e.AccountlessPeople(context.Background())
	require.Error(t, err, "the people in no account were answered without the catalog that tells a scoped role apart")

	installAccountRequiredCatalog(t, nil)
	require.True(t, runAccountRequiredPass(t, e))
	require.Equal(t, []string{"stranger", "w"}, dayOneList(t, e))
}

// A cluster whose primary account row does not exist yet (the seed has not
// run) is waited for: nothing is recorded, and the pass runs once it exists.
func TestThePassWaitsForThePrimaryAccount(t *testing.T) {
	e, _, _ := hierarchyOnTwoEngines(t)
	withAccountRequiredTables(t, e)
	seedPrincipal(t, e, "w", auth.RoleWriter)
	installAccountRequiredCatalog(t, nil)
	versions := allRowVersions(t, e)

	done, err := e.RunAccountRequiredPass(context.Background())
	require.NoError(t, err)
	require.False(t, done)
	require.Empty(t, dayOneList(t, e))
	require.Nil(t, dayOneListedAt(t, e))
	require.Equal(t, versions, allRowVersions(t, e))

	seedSelfAccount(t, e, "primary-owner")
	require.True(t, runAccountRequiredPass(t, e))
	require.Equal(t, []string{"stranger", "w"}, dayOneList(t, e))
}

// One line says what the pass did, in counts: an operator reading the logs
// learns how much was recorded without the log carrying anybody's name.
func TestThePassSaysWhatItDidInCounts(t *testing.T) {
	e, _ := accountRequiredFixture(t)
	seedPrincipal(t, e, "w", auth.RoleWriter)
	seedPrincipal(t, e, "scoped", auth.Role("client-lead"))
	installAccountRequiredCatalog(t, map[string]string{"client-lead": "client"})
	var logs bytes.Buffer
	previous := e.Logger
	e.Logger = slog.New(slog.NewJSONHandler(&logs, nil))
	t.Cleanup(func() { e.Logger = previous })

	require.True(t, runAccountRequiredPass(t, e))

	var said map[string]any
	found := 0
	for _, line := range bytes.Split(bytes.TrimSpace(logs.Bytes()), []byte("\n")) {
		var entry map[string]any
		if json.Unmarshal(line, &entry) == nil && entry["msg"] == "required accounts: the day-one list is recorded" {
			said = entry
			found++
		}
	}
	require.Equal(t, 1, found, "one line for the pass: %s", logs.String())
	require.EqualValues(t, 2, said["peopleInNoAccount"])
	require.EqualValues(t, 1, said["peoplePlacedByTheirRole"])
	for _, name := range []string{"w", "scoped", "stranger", "client"} {
		require.NotContains(t, logs.String(), `"`+name+`"`, "the line carries counts, never who or where")
	}

	logs.Reset()
	require.True(t, runAccountRequiredPass(t, e))
	// And the locked half, which a node reaches when another node recorded the
	// list between its first look and its locks.
	done, err := e.recordAccountRequiredList(context.Background(), e.database())
	require.NoError(t, err)
	require.True(t, done)
	require.NotContains(t, logs.String(), "the day-one list is recorded", "a pass already done says nothing")
}

// accountlessFrom is the one definition of "in no account", and for anybody
// their memberships alone decide it must give the answer the read a call
// makes gives: membershipsFor naming no account. Every shape a membership and
// its group take is planted, for people whom only their memberships place,
// and the people whom something else decides are never listed.
func TestTheListAgreesWithWhatACallReads(t *testing.T) {
	e, _ := accountRequiredFixture(t)
	plantGroup(t, e, "crew", "custom", "client", "active")
	plantGroup(t, e, "club", "custom", "", "active")
	plantGroup(t, e, "old", "custom", "other", "archived")
	for _, person := range []string{"own-group", "custom-tied", "custom-free", "archived-group", "removed", "bare", "missing-group", "newest-removed", "group-flipped", "padded", "nothing"} {
		seedPrincipal(t, e, person, auth.RoleWriter)
	}
	plantMembership(t, e, "acct-client", "own-group", "active")
	plantMembership(t, e, "crew", "custom-tied", "active")
	plantMembership(t, e, "club", "custom-free", "active")
	plantMembership(t, e, "old", "archived-group", "active")
	plantMembership(t, e, "acct-other", "removed", "removed")
	plantMembership(t, e, "ghost", "missing-group", "active")
	// References stored bare, as rows written before they were canonical.
	seedAuthorityFixture(t, e, conceptIdentityGroupMembership, "acct-other-bare", map[string]any{
		"groupId": "acct-other", "userId": "bare", "ownerUserId": "", "origin": "added", "status": "active",
	})
	// A status read with its surrounding space trimmed, as the membership read trims it.
	seedAuthorityFixture(t, e, conceptIdentityGroupMembership, "acct-other-padded", map[string]any{
		"groupId": conceptIdentityGroup + ":acct-other", "userId": conceptIdentityUser + ":padded", "ownerUserId": "", "origin": "added", "status": " active ",
	})
	// The newest version decides, for a membership and for its group.
	plantMembership(t, e, "acct-other", "newest-removed", "active")
	plantGroup(t, e, "flip", "custom", "other", "active")
	plantMembership(t, e, "flip", "group-flipped", "active")
	betweenMembershipWrites()
	plantMembership(t, e, "acct-other", "newest-removed", "removed")
	plantGroup(t, e, "flip", "custom", "other", "archived")
	// People something other than their memberships decides about.
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	seedInactivePerson(t, e, "gone", auth.RoleWriter)
	seedPrincipal(t, e, auth.RoleTestUserPrefix+"x", auth.RoleWriter)
	seedPrincipal(t, e, "scoped", auth.Role("client-lead"))
	installAccountRequiredCatalog(t, map[string]string{"client-lead": "client"})

	s := boundaryState(t, e, "self")
	listed := map[string]bool{}
	for _, id := range accountlessFrom(s) {
		listed[id] = true
	}
	ctx := context.Background()
	judged := 0
	for uid, row := range s.users {
		p := accountRowPayload(row)
		role := auth.Role(stringFromAny(p["role"]))
		if !activeAuthorityUser(p) || auth.IsRoleTestUser(uid) || auth.IsClusterOperator(role) || auth.RoleAccountScope(role) != "" {
			require.False(t, listed[uid], "%s is decided by something other than their memberships and is never listed", uid)
			continue
		}
		judged++
		none := len(e.membershipsFor(ctx, uid).accountIds) == 0
		require.Equal(t, none, listed[uid], "%s: the membership read says in no account = %v", uid, none)
		require.Equal(t, none, len(e.membershipsFor(ctx, conceptIdentityUser+":"+uid).accountIds) == 0, "%s, read in the canonical spelling", uid)
	}
	require.GreaterOrEqual(t, judged, 15, "the comparison ran over the people planted for it")
	// The answer for each shape, so the agreement is not an agreement about nothing.
	for person, want := range map[string]bool{
		"own-group": false, "custom-tied": false, "bare": false, "padded": false, "member": false, "client-owner": false,
		"custom-free": true, "archived-group": true, "removed": true, "missing-group": true, "newest-removed": true,
		"group-flipped": true, "nothing": true, "stranger": true,
		"dev": false, "gone": false, auth.RoleTestUserPrefix + "x": false, "scoped": false, "primary-owner": false,
	} {
		require.Equal(t, want, listed[person], "%s listed", person)
	}
}

// AccountlessPeople is the list as it is now, the day-one record beside each
// person. A person placed leaves it and stays on the day-one list, which is
// the record of that day; a person who arrived since is on it, not listed.
func TestThePeopleListFollowsPlacement(t *testing.T) {
	e, _ := accountRequiredFixture(t)
	seedPrincipal(t, e, "w", auth.RoleWriter)
	installAccountRequiredCatalog(t, nil)
	require.True(t, runAccountRequiredPass(t, e))
	require.Equal(t, []AccountlessPerson{
		{ID: "stranger", Name: "stranger", Email: "stranger@example.test", Role: "viewer", Listed: true},
		{ID: "w", Name: "w", Email: "w@example.test", Role: "writer", Listed: true},
	}, accountlessPeople(t, e))

	revision := stringFromAny(accountRowPayload(boundaryState(t, e, "client").account)["accessRevision"])
	_, err := hierarchyCall(t, e, "primary-owner", auth.RoleOwner, "client", map[string]any{
		"operation": "members", "userIds": []string{"w"}, "role": "member", "revision": revision,
	})
	require.NoError(t, err)

	require.Equal(t, []string{"stranger"}, accountlessIDs(accountlessPeople(t, e)), "a placed person left the list")
	listed, recorded, err := e.dayOneListed(context.Background(), "w")
	require.NoError(t, err)
	require.True(t, recorded)
	require.True(t, listed, "the day-one row stays")
	require.Equal(t, []string{"stranger", "w"}, dayOneList(t, e))

	seedPrincipal(t, e, "late", auth.RoleWriter)
	people := accountlessPeople(t, e)
	require.Equal(t, []string{"late", "stranger"}, accountlessIDs(people))
	require.False(t, people[0].Listed, "a person who arrived after the day is not on the day-one list")
	require.True(t, people[1].Listed)
}

// The people in no account come sorted by name, then by id: the order the
// owner reads them in, the same on every read.
func TestThePeopleInNoAccountAreSortedByNameThenId(t *testing.T) {
	e, _ := accountRequiredFixture(t)
	person := func(id, name string) {
		seedAuthorityFixture(t, e, conceptIdentityUser, id, map[string]any{"displayName": name, "primaryEmail": id + "@example.test", "role": "writer", "active": true})
	}
	person("b-same", "Same")
	person("a-same", "Same")
	person("zed", "Aaron")
	installAccountRequiredCatalog(t, nil)

	people := accountlessPeople(t, e)
	require.Equal(t, []string{"zed", "a-same", "b-same", "stranger"}, accountlessIDs(people))
	for _, p := range people {
		require.False(t, p.Listed, "%s: nothing is listed before the pass has run", p.ID)
	}
	require.Equal(t, AccountlessPerson{ID: "zed", Name: "Aaron", Email: "zed@example.test", Role: "writer"}, people[0])
	encoded, err := json.Marshal(people[0])
	require.NoError(t, err)
	require.JSONEq(t, `{"id": "zed", "name": "Aaron", "email": "zed@example.test", "role": "writer", "listed": false}`, string(encoded),
		"a person encodes as the row the cluster's owner reads")
}

// dayOneListed answers from rows, on any replica, in either spelling of a
// person's id, and once per person per request. Before the list is recorded
// it is not recorded; on a database the migration has not reached it has
// never been recorded either, which is a fact and not a failed read.
func TestTheDayOneListIsReadPerPersonOnEveryReplicaAndHeldForTheRequest(t *testing.T) {
	e, other := accountRequiredFixture(t)
	seedPrincipal(t, e, "w", auth.RoleWriter)
	installAccountRequiredCatalog(t, nil)
	ctx := context.Background()
	listed, recorded, err := e.dayOneListed(ctx, "w")
	require.NoError(t, err)
	require.False(t, recorded)
	require.False(t, listed)

	require.True(t, runAccountRequiredPass(t, e))

	for _, c := range []struct {
		user   string
		listed bool
	}{{"w", true}, {conceptIdentityUser + ":w", true}, {"stranger", true}, {"primary-owner", false}, {"member", false}} {
		listed, recorded, err := other.dayOneListed(ctx, c.user)
		require.NoError(t, err, c.user)
		require.True(t, recorded, c.user)
		require.Equal(t, c.listed, listed, c.user)
	}

	request := contextWithAccountScopeMemo(ctx, e)
	listed, recorded, err = e.dayOneListed(request, "w")
	require.NoError(t, err)
	require.True(t, listed && recorded)
	applyAccountRequiredMigration(t, e, "down")
	listed, recorded, err = e.dayOneListed(request, "w")
	require.NoError(t, err)
	require.True(t, listed && recorded, "the request read the list a second time")

	listed, recorded, err = e.dayOneListed(ctx, "w")
	require.NoError(t, err, "a database the migration has not reached is not a failed read")
	require.False(t, recorded)
	require.False(t, listed)
}

// A read of the list that fails is an error, never "not listed": the caller
// that asks has to tell the two apart.
func TestADayOneListReadThatFailsIsAnError(t *testing.T) {
	e, _ := accountRequiredFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err := e.dayOneListed(ctx, "stranger")
	require.Error(t, err)
}
