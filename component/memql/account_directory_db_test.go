package memql

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"sort"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

// One request reads the account directory once (account_access_policy.go).
//
// An account's access state is the account row plus five whole concepts that
// are the same for every account: users, groups, memberships, invitations and
// grants. Loading the state per account made a person in N accounts pay for
// those five N times on every read, and the client boundary makes primary
// staff such people. These tests hold the shared directory to the state
// loadAccountAccess builds, count the statements, and check that sharing the
// maps is safe because no read path writes to them.

// identityReadCounter counts the statements, made on a context that carries
// it, whose text names one of the directory's five concepts.
type identityReadCounter struct {
	mu         sync.Mutex
	statements []string
}

type identityReadCounterKey struct{}

var directoryConcepts = []string{conceptIdentityUser, conceptIdentityGroup, conceptIdentityGroupMembership, "v1:identity:invitation", "v1:rbac:grant"}

func (c *identityReadCounter) BeforeQuery(ctx context.Context, _ *bun.QueryEvent) context.Context {
	return ctx
}

func (c *identityReadCounter) AfterQuery(ctx context.Context, event *bun.QueryEvent) {
	if ctx.Value(identityReadCounterKey{}) != c {
		return
	}
	for _, concept := range directoryConcepts {
		if strings.Contains(event.Query, "'"+concept+"'") {
			c.mu.Lock()
			c.statements = append(c.statements, event.Query)
			c.mu.Unlock()
			return
		}
	}
}

// counted runs fn on a context whose statements c counts, and returns how many
// named a directory concept.
func (c *identityReadCounter) counted(ctx context.Context, fn func(context.Context)) int {
	c.mu.Lock()
	c.statements = nil
	c.mu.Unlock()
	fn(context.WithValue(ctx, identityReadCounterKey{}, c))
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.statements)
}

// directoryFixture is the hierarchy fixture with the primary account's row,
// two more client accounts, and "member3", a client's own person who is a
// member of client, third and fourth.
func directoryFixture(t *testing.T) *MemQLEngine {
	t.Helper()
	e, _, _ := hierarchyFixture(t)
	seedAccountOwnedBy(t, e, "primary-owner", auth.RoleOwner, "self", "Primary")
	seedPrincipal(t, e, "member3", clientOwnerRole)
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	for _, account := range []string{"third", "fourth"} {
		seedAccountOwnedBy(t, e, "client-owner", clientOwnerRole, account, strings.ToUpper(account[:1])+account[1:])
		seedGroup(t, e, "acct-"+account, account, "account", account)
	}
	for _, account := range []string{"client", "third", "fourth"} {
		seedMembership(t, e, "acct-"+account, "member3", "active")
	}
	// A place the account gave a primary person, so inAccount and role differ
	// for somebody in this fixture.
	placeStaff(t, e, "client", "dev", auth.AccountAdmin)
	return e
}

// rosterForComparison is a roster as its reader sees it, with every list of
// strings sorted: the roster lists a group's people in the order a map
// yields them, which is not the same twice.
func rosterForComparison(t *testing.T, roster map[string]any) any {
	t.Helper()
	encoded, err := json.Marshal(roster)
	require.NoError(t, err)
	var decoded any
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	var normalise func(any) any
	normalise = func(v any) any {
		switch value := v.(type) {
		case map[string]any:
			for key, inner := range value {
				value[key] = normalise(inner)
			}
			return value
		case []any:
			texts := make([]string, 0, len(value))
			for i, inner := range value {
				value[i] = normalise(inner)
				if text, ok := inner.(string); ok {
					texts = append(texts, text)
				}
			}
			if len(texts) == len(value) {
				sort.Strings(texts)
				for i, text := range texts {
					value[i] = text
				}
			}
			return value
		default:
			return v
		}
	}
	return normalise(decoded)
}

// loadedState is the state loadAccountAccess builds, read the way the builtin
// reads it.
func loadedState(t *testing.T, e *MemQLEngine, account string) (*accountAccessState, error) {
	t.Helper()
	var state *accountAccessState
	err := e.database().RunInTx(context.Background(), nil, func(ctx context.Context, tx bun.Tx) error {
		s, err := loadAccountAccess(ctx, tx, account)
		state = s
		return err
	})
	return state, err
}

