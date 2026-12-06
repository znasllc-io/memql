package calls

import (
	"testing"
	"time"
)

func TestPrivateRoomCodeLifetime(t *testing.T) {
	for value, want := range map[string]time.Duration{
		"1h": time.Hour, "1d": 24 * time.Hour, "7d": 7 * 24 * time.Hour, "30d": 30 * 24 * time.Hour,
	} {
		got, ok := PrivateRoomCodeLifetime(value)
		if !ok || got != want {
			t.Errorf("%q: got %v %v, want %v", value, got, ok, want)
		}
	}
	for _, value := range []string{"", "0", "1", "day", "60d", "forever"} {
		if got, ok := PrivateRoomCodeLifetime(value); ok || got != 0 {
			t.Errorf("%q was accepted: %v %v", value, got, ok)
		}
	}
}

func TestPrivateVisitConfigurationAddsOnlyCurrentCodeGuestSeats(t *testing.T) {
	owner := PrivateVisitConfiguration(1, 60, false)
	withCode := PrivateVisitConfiguration(1, 60, false, 2)
	if owner.ParticipantLimit != 4 || withCode.ParticipantLimit != 6 {
		t.Fatalf("owner-only limit %d and two-guest limit %d are wrong", owner.ParticipantLimit, withCode.ParticipantLimit)
	}
	if withCode.DurationMinutes != owner.DurationMinutes || withCode.Resources != owner.Resources || withCode.RateVersion != owner.RateVersion {
		t.Fatalf("guest seats changed the rest of the configuration: owner %+v, code %+v", owner, withCode)
	}
	four := PrivateVisitConfiguration(0, 60, false, 4)
	if four.ParticipantLimit != 7 || four.Resources {
		t.Fatalf("four guests without a camera: %+v", four)
	}
	if reserve := PreviewReservation(withCode); reserve != 105 {
		t.Fatalf("one-hour reserve with an agent place and two guests: got %d cents, want 105", reserve)
	}
}
