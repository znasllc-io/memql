package memql

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
)

// PRIMARY STAFF AND A CLIENT ACCOUNT'S PEOPLE (client approval design, step 1,
// "Administering a client account from outside it", D14; Task B4).
//
// The standing staff rule (groups-and-grants design, D6) let a cluster
// developer nobody placed manage every client account as its Developer. Client
// approval ends that: a primary developer manages a client account's people
// only once the account has added them, and then exactly as the role it gave
// them allows. What staff keep from outside is the account itself (its name,
// contact, domain, archive) and its app list. These tests hold both halves on
// the hierarchy, and that the primary account keeps its own rule.
func TestAPrimaryDeveloperManagesAClientAccountOnlyOnceAdded(t *testing.T) {
	e, account, _ := hierarchyFixture(t)
	seedPrincipal(t, e, "staff-dev", auth.RoleDeveloper)
	seedPrincipal(t, e, "cluster-admin", auth.RoleAdmin)

	// Outside: the reduced answer, and no change to its people.
	state, err := hierarchyCall(t, e, "staff-dev", auth.RoleDeveloper, account, nil)
	require.NoError(t, err, "a primary developer still reads a client account's app list")
	require.Equal(t, "", state["actorRole"])
	requireNoPeople(t, state)
	_, err = accessChange(t, e, "staff-dev", auth.RoleDeveloper, account, map[string]any{"operation": "members", "userIds": []string{"member"}, "role": "member"})
	require.ErrorContains(t, err, "account_access_refused")
	_, err = hierarchyCall(t, e, "cluster-admin", auth.RoleAdmin, account, nil)
	require.ErrorContains(t, err, "account_access_refused", "a primary admin outside holds neither power")

	// The account's owner adds them as its Developer.
	_, err = accessChange(t, e, "client-owner", clientOwnerRole, account, map[string]any{"operation": "members", "userIds": []string{"staff-dev"}, "role": "developer"})
	require.NoError(t, err)
	state, err = hierarchyCall(t, e, "staff-dev", auth.RoleDeveloper, account, nil)
	require.NoError(t, err)
	require.Equal(t, "developer", state["actorRole"])
	require.Equal(t, true, state["canManageMembers"])

	staff := func(args map[string]any) (map[string]any, error) {
		return accessChange(t, e, "staff-dev", auth.RoleDeveloper, account, args)
	}
	// People below Developer: a member's role and apps within the ceiling.
	_, err = staff(map[string]any{"operation": "members", "userIds": []string{"member"}, "role": "member", "apps": []string{"app:deployables"}})
	require.NoError(t, err)
	// Somebody who is not in the account yet, as a primary developer brings
	// in a person from outside the cluster's staff -- now only from inside.
	_, err = staff(map[string]any{"operation": "members", "userIds": []string{"stranger"}, "role": "viewer"})
	require.NoError(t, err)
	// Never the client's owner.
	_, err = staff(map[string]any{"operation": "members", "userIds": []string{"client-owner"}, "role": "viewer"})
	require.ErrorContains(t, err, "account_member_refused")
	// Never a peer: a client Developer is not below a Developer.
	_, err = accessChange(t, e, "client-owner", clientOwnerRole, account, map[string]any{"operation": "members", "userIds": []string{"developer-a"}, "role": "developer"})
	require.NoError(t, err)
	_, err = staff(map[string]any{"operation": "members", "userIds": []string{"developer-a"}, "role": "viewer"})
	require.ErrorContains(t, err, "account_member_refused")
	// Ownership stays the owner's to transfer.
	_, err = staff(map[string]any{"operation": "transfer", "userId": "member"})
	require.ErrorContains(t, err, "account_transfer_refused")
}

