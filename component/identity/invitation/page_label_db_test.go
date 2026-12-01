package invitation_test

// page_label_db_test.go -- the invitation page names the account an invitation
// is for (review R4, finding 4): the engine reads the account's name from its
// own rows (component/memql, AccountInvitationAccountName), because the page's
// anonymous visitor cannot read the account's row. Real engine and an
// invitation issued through adminops, as the portal issues it.

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/identity/invitation"
)

func TestTheInvitationPageReadsTheNameOfTheAccountItNames(t *testing.T) {
	c := issueOwnerInvitation(t, "label")
	row, err := c.store.LookupInvitationByTokenHash(c.system, invitation.Hash(c.token))
	require.NoError(t, err)
	require.Equal(t, "owner", row.AccountRole)

	name, err := c.eng.AccountInvitationAccountName(c.system, row.ID)
	require.NoError(t, err)
	require.Equal(t, "Acme", name, "the page would say \"an account\" for an invitation whose account it can read")

	_, err = c.eng.AccountInvitationAccountName(c.system, "v1:identity:invitation:no-such-"+c.account)
	require.Error(t, err, "an invitation the engine does not hold was given a name")
}
