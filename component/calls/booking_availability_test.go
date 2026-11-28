package calls

import (
	"errors"
	"slices"
	"testing"
	"time"
)

func TestBookingDateOverridesUseHostCalendarDates(t *testing.T) {
	s := sampleBookingPage("Asia/Tokyo", time.Monday, "09:00", "12:00")
	s.DateOverrides = []BookingDateOverride{
		{Date: "2026-11-30", Hours: nil},
		{Date: "2026-12-01", Hours: []BookingClockInterval{{"00:00", "00:30"}, {"23:45", "24:00"}}},
	}
	now := bookingInstant(t, "2026-11-29T15:00:00Z")
	p := DefaultPolicy()
	p.ScheduleHorizon = 48 * time.Hour
	slots, err := BookingPageSlots(now, s, "review", 15, p, nil)
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, slot := range slots {
		got = append(got, slot.Format(time.RFC3339))
	}
	want := []string{"2026-11-30T15:00:00Z", "2026-11-30T15:15:00Z", "2026-12-01T14:45:00Z"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %v; want %v", got, want)
	}
	s.Hours = nil // Only specific dates may be offered.
	if err := ValidateBookingPage(s); err != nil {
		t.Fatal(err)
	}
}

func TestBookingNoticeAndBuffersAgainstNativeAndReservedTime(t *testing.T) {
	s := sampleBookingPage("UTC", time.Monday, "09:00", "12:00")
	s.MinimumNoticeMinutes, s.BufferBeforeMinutes, s.BufferAfterMinutes = 30, 15, 30
	now := bookingInstant(t, "2026-11-30T08:45:00Z")
	at := func(clock string) time.Time { return bookingInstant(t, "2026-11-30T"+clock+":00Z") }
	p := DefaultPolicy()
	p.ScheduleHorizon = 4 * time.Hour
	p.MaxUpcomingScheduled = 2
	busy := []Interval{{at("10:00"), at("10:15")}}
	existing := Interval{at("10:00"), at("10:30")}
	slots, err := BookingPageSlots(now, s, "review", 15, p, busy, existing)
	if err != nil {
		t.Fatal(err)
	}
	for _, invalid := range []string{"09:00", "09:30", "09:45", "10:00", "10:15", "10:30"} {
		if slices.Contains(slots, at(invalid)) {
			t.Errorf("unexpected slot %s", invalid)
		}
	}
	for _, valid := range []string{"09:15", "10:45", "11:45"} {
		if !slices.Contains(slots, at(valid)) {
			t.Errorf("missing boundary slot %s", valid)
		}
	}
}

func TestBookingAvailabilityRulesValidation(t *testing.T) {
	for _, constraints := range []BookingAvailabilityRules{
		{MinimumNoticeMinutes: -1}, {MinimumNoticeMinutes: maxBookingNoticeMinutes + 1},
		{BufferAfterMinutes: -1}, {BufferBeforeMinutes: MaxBookingBufferMinutes + 1},
		{DateOverrides: []BookingDateOverride{{Date: "2026-02-29"}}},
		{DateOverrides: []BookingDateOverride{{Date: "2026-11-30"}, {Date: "2026-11-30"}}},
		{DateOverrides: []BookingDateOverride{{Date: "2026-11-30", Hours: []BookingClockInterval{{"12:00", "11:45"}}}}},
		{DateOverrides: []BookingDateOverride{{Date: "2026-11-30", Hours: []BookingClockInterval{{"09:00", "10:00"}, {"09:45", "10:30"}}}}},
	} {
		s := sampleBookingPage("UTC", time.Monday, "09:00", "17:00")
		s.BookingAvailabilityRules = constraints
		if err := ValidateBookingPage(s); !errors.Is(err, ErrInvalid) {
			t.Fatalf("accepted invalid rules %#v: %v", constraints, err)
		}
	}
}
