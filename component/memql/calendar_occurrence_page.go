package memql

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	langparser "github.com/znasllc-io/memql/component/language/parser"
)

const calendarOccurrencePageSize = 50

// ErrCalendarOccurrenceCursor identifies an invalid or stale calendar page cursor.
var ErrCalendarOccurrenceCursor = errors.New("invalid calendar cursor for this window")
var ErrCalendarPageChanged = errors.New("calendar changed while paging; refresh the agenda")

// One seed can yield more than one output page. Retain the inner seed-page
// cursor and a witnessed seed + occurrence offset when resuming within it.
type calendarPageCursor struct {
	Window  string `json:"w"`
	Inner   string `json:"c,omitempty"`
	Seed    string `json:"s,omitempty"`
	Version string `json:"v,omitempty"`
	Index   int    `json:"i,omitempty"`
}

func decodeCalendarPage(input, window string) (calendarPageCursor, error) {
	start := calendarPageCursor{Window: window}
	if input == "" {
		return start, nil
	}
	var c calendarPageCursor
	if len(input) <= 8192 {
		data, err := base64.RawURLEncoding.DecodeString(input)
		if err == nil && json.Unmarshal(data, &c) == nil && c.Window == window && c.Index >= 0 && (c.Seed != "" && c.Version != "" || c.Seed == "" && c.Inner != "" && c.Index == 0) {
			return c, nil
		}
	}
	return start, ErrCalendarOccurrenceCursor
}

func (c calendarPageCursor) encode() string {
	data, _ := json.Marshal(c) // only primitive fields
	return base64.RawURLEncoding.EncodeToString(data)
}

// CalendarOccurrences reads the native calendar page using the requesting actor.
func (e *MemQLEngine) CalendarOccurrences(ctx context.Context, args map[string]any) ([]memorynodes.MemoryNode, error) {
	return e.calendarOccurrencesBuiltin(ctx, args, 0)
}

