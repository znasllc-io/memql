package abuse

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/znasllc-io/memql/component/identity"
)

// Failure-reason constants — used in audit-event failureReason and in
// the JSON error responses so support / dashboards can correlate.
const (
	FailureRateLimited           = "rate_limited"
	FailureTurnstileFailed       = "turnstile_failed"
	FailureDisposableDomain      = "disposable_domain"
	FailureNoMXRecord            = "no_mx_record"
	FailureRiskThresholdExceeded = "risk_threshold_exceeded"
	// FailureUnreadableBody is a body the stack could not read whole: a read
	// error, more than peekRequestBody bytes, or one peekBody cannot parse
	// (Wrap says why that is refused rather than passed on).
	FailureUnreadableBody = "unreadable_body"
)

// peekRequestBody is the most the stack reads of a body to extract the
// email and the Turnstile token. A longer body is refused
// (FailureUnreadableBody, 413), because the stack judges a body only whole
// (Wrap). 16 KiB is well above any legitimate body for either route.
const peekRequestBody = 16 * 1024

// magicLinkPath is the API issue route, gated since the stack was written.
const magicLinkPath = "/auth/magic-link"

// webLoginPath is the BROWSER issue route, gated since memql#4303.
//
// It was not, and that was the whole hole: the abuse stack is a middleware
// wrapped around one route rather than a property of the issuer, and the web
// form posted straight past it. Turnstile, the disposable-domain blocklist,
// the MX check and the per-IP velocity limit all applied to the JSON API and
// to nothing a person could reach with a browser -- which is the surface a
// human abuser actually uses.
const webLoginPath = "/login"

// Middleware wraps the magic-link handler with the abuse stack.
// Construct once at startup and call Wrap to chain it onto the
// underlying handler.
type Middleware struct {
	Cfg       identity.Config
	Audit     identity.AuditLogger
	Logger    *slog.Logger
	MX        *MXValidator
	Turnstile *TurnstileVerifier
	IPLimiter *IPRateLimiter
	Threshold int

	// SkipPaths lets callers exempt specific request paths from any
	// processing (e.g. health checks). Optional; nil means "process
	// every gated path."
	SkipPaths map[string]struct{}

	// RenderReject replaces the JSON rejection envelope on POST /login, the
	// route that answers a browser (memql#4303): the web form posts HTML and
	// gets HTML back. POST /auth/magic-link keeps the envelope its clients
	// parse whether or not this is set (reject). Nil keeps the envelope on
	// both routes.
	//
	// The hook receives the already-written status and the failure reason so
	// the renderer can decide how much to say. It must write the response.
	RenderReject func(w http.ResponseWriter, r *http.Request, status int, reason string)
}

// magicLinkPeek mirrors the JSON shape POST /auth/magic-link expects.
// We only need email + the Turnstile token here; everything else
// (clientId, redirectURI, etc.) is the downstream handler's concern.
type magicLinkPeek struct {
	Email     string `json:"email"`
	Turnstile string `json:"turnstile,omitempty"`
}

