package memql

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
)

// What MyAccess says, against a real database (client approval design, step
// 1, docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md):
// the groups a primary person is told they are in, the groups everybody else
// is told as before, and one answer for the whole reply. The wire mapping and
// the stream seam are component/grpc's my_access_grant_test.go.
//
// The cast is boundaryCast (client_boundary_reads_db_test.go): dev is a
// primary developer in no account, "third" a client account nobody from the
// primary side is in, "other" the client account primary-owner owns, and
// member one of client's own people.

// grantGroupIDs is the bare ids of the groups a grant lists, in its order.
func grantGroupIDs(grant AccessGrant) []string {
	ids := make([]string, 0, len(grant.Groups))
	for _, g := range grant.Groups {
		ids = append(ids, g.ID)
	}
	return ids
}

// A primary person is told only the groups of the accounts they reach. A
// membership row in a client account that never admitted them (here one
// written with no approval, which places no primary person) reaches none of
// that account's rows, so listing its group would show them a client that
// their reads say they cannot see. The groups of the accounts they reach, the
// primary account's among them, and groups tied to no account stay listed.
func TestMyAccessListsAPrimaryPersonsGroupsOfTheAccountsTheyReachOnly(t *testing.T) {
	e := boundaryCast(t)
	seedGroup(t, e, "acct-self", "Primary", "account", "self")
	seedGroup(t, e, "g-reviewers", "Reviewers", "custom", "")
	admitToAccount(t, e, "other", "dev", auth.AccountDeveloper)
	for _, group := range []string{"acct-third", "acct-self", "g-reviewers"} {
		seedMembership(t, e, group, "dev", "active")
	}
	require.Empty(t, e.InClientAccount(context.Background(), "dev", "third"),
		"fixture: dev's active row in third's group must place nobody, or the filter below is never asked")

	grant := e.ResolveAccessGrant(ownSession(t, e, "dev", auth.RoleDeveloper))
	require.True(t, grant.PrimaryStaff, "a developer in their own session is primary staff")
	require.False(t, grant.EveryAccount, "a person never reaches every account")
	require.Equal(t, []string{"other", "self"}, grant.AccountIDs)
	require.Equal(t, []string{"acct-other", "acct-self", "g-reviewers"}, grantGroupIDs(grant),
		"third's group must be left out: third never admitted dev, and a group listed beside account ids that do not reach it names a client dev cannot read")
	names := map[string]string{}
	for _, g := range grant.Groups {
		names[g.ID] = g.AccountName
	}
	require.Equal(t, map[string]string{"acct-other": "Other", "acct-self": "Primary", "g-reviewers": ""}, names)
}

// Everybody the boundary does not judge is told every group they are in, as
// before this step: the filter above is a primary person's alone. The first
// person here holds a role scoped to client, so their account scope reaches
// client and no other account, and they are in other's group as well. They
// were told about both groups before, and they still are. A filter applied to
// everybody would drop other's group and change what a client's people read.
func TestMyAccessListsTheGroupsOfAPersonItDoesNotJudgeAsBefore(t *testing.T) {
	e := boundaryCast(t)
	const lead = "lead-b14"
	leadRole := auth.Role("client-lead-b14")
	seedPrincipal(t, e, lead, leadRole)
	seedMembership(t, e, "acct-client", lead, "active")
	seedMembership(t, e, "acct-other", lead, "active")
	// Installed after every seed write, so that no seed is judged by a catalog
	// whose roles hold nothing (TestCallAccountOfAScopedRoleIsItsAccount).
	installCallAccountCatalog(t, callAccountCatalog{scoped: map[string]string{string(leadRole): conceptAccountsAccount + ":client"}})
	require.False(t, auth.IsClusterOperator(leadRole), "fixture: a scoped role is not primary staff, whatever its rank")

	scoped := e.ResolveAccessGrant(ownSession(t, e, lead, leadRole))
	require.False(t, scoped.PrimaryStaff)
	require.False(t, scoped.EveryAccount)
	require.Equal(t, []string{"client"}, scoped.AccountIDs, "fixture: the role's scope reaches client alone")
	require.Equal(t, []string{"acct-client", "acct-other"}, grantGroupIDs(scoped),
		"a person the boundary does not judge is told every group they are in, as before")

	// And a client's own member, whose scope is their groups.
	member := e.ResolveAccessGrant(ownSession(t, e, "member", clientOwnerRole))
	require.False(t, member.PrimaryStaff)
	require.False(t, member.EveryAccount)
	require.Equal(t, []string{"client"}, member.AccountIDs)
	require.Equal(t, []string{"acct-client"}, grantGroupIDs(member))
}

// One answer for the whole reply. primary_staff, the account scope and the
// group filter each ask who the person is, and outside a person's own session
// each ask reads their stored role. The reply reads it as one request does,
// so it cannot say primary staff beside a scope resolved as if the person
// were not, or the reverse, when their role changes or a read fails between
// two asks.
func TestMyAccessJudgesAPersonOnceForTheWholeReply(t *testing.T) {
	e := boundaryCast(t)
	counter := &userRowReadCounter{}
	e.database().AddQueryHook(counter)
	// Borrowed authority: its role is a stand-in, so the boundary reads the
	// person's stored role (roleIsNotTheActorsOwn).
	borrowed := func() context.Context { return auth.ContextWithUserActor(context.Background(), "dev") }

	once := counter.counted(contextWithAccountScopeMemo(borrowed(), e), func(ctx context.Context) {
		require.True(t, e.humanContentOperator(ctx), "fixture: a primary developer's borrowed authority is judged")
		e.resolveAccountScope(ctx)
	})
	require.Positive(t, once, "a stand-in's stored role must be read, or this measures nothing")

	var grant AccessGrant
	reply := counter.counted(borrowed(), func(ctx context.Context) { grant = e.ResolveAccessGrant(ctx) })
	require.True(t, grant.PrimaryStaff)
	require.Equal(t, []string{"self"}, grant.AccountIDs)
	require.Equal(t, once, reply,
		"the reply read the person's user row %d times and one resolution reads it %d times: the judged test was asked afresh", reply, once)
}

// userRowReadCounter counts the statements, on a context it marks, that read
// the identity user concept: the judged test's stored-role read and the user
// row the allowed set reads.
type userRowReadCounter struct {
	mu    sync.Mutex
	count int
}

type userRowReadCounterKey struct{}

func (c *userRowReadCounter) BeforeQuery(ctx context.Context, _ *bun.QueryEvent) context.Context {
	return ctx
}

func (c *userRowReadCounter) AfterQuery(ctx context.Context, event *bun.QueryEvent) {
	if ctx.Value(userRowReadCounterKey{}) != c || !strings.Contains(event.Query, "'"+conceptIdentityUser+"'") {
		return
	}
	c.mu.Lock()
	c.count++
	c.mu.Unlock()
}

// counted runs fn on a context whose user-row reads c counts, and returns how
// many there were.
func (c *userRowReadCounter) counted(ctx context.Context, fn func(context.Context)) int {
	c.mu.Lock()
	c.count = 0
	c.mu.Unlock()
	fn(context.WithValue(ctx, userRowReadCounterKey{}, c))
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.count
}
