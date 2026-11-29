package calls

import (
	"slices"
	"testing"
	"time"
)

func TestImportedCalendarLimitsSlotsWithoutConsumingNativeBookingQuota(t *testing.T) {
	at := func(s string) time.Time { return bookingInstant(t, "2026-11-30T"+s+":00Z") }
	settings := sampleBookingPage("UTC", time.Monday, "09:00", "12:00")
	policy := DefaultPolicy()
	policy.MaxUpcomingScheduled = 1
	settings.BufferBeforeMinutes = 15
	settings.ImportedCalendar = &ImportedBusyCalendar{
		From: at("08:45").Unix(), Until: at("11:00").Unix(), Zone: "UTC",
		Busy: [][]int64{{at("09:30").Unix(), at("10:00").Unix()}, {at("10:45").Unix(), at("11:00").Unix()}},
	}
	slots, err := BookingPageSlots(at("08:00"), settings, "review", 30, policy, nil)
	if err != nil || !slices.Equal(slots, []time.Time{at("09:00"), at("10:15")}) {
		t.Fatalf("calendar gaps plus before-buffer: %v, %v", slots, err)
	}
	slots, err = BookingPageSlots(at("08:00"), settings, "review", 30, policy, []Interval{{at("11:00"), at("11:30")}})
	if err != nil || len(slots) != 0 {
		t.Fatalf("native quota still applies: %v, %v", slots, err)
	}
}

func TestImportedCalendarRequiresBoundedMergedIntervals(t *testing.T) {
	for _, c := range []ImportedBusyCalendar{
		{0, 3600, "Mars/City", [][]int64{}}, {0, 91 * 86400, "UTC", [][]int64{}},
		{0, 5000, "UTC", [][]int64{{0, 10}, {10, 20}}}, {0, 5000, "UTC", [][]int64{{4, 2}}},
		{0, 5000, "UTC", [][]int64{{4, 5001}}}, {0, 5000, "UTC", [][]int64{{4, 10, 20}}},
		{0, 5000, "UTC", make([][]int64, 257)}, {0, 5000, "UTC", nil},
	} {
		if err := c.validate(); err == nil {
			t.Fatal("accepted invalid calendar")
		}
	}
}
