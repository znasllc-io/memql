package http

import (
	"bytes"
	"encoding/json"
	"net/http"
	"slices"
	"strconv"
	"time"

	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/callkeylinks"
	"github.com/znasllc-io/memql/component/identity/webauthn"
	"github.com/znasllc-io/memql/component/memql"
)

// An approval is made by the current OS user on the first-party shell. A
// general access token, including one delegated to an app, cannot stand in
// for the browser session or the purpose-bound passkey assertion.
//
// browserPasskeyActor is the person behind an approval that is made in MemQL
// OS and nowhere else: a request a deployable handed over to be approved
// there. It takes a MemQL OS session from a page that is MemQL OS. See
// passkeyActorAt for why the page is asked about as well as the session.
// Test: TestAnApprovalMadeInMemQLOSIsRefusedFromADeployablesPage.
func (s *Server) browserPasskeyActor(w http.ResponseWriter, r *http.Request, allowedOrigins []string) *identity.AccessTokenClaims {
	return s.passkeyActorAt(w, r, allowedOrigins, false)
}

// pagePasskeyActor is the person behind an approval that belongs to the page
// that asks for it: a goal's plan, approved with a passkey from the page the
// goal runs in. For an installed product that page is the product's, signed
// in to its own Work destination, so this is THE ONE PLACE on the identity
// node that takes a session for a deployable. Every other bearer route takes
// a MemQL OS session and no other, which is what stops a deployable's page
// from minting a personal access token, registering a passkey or approving a
// device with the session it holds.
//
// It admits exactly the session for the page's own destination, MemQL OS's
// included: see passkeyActorAt.
//
// Known limit: the proof this approval ends in is keyed by the person and the
// plan, not by the destination. The decision that spends the proof is: it
// reads the run, the goal and the approval under the caller's own session
// (integrations/work decideGoalPlan), so a proof made for a plan of another
// destination cannot be spent from this one.
// Tests: TestAPlanApprovalIsMadeOnTheSessionOfThePageThatAsks,
// TestOnlyThePlanApprovalRoutesTakeADeployablesSession. The list of callers
// is held by TestOnlyThePlanApprovalRoutesVerifyADeployablesToken.
func (s *Server) pagePasskeyActor(w http.ResponseWriter, r *http.Request, allowedOrigins []string) *identity.AccessTokenClaims {
	return s.passkeyActorAt(w, r, allowedOrigins, true)
}

