package groups

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
)

// A CLIENT ACCOUNT'S GROUPS ARE MANAGED BY THE ACCOUNT'S OWN RULE, AND ITS
// PEOPLE ARE LISTED ONLY TO ITS MANAGERS AND THE CLUSTER OWNER (client approval
// design, step 1, "Administering a client account from outside it", D14; Task
// B13 of docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md).
//
// Against a real engine over a connection-local graph, with the PRODUCTION
// adapter (engineAdapter, plugin.go), because the answers are the engine's
// account access state: who is in the client account, at which role, and
// whether the caller sees its people (accountAccess's seesPeople, Task B4).
//
// THE CAST. A client account `client`, owned by its own person `client-owner`
// (cluster role viewer), with a client's own member `member` and a custom group
// `client-team`. The primary owner `owner`, the person the primary account
// names, a second owner-role person `own2` and a primary developer `dev` are in
// no client account. `lead`, a primary developer, is in `client` as a
// Developer its owner placed (the approval is on the membership row).

type boundaryWorld struct {
	eng *memql.MemQLEngine
	db  *sql.DB
	i   *Integration
}

func newBoundaryWorld(t *testing.T) *boundaryWorld {
	t.Helper()
	eng, db := connectionLocalEngine(t, "client group boundary")
	previousCatalog, previousGrants, previousMembers := auth.InstalledCapabilityCatalog(), auth.InstalledGrantSource(), auth.InstalledMembershipSource()
	t.Cleanup(func() {
		auth.SetCapabilityCatalog(previousCatalog)
		auth.SetGrantSource(previousGrants)
		auth.SetMembershipSource(previousMembers)
	})
	// The roles answer from the compiled mirror: owner and developer hold
	// `update` on `group`.
	auth.SetCapabilityCatalog(nil)
	eng.InstallGrantResolution()
	w := &boundaryWorld{eng: eng, db: db.DB, i: New(engineAdapter{eng}, nil)}
	for id, role := range map[string]string{"owner": "owner", "dev": "developer", "lead": "developer", "client-owner": "viewer", "member": "writer"} {
		w.exec(t, fmt.Sprintf(`insert("v1:identity:user", id=%s, payload={"displayName":%s, "primaryEmail":%s, "role":%s, "active":true})`,
			langparser.QuoteString(id), langparser.QuoteString(id), langparser.QuoteString(id+"@example.test"), langparser.QuoteString(role)))
	}
	// A second owner-role person, as an older install or a test database holds
	// one. The engine refuses to write it (account_single_owner), so it is
	// inserted directly.
	raw, err := json.Marshal(map[string]any{"displayName": "own2", "primaryEmail": "own2@example.test", "role": "owner", "active": true})
	require.NoError(t, err)
	_, err = w.db.ExecContext(context.Background(),
		`INSERT INTO "MemoryNodes" (id,"createdAt","createdBy",concept,type,schema,payload,provenance) VALUES ($1,$2,'test-fixture','v1:identity:user','object','{}',$3,'{"kind":"system","name":"test-fixture"}')`,
		"v1:identity:user:own2", time.Now().UTC(), string(raw))
	require.NoError(t, err)
	w.eng.InvalidateCacheForConcept("v1:identity:user")
	// The primary account names `owner`: the primary owner, the one person
	// outside a client account its roster shows the people to (step 2,
	// primaryOwnerInTx), and not every owner-role person.
	w.exec(t, `insert("v1:accounts:account", id="self", payload={"name":"Primary", "ownerUserId":"owner", "status":"active", "domainStatus":"unverified"})`)
	// The account and its group as the engine writes them: the group's
	// accountId bare, because groupsForAccount matches the field as stored
	// (it carries no @relationship, concepts.memql says why).
	w.exec(t, `insert("v1:accounts:account", id="client", payload={"name":"Client", "ownerUserId":"client-owner", "status":"active", "domainStatus":"unverified"})`)
	require.NoError(t, w.i.store.WriteGroup(SystemActorContext(context.Background()), Group{ID: "acct-client", Name: "Client", Kind: KindAccount, AccountID: "client", Status: StatusActive}))
	w.member(t, "acct-client", "client-owner", nil)
	w.member(t, "acct-client", "member", nil)
	w.member(t, "acct-client", "lead", map[string]any{"organizationRole": "developer", "addedBy": "client-owner", "clientApprovedBy": "client-owner"})
	require.NoError(t, w.i.store.WriteGroup(SystemActorContext(context.Background()), Group{ID: "client-team", Name: "Client team", Kind: KindCustom, AccountID: "client", Status: StatusActive}))
	return w
}

