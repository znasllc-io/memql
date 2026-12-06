package http

import (
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/refresh"
)

// tokenRequest is the body of POST /oauth/token. We support the
// authorization_code grant (initial code redemption), the
// refresh_token grant (silent re-issue of an expired access token),
// and the RFC 8628 device_code grant (memql#3410 -- the fallback for
// hosts that cannot bind or be reached on a loopback redirect).
// The password / client_credentials grants are out of scope.
type tokenRequest struct {
	GrantType    string `json:"grant_type"`
	Code         string `json:"code"`
	ClientId     string `json:"client_id"`
	RedirectURI  string `json:"redirect_uri"`
	CodeVerifier string `json:"code_verifier,omitempty"`
	RefreshToken string `json:"refresh_token,omitempty"`
	// DeviceCode is the opaque credential POST /device/code returned to
	// the polling device. Present only on the device_code grant.
	DeviceCode string `json:"device_code,omitempty"`
}

// tokenResponse mirrors the RFC 6749 §5.1 successful-response shape.
type tokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	ExpiresIn    int    `json:"expires_in"`
	RefreshToken string `json:"refresh_token"`
	Scope        string `json:"scope,omitempty"`
}

func (s *Server) handleToken(w http.ResponseWriter, r *http.Request) {
	body, err := readTokenRequest(r)
	if err != nil {
		s.writeJSONError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}

	switch body.GrantType {
	case "authorization_code":
		// Handled inline below.
	case "refresh_token":
		s.handleRefreshTokenGrant(w, r, body)
		return
	case DeviceGrantType:
		s.handleDeviceCodeGrant(w, r, body)
		return
	default:
		s.writeJSONError(w, http.StatusBadRequest, "unsupported_grant_type",
			"only authorization_code, refresh_token and "+DeviceGrantType+" are supported")
		return
	}
	if body.Code == "" || body.ClientId == "" || body.RedirectURI == "" {
		s.writeJSONError(w, http.StatusBadRequest, "invalid_request", "code, client_id, and redirect_uri are required")
		return
	}

	// Validate registered client + redirect URI. Resolve through the
	// unified resolver so dynamically-registered (RFC 7591) clients in
	// the store work exactly like static MEMQL_IDENTITY_REGISTERED_CLIENTS.
	if identity.ResolveClient(r.Context(), s.Cfg, s.Store, body.ClientId) == nil ||
		!identity.ClientAllowsRedirectURI(r.Context(), s.Cfg, s.Store, body.ClientId, body.RedirectURI) {
		s.writeJSONError(w, http.StatusBadRequest, "invalid_client", "client_id or redirect_uri is not registered")
		return
	}

	codeHash := hashCode(body.Code)
	row, err := s.Store.LookupAuthCodeByCodeHash(r.Context(), codeHash)
	if err != nil {
		eid := generateErrorId()
		if s.Logger != nil {
			s.Logger.Error("token_lookup_failed", slog.String("error_id", eid), slog.String("error", err.Error()))
		}
		s.writeJSONError(w, http.StatusInternalServerError, "internal_error", "lookup failed; reference "+eid)
		return
	}
	if row == nil {
		s.audit(r, identity.AuditEvent{
			Category:      identity.AuditCategoryAuth,
			Action:        "auth_code_redemption_blocked",
			Outcome:       identity.AuditOutcomeBlocked,
			FailureReason: "code_not_found",
		})
		s.writeJSONError(w, http.StatusBadRequest, "invalid_grant", "auth code is invalid")
		return
	}

	now := time.Now().UTC()
	switch {
	case !row.ExpiresAt.IsZero() && now.After(row.ExpiresAt):
		s.audit(r, identity.AuditEvent{
			Category:      identity.AuditCategoryAuth,
			Action:        "auth_code_redemption_blocked",
			TargetType:    "authCode",
			TargetId:      row.ID,
			Outcome:       identity.AuditOutcomeBlocked,
			FailureReason: "code_expired",
		})
		s.writeJSONError(w, http.StatusBadRequest, "invalid_grant", "auth code has expired")
		return

	case !row.ConsumedAt.IsZero():
		// Replay attempt — code already redeemed.
		s.audit(r, identity.AuditEvent{
			Category:      identity.AuditCategoryAuth,
			Action:        "auth_code_replay",
			TargetType:    "authCode",
			TargetId:      row.ID,
			Outcome:       identity.AuditOutcomeBlocked,
			FailureReason: "code_replay",
		})
		s.writeJSONError(w, http.StatusBadRequest, "invalid_grant", "auth code has already been used")
		return

	case !constantTimeEq(row.ClientId, body.ClientId):
		s.writeJSONError(w, http.StatusBadRequest, "invalid_grant", "auth code does not match client_id")
		return

	case !constantTimeEq(row.RedirectURI, body.RedirectURI):
		s.writeJSONError(w, http.StatusBadRequest, "invalid_grant", "auth code does not match redirect_uri")
		return
	}

	// PKCE (RFC 7636) IS UNCONDITIONAL (memql#4303).
	//
	// This used to read `if row.CodeChallenge != ""`, which meant a code
	// minted WITHOUT a challenge redeemed for whoever presented it. That is
	// not a theoretical gap: /login without /authorize produced exactly such
	// a code, so a magic link that reached the wrong hands was redeemable by
	// them with no second factor of any kind. Pre-release, the right thing
	// to break is the client that skipped /authorize.
	if strings.TrimSpace(row.CodeChallenge) == "" {
		s.audit(r, identity.AuditEvent{
			Category:      identity.AuditCategoryAuth,
			Action:        "auth_code_redemption_blocked",
			TargetType:    "authCode",
			TargetId:      row.ID,
			Outcome:       identity.AuditOutcomeBlocked,
			FailureReason: "no_pkce",
		})
		s.writeJSONError(w, http.StatusBadRequest, "invalid_grant",
			"authorization codes must be bound to a PKCE code_challenge; start the flow at /authorize")
		return
	}
	if err := verifyPKCE(row.CodeChallenge, row.CodeChallengeMethod, body.CodeVerifier); err != nil {
		reason := "pkce_failed"
		if errors.Is(err, errPKCEPlainNotAllowed) {
			reason = "plain_not_allowed"
		}
		s.audit(r, identity.AuditEvent{
			Category:      identity.AuditCategoryAuth,
			Action:        "auth_code_redemption_blocked",
			TargetType:    "authCode",
			TargetId:      row.ID,
			Outcome:       identity.AuditOutcomeBlocked,
			FailureReason: reason,
		})
		s.writeJSONError(w, http.StatusBadRequest, "invalid_grant", "PKCE verification failed")
		return
	}

	// Resolve the destination before consuming the code, using its exact registered PKCE callback.
	workScope, err := identity.WorkScopeForCallback(r.Context(), s.Cfg, s.WorkSites, row.ClientId, row.RedirectURI)
	if err != nil {
		if s.workDestinationRefused("token_work_destination_refused", row.ClientId, row.RedirectURI, err) {
			s.writeJSONError(w, http.StatusBadRequest, "invalid_grant", "This address is not a Work destination this sign-in may use.")
			return
		}
		s.writeJSONError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "Could not verify the deployable for this sign-in.")
		return
	}

	if workScope != "" && !s.Cfg.DeployableWorkEnabled {
		s.writeJSONError(w, http.StatusServiceUnavailable, "temporarily_unavailable", identity.ErrDeployableWorkDisabled.Error())
		return
	}

	// Consume the code BEFORE minting tokens so a concurrent replay
	// hits the consumedAt check.
	if err := s.Store.ConsumeAuthCode(r.Context(), row.ID, clientIP(r)); err != nil {
		eid := generateErrorId()
		if s.Logger != nil {
			s.Logger.Error("token_consume_failed", slog.String("error_id", eid), slog.String("error", err.Error()))
		}
		s.writeJSONError(w, http.StatusInternalServerError, "internal_error", "consume failed; reference "+eid)
		return
	}

	// Mint the access + refresh pair, persist the authSession row, set
	// the refresh cookie. Shared with the device_code grant
	// (token_session.go) so the two sign-in paths cannot drift in TTLs,
	// claims or cookie policy.
	resp, err := s.issueSessionForUser(w, r, sessionMintInput{
		UserId:     row.UserId,
		IdentityId: row.IdentityId,
		ClientId:   row.ClientId,
		WorkScope:  workScope,
		Source:     "bff_exchange",
		Now:        now,
	})
	if err != nil {
		eid := generateErrorId()
		if s.Logger != nil {
			s.Logger.Error("token_issue_failed", slog.String("error_id", eid), slog.String("error", err.Error()))
		}
		s.writeJSONError(w, http.StatusInternalServerError, "internal_error", "issue failed; reference "+eid)
		return
	}

	writeJSON(w, http.StatusOK, resp)
}

