package calls

import (
	"context"
	"crypto/hmac"
	"encoding/json"
	"errors"
	"os"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/frontdoor"
	"github.com/znasllc-io/memql/component/memql"
)

var (
	pageIDPattern = regexp.MustCompile("^[0-9a-f]{32}$")
	// An initial book retry is itself a capability. The browser generates a private UUIDv4.
	bookingRequestPattern = regexp.MustCompile("^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$")
)

// The immutable offer snapshot stays with the native scheduled call. Changing a page
// can change its hours without changing a confirmed call's duration or conversation.
type pageBookingMetadata struct {
	ReceiptStamp             time.Time `json:",omitempty"`
	EmailUnavailable         bool      `json:",omitempty"`
	InviteeName              string    `json:",omitempty"`
	SealedEmail              string    `json:",omitempty"`
	PageID                   string
	Offer                    callrules.BookingType
	TimeZone, CreationDigest string
	LastMove                 string
	Moves                    map[string]string
}

func (s *Service) BookingPage(ctx context.Context, site callrules.SiteRef, token string, req callrules.BookingPageRequest) (callrules.BookingPageResult, error) {
	var none callrules.BookingPageResult
	site, err := checkSite(site)
	if err != nil {
		return none, err
	}
	if req.Action == "calendar_window" {
		return s.callkeyCalendarWindow(ctx, site, token, req)
	}
	if req.End != "" {
		return none, callrules.ErrInvalid
	}
	if req.Action != "book" && (req.InviteeName != "" || req.ConfirmationEmail != "") {
		return none, callrules.ErrInvalid
	}
	if req.Action == "settings" || req.Action == "publish" || req.Action == "calendar_status" {
		return s.hostBookingPage(ctx, site, token, req)
	}
	switch req.Action {
	case "book", "slots", "page", "manage", "move", "cancel", "retry_confirmation":
	default:
		return none, callrules.ErrInvalid
	}
	return s.guestBookingPage(ctx, site, req)
}

