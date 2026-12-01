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
	"strings"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/invitation"
	"github.com/znasllc-io/memql/component/identity/registration"
)

// Sentinel errors the HTTP layer translates to user-facing messages.
var (
	ErrInvalidToken      = errors.New("magiclink: invalid token")
	ErrTokenExpired      = errors.New("magiclink: token expired")
	ErrTokenAlreadyUsed  = errors.New("magiclink: token already consumed")
	ErrOAuthCtxCorrupted = errors.New("magiclink: oauth context unparseable")
	// ErrInvitationNotAcceptable refuses a link issued under an invitation
	// that can no longer be accepted: revoked, spent or expired since the
	// link was sent, gone, or lapsed by its account (identity.ErrInvitationLapsed).
	// Nothing was written and the link was not consumed; pressing again
	// repeats it, so the page says to ask for a new invitation.
	ErrInvitationNotAcceptable = errors.New("magiclink: the invitation this link was issued under can no longer be accepted")
)

// RoleFloorError is returned by Finish when the link was valid, the person is
// who they say they are, and the CLIENT that started the sign-in declares a
// role floor this user does not meet (identity.CheckClientRoleFloor).
//
// It is a type rather than a sentinel because the caller has to do more than
// pick a message: the refusal has to reach the relying party as a standard
// OAuth error redirect, so the handler needs the redirect URI and state that
// were already validated on this row. A refused sign-in is an ANSWER, not a
// breakage, and the extension that asked deserves to be told which role it
// needs rather than left to time out.
type RoleFloorError struct {
	Refusal identity.RoleFloorRefusal
	// RedirectURI + State come off the consumed row and were validated
	// against the client earlier in Finish, so building the error redirect
	// from them cannot become an open redirect.
	RedirectURI string
	State       string
}

func (e *RoleFloorError) Error() string { return e.Refusal.Description() }

// Verifier consumes magic-link tokens. Like Issuer, it is constructed
// once at app boot.
type Verifier struct {
	Cfg    identity.Config
	Store  *identity.Store
	Audit  identity.AuditLogger
	Logger *slog.Logger

	// OnUserProvisioned fires once, immediately after a user row is created
	// on FIRST sign-in (epic memql#5165, section G). It is what places an
	// arriving person into the group of the account whose verified domain
	// matches their address.
	//
	// `emailVerified` is passed by THIS seam because only this seam knows.
	// There is deliberately no default and no inference: a guessed `true`
	// joins people on claims nobody checked, and a guessed `false` silently
	// joins nobody while every screen looks configured.
	//
	// Nil is the ordinary state on a node with no groups plug-in wired, and
	// it returns nothing -- it must never fail a sign-in that has already
	// succeeded.
	OnUserProvisioned func(ctx context.Context, userId, email string, emailVerified bool)

	// Invitation is what spending an invitation needs, for a link issued
	// under one (review R4, finding 3): the seams the invitation page's accept
	// is given (invitation.AcceptDeps: the account's question and place, D10's
	// question and the groups placer), so a first sign-in through the
	// step-up, the sign-in page's invitation form or the API completes the
	// invitation exactly as the invitation page does. Store, InternalEmail and
	// InternalDefaultRole are filled per call from this verifier's own store
	// and the registration policy Finish reads; Enrolments is not used.
	//
	// The zero value still completes the invitation (its role and the
	// accepted stamp) and places nobody, and refuses a role scoped to an
	// organization, as a nil JoinsOrganization does for Accept. The identity
	// node installs the same seams as its invitation page
	// (app/integrations_identity.go, TestTheVerifierSpendsInvitationsThroughTheAcceptSeams).
	Invitation invitation.AcceptDeps
}

// invitationDeps is Invitation completed for one call: the verifier's store
// and the policy Finish read for this address.
func (v *Verifier) invitationDeps(cfg identity.Config) invitation.AcceptDeps {
	deps := v.Invitation
	deps.Store = v.Store
	deps.InternalEmail = cfg.IsInternalEmail
	deps.InternalDefaultRole = cfg.InternalDefaultRole
	return deps
}

// VerifyInput is the per-request payload from GET /auth/complete.
type VerifyInput struct {
	PlainToken string
	State      string
	SourceIP   string
	UserAgent  string
}

