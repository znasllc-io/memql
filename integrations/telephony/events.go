package telephony

import (
	"encoding/json"
	"time"
)

type Event struct {
	ID          string
	Type        string
	OccurredAt  time.Time
	Message     *Message
	NumberOrder *NumberOrder
	PortOrder   *PortOrder
}

func ParseEvent(body []byte) (Event, error) {
	var envelope struct {
		Data struct {
			ID         string          `json:"id"`
			Type       string          `json:"event_type"`
			OccurredAt string          `json:"occurred_at"`
			Payload    json.RawMessage `json:"payload"`
		} `json:"data"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil || envelope.Data.ID == "" || envelope.Data.Type == "" || len(envelope.Data.Payload) == 0 {
		return Event{}, ErrInvalid
	}
	event := Event{ID: envelope.Data.ID, Type: envelope.Data.Type, OccurredAt: telnyxTime(envelope.Data.OccurredAt)}
	switch envelope.Data.Type {
	case "message.received", "message.sent", "message.finalized":
		var raw telnyxMessage
		if err := json.Unmarshal(envelope.Data.Payload, &raw); err != nil || raw.ID == "" {
			return Event{}, ErrInvalid
		}
		message, err := telnyxMessageValue(raw)
		if err != nil {
			return Event{}, err
		}
		event.Message = &message
	case "porting_order.status_changed", "porting_order.new_comment":
		var raw telnyxPortOrder
		if err := json.Unmarshal(envelope.Data.Payload, &raw); err != nil || raw.ID == "" {
			return Event{}, ErrInvalid
		}
		order := telnyxPortValue(raw)
		event.PortOrder = &order
	case "number_order.completed", "number_order.failed", "number_order.status_changed":
		var raw telnyxNumberOrder
		if err := json.Unmarshal(envelope.Data.Payload, &raw); err != nil || raw.ID == "" {
			return Event{}, ErrInvalid
		}
		order, err := telnyxOrderValue(raw)
		if err != nil {
			return Event{}, err
		}
		event.NumberOrder = &order
	default:
		return event, nil
	}
	return event, nil
}
