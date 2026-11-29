package calls

import (
	"context"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
)

// Expand the linked owner's private projection with the same clock and bounds
// as the agenda. A reschedule can exclude its own booking across mirrors.
func nativeEventSpans(ctx context.Context, row map[string]any, owner string, excluded map[string]bool, window callrules.Interval) ([]memql.CalendarOccurrence, error) {
	if memql.BareShortId(rowString(row, "ownerUserId")) != owner {
		return nil, callrules.ErrForbidden
	}
	if marker, _, ok := memql.CalendarBookingReference(rowString(row, "externalRef")); ok && rowString(row, "source") == "externalSync" && excluded[marker] {
		return nil, nil
	}
	return memql.CalendarOccurrences(ctx, rowString(row, "startsAt"), rowString(row, "endsAt"), rowBool(row, "allDay"), rowString(row, "recurrence"), window.Start, window.End)
}
