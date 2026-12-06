package http

import (
	"encoding/json"
	"errors"
	"log/slog"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/znasllc-io/memql/component/identity/magiclink"
)

// magicLinkRequest is the JSON body POST /auth/magic-link expects, typed
// application/json (bodyIsJSON).
// Mirrors the OAuth code flow: the browser application sends its
// clientId + redirectURI + state up front so the issuer can stamp the
// context onto the magic-link row and the verifier knows where to
// redirect after consume.
type magicLinkRequest struct {
	Email               string `json:"email"`
	ClientId            string `json:"clientId"`
	RedirectURI         string `json:"redirectURI"`
	State               string `json:"state,omitempty"`
	CodeChallenge       string `json:"codeChallenge,omitempty"`
	CodeChallengeMethod string `json:"codeChallengeMethod,omitempty"`
	InvitationId        string `json:"invitationId,omitempty"`
}

// magicLinkResponse is intentionally bland: it tells the caller "we
// accepted the request" without leaking whether the email is known
// (timing-safe answer regardless of registration state).
type magicLinkResponse struct {
	Status string `json:"status"`
	Action string `json:"action,omitempty"` // "magic_link_sent" or "access_request_created"
	// RequestId names the magic-link row a caller can poll at
	// GET /auth/magic-link/status (memql#4302). Not a credential -- the
	// memql_ml cookie set alongside it is -- and empty on every path that
	// minted no row, so its presence is also the caller's signal that a
	// link was actually sent.
	RequestId string `json:"requestId,omitempty"`
}

// magicLinkCookieName / magicLinkCookiePath mirror the constants in
// component/identity/web. Duplicated rather than imported for the reason
// adminCookieName is (complete.go): web already depends on this package's
// middleware, and one cookie name is not worth a cycle. The pair is pinned
// by a test so the two copies cannot drift.
const (
	magicLinkCookieName = "memql_ml"
	magicLinkCookiePath = "/auth"
)

// setMagicLinkCookie writes the device-binding nonce.
//
// SameSite=Lax, because a mail client opens the link as a TOP-LEVEL
// navigation and Lax is exactly the mode that sends a cookie on one. Strict
// would drop it and turn every same-device click into a cross-device
// approval.
func (s *Server) setMagicLinkCookie(w http.ResponseWriter, nonce string, ttl time.Duration) {
	if w == nil || strings.TrimSpace(nonce) == "" {
		return
	}
	maxAge := int(ttl / time.Second)
	if maxAge <= 0 {
		maxAge = int((10 * time.Minute) / time.Second)
	}
	http.SetCookie(w, &http.Cookie{
		Name:     magicLinkCookieName,
		Value:    nonce,
		Path:     magicLinkCookiePath,
		MaxAge:   maxAge,
		HttpOnly: true,
		Secure:   strings.HasPrefix(strings.ToLower(s.Cfg.BaseURL), "https://"),
		SameSite: http.SameSiteLaxMode,
	})
}

// bindingLifetime is how long the cookie should live: until the ROW expires,
// taken from the issuer's own answer rather than re-read from config. See the
// web package's twin for why two reads of one TTL is the wrong shape.
func (s *Server) bindingLifetime(res magiclink.IssueResult) time.Duration {
	if !res.ExpiresAt.IsZero() {
		if d := time.Until(res.ExpiresAt); d > 0 {
			return d
		}
	}
	return s.magicLinkTTL()
}

// magicLinkTTL is the configured link lifetime, the fallback above.
func (s *Server) magicLinkTTL() time.Duration {
	if s != nil && s.Cfg.MagicLinkTTL > 0 {
		return s.Cfg.MagicLinkTTL
	}
	return 10 * time.Minute
}

// ONLY A BODY TYPED application/json IS READ (2026-12-06;
// magic_link_foreign_origin_test.go).
//
// A browser sends a POST to another origin without asking first (no CORS
// preflight) only when the body is typed text/plain,
// application/x-www-form-urlencoded or multipart/form-data, or not typed at all
// (an untyped Blob); a form can post nothing else. This handler read any of
// those as JSON, so a page on any site could post its author's own address
// here from a visitor's browser, by script or by a form posted with
// enctype="text/plain" whose one field spells a JSON object, and identity bound
// a link for the author's account to that browser: the first half of a login
// CSRF. Measured before this check: each of those shapes issued a link and set
// memql_ml. The browser keeps that SameSite=Lax cookie from a top-level form
// post on any site and from a script on a deployable under the cluster's domain.
//
// Requiring the type leaves a page elsewhere one way to send JSON: a request
// that asks first, which cors() answers only for an origin on identity's CORS
// allowlist (TestOnlyTheAllowlistPassesTheJSONAPIPreflight). A program is not
// held by CORS and only has to type its body; every caller found does
// (memql-project's web client; nothing in this repository calls the route).
// The alternative was an Origin check like the one on identity's pages
// (web/origin.go). It does not fit here: those pages admit only identity's own
// origin and MemQL OS, while this route's browser callers are other origins on
// the allowlist, so the check would repeat the allowlist, granted rows
// included, that the preflight already applies.
//
// The refusal is answered through cors(), so an allowlisted client that sends
// the wrong type gets the CORS headers it needs to read it. A missing or
// unparseable type is refused; capitals and parameters such as a charset are
// not (mime.ParseMediaType lowercases the type and returns parameters apart
// from it). Nothing is written and no cookie is set for a refused request.
//
// THE CHECK RUNS BEFORE THE ANTI-ABUSE STACK (2026-12-06; Mount in server.go,
// TestARequestRefusedForItsTypeSpendsNoSignInBudget). That stack gives each IP
// address a few links an hour and counts a request before it reads anything
// else, so behind it every refused request spent one: a page could have its
// visitors' browsers spend their addresses' budgets, and the visitors, with
// everybody else behind the same address, got no link until it refilled. A
// request refused here asks for nothing, so there is nothing for the budget to
// count. POST /login's origin check runs before the stack for the same reason
// (component/identity/web/server.go).
func bodyIsJSON(r *http.Request) bool {
	mediaType, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	return err == nil && mediaType == "application/json"
}

