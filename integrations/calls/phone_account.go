package calls

import (
	"context"
	"reflect"
	"strings"
	"time"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/integrations/telephony"
)

func validPhoneRequest(req callrules.PhoneRequest) bool {
	if req.Action == "" || req.AccountID == "" || len(req.AccountID) > 128 {
		return false
	}
	want := callrules.PhoneRequest{Action: req.Action, AccountID: req.AccountID}
	switch req.Action {
	case "snapshot":
	case "search":
		want.CountryCode, want.AreaCode, want.NumberType, want.Limit = req.CountryCode, req.AreaCode, req.NumberType, req.Limit
	case "order":
		want.E164, want.CountryCode, want.IdempotencyKey = req.E164, req.CountryCode, req.IdempotencyKey
	case "release":
		want.NumberID, want.IdempotencyKey = req.NumberID, req.IdempotencyKey
	case "port_check":
		want.E164 = req.E164
	case "port_create":
		want.E164, want.IdempotencyKey, want.Details = req.E164, req.IdempotencyKey, req.Details
	case "port_update":
		want.PortID, want.IdempotencyKey, want.Details = req.PortID, req.IdempotencyKey, req.Details
	case "port_submit":
		want.PortID, want.IdempotencyKey = req.PortID, req.IdempotencyKey
	case "consent_set":
		want.E164, want.ConsentStatus, want.Reason = req.E164, req.ConsentStatus, req.Reason
	case "message_send":
		want.NumberID, want.To, want.Text, want.MediaURLs, want.IdempotencyKey = req.NumberID, req.To, req.Text, req.MediaURLs, req.IdempotencyKey
	case "call_start":
		want.NumberID, want.To, want.MaxMinutes, want.IdempotencyKey = req.NumberID, req.To, req.MaxMinutes, req.IdempotencyKey
	case "call_join":
		want.CallID = req.CallID
	case "call_end":
		want.CallID, want.IdempotencyKey = req.CallID, req.IdempotencyKey
	default:
		return false
	}
	return reflect.DeepEqual(req, want)
}

func (s *Service) phoneHolder(ctx context.Context, site callrules.SiteRef, token string, req callrules.PhoneRequest) (keyHolder, *Key, error) {
	h, err := s.authenticatedKey(ctx, callrules.Session{Site: site, Token: token})
	if err != nil {
		return h, nil, err
	}
	if h.row.KeyID != req.AccountID {
		return h, nil, fundingConflict("account_changed")
	}
	key, err := s.store.keyByID(ctx, site.OwnerUserID, site.AccountID, h.row.KeyID)
	if err != nil || key == nil || key.SiteID != site.SiteID {
		return h, nil, callrules.ErrNoSession
	}
	if ctx.Value(agentCallContext{}) != nil {
		if _, err := s.phoneDelegation(ctx, site); err != nil {
			return h, nil, err
		}
	} else if !ownAccountSession(h.row, h.row.KeyID, s.now()) {
		return h, nil, accountRefusal("passkey_required")
	}
	if req.Action != "snapshot" && !keyActive(key.Status) {
		return h, nil, accountRefusal("key_unavailable")
	}
	return h, key, nil
}

func (s *Service) phoneRequireRecent(ctx context.Context, site callrules.SiteRef, token string) error {
	if ctx.Value(agentCallContext{}) != nil {
		return phonePermission()
	}
	_, _, _, err := s.recentlyVerified(ctx, site, token)
	return err
}

