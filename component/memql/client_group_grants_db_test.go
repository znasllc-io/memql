package memql

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
)

// A CLIENT ACCOUNT'S GROUP BINDS A PRIMARY PERSON ONLY IN A DECISION ABOUT THAT
// ACCOUNT (client approval design, "Decisions made while building"; the rule
// is graphGrantSource.GroupsBinding in rbac_grants.go, asked by
// auth.readGrants for a decision that names no account).
//
// Putting a primary person in a client account's group must not change what
// they may do anywhere else. A group grant replaces the role's answer for
// every member, so without the rule a client's `deny` on its own group bars
// the cluster owner from an app on the whole cluster the moment he is placed
// in it, and an `allow` hands a primary admin an app their role does not hold.
// Inside the account nothing changes: the group binds them there as it binds
// the client's own people, which is how a client keeps somebody out of its
// organization's data.
//
// Everything below is written through engine A and decided on engine B, which
// is installed as the cluster's grant and membership source: the two share one
// Postgres and nothing else, so B answers from rows.

const (
	clientGroupApp  = "app:deployables"
	clientGroupPart = "app:deployables/deploy"
	// An app no role of clientGroupWorld's opens, which the client's account
	// carries (seedHierarchy gives it Deployables and Email).
	clientGroupOtherApp = "app:email"
)

// clientGroupWorld is the hierarchy fixture written through A (two client
// accounts, `client` and `other`, each with its own group), with three primary
// people nobody has added anywhere (dev, dev2, adm), a role level in which
// every role reads Deployables, only the owner and developers deploy and no
// role opens Email, and the two probe constructs on B.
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

// borrowedOn is work running under a person's borrowed authority on engine e
// (auth.ContextWithUserActor): the role it carries is a stand-in, not theirs.
func borrowedOn(e *MemQLEngine, user string) context.Context {
	return auth.ContextWithGrantMemo(contextWithAccountScopeMemo(auth.ContextWithUserActor(context.Background(), user), e))
}

// decideOn asks one capability question ABOUT THE CLUSTER (no account) for one
// person on engine e, through both of the ways a gate builds its subject (the
// engine's own subjectFor and auth.SubjectFromContext), with the request memos
// and without them. The four answers must be one answer: that is what "every
// gate gets the same answer" means here.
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

// decideAbout asks the question ABOUT ONE ACCOUNT, the one every action guard
// and organization read asks (OrganizationCapable), for one person on engine
// e, with the request memos and without them. The two must be one answer, and
// OrganizationCapable is that answer's Held.
func decideAbout(t *testing.T, e *MemQLEngine, user string, role auth.Role, account, verb, resource string) auth.Decision {
	t.Helper()
	d := e.organizationDecision(requestOn(e, user, role), account, verb, resource)
	require.Equal(t, d, e.organizationDecision(rankActorCtx(user, role), account, verb, resource),
		"%s %s for %s about %s: the answer depends on the request memos", verb, resource, user, account)
	require.Equal(t, d.Held, e.OrganizationCapable(requestOn(e, user, role), account, verb, resource))
	return d
}

func requireInGroup(t *testing.T, e *MemQLEngine, user, group string) {
	t.Helper()
	found := false
	for _, g := range e.membershipsFor(context.Background(), user).groupIds {
		found = found || BareShortId(g) == group
	}
	require.True(t, found, "precondition: %s is an active member of %s, so its grants would reach them", user, group)
}

// admit has the client account's owner place a primary person in the account,
// through engine a: the account's own decision, recorded on the membership.
func admit(t *testing.T, a *MemQLEngine, user string) {
	t.Helper()
	_, err := accessChange(t, a, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{user}, "role": "developer"})
	require.NoError(t, err)
	require.Equal(t, "client-owner", membershipRow(t, a, "acct-client", user)["clientApprovedBy"])
}

