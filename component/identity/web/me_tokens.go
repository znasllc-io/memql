package web

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/pat"
	"github.com/znasllc-io/memql/component/identity/verifier"
	webtempl "github.com/znasllc-io/memql/component/identity/web/templ"
)

// PATAdapter is the narrow port the web package uses to drive PAT
// operations from the /me/tokens handlers without importing the full
// pat package surface (which already pulls in the engine). The wiring
// layer satisfies this with a closure around the live *pat.Store.
type PATAdapter interface {
	ListForUser(ctx context.Context, userId string) ([]pat.PATRow, error)
	// ListForSelfPage returns one bounded keyset page of the CALLER's OWN
	// tokens plus the cursor to continue (empty when the set is exhausted).
	// Backs the /me/tokens listing so a user with many tokens gets a bounded
	// first page + a "load more" affordance instead of a silent 50-row
	// truncation (5.10b / epic #1964).
	//
	// No userId parameter (memql#3178): the rows are derived from the actor
	// on ctx, so this page cannot be pointed at somebody else's tokens.
	ListForSelfPage(ctx context.Context, cursor string) ([]pat.PATRow, string, error)
	Create(ctx context.Context, identityId, userId, label, keyHash string) error
	Revoke(ctx context.Context, identityId string) error
	LookupById(ctx context.Context, identityId string) (*pat.PATRow, error)
}

// callerActorCtx returns r's context carrying the SIGNED-IN user as the DSL
// actor, so a self-scoped query's `userId==actor.userId` resolves to them.
//
// This is required, not belt-and-braces (memql#3178). Every identity web route
// is wrapped in identity.SystemActorMiddleware, which stamps a claims map and a
// TokenInfo but NOT an auth.AccessContext -- and `actor.userId` is resolved
// from the AccessContext alone (component/memql resolveActorPath ->
// auth.AccessFromContext). The claims->AccessContext conversion
// (auth.FallbackFromClaims) lives only in the gRPC stream session's
// ensureAccess, which no HTTP route reaches. Without this call the actor
// envelope resolves userId to "" and /me/tokens renders empty for everyone.
//
// requireUser has already VERIFIED the access token that produced claims, so
// the subject here is authenticated, not caller-asserted.
func callerActorCtx(r *http.Request, claims *identity.AccessTokenClaims) context.Context {
	if r == nil {
		return context.Background()
	}
	if claims == nil {
		return r.Context()
	}
	return auth.ContextWithUserActor(r.Context(), claims.Subject)
}

// MeTokens wires the token-management handlers onto the Server. Set
// from app/integrations_identity.go after the pat.Store is built.
type MeTokens struct {
	Adapter PATAdapter
	Issuer  *identity.JWTIssuer
	Audit   identity.AuditLogger
}

// SetMeTokens stashes the PAT-management dependencies. Called once at
// bootstrap. The handlers themselves are registered by Mount when the
// adapter is non-nil; a nil adapter leaves /me/tokens off the route
// table (so binaries that don't have the engine wired won't 404 on a
// half-wired handler).
func (s *Server) SetMeTokens(t *MeTokens) {
	if s == nil {
		return
	}
	s.meTokens = t
}

// meTokensNavLinks is the /me/* nav with API tokens added. Only used
// once the PAT adapter is wired (otherwise the route doesn't mount,
// so the link would 404).
func meTokensNavLinks() []webtempl.NavLink {
	return []webtempl.NavLink{
		{Href: "/me/", Label: "Dashboard"},
		{Href: "/me/settings", Label: "Settings"},
		{Href: "/me/devices", Label: "Devices"},
		{Href: "/me/tokens", Label: "API tokens"},
		{Href: "/me/export", Label: "Export"},
	}
}

