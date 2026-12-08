package calls

import (
	"context"
	"slices"
	"time"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/integrations/telephony"
)

func phoneGate(id string) string { return "calls.phone." + memql.BareShortId(id) }

func (s *Service) phoneWalletAvailable(ctx context.Context, site callrules.SiteRef, key string, amount int64) error {
	wallet, available, _, err := s.usageWalletSnapshot(ctx, site.OwnerUserID, site.AccountID, site.SiteID, key)
	if err != nil {
		return err
	}
	if wallet == nil || available < amount {
		return phoneRefusal("phone_insufficient_balance")
	}
	return nil
}

func (s *Service) phoneReservedForKey(ctx context.Context, site callrules.SiteRef, key string) (int64, error) {
	var reserved int64
	calls, err := s.store.phoneRecordsForKey(ctx, site.OwnerUserID, site.AccountID, key, "call")
	if err != nil {
		return 0, err
	}
	for _, row := range calls {
		var call callrules.PhoneCall
		if err := decodePhoneState(row, &call); err != nil {
			return 0, err
		}
		if call.EndedAt.IsZero() && phoneActiveCall(call.Status) {
			reserved += max(0, call.ReservedCents-call.ChargedCents)
		} else if call.Status == "billing_pending" {
			seconds := int64(0)
			if !call.AnsweredAt.IsZero() && !call.EndedAt.IsZero() {
				seconds = max(0, int64(call.EndedAt.Sub(call.AnsweredAt).Seconds()))
			}
			reserved += max(0, min(call.ReservedCents, callrules.PhoneCallCharge(seconds))-call.ChargedCents)
		}
	}
	messages, err := s.store.phoneRecordsForKey(ctx, site.OwnerUserID, site.AccountID, key, "message")
	if err != nil {
		return 0, err
	}
	for _, row := range messages {
		var message callrules.PhoneMessage
		if err := decodePhoneState(row, &message); err != nil {
			return 0, err
		}
		if phoneMessagePending(message) {
			reserved += max(0, callrules.PhoneMessageCharge(message.Kind, message.Parts)-message.ChargedCents)
		}
	}
	numbers, err := s.store.phoneRecordsForKey(ctx, site.OwnerUserID, site.AccountID, key, "number")
	if err != nil {
		return 0, err
	}
	for _, row := range numbers {
		var number callrules.PhoneNumber
		if err := decodePhoneState(row, &number); err != nil {
			return 0, err
		}
		if number.Status == "ordering" || number.Status == "order_pending" || number.Status == "configuration_pending" || number.Status == "billing_pending" {
			reserved += max(0, number.ChargeCents-number.ChargedCents)
		}
	}
	return reserved, nil
}

func (s *Service) phoneWalletEntry(ctx context.Context, site callrules.SiteRef, key, reason, operation string, amount int64, credit bool) error {
	if amount < 0 || !fundingOperationID.MatchString(operation) {
		return callrules.ErrInvalid
	}
	if amount == 0 {
		return nil
	}
	id := callrules.HistoryDigest(nil, "phone-wallet-entry", site.SiteID, key, reason, operation)[:32]
	direction := "debit"
	if credit {
		direction = "credit"
	}
	digest := callrules.HistoryDigest(nil, "phone-wallet-request", reason, operation, direction)
	fresh := memql.ContextWithFreshRead(ctx)
	prior, err := s.store.simulatedWalletEntryByID(fresh, site.OwnerUserID, site.AccountID, id)
	if err != nil {
		return err
	}
	if prior != nil {
		if prior.SiteID != site.SiteID || prior.KeyID != key || prior.Kind != "settlement" || prior.RequestDigest != digest {
			return fundingConflict("idempotency_conflict")
		}
		if credit && prior.CreditedCents != amount || !credit && prior.DebitedCents != amount {
			return fundingConflict("idempotency_conflict")
		}
		return nil
	}
	wallet, err := s.simulatedWallet(fresh, site.OwnerUserID, site.AccountID, site.SiteID, key)
	if err != nil || wallet == nil {
		return phoneRefusal("phone_insufficient_balance")
	}
	balance := wallet.BalanceCents
	entry := simulationWalletEntry{ID: id, SiteID: site.SiteID, KeyID: key, Kind: "settlement", RequestDigest: digest, Version: memql.VersionTimeAfter(wallet.Version, s.now()), UsageRemainderUnits: wallet.UsageRemainderUnits, Pass: wallet.Pass}
	if credit {
		balance += amount
		if balance > simulatedMaximumBalanceCents {
			return phoneRefusal("balance_limit")
		}
		entry.BalanceCents = balance
		entry.CreditedCents = amount
	} else {
		if balance < amount {
			return phoneRefusal("phone_insufficient_balance")
		}
		entry.BalanceCents = balance - amount
		entry.DebitedCents = amount
	}
	return s.store.createSimulatedWalletEntry(fresh, site.OwnerUserID, site.AccountID, entry)
}

