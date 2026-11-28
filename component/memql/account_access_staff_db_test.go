package memql

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
)

// A primary role manages service settings; admitting people belongs to the client.
func TestAccountHierarchyServiceStaffMaySetCeilingOnly(t *testing.T) {
	e, account, revision := hierarchyFixture(t)
	seedPrincipal(t, e, "staff-dev", auth.RoleDeveloper)
	for actor, role := range map[string]auth.Role{"staff-dev": auth.RoleDeveloper, "primary-owner": auth.RoleOwner} {
		state, err := hierarchyCall(t, e, actor, role, account, nil)
		require.NoError(t, err)
		require.Equal(t, "", state["actorRole"])
		require.Equal(t, false, state["canManageMembers"])
		require.Equal(t, true, state["assignsApps"])
		for _, field := range []string{"people", "candidates", "invitations", "groups", "transferCandidates"} {
			require.Empty(t, state[field])
		}
		for _, operation := range []string{"members", "groupMembers", "transfer", "createGroup", "updateGroup", "groupApps", "revokeInvitation"} {
			_, err = hierarchyCall(t, e, actor, role, account, map[string]any{"revision": revision, "operation": operation, "userId": "member", "userIds": []string{"member", actor}, "role": "developer"})
			require.ErrorContains(t, err, "account_access_refused")
		}
	}
}

