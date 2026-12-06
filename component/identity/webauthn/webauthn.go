// Package webauthn implements the WebAuthn / passkey ceremonies the
// identity service runs (memql#3406).
//
// A passkey is the tenth variant of v1:identity:identity. It is the only
// credential family in that union whose stored material is PUBLIC: the
// row carries a COSE public key, and possession is proved by a signature
// the authenticator produces over a server-issued challenge. A dump of
// the passkey rows forges nothing, which is why this package never talks
// about hashing plaintext the way pat / workertoken / badge do.
//
// What it DOES have to be careful about is the binding. Registration is
// the moment a public key becomes "this user's second factor / first
// factor", so the discipline here is:
//
//   - The RP ID comes from MEMQL_IDENTITY_BASE_URL, never from the
//     request Host header. A Host-derived RP ID lets an attacker who can
//     reach the service under another name have credentials minted for a
//     domain they control. See RelyingParty.
//   - The challenge is minted server-side, bound to ONE authenticated
//     user, single-use, and TTL'd. See ChallengeStore.
//   - residentKey=required + userVerification=required, so the credential
//     is DISCOVERABLE (the login ceremony in memql#3407 can be
//     usernameless) and the ceremony proves a user gesture, not just
//     device possession.
//
// The package is deliberately split so the login ceremony can reuse it
// without a rewrite: RP() exposes the configured relying party, the
// ChallengeStore is ceremony-tagged rather than registration-specific,
// and Store is a plain row accessor with no ceremony knowledge.
package webauthn

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

	gowebauthn "github.com/go-webauthn/webauthn/webauthn"

	"github.com/znasllc-io/memql/component/frontdoor"
	"github.com/znasllc-io/memql/component/identity"

	"github.com/go-webauthn/webauthn/protocol"
)

// CeremonyRegister tags a challenge minted for a registration ceremony.
// Take() refuses a challenge presented to the wrong ceremony, so a
// registration challenge can never be redeemed as a login assertion (the
// login ceremony, memql#3407, adds its own tag).
const CeremonyRegister = "register"

// DefaultChallengeTTL bounds how long a minted challenge stays
// redeemable. Long enough for a user to find the authenticator, pick it
// out of the browser sheet and touch it; short enough that a challenge
// captured off a screen recording is dead by the time it is replayed.
const DefaultChallengeTTL = 5 * time.Minute

// DefaultRPDisplayName is the human-facing relying-party name the
// browser shows in its credential-creation sheet when the operator has
// not set one.
const DefaultRPDisplayName = "MemQL"

var (
	// ErrNoBaseURL is returned when the identity service has no
	// configured base URL, which means there is no trustworthy RP ID to
	// derive. Refusing is the point: the fallback would be the request
	// Host header, which is attacker-influenced.
	ErrNoBaseURL = errors.New("webauthn: MEMQL_IDENTITY_BASE_URL is required to derive the WebAuthn relying party id")

	// ErrUserVerification is returned when a ceremony completes without
	// the UV flag despite userVerification=required. The library already
	// enforces this; the explicit check keeps the requirement stated at
	// the seam that persists the row rather than only in the options.
	ErrUserVerification = errors.New("webauthn: the authenticator did not perform user verification")
)

// Config is what New needs to build a relying party.
type Config struct {
	// BaseURL is the identity service's public origin, i.e. the value of
	// MEMQL_IDENTITY_BASE_URL. The RP ID and the expected ceremony origin
	// are both derived from it.
	BaseURL string
	// UIOrigins are trusted first-party origins, supplied by installation
	// wiring. They never come from request headers or registered OAuth clients.
	UIOrigins []string
	// ShellOrigin is the one UI origin that renders this issuer's own screens:
	// MemQL OS for the cluster (identity.Config.ShellOrigin), and a door's
	// `app.` host for an account issuer, which NewForDoor names itself. Empty
	// means no client does, and the issuer's own origin is then its only page.
	// See Ceremony.IssuersOwnPage for what that decides.
	ShellOrigin string
	// PlanFrameOrigin is the configured client origin of the identity-hosted approval button.
	PlanFrameOrigin  string
	PlanFrameOrigins []string

	// DisplayName is the relying-party name the browser shows. Defaults
	// to DefaultRPDisplayName.
	DisplayName string

	// ChallengeTTL overrides DefaultChallengeTTL.
	ChallengeTTL time.Duration

	// ChallengeBackend shares ceremony state. Nil selects an isolated
	// in-memory backend; HTTP servers explicitly provide shared persistence.
	ChallengeBackend ChallengeBackend

	// Now is the clock, injectable for tests. Defaults to time.Now.
	Now func() time.Time
}

