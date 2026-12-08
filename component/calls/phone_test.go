package calls

import (
	"testing"
)

func TestPhonePreviewRates(t *testing.T) {
	t.Parallel()
	limits := CurrentPhoneLimits()
	if limits.RateVersion != PhoneRateVersion || limits.NumberMonthlyCents != 200 || limits.CallMinuteCents != 2 {
		t.Fatalf("limits = %+v", limits)
	}
	if got := PhoneNumberCharge(0); got != 200 {
		t.Fatalf("number charge = %d", got)
	}
	if got := PhoneNumberCharge(10_001); got != 202 {
		t.Fatalf("number charge with upfront = %d", got)
	}
	if got := PhoneCallReservation(30); got != 60 {
		t.Fatalf("call reservation = %d", got)
	}
	if got := PhoneCallReservation(31); got != 0 {
		t.Fatalf("over-limit reservation = %d", got)
	}
	for seconds, want := range map[int64]int64{0: 0, 1: 2, 59: 2, 60: 2, 61: 4, 90: 4} {
		if got := PhoneCallCharge(seconds); got != want {
			t.Errorf("call charge %d = %d, want %d", seconds, got, want)
		}
	}
	if got := PhoneMessageCharge("SMS", 3); got != 3 {
		t.Fatalf("SMS charge = %d", got)
	}
	if got := PhoneMessageCharge("MMS", 2); got != 10 {
		t.Fatalf("MMS charge = %d", got)
	}
	if got := PhoneMessageCharge("RCS", 2); got != 0 {
		t.Fatalf("unsupported message charge = %d", got)
	}
}

func TestPhoneAgentScopes(t *testing.T) {
	t.Parallel()
	for action, want := range map[string]string{"snapshot": "phone_read", "message_send": "phone_message", "call_start": "phone_call", "call_join": "phone_call", "call_end": "phone_call", "order": "", "release": "", "port_submit": "", "unknown": ""} {
		if got := PhoneActionScope(action); got != want {
			t.Errorf("scope %q = %q, want %q", action, got, want)
		}
	}
}

func TestPhoneTextBoundary(t *testing.T) {
	t.Parallel()
	if !ValidPhoneText("hello") || ValidPhoneText("bad\x00text") || ValidPhoneText(string(make([]byte, PhoneMaxMessageBytes+1))) {
		t.Fatal("phone text validation boundary is wrong")
	}
}
