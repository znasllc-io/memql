package calls

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"sort"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/identity/callkeylinks"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
)

const nativeEventConcept = "v1:calendar:calendarEvent"

func (s *Service) nativeCalendarTarget(ctx context.Context, site callrules.SiteRef, key string) (string, error) {
	_, link, err := s.nativeCalendarLink(ctx, site, key)
	return link, err
}

func (s *Service) nativeCalendarGate(ctx context.Context, site callrules.SiteRef, key string) (string, error) {
	owner, _, err := s.nativeCalendarLink(ctx, site, key)
	if err != nil || owner == "" {
		return "", err
	}
	return callkeylinks.OwnerGate(owner), nil
}

// Borrow the platform user only after resolving the durable grant. The outer
// request can be a shopper in the deployable's account or an operator on a
// maintenance pass. Its stated account and forwarded authority must not follow
// the actor switch into the person's calendar. Keep its deadline and cancellation.
type calendarCallContext struct{ context.Context }

func (calendarCallContext) Value(any) any { return nil }

func calendarActor(ctx context.Context, owner string) (context.Context, error) {
	if owner == "" || auth.IsRoleTestContext(ctx) {
		return nil, callrules.ErrForbidden
	}
	return auth.ContextWithInternalOrigin(auth.ContextWithUserActor(calendarCallContext{ctx}, owner)), nil
}

// The marker comes from the booking outbox. Its caller compares it across mirrors
// and pending scheduled calls. Owner + marker stays stable when the same person
// relinks. The separate live link check prevents an obsolete delivery from writing.
func calendarCopyID(owner, marker string) string {
	hash := sha256.Sum256([]byte(owner + "\x00" + marker))
	return "callkey-" + hex.EncodeToString(hash[:])
}

