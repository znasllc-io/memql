package calls

import (
	"context"
	"errors"
	"slices"
	"time"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/integrations/telephony"
)

type phoneCallState struct {
	callrules.PhoneCall
	StartAttempted bool   `json:"startAttempted,omitempty"`
	DelegationID   string `json:"delegationId,omitempty"`
}

func phoneCallFromRow(row phoneRow) (callrules.PhoneCall, error) {
	state, err := phoneCallStateFromRow(row)
	return state.PhoneCall, err
}
func phoneCallStateFromRow(row phoneRow) (phoneCallState, error) {
	var state phoneCallState
	err := decodePhoneState(row, &state)
	state.PhoneCall.DelegationID = state.DelegationID
	return state, err
}
func (s *Service) savePhoneCall(ctx context.Context, row *phoneRow, state phoneCallState, now time.Time, create bool) error {
	state.UpdatedAt = now.UTC()
	state.DelegationID = state.PhoneCall.DelegationID
	data, err := encodePhoneState(state)
	if err != nil {
		return err
	}
	row.StateData = data
	row.ExternalID = state.ProviderID
	row.RoomID = state.RoomName
	row.WorkPending = phoneActiveCall(state.Status)
	version := phoneRecordVersion(now, row.Version)
	if err := s.store.savePhoneRecord(ctx, *row, version, create, row.Version); err != nil {
		return err
	}
	row.Version = version
	return nil
}

func (s *Service) phoneMediaServer(ctx context.Context) (MediaServer, error) {
	if id := s.phone.MediaServerID; id != "" {
		server, err := s.store.MediaServerByID(ctx, id)
		if err != nil || server == nil || server.State != "active" {
			return MediaServer{}, phoneUnavailable()
		}
		return *server, nil
	}
	servers, err := s.store.ActiveMediaServers(ctx)
	if err != nil || len(servers) != 1 {
		return MediaServer{}, phoneUnavailable()
	}
	return servers[0], nil
}

func (s *Service) phoneOpenMedia(ctx context.Context, server MediaServer, room string) error {
	credential, err := s.credential(ctx, server)
	if err != nil {
		return err
	}
	backend, err := s.media(server, credential)
	if err != nil {
		return err
	}
	return backend.CreateRoom(ctx, room, 4)
}

func (s *Service) phoneCallAllowed(ctx context.Context, h keyHolder, to string) error {
	consent, err := s.phoneConsent(ctx, h, to)
	if err != nil {
		return err
	}
	if consent.Status != "opted_in" {
		return phoneRefusal("phone_consent_required")
	}
	return s.phoneRecipientAllowed(ctx, h.site, to)
}

