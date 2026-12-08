package calls

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/core/id"
	"github.com/znasllc-io/memql/integrations/telephony"
)

type phoneMessageState struct {
	callrules.PhoneMessage
	DelegationID string `json:"delegationId,omitempty"`
}

func phoneMessageFromRow(row phoneRow) (callrules.PhoneMessage, error) {
	var state phoneMessageState
	if err := decodePhoneState(row, &state); err != nil {
		return callrules.PhoneMessage{}, err
	}
	state.PhoneMessage.DelegationID = state.DelegationID
	return state.PhoneMessage, nil
}
func phoneMessageInput(row phoneRow, message callrules.PhoneMessage) telephony.MessageInput {
	return telephony.MessageInput{NumberID: message.NumberID, From: message.From, To: message.To, Text: message.Text, MediaURLs: append([]string{}, message.MediaURLs...), IdempotencyKey: row.OperationID}
}
func phoneMessagePending(message callrules.PhoneMessage) bool {
	return message.Status == "sending" || message.Status == "queued" || message.Status == "sent" || message.Status == "uncertain" || message.Status == "billing_pending" || message.Status == "delivery_unconfirmed"
}
func (s *Service) savePhoneMessage(ctx context.Context, row *phoneRow, message callrules.PhoneMessage, now time.Time, create bool) error {
	message.UpdatedAt = now.UTC()
	state := phoneMessageState{PhoneMessage: message, DelegationID: message.DelegationID}
	state.PhoneMessage = message
	data, err := encodePhoneState(state)
	if err != nil {
		return err
	}
	row.StateData = data
	row.ExternalID = message.ProviderID
	row.WorkPending = phoneMessagePending(message)
	version := phoneRecordVersion(now, row.Version)
	if err := s.store.savePhoneRecord(ctx, *row, version, create, row.Version); err != nil {
		return err
	}
	row.Version = version
	return nil
}

func (s *Service) phoneConsent(ctx context.Context, h keyHolder, address string) (callrules.PhoneConsent, error) {
	row, err := s.store.phoneRecordByID(ctx, h.site.OwnerUserID, h.site.AccountID, phoneConsentID(h.site.SiteID, h.row.KeyID, address))
	if err != nil || row == nil {
		return callrules.PhoneConsent{E164: address, Status: "unknown"}, err
	}
	var consent callrules.PhoneConsent
	err = decodePhoneState(*row, &consent)
	return consent, err
}

func (s *Service) phoneMessageSendAllowed(ctx context.Context, h keyHolder, address string) error {
	consent, err := s.phoneConsent(ctx, h, address)
	if err != nil {
		return err
	}
	if consent.Status != "opted_in" {
		return phoneRefusal("phone_consent_required")
	}
	return s.phoneRecipientAllowed(ctx, h.site, address)
}

func (s *Service) phoneMessageSend(ctx context.Context, h keyHolder, token string, req callrules.PhoneRequest) (*callrules.PhoneResult, error) {
	if !callrules.ValidPhoneAddress(req.To) || !fundingOperationID.MatchString(req.IdempotencyKey) {
		return nil, phoneInvalid()
	}
	operation := phoneOperationID(h.site.SiteID, h.row.KeyID, "message", req.IdempotencyKey)
	input := telephony.MessageInput{NumberID: req.NumberID, To: req.To, Text: req.Text, MediaURLs: append([]string{}, req.MediaURLs...), IdempotencyKey: operation}
	if !callrules.ValidPhoneText(req.Text) {
		return nil, phoneInvalid()
	}
	numberRow, err := s.store.phoneRecordByID(ctx, h.site.OwnerUserID, h.site.AccountID, req.NumberID)
	if err != nil || numberRow == nil || numberRow.KeyID != h.row.KeyID || numberRow.Kind != "number" {
		return nil, phoneNotFound()
	}
	number, err := phoneNumberFromRow(*numberRow)
	if err != nil {
		return nil, err
	}
	if number.Status != "active" {
		return nil, phoneRefusal("phone_number_not_active")
	}
	requiredCapability := "sms"
	if len(req.MediaURLs) > 0 {
		requiredCapability = "mms"
	}
	if !slices.Contains(number.Capabilities, requiredCapability) {
		return nil, phoneRefusal("phone_capability_required")
	}
	if err := s.phoneMessageSendAllowed(ctx, h, req.To); err != nil {
		return nil, err
	}
	input.From = number.E164
	if err := telephony.ValidateMessageInput(input); err != nil {
		return nil, phoneInvalid()
	}
	charge := callrules.PhoneMessageCharge("SMS", telephony.EstimateMessageParts(req.Text))
	if len(req.MediaURLs) > 0 {
		charge = callrules.PhoneMessageCharge("MMS", 1)
	}
	if err := s.phoneWalletAvailable(ctx, h.site, h.row.KeyID, charge); err != nil {
		return nil, err
	}
	if err := s.reservePhoneDelegation(ctx, h.site, token, req, charge); err != nil {
		return nil, err
	}
	existing, err := s.store.phoneRecordByOperation(ctx, h.site.OwnerUserID, h.site.AccountID, h.row.KeyID, "message", operation)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		message, err := phoneMessageFromRow(*existing)
		if err != nil || message.NumberID != req.NumberID || message.To != req.To || message.Text != req.Text || !reflectStringSlices(message.MediaURLs, req.MediaURLs) {
			return nil, fundingConflict("idempotency_conflict")
		}
		if message.ProviderID != "" {
			return s.phoneMessageRefresh(ctx, h, *existing, message)
		}
		return s.phoneMessageDispatch(ctx, h, *existing, message)
	}
	now := s.now()
	message := callrules.PhoneMessage{ID: operation, NumberID: req.NumberID, Direction: "outbound", From: number.E164, To: req.To, Text: req.Text, MediaURLs: append([]string{}, req.MediaURLs...), Kind: "SMS", Status: "sending", Parts: telephony.EstimateMessageParts(req.Text), CreatedAt: now, DelegationID: currentPhoneGrant(ctx)}
	if len(req.MediaURLs) > 0 {
		message.Kind = "MMS"
		message.Parts = 1
	}
	row := phoneRow{ID: operation, SiteID: h.site.SiteID, OwnerUserID: h.site.OwnerUserID, AccountID: h.site.AccountID, KeyID: h.row.KeyID, Kind: "message", Provider: s.phone.Name, Address: req.To, OperationID: operation}
	if err := s.savePhoneMessage(ctx, &row, message, now, true); err != nil {
		return nil, err
	}
	return s.phoneMessageDispatch(ctx, h, row, message)
}

