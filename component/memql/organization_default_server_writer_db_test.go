package memql

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
	langparser "github.com/znasllc-io/memql/component/language/parser"
)

// A WRITER ACTOR THE SERVER BUILT FOR A PRIMARY PERSON IS OFFERED NO DEFAULT
// ORGANIZATION, HOWEVER MANY ACCOUNTS THEY ARE IN (final fix wave FW-B item 6;
// review R3 F5 and R2 minor 4, the controller's ruling).
//
// validateOrganizationOwnership said such a writer was refused a default "as
// on main". That holds for borrowed authority, which main scoped to every
// account and so offered nothing to choose. It does not hold for a writer the
// server builds with no Unranked flag: main scoped it to the person's
// memberships and filed a row with no account under the one account they were
// in. The ruling keeps the refusal, because no caller builds such a writer and
// creates an organization row without naming its account, and corrects the
// comment; this test pins what the comment now says.

func TestAServerBuiltWriterOfAPrimaryPersonInOneAccountIsOfferedNoDefault(t *testing.T) {
	e := boundaryCast(t)
	placeStaff(t, e, "client", "dev", auth.AccountDeveloper)
	create := func(id, account string) string {
		accountArg := ""
		if account != "" {
			accountArg = ", accountId: " + langparser.QuoteString(account)
		}
		return fmt.Sprintf(`mutation createAudience(audienceId: %s, name: "No account named"%s)`, langparser.QuoteString(id), accountArg)
	}
	const required = "organization_required: select one of your authorized organizations"
	serverBuilt := func() context.Context {
		return auth.ContextWithToken(auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: "dev", Role: auth.RoleWriter}),
			&auth.TokenInfo{Subject: "dev"})
	}

	// main filed this under client, dev's one account.
	require.ErrorContains(t, writeOn(e, serverBuilt(), create("audience-one-place", "")), required)
	require.Nil(t, storedVersionOf(t, e, conceptAudience, "audience-one-place"))
	// Borrowed authority met the same refusal on main.
	require.ErrorContains(t, writeOn(e, borrowedRequest(e, "dev"), create("audience-one-place-borrowed", "")), required)
	// Work that names its account is filed there.
	require.NoError(t, writeOn(e, serverBuilt(), create("audience-named", "client")))
	require.Equal(t, "client", bareAccount(storedVersionOf(t, e, conceptAudience, "audience-named")["accountId"]))
	// The person's own session keeps defaulting to the primary account, as on
	// main.
	require.NoError(t, writeOn(e, ownSession(t, e, "dev", auth.RoleDeveloper), create("audience-own", "")))
	require.Equal(t, "self", bareAccount(storedVersionOf(t, e, conceptAudience, "audience-own")["accountId"]))
}
