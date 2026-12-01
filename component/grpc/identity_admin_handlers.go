package memql

import (
	"github.com/znasllc-io/memql/component/auth"
	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
	"github.com/znasllc-io/memql/component/identity/adminops"
)

// identity_admin_handlers.go is the stream landing for the identity-admin
// write surface (memql#3324).
//
// This handler is deliberately thin, and the thinness is the security
// property -- the same argument deploy_control_handlers.go makes. It does NOT
// check roles, write audit events, or validate arguments. Every one of those
// lives in component/identity/adminops, so there is exactly one copy of the
// owner/admin rule and exactly one copy of the audit write, and a future
// second transport cannot disagree with this one.
//
// What it DOES do is stamp the session's resolved AccessContext onto the
// context it hands down. That single line is the whole of the auth plumbing:
// adminops.resolveActor reads the same AccessContext the deploy gate reads, so
// the caller the gate sees is the caller the stream interceptor verified. A
// nil access context is left alone on purpose -- the gate then fails closed
// with UNAUTHENTICATED, which is the behaviour we want and NOT something to
// paper over here.

// SetIdentityAdminHandler installs the gated identity-admin service the
// stream dispatches to. Nil leaves the surface answering UNIMPLEMENTED rather
// than pretending it exists.
//
// Mirrors SetDeployControlHandler: it updates both the Server field (picked up
// by the next service construction in Run) and the live service reference (so
// a post-Run install still takes effect).
func (s *Server) SetIdentityAdminHandler(h *adminops.Service) {
	if s == nil {
		return
	}
	s.identityAdminHandler = h
	if s.serviceRef != nil && s.serviceRef.svc != nil {
		s.serviceRef.svc.identityAdminHandler = h
	}
}

