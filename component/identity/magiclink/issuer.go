// Package magiclink owns the issuance and verification of magic-link
// tokens.
//
// Issuance flow (POST /auth/magic-link):
//
//  1. Issuer.Issue validates the email under the current
//     registration mode + invitation context (via the registration
//     package). On reject, returns ErrEmailNotAllowed and the HTTP
//     handler responds 403. A NEW address the mode admits with no
//     invitation is admitted only when ArrivalPlaced says something
//     places it in an account (client approval design, step 4);
//     otherwise an access request is filed and Issue returns
//     ErrAccessRequestPath, minting nothing.
//  2. On accept, mints a 32-byte random token, persists its SHA-256
//     hash on a v1:identity:magicLinkRequest row, and hands the
//     plaintext link to the Sender.
//  3. The Sender delivers via email (Microsoft Graph / SMTP) or logs
//     to slog in dev. Issuer.Issue returns nil and the HTTP handler
//     responds 200/204 — the user is told to "check your email."
//
// Verification flow (GET /auth/complete) lives in verifier.go.
package magiclink

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/invitation"
	"github.com/znasllc-io/memql/component/identity/registration"
)

// ReasonAwaitingPlacement is the audit reason on the access request of a
// person the registration mode admitted and nothing placed in an account
// (client approval design, step 4). It is what tells such a request from a
// waitlist one in the trail; the row is the same either way, so the queue and
// its review treat the two alike.
const ReasonAwaitingPlacement = "awaiting_placement"

// Sentinel errors callers can branch on. The HTTP layer translates
// these into stable, non-leaky responses (403 / 400 / 500).
// ErrAccessRequestPath means an access request was filed and no link was
// minted: waitlist mode, or a new arrival nothing places in an account
// (client approval design, step 4); callers show the request receipt.
var (
	ErrEmailNotAllowed   = errors.New("magiclink: email not allowed by registration policy")
	ErrUnknownClient     = errors.New("magiclink: unknown clientId")
	ErrRedirectMismatch  = errors.New("magiclink: redirectURI not registered for clientId")
	ErrAccessRequestPath = errors.New("magiclink: routed to access-request path (waitlist, or an arrival nothing places)")

	// ErrClusterNotBootstrapped fires when the cluster hasn't
	// completed first-run setup (clusterSettings.bootstrappedAt is
	// empty). The HTTP layer responds 423 (Locked) and the web layer
	// redirects to /setup. Prevents the race where a random visitor
	// lands on /login before the operator runs the wizard, submits
	// an email, and accidentally claims the cluster-owner role via
	// the magic-link verifier's first-user-is-owner path.
	ErrClusterNotBootstrapped = errors.New("magiclink: cluster not yet bootstrapped (run /setup first)")
)

// Sender abstracts the outbound email channel. component/identity
// supplies an EngineEmailSender that resolves the email integration
// plug-in at call time; tests pass an in-memory recorder.
type Sender interface {
	SendMagicLink(ctx context.Context, in SendInput) error
	// SendSignInDisabledNotice delivers the message a passkey-only account
	// gets INSTEAD of a link (memql#4304). Informative to the account holder,
	// useless to anyone else reading the same mailbox.
	SendSignInDisabledNotice(ctx context.Context, in NoticeInput) error
}

// NoticeInput is the rendered "sign-in links are off for this account"
// message.
//
// IT CARRIES NO LINK AND NO TOKEN, which is the entire point: on a shared
// mailbox this message lands in front of everyone who can read the address,
// and it has to be worth nothing to all of them. What it tells the account
// holder is that somebody asked, and what to do instead.
type NoticeInput struct {
	Email             string
	BrandName         string
	BrandPrimaryColor string
	BrandLogoDataURI  string
}

// SendInput is the rendered email request the Sender consumes.
type SendInput struct {
	Email             string
	LinkURL           string
	BrandName         string
	BrandPrimaryColor string
	BrandLogoDataURI  string
	ExpiresIn         time.Duration

	// Bootstrap=true tells the email integration to render the
	// claim-ownership variant of the email (subject + body) instead
	// of the regular sign-in copy. Set by the issuer when the
	// IssueInput was a /setup-wizard owner-mint request; the
	// flag is server-stamped, not request-derived.
	Bootstrap bool
}

