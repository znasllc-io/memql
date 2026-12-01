package memql

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
)

// THE ROLE INSIDE A CLIENT ACCOUNT, AND ADMINISTERING ONE FROM OUTSIDE (client
// approval design, step 1, "How much and how long" and "Administering a client
// account from outside it",
// docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md).
//
// Inside a client account a primary person has exactly the role the account
// gave them, and their primary rank adds nothing: one added as a Viewer views.
// Only that role binds them there. The account's app list and their app
// assignment do not (the controller's ruling; whether they should is the
// owner's to decide, and TestAPlacedPrimaryDeveloperOpensWhatTheirClusterRoleHolds
// pins the limit the documents state). A primary person the account did not add
// is barred from every decision about it. From outside, primary staff keep what
// D14 keeps: creating the account, editing its name, contact and domain and
// archiving it, and, from developer rank, setting its app list; the primary
// owner also sees its people and replaces its owner (step 2,
// account_owner_change_db_test.go). Adding or removing its people,
// its groups and its invitations, and opening its door by domain, are its
// managers' alone.
//
// THE CAST is boundaryCast (client_boundary_reads_db_test.go), plus dev2, a
// second primary developer in no account. Account access is called through
// hierarchyCall and accessChange; a decision is asked in the person's own
// session (ownSession).

// roleCast is boundaryCast plus dev2.
func roleCast(t *testing.T) *MemQLEngine {
	t.Helper()
	e := boundaryCast(t)
	seedPrincipal(t, e, "dev2", auth.RoleDeveloper)
	return e
}

// rosterEntries is one list of a roster ("people" or "candidates") keyed by
// person id.
func rosterEntries(t *testing.T, roster map[string]any, key string) map[string]map[string]any {
	t.Helper()
	list, ok := roster[key].([]any)
	require.True(t, ok, "the roster's %s is not a list: %#v", key, roster[key])
	out := map[string]map[string]any{}
	for _, raw := range list {
		entry, ok := raw.(map[string]any)
		require.True(t, ok, "a roster entry is not an object: %#v", raw)
		out[stringFromAny(entry["id"])] = entry
	}
	return out
}

// requireNoPeople holds the answer given to somebody who may read an account's
// app list but not its people: every list that names a person or a group is
// present and empty. Present, because the screen's parser requires people to
// be an array (useAccountAccess.ts, accountAccessFromRows).
func requireNoPeople(t *testing.T, roster map[string]any) {
	t.Helper()
	for _, key := range []string{"people", "candidates", "groups", "invitations"} {
		list, ok := roster[key].([]any)
		require.True(t, ok, "%s is absent or not a list in the reduced answer: %#v", key, roster[key])
		require.Empty(t, list, "the reduced answer lists %s", key)
	}
	require.Equal(t, false, roster["seesPeople"])
}

// accessRevisionOf is an account's stored access revision.
func accessRevisionOf(t *testing.T, e *MemQLEngine, account string) string {
	t.Helper()
	row, found, err := authorityRow(context.Background(), e.database(), conceptAccount, account)
	require.NoError(t, err)
	require.True(t, found, "account %s is not stored", account)
	return stringFromAny(accountRowPayload(row)["accessRevision"])
}

// The pairs this file asks about an account: three apps, a part of one, the
// data verbs and the group verb.
var roleTestPairs = []auth.VerbResource{
	{Verb: auth.VerbRead, Resource: "app:deployables"},
	{Verb: auth.VerbRead, Resource: "app:email"},
	{Verb: auth.VerbRead, Resource: "app:pipelines"},
	{Verb: auth.VerbExecute, Resource: "app:deployables/publish"},
	{Verb: auth.VerbRead, Resource: auth.ResourceData},
	{Verb: auth.VerbCreate, Resource: auth.ResourceData},
	{Verb: auth.VerbUpdate, Resource: auth.ResourceData},
	{Verb: auth.VerbUpdate, Resource: auth.ResourceGroup},
}

// writeSite is a raw write of a site, the way an append-only row is made or
// updated: the write guard and the organization rule judge it as a create, or
// as an update of the stored row at that id. A stored site keeps the hostname
// seedSiteFor gave it (a write that does not change a hostname claims none); a
// new one is a name under this cluster's domain, the only kind a person may
// claim.
func writeSite(t *testing.T, e *MemQLEngine, ctx context.Context, id, owner, account, title string) error {
	t.Helper()
	hostname := id + "." + customDomainPolicyDomain()
	if stored, found, err := authorityRow(context.Background(), e.database(), conceptPlatformSite, id); err != nil {
		return err
	} else if found {
		hostname = stringFromAny(accountRowPayload(stored)["hostname"])
	}
	return organizationInsert(t, e, ctx, conceptPlatformSite, id, map[string]any{
		"ownerUserId": owner, "title": title, "hostname": hostname, "status": "live",
		"kind": "spa", "bundleRef": "blob://sites/" + id + "/v1/", "accountId": account,
	})
}

