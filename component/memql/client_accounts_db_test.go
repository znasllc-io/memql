package memql

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

// Being in a client account (client approval design, "Being in a client
// account"): a primary person is in a client account only when that account
// admitted them. These tests hold the two forms of the answer --
// accountAccessState.inAccount over the loaded state and
// MemQLEngine.clientAccountRoles from rows per request -- to the rule and to
// each other.

// inAccountOf loads the account state inside a transaction the way the
// builtin does and answers inAccount.
func inAccountOf(t *testing.T, e *MemQLEngine, account, user string) auth.AccountRole {
	t.Helper()
	var answer auth.AccountRole
	err := e.database().RunInTx(context.Background(), nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, accountAuthorityLock); err != nil {
			return err
		}
		s, err := loadAccountAccess(ctx, tx, account)
		if err != nil {
			return err
		}
		answer = s.inAccount(user)
		return nil
	})
	require.NoError(t, err)
	return answer
}

// membershipRow is the stored newest membership row's payload, or nil.
func membershipRow(t *testing.T, e *MemQLEngine, group, user string) map[string]any {
	t.Helper()
	row, found, err := authorityRow(context.Background(), e.database(), conceptIdentityGroupMembership, group+"-"+user)
	require.NoError(t, err)
	if !found {
		return nil
	}
	return accountRowPayload(row)
}

// accessChange runs one accountAccessUpdate against the account's current
// revision, so a test reads as the sequence of decisions it makes.
func accessChange(t *testing.T, e *MemQLEngine, user string, role auth.Role, account string, args map[string]any) (map[string]any, error) {
	t.Helper()
	row, found, err := authorityRow(context.Background(), e.database(), conceptAccount, account)
	require.NoError(t, err)
	require.True(t, found)
	args["revision"] = stringFromAny(accountRowPayload(row)["accessRevision"])
	return hierarchyCall(t, e, user, role, account, args)
}

const clientOwnerRole = auth.Role("viewer")

// approvalFixture is the hierarchy fixture plus three primary people nobody
// has added anywhere: two developers and an admin.
func approvalFixture(t *testing.T) *MemQLEngine {
	t.Helper()
	e, _, _ := hierarchyFixture(t)
	seedApprovalPeople(t, e)
	return e
}

func seedApprovalPeople(t *testing.T, e *MemQLEngine) {
	t.Helper()
	seedPrincipal(t, e, "dev", auth.RoleDeveloper)
	seedPrincipal(t, e, "dev2", auth.RoleDeveloper)
	seedPrincipal(t, e, "adm", auth.RoleAdmin)
}

func TestTheOwnerIsInTheirAccount(t *testing.T) {
	e := approvalFixture(t)
	require.Equal(t, auth.AccountOwner, inAccountOf(t, e, "client", "client-owner"))
}

func TestAPrimaryPersonNobodyAddedIsNotInTheAccount(t *testing.T) {
	e := approvalFixture(t)
	require.Equal(t, auth.AccountRole(""), inAccountOf(t, e, "client", "dev"))
}

func TestAnAccountsOwnerPlacesAPrimaryPerson(t *testing.T) {
	e := approvalFixture(t)
	_, err := accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"dev"}, "role": "developer"})
	require.NoError(t, err)
	require.Equal(t, auth.AccountDeveloper, inAccountOf(t, e, "client", "dev"))
	row := membershipRow(t, e, "acct-client", "dev")
	require.Equal(t, "client-owner", row["clientApprovedBy"])
	require.Equal(t, "added", row["origin"])
}

func TestAnAccountsOwnerPlacesThePrimaryOwner(t *testing.T) {
	e := approvalFixture(t)
	_, err := accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"primary-owner"}, "remove": true})
	require.NoError(t, err)
	require.Equal(t, auth.AccountRole(""), inAccountOf(t, e, "client", "primary-owner"))
	_, err = accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"primary-owner"}, "role": "developer"})
	require.NoError(t, err)
	require.Equal(t, auth.AccountDeveloper, inAccountOf(t, e, "client", "primary-owner"))
	require.Equal(t, "client-owner", membershipRow(t, e, "acct-client", "primary-owner")["clientApprovedBy"])
}