// Issuer mints magic-link tokens. Constructed once at app boot and
// shared across requests; safe for concurrent use.
type Issuer struct {
	Cfg    identity.Config
	Store  *identity.Store
	Audit  identity.AuditLogger
	Sender Sender
	Logger *slog.Logger

	// IsBootstrapped, when set, gates the entire pipeline behind a
	// "cluster has at least one user" check. The wiring layer hooks
	// this to Store.CountActiveUsers. When unset (e.g. tests), the
	// gate is open. Returning false short-circuits Issue with
	// ErrClusterNotBootstrapped — no email is sent, no row is
	// written. The first user MUST come through the /setup wizard's
	// trusted entry point, not through random /login traffic.
	IsBootstrapped func(ctx context.Context) bool

	// ArrivalPlaced answers whether a person who arrives with no invitation
	// would be placed in an account by arriving (client approval design,
	// step 4, "Arrivals with no invitation": nobody lands in the primary
	// account by default). `role` is the cluster role their first sign-in
	// will write. The identity node installs the groups placer's check
	// (app/groups_placement.go: a role that is primary staff by rule, a role
	// scoped to a client account that places its holders, or a domain join),
	// pinned by app's TestTheArrivalCheckIsInstalled.
	//
	// ASKED ONLY ABOUT A NEW REGISTRANT the mode admits: not the bootstrap
	// owner, not an address with a user row, not one a valid invitation
	// admits -- those are unchanged. A false answer files an access request
	// and mints nothing, so no link exists whose first use could create a
	// user row in no account. An error refuses and mints nothing either: an
	// unreadable answer is not a yes, and a "no" would queue somebody the
	// domain may place.
	//
	// NIL ADMITS AS BEFORE. That is a test's issuer; a node that forgot to
	// install it is what the wiring test exists to catch.
	ArrivalPlaced func(ctx context.Context, email, role string) (bool, error)
}

// IssueInput is the per-request payload the HTTP handler passes in.
type IssueInput struct {
	WaitlistName, WaitlistContext string
	Email                         string
	ClientId                      string
	RedirectURI                   string
	State                         string
	CodeChallenge                 string
	CodeChallengeMethod           string
	SourceIP                      string
	UserAgent                     string
	// InvitationId is the invitation TOKEN a person presents: the
	// invitation page's step-up, the sign-in page's invitation form, or the
	// API's invitationId. resolveInvitation checks it, and only the row id it
	// resolves to is written on the link's row (see the persist below), never
	// the token itself.
	InvitationId  string
	CorrelationId string

	// Bootstrap=true marks the call as the /setup wizard's owner-mint
	// path. Skips the bootstrap-state gate (chicken-and-egg: the
	// wizard IS the bootstrap event) AND the registration-mode gate
	// (waitlist / invite_only / domain_restricted shouldn't apply to
	// the operator who's literally running setup). The wizard is the
	// only trusted caller; HTTP handlers MUST NOT propagate this
	// flag from a request body.
	Bootstrap bool

	// ExistingUser=true means the caller has already verified that
	// the email belongs to an enrolled v1:identity:user row, so the
	// registration-mode gate (waitlist, invite_only, domain_restricted)
	// MUST NOT apply -- those modes are for *new* sign-ups; an
	// existing user signing in always gets a magic link regardless
	// of the cluster's current registration policy. Set by the
	// web /login handler after routeLoginEmail's user-exists check;
	// not propagated from request bodies.
	ExistingUser bool

	// Unbound=true issues a link with NO device binding, for a caller that
	// has no browser to bind to (memql#4302).
	//
	// Exactly one caller sets it: the boot-time env auto-bootstrap, which
	// emails the configured owner a claim link from a goroutine with nobody
	// at a keyboard. Every other path issues in response to a request from a
	// browser, hands that browser the nonce, and gets the device binding.
	//
	// WHY IT HAS TO EXIST. A bound link completes only in the browser holding
	// the cookie. Issue one where no browser was handed a cookie and the link
	// can be approved from anywhere and completed nowhere -- which for this
	// path means an env-bootstrapped cluster nobody can claim. Refusing to
	// have a flag would not make that safer; it would make the cluster
	// unusable and send the operator to /setup, where they would get a bound
	// link and the same outcome by a longer route.
	//
	// WHAT IT COSTS. An unbound link completes for whoever opens it -- the
	// pre-memql#4302 behaviour, for this one link. That is the same trust
	// this path always had: it is emailed to the address the operator
	// configured, on a cluster with no owner credential yet. Server-stamped;
	// no HTTP handler may propagate it from a request body.
	Unbound bool

	// AdminSession=true marks the request as an identity-admin
	// sign-in (no relying-party OAuth callback; the click should
	// land in /admin/, not bounce out to a client app). The web
	// handler sets this when /login has no return_to / matched
	// client. Skips the FindClient + AllowsRedirectURI gates --
	// there is no client to validate -- and stamps `adminSession`
	// on the magic-link row's oauthCtx so the verifier short-
	// circuits to startAdminSession at consume time.
	AdminSession bool
}

