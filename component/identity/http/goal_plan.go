package http

import (
	"bytes"

	"errors"
	"net/http"
	"time"

	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/goalproof"
	"github.com/znasllc-io/memql/component/identity/webauthn"
	"github.com/znasllc-io/memql/component/memql"
)

func (s *Server) handleGoalPlanReview(w http.ResponseWriter, r *http.Request) {
	s.goalPlanReview(w, r, false)
}

func (s *Server) handleGoalPlanBegin(w http.ResponseWriter, r *http.Request) {
	s.goalPlanReview(w, r, true)
}

func (s *Server) goalPlanReview(w http.ResponseWriter, r *http.Request, begin bool) {
	actor := s.browserPasskeyActor(w, r, append(s.passkeyUIOrigins(), s.Cfg.PlanFrameOrigins...))
	if actor == nil {
		return
	}
	var body struct {
		ApprovalID   string `json:"approvalId"`
		ArtifactHash string `json:"artifactHash"`
		Acknowledged bool   `json:"acknowledged"`
	}
	if !readPasskeyBody(w, r, &body) {
		return
	}
	intent, err := goalproof.NewIntent(actor.Subject, body.ApprovalID, body.ArtifactHash, body.Acknowledged)
	if err != nil {
		s.writeJSONError(w, http.StatusBadRequest, "invalid_plan", "Select a goal plan to approve.")
		return
	}
	plan, ok := s.currentGoalPlan(w, r, intent, begin)
	if !ok {
		return
	}
	if !begin {
		writeJSON(w, http.StatusOK, map[string]any{"approvalId": intent.ApprovalID, "artifactHash": intent.ArtifactHash, "plan": plan.Plan, "needsAcknowledgement": plan.NeedsAcknowledgement})
		return
	}
	c := s.requirePasskeyCeremony(w)
	if c == nil {
		return
	}
	ch, err := c.BeginGoalPlanApprovalFrom(intent, actor.SessionId, r.Header.Get("Origin"))
	if err != nil {
		s.writeJSONError(w, http.StatusServiceUnavailable, "challenge_unavailable", "The passkey challenge could not be issued.")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"challengeId": ch.ChallengeId, "requestOptions": ch.Options, "expiresAt": ch.ExpiresAt, "approvalId": intent.ApprovalID, "artifactHash": intent.ArtifactHash, "acknowledged": intent.Acknowledged, "plan": plan.Plan, "needsAcknowledgement": plan.NeedsAcknowledgement})
}

func (s *Server) currentGoalPlan(w http.ResponseWriter, r *http.Request, intent goalproof.Intent, requireAcknowledgement bool) (*goalproof.CurrentReview, bool) {
	if s.Store.DirectDB == nil {
		s.writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "Goal authorization storage is unavailable.")
		return nil, false
	}
	plan, err := goalproof.Review(r.Context(), s.Store.DirectDB(), intent, requireAcknowledgement)
	if errors.Is(err, goalproof.ErrInvalid) || errors.Is(err, goalproof.ErrAcknowledgement) {
		s.writeJSONError(w, http.StatusConflict, "plan_review_required", err.Error())
		return nil, false
	}
	if err != nil {
		s.writeJSONError(w, http.StatusServiceUnavailable, "plan_unavailable", "The current goal plan could not be read.")
		return nil, false
	}
	return plan, true
}

func (s *Server) handleGoalPlanFinish(w http.ResponseWriter, r *http.Request) {
	actor := s.browserPasskeyActor(w, r, append(s.passkeyUIOrigins(), s.Cfg.PlanFrameOrigins...))
	if actor == nil {
		return
	}
	var body WebAuthnLoginFinishRequest
	if !readPasskeyBody(w, r, &body) {
		return
	}
	c := s.requirePasskeyCeremony(w)
	if c == nil {
		return
	}
	store := &webauthn.Store{Engine: s.Store.Engine, Logger: s.Logger}
	ctx := memql.ContextWithFreshRead(r.Context())
	assertion, intent, err := c.FinishGoalPlanApprovalFrom(body.ChallengeId, actor.Subject, actor.SessionId, r.Header.Get("Origin"), bytes.NewReader(body.Credential), func(id string) (*webauthn.Row, error) { return store.LookupByCredentialId(ctx, id) })
	if err != nil {
		status, code := passkeyLoginErrorCode(err)
		s.auditPasskey(r, "goal_plan_approval_denied", actor.Subject, "", identity.AuditOutcomeFailure, code, nil)
		s.writeJSONError(w, status, code, "The passkey could not approve this goal plan. Review the plan and try again.")
		return
	}
	if _, ok := s.currentGoalPlan(w, r, intent, true); !ok {
		return
	}
	if err := store.RecordAssertion(identity.ContextWithSystemCredentialActor(ctx), &assertion.Row, assertion.SignCount, assertion.BackupState, time.Now().UTC()); err != nil {
		s.writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "The passkey check could not be saved.")
		return
	}
	proof, err := goalproof.Issue(ctx, s.Store.DirectDB(), intent)
	if err != nil {
		s.writeJSONError(w, http.StatusServiceUnavailable, "unavailable", "Goal authorization could not be saved.")
		return
	}
	s.auditPasskey(r, "goal_plan_passkey_verified", actor.Subject, assertion.Row.ID, identity.AuditOutcomeSuccess, "", map[string]any{"approvalId": intent.ApprovalID, "artifactHash": intent.ArtifactHash})
	writeJSON(w, http.StatusOK, map[string]string{"proof": proof})
}
