package calls

import (
	"context"
	"crypto/subtle"
	"errors"
	"os"
	"reflect"
	"slices"
	"strings"
	"time"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/callkeylinks"
	passkeys "github.com/znasllc-io/memql/component/identity/webauthn"
	"github.com/znasllc-io/memql/component/memql"
)

// Sessions, seats and their descendants already carry an immutable authenticating
// credential binding. A distinct namespace lets every one of these references
// follow a platform grant's revocation without impersonating a Callkey passkey.
const platformBindingPrefix = "platform-link/"

type accountBinding struct {
	SiteID, KeyID string
	RevokedAt     time.Time
}

func (s *Store) platformLinks() callkeylinks.PlatformLinks {
	if s.platformDB == nil {
		return callkeylinks.PlatformLinks{}
	}
	return callkeylinks.PlatformLinks{DB: s.platformDB()}
}

func (s *Store) authenticationBinding(ctx context.Context, owner, siteAccount, ref string) (*accountBinding, error) {
	if linkID, ok := strings.CutPrefix(ref, platformBindingPrefix); ok {
		l, err := s.platformLinks().ByID(ctx, owner, linkID)
		if l == nil || err != nil {
			return nil, err
		}
		return &accountBinding{SiteID: l.SiteID, KeyID: l.KeyID}, nil
	}
	row, err := s.credentialByID(ctx, owner, siteAccount, ref)
	if row == nil || err != nil {
		return nil, err
	}
	return &accountBinding{SiteID: row.SiteID, KeyID: row.KeyID, RevokedAt: row.RevokedAt}, nil
}

func (r *sessionRow) humanAccountSession() bool {
	return r != nil && r.CredentialID != "" && !r.VerifiedAt.IsZero()
}

func platformDigest(v string) string {
	return callrules.HistoryDigest(nil, "platform-handoff", v)
}

func (s *Service) platformAccount(ctx context.Context, site callrules.SiteRef, token string, r callrules.AccountRequest) (callrules.AccountResult, error) {
	var out callrules.AccountResult
	want := callrules.AccountRequest{Action: r.Action}
	switch r.Action {
	case "platform_link_begin":
		if r.AccountID == "" || len(r.AccountID) > 128 {
			return out, callrules.ErrInvalid
		}
		want.AccountID = r.AccountID
	case "platform_access_begin":
	case "platform_link_finish":
		if len(r.Credential) == 0 || len(r.Credential) > 60*1024 || len(r.ChallengeID) != 43 {
			return out, callrules.ErrInvalid
		}
		want.ChallengeID, want.Credential = r.ChallengeID, r.Credential
	case "platform_redeem":
		if len(r.Grant) != 43 || len(r.ExchangeVerifier) != 52 {
			return out, callrules.ErrInvalid
		}
		want.Grant, want.ExchangeVerifier = r.Grant, r.ExchangeVerifier
	case "platform_select":
		if len(r.SelectionID) != 43 || len(r.ExchangeVerifier) != 52 || r.AccountID == "" || len(r.AccountID) > 128 {
			return out, callrules.ErrInvalid
		}
		want.SelectionID, want.ExchangeVerifier, want.AccountID = r.SelectionID, r.ExchangeVerifier, r.AccountID
	default:
		return out, callrules.ErrInvalid
	}
	if !reflect.DeepEqual(want, r) {
		return out, callrules.ErrInvalid
	}
	c, err := s.accountCeremony(ctx, site)
	if err != nil {
		return out, err
	}
	switch r.Action {
	case "platform_link_begin":
		return s.accountLoginBegin(ctx, site, token, r, c)
	case "platform_link_finish":
		return s.accountLoginFinish(ctx, site, token, r, c)
	case "platform_access_begin":
		if err := s.rejectAccountSwitchInCall(ctx, site, token); err != nil {
			return out, err
		}
		return s.platformRequest(c, site, token, nil, "", "")
	case "platform_redeem", "platform_select":
		return s.platformRedeem(ctx, c, site, token, r)
	}
	return out, callrules.ErrInvalid
}

func platformOSURL() string {
	return identity.ShellHomeURL(os.Getenv("MEMQL_DOMAIN"), os.Getenv("MEMQL_IDENTITY_BASE_URL"))
}

