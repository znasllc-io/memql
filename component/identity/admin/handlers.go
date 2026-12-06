package admin

import (
	"net/http"
	"strings"
	"time"

	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/verifier"
	webtempl "github.com/znasllc-io/memql/component/identity/web/templ"
)

// ---------------------------------------------------------------------------
// Auth-establishment handlers (no requireAdmin gate)
// ---------------------------------------------------------------------------

// handleLoginGet renders the paste-token form. The form is the only
// way to seed an admin session in a vanilla browser today; a future
// commit can wire a "Open admin" button on the SPA that POSTs the
// live access token to /admin/establish.
func (s *AdminServer) handleLoginGet(w http.ResponseWriter, r *http.Request) {
	data := webtempl.AdminLoginData{
		Layout: s.layoutData(r, "Admin sign-in", true),
		Flash:  readFlash(r),
	}
	s.render(w, r, "admin/login", webtempl.AdminLogin(data))
}

// handleEstablish accepts a JWT (form field `token` or Authorization
// header), validates it, requires a person's own session
// (identity.IsPersonsOwnSession) with role=owner|admin whose session still
// stands, and sets the admin cookie. On success: redirects to the shell. On
// failure: drops the operator back to /admin/login with an error flash.
//
// The cookie this sets is memql_admin, which every /me/* page and the single
// sign-on probe read, so whatever it is given becomes the browser's sign-in
// on this origin. Hence, in order:
//
//   - The post must come from this origin (below), before the token is read.
//   - The class before the role, for the reason requireAdmin gives: planting
//     a machine credential would hand it the person's pages.
//   - The session must still stand, asked last and through the same function
//     requireAdmin and the /me/* pages ask (identityweb.Server.SessionStanding):
//     a token of a session its person signed out of is refused, and a check
//     that could not be made sets nothing. Until 2026-12-06 this was not asked
//     and such a token was set as the cookie (session_standing_test.go).
//
// # Only from this origin
//
// This route is the one the admin chain's CSRF check skips (server.go), and
// it used to take a token from a post made by any page: one on another site
// could post its author's own admin token and sign the visitor's browser into
// that account (login CSRF). A browser keeps a cookie set by the response to
// a top-level form post even when another site made the post, SameSite=Lax
// included (RFC 6265bis, storage model); a sibling site under the cluster's
// domain -- every deployable is one -- is not cross-site at all.
//
// So the post must be same-origin, which net/http's CrossOriginProtection
// decides from the browser's own headers: Sec-Fetch-Site must say
// same-origin (or none, a navigation the person started), and a browser that
// sends no Sec-Fetch-Site must send an Origin naming this host. Both refuse a
// sibling site, which double-submit could not: a sibling can set a memql_csrf
// cookie of its own for the parent domain. A request with neither header is
// admitted, because no browser posts across origins without saying where from:
// it is a program presenting a token it already holds, which forges nothing.
// The fallback compares Origin with the Host this request was sent to, which
// the front door passes through unchanged; a browser too old for
// Sec-Fetch-Site behind a proxy that rewrote Host would be refused, never
// admitted. Measured before the fix: a post carrying Sec-Fetch-Site:
// cross-site or same-site set the cookie (establish_origin_test.go).
func (s *AdminServer) handleEstablish(w http.ResponseWriter, r *http.Request) {
	if err := http.NewCrossOriginProtection().Check(r); err != nil {
		s.audit(r, identity.AuditEvent{
			Category:      identity.AuditCategoryAdmin,
			Action:        "admin_establish_forbidden",
			Outcome:       identity.AuditOutcomeBlocked,
			FailureReason: "cross_origin_request",
		})
		http.Error(w, "An admin session can be opened only from this server's own sign-in page.", http.StatusForbidden)
		return
	}
	if err := r.ParseForm(); err != nil {
		http.Redirect(w, r, "/admin/login?flash=Form+submission+failed&flash_kind=error", http.StatusSeeOther)
		return
	}
	tok := strings.TrimSpace(r.PostForm.Get("token"))
	if tok == "" {
		// Try the Authorization header for API-style consumers.
		tok = extractAdminToken(r)
	}
	if tok == "" {
		http.Redirect(w, r, "/admin/login?flash=Paste+a+JWT+to+continue&flash_kind=error", http.StatusSeeOther)
		return
	}

	claims, err := s.Issuer.VerifyAccessToken(tok, time.Now().UTC())
	if err != nil {
		s.audit(r, identity.AuditEvent{
			Category:      identity.AuditCategoryAdmin,
			Action:        "admin_establish_failed",
			Outcome:       identity.AuditOutcomeFailure,
			FailureReason: err.Error(),
		})
		http.Redirect(w, r, "/admin/login?flash=Token+is+invalid+or+expired&flash_kind=error", http.StatusSeeOther)
		return
	}
	if !claims.IsPersonsOwnSession() {
		s.audit(r, identity.AuditEvent{
			Category:      identity.AuditCategoryAdmin,
			Action:        "admin_establish_forbidden",
			ActorUserId:   claims.Subject,
			ActorRole:     claims.Role,
			Outcome:       identity.AuditOutcomeBlocked,
			FailureReason: "caller_class_" + strings.TrimSpace(claims.Class),
		})
		http.Redirect(w, r, "/admin/login?flash=Token+is+valid+but+is+not+a+signed-in+session&flash_kind=error", http.StatusSeeOther)
		return
	}
	role := strings.ToLower(strings.TrimSpace(claims.Role))
	if role != "owner" && role != "admin" {
		s.audit(r, identity.AuditEvent{
			Category:      identity.AuditCategoryAdmin,
			Action:        "admin_establish_forbidden",
			ActorUserId:   claims.Subject,
			ActorEmail:    claims.Email,
			ActorRole:     claims.Role,
			Outcome:       identity.AuditOutcomeBlocked,
			FailureReason: "role_not_admin",
		})
		http.Redirect(w, r, "/admin/login?flash=Token+is+valid+but+lacks+admin+role&flash_kind=error", http.StatusSeeOther)
		return
	}
	if err := s.WebServer.SessionStanding(r.Context(), claims); err != nil {
		if verifier.StandingRefused(err) {
			s.audit(r, identity.AuditEvent{
				Category:      identity.AuditCategoryAdmin,
				Action:        "admin_establish_forbidden",
				ActorUserId:   claims.Subject,
				ActorEmail:    claims.Email,
				ActorRole:     claims.Role,
				Outcome:       identity.AuditOutcomeBlocked,
				FailureReason: err.Error(),
			})
			http.Redirect(w, r, "/admin/login?flash=Token+is+valid+but+its+session+has+ended&flash_kind=error", http.StatusSeeOther)
			return
		}
		s.Logger.Warn("admin establish: the session could not be checked", "error", err)
		s.audit(r, identity.AuditEvent{
			Category:      identity.AuditCategoryAdmin,
			Action:        "admin_establish_failed",
			ActorUserId:   claims.Subject,
			ActorEmail:    claims.Email,
			ActorRole:     claims.Role,
			Outcome:       identity.AuditOutcomeFailure,
			FailureReason: sessionCheckUnavailable,
		})
		http.Redirect(w, r, "/admin/login?flash=The+session+could+not+be+checked+just+now.+Try+again+in+a+moment&flash_kind=error", http.StatusSeeOther)
		return
	}

	setAdminCookie(w, tok, s.Cfg.BaseURL)
	s.audit(r, identity.AuditEvent{
		Category:    identity.AuditCategoryAdmin,
		Action:      "admin_established",
		ActorUserId: claims.Subject,
		ActorEmail:  claims.Email,
		ActorRole:   claims.Role,
		Outcome:     identity.AuditOutcomeSuccess,
	})
	http.Redirect(w, r, s.shellHome(), http.StatusSeeOther)
}

