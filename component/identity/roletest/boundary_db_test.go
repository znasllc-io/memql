package roletest

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/database/dbtest"
	"github.com/znasllc-io/memql/component/identity"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	memql "github.com/znasllc-io/memql/component/memql"
)

// A ROLE TEST JOINS A CLIENT'S GROUP ONLY WHEN THE TESTER IS IN THAT ACCOUNT
// (client approval design, step 1, "The other ways in are closed in this step
// too"). The persona of a role scoped to a client account is a member of that
// account's group and sees what its people see, so minting one is a way into
// the account; the tester must be somebody the account admitted, the cluster
// owner included. The engine decides who is in an account
// (memql.MemQLEngine.InClientAccount); the gate asks it on every Start, every
// list of testable roles and every verification of a running test.
//
// The client accounts below are rows in the shared database, inserted the way
// dbtest.SeedClientAccount inserts them: the account, its own group acct-<id>
// and its owner's membership. A primary person the account admitted holds a
// membership its owner approved (placeIn).

// userOf is the user id a seeded operator's context carries.
func userOf(t *testing.T, ctx context.Context) string {
	t.Helper()
	ac, ok := auth.AccessFromContext(ctx)
	require.True(t, ok)
	return ac.UserId
}

// clientAccount makes account a client account owned by owner, with its own
// group named name: the rows dbtest.SeedClientAccount writes, removed when the
// test ends. Inserted directly, so no store rule runs; the primary owner
// would otherwise stand in for a developer who owns one.
func clientAccount(t *testing.T, s *Service, account, name, owner string) string {
	t.Helper()
	dbtest.SeedClientAccount(t, s.Store.DirectDB(), account, name, owner)
	return "acct-" + account
}

// placeIn is the account's owner admitting a primary person to it: an active
// membership of the account's own group that the owner approved
// (clientApprovedBy), which is what places primary staff in a client account.
// It carries no organizationRole, so it gives the Viewer place, and any
// writer may remove it. Inserted directly, as an approval is recorded only by
// account access management; removed when the test ends.
func placeIn(t *testing.T, s *Service, account, user, approver string) {
	t.Helper()
	bare, owner := memql.BareShortId(user), memql.BareShortId(approver)
	group := "v1:identity:group:acct-" + account
	payload, err := json.Marshal(map[string]any{
		"ownerUserId": "", "accountId": "v1:accounts:account:" + account, "groupId": group,
		"userId": "v1:identity:user:" + bare, "status": "active", "origin": "added",
		"addedBy": owner, "clientApprovedBy": owner,
	})
	require.NoError(t, err)
	id := "v1:identity:groupMembership:acct-" + account + "-" + bare
	at := time.Now().UTC().Truncate(time.Microsecond)
	_, err = s.Store.DirectDB().ExecContext(context.Background(),
		`INSERT INTO "MemoryNodes" (id,"createdAt","createdBy",concept,type,schema,payload,provenance) VALUES ($1,$2,'test-fixture','v1:identity:groupMembership','object','{}',$3,'{"kind":"system","name":"test-fixture"}')`,
		id, at, string(payload))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := s.Store.DirectDB().ExecContext(context.Background(),
			`DELETE FROM "MemoryNodes" WHERE id=$1 AND concept='v1:identity:groupMembership' AND "createdAt"=$2`, id, at)
		require.NoError(t, err)
	})
}

// groupDeny writes a deny on a group for one pair.
func groupDeny(t *testing.T, e *memql.MemQLEngine, group, verb, resource string) {
	t.Helper()
	id := auth.GrantRowID(auth.SubjectKindGroup, group, verb, resource)
	deploymentExec(t, e, fmt.Sprintf(`mutation writeGrant(grantId: %s, subjectKind: "group", subjectId: %s, verb: %s, resourceType: %s, effect: "deny", grantedBy: "role-test-fixture")`,
		langparser.QuoteString(id), langparser.QuoteString(group), langparser.QuoteString(verb), langparser.QuoteString(resource)))
}