// handleMeTokensGet renders the /me/tokens page. The listing is keyset-
// paginated (5.10b / epic #1964): a bounded first page is rendered, and
// when more tokens remain a "Show more" link carries the opaque cursor
// to GET the next page (`/me/tokens?cursor=<token>`). The cursor is read
// back from the engine via ListForSelfPage; an empty next cursor means
// the set is exhausted.
func (s *Server) handleMeTokensGet(w http.ResponseWriter, r *http.Request) {
	claims, err := s.requireUser(w, r)
	if err != nil {
		return
	}
	cursor := strings.TrimSpace(r.URL.Query().Get("cursor"))
	rows, next, err := s.meTokens.Adapter.ListForSelfPage(callerActorCtx(r, claims), cursor)
	if err != nil {
		s.Logger.Warn("me-tokens: list failed", "error", err, "userId", claims.Subject)
	}
	data := webtempl.MeTokensData{
		Layout:     s.LayoutData(r, "API tokens", true, meTokensNavLinks(), nil),
		Tokens:     projectTokens(rows),
		NextCursor: next,
	}
	s.render(w, r, "me/tokens", webtempl.MeTokens(data), data)
}

// handleMeTokensPost mints a new PAT and renders the page with the
// plaintext shown ONCE.
func (s *Server) handleMeTokensPost(w http.ResponseWriter, r *http.Request) {
	claims, err := s.requireUser(w, r)
	if err != nil {
		return
	}
	if err := r.ParseForm(); err != nil {
		s.renderError(w, r, http.StatusBadRequest, "We couldn't read your form submission.")
		return
	}
	label := strings.TrimSpace(r.PostForm.Get("label"))
	if label == "" {
		s.renderError(w, r, http.StatusBadRequest, "Label is required so you can tell your tokens apart.")
		return
	}
	if len(label) > 120 {
		label = label[:120]
	}

	plain, hash, err := pat.Mint()
	if err != nil {
		s.Logger.Error("me-tokens: mint failed", "error", err, "userId", claims.Subject)
		s.renderError(w, r, http.StatusInternalServerError, "We couldn't generate a token. Please try again.")
		return
	}
	id, err := pat.NewId()
	if err != nil {
		s.Logger.Error("me-tokens: id mint failed", "error", err, "userId", claims.Subject)
		s.renderError(w, r, http.StatusInternalServerError, "We couldn't generate a token id. Please try again.")
		return
	}
	if err := s.meTokens.Adapter.Create(r.Context(), id, claims.Subject, label, hash); err != nil {
		s.Logger.Warn("me-tokens: create failed", "error", err, "userId", claims.Subject)
		s.renderError(w, r, http.StatusInternalServerError, "We couldn't save the token. Please try again.")
		return
	}
	s.audit(r, identity.AuditEvent{
		Category:    identity.AuditCategoryAuth,
		Action:      "pat_created",
		ActorUserId: claims.Subject,
		ActorEmail:  claims.Email,
		ActorRole:   claims.Role,
		TargetType:  "identity",
		TargetId:    pat.CanonicalId(id),
		Detail:      map[string]any{"label": label},
		Outcome:     identity.AuditOutcomeSuccess,
	})

	// Re-render the bounded first page (the freshly-minted token sorts
	// to the top under the createdAt-desc ordering, so it's always on it).
	rows, next, _ := s.meTokens.Adapter.ListForSelfPage(callerActorCtx(r, claims), "")

	data := webtempl.MeTokensData{
		Layout:     s.LayoutData(r, "API tokens", true, meTokensNavLinks(), nil),
		Flash:      &webtempl.Flash{Kind: "success", Message: "Token generated. Copy it now — it won't be shown again."},
		NewToken:   plain,
		NewLabel:   label,
		Tokens:     projectTokens(rows),
		NextCursor: next,
	}
	s.render(w, r, "me/tokens", webtempl.MeTokens(data), data)
}