// handleRefreshTokenGrant implements the OAuth 2.1 refresh_token grant
// at the token endpoint (RFC 6749 §6). claude.ai (and any stock OAuth
// client) posts grant_type=refresh_token + refresh_token=<...> when its
// 15-minute access token expires; without this branch the client falls
// back to a full re-authorization and the connector session drops. The
// rotation logic is shared with /auth/refresh via s.Rotator: the
// presented token is validated against the stored hash, a fresh access +
// rotated refresh token are minted, and the OLD refresh token is
// invalidated (its hash no longer points at the row outside the short
// reuse-grace window).
//
// Unlike /auth/refresh we read the refresh token ONLY from the request
// body -- an OAuth client tracks the token itself and presents it
// explicitly; there is no cookie to fall back to on this path.
func (s *Server) handleRefreshTokenGrant(w http.ResponseWriter, r *http.Request, body *tokenRequest) {
	if s.Rotator == nil {
		eid := generateErrorId()
		if s.Logger != nil {
			s.Logger.Error("token_refresh_no_rotator", slog.String("error_id", eid))
		}
		s.writeJSONError(w, http.StatusInternalServerError, "internal_error", "refresh unavailable; reference "+eid)
		return
	}

	presented := strings.TrimSpace(body.RefreshToken)
	if presented == "" {
		s.writeJSONError(w, http.StatusBadRequest, "invalid_request", "refresh_token is required")
		return
	}

	// When a client_id is presented (claude.ai sends the id it received
	// at registration), confirm it still resolves. Public clients only
	// (token_endpoint_auth_method=none); there is no client secret to
	// check. A missing client_id is tolerated -- the refresh token itself
	// is the credential and is bound to the session row.
	if body.ClientId != "" &&
		identity.ResolveClient(r.Context(), s.Cfg, s.Store, body.ClientId) == nil {
		s.writeJSONError(w, http.StatusBadRequest, "invalid_client", "client_id is not registered")
		return
	}

	expected, hosted, err := identity.WorkScopeForRefresh(r.Context(), s.Cfg, s.WorkSites, body.ClientId, r.Header.Get("Origin"))
	if err != nil {
		if s.workDestinationRefused("refresh_work_destination_refused", body.ClientId, r.Header.Get("Origin"), err) {
			s.writeJSONError(w, http.StatusBadRequest, "invalid_grant", "Sign in to this Work destination.")
			return
		}
		s.writeJSONError(w, http.StatusServiceUnavailable, "temporarily_unavailable", "Could not verify the Work destination.")
		return
	}
	res, err := s.Rotator.Rotate(r.Context(), refresh.RotateInput{
		ExpectedWorkScope:     expected,
		RequireHostedWork:     hosted,
		PresentedRefreshToken: presented,
		SourceIP:              clientIP(r),
		UserAgent:             r.Header.Get("User-Agent"),
	})
	if err != nil {
		switch {
		case errors.Is(err, refresh.ErrWrongWorkDestination):
			// The same answer as a refusal by origin above: to the caller
			// the two are one thing, a credential that is not for here.
			s.writeJSONError(w, http.StatusBadRequest, "invalid_grant", "Sign in to this Work destination.")
			return
		case errors.Is(err, refresh.ErrSessionNotFound),
			errors.Is(err, refresh.ErrSessionRevoked),
			errors.Is(err, refresh.ErrSessionExpired),
			errors.Is(err, refresh.ErrTokenMismatch),
			errors.Is(err, refresh.ErrPersonInactive):
			// Stale / revoked / stolen refresh token, or a session whose
			// person is no longer active. RFC 6749 §5.2: invalid_grant. The
			// client re-runs the full authorization flow from here. The one
			// answer for all of them is deliberate: which of these it was is
			// on the person's own sign-in activity, not on the wire.
			s.writeJSONError(w, http.StatusBadRequest, "invalid_grant", "refresh token is no longer valid")
			return
		case errors.Is(err, identity.ErrDeployableWorkDisabled):
			s.writeJSONError(w, http.StatusServiceUnavailable, "temporarily_unavailable", identity.ErrDeployableWorkDisabled.Error())
			return
		case errors.Is(err, refresh.ErrNoToken):
			s.writeJSONError(w, http.StatusBadRequest, "invalid_request", "refresh_token is required")
			return
		default:
			eid := generateErrorId()
			if s.Logger != nil {
				s.Logger.Error("token_refresh_failed",
					slog.String("error_id", eid),
					slog.String("error", err.Error()))
			}
			s.writeJSONError(w, http.StatusInternalServerError, "internal_error", "refresh failed; reference "+eid)
			return
		}
	}

	// Roll the refresh-token cookie forward too, mirroring /auth/refresh,
	// so a browser-based OAuth client keeps a live cookie. Harmless for
	// non-browser clients (claude.ai) -- they read the rotated token off
	// the JSON body.
	live := s.effectiveTokenSettings(r.Context())
	setRefreshCookie(w, res.RefreshToken, s.Cfg.BaseURL, live.RefreshCookieSameSite)

	writeJSON(w, http.StatusOK, tokenResponse{
		AccessToken:  res.AccessToken,
		TokenType:    "Bearer",
		ExpiresIn:    res.ExpiresIn,
		RefreshToken: res.RefreshToken,
	})
}