// Ceremony is the relying party plus its challenge store. Constructed
// once per identity Server and safe for concurrent use.
type Ceremony struct {
	rp                *gowebauthn.WebAuthn
	rpID              string
	origin            string
	shell             string
	challenges        *ChallengeStore
	planFrameRP       *gowebauthn.WebAuthn
	defaultPlanOrigin string
}

// RelyingParty derives the WebAuthn RP ID and the expected ceremony
// origin from the identity service's base URL.
//
// The RP ID is the registrable domain the credential is scoped to; the
// origin is the exact scheme://host[:port] the browser must report in
// clientDataJSON. Deriving BOTH from configuration rather than from the
// request is the whole security property: a credential minted under an
// attacker-supplied Host would be scoped to the attacker's domain, and
// the origin check would then be verifying the request against itself.
//
// A port is stripped from the RP ID (it is a domain, not an origin) and
// kept on the origin (it is an origin, not a domain) -- which is what
// makes a localhost dev deployment on :8080 work without a special case.
func RelyingParty(baseURL string) (rpID string, origin string, err error) {
	trimmed := strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if trimmed == "" {
		return "", "", ErrNoBaseURL
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", "", fmt.Errorf("webauthn: base url %q is not parseable: %w", baseURL, err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if scheme != "https" && scheme != "http" {
		return "", "", fmt.Errorf("webauthn: base url %q must be http or https (got scheme %q)", baseURL, parsed.Scheme)
	}
	host := parsed.Hostname()
	if host == "" {
		return "", "", fmt.Errorf("webauthn: base url %q carries no host", baseURL)
	}
	return host, scheme + "://" + parsed.Host, nil
}

// New builds the relying party from config. Returns an error rather than
// a degraded instance when the base URL is missing or unusable -- a
// WebAuthn deployment with a guessed RP ID is worse than one that is
// switched off, because the credentials it mints are scoped to the wrong
// place and cannot be re-scoped afterwards.
func New(cfg Config) (*Ceremony, error) {
	rpID, origin, err := RelyingParty(cfg.BaseURL)
	if err != nil {
		return nil, err
	}
	return newCeremony(rpID, origin, cfg)
}

