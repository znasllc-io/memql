package memql

import (
	"context"
	"sort"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
)

// THE SHARE DIRECTORY NAMES NO GROUP OF A CLIENT ACCOUNT THE CALLER IS NOT IN
// (client approval design, step 1,
// docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md). A client's
// group is that account's data: its name, how many people it holds and who
// they are. The directory (Fleet's machine lending, a person's API key, the
// Library's file share) lists it, counts it and names it only for a caller who
// may reach the account (MayAccessAccountContent). The person list is not
// changed.
//
// THE CAST is hierarchyFixture's: the cluster owner `primary-owner`, in
// `client` as a Developer after its transfer and the owner of `other`; the
// client's own people, `client-owner` and `member` among them. Added here:
// `third`, a client account owned by client-owner that nobody from the primary
// side is in, with its own group and a custom group; `dev`, a primary
// developer in no account; `dev2`, a primary developer third's owner placed as
// a Developer; and two groups that belong to no client account.

func shareGroupIds(dir shareDirectory) []string {
	ids := []string{}
	for _, g := range dir.groups {
		ids = append(ids, g.Id)
	}
	sort.Strings(ids)
	return ids
}

func knownGroupIds(dir shareDirectory) []string {
	ids := []string{}
	for id := range dir.knownGroups {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func TestTheShareDirectoryNamesNoGroupOfAClientTheCallerIsNotIn(t *testing.T) {
	e, _, _ := hierarchyFixture(t)
	seedAccountOwnedBy(t, e, "primary-owner", auth.RoleOwner, "self", "Primary")
	seedAccountOwnedBy(t, e, "client-owner", auth.Role("viewer"), "third", "Third")
	seedGroup(t, e, "acct-third", "Third", "account", "third")
	seedGroup(t, e, "third-team", "Third team", "custom", "third")
	seedMembership(t, e, "acct-third", "client-owner", "active")
	seedMembership(t, e, "third-team", "member", "active")
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	seedPrincipal(t, e, "dev2", auth.RoleDeveloper)
	placeStaff(t, e, "third", "dev2", auth.AccountDeveloper)
	seedGroup(t, e, "untied", "Untied", "custom", "")
	seedGroup(t, e, "ours", "Ours", "custom", "self")
	seedMembership(t, e, "untied", "member", "active")
	seedMembership(t, e, "ours", "dev", "active")

	clientGroups := []string{"acct-client", "acct-other", "acct-third", "third-team"}
	directory := func(t *testing.T, ctx context.Context, library bool) shareDirectory {
		t.Helper()
		dir, err := e.shareDirectoryFor(ctx, library)
		require.NoError(t, err)
		return dir
	}
	hidden := func(t *testing.T, who string, dir shareDirectory, groups ...string) {
		t.Helper()
		for _, g := range groups {
			require.False(t, dir.offersGroup(g), "%s is offered %s", who, g)
			require.NotContains(t, shareGroupIds(dir), g, "%s is listed %s", who, g)
			require.NotContains(t, knownGroupIds(dir), g, "%s can be told the name of %s", who, g)
			require.Empty(t, dir.members[g], "%s is told who is in %s", who, g)
		}
	}
	shown := func(t *testing.T, who string, dir shareDirectory, groups ...string) {
		t.Helper()
		for _, g := range groups {
			require.True(t, dir.offersGroup(g), "%s is not offered %s", who, g)
			require.Contains(t, knownGroupIds(dir), g, "%s cannot be told the name of %s", who, g)
		}
	}

	// A PRIMARY DEVELOPER IN NO CLIENT ACCOUNT holds `read principal`, so the
	// directory offers them everybody: still every person, and no client's
	// group. Fleet's directory and the Library's narrow the same way.
	asDev := ownSession(t, e, "dev", auth.RoleDeveloper)
	for _, library := range []bool{false, true} {
		dir := directory(t, asDev, library)
		require.True(t, dir.everyone, "precondition: a primary developer sees everyone")
		hidden(t, "a primary developer outside every client", dir, clientGroups...)
		shown(t, "a primary developer outside every client", dir, "untied", "ours")
		for _, person := range []string{"client-owner", "member", "developer-a", "dev2", "primary-owner"} {
			require.True(t, dir.offersPerson(person), "the person list changed: %s is not offered (library=%v)", person, library)
		}
	}

	// IN A CLIENT ACCOUNT, that account's groups and no other client's.
	asDev2 := ownSession(t, e, "dev2", auth.RoleDeveloper)
	dir := directory(t, asDev2, false)
	shown(t, "third's Developer", dir, "acct-third", "third-team")
	require.Equal(t, 1, groupCount(dir, "third-team"), "third's Developer is told how many people third-team holds")
	hidden(t, "third's Developer", dir, "acct-client", "acct-other")

	// The cluster owner, in client after its transfer and the owner of other.
	asOwner := ownSession(t, e, "primary-owner", auth.RoleOwner)
	dir = directory(t, asOwner, false)
	shown(t, "the cluster owner", dir, "acct-client", "acct-other")
	hidden(t, "the cluster owner", dir, "acct-third", "third-team")

	// NOT JUDGED, NOT CHANGED: a client's own person is offered their own
	// account's group, and the operator credential every group.
	dir = directory(t, contextWithAccountScopeMemo(rankActorCtx("client-owner", auth.Role("viewer")), e), false)
	require.False(t, dir.everyone, "precondition: a client's viewer does not see everyone")
	shown(t, "the client's owner", dir, "acct-client")
	operatorClaims := map[string]any{"sub": auth.OperatorSubject, "role": string(auth.RoleOwner), auth.OperatorClaimKey: map[string]any{"source": "operator_key"}}
	asOperator := contextWithAccountScopeMemo(auth.ContextWithAccess(auth.ContextWithClaims(context.Background(), operatorClaims), auth.FallbackFromClaims(operatorClaims)), e)
	shown(t, "the operator credential", directory(t, asOperator, false), clientGroups...)
}

// THE PERSON LIST IS NOT CHANGED for a caller offered only the groups they are
// in either: one whom a grant denies `read principal` is still offered the
// people of their own groups, a client's group among them, and not that group.
func TestTheShareDirectoryKeepsTheCoMembersOfAClientsGroupItHides(t *testing.T) {
	e, _, _ := hierarchyFixture(t)
	seedAccountOwnedBy(t, e, "client-owner", auth.Role("viewer"), "third", "Third")
	seedGroup(t, e, "acct-third", "Third", "account", "third")
	seedPrincipal(t, e, "adm", auth.RoleAdmin)
	// A membership nobody in third gave: it does not put adm in the account.
	seedMembership(t, e, "acct-third", "adm", "active")
	seedMembership(t, e, "acct-third", "member", "active")
	seedAuthorityFixture(t, e, conceptRbacGrant, auth.GrantRowID(auth.SubjectKindUser, "adm", auth.VerbRead, auth.ResourcePrincipal), map[string]any{
		"subjectKind": auth.SubjectKindUser, "subjectId": "adm", "verb": auth.VerbRead, "resourceType": auth.ResourcePrincipal,
		"effect": auth.GrantDeny, "active": true, "grantedBy": "share-directory-test",
	})
	previousGrants, previousMembers := auth.InstalledGrantSource(), auth.InstalledMembershipSource()
	t.Cleanup(func() { auth.SetGrantSource(previousGrants); auth.SetMembershipSource(previousMembers) })
	e.InstallGrantResolution()

	dir, err := e.shareDirectoryFor(ownSession(t, e, "adm", auth.RoleAdmin), false)
	require.NoError(t, err)
	require.False(t, dir.everyone, "precondition: the deny on reading people holds")
	require.False(t, dir.offersGroup("acct-third"), "a client's group adm is not in is offered to them")
	require.NotContains(t, knownGroupIds(dir), "acct-third")
	require.True(t, dir.offersPerson("member"), "the person list changed: a co-member of adm's group is not offered")
}

// THE SAME ANSWER ON EVERY REPLICA. Whether a client's group is offered is read
// from rows on each request (MayAccessAccountContent), never from memory one
// node holds: the account places a primary developer on one replica, and the
// directory the other replica builds at his next request offers the account's
// group; the account removes him there, and the other replica stops offering
// it. Nothing tells the second engine about either change.
func TestTheShareDirectoryFollowsAPlaceGivenOnAnotherReplica(t *testing.T) {
	a, b, _, _, _ := livenessEngines(t)
	t.Cleanup(a.cache.close)
	t.Cleanup(b.cache.close)
	seedHierarchy(t, a)
	seedBoundaryCast(t, a)
	offered := func(t *testing.T) bool {
		t.Helper()
		dir, err := b.shareDirectoryFor(ownSession(t, b, "dev", auth.RoleDeveloper), false)
		require.NoError(t, err)
		require.True(t, dir.everyone, "precondition: a primary developer sees everyone")
		return dir.offersGroup("acct-client")
	}
	require.False(t, offered(t), "precondition: dev is in no client account")

	_, err := accessChange(t, a, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"dev"}, "role": "viewer"})
	require.NoError(t, err)
	require.True(t, offered(t), "a place given on one replica did not offer the client's group on the other")

	_, err = accessChange(t, a, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"dev"}, "remove": true})
	require.NoError(t, err)
	require.False(t, offered(t), "a removal on one replica left the client's group offered on the other")
}