// requireJSONBody passes next a request whose body is typed application/json
// and refuses every other (bodyIsJSON, above).
func (s *Server) requireJSONBody(next http.Handler) http.Handler {
	refuse := s.cors(func(w http.ResponseWriter, r *http.Request) {
		if s.Logger != nil {
			s.Logger.Warn("identity-http: refusing a magic-link request whose body is not typed application/json",
				slog.String("contentType", r.Header.Get("Content-Type")),
				slog.String("origin", r.Header.Get("Origin")),
				slog.String("secFetchSite", r.Header.Get("Sec-Fetch-Site")),
				slog.String("remote", clientIP(r)),
			)
		}
		s.writeJSONError(w, http.StatusUnsupportedMediaType, "unsupported_media_type",
			"request body must be application/json")
	})
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !bodyIsJSON(r) {
			refuse(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// handleMagicLink issues a link. Mount puts requireJSONBody in front of it, so
// every body it reads is typed application/json.
func (s *Server) handleMagicLink(w http.ResponseWriter, r *http.Request) {
	var body magicLinkRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		s.writeJSONError(w, http.StatusBadRequest, "invalid_request", "request body must be JSON")
		return
	}
	body.Email = strings.TrimSpace(strings.ToLower(body.Email))
	if body.Email == "" || body.ClientId == "" || body.RedirectURI == "" {
		s.writeJSONError(w, http.StatusBadRequest, "missing_field", "email, clientId, and redirectURI are required")
		return
	}

	in := magiclink.IssueInput{
		Email:               body.Email,
		ClientId:            body.ClientId,
		RedirectURI:         body.RedirectURI,
		State:               body.State,
		CodeChallenge:       body.CodeChallenge,
		CodeChallengeMethod: body.CodeChallengeMethod,
		InvitationId:        body.InvitationId,
		SourceIP:            clientIP(r),
		UserAgent:           r.Header.Get("User-Agent"),
	}

	res, err := s.MLIssuer.Issue(r.Context(), in)
	switch {
	case err == nil:
		// BIND THE LINK TO THIS CALLER (memql#4302). The cookie is the only
		// thing that can later COMPLETE the link, so a browser-driven caller
		// of this endpoint gets the same device binding the web /login path
		// gets. A non-browser caller drops the Set-Cookie header and ends up
		// with a link that can be approved from anywhere and completed
		// nowhere -- the safe direction to degrade in, and the honest one:
		// there is no device for a session to land on.
		s.setMagicLinkCookie(w, res.BindingNonce, s.bindingLifetime(res))
		writeJSON(w, http.StatusOK, magicLinkResponse{
			Status:    "ok",
			Action:    "magic_link_sent",
			RequestId: res.RequestId,
		})
		return

	case errors.Is(err, magiclink.ErrAccessRequestPath):
		// Waitlist mode — we recorded an access request but did not
		// send a magic link. The frontend renders a "thanks, an admin
		// will review" message.
		writeJSON(w, http.StatusOK, magicLinkResponse{Status: "ok", Action: "access_request_created"})
		return

	case errors.Is(err, magiclink.ErrEmailNotAllowed):
		// Don't leak whether the email is known. Respond 200 with the
		// same shape as a successful issue; the operator's audit log
		// captures the actual block reason.
		writeJSON(w, http.StatusOK, magicLinkResponse{Status: "ok", Action: "magic_link_sent"})
		return

	case errors.Is(err, magiclink.ErrUnknownClient), errors.Is(err, magiclink.ErrRedirectMismatch):
		s.writeJSONError(w, http.StatusBadRequest, "invalid_client", "clientId or redirectURI is not registered")
		return

	case errors.Is(err, magiclink.ErrClusterNotBootstrapped):
		// 423 Locked + a stable error code so SPAs can surface a
		// "this cluster hasn't been set up yet" message and direct
		// the operator to /setup.
		s.writeJSONError(w, http.StatusLocked, "cluster_not_bootstrapped",
			"This cluster has not completed first-run setup. The operator must finish /setup before sign-in is available.")
		return

	default:
		eid := generateErrorId()
		if s.Logger != nil {
			s.Logger.Error("magic_link_handler_failed",
				slog.String("error_id", eid),
				slog.String("error", err.Error()))
		}
		s.writeJSONError(w, http.StatusInternalServerError, "internal_error", "magic link request failed; reference "+eid)
		return
	}
}

// writeJSON serializes v as JSON and writes it with the given status.
// Errors during encoding are logged at warn level — the response is
// already partially written so we cannot recover.
func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// writeJSONError standardizes the error envelope across handlers.
// Adds an errorId so support / debugging can correlate user reports
// with server logs.
func (s *Server) writeJSONError(w http.ResponseWriter, status int, code, message string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error":   code,
		"message": message,
		"errorId": generateErrorId(),
	})
}