// VerifyResult is what the HTTP handler needs to construct the final
// redirect back to the OAuth client.
type VerifyResult struct {
	EnrollmentToken string // Scoped bootstrap enrollment authority; never a session.

	UserId      string
	IdentityId  string
	Email       string
	ClientId    string
	RedirectURI string
	State       string
	AuthCode    string // plaintext one-time code, returned to the OAuth client
	AuthCodeId  string
	NewUser     bool

	// Bootstrap=true when the consumed magic-link row was issued by
	// the /setup wizard (server-stamped at issue time, never from a
	// request body). The /auth/complete handler skips the OAuth code
	// flow and signs the user straight into /admin/ when this is set.
	Bootstrap bool

	// AdminSession=true when the consumed magic-link row was issued
	// by an identity-admin /login submission with no relying party
	// in scope (server-stamped at issue time). Same effect as
	// Bootstrap on the /auth/complete handler -- start an admin
	// session, redirect to /admin/ -- but a returning user, not a
	// first-run owner mint.
	AdminSession bool
}

// Inspect looks a magic-link token up and reports whether it is usable.
// IT WRITES NOTHING (memql#4302, design D3).
//
// This is the read half that GET /auth/complete needs. A GET used to
// consume the link before any human had interacted with it, which is what
// let Outlook SafeLinks, Gmail's proxy and every mail-security appliance
// burn a link by scanning it -- and what let the recipient of a shared
// mailbox spend a link somebody else had asked for. The click now renders a
// page; the state change is a POST from a page a human is looking at.
//
// Returns the row on success and one of ErrInvalidToken / ErrTokenExpired /
// ErrTokenAlreadyUsed otherwise. Note there is no audit row on the happy
// path: rendering a page is not an event, and auditing every prefetch would
// bury the clicks that matter.
func (v *Verifier) Inspect(ctx context.Context, plainToken, sourceIP, userAgent string) (*identity.MagicLinkRow, error) {
	if v == nil {
		return nil, errors.New("magiclink: nil verifier")
	}
	if v.Store == nil {
		return nil, errors.New("magiclink: nil store")
	}
	plain := strings.TrimSpace(plainToken)
	if plain == "" {
		return nil, ErrInvalidToken
	}
	in := VerifyInput{PlainToken: plain, SourceIP: sourceIP, UserAgent: userAgent}

	row, err := v.Store.LookupMagicLinkByTokenHash(ctx, HashMagicLinkToken(plain))
	if err != nil {
		return nil, fmt.Errorf("magiclink: lookup: %w", err)
	}
	if row == nil {
		v.auditFailure(ctx, "magic_link_inspect", in, "token_not_found")
		return nil, ErrInvalidToken
	}
	now := time.Now().UTC()
	if !row.ExpiresAt.IsZero() && now.After(row.ExpiresAt) {
		v.auditFailure(ctx, "magic_link_inspect", in, "expired")
		return nil, ErrTokenExpired
	}
	if !row.ConsumedAt.IsZero() {
		v.auditFailure(ctx, "magic_link_inspect", in, "already_consumed")
		return nil, ErrTokenAlreadyUsed
	}
	return row, nil
}

// FinishInput names the request that completes a sign-in.
//
// It carries a request ID rather than a token because the finisher is the
// REQUESTING browser, which never saw the token -- it holds the binding
// cookie and the request id rendered on its own /check-email page. The
// caller has already checked the cookie against the row's bindingHash; this
// function's job is the exactly-once consume and everything downstream of
// it.
type FinishInput struct {
	RequestId string
	SourceIP  string
	UserAgent string
	// CrossDevice records whether this completion followed an approval from
	// a different device. Audit only -- it changes no behaviour, and exists
	// so an operator reading the trail can tell "I clicked my own link" from
	// "somebody else clicked and I finished".
	CrossDevice bool
}