func (s *Service) hostBookingPage(ctx context.Context, site callrules.SiteRef, token string, req callrules.BookingPageRequest) (out callrules.BookingPageResult, err error) {
	sess := callrules.Session{Site: site, Token: token}
	holder, err := s.authenticatedKey(ctx, sess)
	if err != nil {
		return out, err
	}
	key := holder.row.KeyID
	if key != req.AccountID {
		return out, fundingConflict("account_changed")
	}
	release, err := s.gates(ctx, accountGate(key), keyGate(key))
	if err != nil {
		return out, err
	}
	defer release()
	ctx = memql.ContextWithFreshRead(ctx)
	holder, err = s.authenticatedKey(ctx, sess)
	if err != nil {
		return out, err
	}
	if key != holder.row.KeyID || holder.row.CredentialID == "" || holder.row.VerifiedAt.IsZero() {
		return out, callrules.ErrForbidden
	}
	if _, agent := ctx.Value(agentCallContext{}).(string); agent {
		return out, callrules.ErrForbidden
	}

	if req.Action == "calendar_status" {
		target, err := s.nativeCalendarTarget(ctx, site, key)
		if err != nil {
			return out, err
		}
		status := "disconnected"
		if target != "" {
			status = "connected"
		}
		out.Calendar = &callrules.BookingCalendarStatus{Status: status}
		if domain := strings.TrimSpace(os.Getenv("MEMQL_DOMAIN")); domain != "" {
			out.Calendar.SettingsURL = "https://" + frontdoor.OsHost(domain) + "/?calendar=settings"
		}
		return out, nil
	}
	id := callrules.HistoryDigest(holder.pepper, "booking-page", site.SiteID, key)[:32]
	page, err := s.store.readBookingPage(ctx, site, id)
	if err != nil {
		return out, err
	}
	if page == nil {
		page = &bookingPageRow{KeyID: key}
	}
	if page.KeyID != key {
		return out, callrules.ErrForbidden
	}
	if req.Action == "publish" {
		if req.Settings == nil || (req.Settings.PageID != "" && req.Settings.PageID != id) {
			return out, callrules.ErrInvalid
		}
		next := *req.Settings
		if next.Revision != page.Settings.Revision {
			return out, fundingConflict("booking_page_changed")
		}
		if !next.Published && page.Settings.Revision > 0 {
			next = page.Settings
			next.Published = false
		} else {
			policy, err := s.publicBookingPayer(ctx, site, key)
			if err != nil {
				return out, err
			}
			if err := callrules.ValidateBookingPage(next); err != nil {
				return out, err
			}
			for i, offer := range next.Types {
				if offer.Seats() > policy.MaxPeople {
					return out, fundingConflict("capacity_unavailable")
				}
				// Publishing a transcribed type applies the same processing rule a
				// quote does, so a page never offers what a booking would refuse.
				if offer.Transcription && !policy.ProcessingEnabled {
					return out, accountRefusal("transcription_unavailable")
				}
				if offer.SkillID == "" {
					next.Types[i].SkillTitle = ""
					continue
				}
				terms, err := s.publicSkillTerms(ctx, site, key, offer.SkillID, offer.SkillVersion, offer.Seats())
				if err != nil {
					return out, err
				}
				next.Types[i].SkillTitle = terms.SkillTitle
			}
		}
		next.PageID = id
		next.Revision++
		page.Settings = next
		if err = s.store.writeBookingPage(ctx, site, *page, s.now()); err != nil {
			return out, err
		}
	}
	if page.Settings.Revision > 0 {
		out.Settings = &page.Settings
	}
	if req.Action == "settings" && out.Settings != nil {
		rows, err := s.store.bookingsForKey(ctx, site.OwnerUserID, site.AccountID, key)
		if err != nil {
			return out, err
		}
		for _, b := range rows {
			if b.SiteID != site.SiteID || b.KeyID != key || b.PublicBooking == "" || b.status() == callrules.BookingEnded || !s.now().Before(b.End) {
				continue
			}
			link, err := s.publicScheduledHostLink(ctx, site, b)
			if err != nil {
				return out, err
			}
			var meta pageBookingMetadata
			if json.Unmarshal([]byte(publicBookingMetadata(b)), &meta) != nil {
				return out, accountRefusal("booking_unavailable")
			}
			out.Upcoming = append(out.Upcoming, callrules.HostedBooking{ManageToken: pageManageToken(holder.pepper, site.SiteID, b.ID), InviteeName: meta.InviteeName, ID: b.ID, Title: b.Title, Start: pageTime(b.Start), End: pageTime(b.End), HostURL: link})
		}
		sort.Slice(out.Upcoming, func(i, j int) bool { return out.Upcoming[i].Start < out.Upcoming[j].Start })
	}
	return out, nil
}

// pageCallConfiguration is the call a booking-page meeting type books for a duration: an
// adults-only call of the type's seats, an Insights call when it names a Skill or
// transcribes (design 2026-11-29-transcripts section 1; the page's terms were fixed at
// publish). Slots, bookings and moves all price the same configuration.
func pageCallConfiguration(offer callrules.BookingType, minutes int) callrules.CallConfiguration {
	cfg := callrules.CallConfiguration{ParticipantLimit: offer.Seats(), DurationMinutes: minutes, ParticipationMode: "adults_only", RateVersion: callrules.PreviewRateVersion}
	if offer.SkillID != "" || offer.Transcription {
		cfg.Insights = true
		cfg.RateVersion = callrules.GuidanceRateVersion
	}
	cfg.Transcription = offer.Transcription
	return cfg
}

// hostNotTakingBookings is what a visitor to a booking page is told when the host's
// funding cannot carry a booking (the host pays, booking_reserve.go): never "insufficient
// balance", which would tell a stranger about the host's money. Every other error passes.
func hostNotTakingBookings(err error) error {
	if err != nil && callrules.ReasonOf(err) == "insufficient_balance" {
		return fundingConflict("host_not_taking_bookings")
	}
	return err
}

func pageTime(t time.Time) string { return t.UTC().Format(time.RFC3339) }
func pageManageToken(pepper []byte, site, id string) string {
	return id + "." + callrules.HistoryDigest(pepper, "booking-page-manage", site, id)
}
func pageManagedID(pepper []byte, site, token string) (string, error) {
	id, _, ok := strings.Cut(token, ".")
	if !ok || !pageIDPattern.MatchString(id) || !hmac.Equal([]byte(token), []byte(pageManageToken(pepper, site, id))) {
		return "", callrules.ErrNotFound
	}
	return id, nil
}