func TestAccountHierarchyStaffNeedsIndependentApproval(t *testing.T) {
	e, account, revision := hierarchyFixture(t)
	seedPrincipal(t, e, "staff-dev", auth.RoleDeveloper)
	// A historic unendorsed staff canonical membership cannot admit the person.
	seedMembership(t, e, "acct-client", "staff-dev", "active")
	state, err := hierarchyCall(t, e, "staff-dev", auth.RoleDeveloper, account, nil)
	require.NoError(t, err)
	require.Equal(t, false, state["canManageMembers"])
	change := func(actor string, role auth.Role, args map[string]any) error {
		args["revision"] = revision
		state, err = hierarchyCall(t, e, actor, role, account, args)
		if err == nil {
			revision = fmt.Sprint(state["revision"])
		}
		return err
	}
	require.NoError(t, change("client-owner", "viewer", map[string]any{"operation": "members", "userIds": []string{"staff-dev"}, "role": "developer"}))
	state, err = hierarchyCall(t, e, "staff-dev", auth.RoleDeveloper, account, nil)
	require.NoError(t, err)
	require.Equal(t, "developer", state["actorRole"])
	require.True(t, state["canManageMembers"].(bool))
	require.ErrorContains(t, change("staff-dev", auth.RoleDeveloper, map[string]any{"operation": "members", "userIds": []string{"member", "staff-dev"}, "role": "admin"}), "account_member_refused")
	require.ErrorContains(t, change("staff-dev", auth.RoleDeveloper, map[string]any{"operation": "transfer", "userId": "staff-dev"}), "account_transfer_refused")
	require.NoError(t, change("client-owner", "viewer", map[string]any{"operation": "transfer", "userId": "staff-dev"}))
	require.Equal(t, "staff-dev", state["ownerUserId"])
	require.NoError(t, change("staff-dev", auth.RoleDeveloper, map[string]any{"operation": "transfer", "userId": "client-owner"}))
	state, err = hierarchyCall(t, e, "staff-dev", auth.RoleDeveloper, account, nil)
	require.NoError(t, err)
	require.Equal(t, false, state["canManageMembers"], "handing a client over does not grant the departing primary operator Developer")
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

// A client's app list (its ceiling) is cluster staff's to set: the cluster
// owner's and, under D6, a cluster developer's. A client's own owner still
// distributes only what that list holds. The roster says which, so the
// Accounts screen offers Edit apps to exactly the people the engine accepts.
func TestAccountHierarchyStaffDeveloperAssignsClientApps(t *testing.T) {
	e, account, revision := hierarchyFixture(t)
	seedPrincipal(t, e, "staff-dev", auth.RoleDeveloper)

	state, err := hierarchyCall(t, e, "staff-dev", auth.RoleDeveloper, account, nil)
	require.NoError(t, err)
	require.Equal(t, true, state["assignsApps"])
	state, err = hierarchyCall(t, e, "client-owner", auth.Role("viewer"), account, nil)
	require.NoError(t, err)
	require.Equal(t, false, state["assignsApps"], "a client's own owner distributes the list, never widens it")

	state, err = hierarchyCall(t, e, "staff-dev", auth.RoleDeveloper, account, map[string]any{"revision": revision, "operation": "apps", "apps": []string{"app:deployables", "app:email", "app:files"}})
	require.NoError(t, err)
	require.ElementsMatch(t, []any{"app:deployables", "app:email", "app:files"}, state["apps"])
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

func TestAccountHierarchyInvitationRechecksCurrentClientAuthority(t *testing.T) {
	e, account, revision := hierarchyFixture(t)
	ctx := context.Background()
	groups := []string{"acct-" + account}
	seedPrincipal(t, e, "support", auth.RoleDeveloper)
	require.False(t, e.CanRedeemInvitationGroups(ctx, "support", groups))
	state, err := hierarchyCall(t, e, "client-owner", auth.Role("viewer"), account, map[string]any{"revision": revision, "operation": "members", "userIds": []string{"support"}, "role": "admin"})
	require.NoError(t, err)
	require.True(t, e.CanRedeemInvitationGroups(ctx, "support", groups))
	require.False(t, e.CanRedeemInvitationGroups(ctx, "support", []string{"acct-client", "acct-other"}))
	_, err = hierarchyCall(t, e, "client-owner", auth.Role("viewer"), account, map[string]any{"revision": state["revision"], "operation": "members", "userIds": []string{"support"}, "remove": true})
	require.NoError(t, err)
	require.False(t, e.CanRedeemInvitationGroups(ctx, "support", groups))
	_, err = e.Execute(auth.ContextWithInternalOrigin(auth.ContextWithSystemActor(ctx, "permission-test")), `mutation writeGroupMembership(membershipId:"acct-client-stranger",groupId:"acct-client",userId:"stranger",origin:"invitation",status:"active",accountId:"client",addedBy:"support")`)
	require.ErrorContains(t, err, "account_invitation_refused")
	_, err = e.Execute(auth.ContextWithInternalOrigin(auth.ContextWithSystemActor(ctx, "permission-test")), `mutation writeGroupMembership(membershipId:"acct-client-stranger",groupId:"acct-client",userId:"stranger",origin:"invitation",status:"active",accountId:"client",addedBy:"client-owner")`)
	require.NoError(t, err)
}

func TestAccountHierarchyGrantWriterRequiresClientApproval(t *testing.T) {
	e, account, _ := hierarchyFixture(t)
	seedPrincipal(t, e, "support", auth.RoleDeveloper)
	q := `mutation writeGrant(grantId:"test-grant",subjectKind:"group",subjectId:"acct-client",verb:"read",resourceType:"app:email",effect:"allow",grantedBy:"support")`
	_, err := e.Execute(auth.ContextWithInternalOrigin(rankActorCtx("support", auth.RoleDeveloper)), q)
	require.ErrorContains(t, err, "client_grant_refused")
	require.ErrorContains(t, rawInsertFor(t, rankActorCtx("primary-owner", auth.RoleOwner), e, conceptRbacGrant, "raw-grant", map[string]any{"subjectKind": "group", "subjectId": "acct-client", "verb": "read", "resourceType": "app:email", "effect": "allow", "active": true}), "account_grant_managed")
	err = validateAccountGrantAppend(auth.ContextWithInternalOrigin(rankActorCtx("primary-owner", auth.RoleOwner)), e.database(), "v1:rbac:role", nil, map[string]any{"slug": "operator-team", "accountId": account})
	require.ErrorContains(t, err, "client_grant_refused")
}

func TestAccountHierarchyManagerCannotWidenOwnApps(t *testing.T) {
	e, account, revision := hierarchyFixture(t)
	seedPrincipal(t, e, "support", auth.RoleDeveloper)
	state, err := hierarchyCall(t, e, "client-owner", auth.Role("viewer"), account, map[string]any{"revision": revision, "operation": "members", "userIds": []string{"support"}, "role": "admin"})
	require.NoError(t, err)
	state, err = hierarchyCall(t, e, "client-owner", auth.Role("viewer"), account, map[string]any{"revision": state["revision"], "operation": "createGroup", "name": "Support"})
	require.NoError(t, err)
	group := state["groupId"]
	state, err = hierarchyCall(t, e, "client-owner", auth.Role("viewer"), account, map[string]any{"revision": state["revision"], "operation": "groupMembers", "groupId": group, "userIds": []string{"support"}})
	require.NoError(t, err)
	_, err = hierarchyCall(t, e, "support", auth.RoleDeveloper, account, map[string]any{"revision": state["revision"], "operation": "groupApps", "groupId": group, "apps": []string{"app:email"}})
	require.ErrorContains(t, err, "account_group_refused")
	_, err = hierarchyCall(t, e, "support", auth.RoleDeveloper, account, map[string]any{"revision": state["revision"], "operation": "apps", "apps": []string{"app:email", "app:files"}})
	require.ErrorContains(t, err, "account_apps_self_grant")
	state, err = hierarchyCall(t, e, "primary-owner", auth.RoleOwner, account, map[string]any{"revision": state["revision"], "operation": "apps", "apps": []string{"app:email", "app:files"}})
	require.NoError(t, err)
	_, err = hierarchyCall(t, e, "support", auth.RoleDeveloper, account, map[string]any{"revision": state["revision"], "operation": "apps", "apps": []string{"app:email"}})
	require.NoError(t, err)
}