func TestAClientGroupsDenyBindsThePrimaryOwnerInThatAccountAndNowhereElse(t *testing.T) {
	a, b := clientGroupWorld(t)
	// The account's owner places the cluster owner in the client's own group,
	// through A. (The hierarchy fixture had already left him the previous
	// owner's place there; this is the account's own decision on top of it.)
	// The client's own member is in the same group.
	admit(t, a, "primary-owner")
	requireInGroup(t, b, "primary-owner", "acct-client")
	requireInGroup(t, b, "member", "acct-client")
	for _, person := range []struct {
		id   string
		role auth.Role
	}{{"primary-owner", auth.RoleOwner}, {"member", auth.Role("viewer")}} {
		require.True(t, decideOn(t, b, person.id, person.role, auth.VerbRead, clientGroupApp).Held, "precondition: %s reads Deployables by role", person.id)
		require.True(t, decideAbout(t, b, person.id, person.role, "client", auth.VerbRead, clientGroupApp).Held, "precondition: %s reads the client's Deployables", person.id)
		require.Equal(t, grantOutcome{true, true}, gateOutcomes(t, b, rankActorCtx(person.id, person.role)), "precondition: %s clears the probe gates by role", person.id)
	}

	// The client denies Deployables to its own group, on A.
	writeGrant(t, a, auth.SubjectKindGroup, "acct-client", auth.VerbRead, clientGroupApp, auth.GrantDeny)
	writeGrant(t, a, auth.SubjectKindGroup, "acct-client", auth.VerbExecute, grantTestResource, auth.GrantDeny)

	t.Run("for the cluster the owner is not barred", func(t *testing.T) {
		// On B the answer is still his role's, at the resolver and at the two
		// real gates.
		d := decideOn(t, b, "primary-owner", auth.RoleOwner, auth.VerbRead, clientGroupApp)
		require.True(t, d.Held, "a client group's deny barred the cluster owner from the app on the cluster")
		require.Equal(t, auth.SourceRole, d.Source)
		require.Equal(t, grantOutcome{true, true}, gateOutcomes(t, b, rankActorCtx("primary-owner", auth.RoleOwner)),
			"a client group's deny refused the cluster owner at a gate")
		// Only his grants are narrowed. The membership itself is still
		// answered, so what the client shares with its group still reaches him.
		shared := false
		for _, g := range auth.InstalledMembershipSource().ActiveGroupIdsForUser(requestOn(b, "primary-owner", auth.RoleOwner), "primary-owner") {
			shared = shared || BareShortId(g) == "acct-client"
		}
		require.True(t, shared, "the cluster owner's membership of the client's group stopped being answered")
	})

	t.Run("about that organization he is refused as its own member is", func(t *testing.T) {
		for _, person := range []struct {
			id   string
			role auth.Role
		}{{"primary-owner", auth.RoleOwner}, {"member", auth.Role("viewer")}} {
			d := decideAbout(t, b, person.id, person.role, "client", auth.VerbRead, clientGroupApp)
			require.False(t, d.Held, "the client's deny on its group no longer keeps %s out of that organization's Deployables", person.id)
			require.Equal(t, auth.SourceGroup, d.Source, person.id)
			require.Equal(t, "acct-client", d.SourceId, person.id)
		}
	})

	t.Run("the client's own member is barred for the cluster too", func(t *testing.T) {
		d := decideOn(t, b, "member", auth.Role("viewer"), auth.VerbRead, clientGroupApp)
		require.False(t, d.Held, "the client's deny no longer binds its own member")
		require.Equal(t, auth.SourceGroup, d.Source)
		require.Equal(t, "acct-client", d.SourceId)
		require.Equal(t, grantOutcome{}, gateOutcomes(t, b, rankActorCtx("member", auth.Role("viewer"))))
	})
}

