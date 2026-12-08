package memql

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
	langparser "github.com/znasllc-io/memql/component/language/parser"
)

// THE SESSION'S ACCOUNT AS THE DEFAULT FOR A NEW ROW (account switching, Task
// 1.7a; design record docs/superpowers/specs/2026-12-01-account-switching-design.md,
// sections 2 and 5). Push 1 narrows nothing: these tests hold only which
// account a NEW row records, and the default of an organization-owned create.

func sessionOf(ctx context.Context, user, account, setBy string) context.Context {
	return auth.ContextWithSessionAccount(ctx, user, auth.SessionAccount{Account: account, SetBy: setBy})
}

// placeTwice puts "twice", a person with the cluster role viewer, in two client
// accounts as a Developer of each, and in neither "other" nor the primary one.
func placeTwice(t *testing.T, e *MemQLEngine) {
	t.Helper()
	seedPrincipal(t, e, "twice", clientOwnerRole)
	admitToAccount(t, e, "client", "twice", auth.AccountDeveloper)
	admitToAccount(t, e, "third", "twice", auth.AccountDeveloper)
}

func TestTheCallActsInTheSessionsAccount(t *testing.T) {
	f := newCallAccountFixture(t, "sessacct-acts")
	multi := "multi-" + f.suffix
	// Beta is the oldest membership, so without a binding the call acts in beta.
	seedMembership(t, f.engine, f.gBeta, multi, "active")
	betweenMembershipWrites()
	seedMembership(t, f.engine, f.gAcme, multi, "active")
	actor := rankActorCtx(multi, auth.RoleWriter)
	require.Equal(t, f.beta, f.engine.CallAccount(actor))

	for _, setBy := range []string{auth.SessionAccountDefault, auth.SessionAccountChosen, auth.SessionAccountDoor,
		auth.SessionAccountWork, auth.SessionAccountForwarded} {
		bound := sessionOf(actor, multi, f.acme, setBy)
		require.Equal(t, f.acme, f.engine.CallAccount(bound), "bound by %s", setBy)
	}
	// The canonical spelling of the account is the same account.
	require.Equal(t, f.acme, f.engine.CallAccount(sessionOf(actor, multi, "v1:accounts:account:"+f.acme, auth.SessionAccountChosen)))
}

func TestAnEmptySessionAccountFallsThroughToTheRule(t *testing.T) {
	f := newCallAccountFixture(t, "sessacct-empty")
	multi := "multi-" + f.suffix
	seedMembership(t, f.engine, f.gBeta, multi, "active")
	betweenMembershipWrites()
	seedMembership(t, f.engine, f.gAcme, multi, "active")
	bound := sessionOf(rankActorCtx(multi, auth.RoleWriter), multi, "", auth.SessionAccountDefault)
	require.Equal(t, f.beta, f.engine.CallAccount(bound), "no account bound: the oldest membership still decides")

	// A person in none: the day-one rule still answers for them.
	loner := "loner-" + f.suffix
	require.Equal(t, "self", f.engine.CallAccount(sessionOf(rankActorCtx(loner, auth.RoleWriter), loner, "", auth.SessionAccountDefault)))
}

func TestAnEntryPointsStatementStillWinsOverTheSession(t *testing.T) {
	f := newCallAccountFixture(t, "sessacct-stated")
	multi := "multi-" + f.suffix
	seedMembership(t, f.engine, f.gBeta, multi, "active")
	seedMembership(t, f.engine, f.gAcme, multi, "active")
	ctx := sessionOf(rankActorCtx(multi, auth.RoleWriter), multi, f.acme, auth.SessionAccountChosen)
	ctx = auth.ContextWithCallAccount(ctx, f.beta)
	require.Equal(t, f.beta, f.engine.CallAccount(ctx))
}

