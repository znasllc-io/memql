package webauthn

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
)

// signin_page_test.go -- a sign-in says which page it was made on, and the
// ceremony says which pages are the issuer's own.
//
// The two facts the sign-in handler needs to decide who may be handed a code
// (component/identity/http, passkey_signin_page_test.go). They are settled
// here because here is where the assertion is verified: the page is read from
// the client data the authenticator signed over, after the library has held
// it to the configured origins.

const (
	signInTestShell   = "https://os.example.test"
	signInTestProduct = "https://canvas.example.test"
)

func signInTestCeremony(t *testing.T) *Ceremony {
	t.Helper()
	c, err := New(Config{
		BaseURL:         testBaseURL,
		UIOrigins:       []string{signInTestShell, signInTestProduct},
		ShellOrigin:     signInTestShell,
		PlanFrameOrigin: signInTestProduct,
	})
	require.NoError(t, err)
	return c
}

func TestFinishLogin_SaysWhichPageTheAssertionWasMadeOn(t *testing.T) {
	c := signInTestCeremony(t)
	for _, tc := range []struct{ signed, want string }{
		{testOrigin, testOrigin},
		{signInTestShell, signInTestShell},
		{signInTestProduct, signInTestProduct},
		// The library compares origins without regard to case. What is
		// reported is the configured spelling, so that nothing later has to
		// remember to fold case before it compares.
		{"https://OS.example.test", signInTestShell},
	} {
		a := newSoftwareAuthenticator(t)
		row := storedRow(a, testUserId, 0)
		challenge, err := c.BeginLogin(OAuthContext{ClientId: "cockpit", RedirectURI: "http://127.0.0.1:7421/callback"})
		require.NoError(t, err)

		a.signCount = 1
		body := a.Assert(challenge.Options.Response.Challenge.String(), testRPID, tc.signed, testUserId)
		asserted, err := c.FinishLogin(challenge.ChallengeId, bytes.NewReader(body), resolverFor(row))
		require.NoError(t, err, "an assertion made on %s", tc.signed)
		require.Equal(t, tc.want, asserted.Origin, "an assertion made on %s", tc.signed)
	}
}

func TestTheIssuersOwnPagesAreItsOriginAndItsShell(t *testing.T) {
	c := signInTestCeremony(t)
	for _, own := range []string{testOrigin, signInTestShell} {
		require.True(t, c.IssuersOwnPage(own), "%s renders the issuer's screens", own)
	}
	// A passkey client is not the issuer: it may prompt on its own page, and
	// that is all the configuration said about it.
	for _, other := range []string{signInTestProduct, "https://evil.test", "", "null", testOrigin + "/", "http://identity.example.test"} {
		require.False(t, c.IssuersOwnPage(other), "%q is not one of the issuer's pages", other)
	}

	// With no shell named, the issuer's own origin is the only one. A list
	// that fell back to every configured origin would make the product's page
	// one of the issuer's.
	bare, err := New(Config{BaseURL: testBaseURL, UIOrigins: []string{signInTestShell, signInTestProduct}})
	require.NoError(t, err)
	require.True(t, bare.IssuersOwnPage(testOrigin))
	require.False(t, bare.IssuersOwnPage(signInTestShell))
	require.False(t, bare.IssuersOwnPage(signInTestProduct))
	// A page that could not be named is nobody's, and least of all the shell
	// of an issuer that has none: "no page" and "no shell" are both empty.
	require.False(t, bare.IssuersOwnPage(""))
}

// An account's front door is an issuer of its own: its `id.` host is the
// origin and its `app.` host is its shell. The cluster's shell is neither.
func TestADoorsOwnPagesAreItsIdAndAppHosts(t *testing.T) {
	c, err := NewForDoor("memql.acme.com", Config{ShellOrigin: signInTestShell})
	require.NoError(t, err)
	require.True(t, c.IssuersOwnPage("https://id.memql.acme.com"))
	require.True(t, c.IssuersOwnPage("https://app.memql.acme.com"))
	require.False(t, c.IssuersOwnPage(signInTestShell), "the cluster's shell does not render a door's screens")
}