func reflectStringSlices(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for index := range a {
		if a[index] != b[index] {
			return false
		}
	}
	return true
}

func (s *Service) phoneMessageDispatch(ctx context.Context, h keyHolder, row phoneRow, message callrules.PhoneMessage) (*callrules.PhoneResult, error) {
	response, err := s.phone.Provider.SendMessage(ctx, phoneMessageInput(row, message))
	if err != nil {
		message.Status = "failed"
		message.Error = cleanPhoneError(err)
		if telephony.IsUncertain(err) {
			message.Status = "uncertain"
		}
		_ = s.savePhoneMessage(ctx, &row, message, s.now(), false)
		if !telephony.IsUncertain(err) {
			if settleErr := s.settlePhoneDelegation(ctx, h.site, row.OperationID, "", 0, message.DelegationID); settleErr != nil {
				return nil, settleErr
			}
		}
		return nil, err
	}
	return s.phoneMessageApply(ctx, h, row, message, response)
}

func (s *Service) phoneMessageRefresh(ctx context.Context, h keyHolder, row phoneRow, message callrules.PhoneMessage) (*callrules.PhoneResult, error) {
	response, err := s.phone.Provider.Message(ctx, message.ProviderID)
	if errors.Is(err, telephony.ErrNotFound) {
		out := phoneRecordResult(s.phone)
		out.Message = &message
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	return s.phoneMessageApply(ctx, h, row, message, response)
}

func (s *Service) phoneMessageApply(ctx context.Context, h keyHolder, row phoneRow, current callrules.PhoneMessage, response telephony.Message) (*callrules.PhoneResult, error) {
	current.ProviderID = response.ProviderID
	if response.Status != "" && !(phoneTerminalMessage(current.Status) && !phoneTerminalMessage(response.Status)) {
		current.Status = response.Status
	}
	if response.Parts > 0 {
		current.Parts = response.Parts
	}
	if response.Kind != "" {
		current.Kind = response.Kind
	}
	current.ProviderCostMicros = response.CostMicros
	current.ProviderCostKnown = response.CostKnown
	if !response.ReceivedAt.IsZero() && current.CreatedAt.IsZero() {
		current.CreatedAt = response.ReceivedAt
	}
	current.FinalizedAt = response.FinalizedAt
	charge := callrules.PhoneMessageCharge(current.Kind, current.Parts)
	if charge > current.ChargedCents {
		amount := charge - current.ChargedCents
		if err := s.phoneWalletEntry(ctx, h.site, h.row.KeyID, "message", row.OperationID, amount, false); err != nil {
			current.Status = "billing_pending"
			if saveErr := s.savePhoneMessage(ctx, &row, current, s.now(), false); saveErr != nil {
				return nil, saveErr
			}
			out := phoneRecordResult(s.phone)
			out.Message = &current
			return out, nil
		}
		current.ChargedCents = charge
	}
	if phoneTerminalMessage(current.Status) {
		if err := s.settlePhoneDelegation(ctx, h.site, row.OperationID, "", current.ChargedCents, current.DelegationID); err != nil {
			return nil, err
		}
	}
	if err := s.savePhoneMessage(ctx, &row, current, s.now(), false); err != nil {
		return nil, err
	}
	out := phoneRecordResult(s.phone)
	out.Message = &current
	return out, nil
}

func (s *Service) phoneConsentSet(ctx context.Context, h keyHolder, token string, req callrules.PhoneRequest) (*callrules.PhoneResult, error) {
	if !callrules.ValidPhoneAddress(req.E164) || req.ConsentStatus != "opted_in" && req.ConsentStatus != "opted_out" || len(req.Reason) > 500 {
		return nil, phoneInvalid()
	}
	if err := s.phoneRequireRecent(ctx, h.site, token); err != nil {
		return nil, err
	}
	now := s.now()
	consent := callrules.PhoneConsent{E164: req.E164, Status: req.ConsentStatus, Source: "account", Reason: strings.TrimSpace(req.Reason), UpdatedAt: now}
	row := phoneRow{ID: phoneConsentID(h.site.SiteID, h.row.KeyID, req.E164), SiteID: h.site.SiteID, OwnerUserID: h.site.OwnerUserID, AccountID: h.site.AccountID, KeyID: h.row.KeyID, Kind: "consent", Address: req.E164}
	existing, err := s.store.phoneRecordByID(ctx, h.site.OwnerUserID, h.site.AccountID, row.ID)
	if err != nil {
		return nil, err
	}
	create := existing == nil
	if existing != nil {
		row = *existing
	}
	data, err := encodePhoneState(consent)
	if err != nil {
		return nil, err
	}
	row.StateData = data
	row.WorkPending = false
	version := phoneRecordVersion(now, row.Version)
	if err := s.store.savePhoneRecord(ctx, row, version, create, row.Version); err != nil {
		return nil, err
	}
	out := phoneRecordResult(s.phone)
	out.Consent = &consent
	return out, nil
}

func (s *Service) phoneInboundMessage(ctx context.Context, incoming telephony.Message) (*callrules.PhoneMessage, error) {
	if incoming.ProviderID == "" || !callrules.ValidPhoneAddress(incoming.From) || !callrules.ValidPhoneAddress(incoming.To) {
		return nil, phoneInvalid()
	}
	numbers, err := s.store.phoneRecordsByAddress(ctx, "number", incoming.To)
	if err != nil {
		return nil, err
	}
	var row *phoneRow
	if incoming.NumberID != "" {
		found, err := s.store.phoneRecordByExternalID(ctx, "number", incoming.NumberID)
		if err != nil {
			return nil, err
		}
		if found != nil {
			number, err := phoneNumberFromRow(*found)
			if err != nil {
				return nil, err
			}
			if number.Status == "active" && number.E164 == incoming.To {
				row = found
			}
		}
	}
	if row != nil {
		numbers = nil
	}
	for _, candidate := range numbers {
		number, err := phoneNumberFromRow(candidate)
		if err != nil {
			return nil, err
		}
		if number.Status == "active" {
			copy := candidate
			row = &copy
			break
		}
	}
	if row == nil {
		return nil, phoneNotFound()
	}
	release, err := s.gates(ctx, keyGate(row.KeyID))
	if err != nil {
		return nil, err
	}
	defer release()
	if existing, err := s.store.phoneRecordByExternalID(ctx, "message", incoming.ProviderID); err != nil {
		return nil, err
	} else if existing != nil {
		message, err := phoneMessageFromRow(*existing)
		if err != nil {
			return nil, err
		}
		if err := s.phoneInboundKeyword(ctx, *row, message); err != nil {
			return nil, err
		}
		return &message, nil
	}
	now := s.now()
	message := callrules.PhoneMessage{ID: id.NewShortId(), ProviderID: incoming.ProviderID, NumberID: row.ID, Direction: "inbound", From: incoming.From, To: incoming.To, Kind: incoming.Kind, Text: incoming.Text, MediaURLs: append([]string{}, incoming.MediaURLs...), Status: "received", Parts: max(1, incoming.Parts), ProviderCostMicros: incoming.CostMicros, ProviderCostKnown: incoming.CostKnown, AutoResponse: incoming.AutoResponse, CreatedAt: now, FinalizedAt: incoming.FinalizedAt}
	if !incoming.ReceivedAt.IsZero() {
		message.CreatedAt = incoming.ReceivedAt
	}
	record := phoneRow{ID: message.ID, SiteID: row.SiteID, OwnerUserID: row.OwnerUserID, AccountID: row.AccountID, KeyID: row.KeyID, Kind: "message", Provider: s.phone.Name, ExternalID: message.ProviderID, Address: message.From, OperationID: phoneOperationID(row.SiteID, row.KeyID, "inbound-message", message.ProviderID)}
	if err := s.savePhoneMessage(ctx, &record, message, now, true); err != nil {
		return nil, err
	}
	h := keyHolder{site: callrules.SiteRef{SiteID: row.SiteID, OwnerUserID: row.OwnerUserID, AccountID: row.AccountID}, row: &sessionRow{KeyID: row.KeyID}}
	if _, err := s.phoneMessageApply(ctx, h, record, message, incoming); err != nil {
		return nil, err
	}
	if err := s.phoneInboundKeyword(ctx, *row, message); err != nil {
		return &message, err
	}
	return &message, nil
}

func (s *Service) phoneInboundKeyword(ctx context.Context, numberRow phoneRow, message callrules.PhoneMessage) error {
	keyword := strings.ToUpper(strings.TrimSpace(message.Text))
	status := ""
	switch keyword {
	case "STOP", "STOPALL", "UNSUBSCRIBE", "CANCEL", "END", "QUIT":
		status = "opted_out"
	case "START", "UNSTOP", "SUBSCRIBE":
		status = "opted_in"
	}
	if status != "" {
		now := s.now()
		consent := callrules.PhoneConsent{E164: message.From, Status: status, Source: "inbound:" + keyword, UpdatedAt: now}
		row := phoneRow{ID: phoneConsentID(numberRow.SiteID, numberRow.KeyID, message.From), SiteID: numberRow.SiteID, OwnerUserID: numberRow.OwnerUserID, AccountID: numberRow.AccountID, KeyID: numberRow.KeyID, Kind: "consent", Address: message.From}
		create := true
		if existing, err := s.store.phoneRecordByID(ctx, row.OwnerUserID, row.AccountID, row.ID); err != nil {
			return err
		} else if existing != nil {
			row = *existing
			create = false
		}
		data, err := encodePhoneState(consent)
		if err != nil {
			return err
		}
		row.StateData = data
		version := phoneRecordVersion(now, row.Version)
		if err := s.store.savePhoneRecord(ctx, row, version, create, row.Version); err != nil {
			return err
		}
	}
	if message.AutoResponse != "" {
		return nil
	}
	var reply string
	switch keyword {
	case "STOP", "STOPALL", "UNSUBSCRIBE", "CANCEL", "END", "QUIT":
		reply = "Callkey Phone: you are opted out. Reply START to opt in again."
	case "START", "UNSTOP", "SUBSCRIBE":
		reply = "Callkey Phone: messaging is enabled. Reply STOP to opt out."
	case "HELP":
		reply = "Callkey Phone help: contact support@callkey.ai. Reply STOP to opt out."
	default:
		return nil
	}
	return s.phoneAutoReply(ctx, numberRow, message, reply)
}

func (s *Service) phoneAutoReply(ctx context.Context, numberRow phoneRow, inbound callrules.PhoneMessage, text string) error {
	operation := phoneOperationID(numberRow.SiteID, numberRow.KeyID, "auto-reply", inbound.ProviderID)
	h := keyHolder{site: callrules.SiteRef{SiteID: numberRow.SiteID, OwnerUserID: numberRow.OwnerUserID, AccountID: numberRow.AccountID}, row: &sessionRow{KeyID: numberRow.KeyID}}
	row := phoneRow{ID: operation, SiteID: numberRow.SiteID, OwnerUserID: numberRow.OwnerUserID, AccountID: numberRow.AccountID, KeyID: numberRow.KeyID, Kind: "message", Provider: s.phone.Name, Address: inbound.From, OperationID: operation}
	now := s.now()
	message := callrules.PhoneMessage{ID: operation, NumberID: inbound.NumberID, Direction: "outbound", From: inbound.To, To: inbound.From, Kind: "SMS", Text: text, Status: "sending", Parts: telephony.EstimateMessageParts(text), CreatedAt: now}
	if existing, err := s.store.phoneRecordByID(ctx, row.OwnerUserID, row.AccountID, row.ID); err != nil {
		return err
	} else if existing != nil {
		message, err = phoneMessageFromRow(*existing)
		if err != nil {
			return err
		}
		row = *existing
		if message.ProviderID != "" && message.Status != "failed" {
			return nil
		}
	} else if err := s.savePhoneMessage(ctx, &row, message, now, true); err != nil {
		return err
	}
	response, err := s.phone.Provider.SendMessage(ctx, phoneMessageInput(row, message))
	if err != nil {
		message.Status = "failed"
		if telephony.IsUncertain(err) {
			message.Status = "uncertain"
		}
		_ = s.savePhoneMessage(ctx, &row, message, s.now(), false)
		return err
	}
	_, err = s.phoneMessageApply(ctx, h, row, message, response)
	return err
}