func TestAnAccountsDeveloperPlacesAPrimaryPersonOnlyBelowThemselves(t *testing.T) {
	e := approvalFixture(t)
	_, err := accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"developer-a"}, "role": "developer"})
	require.NoError(t, err)
	_, err = accessChange(t, e, "developer-a", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"dev"}, "role": "admin"})
	require.NoError(t, err)
	require.Equal(t, auth.AccountAdmin, inAccountOf(t, e, "client", "dev"))
	require.Equal(t, "developer-a", membershipRow(t, e, "acct-client", "dev")["clientApprovedBy"])
	_, err = accessChange(t, e, "developer-a", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"dev2"}, "role": "developer"})
	require.ErrorContains(t, err, "account_member_refused")
}

func TestAnAccountsManagerStillCannotPlaceAStranger(t *testing.T) {
	e := approvalFixture(t)
	_, err := accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"stranger"}, "role": "viewer"})
	require.ErrorContains(t, err, "add people through an account invitation first")
}

func TestTheRosterOffersPrimaryStaffToTheAccountsOwner(t *testing.T) {
	e := approvalFixture(t)
	state, err := hierarchyCall(t, e, "client-owner", clientOwnerRole, "client", nil)
	require.NoError(t, err)
	candidates := map[string]bool{}
	for _, raw := range state["candidates"].([]any) {
		candidates[stringFromAny(raw.(map[string]any)["id"])] = true
	}
	require.True(t, candidates["dev"])
	require.True(t, candidates["adm"])
	require.False(t, candidates["stranger"])
}

// The cluster owner, once the account's owner removed him, adds nobody: a
// members change from outside the account is refused before it is written
// (Task B4), where Push A wrote it and let it count for nothing.
func TestAMembershipGivenFromOutsideTheAccountDoesNotCount(t *testing.T) {
	e := approvalFixture(t)
	_, err := accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"primary-owner"}, "remove": true})
	require.NoError(t, err)
	_, err = accessChange(t, e, "primary-owner", auth.RoleOwner, "client", map[string]any{"operation": "members", "userIds": []string{"dev"}, "role": "viewer"})
	require.ErrorContains(t, err, "account_access_refused")
	require.Nil(t, membershipRow(t, e, "acct-client", "dev"), "a refused change wrote a membership")
	require.Equal(t, auth.AccountRole(""), inAccountOf(t, e, "client", "dev"))
}

// Inside the account the cluster owner holds the role it gave him, here the
// previous owner's Developer place, and gives only roles below it (D8): a
// Developer place is refused and nothing is written, an Admin place is his
// approval.
func TestAStandingRoleDoesNotApproveAboveTheRoleTheAccountGave(t *testing.T) {
	e := approvalFixture(t)
	require.Equal(t, auth.AccountDeveloper, inAccountOf(t, e, "client", "primary-owner"))
	_, err := accessChange(t, e, "primary-owner", auth.RoleOwner, "client", map[string]any{"operation": "members", "userIds": []string{"dev"}, "role": "developer"})
	require.ErrorContains(t, err, "account_member_refused")
	require.Nil(t, membershipRow(t, e, "acct-client", "dev"), "a refused change wrote a membership")
	require.Equal(t, auth.AccountRole(""), inAccountOf(t, e, "client", "dev"))
	_, err = accessChange(t, e, "primary-owner", auth.RoleOwner, "client", map[string]any{"operation": "members", "userIds": []string{"dev2"}, "role": "admin"})
	require.NoError(t, err)
	require.Equal(t, "primary-owner", membershipRow(t, e, "acct-client", "dev2")["clientApprovedBy"])
	require.Equal(t, auth.AccountAdmin, inAccountOf(t, e, "client", "dev2"))
}

func TestThePreviousOwnerStaysInAfterATransfer(t *testing.T) {
	e := approvalFixture(t)
	require.Equal(t, membershipOriginTransfer, membershipRow(t, e, "acct-client", "primary-owner")["origin"])
	require.Equal(t, auth.AccountDeveloper, inAccountOf(t, e, "client", "primary-owner"))
}

