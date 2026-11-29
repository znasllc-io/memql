package memql

import (
	"context"
	"errors"
	"strings"
	"time"

	rrule "github.com/teambition/rrule-go"
)

var ErrCalendarRecurrence = errors.New("calendar recurrence cannot be expanded within the supported rules and limits")

// CalendarOccurrence holds the full bounds even when they extend past the read
// window. A zero End identifies an instantaneous reminder.
type CalendarOccurrence struct{ Start, End time.Time }

// CalendarOccurrences expands a seed read by an authorized calendar query.
// Neither availability nor the agenda infers a timezone from the server clock.
func CalendarOccurrences(ctx context.Context, startText, endText string, allDay bool, ruleText string, from, until time.Time) ([]CalendarOccurrence, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	start, err := time.Parse(time.RFC3339Nano, startText)
	if err != nil || !from.Before(until) {
		return nil, ErrCalendarRecurrence
	}
	_, offset := start.Zone()
	start = start.In(time.FixedZone("", offset))
	var end time.Time
	if endText != "" {
		end, err = time.Parse(time.RFC3339Nano, endText)
		if err != nil || end.Before(start) {
			return nil, ErrCalendarRecurrence
		}
	}
	var options *rrule.ROption
	if ruleText != "" {
		options, err = parseCalendarRule(ruleText, start)
		if err != nil {
			return nil, err
		}
		if !options.Dtstart.IsZero() {
			start = start.In(options.Dtstart.Location())
		}
	}
	if allDay && end.IsZero() {
		end = start.AddDate(0, 0, 1)
	}
	var out []CalendarOccurrence
	emit := func(at, finish time.Time) {
		if at.Before(until) && (finish.After(from) || ((finish.IsZero() || finish.Equal(at)) && !at.Before(from))) {
			out = append(out, CalendarOccurrence{at.UTC(), finish.UTC()})
		}
	}
	emit(start, end)
	if options == nil || !start.Before(until) || options.Count == 1 {
		return out, nil
	}
	duration := end.Sub(start)
	if end.IsZero() {
		duration = 0
	}
	// All-day intervals preserve their number of calendar days in the series
	// zone, including 23-hour and 25-hour dates. Older rows can have explicit
	// non-midnight bounds; retain their elapsed duration.
	dayCount := 0
	if allDay && !end.IsZero() {
		localEnd := end.In(start.Location())
		wallSpan := calendarWall(localEnd).Sub(calendarWall(start))
		if wallSpan > 0 && wallSpan%(24*time.Hour) == 0 {
			dayCount = int(wallSpan / (24 * time.Hour))
		}
	}
	last := until
	if !options.Until.IsZero() && options.Until.Before(last) {
		last = options.Until
	}
	// A zone transition can change the elapsed duration of an all-day span.
	if last.Add(duration).Add(48 * time.Hour).Before(from) {
		return out, nil
	}
	// A short finite series can be exhausted even for a far-future request.
	// When the horizon cuts off an ongoing rule, report incomplete coverage.
	horizon := start.AddDate(100, 0, 0)
	truncated := last.After(horizon)
	if truncated {
		last = horizon
	}

	// Enumerate in civil time. A library iterator evaluated directly in a
	// named zone can normalize a nonexistent spring-forward hour into another
	// appointment and count it toward COUNT. Resolve each wall time before
	// counting it. The first instance of a repeated wall hour is the RFC choice.
	limit, ruleUntil := options.Count, options.Until
	options.Count = 0
	options.Dtstart = calendarWall(start).Truncate(time.Second)
	options.Until = calendarWall(last.In(start.Location())).Add(48 * time.Hour)
	rule, err := rrule.NewRRule(*options)
	if err != nil {
		return nil, ErrCalendarRecurrence
	}
	next := rule.Iterator()
	count := 1 // The declared seed is the first occurrence.
	for evaluated := 0; evaluated <= 40000; evaluated++ {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		wall, ok := next()
		if !ok {
			if truncated {
				return nil, ErrCalendarRecurrence
			}
			return out, nil
		}
		at, ok := calendarLocalInstant(wall.Add(time.Duration(start.Nanosecond())), start.Location())
		if !ok || !at.After(start) {
			continue
		}
		if !at.Before(until) || !ruleUntil.IsZero() && at.After(ruleUntil) {
			return out, nil
		}
		var finish time.Time
		if dayCount > 0 {
			finish = at.AddDate(0, 0, dayCount)
		} else if !end.IsZero() {
			finish = at.Add(duration)
		}
		emit(at, finish)
		count++
		if limit > 0 && count >= limit {
			return out, nil
		}
	}
	return nil, ErrCalendarRecurrence
}