func (s *Service) phoneAccount(ctx context.Context, site callrules.SiteRef, token string, req callrules.PhoneRequest) (*callrules.PhoneResult, error) {
	if s.phone.Provider == nil {
		return nil, phoneUnavailable()
	}
	if !validPhoneRequest(req) {
		return nil, phoneInvalid()
	}
	h, _, err := s.phoneHolder(ctx, site, token, req)
	if err != nil {
		return nil, err
	}
	if req.Action != "snapshot" && req.Action != "search" && req.Action != "port_check" {
		// The payer's existing key gate makes the balance check, durable reservation,
		// bounded provider effect and receipt one account decision on every replica.
		release, err := s.gates(ctx, keyGate(h.row.KeyID))
		if err != nil {
			return nil, err
		}
		defer release()
	}
	switch req.Action {
	case "snapshot":
		return s.phoneSnapshot(ctx, h)
	case "search":
		return s.phoneSearch(ctx, req)
	case "order":
		return s.phoneOrder(ctx, h, token, req)
	case "release":
		return s.phoneRelease(ctx, h, token, req)
	case "port_check":
		return s.phonePortCheck(ctx, req)
	case "port_create":
		return s.phonePortCreate(ctx, h, token, req)
	case "port_update":
		return s.phonePortUpdate(ctx, h, token, req)
	case "port_submit":
		return s.phonePortSubmit(ctx, h, token, req)
	case "consent_set":
		return s.phoneConsentSet(ctx, h, token, req)
	case "message_send":
		return s.phoneMessageSend(ctx, h, token, req)
	case "call_start":
		return s.phoneCallStart(ctx, h, token, req)
	case "call_join":
		return s.phoneCallJoin(ctx, h, req)
	case "call_end":
		return s.phoneCallEnd(ctx, h, token, req)
	default:
		return nil, phoneInvalid()
	}
}

func (s *Service) phoneAgent(ctx context.Context, site callrules.SiteRef, token string, sess callrules.Session, req callrules.PhoneRequest) (*callrules.PhoneResult, error) {
	if callrules.PhoneActionScope(req.Action) == "" {
		return nil, phonePermission()
	}
	ctx = context.WithValue(ctx, agentCredentialContext{}, token)
	return s.phoneAccount(ctx, site, sess.Token, req)
}

func phoneBaseResult(settings PhoneSettings) callrules.PhoneResult {
	name := settings.Name
	if name == "" {
		name = "telnyx"
	}
	return callrules.PhoneResult{Provider: name, Simulated: settings.Simulated, Limits: callrules.CurrentPhoneLimits(), Numbers: []callrules.PhoneNumber{}, Messages: []callrules.PhoneMessage{}, Calls: []callrules.PhoneCall{}, Ports: []callrules.PhonePort{}, Consents: []callrules.PhoneConsent{}}
}

func (s *Service) phoneSnapshot(ctx context.Context, h keyHolder) (*callrules.PhoneResult, error) {
	out := phoneBaseResult(s.phone)
	for _, kind := range []string{"number", "message", "call", "port", "consent"} {
		rows, err := s.store.phoneRecordsForKey(ctx, h.site.OwnerUserID, h.site.AccountID, h.row.KeyID, kind)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			switch kind {
			case "number":
				var value callrules.PhoneNumber
				if err := decodePhoneState(row, &value); err != nil {
					return nil, err
				}
				out.Numbers = append(out.Numbers, value)
			case "message":
				var value callrules.PhoneMessage
				if err := decodePhoneState(row, &value); err != nil {
					return nil, err
				}
				out.Messages = append(out.Messages, value)
			case "call":
				var value callrules.PhoneCall
				if err := decodePhoneState(row, &value); err != nil {
					return nil, err
				}
				out.Calls = append(out.Calls, phonePublicCall(value))
			case "port":
				var value callrules.PhonePort
				if err := decodePhoneState(row, &value); err != nil {
					return nil, err
				}
				out.Ports = append(out.Ports, value)
			case "consent":
				var value callrules.PhoneConsent
				if err := decodePhoneState(row, &value); err != nil {
					return nil, err
				}
				out.Consents = append(out.Consents, value)
			}
		}
	}
	if len(out.Numbers) > 100 {
		out.Numbers = out.Numbers[:100]
	}
	if len(out.Messages) > 100 {
		out.Messages = out.Messages[:100]
	}
	if len(out.Calls) > 100 {
		out.Calls = out.Calls[:100]
	}
	if len(out.Ports) > 20 {
		out.Ports = out.Ports[:20]
	}
	return &out, nil
}

