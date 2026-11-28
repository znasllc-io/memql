package memql

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

func TestAppointedClientOwnership(t *testing.T) {
	e := hierarchyTestEngine(t)
	seedPrincipal(t, e, "primary", auth.RoleOwner)
	seedPrincipal(t, e, "customer", auth.Role("viewer"))
	seedPrincipal(t, e, "operator", auth.RoleDeveloper)
	seedPrincipal(t, e, "role-test-example", auth.Role("viewer"))
	seedAccountOwnedBy(t, e, "primary", auth.RoleOwner, "self", "Primary")
	owner := rankActorCtx("primary", auth.RoleOwner)
	create := func(ctx context.Context, account, target string) error {
		_, err := e.Execute(ctx, fmt.Sprintf("mutation createClientAccount(accountId:%q, name:%q, initialOwnerUserId:%q)", account, "Client", target))
		return err
	}
	row := func(concept, id string, present bool) map[string]any {
		n, found, err := authorityRow(owner, e.database(), concept, id)
		require.NoError(t, err)
		require.Equal(t, present, found, "%s %s", concept, id)
		return accountRowPayload(n)
	}
	require.NoError(t, create(owner, conceptAccount+":acme", conceptIdentityUser+":customer"))
	p := row(conceptAccount, "acme", true)
	require.Equal(t, conceptIdentityUser+":customer", p["ownerUserId"])
	require.Equal(t, p["ownerUserId"], p["initialOwnerUserId"])
	require.Equal(t, conceptAccount+":acme", row(conceptIdentityGroup, "acct-acme", true)["accountId"])
	require.Equal(t, "active", row(conceptIdentityGroupMembership, "acct-acme-customer", true)["status"])
	row(conceptIdentityGroupMembership, "acct-acme-primary", false)
	state, err := hierarchyCall(t, e, "customer", auth.Role("viewer"), "acme", nil)
	require.NoError(t, err)
	require.Equal(t, "owner", fmt.Sprint(state["actorRole"]))
	state, err = hierarchyCall(t, e, "primary", auth.RoleOwner, "acme", nil)
	require.NoError(t, err)
	require.Equal(t, false, state["canManageMembers"])
	require.Equal(t, "", fmt.Sprint(state["actorRole"]))
	require.NoError(t, create(owner, "designated", "operator"))
	state, err = hierarchyCall(t, e, "operator", auth.RoleDeveloper, "designated", nil)
	require.NoError(t, err)
	require.Equal(t, "owner", fmt.Sprint(state["actorRole"]))

	for _, rejected := range []struct{ account, target string }{
		{"self", "customer"}, {"no-appointment", ""}, {"self-owned", conceptIdentityUser + ":primary"},
		{"nested", conceptIdentityUser + ":" + conceptIdentityUser + ":primary"}, {"wrong-type", conceptAccount + ":customer"},
		{"missing", "absent"}, {"persona", "role-test-example"},
	} {
		require.Error(t, create(owner, rejected.account, rejected.target))
		if rejected.account != "self" {
			row(conceptAccount, rejected.account, false)
		}
	}
	require.Error(t, create(rankActorCtx("operator", auth.RoleDeveloper), "ordinary", "customer"))
	require.Error(t, create(rankActorCtx("operator", auth.RoleOwner), "stale-actor", "customer"))
	require.Error(t, create(owner, "acme", "operator"))
	require.Equal(t, conceptIdentityUser+":customer", row(conceptAccount, "acme", true)["ownerUserId"])
	require.ErrorContains(t, organizationInsert(t, e, owner, conceptAccount, "raw-create", map[string]any{"ownerUserId": "primary", "name": "Raw", "status": "active", "domainStatus": "unverified"}), "account_creation_managed")
	require.ErrorContains(t, organizationInsert(t, e, owner, conceptAccount, "acme", map[string]any{"initialOwnerUserId": "operator"}), "account_initial_owner_immutable")

	// Fail the final member insert in this private schema. A setup broken
	// after the account and group are inserted must be fully retryable.
	_, err = e.database().ExecContext(owner, `ALTER TABLE "MemoryNodes" ADD CONSTRAINT fixture_member_write CHECK (id <> 'v1:identity:groupMembership:acct-retry-customer')`)
	require.NoError(t, err)
	require.Error(t, create(owner, "retry", "customer"))
	row(conceptAccount, "retry", false)
	row(conceptIdentityGroup, "acct-retry", false)
	_, err = e.database().ExecContext(owner, `ALTER TABLE "MemoryNodes" DROP CONSTRAINT fixture_member_write`)
	require.NoError(t, err)
	require.NoError(t, create(owner, "retry", "customer"))

	// Concurrent requests against the same id choose exactly one owner
	// and leave no membership for the losing appointment.
	done := make(chan error, 2)
	for _, user := range []string{"customer", "operator"} {
		go func() { done <- create(owner, "race", user) }()
	}
	first, second := <-done, <-done
	require.NotEqual(t, first == nil, second == nil, "competing creates: %v / %v", first, second)
	winner := BareShortId(stringFromAny(row(conceptAccount, "race", true)["ownerUserId"]))
	for _, user := range []string{"customer", "operator"} {
		row(conceptIdentityGroupMembership, "acct-race-"+user, winner == user)
	}

	// Trusted governance and ordinary first appends cannot retrofit a
	// founding appointment onto historical operator-owned accounts.
	seedAccountOwnedBy(t, e, "operator", auth.RoleDeveloper, "historic", "Historical client")
	historic, _, err := authorityRow(owner, e.database(), conceptAccount, "historic")
	require.NoError(t, err)
	historic.CreatedAt = historic.CreatedAt.Add(time.Second)
	historic.Payload = []byte(`{"status":"active","ownerUserId":"operator","initialOwnerUserId":"v1:identity:user:operator"}`)
	require.ErrorContains(t, newBunStore(e.database()).InsertMemoryNode(context.WithValue(owner, accountAuthorityMutationKey{}, accountAuthorityMutation{}), &historic), "account_initial_owner_immutable")
	require.False(t, eligibleInitialClientOwner(memorynodes.MemoryNode{ID: "inactive", Payload: []byte(`{"active":false}`)}))
}
