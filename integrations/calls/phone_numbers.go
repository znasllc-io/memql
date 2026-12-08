package calls

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"time"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/secret"
	"github.com/znasllc-io/memql/core/id"
	"github.com/znasllc-io/memql/integrations/telephony"
)

type phoneNumberState struct {
	callrules.PhoneNumber
	OrderAttempted bool `json:"orderAttempted,omitempty"`
}

func phoneNumberFromRow(row phoneRow) (callrules.PhoneNumber, error) {
	var state phoneNumberState
	if err := decodePhoneState(row, &state); err != nil {
		return callrules.PhoneNumber{}, err
	}
	return state.PhoneNumber, nil
}

func phoneNumberRowFrom(row phoneRow) (phoneNumberState, error) {
	var state phoneNumberState
	if err := decodePhoneState(row, &state); err != nil {
		return state, err
	}
	return state, nil
}

func (s *Service) savePhoneNumber(ctx context.Context, row *phoneRow, number callrules.PhoneNumber, now time.Time, create bool) error {
	return s.savePhoneNumberState(ctx, row, phoneNumberState{PhoneNumber: number}, now, create)
}
func (s *Service) savePhoneNumberState(ctx context.Context, row *phoneRow, state phoneNumberState, now time.Time, create bool) error {
	state.UpdatedAt = now.UTC()
	data, err := encodePhoneState(state)
	if err != nil {
		return err
	}
	row.StateData = data
	row.WorkPending = phoneNumberPending(state.Status)
	version := phoneRecordVersion(now, row.Version)
	if err := s.store.savePhoneRecord(ctx, *row, version, create, row.Version); err != nil {
		return err
	}
	row.Version = version
	return nil
}

func phoneNumberPending(status string) bool {
	switch status {
	case "active", "suspended", "ordering", "order_pending", "configuration_pending", "billing_pending", "releasing", "uncertain":
		return true
	default:
		return false
	}
}

func (s *Service) phoneOrder(ctx context.Context, h keyHolder, token string, req callrules.PhoneRequest) (*callrules.PhoneResult, error) {
	if !callrules.ValidPhoneAddress(req.E164) || !fundingOperationID.MatchString(req.IdempotencyKey) {
		return nil, phoneInvalid()
	}
	if err := s.phoneRequireRecent(ctx, h.site, token); err != nil {
		return nil, err
	}
	operation := phoneOperationID(h.site.SiteID, h.row.KeyID, "number", req.IdempotencyKey)
	existing, err := s.store.phoneRecordByOperation(ctx, h.site.OwnerUserID, h.site.AccountID, h.row.KeyID, "number", operation)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		state, err := phoneNumberRowFrom(*existing)
		if err != nil || state.E164 != req.E164 {
			return nil, fundingConflict("idempotency_conflict")
		}
		if state.Status == "active" || state.Status == "released" {
			out := phoneRecordResult(s.phone)
			out.Number = &state.PhoneNumber
			return out, nil
		}
		return s.phoneOrderExisting(ctx, h, *existing, state)
	}
	country := strings.ToUpper(req.CountryCode)
	if country == "" {
		country = "US"
	}
	if !telephony.ValidCountryCode(country) {
		return nil, phoneInvalid()
	}
	found, err := s.phone.Provider.SearchNumbers(ctx, telephony.NumberQuery{CountryCode: country, Contains: req.E164, Limit: 10})
	if err != nil {
		return nil, err
	}
	var selected *telephony.Number
	for _, candidate := range found {
		if candidate.E164 == req.E164 {
			copy := candidate
			selected = &copy
			break
		}
	}
	if selected == nil {
		return nil, phoneRefusal("phone_number_unavailable")
	}
	number := phoneNumberValue(*selected, s.phone.Name, operation, s.now())
	number.Status = "ordering"
	if err := s.phoneWalletAvailable(ctx, h.site, h.row.KeyID, number.ChargeCents); err != nil {
		return nil, err
	}
	state := phoneNumberState{PhoneNumber: number, OrderAttempted: true}
	row := phoneRow{ID: operation, SiteID: h.site.SiteID, OwnerUserID: h.site.OwnerUserID, AccountID: h.site.AccountID, KeyID: h.row.KeyID, Kind: "number", Provider: s.phone.Name, Address: number.E164, OperationID: operation}
	if err := s.savePhoneNumberState(ctx, &row, state, s.now(), true); err != nil {
		return nil, err
	}
	order, err := s.phone.Provider.OrderNumber(ctx, *selected, operation)
	if err != nil {
		return nil, s.phoneOrderFailed(ctx, h, row, state, err)
	}
	return s.phoneOrderApply(ctx, h, row, state, order)
}

