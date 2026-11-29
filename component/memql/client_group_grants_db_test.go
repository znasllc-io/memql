package memql

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
)

// A CLIENT ACCOUNT'S GROUP DOES NOT BIND PRIMARY STAFF (client approval design,
// "Decisions made while building"; the rule is graphGrantSource.GroupsBinding
// in rbac_grants.go).
//
// Putting a primary person in a client account's group must not change what
// they may do anywhere else. A group grant replaces the role's answer for
// every member, so without the rule a client's `deny` on its own group bars
// the cluster owner the moment he is placed in it, and an `allow` hands a
// primary admin an app their role does not hold.
//
// Everything below is written through engine A and decided on engine B, which
// is installed as the cluster's grant and membership source: the two share one
// Postgres and nothing else, so B answers from rows.

const (
	clientGroupApp  = "app:deployables"
	clientGroupPart = "app:deployables/deploy"
)

// clientGroupWorld is the hierarchy fixture written through A, with three
// primary people nobody has added anywhere (dev, dev2, adm), a role level in
// which every role reads Deployables and only the owner and developers deploy,
// and the two probe constructs on B.
func clientGroupWorld(t *testing.T) (a, b *MemQLEngine) {
	t.Helper()
	a, b, _, _, _ = livenessEngines(t)
	t.Cleanup(a.cache.close)
	t.Cleanup(b.cache.close)
	seedHierarchy(t, a)
	seedApprovalPeople(t, a)

	read := auth.VerbResource{Verb: auth.VerbRead, Resource: clientGroupApp}
	deploy := auth.VerbResource{Verb: auth.VerbExecute, Resource: clientGroupPart}
	probe := auth.VerbResource{Verb: auth.VerbExecute, Resource: grantTestResource}
	auth.SetCapabilityCatalog(&capabilityFake{
		ranks: map[string]int{"owner": 400, "developer": 300, "admin": 200, "user": 100, "writer": 100, "viewer": 50, "reader": 50},
		grants: map[string]map[auth.VerbResource]bool{
			"owner":     {read: true, deploy: true, probe: true},
			"developer": {read: true, deploy: true, probe: true},
			"admin":     {read: true, probe: true},
			"user":      {read: true},
			"writer":    {read: true},
			"viewer":    {read: true, probe: true},
			"reader":    {read: true},
		},
	})
	t.Cleanup(func() { auth.SetCapabilityCatalog(nil) })
	b.InstallGrantResolution()
	t.Cleanup(func() {
		auth.SetGrantSource(nil)
		auth.SetMembershipSource(nil)
	})
	installGrantProbes(t, b)
	return a, b
}

// requestOn is a person's call as engine e's execute entry sees it: the
// actor, and the two per-request memos.
func requestOn(e *MemQLEngine, user string, role auth.Role) context.Context {
	return auth.ContextWithGrantMemo(contextWithAccountScopeMemo(rankActorCtx(user, role), e))
}

// decideOn asks one capability question for one person on engine e, through
// both of the ways a gate builds its subject (the engine's own subjectFor and
// auth.SubjectFromContext), with the request memos and without them. The four
// answers must be one answer: that is what "every gate gets the same answer"
// means here.
func decideOn(t *testing.T, e *MemQLEngine, user string, role auth.Role, verb, resource string) auth.Decision {
	t.Helper()
	var first auth.Decision
	for n, ctx := range []context.Context{requestOn(e, user, role), rankActorCtx(user, role)} {
		own, ok := e.subjectFor(ctx)
		require.True(t, ok)
		installed, ok := auth.SubjectFromContext(ctx)
		require.True(t, ok)
		for m, subject := range []auth.Subject{own, installed} {
			d := auth.DecideFor(ctx, subject, verb, resource)
			if n == 0 && m == 0 {
				first = d
				continue
			}
			require.Equal(t, first, d, "%s %s for %s: two gates disagree (context %d, subject builder %d)", verb, resource, user, n, m)
		}
	}
	return first
}

func requireInGroup(t *testing.T, e *MemQLEngine, user, group string) {
	t.Helper()
	found := false
	for _, g := range e.membershipsFor(context.Background(), user).groupIds {
		found = found || BareShortId(g) == group
	}
	require.True(t, found, "precondition: %s is an active member of %s, so its grants would reach them", user, group)
}