// handleMeTokensRevoke revokes the PAT identified by the form id, but
// only when the caller owns it. Cross-user revocation is admin-only
// (handled by the /admin/tokens/revoke route).
func (s *Server) handleMeTokensRevoke(w http.ResponseWriter, r *http.Request) {
	claims, err := s.requireUser(w, r)
	if err != nil {
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Redirect(w, r, "/me/tokens?flash=Form+submission+failed&flash_kind=error", http.StatusSeeOther)
		return
	}
	id := strings.TrimSpace(r.PostForm.Get("id"))
	if id == "" {
		http.Redirect(w, r, "/me/tokens?flash=Missing+token+id&flash_kind=error", http.StatusSeeOther)
		return
	}
	row, err := s.meTokens.Adapter.LookupById(r.Context(), id)
	if err != nil || row == nil {
		http.Redirect(w, r, "/me/tokens?flash=Token+not+found&flash_kind=error", http.StatusSeeOther)
		return
	}
	if row.UserId != claims.Subject {
		s.audit(r, identity.AuditEvent{
			Category:      identity.AuditCategoryAuth,
			Action:        "pat_revoke_blocked",
			ActorUserId:   claims.Subject,
			ActorEmail:    claims.Email,
			TargetType:    "identity",
			TargetId:      row.ID,
			Outcome:       identity.AuditOutcomeBlocked,
			FailureReason: "not_owner",
		})
		http.Redirect(w, r, "/me/tokens?flash=Not+authorized+to+revoke+that+token&flash_kind=error", http.StatusSeeOther)
		return
	}
	if err := s.meTokens.Adapter.Revoke(r.Context(), id); err != nil {
		s.Logger.Warn("me-tokens: revoke failed", "error", err, "id", id)
		http.Redirect(w, r, "/me/tokens?flash=Revoke+failed&flash_kind=error", http.StatusSeeOther)
		return
	}
	s.audit(r, identity.AuditEvent{
		Category:    identity.AuditCategoryAuth,
		Action:      "pat_revoked",
		ActorUserId: claims.Subject,
		ActorEmail:  claims.Email,
		ActorRole:   claims.Role,
		TargetType:  "identity",
		TargetId:    row.ID,
		Detail:      map[string]any{"label": row.Label},
		Outcome:     identity.AuditOutcomeSuccess,
	})
	http.Redirect(w, r, "/me/tokens?flash=Token+revoked&flash_kind=success", http.StatusSeeOther)
}

// requireUser pulls a JWT off the request (Authorization: Bearer or
// the memql_admin cookie -- same cookie name as admin since both
// flows live on the same origin) and returns the validated claims.
//
// On no-token / invalid-token: redirects browsers to /login and parks a
// first-party post-login cookie so the magic-link finish lands back on
// THIS page. return_to alone cannot do that -- /me/* paths are not
// registered OAuth redirect URIs, so the magic-link flow classifies the
// sign-in as an admin session and DefaultPostLoginLanding sends the
// browser to the OS shell. That is the broken passkey-registration
// handoff: the OS setup widget flashes, then the OS sign-in form, and
// /me/devices (where the ceremony lives) is never reached. Same seam
// bounceToLoginForDevice uses for /device (memql#3410).
//
// The PAT page's CSRF surface is the form-only POST handlers; we don't
// accept JSON XHR here.
func (s *Server) requireUser(w http.ResponseWriter, r *http.Request) (*identity.AccessTokenClaims, error) {
	issuer := s.userIssuer()
	if issuer == nil {
		s.renderError(w, r, http.StatusServiceUnavailable, "Account management is temporarily unavailable.")
		return nil, errors.New("no issuer wired for the /me/* surface")
	}
	raw := extractUserToken(r)
	if raw == "" {
		s.bounceToLoginForMe(w, r, "", "")
		return nil, errors.New("no token")
	}
	claims, err := issuer.VerifyAccessToken(raw, time.Now().UTC())
	if err != nil {
		s.bounceToLoginForMe(w, r, "Your session expired", "error")
		return nil, err
	}
	// A SESSION THAT NO LONGER STANDS IS NOT A VALID ONE, even though its JWT
	// still verifies (memql#4306).
	//
	// Signature and expiry say the token was minted and has not aged out.
	// Neither says the person holding it has since pressed "sign out
	// everywhere", lost the role the token was minted with, or been
	// deactivated -- those facts live on the session row and the person's
	// row, which is why SessionStanding reads them. Without this check, "sign
	// out everywhere" would leave every /me/* page working for the rest of
	// the access token's life, which is precisely the reassurance somebody
	// reaches for it to get.
	//
	// Two reads by id per /me/* page load, on a handful of self-service
	// pages. It is the same decision every other node makes about the same
	// token (component/identity/verifier/standing.go); this is the identity
	// node's own cookie surface making it.
	if err := s.SessionStanding(r.Context(), claims); err != nil {
		if verifier.StandingRefused(err) {
			// A token older than the person's last change of role is not a
			// session somebody signed out of; say what did happen.
			flash := "That session was signed out"
			switch {
			case errors.Is(err, verifier.ErrTokenSuperseded):
				flash = "Your access changed. Sign in again to continue."
			case errors.Is(err, identity.ErrNotAPersonsSession):
				// Not a session at all (an app session, a badge grant, a
				// machine credential): nothing was signed out, so the page
				// says nothing about one and bounces as it does for a
				// visitor with no token. The person's own cookie, if it
				// rode along, is left alone.
				flash = ""
			}
			kind := "error"
			if flash == "" {
				kind = ""
			}
			s.bounceToLoginForMe(w, r, flash, kind)
			return nil, err
		}
		// The rows could not be read. Not a sign-out: the cookie is left
		// alone and the page says so, and a reload works once they can be
		// read. Serving the page on the JWT alone is what this used to do,
		// which let a revoked session back in whenever the read failed.
		s.renderError(w, r, http.StatusServiceUnavailable, "We couldn't check your session just now. Please try again in a moment.")
		return nil, err
	}
	return claims, nil
}