// passkeyActorAt admits the person behind a passkey approval asked for by a
// page, from the session of that page.
//
// THE PAGE IS ASKED ABOUT, NOT ONLY THE SESSION. The request's Origin is the
// page that asks (a browser sets it, and a page cannot forge it), and the
// installation says which Work destination that page is: the same question a
// refresh from that origin is asked (identity.WorkScopeForRefresh), answered
// by the registered callbacks and the site catalog. The session must be the
// one for that destination, exactly:
//
//   - MemQL OS's page presents a MemQL OS session (requireBearer);
//   - a deployable's page, or a product's own front address, presents the
//     session for that deployable and that destination (requireWorkBearer),
//     and only where the approval belongs to the page (deployable). Where it
//     is MemQL OS's alone, such a page is refused whatever it presents;
//   - a page whose destination cannot be decided is refused: a name under
//     the installation's domain that is nobody's, or a deployable with no
//     registered callback, with 403; a catalog that did not answer with 503,
//     which may pass.
//
// The alternative was to verify the token as either kind and act in whatever
// destination it names. A page then runs on any session it holds: MemQL OS's
// session on a deployable's page is exactly what a session from before
// destinations existed is, and the allowed-origin list does not stop it,
// because a product's front address is a general passkey client of the
// installation (identity.Config.PasskeyClientOrigins).
//
// The catalog is asked after the rate limit, so a caller with no session
// cannot make it read faster than the limit allows, and it is not asked at
// all for the platform's own names: MemQL OS's approvals cost no read.
//
// Whether the session still stands is asked here in full, as it always was:
// the browser's own refresh cookie must name the same unrevoked, unexpired
// session, the person must be active, and the token must not be older than
// their last change of role.
// Test: TestAPasskeyApprovalFromAnUndecidedOriginIsRefused.
func (s *Server) passkeyActorAt(w http.ResponseWriter, r *http.Request, allowedOrigins []string, deployable bool) *identity.AccessTokenClaims {
	w.Header().Set("Cache-Control", "no-store")
	if !s.requireSecureRequest(w, r) {
		return nil
	}
	origin := r.Header.Get("Origin")
	if origin == "" || len(r.Header.Values("Origin")) != 1 || !slices.Contains(allowedOrigins, origin) {
		s.writeJSONError(w, http.StatusForbidden, "origin_refused", "Open this request from your signed-in MemQL client.")
		return nil
	}
	if s.Store == nil || s.Issuer == nil {
		s.writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "Identity is unavailable.")
		return nil
	}
	if allowed, after := passkeyLoginLimiter(s).Allow(clientIP(r)); !allowed {
		w.Header().Set("Retry-After", strconv.Itoa(after))
		s.writeJSONError(w, http.StatusTooManyRequests, "rate_limited", "Please try again later.")
		return nil
	}
	destination, _, err := identity.WorkScopeForRefresh(r.Context(), s.Cfg, s.WorkSites, "", origin)
	if err == nil && destination == nil {
		// Unreachable while the origin is not empty; a destination nobody
		// decided is a refusal, never MemQL OS.
		err = identity.ErrWorkHost
	}
	if err != nil {
		if s.workDestinationRefused("passkey_work_destination_refused", "", origin, err) {
			s.writeJSONError(w, http.StatusForbidden, "origin_refused", "Open this request from your signed-in MemQL client.")
		} else {
			s.writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "Could not verify the Work destination.")
		}
		return nil
	}
	var claims *identity.AccessTokenClaims
	var ok bool
	switch {
	case *destination == "":
		claims, ok = s.requireBearer(w, r)
	case deployable:
		claims, ok = s.requireWorkBearer(w, r, *destination)
	default:
		s.writeJSONError(w, http.StatusForbidden, "origin_refused", "Open this request from MemQL OS.")
		return nil
	}
	if !ok {
		return nil
	}
	// A person's own session only (identity.IsPersonsOwnSession, which also
	// refuses a role-test persona), on this browser.
	if !claims.IsPersonsOwnSession() || !s.browserSessionMatches(r.WithContext(memql.ContextWithFreshRead(r.Context())), claims.SessionId, claims.Subject) {
		s.writeJSONError(w, http.StatusForbidden, "session_required", "Sign in to your MemQL account to approve this request.")
		return nil
	}
	user, err := s.Store.LookupUserById(memql.ContextWithFreshRead(r.Context()), claims.Subject)
	if err != nil || user == nil || !user.Active || user.RevocationEpoch != claims.RevocationEpoch {
		s.writeJSONError(w, http.StatusForbidden, "account_unavailable", "Sign in to an active MemQL account.")
		return nil
	}
	return claims
}

func readPasskeyBody(w http.ResponseWriter, r *http.Request, target any) bool {
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxPasskeyLoginBody)).Decode(target); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"message": "The request could not be read."})
		return false
	}
	return true
}

func (s *Server) requirePasskeyCeremony(w http.ResponseWriter) *webauthn.Ceremony {
	c, err := s.webauthnCeremony()
	if err != nil {
		s.writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "The MemQL passkey service is unavailable.")
		return nil
	}
	return c
}

