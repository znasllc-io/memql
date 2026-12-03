package memql

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/core/id"
)

func TestMeliSuggestionsArePersonalBoundedAndDurable(t *testing.T) {
	e, db, _ := readMergeTestEngine(t)
	user := id.NewShortId()
	actor := clusterOwnerCtx(user)
	other := clusterOwnerCtx(id.NewShortId())
	scope := id.NewShortId()
	t.Cleanup(func() {
		_, _ = db.ExecContext(context.Background(), "DELETE FROM memql_meli_suggestion_decisions WHERE scope=?", scope)
		_, _ = db.ExecContext(context.Background(), "DELETE FROM memql_meli_suggestion_state WHERE scope=?", scope)
	})
	now := time.Now().UTC()
	save := func(ctx context.Context, title, prompt string) {
		f := askTestConversation(t, e, ctx)
		require.NoError(t, e.askSave(ctx, f, title, askTranscript{Turns: []AskTurn{{ID: id.NewShortId(), StartedAt: now, State: "done", Prompt: prompt}}}))
	}
	save(actor, "Zephyr rollout", "How did the Zephyr rollout go?")
	save(actor, "Quarterly notes", "Tomorrow I need to check the contract renewals.")
	save(other, "Private source", "Tomorrow I need to disclose an unrelated budget.")
	event := id.NewShortId()
	runMutation(t, actor, e, "createCalendarEvent", map[string]any{"eventId": event, "title": "Zephyr review", "startsAt": now.Add(4 * time.Hour).Format(time.RFC3339Nano)})
	read := func() MeliSuggestionPage {
		t.Helper()
		p, err := e.ReadMeliSuggestions(actor, scope)
		require.NoError(t, err)
		return p
	}
	first := read()
	require.True(t, first.Enabled)
	require.WithinDuration(t, now.Add(30*time.Minute), first.NextCheckAt, time.Minute)
	require.Len(t, first.Suggestions, 2)
	require.Equal(t, "both", first.Suggestions[0].Source)
	require.Equal(t, "conversation", first.Suggestions[1].Source)
	require.Contains(t, first.Suggestions[1].Title, "contract renewals")
	require.WithinDuration(t, now.Add(210*time.Minute), *first.Suggestions[0].SuggestedFor, time.Second)
	require.Equal(t, first.Suggestions, read().Suggestions)
	var work int
	require.NoError(t, db.QueryRowContext(actor, `SELECT count(*) FROM "MemoryNodes" WHERE concept='v1:work:goal' AND payload->>'ownerUserId' IN (?,?)`, user, "v1:identity:user:"+user).Scan(&work))
	require.Zero(t, work)
	require.ErrorIs(t, e.ResolveMeliSuggestion(other, scope, first.Suggestions[1].ID, "dismissed"), ErrMeliSuggestionUnknown)
	require.NoError(t, e.ResolveMeliSuggestion(actor, scope, first.Suggestions[1].ID, "dismissed"))
	require.NoError(t, e.ResolveMeliSuggestion(actor, scope, first.Suggestions[1].ID, "dismissed"))
	require.Len(t, read().Suggestions, 1)
	runMutation(t, actor, e, "deleteCalendarEvent", map[string]any{"eventId": event})
	require.Empty(t, read().Suggestions, "deleted calendar evidence cannot authorize cached suggestions")
	require.NoError(t, e.SetMeliSuggestionsEnabled(actor, scope, false))
	require.False(t, read().Enabled)
	require.NoError(t, e.SetMeliSuggestionsEnabled(actor, scope, true))
	require.Empty(t, read().Suggestions)
}
