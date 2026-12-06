package calls

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"time"

	callrules "github.com/znasllc-io/memql/component/calls"
)

func (s *Service) privateAgentWatchAllowed(ctx context.Context, site callrules.SiteRef, d *delegationRow, saved *privateRoomRow, config callrules.CallConfiguration) error {
	if !slices.Contains(d.State.Request.PrivateRoomIDs, saved.ID) {
		return callrules.ErrNotFound
	}
	cameraApproved := false
	for _, cameraID := range saved.State.Cameras {
		cameraApproved = cameraApproved || slices.Contains(d.State.Request.ResourceIDs, cameraID)
	}
	if !config.Resources || !cameraApproved || !slices.Contains(d.State.Request.Scopes, "frames") || !callrules.CameraWatchShape(d.State.Request) {
		return accountRefusal("frames_not_approved")
	}
	policy, err := s.store.PolicyFor(ctx, site.OwnerUserID, site.AccountID, site.SiteID)
	if err != nil {
		return err
	}
	if !policy.PrivateRooms {
		return privateRoomsDisabled()
	}
	if !policy.CameraWatch {
		return accountRefusal("camera_watch_disabled")
	}
	return nil
}

func (s *Service) privateAgentQuote(ctx context.Context, site callrules.SiteRef, d *delegationRow, pepper []byte, privateRoomID string) (*callrules.CallQuote, error) {
	if !slices.Contains(d.State.Request.Scopes, "host") {
		return nil, accountRefusal("delegation_scope")
	}
	saved, config, err := s.privateVisitConfiguration(ctx, site, d.KeyID, privateRoomID)
	if err != nil {
		return nil, err
	}
	if err := s.privateAgentWatchAllowed(ctx, site, d, saved, config); err != nil {
		return nil, err
	}
	if config.ParticipantLimit > d.State.Request.MaxParticipants || config.DurationMinutes > d.State.Request.MaxDurationMinutes || callrules.PreviewReservation(config) > d.State.Request.MaxCallCents {
		return nil, accountRefusal("delegation_call_limit")
	}
	policy, err := s.store.PolicyFor(ctx, site.OwnerUserID, site.AccountID, site.SiteID)
	if err != nil || !policy.PrivateRooms {
		return nil, privateRoomsDisabled()
	}
	if err := configuredPolicyAllows(policy, config); err != nil {
		return nil, err
	}
	if err := s.commerceHostAllowed(ctx, site, d.KeyID); err != nil {
		return nil, err
	}
	if config.Resources {
		if err := s.commerceAdultAllowed(ctx, site, d.KeyID); err != nil {
			return nil, err
		}
	}
	expires := s.now().Add(usageQuoteLifetime).UTC()
	data, _ := json.Marshal(usageQuotePayload{SiteID: site.SiteID, KeyID: d.KeyID, Configuration: config, ExpiresAt: expires, PrivateRoomID: saved.ID, PrivateRoomRevision: saved.State.Revision})
	return &callrules.CallQuote{CallConfiguration: config, PrivateRoomID: saved.ID, QuoteID: callrules.SealHistoryToken(pepper, "call-quote", data), RateMicroDollarsPerMinute: callrules.ConfigurationRate(config, config.ParticipantLimit), MaxCostCents: callrules.PreviewReservation(config), ExpiresAt: expires, ExpiresInMs: usageQuoteLifetime.Milliseconds()}, nil
}

func (s *Service) privateAgentOpeningAllowed(ctx context.Context, site callrules.SiteRef, keyID, privateRoomID string, now time.Time) error {
	grantID, ok := ctx.Value(agentCallContext{}).(string)
	if !ok {
		return privateSeatRefusal(callrules.PrivateSeatNotFound)
	}
	grant, err := s.store.delegation(ctx, site.OwnerUserID, site.AccountID, grantID)
	if err != nil || grant == nil || grant.KeyID != keyID || grant.SiteID != site.SiteID || !grant.State.RevokedAt.IsZero() || !now.Before(grant.State.Request.ExpiresAt) || !slices.Contains(grant.State.Request.Scopes, "host") || !slices.Contains(grant.State.Request.PrivateRoomIDs, privateRoomID) {
		return privateSeatRefusal(callrules.PrivateSeatNotFound)
	}
	saved, config, err := s.privateVisitConfiguration(ctx, site, keyID, privateRoomID)
	if err != nil || saved == nil {
		return privateSeatRefusal(callrules.PrivateSeatNotFound)
	}
	if err := s.privateAgentWatchAllowed(ctx, site, grant, saved, config); err != nil {
		return err
	}
	if config.DurationMinutes > grant.State.Request.MaxDurationMinutes || config.ParticipantLimit > grant.State.Request.MaxParticipants || callrules.PreviewReservation(config) > grant.State.Request.MaxCallCents {
		return accountRefusal("delegation_call_limit")
	}
	return nil
}

