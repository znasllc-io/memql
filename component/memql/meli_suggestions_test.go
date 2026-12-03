package memql

import (
	"testing"
	"time"
)

func TestScheduledSuggestionDoesNotGenerateAnotherPreparationTask(t *testing.T) {
	now := time.Now().UTC()
	event := func(id, title string) map[string]any {
		return map[string]any{"id": id, "occurrenceId": id, "title": title, "startsAt": now.Add(time.Hour).Format(time.RFC3339Nano), "createdAt": now}
	}
	events := []map[string]any{
		event("v1:calendar:calendarEvent:meli-followup-73a9b575", "Renamed quarterly review task"),
		event("v1:calendar:calendarEvent:team-review", "Quarterly review"),
	}
	got := buildMeliCandidates("owner", now, nil, events)
	if len(got) != 1 || got[0].Title != "Prepare for Quarterly review" {
		t.Fatalf("Expected one suggestion for the original review, got %+v", got)
	}
}
