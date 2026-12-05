package memql

import (
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/znasllc-io/memql/component/auth"
)

const calendarEventConcept = "v1:calendar:calendarEvent"

// Inspect the stored and final row after the merge and before-write hooks. A direct
// SDK mutation, raw write or authored mutation must preserve a booking's ownership by
// its source, even if the request attempts to strip the source or its reference.
func (e *MemQLEngine) validateCalendarEventWrite(ctx context.Context, id string, prior, final map[string]any) error {
	suffix, reserved := strings.CutPrefix(BareShortId(id), "callkey-")
	if reserved {
		_, err := hex.DecodeString(suffix)
		reserved = len(suffix) == 64 && err == nil
	}
	if !auth.OriginFromContext(ctx).IsInternal() && (reserved || prior["source"] == "externalSync" || final["source"] == "externalSync") {
		// Revoking a grant leaves the person's last copy in place. Only a soft
		// delete of that unchanged snapshot is permitted. Link ids are unique
		// per generation, so an absent generation can never be reactivated.
		managed := errors.New("this calendar event is managed by its source")
		ref, _ := prior["externalRef"].(string)
		booking, generation, ok := CalendarBookingReference(ref)
		if prior["source"] != "externalSync" || !ok || booking == "" || final["deleted"] != true || prior["deleted"] == true || e.db == nil {
			return managed
		}
		for k := range final {
			if k != "deleted" && payloadFieldChanged(prior, final, k) {
				return managed
			}
		}
		for k := range prior {
			if k != "deleted" && payloadFieldChanged(prior, final, k) {
				return managed
			}
		}
		owner, _ := prior["ownerUserId"].(string)
		var linked bool
		if err := e.db.QueryRowContext(ctx, "SELECT EXISTS (SELECT 1 FROM identity_callkey_links WHERE user_id=? AND link_id=?)", BareShortId(owner), generation).Scan(&linked); err != nil {
			return errors.New("could not verify the booking calendar link")
		}
		if linked {
			return managed
		}
		return nil
	}
	if linked, _ := final["workId"].(string); linked != "" {
		rule, _ := final["recurrence"].(string)
		if rule != "" || final["source"] != "native" {
			return errors.New("only a single native calendar event can schedule existing work")
		}
		if payloadFieldChanged(prior, final, "workId") {
			if len(linked) > 512 || !strings.HasPrefix(linked, "v1:work:goal:") || BareShortId(linked) == linked {
				return errors.New("calendar work must refer to available work")
			}
			goals, err := e.PersonalWorkGoals(ctx, linked, nil, "")
			if err != nil {
				return errors.New("calendar work must refer to available work")
			}
			found, err := e.database().NewSelect().TableExpr("(?) h", goals).Where("h.id=?", linked).Exists(ctx)
			if err != nil || !found {
				return errors.New("calendar work must refer to available work")
			}
		}
	}
	if !payloadFieldChanged(prior, final, "startsAt") && !payloadFieldChanged(prior, final, "endsAt") {
		return nil
	}
	startText, _ := final["startsAt"].(string)
	endText, _ := final["endsAt"].(string)
	if endText == "" {
		return nil
	}
	start, startErr := time.Parse(time.RFC3339Nano, startText)
	end, endErr := time.Parse(time.RFC3339Nano, endText)
	if startErr == nil && endErr == nil && !end.After(start) {
		return errors.New("calendar event end must be after its start")
	}
	return nil
}

// CalendarBookingReference returns the opaque booking marker and link generation
// from a calendar projection. Its source reference contains no admission URL.
func CalendarBookingReference(ref string) (marker, generation string, ok bool) {
	body, ok := strings.CutPrefix(ref, "callkey:")
	if !ok {
		return "", "", false
	}
	marker, generation, ok = strings.Cut(body, ":")
	return marker, generation, ok && marker != "" && generation != "" && !strings.Contains(generation, ":")
}

// Calendar range reads compare instants, including existing events stored with an
// offset or without fractional seconds. The ordinary JSON string comparator is
// bytewise, so either spelling can put an event on the wrong side of the window.
type calendarInstant string

func calendarRangeInstant(concept, field string, op ComparisonOperator, value any) (calendarInstant, bool) {
	s, ok := value.(string)
	if !ok || concept != calendarEventConcept || (field != "startsAt" && field != "endsAt") || !isOrderingOperator(op) {
		return "", false
	}
	return calendarInstant(s), true
}

func (v calendarInstant) compile(field string, op ComparisonOperator) (compiledExpression, error) {
	target, err := time.Parse(time.RFC3339Nano, string(v))
	if err != nil {
		return compiledExpression{}, err
	}
	operator, err := sqlOperatorForComparison(op)
	if err != nil {
		return compiledExpression{}, err
	}
	// PostgreSQL timestamps round to microseconds. Read the integral second with its
	// original offset and add the decimal fraction separately to preserve the same
	// nanosecond comparison as the in-process post-filter. CASE keeps unrelated
	// concepts' free-form text and the optional end's empty sentinel out of the cast.
	instant := fmt.Sprintf("(EXTRACT(EPOCH FROM regexp_replace((%[1]s), '[.][0-9]+', '')::timestamptz) + COALESCE(('0.' || substring((%[1]s) from '[.]([0-9]+)'))::numeric, 0))", field)
	return compiledExpression{
		sql:  fmt.Sprintf("(CASE WHEN concept = ? AND NULLIF((%s), '') IS NOT NULL THEN %s END %s (?::numeric + ?::numeric / 1000000000))", field, instant, operator),
		args: []any{calendarEventConcept, target.Unix(), target.Nanosecond()},
	}, nil
}