// Finish consumes a magic-link request end-to-end:
//
//  1. Re-read the row by id.
//  2. Reject if not found / expired / already consumed.
//  3. Consume EXACTLY ONCE (Store.ConsumeMagicLinkRequest is a
//     compare-and-swap under an advisory lock -- memql#4301).
//  4. Decode oauthCtx.
//  5. Ensure-or-create the v1:identity:user (+ identity row). A new
//     address whose link was issued under an invitation is created by
//     spending that invitation (below).
//  6. Mint a one-time auth code.
//  7. Audit the consume and the completion.
//
// A LINK ISSUED UNDER AN INVITATION SPENDS IT (review R4, finding 3). The
// row's invitationId is the invitation the issuer admitted for this address
// (the step-up of an owner or admin invitation, the sign-in page's
// invitation form, the API). For an address with no user row, the invitation
// is read again and checked before the consume (invitation.PrepareConfirmed:
// still pending, unexpired, this address, D10, the account it names), so a
// refusal writes nothing and leaves the link unconsumed; once the link is
// consumed it is spent (Confirmed.Spend): the user row at the invitation's
// role, the accepted stamp, the account's place and the groups, as the
// invitation page's accept writes them. Before, this function never read the
// id, so the step-up made a reader in no account and left the invitation
// pending. An address that already has a user row signs in as it is and the
// invitation is not read: an invitation creates a person and never changes
// one (that is SetUserRole's), so it stays for its inviter to withdraw.
//
// The returned VerifyResult.AuthCode is the plaintext code the handler
// appends to the redirect URL; the row is keyed by codeHash so the
// /oauth/token redemption handler hashes it again at lookup time.
//
// THE `state` COMPARISON IS GONE, and its absence is the design rather than
// an omission. `state` used to ride in the emailed URL and be compared
// against the row, which proved only that the clicker had the link. It no
// longer travels in the email at all: the row keeps it, and the finisher
// proves itself with the binding cookie -- possession of a value only the
// requesting browser holds, which is strictly stronger than echoing back a
// value that was printed in the email. `state` is still echoed to the
// relying party, unchanged.
func (v *Verifier) Finish(ctx context.Context, fin FinishInput) (*VerifyResult, error) {
	if v == nil {
		return nil, errors.New("magiclink: nil verifier")
	}
	if v.Store == nil {
		return nil, errors.New("magiclink: nil store")
	}
	in := VerifyInput{SourceIP: fin.SourceIP, UserAgent: fin.UserAgent}

	row, err := v.Store.LookupMagicLinkById(ctx, strings.TrimSpace(fin.RequestId))
	if err != nil {
		return nil, fmt.Errorf("magiclink: lookup: %w", err)
	}
	if row == nil {
		v.auditFailure(ctx, "magic_link_consume", in, "token_not_found")
		return nil, ErrInvalidToken
	}

	now := time.Now().UTC()
	if !row.ExpiresAt.IsZero() && now.After(row.ExpiresAt) {
		v.auditFailure(ctx, "magic_link_consume", in, "expired")
		return nil, ErrTokenExpired
	}
	if !row.ConsumedAt.IsZero() {
		v.auditFailure(ctx, "magic_link_consume", in, "already_consumed")
		return nil, ErrTokenAlreadyUsed
	}

	// Decode the OAuth ctx.
	clientId, redirectURI, state, codeChallenge, codeChallengeMethod, bootstrap, adminSession, err := decodeOAuthCtx(row.OAuthCtxJSON)
	if err != nil {
		v.auditFailure(ctx, "magic_link_consume", in, "oauth_ctx_corrupt")
		return nil, ErrOAuthCtxCorrupted
	}

	if v.Cfg.LocalPasskeyOnly() {
		return nil, errors.New("this local installation uses passkeys only")
	}
	if bootstrap {
		release, err := v.Store.AcquireBootstrapGate(ctx)
		if err != nil {
			return nil, err
		}
		defer release()
		current, err := v.Store.LookupMagicLinkById(ctx, row.ID)
		if err != nil {
			return nil, err
		}
		if current == nil || !current.ConsumedAt.IsZero() {
			return nil, ErrTokenAlreadyUsed
		}
		token, err := v.Store.ResumeOwnerSetupLocked(ctx, v.Cfg, row.Email, map[string]string{
			"client_id": clientId, "redirect_uri": redirectURI, "state": state,
			"code_challenge": codeChallenge, "code_challenge_method": codeChallengeMethod,
		}, true)
		if err != nil {
			return nil, err
		}
		if err := v.Store.ConsumeMagicLinkRequest(ctx, row.ID, fin.SourceIP); err != nil {
			return nil, err
		}
		return &VerifyResult{Bootstrap: true, Email: row.Email, EnrollmentToken: token}, nil
	}

	// Resolve provisioning policy before consuming the credential. An unavailable
	// settings read must leave the link usable for a retry.
	user, err := v.Store.LookupUserByEmail(ctx, row.Email)
	if err != nil {
		return nil, fmt.Errorf("magiclink: user lookup: %w", err)
	}
	cfg := v.Cfg
	// invited is the invitation this link spends, nil for none (the function
	// doc). Asked here, before the consume, for the policy read's reason.
	var invited *invitation.Confirmed
	if user == nil || user.ID == "" {
		cfg, err = v.Store.RegistrationConfig(ctx, v.Cfg)
		if err != nil {
			return nil, fmt.Errorf("magiclink: registration policy unavailable: %w", err)
		}
		if invitationId := strings.TrimSpace(row.InvitationId); invitationId != "" {
			invited, err = invitation.PrepareConfirmed(ctx, v.invitationDeps(cfg), invitationId, row.Email)
			if err != nil {
				if errors.Is(err, invitation.ErrNotRedeemable) || errors.Is(err, identity.ErrInvitationLapsed) {
					v.auditFailure(ctx, "magic_link_consume", in, "invitation_not_acceptable")
					return nil, fmt.Errorf("%w: %w", ErrInvitationNotAcceptable, err)
				}
				v.auditFailure(ctx, "magic_link_consume", in, "invitation_check_failed")
				return nil, fmt.Errorf("magiclink: the invitation this link was issued under could not be checked: %w", err)
			}
		}
	}

	// EXACTLY ONCE. The store re-reads the row inside an advisory lock and
	// writes only if consumedAt is still empty, so the loser of a race
	// between the poller and a same-device click is TOLD it lost rather than
	// quietly minting a second auth code from one link (memql#4301).
	if err := v.Store.ConsumeMagicLinkRequest(ctx, row.ID, fin.SourceIP); err != nil {
		if errors.Is(err, identity.ErrMagicLinkAlreadyConsumed) {
			v.auditFailure(ctx, "magic_link_consume", in, "already_consumed")
			return nil, ErrTokenAlreadyUsed
		}
		v.auditFailure(ctx, "magic_link_consume", in, "consume_mutation_failed")
		return nil, fmt.Errorf("magiclink: stamp consumedAt: %w", err)
	}

	// Validate the registered redirect URI is still kosher (defensive:
	// catches operators removing a redirectURI between issue and consume).
	// Skipped for admin-session links — they carry no clientId.
	if !adminSession {
		if identity.ResolveClient(ctx, v.Cfg, v.Store, clientId) == nil ||
			!identity.ClientAllowsRedirectURI(ctx, v.Cfg, v.Store, clientId, redirectURI) {
			v.auditFailure(ctx, "magic_link_consume", in, "client_or_redirect_revoked")
			return nil, ErrOAuthCtxCorrupted
		}
	}

	newUser := false
	var userId string
	// effectiveRole is the cluster-wide role this sign-in carries -- read off
	// an existing row, or the one about to be written for a first login. The
	// role floor below reads it, which is why it is hoisted out of the
	// create-user branch rather than declared inside it.
	effectiveRole := ""
	if user != nil && user.ID != "" {
		userId = user.ID
		effectiveRole = user.Role
	} else {
		// First login: create the user.
		newUser = true
		uid, err := identity.NewRandomId("")
		if err != nil {
			return nil, fmt.Errorf("magiclink: generate user id: %w", err)
		}
		userId = uid
		internal := cfg.IsInternalEmail(row.Email)
		role := string(auth.RoleReader)
		if internal {
			role = cfg.InternalDefaultRole
		}
		// Display name defaults to local part of email; admin UI can
		// override it later.
		displayName := defaultDisplayName(row.Email)
		detail := map[string]any{}
		if invited != nil {
			// THE INVITATION MAKES THE PERSON (the function doc): its role,
			// its accepted stamp, its account's place and its groups. Its
			// placement replaces OnUserProvisioned, as the invitation page's
			// accept never calls that seam: the groups placer applies domain
			// join itself, and the account it names is placed by the engine.
			role, internal = invited.Role(), invited.Internal()
			if err := invited.Spend(ctx, userId, displayName); err != nil {
				return nil, fmt.Errorf("magiclink: spend the invitation: %w", err)
			}
			detail["invitationId"] = invited.InvitationId()
		} else {
			// THE SHARED-MAILBOX HINT, STAMPED AT CREATION (memql#4304). The
			// heuristic runs exactly once, here, at the moment the account comes
			// into existence -- so the flag is right from the first sign-in
			// rather than appearing later and looking like an accusation. It
			// blocks nothing; the user or an admin can clear it in one click.
			seed := identity.UserProfileSeed{
				SharedMailbox: registration.LooksLikeSharedMailbox(row.Email),
			}
			if err := v.Store.CreateUserOnFirstLogin(ctx, userId, displayName, row.Email, role, internal, seed); err != nil {
				return nil, fmt.Errorf("magiclink: create user: %w", err)
			}
			// VERIFIED, and the proof is the flow itself: the link was mailed to
			// this address and the person holding it just followed it. That is
			// the same evidence an accepted invitation rests on, and stronger
			// than a provider claim -- which is why the OIDC path has to gate on
			// its own EmailVerified and this one does not.
			if v.OnUserProvisioned != nil {
				v.OnUserProvisioned(ctx, userId, row.Email, true)
			}
		}
		effectiveRole = role
		detail["internal"], detail["role"] = internal, role
		v.audit(ctx, identity.AuditEvent{
			Category:    identity.AuditCategoryIdentity,
			Action:      "user_registered",
			TargetType:  "user",
			TargetId:    userId,
			TargetEmail: row.Email,
			SourceIP:    in.SourceIP,
			UserAgent:   in.UserAgent,
			Outcome:     identity.AuditOutcomeSuccess,
			Detail:      detail,
		})
	}

	// Always create a magic_link identity row keyed deterministically
	// off (userId, email-hash) so re-using the same email is idempotent
	// (a new time-series version under the same id rather than a new
	// row).
	identityId := composeMagicLinkIdentityId(userId, row.Email)
	if err := v.Store.CreateIdentityMagicLink(ctx, identityId, userId, "Magic-link sign-in"); err != nil {
		// Non-fatal: log + continue. The user row exists; the
		// missing identity row only affects the admin UI's "credentials"
		// list.
		if v.Logger != nil {
			v.Logger.Warn("magiclink: create identity row failed",
				slog.String("error", err.Error()))
		}
	}

	// THE ROLE FLOOR (memql#4516). One of FOUR places a signed-in person is
	// known at the moment a credential would be minted, all calling the one
	// rule, identity.CheckClientRoleFloor:
	//
	//   this file                                    magic-link sign-in
	//   http/webauthn_login.go                       a passkey assertion
	//   web/redirect_authenticated.go                the /authorize SSO fast path
	//   web/device.go                                the RFC 8628 approval
	//
	// The first three are all the CODE flow -- it can reach an auth code three
	// different ways, and a floor on one factor is not a floor. If you are
	// adding a fifth way to mint, it belongs on this list.
	//
	// It runs AFTER the user row exists (being refused the editor is not a
	// reason to refuse someone an account -- they may sign into the portal a
	// moment later) and BEFORE the auth code, so nothing redeemable is ever
	// created. The link is already consumed at this point, deliberately: a
	// refused attempt must not leave a live link behind to retry.
	if !adminSession {
		if refusal := identity.CheckClientRoleFloor(clientId, auth.Role(effectiveRole)); refusal != nil {
			v.audit(ctx, identity.AuditEvent{
				Category:      identity.AuditCategoryIdentity,
				Action:        identity.AuditActionRoleFloorRefused,
				TargetType:    "magicLinkRequest",
				TargetId:      row.ID,
				TargetEmail:   row.Email,
				ActorUserId:   userId,
				ActorEmail:    row.Email,
				ActorRole:     effectiveRole,
				SourceIP:      in.SourceIP,
				UserAgent:     in.UserAgent,
				Outcome:       identity.AuditOutcomeBlocked,
				FailureReason: "role_below_client_floor",
				Detail:        refusal.AuditDetail(),
			})
			return nil, &RoleFloorError{
				Refusal:     *refusal,
				RedirectURI: redirectURI,
				State:       state,
			}
		}
	}

	// Mint the auth code.
	plainCode, codeHash, err := newAuthCode()
	if err != nil {
		return nil, fmt.Errorf("magiclink: generate auth code: %w", err)
	}
	codeId, err := identity.NewRandomId("")
	if err != nil {
		return nil, fmt.Errorf("magiclink: generate code id: %w", err)
	}
	codeExpiresAt := now.Add(60 * time.Second).Format(time.RFC3339Nano)

	// plainCode is NOT passed: only the digest is persisted (issue #3187).
	// It stays in memory here and travels back to the caller in
	// VerifyResult.AuthCode for the redirect to the OAuth client.
	if err := v.Store.CreateAuthCode(
		ctx,
		codeId,
		codeHash,
		clientId,
		redirectURI,
		state,
		codeChallenge,
		codeChallengeMethod,
		userId,
		identityId,
		row.ID,
		codeExpiresAt,
	); err != nil {
		return nil, fmt.Errorf("magiclink: persist auth code: %w", err)
	}

	v.audit(ctx, identity.AuditEvent{
		Category:    identity.AuditCategoryAuth,
		Action:      "magic_link_consumed",
		TargetType:  "magicLinkRequest",
		TargetId:    row.ID,
		TargetEmail: row.Email,
		ActorUserId: userId,
		SourceIP:    in.SourceIP,
		UserAgent:   in.UserAgent,
		Outcome:     identity.AuditOutcomeSuccess,
		Detail: map[string]any{
			"clientId": clientId,
			"newUser":  newUser,
		},
	})

	// magic_link_completed is the SECOND row, and it is not redundant with
	// magic_link_consumed. Consumed says the credential was spent; completed
	// says which shape of flow spent it. `cross_device` means somebody else
	// clicked and the requesting browser finished -- the alias case the
	// design exists for. An operator reading a trail wants to see that
	// without joining two tables.
	completionMode := "same_device"
	if fin.CrossDevice {
		completionMode = "cross_device"
	}
	v.audit(ctx, identity.AuditEvent{
		Category:    identity.AuditCategoryAuth,
		Action:      "magic_link_completed",
		TargetType:  "magicLinkRequest",
		TargetId:    row.ID,
		TargetEmail: row.Email,
		ActorUserId: userId,
		SourceIP:    in.SourceIP,
		UserAgent:   in.UserAgent,
		Outcome:     identity.AuditOutcomeSuccess,
		Detail: map[string]any{
			"mode": completionMode,
		},
	})

	return &VerifyResult{
		UserId:       userId,
		IdentityId:   identityId,
		Email:        row.Email,
		ClientId:     clientId,
		RedirectURI:  redirectURI,
		State:        state,
		AuthCode:     plainCode,
		AuthCodeId:   codeId,
		NewUser:      newUser,
		Bootstrap:    bootstrap,
		AdminSession: adminSession,
	}, nil
}