func (s *Service) platformRequest(c *passkeys.Ceremony, site callrules.SiteRef, token string, key *Key, sessionID, credentialID string) (callrules.AccountResult, error) {
	var out callrules.AccountResult
	out.OSURL = platformOSURL()
	if out.OSURL == "" {
		return out, accountRefusal("platform_unavailable")
	}
	verifier, err := callrules.NewToken(s.random, 32)
	if err != nil {
		return out, err
	}
	h := passkeys.CallkeyHandoff{Action: "access", SiteID: site.SiteID, SiteOwnerID: site.OwnerUserID, Origin: c.Origin(), VerifierHash: platformDigest(verifier), SessionID: platformDigest(token)}
	if key != nil {
		h.Action, h.KeyID, h.SessionID, h.CredentialID = "link", key.ID, sessionID, credentialID
		h.KeyLabel = key.KeyDisplayName
		if h.KeyLabel == "" {
			h.KeyLabel = "Key ending " + key.KeySuffix
		}
	}
	requestID, err := c.StartCallkeyRequest(h)
	if err != nil {
		return out, accountCeremonyError(err)
	}
	out.RequestID, out.ExchangeVerifier = requestID, verifier
	return out, nil
}

func (s *Service) platformRedeem(ctx context.Context, c *passkeys.Ceremony, site callrules.SiteRef, token string, r callrules.AccountRequest) (callrules.AccountResult, error) {
	var out callrules.AccountResult
	var h passkeys.CallkeyHandoff
	var err error
	if r.Action == "platform_redeem" {
		h, err = c.TakeCallkeyGrant(r.Grant)
	} else {
		h, err = c.TakeCallkeySelection(r.SelectionID)
	}
	if err != nil {
		return out, accountCeremonyError(err)
	}
	if h.UserID == "" || h.SiteID != site.SiteID || h.SiteOwnerID != site.OwnerUserID || h.Origin != c.Origin() || subtle.ConstantTimeCompare([]byte(h.VerifierHash), []byte(platformDigest(r.ExchangeVerifier))) != 1 {
		return out, accountRefusal("invalid_platform_grant")
	}
	if h.Action == "link" && r.Action == "platform_redeem" {
		if err = s.commitPlatformLink(ctx, site, token, h); err != nil {
			return out, err
		}
		if err = s.queueUpcomingCalendarSync(ctx, site, h.KeyID); err != nil {
			return out, err
		}
		return s.accountSnapshot(memql.ContextWithFreshRead(ctx), site, token)
	}
	if h.Action != "access" || h.SessionID != platformDigest(token) {
		return out, accountRefusal("invalid_platform_grant")
	}
	if r.Action == "platform_select" {
		return s.selectPlatformKey(ctx, site, token, h, r.AccountID)
	}
	links, err := s.store.platformLinks().List(ctx, h.UserID)
	if err != nil {
		return out, err
	}
	out.LinkedAccounts = []callrules.LinkedAccount{}
	for _, l := range links {
		if l.SiteID == site.SiteID && l.SiteOwnerID == site.OwnerUserID && l.Origin == h.Origin {
			key, err := s.store.keyByID(memql.ContextWithFreshRead(ctx), site.OwnerUserID, site.AccountID, l.KeyID)
			if err != nil {
				return out, err
			}
			if key != nil && key.SiteID == site.SiteID && keyActive(key.Status) {
				h.SelectionLinks = append(h.SelectionLinks, l.ID)
				out.LinkedAccounts = append(out.LinkedAccounts, callrules.LinkedAccount{AccountID: l.KeyID, KeyLabel: l.KeyLabel})
			}
		}
	}
	if len(out.LinkedAccounts) == 0 {
		return out, accountRefusal("no_linked_keys")
	}
	out.SelectionID, err = c.IssueCallkeySelection(h)
	return out, err
}

func (s *Service) commitPlatformLink(ctx context.Context, site callrules.SiteRef, token string, h passkeys.CallkeyHandoff) error {
	release, err := s.gates(ctx, accountGate(h.KeyID), keyGate(h.KeyID), callkeylinks.OwnerGate(h.UserID))
	if err != nil {
		return err
	}
	defer release()
	fresh := memql.ContextWithFreshRead(ctx)
	held, err := s.authenticatedKey(fresh, callrules.Session{Site: site, Token: token})
	if err != nil {
		return err
	}
	if held.row.KeyID != h.KeyID || held.row.ID != h.SessionID {
		return accountRefusal("account_changed")
	}
	key, err := s.store.keyByID(fresh, site.OwnerUserID, site.AccountID, h.KeyID)
	if err != nil {
		return err
	}
	if key == nil || key.SiteID != site.SiteID || !keyActive(key.Status) || key.UserHandle == "" {
		return accountRefusal("key_not_active")
	}
	cred, err := s.store.credentialByID(fresh, site.OwnerUserID, site.AccountID, h.CredentialID)
	if err != nil {
		return err
	}
	if cred == nil || !cred.RevokedAt.IsZero() || cred.KeyID != key.ID || cred.SiteID != site.SiteID {
		return accountRefusal("invalid_passkey")
	}
	_, err = s.store.platformLinks().Create(fresh, callkeylinks.PlatformLink{UserID: h.UserID, SiteID: site.SiteID, SiteOwnerID: site.OwnerUserID, Origin: h.Origin, KeyID: key.ID, KeyLabel: h.KeyLabel})
	if errors.Is(err, callkeylinks.ErrConflict) {
		return accountRefusal("key_already_linked")
	}
	return err
}