func (s *Service) guestBookingPage(ctx context.Context, site callrules.SiteRef, req callrules.BookingPageRequest) (out callrules.BookingPageResult, err error) {
	pepper, err := s.pepperOr(ctx, callrules.ErrNotFound)
	if err != nil {
		return out, err
	}
	var id, key string
	managed := req.Action == "move" || req.Action == "cancel" || req.Action == "manage" || req.Action == "retry_confirmation" || (req.Action == "slots" && req.ManageToken != "")
	if managed {
		id, err = pageManagedID(pepper, site.SiteID, req.ManageToken)
		if err != nil {
			return out, err
		}
		b, err := s.store.bookingByID(memql.ContextWithFreshRead(ctx), site.OwnerUserID, site.AccountID, id)
		if err != nil {
			return out, err
		}
		if b == nil || b.SiteID != site.SiteID || b.PublicBooking == "" {
			return out, callrules.ErrNotFound
		}
		key = b.KeyID
	} else {
		if !pageIDPattern.MatchString(req.PageID) {
			return out, callrules.ErrNotFound
		}
		page, err := s.store.readBookingPage(memql.ContextWithFreshRead(ctx), site, req.PageID)
		if err != nil {
			return out, err
		}
		if page == nil {
			return out, callrules.ErrNotFound
		}
		key = page.KeyID
		if req.Action == "book" {
			if !bookingRequestPattern.MatchString(req.RequestID) {
				return out, callrules.ErrInvalid
			}
			id = callrules.HistoryDigest(pepper, "booking-page-reservation", site.SiteID, req.PageID, req.RequestID)[:32]
		}
	}
	locks := []string{accountGate(key), keyGate(key)}
	if id != "" {
		locks = append(locks, bookingGate(id))
	}
	if req.Action == "book" || req.Action == "move" || req.Action == "cancel" {
		// A booking, a move and a cancel read or change the capacity ledger, whose
		// decisions all run under the cluster-wide admission gate (capacity.go).
		locks = append(locks, commerceGlobalGate)
	}
	var release func()
	if req.Action == "book" || req.Action == "move" {
		release, err = s.calendarBookingGates(ctx, site, key, locks...)
	} else {
		release, err = s.gates(ctx, locks...)
	}
	if err != nil {
		return out, err
	}
	var changed bool
	var meta pageBookingMetadata
	var b *bookingRow
	defer func() {
		release()
		if changed {
			s.observeBookedHistory(ctx, keyHolder{site: site, row: &sessionRow{KeyID: key}, pepper: pepper}, id)
			s.syncWrittenCalendarBooking(ctx, site, key, id)
		}
		if err == nil && out.Booking != nil && b != nil && meta.SealedEmail != "" {
			out.Booking.ConfirmationStatus = s.bookingMailStatus(ctx, site, pepper, *b, meta, *out.Booking, req.Action != "manage")
		}
	}()
	ctx = memql.ContextWithFreshRead(ctx)
	if id != "" {
		b, err = s.store.bookingByID(ctx, site.OwnerUserID, site.AccountID, id)
		if err != nil {
			return out, err
		}
		if b != nil {
			if b.SiteID != site.SiteID || b.KeyID != key || json.Unmarshal([]byte(publicBookingMetadata(*b)), &meta) != nil {
				return out, callrules.ErrNotFound
			}
			if managed {
				req.PageID = meta.PageID
			}
		} else if managed {
			return out, callrules.ErrNotFound
		}
	}
	if req.Action == "manage" || req.Action == "retry_confirmation" {
		return s.pageConfirmation(ctx, site, pepper, *b, meta)
	}
	if req.Action == "cancel" {
		if b.status() != callrules.BookingCancelled {
			if err = s.cancelPageBooking(ctx, site, b, &meta); err != nil {
				return out, err
			}
			b.Status = callrules.BookingCancelled
			changed = true
		}
		return s.pageConfirmation(ctx, site, pepper, *b, meta)
	}

	if req.Action == "move" || req.Action == "book" {
		if !bookingRequestPattern.MatchString(req.RequestID) {
			return out, callrules.ErrInvalid
		}
		if _, err := callrules.BookingTimeZone(req.TimeZone); err != nil {
			return out, err
		}
	}
	var start time.Time
	if req.Action == "book" || req.Action == "move" {
		start, err = time.Parse(time.RFC3339, req.Start)
		if err != nil {
			return out, callrules.ErrInvalid
		}
	}
	fields := []any{req.Action, req.PageID, req.TypeID, req.DurationMinutes, start.UTC(), req.TimeZone}
	if req.Action == "book" {
		if req.InviteeName != "" || req.ConfirmationEmail != "" || b == nil {
			var valid bool
			req.ConfirmationEmail, valid = bookingContact(req.InviteeName, req.ConfirmationEmail)
			if !valid {
				return out, callrules.Refuse(callrules.ErrInvalid, "booking_contact", "Check the guest name and confirmation email.")
			}
			req.InviteeName = strings.TrimSpace(req.InviteeName)
			fields = append(fields, req.InviteeName, req.ConfirmationEmail)
		}
	}
	digest := configuredRequestDigest(pepper, "booking-page-request", fields)
	if req.Action == "book" && b != nil {
		if meta.CreationDigest != digest {
			return out, fundingConflict("idempotency_conflict")
		}
		return s.pageConfirmation(ctx, site, pepper, *b, meta)
	}
	if req.Action == "move" {
		if previous, found := meta.Moves[req.RequestID]; found {
			if previous != digest {
				return out, fundingConflict("idempotency_conflict")
			}
			if meta.LastMove != req.RequestID {
				return out, fundingConflict("operation_superseded")
			}
			return s.pageConfirmation(ctx, site, pepper, *b, meta)
		}
		if len(meta.Moves) >= 100 {
			return out, fundingConflict("booking_revision_limit")
		}
	}
	page, err := s.store.readBookingPage(ctx, site, req.PageID)
	if err != nil {
		return out, err
	}
	if page == nil || page.KeyID != key || !page.Settings.Published {
		return out, callrules.ErrNotFound
	}
	policy, err := s.publicBookingPayer(ctx, site, key)
	if err != nil {
		return out, hostNotTakingBookings(err)
	}
	settings := page.Settings
	if req.Action == "page" {
		out.Page = &callrules.BookingPublicPage{EmailConfirmation: s.bookingMailAvailable(ctx), PageID: req.PageID, Title: settings.Title, TimeZone: settings.TimeZone, Types: settings.Types}
		return out, nil
	}
	if managed {
		if b.status() != callrules.BookingScheduled || !s.now().Before(b.Start) {
			return out, fundingConflict("booking_not_upcoming")
		}
		req.TypeID = meta.Offer.ID
		req.DurationMinutes = int(b.End.Sub(b.Start) / time.Minute)
		settings.Types = []callrules.BookingType{meta.Offer}
	}
	// Public offers are server-configured calls and follow the same duration cap as configuredSchedule.
	policy.MaxScheduledMinutes = 1440
	busy, err := s.upcoming(ctx, site.OwnerUserID, site.AccountID, key, s.now(), id)
	if err != nil {
		return out, err
	}
	now := s.now()
	if req.Action == "slots" {
		// Mirror images of the booking being moved are the only provider events
		// to exclude. Other calendars' busy intervals do not consume a call quota.
		from := now.Add(-time.Duration(settings.BufferBeforeMinutes) * time.Minute)
		until := now.Add(min(callrules.BookingPageHorizon, policy.ScheduleHorizon) + time.Duration(1440+settings.BufferAfterMinutes)*time.Minute)
		connected, err := s.connectedCalendarBusy(ctx, site, key, id, from, until)
		if err != nil {
			return out, err
		}
		busy.breaks = append(busy.breaks, connected...)
	}
	slots, err := callrules.BookingPageSlots(now, settings, req.TypeID, req.DurationMinutes, policy, busy.meetings, busy.breaks...)
	if err != nil {
		return out, err
	}
	if req.Action == "slots" {
		// The host pays for what is booked on their page (booking_reserve.go), so a type
		// whose maximum cost the host's available balance does not cover lists no slots.
		// The visitor is told only that the host is not taking bookings now, never why
		// and never a balance. Near-term slots that would land in a full time are then
		// left out (slotsThatFit). A booking and a move are decided again, at the write,
		// under the same gates, so a list is a courtesy and never a promise.
		for _, offer := range settings.Types {
			if offer.ID != req.TypeID {
				continue
			}
			available, err := s.availableExcept(ctx, site, key, id)
			if err != nil {
				return out, err
			}
			cfg := pageCallConfiguration(offer, req.DurationMinutes)
			if available < bookingReserve(cfg) {
				return out, fundingConflict("host_not_taking_bookings")
			}
			slots, err = s.slotsThatFit(ctx, site.SiteID, id, now, slots, req.DurationMinutes, callrules.ConfiguredLoad(cfg), policy)
			if err != nil {
				return out, err
			}
		}
		out.Slots = make([]string, 0, len(slots))
		for _, instant := range slots {
			out.Slots = append(out.Slots, pageTime(instant))
		}
		return out, nil
	}
	if !slices.ContainsFunc(slots, func(slot time.Time) bool { return slot.Equal(start) }) {
		return out, fundingConflict("slot_unavailable")
	}
	if !managed {
		for _, offer := range settings.Types {
			if offer.ID == req.TypeID {
				meta.Offer = offer
				break
			}
		}
		meta.PageID = req.PageID
		meta.CreationDigest = digest
		meta.InviteeName = req.InviteeName
		if req.ConfirmationEmail != "" {
			meta.SealedEmail, err = sealBookingEmail(req.ConfirmationEmail)
			meta.EmailUnavailable = err != nil
		}
	} else {
		if meta.Moves == nil {
			meta.Moves = map[string]string{}
		}
		meta.Moves[req.RequestID] = digest
		meta.LastMove = req.RequestID
	}
	meta.TimeZone = req.TimeZone
	meta.ReceiptStamp = s.now().UTC()
	cfg := pageCallConfiguration(meta.Offer, req.DurationMinutes)
	raw, err := json.Marshal(meta)
	if err != nil {
		return out, err
	}
	operation := callrules.HistoryDigest(pepper, "booking-page-write", site.SiteID, id, req.Action, req.RequestID)[:32]
	b, err = s.publicScheduledWrite(ctx, site, key, id, operation, start.UTC(), meta.Offer.Title, cfg, meta.Offer.SkillID, meta.Offer.SkillVersion, string(raw), !managed, settings.BookingAvailabilityRules)
	if errors.Is(err, callrules.ErrOverlaps) {
		return out, fundingConflict("slot_unavailable")
	}
	if err != nil {
		return out, hostNotTakingBookings(err)
	}
	changed = true
	return s.pageConfirmation(ctx, site, pepper, *b, meta)
}

func (s *Service) pageConfirmation(ctx context.Context, site callrules.SiteRef, pepper []byte, b bookingRow, meta pageBookingMetadata) (out callrules.BookingPageResult, err error) {
	room, err := s.bookedRoom(ctx, site.OwnerUserID, site.AccountID, b)
	if err != nil {
		return out, err
	}
	status := standing(b, room, s.now())
	guest := ""
	if status == callrules.BookingScheduled || status == callrules.BookingStarted {
		guest, err = s.publicScheduledGuestLink(ctx, site, b)
		if err != nil {
			return out, err
		}
	}
	out.Booking = &callrules.PublicBooking{ID: b.ID, PageID: meta.PageID, Title: b.Title, Start: pageTime(b.Start), End: pageTime(b.End), Status: status, GuestURL: guest, ManageToken: pageManageToken(pepper, site.SiteID, b.ID), TypeID: meta.Offer.ID, DurationMinutes: int(b.End.Sub(b.Start) / time.Minute), TimeZone: meta.TimeZone}
	if meta.EmailUnavailable {
		out.Booking.ConfirmationStatus = "unavailable"
	}
	out.Booking.ICS = bookingCalendar(b, meta, guest, status)
	return out, nil
}
