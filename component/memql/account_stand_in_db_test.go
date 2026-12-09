package memql

// The primary owner stands in for a client account that primary staff below
// the owner create (client approval design, step 1, Task A2). See
// account_stand_in.go for the rule and why each half exists.

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

// standInFixture is one isolated graph (the single-owner invariant needs it)
// holding the primary owner, a developer and two admins. named decides whether
// the primary account names its owner: databases that name no owner on self
// keep today's behaviour, and several tests below are about exactly that.
func standInFixture(t *testing.T, named bool) *MemQLEngine {
	t.Helper()
	e := hierarchyTestEngine(t)
	seedPrincipal(t, e, "primary-owner", auth.RoleOwner)
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	seedPrincipal(t, e, "adm", auth.RoleAdmin)
	seedPrincipal(t, e, "adm2", auth.RoleAdmin)
	if named {
		seedAccountOwnedBy(t, e, "primary-owner", auth.RoleOwner, "self", "Primary")
	}
	return e
}

func standInCreate(t *testing.T, e *MemQLEngine, user string, role auth.Role, id, name string) {
	t.Helper()
	runMutation(t, rankActorCtx(user, role), e, "createClientAccount", map[string]any{"accountId": id, "name": name})
}

func storedAccountOwner(t *testing.T, e *MemQLEngine, id string) string {
	t.Helper()
	row, found, err := authorityRow(context.Background(), e.database(), conceptAccount, id)
	require.NoError(t, err)
	require.True(t, found, "account %s was not stored", id)
	return BareShortId(stringFromAny(accountRowPayload(row)["ownerUserId"]))
}

func membershipVersions(t *testing.T, e *MemQLEngine, id string) []memorynodes.MemoryNode {
	t.Helper()
	var rows []memorynodes.MemoryNode
	require.NoError(t, e.database().NewSelect().Model(&rows).
		Where("concept = ?", conceptIdentityGroupMembership).
		Where("id IN (?)", bun.In([]string{id, conceptIdentityGroupMembership + ":" + id})).
		OrderExpr(`"createdAt" DESC`).Scan(context.Background()))
	return rows
}

func TestADeveloperCreatesAClientAccountAndTheOwnerStandsIn(t *testing.T) {
	e := standInFixture(t, true)
	standInCreate(t, e, "dev", auth.RoleDeveloper, "acme", "Acme")
	require.Equal(t, "primary-owner", storedAccountOwner(t, e, "acme"),
		"an account a developer creates belongs to the primary owner")
}

func TestTheCreatorIsADeveloperOfTheAccount(t *testing.T) {
	e := standInFixture(t, true)
	standInCreate(t, e, "dev", auth.RoleDeveloper, "acme", "Acme")
	// In a running cluster ensureAccountGroup writes the group right after
	// the account; this engine runs no automations, so the test writes it.
	seedGroup(t, e, "acct-acme", "Acme", "account", "acme")

	rows := membershipVersions(t, e, "acct-acme-dev")
	require.Len(t, rows, 1, "the creator gets exactly one membership version")
	p := accountRowPayload(rows[0])
	require.Equal(t, "active", p["status"])
	require.Equal(t, membershipOriginCreator, p["origin"])
	require.Equal(t, "developer", p["organizationRole"])
	require.Empty(t, stringFromAny(p["addedBy"]), "the engine wrote the place, not a person")
	require.Equal(t, auth.AccountDeveloper, e.clientAccountRoles(context.Background(), "dev")["acme"])

	// A second call writes nothing.
	require.NoError(t, e.placeAccountCreator(context.Background(), "acme", "dev"))
	require.Len(t, membershipVersions(t, e, "acct-acme-dev"), 1, "a second placement must write nothing")
}