// newCeremony is the shared constructor: everything New does after the
// relying party has been DERIVED.
//
// Extracted so NewForDoor (epic memql#5168) reaches the same challenge TTL,
// the same authenticator selection and the same resident-key requirement
// rather than a second configuration that could drift. The derivation is the
// only thing that differs between a cluster ceremony and a door's.
func newCeremony(rpID, origin string, cfg Config) (*Ceremony, error) {
	displayName := strings.TrimSpace(cfg.DisplayName)
	if displayName == "" {
		displayName = DefaultRPDisplayName
	}
	rp, err := gowebauthn.New(&gowebauthn.Config{
		RPID:          rpID,
		RPDisplayName: displayName,
		RPOrigins:     append([]string{origin}, cfg.UIOrigins...),
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			ResidentKey:        protocol.ResidentKeyRequirementRequired,
			RequireResidentKey: protocol.ResidentKeyRequired(),
			UserVerification:   protocol.VerificationRequired,
		},
	})
	if err != nil {
		return nil, fmt.Errorf("webauthn: relying party config rejected: %w", err)
	}
	var planFrameRP *gowebauthn.WebAuthn
	frameParents := append([]string(nil), cfg.PlanFrameOrigins...)
	defaultPlanOrigin := origin
	if cfg.PlanFrameOrigin != "" {
		frameParents = append(frameParents, cfg.PlanFrameOrigin)
		defaultPlanOrigin = cfg.PlanFrameOrigin
	}
	for _, parent := range frameParents {
		if err := identity.ValidatePlanFrameOrigin(parent); err != nil {
			return nil, err
		}
	}
	if len(frameParents) > 0 {
		frameConfig := *rp.Config
		frameConfig.RPOrigins = []string{origin}
		frameConfig.RPTopOrigins = frameParents
		frameConfig.RPAllowCrossOrigin = true
		frameConfig.RPTopOriginVerificationMode = protocol.TopOriginExplicitVerificationMode
		planFrameRP, err = gowebauthn.New(&frameConfig)
		if err != nil {
			return nil, fmt.Errorf("webauthn: goal-plan frame config: %w", err)
		}
	}
	ttl := cfg.ChallengeTTL
	if ttl <= 0 {
		ttl = DefaultChallengeTTL
	}
	challenges := NewChallengeStore(ttl, cfg.Now)
	challenges.scope = rpID + "\x00" + origin
	if cfg.ChallengeBackend != nil {
		challenges.backend = cfg.ChallengeBackend
	}
	return &Ceremony{
		rp:          rp,
		planFrameRP: planFrameRP, defaultPlanOrigin: defaultPlanOrigin,
		rpID:       rpID,
		origin:     origin,
		shell:      strings.TrimSpace(cfg.ShellOrigin),
		challenges: challenges,
	}, nil
}

// RPID returns the relying-party id every credential this instance mints
// is scoped to.
func (c *Ceremony) RPID() string { return c.rpID }

// Origin returns the single origin ceremonies are accepted from.
func (c *Ceremony) Origin() string { return c.origin }

// IssuersOwnPage reports whether origin is one of the pages that ARE this
// issuer to a person signing in: the issuer's own origin, or the shell that
// renders its screens.
//
// It exists for one decision. A sign-in ceremony answers the PAGE THAT RAN IT
// with an auth code for whichever registered client that page named, where
// every other sign-in sends the browser to the client's callback. So "which
// client is this sign-in for" is the page's to say only when the page is the
// issuer: identity's sign-in screen has to be able to sign a person in to any
// client, because that is what a sign-in screen is. Any other page that the
// installation allows to prompt for a passkey gets a code for a callback on
// its own origin and no other (the sign-in handler,
// component/identity/http/webauthn_login.go).
//
// AN ALLOW LIST, ON PURPOSE. The configured origins are everything that may
// PROMPT; this is the strict subset that may also DECIDE. Deriving it the
// other way round ("every origin but the product's") would make the next kind
// of passkey client one of the issuer's pages by default.
//
// It is only as good as the claim that nobody else can hold an assertion made
// on these origins. Three things keep that true, each with its own test: a
// product's page cannot open identity's passkey window
// (web.passkeyWindowOpeners), the embedded plan button's assertions are
// marked as framed and a sign-in refuses a framed assertion, and the plan
// button hands back nothing a browser did not mark.
//
// Regression tests: signin_page_test.go.
func (c *Ceremony) IssuersOwnPage(origin string) bool {
	// "No page" is nobody's page. It is also what an issuer with no shell
	// holds in c.shell, so without this the two would equal each other.
	if origin == "" {
		return false
	}
	return origin == c.origin || origin == c.shell
}

// RP exposes the underlying relying party. The login ceremony
// (memql#3407) needs it to begin and finish a discoverable assertion
// against the same RP ID / origin this registration used; exporting it
// is what keeps that from becoming a second, independently-configured
// relying party.
func (c *Ceremony) RP() *gowebauthn.WebAuthn { return c.rp }

