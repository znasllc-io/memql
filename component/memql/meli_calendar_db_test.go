package memql

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
)

func TestMeliCalendarShowsActualOccurrencesAndAuthorizedWork(t *testing.T) {
	e := calendarCast(t)
	owner := clusterOwnerCtx("primary-owner")
	other := ownSession(t, e, "dev", auth.RoleDeveloper)
	create := func(ctx context.Context, title, start string, fields map[string]any) string {
		t.Helper()
		args := map[string]any{"title": title, "startsAt": start}
		for k, v := range fields {
			args[k] = v
		}
		return runMutation(t, ctx, e, "createCalendarEvent", args)
	}
	const zone = "America/Phoenix"
	now := time.Date(2026, 11, 10, 17, 0, 0, 0, time.UTC)
	start := "2026-11-11T14:00:00-07:00"
	origin := auth.ContextWithInternalOrigin(owner)
	work := runMutation(t, origin, e, "createWorkGoal", map[string]any{"goalId": "release", "statement": "Release diagnostics", "origin": "user", "requestedVia": "ask"})
	event := create(owner, "Release diagnostics", start, map[string]any{"workId": work, "notes": "Check the failing stage."})
	_, err := calendarCall(t, e, owner, "mutation", "updateCalendarEvent", map[string]any{"eventId": event, "payload": map[string]any{"recurrence": "FREQ=DAILY"}})
	require.ErrorContains(t, err, "single native")
	_, err = calendarCall(t, e, other, "mutation", "createCalendarEvent", map[string]any{"title": "Private link", "startsAt": start, "workId": work})
	require.Error(t, err)
	create(owner, "Weekly standup", start, map[string]any{"recurrence": "FREQ=WEEKLY;COUNT=3", "location": "Workshop"})
	create(owner, "Today's all-day work", "2026-11-10T00:00:00-07:00", map[string]any{"allDay": true})
	create(owner, "Earlier", "2026-11-10T07:00:00-07:00", nil)
	create(other, "Other person's meeting", start, nil)
	canceled := create(owner, "Removed", start, nil)
	runMutation(t, owner, e, "deleteCalendarEvent", map[string]any{"eventId": canceled})
	create(owner, "Unsupported", start, map[string]any{"recurrence": "FREQ=SECONDLY"})
	_, err = e.meliCalendarAt(owner, "", zone, "", "not-a-continuation", now)
	require.ErrorIs(t, err, ErrMeliHistorySelection)
	page, err := e.meliCalendarAt(owner, "", zone, "", "", now)
	require.NoError(t, err)
	require.Equal(t, "occurrence", page.Unit)
	require.Empty(t, page.Cursor)
	require.Equal(t, 1, page.Unsupported)
	require.Equal(t, "2026-11-10T07:00:00Z", page.WindowStart)
	var names []string
	ids := map[string]bool{}
	for _, r := range page.Rows {
		require.False(t, ids[r.ID])
		ids[r.ID] = true
		require.Equal(t, 3, r.Status)
		require.Equal(t, "scheduled", r.State)
		names = append(names, r.Name)
		switch r.Name {
		case "Release diagnostics":
			require.Equal(t, event, r.EventID)
			require.Equal(t, work, r.WorkID)
			require.NotEmpty(t, r.WorkDate)
			require.Equal(t, "Check the failing stage.", r.Notes)
			require.True(t, r.CanLinkWork)
		case "Weekly standup":
			require.False(t, r.CanLinkWork)
			require.Equal(t, "Workshop", r.Location)
			require.Equal(t, "expanded", r.RecurrenceStatus)
		case "Today's all-day work":
			require.True(t, r.AllDay)
		}
	}
	require.ElementsMatch(t, []string{"Release diagnostics", "Weekly standup", "Weekly standup", "Weekly standup", "Today's all-day work"}, names)
	page, err = e.meliCalendarAt(owner, "2026-11", zone, "", "", now)
	require.NoError(t, err)
	foundPast := false
	for _, r := range page.Rows {
		if r.Name == "Earlier" {
			foundPast = r.State == "past"
		}
	}
	require.True(t, foundPast)
	require.NoError(t, publishCalendarEvent(t, e, owner, "client", "team-day", "Team calendar"))
	page, err = e.meliCalendarAt(owner, "2026-11", zone, "client", "", now)
	require.NoError(t, err)
	require.Len(t, page.Rows, 1)
	require.Equal(t, "Team calendar", page.Rows[0].Name)
	require.False(t, page.Rows[0].CanLinkWork)
	_, err = e.meliCalendarAt(ownSession(t, e, "dev2", auth.RoleDeveloper), "2026-11", zone, "client", "", now)
	require.ErrorIs(t, err, ErrOrganizationRowForbidden)
}

func TestMeliRollingCalendarContinuationAcrossLocalMidnight(t *testing.T) {
	e := calendarCast(t)
	owner := clusterOwnerCtx("primary-owner")
	const zone = "America/Phoenix"
	runMutation(t, owner, e, "createCalendarEvent", map[string]any{
		"title": "Daily release check", "startsAt": "2026-11-12T09:00:00-07:00",
		"recurrence": "FREQ=DAILY;COUNT=55",
	})
	before := time.Date(2026, 11, 12, 6, 59, 59, 0, time.UTC)
	after := before.Add(2 * time.Second)
	first, err := e.meliCalendarAt(owner, "", zone, "", "", before)
	require.NoError(t, err)
	require.Len(t, first.Rows, 50)
	require.NotEmpty(t, first.Cursor)
	next, err := e.meliCalendarAt(owner, "", zone, "", first.Cursor, after)
	require.NoError(t, err)
	require.Equal(t, first.WindowStart, next.WindowStart)
	require.Equal(t, first.WindowEnd, next.WindowEnd)
	require.Len(t, next.Rows, 5)
	require.Empty(t, next.Cursor)
	ids := map[string]bool{}
	for _, row := range append(first.Rows, next.Rows...) {
		require.False(t, ids[row.ID])
		ids[row.ID] = true
	}
	fresh, err := e.meliCalendarAt(owner, "", zone, "", "", after)
	require.NoError(t, err)
	require.Equal(t, "2026-11-12T07:00:00Z", fresh.WindowStart)
	require.NotEqual(t, first.WindowStart, fresh.WindowStart)
}
