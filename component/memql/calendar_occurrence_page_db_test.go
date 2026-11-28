package memql

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/core/id"
)

func TestCalendarOccurrencePagesAreOwnedAndDistinct(t *testing.T) {
	eng, _, _ := sharedReadMergeEngine(t)
	owner, other := rowAuthzCallerCtx(id.NewShortId()), rowAuthzCallerCtx(id.NewShortId())
	create := func(ctx context.Context, title, start, end, rule string) string {
		t.Helper()
		args := map[string]any{"title": title, "startsAt": start, "eventId": id.NewShortId()}
		if rule != "" {
			args["recurrence"] = rule
		}
		if end != "" {
			args["endsAt"] = end
		}
		return runMutation(t, ctx, eng, "createCalendarEvent", args)
	}
	from, until := "2026-03-01T00:00:00Z", "2026-05-01T00:00:00Z"
	type page struct {
		Occurrences []map[string]any `json:"occurrences"`
		NextCursor  string           `json:"nextCursor"`
	}
	read := func(ctx context.Context, start, end, cursor string) (page, error) {
		t.Helper()
		call, err := langparser.RenderCall("calendarOccurrencesInWindow", map[string]any{"windowStart": start, "windowEnd": end, "cursor": cursor})
		require.NoError(t, err)
		r, err := eng.Execute(ctx, "builtin "+call)
		if err != nil {
			return page{}, err
		}
		rows := MaterializeRows(r.OutputPayload())
		require.Len(t, rows, 1)
		data, err := json.Marshal(rows[0])
		require.NoError(t, err)
		var p page
		require.NoError(t, json.Unmarshal(data, &p))
		return p, nil
	}
	create(owner, "unsupported", "2020-01-01T12:00:00Z", "2020-01-01T13:00:00Z", "FREQ=SECONDLY")
	series := create(owner, "daily reminder", "2026-01-01T09:00:00Z", "", "FREQ=DAILY")
	create(owner, "carry in", "2026-02-27T23:00:00Z", "2026-03-02T00:00:00Z", "")
	deleted := create(owner, "deleted", "2026-01-05T12:00:00Z", "", "FREQ=DAILY")
	runMutation(t, owner, eng, "deleteCalendarEvent", map[string]any{"eventId": deleted})
	create(other, "secret", "2026-01-01T09:00:00Z", "", "FREQ=DAILY")
	first, err := read(owner, from, until, "")
	require.NoError(t, err)
	require.Len(t, first.Occurrences, 50)
	require.NotEmpty(t, first.NextCursor)
	second, err := read(owner, from, until, first.NextCursor)
	require.NoError(t, err)
	require.Empty(t, second.NextCursor)
	titles, ids := map[string]int{}, map[string]bool{}
	for _, r := range append(first.Occurrences, second.Occurrences...) {
		title := r["title"].(string)
		titles[title]++
		k := r["occurrenceId"].(string)
		require.False(t, ids[k])
		ids[k] = true
		switch title {
		case "daily reminder":
			require.Equal(t, series, r["id"])
			require.Equal(t, "expanded", r["recurrenceStatus"])
			require.Equal(t, "", r["endsAt"])
			require.Equal(t, "2026-01-01T09:00:00Z", r["seriesStartsAt"])
			_, err := time.Parse(time.RFC3339Nano, r["createdAt"].(string))
			require.NoError(t, err)
		case "unsupported":
			require.Equal(t, "unsupported", r["recurrenceStatus"])
			require.Equal(t, "", r["startsAt"])
			require.Equal(t, "2020-01-01T12:00:00Z", r["seriesStartsAt"])
		case "carry in":
			require.Equal(t, "single", r["recurrenceStatus"])
		}
	}
	require.Equal(t, map[string]int{"daily reminder": 61, "unsupported": 1, "carry in": 1}, titles)
	_, err = read(other, from, until, first.NextCursor)
	require.Error(t, err)
	_, err = read(owner, "2026-03-02T00:00:00Z", until, first.NextCursor)
	require.Error(t, err)
	_, err = read(context.Background(), from, until, "")
	require.Error(t, err)

	// More than one source page: all of the first page's finite series
	// have ended. Keep the continuation until the older in-window row is read.
	sparse := rowAuthzCallerCtx(id.NewShortId())
	create(sparse, "exact point", from, from, "")
	for i := 0; i < 50; i++ {
		create(sparse, "exhausted", "2002-03-01T09:00:00Z", "", "FREQ=WEEKLY;COUNT=2")
	}
	empty, err := read(sparse, from, until, "")
	require.NoError(t, err)
	require.Empty(t, empty.Occurrences)
	require.NotEmpty(t, empty.NextCursor)
	last, err := read(sparse, from, until, empty.NextCursor)
	require.NoError(t, err)
	require.Len(t, last.Occurrences, 1)
	require.Equal(t, "exact point", last.Occurrences[0]["title"])
	require.Empty(t, last.NextCursor)
}