// Wrap returns an http.Handler that runs the abuse stack before
// delegating to next. Only POST /auth/magic-link and POST /login are
// gated (shouldGate); every other request is delegated unchanged. A
// gated request reaches next only when every check passed on its whole
// body.
func (m *Middleware) Wrap(next http.Handler) http.Handler {
	if m == nil || next == nil {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !m.shouldGate(r) {
			next.ServeHTTP(w, r)
			return
		}

		ip := clientIP(r)

		// 1) per-IP rate limit. Cheapest check; bounce immediately
		// when over budget.
		if m.IPLimiter != nil {
			if ok, retryAfter := m.IPLimiter.Allow(ip); !ok {
				w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
				m.reject(w, r, http.StatusTooManyRequests, FailureRateLimited, ip, "", map[string]any{
					"retryAfterSeconds": retryAfter,
				})
				return
			}
		}

		// THE STACK JUDGES A BODY ONLY WHOLE, AND REFUSES ONE IT CANNOT
		// (2026-12-06; unreadable_body_test.go). Every check below keys on
		// the address and the Turnstile token read from this copy of the
		// body, while the handler reads the body again by its own rules: the
		// JSON API decodes the first JSON value and ignores what follows it,
		// and both routes ignore fields they do not use. So a body this copy
		// does not read whole carries an address no check would judge. Such
		// a body used to be passed on unchecked, cut to the limit when it was
		// longer, on the theory that the handler would refuse what the stack
		// could not read. It did not: one stray character after the JSON
		// object, a second object, padding past the limit or a Turnstile
		// field of the wrong type got a link for an address the blocklist
		// refuses (TestTheAbuseChecksJudgeEveryAddressTheJSONAPIIssuesFor in
		// component/identity/http, TestTheAbuseChecksJudgeEveryAddressTheSignInFormIssuesFor
		// in component/identity/web). The routes' callers send none of these.
		// The rate limit above has already counted the request, as it counts
		// every request the stack reads.
		body, err := io.ReadAll(io.LimitReader(r.Body, peekRequestBody+1))
		if err != nil {
			m.logDebug("magic_link_body_read_failed", slog.String("error", err.Error()))
			m.reject(w, r, http.StatusBadRequest, FailureUnreadableBody, ip, "", map[string]any{"cause": "read_failed"})
			return
		}
		if len(body) > peekRequestBody {
			m.reject(w, r, http.StatusRequestEntityTooLarge, FailureUnreadableBody, ip, "", map[string]any{
				"cause":      "too_large",
				"limitBytes": peekRequestBody,
			})
			return
		}
		// The handler reads exactly the bytes the checks judge.
		r.Body = io.NopCloser(bytes.NewReader(body))

		var peek magicLinkPeek
		if len(body) > 0 {
			var perr error
			peek, perr = peekBody(r.Header.Get("Content-Type"), body)
			if perr != nil {
				m.logDebug("magic_link_body_unparseable", slog.String("error", perr.Error()))
				m.reject(w, r, http.StatusBadRequest, FailureUnreadableBody, ip, "", map[string]any{"cause": "unparseable"})
				return
			}
		}

		email := strings.TrimSpace(strings.ToLower(peek.Email))

		// 2) Turnstile verification. Only when a secret is configured.
		var turnstileBorderline bool
		if m.Turnstile != nil && m.Cfg.TurnstileSecret != "" {
			result, err := m.Turnstile.Verify(r.Context(), peek.Turnstile, ip)
			if err != nil {
				// Transport error talking to Cloudflare — fail open
				// (don't block legitimate users on a Cloudflare
				// outage), but record the failure for observability.
				m.logWarn("turnstile_verify_error",
					slog.String("error", err.Error()),
					slog.String("ip", ip),
				)
			} else if !result.OK {
				m.reject(w, r, http.StatusBadRequest, FailureTurnstileFailed, ip, email, map[string]any{
					"errorCodes": result.ErrorCodes,
				})
				return
			} else {
				turnstileBorderline = result.Borderline
			}
		}

		// 3) Disposable-email blocklist (when enabled).
		disposableHit := m.Cfg.DisposableEmailBlocklistEnabled && email != "" && IsDisposable(email)
		if disposableHit {
			m.reject(w, r, http.StatusBadRequest, FailureDisposableDomain, ip, email, nil)
			return
		}

		// 4) MX-record validation (when enabled). Skip for empty
		// email — the handler already enforces presence.
		mxFailed := false
		if m.Cfg.MXValidationEnabled && email != "" && m.MX != nil {
			if !m.MX.HasMX(r.Context(), email) {
				mxFailed = true
				m.reject(w, r, http.StatusBadRequest, FailureNoMXRecord, ip, email, nil)
				return
			}
		}

		// 5) Risk scoring. Bounce when above threshold.
		ipVelocity := 0
		if m.IPLimiter != nil {
			// We don't expose per-IP read on the limiter today;
			// approximate "velocity" with the count of recent buckets.
			// The middleware's calling pattern (one Allow per request)
			// makes the per-IP token deficit a usable proxy in
			// follow-up phases. For now, leave at 0 — disposable + MX
			// + UA already saturate the score on the typical bot.
			ipVelocity = 0
		}
		hourOfDay := time.Now().UTC().Hour()
		scoreResult := Score(ScoreInput{
			Email:               email,
			SourceIP:            ip,
			UserAgent:           r.Header.Get("User-Agent"),
			DisposableHit:       disposableHit, // already returned above, included for completeness
			MXFailed:            mxFailed,
			TurnstileBorderline: turnstileBorderline,
			IPVelocity:          ipVelocity,
			HourOfDay:           hourOfDay,
		})

		threshold := m.Threshold
		if threshold <= 0 {
			threshold = identity.DefaultRiskThreshold
		}
		if scoreResult.Score >= threshold {
			detail := map[string]any{
				"score":     scoreResult.Score,
				"signals":   scoreResult.Signals,
				"threshold": threshold,
			}
			m.reject(w, r, http.StatusBadRequest, FailureRiskThresholdExceeded, ip, email, detail)
			return
		}

		// All checks passed. Hand off to the underlying handler.
		next.ServeHTTP(w, r)
	})
}

// shouldGate returns true when the request is a POST /auth/magic-link
// request that isn't on the SkipPaths list.
func (m *Middleware) shouldGate(r *http.Request) bool {
	if r == nil {
		return false
	}
	if r.Method != http.MethodPost {
		return false
	}
	if r.URL == nil {
		return false
	}
	switch r.URL.Path {
	case magicLinkPath, webLoginPath:
	default:
		return false
	}
	if _, skip := m.SkipPaths[r.URL.Path]; skip {
		return false
	}
	return true
}

