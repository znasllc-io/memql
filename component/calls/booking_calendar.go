package calls

import (
	"sort"
	"time"
)

// ImportedBusyCalendar contains only half-open UTC Unix-second intervals. The
// original export and event details never reach the booking-page endpoint.
type ImportedBusyCalendar struct {
	From  int64     `json:"from"`
	Until int64     `json:"until"`
	Zone  string    `json:"zone"`
	Busy  [][]int64 `json:"busy"`
}

func (c *ImportedBusyCalendar) validate() error {
	if c == nil {
		return nil
	}
	invalid := Refuse(ErrInvalid, "booking_calendar", "Import a valid busy calendar covering up to 90 days and 256 merged intervals.")
	if _, err := BookingTimeZone(c.Zone); err != nil || c.From < 0 || c.Until > 253402300799 ||
		c.Until <= c.From || c.Until-c.From > 90*24*60*60 || c.Busy == nil || len(c.Busy) > 256 {
		return invalid
	}
	for i, v := range c.Busy {
		if len(v) != 2 || v[0] < c.From || v[1] <= v[0] || v[1] > c.Until || (i > 0 && v[0] <= c.Busy[i-1][1]) {
			return invalid
		}
	}
	return nil
}

func (c *ImportedBusyCalendar) permits(span Interval) bool {
	if c == nil {
		return true
	}
	if span.Start.Before(time.Unix(c.From, 0)) || span.End.After(time.Unix(c.Until, 0)) {
		return false
	}
	i := sort.Search(len(c.Busy), func(i int) bool { return time.Unix(c.Busy[i][1], 0).After(span.Start) })
	return i == len(c.Busy) || !time.Unix(c.Busy[i][0], 0).Before(span.End)
}
