package calls

import (
	"context"
	"encoding/json"
	"errors"
	"time"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
)

type nativeBookingCalendarEvent struct {
	Key, Title, TimeZone string
	Start, End           time.Time
}

var errCalendarDisconnected = errors.New("calls: the MemQL calendar link changed")

// Only stable opaque identifiers enter the personal calendar. An event contains
// no call admission links, invitation addresses or private management capability.
func calendarBookingKey(siteID, key, bookingID string) string {
	return callrules.HistoryDigest(nil, "calendar-booking", memql.BareShortId(siteID), memql.BareShortId(key), memql.BareShortId(bookingID))
}

func calendarUnavailable() error {
	return callrules.Refuse(callrules.ErrConflict, "calendar_unavailable", "Calendar availability could not be checked. Try again.")
}

// The link chooses an additional lock shared by ALL keys linked to one OS
// calendar. Recheck it after taking the key lock to cover a concurrent relink.
func (s *Service) calendarBookingGates(ctx context.Context, site callrules.SiteRef, key string, locks ...string) (func(), error) {
	fresh := memql.ContextWithFreshRead(ctx)
	for attempt := 0; attempt < 3; attempt++ {
		gate, err := s.nativeCalendarGate(fresh, site, key)
		if err != nil {
			return nil, calendarUnavailable()
		}
		keys := locks
		if gate != "" {
			keys = append(append([]string(nil), locks...), gate)
		}
		release, err := s.gates(ctx, keys...)
		if err != nil {
			return nil, err
		}
		current, err := s.nativeCalendarGate(fresh, site, key)
		if err == nil && current == gate {
			return release, nil
		}
		release()
		if err != nil {
			return nil, calendarUnavailable()
		}
	}
	return nil, calendarUnavailable()
}

func (s *Service) connectedCalendarBusy(ctx context.Context, site callrules.SiteRef, key, except string, from, until time.Time) ([]callrules.Interval, error) {
	var exclude []string
	if except != "" {
		exclude = []string{calendarBookingKey(site.SiteID, key, except)}
	}
	intervals, err := s.nativeCalendarBusy(ctx, site, key, from.UTC(), until.UTC(), exclude)
	if err != nil {
		return nil, calendarUnavailable()
	}
	return intervals, nil
}

func (s *Service) checkConnectedSlot(ctx context.Context, site callrules.SiteRef, key, except string, span callrules.Interval) error {
	busy, err := s.connectedCalendarBusy(ctx, site, key, except, span.Start, span.End)
	if err != nil {
		return err
	}
	if callrules.ConflictsWith(span, busy) {
		return callrules.BookingRefusal(callrules.ErrOverlaps)
	}
	return nil
}

type bookingCalendarReceipt struct {
	Link, Event, Fingerprint string
}

func calendarEventFor(b bookingRow) nativeBookingCalendarEvent {
	zone := "UTC"
	if b.PublicBooking != "" {
		var meta pageBookingMetadata
		if json.Unmarshal([]byte(publicBookingMetadata(b)), &meta) == nil && meta.TimeZone != "" {
			zone = meta.TimeZone
		}
	}
	return nativeBookingCalendarEvent{Key: calendarBookingKey(b.SiteID, b.KeyID, b.ID), Title: b.Title, TimeZone: zone, Start: b.Start.UTC(), End: b.End.UTC()}
}

// New and changed bookings set calendarPending in the same fenced write as
// their scheduled time. This also covers a process crash before immediate sync.
func (s *Service) projectBookingCalendar(ctx context.Context, site callrules.SiteRef, key, id string) error {
	release, err := s.calendarBookingGates(ctx, site, key, keyGate(key), bookingGate(id))
	if err != nil {
		return err
	}
	defer release()
	fresh := memql.ContextWithFreshRead(ctx)
	b, err := s.store.bookingByID(fresh, site.OwnerUserID, site.AccountID, id)
	if err != nil || b == nil || !b.CalendarPending {
		return err
	}
	if b.KeyID != key || b.SiteID != site.SiteID {
		return callrules.ErrForbidden
	}
	receipt, deliveryErr := s.deliverBookingCalendar(fresh, site, *b)
	fields := map[string]any{"calendarPending": false, "calendarReceipt": receipt}
	if deliveryErr != nil {
		// Preserve the previous receipt for an idempotent retry. Moving or
		// cancelling the booking makes it eligible for immediate delivery again.
		fields = map[string]any{"calendarPending": true, "calendarRetryAt": s.now().Add(time.Minute)}
	}
	if err := s.store.updateBooking(fresh, site.OwnerUserID, site.AccountID, *b, fields, memql.VersionTimeAfter(b.Version, s.now())); err != nil {
		return err
	}
	return deliveryErr
}

