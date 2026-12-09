package calls

import (
	"sort"
	"time"
)

// Capacity rules: pure functions over reservation holds. A hold is a span of
// time that reserves seats, a call slot and talk load; a booking or an opening
// fits when, at the busiest instant of its window, the holds already there plus
// its own demand stay within the installation's capacity. Every window is
// half-open [Start, End), so a hold that ends at 15:00 and one that starts at
// 15:00 never overlap. The SQL ledger and every booking path build on these
// functions (design 2026-11-30-calls-capacity.md, "Capacity").

// Dimension names one limited resource.
type Dimension string

const (
	DimSeats    Dimension = "seats"
	DimCalls    Dimension = "calls"
	DimTalkLoad Dimension = "talk_load"
)

// Load is what a call needs or a hold reserves. TalkLoad is in hundredths of a
// talker.
type Load struct{ Seats, Calls, TalkLoad int }

// Capacity is what the installation has. Calls 0 means no limit on calls; a
// zero Seats or TalkLoad is a real zero, and nothing that needs it fits.
type Capacity struct{ Seats, Calls, TalkLoad int }

// Hold is one reservation. Overrun marks a hold kept past its window (an
// open-ended or extended room); the rules count it like any other.
type Hold struct {
	ID      string
	Window  Interval
	Load    Load
	Overrun bool
}

// Alternative is one other time a refused booking would fit, offered to its
// asker.
type Alternative struct {
	StartsAt      time.Time
	Minutes       int
	Transcription bool
}

// TalkLoadFor is the talk load of a configured call: one talker plus one
// hundredth per seat it may hold, when it is transcribed, else none. The
// participant limit is the total seats, agents included.
func TalkLoadFor(c CallConfiguration) int {
	if !c.Transcription {
		return 0
	}
	return 100 + c.ParticipantLimit
}

// ConfiguredLoad is the load of a call started or booked with a configuration.
func ConfiguredLoad(c CallConfiguration) Load {
	return Load{Seats: c.ParticipantLimit, Calls: 1, TalkLoad: TalkLoadFor(c)}
}

// UnconfiguredLoad is the load of a call with no configuration: the policy's
// room size, one call, no talk load.
func UnconfiguredLoad(p Policy) Load {
	return Load{Seats: p.MaxPeople + p.MaxAgents, Calls: 1}
}

// BookingHoldWindow is the span a booking reserves: it opens
// ScheduledCallOpensEarly before its start.
func BookingHoldWindow(start, end time.Time) Interval {
	return Interval{Start: start.Add(-ScheduledCallOpensEarly), End: end}
}

// PeakLoad is, per dimension, the most the holds that overlap w reserve at any
// one instant of it. Holds are clipped to w; at an equal instant ends are
// applied before starts, so touching holds are never counted together.
func PeakLoad(holds []Hold, w Interval) Load {
	type edge struct {
		at    time.Time
		start bool
		load  Load
	}
	var edges []edge
	for _, h := range holds {
		if !h.Window.Start.Before(w.End) || !h.Window.End.After(w.Start) || !h.Window.Start.Before(h.Window.End) {
			continue
		}
		s, e := h.Window.Start, h.Window.End
		if s.Before(w.Start) {
			s = w.Start
		}
		if e.After(w.End) {
			e = w.End
		}
		edges = append(edges, edge{s, true, h.Load}, edge{e, false, h.Load})
	}
	sort.SliceStable(edges, func(i, j int) bool {
		if !edges[i].at.Equal(edges[j].at) {
			return edges[i].at.Before(edges[j].at)
		}
		return !edges[i].start && edges[j].start
	})
	var cur, peak Load
	for _, e := range edges {
		if e.start {
			cur.Seats += e.load.Seats
			cur.Calls += e.load.Calls
			cur.TalkLoad += e.load.TalkLoad
		} else {
			cur.Seats -= e.load.Seats
			cur.Calls -= e.load.Calls
			cur.TalkLoad -= e.load.TalkLoad
		}
		peak.Seats = max(peak.Seats, cur.Seats)
		peak.Calls = max(peak.Calls, cur.Calls)
		peak.TalkLoad = max(peak.TalkLoad, cur.TalkLoad)
	}
	return peak
}

// Shortfall reports whether demand fits in w beside the holds. When it does
// not, it names the first short dimension (seats, then calls, then talk load).
// A dimension the demand does not use is never short, so capacity lowered under
// existing holds refuses only what needs the lowered resource.
func Shortfall(holds []Hold, w Interval, demand Load, c Capacity) (Dimension, bool) {
	peak := PeakLoad(holds, w)
	switch {
	case demand.Seats > 0 && peak.Seats+demand.Seats > c.Seats:
		return DimSeats, false
	case demand.Calls > 0 && c.Calls > 0 && peak.Calls+demand.Calls > c.Calls:
		return DimCalls, false
	case demand.TalkLoad > 0 && peak.TalkLoad+demand.TalkLoad > c.TalkLoad:
		return DimTalkLoad, false
	}
	return "", true
}

// InNearTerm reports whether a start is inside the near term: strictly before
// now + window. A start exactly at the edge is beyond it.
func InNearTerm(now, start time.Time, window time.Duration) bool {
	return start.Before(now.Add(window))
}

// NextFits returns up to limit start times, tried at from + k*step for
// k = 1..span/step, at which a call of the given minutes fits.
func NextFits(holds []Hold, from time.Time, minutes int, demand Load, c Capacity, step, span time.Duration, limit int) []time.Time {
	var out []time.Time
	if step <= 0 || limit <= 0 {
		return out
	}
	length := time.Duration(minutes) * time.Minute
	for k := 1; time.Duration(k)*step <= span && len(out) < limit; k++ {
		t := from.Add(time.Duration(k) * step)
		if _, ok := Shortfall(holds, Interval{Start: t, End: t.Add(length)}, demand, c); ok {
			out = append(out, t)
		}
	}
	return out
}

// LongestFitNow is the longest of durations (minutes) a call opened now would
// fit for, or 0 when none of 10 minutes or more does.
func LongestFitNow(holds []Hold, now time.Time, demand Load, c Capacity, durations []int) int {
	best := 0
	for _, m := range durations {
		if m < 10 || m <= best {
			continue
		}
		if _, ok := Shortfall(holds, Interval{Start: now, End: now.Add(time.Duration(m) * time.Minute)}, demand, c); ok {
			best = m
		}
	}
	return best
}