func (s *Service) phoneCallStart(ctx context.Context, h keyHolder, token string, req callrules.PhoneRequest) (*callrules.PhoneResult, error) {
	if !callrules.ValidPhoneAddress(req.To) || !fundingOperationID.MatchString(req.IdempotencyKey) {
		return nil, phoneInvalid()
	}
	maxMinutes := req.MaxMinutes
	if maxMinutes == 0 {
		maxMinutes = callrules.PhoneMaxCallMinutes
	}
	reserve := callrules.PhoneCallReservation(maxMinutes)
	if reserve == 0 {
		return nil, phoneInvalid()
	}
	numberRow, err := s.store.phoneRecordByID(ctx, h.site.OwnerUserID, h.site.AccountID, req.NumberID)
	if err != nil || numberRow == nil || numberRow.KeyID != h.row.KeyID || numberRow.Kind != "number" {
		return nil, phoneNotFound()
	}
	number, err := phoneNumberFromRow(*numberRow)
	if err != nil || number.Status != "active" {
		return nil, phoneRefusal("phone_number_not_active")
	}
	if !slices.Contains(number.Capabilities, "voice") {
		return nil, phoneRefusal("phone_capability_required")
	}
	if err := s.phoneCallAllowed(ctx, h, req.To); err != nil {
		return nil, err
	}
	if err := s.phoneWalletAvailable(ctx, h.site, h.row.KeyID, reserve); err != nil {
		return nil, err
	}
	if err := s.reservePhoneDelegation(ctx, h.site, token, req, reserve); err != nil {
		return nil, err
	}
	operation := phoneOperationID(h.site.SiteID, h.row.KeyID, "call", req.IdempotencyKey)
	existing, err := s.store.phoneRecordByOperation(ctx, h.site.OwnerUserID, h.site.AccountID, h.row.KeyID, "call", operation)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		state, err := phoneCallStateFromRow(*existing)
		if err != nil || state.NumberID != req.NumberID || state.To != req.To || state.ReservedCents != reserve {
			return nil, fundingConflict("idempotency_conflict")
		}
		if state.Status == "ended" || state.Status == "failed" || state.Status == "billing_pending" && !state.EndedAt.IsZero() {
			out := phoneRecordResult(s.phone)
			call := phonePublicCall(state.PhoneCall)
			out.Call = &call
			return out, nil
		}
		return s.phoneCallRecover(ctx, h, *existing, state)
	}
	server, err := s.phoneMediaServer(ctx)
	if err != nil {
		return nil, err
	}
	now := s.now()
	state := phoneCallState{PhoneCall: callrules.PhoneCall{ID: operation, NumberID: number.ID, Direction: "outbound", From: number.E164, To: req.To, Status: "dialing", RoomName: "phone-" + operation, MediaServerID: server.ID, ReservedCents: reserve, CreatedAt: now, DelegationID: currentPhoneGrant(ctx)}, StartAttempted: true}
	row := phoneRow{ID: operation, SiteID: h.site.SiteID, OwnerUserID: h.site.OwnerUserID, AccountID: h.site.AccountID, KeyID: h.row.KeyID, Kind: "call", Provider: s.phone.Name, Address: req.To, RoomID: state.RoomName, OperationID: operation}
	if err := s.savePhoneCall(ctx, &row, state, now, true); err != nil {
		return nil, err
	}
	if err := s.phoneOpenMedia(ctx, server, state.RoomName); err != nil {
		state.Status = "failed"
		_ = s.savePhoneCall(ctx, &row, state, s.now(), false)
		return nil, err
	}
	response, err := s.phone.Provider.StartCall(ctx, telephony.CallInput{NumberID: number.ID, From: number.E164, To: req.To, RoomName: state.RoomName, OperationID: operation, MaxDuration: time.Duration(maxMinutes) * time.Minute})
	if err != nil {
		state.Status = "failed"
		state.Error = cleanPhoneError(err)
		if telephony.IsUncertain(err) {
			state.Status = "uncertain"
		}
		_ = s.savePhoneCall(ctx, &row, state, s.now(), false)
		if !telephony.IsUncertain(err) {
			_ = s.settlePhoneDelegation(ctx, h.site, row.OperationID, state.ID, 0, state.DelegationID)
		}
		return nil, err
	}
	return s.phoneCallApply(ctx, h, row, state, response, true)
}

func (s *Service) phoneCallRecover(ctx context.Context, h keyHolder, row phoneRow, state phoneCallState) (*callrules.PhoneResult, error) {
	if state.ProviderID != "" || state.Identity != "" || state.RoomName != "" {
		response, err := s.phone.Provider.Call(ctx, phoneProviderCall(state.PhoneCall))
		if err == nil {
			return s.phoneCallApply(ctx, h, row, state, response, true)
		}
		if !errors.Is(err, telephony.ErrNotFound) {
			return nil, err
		}
	}
	if state.Status == "uncertain" {
		return nil, phoneRefusal("phone_outcome_uncertain")
	}
	return s.phoneCallMediaResult(ctx, h, row, state)
}