// storedSiteTitle is a site's stored title.
func storedSiteTitle(t *testing.T, e *MemQLEngine, id string) string {
	t.Helper()
	row, found, err := authorityRow(context.Background(), e.database(), conceptPlatformSite, id)
	require.NoError(t, err)
	require.True(t, found, "site %s is not stored", id)
	return stringFromAny(accountRowPayload(row)["title"])
}

// Review Focus 4. The cluster owner, removed by the account's owner and added
// back as a Viewer, is a Viewer there: his cluster role adds nothing inside the
// account, so he holds no verb but read. An app is what his cluster role
// holds, whatever the account's list says (app:pipelines is not on client's
// list), with no verb but read.
func TestThePrimaryOwnerAddedAsAViewerCannotWriteInThatAccount(t *testing.T) {
	e := roleCast(t)
	_, err := accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"primary-owner"}, "remove": true})
	require.NoError(t, err)
	_, err = accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"primary-owner"}, "role": "viewer"})
	require.NoError(t, err)
	require.Equal(t, auth.AccountViewer, inAccountOf(t, e, "client", "primary-owner"))

	ctx := ownSession(t, e, "primary-owner", auth.RoleOwner)
	for _, want := range []struct {
		verb, resource string
		held           bool
	}{
		{auth.VerbRead, auth.ResourceData, true},
		{auth.VerbCreate, auth.ResourceData, false},
		{auth.VerbUpdate, auth.ResourceData, false},
		{auth.VerbRead, "app:deployables", true},
		{auth.VerbRead, "app:pipelines", true},
		{auth.VerbExecute, "app:deployables/publish", false},
		{auth.VerbUpdate, auth.ResourceGroup, false},
	} {
		require.Equal(t, want.held, e.OrganizationCapable(ctx, "client", want.verb, want.resource),
			"the cluster owner as a Viewer of client: %s %s", want.verb, want.resource)
	}

	state, err := hierarchyCall(t, e, "primary-owner", auth.RoleOwner, "client", nil)
	require.NoError(t, err)
	require.Equal(t, "viewer", state["actorRole"])
	require.Equal(t, true, state["inAccount"])
	require.Equal(t, false, state["canManageMembers"])
	require.Equal(t, true, state["seesPeople"], "the cluster owner sees a client account's people")
	require.NotEmpty(t, rosterEntries(t, state, "people"))
	_, err = accessChange(t, e, "primary-owner", auth.RoleOwner, "client", map[string]any{"operation": "members", "userIds": []string{"member"}, "role": "viewer"})
	require.ErrorContains(t, err, "account_access_refused")

	// A primary developer added as a Viewer reads the answer every primary
	// developer reads for a client's app list (decision 6, assignsApps): no
	// people, and no management. A primary admin added as a Viewer holds
	// neither power, so even the read is refused.
	_, err = accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"dev2"}, "role": "viewer"})
	require.NoError(t, err)
	_, err = accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"adm"}, "role": "viewer"})
	require.NoError(t, err)
	state, err = hierarchyCall(t, e, "dev2", auth.RoleDeveloper, "client", nil)
	require.NoError(t, err)
	require.Equal(t, "viewer", state["actorRole"])
	require.Equal(t, false, state["canManageMembers"])
	requireNoPeople(t, state)
	_, err = accessChange(t, e, "dev2", auth.RoleDeveloper, "client", map[string]any{"operation": "members", "userIds": []string{"member"}, "role": "viewer"})
	require.ErrorContains(t, err, "account_access_refused")
	_, err = hierarchyCall(t, e, "adm", auth.RoleAdmin, "client", nil)
	require.ErrorContains(t, err, "account_access_refused")

	// Neither changes a site of the account. (A folder of the account is Task
	// B3's Viewer rule, which this branch does not carry yet.)
	seedSiteFor(t, e, "site-in-client", "member", "client")
	for _, person := range []struct {
		id   string
		role auth.Role
	}{{"primary-owner", auth.RoleOwner}, {"dev2", auth.RoleDeveloper}} {
		err := writeSite(t, e, ownSession(t, e, person.id, person.role), "site-in-client", "member", "client", "edited by "+person.id)
		require.ErrorContains(t, err, "organization_forbidden", "%s, a Viewer of client, changed its site", person.id)
		require.Equal(t, "site-in-client", storedSiteTitle(t, e, "site-in-client"))
	}
}

