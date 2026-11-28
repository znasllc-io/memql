package calls

import (
	"context"
	"errors"
	"strings"
	"time"

	rrule "github.com/teambition/rrule-go"
	callrules "github.com/znasllc-io/memql/component/calls"
)

var errCalendarRecurrence = errors.New("calendar recurrence cannot be expanded within the availability limits")

// The native calendar stores an RRULE and its seed. Keep the seed's offset for
// BYDAY; when DTSTART names an IANA zone, the rule's local clock follows DST.
// Bound the iterator's time range as well as its output. A sparse or dense rule
// beyond these limits makes the source unavailable instead of opening a slot.
func addCalendarRecurrences(ctx context.Context, startText string, duration time.Duration, window callrules.Interval, text string, add func(callrules.Interval)) error {
	if len(text) > 2048 {
		return errCalendarRecurrence
	}
	seed, err := time.Parse(time.RFC3339Nano, startText)
	if err != nil {
		return errCalendarRecurrence
	}
	// A numeric RFC3339 offset has no DST transitions. time.Parse may associate
	// it with the host's local zone when today's offsets happen to match.
	_, offset := seed.Zone()
	seed = seed.In(time.FixedZone("", offset))
	options, err := rrule.StrToROptionInLocation(strings.TrimSpace(text), seed.Location())
	if err != nil || !boundedCalendarRule(options) {
		return errCalendarRecurrence
	}
	if !options.Dtstart.IsZero() && !options.Dtstart.Equal(seed.Truncate(time.Second)) {
		return errCalendarRecurrence
	}
	if options.Dtstart.IsZero() {
		options.Dtstart = seed.Truncate(time.Second)
	}
	// The seed itself is always included by the caller, even if it doesn't match BYDAY.
	if !options.Until.IsZero() && options.Until.Add(duration).Before(window.Start) {
		return nil
	}
	if options.Until.IsZero() || options.Until.After(window.End) {
		options.Until = window.End
	}
	if options.Until.After(seed.AddDate(100, 0, 0)) {
		return errCalendarRecurrence
	}
	rule, err := rrule.NewRRule(*options)
	if err != nil {
		return errCalendarRecurrence
	}
	next := rule.Iterator()
	for count := 0; count <= 40000; count++ {
		if err := ctx.Err(); err != nil {
			return err
		}
		start, ok := next()
		if !ok {
			return nil
		}
		start = start.Add(time.Duration(seed.Nanosecond())).UTC()
		if !start.Before(window.End) {
			return nil
		}
		if start.Add(duration).After(window.Start) {
			add(callrules.Interval{Start: start, End: start.Add(duration)})
		}
	}
	return errCalendarRecurrence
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