func TestRemovingAMemberEndsTheirApproval(t *testing.T) {
	e := approvalFixture(t)
	_, err := accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"dev"}, "role": "developer"})
	require.NoError(t, err)
	_, err = accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"dev"}, "remove": true})
	require.NoError(t, err)
	row := membershipRow(t, e, "acct-client", "dev")
	require.Equal(t, "removed", row["status"])
	require.NotContains(t, row, "clientApprovedBy")
	require.Equal(t, auth.AccountRole(""), inAccountOf(t, e, "client", "dev"))
}

// lifecycleMembership is the row a lifecycle writer (invitation, domain join,
// role test, the group integration) would append: internal origin, and no
// accountAuthorityMutationKey.
func lifecycleMembership(t *testing.T, e *MemQLEngine, user string, payload map[string]any) error {
	t.Helper()
	encoded, err := json.Marshal(payload)
	require.NoError(t, err)
	node := memorynodes.MemoryNode{ID: conceptIdentityGroupMembership + ":acct-client-" + user, Concept: conceptIdentityGroupMembership, Type: memorynodes.NodeTypeObject, CreatedAt: time.Now().UTC().Add(time.Second), CreatedBy: "lifecycle-test", Schema: json.RawMessage(`{}`), Payload: encoded}
	err = newBunStore(e.database()).InsertMemoryNode(auth.ContextWithInternalOrigin(context.Background()), &node)
	e.InvalidateCacheForConcept(conceptIdentityGroupMembership)
	return err
}

func activeClientMembership(user string) map[string]any {
	return map[string]any{
		"groupId": conceptIdentityGroup + ":acct-client", "userId": conceptIdentityUser + ":" + user, "accountId": conceptAccount + ":client",
		"ownerUserId": "", "status": "active", "addedBy": "",
	}
}

func TestALifecycleWriterCannotApprove(t *testing.T) {
	e := approvalFixture(t)
	approved := activeClientMembership("dev")
	approved["origin"], approved["clientApprovedBy"] = "invitation", "client-owner"
	require.ErrorContains(t, lifecycleMembership(t, e, "dev", approved), "account_access_managed")
	counted := activeClientMembership("dev")
	counted["origin"] = membershipOriginBoundary
	require.ErrorContains(t, lifecycleMembership(t, e, "dev", counted), "account_access_managed")
	plain := activeClientMembership("dev")
	plain["origin"] = "invitation"
	require.NoError(t, lifecycleMembership(t, e, "dev", plain))
	require.Equal(t, auth.AccountRole(""), inAccountOf(t, e, "client", "dev"))
}

func TestALifecycleRemovalDropsTheApproval(t *testing.T) {
	e := approvalFixture(t)
	_, err := accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"dev"}, "role": "developer"})
	require.NoError(t, err)
	row := membershipRow(t, e, "acct-client", "dev")
	require.Equal(t, "client-owner", row["clientApprovedBy"])
	row["status"] = "removed"
	require.NoError(t, lifecycleMembership(t, e, "dev", row))
	stored := membershipRow(t, e, "acct-client", "dev")
	require.Equal(t, "removed", stored["status"])
	require.NotContains(t, stored, "clientApprovedBy")
}

func TestAnOrdinaryMembersRoleIsUnchanged(t *testing.T) {
	e := approvalFixture(t)
	for _, account := range []string{"client", "other"} {
		err := e.database().RunInTx(context.Background(), nil, func(ctx context.Context, tx bun.Tx) error {
			s, err := loadAccountAccess(ctx, tx, account)
			if err != nil {
				return err
			}
			for _, uid := range []string{"client-owner", "developer-a", "developer-b", "member", "stranger"} {
				require.Equal(t, s.role(uid), s.inAccount(uid), "%s in %s", uid, account)
			}
			return nil
		})
		require.NoError(t, err)
	}
}