func (s *Service) deliverBookingCalendar(ctx context.Context, site callrules.SiteRef, b bookingRow) (string, error) {
	link, err := s.nativeCalendarTarget(ctx, site, b.KeyID)
	if err != nil || link == "" {
		return "", err
	}
	var receipt bookingCalendarReceipt
	if b.CalendarReceipt != "" {
		if err := json.Unmarshal([]byte(b.CalendarReceipt), &receipt); err != nil {
			return "", err
		}
	}
	if receipt.Link != link {
		receipt = bookingCalendarReceipt{Link: link}
	}
	event := calendarEventFor(b)
	if b.status() == callrules.BookingCancelled {
		// Look up by the stable key even if the previous writer crashed after
		// creating the event and before recording its remote identifier.
		return "", s.deleteNativeCalendarEvent(ctx, site, b.KeyID, link, receipt.Event, event.Key)
	}
	raw, err := json.Marshal(event)
	if err != nil {
		return "", err
	}
	fingerprint := callrules.HistoryDigest(nil, "calendar-event", string(raw))
	if receipt.Event != "" && receipt.Fingerprint == fingerprint {
		return b.CalendarReceipt, nil
	}
	receipt.Event, err = s.writeNativeCalendarEvent(ctx, site, b.KeyID, link, receipt.Event, event)
	if err != nil {
		return "", err
	}
	if receipt.Event == "" {
		return "", errors.New("calls: calendar did not confirm an event")
	}
	receipt.Fingerprint = fingerprint
	raw, err = json.Marshal(receipt)
	return string(raw), err
}

// Calendar failure does not undo an already confirmed booking. The same durable
// pending marker is used both by this best-effort attempt and by the next sweep.
func (s *Service) syncWrittenCalendarBooking(ctx context.Context, site callrules.SiteRef, key, id string) {
	if err := s.projectBookingCalendar(ctx, site, key, id); err != nil && ctx.Err() == nil && s.logger != nil {
		s.logger.Warn("calls: MemQL calendar update queued for retry", "component", pluginName)
	}
}

func (s *Service) reconcileBookingCalendars(ctx context.Context) error {
	return s.lifecycle.calendarDeliveries.run(ctx, s.store, "callsPendingCalendarDeliveries", 20, func(row map[string]any) error {
		b := bookingFromRow(row)
		site := callrules.SiteRef{OwnerUserID: memql.BareShortId(rowString(row, "ownerUserId")), AccountID: memql.BareShortId(rowString(row, "accountId")), SiteID: b.SiteID}
		return s.projectBookingCalendar(ctx, site, b.KeyID, b.ID)
	})
}

// A newly linked OS calendar also receives the holder's existing upcoming
// reservations. Marking an already pending booking is safe to retry.
func (s *Service) queueUpcomingCalendarSync(ctx context.Context, site callrules.SiteRef, key string) error {
	rows, err := s.store.bookingsForKey(memql.ContextWithFreshRead(ctx), site.OwnerUserID, site.AccountID, key)
	if err != nil {
		return err
	}
	for _, row := range rows {
		if row.SiteID == site.SiteID && row.KeyID == key && row.End.After(s.now()) && row.status() != callrules.BookingCancelled {
			if err := s.queueCalendarBooking(ctx, site.OwnerUserID, site.AccountID, row); err != nil {
				return err
			}
		}
	}
	return nil
}

func (s *Service) queueCalendarBooking(ctx context.Context, owner, siteAccount string, row bookingRow) error {
	release, err := s.gates(ctx, keyGate(row.KeyID), bookingGate(row.ID))
	if err != nil {
		return err
	}
	defer release()
	fresh := memql.ContextWithFreshRead(ctx)
	b, err := s.store.bookingByID(fresh, owner, siteAccount, row.ID)
	if err != nil || b == nil || b.status() == callrules.BookingCancelled {
		return err
	}
	return s.store.updateBooking(fresh, owner, siteAccount, *b, map[string]any{"calendarPending": true, "calendarRetryAt": s.now()}, memql.VersionTimeAfter(b.Version, s.now()))
}
