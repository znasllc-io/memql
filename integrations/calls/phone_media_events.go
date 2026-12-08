package calls

import (
	"context"
	"strings"
	"time"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/core/id"
	"github.com/znasllc-io/memql/integrations/telephony"
)

func (s *Service) applyPhoneMediaEvent(ctx context.Context, event mediaEvent) (string, bool, error) {
	if s.phone.Provider == nil {
		return "", false, nil
	}
	row, err := s.store.phoneRecordByRoom(ctx, event.Room)
	if err != nil {
		return "", true, err
	}
	if row != nil {
		release, err := s.gates(ctx, keyGate(row.KeyID))
		if err != nil {
			return "", true, err
		}
		defer release()
		row, err = s.store.phoneRecordByID(ctx, row.OwnerUserID, row.AccountID, row.ID)
		if err != nil || row == nil || row.RoomID != event.Room {
			return "ignored", true, err
		}
		state, err := phoneCallStateFromRow(*row)
		if err != nil {
			return "", true, err
		}
		if providerID := phoneEventCallID(event); providerID != "" {
			if state.ProviderID != "" && state.ProviderID != providerID {
				return "ignored", true, nil
			}
			state.ProviderID = providerID
		}
		if state.Identity != "" && event.Identity != "" && state.Identity != event.Identity {
			return "ignored", true, nil
		}
		switch event.Kind {
		case eventParticipantJoined:
			if status := event.Attributes["sip.callStatus"]; status != "" {
				state.Status = status
			}
			if state.Status == "active" && state.AnsweredAt.IsZero() {
				state.AnsweredAt = event.At
			}
			return "applied", true, s.savePhoneCall(ctx, row, state, s.now(), false)
		case eventParticipantLeft, eventRoomFinished:
			state.Status = "ended"
			state.EndedAt = event.At
			_, err := s.phoneCallFinalize(ctx, phoneHolderForRow(*row), *row, state)
			return "ended", true, err
		default:
			return "ignored", true, nil
		}
	}
	if !event.SIP || event.Kind != eventParticipantJoined {
		return "", false, nil
	}
	called := strings.TrimSpace(event.Attributes["sip.trunkPhoneNumber"])
	caller := strings.TrimSpace(event.Attributes["sip.phoneNumber"])
	if !callrules.ValidPhoneAddress(called) || !callrules.ValidPhoneAddress(caller) {
		return "ignored", true, nil
	}
	numbers, err := s.store.phoneRecordsByAddress(ctx, "number", called)
	if err != nil {
		return "", true, err
	}
	var numberRow *phoneRow
	for _, candidate := range numbers {
		number, err := phoneNumberFromRow(candidate)
		if err != nil {
			return "", true, err
		}
		if number.Status == "active" {
			copy := candidate
			numberRow = &copy
			break
		}
	}
	if numberRow == nil {
		return "unknown_room", true, nil
	}
	release, err := s.gates(ctx, keyGate(numberRow.KeyID))
	if err != nil {
		return "", true, err
	}
	defer release()
	server, err := s.phoneMediaServer(ctx)
	if err != nil {
		return "", true, err
	}
	state := phoneCallState{PhoneCall: callrules.PhoneCall{ID: id.NewShortId(), ProviderID: phoneEventCallID(event), NumberID: numberRow.ID, Direction: "inbound", From: caller, To: called, Status: "ringing", RoomName: event.Room, MediaServerID: server.ID, Identity: event.Identity, ReservedCents: callrules.PhoneCallReservation(callrules.PhoneMaxCallMinutes), CreatedAt: event.At}}
	if state.ProviderID == "" {
		state.ProviderID = state.ID
	}
	if status := event.Attributes["sip.callStatus"]; status != "" {
		state.Status = status
	}
	if state.Status == "active" {
		state.AnsweredAt = event.At
	}
	h := phoneHolderForRow(*numberRow)
	if err := s.phoneWalletAvailable(ctx, h.site, h.row.KeyID, state.ReservedCents); err != nil {
		_ = s.phone.Provider.EndCall(ctx, telephony.Call{ProviderID: state.ProviderID, RoomName: event.Room, Identity: event.Identity})
		return "", true, err
	}
	record := phoneRow{ID: state.ID, SiteID: numberRow.SiteID, OwnerUserID: numberRow.OwnerUserID, AccountID: numberRow.AccountID, KeyID: numberRow.KeyID, Kind: "call", Provider: s.phone.Name, ExternalID: state.ProviderID, Address: called, RoomID: event.Room, OperationID: phoneOperationID(numberRow.SiteID, numberRow.KeyID, "inbound-call", state.ProviderID)}
	return "applied", true, s.savePhoneCall(ctx, &record, state, s.now(), true)
}

func phoneEventCallID(event mediaEvent) string {
	if value := strings.TrimSpace(event.Attributes["sip.callIDFull"]); value != "" {
		return value
	}
	return strings.TrimSpace(event.Attributes["sip.callID"])
}

func phoneEventAt(value time.Time) time.Time {
	return value.UTC().Truncate(time.Second)
}