// From outside a client account a primary developer adds nobody to it, makes
// and changes none of its groups and withdraws none of its invitations: every
// such change is refused before anything is written.
func TestAPrimaryDeveloperOutsideAnAccountCannotAddItsPeople(t *testing.T) {
	e := roleCast(t)
	seedGroup(t, e, "client-team", "Team", "custom", "client")
	seedAuthorityFixture(t, e, "v1:identity:invitation", "client-invite", map[string]any{
		"active": true, "kind": "user", "status": "pending", "inviteeRole": "viewer",
		"expiresAt":    time.Now().Add(time.Hour).Format(time.RFC3339Nano),
		"inviteeEmail": "invitee@example.test", "inviterId": "client-owner", "groupIds": []string{"acct-client"}, "tokenHash": "never-returned",
	})
	before := accessRevisionOf(t, e, "client")
	for _, change := range []map[string]any{
		{"operation": "members", "userIds": []string{"stranger"}, "role": "viewer"},
		{"operation": "members", "userIds": []string{"member"}, "role": "member"},
		{"operation": "groupMembers", "groupId": "client-team", "userIds": []string{"member"}},
		{"operation": "createGroup", "name": "Reviewers"},
		{"operation": "updateGroup", "groupId": "client-team", "name": "Renamed"},
		{"operation": "archiveGroup", "groupId": "client-team"},
		{"operation": "groupApps", "groupId": "client-team", "apps": []string{"app:deployables"}},
		{"operation": "revokeInvitation", "invitationId": "client-invite"},
		{"operation": "transfer", "userId": "member"},
	} {
		_, err := accessChange(t, e, "dev", auth.RoleDeveloper, "client", change)
		require.ErrorContains(t, err, "account_access_refused", "a primary developer outside client: %v", change["operation"])
	}
	require.Equal(t, before, accessRevisionOf(t, e, "client"), "a refused change wrote the account")
	require.Equal(t, "viewer", membershipRow(t, e, "acct-client", "member")["organizationRole"])
	require.Nil(t, membershipRow(t, e, "client-team", "member"))
}

// The primary owner outside a client account still sees its people and still
// changes its owner (step 2, D10: the person the primary account names, never
// another owner-role person, whose refusal TestOnlyThePrimaryOwnerReplacesFromOutside
// holds); he is in none of its roles and places nobody. The account's owner
// first removes the Developer place the fixture's handover left him, so he is
// outside it.
func TestThePrimaryOwnerStillSeesAClientAccountsPeople(t *testing.T) {
	e := roleCast(t)
	_, err := accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"primary-owner"}, "remove": true})
	require.NoError(t, err)
	require.Equal(t, auth.AccountRole(""), inAccountOf(t, e, "client", "primary-owner"), "precondition: the primary owner is outside client")
	state, err := hierarchyCall(t, e, "primary-owner", auth.RoleOwner, "client", nil)
	require.NoError(t, err)
	require.Equal(t, "", state["actorRole"])
	require.Equal(t, false, state["inAccount"])
	require.Equal(t, true, state["seesPeople"])
	require.Equal(t, false, state["canManageMembers"])
	require.Equal(t, true, state["canTransfer"])
	require.Contains(t, rosterEntries(t, state, "people"), "client-owner")
	require.Empty(t, rosterEntries(t, state, "candidates"), "somebody outside the account places nobody")

	_, err = accessChange(t, e, "primary-owner", auth.RoleOwner, "client", map[string]any{"operation": "members", "userIds": []string{"stranger"}, "role": "viewer"})
	require.ErrorContains(t, err, "account_access_refused")
	state, err = accessChange(t, e, "primary-owner", auth.RoleOwner, "client", map[string]any{"operation": "transfer", "userId": "member"})
	require.NoError(t, err)
	require.Equal(t, "member", state["ownerUserId"])
}

