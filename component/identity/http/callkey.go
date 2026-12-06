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
func (s *Server) browserPasskeyActor(w http.ResponseWriter, r *http.Request, allowedOrigins []string) *identity.AccessTokenClaims {
	w.Header().Set("Cache-Control", "no-store")
	if !s.requireSecureRequest(w, r) {
		return nil
	}
	if len(r.Header.Values("Origin")) != 1 || !slices.Contains(allowedOrigins, r.Header.Get("Origin")) {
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
	claims, ok := s.requireBearer(w, r)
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
