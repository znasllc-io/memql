package memql

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
)

// MeliCalendarOccurrence is a dated appearance of an authorized Calendar
// event. The series ID is stable across schedule changes; each occurrence
// keeps the native Calendar identity for this instance.
type MeliCalendarOccurrence struct {
	ID               string `json:"id"`
	Kind             string `json:"kind"`
	EventID          string `json:"eventId"`
	AccountID        string `json:"accountId,omitempty"`
	WorkID           string `json:"workId,omitempty"`
	WorkDate         string `json:"workDate,omitempty"`
	CanLinkWork      bool   `json:"canLinkWork,omitempty"`
	Name             string `json:"name"`
	Date             string `json:"date"`
	EndsAt           string `json:"endsAt,omitempty"`
	AllDay           bool   `json:"allDay"`
	Location         string `json:"location,omitempty"`
	Notes            string `json:"notes,omitempty"`
	RecurrenceStatus string `json:"recurrenceStatus"`
	State            string `json:"state"`
	Status           int    `json:"status"`
	Context          string `json:"context"`
}
type MeliCalendarPage struct {
	Unit        string                   `json:"unit"`
	Rows        []MeliCalendarOccurrence `json:"rows"`
	Cursor      string                   `json:"cursor"`
	WindowStart string                   `json:"windowStart"`
	WindowEnd   string                   `json:"windowEnd"`
	Unsupported int                      `json:"unsupported,omitempty"`
}

func (e *MemQLEngine) ReadMeliCalendar(ctx context.Context, month, zone, account, cursor string, accountScope ...string) (MeliCalendarPage, error) {
	return e.meliCalendarAt(ctx, month, zone, account, cursor, time.Now(), accountScope...)
}

