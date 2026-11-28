package calls

import (
	"bytes"
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	callrules "github.com/znasllc-io/memql/component/calls"
	passkeys "github.com/znasllc-io/memql/component/identity/webauthn"
)

// Two independent software authenticators sign for two independent RP IDs,
// with separate service instances on either side of the shared Postgres store.
func TestCallkeyPlatformLinkAccessAndUnlink(t *testing.T) {
	cw := newCallWorld(t, "platform-link", 20)
	if cw == nil {
		return
	}
	t.Setenv("MEMQL_DOMAIN", "memql.localhost")
	ctx := context.Background()
	key := accountRegister(t, cw, newSoftwareAuthenticator(t))
	originalToken := key.result.Session.Token
	keyID := key.result.Account.KeyID
	platformKey := newSoftwareAuthenticator(t)
	actor := "platform-user-" + keyID
	identityRP, err := passkeys.New(passkeys.Config{BaseURL: "https://identity.memql.localhost", UIOrigins: []string{"https://os.memql.localhost"}, ChallengeBackend: passkeys.NewPostgresChallengeBackend(cw.svc.gateDB), Now: cw.svc.now})
	require.NoError(t, err)
	resolver := func(id string) (*passkeys.Row, error) {
		if id != platformKey.CredentialIdB64() {
			return nil, nil
		}
		return &passkeys.Row{ID: "platform-credential", UserId: actor, Active: true, CredentialId: id, PublicKey: platformKey.PublicKeyB64(), BackupEligible: true, BackupState: true}, nil
	}
	approve := func(start callrules.AccountResult) string {
		t.Helper()
		ch, h, err := identityRP.BeginCallkeyApproval(start.RequestID, actor)
		require.NoError(t, err)
		require.Equal(t, key.origin, h.Origin)
		require.NotEqual(t, key.rp, ch.Options.Response.RelyingPartyID)
		platformKey.signCount++
		body := platformKey.Assert(ch.Options.Response.Challenge.String(), ch.Options.Response.RelyingPartyID, "https://os.memql.localhost", actor)
		_, h, err = identityRP.FinishCallkeyApproval(ch.ChallengeId, actor, bytes.NewReader(body), resolver)
		require.NoError(t, err)
		grant, err := identityRP.IssueCallkeyGrant(h)
		require.NoError(t, err)
		return grant
	}
	_, err = cw.svc.Account(ctx, cw.ref, originalToken, &callrules.AccountRequest{Action: "platform_link_begin", AccountID: "another-key"})
	require.Error(t, err)
	start, err := accountAssert(t, cw, key, originalToken, "platform_link", "")
	require.NoError(t, err)
	require.Equal(t, "https://os.memql.localhost/", start.OSURL)
	require.Len(t, start.ExchangeVerifier, 52)
	burnedGrant := approve(start)
	_, err = cw.svc.Account(ctx, cw.ref, originalToken, &callrules.AccountRequest{Action: "platform_redeem", Grant: burnedGrant, ExchangeVerifier: strings.Repeat("b", 52)})
	require.Error(t, err)
	start, err = accountAssert(t, cw, key, originalToken, "platform_link", "")
	require.NoError(t, err)
	grant := approve(start)
	_, err = cw.svc.Account(ctx, cw.ref, originalToken, &callrules.AccountRequest{Action: "platform_redeem", Grant: grant, ExchangeVerifier: start.ExchangeVerifier})
	require.NoError(t, err)
	owner, linkID, err := cw.svc.nativeCalendarLink(ctx, cw.ref, keyID)
	require.NoError(t, err)
	require.Equal(t, actor, owner)
	require.NotEmpty(t, linkID)
	keys, err := cw.svc.nativeCalendarKeys(ctx, actor)
	require.NoError(t, err)
	require.Len(t, keys, 1)
	require.Equal(t, keyID, keys[0].KeyID)
	start, err = cw.svc.Account(ctx, cw.ref, "", &callrules.AccountRequest{Action: "platform_access_begin"})
	require.NoError(t, err)
	grant = approve(start)
	selectKey, err := cw.svc.Account(ctx, cw.ref, "", &callrules.AccountRequest{Action: "platform_redeem", Grant: grant, ExchangeVerifier: start.ExchangeVerifier})
	require.NoError(t, err)
	require.Len(t, selectKey.LinkedAccounts, 1)
	signed, err := cw.svc.Account(ctx, cw.ref, "", &callrules.AccountRequest{Action: "platform_select", SelectionID: selectKey.SelectionID, ExchangeVerifier: start.ExchangeVerifier, AccountID: keyID})
	require.NoError(t, err)
	require.True(t, signed.Authenticated)
	require.Equal(t, keyID, signed.Session.KeyID)
	require.Equal(t, key.result.Credentials[0].ID, signed.Credentials[0].ID)
	require.True(t, signed.Account.PlatformLinked)
	require.Equal(t, "https://os.memql.localhost/?calendar=settings", signed.Account.PlatformSettingsURL)
	_, err = cw.svc.Account(ctx, cw.ref, "", &callrules.AccountRequest{Action: "platform_redeem", Grant: grant, ExchangeVerifier: start.ExchangeVerifier})
	require.Error(t, err)
	require.NoError(t, cw.svc.store.platformLinks().Unlink(ctx, "other-user", linkID))
	still, err := cw.svc.Account(ctx, cw.ref, signed.Session.Token, nil)
	require.NoError(t, err)
	require.True(t, still.Authenticated)
	require.NoError(t, cw.svc.store.platformLinks().Unlink(ctx, actor, linkID))
	after, err := cw.svc.Account(ctx, cw.ref, signed.Session.Token, nil)
	require.NoError(t, err)
	require.False(t, after.Authenticated)
	start, err = accountAssert(t, cw, key, originalToken, "platform_link", "")
	require.NoError(t, err)
	_, err = cw.svc.Account(ctx, cw.ref, originalToken, &callrules.AccountRequest{Action: "platform_redeem", Grant: approve(start), ExchangeVerifier: start.ExchangeVerifier})
	require.NoError(t, err)
	_, newLinkID, err := cw.svc.nativeCalendarLink(ctx, cw.ref, keyID)
	require.NoError(t, err)
	require.NotEqual(t, linkID, newLinkID)
	after, err = cw.svc.Account(ctx, cw.ref, signed.Session.Token, nil)
	require.NoError(t, err)
	require.False(t, after.Authenticated)
	require.NoError(t, cw.svc.store.platformLinks().Unlink(ctx, actor, newLinkID))
	native, err := accountAssert(t, cw, key, "", "login", "")
	require.NoError(t, err)
	require.True(t, native.Authenticated)
	owner, linkID, err = cw.svc.nativeCalendarLink(ctx, cw.ref, keyID)
	require.NoError(t, err)
	require.Empty(t, owner)
	require.Empty(t, linkID)
}