func (s *Service) phoneOrderExisting(ctx context.Context, h keyHolder, row phoneRow, state phoneNumberState) (*callrules.PhoneResult, error) {
	if state.OrderID != "" {
		order, err := s.phone.Provider.NumberOrder(ctx, state.OrderID)
		if err != nil && !errors.Is(err, telephony.ErrNotFound) {
			return nil, err
		}
		if err == nil {
			return s.phoneOrderApply(ctx, h, row, state, order)
		}
	}
	if state.OrderAttempted && state.OrderID == "" {
		order, err := s.phone.Provider.NumberOrderByReference(ctx, row.OperationID)
		if errors.Is(err, telephony.ErrNotFound) && s.now().Sub(state.CreatedAt) > 15*time.Minute {
			state.Status = "review_required"
			state.Error = "provider order could not be found; review the provider record before another order"
			if err := s.savePhoneNumberState(ctx, &row, state, s.now(), false); err != nil {
				return nil, err
			}
			out := phoneRecordResult(s.phone)
			out.Number = &state.PhoneNumber
			return out, nil
		}
		if err != nil {
			return nil, err
		}
		return s.phoneOrderApply(ctx, h, row, state, order)
	}
	if state.Status == "billing_pending" {
		return s.phoneConfigureAfterBilling(ctx, h, row, state)
	}
	out := phoneRecordResult(s.phone)
	out.Number = &state.PhoneNumber
	return out, nil
}

func (s *Service) phoneOrderFailed(ctx context.Context, h keyHolder, row phoneRow, state phoneNumberState, cause error) error {
	state.Status = "failed"
	if telephony.IsUncertain(cause) {
		state.Status = "uncertain"
	}
	state.Error = cleanPhoneError(cause)
	_ = s.savePhoneNumberState(ctx, &row, state, s.now(), false)
	return cause
}

func (s *Service) phoneOrderApply(ctx context.Context, h keyHolder, row phoneRow, state phoneNumberState, order telephony.NumberOrder) (*callrules.PhoneResult, error) {
	if order.CustomerReference != "" && order.CustomerReference != row.OperationID || order.Number.E164 != "" && order.Number.E164 != state.E164 || row.ExternalID != "" && order.Number.ProviderID != "" && row.ExternalID != order.Number.ProviderID {
		return nil, phoneRefusal("phone_order_mismatch")
	}
	if state.Status == "released" || state.Status == "active" || state.Status == "failed" && order.Status != "success" {
		out := phoneRecordResult(s.phone)
		out.Number = &state.PhoneNumber
		return out, nil
	}
	if order.ID == "" {
		return nil, phoneRefusal("phone_outcome_uncertain")
	}
	state.OrderID = order.ID
	state.ProviderID = order.Number.ProviderID
	state.RequirementsStatus = order.RequirementsStatus
	if order.Number.ProviderID != "" {
		state.ProviderID = order.Number.ProviderID
	}
	row.ExternalID = state.ProviderID
	switch order.Status {
	case "success":
		state.Status = "billing_pending"
		if state.ChargedCents < state.ChargeCents {
			amount := state.ChargeCents - state.ChargedCents
			if err := s.phoneWalletAvailable(ctx, h.site, h.row.KeyID, amount); err == nil {
				if err := s.phoneWalletEntry(ctx, h.site, h.row.KeyID, "number-order", row.OperationID, amount, false); err != nil {
					return nil, err
				}
				state.ChargedCents += amount
				state.NextChargeAt = s.now().AddDate(0, 1, 0)
			}
		}
		if state.ChargedCents >= state.ChargeCents {
			state.Status = "configuration_pending"
		}
	case "failure", "cancelled", "deleted":
		state.Status = "failed"
		state.Error = "provider number order " + order.Status
	default:
		state.Status = "order_pending"
	}
	if err := s.savePhoneNumberState(ctx, &row, state, s.now(), false); err != nil {
		return nil, err
	}
	if state.Status == "configuration_pending" {
		return s.phoneConfigureAfterBilling(ctx, h, row, state)
	}
	out := phoneRecordResult(s.phone)
	out.Number = &state.PhoneNumber
	return out, nil
}