func (e *MemQLEngine) meliCalendarAt(ctx context.Context, month, zone, account, cursor string, now time.Time, accountScope ...string) (MeliCalendarPage, error) {
	page := MeliCalendarPage{Unit: "occurrence", Rows: []MeliCalendarOccurrence{}}
	ac, ok := auth.AccessFromContext(ctx)
	if !ok || ac == nil || ac.UserId == "" || ac.Synthetic || ac.Unranked || ac.IsConnector() || ac.IsAnonymousActor() || !e.GlobalDataCapable(ctx, auth.VerbRead) {
		return page, ErrMeliHistoryAccess
	}
	if zone == "" {
		zone = "UTC"
	}
	if zone == "Local" || len(zone) > 128 || len(cursor) > 8192 {
		return page, ErrMeliHistorySelection
	}
	location, err := time.LoadLocation(zone)
	if err != nil {
		return page, ErrMeliHistorySelection
	}
	// A rolling agenda is relative to its first read. Keep both the local
	// day and the past/future cutoff stable until its final continuation.
	if month == "" && cursor != "" {
		anchor, continuation, ok := strings.Cut(cursor, "|")
		if !ok || continuation == "" {
			return page, ErrMeliHistorySelection
		}
		now, err = time.Parse(time.RFC3339Nano, anchor)
		if err != nil {
			return page, ErrMeliHistorySelection
		}
		cursor = continuation
	}
	now = now.In(location)
	start := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, location)
	// A rolling year is finite even for a recurrence with no end. Each
	// explicit month can be browsed beyond that initial horizon.
	end := start.AddDate(1, 0, 0)
	if maxEnd := start.Add(366 * 24 * time.Hour); end.After(maxEnd) {
		end = maxEnd
	}
	if month != "" {
		start, err = time.ParseInLocation("2006-01", month, location)
		if err != nil {
			return page, ErrMeliHistorySelection
		}
		end = start.AddDate(0, 1, 0)
	}
	page.WindowStart, page.WindowEnd = start.UTC().Format(time.RFC3339Nano), end.UTC().Format(time.RFC3339Nano)
	concept := calendarEventConcept
	if account == "" {
		if !e.OrganizationCapable(ctx, "", auth.VerbRead, "app:calendar") {
			return page, ErrMeliHistoryAccess
		}
	} else {
		// The occurrence reader revalidates access to the selected account.
		concept = "v1:calendar:accountCalendarEvent"
	}
	if e.stagedConceptWithheld(e.stagedScopeFor(ctx), concept) {
		return page, nil
	}
	nodes, err := e.calendarOccurrencesBuiltin(ctx, map[string]any{"windowStart": page.WindowStart, "windowEnd": page.WindowEnd, "cursor": cursor, "accountId": account}, 0)
	if errors.Is(err, errCalendarOccurrenceCursor) {
		return page, ErrMeliHistorySelection
	}
	if err != nil {
		return page, err
	}
	if len(nodes) != 1 {
		return page, fmt.Errorf("calendar returned an invalid occurrence page")
	}
	var native struct {
		Rows []struct {
			ID           string `json:"id"`
			OccurrenceID string `json:"occurrenceId"`
			WorkID       string `json:"workId"`
			Title        string `json:"title"`
			Source       string `json:"source"`
			StartsAt     string `json:"startsAt"`
			EndsAt       string `json:"endsAt"`
			AllDay       bool   `json:"allDay"`
			Location     string `json:"location"`
			Notes        string `json:"notes"`
			Status       string `json:"recurrenceStatus"`
		} `json:"occurrences"`
		Next string `json:"nextCursor"`
	}
	if err = json.Unmarshal(nodes[0].Payload, &native); err != nil {
		return page, err
	}
	ctx = contextWithAccountScopeMemo(ctx, e)
	canLink := account == "" && e.GlobalDataCapable(ctx, auth.VerbUpdate) && e.meliWorkReadable(ctx)
	page.Cursor = native.Next
	if month == "" && page.Cursor != "" {
		page.Cursor = now.UTC().Format(time.RFC3339Nano) + "|" + page.Cursor
	}
	var linked []string
	if account == "" {
		for _, row := range native.Rows {
			if row.WorkID != "" {
				linked = append(linked, row.WorkID)
			}
		}
	}
	visibleWork := map[string]string{}
	if len(linked) > 0 && e.meliWorkReadable(ctx) {
		scope := ""
		if len(accountScope) > 0 {
			scope = accountScope[0]
		}
		history, err := e.meliGoalHistory(ctx, ac.UserId, "", scope)
		if err != nil {
			return page, err
		}
		var authorized []struct {
			ID   string
			Date time.Time
		}
		err = e.database().NewSelect().TableExpr("(?) h", history).ColumnExpr("h.id,h.date").Where("h.id IN (?)", bun.In(linked)).Scan(ctx, &authorized)
		if err != nil {
			return page, err
		}
		for _, work := range authorized {
			visibleWork[work.ID] = work.Date.UTC().Format(time.RFC3339Nano)
		}
	}
	for _, row := range native.Rows {
		if row.Status == "unsupported" {
			page.Unsupported++
			continue
		}
		startAt, err := time.Parse(time.RFC3339Nano, row.StartsAt)
		if err != nil {
			return page, fmt.Errorf("calendar returned an invalid occurrence start")
		}
		isPast := startAt.Before(now)
		if row.EndsAt != "" {
			finish, err := time.Parse(time.RFC3339Nano, row.EndsAt)
			if err != nil {
				return page, fmt.Errorf("calendar returned an invalid occurrence end")
			}
			isPast = !finish.After(now)
		}
		if month == "" && isPast {
			continue
		}
		state := "scheduled"
		if isPast {
			state = "past"
		}
		workID := ""
		workDate := visibleWork[row.WorkID]
		if workDate != "" {
			workID = row.WorkID
		}
		page.Rows = append(page.Rows, MeliCalendarOccurrence{ID: row.OccurrenceID, WorkID: workID, WorkDate: workDate, CanLinkWork: canLink && row.Status == "single" && row.Source == "native", EventID: row.ID, AccountID: account, Name: row.Title, Date: row.StartsAt, EndsAt: row.EndsAt, AllDay: row.AllDay, Location: row.Location, Notes: row.Notes, RecurrenceStatus: row.Status, Kind: "event", Context: "Calendar", State: state, Status: 3})
	}
	return page, nil
}