// handleIdentityAdmin dispatches one IdentityAdminMsg and returns its reply.
//
// Failures never return a Go error: an error out of a handler tears down the
// multiplexed stream, taking every other in-flight request with it. The gRPC
// status rides inside IdentityAdminResult (error_code / error_message), so a
// caller mapping the code back observes what a unary caller would.
func (s *streamSession) handleIdentityAdmin(envelope *memqlv1.MemqlClientMessage, msg *memqlv1.IdentityAdminMsg) error {
	out := &memqlv1.IdentityAdminResult{RequestId: msg.GetRequestId()}

	svc := s.service.identityAdminHandler
	if svc == nil {
		out.ErrorCode = 12 // UNIMPLEMENTED
		out.ErrorMessage = "identity admin: this node has no identity-admin service wired"
		return s.replyIdentityAdmin(envelope, out)
	}

	ctx := s.stream.Context()
	if ac := s.ensureAccess(ctx); ac != nil {
		ctx = auth.ContextWithAccess(ctx, ac)
	}

	var res adminops.Result
	switch req := msg.GetRequest().(type) {
	case *memqlv1.IdentityAdminMsg_RoleTest:
		s.roleTest(ctx, req.RoleTest, out)
		return s.replyIdentityAdmin(envelope, out)
	case *memqlv1.IdentityAdminMsg_UpdateUserProfile:
		p := req.UpdateUserProfile
		res = svc.UpdateUserProfile(ctx, adminops.UserProfile{
			UserId:      p.GetUserId(),
			DisplayName: p.GetDisplayName(),
			FirstName:   p.GetFirstName(),
			LastName:    p.GetLastName(),
			Phone:       p.GetPhone(),
			PrimaryRole: p.GetPrimaryRole(),
			Gender:      p.GetGender(),
			Birthdate:   p.GetBirthdate(),
		})
	case *memqlv1.IdentityAdminMsg_SetUserRole:
		res = svc.SetUserRole(ctx, req.SetUserRole.GetUserId(), req.SetUserRole.GetRole())
	case *memqlv1.IdentityAdminMsg_SetUserSuspended:
		p := req.SetUserSuspended
		res = svc.SetUserSuspended(ctx, p.GetUserId(), p.GetSuspended(), p.GetReason())
	case *memqlv1.IdentityAdminMsg_ResetSignInPolicy:
		res = svc.ResetSignInPolicy(ctx, req.ResetSignInPolicy.GetUserId())
	case *memqlv1.IdentityAdminMsg_SetUserSharedMailbox:
		p := req.SetUserSharedMailbox
		res = svc.SetUserSharedMailbox(ctx, p.GetUserId(), p.GetShared())
	case *memqlv1.IdentityAdminMsg_RevokeUserToken:
		res = svc.RevokePersonalAccessToken(ctx, req.RevokeUserToken.GetIdentityId())
	case *memqlv1.IdentityAdminMsg_RevokeNodeToken:
		res = svc.RevokeNodeToken(ctx, req.RevokeNodeToken.GetIdentityId())
	case *memqlv1.IdentityAdminMsg_UpdateClusterSettings:
		p := req.UpdateClusterSettings
		res = svc.UpdateClusterSettings(ctx, adminops.ClusterSettings{
			BrandName:                 p.GetBrandName(),
			BrandPrimaryColor:         p.GetBrandPrimaryColor(),
			BrandLogoDataURI:          p.GetBrandLogoDataUri(),
			BrandIconDataURI:          p.GetBrandIconDataUri(),
			RegistrationMode:          p.GetRegistrationMode(),
			RegistrationDomains:       p.GetRegistrationDomains(),
			InternalDomains:           p.GetInternalDomains(),
			InternalDefaultRole:       p.GetInternalDefaultRole(),
			RegisteredClientsJSON:     p.GetRegisteredClientsJson(),
			AccessRequestNotifyEmails: p.GetAccessRequestNotifyEmails(),
			AccessTokenTTLSeconds:     int(p.GetAccessTokenTtlSeconds()),
			RefreshTokenTTLSeconds:    int(p.GetRefreshTokenTtlSeconds()),
			MagicLinkTTLSeconds:       int(p.GetMagicLinkTtlSeconds()),
			InvitationTTLDays:         int(p.GetInvitationTtlDays()),
			RefreshCookieSameSite:     p.GetRefreshCookieSameSite(),
		})
	case *memqlv1.IdentityAdminMsg_IssueEnrolmentLink:
		p := req.IssueEnrolmentLink
		res = svc.IssueEnrolmentLink(ctx, adminops.EnrolmentLink{
			UserId:     p.GetUserId(),
			TTLSeconds: int(p.GetTtlSeconds()),
			// The stream's peer address, not a caller-supplied value: an
			// audit field a caller can set is an audit field a caller can
			// forge.
			SourceIP: extractRequestMeta(ctx).ClientIP,
		})
	case *memqlv1.IdentityAdminMsg_RevokeEnrolmentLink:
		res = svc.RevokeEnrolmentLink(ctx, req.RevokeEnrolmentLink.GetEnrolmentTokenId())
	case *memqlv1.IdentityAdminMsg_RotateRecoveryKey:
		// No SourceIP threaded through: the recovery-key row has no sourceIP
		// field, and the audit event this writes gets the address from the
		// stream's own metadata the same way every other admin event does.
		res = svc.RotateRecoveryKey(ctx, req.RotateRecoveryKey.GetUserId())
	case *memqlv1.IdentityAdminMsg_IssueUserInvitation:
		p := req.IssueUserInvitation
		res = svc.IssueUserInvitation(ctx, adminops.UserInvitation{
			Email:      p.GetEmail(),
			Role:       p.GetRole(),
			TTLSeconds: int(p.GetTtlSeconds()),
			// The groups the recipient joins on acceptance (epic
			// memql#5165, section G). A caller-supplied value, and
			// deliberately so -- unlike SourceIP below, this is a CHOICE the
			// inviter is making, and every id is validated against an active
			// group and against the rank rule before anything is written.
			GroupIds: p.GetGroupIds(),
			// The account the recipient joins and the role it gives them
			// there (client approval, steps 2 and 4): the inviter's CHOICE,
			// like the groups. Whether they may make it is the engine's answer
			// about them in that account, asked by adminops as this caller.
			AccountId:   p.GetAccountId(),
			AccountRole: p.GetAccountRole(),
			// The stream's peer address, not a caller-supplied value, for the
			// reason IssueEnrolmentLink states: an audit field a caller can
			// set is an audit field a caller can forge.
			SourceIP: extractRequestMeta(ctx).ClientIP,
		})
	case *memqlv1.IdentityAdminMsg_RevokeUserInvitation:
		res = svc.RevokeUserInvitation(ctx, req.RevokeUserInvitation.GetInvitationId())
	case *memqlv1.IdentityAdminMsg_ReviewAccessRequest:
		p := req.ReviewAccessRequest
		res = svc.ReviewAccessRequest(ctx, adminops.AccessRequestReview{RequestID: p.GetRequestId(), Decision: p.GetDecision(), Role: p.GetRole(), Note: p.GetNote(),
			// The account and role the approval gives: the reviewer's CHOICE, judged by
			// IssueUserInvitation as this caller (Task E3).
			AccountId: p.GetAccountId(), AccountRole: p.GetAccountRole()})
	case *memqlv1.IdentityAdminMsg_SetOauthClientCorsOrigins:
		p := req.SetOauthClientCorsOrigins
		// The origin list is passed through verbatim. Validation lives in
		// adminops (which quotes the offending entry back at the operator) for
		// the same reason the role gate does: one copy of the rule, so a second
		// transport cannot disagree with this one.
		res = svc.SetOAuthClientCORSOrigins(ctx, p.GetClientId(), p.GetOrigins())
	default:
		out.ErrorCode = adminops.CodeInvalidArgument
		out.ErrorMessage = "identity admin: identity_admin message carries no request"
		return s.replyIdentityAdmin(envelope, out)
	}

	out.Ok = res.OK
	out.ErrorCode = res.Code
	out.ErrorMessage = res.ErrorMessage
	out.AuditEventId = res.AuditEventId
	out.Message = res.Message
	// Set by IssueEnrolmentLink alone; empty everywhere else, including on
	// every refusal. See IdentityAdminResult.enrolment_url in memql.proto for
	// why one field on this reply is allowed to carry a credential.
	out.EnrolmentUrl = res.EnrolmentURL
	// Set by IssueUserInvitation alone; empty everywhere else, refusals
	// included. Same one-time-credential contract EnrolmentUrl carries
	// (memql#4270).
	out.InvitationUrl = res.InvitationURL
	out.RegistrationMode = res.RegistrationMode
	// Whether the invitation email actually left the process, and why not when
	// it did not (memql#4584). Both set by IssueUserInvitation alone. Passed
	// through rather than folded into error_message because the call
	// SUCCEEDED: the invitation is valid and invitation_url admits somebody,
	// so reporting a delivery fault as a call failure would tell a console the
	// opposite of what happened.
	out.InvitationEmailSent = res.InvitationEmailSent
	out.InvitationEmailError = res.InvitationEmailError
	// Set by RotateRecoveryKey alone; empty everywhere else. The one place it
	// rides a NON-ok reply is a rotation that minted and revealed the
	// replacement but failed to retire a predecessor -- see the field comment
	// on adminops.Result for why withholding it there would be worse.
	out.RecoveryKey = res.RecoveryKey

	if s.logger != nil && !res.OK {
		s.logger.Warn("identity admin (streamed) rejected",
			"request_id", msg.GetRequestId(),
			"error_code", res.Code,
			"error_message", res.ErrorMessage,
			"audit_event_id", res.AuditEventId)
	}

	return s.replyIdentityAdmin(envelope, out)
}

func (s *streamSession) replyIdentityAdmin(envelope *memqlv1.MemqlClientMessage, out *memqlv1.IdentityAdminResult) error {
	return s.sendServerMessage(envelope.GetMessageId(), &memqlv1.MemqlServerMessage{
		Payload: &memqlv1.MemqlServerMessage_IdentityAdminResult{IdentityAdminResult: out},
	})
}