func TestAClientGroupsAllowReachesAPrimaryAdminInThatAccountAndNowhereElse(t *testing.T) {
	a, b := clientGroupWorld(t)
	// The account's owner admits the admin, so he is in the account by the
	// account's own decision: the rule is about grants, not about who counts.
	admit(t, a, "adm")
	require.Equal(t, auth.AccountDeveloper, inAccountOf(t, a, "client", "adm"))
	requireInGroup(t, b, "adm", "acct-client")
	// A custom group OF the client account: it is the group's account that
	// decides, not the acct- prefix of an account's own group.
	seedGroup(t, a, "client-reviewers", "Reviewers", "custom", "client")
	seedMembership(t, a, "client-reviewers", "adm", "active")
	seedMembership(t, a, "client-reviewers", "developer-b", "active")
	// What the client's groups allow and an admin's role lacks: an app, a part
	// of the app his role does open, and a part allowed through the custom
	// group. Each names the client's own member who holds it from that group.
	allowed := []struct{ verb, resource, group, member string }{
		{auth.VerbRead, clientGroupOtherApp, "acct-client", "developer-a"},
		{auth.VerbExecute, clientGroupPart, "acct-client", "developer-a"},
		{auth.VerbExecute, clientGroupApp + "/review", "client-reviewers", "developer-b"},
	}
	for _, q := range allowed {
		require.False(t, decideOn(t, b, "adm", auth.RoleAdmin, q.verb, q.resource).Held, "precondition: an admin's role does not hold %s %s", q.verb, q.resource)
		require.False(t, decideAbout(t, b, "adm", auth.RoleAdmin, "client", q.verb, q.resource).Held, "precondition: nor for the client")
		writeGrant(t, a, auth.SubjectKindGroup, q.group, q.verb, q.resource, auth.GrantAllow)
	}

	t.Run("for the cluster it gives him nothing his role lacks", func(t *testing.T) {
		for _, q := range allowed {
			d := decideOn(t, b, "adm", auth.RoleAdmin, q.verb, q.resource)
			require.False(t, d.Held, "the allow on %s gave a primary admin %s %s on the cluster, which his role lacks", q.group, q.verb, q.resource)
			require.Equal(t, auth.SourceRole, d.Source, q.resource)
		}
	})

	t.Run("about that organization it applies to him", func(t *testing.T) {
		for _, q := range allowed {
			d := decideAbout(t, b, "adm", auth.RoleAdmin, "client", q.verb, q.resource)
			require.True(t, d.Held, "the allow on %s no longer reaches a primary admin inside that organization (%s %s)", q.group, q.verb, q.resource)
			require.Equal(t, auth.SourceGroup, d.Source, q.resource)
			require.Equal(t, q.group, d.SourceId, q.resource)
		}
	})

	t.Run("the client's own members hold it in both", func(t *testing.T) {
		for _, q := range allowed {
			d := decideOn(t, b, q.member, auth.Role("viewer"), q.verb, q.resource)
			require.True(t, d.Held, "the allow on %s no longer reaches its own member %s (%s %s)", q.group, q.member, q.verb, q.resource)
			require.Equal(t, auth.SourceGroup, d.Source, q.resource)
			require.Equal(t, q.group, d.SourceId, q.resource)
			d = decideAbout(t, b, q.member, auth.Role("viewer"), "client", q.verb, q.resource)
			require.True(t, d.Held, "the allow on %s no longer reaches its own member %s inside the organization (%s %s)", q.group, q.member, q.verb, q.resource)
			require.Equal(t, q.group, d.SourceId, q.resource)
		}
	})
}