// handleLogout clears the admin cookie and bounces to the login page.
func (s *AdminServer) handleLogout(w http.ResponseWriter, r *http.Request) {
	if claims := claimsFromRequestToken(r, s.Issuer); claims != nil {
		s.audit(r, identity.AuditEvent{
			Category:    identity.AuditCategoryAdmin,
			Action:      "admin_logout",
			ActorUserId: claims.Subject,
			ActorEmail:  claims.Email,
			ActorRole:   claims.Role,
			Outcome:     identity.AuditOutcomeSuccess,
		})
	}
	clearAdminCookie(w)
	http.Redirect(w, r, "/admin/login?flash=Signed+out&flash_kind=info", http.StatusSeeOther)
}

// claimsFromRequestToken decodes (without re-validating beyond the
// signature check) the JWT carried by the request. Used by logout to
// name the person in its audit entry; the sign-out itself clears the
// browser's cookie whatever is presented.
//
// Only a person's own session names its person (identity.IsPersonsOwnSession).
// An app session or a badge grant carries that person's id as its subject, and
// recording "admin_logout" against it would put a sign-out the person never
// made in their trail.
//
// It asks no session question, the one verifier here that does not: sign-out
// admits nothing and sets nothing, and a person signing a browser out of a
// session that has already ended is still the person who did it
// (TestEveryAdminRouteThatVerifiesATokenAsksWhetherItsSessionStands names it).
func claimsFromRequestToken(r *http.Request, issuer *identity.JWTIssuer) *identity.AccessTokenClaims {
	tok := extractAdminToken(r)
	if tok == "" || issuer == nil {
		return nil
	}
	claims, err := issuer.VerifyAccessToken(tok, time.Now().UTC())
	if err != nil || !claims.IsPersonsOwnSession() {
		return nil
	}
	return claims
}

// ---------------------------------------------------------------------------
// Root
// ---------------------------------------------------------------------------

// handleRoot answers /admin/ now that the console serves no pages.
//
// Everything it served is in MemQL OS: the dashboard, users, tokens, audit,
// JWKS and settings moved to the portal in memql#3324, Deployments followed in
// memql#3380, and epic memql#4984 retired the portal in turn and moved them
// again -- Users, and Settings' Tokens / Keys / Cluster / AI providers
// sections.
//
// The route survives its pages deliberately. /admin/ is where handleEstablish
// lands an operator after sign-in and where a bookmark points, and a bare 404
// there reads as an outage. 410 Gone is the accurate status -- the resource
// existed, it is deliberately retired, and the reply says where it went --
// where a redirect would not be: the shell is served by the edge, on a
// different origin from this one, so this server cannot name a URL that is
// correct for every deployment.
func (s *AdminServer) handleRoot(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusGone)
	dest := s.shellHome()
	msg := "The server-rendered admin console has been retired.\n\n" +
		"Every surface it served -- users, tokens, audit, JWKS, settings and " +
		"Deployments -- now lives in MemQL OS"
	if dest != "" && dest != "/me" {
		msg += " at " + dest + ".\n"
	} else {
		msg += ".\n"
	}
	_, _ = w.Write([]byte(msg))
}

// shellHome is the post-establish dest (memql#4144). Never /admin/.
func (s *AdminServer) shellHome() string {
	base := ""
	if s != nil {
		base = s.Cfg.BaseURL
	}
	return identity.DefaultPostLoginLanding("", base)
}