// D14: from outside, primary staff still rename a client account and archive
// it, and still list it.
func TestPrimaryStaffStillEditAndArchiveAClientAccount(t *testing.T) {
	e := roleCast(t)
	ctx := ownSession(t, e, "dev", auth.RoleDeveloper)
	_, err := e.Execute(ctx, `mutation updateClientAccount(accountId: "client", name: "Renamed")`)
	require.NoError(t, err)
	row, _, err := authorityRow(context.Background(), e.database(), conceptAccount, "client")
	require.NoError(t, err)
	require.Equal(t, "Renamed", accountRowPayload(row)["name"])
	require.True(t, accountsVisibleTo(t, e, "dev", auth.RoleDeveloper)["client"])
	_, err = e.Execute(ownSession(t, e, "dev", auth.RoleDeveloper), `mutation archiveClientAccount(accountId: "client")`)
	require.NoError(t, err)
	row, _, err = authorityRow(context.Background(), e.database(), conceptAccount, "client")
	require.NoError(t, err)
	require.Equal(t, "archived", accountRowPayload(row)["status"])
	require.True(t, accountsVisibleTo(t, e, "dev", auth.RoleDeveloper)["client"])
}

// THE PIN FOR THE LIMIT THE DOCUMENTS STATE (Task B16). Inside a client
// account only the role binds a primary person: an account stored with no app
// list ("bare") opens to a primary developer placed in it exactly what their
// cluster role opens on the primary account, while the same empty list keeps
// a client's own Developer out. If the owner decides that a client's app list
// should bind primary staff too, this is the test that changes.
func TestAPlacedPrimaryDeveloperOpensWhatTheirClusterRoleHolds(t *testing.T) {
	e := roleCast(t)
	seedAuthorityFixture(t, e, conceptAccount, "bare", map[string]any{"ownerUserId": "client-owner", "name": "Bare", "status": "active", "domainStatus": "unverified"})
	seedGroup(t, e, "acct-bare", "Bare", "account", "bare")
	stored, _, err := authorityRow(context.Background(), e.database(), conceptAccount, "bare")
	require.NoError(t, err)
	_, present := accountRowPayload(stored)["allowedApps"]
	require.False(t, present, "precondition: bare is stored with no app list")
	placeStaff(t, e, "bare", "dev", auth.AccountDeveloper)
	placeStaff(t, e, "bare", "developer-a", auth.AccountDeveloper)

	dev := ownSession(t, e, "dev", auth.RoleDeveloper)
	client := ownSession(t, e, "developer-a", clientOwnerRole)
	for _, pair := range []auth.VerbResource{
		{Verb: auth.VerbRead, Resource: "app:deployables"},
		{Verb: auth.VerbRead, Resource: "app:email"},
		{Verb: auth.VerbRead, Resource: "app:pipelines"},
		{Verb: auth.VerbExecute, Resource: "app:deployables/publish"},
	} {
		primary := e.OrganizationCapable(dev, "self", pair.Verb, pair.Resource)
		require.True(t, primary, "precondition: a developer's role holds %s %s", pair.Verb, pair.Resource)
		require.Equal(t, primary, e.OrganizationCapable(dev, "bare", pair.Verb, pair.Resource),
			"a primary developer placed in an account with no app list: %s %s", pair.Verb, pair.Resource)
		require.False(t, e.OrganizationCapable(client, "bare", pair.Verb, pair.Resource),
			"the account's empty list no longer binds its own Developer: %s %s", pair.Verb, pair.Resource)
	}
	for _, verb := range []string{auth.VerbRead, auth.VerbCreate, auth.VerbUpdate} {
		require.True(t, e.OrganizationCapable(dev, "bare", verb, auth.ResourceData), "%s data", verb)
	}

	seedSiteFor(t, e, "site-in-bare", "member", "bare")
	require.True(t, idsVisibleTo(t, e, ownSession(t, e, "dev", auth.RoleDeveloper), "query sitesAll()")["site-in-bare"])
	require.NoError(t, writeSite(t, e, ownSession(t, e, "dev", auth.RoleDeveloper), "site-new-in-bare", "dev", "bare", "made by dev"))
	require.Equal(t, "made by dev", storedSiteTitle(t, e, "site-new-in-bare"))
}