func TestARemovedCreatorIsNotPlacedAgain(t *testing.T) {
	e := standInFixture(t, true)
	standInCreate(t, e, "dev", auth.RoleDeveloper, "acme", "Acme")
	seedGroup(t, e, "acct-acme", "Acme", "account", "acme")
	_, err := hierarchyCall(t, e, "primary-owner", auth.RoleOwner, "acme", map[string]any{"revision": "", "operation": "members", "userIds": []string{"dev"}, "remove": true})
	require.NoError(t, err)
	before := len(membershipVersions(t, e, "acct-acme-dev"))

	require.NoError(t, e.placeAccountCreator(context.Background(), "acme", "dev"))
	rows := membershipVersions(t, e, "acct-acme-dev")
	require.Len(t, rows, before, "a creator the owner removed must not be put back")
	require.Equal(t, "removed", accountRowPayload(rows[0])["status"])
	require.NotContains(t, e.clientAccountRoles(context.Background(), "dev"), "acme")
}

func TestTheOwnerCreatingAClientAccountOwnsItAndGetsNoCreatorRow(t *testing.T) {
	e := standInFixture(t, true)
	standInCreate(t, e, "primary-owner", auth.RoleOwner, "mine", "Mine")
	require.Equal(t, "primary-owner", storedAccountOwner(t, e, "mine"))
	require.Empty(t, membershipVersions(t, e, "acct-mine-primary-owner"))
}

func TestWithNoNamedPrimaryOwnerTheCreatorKeepsTheAccount(t *testing.T) {
	e := standInFixture(t, false)
	standInCreate(t, e, "dev", auth.RoleDeveloper, "acme", "Acme")
	require.Equal(t, "dev", storedAccountOwner(t, e, "acme"),
		"with no owner named on self the creator keeps the account, as every other harness relies on")
	require.Empty(t, membershipVersions(t, e, "acct-acme-dev"))
}

func TestAnAccountUpdateDoesNotMoveItsOwner(t *testing.T) {
	e := standInFixture(t, true)
	seedAccountOwnedBy(t, e, "dev", auth.RoleDeveloper, "devco", "Dev Co")
	_, err := e.Execute(rankActorCtx("dev", auth.RoleDeveloper), `mutation updateClientAccount(accountId: "devco", name: "Renamed")`)
	require.NoError(t, err)
	require.Equal(t, "dev", storedAccountOwner(t, e, "devco"))
}

func TestAnAdminStillReadsAndEditsTheAccountTheyCreated(t *testing.T) {
	e := standInFixture(t, true)
	standInCreate(t, e, "adm", auth.RoleAdmin, "admco", "Adm Co")
	require.Equal(t, "primary-owner", storedAccountOwner(t, e, "admco"))
	seedGroup(t, e, "acct-admco", "Adm Co", "account", "admco")

	require.True(t, accountsVisibleTo(t, e, "adm", auth.RoleAdmin)["admco"], "the admin lost the account they created")
	_, err := e.Execute(rankActorCtx("adm", auth.RoleAdmin), `mutation updateClientAccount(accountId: "admco", name: "Renamed by its admin")`)
	require.NoError(t, err)
	row, _, err := authorityRow(context.Background(), e.database(), conceptAccount, "admco")
	require.NoError(t, err)
	require.Equal(t, "Renamed by its admin", accountRowPayload(row)["name"])
	require.Equal(t, "primary-owner", storedAccountOwner(t, e, "admco"), "the admin's edit keeps the stand-in owner")
}

func TestAnAdminDoesNotReadTheOwnersOtherAccounts(t *testing.T) {
	e := standInFixture(t, true)
	standInCreate(t, e, "primary-owner", auth.RoleOwner, "private", "Private")
	seedGroup(t, e, "acct-private", "Private", "account", "private")
	visible := accountsVisibleTo(t, e, "adm", auth.RoleAdmin)
	require.NotNil(t, visible)
	require.False(t, visible["private"], "an admin reads an account they are not in")
}