func (e *MemQLEngine) calendarOccurrencesBuiltin(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	ac, ok := auth.AccessFromContext(ctx)
	if !ok || ac == nil || ac.UserId == "" {
		return nil, errors.New("calendar requires sign-in")
	}
	from, err := time.Parse(time.RFC3339Nano, stringArg(args, "windowStart"))
	if err != nil {
		return nil, errors.New("invalid calendar window start")
	}
	until, err := time.Parse(time.RFC3339Nano, stringArg(args, "windowEnd"))
	if err != nil || !until.After(from) || until.Sub(from) > 366*24*time.Hour {
		return nil, errors.New("calendar window must be positive and at most 366 days")
	}
	fromText, untilText := from.UTC().Format(time.RFC3339Nano), until.UTC().Format(time.RFC3339Nano)
	owner := BareShortId(ac.UserId)
	// A SELECTED CLIENT CALENDAR (account_calendar.go) pages that account's
	// shared events instead of the caller's own. The account must be one whose
	// calendar the caller may read now, by the one list their read is cut by
	// (calendarReadAccounts), so a calendar the OS still shows after Calendar
	// was taken away is refused here rather than paged as empty. The account
	// is part of the window's signature, so a cursor of one calendar cannot be
	// replayed against another, nor against the personal agenda.
	account := ""
	scope := owner
	if ac.WorkScope != "" {
		scope += "\x00work:" + ac.WorkScope
	}
	sourceQuery := "eventsInWindow"
	sourceArgs := map[string]any{"windowStart": fromText, "windowEnd": untilText, "includeSeries": true}
	if selected := stringArg(args, "accountId"); selected != "" {
		account, err = BareAccountID(selected)
		if err != nil || account == primaryAccountBareId() || !slices.Contains(e.calendarReadAccounts(ctx), account) {
			return nil, ErrOrganizationRowForbidden
		}
		sourceQuery = "accountCalendarEventsInWindow"
		sourceArgs["accountId"] = accountCanonicalPrefix + account
		scope += "\x00account:" + account
	}
	sig := sha256.Sum256([]byte(scope + "\x00" + fromText + "\x00" + untilText))
	window := hex.EncodeToString(sig[:])
	c, err := decodeCalendarPage(stringArg(args, "cursor"), window)
	if err != nil {
		return nil, err
	}
	// Run the regular calendar query as this caller. Both the stored owner (or
	// shared calendar) rule and its deleted predicate apply before pagination.
	// No service actor or raw cross-owner scan participates in constructing the
	// result.
	call, err := langparser.RenderCall(sourceQuery, sourceArgs)
	if err != nil {
		return nil, err
	}
	read := ContextWithFreshRead(ContextWithRootsOnlyRead(ContextWithCursor(ctx, c.Inner)))
	result, err := e.Execute(read, "query "+call)
	if err != nil {
		return nil, err
	}
	next, err := ResultPageCursor(result)
	if err != nil {
		return nil, err
	}
	out := make([]map[string]any, 0, calendarOccurrencePageSize)
	reply := func(cursor string) ([]memorynodes.MemoryNode, error) {
		return singleVirtualRow("memql:calendarOccurrencePage", "page", map[string]any{"occurrences": out, "nextCursor": cursor})
	}
	resumed := c.Seed == ""
	for _, row := range MaterializeRows(result) {
		id, version := stringArg(row, "id"), fmt.Sprint(row["createdAt"])
		// A personal row must be the caller's own; a shared row must record the
		// selected account, whoever published it.
		sourceOK := BareShortId(stringArg(row, "ownerUserId")) == owner
		if account != "" {
			sourceOK = BareShortId(stringArg(row, accountField)) == account
		}
		if id == "" || row["createdAt"] == nil || !sourceOK {
			return nil, errors.New("calendar query returned an invalid source")
		}
		offset := 0
		if !resumed {
			if c.Seed != id {
				continue
			}
			if c.Version != version {
				return nil, ErrCalendarPageChanged
			}
			resumed = true
			offset = c.Index
		}
		seedStart, seedEnd := stringArg(row, "startsAt"), stringArg(row, "endsAt")
		allDay, _ := row["allDay"].(bool)
		rule := stringArg(row, "recurrence")
		status := "single"
		if rule != "" {
			status = "expanded"
		}
		spans, err := CalendarOccurrences(ctx, seedStart, seedEnd, allDay, rule, from, until)
		if errors.Is(err, ErrCalendarRecurrence) {
			// Include the source once without claiming that it occupies any
			// particular time on this day. Other sources still render.
			status = "unsupported"
			spans = []CalendarOccurrence{{}}
		} else if err != nil {
			return nil, err
		}
		if offset > len(spans) {
			return nil, fmt.Errorf("invalid occurrence cursor offset: %w", ErrCalendarOccurrenceCursor)
		}
		for i := offset; i < len(spans); i++ {
			if len(out) == calendarOccurrencePageSize {
				return reply(calendarPageCursor{Window: window, Inner: c.Inner, Seed: id, Version: version, Index: i}.encode())
			}
			entry := maps.Clone(row)
			entry["seriesStartsAt"], entry["seriesEndsAt"] = seedStart, seedEnd
			entry["startsAt"], entry["endsAt"] = "", ""
			identity := "unsupported"
			if span := spans[i]; !span.Start.IsZero() {
				identity = span.Start.UTC().Format(time.RFC3339Nano)
				entry["startsAt"] = identity
				if !span.End.IsZero() {
					entry["endsAt"] = span.End.UTC().Format(time.RFC3339Nano)
				}
			}
			entry["occurrenceId"], entry["recurrenceStatus"] = id+"@"+identity, status
			out = append(out, entry)
		}
	}
	if !resumed {
		return nil, ErrCalendarPageChanged
	}
	if next != "" {
		return reply(calendarPageCursor{Window: window, Inner: next}.encode())
	}
	return reply("")
}