// audit is a nil-guard around the AuditLogger.
func (v *Verifier) audit(ctx context.Context, ev identity.AuditEvent) {
	if v == nil || v.Audit == nil {
		return
	}
	v.Audit.Log(ctx, ev)
}

// auditFailure emits a blocked/failed event with a fixed shape so the
// admin audit view can group them.
func (v *Verifier) auditFailure(ctx context.Context, action string, in VerifyInput, reason string) {
	v.audit(ctx, identity.AuditEvent{
		Category:      identity.AuditCategoryAuth,
		Action:        action,
		SourceIP:      in.SourceIP,
		UserAgent:     in.UserAgent,
		Outcome:       identity.AuditOutcomeFailure,
		FailureReason: reason,
	})
}

// decodeOAuthCtx parses the JSON blob the issuer stamped onto the
// magic-link row. Returns (clientId, redirectURI, state, bootstrap,
// adminSession, err).
//
// Both `bootstrap` and `adminSession` are trust markers stamped by
// the issuer (never from a request body). When either is true the
// /auth/complete handler routes the click straight to /admin/
// instead of bouncing through a relying-party OAuth callback.
//   - bootstrap     = wizard owner-mint (first-run setup)
//   - adminSession  = identity-admin sign-in (returning admin user
//     who landed on /login without a client app)
//
// In the adminSession path the row carries no clientId / redirectURI
// because there is no relying party; we surface them as empty
// strings and skip the "missing required fields" check.
func decodeOAuthCtx(blob string) (clientId, redirectURI, state, codeChallenge, codeChallengeMethod string, bootstrap, adminSession bool, err error) {
	blob = strings.TrimSpace(blob)
	if blob == "" {
		return "", "", "", "", "", false, false, errors.New("empty oauth ctx")
	}
	var m map[string]any
	if err := json.Unmarshal([]byte(blob), &m); err != nil {
		return "", "", "", "", "", false, false, err
	}
	asString := func(k string) string {
		if v, ok := m[k]; ok {
			if s, ok := v.(string); ok {
				return strings.TrimSpace(s)
			}
		}
		return ""
	}
	asBool := func(k string) bool {
		if v, ok := m[k]; ok {
			if b, ok := v.(bool); ok {
				return b
			}
		}
		return false
	}
	clientId = asString("clientId")
	redirectURI = asString("redirectURI")
	state = asString("state")
	codeChallenge = asString("codeChallenge")
	codeChallengeMethod = asString("codeChallengeMethod")
	bootstrap = asBool("bootstrap")
	adminSession = asBool("adminSession")
	if !adminSession && (clientId == "" || redirectURI == "") {
		return "", "", "", "", "", false, false, errors.New("oauth ctx missing required fields")
	}
	return clientId, redirectURI, state, codeChallenge, codeChallengeMethod, bootstrap, adminSession, nil
}

