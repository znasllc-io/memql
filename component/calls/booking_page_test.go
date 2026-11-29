package calls

import (
	"errors"
	"slices"
	"testing"
	"time"
)

func sampleBookingPage(zone string, day time.Weekday, start, end string) BookingPageSettings {
	return BookingPageSettings{
		Title: "Meet with Robin", TimeZone: zone,
		Hours: []BookingHours{{Weekday: int(day), Start: start, End: end}},
		Types: []BookingType{{ID: "review", Title: "Review", Format: "one-on-one", Durations: []int{15, 30, 60}}},
	}
}

func bookingInstant(t *testing.T, date string) time.Time {
	t.Helper()
	v, err := time.Parse(time.RFC3339, date)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestBookingPageDaylightSavingAndDateLine(t *testing.T) {
	for _, tc := range []struct {
		name, host, guest, now, start, end string
		weekday                            time.Weekday
		minutes                            int
		want                               []string
	}{
		{"host Monday becomes guest Tuesday", "America/Phoenix", "Asia/Tokyo", "2026-11-30T00:00:00Z", "09:00", "09:30", time.Monday, 30, []string{"2026-12-01 01:00 +0900"}},
		{"host Tuesday becomes guest Monday", "Asia/Tokyo", "America/Phoenix", "2026-11-30T12:00:00Z", "09:00", "09:30", time.Tuesday, 30, []string{"2026-11-30 17:00 -0700"}},
		{"spring skips the closed clock hour", "America/New_York", "America/New_York", "2026-03-08T05:00:00Z", "01:30", "03:30", time.Sunday, 30, []string{
			"2026-03-08 01:30 -0500", "2026-03-08 01:45 -0500", "2026-03-08 03:00 -0400"}},
		{"fall offers both occurrences of the same wall time", "America/New_York", "America/New_York", "2026-11-01T04:00:00Z", "01:00", "02:00", time.Sunday, 30, []string{
			"2026-11-01 01:00 -0400", "2026-11-01 01:15 -0400", "2026-11-01 01:30 -0400", "2026-11-01 01:45 -0400",
			"2026-11-01 01:00 -0500", "2026-11-01 01:15 -0500", "2026-11-01 01:30 -0500"}},
		{"fall closes and reopens a shorter wall window", "America/New_York", "America/New_York", "2026-11-01T04:00:00Z", "01:30", "02:15", time.Sunday, 30, []string{
			"2026-11-01 01:30 -0400", "2026-11-01 01:30 -0500", "2026-11-01 01:45 -0500"}},
		{"guest and host change clocks on different dates", "Europe/London", "America/New_York", "2026-03-16T00:00:00Z", "13:00", "13:30", time.Monday, 30, []string{"2026-03-16 09:00 -0400"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := sampleBookingPage(tc.host, tc.weekday, tc.start, tc.end)
			p := DefaultPolicy()
			p.ScheduleHorizon = 24 * time.Hour
			slots, err := BookingPageSlots(bookingInstant(t, tc.now), s, "review", tc.minutes, p, nil)
			if err != nil {
				t.Fatal(err)
			}
			loc, err := BookingTimeZone(tc.guest)
			if err != nil {
				t.Fatal(err)
			}
			var labels []string
			for _, slot := range slots {
				labels = append(labels, slot.In(loc).Format("2006-01-02 15:04 -0700"))
			}
			if !slices.Equal(labels, tc.want) {
				t.Errorf("slots = %v, want %v", labels, tc.want)
			}
		})
	}
}

func TestBookingPageAvailabilityUsesNativeConflictsAndDuration(t *testing.T) {
	s := sampleBookingPage("UTC", time.Monday, "09:00", "11:00")
	p := DefaultPolicy()
	p.ScheduleHorizon = 24 * time.Hour
	now := bookingInstant(t, "2026-11-30T09:00:01Z")
	busy := []Interval{{bookingInstant(t, "2026-11-30T09:45:00Z"), bookingInstant(t, "2026-11-30T10:00:00Z")}}
	for _, tc := range []struct {
		minutes int
		want    []string
	}{
		{15, []string{"09:15", "09:30", "10:00", "10:15", "10:30", "10:45"}},
		{30, []string{"09:15", "10:00", "10:15", "10:30"}},
		{60, []string{"10:00"}},
	} {
		slots, err := BookingPageSlots(now, s, "review", tc.minutes, p, busy)
		if err != nil {
			t.Fatal(err)
		}
		var labels []string
		for _, slot := range slots {
			labels = append(labels, slot.Format("15:04"))
		}
		if !slices.Equal(labels, tc.want) {
			t.Errorf("%dm slots = %v, want %v", tc.minutes, labels, tc.want)
		}
	}
	p.MaxUpcomingScheduled = 1
	slots, err := BookingPageSlots(now, s, "review", 15, p, busy)
	if err != nil || len(slots) != 0 {
		t.Errorf("native booking count limit: slots %v, err %v", slots, err)
	}
	if _, err := BookingPageSlots(now, s, "review", 90, p, nil); !errors.Is(err, ErrInvalid) {
		t.Errorf("unoffered duration = %v", err)
	}
}

func TestBookingPageValidation(t *testing.T) {
	base := func() BookingPageSettings { return sampleBookingPage("UTC", time.Sunday, "08:00", "24:00") }
	for _, m := range []func(*BookingPageSettings){
		func(s *BookingPageSettings) { s.TimeZone = "Local" },
		func(s *BookingPageSettings) { s.TimeZone = "" },
		func(s *BookingPageSettings) { s.TimeZone = "Mars/City" },
		func(s *BookingPageSettings) { s.Hours[0].Weekday = 7 },
		func(s *BookingPageSettings) { s.Hours[0].Start = "24:00" },
		func(s *BookingPageSettings) { s.Hours[0].End = "7:00" },
		func(s *BookingPageSettings) { s.Hours = append(s.Hours, BookingHours{0, "20:00", "21:00"}) },
		func(s *BookingPageSettings) { s.Types = append(s.Types, s.Types[0]) },
		func(s *BookingPageSettings) { s.Types[0].SkillVersion = 1 },
		func(s *BookingPageSettings) { s.Types[0].Durations = []int{30, 30} },
		func(s *BookingPageSettings) { s.Types[0].Durations = []int{35} },
	} {
		s := base()
		m(&s)
		if err := ValidateBookingPage(s); !errors.Is(err, ErrInvalid) {
			t.Fatalf("invalid settings accepted: %#v, err %v", s, err)
		}
	}
	for _, format := range []string{"one-on-one", "working-session", "presentation"} {
		s := base()
		s.Types[0].Format = format
		if err := ValidateBookingPage(s); err != nil {
			t.Fatal(err)
		}
		s.Types[0].SkillID, s.Types[0].SkillVersion = "review", 2
		if err := ValidateBookingPage(s); err != nil {
			t.Fatal(err)
		}
	}
}

func TestBookingPageParticipantLimit(t *testing.T) {
	page := sampleBookingPage("UTC", time.Monday, "09:00", "12:00")
	if err := ValidateBookingPage(page); err != nil || page.Types[0].Seats() != 2 {
		t.Fatal("an existing one-on-one should retain two seats", err)
	}
	for _, c := range []struct {
		format string
		limit  int
		valid  bool
	}{
		{"one-on-one", 3, false}, {"one-on-one", 2, true},
		{"presentation", 8, true}, {"working-session", 100, true},
		{"presentation", 1, false}, {"working-session", 101, false},
	} {
		page.Types[0].Format, page.Types[0].ParticipantLimit = c.format, c.limit
		if got := ValidateBookingPage(page) == nil; got != c.valid {
			t.Errorf("format %s, limit %d: valid = %v", c.format, c.limit, got)
		}
	}
}