func TestTheSharedDirectoryBuildsTheStateLoadAccountAccessBuilds(t *testing.T) {
	e := directoryFixture(t)
	people := []string{"primary-owner", "client-owner", "developer-a", "developer-b", "member", "member3", "stranger", "dev", "nobody-with-such-an-id"}
	ctx := contextWithAccountScopeMemo(rankActorCtx("member3", clientOwnerRole), e)

	for _, account := range []string{"self", "client", "other", "third"} {
		shared, err := e.accountAccessFor(ctx, account)
		require.NoError(t, err, "%s through the shared directory", account)
		loaded, err := loadedState(t, e, account)
		require.NoError(t, err, "%s loaded whole", account)

		require.Equal(t, loaded.owner(), shared.owner(), "%s: owner", account)
		require.Equal(t, loaded.ceiling(), shared.ceiling(), "%s: ceiling", account)
		require.Equal(t, loaded.account.ID, shared.account.ID)
		require.JSONEq(t, string(loaded.account.Payload), string(shared.account.Payload))
		for _, person := range people {
			require.Equal(t, loaded.role(person), shared.role(person), "%s: role of %s", account, person)
			require.Equal(t, loaded.inAccount(person), shared.inAccount(person), "%s: inAccount of %s", account, person)
			require.Equal(t, loaded.manager(person), shared.manager(person), "%s: manager of %s", account, person)
			loadedApps, loadedExplicit := loaded.assignedApps(person)
			sharedApps, sharedExplicit := shared.assignedApps(person)
			require.Equal(t, loadedExplicit, sharedExplicit, "%s: assignedApps of %s", account, person)
			require.ElementsMatch(t, loadedApps, sharedApps, "%s: assignedApps of %s", account, person)
		}
		require.Equal(t, rosterForComparison(t, loaded.roster(loaded.owner(), "")), rosterForComparison(t, shared.roster(shared.owner(), "")), "%s: roster for its owner", account)

		// Asked again in the same request, the state is the one already built.
		again, err := e.accountAccessFor(ctx, "v1:accounts:account:"+account)
		require.NoError(t, err)
		require.Same(t, shared, again, "%s: one state per account per request", account)
	}

	// Spot checks, so agreement cannot hide a shared mistake.
	client, err := e.accountAccessFor(ctx, "client")
	require.NoError(t, err)
	require.Equal(t, "client-owner", client.owner())
	require.Equal(t, auth.AccountDeveloper, client.inAccount("primary-owner"))
	require.Equal(t, auth.AccountAdmin, client.inAccount("dev"))
	require.Equal(t, auth.AccountViewer, client.role("member3"))
	require.Equal(t, []string{"app:deployables", "app:email"}, client.ceiling())
	primary, err := e.accountAccessFor(ctx, "self")
	require.NoError(t, err)
	require.Equal(t, auth.AccountOwner, primary.role("primary-owner"))
	require.Equal(t, auth.AccountDeveloper, primary.role("dev"), "the primary account keeps the cluster role's meaning")

	// An account that is not active is refused by both, with the same answer;
	// so is one that does not exist.
	seedAuthorityFixture(t, e, conceptAccount, "gone", map[string]any{"ownerUserId": "client-owner", "name": "Gone", "status": "archived", "domainStatus": "unverified"})
	for _, account := range []string{"gone", "never-was"} {
		_, err = e.accountAccessFor(ctx, account)
		require.ErrorIs(t, err, errAccountUnavailable, "%s through the shared directory", account)
		_, err = loadedState(t, e, account)
		require.ErrorIs(t, err, errAccountUnavailable, "%s loaded whole", account)
	}
}

func TestAccountStatesOfOneRequestShareOneDirectoryRead(t *testing.T) {
	e := directoryFixture(t)
	counter := &identityReadCounter{}
	e.database().AddQueryHook(counter)

	read := func(user string) int {
		return counter.counted(rankActorCtx(user, clientOwnerRole), func(ctx context.Context) {
			idsVisibleTo(t, e, ctx, "query sitesAll()")
		})
	}
	// Whatever the node reads once and keeps (the role catalog, the principal
	// table) is read before anything is counted, by somebody else.
	read("client-owner")
	// member3 is in three accounts and member in one. Each reads the sites
	// once, in a request of its own.
	three := read("member3")
	one := read("member")
	require.Positive(t, one, "the read names no identity concept at all, so this measures nothing")
	require.Equal(t, one, three, "a person in three accounts read the identity concepts %d times and a person in one %d times: the directory is being read per account", three, one)

	// Stated directly: three states in one request read each directory
	// concept once, and a fourth state reads none again.
	ctx := contextWithAccountScopeMemo(rankActorCtx("member3", clientOwnerRole), e)
	first := counter.counted(ctx, func(ctx context.Context) {
		for _, account := range []string{"client", "third", "fourth"} {
			_, err := e.accountAccessFor(ctx, account)
			require.NoError(t, err)
		}
	})
	require.Equal(t, len(directoryConcepts), first, "three account states in one request")
	more := counter.counted(ctx, func(ctx context.Context) {
		_, err := e.accountAccessFor(ctx, "other")
		require.NoError(t, err)
		_, err = e.accountAccessFor(ctx, "client")
		require.NoError(t, err)
	})
	require.Zero(t, more, "a state built later in the same request read the directory again")

	// The next request reads it again: the directory is one request's, never
	// memory this node keeps.
	next := counter.counted(contextWithAccountScopeMemo(rankActorCtx("member3", clientOwnerRole), e), func(ctx context.Context) {
		_, err := e.accountAccessFor(ctx, "client")
		require.NoError(t, err)
	})
	require.Equal(t, len(directoryConcepts), next)
}