// A primary person the account did not add is barred from every decision about
// it, whatever their role holds and whatever a grant of their own allows. The
// primary account answers as before: there the function this task changes
// returns the role's and the grants' answer before it reads anything, at
// d68c95e15 as here (only grant_resolver.go's client-group binding changed on
// that path since, and dev is in no group), and the developer role holds every
// pair below.
func TestAPrimaryPersonOutsideIsBarredFromEveryDecisionOfThatAccount(t *testing.T) {
	e := roleCast(t)
	previousGrants, previousMembers := auth.InstalledGrantSource(), auth.InstalledMembershipSource()
	e.InstallGrantResolution()
	t.Cleanup(func() {
		auth.SetGrantSource(previousGrants)
		auth.SetMembershipSource(previousMembers)
	})
	writeGrant(t, e, auth.SubjectKindUser, "dev", auth.VerbRead, "app:deployables", auth.GrantAllow)

	ctx := auth.ContextWithGrantMemo(ownSession(t, e, "dev", auth.RoleDeveloper))
	granted := e.organizationDecision(ctx, "self", auth.VerbRead, "app:deployables")
	require.True(t, granted.Held)
	require.Equal(t, auth.SourceUser, granted.Source, "precondition: the personal grant decides for the primary account")
	for _, pair := range roleTestPairs {
		d := e.organizationDecision(ctx, "client", pair.Verb, pair.Resource)
		require.False(t, d.Held, "%s %s about client for a primary developer it did not add", pair.Verb, pair.Resource)
		require.True(t, d.Barred, "%s %s about client is not barred", pair.Verb, pair.Resource)
		require.False(t, e.OrganizationCapable(ctx, "client", pair.Verb, pair.Resource))
		require.True(t, e.OrganizationCapable(ctx, "self", pair.Verb, pair.Resource), "%s %s about the primary account", pair.Verb, pair.Resource)
	}
	for _, app := range []string{"app:deployables", "app:email"} {
		require.False(t, e.organizationReadAllows(ctx, "client", app), "the read decision for client's %s rows", app)
		require.True(t, e.organizationReadAllows(ctx, "self", app), "the read decision for the primary account's %s rows", app)
	}
}

// Work the server marks unattended for an account is decided for that account
// exactly as before the role rule: the borrowed owner's role answers, and no
// account state is read to say so.
func TestUnattendedWorkKeepsTheAnswerItHasToday(t *testing.T) {
	e := roleCast(t)
	counter := &identityReadCounter{}
	e.database().AddQueryHook(counter)
	ctx := contextWithAccountScopeMemo(auth.ContextWithUnattendedAccount(auth.ContextWithUserActor(context.Background(), "dev"), "third"), e)
	counter.counted(ctx, func(ctx context.Context) {
		require.True(t, e.OrganizationCapable(ctx, "third", auth.VerbRead, auth.ResourceData))
		require.True(t, e.OrganizationCapable(ctx, "third", auth.VerbCreate, auth.ResourceData))
		require.True(t, e.OrganizationCapable(ctx, "third", auth.VerbRead, "app:email"))
	})
	// The invitation concept is read by the account directory and by nothing
	// else on this path: none named means no directory and no account state.
	for _, statement := range counter.statements {
		require.NotContains(t, statement, "'v1:identity:invitation'", "unattended work loaded the account directory")
	}
	memo, _ := ctx.Value(accountScopeMemoKey{}).(*accountScopeMemo)
	require.NotNil(t, memo)
	_, loaded := memo.access.Load(accountAccessStateKey("third"))
	require.False(t, loaded, "unattended work loaded third's account state")

	// The same borrow without the mark is the person, and dev is not in third.
	plain := contextWithAccountScopeMemo(auth.ContextWithUserActor(context.Background(), "dev"), e)
	require.False(t, e.OrganizationCapable(plain, "third", auth.VerbRead, auth.ResourceData))
	// And a mark for another account opens nothing in this one: in dev's own
	// session, work marked for client is still barred from third.
	elsewhere := auth.ContextWithUnattendedAccount(ownSession(t, e, "dev", auth.RoleDeveloper), "client")
	d := e.organizationDecision(elsewhere, "third", auth.VerbRead, auth.ResourceData)
	require.False(t, d.Held)
	require.True(t, d.Barred)
}

// The role an account gives is read from rows on every request, so a place
// given, changed or ended through one replica decides the next request on
// the other: nothing either node keeps answers for it.
func TestARoleGivenOnOneReplicaDecidesOnTheOther(t *testing.T) {
	a, b, _, _, _ := livenessEngines(t)
	t.Cleanup(a.cache.close)
	t.Cleanup(b.cache.close)
	seedHierarchy(t, a)
	seedBoundaryCast(t, a)
	decides := func(verb, resource string) auth.Decision {
		return b.organizationDecision(ownSession(t, b, "dev", auth.RoleDeveloper), "client", verb, resource)
	}
	require.True(t, decides(auth.VerbRead, auth.ResourceData).Barred, "precondition: dev is in no account")

	_, err := accessChange(t, a, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"dev"}, "role": "viewer"})
	require.NoError(t, err)
	require.True(t, decides(auth.VerbRead, auth.ResourceData).Held)
	require.False(t, decides(auth.VerbUpdate, auth.ResourceData).Held, "a Viewer place given on A was not the answer on B")
	require.False(t, decides(auth.VerbExecute, "app:deployables/publish").Held)

	_, err = accessChange(t, a, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"dev"}, "role": "developer"})
	require.NoError(t, err)
	require.True(t, decides(auth.VerbUpdate, auth.ResourceData).Held, "the Developer place given on A was not the answer on B")
	require.True(t, decides(auth.VerbExecute, "app:deployables/publish").Held)
	state, err := hierarchyCall(t, b, "dev", auth.RoleDeveloper, "client", nil)
	require.NoError(t, err)
	require.Equal(t, "developer", state["actorRole"])

	_, err = accessChange(t, a, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"dev"}, "remove": true})
	require.NoError(t, err)
	gone := decides(auth.VerbRead, auth.ResourceData)
	require.False(t, gone.Held)
	require.True(t, gone.Barred, "a removal on A did not bar dev on B")
}