func TestTheResolverAgreesWithTheAccountState(t *testing.T) {
	e := approvalFixture(t)
	_, err := accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"dev"}, "role": "developer"})
	require.NoError(t, err)
	// An active row nobody in the account gave, which account access
	// management no longer writes (Task B4): planted, as a row from before
	// that rule would stand.
	seedMembership(t, e, "acct-client", "dev2", "active")
	people := []string{"primary-owner", "client-owner", "developer-a", "developer-b", "member", "stranger", "dev", "dev2", "adm"}
	for _, memo := range []bool{false, true} {
		for _, p := range people {
			ctx := context.Background()
			if memo {
				ctx = contextWithAccountScopeMemo(ctx, e)
			}
			roles := e.clientAccountRoles(ctx, p)
			require.NotContains(t, roles, "self")
			for _, account := range []string{"client", "other"} {
				require.Equal(t, inAccountOf(t, e, account, p), roles[account], "%s in %s (memo %v)", p, account, memo)
			}
		}
	}
	// Spot checks, so agreement cannot hide a shared mistake.
	require.Equal(t, auth.AccountDeveloper, e.clientAccountRoles(context.Background(), "dev")["client"])
	require.NotContains(t, e.clientAccountRoles(context.Background(), "dev2"), "client")
	require.Equal(t, auth.AccountOwner, e.clientAccountRoles(context.Background(), "primary-owner")["other"])
	require.Equal(t, auth.AccountDeveloper, e.clientAccountRoles(context.Background(), "primary-owner")["client"])
}

func TestAPlaceGivenOnOneReplicaIsSeenByTheOther(t *testing.T) {
	a, b, _, _, _ := livenessEngines(t)
	t.Cleanup(a.cache.close)
	t.Cleanup(b.cache.close)
	seedHierarchy(t, a)
	seedApprovalPeople(t, a)
	require.NotContains(t, b.clientAccountRoles(contextWithAccountScopeMemo(context.Background(), b), "dev"), "client")
	_, err := accessChange(t, a, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"dev"}, "role": "developer"})
	require.NoError(t, err)
	require.Equal(t, auth.AccountDeveloper, b.clientAccountRoles(contextWithAccountScopeMemo(context.Background(), b), "dev")["client"])
	_, err = accessChange(t, a, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"dev"}, "remove": true})
	require.NoError(t, err)
	require.NotContains(t, b.clientAccountRoles(contextWithAccountScopeMemo(context.Background(), b), "dev"), "client")
}

// An approval is the account's decision and lasts until somebody removes the
// person. Push A let an edit by someone outside the account (the cluster owner
// or a standing staff role) through and made it neither end nor widen the
// approval (fix round 1 of Task A1). Task B4 refuses the edit itself: nobody
// outside a client account changes its people, so the stored row is exactly
// what the account approved.

func TestAnOutsideEditKeepsWhatTheAccountApproved(t *testing.T) {
	e := approvalFixture(t)
	_, err := accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"dev"}, "role": "developer"})
	require.NoError(t, err)
	_, err = accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"primary-owner"}, "remove": true})
	require.NoError(t, err)
	approved := membershipRow(t, e, "acct-client", "dev")
	for _, change := range []map[string]any{
		{"operation": "members", "userIds": []string{"dev"}, "apps": []string{"app:deployables"}},
		{"operation": "members", "userIds": []string{"dev"}, "role": "viewer"},
	} {
		_, err = accessChange(t, e, "primary-owner", auth.RoleOwner, "client", change)
		require.ErrorContains(t, err, "account_access_refused")
		require.Equal(t, approved, membershipRow(t, e, "acct-client", "dev"), "a refused outside edit changed the approved row")
	}
	require.Equal(t, auth.AccountDeveloper, inAccountOf(t, e, "client", "dev"))
	require.Equal(t, "client-owner", membershipRow(t, e, "acct-client", "dev")["clientApprovedBy"])
}

func TestAnOutsideEditCannotWidenAnApproval(t *testing.T) {
	e := approvalFixture(t)
	_, err := accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"dev"}, "role": "viewer"})
	require.NoError(t, err)
	_, err = accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"primary-owner"}, "remove": true})
	require.NoError(t, err)
	approved := membershipRow(t, e, "acct-client", "dev")
	_, err = accessChange(t, e, "primary-owner", auth.RoleOwner, "client", map[string]any{"operation": "members", "userIds": []string{"dev"}, "role": "developer"})
	require.ErrorContains(t, err, "account_access_refused")
	require.Equal(t, approved, membershipRow(t, e, "acct-client", "dev"), "a refused outside edit changed the approved row")
	require.Equal(t, auth.AccountViewer, inAccountOf(t, e, "client", "dev"))
}