func (s *Server) handleCallkeyBegin(w http.ResponseWriter, r *http.Request) {
	actor := s.browserPasskeyActor(w, r, s.passkeyUIOrigins())
	if actor == nil {
		return
	}
	user := actor.Subject
	c := s.requirePasskeyCeremony(w)
	if c == nil {
		return
	}
	var body struct {
		RequestID string `json:"requestId"`
	}
	if !readPasskeyBody(w, r, &body) {
		return
	}
	ch, h, err := c.BeginCallkeyApproval(body.RequestID, user)
	if err != nil {
		status, code := passkeyLoginErrorCode(err)
		s.writeJSONError(w, status, code, "Start a new request in Callkey.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"challengeId": ch.ChallengeId, "requestOptions": ch.Options, "origin": h.Origin, "action": h.Action, "keyLabel": h.KeyLabel, "accountId": h.KeyID})
}

func (s *Server) handleCallkeyFinish(w http.ResponseWriter, r *http.Request) {
	actor := s.browserPasskeyActor(w, r, s.passkeyUIOrigins())
	if actor == nil {
		return
	}
	user := actor.Subject
	c := s.requirePasskeyCeremony(w)
	if c == nil {
		return
	}
	var body WebAuthnLoginFinishRequest
	if !readPasskeyBody(w, r, &body) {
		return
	}
	store := &webauthn.Store{Engine: s.Store.Engine, Logger: s.Logger}
	ctx := memql.ContextWithFreshRead(r.Context())
	proof, h, err := c.FinishCallkeyApproval(body.ChallengeId, user, bytes.NewReader(body.Credential), func(id string) (*webauthn.Row, error) { return store.LookupByCredentialId(ctx, id) })
	if err != nil {
		status, code := passkeyLoginErrorCode(err)
		s.auditPasskey(r, "callkey_approval_denied", user, "", identity.AuditOutcomeFailure, code, nil)
		s.writeJSONError(w, status, code, "The MemQL passkey could not approve this request. Start again in Callkey.")
		return
	}
	if err := store.RecordAssertion(identity.ContextWithSystemCredentialActor(ctx), &proof.Row, proof.SignCount, proof.BackupState, time.Now().UTC()); err != nil {
		s.writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "The passkey check could not be saved.")
		return
	}
	grant, err := c.IssueCallkeyGrant(h)
	if err != nil {
		s.writeJSONError(w, http.StatusServiceUnavailable, "grant_unavailable", "Start a new request in Callkey.")
		return
	}
	s.auditPasskey(r, "callkey_approval_succeeded", user, proof.Row.ID, identity.AuditOutcomeSuccess, "", map[string]any{"action": h.Action, "siteId": h.SiteID})
	writeJSON(w, http.StatusOK, map[string]string{"grant": grant, "origin": h.Origin})
}

func (s *Server) callkeyLinks(w http.ResponseWriter) *callkeylinks.PlatformLinks {
	if s.Store.DirectDB != nil {
		if db := s.Store.DirectDB(); db != nil {
			return &callkeylinks.PlatformLinks{DB: db}
		}
	}
	s.writeJSONError(w, http.StatusServiceUnavailable, "links_unavailable", "Callkey links are unavailable.")
	return nil
}

func (s *Server) handleCallkeyLinks(w http.ResponseWriter, r *http.Request) {
	actor := s.browserPasskeyActor(w, r, s.passkeyUIOrigins())
	if actor == nil {
		return
	}
	user := actor.Subject
	store := s.callkeyLinks(w)
	if store == nil {
		return
	}
	links, err := store.List(r.Context(), user)
	if err != nil {
		s.writeJSONError(w, http.StatusServiceUnavailable, "links_unavailable", "Callkey links could not be loaded.")
		return
	}
	if links == nil {
		links = []callkeylinks.PlatformLink{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"links": links})
}

func (s *Server) handleCallkeyUnlink(w http.ResponseWriter, r *http.Request) {
	actor := s.browserPasskeyActor(w, r, s.passkeyUIOrigins())
	if actor == nil {
		return
	}
	user := actor.Subject
	store := s.callkeyLinks(w)
	if store == nil {
		return
	}
	var body struct {
		ID string `json:"id"`
	}
	if !readPasskeyBody(w, r, &body) {
		return
	}
	if body.ID == "" || len(body.ID) > 128 {
		s.writeJSONError(w, http.StatusBadRequest, "invalid", "Select a linked Callkey.")
		return
	}
	if err := store.Unlink(r.Context(), user, body.ID); err != nil {
		s.writeJSONError(w, http.StatusServiceUnavailable, "unlink_failed", "The link could not be removed.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]bool{"success": true})
}