func (s *Service) phoneDelegation(ctx context.Context, site callrules.SiteRef) (*delegationRow, error) {
	grant, ok := ctx.Value(agentCallContext{}).(string)
	if !ok {
		return nil, nil
	}
	d, err := s.store.delegation(memql.ContextWithFreshRead(ctx), site.OwnerUserID, site.AccountID, grant)
	if err != nil || d == nil {
		return nil, accountRefusal("delegation_inactive")
	}
	if err := s.delegatedEffectAllowed(memql.ContextWithFreshRead(ctx), site, d.KeyID); err != nil {
		return nil, err
	}
	return d, nil
}

func (s *Service) phoneRecipientAllowed(ctx context.Context, site callrules.SiteRef, recipient string) error {
	d, err := s.phoneDelegation(ctx, site)
	if err != nil || d == nil {
		return err
	}
	r := d.State.Request
	if r.AllowAnyPhoneRecipient || slices.Contains(r.PhoneRecipients, recipient) {
		return nil
	}
	return phonePermission()
}

type agentCredentialContext struct{}

func currentPhoneGrant(ctx context.Context) string {
	grant, _ := ctx.Value(agentCallContext{}).(string)
	return grant
}

func (s *Service) reservePhoneDelegation(ctx context.Context, site callrules.SiteRef, token string, req callrules.PhoneRequest, amount int64) error {
	d, err := s.phoneDelegation(ctx, site)
	if err != nil || d == nil {
		return err
	}
	if amount > d.State.Request.MaxCallCents {
		return accountRefusal("delegation_call_limit")
	}
	kind := "message"
	if req.Action == "call_start" {
		kind = "call"
	}
	operation := phoneOperationID(site.SiteID, req.AccountID, kind, req.IdempotencyKey)
	agentReq := callrules.AgentRequest{Action: "phone", IdempotencyKey: operation, Phone: &req}
	if credential, ok := ctx.Value(agentCredentialContext{}).(string); ok {
		token = credential
	}
	_, err = s.reserveDelegated(ctx, site, token, agentReq, "usage", amount)
	return err
}

func (s *Service) settlePhoneDelegation(ctx context.Context, site callrules.SiteRef, nonce, resource string, amount int64, recordedGrant string) error {
	grant, ok := ctx.Value(agentCallContext{}).(string)
	if !ok {
		grant = recordedGrant
	}
	if grant == "" {
		return nil
	}
	operation := callrules.HistoryDigest(nil, "delegation-operation", grant, nonce)[:32]
	release, err := s.gates(ctx, delegationGate(grant))
	if err != nil {
		return err
	}
	defer release()
	// A callback settles only the immutable reservation already made for this effect;
	// expiry or later revocation cannot leave that charge reserved forever or reopen authority.
	d, err := s.store.delegation(memql.ContextWithFreshRead(ctx), site.OwnerUserID, site.AccountID, grant)
	if err != nil || d == nil || d.SiteID != site.SiteID {
		return callrules.ErrNotFound
	}
	for index := range d.State.Operations {
		op := &d.State.Operations[index]
		if op.ID != operation {
			continue
		}
		if op.Amount < amount {
			return accountRefusal("delegation_budget")
		}
		op.Amount = amount
		op.Status = "settled"
		op.RoomID = resource
		return s.store.saveDelegation(ctx, site.OwnerUserID, site.AccountID, d, s.now())
	}
	return callrules.ErrNotFound
}

func phoneProviderCall(call callrules.PhoneCall) telephony.Call {
	return telephony.Call{ProviderID: call.ProviderID, NumberID: call.NumberID, Direction: call.Direction, From: call.From, To: call.To, RoomName: call.RoomName, Identity: call.Identity, Status: call.Status, AnsweredAt: call.AnsweredAt, EndedAt: call.EndedAt, CostMicros: call.ProviderCostMicros, CostKnown: call.ProviderCostKnown}
}

func phonePublicCall(call callrules.PhoneCall) callrules.PhoneCall {
	call.Identity = ""
	call.DelegationID = ""
	return call
}

func phoneTerminalMessage(status string) bool {
	switch status {
	case "delivered", "read", "expired", "sending_failed", "delivery_failed", "cancelled":
		return true
	default:
		return false
	}
}

func phoneActiveCall(status string) bool {
	switch status {
	case "dialing", "ringing", "active", "ending", "uncertain", "billing_pending":
		return true
	default:
		return false
	}
}

func phoneNowMilliseconds(t time.Time) int64 { return t.UTC().UnixMilli() }
