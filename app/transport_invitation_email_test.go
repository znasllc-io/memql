package app

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/adminops"
	"github.com/znasllc-io/memql/component/identity/emailsender"
)

// TestTheInvitationEmailCarriesTheAccountAndItsRole: the account an invitation
// names and the role it gives there reach the mail shim, which words the
// message by them (client approval, Task C3); every other fact reaches it as
// before. Dropped here, an owner invitation would be emailed as an invitation
// to be a viewer of the cluster, with nothing failing.
func TestTheInvitationEmailCarriesTheAccountAndItsRole(t *testing.T) {
	expires := time.Date(2026, 12, 1, 9, 0, 0, 0, time.UTC)
	in := adminops.InvitationEmail{
		To: "kit@example.test", InviterName: "jo@example.test", Role: "viewer",
		LinkURL: "https://identity.example.test/invitation?code=x", ExpiresAt: expires,
		RegistrationMode: "invite_only", AccountName: "Acme", AccountRole: "owner",
	}
	cfg := identity.Config{BrandName: "Znas", BrandPrimaryColor: "#123456", BrandLogoDataURI: "data:image/png;base64,AA"}

	require.Equal(t, emailsender.UserInvitationInput{
		Email: "kit@example.test", InviterName: "jo@example.test", Role: "viewer",
		LinkURL: "https://identity.example.test/invitation?code=x", ExpiresAt: expires,
		BrandName: "Znas", BrandPrimaryColor: "#123456", BrandLogoDataURI: "data:image/png;base64,AA",
		AccountName: "Acme", AccountRole: "owner",
	}, invitationEmailInput(in, cfg))
}