// D6 is about client accounts. On the primary account a membership change
// also rewrites the person's cluster role, so placing somebody who is not yet
// in it stays the cluster owner's, exactly as before the staff rule.
func TestAccountHierarchyStaffRuleStaysOffThePrimaryAccount(t *testing.T) {
	e, _, _ := hierarchyFixture(t)
	seedPrincipal(t, e, "staff-dev", auth.RoleDeveloper)
	seedAccountOwnedBy(t, e, "primary-owner", auth.RoleOwner, "self", "Primary")
	seedGroup(t, e, "acct-self", "Primary", "account", "self")
	state, err := hierarchyCall(t, e, "staff-dev", auth.RoleDeveloper, "self", nil)
	require.NoError(t, err)
	for _, c := range state["candidates"].([]any) {
		require.NotEqual(t, "client-owner", c.(map[string]any)["id"], "staff are offered nobody outside the primary account")
	}
	_, err = hierarchyCall(t, e, "staff-dev", auth.RoleDeveloper, "self", map[string]any{"revision": fmt.Sprint(state["revision"]), "operation": "members", "userIds": []string{"client-owner"}, "role": "admin"})
	require.ErrorContains(t, err, "account_member_refused")
	row, _, err := authorityRow(context.Background(), e.database(), conceptIdentityUser, "client-owner")
	require.NoError(t, err)
	require.Equal(t, "viewer", accountRowPayload(row)["role"], "a refused change must leave the cluster role alone")
}

// From outside, a primary developer is offered nobody. Added as a Developer,
// they are offered both a stranger and a fellow primary developer, and place
// the peer below themselves only: a Developer gives Admin, never Developer
// (D8).
func TestAPrimaryDeveloperInTheAccountPlacesStaffBelowThemselves(t *testing.T) {
	e, account, _ := hierarchyFixture(t)
	seedPrincipal(t, e, "staff-dev", auth.RoleDeveloper)
	seedPrincipal(t, e, "staff-dev-2", auth.RoleDeveloper)
	state, err := hierarchyCall(t, e, "staff-dev", auth.RoleDeveloper, account, nil)
	require.NoError(t, err)
	require.Empty(t, rosterEntries(t, state, "candidates"), "a primary developer outside the account is offered nobody")

	_, err = accessChange(t, e, "client-owner", clientOwnerRole, account, map[string]any{"operation": "members", "userIds": []string{"staff-dev"}, "role": "developer"})
	require.NoError(t, err)
	state, err = hierarchyCall(t, e, "staff-dev", auth.RoleDeveloper, account, nil)
	require.NoError(t, err)
	candidates := rosterEntries(t, state, "candidates")
	require.Contains(t, candidates, "stranger", "people outside the client are offered")
	require.Contains(t, candidates, "staff-dev-2", "a fellow primary developer is offered")
	require.NotContains(t, candidates, "staff-dev", "nor the actor")

	_, err = accessChange(t, e, "staff-dev", auth.RoleDeveloper, account, map[string]any{"operation": "members", "userIds": []string{"staff-dev-2"}, "role": "developer"})
	require.ErrorContains(t, err, "account_member_refused", "a Developer gave a Developer place")
	_, err = accessChange(t, e, "staff-dev", auth.RoleDeveloper, account, map[string]any{"operation": "members", "userIds": []string{"staff-dev-2"}, "role": "admin"})
	require.NoError(t, err)
	require.Equal(t, auth.AccountAdmin, inAccountOf(t, e, account, "staff-dev-2"))
	require.Equal(t, "staff-dev", membershipRow(t, e, "acct-"+account, "staff-dev-2")["clientApprovedBy"])
}

// Inside a client account the role each person holds THERE decides what they
// may do to its people, and a primary rank adds nothing on either side. A
// primary developer placed as Admin manages a fellow primary developer the
// account made a Viewer, and no one at or above Admin; the cluster owner, a
// Developer there by the transfer, manages a Viewer and not a client's own
// Developer. Both through the account's own group and a custom group of it.
func TestInsideAClientAccountThePrimaryRankAddsNothing(t *testing.T) {
	for _, operation := range []string{"members", "groupMembers"} {
		for _, remove := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/remove=%t", operation, remove), func(t *testing.T) {
				e, account, _ := hierarchyFixture(t)
				seedPrincipal(t, e, "staff-dev", auth.RoleDeveloper)
				// Promoted after the account made them a Viewer: the place
				// still counts (the account's owner approved it) and is still
				// a Viewer's.
				seedPrincipal(t, e, "developer-a", auth.RoleDeveloper)
				require.Equal(t, auth.AccountViewer, inAccountOf(t, e, account, "developer-a"))
				seedGroup(t, e, "staff-team", "Staff team", "custom", account)
				for _, uid := range []string{"developer-a", "developer-b"} {
					seedMembership(t, e, "staff-team", uid, "active")
				}
				_, err := accessChange(t, e, "client-owner", clientOwnerRole, account, map[string]any{"operation": "members", "userIds": []string{"developer-b"}, "role": "developer"})
				require.NoError(t, err)
				change := func(user string, role auth.Role, target string) error {
					_, err := accessChange(t, e, user, role, account, map[string]any{
						"operation": operation, "groupId": "staff-team", "userIds": []string{target}, "role": "member", "remove": remove,
					})
					return err
				}

				// Outside the account, the primary rank opens nothing.
				require.ErrorContains(t, change("staff-dev", auth.RoleDeveloper, "developer-a"), "account_access_refused")
				_, err = accessChange(t, e, "client-owner", clientOwnerRole, account, map[string]any{"operation": "members", "userIds": []string{"staff-dev"}, "role": "admin"})
				require.NoError(t, err)
				// As Admin: a Viewer yes, a Developer no.
				require.ErrorContains(t, change("staff-dev", auth.RoleDeveloper, "developer-b"), "account_member_refused")
				require.NoError(t, change("staff-dev", auth.RoleDeveloper, "developer-a"))

				// The cluster owner, a Developer of the account: a client's own
				// Developer is his peer there, whatever his cluster role.
				require.ErrorContains(t, change("primary-owner", auth.RoleOwner, "developer-b"), "account_member_refused")
				require.NoError(t, change("primary-owner", auth.RoleOwner, "member"))
			})
		}
	}
}