func TestAPageOfAccountsIsFullForAnAdminInSome(t *testing.T) {
	e := standInFixture(t, true)
	// The owner's accounts sort first under `sort "name", "asc"`, so they fill
	// the first scan windows; a lowered arm that did not reach SQL would cut
	// the admin's page short there.
	for i := 0; i < 12; i++ {
		standInCreate(t, e, "primary-owner", auth.RoleOwner, fmt.Sprintf("own%02d", i), fmt.Sprintf("AAA owner %02d", i))
	}
	mine := map[string]bool{}
	for i := 0; i < 5; i++ {
		id := fmt.Sprintf("adm%02d", i)
		standInCreate(t, e, "adm", auth.RoleAdmin, id, fmt.Sprintf("AAB admin %02d", i))
		seedGroup(t, e, "acct-"+id, id, "account", id)
		mine[id] = true
	}
	res, err := e.Execute(rankActorCtx("adm", auth.RoleAdmin), `paginate(query clientAccountsAll(includeArchived: true), 5)`)
	require.NoError(t, err)
	nodes := res.Bundle.GetNodes()
	require.Len(t, nodes, 5, "a page of five for an admin in five accounts")
	for _, n := range nodes {
		require.True(t, mine[BareShortId(n.GetId())], "the admin read %s, an account they are not in", n.GetId())
	}
}

func TestTwoAdminsDoNotShareAnAccountsPlan(t *testing.T) {
	e := standInFixture(t, true)
	standInCreate(t, e, "adm", auth.RoleAdmin, "first", "First")
	seedGroup(t, e, "acct-first", "First", "account", "first")
	standInCreate(t, e, "adm2", auth.RoleAdmin, "second", "Second")
	seedGroup(t, e, "acct-second", "Second", "account", "second")
	check := func(user, own, other string) {
		visible := accountsVisibleTo(t, e, user, auth.RoleAdmin)
		require.True(t, visible[own], "%s does not read %s", user, own)
		require.False(t, visible[other], "%s reads %s", user, other)
	}
	check("adm", "first", "second")
	check("adm2", "second", "first")
	check("adm2", "second", "first")
	check("adm", "first", "second")
}

// A place written after a read must be seen on the next read. A membership
// write evicts nothing keyed on the account concept, so only the caller's
// account roles in the key stop the earlier answer being served again.
//
// Two engines over one Postgres: the place is written on one replica and read
// on the other, whose cache hears of the write only through a broadcast this
// harness does not deliver.
func TestAPlaceGivenAfterAReadIsSeenAtOnce(t *testing.T) {
	writer, reader, _, _, _ := livenessEngines(t)
	t.Cleanup(writer.cache.close)
	t.Cleanup(reader.cache.close)
	seedPrincipal(t, writer, "primary-owner", auth.RoleOwner)
	seedPrincipal(t, writer, "adm", auth.RoleAdmin)
	seedAccountOwnedBy(t, writer, "primary-owner", auth.RoleOwner, "self", "Primary")
	standInCreate(t, writer, "primary-owner", auth.RoleOwner, "later", "Later")
	seedGroup(t, writer, "acct-later", "Later", "account", "later")
	require.False(t, accountsVisibleTo(t, reader, "adm", auth.RoleAdmin)["later"])
	require.NoError(t, writer.placeAccountCreator(context.Background(), "later", "adm"))
	require.True(t, accountsVisibleTo(t, reader, "adm", auth.RoleAdmin)["later"],
		"the admin's earlier answer was served after they were placed in the account")
}

// The write half of the account-row arm needs Developer or above: a place the
// account gave as Viewer opens the row to reads and not to edits.
func TestAnOperatorBelowDeveloperInAnAccountReadsItsRowAndCannotWriteIt(t *testing.T) {
	e := standInFixture(t, true)
	standInCreate(t, e, "primary-owner", auth.RoleOwner, "viewed", "Viewed")
	seedGroup(t, e, "acct-viewed", "Viewed", "account", "viewed")
	_, err := hierarchyCall(t, e, "primary-owner", auth.RoleOwner, "viewed", map[string]any{"revision": "", "operation": "members", "userIds": []string{"adm"}, "role": "viewer"})
	require.NoError(t, err)
	require.Equal(t, auth.AccountViewer, e.clientAccountRoles(context.Background(), "adm")["viewed"], "the owner's place counts")

	require.True(t, accountsVisibleTo(t, e, "adm", auth.RoleAdmin)["viewed"], "a Viewer place opens the row to reads")
	_, err = e.Execute(rankActorCtx("adm", auth.RoleAdmin), `mutation updateClientAccount(accountId: "viewed", name: "Renamed by a viewer")`)
	require.Error(t, err, "a Viewer place must not open the row to writes")
	row, _, err := authorityRow(context.Background(), e.database(), conceptAccount, "viewed")
	require.NoError(t, err)
	require.Equal(t, "Viewed", accountRowPayload(row)["name"])
}