func (s *Service) phoneCallApply(ctx context.Context, h keyHolder, row phoneRow, state phoneCallState, response telephony.Call, includeMedia bool) (*callrules.PhoneResult, error) {
	if response.ProviderID != "" {
		state.ProviderID = response.ProviderID
	}
	if response.Identity != "" {
		state.Identity = response.Identity
	}
	if state.Status == "ended" || state.Status == "failed" || state.Status == "billing_pending" && !state.EndedAt.IsZero() {
		response.Status = state.Status
		response.EndedAt = state.EndedAt
	}
	if response.Status != "" {
		state.Status = response.Status
	}
	if !response.AnsweredAt.IsZero() {
		state.AnsweredAt = response.AnsweredAt
	}
	if !response.EndedAt.IsZero() {
		state.EndedAt = response.EndedAt
	}
	state.ProviderCostMicros = response.CostMicros
	state.ProviderCostKnown = response.CostKnown
	if response.Status == "ended" || response.Status == "hangup" || response.Status == "failed" {
		return s.phoneCallFinalize(ctx, h, row, state)
	}
	if err := s.savePhoneCall(ctx, &row, state, s.now(), false); err != nil {
		return nil, err
	}
	if includeMedia {
		return s.phoneCallMediaResult(ctx, h, row, state)
	}
	out := phoneRecordResult(s.phone)
	call := phonePublicCall(state.PhoneCall)
	out.Call = &call
	return out, nil
}

func (s *Service) phoneCallForAccount(ctx context.Context, h keyHolder, callID string) (phoneRow, phoneCallState, error) {
	row, err := s.store.phoneRecordByID(ctx, h.site.OwnerUserID, h.site.AccountID, callID)
	if err != nil || row == nil || row.KeyID != h.row.KeyID || row.Kind != "call" {
		return phoneRow{}, phoneCallState{}, phoneNotFound()
	}
	state, err := phoneCallStateFromRow(*row)
	if err != nil {
		return phoneRow{}, phoneCallState{}, err
	}
	if state.Direction != "inbound" {
		if err := s.phoneRecipientAllowed(ctx, h.site, state.To); err != nil {
			return phoneRow{}, phoneCallState{}, err
		}
	}
	if state.Direction == "inbound" {
		if err := s.phoneRecipientAllowed(ctx, h.site, state.From); err != nil {
			return phoneRow{}, phoneCallState{}, err
		}
	}
	return *row, state, nil
}

func (s *Service) phoneCallJoin(ctx context.Context, h keyHolder, req callrules.PhoneRequest) (*callrules.PhoneResult, error) {
	row, state, err := s.phoneCallForAccount(ctx, h, req.CallID)
	if err != nil {
		return nil, err
	}
	if !phoneActiveCall(state.Status) {
		return nil, callrules.ErrEnded
	}
	if state.Direction == "inbound" && state.Status == "ringing" {
		state.Status = "active"
		if state.AnsweredAt.IsZero() {
			state.AnsweredAt = s.now()
		}
		if err := s.savePhoneCall(ctx, &row, state, s.now(), false); err != nil {
			return nil, err
		}
	}
	return s.phoneCallMediaResult(ctx, h, row, state)
}

func (s *Service) phoneCallMediaResult(ctx context.Context, h keyHolder, row phoneRow, state phoneCallState) (*callrules.PhoneResult, error) {
	server, err := s.store.MediaServerByID(ctx, state.MediaServerID)
	if err != nil || server == nil || server.State != "active" {
		return nil, phoneUnavailable()
	}
	credential, err := s.credential(ctx, *server)
	if err != nil {
		return nil, err
	}
	backend, err := s.media(*server, credential)
	if err != nil {
		return nil, err
	}
	if err := backend.CreateRoom(ctx, state.RoomName, 4); err != nil {
		return nil, err
	}
	kind := callrules.KindPerson
	identity := "phone-user-" + state.ID
	name := "Phone user"
	if grant, ok := ctx.Value(agentCallContext{}).(string); ok {
		kind = callrules.KindAgent
		identity = "phone-agent-" + grant + "-" + state.ID
		name = "Approved agent"
	}
	if len(identity) > 128 {
		identity = identity[:128]
	}
	policy, err := s.store.PolicyFor(ctx, h.site.OwnerUserID, h.site.AccountID, h.site.SiteID)
	if err != nil {
		return nil, err
	}
	spec := callrules.GrantSpec{RoomJoin: true, CanPublish: true, CanSubscribe: true, CanPublishData: false, CanUpdateOwnMetadata: false, Sources: []string{"microphone"}}
	pass, err := mintPassWithSpec(credential.Key, credential.Secret, kind, state.RoomName, identity, name, map[string]string{KindAttribute: string(kind)}, policy.PassTTL, spec)
	if err != nil {
		return nil, err
	}
	out := phoneRecordResult(s.phone)
	call := phonePublicCall(state.PhoneCall)
	out.Call = &call
	out.Media = &callrules.PhoneMedia{URL: server.PublicURL, Pass: pass, Identity: identity, RoomName: state.RoomName, ExpiresInMs: policy.PassTTL.Milliseconds()}
	return out, nil
}