func (s *Service) selectPlatformKey(ctx context.Context, site callrules.SiteRef, token string, h passkeys.CallkeyHandoff, keyID string) (callrules.AccountResult, error) {
	var out callrules.AccountResult
	release, err := s.gates(ctx, accountGate(keyID), keyGate(keyID), callkeylinks.OwnerGate(h.UserID))
	if err != nil {
		return out, err
	}
	defer release()
	fresh := memql.ContextWithFreshRead(ctx)
	link, err := s.store.platformLinks().Lookup(fresh, site.SiteID, site.OwnerUserID, keyID)
	if err != nil {
		return out, err
	}
	if link == nil || link.UserID != h.UserID || link.Origin != h.Origin || !slices.Contains(h.SelectionLinks, link.ID) {
		return out, accountRefusal("invalid_platform_grant")
	}
	key, err := s.store.keyByID(fresh, site.OwnerUserID, site.AccountID, keyID)
	if err != nil {
		return out, err
	}
	if key == nil || key.SiteID != site.SiteID || !keyActive(key.Status) {
		return out, accountRefusal("key_not_active")
	}
	if err = s.rejectAccountSwitchInCall(fresh, site, token); err != nil {
		return out, err
	}
	session, err := s.newAccountSession(fresh, site, keyID, platformBindingPrefix+link.ID)
	if err != nil {
		return out, err
	}
	if err = s.endReplacedAccountSession(fresh, site, token); err != nil {
		return out, err
	}
	out, err = s.accountSnapshot(fresh, site, session.Token)
	out.Session = &session
	return out, err
}

type nativeCalendarKey struct {
	Site  callrules.SiteRef
	KeyID string
}

func (s *Service) nativeCalendarLink(ctx context.Context, site callrules.SiteRef, keyID string) (string, string, error) {
	link, err := s.store.platformLinks().Lookup(ctx, site.SiteID, site.OwnerUserID, keyID)
	if err != nil || link == nil {
		return "", "", err
	}
	// The link was found by this site and its owner, so the site's account is the
	// account of the key and the host it names.
	if ok, err := s.activeCalendarKey(ctx, *link, site.AccountID); !ok || err != nil {
		return "", "", err
	}
	return link.UserID, link.ID, nil
}

// activeCalendarKey reads a link's key and the site's live host as the site's owner.
// siteAccount is the account the linked site records, which the two reads are marked
// with (ownerContext): the caller passes it when it holds the site the link was found
// by, and "" when it holds only the link.
func (s *Service) activeCalendarKey(ctx context.Context, l callkeylinks.PlatformLink, siteAccount string) (bool, error) {
	key, err := s.store.keyByID(memql.ContextWithFreshRead(ctx), l.SiteOwnerID, siteAccount, l.KeyID)
	if err != nil || key == nil || key.SiteID != l.SiteID || !keyActive(key.Status) {
		return false, err
	}
	host, err := s.store.publicHost(ctx, l.SiteOwnerID, siteAccount, l.SiteID)
	return err == nil && l.Origin == "https://"+host, err
}
func (s *Service) nativeCalendarKeys(ctx context.Context, owner string) ([]nativeCalendarKey, error) {
	links, err := s.store.platformLinks().List(ctx, owner)
	if err != nil {
		return nil, err
	}
	var keys []nativeCalendarKey
	for _, link := range links {
		// NOT MARKED: a person's calendar listing holds only their links, and a link
		// names no account. Reading each linked site's account would be one more read
		// per link, so the key of a deployable whose owner is outside the deployable's
		// account reads as not active here (a limit, Task B16), as it would to anybody
		// else reading as that owner.
		ok, err := s.activeCalendarKey(ctx, link, "")
		if err != nil {
			return nil, err
		}
		if ok {
			keys = append(keys, nativeCalendarKey{Site: callrules.SiteRef{SiteID: link.SiteID, OwnerUserID: link.SiteOwnerID}, KeyID: link.KeyID})
		}
	}
	return keys, nil
}