func (w *boundaryWorld) exec(t *testing.T, q string) {
	t.Helper()
	_, err := w.eng.Execute(SystemActorContext(context.Background()), q)
	require.NoError(t, err, q)
}

// member inserts an active membership of group for user directly, as the
// account access writer would store it, with extra merged last. A direct
// insert because only that writer may set the role and approval fields, and
// this suite tests the doors, not the writer.
func (w *boundaryWorld) member(t *testing.T, group, user string, extra map[string]any) {
	t.Helper()
	payload := map[string]any{
		"ownerUserId": "", "accountId": "client", "groupId": "v1:identity:group:" + group,
		"userId": "v1:identity:user:" + user, "status": "active", "origin": OriginAdded,
	}
	for key, value := range extra {
		payload[key] = value
	}
	raw, err := json.Marshal(payload)
	require.NoError(t, err)
	_, err = w.db.ExecContext(context.Background(),
		`INSERT INTO "MemoryNodes" (id,"createdAt","createdBy",concept,type,schema,payload,provenance) VALUES ($1,$2,'test-fixture','v1:identity:groupMembership','object','{}',$3,'{"kind":"system","name":"test-fixture"}')`,
		"v1:identity:groupMembership:"+group+"-"+user, time.Now().UTC(), string(raw))
	require.NoError(t, err)
	w.eng.InvalidateCacheForConcept("v1:identity:groupMembership")
}

// as is a signed-in person on the request path: their actor and the token the
// engine attributes writes to.
func as(user string, role auth.Role) context.Context {
	return auth.ContextWithToken(callerCtx(user, role), &auth.TokenInfo{Subject: user})
}

func rosterIds(t *testing.T, w *boundaryWorld, ctx context.Context, group string) ([]string, error) {
	t.Helper()
	nodes, err := w.i.handleGroupPeople(ctx, map[string]any{"groupId": group}, 0)
	if err != nil {
		return nil, err
	}
	ids := []string{}
	for _, node := range nodes {
		ids = append(ids, node.ID)
	}
	sort.Strings(ids)
	return ids, nil
}

func TestGroupPeopleOfAClientAccount(t *testing.T) {
	w := newBoundaryWorld(t)
	people := []string{"client-owner", "lead", "member"}

	// A PRIMARY DEVELOPER OUTSIDE IT holds group management by role, and the
	// account answers that they do not see its people. Nor does an owner-role
	// person the primary account does not name: the role is not the power.
	for _, group := range []string{"acct-client", "client-team"} {
		for name, ctx := range map[string]context.Context{
			"a primary developer outside the client":        as("dev", auth.RoleDeveloper),
			"a second owner-role person outside the client": as("own2", auth.RoleOwner),
		} {
			_, err := rosterIds(t, w, ctx, group)
			require.Equal(t, CodeCapabilityMissing, RefusalCode(err), "%s read the people of %s: %v", name, group, err)
		}
	}

	// THE PRIMARY OWNER OUTSIDE IT sees its people (D14: replacing its owner
	// needs them), and so does a manager inside it.
	for name, ctx := range map[string]context.Context{
		"the primary owner outside the client": as("owner", auth.RoleOwner),
		"the client's Developer":               as("lead", auth.RoleDeveloper),
	} {
		got, err := rosterIds(t, w, ctx, "acct-client")
		require.NoError(t, err, name)
		require.Equal(t, people, got, "%s", name)
	}
}