// A decision about ANOTHER client account is not touched by the first
// account's group, for a deny as for an allow, and the three kinds of question
// (the cluster, this account, another account) keep their own answers inside
// one request, whichever is asked first. The admin's group set is the same for
// the cluster and for the client (he is in that one group), so a request memo
// that forgot which account a decision is about would hand one question the
// other's answer.
func TestADecisionAboutAnotherAccountIsNotTouchedByTheFirstAccountsGroup(t *testing.T) {
	a, b := clientGroupWorld(t)
	admit(t, a, "primary-owner")
	admit(t, a, "adm")
	writeGrant(t, a, auth.SubjectKindGroup, "acct-client", auth.VerbRead, clientGroupApp, auth.GrantDeny)
	writeGrant(t, a, auth.SubjectKindGroup, "acct-client", auth.VerbExecute, clientGroupPart, auth.GrantAllow)
	require.Equal(t, []string{"acct-client"}, bareIds(b.membershipsFor(context.Background(), "adm").groupIds),
		"precondition: the admin's only group is the client's")

	d := decideAbout(t, b, "primary-owner", auth.RoleOwner, "other", auth.VerbRead, clientGroupApp)
	require.True(t, d.Held, "the first account's deny reached a decision about another account")
	require.Equal(t, auth.SourceRole, d.Source)
	d = decideAbout(t, b, "adm", auth.RoleAdmin, "other", auth.VerbExecute, clientGroupPart)
	require.False(t, d.Held, "the first account's allow reached a decision about another account")
	require.Equal(t, auth.SourceRole, d.Source)

	cluster := func(ctx context.Context) bool {
		subject, ok := auth.SubjectFromContext(ctx)
		require.True(t, ok)
		return auth.CapableFor(ctx, subject, auth.VerbExecute, clientGroupPart)
	}
	about := func(ctx context.Context, account string) bool {
		return b.OrganizationCapable(ctx, account, auth.VerbExecute, clientGroupPart)
	}
	first := requestOn(b, "adm", auth.RoleAdmin)
	require.False(t, cluster(first), "the cluster, asked first")
	require.True(t, about(first, "client"), "the client, asked after the cluster in one request")
	require.False(t, about(first, "other"), "another account, in the same request")
	require.False(t, cluster(first), "the cluster again")
	second := requestOn(b, "adm", auth.RoleAdmin)
	require.True(t, about(second, "client"), "the client, asked first")
	require.False(t, cluster(second), "the cluster, asked after the client in one request")
	require.False(t, about(second, "other"))
	require.True(t, about(second, "client"))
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

// groupBinder is the engine's answer to "which of this subject's groups bind
// them", reached the way auth.readGrants reaches it.
func groupBinder(t *testing.T) auth.GroupBindingSource {
	t.Helper()
	binder, ok := auth.InstalledGrantSource().(auth.GroupBindingSource)
	require.True(t, ok, "the engine's grant source does not say which of a subject's groups bind them")
	return binder
}

// Work running under a primary person's borrowed authority is decided as their
// own session is. The role such work carries is a stand-in (writer), so it is
// the role their row stores that says they are primary staff.
func TestBorrowedAuthorityOfAPrimaryPersonIsDecidedAsTheirOwnSession(t *testing.T) {
	a, b := clientGroupWorld(t)
	admit(t, a, "primary-owner")
	admit(t, a, "adm")
	// adm is in "other" too, by its owner's approval. Borrowed work reaches an
	// organization's decision through the account scope, which for a primary
	// person is the accounts they are in (client approval); the questions
	// below compare it with their own session about two accounts they are in.
	// A decision about "other" still leaves the client's group out.
	placeStaff(t, a, "other", "adm", auth.AccountViewer)
	seedGroup(t, a, "ops", "Operations", "custom", "")
	seedMembership(t, a, "ops", "primary-owner", "active")
	writeGrant(t, a, auth.SubjectKindGroup, "acct-client", auth.VerbRead, clientGroupApp, auth.GrantDeny)
	writeGrant(t, a, auth.SubjectKindGroup, "acct-client", auth.VerbExecute, clientGroupPart, auth.GrantAllow)

	// The decisions borrowed work reaches grants through are the ones about an
	// account: there the stand-in is replaced by the stored role, and the
	// answers are their own session's, provenance included.
	for _, question := range []struct {
		user          string
		role          auth.Role
		account       string
		verb, of      string
		held          bool
		decidedByRole bool
	}{
		{"primary-owner", auth.RoleOwner, "client", auth.VerbRead, clientGroupApp, false, false},
		{"primary-owner", auth.RoleOwner, "other", auth.VerbRead, clientGroupApp, true, true},
		{"adm", auth.RoleAdmin, "client", auth.VerbExecute, clientGroupPart, true, false},
		{"adm", auth.RoleAdmin, "other", auth.VerbExecute, clientGroupPart, false, true},
	} {
		own := decideAbout(t, b, question.user, question.role, question.account, question.verb, question.of)
		require.Equal(t, question.held, own.Held, "%s about %s in their own session", question.user, question.account)
		require.Equal(t, question.decidedByRole, own.Source == auth.SourceRole, "%s about %s in their own session", question.user, question.account)
		borrowed := b.organizationDecision(borrowedOn(b, question.user), question.account, question.verb, question.of)
		require.Equal(t, own, borrowed, "%s about %s: borrowed work was decided differently from their own session", question.user, question.account)
	}

	// And asked directly which groups bind them for the cluster, a borrowed
	// subject of a primary person gets their own session's answer: the
	// client's group is left out, the group of no account stays. A client's
	// own person keeps every group either way.
	binder := groupBinder(t)
	groups := []string{"acct-client", "ops"}
	ctx := context.Background()
	require.Equal(t, []string{"ops"}, binder.GroupsBinding(ctx, auth.Subject{UserId: "primary-owner", Role: auth.RoleOwner, GroupIds: groups}),
		"his own session: a client account's group is left out for the cluster")
	require.Equal(t, []string{"ops"}, binder.GroupsBinding(ctx, auth.Subject{UserId: "primary-owner", Role: auth.RoleWriter, Unranked: true, GroupIds: groups}),
		"borrowed: the stand-in role was taken for his own, so the client's group bound him")
	require.Equal(t, groups, binder.GroupsBinding(ctx, auth.Subject{UserId: "member", Role: auth.Role("viewer"), GroupIds: groups}))
	require.Equal(t, groups, binder.GroupsBinding(ctx, auth.Subject{UserId: "member", Role: auth.RoleWriter, Unranked: true, GroupIds: groups}),
		"borrowed work of a client's own person lost a group")
	require.Equal(t, groups, binder.GroupsBinding(ctx, auth.Subject{Role: auth.RoleOwner, GroupIds: groups}), "nobody is named: nothing is left out")
}

// userRowReads counts the statements a database handle issues against the
// user concept. The rule's only read of a user row is the stored role of a
// subject whose role is not its own.
type userRowReads struct{ n atomic.Int64 }

func (h *userRowReads) BeforeQuery(ctx context.Context, _ *bun.QueryEvent) context.Context {
	return ctx
}

func (h *userRowReads) AfterQuery(_ context.Context, event *bun.QueryEvent) {
	if strings.Contains(event.Query, "'"+conceptIdentityUser+"'") {
		h.n.Add(1)
	}
}

// rolesReadIn is how many people's stored role the rule has read in this
// request (the memo it keeps them on).
func rolesReadIn(ctx context.Context) int {
	memo, _ := ctx.Value(accountScopeMemoKey{}).(*accountScopeMemo)
	if memo == nil {
		return 0
	}
	memo.mu.Lock()
	defer memo.mu.Unlock()
	return len(memo.primaryStaff)
}

// The rule costs an ordinary session no read: the role on the call is the
// person's own and answers. Only a subject whose role is a stand-in costs the
// read of the stored one, once per request.
func TestOnlyASubjectWhoseRoleIsNotItsOwnCostsTheRoleRead(t *testing.T) {
	a, b := clientGroupWorld(t)
	admit(t, a, "primary-owner")
	writeGrant(t, a, auth.SubjectKindGroup, "acct-client", auth.VerbRead, clientGroupApp, auth.GrantDeny)
	reads := &userRowReads{}
	b.database().AddQueryHook(reads)

	for _, person := range []struct {
		id   string
		role auth.Role
		held bool
	}{{"member", auth.Role("viewer"), false}, {"primary-owner", auth.RoleOwner, true}} {
		ctx := requestOn(b, person.id, person.role)
		subject, ok := auth.SubjectFromContext(ctx)
		require.True(t, ok)
		before := reads.n.Load()
		require.Equal(t, person.held, auth.CapableFor(ctx, subject, auth.VerbRead, clientGroupApp), person.id)
		require.Zero(t, reads.n.Load()-before, "%s's ordinary session read a user row to resolve a capability for the cluster", person.id)
		require.Zero(t, rolesReadIn(ctx), "%s's ordinary session read a stored role", person.id)
		// A decision about the account does not ask which groups bind at all.
		require.False(t, b.OrganizationCapable(ctx, "client", auth.VerbRead, clientGroupApp), person.id)
		require.Zero(t, rolesReadIn(ctx), "%s's decision about the account read a stored role", person.id)
	}

	binder := groupBinder(t)
	ctx := borrowedOn(b, "primary-owner")
	borrowed := auth.Subject{UserId: "primary-owner", Role: auth.RoleWriter, Unranked: true, GroupIds: []string{"acct-client"}}
	before := reads.n.Load()
	require.Empty(t, binder.GroupsBinding(ctx, borrowed))
	require.Empty(t, binder.GroupsBinding(ctx, borrowed))
	require.EqualValues(t, 1, reads.n.Load()-before, "a borrowed subject's stored role is read once per request")
	require.Equal(t, 1, rolesReadIn(ctx))

	// And not even that when none of the groups is a client account's.
	seedGroup(t, a, "ops", "Operations", "custom", "")
	seedMembership(t, a, "ops", "adm", "active")
	ctx = borrowedOn(b, "adm")
	before = reads.n.Load()
	require.Equal(t, []string{"ops"}, binder.GroupsBinding(ctx, auth.Subject{UserId: "adm", Role: auth.RoleWriter, Unranked: true, GroupIds: []string{"ops"}}))
	require.Zero(t, reads.n.Load()-before, "a subject with no client account's group cost a role read")
	require.Zero(t, rolesReadIn(ctx))
}

// A failed read must not turn the rule into "no groups for anybody": the
// groups stay as they were (the answer before this rule), and the failure is
// noted for a reader that would rather refuse.
func TestAFailedReadLeavesEveryGroupBinding(t *testing.T) {
	a, b := clientGroupWorld(t)
	admit(t, a, "primary-owner")
	binder := groupBinder(t)
	groups := []string{"acct-client"}
	own := auth.Subject{UserId: "primary-owner", Role: auth.RoleOwner, GroupIds: groups}
	borrowed := auth.Subject{UserId: "primary-owner", Role: auth.RoleWriter, Unranked: true, GroupIds: groups}
	require.Empty(t, binder.GroupsBinding(context.Background(), own), "healthy: the client's group is left out for the cluster owner")
	require.Empty(t, binder.GroupsBinding(context.Background(), borrowed), "healthy: and for work borrowing his authority")

	// The groups' accounts cannot be read: nothing says a group is a client's.
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	listening, failures := auth.ContextWithReadFailures(cancelled)
	require.Equal(t, groups, binder.GroupsBinding(listening, own), "a failed read of the groups' accounts left a group out")
	require.Error(t, failures.Err(), "the failed read was not noted")

	// The accounts are known to the request, and the stored role cannot be
	// read: nothing says the borrowed subject is primary staff.
	live, stop := context.WithCancel(contextWithAccountScopeMemo(context.Background(), b))
	require.Equal(t, "client", b.membershipsFor(live, "primary-owner").groupAccounts["acct-client"],
		"precondition: the request has resolved the group's account")
	stop()
	listening, failures = auth.ContextWithReadFailures(live)
	require.Equal(t, groups, binder.GroupsBinding(listening, borrowed), "a failed read of the stored role left a group out")
	require.Error(t, failures.Err(), "the failed read of the stored role was not noted")
}

func bareIds(ids []string) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		out = append(out, BareShortId(id))
	}
	return out
}
