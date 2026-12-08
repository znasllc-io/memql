package telephony

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestParseTelnyxEvents(t *testing.T) {
	event, err := ParseEvent([]byte(`{"data":{"id":"event-1","event_type":"message.received","occurred_at":"2026-12-06T12:00:00.123Z","payload":{"id":"message-1","direction":"inbound","type":"SMS","from":{"phone_number":"+15550100200","status":"received"},"to":[{"phone_number":"+15550100100"}],"text":"STOP","parts":1,"cost":{"amount":"0.005","currency":"USD"},"received_at":"2026-12-06T12:00:00Z"}}}`))
	require.NoError(t, err)
	require.Equal(t, "event-1", event.ID)
	require.Equal(t, "message.received", event.Type)
	require.NotNil(t, event.Message)
	require.Equal(t, "+15550100200", event.Message.From)
	require.Equal(t, "+15550100100", event.Message.To)
	require.Equal(t, "received", event.Message.Status)
	require.Equal(t, int64(5_000), event.Message.CostMicros)
	require.Equal(t, 123_000_000, event.OccurredAt.Nanosecond())

	order, err := ParseEvent([]byte(`{"data":{"id":"event-2","event_type":"number_order.completed","payload":{"id":"order-1","status":"success","customer_reference":"operation-1","phone_numbers":[{"id":"number-1","phone_number":"+15550100100","status":"success"}]}}}`))
	require.NoError(t, err)
	require.Equal(t, "operation-1", order.NumberOrder.CustomerReference)
	require.Equal(t, "number-1", order.NumberOrder.Number.ProviderID)

	port, err := ParseEvent([]byte(`{"data":{"id":"event-3","event_type":"porting_order.status_changed","payload":{"id":"port-1","status":{"value":"in-process"},"phone_numbers":[{"phone_number":"+15550100200"}]}}}`))
	require.NoError(t, err)
	require.Equal(t, "in-process", port.PortOrder.Status)

	unknown, err := ParseEvent([]byte(`{"data":{"id":"event-4","event_type":"future.event","payload":{"id":"future-1"}}}`))
	require.NoError(t, err)
	require.Equal(t, "future.event", unknown.Type)
	require.Nil(t, unknown.Message)
}

func TestParseTelnyxEventRefusesMalformedOrAmbiguousPayloads(t *testing.T) {
	for _, body := range []string{
		``, `{}`, `not-json`, `{"data":{"id":"event","event_type":"message.received"}}`,
		`{"data":{"id":"event","event_type":"message.received","payload":{}}}`,
		`{"data":{"id":"event","event_type":"porting_order.status_changed","payload":{}}}`,
		`{"data":{"id":"event","event_type":"number_order.completed","payload":{}}}`,
	} {
		_, err := ParseEvent([]byte(body))
		require.ErrorIs(t, err, ErrInvalid, body)
	}
}

func TestDecimalAndProviderCostsAreExact(t *testing.T) {
	for value, expected := range map[string]int64{"0": 0, "1.005": 1_005_000, "0.000001": 1, "1.0000000": 1_000_000} {
		actual, err := ParseDecimalMicros(value)
		require.NoError(t, err)
		require.Equal(t, expected, actual)
	}
	for _, value := range []string{"", ".", ".01", "-1", "one", "1.0000001", "999999999999999999999"} {
		_, err := ParseDecimalMicros(value)
		require.Error(t, err, value)
	}
	_, err := telnyxMessageValue(telnyxMessage{ID: "message", Cost: &struct {
		Amount   string `json:"amount"`
		Currency string `json:"currency"`
	}{Amount: "0.01", Currency: "EUR"}})
	require.Error(t, err)
}