// newAuthCode mints a plaintext URL-safe base64 auth code + its
// SHA-256 hex hash.
func newAuthCode() (plain, hash string, err error) {
	const codeBytes = 32
	buf := make([]byte, codeBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", "", err
	}
	plain = base64.RawURLEncoding.EncodeToString(buf)
	sum := sha256.Sum256([]byte(plain))
	hash = hex.EncodeToString(sum[:])
	return plain, hash, nil
}

// HashAuthCode hashes a plaintext auth code with the same algorithm
// the verifier used. Exposed for the /oauth/token handler.
func HashAuthCode(plain string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(plain)))
	return hex.EncodeToString(sum[:])
}

// defaultDisplayName returns a reasonable default for the user's
// display name when first registering — the local part of their email,
// title-cased.
func defaultDisplayName(email string) string {
	at := strings.LastIndex(email, "@")
	if at <= 0 {
		return email
	}
	local := email[:at]
	if local == "" {
		return email
	}
	// Crude title-case on the first character only; admin UI can edit.
	return strings.ToUpper(local[:1]) + local[1:]
}

// composeMagicLinkIdentityId builds the deterministic bare-slug id
// used for the per-user magic_link v1:identity:identity row. The
// engine canonicalizes the bare slug to
// `v1:identity:identity:<slug>` on insert.
//
// Determinism: hash (normalized userId, normalized email). Stable
// across email-case changes (fold to lower) and across multiple
// magic-link sends for the same address. Stable also across the
// userId being passed in either bare-slug or canonical form -- we
// strip the canonical prefix before hashing so both shapes hash the
// same.
func composeMagicLinkIdentityId(userId, email string) string {
	bareUser := userId
	const userCanonicalPrefix = "v1:identity:user:"
	if strings.HasPrefix(bareUser, userCanonicalPrefix) {
		bareUser = strings.TrimPrefix(bareUser, userCanonicalPrefix)
	}
	bareUser = strings.ToLower(strings.TrimSpace(bareUser))
	normEmail := strings.ToLower(strings.TrimSpace(email))
	sum := sha256.Sum256([]byte(bareUser + "|" + normEmail))
	return hex.EncodeToString(sum[:8])
}