func TestAnOutsideEditKeepsThePreviousOwnersPlace(t *testing.T) {
	e := approvalFixture(t)
	// Through the action: a primary developer who is not in the account
	// cannot touch the previous owner's transfer row at all.
	transferred := membershipRow(t, e, "acct-client", "primary-owner")
	_, err := accessChange(t, e, "dev", auth.RoleDeveloper, "client", map[string]any{"operation": "members", "userIds": []string{"primary-owner"}, "role": "developer"})
	require.ErrorContains(t, err, "account_access_refused")
	require.Equal(t, transferred, membershipRow(t, e, "acct-client", "primary-owner"), "a refused outside edit changed the previous owner's place")
	// The writer itself keeps its rule for a write that reaches it without
	// approving (the primary owner's replacement of the owner from outside is
	// the one the action still makes): a write that does not raise the role
	// carries the counted origin forward. Driven directly and rolled back,
	// because no members change from outside reaches the writer any more.
	rollback := errors.New("rollback")
	err = e.database().RunInTx(context.Background(), nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, accountAuthorityLock); err != nil {
			return err
		}
		s, err := loadAccountAccess(ctx, tx, "client")
		if err != nil {
			return err
		}
		require.Equal(t, auth.AccountRole(""), s.inAccount("dev"))
		wctx, w := e.newAccountAccessWriter(ctx, tx, s, "dev", accountAuthorityMutation{}, "accountAccessUpdate")
		require.NoError(t, w.writeMember(wctx, "acct-client", "primary-owner", auth.AccountDeveloper, false, nil, "added"))
		p := accountRowPayload(s.members["acct-client-primary-owner"])
		require.Equal(t, membershipOriginTransfer, p["origin"])
		require.NotContains(t, p, "clientApprovedBy")
		require.Equal(t, auth.AccountDeveloper, s.inAccount("primary-owner"))
		return rollback
	})
	require.ErrorIs(t, err, rollback)
	// The account's owner lowering him is an approving write: it becomes the
	// account's own decision.
	_, err = accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"primary-owner"}, "role": "viewer"})
	require.NoError(t, err)
	row := membershipRow(t, e, "acct-client", "primary-owner")
	require.Equal(t, "added", row["origin"])
	require.Equal(t, "client-owner", row["clientApprovedBy"])
	require.Equal(t, auth.AccountViewer, inAccountOf(t, e, "client", "primary-owner"))
}

func TestALifecycleWriterCannotReviveAnApproval(t *testing.T) {
	e := approvalFixture(t)
	_, err := accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"dev"}, "role": "developer"})
	require.NoError(t, err)
	_, err = accessChange(t, e, "client-owner", clientOwnerRole, "client", map[string]any{"operation": "members", "userIds": []string{"dev"}, "remove": true})
	require.NoError(t, err)
	revived := membershipRow(t, e, "acct-client", "dev")
	revived["status"], revived["clientApprovedBy"] = "active", "client-owner"
	delete(revived, "removedAt")
	delete(revived, "removedBy")
	require.ErrorContains(t, lifecycleMembership(t, e, "dev", revived), "account_access_managed")
	delete(revived, "clientApprovedBy")
	require.NoError(t, lifecycleMembership(t, e, "dev", revived))
	require.Equal(t, auth.AccountRole(""), inAccountOf(t, e, "client", "dev"))
}

func TestALifecycleWriterCarriesAnActiveCountedRowForward(t *testing.T) {
	e := approvalFixture(t)
	row := membershipRow(t, e, "acct-client", "primary-owner")
	require.Equal(t, membershipOriginTransfer, row["origin"])
	require.Equal(t, "active", row["status"])
	require.NoError(t, lifecycleMembership(t, e, "primary-owner", row))
	require.Equal(t, auth.AccountDeveloper, inAccountOf(t, e, "client", "primary-owner"))
}