func (s *Service) phoneCallEnd(ctx context.Context, h keyHolder, token string, req callrules.PhoneRequest) (*callrules.PhoneResult, error) {
	if !fundingOperationID.MatchString(req.IdempotencyKey) {
		return nil, phoneInvalid()
	}
	row, state, err := s.phoneCallForAccount(ctx, h, req.CallID)
	if err != nil {
		return nil, err
	}
	if state.Status == "ended" || state.Status == "failed" {
		out := phoneRecordResult(s.phone)
		call := phonePublicCall(state.PhoneCall)
		out.Call = &call
		return out, nil
	}
	if state.ProviderID == "" && state.Identity == "" {
		state.Status = "ended"
		state.EndedAt = s.now()
		return s.phoneCallFinalize(ctx, h, row, state)
	}
	if err := s.phone.Provider.EndCall(ctx, phoneProviderCall(state.PhoneCall)); err != nil {
		state.Status = "ending"
		state.Error = cleanPhoneError(err)
		_ = s.savePhoneCall(ctx, &row, state, s.now(), false)
		s.phoneDeleteMedia(ctx, state)
		return nil, err
	}
	if current, err := s.phone.Provider.Call(ctx, phoneProviderCall(state.PhoneCall)); err == nil {
		if current.EndedAt.IsZero() {
			state.EndedAt = s.now()
		} else {
			state.EndedAt = current.EndedAt
		}
		if !current.AnsweredAt.IsZero() {
			state.AnsweredAt = current.AnsweredAt
		}
		state.ProviderCostMicros = current.CostMicros
		state.ProviderCostKnown = current.CostKnown
	} else if state.EndedAt.IsZero() {
		state.EndedAt = s.now()
	}
	state.Status = "ended"
	s.phoneDeleteMedia(ctx, state)
	return s.phoneCallFinalize(ctx, h, row, state)
}

func (s *Service) phoneDeleteMedia(ctx context.Context, state phoneCallState) {
	server, err := s.store.MediaServerByID(ctx, state.MediaServerID)
	if err != nil || server == nil {
		return
	}
	credential, err := s.credential(ctx, *server)
	if err != nil {
		return
	}
	backend, err := s.media(*server, credential)
	if err != nil {
		return
	}
	_ = backend.DeleteRoom(ctx, state.RoomName)
}

func (s *Service) phoneCallFinalize(ctx context.Context, h keyHolder, row phoneRow, state phoneCallState) (*callrules.PhoneResult, error) {
	if state.EndedAt.IsZero() {
		state.EndedAt = s.now()
	}
	state.Status = "ended"
	charge := int64(0)
	if !state.AnsweredAt.IsZero() {
		seconds := max(0, int64(state.EndedAt.Sub(state.AnsweredAt).Seconds()))
		charge = callrules.PhoneCallCharge(seconds)
	}
	if charge > state.ReservedCents {
		charge = state.ReservedCents
	}
	if charge > state.ChargedCents {
		amount := charge - state.ChargedCents
		if err := s.phoneWalletEntry(ctx, h.site, h.row.KeyID, "call", row.OperationID, amount, false); err != nil {
			state.Status = "billing_pending"
			if saveErr := s.savePhoneCall(ctx, &row, state, s.now(), false); saveErr != nil {
				return nil, saveErr
			}
			out := phoneRecordResult(s.phone)
			call := phonePublicCall(state.PhoneCall)
			out.Call = &call
			return out, nil
		}
		state.ChargedCents = charge
	}
	if err := s.settlePhoneDelegation(ctx, h.site, row.OperationID, state.ID, state.ChargedCents, state.DelegationID); err != nil {
		return nil, err
	}
	if err := s.savePhoneCall(ctx, &row, state, s.now(), false); err != nil {
		return nil, err
	}
	out := phoneRecordResult(s.phone)
	call := phonePublicCall(state.PhoneCall)
	out.Call = &call
	return out, nil
}