func (s *Service) phoneConfigureAfterBilling(ctx context.Context, h keyHolder, row phoneRow, state phoneNumberState) (*callrules.PhoneResult, error) {
	if state.ChargedCents < state.ChargeCents {
		amount := state.ChargeCents - state.ChargedCents
		if err := s.phoneWalletEntry(ctx, h.site, h.row.KeyID, "number-order", row.OperationID, amount, false); err != nil {
			out := phoneRecordResult(s.phone)
			out.Number = &state.PhoneNumber
			return out, nil
		}
		state.ChargedCents += amount
		state.NextChargeAt = s.now().AddDate(0, 1, 0)
	}
	configured, err := s.phone.Provider.ConfigureNumber(ctx, phoneProviderNumber(state.PhoneNumber))
	if err != nil {
		state.Status = "configuration_pending"
		state.Error = cleanPhoneError(err)
		if saveErr := s.savePhoneNumberState(ctx, &row, state, s.now(), false); saveErr != nil {
			return nil, saveErr
		}
		return nil, err
	}
	state.PhoneNumber = mergePhoneNumber(state.PhoneNumber, configured, s.phone.Name)
	state.Status = "active"
	state.Error = ""
	row.ExternalID = state.ProviderID
	if err := s.savePhoneNumberState(ctx, &row, state, s.now(), false); err != nil {
		return nil, err
	}
	out := phoneRecordResult(s.phone)
	out.Number = &state.PhoneNumber
	return out, nil
}

func phoneProviderNumber(number callrules.PhoneNumber) telephony.Number {
	return telephony.Number{ProviderID: number.ProviderID, OrderID: number.OrderID, E164: number.E164, Type: number.Type, CountryCode: number.CountryCode, Region: number.Region, Status: number.Status, RequirementsStatus: number.RequirementsStatus, MonthlyCostMicros: number.MonthlyCostMicros, UpfrontCostMicros: number.UpfrontCostMicros, Capabilities: append([]string{}, number.Capabilities...)}
}

func (s *Service) phoneRelease(ctx context.Context, h keyHolder, token string, req callrules.PhoneRequest) (*callrules.PhoneResult, error) {
	if !fundingOperationID.MatchString(req.IdempotencyKey) {
		return nil, phoneInvalid()
	}
	if err := s.phoneRequireRecent(ctx, h.site, token); err != nil {
		return nil, err
	}
	row, err := s.store.phoneRecordByID(ctx, h.site.OwnerUserID, h.site.AccountID, req.NumberID)
	if err != nil || row == nil || row.KeyID != h.row.KeyID || row.Kind != "number" {
		return nil, phoneNotFound()
	}
	state, err := phoneNumberRowFrom(*row)
	if err != nil {
		return nil, err
	}
	if state.Status == "released" {
		out := phoneRecordResult(s.phone)
		out.Number = &state.PhoneNumber
		return out, nil
	}
	calls, err := s.store.phoneRecordsForKey(ctx, h.site.OwnerUserID, h.site.AccountID, h.row.KeyID, "call")
	if err != nil {
		return nil, err
	}
	for _, record := range calls {
		var call callrules.PhoneCall
		if decodePhoneState(record, &call) == nil && call.NumberID == state.ID && call.EndedAt.IsZero() && phoneActiveCall(call.Status) {
			return nil, phoneRefusal("phone_number_in_call")
		}
	}
	state.Status = "releasing"
	if err := s.savePhoneNumberState(ctx, row, state, s.now(), false); err != nil {
		return nil, err
	}
	if err := s.phone.Provider.ReleaseNumber(ctx, phoneProviderNumber(state.PhoneNumber)); err != nil {
		state.Status = "uncertain"
		state.Error = cleanPhoneError(err)
		_ = s.savePhoneNumberState(ctx, row, state, s.now(), false)
		return nil, err
	}
	state.Status = "released"
	state.Error = ""
	if err := s.savePhoneNumberState(ctx, row, state, s.now(), false); err != nil {
		return nil, err
	}
	out := phoneRecordResult(s.phone)
	out.Number = &state.PhoneNumber
	return out, nil
}

