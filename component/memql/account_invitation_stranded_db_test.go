package memql

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
)

// AN ACCEPTANCE WHOSE PLACEMENT FAILED LEAVES ITS INVITEE FOR THE OWNER TO PLACE
// (final fix wave FW-B item 5; review R2 minor 7).
//
// Accepting an invitation writes the user row and the accepted stamp first and
// places the person in the account afterwards (component/identity/invitation,
// Accept; AcceptAccountInvitation). The placement's failure can only be logged:
// the invitation is spent and nothing retries it, and since step 4 every
// invitation names an account, so every acceptance takes this path. A client's
// own managers cannot place such a person by hand (placesNewMembers lets them
// add primary staff only). The invitee is in no account, so the day-one
// machinery lists them in People to place, and the cluster's owner places them
// at the role the invitation named (account_required.go, account_placement.go).
//
// The cast is E6's (placementFixture), with the day-one list recorded before
// the invitee arrives.

func TestAnInviteeWhosePlacementFailedIsListedForTheOwnerToPlace(t *testing.T) {
	e, _ := placementFixture(t)
	installAccountRequiredCatalog(t, nil)
	require.True(t, runAccountRequiredPass(t, e))
	owner := func() context.Context { return primaryOwnerSession(t, e) }

	// What Accept leaves when its placement fails: the person, with the
	// cluster role the invitation gave, and the invitation accepted.
	seedPrincipal(t, e, "arrived", clientOwnerRole)
	seedAcceptedInvitation(t, e, "stranded", "client", auth.AccountMember, "client-owner", "arrived", nil)
	failed, cancel := context.WithCancel(context.Background())
	cancel()
	require.Error(t, e.AcceptAccountInvitation(failed, "stranded", "arrived"), "fixture: the placement failed")
	require.Nil(t, membershipRow(t, e, "acct-client", "arrived"), "fixture: nothing was placed")

	people, err := e.AccountlessPeopleToPlace(owner())
	require.NoError(t, err)
	require.Contains(t, accountlessIDs(people), "arrived", "an invitee whose placement failed is not among the people to place")
	for _, person := range people {
		if person.ID == "arrived" {
			require.False(t, person.Listed, "an invitee who arrived after the day-one list is not on it")
		}
	}

	require.NoError(t, e.PlaceAccountlessPerson(owner(), "arrived", "client", auth.AccountMember))
	require.Equal(t, auth.AccountMember, inAccountOf(t, e, "client", "arrived"))
	people, err = e.AccountlessPeopleToPlace(owner())
	require.NoError(t, err)
	require.NotContains(t, accountlessIDs(people), "arrived")

	// The stated limit: an invitation that also carried a custom group of the
	// account leaves its invitee in that group when the account's own group
	// failed, so they are in the account by membership (they act in it) and
	// not in no account, and the list does not show them. A manager of the
	// account who is the cluster's owner gives them their role from inside it.
	seedGroup(t, e, "client-team", "Team", "custom", "client")
	seedPrincipal(t, e, "arrived-in-a-team", clientOwnerRole)
	seedMembership(t, e, "client-team", "arrived-in-a-team", "active")
	people, err = e.AccountlessPeopleToPlace(owner())
	require.NoError(t, err)
	require.NotContains(t, accountlessIDs(people), "arrived-in-a-team")
	require.Equal(t, "client", e.CallAccount(rankActorCtx("arrived-in-a-team", clientOwnerRole)))
	require.Equal(t, auth.AccountRole(""), inAccountOf(t, e, "client", "arrived-in-a-team"))
	_, err = accessChange(t, e, "primary-owner", auth.RoleOwner, "client", map[string]any{"operation": "members", "userIds": []string{"arrived-in-a-team"}, "role": "member"})
	require.NoError(t, err)
	require.Equal(t, auth.AccountMember, inAccountOf(t, e, "client", "arrived-in-a-team"))
}