func TestAccountHierarchyStaffRequiresActiveUnscopedRank(t *testing.T) {
	for _, tc := range []struct {
		name, role, scope string
		active, deleted   bool
		developerActive   bool
	}{
		{name: "inactive", role: "developer", developerActive: true},
		{name: "deleted", role: "developer", active: true, deleted: true, developerActive: true},
		{name: "scoped developer", role: "developer", active: true, scope: "client", developerActive: true},
		{name: "missing developer rank", role: "unranked", active: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e, account, revision := hierarchyFixture(t)
			seedAuthorityFixture(t, e, conceptIdentityUser, "not-staff", map[string]any{
				"role": tc.role, "active": tc.active, "deleted": tc.deleted,
			})
			prior := auth.InstalledCapabilityCatalog()
			auth.SetCapabilityCatalog(buildRbacCatalog(roleNodes(
				roleRow{id: "owner", slug: "owner", rank: 400, active: true},
				roleRow{id: "developer", slug: "developer", rank: 300, active: tc.developerActive, account: tc.scope},
				roleRow{id: "unranked", slug: "unranked", rank: 0, active: true},
			), nil))
			t.Cleanup(func() { auth.SetCapabilityCatalog(prior) })
			_, err := hierarchyCall(t, e, "not-staff", auth.Role(tc.role), account, nil)
			require.ErrorContains(t, err, "account_access_refused")
			_, err = hierarchyCall(t, e, "not-staff", auth.Role(tc.role), account, map[string]any{
				"revision": revision, "operation": "apps", "apps": []string{"app:files"},
			})
			require.ErrorContains(t, err, "account_access_refused")
		})
	}
}