// reject writes the standard JSON error envelope, sets a generic 400
// (or whatever status the caller passed), and emits the audit event. On
// POST /login with RenderReject set, the renderer writes the response
// instead. Email may be empty when we couldn't extract it from the body.
func (m *Middleware) reject(
	w http.ResponseWriter,
	r *http.Request,
	status int,
	reason string,
	ip string,
	email string,
	detail map[string]any,
) {
	errorId := generateErrorId()
	if detail == nil {
		detail = map[string]any{}
	}
	detail["errorId"] = errorId
	detail["reason"] = reason

	if m.Audit != nil {
		ev := identity.AuditEvent{
			Category:      identity.AuditCategoryAuth,
			Action:        "magic_link_blocked",
			Outcome:       identity.AuditOutcomeBlocked,
			FailureReason: reason,
			TargetEmail:   email,
			SourceIP:      ip,
			UserAgent:     r.Header.Get("User-Agent"),
			Detail:        detail,
		}
		m.Audit.Log(r.Context(), ev)
	}

	// THE RENDERER IS THE BROWSER ROUTE'S ALONE (2026-12-06;
	// TestTheJSONAPIKeepsItsEnvelopeWhenTheBrowserRendererIsSet). One instance
	// serves both issue routes, and the app sets RenderReject on it for
	// /login (app/integrations_identity.go). Asked whatever the route, it
	// answered POST /auth/magic-link with identity's HTML error page, which
	// none of that API's clients parse.
	if m.RenderReject != nil && r.URL.Path == webLoginPath {
		m.RenderReject(w, r, status, reason)
		return
	}

	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error":   "request_blocked",
		"errorId": errorId,
		"message": "Your request couldn't be processed.",
	})
}

// peekBody extracts the email and Turnstile token from whichever encoding
// the gated route uses.
//
// TWO ENCODINGS, ONE STACK. The JSON API sends a body the middleware has
// always understood; the browser form sends
// application/x-www-form-urlencoded. Gating /login without teaching the peek
// about forms would have looked like it worked -- the per-IP limiter runs
// before the body is read -- while Turnstile, the disposable-domain
// blocklist and the MX check silently saw an empty email and passed
// everything. That is a worse outcome than not gating the route at all,
// because it reads as covered.
func peekBody(contentType string, body []byte) (magicLinkPeek, error) {
	var peek magicLinkPeek
	mediaType := strings.TrimSpace(strings.ToLower(contentType))
	if idx := strings.IndexByte(mediaType, ';'); idx >= 0 {
		mediaType = strings.TrimSpace(mediaType[:idx])
	}
	if mediaType == "application/x-www-form-urlencoded" {
		values, err := url.ParseQuery(string(body))
		if err != nil {
			return peek, err
		}
		peek.Email = values.Get("email")
		// The login form's Turnstile widget posts under the vendor's own
		// field name; the JSON API names it `turnstile`. Accept both so one
		// verifier serves both routes.
		peek.Turnstile = firstNonBlank(values.Get("cf-turnstile-response"), values.Get("turnstile"))
		return peek, nil
	}
	if err := json.Unmarshal(body, &peek); err != nil {
		return peek, err
	}
	return peek, nil
}

func firstNonBlank(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func (m *Middleware) logDebug(msg string, attrs ...any) {
	if m == nil || m.Logger == nil {
		return
	}
	m.Logger.Debug(msg, attrs...)
}

func (m *Middleware) logWarn(msg string, attrs ...any) {
	if m == nil || m.Logger == nil {
		return
	}
	m.Logger.Warn(msg, attrs...)
}

// generateErrorId returns a stable short id callers can reference in
// support tickets. Format: ERR-XXXXXX (6 hex chars). Mirrors the
// helper in component/identity/http/server.go so the abuse rejection
// surface looks identical to the rest of identity.
func generateErrorId() string {
	buf := make([]byte, 3)
	if _, err := rand.Read(buf); err != nil {
		return "ERR-000000"
	}
	return "ERR-" + hex.EncodeToString(buf)
}

// clientIP pulls the originating IP off the request, honoring common
// proxy headers when set. Best-effort — we don't trust the headers
// for security decisions, only for audit metadata + per-IP bucketing.
func clientIP(r *http.Request) string {
	if r == nil {
		return ""
	}
	if v := r.Header.Get("X-Forwarded-For"); v != "" {
		// First entry in the comma-separated list is the original
		// client.
		if i := strings.IndexByte(v, ','); i >= 0 {
			return strings.TrimSpace(v[:i])
		}
		return strings.TrimSpace(v)
	}
	if v := r.Header.Get("X-Real-IP"); v != "" {
		return strings.TrimSpace(v)
	}
	return r.RemoteAddr
}