func TestAnOperatorInNoAccountCannotWriteAnotherOwnersAccount(t *testing.T) {
	e := standInFixture(t, true)
	standInCreate(t, e, "primary-owner", auth.RoleOwner, "theirs", "Theirs")
	seedGroup(t, e, "acct-theirs", "Theirs", "account", "theirs")
	_, err := e.Execute(rankActorCtx("adm", auth.RoleAdmin), `mutation updateClientAccount(accountId: "theirs", name: "Renamed by an outsider")`)
	require.Error(t, err)
	row, _, err := authorityRow(context.Background(), e.database(), conceptAccount, "theirs")
	require.NoError(t, err)
	require.Equal(t, "Theirs", accountRowPayload(row)["name"])
}

// The self row is outside the stand-in. Through the store a create of self can
// never reach the rule with a named owner (namedPrimaryOwner reads self
// itself, and there is none yet), so the guard is asked directly with a self
// row present, and the create is checked to be stored as written.
func TestThePrimaryAccountIsStoredAsWritten(t *testing.T) {
	named := standInFixture(t, true)
	stood, err := standInAccountOwner(context.Background(), named.database(), "self", "dev")
	require.NoError(t, err)
	require.Equal(t, "dev", stood, "a write to self naming an owner is not rewritten")

	e := standInFixture(t, false)
	standInCreate(t, e, "primary-owner", auth.RoleOwner, "self", "Primary")
	require.Equal(t, "primary-owner", storedAccountOwner(t, e, "self"))
	require.Empty(t, membershipVersions(t, e, "acct-self-primary-owner"))
}

func TestAPrimaryAccountNamingAnInactivePersonStandsNobodyIn(t *testing.T) {
	e := standInFixture(t, false)
	seedAuthorityFixture(t, e, conceptIdentityUser, "gone", map[string]any{"displayName": "gone", "primaryEmail": "gone@example.test", "role": "owner", "active": false})
	seedAuthorityFixture(t, e, conceptAccount, "self", map[string]any{"ownerUserId": "gone", "name": "Primary", "status": "active", "domainStatus": "unverified"})
	standInCreate(t, e, "dev", auth.RoleDeveloper, "acme", "Acme")
	require.Equal(t, "dev", storedAccountOwner(t, e, "acme"))
	require.Empty(t, membershipVersions(t, e, "acct-acme-dev"))
}

// The person the primary account names stands in only while they hold the
// owner role. A self row naming somebody else (the store refuses to write
// one, so this is a direct insert) names primary staff below the owner, who is
// exactly who must not come to own a client account: the creator keeps it, as
// on a cluster that names nobody.
func TestAPrimaryAccountNamingSomebodyWhoIsNotAnOwnerStandsNobodyIn(t *testing.T) {
	e := standInFixture(t, false)
	seedAuthorityFixture(t, e, conceptAccount, "self", map[string]any{"ownerUserId": "adm2", "name": "Primary", "status": "active", "domainStatus": "unverified"})
	named, err := namedPrimaryOwner(context.Background(), e.database())
	require.NoError(t, err)
	require.Empty(t, named, "an admin the primary account names is not its owner")
	standInCreate(t, e, "dev", auth.RoleDeveloper, "acme", "Acme")
	require.Equal(t, "dev", storedAccountOwner(t, e, "acme"))
	require.Empty(t, membershipVersions(t, e, "acct-acme-dev"))
}