// The cluster acting for itself, the operator credential and the server's own
// owner-role actors are no person and in no account. The role rule leaves
// their decisions about a client account what they were, their role's answer,
// with no account state read for it.
func TestTheClusterActingKeepsItsDecisionsAboutAClientAccount(t *testing.T) {
	e := roleCast(t)
	operatorClaims := map[string]any{"sub": auth.OperatorSubject, "role": string(auth.RoleOwner), auth.OperatorClaimKey: map[string]any{"source": "operator_key"}}
	for _, actor := range []struct {
		name string
		ctx  func() context.Context
	}{
		{"the cluster acting for itself", func() context.Context {
			return auth.ContextWithSystemActor(context.Background(), "boundary-role")
		}},
		{"the operator credential", func() context.Context {
			return auth.ContextWithAccess(auth.ContextWithClaims(context.Background(), operatorClaims), auth.FallbackFromClaims(operatorClaims))
		}},
		{"a server actor holding the owner role", func() context.Context {
			return auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: "system:edge-publish", Role: auth.RoleOwner})
		}},
	} {
		ctx := contextWithAccountScopeMemo(actor.ctx(), e)
		require.False(t, e.humanContentOperator(ctx), "%s is not judged", actor.name)
		for _, pair := range roleTestPairs {
			primary := e.OrganizationCapable(ctx, "self", pair.Verb, pair.Resource)
			require.Equal(t, primary, e.OrganizationCapable(ctx, "third", pair.Verb, pair.Resource),
				"%s decided %s %s about a client account differently from the primary account", actor.name, pair.Verb, pair.Resource)
		}
		require.True(t, e.OrganizationCapable(ctx, "third", auth.VerbUpdate, auth.ResourceData), "%s may change a client's data", actor.name)
		memo, _ := ctx.Value(accountScopeMemoKey{}).(*accountScopeMemo)
		_, loaded := memo.access.Load(accountAccessStateKey("third"))
		require.False(t, loaded, "%s loaded third's account state", actor.name)
	}
}

// A primary person in three client accounts pays for the account directory
// once per request, as one in a single account does: the role each account
// gave them is read from states built over one shared directory.
func TestAPrimaryPersonInThreeAccountsReadsNoMoreThanInOne(t *testing.T) {
	e := roleCast(t)
	seedAccountOwnedBy(t, e, "client-owner", clientOwnerRole, "fourth", "Fourth")
	seedGroup(t, e, "acct-fourth", "Fourth", "account", "fourth")
	seedPrincipal(t, e, "dev3", auth.RoleDeveloper)
	seedPrincipal(t, e, "dev1", auth.RoleDeveloper)
	for _, account := range []string{"client", "third", "fourth"} {
		placeStaff(t, e, account, "dev3", auth.AccountDeveloper)
		seedSiteFor(t, e, "site-of-"+account, "member", account)
	}
	placeStaff(t, e, "client", "dev1", auth.AccountDeveloper)

	counter := &identityReadCounter{}
	e.database().AddQueryHook(counter)
	read := func(user string) int {
		return counter.counted(ownSession(t, e, user, auth.RoleDeveloper), func(ctx context.Context) {
			idsVisibleTo(t, e, ctx, "query sitesAll()")
		})
	}
	// What a node reads once and keeps is read first, by the same kind of caller.
	read("dev1")
	three := read("dev3")
	one := read("dev1")
	require.Positive(t, one, "the read names no identity concept at all, so this measures nothing")
	require.Equal(t, one, three, "a primary person in three client accounts read the identity concepts %d times and one in one account %d times", three, one)
	t.Logf("statements naming an identity concept in one read of sitesAll: %d in one client account, %d in three", one, three)
}

