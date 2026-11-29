package memql

import (
	"context"
	"testing"

	"github.com/znasllc-io/memql/core/id"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
)

func TestCalendarWindowOverlapInstantsOwnershipAndProjection(t *testing.T) {
	eng, _, _ := sharedReadMergeEngine(t)
	owner := rowAuthzCallerCtx(uniqueSuffix("calendar-owner"))
	other := rowAuthzCallerCtx(uniqueSuffix("calendar-other"))
	create := func(ctx context.Context, title, start, end string, allDay bool) string {
		t.Helper()
		args := map[string]any{"title": title, "eventId": id.NewShortId(), "startsAt": start, "allDay": allDay}
		if end != "" {
			args["endsAt"] = end
		}
		return runMutation(t, ctx, eng, "createCalendarEvent", args)
	}
	create(owner, "carry in", "2027-02-01T21:00:00+10:00", "2027-02-01T23:00:00+10:00", false)
	create(owner, "cross midnight", "2027-01-31T23:00:00Z", "2027-02-02T03:00:00Z", false)
	create(owner, "next day in offset", "2027-02-02T01:00:00+12:00", "", false)
	create(owner, "included reminder", "2027-02-01T12:00:00.000Z", "", false)
	create(owner, "ends exactly at start", "2027-02-01T10:00:00Z", "2027-02-01T12:00:00.000Z", false)
	create(owner, "starts exactly at end", "2027-02-01T14:00:00Z", "", false)
	create(owner, "all day", "2027-02-01T00:00:00Z", "", true)
	create(other, "private", "2027-02-01T13:00:00Z", "", false)
	deleted := create(owner, "removed", "2027-02-01T13:00:00Z", "", false)
	runMutation(t, owner, eng, "deleteCalendarEvent", map[string]any{"eventId": deleted})
	res, err := eng.Execute(owner, `query eventsInWindow(windowStart:"2027-02-01T12:00:00Z",windowEnd:"2027-02-01T14:00:00Z")`)
	require.NoError(t, err)
	var titles []string
	for _, r := range MaterializeRows(res) {
		titles = append(titles, r["title"].(string))
	}
	require.ElementsMatch(t, []string{"carry in", "cross midnight", "next day in offset", "included reminder", "all day"}, titles)
	server := auth.ContextWithInternalOrigin(owner)
	copyID := runMutation(t, server, eng, "saveLinkedCalendarEvent", map[string]any{"eventId": uniqueSuffix("copy"), "externalRef": "callkey:example", "title": "meeting", "startsAt": "2027-02-01T13:00:00Z", "endsAt": "2027-02-01T14:00:00Z", "versionTime": "2026-01-01T00:00:00Z", "deleted": false})
	_, err = eng.Execute(owner, `mutation deleteCalendarEvent(eventId:"`+copyID+`")`)
	require.ErrorContains(t, err, "managed by its source")
	_, err = eng.Execute(owner, `mutation updateCalendarEvent(eventId:"`+copyID+`", payload: {"source":"native","title":"overwritten"})`)
	require.ErrorContains(t, err, "managed by its source")
}
