package memql

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
)

// A person who arrives with a role that names their client account is placed
// in it at arrival, by the day-one pass's rule and with its writes
// (account_arrival_role.go; client approval design, step 4; Task FX1, E2's
// concern 4). The cast is accountRequiredFixture's: the client account
// "client", owned by client-owner, with its own group; "other", owned by
// primary-owner.

// The question the arrival check asks before any user row exists: the client
// account a role would place its holder in. The day-one pass's rule decides:
// the account the role is scoped to, while that account's own group stands,
// when the account row is active and is not the primary account's. A role that
// names no account, or names a client account that is gone, places nobody.
func TestAnArrivalsRoleNamesTheClientAccountItPlacesThemIn(t *testing.T) {
	e, other := accountRequiredFixture(t)
	ctx := context.Background()
	seedAuthorityFixture(t, e, conceptAccount, "gone", map[string]any{"name": "Gone", "status": "archived", "ownerUserId": "client-owner", "domainStatus": "unverified"})
	plantGroup(t, e, "acct-gone", "account", "gone", "archived")
	seedAuthorityFixture(t, e, conceptAccount, "stale", map[string]any{"name": "Stale", "status": "archived", "ownerUserId": "client-owner", "domainStatus": "unverified"})
	plantGroup(t, e, "acct-stale", "account", "stale", "active")
	seedAuthorityFixture(t, e, conceptAccount, "ungrouped", map[string]any{"name": "Ungrouped", "status": "active", "ownerUserId": "client-owner", "domainStatus": "unverified"})
	plantGroup(t, e, "acct-self", "account", "self", "active")
	installAccountRequiredCatalog(t, map[string]string{
		"client-lead": "client", "gone-lead": "gone", "stale-lead": "stale", "lost-lead": "nowhere", "ungrouped-lead": "ungrouped", "self-lead": "self",
	})

	for role, want := range map[string]string{
		"client-lead":    "client",
		"gone-lead":      "", // an archived account whose group is archived too
		"stale-lead":     "", // an archived account whose group still stands
		"lost-lead":      "", // an account that does not exist
		"ungrouped-lead": "", // an active account whose own group has not been made
		"self-lead":      "", // the primary account: nobody lands in it by itself
		"reader":         "", // an unscoped role names no account
		"admin":          "", // primary staff are in the primary account by rule
	} {
		got, err := e.AccountOfArrivalRole(ctx, role)
		require.NoError(t, err, role)
		require.Equal(t, want, got, "the account a %s arrival is placed in", role)
	}

	// Read from rows on every ask, never from memory this node holds: the
	// account's own group archived on the other replica a moment ago names
	// no account here.
	plantGroup(t, other, "acct-client", "account", "client", "archived")
	got, err := e.AccountOfArrivalRole(ctx, "client-lead")
	require.NoError(t, err)
	require.Empty(t, got, "a group archived on another replica still placed an arrival")
}

// The placement, made at the first sign-in once the user row exists: the
// day-one pass's place (a Viewer membership the engine writes, origin added,
// with no role and no acting person), the account's revision advanced as the
// pass advances it, the place announced, and nothing written twice.
func TestAnArrivalWhoseRoleNamesAClientAccountIsPlacedInIt(t *testing.T) {
	e, _ := accountRequiredFixture(t)
	ctx := context.Background()
	seedPrincipal(t, e, "scoped", auth.Role("client-lead"))
	installAccountRequiredCatalog(t, map[string]string{"client-lead": "client"})
	// The pass has run: it placed scoped and will never place anybody again.
	require.True(t, runAccountRequiredPass(t, e))
	seedPrincipal(t, e, "newcomer", auth.Role("client-lead"))
	revision := accessRevisionOf(t, e, "client")
	announced := membershipEvents(t, e)

	account, err := e.PlaceArrivalByRole(ctx, "newcomer")
	require.NoError(t, err)
	require.Equal(t, "client", account)

	arrival, found := membershipPayload(t, e, "acct-client", "newcomer")
	require.True(t, found, "the arrival was not placed")
	day, found := membershipPayload(t, e, "acct-client", "scoped")
	require.True(t, found, "fixture: the pass placed scoped")
	require.Equal(t, conceptIdentityUser+":newcomer", arrival["userId"])
	delete(arrival, "userId")
	delete(day, "userId")
	require.Equal(t, day, arrival, "the arrival's place is not the one the day-one pass writes")
	require.Equal(t, "active", arrival["status"])
	require.Equal(t, "added", arrival["origin"])
	require.NotContains(t, arrival, "organizationRole", "the place carries no role, so it reads as Viewer")
	require.Empty(t, stringFromAny(arrival["addedBy"]), "the engine placed them; no person did")
	require.NotContains(t, arrival, "clientApprovedBy")
	require.Equal(t, auth.AccountViewer, boundaryState(t, e, "client").inAccount("newcomer"))
	require.Equal(t, auth.AccountViewer, e.clientAccountRoles(ctx, "newcomer")["client"], "the resolver reads the place from rows")
	require.NotEqual(t, revision, accessRevisionOf(t, e, "client"), "an Accounts screen opened before the arrival could save over the place")
	require.Eventually(t, func() bool { return announced()["acct-client-newcomer"] == 1 }, 10*time.Second, 10*time.Millisecond,
		"the place was not announced: %v", announced())

	// Placed once: the person now has a row of the account's group.
	versions := allRowVersions(t, e)
	account, err = e.PlaceArrivalByRole(ctx, "newcomer")
	require.NoError(t, err)
	require.Empty(t, account)
	require.Equal(t, versions, allRowVersions(t, e), "a second placement wrote a row")
}

// Nobody else is placed, and nothing is written for them: an arrival whose
// role names no account, or names the primary account; primary staff; a person
// the account removed, whose role still names it (the pass's rule: a removal is
// the account's decision); a role test's persona; and an id with no user row.
// Nor is anybody but the person asked about: bystander's role names client and
// they hold no place, which is the day-one pass's to give, not an arrival's.
func TestAnArrivalWhoseRoleNamesNoClientAccountIsLeftAlone(t *testing.T) {
	e, _ := accountRequiredFixture(t)
	ctx := context.Background()
	plantGroup(t, e, "acct-self", "account", "self", "active")
	seedPrincipal(t, e, "bystander", auth.Role("client-lead"))
	seedPrincipal(t, e, "w", auth.RoleWriter)
	seedPrincipal(t, e, "staff", auth.RoleDeveloper)
	seedPrincipal(t, e, "selfie", auth.Role("self-lead"))
	seedPrincipal(t, e, "removed", auth.Role("client-lead"))
	plantClientMembership(t, e, "removed", "removed", "viewer")
	seedPrincipal(t, e, auth.RoleTestUserPrefix+"x", auth.Role("client-lead"))
	installAccountRequiredCatalog(t, map[string]string{"client-lead": "client", "self-lead": "self"})
	versions := allRowVersions(t, e)

	for _, person := range []string{"w", "staff", "selfie", "removed", auth.RoleTestUserPrefix + "x", "nobody", ""} {
		account, err := e.PlaceArrivalByRole(ctx, person)
		require.NoError(t, err, person)
		require.Empty(t, account, "%q was placed", person)
	}
	require.Equal(t, versions, allRowVersions(t, e), "a placement wrote a row for somebody it does not place")
}