// A primary developer the account added as its Developer manages its groups
// within the account, exactly as a client's own Developer does. From outside,
// they make none.
func TestAccountHierarchyStaffManagesGroupsWithinTheAccount(t *testing.T) {
	e, account, revision := hierarchyFixture(t)
	seedPrincipal(t, e, "staff-dev", auth.RoleDeveloper)
	seedGroup(t, e, "other-team", "Other team", "custom", "other")
	staff := func(args map[string]any) (map[string]any, error) {
		t.Helper()
		args["revision"] = revision
		state, err := hierarchyCall(t, e, "staff-dev", auth.RoleDeveloper, account, args)
		if err == nil {
			revision = fmt.Sprint(state["revision"])
		}
		return state, err
	}
	_, err := staff(map[string]any{"operation": "createGroup", "name": "Outsiders"})
	require.ErrorContains(t, err, "account_access_refused", "a primary developer outside the account made one of its groups")
	placeStaff(t, e, account, "staff-dev", auth.AccountDeveloper)

	_, err = staff(map[string]any{"operation": "members", "userIds": []string{"member"}, "role": "member"})
	require.NoError(t, err)
	state, err := staff(map[string]any{"operation": "createGroup", "name": "Reviewers"})
	require.NoError(t, err)
	groupID := fmt.Sprint(state["groupId"])
	_, err = staff(map[string]any{"operation": "groupMembers", "groupId": groupID, "userIds": []string{"member"}})
	require.NoError(t, err)
	_, err = staff(map[string]any{"operation": "groupApps", "groupId": groupID, "apps": []string{"app:deployables"}})
	require.NoError(t, err)
	memberCtx := contextWithAccountScopeMemo(rankActorCtx("member", auth.Role("viewer")), e)
	require.True(t, e.OrganizationCapable(memberCtx, account, auth.VerbRead, "app:deployables"))
	require.False(t, e.OrganizationCapable(memberCtx, account, auth.VerbRead, "app:files"))
	_, err = staff(map[string]any{"operation": "groupApps", "groupId": groupID, "apps": []string{"app:files"}})
	require.ErrorContains(t, err, "account_apps_refused")
	for _, target := range []string{"client-owner", "stranger"} {
		_, err = staff(map[string]any{"operation": "groupMembers", "groupId": groupID, "userIds": []string{target}})
		require.ErrorContains(t, err, "account_member_refused")
	}
	for _, operation := range []string{"groupMembers", "groupApps"} {
		_, err = staff(map[string]any{"operation": operation, "groupId": "other-team", "userIds": []string{"member"}, "apps": []string{"app:deployables"}})
		require.ErrorContains(t, err, "account_group_refused")
	}
	_, err = staff(map[string]any{"operation": "groupMembers", "groupId": groupID, "userIds": []string{"member"}, "remove": true})
	require.NoError(t, err)
	row, found, err := authorityRow(context.Background(), e.database(), conceptIdentityGroupMembership, groupID+"-member")
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "removed", accountRowPayload(row)["status"])
}

// A client's app list (its ceiling) is primary staff's to set from outside the
// account (D14): the cluster owner's and a cluster developer's, never a
// cluster admin's. A client's own owner still distributes only what that list
// holds. The roster says which, so the Accounts screen offers Edit apps to
// exactly the people the engine accepts, and a developer outside reads the
// list and no person.
func TestPrimaryStaffStillSetAClientAccountsApps(t *testing.T) {
	e, account, revision := hierarchyFixture(t)
	seedPrincipal(t, e, "staff-dev", auth.RoleDeveloper)
	seedPrincipal(t, e, "cluster-admin", auth.RoleAdmin)

	state, err := hierarchyCall(t, e, "staff-dev", auth.RoleDeveloper, account, nil)
	require.NoError(t, err)
	require.Equal(t, true, state["assignsApps"])
	requireNoPeople(t, state)
	state, err = hierarchyCall(t, e, "client-owner", auth.Role("viewer"), account, nil)
	require.NoError(t, err)
	require.Equal(t, false, state["assignsApps"], "a client's own owner distributes the list, never widens it")
	_, err = hierarchyCall(t, e, "cluster-admin", auth.RoleAdmin, account, nil)
	require.ErrorContains(t, err, "account_access_refused")
	_, err = hierarchyCall(t, e, "cluster-admin", auth.RoleAdmin, account, map[string]any{"revision": revision, "operation": "apps", "apps": []string{"app:deployables"}})
	require.ErrorContains(t, err, "account_access_refused")

	state, err = hierarchyCall(t, e, "staff-dev", auth.RoleDeveloper, account, map[string]any{"revision": revision, "operation": "apps", "apps": []string{"app:deployables", "app:email", "app:files"}})
	require.NoError(t, err)
	require.ElementsMatch(t, []any{"app:deployables", "app:email", "app:files"}, state["apps"])
	requireNoPeople(t, state)
	// The widened list reaches the client: its owner can now hand Files on.
	state, err = hierarchyCall(t, e, "client-owner", auth.Role("viewer"), account, map[string]any{"revision": fmt.Sprint(state["revision"]), "operation": "members", "userIds": []string{"member"}, "role": "member", "apps": []string{"app:files"}})
	require.NoError(t, err)
	memberCtx := contextWithAccountScopeMemo(rankActorCtx("member", auth.Role("viewer")), e)
	require.True(t, e.OrganizationCapable(memberCtx, account, auth.VerbRead, "app:files"))
	// A client's own Developer is not staff: it distributes the list, never sets it.
	state, err = hierarchyCall(t, e, "client-owner", auth.Role("viewer"), account, map[string]any{"revision": fmt.Sprint(state["revision"]), "operation": "members", "userIds": []string{"developer-a"}, "role": "developer"})
	require.NoError(t, err)
	_, err = hierarchyCall(t, e, "developer-a", auth.Role("viewer"), account, map[string]any{"revision": fmt.Sprint(state["revision"]), "operation": "apps", "apps": []string{"app:deployables"}})
	require.ErrorContains(t, err, "account_apps_refused")
}

