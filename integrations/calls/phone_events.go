package calls

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/znasllc-io/memql/component/auth"
	callrules "github.com/znasllc-io/memql/component/calls"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	memqlsync "github.com/znasllc-io/memql/component/memql/sync"
	"github.com/znasllc-io/memql/integrations/telephony"
)

const (
	TelnyxWebhookSource   = "telnyx"
	applyTelnyxAutomation = "applyTelnyxEvent"
)

func (s *Service) applyTelnyxEvent(ctx context.Context, event telephony.Event) (string, error) {
	switch event.Type {
	case "message.received":
		if event.Message == nil {
			return "", telephony.ErrInvalid
		}
		_, err := s.phoneInboundMessage(ctx, *event.Message)
		if errors.Is(err, callrules.ErrNotFound) {
			return "ignored", nil
		}
		return "applied", err
	case "message.sent", "message.finalized":
		if event.Message == nil {
			return "", telephony.ErrInvalid
		}
		row, err := s.store.phoneRecordByExternalID(ctx, "message", event.Message.ProviderID)
		if err != nil {
			return "", err
		}
		if row == nil {
			return "ignored", nil
		}
		release, err := s.gates(ctx, keyGate(row.KeyID))
		if err != nil {
			return "", err
		}
		defer release()
		row, err = s.store.phoneRecordByID(ctx, row.OwnerUserID, row.AccountID, row.ID)
		if err != nil || row == nil {
			return "ignored", err
		}
		current, err := phoneMessageFromRow(*row)
		if err != nil {
			return "", err
		}
		_, err = s.phoneMessageApply(ctx, phoneHolderForRow(*row), *row, current, *event.Message)
		return "applied", err
	case "number_order.completed", "number_order.failed", "number_order.status_changed":
		if event.NumberOrder == nil || event.NumberOrder.CustomerReference == "" {
			return "", telephony.ErrInvalid
		}
		row, err := s.store.phoneRecordByOperationGlobal(ctx, "number", event.NumberOrder.CustomerReference)
		if err != nil {
			return "", err
		}
		if row == nil {
			return "ignored", nil
		}
		release, err := s.gates(ctx, keyGate(row.KeyID))
		if err != nil {
			return "", err
		}
		defer release()
		row, err = s.store.phoneRecordByID(ctx, row.OwnerUserID, row.AccountID, row.ID)
		if err != nil || row == nil {
			return "ignored", err
		}
		state, err := phoneNumberRowFrom(*row)
		if err != nil {
			return "", err
		}
		_, err = s.phoneOrderApply(ctx, phoneHolderForRow(*row), *row, state, *event.NumberOrder)
		return "applied", err
	case "porting_order.status_changed", "porting_order.new_comment":
		if event.PortOrder == nil {
			return "", telephony.ErrInvalid
		}
		row, err := s.store.phoneRecordByExternalID(ctx, "port", event.PortOrder.ProviderID)
		if err != nil {
			return "", err
		}
		if row == nil {
			return "ignored", nil
		}
		release, err := s.gates(ctx, keyGate(row.KeyID))
		if err != nil {
			return "", err
		}
		defer release()
		row, err = s.store.phoneRecordByID(ctx, row.OwnerUserID, row.AccountID, row.ID)
		if err != nil || row == nil {
			return "ignored", err
		}
		current, err := phonePortFromRow(*row)
		if err != nil {
			return "", err
		}
		order, err := s.phone.Provider.PortOrder(ctx, event.PortOrder.ProviderID)
		if err != nil {
			return "", err
		}
		current.apply(order)
		if current.Status == "ported" {
			if err := s.phoneNewPortedNumber(ctx, *row, current); err != nil {
				current.Status = "activation_pending"
				_ = s.savePhonePort(ctx, row, current, s.now(), false)
				return "", err
			}
		}
		return "applied", s.savePhonePort(ctx, row, current, s.now(), false)
	default:
		return "ignored", nil
	}
}

func (i *Integration) handleApplyTelnyxEvent(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	ac, ok := auth.AccessFromContext(ctx)
	if !ok || ac == nil || !auth.IsEngineAutomationActor(ac, applyTelnyxAutomation) || !auth.OriginFromContext(ctx).IsInternal() {
		return nil, refuse("Telnyx webhooks are applied only by the engine's own applyTelnyxEvent automation.")
	}
	requestID := strings.TrimSpace(asString(args["requestId"]))
	if requestID == "" {
		return nil, refuse("callsApplyTelnyxEvent requires requestId.")
	}
	d, err := i.store.deliveryByID(ctx, requestID)
	if err != nil || d == nil {
		return nil, fmt.Errorf("calls: staged Telnyx delivery is unavailable")
	}
	reply := func(outcome string) ([]memorynodes.MemoryNode, error) {
		return i.node("telnyx-event:"+d.ID, map[string]any{"requestId": d.ID, "outcome": outcome})
	}
	if d.Source != TelnyxWebhookSource {
		return reply("not_mine")
	}
	if d.Status != "" && d.Status != inboundReceived {
		return reply("already_worked")
	}
	if !d.SignatureVerified || d.VerifiedBy != memqlsync.VerifiedByEnv {
		return nil, i.failPhoneDelivery(ctx, d, "Telnyx delivery was not verified by its configured Ed25519 source")
	}
	event, err := telephony.ParseEvent([]byte(d.Body))
	if err != nil {
		return nil, i.failPhoneDelivery(ctx, d, "Telnyx delivery has no valid event envelope")
	}
	outcome, err := i.service.applyTelnyxEvent(ctx, event)
	if err != nil {
		return nil, i.failPhoneDelivery(ctx, d, "Telnyx event could not be applied; reconciliation will retry the resource")
	}
	if err := i.store.stampDelivery(ctx, d.ID, "processed", "", i.now()); err != nil {
		return nil, err
	}
	return reply(outcome)
}

func (i *Integration) failPhoneDelivery(ctx context.Context, d *delivery, reason string) error {
	if err := i.store.stampDelivery(ctx, d.ID, "failed", reason, i.now()); err != nil {
		return err
	}
	return fmt.Errorf("calls: Telnyx delivery was not applied: %s", reason)
}