func TestASessionAccountBoundForAnotherPersonIsIgnored(t *testing.T) {
	f := newCallAccountFixture(t, "sessacct-other")
	multi, other := "multi-"+f.suffix, "other-"+f.suffix
	seedMembership(t, f.engine, f.gBeta, multi, "active")
	betweenMembershipWrites()
	seedMembership(t, f.engine, f.gAcme, multi, "active")
	seedPrincipal(t, f.engine, multi, auth.RoleWriter)
	// Bound for somebody else, then the actor is multi: the binding is ignored.
	ctx := sessionOf(rankActorCtx(multi, auth.RoleWriter), other, f.acme, auth.SessionAccountChosen)
	require.Equal(t, f.beta, f.engine.CallAccount(ctx))
	// Borrowed authority replaces the actor: the other person's binding is not inherited.
	bound := sessionOf(context.Background(), other, f.acme, auth.SessionAccountChosen)
	require.Equal(t, f.beta, f.engine.CallAccount(auth.ContextWithUserActor(bound, multi)))
}

func TestAnOrganizationCreateDefaultsToTheSessionsAccount(t *testing.T) {
	e := boundaryCast(t)
	placeTwice(t, e)
	create := func(id string) string {
		return fmt.Sprintf(`mutation createAudience(audienceId: %s, name: "Session default")`, langparser.QuoteString(id))
	}
	session := func() context.Context { return ownSession(t, e, "twice", clientOwnerRole) }

	// Unbound, a person in two accounts is asked to pick one.
	require.ErrorContains(t, writeOn(e, session(), create("audience-unbound")), "organization_required")

	for _, account := range []string{"client", "third"} {
		id := "audience-in-" + account
		ctx := sessionOf(session(), "twice", account, auth.SessionAccountChosen)
		require.NoError(t, writeOn(e, ctx, create(id)), account)
		require.Equal(t, account, bareAccount(storedVersionOf(t, e, conceptAudience, id)["accountId"]))
	}

	// The checks downstream still apply to the chosen account: a binding to
	// an account the person is not in is refused as a named account would be.
	foreign := sessionOf(session(), "twice", "other", auth.SessionAccountChosen)
	require.Error(t, writeOn(e, foreign, create("audience-foreign")))
	require.Nil(t, storedVersionOf(t, e, conceptAudience, "audience-foreign"))
}

func TestAnOrganizationCreateWithNoSessionStillAsksForOne(t *testing.T) {
	e := boundaryCast(t)
	placeTwice(t, e)
	create := `mutation createAudience(audienceId: "audience-nosession", name: "No session")`
	require.ErrorContains(t, writeOn(e, ownSession(t, e, "twice", clientOwnerRole), create), "organization_required")
	// A binding with no account says nothing.
	empty := sessionOf(ownSession(t, e, "twice", clientOwnerRole), "twice", "", auth.SessionAccountDefault)
	require.ErrorContains(t, writeOn(e, empty, create), "organization_required")
	require.Nil(t, storedVersionOf(t, e, conceptAudience, "audience-nosession"))
}

func TestPushOneNarrowsNothing(t *testing.T) {
	e := sessionAccountCast(t)
	seedRowIn(t, e, "v1:notes:note", "note-client", "ownerUserId", userRef("client-owner"), "client", map[string]any{"title": "Client", "body": "In client"})
	seedRowIn(t, e, "v1:notes:note", "note-third", "ownerUserId", userRef("client-owner"), "third", map[string]any{"title": "Third", "body": "In third"})
	accounts := personAccountsOf(t, e, "client-owner")
	require.Contains(t, accountIDsOf(accounts), "client")
	require.Contains(t, accountIDsOf(accounts), "third")

	// The session is bound to client, but Push 1 only carries that fact: it
	// does not turn the account into an authorization scope. Both rows remain
	// visible through the ordinary read path.
	ctx := sessionOf(ownSession(t, e, "client-owner", clientOwnerRole), "client-owner", "client", auth.SessionAccountChosen)
	visible := rootsVisibleTo(t, e, ctx, `query notes()`)
	require.True(t, visible["note-client"], "the bound account's row must be visible")
	require.True(t, visible["note-third"], "the other account's row must remain visible in Push 1")
}
