package memql

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
	langparser "github.com/znasllc-io/memql/component/language/parser"
)

func TestClientCalendarConsentAndPersonalIsolation(t *testing.T) {
	e, account, revision := hierarchyFixture(t)
	selected := accountCanonicalPrefix + account
	client := rankActorCtx("client-owner", "viewer")
	primary := rankActorCtx("primary-owner", auth.RoleOwner)
	act := func(ctx context.Context, kind, name string, args map[string]any) ([]map[string]any, error) {
		t.Helper()
		call, err := langparser.RenderCall(name, args)
		require.NoError(t, err)
		r, err := e.Execute(ctx, kind+" "+call)
		if err != nil {
			return nil, err
		}
		return MaterializeRows(r.OutputPayload()), nil
	}
	checkEvent := func(rows []map[string]any, title, starts string) {
		t.Helper()
		require.Len(t, rows, 1)
		events := rows[0]["occurrences"].([]any)
		require.Len(t, events, 1)
		event := events[0].(map[string]any)
		require.Equal(t, title, event["title"])
		require.Equal(t, starts, event["startsAt"])
	}
	state, err := hierarchyCall(t, e, "primary-owner", auth.RoleOwner, account, map[string]any{"revision": revision, "operation": "apps", "apps": []string{"app:calendar"}})
	require.NoError(t, err)
	grant := func(role string) {
		t.Helper()
		state, err = hierarchyCall(t, e, "client-owner", "viewer", account, map[string]any{"revision": state["revision"], "operation": "members", "userIds": []string{"primary-owner"}, "role": role, "apps": []string{"app:calendar"}})
		require.NoError(t, err)
	}

	sharedID := accountCalendarConcept + ":review-shared"
	from, until := "2026-11-10T00:00:00Z", "2026-11-11T00:00:00Z"
	window := map[string]any{"accountId": selected, "windowStart": from, "windowEnd": until}
	create := map[string]any{"accountId": selected, "eventId": sharedID, "title": "Client review", "startsAt": "2026-11-03T09:00:00Z", "recurrence": "FREQ=WEEKLY;COUNT=2"}
	_, err = act(primary, "mutation", "createAccountCalendarEvent", create)
	require.Error(t, err)
	_, err = act(client, "mutation", "createAccountCalendarEvent", create)
	require.NoError(t, err)
	_, err = act(client, "mutation", "createCalendarEvent", map[string]any{"title": "Private appointment", "startsAt": "2026-11-10T13:00:00Z"})
	require.NoError(t, err)
	edit := func(args map[string]any) error {
		_, err := act(client, "mutation", "updateAccountCalendarEvent", args)
		return err
	}
	require.NoError(t, edit(map[string]any{"accountId": selected, "eventId": sharedID, "payload": map[string]any{"location": "Room 2"}}))
	detailRows, err := act(client, "query", "accountCalendarEventById", map[string]any{"accountId": selected, "eventId": sharedID})
	require.NoError(t, err)
	require.Len(t, detailRows, 1)
	require.Equal(t, "Room 2", detailRows[0]["location"])
	wireRows, err := act(client, "query", "accountCalendarEventById", map[string]any{"accountId": account, "eventId": BareShortId(sharedID)})
	require.NoError(t, err)
	require.Len(t, wireRows, 1, "the browser wire shortens both ids")
	require.Equal(t, "Room 2", wireRows[0]["location"])
	// Named writes may discard a caller-supplied author before reaching the
	// checker. In every case the persisted event keeps its original author.
	_ = edit(map[string]any{"accountId": selected, "eventId": sharedID, "payload": map[string]any{"ownerUserId": "primary-owner"}})
	detailRows, err = act(client, "query", "accountCalendarEventById", map[string]any{"accountId": selected, "eventId": sharedID})
	require.NoError(t, err)
	require.Equal(t, "client-owner", BareShortId(stringArg(detailRows[0], "ownerUserId")))
	require.Error(t, edit(map[string]any{"accountId": accountCanonicalPrefix + "other", "eventId": sharedID, "payload": map[string]any{"accountId": selected, "location": "wrong calendar"}}))
	choices, err := act(primary, "builtin", "calendarAccountChoices", nil)
	require.NoError(t, err)

	for _, c := range choices {
		require.NotEqual(t, selected, c["accountId"])
	}
	shareDirectory := func(want bool) {
		t.Helper()
		dir, err := e.shareDirectoryFor(primary, true)
		require.NoError(t, err)
		require.Equal(t, want, dir.offersGroup("acct-"+account), "recipient picker must also protect the client roster")
	}
	shareDirectory(false)
	_, err = act(primary, "builtin", "calendarOccurrencesInWindow", window)
	require.Error(t, err)

	detail := map[string]any{"accountId": selected, "eventId": sharedID}
	grant("viewer")
	choices, err = act(primary, "builtin", "calendarAccountChoices", nil)
	require.NoError(t, err)
	require.Len(t, choices, 1)
	require.Equal(t, selected, choices[0]["accountId"])
	require.Equal(t, false, choices[0]["canWrite"])
	rows, err := act(primary, "builtin", "calendarOccurrencesInWindow", window)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	checkEvent(rows, "Client review", "2026-11-10T09:00:00Z")
	_, err = act(primary, "mutation", "deleteAccountCalendarEvent", detail)
	require.Error(t, err)
	rows, err = act(primary, "query", "accountCalendarEventById", detail)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	rows, err = act(client, "builtin", "calendarOccurrencesInWindow", map[string]any{"windowStart": from, "windowEnd": until})
	require.NoError(t, err)
	checkEvent(rows, "Private appointment", "2026-11-10T13:00:00Z")

	// Removing the existing member's access to Calendar closes reads, including
	// repeated detail lookups on the same caller and event id.
	_, err = hierarchyCall(t, e, "client-owner", "viewer", account, map[string]any{"revision": state["revision"], "operation": "members", "userIds": []string{"primary-owner"}, "role": "viewer", "apps": []string{}})
	require.NoError(t, err)
	rows, err = act(primary, "query", "accountCalendarEventById", detail)
	require.NoError(t, err)
	require.Empty(t, rows)
	_, err = act(primary, "builtin", "calendarOccurrencesInWindow", window)
	require.Error(t, err)
}