func groupCount(dir shareDirectory, group string) int {
	for _, g := range dir.groups {
		if g.Id == group {
			return g.Members
		}
	}
	return -1
}

// TestTheShareDirectoryIsAsBeforeForPeopleTheBoundaryDoesNotJudge: the
// client-group filter is for primary staff alone (the controller's ruling on
// Review R3, finding F4). Everybody the client boundary does not judge is
// offered every group they were offered before client approval: a client's own
// person who reads every principal is offered, and told the name of, another
// client's group; a person whose role is scoped to one account keeps their own
// group of another account; the operator credential keeps every group. The
// first two lost them to the filter, so each fails without the rule. The
// judged people keep the filter (the tests above).
func TestTheShareDirectoryIsAsBeforeForPeopleTheBoundaryDoesNotJudge(t *testing.T) {
	e, _, _ := hierarchyFixture(t)
	seedAccountOwnedBy(t, e, "client-owner", auth.Role("viewer"), "third", "Third")
	seedGroup(t, e, "acct-third", "Third", "account", "third")
	seedGroup(t, e, "third-team", "Third team", "custom", "third")
	seedMembership(t, e, "acct-third", "client-owner", "active")
	installScopedRole(t, "client-lead", "client")
	seedPrincipal(t, e, "scoped", auth.Role("client-lead"))
	seedMembership(t, e, "acct-client", "scoped", "active")
	seedMembership(t, e, "third-team", "scoped", "active")
	// member, the client's own viewer, may read every principal: a grant gives
	// it, as an administrator would.
	seedAuthorityFixture(t, e, conceptRbacGrant, auth.GrantRowID(auth.SubjectKindUser, "member", auth.VerbRead, auth.ResourcePrincipal), map[string]any{
		"subjectKind": auth.SubjectKindUser, "subjectId": "member", "verb": auth.VerbRead, "resourceType": auth.ResourcePrincipal,
		"effect": auth.GrantAllow, "active": true, "grantedBy": "share-directory-test",
	})
	previousGrants, previousMembers := auth.InstalledGrantSource(), auth.InstalledMembershipSource()
	t.Cleanup(func() { auth.SetGrantSource(previousGrants); auth.SetMembershipSource(previousMembers) })
	e.InstallGrantResolution()

	directory := func(t *testing.T, ctx context.Context) shareDirectory {
		t.Helper()
		dir, err := e.shareDirectoryFor(ctx, false)
		require.NoError(t, err)
		return dir
	}
	offered := func(t *testing.T, who string, dir shareDirectory, groups ...string) {
		t.Helper()
		for _, g := range groups {
			require.True(t, dir.offersGroup(g), "%s is not offered %s", who, g)
			require.Contains(t, knownGroupIds(dir), g, "%s cannot be told the name of %s", who, g)
		}
	}

	t.Run("a client's own person who reads every principal", func(t *testing.T) {
		// Every group, the other clients' among them, as before client approval.
		asMember := ownSession(t, e, "member", auth.Role("viewer"))
		require.False(t, e.humanContentOperator(asMember), "precondition: the boundary does not judge a client's own person")
		dir := directory(t, asMember)
		require.True(t, dir.everyone, "precondition: the grant lets member read every principal")
		offered(t, "the client's own member", dir, "acct-client", "acct-other", "acct-third", "third-team")
		require.Equal(t, 1, groupCount(dir, "acct-third"), "the client's own member is not told acct-third's count, its one active person, as before")
	})

	t.Run("a person whose role is scoped to client, in a group of third", func(t *testing.T) {
		// Their own group, as before client approval, although third is outside
		// their role's account.
		asScoped := ownSession(t, e, "scoped", auth.Role("client-lead"))
		require.False(t, e.humanContentOperator(asScoped), "precondition: the boundary does not judge a scoped role")
		dir := directory(t, asScoped)
		require.False(t, dir.everyone, "precondition: the scoped role does not read every principal")
		offered(t, "a person scoped to client", dir, "acct-client", "third-team")
	})

	t.Run("the operator credential", func(t *testing.T) {
		// Every group, as before: it was never narrowed, and stays so.
		operatorClaims := map[string]any{"sub": auth.OperatorSubject, "role": string(auth.RoleOwner), auth.OperatorClaimKey: map[string]any{"source": "operator_key"}}
		asOperator := contextWithAccountScopeMemo(auth.ContextWithAccess(auth.ContextWithClaims(context.Background(), operatorClaims), auth.FallbackFromClaims(operatorClaims)), e)
		offered(t, "the operator credential", directory(t, asOperator), "acct-client", "acct-other", "acct-third", "third-team")
	})
}