func TestAClientGroupsDenyDoesNotBarThePrimaryOwnerOnAnotherReplica(t *testing.T) {
	a, b := clientGroupWorld(t)
	// The account's owner places the cluster owner in the client's own group,
	// through A. (The hierarchy fixture had already left him the previous
	// owner's place there; this is the account's own decision on top of it.)
	// The client's own member is in the same group.
	_, err := accessChange(t, a, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"primary-owner"}, "role": "developer"})
	require.NoError(t, err)
	require.Equal(t, "client-owner", membershipRow(t, a, "acct-client", "primary-owner")["clientApprovedBy"])
	requireInGroup(t, b, "primary-owner", "acct-client")
	requireInGroup(t, b, "member", "acct-client")
	for _, person := range []struct {
		id   string
		role auth.Role
	}{{"primary-owner", auth.RoleOwner}, {"member", auth.Role("viewer")}} {
		d := decideOn(t, b, person.id, person.role, auth.VerbRead, clientGroupApp)
		require.True(t, d.Held, "precondition: %s reads Deployables by role", person.id)
		require.Equal(t, grantOutcome{true, true}, gateOutcomes(t, b, rankActorCtx(person.id, person.role)), "precondition: %s clears the probe gates by role", person.id)
	}

	// The client denies Deployables to its own group, on A.
	writeGrant(t, a, auth.SubjectKindGroup, "acct-client", auth.VerbRead, clientGroupApp, auth.GrantDeny)
	writeGrant(t, a, auth.SubjectKindGroup, "acct-client", auth.VerbExecute, grantTestResource, auth.GrantDeny)

	// On B the cluster owner is not barred: for him the answer is still his
	// role's, at the resolver and at the two real gates.
	d := decideOn(t, b, "primary-owner", auth.RoleOwner, auth.VerbRead, clientGroupApp)
	require.True(t, d.Held, "a client group's deny barred the cluster owner")
	require.Equal(t, auth.SourceRole, d.Source)
	require.Equal(t, grantOutcome{true, true}, gateOutcomes(t, b, rankActorCtx("primary-owner", auth.RoleOwner)),
		"a client group's deny refused the cluster owner at a gate")
	// Only his grants are narrowed. The membership itself is still answered,
	// so what the client shares with its group still reaches him.
	shared := false
	for _, g := range auth.InstalledMembershipSource().ActiveGroupIdsForUser(requestOn(b, "primary-owner", auth.RoleOwner), "primary-owner") {
		shared = shared || BareShortId(g) == "acct-client"
	}
	require.True(t, shared, "the cluster owner's membership of the client's group stopped being answered")

	// And the client's own member of that group is barred, as before.
	d = decideOn(t, b, "member", auth.Role("viewer"), auth.VerbRead, clientGroupApp)
	require.False(t, d.Held, "the client's deny no longer binds its own member")
	require.Equal(t, auth.SourceGroup, d.Source)
	require.Equal(t, "acct-client", d.SourceId)
	require.Equal(t, grantOutcome{}, gateOutcomes(t, b, rankActorCtx("member", auth.Role("viewer"))))
}

func TestAClientGroupsAllowGivesAPrimaryAdminNothingTheirRoleLacks(t *testing.T) {
	a, b := clientGroupWorld(t)
	// The account's owner admits the admin, so he is in the account by the
	// account's own decision: the rule is about grants, not about who counts.
	_, err := accessChange(t, a, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"adm"}, "role": "developer"})
	require.NoError(t, err)
	require.Equal(t, auth.AccountDeveloper, inAccountOf(t, a, "client", "adm"))
	requireInGroup(t, b, "adm", "acct-client")
	// A custom group OF the client account: it is the group's account that
	// decides, not the acct- prefix of an account's own group.
	seedGroup(t, a, "client-reviewers", "Reviewers", "custom", "client")
	seedMembership(t, a, "client-reviewers", "adm", "active")
	seedMembership(t, a, "client-reviewers", "developer-b", "active")
	require.False(t, decideOn(t, b, "adm", auth.RoleAdmin, auth.VerbExecute, clientGroupPart).Held, "precondition: an admin's role does not deploy")

	writeGrant(t, a, auth.SubjectKindGroup, "acct-client", auth.VerbExecute, clientGroupPart, auth.GrantAllow)

	d := decideOn(t, b, "adm", auth.RoleAdmin, auth.VerbExecute, clientGroupPart)
	require.False(t, d.Held, "a client group's allow gave a primary admin a part his role lacks")
	require.Equal(t, auth.SourceRole, d.Source)
	// The grant itself works: it gives the part to the client's own people.
	d = decideOn(t, b, "developer-a", auth.Role("viewer"), auth.VerbExecute, clientGroupPart)
	require.True(t, d.Held, "the client's allow no longer reaches its own member")
	require.Equal(t, auth.SourceGroup, d.Source)

	// The same for the client's custom group.
	writeGrant(t, a, auth.SubjectKindGroup, "client-reviewers", auth.VerbExecute, grantTestResource+"/review", auth.GrantAllow)
	require.False(t, decideOn(t, b, "adm", auth.RoleAdmin, auth.VerbExecute, grantTestResource+"/review").Held,
		"a grant on a custom group of a client account reached a primary admin")
	require.True(t, decideOn(t, b, "developer-b", auth.Role("viewer"), auth.VerbExecute, grantTestResource+"/review").Held,
		"and must still reach the client's own member of that group")
}