func (s *Service) agentStartPrivate(ctx context.Context, site callrules.SiteRef, d *delegationRow, sess callrules.Session, credential string, req callrules.AgentRequest, h keyHolder) (any, error) {
	if req.Action != "start" || req.Title != "" || !privateRoomIDShape.MatchString(req.PrivateRoomID) || !reflect.DeepEqual(req, callrules.AgentRequest{Action: req.Action, PrivateRoomID: req.PrivateRoomID, QuoteID: req.QuoteID, Name: req.Name, IdempotencyKey: req.IdempotencyKey, Acceptance: req.Acceptance}) {
		return nil, callrules.ErrInvalid
	}
	quote, err := s.readPrivateQuote(h, req.QuoteID)
	if err != nil || quote.PrivateRoomID != req.PrivateRoomID {
		return nil, callrules.Refuse(callrules.ErrInvalid, "invalid_quote", "request a private room quote")
	}
	if quote.Configuration.ParticipantLimit > d.State.Request.MaxParticipants || quote.Configuration.DurationMinutes > d.State.Request.MaxDurationMinutes || callrules.PreviewReservation(quote.Configuration) > d.State.Request.MaxCallCents {
		return nil, accountRefusal("delegation_call_limit")
	}
	confirm := callrules.Confirmation{Adult: true, NoMinors: d.State.Request.Participation == "adults_only", Terms: d.State.Request.Terms, Participation: d.State.Request.Participation, AuthorityAccepted: d.State.Request.AuthorityAccepted, Transcript: d.State.Request.TranscriptNotice}
	op, err := s.reserveDelegated(ctx, site, credential, req, "usage", callrules.PreviewReservation(quote.Configuration))
	if err != nil {
		return nil, fmt.Errorf("calls: reserve the approved private watch: %w", err)
	}
	result, err := s.startPrivate(ctx, sess, callrules.StartBody{Name: req.Name, Confirm: confirm, QuoteID: req.QuoteID, IdempotencyKey: req.IdempotencyKey, PrivateRoomID: req.PrivateRoomID}, h, req.Name, confirm)
	if err != nil {
		return nil, fmt.Errorf("calls: open the approved private watch: %w", err)
	}
	if err := s.finishDelegated(ctx, site, d.ID, op.ID, result.Call.ID, ""); err != nil {
		return nil, fmt.Errorf("calls: record the approved private watch: %w", err)
	}
	return result, nil
}

// privateWatchContinues is the one owner-absence exception: an active viewing
// by the room's own approved, currently hosting agent. Code guests never keep it open.
func (s *Service) privateWatchContinues(ctx context.Context, room roomRow, now time.Time) (bool, error) {
	viewing, err := s.store.cameraViewing(ctx, room.OwnerUserID, room.AccountID, room.SiteID, room.ID)
	if err != nil || viewing == nil || viewing.State.Held || viewing.State.State == "held" || viewing.State.State == "closed" {
		return false, err
	}
	seat, err := s.store.seatByID(ctx, room.OwnerUserID, room.AccountID, viewing.State.AgentSeatID)
	if err != nil || seat == nil || !seat.Host || !seat.occupying() {
		return false, err
	}
	grant, err := s.store.delegation(ctx, room.OwnerUserID, room.AccountID, viewing.State.GrantID)
	if err != nil || grant == nil || grant.KeyID != room.KeyID || !grant.State.RevokedAt.IsZero() || !now.Before(grant.State.Request.ExpiresAt) || delegationApprovalDigest(grant) != viewing.State.ApprovalDigest {
		return false, err
	}
	saved, err := s.store.privateRoom(ctx, room.OwnerUserID, room.AccountID, room.SiteID, room.PrivateRoomID)
	if err != nil || !saved.active() || saved.KeyID != room.KeyID {
		return false, err
	}
	return slices.Contains(grant.State.Request.PrivateRoomIDs, saved.ID), nil
}

func (s *Service) privateAgentSourceAllowed(ctx context.Context, h keyHolder, room roomRow, resourceID string) (bool, error) {
	grantID, ok := ctx.Value(agentCallContext{}).(string)
	if !ok {
		return false, nil
	}
	grant, err := s.store.delegation(ctx, room.OwnerUserID, room.AccountID, grantID)
	if err != nil || grant == nil || grant.KeyID != room.KeyID || !grant.State.RevokedAt.IsZero() || !s.now().Before(grant.State.Request.ExpiresAt) || !slices.Contains(grant.State.Request.ResourceIDs, resourceID) || !slices.Contains(grant.State.Request.Scopes, "resources_publish") || !slices.Contains(grant.State.Request.PrivateRoomIDs, room.PrivateRoomID) {
		return false, err
	}
	if h.row == nil {
		return false, nil
	}
	seat, err := s.store.seatByID(ctx, room.OwnerUserID, room.AccountID, h.row.SeatID)
	if err != nil || seat == nil || !seat.Host || !seat.occupying() || seat.RoomID != room.ID {
		return false, err
	}
	saved, err := s.store.privateRoom(ctx, room.OwnerUserID, room.AccountID, room.SiteID, room.PrivateRoomID)
	if err != nil || !saved.active() || saved.KeyID != room.KeyID {
		return false, err
	}
	return slices.Contains(saved.State.Cameras, resourceID), nil
}