func (s *Service) nativeCalendarBusy(ctx context.Context, site callrules.SiteRef, key string, from, until time.Time, excludeKeys []string) ([]callrules.Interval, error) {
	if from.IsZero() || !from.Before(until) {
		return nil, callrules.ErrInvalid
	}
	owner, _, err := s.nativeCalendarLink(ctx, site, key)
	if err != nil || owner == "" {
		return nil, err
	}
	actor, err := calendarActor(ctx, owner)
	if err != nil {
		return nil, err
	}
	excluded := make(map[string]bool, len(excludeKeys))
	for _, marker := range excludeKeys {
		excluded[marker] = true
	}
	window := callrules.Interval{Start: from.UTC(), End: until.UTC()}
	var busy []callrules.Interval
	add := func(span callrules.Interval) {
		if span.End.After(window.Start) && span.Start.Before(window.End) && span.Start.Before(span.End) {
			if span.Start.Before(window.Start) {
				span.Start = window.Start
			}
			if span.End.After(window.End) {
				span.End = window.End
			}
			busy = append(busy, span)
		}
	}
	args := map[string]any{"windowStart": from.UTC().Format(time.RFC3339Nano), "windowEnd": until.UTC().Format(time.RFC3339Nano)}
	err = s.store.nativeCalendarRows(actor, "calendarBusyCandidates", args, func(row map[string]any) error {
		if memql.BareShortId(rowString(row, "ownerUserId")) != owner {
			return callrules.ErrForbidden
		}
		if marker, _, ok := memql.CalendarBookingReference(rowString(row, "externalRef")); ok && rowString(row, "source") == "externalSync" && excluded[marker] {
			return nil
		}
		start, end := rowTime(row, "startsAt"), rowTime(row, "endsAt")
		if start.IsZero() {
			return errIncompleteInventory
		}
		if end.IsZero() {
			if rowString(row, "endsAt") != "" {
				return errIncompleteInventory
			}
			if !rowBool(row, "allDay") {
				return nil
			} // A point reminder occupies no time.
			end = start.Add(24 * time.Hour)
		}
		if end.Before(start) {
			return errIncompleteInventory
		}
		add(callrules.Interval{Start: start, End: end})
		if rule := rowString(row, "recurrence"); rule != "" {
			return addCalendarRecurrences(ctx, rowString(row, "startsAt"), end.Sub(start), window, rule, add)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// The graph mirror may still be in the outbox. Other keys held by this person
	// reserve their confirmed meeting and break immediately, across sites too.
	keys, err := s.nativeCalendarKeys(ctx, owner)
	if err != nil {
		return nil, err
	}
	now := s.now()
	for _, linked := range keys {
		if linked.Site.SiteID == site.SiteID && linked.KeyID == key {
			continue
		}
		fresh := memql.ContextWithFreshRead(ctx)
		siteActor, ok := bookingsAs(fresh, linked.Site.OwnerUserID)
		if !ok {
			return nil, errNoOwner
		}
		err := s.store.nativeCalendarRows(siteActor, "callsScheduledCallsForKey", map[string]any{"keyId": linked.KeyID}, func(row map[string]any) error {
			booking := bookingFromRow(row)
			if booking.KeyID != linked.KeyID || booking.SiteID != linked.Site.SiteID || booking.ID == "" || booking.Start.IsZero() || !booking.Start.Before(booking.End) {
				return errIncompleteInventory
			}
			if excluded[calendarBookingKey(booking.SiteID, booking.KeyID, booking.ID)] || booking.status() == callrules.BookingCancelled {
				return nil
			}
			span, held, err := s.heldSpan(fresh, linked.Site.OwnerUserID, booking, now)
			if err != nil {
				return err
			}
			if held {
				add(span)
			}
			if booking.BufferedEnd.After(now) && !booking.BufferedStart.IsZero() {
				start := booking.BufferedStart
				if booking.status() == callrules.BookingEnded {
					start = booking.End
				}
				add(callrules.Interval{Start: start, End: booking.BufferedEnd})
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	sort.Slice(busy, func(i, j int) bool { return busy[i].Start.Before(busy[j].Start) })
	merged := busy[:0]
	for _, span := range busy {
		if len(merged) == 0 || span.Start.After(merged[len(merged)-1].End) {
			merged = append(merged, span)
		} else if span.End.After(merged[len(merged)-1].End) {
			merged[len(merged)-1].End = span.End
		}
	}
	return merged, nil
}

// A lower configured MaxResults can shorten any native page. Require the engine's
// continuation metadata to prove exhaustion. Repeated ids/cursors or a missing
// response must fail the availability check, never manufacture a free interval.
func (s *Store) nativeCalendarRows(ctx context.Context, query string, args map[string]any, visit func(map[string]any) error) error {
	call, err := langparser.RenderCall(query, args)
	if err != nil {
		return quietly("render native calendar query", err)
	}
	if s == nil || s.engine == nil {
		return errNoEngine
	}
	ctx = memql.ContextWithRootsOnlyRead(memql.ContextWithFreshRead(ctx))
	seen := make(map[string]bool)
	cursors := make(map[string]bool)
	for cursor := ""; ; {
		if err := ctx.Err(); err != nil {
			return err
		}
		raw, err := s.engine.Execute(memql.ContextWithCursor(ctx, cursor), "query "+call)
		if err != nil {
			return quietly("read native calendar", err)
		}
		result, rows, err := accountingInventoryPage(raw)
		if err != nil {
			return err
		}
		for _, row := range rows {
			id := rowString(row, "id")
			if id == "" || seen[id] {
				return errIncompleteInventory
			}
			seen[id] = true
			if err := visit(row); err != nil {
				return err
			}
		}
		next, err := memql.ResultPageCursor(result)
		if err != nil || next != "" && (len(rows) == 0 || cursors[next]) {
			return errIncompleteInventory
		}
		if next == "" {
			return ctx.Err()
		}
		cursors[next] = true
		cursor = next
	}
}

func (s *Service) writeNativeCalendarEvent(ctx context.Context, site callrules.SiteRef, key, linkID, remoteID string, event nativeBookingCalendarEvent) (string, error) {
	return s.applyNativeCalendarEvent(ctx, site, key, linkID, remoteID, event, false)
}

func (s *Service) deleteNativeCalendarEvent(ctx context.Context, site callrules.SiteRef, key, linkID, remoteID, bookingKey string) error {
	_, err := s.applyNativeCalendarEvent(ctx, site, key, linkID, remoteID, nativeBookingCalendarEvent{Key: bookingKey}, true)
	return err
}

func (s *Service) applyNativeCalendarEvent(ctx context.Context, site callrules.SiteRef, key, linkID, remoteID string, event nativeBookingCalendarEvent, deleted bool) (string, error) {
	if linkID == "" {
		return "", errCalendarDisconnected
	}
	if event.Key == "" || !deleted && (event.Start.IsZero() || !event.End.After(event.Start)) {
		return "", callrules.ErrInvalid
	}
	// The caller holds the key, booking and native calendar gates. Re-read the
	// durable grant under those gates before borrowing its owner's identity.
	owner, current, err := s.nativeCalendarLink(ctx, site, key)
	if err != nil {
		return "", err
	}
	if owner == "" || linkID != current {
		return "", errCalendarDisconnected
	}
	id := calendarCopyID(owner, event.Key)
	if remoteID != "" && remoteID != id {
		return "", callrules.ErrForbidden
	}
	actor, err := calendarActor(ctx, owner)
	if err != nil {
		return "", err
	}
	ref := "callkey:" + event.Key + ":" + linkID
	var prior map[string]any
	err = s.store.nativeCalendarRows(actor, "calendarCopyById", map[string]any{"eventId": id}, func(row map[string]any) error {
		marker, _, isCopy := memql.CalendarBookingReference(rowString(row, "externalRef"))
		if prior != nil || !isCopy || memql.BareShortId(rowString(row, "id")) != id || memql.BareShortId(rowString(row, "ownerUserId")) != owner || rowString(row, "source") != "externalSync" || marker != event.Key {
			return callrules.ErrForbidden
		}
		prior = row
		return nil
	})
	if err != nil {
		return "", err
	}
	// The outbox serializes delivery and reconciles its latest desired state.
	// A cancellation predating the first successful write has no visible row.
	if deleted && (prior == nil || rowBool(prior, "deleted")) {
		return id, nil
	}
	if deleted {
		event.Start, event.End, event.Title = rowTime(prior, "startsAt"), rowTime(prior, "endsAt"), rowString(prior, "title")
	} else {
		event.Title, err = checkTitle(event.Title)
		if err != nil {
			return "", err
		}
		event.Title = callTitle(event.Title, event.Start)
		if prior != nil && rowString(prior, "externalRef") == ref && !rowBool(prior, "deleted") && event.Start.Equal(rowTime(prior, "startsAt")) && event.End.Equal(rowTime(prior, "endsAt")) && event.Title == rowString(prior, "title") {
			return id, nil
		}
	}
	fence := absent(nativeEventConcept, id)
	version := s.now()
	if prior != nil {
		priorVersion := rowTime(prior, "createdAt")
		if priorVersion.IsZero() {
			return "", errIncompleteInventory
		}
		version = memql.VersionTimeAfter(priorVersion, version)
		fence = at(nativeEventConcept, id, priorVersion)
	}
	fenced, err := fence(actor)
	if err != nil {
		return "", err
	}
	call, err := langparser.RenderCall("saveLinkedCalendarEvent", map[string]any{"eventId": id, "title": event.Title, "externalRef": ref, "startsAt": event.Start.UTC().Format(time.RFC3339Nano), "endsAt": event.End.UTC().Format(time.RFC3339Nano), "versionTime": versionStamp(version), "deleted": deleted})
	if err = s.store.write(fenced, "the native calendar copy", call, err); err != nil {
		return "", quietly("write native calendar copy", err)
	}
	return id, nil
}