// bounceToLoginForMe sends a signed-out /me/* visitor through magic-link
// login and arranges for them to come back here.
//
// A GET can be resumed exactly; the destination is the request path (plus
// query when present) so a flash or cursor on the original URL survives the
// round trip the same way /device keeps its user_code.
func (s *Server) bounceToLoginForMe(w http.ResponseWriter, r *http.Request, flash, flashKind string) {
	dest := "/"
	if r != nil && r.URL != nil {
		dest = r.URL.Path
		if dest == "" {
			dest = "/"
		}
		if q := r.URL.RawQuery; q != "" {
			dest = dest + "?" + q
		}
	}
	identity.SetPostLoginRedirect(w, dest, s.cookieSecure())
	target := "/login?return_to=" + url.QueryEscape(dest)
	if flash != "" {
		target += "&flash=" + url.QueryEscape(flash)
		if flashKind != "" {
			target += "&flash_kind=" + url.QueryEscape(flashKind)
		}
	}
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// SessionStanding asks, about a token this node verified itself, the question
// every other node asks about the same token: is its session unrevoked, its
// person active, and its counter not behind the person's row
// (verifier.SessionStanding). Nil means it stands.
//
// # It reads the session by the token's `sid`
//
// It was sessionRevoked(bearer), which hashed the bearer and looked the row
// up by tokenHash. The row holds the hash of the session's FIRST access token
// and a refresh never rewrites it, so that found the row for the cookie
// stamped at sign-in and for nothing else: every /me/* call carrying a
// REFRESHED bearer (which is what the page's own script sends) matched no
// row, and a miss counted as "not revoked". `sid` is the row's id and is in
// every token of the session.
//
// # What each answer does
//
// A refusal (verifier.StandingRefused) means the session is over for this
// caller. Any other error means the rows could not be read, and the callers
// treat that as neither: nobody is signed out and nobody is let in.
//
//   - It used to fail OPEN on a read error and on a missing row, reasoning
//     that a database blip must not sign everybody out of their own settings
//     page. The second half of that is still honoured -- a failed read
//     touches no cookie. The first half was the hole: failing open means the
//     check stops existing exactly when the database is slow.
//   - A token with no session row is refused. Every session this service
//     mints writes its row before the token leaves (createSessionRow), so a
//     missing row is a session that cannot be shown not to be revoked.
//
// # It admits a person's own session and nothing else
//
// Every page that calls this acts for the person the token names: it mints
// a personal access token, registers or revokes a passkey, ends sessions,
// changes the sign-in policy, approves another device's sign-in, or hands a
// relying party a single sign-on code. So a token of any other class is
// refused with identity.ErrNotAPersonsSession before a row is read -- an app
// session, a badge grant, a service account, a node, and any class nobody
// has defined yet (identity.IsPersonsOwnSession, which says why an empty class
// is a person's). The refusal satisfies verifier.StandingRefused, so every
// caller treats it as it treats a revoked session: requireUser and the device
// page bounce to sign-in without touching the person's cookie, and the two
// probes (optionalUser, sessionClaims) report nobody signed in.
//
// This used to let every other class through as "no row to read", which is
// what the other nodes do -- but there each class is pinned to its own
// surfaces before this question is asked, and here nothing is. Measured on
// main before the fix: an app session token minted a personal access token
// on POST /me/tokens, approved a device on /device and got a single sign-on
// code (person_session_class_test.go).
//
// # The admin gate asks it too
//
// It is exported for component/identity/admin, whose gate and
// /admin/establish ask it about every token they would admit. Establish sets
// the token as memql_admin, the cookie these pages and the single sign-on
// probe read, so the two packages must give the same answer about one token;
// asking the one function is how they do. Until 2026-12-06 the admin package
// did not ask, and a session its person had signed out of could be set as
// that cookie again for the rest of its token's life
// (component/identity/admin/session_standing_test.go).
func (s *Server) SessionStanding(ctx context.Context, claims *identity.AccessTokenClaims) error {
	if claims == nil {
		return verifier.ErrSessionUnknown
	}
	if !claims.IsPersonsOwnSession() {
		return identity.ErrNotAPersonsSession
	}
	if s == nil || s.Store == nil {
		return &verifier.StandingUnavailableError{Err: errors.New("no identity store wired")}
	}
	return verifier.SessionStanding{Source: s.Store}.Check(ctx, verifier.SessionCredential{
		UserId:          claims.Subject,
		SessionId:       claims.SessionId,
		RevocationEpoch: claims.RevocationEpoch,
	})
}

// extractUserToken accepts a token from (in priority order):
//  1. Authorization: Bearer header.
//  2. memql_admin cookie (re-used because there's no separate user
//     cookie today; admin and signed-in user both ride the same JWT
//     under the same cookie name).
func extractUserToken(r *http.Request) string {
	if v := r.Header.Get("Authorization"); v != "" {
		parts := strings.Fields(v)
		if len(parts) == 2 && strings.EqualFold(parts[0], "Bearer") {
			return strings.TrimSpace(parts[1])
		}
	}
	if c, err := r.Cookie("memql_admin"); err == nil {
		return strings.TrimSpace(c.Value)
	}
	return ""
}

// userIssuer returns the JWT issuer the /me/* pages verify sessions
// with. It is the same issuer either way -- the two structs are wired
// from one `svc.Issuer()` at bootstrap -- but a binary may wire only
// one of them, and a page must not be unreachable because a SIBLING
// page's dependency is missing (memql#3409).
func (s *Server) userIssuer() *identity.JWTIssuer {
	if s == nil {
		return nil
	}
	if s.meTokens != nil && s.meTokens.Issuer != nil {
		return s.meTokens.Issuer
	}
	if s.mePasskeys != nil && s.mePasskeys.Issuer != nil {
		return s.mePasskeys.Issuer
	}
	return nil
}

// auditLogger resolves the AuditLogger from whichever /me/* dependency
// is wired, for the same reason userIssuer does.
func (s *Server) auditLogger() identity.AuditLogger {
	if s == nil {
		return nil
	}
	if s.meTokens != nil && s.meTokens.Audit != nil {
		return s.meTokens.Audit
	}
	if s.mePasskeys != nil && s.mePasskeys.Audit != nil {
		return s.mePasskeys.Audit
	}
	return nil
}

// audit forwards an event to the configured AuditLogger, attaching
// request metadata. Safe to call when no logger is wired.
func (s *Server) audit(r *http.Request, ev identity.AuditEvent) {
	logger := s.auditLogger()
	if logger == nil {
		return
	}
	if r != nil {
		if ev.SourceIP == "" {
			ev.SourceIP = clientIP(r)
		}
		if ev.UserAgent == "" {
			ev.UserAgent = r.Header.Get("User-Agent")
		}
	}
	logger.Log(r.Context(), ev)
}

func projectTokens(rows []pat.PATRow) []webtempl.MeTokenRow {
	out := make([]webtempl.MeTokenRow, 0, len(rows))
	for _, r := range rows {
		v := webtempl.MeTokenRow{
			ID:     r.ID,
			Label:  r.Label,
			Active: r.Active,
		}
		if !r.LastUsedAt.IsZero() {
			v.LastUsedAt = r.LastUsedAt.UTC().Format(time.RFC3339)
		}
		if !r.CreatedAt.IsZero() {
			v.CreatedAt = r.CreatedAt.UTC().Format(time.RFC3339)
		}
		out = append(out, v)
	}
	return out
}