// roleTestMemberships counts the role-test membership rows ever written in a
// group, every version and status: zero means no test ever placed a persona
// there.
func roleTestMemberships(t *testing.T, s *Service, group string) int {
	t.Helper()
	var n int
	require.NoError(t, s.Store.DirectDB().QueryRowContext(context.Background(),
		`SELECT count(*) FROM "MemoryNodes" WHERE concept='v1:identity:groupMembership' AND payload->>'origin'='role-test' AND payload->>'groupId' IN ($1, $2)`,
		group, "v1:identity:group:"+group).Scan(&n))
	return n
}

// TestATesterOutsideAClientAccountCannotTestItsRole: a role scoped to a client
// account is tested only by somebody that account admitted. The cluster owner
// is no exception: an owner in no account is refused at Start with the
// ordinary refusal, is not offered the role, and no persona was placed in the
// account's group.
func TestATesterOutsideAClientAccountCannotTestItsRole(t *testing.T) {
	service, _ := realService(t)
	acme := "org-" + uuid.NewString()
	installCatalog(t, acme)
	acmeGroup := clientAccount(t, service, acme, "Acme", userOf(t, seedOperator(t, service, "reader")))
	owner := seedOperator(t, service, "owner")

	_, err := service.Start(owner, siteModerator)
	require.ErrorIs(t, err, ErrDenied, "the cluster owner is not in the client account")
	refused := lastAudit(t, service, "role_test_started")
	require.Equal(t, acme, refused.Detail["accountId"], "the refusal is audited for the organization it was for")
	require.NotContains(t, offeredSlugs(t, service, owner), siteModerator, "a role the tester may not start is not offered")
	require.Contains(t, offeredSlugs(t, service, owner), supportLead, "the owner's other roles are offered as before")

	var personas int
	require.NoError(t, service.Store.DirectDB().QueryRowContext(context.Background(),
		`SELECT count(*) FROM identity_role_test_personas WHERE operator_id=$1 AND role=$2`, userOf(t, owner), siteModerator).Scan(&personas))
	require.Zero(t, personas, "no persona was provisioned for the refused test")
	require.Zero(t, roleTestMemberships(t, service, acmeGroup), "nobody was placed in the client's group")
}

// TestATesterInTheAccountCan: the account's owner tests its role, and so does
// a primary developer its owner admitted, at whatever role the account gave.
func TestATesterInTheAccountCan(t *testing.T) {
	service, _ := realService(t)
	acme := "org-" + uuid.NewString()
	installCatalog(t, acme)
	owner := seedOperator(t, service, "owner")
	acmeGroup := clientAccount(t, service, acme, "Acme", userOf(t, owner))

	session, err := service.Start(owner, siteModerator)
	require.NoError(t, err, "the account's owner is in it")
	require.Equal(t, []string{acmeGroup}, activeGroups(t, session.UserID))
	_, err = service.VerifyRoleTest(context.Background(), session.Token)
	require.NoError(t, err)
	require.Contains(t, offeredSlugs(t, service, owner), siteModerator)

	developer := seedOperator(t, service, "developer")
	placeIn(t, service, acme, userOf(t, developer), userOf(t, owner))
	placed, err := service.Start(developer, siteModerator)
	require.NoError(t, err, "a primary developer the account's owner admitted")
	_, err = service.VerifyRoleTest(context.Background(), placed.Token)
	require.NoError(t, err)
	require.Contains(t, offeredSlugs(t, service, developer), siteModerator)

	// An engine that cannot say who is in an account places nobody.
	service.Store.Engine = statementsOnly{service.Store.Engine}
	_, err = service.Start(owner, siteModerator)
	require.ErrorIs(t, err, ErrDenied, "a missing answer opens nothing")
	_, err = service.VerifyRoleTest(context.Background(), placed.Token)
	require.ErrorIs(t, err, ErrInvalid)
	_, err = service.Start(owner, "reader")
	require.NoError(t, err, "a global role needs no answer")
}

// statementsOnly is an engine that runs statements and can say nothing else:
// embedding the interface promotes Execute alone.
type statementsOnly struct{ identity.EngineExecutor }

