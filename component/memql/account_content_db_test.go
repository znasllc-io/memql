package memql

import (
	"context"
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

func TestClientContentRequiresSeparateRole(t *testing.T) {
	e, writer, _, _, _ := livenessEngines(t)
	t.Cleanup(e.cache.close)
	t.Cleanup(writer.cache.close)
	const account = "content-client"
	const staff = "staff-owner"
	const client = "client-person"
	seedPrincipal(t, e, staff, auth.RoleOwner)
	seedPrincipal(t, e, client, auth.RoleWriter)
	seedGroup(t, e, "acct-"+account, "Client", "account", account)
	seedSiteFor(t, e, "client-page", client, account)
	seedSiteFor(t, e, "client-authored-by-staff", staff, account)
	seedSiteFor(t, e, "primary-page", client, "self")
	const file = "v1:library:file"
	fileRow := map[string]any{"ownerUserId": client, "name": "client-only", "accountId": account}
	seedAuthorityFixture(t, e, file, "client-file", fileRow)
	seedAuthorityFixture(t, e, file, "legacy-file", map[string]any{"ownerUserId": client, "name": "unassigned"})
	seedAuthorityFixture(t, e, file, "inferred-self-file", map[string]any{"ownerUserId": client, "name": "legacy inferred placement", "accountId": "self"})
	actor := rankActorCtx(staff, auth.RoleOwner)
	fresh := func() context.Context { return contextWithAccountScopeMemo(contextWithRankScopeMemo(actor, e), e) }
	access, _ := auth.AccessFromContext(actor)
	sub := e.SubscriptionRankContext(actor)
	payload, _ := json.Marshal(map[string]string{"ownerUserId": client, "accountId": account})
	siteQuery := func() bool { return sitesVisibleTo(t, e, staff, auth.RoleOwner)["client-page"] }
	files, err := e.Execute(actor, `concept=="v1:library:file"`)
	require.NoError(t, err)
	require.NotContains(t, resultBlob(t, files), "client-file")
	require.NotContains(t, resultBlob(t, files), "legacy-file")
	require.NotContains(t, resultBlob(t, files), "inferred-self-file")
	require.False(t, siteQuery())
	require.False(t, sitesVisibleTo(t, e, staff, auth.RoleOwner)["client-authored-by-staff"])
	require.True(t, sitesVisibleTo(t, e, staff, auth.RoleOwner)["primary-page"])
	require.False(t, e.OrganizationCapable(actor, account, auth.VerbRead, auth.ResourceData))
	require.False(t, e.MayAccessAccountContent(actor, account))
	_, err = e.Execute(actor, `update("v1:platform:site", id="client-page", payload={"title":"updated"})`)
	require.Error(t, err)
	require.Equal(t, rowAuthzDeny, rowAuthzAdmits(fresh(), conceptPlatformSite, "client-page", payload))
	require.Equal(t, SubscriptionDeny, AdmitSubscriptionRow(sub, access, conceptPlatformSite, "client-page", payload))

	record := func(status, approval string) {
		seedAuthorityFixture(t, writer, conceptIdentityGroupMembership, "approved-staff-membership", map[string]any{"groupId": "acct-" + account, "userId": staff, "status": status, "organizationRole": "viewer", "clientApprovedBy": approval, "allowedApps": []string{"app:deployables"}})
	}
	record("active", "")
	require.False(t, siteQuery(), "legacy placement is not independent consent")
	require.NotContains(t, e.ResolveAccessGrant(actor).AccountIDs, account)
	require.Empty(t, e.ResolveAccessGrant(actor).Groups)
	seedAuthorityFixture(t, writer, conceptIdentityGroupMembership, "approved-staff-membership", map[string]any{"groupId": "acct-" + account, "userId": staff, "status": "active", "organizationRole": "viewer", "clientApprovedBy": client})
	globalAllow := auth.Decision{Resource: "app:deployables", Verb: auth.VerbRead, Source: auth.SourceUser, SourceId: staff, Held: true}
	subject, _ := auth.SubjectFromContext(actor)
	require.False(t, e.accountHierarchyDecision(actor, account, subject, globalAllow).Held, "a global user allow is not the client's legacy app assignment")
	record("active", client)
	require.True(t, e.MayAccessAccountContent(actor, account))
	require.True(t, e.OrganizationCapable(actor, account, auth.VerbRead, auth.ResourceData))
	require.False(t, e.OrganizationCapable(actor, account, auth.VerbUpdate, auth.ResourceData))
	require.True(t, siteQuery())
	grant := e.ResolveAccessGrant(actor)
	require.False(t, grant.EveryAccount)
	require.Contains(t, grant.AccountIDs, account)
	files, err = e.Execute(actor, `concept=="v1:library:file"`)
	require.NoError(t, err)
	require.NotContains(t, resultBlob(t, files), "client-file", "membership is not ownership of personal files")
	require.Equal(t, SubscriptionAdmit, AdmitSubscriptionRow(sub, access, conceptPlatformSite, "client-page", payload))
	_, err = e.Execute(actor, `update("v1:platform:site", id="client-page", payload={"title":"updated"})`)
	require.Error(t, err, "an account viewer cannot write")
	record("removed", client)
	require.False(t, siteQuery(), "cached results must not outlive consent")
	require.Equal(t, SubscriptionDeny, AdmitSubscriptionRow(sub, access, conceptPlatformSite, "client-page", payload))
	systemResult, err := e.Execute(groupSeedCtx(), fmt.Sprintf("concept==%q", conceptPlatformSite))
	require.NoError(t, err)
	require.Contains(t, resultBlob(t, systemResult), "client-page")
}

func TestTeamCalendarRequiresCurrentMembershipForAuthorsAndPeers(t *testing.T) {
	e, account, revision := hierarchyFixture(t)
	customer := "client-owner"
	saved, err := hierarchyCall(t, e, "primary-owner", auth.RoleOwner, account, map[string]any{"operation": "apps", "revision": revision, "apps": []string{"app:calendar"}})
	require.NoError(t, err)
	_, err = hierarchyCall(t, e, customer, "viewer", account, map[string]any{"operation": "members", "revision": saved["revision"], "role": "developer", "apps": []string{"app:calendar"}, "userIds": []string{"developer-a", "developer-b"}})
	require.NoError(t, err)
	actor := rankActorCtx("developer-a", "viewer")
	access, _ := auth.AccessFromContext(actor)
	sub := e.SubscriptionRankContext(actor)
	selected := conceptAccountsAccount + ":" + account
	var authorPayload []byte
	for _, owner := range []string{customer, "developer-b", "developer-a"} {
		p := map[string]any{"ownerUserId": conceptIdentityUser + ":" + owner, "accountId": selected, "title": "Shared by " + owner, "startsAt": "2026-11-10T13:00:00Z", "source": "native"}
		seedAuthorityFixture(t, e, accountCalendarConcept, "shared-"+owner, p)
		seedAuthorityFixture(t, e, "v1:calendar:calendarEvent", "personal-"+owner, p)
		authorPayload, _ = json.Marshal(p)
	}
	for _, owner := range []string{customer, "developer-b", "developer-a"} {
		r, err := e.Execute(actor, fmt.Sprintf("query accountCalendarEventById(accountId:%q,eventId:%q)", selected, accountCalendarConcept+":shared-"+owner))
		require.NoError(t, err)
		require.Len(t, MaterializeRows(r.OutputPayload()), 1)
	}
	personal, err := e.Execute(actor, `concept=="v1:calendar:calendarEvent"`)
	require.NoError(t, err)
	require.NotContains(t, resultBlob(t, personal), "personal-"+customer)
	require.NotContains(t, resultBlob(t, personal), "personal-developer-b")
	sharedId := accountCalendarConcept + ":shared-developer-a"
	require.Equal(t, SubscriptionAdmit, AdmitSubscriptionRow(sub, access, accountCalendarConcept, sharedId, authorPayload))
	// An unrelated custom group still places this user in the account. Removing
	// the canonical member must still end Calendar access, including own events.
	seedGroup(t, e, "client-list", "List", "custom", account)
	seedMembership(t, e, "client-list", "developer-a", "active")
	seedMembership(t, e, "acct-"+account, "developer-a", "removed")
	r, err := e.Execute(actor, fmt.Sprintf("query accountCalendarEventById(accountId:%q,eventId:%q)", selected, sharedId))
	require.NoError(t, err)
	require.Empty(t, MaterializeRows(r.OutputPayload()))
	raw, err := e.Execute(actor, `concept=="v1:calendar:accountCalendarEvent"`)
	require.NoError(t, err)
	require.NotContains(t, resultBlob(t, raw), "shared-developer-a")
	require.Equal(t, SubscriptionDeny, AdmitSubscriptionRow(sub, access, accountCalendarConcept, sharedId, authorPayload))
	stored, ok, err := authorityRow(context.Background(), e.database(), accountCalendarConcept, sharedId)
	require.NoError(t, err)
	require.True(t, ok)
	ctx := contextWithAccountScopeMemo(actor, e)
	b, err := e.buildGraphBundle(ctx, []memorynodes.MemoryNode{stored}, 1, nil)
	require.NoError(t, err)
	require.Empty(t, b.Nodes)
	require.Empty(t, b.RootIds)
	require.Empty(t, b.Edges)
}

func TestClientDirectoryPagesOnlyServiceFields(t *testing.T) {
	e := hierarchyTestEngine(t)
	seedPrincipal(t, e, "staff", auth.RoleDeveloper)
	actor := rankActorCtx("staff", auth.RoleDeveloper)
	for i := 0; i < 12; i++ {
		status := "active"
		if i == 11 {
			status = "archived"
		}
		id := fmt.Sprintf("client-%02d", i)
		seedAuthorityFixture(t, e, conceptAccountsAccount, id, map[string]any{"name": "Same display", "status": status, "notes": "private"})
	}
	page := func(args map[string]any) map[string]any {
		t.Helper()
		rows, err := e.clientAccountDirectoryPage(actor, args, 0)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		return accountRowPayload(rows[0])
	}
	first := page(map[string]any{"search": "display"})
	rows := first["accounts"].([]any)
	require.Len(t, rows, 10)
	require.Equal(t, map[string]any{"id": "client-00", "name": "Same display", "status": "active"}, rows[0])
	require.Equal(t, "client-09", rows[9].(map[string]any)["id"])
	second := page(map[string]any{"search": "display", "cursor": first["nextCursor"]})
	require.Len(t, second["accounts"], 1)
	require.Equal(t, "client-10", second["accounts"].([]any)[0].(map[string]any)["id"])
	require.Empty(t, second["nextCursor"])
	_, err := e.clientAccountDirectoryPage(actor, map[string]any{"search": "different", "cursor": first["nextCursor"]}, 0)
	require.Error(t, err)
	archived := page(map[string]any{"search": "client-11", "includeArchived": true})
	require.Len(t, archived["accounts"], 1)
	_, err = e.clientAccountDirectoryPage(rankActorCtx("staff", auth.RoleWriter), nil, 0)
	require.Error(t, err)
}

func TestBadgeConsentUsesActualMembershipAndCredentialCeiling(t *testing.T) {
	e, account, revision := hierarchyFixture(t)
	badgeFor := func(user string) context.Context {
		t.Helper()
		now := time.Now()
		ac, err := auth.VerifyForwardedAuthority(auth.ForwardedAuthority{
			Version: auth.ForwardedAuthorityVersion, Kind: auth.ForwardedPrincipalUser,
			Subject: conceptIdentityUser + ":" + user, PrimaryEmail: user + "@example.test",
			Role: auth.RoleReader, CredentialClass: auth.ForwardedClassBadge, RoleCeiling: auth.RoleReader,
			ExpiresAt: now.Add(time.Minute), AssertedAt: now,
		}, now)
		require.NoError(t, err)
		return auth.ContextWithAccess(context.Background(), ac)
	}
	staff := badgeFor("primary-owner")
	require.True(t, e.humanContentOperator(staff))
	require.False(t, e.MayAccessAccountContent(staff, account))
	require.False(t, e.ResolveAccessGrant(staff).EveryAccount)
	require.NotContains(t, e.ResolveAccessGrant(staff).AccountIDs, account)
	seedSiteFor(t, e, "private-site", "member", account)
	raw := func(ctx context.Context) string {
		r, err := e.Execute(ctx, `concept=="v1:platform:site"`)
		require.NoError(t, err)
		return resultBlob(t, r)
	}
	require.NotContains(t, raw(staff), "private-site")
	owner := "client-owner"
	_, err := hierarchyCall(t, e, owner, auth.Role("viewer"), account, map[string]any{
		"operation": "members", "revision": revision, "userIds": []string{"primary-owner"},
		"role": "developer", "apps": []string{"app:deployables"},
	})
	require.NoError(t, err)
	require.True(t, e.MayAccessAccountContent(staff, account))
	require.True(t, e.OrganizationCapable(staff, account, auth.VerbRead, auth.ResourceData))
	for _, c := range []context.Context{staff, badgeFor(owner)} {
		require.False(t, e.OrganizationCapable(c, account, auth.VerbUpdate, auth.ResourceData))
		require.False(t, e.OrganizationCapable(c, account, auth.VerbUpdate, "group"))
		require.False(t, e.OrganizationCapable(c, account, auth.VerbExecute, "app:deployables/publish"))
	}
	require.True(t, e.OrganizationCapable(rankActorCtx("primary-owner", auth.RoleOwner), account, auth.VerbUpdate, auth.ResourceData), "the local developer role is effective on the full session")
	require.NotEqual(t, actorCacheKeyComponent(staff), actorCacheKeyComponent(rankActorCtx(conceptIdentityUser+":primary-owner", auth.RoleReader)))
	seedPrincipal(t, e, "primary-developer-a", auth.RoleDeveloper)
	seedPrincipal(t, e, "primary-developer-b", auth.RoleDeveloper)
	peerBadge := badgeFor("primary-developer-a")
	peers, ok := e.developerPeerOwners(peerBadge)
	require.True(t, ok)
	require.Contains(t, peers, "primary-developer-b", "the terminal role cannot remove primary developer peer privacy")
	seedSiteFor(t, e, "peer-private-site", "primary-developer-b", "self")
	require.NotContains(t, raw(peerBadge), "peer-private-site")

}