// IssueResult is what the caller needs in order to BIND the link to the
// browser that asked for it (memql#4302, design D2).
//
// BindingNonce is the plaintext the HTTP layer writes into the `memql_ml`
// cookie; only its SHA-256 digest reaches the row, so a database read
// cannot reconstruct it. RequestId names the row the requesting tab then
// polls -- not a credential, and deliberately rendered on the check-email
// page, because the cookie is what authorizes and the id only names.
//
// Both are empty on the paths that mint no row (waitlist, policy refusal),
// and a caller that sets no cookie simply produces a link that can be
// approved but never finished -- the safe direction to degrade in.
type IssueResult struct {
	RequestId    string
	BindingNonce string
	ExpiresAt    time.Time
}

// Issue runs the full issuance pipeline. Returns a zero IssueResult and nil
// on success; the HTTP handler responds 200 regardless of whether a magic
// link was actually sent (the access-request path also returns nil) so it
// doesn't leak whether a given email is registered.
//
// On policy reject, returns ErrEmailNotAllowed; the handler still
// responds 200 to the caller (don't leak), but emits an audit row
// and a slog warning.
func (i *Issuer) Issue(ctx context.Context, in IssueInput) (IssueResult, error) {
	var out IssueResult
	if i == nil {
		return out, errors.New("magiclink: nil issuer")
	}
	if i.Store == nil {
		return out, errors.New("magiclink: nil store")
	}

	if i.Cfg.LocalPasskeyOnly() {
		return out, errors.New("this local installation uses passkeys only")
	}

	email := strings.TrimSpace(in.Email)
	if email == "" {
		return out, errors.New("magiclink: email required")
	}
	if !strings.Contains(email, "@") {
		return out, errors.New("magiclink: malformed email")
	}

	// Bootstrap gate. Pre-bootstrap (no users), only the /setup wizard
	// can mint the first user. Random /login + /auth/magic-link traffic
	// is rejected so a stranger can't claim cluster ownership before the
	// operator runs setup.
	//
	// in.Bootstrap=true bypasses this — that's the wizard's own
	// owner-mint call. The wizard already wrote clusterSettings
	// before invoking us; we'd be racing our own bootstrap stamp
	// otherwise.
	if !in.Bootstrap && i.IsBootstrapped != nil && !i.IsBootstrapped(ctx) {
		i.audit(ctx, identity.AuditEvent{
			Category:      identity.AuditCategoryAuth,
			Action:        "magic_link_blocked",
			TargetEmail:   email,
			SourceIP:      in.SourceIP,
			UserAgent:     in.UserAgent,
			Outcome:       identity.AuditOutcomeBlocked,
			FailureReason: "cluster_not_bootstrapped",
		})
		return out, ErrClusterNotBootstrapped
	}

	// Admin-session sign-ins bypass the client-redirect gate: there
	// is no relying party, the click will land in /admin/ via
	// startAdminSession. Every other path must name a registered
	// client + a registered redirect URI for that client (so callers
	// can't smuggle in attacker-supplied targets via the magic link).
	if !in.AdminSession {
		if in.ClientId == "" {
			return out, ErrUnknownClient
		}
		// Resolve through the unified resolver so dynamically-registered
		// (RFC 7591) clients in the store work exactly like static
		// MEMQL_IDENTITY_REGISTERED_CLIENTS.
		if identity.ResolveClient(ctx, i.Cfg, i.Store, in.ClientId) == nil {
			return out, ErrUnknownClient
		}
		if in.RedirectURI == "" || !identity.ClientAllowsRedirectURI(ctx, i.Cfg, i.Store, in.ClientId, in.RedirectURI) {
			return out, ErrRedirectMismatch
		}
	}

	// Registration-mode dispatch.
	//
	// Two flags bypass the mode gate:
	//   - Bootstrap (the wizard's owner-mint; the operator running
	//     /setup is the trusted entry point and hasn't been able to
	//     add themselves to any allow-list yet)
	//   - ExistingUser (the email already belongs to an enrolled
	//     user; registration policy doesn't apply to returning
	//     sign-ins)
	// Both are server-stamped by trusted callers, never propagated
	// from a request body.
	var decision registration.Decision
	// invite and cfg outlive the branch: the arrival check below is asked
	// only when no invitation admitted the address, and a waiting arrival's
	// notice goes to the reviewers cfg names.
	var invite *registration.Invitation
	var cfg identity.Config
	if in.Bootstrap || in.ExistingUser {
		decision = registration.Decision{Action: registration.ActionIssueMagicLink}
	} else {
		// RESOLVE the invitation before it decides anything (memql#4282).
		//
		// What was here was `hasInvitation := strings.TrimSpace(...) != ""`,
		// and registration.Decide treated that as overriding every mode. So
		// under invite_only -- the mode an operator picks to close
		// registration -- typing any characters into a field labelled
		// "invitation" let anybody in, and domain_restricted was bypassed the
		// same way, because the invitation branch returned before the
		// allowlist was consulted. The value was never hashed, never looked
		// up, and never checked against the address registering.
		invite = i.resolveInvitation(ctx, in, email)
		var err error
		cfg, err = i.Store.RegistrationConfig(ctx, i.Cfg)
		if err != nil {
			return out, fmt.Errorf("magiclink: registration policy unavailable: %w", err)
		}
		decision, err = registration.Decide(cfg, email, invite)
		if err != nil {
			i.audit(ctx, identity.AuditEvent{
				Category:      identity.AuditCategoryAuth,
				Action:        "magic_link_issue_blocked",
				TargetEmail:   email,
				SourceIP:      in.SourceIP,
				UserAgent:     in.UserAgent,
				CorrelationId: in.CorrelationId,
				Outcome:       identity.AuditOutcomeBlocked,
				FailureReason: decision.Reason,
			})
			return out, ErrEmailNotAllowed
		}
	}

	switch decision.Action {
	case registration.ActionCreateAccessRequest:
		return out, i.RequestAccess(ctx, in)

	case registration.ActionIssueMagicLink:
		// fall through

	default:
		// Reject (handled above) or unknown action.
		return out, ErrEmailNotAllowed
	}

	// One read of the address's user row serves both checks below: whether
	// this is a new registrant at all, and whether a returning account is
	// passkey-only.
	user, lookupErr := i.Store.LookupUserByEmail(ctx, email)

	// A NEW ARRIVAL WAITS UNLESS SOMETHING PLACES THEM (client approval
	// design, step 4, "Arrivals with no invitation"; Task E2).
	//
	// The mode has said this stranger MAY register (open, or an allowed
	// domain). Before this, the first click of the link then created a user
	// row in no account: readable by nobody's roster, filed under the
	// primary account by CallAccount's silent default. Now they are admitted
	// only when ArrivalPlaced says something places them -- a role that is
	// primary staff by rule, a role scoped to a client account that places
	// its holders, or a domain join -- and otherwise they wait in the
	// access-request queue as a waitlist applicant does, with nothing minted.
	//
	// Not asked about the bootstrap owner, an address the sign-in page
	// already found a user for, or one a valid invitation admits (invite is
	// nil for every unusable token): those are not new arrivals the rule is
	// about, and are unchanged.
	//
	// THE USER ROW MUST BE READABLE HERE, unlike for the passkey check below:
	// an address whose row cannot be read cannot be told from a new one, and
	// treating it as returning would mint a link whose first use creates a
	// user row in no account. So the read failing refuses, and mints nothing.
	//
	// The answer is taken at issue; the placement itself is made at the first
	// sign-in (Verifier.OnUserProvisioned), which reads the domain join again.
	// A join switched off within the link's lifetime (MagicLinkTTL, ten
	// minutes by default) therefore leaves that one person in no account,
	// for the owner to place as step 4 places everybody else in none. Known
	// limitation, accepted for that window.
	if i.ArrivalPlaced != nil && !in.Bootstrap && !in.ExistingUser && invite == nil {
		if lookupErr != nil {
			return out, fmt.Errorf("magiclink: could not tell whether this address belongs to somebody: %w", lookupErr)
		}
		if user == nil {
			placed, err := i.ArrivalPlaced(ctx, email, arrivalRole(decision))
			if err != nil {
				return out, fmt.Errorf("magiclink: could not tell whether this address joins an account: %w", err)
			}
			if !placed {
				return out, i.fileAccessRequest(ctx, cfg, in, ReasonAwaitingPlacement)
			}
		}
	}

	// PASSKEY-ONLY ACCOUNTS GET A NOTICE, NOT A LINK (memql#4304, design D6).
	//
	// Resolved here, after the registration-mode gate and before anything is
	// minted, because the policy is a property of an EXISTING account: an
	// address with no user row is a registration and is unaffected.
	//
	// What the caller sees is IDENTICAL either way -- same nil return, same
	// redirect to /check-email, same page. That is not politeness, it is the
	// absence of an enumeration oracle: if a passkey-only account answered
	// differently from any other address, the difference would be a way to
	// discover which accounts are hardened. The only thing that differs is
	// which message arrives, and only the mailbox sees that.
	if lookupErr == nil && user.PasskeyOnly() {
		i.sendSignInDisabledNotice(ctx, email)
		i.audit(ctx, identity.AuditEvent{
			Category:      identity.AuditCategoryAuth,
			Action:        "magic_link_refused_policy",
			TargetType:    "user",
			TargetId:      user.ID,
			TargetEmail:   email,
			SourceIP:      in.SourceIP,
			UserAgent:     in.UserAgent,
			CorrelationId: in.CorrelationId,
			Outcome:       identity.AuditOutcomeBlocked,
			FailureReason: "passkey_only",
			Detail:        map[string]any{"signInPolicy": "passkey_only"},
		})
		return out, nil
	} else if lookupErr != nil && i.Logger != nil {
		// A lookup failure FALLS THROUGH to the ordinary path rather than
		// refusing. The alternative -- treating an unreadable user row as
		// passkey-only -- would turn a transient database blip into a
		// cluster-wide sign-in outage, and the policy is a hardening measure
		// rather than a containment one. (Where the arrival check above
		// applies, an unreadable row was already refused there: for a
		// possible new arrival the row decides admission, not a notice.)
		i.Logger.Warn("magiclink: sign-in policy lookup failed; issuing normally",
			slog.String("email", email),
			slog.String("error", lookupErr.Error()))
	}

	// Mint token + request id.
	plainToken, tokenHash, err := newMagicLinkToken()
	if err != nil {
		return out, fmt.Errorf("magiclink: generate token: %w", err)
	}
	requestId, err := identity.NewRandomId("")
	if err != nil {
		return out, fmt.Errorf("magiclink: generate request id: %w", err)
	}

	ttl := i.Cfg.MagicLinkTTL
	if ttl <= 0 {
		ttl = 10 * time.Minute
	}
	expiresAt := time.Now().UTC().Add(ttl)

	// Encode the OAuth context the verifier will use to construct the
	// final redirect target. `bootstrap` is server-stamped at issue
	// time (never accepted from a request body); the verifier reads it
	// back to decide whether the click should land in identity's own
	// /admin (bootstrap path) or bounce through the OAuth callback to
	// the relying-party SPA.
	oauthCtx := map[string]any{
		"clientId":    in.ClientId,
		"redirectURI": in.RedirectURI,
	}
	if in.State != "" {
		oauthCtx["state"] = in.State
	}
	if in.CodeChallenge != "" {
		oauthCtx["codeChallenge"] = in.CodeChallenge
		oauthCtx["codeChallengeMethod"] = in.CodeChallengeMethod
	}
	if in.Bootstrap {
		oauthCtx["bootstrap"] = true
	}
	if in.AdminSession {
		oauthCtx["adminSession"] = true
	}
	oauthCtxJSON, _ := json.Marshal(oauthCtx)

	// THE DEVICE BINDING (design D2). A 32-byte CSPRNG nonce whose digest
	// is all that reaches the row; the plaintext goes to the requesting
	// browser as the memql_ml cookie and nowhere else. This is what makes
	// the session land on the device that asked: a click from any other
	// browser can APPROVE the request but can never complete it.
	//
	// Skipped for an Unbound issue, where there is no browser to hand the
	// nonce to. See IssueInput.Unbound -- a bound link nobody holds the
	// cookie for is a link nobody can complete.
	var bindingNonce, bindingHash string
	if !in.Unbound {
		var err error
		bindingNonce, bindingHash, err = newBindingNonce()
		if err != nil {
			return out, fmt.Errorf("magiclink: generate binding nonce: %w", err)
		}
	}

	// THE INVITATION'S ROW ID, NEVER THE TOKEN PRESENTED (review R4, finding
	// 3). The verifier spends the invitation a link carries when the link
	// completes (Verifier.Finish), so the row records which invitation this
	// issue admitted: the one resolveInvitation found for this address, and
	// none when no usable invitation was presented. Writing in.InvitationId
	// instead put the presented token in the row, a live credential at rest in
	// the clear, in a field the concept declares a reference to the invitation
	// row.
	invitationRowId := ""
	if invite != nil {
		invitationRowId = invite.Id
	}
	if err := i.Store.CreateMagicLinkRequest(
		ctx,
		requestId,
		email,
		tokenHash,
		expiresAt.Format(time.RFC3339Nano),
		in.SourceIP,
		in.UserAgent,
		string(oauthCtxJSON),
		invitationRowId,
		bindingHash,
	); err != nil {
		return out, fmt.Errorf("magiclink: persist request: %w", err)
	}
	out = IssueResult{RequestId: requestId, BindingNonce: bindingNonce, ExpiresAt: expiresAt}

	linkURL := buildMagicLinkURL(i.Cfg.BaseURL, plainToken)

	var sendErr error
	if i.Sender != nil {
		brandName := i.Cfg.BrandName
		if brandName == "" {
			brandName = "MemQL"
		}
		if err := i.Sender.SendMagicLink(ctx, SendInput{
			Email:             email,
			LinkURL:           linkURL,
			BrandName:         brandName,
			BrandPrimaryColor: i.Cfg.BrandPrimaryColor,
			BrandLogoDataURI:  i.Cfg.BrandLogoDataURI,
			ExpiresIn:         ttl,
			Bootstrap:         in.Bootstrap,
		}); err != nil {
			// Log but don't fail the request — the row is already
			// persisted; the user can request another link if the
			// email never arrives.
			sendErr = err
			if i.Logger != nil {
				i.Logger.Warn("magiclink: sender failed",
					slog.String("email", email),
					slog.String("error", err.Error()),
				)
			}
		}
	}

	// THE AUDIT ROW SAYS WHETHER DELIVERY HAPPENED (memql#4477).
	//
	// It used to be stamped success unconditionally, which made this one of
	// the layers that reported a message as sent when nothing left the
	// process -- and it is the layer an operator actually reads when someone
	// says a link never arrived. Success here sends them to a spam folder and
	// to their DNS records, never to the sender configuration that is wrong.
	//
	// What deliberately does NOT change: the row stays written and Issue
	// still returns nil. The credential is real and can be re-requested, and
	// the caller's outcome must be identical whatever happened here -- an
	// HTTP response that varied with delivery would be an oracle for which
	// addresses are registered. So the honest answer goes to the trail, which
	// is admin-gated, and not to the requester.
	ev := identity.AuditEvent{
		Category:      identity.AuditCategoryAuth,
		Action:        "magic_link_issued",
		TargetType:    "magicLinkRequest",
		TargetId:      requestId,
		TargetEmail:   email,
		SourceIP:      in.SourceIP,
		UserAgent:     in.UserAgent,
		CorrelationId: in.CorrelationId,
		Outcome:       identity.AuditOutcomeSuccess,
		Detail: map[string]any{
			"clientId":    in.ClientId,
			"redirectURI": in.RedirectURI,
		},
	}
	if sendErr != nil {
		ev.Outcome = identity.AuditOutcomeFailure
		// The reason is a fixed token, matching the vocabulary
		// sign_in_notification_sent already uses. The provider's own text
		// stays in the slog line above: an audit row is read by every admin,
		// and third-party error prose is the one place a credential could
		// plausibly be echoed back at us.
		ev.FailureReason = "delivery_failed"
	}
	i.audit(ctx, ev)

	return out, nil
}

