package calls

import (
	"context"
	"errors"
	"fmt"
	"time"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/integrations/telephony"
)

func phoneHolderForRow(row phoneRow) keyHolder {
	return keyHolder{site: callrules.SiteRef{SiteID: row.SiteID, OwnerUserID: row.OwnerUserID, AccountID: row.AccountID}, row: &sessionRow{KeyID: row.KeyID}}
}

func (s *Service) reconcilePhone(ctx context.Context) error {
	if s.phone.Provider == nil {
		return nil
	}
	rows, err := s.store.phonePendingRecords(ctx)
	if err != nil {
		return err
	}
	failed := 0
	for _, row := range rows {
		itemCtx, cancel := context.WithTimeout(ctx, mediaCallBound)
		err := s.reconcilePhoneRecord(itemCtx, row)
		cancel()
		if err != nil {
			failed++
			s.logger.Warn("calls: phone record needs another reconciliation pass", "recordId", row.ID, "kind", row.Kind, "reason", cleanPhoneError(err))
		}
	}
	if failed > 0 {
		return fmt.Errorf("calls: %d phone records could not be reconciled", failed)
	}
	return nil
}

func (s *Service) reconcilePhoneRecord(ctx context.Context, row phoneRow) error {
	release, err := s.gates(ctx, keyGate(row.KeyID))
	if err != nil {
		return err
	}
	defer release()
	h := phoneHolderForRow(row)
	switch row.Kind {
	case "number":
		return s.reconcilePhoneNumber(ctx, h, row)
	case "message":
		message, err := phoneMessageFromRow(row)
		if err != nil {
			return err
		}
		if message.Status == "billing_pending" {
			_, err = s.phoneMessageApply(ctx, h, row, message, providerMessageValue(message))
			return err
		}
		if message.ProviderID != "" {
			_, err = s.phoneMessageRefresh(ctx, h, row, message)
			return err
		}
		_, err = s.phoneMessageDispatch(ctx, h, row, message)
		return err
	case "call":
		return s.reconcilePhoneCall(ctx, h, row)
	case "port":
		return s.reconcilePhonePort(ctx, h, row)
	default:
		return nil
	}
}

func (s *Service) reconcilePhoneNumber(ctx context.Context, h keyHolder, row phoneRow) error {
	state, err := phoneNumberRowFrom(row)
	if err != nil {
		return err
	}
	if state.Status == "active" || state.Status == "suspended" {
		if state.NextChargeAt.IsZero() || s.now().Before(state.NextChargeAt) {
			return nil
		}
		amount := callrules.PhoneNumberCharge(0)
		operation := row.OperationID + "-" + state.NextChargeAt.Format("20060102")
		if err := s.phoneWalletEntry(ctx, h.site, h.row.KeyID, "number-renewal", operation, amount, false); err != nil {
			state.Status = "suspended"
			state.Error = "number renewal needs available balance"
			return s.savePhoneNumberState(ctx, &row, state, s.now(), false)
		}
		state.ChargedCents += amount
		state.NextChargeAt = state.NextChargeAt.AddDate(0, 1, 0)
		state.Status = "active"
		state.Error = ""
		return s.savePhoneNumberState(ctx, &row, state, s.now(), false)
	}
	if state.Status == "releasing" {
		if err := s.phone.Provider.ReleaseNumber(ctx, phoneProviderNumber(state.PhoneNumber)); err != nil {
			return err
		}
		state.Status = "released"
		return s.savePhoneNumberState(ctx, &row, state, s.now(), false)
	}
	_, err = s.phoneOrderExisting(ctx, h, row, state)
	return err
}

func providerMessageValue(message callrules.PhoneMessage) telephony.Message {
	return telephony.Message{ProviderID: message.ProviderID, NumberID: message.NumberID, Direction: message.Direction, From: message.From, To: message.To, Kind: message.Kind, Text: message.Text, MediaURLs: append([]string{}, message.MediaURLs...), Status: message.Status, Parts: message.Parts, CostMicros: message.ProviderCostMicros, CostKnown: message.ProviderCostKnown, AutoResponse: message.AutoResponse, ReceivedAt: message.CreatedAt, FinalizedAt: message.FinalizedAt}
}

func (s *Service) reconcilePhoneCall(ctx context.Context, h keyHolder, row phoneRow) error {
	state, err := phoneCallStateFromRow(row)
	if err != nil {
		return err
	}
	if state.Status == "billing_pending" && !state.EndedAt.IsZero() {
		_, err := s.phoneCallFinalize(ctx, h, row, state)
		return err
	}
	if state.ProviderID == "" && state.Identity == "" {
		if state.Status == "uncertain" && s.now().Sub(state.CreatedAt) > 15*time.Minute {
			state.Status = "review_required"
			state.Error = "provider outcome could not be found; do not redial automatically"
			return s.savePhoneCall(ctx, &row, state, s.now(), false)
		}
		return nil
	}
	response, err := s.phone.Provider.Call(ctx, phoneProviderCall(state.PhoneCall))
	if errors.Is(err, telephony.ErrNotFound) {
		if s.now().Sub(state.CreatedAt) < 2*time.Minute {
			return nil
		}
		state.EndedAt = s.now()
		_, err = s.phoneCallFinalize(ctx, h, row, state)
		return err
	}
	if err != nil {
		return err
	}
	if response.Status == "ended" || response.Status == "hangup" || response.Status == "failed" {
		_, err = s.phoneCallApply(ctx, h, row, state, response, false)
		return err
	}
	maxMinutes := int(state.ReservedCents / callrules.CurrentPhoneLimits().CallMinuteCents)
	if maxMinutes > 0 && !state.AnsweredAt.IsZero() && s.now().Sub(state.AnsweredAt) > time.Duration(maxMinutes)*time.Minute {
		if err := s.phone.Provider.EndCall(ctx, phoneProviderCall(state.PhoneCall)); err != nil {
			return err
		}
		state.EndedAt = s.now()
		_, err = s.phoneCallFinalize(ctx, h, row, state)
		return err
	}
	_, err = s.phoneCallApply(ctx, h, row, state, response, false)
	return err
}

func (s *Service) reconcilePhonePort(ctx context.Context, h keyHolder, row phoneRow) error {
	state, err := phonePortFromRow(row)
	if err != nil {
		return err
	}
	var order telephony.PortOrder
	if state.ProviderID != "" {
		order, err = s.phone.Provider.PortOrder(ctx, state.ProviderID)
	} else {
		order, err = s.phone.Provider.PortOrderByReference(ctx, row.OperationID)
	}
	if errors.Is(err, telephony.ErrNotFound) && s.now().Sub(state.CreatedAt) > 15*time.Minute {
		state.Status = "review_required"
		return s.savePhonePort(ctx, &row, state, s.now(), false)
	}
	if err != nil {
		return err
	}
	state.apply(order)
	if state.Status == "ported" {
		if err := s.phoneNewPortedNumber(ctx, row, state); err != nil {
			state.Status = "activation_pending"
			if saveErr := s.savePhonePort(ctx, &row, state, s.now(), false); saveErr != nil {
				return saveErr
			}
			return err
		}
	}
	return s.savePhonePort(ctx, &row, state, s.now(), false)
}
