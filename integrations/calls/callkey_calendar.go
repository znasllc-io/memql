package calls

import (
	"context"
	"reflect"
	"sort"
	"time"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
)

// The private calendar reads the current Callkey's booked calls, hosted
// rooms and admitted seats. Platform linkage and external availability are
// irrelevant here: neither confers access to another party's calendar.
func (s *Service) callkeyCalendarWindow(ctx context.Context, site callrules.SiteRef, token string, req callrules.BookingPageRequest) (callrules.BookingPageResult, error) {
	var out callrules.BookingPageResult
	from, e1 := time.Parse(time.RFC3339Nano, req.Start)
	until, e2 := time.Parse(time.RFC3339Nano, req.End)
	if e1 != nil || e2 != nil || !from.Before(until) || until.Sub(from) > 62*24*time.Hour || req.AccountID == "" || len(req.AccountID) > 128 || !reflect.DeepEqual(req, callrules.BookingPageRequest{Action: "calendar_window", AccountID: req.AccountID, Start: req.Start, End: req.End}) {
		return out, callrules.ErrInvalid
	}
	fresh := memql.ContextWithFreshRead(ctx)
	session := callrules.Session{Site: site, Token: token}
	holder, err := s.authenticatedKey(fresh, session)
	if err != nil {
		return out, err
	}
	if holder.row.KeyID != req.AccountID {
		return out, fundingConflict("account_changed")
	}
	key, err := s.store.keyByID(fresh, site.OwnerUserID, site.AccountID, holder.row.KeyID)
	if err != nil {
		return out, err
	}
	if key == nil || !holderSettingsSession(holder, key) {
		return out, callrules.ErrForbidden
	}
	if _, agent := ctx.Value(agentCallContext{}).(string); agent {
		return out, callrules.ErrForbidden
	}
	child, err := s.store.familyForSession(fresh, site.OwnerUserID, site.AccountID, site.SiteID, holder.row.ID)
	if err != nil {
		return out, err
	}
	if child != nil {
		return out, callrules.ErrForbidden
	}
	events := map[string]callrules.CalendarCall{}
	args := map[string]any{"siteId": site.SiteID, "keyId": key.ID, "windowStart": versionStamp(from), "windowEnd": versionStamp(until)}
	now := s.now()
	for _, source := range []string{"bookings", "rooms", "seats"} {
		state := historySync{SiteID: site.SiteID, KeyID: key.ID, Phase: source}
		seen := map[string]bool{}
		for {
			page, next, err := s.store.scopedHistorySources(fresh, site.OwnerUserID, site.AccountID, state, args)
			if err != nil {
				return out, err
			}
			for _, raw := range page {
				if memql.BareShortId(rowString(raw, "siteId")) != site.SiteID || memql.BareShortId(rowString(raw, "keyId")) != key.ID || memql.BareShortId(rowString(raw, "ownerUserId")) != site.OwnerUserID {
					return out, callrules.ErrForbidden
				}
				event, err := s.callkeyCalendarSource(fresh, holder, source, raw)
				if err != nil {
					return out, err
				}
				if event == nil {
					continue
				}
				overlapEnd := now
				if event.End != nil {
					overlapEnd = *event.End
				}
				if event.Start.Before(until) && (overlapEnd.After(from) || event.End == nil && event.Start.Equal(from)) {
					if prior, ok := events[event.ID]; ok && event.Role == "guest" {
						if prior.Start.Before(event.Start) {
							event.Start = prior.Start
						}
						if prior.End == nil || (event.End != nil && prior.End.After(*event.End)) {
							event.End = prior.End
							event.Status = prior.Status
						}
					}
					events[event.ID] = *event
				}
			}
			if next == "" {
				break
			}
			if seen[next] || len(page) == 0 {
				return out, errIncompleteInventory
			}
			seen[next] = true
			state.AfterID = next
		}
	}
	items := make([]callrules.CalendarCall, 0, len(events))
	for _, event := range events {
		if event.Status == "ended" {
			hidden, err := s.calendarHistoryHidden(fresh, holder, event.ID)
			if err != nil {
				return out, err
			}
			if hidden {
				continue
			}
		}
		items = append(items, event)
	}
	sort.Slice(items, func(i, j int) bool {
		if items[i].Start.Equal(items[j].Start) {
			return items[i].ID < items[j].ID
		}
		return items[i].Start.Before(items[j].Start)
	})
	// A logout or account change during a paged read invalidates the result.
	final, err := s.authenticatedKey(fresh, session)
	if err != nil {
		return out, err
	}
	if final.row.ID != holder.row.ID || final.row.KeyID != req.AccountID {
		return out, fundingConflict("account_changed")
	}
	out.CalendarWindow = &callrules.CallkeyCalendarWindow{AccountID: req.AccountID, Events: items}
	return out, nil
}