// readTokenRequest accepts both application/json (MemQL / the product
// SPA) and the OAuth-canonical x-www-form-urlencoded body so external
// integrations can call the endpoint with a stock OAuth client.
func readTokenRequest(r *http.Request) (*tokenRequest, error) {
	ct := r.Header.Get("Content-Type")
	if strings.HasPrefix(ct, "application/json") {
		var body tokenRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			return nil, err
		}
		return &body, nil
	}
	if err := r.ParseForm(); err != nil {
		return nil, err
	}
	return &tokenRequest{
		GrantType:    r.Form.Get("grant_type"),
		Code:         r.Form.Get("code"),
		ClientId:     r.Form.Get("client_id"),
		RedirectURI:  r.Form.Get("redirect_uri"),
		CodeVerifier: r.Form.Get("code_verifier"),
		RefreshToken: r.Form.Get("refresh_token"),
		DeviceCode:   r.Form.Get("device_code"),
	}, nil
}

// hashCode is a thin alias around SHA-256 hex; mirrors the algorithm
// the magic-link verifier uses when stamping codeHash.
func hashCode(plain string) string {
	sum := sha256.Sum256([]byte(strings.TrimSpace(plain)))
	return hex.EncodeToString(sum[:])
}

// constantTimeEq compares two strings in constant time so an attacker
// cannot probe the redirect_uri / client_id mismatch path.
func constantTimeEq(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

// verifyPKCE checks a PKCE code_verifier (RFC 7636) against the stored
// challenge. method defaults to "S256" when empty. S256 compares
// base64url(sha256(verifier)) (no padding) to the challenge in constant
// time; "plain" compares the verifier directly. Any other method, or an
// empty verifier, is an error.
//
// errPKCEPlainNotAllowed is its own sentinel so the caller can audit the
// refusal under the reason it actually happened for rather than folding it
// into a generic mismatch.
var errPKCEPlainNotAllowed = errors.New("code_challenge_method=plain is not accepted")

func verifyPKCE(challenge, method, verifier string) error {
	verifier = strings.TrimSpace(verifier)
	if verifier == "" {
		return errors.New("code_verifier required")
	}
	switch strings.TrimSpace(method) {
	case "", "S256":
		// The empty method still means S256 -- RFC 7636 §4.3 makes S256 the
		// default when the parameter is absent, and /authorize requires the
		// parameter be S256 anyway.
		sum := sha256.Sum256([]byte(verifier))
		computed := base64.RawURLEncoding.EncodeToString(sum[:])
		if subtle.ConstantTimeCompare([]byte(computed), []byte(challenge)) != 1 {
			return errors.New("code_verifier does not match code_challenge")
		}
		return nil
	case "plain":
		// REFUSED (memql#4303). `plain` puts the verifier in the challenge,
		// so anyone who can read the authorization request can redeem the
		// code -- it defeats the entire purpose of PKCE while looking, in a
		// log or a config, exactly like PKCE is on. RFC 7636 §7.2 says a
		// server SHOULD reject it; no MemQL client uses it.
		return errPKCEPlainNotAllowed
	default:
		return fmt.Errorf("unsupported code_challenge_method %q", method)
	}
}