func (s *Service) phoneSearch(ctx context.Context, req callrules.PhoneRequest) (*callrules.PhoneResult, error) {
	country := strings.ToUpper(strings.TrimSpace(req.CountryCode))
	if country == "" {
		country = "US"
	}
	limit := req.Limit
	if limit == 0 {
		limit = 10
	}
	if limit < 1 || limit > 20 || len(req.AreaCode) > 10 || strings.IndexFunc(req.AreaCode, func(r rune) bool { return r < '0' || r > '9' }) >= 0 {
		return nil, phoneInvalid()
	}
	found, err := s.phone.Provider.SearchNumbers(ctx, phoneNumberQuery(req, country, limit))
	if err != nil {
		return nil, err
	}
	out := phoneBaseResult(s.phone)
	for _, n := range found {
		number := phoneNumberValue(n, s.phone.Name, "", s.now())
		out.Available = append(out.Available, number)
	}
	return &out, nil
}

func phoneNumberQuery(req callrules.PhoneRequest, country string, limit int) telephony.NumberQuery {
	return telephony.NumberQuery{CountryCode: country, AreaCode: req.AreaCode, Contains: req.E164, Type: req.NumberType, Limit: limit}
}

func phoneNumberValue(value telephony.Number, provider, id string, now time.Time) callrules.PhoneNumber {
	return callrules.PhoneNumber{
		ID: id, ProviderID: value.ProviderID, OrderID: value.OrderID, Provider: provider, E164: value.E164, Type: value.Type,
		CountryCode: value.CountryCode, Region: value.Region, Status: value.Status, RequirementsStatus: value.RequirementsStatus,
		Capabilities: append([]string{}, value.Capabilities...), MonthlyCostMicros: value.MonthlyCostMicros,
		UpfrontCostMicros: value.UpfrontCostMicros, ChargeCents: callrules.PhoneNumberCharge(value.UpfrontCostMicros),
		CreatedAt: now.UTC(), UpdatedAt: now.UTC(),
	}
}

func mergePhoneNumber(current callrules.PhoneNumber, value telephony.Number, provider string) callrules.PhoneNumber {
	merged := phoneNumberValue(value, provider, current.ID, current.CreatedAt)
	if merged.ProviderID == "" {
		merged.ProviderID = current.ProviderID
	}
	if merged.OrderID == "" {
		merged.OrderID = current.OrderID
	}
	if merged.E164 == "" {
		merged.E164 = current.E164
	}
	if merged.Type == "" {
		merged.Type = current.Type
	}
	if merged.CountryCode == "" {
		merged.CountryCode = current.CountryCode
	}
	if merged.Region == "" {
		merged.Region = current.Region
	}
	if merged.RequirementsStatus == "" {
		merged.RequirementsStatus = current.RequirementsStatus
	}
	if len(merged.Capabilities) == 0 {
		merged.Capabilities = append([]string{}, current.Capabilities...)
	}
	if merged.MonthlyCostMicros == 0 {
		merged.MonthlyCostMicros = current.MonthlyCostMicros
	}
	if merged.UpfrontCostMicros == 0 {
		merged.UpfrontCostMicros = current.UpfrontCostMicros
	}
	merged.ChargeCents, merged.ChargedCents = current.ChargeCents, current.ChargedCents
	merged.NextChargeAt = current.NextChargeAt
	return merged
}

func phoneRecordResult(settings PhoneSettings) *callrules.PhoneResult {
	out := phoneBaseResult(settings)
	return &out
}

func phoneRecordVersion(now, prior time.Time) time.Time {
	if prior.IsZero() {
		return persistedCallTime(now)
	}
	return persistedCallTime(memql.VersionTimeAfter(prior, now))
}