// TestRemovingTheTesterEndsTheTest: the gate is asked again at every
// verification, from rows, so a tester the account removes stops their
// running test at its next request on any replica, not at its thirty-minute
// expiry, and cannot start another.
func TestRemovingTheTesterEndsTheTest(t *testing.T) {
	one, engine := realService(t)
	two, _ := realService(t)
	acme := "org-" + uuid.NewString()
	installCatalog(t, acme)
	clientOwner := userOf(t, seedOperator(t, one, "reader"))
	acmeGroup := clientAccount(t, one, acme, "Acme", clientOwner)
	developer := seedOperator(t, one, "developer")
	placeIn(t, one, acme, userOf(t, developer), clientOwner)

	session, err := one.Start(developer, siteModerator)
	require.NoError(t, err)
	_, err = two.VerifyRoleTest(context.Background(), session.Token)
	require.NoError(t, err, "the other replica verifies the running test")

	join(t, engine, acmeGroup, acme, userOf(t, developer), "added", "removed")
	_, err = two.VerifyRoleTest(context.Background(), session.Token)
	require.ErrorIs(t, err, ErrInvalid, "the next verification on another replica refuses")
	_, err = one.VerifyRoleTest(context.Background(), session.Token)
	require.ErrorIs(t, err, ErrInvalid)
	_, err = two.Start(developer, siteModerator)
	require.ErrorIs(t, err, ErrDenied)
	require.NotContains(t, offeredSlugs(t, two, developer), siteModerator)
}

// TestAGlobalRoleIsTestedAsBefore: a global role has no account, so being in
// one decides nothing about it. An owner and a developer in no account test
// the roles they tested before, and are offered them; only the client
// account's role is withheld.
func TestAGlobalRoleIsTestedAsBefore(t *testing.T) {
	service, _ := realService(t)
	acme := "org-" + uuid.NewString()
	installCatalog(t, acme)
	clientAccount(t, service, acme, "Acme", userOf(t, seedOperator(t, service, "reader")))
	owner := seedOperator(t, service, "owner")
	developer := seedOperator(t, service, "developer")

	for _, role := range []string{"reader", "writer", "developer", "admin", supportLead} {
		_, err := service.Start(owner, role)
		require.NoError(t, err, role)
	}
	for _, role := range []string{"reader", "writer", "developer", supportLead} {
		_, err := service.Start(developer, role)
		require.NoError(t, err, role)
	}
	require.Equal(t, []string{"reader", "writer", "developer", "admin", releaseCaptain, peopleSteward, supportLead},
		offeredSlugs(t, service, owner))
	require.Equal(t, []string{"reader", "writer", "developer", supportLead}, offeredSlugs(t, service, developer))
}

// TestARoleOfThePrimaryAccountNeedsNoClientPlace: the primary account is not a
// client's (the engine never answers anybody "in" it), so a role scoped to it
// is tested on the cluster's terms, as before.
func TestARoleOfThePrimaryAccountNeedsNoClientPlace(t *testing.T) {
	service, engine := realService(t)
	installCatalog(t, "self")
	group := organization(t, engine, "self", "Primary")
	t.Cleanup(func() {
		_, err := service.Store.DirectDB().ExecContext(context.Background(),
			`DELETE FROM "MemoryNodes" WHERE (concept='v1:identity:group' AND id IN ($1, $2)) OR (concept='v1:identity:groupMembership' AND payload->>'groupId' IN ($1, $2))`,
			group, "v1:identity:group:"+group)
		require.NoError(t, err)
	})
	owner := seedOperator(t, service, "owner")

	session, err := service.Start(owner, siteModerator)
	require.NoError(t, err)
	require.Equal(t, []string{group}, activeGroups(t, session.UserID))
	require.NoError(t, service.End(owner, session.ID))
}

// ---------------------------------------------------------------------
// A client's group in the start gate
// ---------------------------------------------------------------------
//
// A CLIENT ACCOUNT'S GROUP BINDS A PRIMARY PERSON ONLY IN A DECISION ABOUT
// THAT ACCOUNT (Push A as corrected; auth.GroupBindingSource). Deciding
// whether an operator may start a test is a decision about the cluster, so a
// deny on a client's group that a primary developer is in no longer stops
// their tests, while inside the account the deny binds everybody in the
// group, the client's own member, the primary developer and a test persona
// alike.