// One admin writing an account that names another admin as its owner.
//
// An admin's raw insert cannot name anybody else: stampRowAuthzOwner
// overwrites the owner field with the caller on the raw insert surface for
// everyone outside the write escape (internal origin, the cluster owner). So
// the first write below is stored owned by the primary owner with the writer,
// adm, as its creator -- the admin really did create it for themselves.
//
// Only a trusted server-side writer (internal origin) can name another
// person. Then the written owner is adm2, primary staff below the owner, so
// the primary owner still stands in, and since the write did not name its
// own actor nobody gets a creator place.
func TestAnAdminNamingAnotherAdminGetsTheOwnerAndNoCreatorRow(t *testing.T) {
	e := standInFixture(t, true)
	require.NoError(t, organizationInsert(t, e, rankActorCtx("adm", auth.RoleAdmin), conceptAccount, "stamped",
		map[string]any{"ownerUserId": "adm2", "name": "Stamped", "status": "active", "domainStatus": "unverified"}))
	require.Equal(t, "primary-owner", storedAccountOwner(t, e, "stamped"))
	require.Len(t, membershipVersions(t, e, "acct-stamped-adm"), 1, "the raw insert was stamped as adm's own, so adm is its creator")
	require.Empty(t, membershipVersions(t, e, "acct-stamped-adm2"))

	internal := auth.ContextWithInternalOrigin(rankActorCtx("adm", auth.RoleAdmin))
	require.NoError(t, organizationInsert(t, e, internal, conceptAccount, "named",
		map[string]any{"ownerUserId": "adm2", "name": "Named", "status": "active", "domainStatus": "unverified"}))
	require.Equal(t, "primary-owner", storedAccountOwner(t, e, "named"), "internal origin does not escape the stand-in")
	require.Empty(t, membershipVersions(t, e, "acct-named-adm"))
	require.Empty(t, membershipVersions(t, e, "acct-named-adm2"))
}

// The cache-key term is what the arm lowers to: nothing for a caller it never
// admits, and a digest that moves with the caller's places for one it does.
func TestTheAccountKeyTermIsTheArmsOwnAnswer(t *testing.T) {
	e := standInFixture(t, true)
	seedPrincipal(t, e, "writer", auth.RoleWriter)
	key := func(user string, role auth.Role) string {
		return e.clientAccountRolesFingerprint(contextWithAccountScopeMemo(rankActorCtx(user, role), e))
	}
	require.Empty(t, key("writer", auth.RoleWriter), "a non-operator gets no term")
	require.Empty(t, key("adm", auth.RoleAdmin), "an operator in no account gets no term")
	standInCreate(t, e, "primary-owner", auth.RoleOwner, "keyed", "Keyed")
	seedGroup(t, e, "acct-keyed", "Keyed", "account", "keyed")
	require.NoError(t, e.placeAccountCreator(context.Background(), "keyed", "adm"))
	first := key("adm", auth.RoleAdmin)
	require.NotEmpty(t, first)
	_, err := hierarchyCall(t, e, "primary-owner", auth.RoleOwner, "keyed", map[string]any{"revision": "", "operation": "members", "userIds": []string{"adm"}, "role": "viewer"})
	require.NoError(t, err)
	require.NotEqual(t, first, key("adm", auth.RoleAdmin), "a changed role must change the key")
}

// NamedPrimaryOwner is the public door the calls capacity notices use to find the one person
// to mail: it answers the owner `self` names when that person is an active owner-role user,
// and nobody (empty id, nil error) in every other case.
func TestNamedPrimaryOwnerAnswersOnlyTheNamedActiveOwner(t *testing.T) {
	ctx := context.Background()

	named := standInFixture(t, true)
	got, err := named.NamedPrimaryOwner(ctx)
	require.NoError(t, err)
	require.Equal(t, "primary-owner", got)

	unnamed := standInFixture(t, false)
	got, err = unnamed.NamedPrimaryOwner(ctx)
	require.NoError(t, err)
	require.Empty(t, got, "no owner named on self must answer nobody")

	// A named account owner who is not an owner-role person is not mailed either.
	notOwner := standInFixture(t, false)
	seedAccountOwnedBy(t, notOwner, "dev", auth.RoleDeveloper, "self", "Primary")
	got, err = notOwner.NamedPrimaryOwner(ctx)
	require.NoError(t, err)
	require.Empty(t, got, "a named developer is not the primary owner")

	var none *MemQLEngine
	_, err = none.NamedPrimaryOwner(ctx)
	require.ErrorIs(t, err, ErrEngineNotInitialized)
}
