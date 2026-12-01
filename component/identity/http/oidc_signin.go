package http

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/magiclink"
	"github.com/znasllc-io/memql/component/identity/oidc"
	"github.com/znasllc-io/memql/component/identity/registration"
)

// ErrAwaitingPlacement is provisionOidcUser's answer for a person the
// directory authenticated and the registration mode admits, whom nothing
// places in an account (client approval design, step 4; open question 3:
// directory sign-ins that nothing places wait). An access request was filed
// and NO user row, upstream link or session was written. The callback shows
// it as the request-received page (oidcSignInDidNotFinish), not as a failed
// sign-in.
var ErrAwaitingPlacement = errors.New("identity: your sign-in is waiting for somebody to place you in an account")

// arrivalOrigin is where a directory sign-in came from, recorded on the access
// request it files when nothing places the person: the two fields a waitlist
// request records, so a reviewer reads both kinds alike.
type arrivalOrigin struct{ sourceIP, userAgent string }

func arrivalOriginOf(r *http.Request) arrivalOrigin {
	if r == nil {
		return arrivalOrigin{}
	}
	return arrivalOrigin{sourceIP: clientIP(r), userAgent: r.Header.Get("User-Agent")}
}

// TURNING A VERIFIED UPSTREAM IDENTITY INTO A SESSION (memql#4611).
//
// oidc_callback.go owns the PROTOCOL and stops at a verified claim set plus a
// linking decision. This file is the cluster's answer to that decision, and it
// deliberately reuses the seams the local factors already use:
//
//   - startBrowserSession, which is factor-agnostic since memql#3920 and
//     already stamps `source: "oidc_cookie"` on the session row;
//   - CreateUserOnFirstLogin, which is what a magic-link first sign-in calls.
//
// Reusing them is the point. A federated cluster must not grow a second,
// subtly different definition of what a user row is or what a session is --
// that is how a factor ends up with worse single sign-on than another, which
// memql#3920 records happening once already.

// DefaultOIDCLookup resolves what this cluster already knows about an upstream
// identity: the established (issuer, subject) link, then the verified email.
func (s *Server) DefaultOIDCLookup(ctx context.Context, c oidc.Claims) oidc.LinkLookup {
	out := oidc.LinkLookup{}
	if s == nil || s.Store == nil {
		return out
	}
	if link, err := s.Store.LookupOidcLink(ctx, c.Issuer, c.Subject); err == nil && link != nil && link.Active {
		out.UserIdByLink = link.UserId
	}
	// THE EMAIL SIDE IS LOOKED UP EVEN WHEN UNVERIFIED, and DecideLink is what
	// refuses to act on it. Splitting the lookup from the decision is what
	// keeps the security rule in one readable place instead of implied by
	// which query ran.
	email := strings.TrimSpace(c.Email)
	if email != "" {
		if user, err := s.Store.LookupUserByEmail(ctx, email); err == nil && user != nil {
			out.UserIdByEmail = user.ID
			out.EmailBelongsToActiveUser = user.Active
		}
	}
	return out
}

// DefaultOIDCSignIn provisions or resolves the user and starts the session.
func (s *Server) DefaultOIDCSignIn(
	w http.ResponseWriter,
	r *http.Request,
	c oidc.Claims,
	d oidc.LinkDecision,
) error {
	if s == nil || s.Store == nil || s.Issuer == nil {
		return errors.New("oidc sign-in: identity store or issuer not wired")
	}
	ctx := r.Context()

	userId := strings.TrimSpace(d.UserId)
	switch d.Action {
	case oidc.LinkExisting, oidc.LinkByEmail:
		if userId == "" {
			return errors.New("oidc sign-in: link decision named no user")
		}
	case oidc.LinkRegister:
		// ErrAwaitingPlacement returns from here unchanged, before the link
		// below and before any session: a person who waits is linked to
		// nothing and signed in nowhere.
		newId, err := s.provisionOidcUser(ctx, c, arrivalOriginOf(r))
		if err != nil {
			return err
		}
		userId = newId
	default:
		return fmt.Errorf("oidc sign-in: unexpected decision %q", d.Action)
	}

	// THE LINK IS WRITTEN ON EVERY PATH THAT DID NOT ALREADY HAVE ONE, which is
	// what makes the SECOND sign-in match on (issuer, subject) rather than on
	// email. Without it, every visit would re-run the email bootstrap, and a
	// person whose address changed at the provider would get a new account --
	// exactly the duplicate this design exists to prevent.
	//
	// Best-effort, and deliberately: the person in front of us has authenticated
	// and refusing the session over a bookkeeping write would deny a legitimate
	// sign-in. The cost of it failing is that the next sign-in falls back to the
	// email bootstrap, which still lands on the same row.
	if d.Action != oidc.LinkExisting {
		identityId, err := identity.NewRandomId("")
		if err == nil {
			label := c.Issuer
			if s.Cfg.OIDC.DisplayName != "" {
				label = s.Cfg.OIDC.DisplayName
			}
			if err := s.Store.CreateOidcLink(ctx, identityId, userId, label, c.Issuer, c.Subject, c.Email); err != nil && s.Logger != nil {
				s.Logger.Warn("oidc sign-in: could not record the upstream link",
					"userId", userId, "issuer", c.Issuer, "error", err.Error())
			}
		}
	}

	return s.startBrowserSession(w, r, browserSessionSubject{
		UserId: userId,
		Email:  c.Email,
		lookup: func(ctx context.Context) (*identity.UserRow, error) {
			return s.Store.LookupUserById(ctx, userId)
		},
	}, "oidc_sign_in_completed")
}