// deniedClient is acme as a client account whose own group carries a deny on
// read data, with a primary developer its owner admitted and a member of its
// own. It answers the developer's and the member's contexts.
func deniedClient(t *testing.T, service *Service, engine *memql.MemQLEngine, acme string) (developer, member context.Context, deny func()) {
	t.Helper()
	clientOwner := userOf(t, seedOperator(t, service, "reader"))
	acmeGroup := clientAccount(t, service, acme, "Acme", clientOwner)
	developer = seedOperator(t, service, "developer")
	placeIn(t, service, acme, userOf(t, developer), clientOwner)
	member = seedOperator(t, service, "reader")
	join(t, engine, acmeGroup, acme, userOf(t, member), "added", "active")
	require.Contains(t, activeGroups(t, userOf(t, developer)), acmeGroup, "precondition: the developer is in the client's group")
	return developer, member, func() { groupDeny(t, engine, acmeGroup, auth.VerbRead, auth.ResourceData) }
}

// TestAPrimaryDeveloperInAClientGroupThatDeniesCanStartARoleTest: the deny is
// the client's, about its own account, and the start gate decides about the
// cluster, so it is left out. Before this the gate read every group's grants
// itself and refused every test on any deny.
func TestAPrimaryDeveloperInAClientGroupThatDeniesCanStartARoleTest(t *testing.T) {
	service, engine := realService(t)
	acme := "org-" + uuid.NewString()
	installCatalog(t, acme)
	developer, _, deny := deniedClient(t, service, engine, acme)
	// Another role's test: a second Start of one role replaces its session.
	running, err := service.Start(developer, "writer")
	require.NoError(t, err)

	deny()
	_, err = service.Start(developer, "reader")
	require.NoError(t, err, "a client's deny does not follow a primary developer out of its account")
	_, err = service.VerifyRoleTest(context.Background(), running.Token)
	require.NoError(t, err, "nor does it end a running test")
	require.Equal(t, []string{"reader", "writer", "developer", supportLead, siteModerator}, offeredSlugs(t, service, developer))
	require.ElementsMatch(t, offeredSlugs(t, service, developer), acceptedSlugs(t, service, developer))

	// A deny the cluster's own grants carry still refuses every test: the
	// developer's own, here.
	write := fmt.Sprintf(`mutation writeGrant(grantId: %s, subjectKind: "user", subjectId: %s, verb: "read", resourceType: "data", effect: "deny", grantedBy: "role-test-fixture")`,
		langparser.QuoteString(auth.GrantRowID(auth.SubjectKindUser, userOf(t, developer), "read", "data")), langparser.QuoteString(userOf(t, developer)))
	deploymentExec(t, engine, write)
	_, err = service.Start(developer, "reader")
	require.ErrorIs(t, err, ErrDenied)
}

// TestAClientMemberOfThatGroupIsStillBoundByItsDeny: where the decision is
// about the account, the same deny binds every member of the group: the
// client's own member, the primary developer it admitted, and the persona of
// the account's role the developer starts there, which joins that group and
// so carries the deny into every test of it.
func TestAClientMemberOfThatGroupIsStillBoundByItsDeny(t *testing.T) {
	service, engine := realService(t)
	acme := "org-" + uuid.NewString()
	installCatalog(t, acme)
	auth.SetRoleTestValidator(service)
	developer, member, deny := deniedClient(t, service, engine, acme)
	session, err := service.Start(developer, siteModerator)
	require.NoError(t, err)
	readsAcme := func(ctx context.Context) bool {
		return engine.OrganizationCapable(ctx, acme, auth.VerbRead, auth.ResourceData)
	}
	require.True(t, readsAcme(member), "precondition: the member reads the account's data")
	require.True(t, readsAcme(developer), "precondition: so does the developer")
	require.True(t, readsAcme(personaContext(t, service, engine, session.Token)), "precondition: so does the persona")

	deny()
	require.False(t, readsAcme(member), "the client's own member is bound by its deny in its account")
	require.False(t, readsAcme(developer), "and so is the primary developer, inside that account")
	require.False(t, readsAcme(personaContext(t, service, engine, session.Token)), "and so is the persona its test placed there")
}