// Archived metadata is private to the viewer. A restored row outranks its
// earlier purge receipt; after physical deletion only the opaque receipt
// remains to suppress reconstruction from operational bookings and rooms.
func (s *Service) calendarHistoryHidden(ctx context.Context, h keyHolder, id string) (bool, error) {
	row, err := s.store.historyByID(ctx, h.site.OwnerUserID, h.site.AccountID, id)
	if err != nil {
		return false, err
	}
	if row != nil {
		if row.KeyID != h.row.KeyID || row.SiteID != h.site.SiteID || row.OwnerUserID != h.site.OwnerUserID {
			return false, callrules.ErrForbidden
		}
		return !row.ArchivedAt.IsZero(), nil
	}
	receipt, err := s.store.historyReceiptByID(ctx, h.site.OwnerUserID, h.site.AccountID, id)
	if err != nil || receipt == nil {
		return false, err
	}
	if receipt.SiteID != h.site.SiteID || receipt.OwnerUserID != h.site.OwnerUserID {
		return false, callrules.ErrForbidden
	}
	return !receipt.PurgeAt.IsZero() && !s.now().Before(receipt.PurgeAt), nil
}

func (s *Service) callkeyCalendarSource(ctx context.Context, h keyHolder, phase string, raw map[string]any) (*callrules.CalendarCall, error) {
	var room *roomRow
	var attendance *seatRow
	switch phase {
	case "bookings":
		b := bookingFromRow(raw)
		if b.status() == callrules.BookingCancelled {
			return nil, nil
		}
		if b.RoomID == "" {
			status := "scheduled"
			if b.status() == callrules.BookingEnded {
				status = "ended"
			}
			return &callrules.CalendarCall{ID: historyID(h.pepper, h.site.SiteID, h.row.KeyID, "booking", b.ID), Kind: "booking", Role: "host", Status: status, Title: callTitle(b.Title, b.Start), Start: b.Start, End: &b.End}, nil
		}
		var err error
		room, err = s.store.roomByID(ctx, h.site.OwnerUserID, h.site.AccountID, b.RoomID)
		if err != nil || room == nil {
			return nil, err
		}
		if room.KeyID != h.row.KeyID || room.ScheduledCallID != b.ID {
			return nil, callrules.ErrForbidden
		}
	case "rooms":
		r := roomFromRow(raw)
		room = &r
	case "seats":
		seat := seatFromRow(raw)
		attendance = &seat
		if seat.JoinedAt.IsZero() || seat.Status == seatWaiting {
			return nil, nil
		}
		var err error
		room, err = s.store.roomByID(ctx, h.site.OwnerUserID, h.site.AccountID, seat.RoomID)
		if err != nil || room == nil {
			return nil, err
		}
	default:
		return nil, callrules.ErrInvalid
	}
	if room.SiteID != h.site.SiteID || room.OwnerUserID != h.site.OwnerUserID {
		return nil, callrules.ErrForbidden
	}
	kind, idKind, source := "call", "room", room.ID
	if room.ScheduledCallID != "" {
		kind, idKind, source = "booking", "booking", room.ScheduledCallID
	}
	event := &callrules.CalendarCall{ID: historyID(h.pepper, h.site.SiteID, h.row.KeyID, idKind, source), Kind: kind, Role: "guest", Status: "active", Title: callTitle(room.Title, room.OpenedAt), Start: room.OpenedAt}
	if room.KeyID == h.row.KeyID {
		event.Role = "host"
	}
	if !room.EndedAt.IsZero() {
		event.End = &room.EndedAt
		event.Status = "ended"
	}
	if attendance != nil && event.Role == "guest" {
		// Guest visibility follows their own admitted interval, including when
		// the host keeps a room running after they leave.
		if attendance.JoinedAt.After(event.Start) {
			event.Start = attendance.JoinedAt
		}
		if !attendance.LeftAt.IsZero() && (event.End == nil || attendance.LeftAt.Before(*event.End)) {
			event.End = &attendance.LeftAt
			event.Status = "ended"
		}
	}
	return event, nil
}