// RequestAccess records an applicant under the current joining policy and
// notifies the configured reviewers without issuing a sign-in credential.
//
// This is the PUBLIC form -- the waitlist form posts here -- and it keeps its
// mode check: only waitlist mode, or domain_restricted for a domain it does
// not admit, queues an applicant on request. A person a mode would admit is
// queued by Issue itself when nothing places them (fileAccessRequest with
// ReasonAwaitingPlacement), never by asking here.
func (i *Issuer) RequestAccess(ctx context.Context, in IssueInput) error {
	if i == nil || i.Store == nil {
		return errors.New("access requests are unavailable")
	}
	if i.IsBootstrapped != nil && !i.IsBootstrapped(ctx) {
		return ErrClusterNotBootstrapped
	}
	if i.Cfg.LocalPasskeyOnly() {
		return errors.New("this local installation uses passkeys only")
	}
	cfg, err := i.Store.RegistrationConfig(ctx, i.Cfg)
	if err != nil {
		return err
	}
	email := strings.TrimSpace(in.Email)
	if !strings.Contains(email, "@") || (cfg.RegistrationMode != identity.RegistrationModeWaitlist &&
		!(cfg.RegistrationMode == identity.RegistrationModeDomainRestricted && !cfg.IsAllowedRegistrationDomain(email))) {
		return ErrEmailNotAllowed
	}
	return i.fileAccessRequest(ctx, cfg, in, "")
}