// Nothing changes for a group that is not a client account's: a custom group
// with no account, and a group of the primary account, bind a primary person
// in them exactly as before.
func TestAGroupThatIsNotAClientAccountsStillBindsAPrimaryPerson(t *testing.T) {
	a, b := clientGroupWorld(t)
	seedGroup(t, a, "ops", "Operations", "custom", "")
	seedMembership(t, a, "ops", "adm", "active")
	seedAccountOwnedBy(t, a, "primary-owner", auth.RoleOwner, "self", "Primary")
	seedGroup(t, a, "acct-self", "Primary", "account", "self")
	seedMembership(t, a, "acct-self", "dev", "active")

	writeGrant(t, a, auth.SubjectKindGroup, "ops", auth.VerbRead, clientGroupApp, auth.GrantDeny)
	writeGrant(t, a, auth.SubjectKindGroup, "ops", auth.VerbExecute, clientGroupPart, auth.GrantAllow)
	writeGrant(t, a, auth.SubjectKindGroup, "acct-self", auth.VerbRead, clientGroupApp, auth.GrantDeny)

	d := decideOn(t, b, "adm", auth.RoleAdmin, auth.VerbRead, clientGroupApp)
	require.False(t, d.Held, "a deny on a custom group with no account stopped binding a primary person in it")
	require.Equal(t, auth.SourceGroup, d.Source)
	require.True(t, decideOn(t, b, "adm", auth.RoleAdmin, auth.VerbExecute, clientGroupPart).Held,
		"an allow on a custom group with no account stopped reaching a primary person in it")
	d = decideOn(t, b, "dev", auth.RoleDeveloper, auth.VerbRead, clientGroupApp)
	require.False(t, d.Held, "a deny on the primary account's group stopped binding a primary person in it")
	require.Equal(t, "acct-self", d.SourceId)
}

// The role that decides is the one the person's row stores, never the one a
// call carries: a session of the owner's that runs at a lower role (an app
// session, a delegated one) is still the owner's, and a client's person who
// arrives claiming a higher role is still the client's.
func TestItIsTheStoredRoleThatDecidesWhichGroupsBind(t *testing.T) {
	a, b := clientGroupWorld(t)
	writeGrant(t, a, auth.SubjectKindGroup, "acct-client", auth.VerbRead, clientGroupApp, auth.GrantDeny)

	d := decideOn(t, b, "primary-owner", auth.Role("viewer"), auth.VerbRead, clientGroupApp)
	require.True(t, d.Held, "the owner's lower-role session was barred by a client group's deny")
	require.Equal(t, auth.SourceRole, d.Source)
	d = decideOn(t, b, "member", auth.RoleOwner, auth.VerbRead, clientGroupApp)
	require.False(t, d.Held, "a client's member escaped their group's deny by the role on the call")
	require.Equal(t, auth.SourceGroup, d.Source)
}

// A failed read of the person's role must not turn the rule into "no groups
// for anybody": the groups stay as they were (the answer before this rule),
// and the failure is noted for a reader that would rather refuse.
func TestAFailedReadOfTheRoleLeavesEveryGroupBinding(t *testing.T) {
	a, _ := clientGroupWorld(t)
	seedGroup(t, a, "ops", "Operations", "custom", "")
	binder, ok := auth.InstalledGrantSource().(interface {
		GroupsBinding(context.Context, string, []string) []string
	})
	require.True(t, ok, "the engine's grant source does not say which of a person's groups bind them")
	groups := []string{"acct-client", "ops"}

	require.Equal(t, []string{"ops"}, binder.GroupsBinding(context.Background(), "primary-owner", groups),
		"healthy: a client account's group is left out for the cluster owner")
	require.Equal(t, groups, binder.GroupsBinding(context.Background(), "member", groups), "and kept for the client's own member")
	require.Equal(t, groups, binder.GroupsBinding(context.Background(), "", groups), "nobody is named: nothing is left out")

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	listening, failures := auth.ContextWithReadFailures(cancelled)
	require.Equal(t, groups, binder.GroupsBinding(listening, "primary-owner", groups), "a failed read left groups out")
	require.Error(t, failures.Err(), "the failed read was not noted")
	require.Equal(t, groups, binder.GroupsBinding(listening, "member", groups))
}