// THE CLIENT ONBOARDING A PRIMARY DEVELOPER DOES ALONE, end to end on the
// engine, in the account they created: the primary owner stands in as its
// owner and the creator is its Developer (Task A2), and as that Developer they
// give the client its apps, pass the invitation authority, place the arrival,
// raise them to Admin, and the client opens exactly those apps. The identity
// half of the invitation (a manager whose actorRole is "developer" may issue a
// Viewer invitation into the client's account group) is
// TestAccountManagerInvitationIsBoundedByCurrentAccountAuthority in
// component/identity/adminops; this test proves the engine gives the creator
// exactly the actorRole and group that test admits.
func TestAPrimaryDeveloperOnboardsTheClientTheyCreated(t *testing.T) {
	e, _, _ := hierarchyFixture(t)
	seedAccountOwnedBy(t, e, "primary-owner", auth.RoleOwner, "self", "Primary")
	seedPrincipal(t, e, "staff-dev", auth.RoleDeveloper)
	seedPrincipal(t, e, "new-client", auth.Role("viewer"))
	standInCreate(t, e, "staff-dev", auth.RoleDeveloper, "onboarded", "Onboarded")
	// In a running cluster ensureAccountGroup writes the group right after the
	// account; this engine runs no automations, so the test writes it.
	seedGroup(t, e, "acct-onboarded", "Onboarded", "account", "onboarded")
	require.Equal(t, "primary-owner", storedAccountOwner(t, e, "onboarded"))
	require.Equal(t, auth.AccountDeveloper, inAccountOf(t, e, "onboarded", "staff-dev"))
	staff := func(args map[string]any) map[string]any {
		t.Helper()
		var state map[string]any
		var err error
		if args == nil {
			state, err = hierarchyCall(t, e, "staff-dev", auth.RoleDeveloper, "onboarded", nil)
		} else {
			state, err = accessChange(t, e, "staff-dev", auth.RoleDeveloper, "onboarded", args)
		}
		require.NoError(t, err)
		return state
	}

	// 1. The client's apps: Files (sharing is its part), Email, Deployables
	//    (reviews, sales and the store are its parts).
	staff(map[string]any{"operation": "apps", "apps": []string{"app:deployables", "app:email", "app:files"}})

	// 2. The two answers an invitation into the account reads from its roster
	//    (component/identity/adminops, account_role_invitation.go).
	state := staff(nil)
	require.Equal(t, "developer", state["actorRole"])
	groups := map[any]bool{}
	for _, g := range state["groups"].([]any) {
		groups[g.(map[string]any)["id"]] = true
	}
	require.True(t, groups["acct-onboarded"], "the client's account group is one its creator may invite into")

	// 3. The accepted invitation places the arrival in that group, as a Viewer.
	seedMembership(t, e, "acct-onboarded", "new-client", "active")
	state = staff(nil)
	roles := map[any]any{}
	for _, p := range state["people"].([]any) {
		roles[p.(map[string]any)["id"]] = p.(map[string]any)["role"]
	}
	require.Equal(t, "viewer", roles["new-client"])

	// 4. The creator raises them to Admin.
	staff(map[string]any{"operation": "members", "userIds": []string{"new-client"}, "role": "admin"})

	// 5. The client opens exactly the apps on the list, with write where it matters.
	ctx := contextWithAccountScopeMemo(rankActorCtx("new-client", auth.Role("viewer")), e)
	require.True(t, e.OrganizationCapable(ctx, "onboarded", auth.VerbRead, "app:files"))
	require.True(t, e.OrganizationCapable(ctx, "onboarded", auth.VerbExecute, "app:files/share"))
	require.True(t, e.OrganizationCapable(ctx, "onboarded", auth.VerbRead, "app:email"))
	require.True(t, e.OrganizationCapable(ctx, "onboarded", auth.VerbRead, "app:deployables/reviews"))
	require.False(t, e.OrganizationCapable(ctx, "onboarded", auth.VerbRead, "app:pipelines"), "nothing beyond the client's list")
	require.False(t, e.OrganizationCapable(ctx, "other", auth.VerbRead, "app:files"), "nothing in another client's account")
}