// AwaitPlacement files the access request of a person the registration mode
// admits and nothing places in an account (client approval design, step 4),
// for the directory (OIDC) sign-in: it has no link to withhold, so it asks for
// the queue directly once its own arrival check has said no. The row, the
// reviewers' notice and the audit are Issue's own, reason
// ReasonAwaitingPlacement, so a directory arrival and a magic-link arrival wait
// in one queue on one footing.
//
// It returns ErrAccessRequestPath once the request is filed and any other
// error when it was not.
func (i *Issuer) AwaitPlacement(ctx context.Context, in IssueInput) error {
	if i == nil || i.Store == nil {
		return errors.New("access requests are unavailable")
	}
	if !strings.Contains(strings.TrimSpace(in.Email), "@") {
		return ErrEmailNotAllowed
	}
	cfg, err := i.Store.RegistrationConfig(ctx, i.Cfg)
	if err != nil {
		return fmt.Errorf("magiclink: registration policy unavailable: %w", err)
	}
	return i.fileAccessRequest(ctx, cfg, in, ReasonAwaitingPlacement)
}

// fileAccessRequest files one access request, audits it and tells the
// reviewers cfg names, then answers ErrAccessRequestPath. It is the ONE place a
// person comes to wait, whatever brought them: the waitlist form and a domain a
// mode refused (RequestAccess, no reason), and an arrival nothing places
// (Issue and AwaitPlacement, ReasonAwaitingPlacement). The reason goes on the
// audit row only when there is one, so a waitlist row's audit reads as before.
//
// AN ADDRESS KEEPS ONE PENDING REQUEST (identity.Store.FileAccessRequest; Task
// FX1). An attempt while the address already waits files nothing, writes no
// audit row and tells nobody: nothing new arrived for a reviewer, and a row, an
// audit event and a notice per attempt are what the rule removes. It answers
// ErrAccessRequestPath all the same, so the person sees the receipt they saw
// the first time. A request that was decided or expired is not reused: the
// next attempt files a new one, audited and announced as any.
func (i *Issuer) fileAccessRequest(ctx context.Context, cfg identity.Config, in IssueInput, reason string) error {
	email := strings.TrimSpace(in.Email)
	requestId, err := identity.NewRandomId("")
	if err != nil {
		return fmt.Errorf("magiclink: generate access-request id: %w", err)
	}
	requestId, filed, err := i.Store.FileAccessRequest(
		ctx,
		requestId,
		email,
		in.WaitlistName,
		in.WaitlistContext,
		0,  // riskScore — Phase 4 plumbs the real value
		"", // riskSignals
		in.SourceIP,
		in.UserAgent,
	)
	if err != nil {
		return fmt.Errorf("magiclink: persist access request: %w", err)
	}
	if !filed {
		return ErrAccessRequestPath
	}
	created := identity.AuditEvent{
		Category:      identity.AuditCategoryAuth,
		Action:        "access_request_created",
		TargetType:    "accessRequest",
		TargetId:      requestId,
		TargetEmail:   email,
		SourceIP:      in.SourceIP,
		UserAgent:     in.UserAgent,
		CorrelationId: in.CorrelationId,
		Outcome:       identity.AuditOutcomeSuccess,
	}
	if reason != "" {
		created.Detail = map[string]any{"reason": reason}
	}
	i.audit(ctx, created)
	if sender, ok := i.Sender.(interface {
		SendAccessRequestNotice(context.Context, string) error
	}); ok {
		if err := i.Store.NotifyAccessRequests(ctx, cfg, sender.SendAccessRequestNotice); err != nil {
			i.audit(ctx, identity.AuditEvent{Category: identity.AuditCategoryAuth, Action: "access_request_notification_failed", TargetType: "accessRequest", TargetId: requestId, Outcome: identity.AuditOutcomeFailure, FailureReason: "delivery_failed"})
			if i.Logger != nil {
				i.Logger.Warn("access request saved but notification failed", "error", err)
			}
		}
	}
	// Return ErrAccessRequestPath so the HTTP handler can shape the
	// response body differently (still 200, but a "we received your
	// request" message instead of a "check your email" message).
	return ErrAccessRequestPath
}

