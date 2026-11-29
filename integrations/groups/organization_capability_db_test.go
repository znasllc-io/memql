package groups

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
)

// A DECISION ABOUT ONE ACCOUNT'S GROUPS (requireOrganizationCapability) binds
// that account's groups for every member, primary staff included, and no other
// client account's group takes part. The rule is the engine's per-organization
// decision; the reason a database is needed is that the one place that leaves a
// client's group out for primary staff, the engine's grant source
// (GroupsBinding in component/memql/rbac_grants.go), reads the groups' accounts
// and the grants from rows.

// guardWorld is a real engine over a connection-local graph, installed as the
// cluster's grant and membership source, with two client accounts, x and y,
// and the primary account, each with its own group, and three people: the
// cluster owner; dev, a primary developer in all three groups; and person, a
// client's own member of x's group. person's role (writer) holds no `update` on
// `group`, so they are given it by an allow on board, a group of no account,
// which takes part in every decision. It could not be a grant naming them: a
// user grant outranks every group grant, and the deny below would then decide
// nothing for them.
type guardWorld struct {
	eng *memql.MemQLEngine
	i   *Integration
}

func newGuardWorld(t *testing.T) *guardWorld {
	t.Helper()
	eng, _ := connectionLocalEngine(t, "organization group guard")
	previousCatalog, previousGrants, previousMembers := auth.InstalledCapabilityCatalog(), auth.InstalledGrantSource(), auth.InstalledMembershipSource()
	t.Cleanup(func() {
		auth.SetCapabilityCatalog(previousCatalog)
		auth.SetGrantSource(previousGrants)
		auth.SetMembershipSource(previousMembers)
	})
	// The roles answer from the compiled mirror: owner and developer hold
	// `update` on `group`, writer does not.
	auth.SetCapabilityCatalog(nil)
	eng.InstallGrantResolution()
	w := &guardWorld{eng: eng, i: New(setupDBEngine{eng}, nil)}
	seed := SystemActorContext(context.Background())

	for id, role := range map[string]string{"owner": "owner", "dev": "developer", "person": "writer"} {
		w.exec(t, fmt.Sprintf(`insert("v1:identity:user", id=%s, payload={"displayName":%s, "primaryEmail":%s, "role":%s, "active":true})`,
			langparser.QuoteString(id), langparser.QuoteString(id), langparser.QuoteString(id+"@example.test"), langparser.QuoteString(role)))
	}
	for _, account := range []string{"x", "y", "self"} {
		w.exec(t, fmt.Sprintf(`insert("v1:accounts:account", id=%s, payload={"name":%s, "ownerUserId":"owner", "status":"active", "domainStatus":"unverified"})`,
			langparser.QuoteString(account), langparser.QuoteString(account)))
		require.NoError(t, w.i.store.WriteGroup(seed, Group{ID: AccountGroupID(account), Name: account, Kind: KindAccount, AccountID: account, Status: StatusActive}))
	}
	require.NoError(t, w.i.store.WriteGroup(seed, Group{ID: "board", Name: "Board", Kind: KindCustom, Status: StatusActive}))
	for _, m := range []struct{ group, user string }{{"acct-x", "dev"}, {"acct-y", "dev"}, {"acct-self", "dev"}, {"acct-x", "person"}, {"board", "person"}} {
		require.NoError(t, w.i.store.WriteMembership(seed, Membership{ID: MembershipID(m.group, m.user), GroupID: m.group, UserID: m.user, Origin: OriginAdded, Status: StatusActive}, "owner", ""))
	}
	w.grant(t, "board", auth.GrantAllow)
	return w
}

func (w *guardWorld) exec(t *testing.T, q string) {
	t.Helper()
	_, err := w.eng.Execute(SystemActorContext(context.Background()), q)
	require.NoError(t, err, q)
}