type phonePortState struct {
	callrules.PhonePort
	DetailsSeal string `json:"detailsSeal,omitempty"`
}

func sealPortDetails(details *callrules.PhonePortDetails) (string, error) {
	if details == nil {
		return "", nil
	}
	data, err := json.Marshal(details)
	if err != nil {
		return "", err
	}
	sealed, _, err := secret.Encrypt(string(data))
	return sealed, err
}
func openPortDetails(sealed string) (callrules.PhonePortDetails, error) {
	if sealed == "" {
		return callrules.PhonePortDetails{}, nil
	}
	plain, err := secret.Decrypt(sealed)
	if err != nil {
		return callrules.PhonePortDetails{}, err
	}
	var details callrules.PhonePortDetails
	err = json.Unmarshal([]byte(plain), &details)
	return details, err
}
func providerPortDetails(details callrules.PhonePortDetails) telephony.PortDetails {
	return telephony.PortDetails{AccountHolder: details.AccountHolder, AuthorizedPerson: details.AuthorizedPerson, AccountNumber: details.AccountNumber, PIN: details.PIN, BillingPhoneNumber: details.BillingPhoneNumber, StreetAddress: details.StreetAddress, ExtendedAddress: details.ExtendedAddress, Locality: details.Locality, AdministrativeArea: details.AdministrativeArea, PostalCode: details.PostalCode, CountryCode: details.CountryCode, LOADocumentID: details.LOADocumentID, InvoiceDocumentID: details.InvoiceDocumentID}
}
func validPortDetails(details *callrules.PhonePortDetails) bool {
	if details == nil || len(details.PIN) > 128 || len(details.AccountNumber) > 256 || len(details.LOADocumentID) > 128 || len(details.InvoiceDocumentID) > 128 {
		return false
	}
	for _, value := range []string{details.AccountHolder, details.AuthorizedPerson, details.StreetAddress, details.ExtendedAddress, details.Locality, details.AdministrativeArea, details.PostalCode} {
		if len(value) > 300 || strings.ContainsRune(value, 0) {
			return false
		}
	}
	return len(details.CountryCode) <= 2 && (details.BillingPhoneNumber == "" || callrules.ValidPhoneAddress(details.BillingPhoneNumber))
}

func (s *Service) phonePortCheck(ctx context.Context, req callrules.PhoneRequest) (*callrules.PhoneResult, error) {
	if !callrules.ValidPhoneAddress(req.E164) {
		return nil, phoneInvalid()
	}
	answer, err := s.phone.Provider.CheckPortability(ctx, req.E164)
	if err != nil {
		return nil, err
	}
	out := phoneRecordResult(s.phone)
	out.Portability = &callrules.PhonePortability{E164: answer.E164, Portable: answer.Portable, FastPortable: answer.FastPortable, MessagingCapable: answer.MessagingCapable, Reason: answer.Reason}
	return out, nil
}

func (s *Service) phonePortCreate(ctx context.Context, h keyHolder, token string, req callrules.PhoneRequest) (*callrules.PhoneResult, error) {
	if !callrules.ValidPhoneAddress(req.E164) || !fundingOperationID.MatchString(req.IdempotencyKey) || !validPortDetails(req.Details) {
		return nil, phoneInvalid()
	}
	if err := s.phoneRequireRecent(ctx, h.site, token); err != nil {
		return nil, err
	}
	portable, err := s.phone.Provider.CheckPortability(ctx, req.E164)
	if err != nil {
		return nil, err
	}
	if !portable.Portable {
		return nil, phoneRefusal("phone_not_portable")
	}
	operation := phoneOperationID(h.site.SiteID, h.row.KeyID, "port", req.IdempotencyKey)
	existing, err := s.store.phoneRecordByOperation(ctx, h.site.OwnerUserID, h.site.AccountID, h.row.KeyID, "port", operation)
	if err != nil {
		return nil, err
	}
	if existing != nil {
		state, err := phonePortFromRow(*existing)
		if err != nil || state.E164 != req.E164 {
			return nil, fundingConflict("idempotency_conflict")
		}
		out := phoneRecordResult(s.phone)
		out.Port = &state.PhonePort
		return out, nil
	}
	sealed, err := sealPortDetails(req.Details)
	if err != nil {
		return nil, err
	}
	now := s.now()
	state := phonePortState{PhonePort: callrules.PhonePort{ID: operation, E164: req.E164, Status: "creating", CreatedAt: now, UpdatedAt: now}, DetailsSeal: sealed}
	row := phoneRow{ID: operation, SiteID: h.site.SiteID, OwnerUserID: h.site.OwnerUserID, AccountID: h.site.AccountID, KeyID: h.row.KeyID, Kind: "port", Provider: s.phone.Name, Address: req.E164, OperationID: operation, WorkPending: true}
	if err := s.savePhonePort(ctx, &row, state, now, true); err != nil {
		return nil, err
	}
	order, err := s.phone.Provider.CreatePortOrder(ctx, telephony.PortInput{E164: req.E164, CustomerRef: operation, Details: providerPortDetails(*req.Details), IdempotencyKey: operation})
	if err != nil {
		state.Status = "failed"
		if telephony.IsUncertain(err) {
			state.Status = "uncertain"
		}
		_ = s.savePhonePort(ctx, &row, state, s.now(), false)
		return nil, err
	}
	state.apply(order)
	if err := s.savePhonePort(ctx, &row, state, s.now(), false); err != nil {
		return nil, err
	}
	out := phoneRecordResult(s.phone)
	out.Port = &state.PhonePort
	return out, nil
}