// THE OTHER DOORS ALREADY ASK THE ACCOUNT (Task B4): a client account's group
// is created, renamed, archived and its members changed only through account
// access management, which refuses somebody the account has not added. This
// holds that for the five doors, against a manager inside who passes them.
func TestGroupDoorsFollowTheAccountsOwnRule(t *testing.T) {
	w := newBoundaryWorld(t)
	doors := []struct {
		name string
		call func(ctx context.Context) error
	}{
		{"groupCreate", func(ctx context.Context) error {
			_, err := w.i.handleGroupCreate(ctx, map[string]any{"name": "Made from outside", "accountId": "client"}, 0)
			return err
		}},
		{"groupUpdate", func(ctx context.Context) error {
			_, err := w.i.handleGroupUpdate(ctx, map[string]any{"groupId": "client-team", "name": "Renamed"}, 0)
			return err
		}},
		{"groupMemberAdd", func(ctx context.Context) error {
			_, err := w.i.handleGroupMemberAdd(ctx, map[string]any{"groupId": "client-team", "userId": "member"}, 0)
			return err
		}},
		{"groupMemberRemove", func(ctx context.Context) error {
			_, err := w.i.handleGroupMemberRemove(ctx, map[string]any{"groupId": "acct-client", "userId": "member"}, 0)
			return err
		}},
		{"groupArchive", func(ctx context.Context) error {
			_, err := w.i.handleGroupArchive(ctx, map[string]any{"groupId": "client-team"}, 0)
			return err
		}},
	}
	for _, outsider := range []struct {
		name string
		ctx  context.Context
	}{
		{"a primary developer", as("dev", auth.RoleDeveloper)},
		{"the primary owner", as("owner", auth.RoleOwner)},
	} {
		for _, door := range doors {
			err := door.call(outsider.ctx)
			require.Error(t, err, "%s outside the client passed %s", outsider.name, door.name)
			require.True(t, strings.Contains(err.Error(), "account_access_refused"), "%s outside the client, %s: %v", outsider.name, door.name, err)
		}
	}
	// The client's Developer passes every door; archiving last, because it
	// ends the group the others act on.
	for _, door := range doors {
		require.NoError(t, door.call(as("lead", auth.RoleDeveloper)), "the client's Developer, %s", door.name)
	}
}