// grant writes `update` on `group` for one group, through the mutation the
// grant writer uses, and returns a function that revokes it.
func (w *guardWorld) grant(t *testing.T, group, effect string) func() {
	t.Helper()
	id := auth.GrantRowID(auth.SubjectKindGroup, group, auth.VerbUpdate, auth.ResourceGroup)
	w.exec(t, fmt.Sprintf(`mutation writeGrant(grantId: %s, subjectKind: "group", subjectId: %s, verb: "update", resourceType: "group", effect: %s, grantedBy: "guard-fixture")`,
		langparser.QuoteString(id), langparser.QuoteString(group), langparser.QuoteString(effect)))
	return func() { w.exec(t, fmt.Sprintf(`mutation deactivateGrant(grantId: %s)`, langparser.QuoteString(id))) }
}

// manages is how one person's attempt to manage a client's group ends: "" when
// admitted, else the refusal code. It asks through two of the verbs that ask
// this guard, which must agree: the roster, which reaches the guard for a
// client's group in production (its other verbs go through the account access
// writer), and a rename.
func (w *guardWorld) manages(t *testing.T, user string, role auth.Role, group string) string {
	t.Helper()
	ctx := callerCtx(user, role)
	_, roster := w.i.handleGroupPeople(ctx, map[string]any{"groupId": group}, 0)
	_, rename := w.i.handleGroupUpdate(ctx, map[string]any{"groupId": group, "name": "Renamed " + group}, 0)
	for _, err := range []error{roster, rename} {
		if err != nil && RefusalCode(err) == "" {
			t.Fatalf("%s managing %s failed without a refusal: %v", user, group, err)
		}
	}
	require.Equal(t, RefusalCode(roster), RefusalCode(rename), "%s managing %s: the roster said %v, the rename %v", user, group, roster, rename)
	return RefusalCode(roster)
}

func TestManagingAClientsGroupsIsDecidedAboutThatClient(t *testing.T) {
	w := newGuardWorld(t)
	const dev, person = auth.RoleDeveloper, auth.RoleWriter

	// With no deny anywhere, everybody here manages x's groups: the owner and
	// the developer by role, the client's own member through board.
	require.Empty(t, w.manages(t, "owner", auth.RoleOwner, "acct-x"), "the cluster owner, with no deny anywhere")
	require.Empty(t, w.manages(t, "dev", dev, "acct-x"), "precondition: the developer manages x's groups by role")
	require.Empty(t, w.manages(t, "person", person, "acct-x"), "precondition: the client's member manages x's groups through board")

	t.Run("a deny on another client's group takes no part", func(t *testing.T) {
		revoke := w.grant(t, "acct-y", auth.GrantDeny)
		defer revoke()
		require.Empty(t, w.manages(t, "dev", dev, "acct-x"), "y's deny reached a decision about x")
		// In a decision about y, y's group binds him.
		require.Equal(t, CodeCapabilityMissing, w.manages(t, "dev", dev, "acct-y"), "y's deny did not bind the developer in y")
	})

	t.Run("nor does a deny on the primary account's group", func(t *testing.T) {
		// The engine's rule for a decision about one organization: a group
		// of another account takes no part, the primary account's included.
		revoke := w.grant(t, "acct-self", auth.GrantDeny)
		defer revoke()
		require.Empty(t, w.manages(t, "dev", dev, "acct-x"), "the primary account's deny reached a decision about x")
	})

	t.Run("a deny on the client's own group binds every member of it", func(t *testing.T) {
		revoke := w.grant(t, "acct-x", auth.GrantDeny)
		defer revoke()
		require.Equal(t, CodeCapabilityMissing, w.manages(t, "dev", dev, "acct-x"), "x's deny did not bind the primary developer in x's group")
		require.Equal(t, CodeCapabilityMissing, w.manages(t, "person", person, "acct-x"), "x's deny did not bind the client's own member")
		// The cluster owner is in no group of x's, so the deny is not his.
		require.Empty(t, w.manages(t, "owner", auth.RoleOwner, "acct-x"))
	})
}