func (state *phonePortState) apply(order telephony.PortOrder) {
	if order.ProviderID != "" {
		state.ProviderID = order.ProviderID
	}
	if order.E164 != "" {
		state.E164 = order.E164
	}
	if order.Status != "" {
		state.Status = order.Status
	}
	state.RequirementsMet = order.RequirementsMet
	state.MessagingStatus = order.MessagingStatus
	state.Detail = order.Detail
	if !order.UpdatedAt.IsZero() {
		state.UpdatedAt = order.UpdatedAt
	}
}

func phonePortFromRow(row phoneRow) (phonePortState, error) {
	var state phonePortState
	err := decodePhoneState(row, &state)
	return state, err
}
func (s *Service) savePhonePort(ctx context.Context, row *phoneRow, state phonePortState, now time.Time, create bool) error {
	state.UpdatedAt = now.UTC()
	data, err := encodePhoneState(state)
	if err != nil {
		return err
	}
	row.StateData = data
	row.ExternalID = state.ProviderID
	row.Address = state.E164
	row.WorkPending = phonePortPending(state.Status)
	version := phoneRecordVersion(now, row.Version)
	if err := s.store.savePhoneRecord(ctx, *row, version, create, row.Version); err != nil {
		return err
	}
	row.Version = version
	return nil
}
func phonePortPending(status string) bool {
	switch status {
	case "creating", "uncertain", "in-process", "submitted", "foc-date-confirmed", "cancel-pending", "activation_pending":
		return true
	default:
		return false
	}
}

func (s *Service) phonePortForUpdate(ctx context.Context, h keyHolder, token string, req callrules.PhoneRequest) (phoneRow, phonePortState, error) {
	if !fundingOperationID.MatchString(req.IdempotencyKey) || !validPortDetails(req.Details) {
		return phoneRow{}, phonePortState{}, phoneInvalid()
	}
	if err := s.phoneRequireRecent(ctx, h.site, token); err != nil {
		return phoneRow{}, phonePortState{}, err
	}
	row, err := s.store.phoneRecordByID(ctx, h.site.OwnerUserID, h.site.AccountID, req.PortID)
	if err != nil || row == nil || row.KeyID != h.row.KeyID || row.Kind != "port" {
		return phoneRow{}, phonePortState{}, phoneNotFound()
	}
	state, err := phonePortFromRow(*row)
	if err != nil || state.ProviderID == "" {
		return phoneRow{}, phonePortState{}, phoneRefusal("phone_outcome_uncertain")
	}
	if state.Status != "draft" && state.Status != "exception" {
		return phoneRow{}, phonePortState{}, phoneRefusal("phone_port_not_editable")
	}
	return *row, state, nil
}

func (s *Service) phonePortUpdate(ctx context.Context, h keyHolder, token string, req callrules.PhoneRequest) (*callrules.PhoneResult, error) {
	row, state, err := s.phonePortForUpdate(ctx, h, token, req)
	if err != nil {
		return nil, err
	}
	sealed, err := sealPortDetails(req.Details)
	if err != nil {
		return nil, err
	}
	state.DetailsSeal = sealed
	order, err := s.phone.Provider.UpdatePortOrder(ctx, state.ProviderID, providerPortDetails(*req.Details))
	if err != nil {
		return nil, err
	}
	state.apply(order)
	if err := s.savePhonePort(ctx, &row, state, s.now(), false); err != nil {
		return nil, err
	}
	out := phoneRecordResult(s.phone)
	out.Port = &state.PhonePort
	return out, nil
}