// provisionOidcUser creates the row for somebody the directory admitted and
// this cluster has never seen.
//
// THE REGISTRATION MODE STILL DECIDES, and that is why this is not simply a
// create. `directory` mode exists precisely to say "the provider is the gate";
// every OTHER mode has its own answer, and a federated sign-in must not become
// a way around `invite_only`. So a cluster that turned federation on without
// choosing `directory` admits only people it would have admitted anyway.
//
// AND THE MODE IS NO LONGER THE WHOLE GATE (client approval design, step 4).
// A person the mode admits -- `directory` admits everybody the provider
// authenticated -- gets a user row only when ArrivalPlaced says something
// places them in an account: a role that is primary staff by rule (a
// directory group mapped to one, or the internal default), a role scoped to a
// client account that places its holders (its first sign-in places them there,
// app/groups_placement.go), or a domain join.
// Anybody else waits in the access-request queue, as a stranger on the
// magic-link path does, and this answers ErrAwaitingPlacement having written
// nothing but the request. So directory mode is no longer self-service for
// people it does not place (open question 3, the default the owner was told).
func (s *Server) provisionOidcUser(ctx context.Context, c oidc.Claims, from arrivalOrigin) (string, error) {
	email := strings.TrimSpace(c.Email)
	if email == "" {
		// No address means no way to reach them, no way to match them later,
		// and nothing to put in the audit trail that a human can read.
		return "", errors.New("oidc sign-in: the provider asserted no email, so no account can be created")
	}
	if !c.EmailVerified {
		// The same rule DecideLink applies to LINKING, applied to CREATION.
		// An unverified address would let somebody register an account at an
		// address they do not control, which a later verified sign-in would
		// then be refused from (oidc_email_matches_deactivated_user's cousin).
		return "", errors.New("oidc sign-in: the provider did not verify this email, so no account can be created")
	}

	cfg, err := s.Store.RegistrationConfig(ctx, s.Cfg)
	if err != nil {
		return "", fmt.Errorf("oidc sign-in: registration policy unavailable: %w", err)
	}
	if cfg.RegistrationMode != identity.RegistrationModeDirectory {
		// Ask the ordinary policy. Nil invitation: a federated sign-in carries
		// none, so `invite_only` refuses here exactly as it refuses an email.
		d, err := registration.Decide(cfg, email, nil)
		if err != nil || d.Action != registration.ActionIssueMagicLink {
			return "", fmt.Errorf("oidc sign-in: this cluster's registration mode does not admit %s (%s)", email, d.Reason)
		}
	}

	role := s.oidcRoleFor(c)
	internal := cfg.IsInternalEmail(email)
	if role == "" && internal {
		role = cfg.InternalDefaultRole
	}

	// THE ARRIVAL CHECK, asked about the role the row will carry
	// (CreateUserOnFirstLogin writes reader for none), because a role that is
	// primary staff by rule is membership of the primary account by rule, and
	// a role scoped to a client account is a place in that account.
	if s.ArrivalPlaced != nil {
		asked := role
		if asked == "" {
			asked = string(auth.RoleReader)
		}
		placed, err := s.ArrivalPlaced(ctx, email, asked)
		if err != nil {
			return "", fmt.Errorf("oidc sign-in: could not tell whether this address joins an account: %w", err)
		}
		if !placed {
			return "", s.awaitPlacement(ctx, email, c.Name, from)
		}
	}

	userId, err := identity.NewRandomId("")
	if err != nil {
		return "", fmt.Errorf("oidc sign-in: user id mint: %w", err)
	}
	if err := s.Store.CreateUserOnFirstLogin(ctx, userId, c.Name, email, role, internal, identity.UserProfileSeed{}); err != nil {
		return "", fmt.Errorf("oidc sign-in: create user: %w", err)
	}
	// `true` is PROVEN rather than assumed here: this function returns early
	// above unless c.EmailVerified, because the OIDC federation rule refuses
	// to create an account on a claim the directory did not check. Passing
	// the flag through would read as a choice; passing true records that the
	// choice was already made and is unreachable otherwise.
	if s.OnUserProvisioned != nil {
		s.OnUserProvisioned(ctx, userId, email, true)
	}
	return userId, nil
}

