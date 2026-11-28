package calls

import (
	"time"
)

// BookingAvailabilityRules apply to a page's offers in the owner's selected
// time zone. Their zero values preserve a weekly schedule's original behavior.
type BookingAvailabilityRules struct {
	MinimumNoticeMinutes int                   `json:"minimumNoticeMinutes,omitempty"`
	BufferBeforeMinutes  int                   `json:"bufferBeforeMinutes,omitempty"`
	BufferAfterMinutes   int                   `json:"bufferAfterMinutes,omitempty"`
	DateOverrides        []BookingDateOverride `json:"dateOverrides,omitempty"`
}

type BookingDateOverride struct {
	Date  string                 `json:"date"`
	Hours []BookingClockInterval `json:"hours"` // Empty means the entire local date is unavailable.
}

type BookingClockInterval struct {
	Start string `json:"start"`
	End   string `json:"end"`
}

const MaxBookingBufferMinutes = 24 * 60
const maxBookingNoticeMinutes = int(BookingPageHorizon / time.Minute)
const maxBookingDateOverrides = 60

type bookingDate struct {
	year  int
	month time.Month
	day   int
}
type bookingDay [24 * 60]bookingMinute

func dateOf(t time.Time) bookingDate {
	y, m, d := t.Date()
	return bookingDate{y, m, d}
}

func (day *bookingDay) addWindow(start, end string, index int8) bool {
	first, okStart := clockMinute(start, false)
	last, okEnd := clockMinute(end, true)
	if !okStart || !okEnd || first >= last {
		return false
	}
	for minute := first; minute < last; minute++ {
		if day[minute].window != 0 {
			return false
		}
		day[minute] = bookingMinute{window: index, start: (minute-first)%15 == 0}
	}
	return true
}

func bookingOverrides(r BookingAvailabilityRules) (map[bookingDate]*bookingDay, error) {
	if r.MinimumNoticeMinutes < 0 || r.MinimumNoticeMinutes > maxBookingNoticeMinutes ||
		r.BufferBeforeMinutes < 0 || r.BufferBeforeMinutes > MaxBookingBufferMinutes ||
		r.BufferAfterMinutes < 0 || r.BufferAfterMinutes > MaxBookingBufferMinutes {
		return nil, Refuse(ErrInvalid, "booking_timing", "Choose a notice period up to 30 days and buffers up to 24 hours.")
	}
	if len(r.DateOverrides) > maxBookingDateOverrides {
		return nil, Refuse(ErrInvalid, "booking_dates", "Choose up to 60 date overrides.")
	}
	var overrides map[bookingDate]*bookingDay
	if len(r.DateOverrides) > 0 {
		overrides = make(map[bookingDate]*bookingDay, len(r.DateOverrides))
	}
	for _, override := range r.DateOverrides {
		date, err := time.Parse(time.DateOnly, override.Date)
		if err != nil || date.Year() < 1 || len(override.Hours) > 8 || overrides[dateOf(date)] != nil {
			return nil, Refuse(ErrInvalid, "booking_dates", "Use distinct dates with up to eight time windows each.")
		}
		day := new(bookingDay)
		for i, h := range override.Hours {
			if !day.addWindow(h.Start, h.End, int8(i+1)) {
				return nil, Refuse(ErrInvalid, "booking_dates", "Check each date for invalid or overlapping hours.")
			}
		}
		overrides[dateOf(date)] = day
	}
	return overrides, nil
}

func (r BookingAvailabilityRules) BufferedInterval(meeting Interval) Interval {
	return Interval{meeting.Start.Add(-time.Duration(r.BufferBeforeMinutes) * time.Minute),
		meeting.End.Add(time.Duration(r.BufferAfterMinutes) * time.Minute)}
}

func ConflictsWith(span Interval, blocks []Interval) bool {
	for _, block := range blocks {
		if Overlaps(span, block) {
			return true
		}
	}
	return false
}