func parseCalendarRule(text string, seed time.Time) (*rrule.ROption, error) {
	if len(text) > 2048 {
		return nil, ErrCalendarRecurrence
	}
	text = strings.TrimSpace(strings.ReplaceAll(text, "\r\n", "\n"))
	body := text[strings.LastIndex(text, "\n")+1:]
	seen := map[string]bool{}
	for _, part := range strings.Split(strings.TrimPrefix(body, "RRULE:"), ";") {
		key, value, ok := strings.Cut(part, "=")
		if !ok || seen[key] || key == "DTSTART" || key == "WKST" && len(value) != 2 {
			return nil, ErrCalendarRecurrence
		}
		seen[key] = true
	}
	if seen["COUNT"] && seen["UNTIL"] {
		return nil, ErrCalendarRecurrence
	}
	opts, err := rrule.StrToROptionInLocation(text, seed.Location())
	if err != nil || !boundedCalendarRule(opts) || seen["COUNT"] && opts.Count == 0 || seen["INTERVAL"] && opts.Interval == 0 {
		return nil, ErrCalendarRecurrence
	}
	if anchor, _, ok := strings.Cut(text, "\n"); ok && strings.HasPrefix(anchor, "DTSTART;TZID=") {
		// time.Date can pick either offset in a repeated hour and normalizes
		// nonexistent hours. Resolve the explicit civil anchor with the same
		// rules used for its later occurrences.
		_, civil, _ := strings.Cut(anchor, ":")
		wall, err := rrule.StrToDtStart(civil, time.UTC)
		if err != nil || strings.HasSuffix(civil, "Z") {
			return nil, ErrCalendarRecurrence
		}
		opts.Dtstart, ok = calendarLocalInstant(wall, opts.Dtstart.Location())
		if !ok {
			return nil, ErrCalendarRecurrence
		}
		// A named-zone DTSTART with a timed UNTIL requires UTC in iCalendar.
		// The parser otherwise interprets that value in the seed's fixed zone.
		for _, part := range strings.Split(strings.TrimPrefix(body, "RRULE:"), ";") {
			if value, ok := strings.CutPrefix(part, "UNTIL="); ok && !strings.HasSuffix(value, "Z") {
				return nil, ErrCalendarRecurrence
			}
		}
	}
	if !opts.Dtstart.IsZero() && !opts.Dtstart.Equal(seed.Truncate(time.Second)) {
		return nil, ErrCalendarRecurrence
	}
	return opts, nil
}

func calendarWall(stamp time.Time) time.Time {
	y, m, d := stamp.Date()
	return time.Date(y, m, d, stamp.Hour(), stamp.Minute(), stamp.Second(), stamp.Nanosecond(), time.UTC)
}

func calendarLocalInstant(wall time.Time, loc *time.Location) (time.Time, bool) {
	var first time.Time
	for _, sample := range []time.Time{wall.Add(-24 * time.Hour), wall, wall.Add(24 * time.Hour)} {
		_, offset := sample.In(loc).Zone()
		possible := wall.Add(-time.Duration(offset) * time.Second).In(loc)
		if calendarWall(possible).Equal(wall) && (first.IsZero() || possible.Before(first)) {
			first = possible
		}
	}
	return first, !first.IsZero()
}

// Require combinations whose next day can be reached in bounded work.
// Some valid but sparse RRULE filters do not produce a date before the
// iterator's generation loop reaches its implementation's final year.
func boundedCalendarRule(rule *rrule.ROption) bool {
	if rule.Freq > rrule.DAILY || rule.Interval < 0 || rule.Interval > 366 || rule.Count < 0 {
		return false
	}
	if len(rule.Byhour)+len(rule.Byminute)+len(rule.Bysecond)+len(rule.Byeaster)+len(rule.Bymonthday)+len(rule.Bymonth)+len(rule.Bysetpos)+len(rule.Byweekno)+len(rule.Byyearday) != 0 {
		return false
	}
	if len(rule.Byweekday) == 0 {
		return true
	}
	if rule.Freq != rrule.WEEKLY && (rule.Freq != rrule.DAILY || rule.Interval > 1) {
		return false
	}
	for _, day := range rule.Byweekday {
		if day.N() != 0 {
			return false
		}
	}
	return true
}