// Challenges exposes the single-use challenge store, for the same
// reason RP is exported.
func (c *Ceremony) Challenges() *ChallengeStore { return c.challenges }

// User is the go-webauthn user projection. Id is the canonical
// v1:identity:user id, which is what lands in the credential's user
// handle and therefore what a discoverable assertion hands back at
// login.
type User struct {
	Id          string
	Name        string
	DisplayName string
	Credentials []gowebauthn.Credential
}

// WebAuthnID implements gowebauthn.User.
func (u *User) WebAuthnID() []byte { return []byte(u.Id) }

// WebAuthnName implements gowebauthn.User.
func (u *User) WebAuthnName() string {
	if strings.TrimSpace(u.Name) != "" {
		return u.Name
	}
	return u.Id
}

// WebAuthnDisplayName implements gowebauthn.User.
func (u *User) WebAuthnDisplayName() string {
	if strings.TrimSpace(u.DisplayName) != "" {
		return u.DisplayName
	}
	return u.WebAuthnName()
}

// WebAuthnCredentials implements gowebauthn.User.
func (u *User) WebAuthnCredentials() []gowebauthn.Credential { return u.Credentials }

// RegistrationChallenge is what /auth/webauthn/register/begin returns:
// the browser-ready creation options plus the opaque handle the finish
// step must present.
type RegistrationChallenge struct {
	// ChallengeId is the handle for the stored challenge. Opaque to the
	// client and useless without the matching authenticator response.
	ChallengeId string

	// ExpiresAt is when the stored challenge stops being redeemable.
	ExpiresAt time.Time

	// Options is the PublicKeyCredentialCreationOptions payload, ready
	// to be JSON-encoded and handed to navigator.credentials.create().
	Options *protocol.CredentialCreation
}

// BeginRegistration mints a challenge bound to user and returns the
// creation options.
//
// user.Credentials is the user's ALREADY-ENROLLED set; it becomes
// excludeCredentials, so an authenticator the user already registered
// declines rather than minting a second credential the user then has to
// tell apart from the first. Passing an empty set is legal and means
// "the user has none yet", not "do not exclude".
func (c *Ceremony) BeginRegistration(user *User) (*RegistrationChallenge, error) {
	if c == nil || c.rp == nil {
		return nil, errors.New("webauthn: ceremony not configured")
	}
	if user == nil || strings.TrimSpace(user.Id) == "" {
		return nil, errors.New("webauthn: BeginRegistration requires an authenticated user")
	}
	creation, session, err := c.rp.BeginRegistration(user,
		// Stated at the call site as well as in the config: this is the
		// property memql#3407 depends on, so it should be visible where
		// the ceremony is started rather than only where the RP is built.
		gowebauthn.WithAuthenticatorSelection(protocol.AuthenticatorSelection{
			ResidentKey:        protocol.ResidentKeyRequirementRequired,
			RequireResidentKey: protocol.ResidentKeyRequired(),
			UserVerification:   protocol.VerificationRequired,
		}),
		gowebauthn.WithExclusions(gowebauthn.Credentials(user.WebAuthnCredentials()).CredentialDescriptors()),
	)
	if err != nil {
		return nil, fmt.Errorf("webauthn: begin registration: %w", err)
	}
	challengeId, expiresAt, err := c.challenges.Put(user.Id, CeremonyRegister, session, OAuthContext{})
	if err != nil {
		return nil, err
	}
	return &RegistrationChallenge{
		ChallengeId: challengeId,
		ExpiresAt:   expiresAt,
		Options:     creation,
	}, nil
}