// arrivalRole is the cluster role a new arrival's first sign-in will write:
// the role the decision names (the internal default, for the cluster's own
// domains), else reader -- what Verifier.Finish writes from the same policy.
// The arrival check is asked about THIS role, because a role that is primary
// staff by rule is membership of the primary account by rule.
func arrivalRole(d registration.Decision) string {
	if role := strings.TrimSpace(d.Role); role != "" {
		return role
	}
	return string(auth.RoleReader)
}

// audit is a small wrapper that nil-guards the AuditLogger so callers
// don't have to.
func (i *Issuer) audit(ctx context.Context, ev identity.AuditEvent) {
	if i == nil || i.Audit == nil {
		return
	}
	i.Audit.Log(ctx, ev)
}

// newMagicLinkToken returns the plaintext URL-safe base64 token and
// its lowercase-hex SHA-256 hash.
func newMagicLinkToken() (plain, hash string, err error) {
	const tokenBytes = 32
	buf := make([]byte, tokenBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", "", err
	}
	plain = base64.RawURLEncoding.EncodeToString(buf)
	sum := sha256.Sum256([]byte(plain))
	hash = hex.EncodeToString(sum[:])
	return plain, hash, nil
}

// buildMagicLinkURL constructs the link the user clicks in their
// email. The token rides as a query param so existing email clients
// don't garble it.
//
// `state` NO LONGER TRAVELS IN THE URL (memql#4302). It lives on the row's
// oauthCtx and is echoed to the relying party at finish, exactly as before;
// what changed is that it is no longer printed into an email, where it was
// only ever proof that the reader had the email. The finisher now proves
// itself with the binding cookie instead -- possession of a value only the
// requesting browser holds.
func buildMagicLinkURL(baseURL, plainToken string) string {
	u, err := url.Parse(strings.TrimRight(baseURL, "/") + "/auth/complete")
	if err != nil {
		// Defensive: build by string concat if baseURL is malformed,
		// validation upstream would already have caught this.
		return baseURL + "/auth/complete?ml=" + plainToken
	}
	q := u.Query()
	q.Set("ml", plainToken)
	u.RawQuery = q.Encode()
	return u.String()
}