// awaitPlacement files the access request of a directory sign-in nothing
// places, through the magic-link issuer's one implementation (the same row,
// reviewers' notice and audit, reason awaiting_placement), and answers
// ErrAwaitingPlacement once it is filed.
//
// With no issuer wired there is no queue to wait in, and the person is refused
// outright: a user row in no account is the one outcome worse than a refusal.
func (s *Server) awaitPlacement(ctx context.Context, email, name string, from arrivalOrigin) error {
	if s.MLIssuer == nil {
		return errors.New("oidc sign-in: nothing places this person in an account, and no access-request queue is wired to hold them")
	}
	err := s.MLIssuer.AwaitPlacement(ctx, magiclink.IssueInput{
		Email:        email,
		WaitlistName: strings.TrimSpace(name),
		SourceIP:     from.sourceIP,
		UserAgent:    from.userAgent,
	})
	if err != nil && !errors.Is(err, magiclink.ErrAccessRequestPath) {
		return fmt.Errorf("oidc sign-in: could not file the access request: %w", err)
	}
	return ErrAwaitingPlacement
}

// oidcSignInDidNotFinish answers the browser when the sign-in seam started no
// session. Two outcomes end here, and they must not look alike to the person:
//
//   - ErrAwaitingPlacement. The directory authenticated them, the mode admits
//     them and nothing places them in an account, so an access request was
//     filed and audited (access_request_created, reason awaiting_placement).
//     They are owed the receipt a waitlist request gets -- the identity web
//     server's /check-email page with action=access_request_created, the URL
//     its sign-in form builds -- and this is not a failed sign-in, so no
//     oidc_sign_in_failed row is written.
//   - Anything else. Provisioning failed: audited as before, and the person is
//     sent back to the sign-in page with its stable reason.
func (s *Server) oidcSignInDidNotFinish(w http.ResponseWriter, r *http.Request, claims oidc.Claims, d oidc.LinkDecision, err error) {
	if errors.Is(err, ErrAwaitingPlacement) {
		q := url.Values{}
		q.Set("email", strings.TrimSpace(claims.Email))
		q.Set("action", "access_request_created")
		http.Redirect(w, r, "/check-email?"+q.Encode(), http.StatusSeeOther)
		return
	}
	s.auditOIDC(r, "oidc_sign_in_failed", d.UserId,
		map[string]any{"reason": "provision", "error": err.Error()})
	s.oidcRedirectToLogin(w, r, "provision_failed")
}

// oidcRoleFor maps the provider's groups onto a cluster role, or "" for the
// cluster default.
//
// "" IS THE DEFAULT, NOT A BAN. Whether somebody may sign in at all is the
// registration mode's decision; conflating the two would make a missing group
// mapping silently equivalent to exclusion.
func (s *Server) oidcRoleFor(c oidc.Claims) string {
	if len(s.Cfg.OIDC.GroupRoles) == 0 || len(c.Groups) == 0 {
		return ""
	}
	return s.Cfg.OIDC.GroupRoles.MapRole(c.Groups, clusterRoleRank)
}

// clusterRoleRank adapts the ONE rank model to the ranker
// oidc.GroupRoleMap.MapRole takes (epic memql#4832, D1).
//
// THE RANK MODEL IS NO LONGER RESTATED HERE, and the reason it was is worth
// recording because it was not true. The deleted `oidcRoleRank` said
// "component/identity must not import component/auth" -- but this file is in
// component/identity/http, which already imports it (webauthn_login.go,
// webauthn_register.go), and component/auth imports nothing from identity, so
// there was never a cycle to avoid. The parameter on MapRole exists for
// component/identity/oidc, a package genuinely below auth; passing it from
// HERE costs nothing.
//
// What the restatement cost was correctness. It ranked admin (4) above
// developer (3) -- the ordering epic memql#4832 deleted from MemQL OS as "the
// defect" -- so a person in two directory groups got the opposite answer to
// the one the cluster's own ladder gives.
//
// THAT FIX CHANGES A LIVE MAPPING, deliberately: somebody in groups mapped to
// BOTH admin and developer now resolves to developer, where they previously
// resolved to admin. MapRole's contract is "the most privileged group wins",
// and developer is the more privileged rung. The two roles are orthogonal in
// CAPABILITY (admin holds the principal verbs, developer holds authoring), so
// picking by rank is lossy in whichever direction it points -- which is an
// argument about MapRole's contract, not a licence for a second ladder. An
// operator who wants both sets of verbs maps the group to owner.
//
// Case folding is preserved from the deleted function: auth.RoleRank matches
// slugs EXACTLY, and these values come from an operator-authored
// `group=role` string rather than from a row.
func clusterRoleRank(role string) int {
	return auth.RoleRank(auth.Role(strings.ToLower(strings.TrimSpace(role))))
}