// FinishRegistration consumes the challenge, verifies the attestation
// against the stored challenge / origin / RP ID, and returns the
// credential facts to persist.
//
// The challenge is consumed whatever the outcome (see ChallengeStore.Take),
// so a failed attempt cannot be retried against the same challenge --
// the client starts a new ceremony instead.
//
// userId is the AUTHENTICATED caller, and it is checked against the id
// the challenge was minted for. That check is what makes the challenge a
// binding rather than a bearer token: a challenge lifted from another
// user's begin response is useless here.
func (c *Ceremony) FinishRegistration(challengeId, userId string, body io.Reader) (*RegisteredCredential, error) {
	if c == nil || c.rp == nil {
		return nil, errors.New("webauthn: ceremony not configured")
	}
	entry, err := c.challenges.Take(challengeId, CeremonyRegister)
	if err != nil {
		return nil, err
	}
	if entry.UserId != strings.TrimSpace(userId) {
		return nil, ErrChallengeUserMismatch
	}
	parsed, err := protocol.ParseCredentialCreationResponseBody(body)
	if err != nil {
		return nil, fmt.Errorf("webauthn: attestation response rejected: %w", err)
	}
	user := &User{Id: entry.UserId}
	credential, err := c.rp.CreateCredential(user, *entry.Session, parsed)
	if err != nil {
		return nil, fmt.Errorf("webauthn: attestation verification failed: %w", err)
	}
	if !credential.Flags.UserVerified {
		return nil, ErrUserVerification
	}
	return newRegisteredCredential(credential), nil
}

// RelyingPartyForDoor derives the relying party for an account's reserved
// front door (epic memql#5168, design G).
//
// # THE RP ID IS THE RESERVED NAME, NOT THE `id.` HOST
//
// A WebAuthn RP id may be a registrable-domain SUFFIX of the ceremony's
// origin, and that is what makes one passkey work across a door's two
// browser-facing hosts: registered at `id.memql.acme.com` with RP id
// `memql.acme.com`, it asserts at `app.memql.acme.com` too. Scoping it to the
// `id.` host instead would mint a credential the OS could never use, and
// WebAuthn credentials cannot be re-scoped after the fact.
//
// # THE CALLER MUST HAVE RESOLVED THE NAME, NOT READ IT OFF THE REQUEST
//
// This function takes a reserved name and trusts it, exactly as RelyingParty
// takes a base URL and trusts it. What must never happen is the name coming
// from the request Host -- that is the attack RelyingParty's own comment
// describes, and the reason component/identity's DoorResolver looks a
// candidate name up against a LIVE accountFrontDoor row before anything
// reaches here.
func RelyingPartyForDoor(reservedName string) (rpID string, origin string, err error) {
	name := strings.ToLower(strings.TrimSpace(reservedName))
	if name == "" {
		return "", "", ErrNoBaseURL
	}
	if !strings.Contains(name, ".") {
		return "", "", fmt.Errorf("webauthn: reserved name %q is a single label, not a registrable domain", reservedName)
	}
	// The ceremony runs on the `id.` host; the RP id is the name beneath it.
	// Composed through component/frontdoor so the label is spelled once.
	return name, "https://" + frontdoor.AccountRoleHost(frontdoor.AccountRoleID, name), nil
}

// NewForDoor builds a relying party for one account's reserved front door.
//
// Its DisplayName is the cluster's, unchanged: a door serves a client's people
// under their own domain, but the software asking for a passkey is still this
// deployment, and naming it as the client's own company would be this service
// claiming to be somebody it is not in the one prompt a person is asked to
// trust.
func NewForDoor(reservedName string, cfg Config) (*Ceremony, error) {
	rpID, origin, err := RelyingPartyForDoor(reservedName)
	if err != nil {
		return nil, err
	}
	// A door's `app.` host is to the door what MemQL OS is to the cluster: a
	// passkey client, and the page that renders this issuer's screens. Named
	// here rather than taken from the caller, whose shell is the cluster's.
	app := "https://" + frontdoor.AccountRoleHost(frontdoor.AccountRoleApp, reservedName)
	cfg.UIOrigins = append(cfg.UIOrigins, app)
	cfg.ShellOrigin = app
	// The plan frame belongs to the cluster issuer, never an account issuer.
	cfg.PlanFrameOrigin = ""
	cfg.PlanFrameOrigins = nil
	return newCeremony(rpID, origin, cfg)
}
