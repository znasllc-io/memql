package calls

import (
	"testing"
	"time"
)

func TestBookingConfirmationStatusReadReportsStaleAttemptsAsUnknown(t *testing.T) {
	sentAt := time.Date(2026, 11, 28, 9, 30, 0, 0, time.UTC)
	receipt := invitationReceipt{Status: "attempting", AttemptedAt: sentAt}
	for _, tc := range []struct {
		after time.Duration
		want  string
	}{
		{invitationSendLimit - time.Nanosecond, "pending"},
		{invitationSendLimit, "unknown"},
		{24 * time.Hour, "unknown"},
	} {
		if got := bookingReceiptStatus(receipt, sentAt.Add(tc.after)); got != tc.want {
			t.Errorf("status after %s = %q, want %q", tc.after, got, tc.want)
		}
	}
}