// TestGroupPeopleIsAsBeforeForPeopleTheBoundaryDoesNotJudge: the roster
// narrowing is for primary staff alone (requireClientPeopleSeen; the
// controller's ruling on Review R3, finding F3). Everybody the client boundary
// does not judge is answered by the organization guard, as before client
// approval, and lists a client's group's people whenever that guard admits
// them: a client's own person below Admin who manages groups through an
// organization grant, the operator credential, and a person whose role is
// scoped to the client's account. Each was refused by the roster before this
// rule, so each case fails without it. The judged people keep the narrowing
// (TestGroupPeopleOfAClientAccount above).
func TestGroupPeopleIsAsBeforeForPeopleTheBoundaryDoesNotJudge(t *testing.T) {
	w := newBoundaryWorld(t)
	people := []string{"client-owner", "lead", "member"}
	seed := SystemActorContext(context.Background())

	t.Run("a client's own person below Admin who manages groups by an organization grant", func(t *testing.T) {
		// member (a writer, the client's Member) is given `update` on `group`
		// by an allow on board, a group of no account, which takes part in
		// every decision about one account.
		require.NoError(t, w.i.store.WriteGroup(seed, Group{ID: "board", Name: "Board", Kind: KindCustom, Status: StatusActive}))
		require.NoError(t, w.i.store.WriteMembership(seed, Membership{ID: MembershipID("board", "member"), GroupID: "board", UserID: "member", Origin: OriginAdded, Status: StatusActive}, "owner", ""))
		grant := auth.GrantRowID(auth.SubjectKindGroup, "board", auth.VerbUpdate, auth.ResourceGroup)
		w.exec(t, fmt.Sprintf(`mutation writeGrant(grantId: %s, subjectKind: "group", subjectId: "board", verb: "update", resourceType: "group", effect: "allow", grantedBy: "people-boundary-fixture")`,
			langparser.QuoteString(grant)))
		require.False(t, w.eng.ClientBoundaryJudges(as("member", auth.RoleWriter)), "precondition: the boundary does not judge a client's own person")
		got, err := rosterIds(t, w, as("member", auth.RoleWriter), "acct-client")
		require.NoError(t, err)
		require.Equal(t, people, got)
	})

	t.Run("the operator credential", func(t *testing.T) {
		// Kept outside the boundary on purpose: it is how the cluster is operated.
		claims := map[string]any{"sub": auth.OperatorSubject, "role": string(auth.RoleOwner), auth.OperatorClaimKey: map[string]any{"source": "operator_key"}}
		operator := auth.ContextWithAccess(auth.ContextWithClaims(context.Background(), claims), auth.FallbackFromClaims(claims))
		require.False(t, w.eng.ClientBoundaryJudges(operator), "precondition: the boundary does not judge the operator credential")
		got, err := rosterIds(t, w, operator, "acct-client")
		require.NoError(t, err)
		require.Equal(t, people, got)
	})

	t.Run("a person whose role is scoped to the client's account", func(t *testing.T) {
		// At a rank above admin, which makes nobody primary staff. They manage
		// groups by that role, in that account, as its own member.
		auth.SetCapabilityCatalog(scopedGroupCatalog{role: "client-lead", account: "v1:accounts:account:client"})
		t.Cleanup(func() { auth.SetCapabilityCatalog(nil) })
		w.exec(t, `insert("v1:identity:user", id="scoped", payload={"displayName":"scoped", "primaryEmail":"scoped@example.test", "role":"client-lead", "active":true})`)
		w.member(t, "acct-client", "scoped", nil)
		require.False(t, auth.IsClusterOperator("client-lead"), "precondition: a scoped role is not primary staff, whatever its rank")
		require.False(t, w.eng.ClientBoundaryJudges(as("scoped", "client-lead")), "precondition: the boundary does not judge a scoped role")
		got, err := rosterIds(t, w, as("scoped", "client-lead"), "acct-client")
		require.NoError(t, err)
		require.Equal(t, []string{"client-owner", "lead", "member", "scoped"}, got)
	})
}

// scopedGroupCatalog is the role level of the scoped case: the seeded ranks,
// one role more, scoped to one account and holding group management there
// (an administrator authors such a role for one organization, groups and
// grants design, D10), and the owner role holding everything, which the
// store's own reads run as (SystemActorContext).
type scopedGroupCatalog struct{ role, account string }

func (c scopedGroupCatalog) Rank(slug string) (int, bool) {
	if slug == c.role {
		return 250, true
	}
	rank, ok := map[string]int{"owner": 400, "developer": 300, "admin": 200, "user": 100, "writer": 100, "viewer": 50, "reader": 50}[slug]
	return rank, ok
}
func (c scopedGroupCatalog) Name(slug string) string { return slug }
func (c scopedGroupCatalog) Scope(slug string) string {
	if slug == c.role {
		return c.account
	}
	return ""
}
func (c scopedGroupCatalog) Active(slug string) bool { _, ok := c.Rank(slug); return ok }
func (c scopedGroupCatalog) Holds(slug, verb, resource string) bool {
	return slug == "owner" || (slug == c.role && resource == auth.ResourceGroup && (verb == auth.VerbRead || verb == auth.VerbUpdate))
}
func (c scopedGroupCatalog) Grants(slug string) []auth.VerbResource {
	if slug == c.role {
		return []auth.VerbResource{{Verb: auth.VerbRead, Resource: auth.ResourceGroup}, {Verb: auth.VerbUpdate, Resource: auth.ResourceGroup}}
	}
	return nil
}