func (s *Service) phonePortSubmit(ctx context.Context, h keyHolder, token string, req callrules.PhoneRequest) (*callrules.PhoneResult, error) {
	if !fundingOperationID.MatchString(req.IdempotencyKey) {
		return nil, phoneInvalid()
	}
	if err := s.phoneRequireRecent(ctx, h.site, token); err != nil {
		return nil, err
	}
	row, err := s.store.phoneRecordByID(ctx, h.site.OwnerUserID, h.site.AccountID, req.PortID)
	if err != nil || row == nil || row.KeyID != h.row.KeyID || row.Kind != "port" {
		return nil, phoneNotFound()
	}
	state, err := phonePortFromRow(*row)
	if err != nil || state.ProviderID == "" {
		return nil, phoneRefusal("phone_outcome_uncertain")
	}
	if state.Status != "draft" && state.Status != "exception" {
		out := phoneRecordResult(s.phone)
		out.Port = &state.PhonePort
		return out, nil
	}
	details, err := openPortDetails(state.DetailsSeal)
	if err != nil {
		return nil, err
	}
	if reflect.DeepEqual(details, callrules.PhonePortDetails{}) {
		return nil, phoneRefusal("phone_port_details_required")
	}
	updated, err := s.phone.Provider.UpdatePortOrder(ctx, state.ProviderID, providerPortDetails(details))
	if err != nil {
		return nil, err
	}
	state.apply(updated)
	order, err := s.phone.Provider.SubmitPortOrder(ctx, state.ProviderID)
	if err != nil {
		state.Status = "uncertain"
		_ = s.savePhonePort(ctx, row, state, s.now(), false)
		return nil, err
	}
	state.apply(order)
	if err := s.savePhonePort(ctx, row, state, s.now(), false); err != nil {
		return nil, err
	}
	out := phoneRecordResult(s.phone)
	out.Port = &state.PhonePort
	return out, nil
}

func (s *Service) phoneNewPortedNumber(ctx context.Context, row phoneRow, port phonePortState) error {
	if port.Status != "ported" {
		return nil
	}
	numbers, err := s.store.phoneRecordsByAddress(ctx, "number", port.E164)
	if err != nil {
		return err
	}
	for _, record := range numbers {
		var number callrules.PhoneNumber
		if decodePhoneState(record, &number) == nil && number.Status != "released" {
			return nil
		}
	}
	providerNumber, err := s.phone.Provider.NumberByAddress(ctx, port.E164)
	if err != nil {
		return err
	}
	now := s.now()
	number := phoneNumberValue(providerNumber, s.phone.Name, id.NewShortId(), now)
	number.Provider = s.phone.Name
	number.Status = "billing_pending"
	number.ChargeCents = callrules.PhoneNumberCharge(number.UpfrontCostMicros)
	if err := s.phoneWalletEntry(ctx, callrules.SiteRef{SiteID: row.SiteID, OwnerUserID: row.OwnerUserID, AccountID: row.AccountID}, row.KeyID, "number-port", row.OperationID, number.ChargeCents, false); err != nil {
		return err
	}
	number.ChargedCents = number.ChargeCents
	number.NextChargeAt = now.AddDate(0, 1, 0)
	configured, err := s.phone.Provider.ConfigureNumber(ctx, providerNumber)
	if err != nil {
		return err
	}
	number = mergePhoneNumber(number, configured, s.phone.Name)
	number.ChargedCents = number.ChargeCents
	number.NextChargeAt = now.AddDate(0, 1, 0)
	number.Status = "active"
	record := phoneRow{ID: number.ID, SiteID: row.SiteID, OwnerUserID: row.OwnerUserID, AccountID: row.AccountID, KeyID: row.KeyID, Kind: "number", Provider: s.phone.Name, ExternalID: number.ProviderID, Address: number.E164, OperationID: row.OperationID}
	return s.savePhoneNumber(ctx, &record, number, now, true)
}