// The roster says how each primary person came to be in a client account, so
// its owner can tell the places Push A added apart (Task B16 words each).
func TestTheRosterSaysHowEachPrimaryPersonCameIn(t *testing.T) {
	e := roleCast(t)
	_, err := accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"dev"}, "role": "developer"})
	require.NoError(t, err)
	seedAuthorityFixture(t, e, conceptIdentityGroupMembership, "acct-client-adm", map[string]any{
		"groupId": conceptIdentityGroup + ":acct-client", "userId": conceptIdentityUser + ":adm", "accountId": conceptAccount + ":client",
		"ownerUserId": "", "origin": membershipOriginBoundary, "status": "active", "organizationRole": "developer",
	})
	state, err := hierarchyCall(t, e, "client-owner", clientOwnerRole, "client", nil)
	require.NoError(t, err)
	people := rosterEntries(t, state, "people")
	for _, want := range []struct{ id, placedBy, by string }{
		{"primary-owner", membershipOriginTransfer, ""},
		{"dev", "added", "client-owner"},
		{"adm", membershipOriginBoundary, ""},
	} {
		person, ok := people[want.id]
		require.True(t, ok, "%s is not listed", want.id)
		require.Equal(t, true, person["primaryStaff"], want.id)
		require.Equal(t, want.placedBy, person["placedBy"], want.id)
		if want.by != "" {
			require.Equal(t, want.by, person["placedByName"], want.id)
		} else {
			require.NotContains(t, person, "placedByName", want.id)
		}
	}
	for _, id := range []string{"client-owner", "member"} {
		require.NotContains(t, people[id], "primaryStaff", "a client's own person %s is marked primary staff", id)
		require.NotContains(t, people[id], "placedBy", id)
	}

	// The account's owner, when primary staff, and the creator of an account
	// the owner stands in for.
	standInCreate(t, e, "dev2", auth.RoleDeveloper, "made", "Made")
	seedGroup(t, e, "acct-made", "Made", "account", "made")
	state, err = hierarchyCall(t, e, "primary-owner", auth.RoleOwner, "made", nil)
	require.NoError(t, err)
	people = rosterEntries(t, state, "people")
	require.Equal(t, "owner", people["primary-owner"]["placedBy"])
	require.Equal(t, membershipOriginCreator, people["dev2"]["placedBy"])
}

// A membership nobody in the account gave does not make a primary person one
// of its people: the roster leaves them out and offers them to its managers.
func TestAnOperatorWhoseMembershipDoesNotCountIsNotListedAsAMember(t *testing.T) {
	e := roleCast(t)
	seedMembership(t, e, "acct-client", "dev", "active")
	require.Equal(t, "active", membershipRow(t, e, "acct-client", "dev")["status"], "precondition: dev has an active row nobody approved")
	state, err := hierarchyCall(t, e, "client-owner", clientOwnerRole, "client", nil)
	require.NoError(t, err)
	require.NotContains(t, rosterEntries(t, state, "people"), "dev")
	require.Contains(t, rosterEntries(t, state, "candidates"), "dev")
	// Nor does it make them somebody the account can be handed to (step 2):
	// a new owner is one of the account's people as the account itself says
	// (ownerChangeRefusal), and the row nobody approved says nothing.
	_, err = accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "transfer", "userId": "dev"})
	require.ErrorContains(t, err, "choose an active member of this account")
	require.Equal(t, "client-owner", storedAccountOwner(t, e, "client"))
}

// An edit of a member's apps is a members change, and from outside the account
// it is refused like any other: what the account approved stays as it was.
func TestAnOutsidersEditOfAMembersAppsIsRefused(t *testing.T) {
	e := roleCast(t)
	before := membershipRow(t, e, "acct-client", "member")
	_, err := accessChange(t, e, "dev", auth.RoleDeveloper, "client", map[string]any{"operation": "members", "userIds": []string{"member"}, "apps": []string{"app:deployables"}})
	require.ErrorContains(t, err, "account_access_refused")
	require.Equal(t, before, membershipRow(t, e, "acct-client", "member"))
	_, err = accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"member"}, "apps": []string{"app:deployables"}})
	require.NoError(t, err)
	require.Equal(t, []any{"app:deployables"}, membershipRow(t, e, "acct-client", "member")["allowedApps"])
}