// newBindingNonce mints the device-binding nonce: 32 CSPRNG bytes as
// URL-safe base64 (the cookie value), plus its SHA-256 hex digest (the only
// half that is persisted). Same construction as the magic-link token itself
// -- there is no reason for the two credentials on one row to be minted
// differently.
func newBindingNonce() (plain, hash string, err error) {
	const nonceBytes = 32
	buf := make([]byte, nonceBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", "", err
	}
	plain = base64.RawURLEncoding.EncodeToString(buf)
	return plain, HashBindingNonce(plain), nil
}

// HashBindingNonce hashes a presented memql_ml cookie value the way the
// issuer hashed the one it minted. Exposed because the comparison happens in
// the web layer, which must not be free to invent its own digest.
func HashBindingNonce(plain string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(plain)))
	return hex.EncodeToString(sum[:])
}

// HashMagicLinkToken hashes a plaintext magic-link token with the
// same algorithm Issuer used. Exposed so the verifier (and tests)
// share a single implementation.
func HashMagicLinkToken(plain string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(plain)))
	return hex.EncodeToString(sum[:])
}

// resolveInvitation turns a presented invitation token into the row that
// authorizes it, or nil when nothing usable was presented (memql#4282).
//
// # Why every rejection returns nil rather than an error
//
// A bad invitation does not fail the request -- it means the caller has no
// invitation, and the registration mode then decides on its own terms. Under
// `open` that person can register anyway and refusing them because they pasted
// a stale token would be absurd; under invite_only they cannot, which is the
// correct outcome and the one that was missing. Turning it into an error here
// would also make the modes disagree about the same input.
//
// Each rejection IS audited, because "somebody tried a token that does not
// resolve" is a security signal even when the request goes on to be handled
// correctly on other grounds.
func (i *Issuer) resolveInvitation(ctx context.Context, in IssueInput, email string) *registration.Invitation {
	presented := strings.TrimSpace(in.InvitationId)
	if presented == "" {
		return nil
	}

	refuse := func(reason string) *registration.Invitation {
		i.audit(ctx, identity.AuditEvent{
			Category:      identity.AuditCategoryAuth,
			Action:        "invitation_rejected",
			TargetEmail:   email,
			SourceIP:      in.SourceIP,
			UserAgent:     in.UserAgent,
			CorrelationId: in.CorrelationId,
			Outcome:       identity.AuditOutcomeBlocked,
			FailureReason: reason,
		})
		return nil
	}

	if i.Store == nil {
		// No store means nothing can be verified, and an unverifiable
		// invitation must never be treated as a valid one -- that is the whole
		// defect. Fail CLOSED.
		return refuse("invitation_unverifiable")
	}

	row, err := i.Store.LookupInvitationByTokenHash(ctx, invitation.Hash(presented))
	if err != nil {
		if i.Logger != nil {
			i.Logger.Warn("invitation lookup failed", "error", err)
		}
		return refuse("invitation_lookup_failed")
	}
	if row == nil {
		return refuse("invitation_not_found")
	}
	if !strings.EqualFold(strings.TrimSpace(row.Kind), "user") {
		// A guest invitation authorizes joining a space, not registering an
		// account on the cluster. Different credential, different flow.
		return refuse("invitation_wrong_kind")
	}
	if !row.Active {
		return refuse("invitation_revoked")
	}
	if !strings.EqualFold(strings.TrimSpace(row.Status), "pending") {
		return refuse("invitation_already_used")
	}
	if !row.ExpiresAt.IsZero() && !row.ExpiresAt.After(time.Now().UTC()) {
		return refuse("invitation_expired")
	}
	if !strings.EqualFold(strings.TrimSpace(row.Email), email) {
		// The address check. Without it one leaked link is a general-purpose
		// bypass rather than a credential for one person.
		return refuse("invitation_address_mismatch")
	}

	return &registration.Invitation{Id: row.ID, Email: row.Email, Role: row.Role}
}

// sendSignInDisabledNotice delivers the passkey-only message. Delivery
// failure is logged, never returned: the caller's response must not differ
// from the ordinary path, and a mail outage is not the requester's business.
func (i *Issuer) sendSignInDisabledNotice(ctx context.Context, email string) {
	if i == nil || i.Sender == nil {
		return
	}
	brandName := i.Cfg.BrandName
	if brandName == "" {
		brandName = "MemQL"
	}
	if err := i.Sender.SendSignInDisabledNotice(ctx, NoticeInput{
		Email:             email,
		BrandName:         brandName,
		BrandPrimaryColor: i.Cfg.BrandPrimaryColor,
		BrandLogoDataURI:  i.Cfg.BrandLogoDataURI,
	}); err != nil && i.Logger != nil {
		i.Logger.Warn("magiclink: sign-in-disabled notice failed",
			slog.String("email", email),
			slog.String("error", err.Error()))
	}
}