// directorySnapshot is what a directory held when it was loaded: every row's
// version and payload, by map and key.
func directorySnapshot(dir *accountDirectory) map[string]string {
	out := map[string]string{}
	version := func(row memorynodes.MemoryNode) string {
		return row.ID + "@" + row.CreatedAt.UTC().Format("2006-01-02T15:04:05.000000Z") + " " + string(row.Payload)
	}
	for name, rows := range map[string]map[string]memorynodes.MemoryNode{"users": dir.users, "groups": dir.groups, "members": dir.members, "invitations": dir.invitations} {
		for key, row := range rows {
			out[name+"/"+key] = version(row)
		}
	}
	for _, row := range dir.grants {
		out["grants/"+row.ID] = version(row)
	}
	return out
}

func TestAReadPathNeverWritesTheSharedDirectory(t *testing.T) {
	e := directoryFixture(t)
	// A grant in the directory, so its slice is not empty.
	seedAuthorityFixture(t, e, "v1:rbac:grant", "grant-directory-test", map[string]any{
		"subjectKind": "group", "subjectId": "acct-third", "verb": "read", "resourceType": "app:email", "effect": "allow", "active": true,
	})

	for _, user := range []string{"member3", "member", "dev"} {
		role := clientOwnerRole
		if user == "dev" {
			role = auth.RoleDeveloper
		}
		ctx := contextWithAccountScopeMemo(rankActorCtx(user, role), e)
		memo, _ := ctx.Value(accountScopeMemoKey{}).(*accountScopeMemo)
		require.NotNil(t, memo)
		// The request's one directory, loaded through the memo the read below
		// will use.
		dir, err := memo.directory(ctx, e.database())
		require.NoError(t, err)
		before := directorySnapshot(dir)
		require.NotEmpty(t, dir.users)
		require.NotEmpty(t, dir.groups)
		require.NotEmpty(t, dir.members)
		require.NotEmpty(t, dir.grants)

		// The read paths that build account states: a bound read of an
		// organization kind, the capability decisions behind it, the cache
		// key's facts, and every question a state answers.
		idsVisibleTo(t, e, ctx, "query sitesAll()")
		for _, account := range []string{"self", "client", "other", "third", "fourth"} {
			e.OrganizationCapable(ctx, account, auth.VerbRead, "app:deployables")
			e.OrganizationCapable(ctx, account, auth.VerbUpdate, auth.ResourceData)
			state, err := e.accountAccessFor(ctx, account)
			require.NoError(t, err)
			require.True(t, reflect.ValueOf(state.users).Pointer() == reflect.ValueOf(dir.users).Pointer(), "%s: the state does not share the request's directory", account)
			for person := range dir.users {
				state.role(person)
				state.inAccount(person)
				state.manager(person)
				state.assignedApps(person)
				state.operator(person)
				state.staff(person)
			}
			state.owner()
			state.ceiling()
			state.roster(state.owner(), "")
		}
		e.accountAccessFingerprint(ctx)
		e.developerPeerOwners(ctx)

		again, err := memo.directory(ctx, e.database())
		require.NoError(t, err)
		require.Same(t, dir, again)
		require.Equal(t, before, directorySnapshot(dir), "a read as %s wrote to the directory every account state of the request shares", user)
	}
}

func TestWithoutAMemoAnAccountStateIsLoadedAsBefore(t *testing.T) {
	e := directoryFixture(t)
	counter := &identityReadCounter{}
	e.database().AddQueryHook(counter)
	ctx := rankActorCtx("member3", clientOwnerRole)
	require.Nil(t, ctx.Value(accountScopeMemoKey{}))

	// Every call loads the state whole: the five concepts each time, and maps
	// of its own that nothing else holds.
	var first, second *accountAccessState
	reads := counter.counted(ctx, func(ctx context.Context) {
		var err error
		first, err = e.accountAccessFor(ctx, "client")
		require.NoError(t, err)
		second, err = e.accountAccessFor(ctx, "client")
		require.NoError(t, err)
	})
	require.Equal(t, 2*len(directoryConcepts), reads)
	require.NotSame(t, first, second)
	first.users["invented"] = memorynodes.MemoryNode{ID: "invented"}
	require.NotContains(t, second.users, "invented", "two states loaded without a memo share a map")

	loaded, err := loadedState(t, e, "client")
	require.NoError(t, err)
	require.Equal(t, loaded.owner(), second.owner())
	require.Equal(t, loaded.ceiling(), second.ceiling())
	for _, person := range []string{"primary-owner", "client-owner", "member", "member3", "dev", "stranger"} {
		require.Equal(t, loaded.role(person), second.role(person), "role of %s", person)
		require.Equal(t, loaded.inAccount(person), second.inAccount(person), "inAccount of %s", person)
	}

	_, err = e.accountAccessFor(ctx, "never-was")
	require.ErrorIs(t, err, errAccountUnavailable)

	// With no database there is nothing to ask, memo or not.
	for _, ctx := range []context.Context{ctx, contextWithAccountScopeMemo(ctx, &MemQLEngine{})} {
		_, err = (&MemQLEngine{}).accountAccessFor(ctx, "client")
		require.Error(t, err)
		require.False(t, errors.Is(err, errAccountUnavailable), "an engine with no database must not answer that the account is not active")
	}
}
