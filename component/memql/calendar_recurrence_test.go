package memql

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCalendarRecurrenceClockAndBoundaries(t *testing.T) {
	stamp := func(s string) time.Time {
		tt, err := time.Parse(time.RFC3339Nano, s)
		require.NoError(t, err)
		return tt.UTC()
	}
	spans := func(start, end string, allDay bool, rule, from, until string) []CalendarOccurrence {
		v, err := CalendarOccurrences(context.Background(), start, end, allDay, rule, stamp(from), stamp(until))
		require.NoError(t, err)
		return v
	}
	span := func(a, b string) CalendarOccurrence {
		out := CalendarOccurrence{Start: stamp(a)}
		if b != "" {
			out.End = stamp(b)
		}
		return out
	}
	t.Run("timed series retains local clock over spring transition", func(t *testing.T) {
		got := spans("2026-03-01T09:00:00-05:00", "2026-03-01T10:00:00-05:00", false, "DTSTART;TZID=America/New_York:20260301T090000\nRRULE:FREQ=WEEKLY;COUNT=2", "2026-03-08T00:00:00Z", "2026-03-09T00:00:00Z")
		require.Equal(t, []CalendarOccurrence{span("2026-03-08T13:00:00Z", "2026-03-08T14:00:00Z")}, got)
	})
	t.Run("nonexistent hour consumes no count", func(t *testing.T) {
		got := spans("2026-03-07T02:30:00-05:00", "", false, "DTSTART;TZID=America/New_York:20260307T023000\nRRULE:FREQ=DAILY;COUNT=2", "2026-03-08T00:00:00Z", "2026-03-11T00:00:00Z")
		require.Equal(t, []CalendarOccurrence{span("2026-03-09T06:30:00Z", "")}, got)
	})
	t.Run("fold selects first local occurrence", func(t *testing.T) {
		got := spans("2026-10-24T01:30:00+01:00", "", false, "DTSTART;TZID=Europe/London:20261024T013000\nRRULE:FREQ=DAILY;COUNT=2", "2026-10-25T00:00:00Z", "2026-10-26T00:00:00Z")
		require.Equal(t, []CalendarOccurrence{span("2026-10-25T00:30:00Z", "")}, got)
	})
	t.Run("two local days carry in through 25-hour date", func(t *testing.T) {
		got := spans("2026-10-24T00:00:00-04:00", "2026-10-26T00:00:00-04:00", true, "DTSTART;TZID=America/New_York:20261024T000000\nRRULE:FREQ=WEEKLY;COUNT=2", "2026-11-02T04:59:00Z", "2026-11-02T05:00:00Z")
		require.Equal(t, []CalendarOccurrence{span("2026-10-31T04:00:00Z", "2026-11-02T05:00:00Z")}, got)
	})
	t.Run("no-end all-day series follows local midnight", func(t *testing.T) {
		got := spans("2026-03-01T00:00:00-05:00", "", true, "DTSTART;TZID=America/New_York:20260301T000000\nRRULE:FREQ=WEEKLY", "2026-03-08T05:00:00Z", "2026-03-09T04:00:00Z")
		require.Equal(t, []CalendarOccurrence{span("2026-03-08T05:00:00Z", "2026-03-09T04:00:00Z")}, got)
	})
	t.Run("seed offset is fixed and points are half-open", func(t *testing.T) {
		rule := "FREQ=WEEKLY;BYDAY=SU;UNTIL=20260308T140000Z"
		got := spans("2026-03-01T09:00:00-05:00", "", false, rule, "2026-03-08T14:00:00Z", "2026-03-15T14:00:00Z")
		require.Equal(t, []CalendarOccurrence{span("2026-03-08T14:00:00Z", "")}, got)
		require.Empty(t, spans("2026-03-01T09:00:00-05:00", "", false, rule, "2026-03-08T13:00:00Z", "2026-03-08T14:00:00Z"))
	})

	t.Run("explicit ambiguous start uses its first offset", func(t *testing.T) {
		got := spans("2026-10-25T01:30:00+01:00", "", false, "DTSTART;TZID=Europe/London:20261025T013000\nRRULE:FREQ=DAILY;COUNT=2", "2026-10-25T00:00:00Z", "2026-10-27T00:00:00Z")
		require.Equal(t, []CalendarOccurrence{span("2026-10-25T00:30:00Z", ""), span("2026-10-26T01:30:00Z", "")}, got)
	})
	t.Run("finite series exhausts even when the requested day is a century later", func(t *testing.T) {
		got := spans("1900-01-01T09:00:00Z", "", false, "FREQ=DAILY;COUNT=2", "2026-03-08T00:00:00Z", "2026-03-09T00:00:00Z")
		require.Empty(t, got)
	})
	t.Run("unsupported rule or inconsistent anchor yields no partial spans", func(t *testing.T) {
		for _, rule := range []string{"FREQ=DAILY;INTERVAL=00", "FREQ=DAILY;COUNT=+0", "FREQ=DAILY;COUNT=2;UNTIL=20270101T010000Z", "FREQ=DAILY;COUNT=2;COUNT=3", "FREQ=HOURLY", "DTSTART;TZID=Europe/London:20261025T013000\nRRULE:FREQ=DAILY"} {
			got, err := CalendarOccurrences(context.Background(), "2026-10-25T01:30:00Z", "", false, rule, stamp("2026-10-25T00:00:00Z"), stamp("2026-10-26T00:00:00Z"))
			require.ErrorIs(t, err, ErrCalendarRecurrence, rule)
			require.Empty(t, got)
		}
	})
}