// Turning on joining by domain admits everyone who arrives on that domain, so
// it is adding people: a primary person who is not a manager of the account
// cannot do it, and cannot point a door already open at another domain. Every
// other edit of the account stays open to them (D14).
func TestJoiningByDomainNeedsAManagerOfTheAccount(t *testing.T) {
	e := roleCast(t)
	row, _, err := authorityRow(context.Background(), e.database(), conceptAccount, "client")
	require.NoError(t, err)
	verified := accountRowPayload(row)
	verified["domain"], verified["domainStatus"] = "client.example.test", "verified"
	seedAuthorityFixture(t, e, conceptAccount, "client", verified)
	joined := func() bool {
		row, _, err := authorityRow(context.Background(), e.database(), conceptAccount, "client")
		require.NoError(t, err)
		return boolFromAny(accountRowPayload(row)["joinOnDomain"])
	}

	dev := func() context.Context { return ownSession(t, e, "dev", auth.RoleDeveloper) }
	_, err = e.Execute(dev(), `mutation updateClientAccount(accountId: "client", joinOnDomain: true)`)
	require.ErrorContains(t, err, "account_domain_join_refused")
	require.False(t, joined())
	// primary-owner is a Developer of client (the previous owner's place).
	_, err = e.Execute(ownSession(t, e, "primary-owner", auth.RoleOwner), `mutation updateClientAccount(accountId: "client", joinOnDomain: true)`)
	require.NoError(t, err)
	require.True(t, joined())
	_, err = e.Execute(dev(), `mutation updateClientAccount(accountId: "client", name: "Renamed while joining is on")`)
	require.NoError(t, err, "renaming an account whose door is already open adds nobody")
	require.True(t, joined())

	// Another domain behind a door that stays open, written straight to the
	// store as a writer that keeps the flag would write it.
	row, _, err = authorityRow(context.Background(), e.database(), conceptAccount, "client")
	require.NoError(t, err)
	moved := accountRowPayload(row)
	moved["domain"] = "elsewhere.example.test"
	row.Payload, err = json.Marshal(moved)
	require.NoError(t, err)
	row.CreatedAt = row.CreatedAt.Add(time.Microsecond)
	err = newBunStore(e.database()).InsertMemoryNode(rankActorCtx("dev", auth.RoleDeveloper), &row)
	require.ErrorContains(t, err, "account_domain_join_refused")
	// Through the account's own edit, a new domain closes the door instead
	// (resetAccountDomainOnChange), so nobody is admitted and nothing refuses.
	_, err = e.Execute(dev(), `mutation updateClientAccount(accountId: "client", domain: "elsewhere.example.test")`)
	require.NoError(t, err)
	require.False(t, joined())

	// The cluster acting for itself is no person and is not asked.
	row, _, err = authorityRow(context.Background(), e.database(), conceptAccount, "client")
	require.NoError(t, err)
	reopened := accountRowPayload(row)
	reopened["domainStatus"], reopened["joinOnDomain"] = "verified", true
	row.Payload, err = json.Marshal(reopened)
	require.NoError(t, err)
	row.CreatedAt = row.CreatedAt.Add(time.Microsecond)
	require.NoError(t, newBunStore(e.database()).InsertMemoryNode(groupSeedCtx(), &row))
}

// A role one client account gave is no role in another: the Developer place
// primary-owner holds in client opens nothing in third, by the gate or by the
// decision.
func TestARoleInOneClientAccountIsNoRoleInAnother(t *testing.T) {
	e := roleCast(t)
	require.Equal(t, auth.AccountDeveloper, inAccountOf(t, e, "client", "primary-owner"))
	_, err := accessChange(t, e, "primary-owner", auth.RoleOwner, "third", map[string]any{"operation": "members", "userIds": []string{"stranger"}, "role": "viewer"})
	require.ErrorContains(t, err, "account_access_refused")
	_, err = accessChange(t, e, "primary-owner", auth.RoleOwner, "third", map[string]any{"operation": "createGroup", "name": "Mine"})
	require.ErrorContains(t, err, "account_access_refused")
	ctx := ownSession(t, e, "primary-owner", auth.RoleOwner)
	d := e.organizationDecision(ctx, "third", auth.VerbRead, auth.ResourceData)
	require.False(t, d.Held)
	require.True(t, d.Barred)
	require.True(t, e.OrganizationCapable(ctx, "client", auth.VerbRead, auth.ResourceData))
	require.True(t, e.OrganizationCapable(ctx, "client", auth.VerbUpdate, auth.ResourceData))
	state, err := hierarchyCall(t, e, "primary-owner", auth.RoleOwner, "third", nil)
	require.NoError(t, err, "the cluster owner still sees third's people")
	require.Equal(t, "", state["actorRole"])
	require.Equal(t, false, state["canManageMembers"])
}
