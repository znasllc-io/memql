package calls

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/znasllc-io/memql/component/frontdoor"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/znasllc-io/memql/component/auth"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/id"

	callrules "github.com/znasllc-io/memql/component/calls"
)

// schedule.go -- booked calls: a key holder books a call for a later time and is handed
// its host link, its guest link and a calendar file, once; moves or cancels it; and the
// first join inside its window opens its room (design sections 7.7 and 8, "Schedule a
// call"). The rules are the pure module's (component/calls: ValidateSchedule,
// DecideBookingJoin, ScheduledCallOpensEarly); this file reads the state they decide
// from, under the gates service.go's file note describes, and writes what they decided.
//
// # Who acts on a booking
//
// Booking, moving and cancelling need a session a KEY opened (Unlock) whose key is
// active: the key holds the booking's slot and pays for it. A booking is acted on only by
// a session of its own deployable and its own key; any other is refused ErrForbidden, and
// an id the deployable's owner holds no booking under is ErrNotFound. Whoever booked the
// call need not attend it: the host is whoever joins with the host link, so an agent can
// book an interview a person runs.
//
// # A booking holds its slot
//
// A booking may not overlap another of its key's that still holds a slot (ValidateSchedule
// against the key's upcoming spans, heldSpan). A booking holds its booked span until its
// booked end; a STARTED one holds its slot until its room ends, however long the call runs
// past its booked end; a cancelled or ended one holds nothing. A move is checked against
// the key's other bookings and never against itself. The check spans every booking of the
// key that may hold a slot, so booking and moving hold the key's gate.
//
// EVERY WAY A ROOM ENDS MARKS ITS BOOKING ENDED, which is what keeps the read small. The
// read is filtered to bookings that may still hold a slot (callsScheduledCallsForKey), and
// a started booking stays in it until it is marked ended, with heldSpan reading each
// started booking's room under the key's gate. Its host ending it, the room emptying, the
// host-left countdown and reconciliation all end a room through one write sequence that
// marks the room's booking ended before the room itself (host.go endRows, endBooking
// below), so a started booking leaves the read when its call ends and the read is the
// key's open calls and its upcoming bookings, which the policy caps. A booking whose room
// ended but which an interrupted end left started holds nothing either (heldSpan), and is
// marked ended when the next attempt ends the room.
//
// # A booking holds capacity
//
// Besides the key's own slot, a booking holds the installation's: bookGated, moveGated,
// Cancel, configuredSchedule and the booking page's book, move and cancel each run under
// commerceGlobalGate and write a hold in the capacity ledger (capacity.go reserveBooking,
// whose comment carries the rule and why only the near term is checked). The order is the
// invariant: the hold before the row it covers, a moved or cancelled booking's old hold
// after the row, so a failure part-way over-counts until the reconcile pass and never
// under-counts. Tests: capacity_booking_db_test.go.
//
// # One call per key, and where it does not hold
//
// ONE CALL PER KEY HOLDS BETWEEN AD HOC CALLS: Start refuses while any room of the key is
// open, booked or not (openRefusal, key_in_call). AMONG BOOKED CALLS IT HOLDS AS
// INTERVALS AT BOOKING TIME: no two of a key's bookings overlap. It does not hold at
// opening. A booked room opens anywhere in its window, from ScheduledCallOpensEarly before
// its start to its booked end (DecideBookingJoin), whatever else the key has open, and Start
// ignores the key's bookings. So a key can have two rooms open at once whenever a booked
// opening and another open room of the key coincide: a back-to-back booking opened while
// the previous call runs, early or after its own start; a booking opened while an earlier
// call runs past its booked end; an ad hoc call started inside a booking's window before the
// booking opens.
//
// A BOOKED OPENING DOES NOT LOOK AT THE KEY'S OPEN ROOMS because a back-to-back booking must
// be able to open while the previous call runs: that is the core use, one interview per
// candidate, each ending as the next begins. What an overlap costs comes with payments.
// This legacy exception does not apply to simulated passes: fundingForOpening checks
// the payer's open rooms under its key gate for both instant and scheduled openings.
// Booking a simulated call also checks its span against the existing pass, without
// reserving time; opening rechecks actual consumption since the booking was made.
//
// # Links and the calendar file
//
// The links are built on the deployable's public host: its live custom domain when it has
// one, the first by hostname of several, and otherwise its own hostname (publicHost). The
// site row is read as its owner. A custom domain is a CLUSTER-OWNED row
// (@rowAuthz(clusterOwner), and every query over it states actor.isClusterOwner), so the
// domains are read as the cluster acting, as the media servers are: read as the site's
// owner they would always answer none. The host is read before anything is written, so no
// booking is written whose links could not be built.
//
// The tokens ride the links' fragments (calls.GuestLink) and only their digests are
// stored, so a booking's links are handed out once -- by Schedule, or by the Reschedule
// that replaced them -- and never again. The calendar file is what a scheduler forwards
// to guests: its URL and description carry the guest link, and the host token is nowhere
// in it. Its UID is <id>@<public host> as it stood at booking, KEPT ON THE BOOKING
// (calendarUid), so a moved call's file updates the entry the first file made although
// the public host may have changed in between.
//
// # Opening a booked call's room
//
// A link that finds no room (service.go Join) is looked up as a booking by its digest.
// More than ScheduledCallOpensEarly before the start it is answered not_yet, with the time
// until the call opens; a cancelled booking cancelled; an ended one, or one whose end
// passed with nobody having opened it, call_ended. Each answer is immediate and writes
// nothing: no gate, no session, no seat, no place in a queue. Inside the window the first
// join opens the room THROUGH THE SAME OPENING START USES (service.go placeRoom and
// openRoom) -- on the active media server with the most free seats, its media room created
// before any row -- on the booking's key, LOCKED (a booked call's waiting room is on by
// default: the host admits each person), and carrying the booking's id and both of its
// links' digests. The digests are what make every later join
// find the room by its link as an ad hoc call's joins find theirs. A host link's holder
// passes the lock and a guest waits; when the server is full the joiner queues in the
// booked call's class, ClassScheduledDue.
//
// TWO FIRST JOINS ON TWO REPLICAS OPEN ONE ROOM. The opening join takes the booking's
// gate, then the new room's and the server's (the order key, booking, room, server is
// every caller's), and reads the booking again under them, BY ITS LINK, so a move made
// meanwhile leaves the old link opening nothing. If another join opened the room
// meanwhile, this one releases its gates and joins that room as any join does
// (test/clustere2e calls_schedule_hop_db_test.go).
//
// THE WRITES RUN session, seat, queue entry, booking, and the room LAST. A booking marked
// started whose room was never written opened nothing (bookedRoom), so the next join opens
// it; the reverse order would leave a room whose booking still reads as scheduled, which a
// cancel or a move would act on while the call ran. The media room a losing join created
// before its gates stays empty, and the media server closes it on its own, as Start's
// does.
//
// A FROZEN OR BANNED KEY OPENS NO CALL, booked or not (calls.ReasonKeyNotActive): the
// opening join is refused key_not_active, as Start is. An open room stays open past its
// booked end -- a live call is never cut -- and later joins reach it through the room,
// never the booking.
//
// # What a lost reply leaves
//
// A booking's links exist only in its reply. If a Schedule's reply is lost after the
// booking was written, the booking holds its slot until its end with links nobody has;
// nothing lists a key's bookings yet to find it by. A lost Reschedule reply is recoverable:
// the scheduler still has the id, and moving it again mints another pair.

// scheduledCallConcept is the booking's concept.
const scheduledCallConcept = "v1:calls:scheduledCall"

// calendarProductID is every calendar file's PRODID: product-neutral, because the
// capability names no product and the file goes to whoever the scheduler invites.
const calendarProductID = "-//Calls//Scheduled call//EN"

// defaultCallTitle is the calendar summary of a booking with no title.
const defaultCallTitle = "Scheduled call"

// liveDomain is the custom-domain walk's status at which the edge serves a hostname
// (dsl/platform liveCustomDomainByHostname); every other status is not an address yet.
const liveDomain = "live"

// ---------------------------------------------------------------------------
// booking, moving and cancelling
// ---------------------------------------------------------------------------

// Schedule books a call for a key holder's session: a span the policy allows that
// overlaps none of the key's other bookings, with a title of at most 80 characters. It
// answers the call's id and span, both links' secrets and both links, once, and a
// calendar file. Nothing is placed or opened until somebody joins (joinBooking).
func (s *Service) Schedule(ctx context.Context, sess callrules.Session, req callrules.ScheduleRequest) (callrules.ScheduledCall, error) {
	none := callrules.ScheduledCall{}
	want, err := checkBooking(req)
	if err != nil {
		return none, err
	}
	h, err := s.keyHolderOf(ctx, sess)
	if err != nil {
		return none, err
	}
	owner := h.site.OwnerUserID
	siteAccount := h.site.AccountID
	// Scheduling is ordinary hosting (see commerceHostAllowed).
	if err := s.commerceHostAllowed(ctx, h.site, h.row.KeyID); err != nil {
		return none, err
	}
	policy, err := s.store.PolicyFor(ctx, owner, siteAccount, h.site.SiteID)
	if err != nil {
		return none, err
	}
	if req.QuoteID != "" || policy.CallConfiguration && h.row.CredentialID != "" {
		out, e := s.configuredSchedule(ctx, h, req, "")
		if e == nil {
			s.observeBookedHistory(ctx, h, out.ID)
			s.syncWrittenCalendarBooking(ctx, h.site, h.row.KeyID, out.ID)
		}
		return out, e
	}
	span := want.span(policy)
	if err := invalidBooking(s.now(), span, policy); err != nil {
		return none, err
	}
	host, err := s.store.publicHost(ctx, owner, siteAccount, h.site.SiteID)
	if err != nil {
		return none, err
	}
	links, err := s.mintLinks()
	if err != nil {
		return none, err
	}
	callID := id.NewShortId()
	want.title = callTitle(want.title, span.Start)
	n := newBooking{
		ID: callID, SiteID: h.site.SiteID, KeyID: h.row.KeyID, Title: want.title, Start: span.Start, End: span.End,
		GuestDigest: callrules.Digest(h.pepper, []byte(links.GuestToken)), HostDigest: callrules.Digest(h.pepper, []byte(links.HostToken)),
		CalendarUID: callID + "@" + host,
	}
	now, err := s.bookGated(ctx, h, policy, n, callrules.UnconfiguredLoad(policy))
	if err != nil {
		return none, err
	}
	s.observeBookedHistory(ctx, h, callID)
	s.syncWrittenCalendarBooking(ctx, h.site, h.row.KeyID, callID)
	return scheduledCall(callID, span, want.title, links, host, n.CalendarUID, now), nil
}

// bookGated is a booking's check against the key's other bookings and the installation's
// capacity, and its write, under the key's gate and the cluster-wide admission gate
// (commerceGlobalGate, which is what makes two replicas never take the last slot). The
// hold is written before the booking row it covers (reserveBooking). It answers the time
// the booking was decided at.
func (s *Service) bookGated(ctx context.Context, h keyHolder, policy callrules.Policy, n newBooking, demand callrules.Load) (time.Time, error) {
	release, err := s.calendarBookingGates(ctx, h.site, h.row.KeyID, keyGate(h.row.KeyID), commerceGlobalGate)
	if err != nil {
		return time.Time{}, err
	}
	defer release()
	fresh := memql.ContextWithFreshRead(ctx)
	now := s.now()
	if err := s.heldKey(fresh, h, now); err != nil {
		return now, err
	}
	if err := s.checkFundingBooking(fresh, h, n.Start, n.End); err != nil {
		return now, err
	}
	upcoming, err := s.upcoming(fresh, h.site.OwnerUserID, h.site.AccountID, h.row.KeyID, now, "")
	if err != nil {
		return now, err
	}
	if err := upcoming.validate(now, callrules.Interval{Start: n.Start, End: n.End}, policy); err != nil {
		return now, callrules.BookingRefusal(err)
	}
	if err := s.checkConnectedSlot(fresh, h.site, h.row.KeyID, "", callrules.Interval{Start: n.Start, End: n.End}); err != nil {
		return now, err
	}
	if _, err := s.reserveBooking(fresh, bookingRow{ID: n.ID, SiteID: n.SiteID, Start: n.Start, End: n.End, CapacityGeneration: n.CapacityGeneration}, demand, now, policy); err != nil {
		return now, err
	}
	return now, s.store.createBooking(fresh, h.site.OwnerUserID, h.site.AccountID, n, now)
}

// Reschedule moves a booking that has not started to a new span, checked as a new
// booking is but never against itself, and replaces both of its links: the old ones open
// nothing from then on. It answers the new links once, with a calendar file under the
// call's own UID. A request with no title keeps the call's title; one with a title
// replaces it.
func (s *Service) Reschedule(ctx context.Context, sess callrules.Session, callID string, req callrules.ScheduleRequest) (callrules.ScheduledCall, error) {
	none := callrules.ScheduledCall{}
	want, err := checkBooking(req)
	if err != nil {
		return none, err
	}
	h, err := s.keyHolderOf(ctx, sess)
	if err != nil {
		return none, err
	}
	owner := h.site.OwnerUserID
	siteAccount := h.site.AccountID
	b, err := s.bookingOf(ctx, h, callID)
	if err != nil {
		return none, err
	}
	policy, err := s.store.PolicyFor(ctx, owner, siteAccount, h.site.SiteID)
	if err != nil {
		return none, err
	}
	if req.QuoteID != "" || b.UsageConfig != "" {
		out, e := s.configuredSchedule(ctx, h, req, b.ID)
		if e == nil {
			s.observeBookedHistory(ctx, h, out.ID)
			s.syncWrittenCalendarBooking(ctx, h.site, h.row.KeyID, out.ID)
		}
		return out, e
	}
	span := want.span(policy)
	if err := invalidBooking(s.now(), span, policy); err != nil {
		return none, err
	}
	host, err := s.store.publicHost(ctx, owner, siteAccount, h.site.SiteID)
	if err != nil {
		return none, err
	}
	links, err := s.mintLinks()
	if err != nil {
		return none, err
	}
	moved, now, err := s.moveGated(ctx, h, b.ID, policy, want.title, span, links)
	if err != nil {
		return none, err
	}
	uid := moved.CalendarUID
	if uid == "" {
		// Every booking keeps the UID it was booked under; one written before the field
		// existed is given the one its first file would have carried.
		uid = moved.ID + "@" + host
	}
	s.syncWrittenCalendarBooking(ctx, h.site, h.row.KeyID, moved.ID)
	return scheduledCall(moved.ID, span, moved.Title, links, host, uid, now), nil
}

// moveGated is a move's decision and its write, under the key's gate, the booking's and
// the cluster-wide admission gate. The new generation's hold is checked and written
// before the booking row, which names it; the previous generation's hold is removed
// after the row (capacity.go reserveBooking). It answers the booking as written and the
// time it was decided at.
func (s *Service) moveGated(ctx context.Context, h keyHolder, callID string, policy callrules.Policy, title string, span callrules.Interval, links callrules.CallLinks) (bookingRow, time.Time, error) {
	release, err := s.calendarBookingGates(ctx, h.site, h.row.KeyID, keyGate(h.row.KeyID), bookingGate(callID), commerceGlobalGate)
	if err != nil {
		return bookingRow{}, time.Time{}, err
	}
	defer release()
	fresh := memql.ContextWithFreshRead(ctx)
	owner := h.site.OwnerUserID
	siteAccount := h.site.AccountID
	now := s.now()
	if err := s.heldKey(fresh, h, now); err != nil {
		return bookingRow{}, now, err
	}
	current, err := s.bookingOf(fresh, h, callID)
	if err != nil {
		return bookingRow{}, now, err
	}
	room, err := s.bookedRoom(fresh, owner, siteAccount, *current)
	if err != nil {
		return bookingRow{}, now, err
	}
	switch standing(*current, room, now) {
	case callrules.BookingCancelled:
		return bookingRow{}, now, callrules.Refuse(callrules.ErrEnded, callrules.ReasonCancelled, "a cancelled call is not moved")
	case callrules.BookingEnded:
		return bookingRow{}, now, callrules.Refuse(callrules.ErrEnded, callrules.ReasonCallEnded, "the call is over")
	case callrules.BookingStarted:
		return bookingRow{}, now, callrules.Refuse(callrules.ErrConflict, callrules.ReasonStarted, "a call that has started is not moved")
	}
	upcoming, err := s.upcoming(fresh, owner, siteAccount, h.row.KeyID, now, current.ID)
	if err != nil {
		return bookingRow{}, now, err
	}
	if err := upcoming.validate(now, span, policy); err != nil {
		return bookingRow{}, now, callrules.BookingRefusal(err)
	}
	if err := s.checkConnectedSlot(fresh, h.site, h.row.KeyID, current.ID, span); err != nil {
		return bookingRow{}, now, err
	}
	if err := s.checkFundingBooking(fresh, h, span.Start, span.End); err != nil {
		return bookingRow{}, now, err
	}
	previous := *current
	generation := current.CapacityGeneration + 1
	if _, err := s.reserveBooking(fresh, bookingRow{ID: current.ID, SiteID: current.SiteID, Start: span.Start, End: span.End, CapacityGeneration: generation}, callrules.UnconfiguredLoad(policy), now, policy); err != nil {
		return bookingRow{}, now, err
	}
	fields := map[string]any{
		"capacityGeneration": generation,
		"start":              span.Start, "end": span.End,
		"guestDigest": callrules.Digest(h.pepper, []byte(links.GuestToken)),
		"hostDigest":  callrules.Digest(h.pepper, []byte(links.HostToken)),
	}
	if title != "" {
		fields["title"] = title
		current.Title = title
	}
	if current.status() != callrules.BookingScheduled {
		// Marked started by an opening join whose room was never written (the file note):
		// it opened nothing, and the move books it again.
		fields["status"] = callrules.BookingScheduled
	}
	if err := s.store.updateBooking(fresh, owner, siteAccount, *current, fields, memql.VersionTimeAfter(current.Version, now)); err != nil {
		return bookingRow{}, now, err
	}
	current.Start, current.End = span.Start, span.End
	current.CapacityGeneration = generation
	s.releaseBookingQuietly(fresh, previous)
	return *current, now, nil
}

// Cancel cancels a booking that has not started: from then on both of its links are
// answered that the call was cancelled. Cancelling a cancelled booking changes nothing
// and is not an error; a started call is a conflict, and an ended one has ended.
func (s *Service) Cancel(ctx context.Context, sess callrules.Session, callID string) (err error) {
	ctx = context.WithValue(ctx, agentScopeContext{}, "schedule")
	h, err := s.keyHolderOf(ctx, sess)
	if err != nil {
		return err
	}
	b, err := s.bookingOf(ctx, h, callID)
	if err != nil {
		return err
	}
	defer func() {
		if err == nil {
			s.syncWrittenCalendarBooking(ctx, h.site, h.row.KeyID, b.ID)
		}
	}()
	if b.PublicBooking != "" {
		// Direct host cancellation and the private management link share one revision receipt.
		// Register this before taking the gate so delivery happens after release, even on a replay.
		defer func() {
			if err == nil {
				s.notifyHostBookingCancellation(ctx, h, b.ID)
			}
		}()
	}
	release, err := s.gates(ctx, bookingGate(b.ID), commerceGlobalGate)
	if err != nil {
		return err
	}
	defer release()
	fresh := memql.ContextWithFreshRead(ctx)
	owner := h.site.OwnerUserID
	siteAccount := h.site.AccountID
	now := s.now()
	if err := s.heldKeyForCancellation(fresh, h, now); err != nil {
		return err
	}
	if err := s.delegatedEffectAllowed(fresh, h.site, h.row.KeyID); err != nil {
		return err
	}
	current, err := s.bookingOf(fresh, h, b.ID)
	if err != nil {
		return err
	}
	if err := delegatedBookingAllowed(ctx, current); err != nil {
		return err
	}
	room, err := s.bookedRoom(fresh, owner, siteAccount, *current)
	if err != nil {
		return err
	}
	switch standing(*current, room, now) {
	case callrules.BookingCancelled:
		// A retried cancel heals a hold an earlier one failed to remove.
		s.releaseBookingQuietly(fresh, *current)
		return nil
	case callrules.BookingEnded:
		return callrules.Refuse(callrules.ErrEnded, callrules.ReasonCallEnded, "the call is over")
	case callrules.BookingStarted:
		return callrules.Refuse(callrules.ErrConflict, callrules.ReasonStarted, "a call that has started is not cancelled")
	}
	if current.PublicBooking != "" {
		var meta pageBookingMetadata
		if json.Unmarshal([]byte(publicBookingMetadata(*current)), &meta) != nil {
			return accountRefusal("booking_unavailable")
		}
		return s.cancelPageBooking(fresh, h.site, current, &meta)
	}
	if err := s.store.updateBooking(fresh, owner, siteAccount, *current, map[string]any{"status": callrules.BookingCancelled}, memql.VersionTimeAfter(current.Version, now)); err != nil {
		return err
	}
	// The hold goes after the row that says the call is cancelled (capacity.go).
	s.releaseBookingQuietly(fresh, *current)
	return nil
}

// heldKey asks again, under the gates, what keyHolderOf asked: that the session still
// opens anything, and that its key is the deployable's and active (keyOpensCalls).
func (s *Service) heldKey(ctx context.Context, h keyHolder, now time.Time) error {
	current, err := s.store.sessionByID(ctx, h.site.OwnerUserID, h.site.AccountID, h.row.ID)
	if err != nil {
		return err
	}
	if !current.usable(now) {
		return fmt.Errorf("%w: the session ended", callrules.ErrNoSession)
	}
	opens, err := s.keyOpensCalls(ctx, h.site, h.row.KeyID)
	if err != nil {
		return err
	}
	if !opens {
		if err := s.fundingKeyRefusal(ctx, h.site, h.row.KeyID); err != nil {
			return err
		}
		return callrules.Refuse(callrules.ErrForbidden, callrules.ReasonKeyNotActive, "the key books, moves and cancels no call")
	}
	return nil
}

// bookingOf is the booking a holder names by id: ErrNotFound when the deployable's owner
// holds none under it, ErrForbidden when it is another deployable's or another key's.
func (s *Service) bookingOf(ctx context.Context, h keyHolder, callID string) (*bookingRow, error) {
	callID = memql.BareShortId(strings.TrimSpace(callID))
	if callID == "" {
		return nil, fmt.Errorf("%w: no call is named", callrules.ErrInvalid)
	}
	b, err := s.store.bookingByID(ctx, h.site.OwnerUserID, h.site.AccountID, callID)
	if err != nil {
		return nil, err
	}
	if b == nil {
		return nil, fmt.Errorf("%w: no call of that id is booked here", callrules.ErrNotFound)
	}
	if b.SiteID != h.site.SiteID || b.KeyID != h.row.KeyID {
		return nil, fmt.Errorf("%w: the call is booked on another key", callrules.ErrForbidden)
	}
	return b, nil
}

// upcoming excludes the booking being moved. Only live or upcoming meetings
// count toward MaxUpcomingScheduled. A confirmed break still blocks overlap
// until it expires, even when its meeting has ended.
func (s *Service) upcoming(ctx context.Context, owner, siteAccount, keyID string, now time.Time, except string) (bookingConflicts, error) {
	var result bookingConflicts
	rows, err := s.store.bookingsForKey(ctx, owner, siteAccount, keyID)
	if err != nil {
		return result, err
	}
	for _, b := range rows {
		if b.ID == except || b.status() == callrules.BookingCancelled {
			continue
		}
		span, holds, err := s.heldSpan(ctx, owner, siteAccount, b, now)
		if err != nil {
			return result, err
		}
		if holds {
			result.meetings = append(result.meetings, span)
		}
		if b.BufferedEnd.After(now) && !b.BufferedStart.IsZero() {
			// After an early room end, only its reserved follow-up window remains.
			start := b.BufferedStart
			if b.status() == callrules.BookingEnded {
				start = b.End
			}
			if start.Before(b.BufferedEnd) {
				result.breaks = append(result.breaks, callrules.Interval{Start: start, End: b.BufferedEnd})
			}
		}
	}
	return result, nil
}

type bookingConflicts struct{ meetings, breaks []callrules.Interval }

func (b bookingConflicts) validate(now time.Time, want callrules.Interval, policy callrules.Policy) error {
	if err := callrules.ValidateSchedule(now, want, policy, b.meetings); err != nil {
		return err
	}
	if callrules.ConflictsWith(want, b.breaks) {
		return callrules.ErrOverlaps
	}
	return nil
}

// heldSpan is the span of the key's time a booking holds at now, and whether it holds
// any. A booking holds its booked span until its booked end, unless it was cancelled or
// ended. A STARTED booking holds its slot until its ROOM ENDS: a live call is never cut
// at its booked end, so while its room is open its span runs to the later of its booked
// end and now, and it counts against the key however long it runs. Once its room has
// ended it holds nothing. A booking marked started whose room was never written opened
// nothing (bookedRoom), and holds its booked span as a booking does. Each started booking
// costs a read of its room here, under the key's gate, until its call ends and marks it
// ended (the file note).
//
// WHAT THE RUNNING SPAN DOES AND DOES NOT DO. Every booking starts at or after now
// (ValidateSchedule's first rule), and spans are half-open, so a span running to now
// overlaps no booking that can be made: what it changes is the count. A booking made while
// a call runs late can still open while that call runs, as any booked opening can while
// another room of the key is open (the file note).
func (s *Service) heldSpan(ctx context.Context, owner, siteAccount string, b bookingRow, now time.Time) (callrules.Interval, bool, error) {
	span := callrules.Interval{Start: b.Start, End: b.End}
	switch b.status() {
	case callrules.BookingCancelled, callrules.BookingEnded:
		return span, false, nil
	case callrules.BookingStarted:
		room, err := s.bookedRoom(ctx, owner, siteAccount, b)
		if err != nil {
			return span, false, err
		}
		if room != nil {
			if !room.open() {
				return span, false, nil
			}
			if now.After(span.End) {
				span.End = now
			}
			return span, true, nil
		}
	}
	return span, now.Before(b.End), nil
}

// standing is where a booking stands for a move or a cancel: cancelled; ended -- it ended,
// its room ended, or its end passed before anyone opened it; started, while its room is
// open; or still booked. A booking marked started whose room was never written stands as
// booked (bookedRoom).
func standing(b bookingRow, room *roomRow, now time.Time) string {
	switch b.status() {
	case callrules.BookingCancelled, callrules.BookingEnded:
		return b.status()
	}
	if room != nil {
		if room.open() {
			return callrules.BookingStarted
		}
		return callrules.BookingEnded
	}
	if !now.Before(b.End) {
		return callrules.BookingEnded
	}
	return callrules.BookingScheduled
}

// bookedRoom is the room a booking opened, or nil when it opened none. A booking names
// its room once it is marked started, and one marked started whose room was never written
// opened none (the file note's write order). A room that does not name the booking back
// is not its room.
func (s *Service) bookedRoom(ctx context.Context, owner, siteAccount string, b bookingRow) (*roomRow, error) {
	if b.status() != callrules.BookingStarted || b.RoomID == "" {
		return nil, nil
	}
	room, err := s.store.roomByID(ctx, owner, siteAccount, b.RoomID)
	if err != nil || room == nil || room.ScheduledCallID != b.ID {
		return nil, err
	}
	return room, nil
}

// bookingGate serializes one booking: its moves, its cancel, the join that opens its room
// and the end of that room (host.go endGates). It comes after the key's gate and before
// any room's (service.go's file note).
func bookingGate(callID string) string { return "calls.scheduled." + memql.BareShortId(callID) }

// endBooking marks a call's booking ended as its room ends, inside the end's own write
// sequence and under the booking's gate the caller holds (host.go endRows): the booking
// the room was opened for, while it is started and names this room. A booking that is
// not -- an ad hoc call's room names none -- is left alone.
func (s *Service) endBooking(ctx context.Context, owner, siteAccount string, room roomRow, now time.Time) error {
	if room.ScheduledCallID == "" {
		return nil
	}
	b, err := s.store.bookingByID(ctx, owner, siteAccount, room.ScheduledCallID)
	if err != nil || b == nil {
		return err
	}
	if b.status() != callrules.BookingStarted || b.RoomID != room.ID {
		return nil
	}
	if err := s.store.updateBooking(ctx, owner, siteAccount, *b, map[string]any{"status": callrules.BookingEnded}, memql.VersionTimeAfter(b.Version, now)); err != nil {
		return err
	}
	// Whatever hold still covers the booking goes after the row says it ended
	// (capacity.go releaseBooking); opening a booked call normally replaced it already.
	s.releaseBookingQuietly(ctx, *b)
	return nil
}

// ---------------------------------------------------------------------------
// the request, the calendar file
// ---------------------------------------------------------------------------

// booking is a request as a booking keeps it: the start to the second (the calendar
// file's resolution), the length, and the title on one line.
type booking struct {
	start   time.Time
	minutes int
	title   string
}

// checkBooking holds a request to what any booking can be, before anything is read: a
// length of a minute or more and a title of at most 80 characters.
func checkBooking(req callrules.ScheduleRequest) (booking, error) {
	title, err := checkTitle(req.Title)
	if err != nil {
		return booking{}, err
	}
	if req.Minutes <= 0 {
		return booking{}, callrules.Refuse(callrules.ErrInvalid, callrules.ReasonMinutesInvalid, "a call is booked for a minute or more")
	}
	return booking{start: req.Start.UTC().Truncate(time.Second), minutes: req.Minutes, title: title}, nil
}

// span is the booked interval. A length past the policy's is held one minute past it, so
// the end cannot overflow and ValidateSchedule still answers too_long.
func (b booking) span(policy callrules.Policy) callrules.Interval {
	minutes := min(b.minutes, max(policy.MaxScheduledMinutes, 0)+1)
	return callrules.Interval{Start: b.start, End: b.start.Add(time.Duration(minutes) * time.Minute)}
}

// invalidBooking is ValidateSchedule's refusal of a span no state of the key could make
// acceptable -- in the past, beyond the horizon, too long -- asked before any gate is
// taken, or nil. The rest is the gated phase's to ask.
func invalidBooking(now time.Time, span callrules.Interval, policy callrules.Policy) error {
	err := callrules.ValidateSchedule(now, span, policy, nil)
	if errors.Is(err, callrules.ErrInPast) || errors.Is(err, callrules.ErrBeyondHorizon) || errors.Is(err, callrules.ErrTooLong) {
		return callrules.BookingRefusal(err)
	}
	return nil
}

// tidyTitle lays a title on one line: every run of spaces and control characters becomes
// one space, and the ends are trimmed. A calendar summary is one line, and nothing in a
// title means anything a line break or a control character could say.
func tidyTitle(title string) string {
	return strings.Join(strings.FieldsFunc(title, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }), " ")
}

// scheduledCall is a booking as its scheduler is handed it: both links on the public host
// and the calendar file, which carries the guest link and never the host token.
func scheduledCall(callID string, span callrules.Interval, title string, links callrules.CallLinks, host, uid string, now time.Time) callrules.ScheduledCall {
	guest := callrules.GuestLink(host, links.GuestToken)
	summary := title
	if summary == "" {
		summary = defaultCallTitle
	}
	return callrules.ScheduledCall{
		ID: callID, Start: span.Start, End: span.End, Title: title,
		GuestToken: links.GuestToken, HostToken: links.HostToken,
		GuestLink: guest, HostLink: callrules.HostLink(host, links.GuestToken, links.HostToken),
		ICS: callrules.RenderICS(callrules.CalendarEvent{
			UID: uid, Summary: summary, Description: "Join the call: " + guest, URL: guest,
			ProductID: calendarProductID, Start: span.Start, End: span.End, Stamp: now,
		}),
	}
}

// ---------------------------------------------------------------------------
// joining a booked call
// ---------------------------------------------------------------------------

// joinBooking is a join by a link that found no room: a booked call's, whose first join
// inside its window opens the room (the file note). Every refusal before the room is open
// is answered at once and writes nothing.
func (s *Service) joinBooking(ctx context.Context, site callrules.SiteRef, sess *callrules.Session, held *sessionRow, ask joinAsk) (callrules.JoinResult, callrules.Session, error) {
	owner := site.OwnerUserID
	siteAccount := site.AccountID
	b, err := s.store.bookingByLink(ctx, owner, siteAccount, site.SiteID, callrules.Digest(ask.pepper, []byte(ask.link)), ask.asHost)
	if err != nil {
		return callrules.JoinResult{}, held.state(sess, site), err
	}
	if b == nil {
		return callrules.JoinResult{}, held.state(sess, site), errLinkOpensNoRoom
	}
	// Opened by a join that the room lookup raced: joined as any call is.
	if room, err := s.bookedRoom(ctx, owner, siteAccount, *b); err != nil || room != nil {
		if err != nil {
			return callrules.JoinResult{}, held.state(sess, site), err
		}
		return s.joinRoom(ctx, site, *room, sess, held, ask)
	}
	// The gated phase asks all of this again. Asking first, without the gates, is what
	// keeps a refused join from taking a lock or opening a media room.
	if refused, err := bookingJoinRefusal(*b, s.now()); err != nil {
		return refused, held.state(sess, site), err
	}
	// A BOOKED CALL'S FIRST JOIN DOES NOT ASK THE KEY'S OPEN ROOMS (oneCallPerKey false):
	// a back-to-back booking must be able to open while the previous call runs. So it opens
	// whatever else a legacy key has open. Simulated funding enforces one room in
	// openRoom under the payer key gate (the file note's exception).
	if refused, err := s.openRefusal(ctx, site, b.KeyID, held, false); err != nil {
		return refused, held.state(sess, site), err
	}
	// The booking's completed-age-check rule, asked before a media room is placed so a
	// refusal takes no lock and opens no room; openGated asks it again under the gates.
	if bookingNeedsAdultVerification(*b) {
		if err := s.commerceAdultAllowed(ctx, site, b.KeyID); err != nil {
			return callrules.JoinResult{}, held.state(sess, site), err
		}
	}
	policy, err := s.store.PolicyFor(ctx, owner, siteAccount, site.SiteID)
	if err != nil {
		return callrules.JoinResult{}, held.state(sess, site), err
	}
	if b.UsageConfig != "" {
		c, e := decodeUsageConfig(b.UsageConfig)
		if e != nil {
			return callrules.JoinResult{}, held.state(sess, site), e
		}
		if c.ParticipationMode == familyMode {
			if held == nil || held.KeyID != b.KeyID || held.CredentialID == "" || delegatedSeatKind(ctx) != string(callrules.KindPerson) {
				return callrules.JoinResult{}, held.state(sess, site), accountRefusal("family_guardian_required")
			}
		}
		// The configuration's own refusals, then the declaration of the agent that booked it,
		// then the transcript agreement (design 2026-11-29-transcripts section 2), asked
		// before a media room is placed so a refusal takes no lock and places no room;
		// openGated and openRoom ask them again under the gates. The configuration's and the
		// agent's come first: a booked call that cannot open (transcription_unavailable once
		// the site turned processing off, or an agent's grant that lost the declaration) is
		// not one to agree to. Every first join asks, the booking guest's included: nobody
		// has agreed to a room that does not exist yet.
		if e = configuredPolicyAllows(policy, c); e != nil {
			return refuseJoin(callrules.ReasonOf(e)), held.state(sess, site), e
		}
		if e = s.bookingDeclarationAllowed(ctx, site, *b, c); e != nil {
			return refuseJoin(callrules.ReasonOf(e)), held.state(sess, site), e
		}
		if e = transcriptConsentAllowed(c, nil, ask.confirm); e != nil {
			return refuseJoin(callrules.ReasonOf(e)), held.state(sess, site), e
		}
		policy.MaxPeople, policy.MaxAgents = c.ParticipantLimit, 0
	}
	placed, refused, err := s.placeRoom(ctx, policy)
	if err != nil {
		return refused, held.state(sess, site), err
	}
	identity, err := callrules.NewToken(s.random, identityBytes)
	if err != nil {
		return callrules.JoinResult{}, held.state(sess, site), err
	}
	opened, err := s.openGated(ctx, site, *b, placed.server, policy, held, ask, placed.roomID, identity)
	if err != nil {
		return opened.result, opened.out, err
	}
	if opened.joinIn != nil {
		return s.joinRoom(ctx, site, *opened.joinIn, sess, held, ask)
	}
	if opened.result.Outcome != callrules.OutcomeAdmit {
		return opened.result, opened.out, nil
	}
	result, err := s.admittedWithFunding(ctx, site.OwnerUserID, site.AccountID, placed.server, placed.credential, placed.roomID, opened.seat, policy)
	if err != nil {
		return callrules.JoinResult{}, opened.out, err
	}
	return result, opened.out, nil
}

// bookingDeclarationAllowed is the transcript half of opening a transcribed call an agent
// booked (b.DelegationID), asked by joinBooking before a media room is placed: the booking's
// grant, read fresh and ungated, must still carry the transcript declaration the approving
// person agreed to (design section 2, "Agents"; the final engine review's E3 row). An approval
// since can remove it -- a proposal approved without the agreement -- and then the booking does
// not open, whoever opens it (bookingDeclarationRefusal words the refusal). openGated asks it
// again under the gates, against the grant as it then stands (delegatedConfigurationAllowed).
// A grant that is gone answers nothing here; the gated ask refuses it, delegation_inactive.
func (s *Service) bookingDeclarationAllowed(ctx context.Context, site callrules.SiteRef, b bookingRow, c callrules.CallConfiguration) error {
	if b.DelegationID == "" || !transcriptAgreementApplies(c, nil) {
		return nil
	}
	d, err := s.store.delegation(memql.ContextWithFreshRead(ctx), site.OwnerUserID, site.AccountID, b.DelegationID)
	if err != nil || d == nil {
		return err
	}
	return bookingDeclarationRefusal(ctx, b, transcriptConsentAllowed(c, nil, callrules.Confirmation{Transcript: d.State.Request.TranscriptNotice}))
}

// bookingDeclarationRefusal words the refusal of an opening whose booking's grant lacks the
// transcript declaration (err is transcriptConsentAllowed's answer for that grant). The
// booking's own agent keeps transcription_consent_required: the declaration is its agreement,
// and its person must approve it again with the notice. Anybody else -- a guest, the host,
// another agent -- has agreed already, or is asked to on its own join: the grant lacks the
// agreement, not the person, so it is refused agent_transcript_declaration_missing, which a
// page does not answer by showing the notice again. Answered transcription_consent_required, a
// guest who agreed was sent back to the notice, agreed again and was refused again, each
// attempt placing a media room. Any other refusal passes through unchanged.
func bookingDeclarationRefusal(ctx context.Context, b bookingRow, err error) error {
	if callrules.ReasonOf(err) != "transcription_consent_required" {
		return err
	}
	if grant, _ := ctx.Value(agentCallContext{}).(string); grant == b.DelegationID {
		return err
	}
	return callrules.Refuse(callrules.ErrConflict, "agent_transcript_declaration_missing", "the agent that booked this call no longer carries its person's agreement to the transcript")
}

// bookingNeedsAdultVerification says whether opening this booking keeps the
// completed age check (memql-callkey docs/design/2026-11-29-age-check-scope.md,
// "What needs the check"). A call booked through a public booking page: a standing
// public page brings strangers to the host. A call an agent arranged: the booking is
// the agent's act, not the host's own hosting. A call whose stored configuration
// shares resources: resource sharing exists only to start external sources, which
// keep the check, and the whole call is charged for it. A supervised family call:
// the guardian's configuration keeps the check (familyConfigurationAllowed), and
// asking it here refuses the opening before a media room is placed, where
// commerceOpeningAllowed would refuse it only after placement. Every other booked
// call opens on the host check. An unreadable stored configuration does not decide
// here; the join's own decode refuses it. One helper, so the ungated and gated asks
// cannot drift apart. Regressions: the opening tests in age_check_scope_db_test.go,
// TestFamilyBookingOpeningRefusedBeforeMediaRoom among them.
func bookingNeedsAdultVerification(b bookingRow) bool {
	if b.PublicBooking != "" || b.DelegationID != "" {
		return true
	}
	if b.UsageConfig == "" {
		return false
	}
	c, err := decodeUsageConfig(b.UsageConfig)
	return err == nil && (c.Resources || c.ParticipationMode == familyMode)
}

// bookingJoinRefusal is a join of a booking whose room is not open, refused by
// DecideBookingJoin at now with its reason beside the error, or nothing when the join
// opens the room. A booking marked started opened nothing when this is asked (bookedRoom),
// so it is decided as one still booked.
func bookingJoinRefusal(b bookingRow, now time.Time) (callrules.JoinResult, error) {
	status := b.status()
	if status == callrules.BookingStarted {
		status = callrules.BookingScheduled
	}
	decision := callrules.DecideBookingJoin(now, status, b.Start, b.End)
	if decision.Open {
		return callrules.JoinResult{}, nil
	}
	refused := refuseJoin(decision.Reason)
	switch decision.Reason {
	case callrules.ReasonNotYet:
		refused.RetryAfter = decision.RetryAfter
		return refused, fmt.Errorf("%w: the call opens %s before its start", callrules.ErrConflict, callrules.ScheduledCallOpensEarly)
	case callrules.ReasonCancelled:
		return refused, fmt.Errorf("%w: the call was cancelled", callrules.ErrEnded)
	}
	return refused, fmt.Errorf("%w: the call has ended", callrules.ErrEnded)
}

// opening is the opening join's answer: an admission without a pass (minted once the gates
// are released), a wait or a place in the queue, with the session the joiner now holds
// and their seat -- or the room another join opened meanwhile (joinIn), which the caller
// joins as any call once these gates are released.
type opening struct {
	result callrules.JoinResult
	out    callrules.Session
	seat   seatRow
	joinIn *roomRow
}

// openGated is a booked call's own checks under the booking's, the new room's and the
// server's gates -- the booking found again by its link, not opened meanwhile and still
// due, the joiner's session fresh, openRefusal again -- and then the opening every call
// shares (service.go openRoom), for a booked call: locked, its opener a host only by the
// host link, carrying the booking's id and digests, and the booking marked started just
// before the room is written.
func (s *Service) openGated(ctx context.Context, site callrules.SiteRef, b bookingRow, server MediaServer, policy callrules.Policy, held *sessionRow, ask joinAsk, roomID, identity string) (opening, error) {
	// The payer's account gate is always held: marking the booking started releases its
	// reserve and the room written next records the room's, and every decision that
	// reads availability holds this gate, so none sees the amount twice or not at all
	// (booking_reserve.go). A session on another key also takes its own account gate.
	gateKeys := []string{accountGate(b.KeyID), keyGate(b.KeyID), commerceGlobalGate, bookingGate(b.ID), roomGate(roomID), serverGate(server.ID)}
	if held != nil && held.KeyID != "" && memql.BareShortId(held.KeyID) != memql.BareShortId(b.KeyID) {
		gateKeys = append([]string{accountGate(held.KeyID)}, gateKeys...)
	}
	release, err := s.gates(ctx, gateKeys...)
	if err != nil {
		return opening{out: held.stateOf(ask.token, site)}, err
	}
	defer release()
	fresh := memql.ContextWithFreshRead(ctx)
	owner := site.OwnerUserID
	siteAccount := site.AccountID
	now := s.now()

	// The booking as it stands, found again BY ITS LINK: a move since the lookup replaced
	// the link, and the old one opens nothing.
	current, err := s.store.bookingByLink(fresh, owner, siteAccount, site.SiteID, callrules.Digest(ask.pepper, []byte(ask.link)), ask.asHost)
	if err != nil {
		return opening{out: held.stateOf(ask.token, site)}, err
	}
	if current == nil || current.ID != b.ID {
		return opening{out: held.stateOf(ask.token, site)}, errLinkOpensNoRoom
	}
	if current.DelegationID != "" {
		delegated := context.WithValue(fresh, agentCallContext{}, current.DelegationID)
		if err := s.delegatedEffectAllowed(delegated, site, current.KeyID); err != nil {
			return opening{}, err
		}
		if current.UsageConfig != "" {
			config, err := decodeUsageConfig(current.UsageConfig)
			if err != nil {
				return opening{}, err
			}
			// The grant's declaration is worded for the opener as joinBooking words it
			// (bookingDeclarationRefusal): ctx carries the opener, delegated the booking's grant.
			if err = s.delegatedConfigurationAllowed(delegated, site, current.KeyID, config, current.Start); err != nil {
				return opening{}, bookingDeclarationRefusal(ctx, *current, err)
			}
		}
	}
	if room, err := s.bookedRoom(fresh, owner, siteAccount, *current); err != nil || room != nil {
		return opening{out: held.stateOf(ask.token, site), joinIn: room}, err
	}
	// The gated ask of bookingNeedsAdultVerification (joinBooking asks it first,
	// ungated, so a refusal opens no media room); read fresh under the key and
	// global gates already held. An already open room above joins without it, as it
	// was admitted when it opened.
	if bookingNeedsAdultVerification(*current) {
		if err := s.commerceAdultAllowed(fresh, site, current.KeyID); err != nil {
			return opening{}, err
		}
	}
	if refused, err := bookingJoinRefusal(*current, now); err != nil {
		return opening{result: refused, out: held.stateOf(ask.token, site)}, err
	}
	if held != nil {
		if held, err = s.store.sessionByID(fresh, owner, siteAccount, held.ID); err != nil {
			return opening{}, err
		}
		if !held.usable(now) {
			return opening{}, callrules.Refuse(callrules.ErrConflict, "session_changed", "the session changed while joining")
		}
	}
	latestPolicy, err := s.store.PolicyFor(fresh, owner, siteAccount, site.SiteID)
	if err != nil {
		return opening{}, err
	}
	if latestPolicy.RequirePasskeys && (held == nil || held.CredentialID == "") {
		return opening{}, callrules.Refuse(callrules.ErrNoSession, "passkey_required", "sign in before joining")
	}
	out := held.stateOf(ask.token, site)
	if refused, err := s.openRefusal(fresh, site, current.KeyID, held, false); err != nil {
		return opening{result: refused, out: out}, err
	}
	guestDigest, hostDigest, err := s.store.bookingDigests(fresh, owner, siteAccount, current.ID)
	if err != nil {
		return opening{out: out}, err
	}
	// THE BOOKING IS MARKED STARTED, naming its room, after the seat and before the room is
	// written (the file note's write order), fenced on the version read under its gate.
	markStarted := func(ctx context.Context, now time.Time) error {
		return s.store.updateBooking(ctx, owner, siteAccount, *current, map[string]any{
			"status": callrules.BookingStarted, "roomId": roomID,
		}, memql.VersionTimeAfter(current.Version, now))
	}
	var configuration *callrules.CallConfiguration
	if current.UsageConfig != "" {
		c, e := decodeUsageConfig(current.UsageConfig)
		if e != nil {
			return opening{}, e
		}
		configuration = &c
	}
	result, out, seat, err := s.openRoom(fresh, site, server, policy, held, ask, roomOpening{
		configuration: configuration, usageOperation: current.UsageOperation, usageDigest: current.UsageDigest,
		roomID: roomID, identity: identity, keyID: current.KeyID,
		// A host link's holder takes a host seat and passes the lock; the room opens LOCKED,
		// its waiting room on until its host lets people in; a full server queues the
		// opener as a booked call that is due.
		host: ask.asHost, locked: true, class: callrules.ClassScheduledDue,
		guestDigest: guestDigest, hostDigest: hostDigest, scheduledCallID: current.ID, title: current.Title,
		// Its room's capacity hold replaces the booking's (capacity_open.go): a booked call
		// is never refused for capacity, and the booking's hold goes once the room is written.
		booking: current,
	}, out, markStarted, now)
	return opening{result: result, out: out, seat: seat}, err
}

// ---------------------------------------------------------------------------
// the rows
// ---------------------------------------------------------------------------

// bookingsAs is the context a site's bookings are read and written under: the site's
// owner, with internal origin, marked as unattended work for siteAccount by asOwner
// (store.go, ownerContext). asOwner stamps the origin too; it is stamped again here
// because every booking construct is @serverOnly, and the server-only caller gate
// (test/dslconformance/server_only_callers_stamp_test.go) asks the file that renders one
// to stamp it itself. A blank owner answers false with the context unchanged. A new call
// of it is a new marked borrow and changes its count on the unattended gate's list
// (ownerContext says why).
func bookingsAs(ctx context.Context, owner, siteAccount string) (context.Context, bool) {
	owned, ok := asOwner(ctx, owner, siteAccount)
	if !ok {
		return ctx, false
	}
	return auth.ContextWithInternalOrigin(owned), true
}

// bookingRow is one v1:calls:scheduledCall. Its ids are BARE; its digests are filtered
// on and read back only by bookingDigests.
type bookingRow struct {
	CalendarPending                                         bool
	CalendarRetryAt                                         time.Time
	CalendarReceipt                                         string
	BufferedStart, BufferedEnd                              time.Time
	PublicBooking                                           string
	DelegationID                                            string
	UsageConfig, UsageOperation, UsageDigest, UsageRequests string
	HistoryPending                                          bool
	ID, SiteID, KeyID, Title, Status, RoomID, CalendarUID   string
	Start, End                                              time.Time
	Version                                                 time.Time
	// CapacityGeneration names the capacity hold that covers the booking
	// (bookingHoldID); a move writes the next one (capacity.go).
	CapacityGeneration int
	// UsageReservedCents is the amount set aside from the payer's available balance
	// while the booking is scheduled and not ended (booking_reserve.go); 0 is nothing.
	UsageReservedCents int64
}

// status is the concept's rule: an absent status reads as scheduled.
func (r bookingRow) status() string {
	if r.Status == "" {
		return callrules.BookingScheduled
	}
	return r.Status
}

func bookingFromRow(r map[string]any) bookingRow {
	return bookingRow{
		CalendarPending: rowBool(r, "calendarPending"), CalendarRetryAt: rowTime(r, "calendarRetryAt"), CalendarReceipt: rowString(r, "calendarReceipt"),
		BufferedStart: rowTime(r, "bufferedStart"), BufferedEnd: rowTime(r, "bufferedEnd"),
		PublicBooking: rowString(r, "publicBooking"),
		DelegationID:  rowString(r, "delegationId"),
		UsageConfig:   rowString(r, "usageConfig"), UsageOperation: rowString(r, "usageOperation"), UsageDigest: rowString(r, "usageDigest"), UsageRequests: rowString(r, "usageRequests"),
		HistoryPending:     rowBool(r, "historyPending"),
		CapacityGeneration: rowInt(r, "capacityGeneration"),
		UsageReservedCents: int64(rowInt(r, "usageReservedCents")),
		ID:                 memql.BareShortId(rowString(r, "id")),
		SiteID:             memql.BareShortId(rowString(r, "siteId")),
		KeyID:              memql.BareShortId(rowString(r, "keyId")),
		Title:              rowString(r, "title"),
		Status:             rowString(r, "status"),
		RoomID:             memql.BareShortId(rowString(r, "roomId")),
		CalendarUID:        rowString(r, "calendarUid"),
		Start:              rowTime(r, "start"),
		End:                rowTime(r, "end"),
		Version:            rowTime(r, "createdAt"),
	}
}

func (s *Store) readBookings(ctx context.Context, owner, siteAccount, what, call string, rendered error) ([]map[string]any, error) {
	owned, ok := bookingsAs(ctx, owner, siteAccount)
	if !ok {
		return nil, errNoOwner
	}
	return s.read(memql.ContextWithRootsOnlyRead(owned), what, call, rendered)
}

func (s *Store) oneBooking(ctx context.Context, owner, siteAccount, what, call string, rendered error) (*bookingRow, error) {
	rows, err := s.readBookings(ctx, owner, siteAccount, what, call, rendered)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	b := bookingFromRow(rows[0])
	return &b, nil
}

// bookingByID reads one booking by its id, as the site's owner. A miss is (nil, nil).
func (s *Store) bookingByID(ctx context.Context, owner, siteAccount, callID string) (*bookingRow, error) {
	call, err := langparser.RenderCall("callsScheduledCallById", map[string]any{"id": memql.BareShortId(callID)})
	return s.oneBooking(ctx, owner, siteAccount, "the booking", call, err)
}

// bookingByLink finds a booking by the digest of one of its links, on one site: the host
// link when host is true, the guest link otherwise. A miss is (nil, nil).
func (s *Store) bookingByLink(ctx context.Context, owner, siteAccount, siteID, digest string, host bool) (*bookingRow, error) {
	if host {
		call, err := langparser.RenderCall("callsScheduledCallByHostDigest", map[string]any{"siteId": memql.BareShortId(siteID), "hostDigest": digest})
		return s.oneBooking(ctx, owner, siteAccount, "a booking by its host link", call, err)
	}
	call, err := langparser.RenderCall("callsScheduledCallByGuestDigest", map[string]any{"siteId": memql.BareShortId(siteID), "guestDigest": digest})
	return s.oneBooking(ctx, owner, siteAccount, "a booking by its guest link", call, err)
}

// bookingsForKey returns upcoming or open meetings and public bookings whose
// protected break remains within the scheduling horizon.
func (s *Store) bookingsForKey(ctx context.Context, owner, siteAccount, keyID string) ([]bookingRow, error) {
	call, err := langparser.RenderCall("callsScheduledCallsForKey", map[string]any{"keyId": memql.BareShortId(keyID)})
	rows, err := s.readBookings(ctx, owner, siteAccount, "the key's bookings", call, err)
	if err != nil {
		return nil, err
	}
	out := make([]bookingRow, 0, len(rows))
	for _, r := range rows {
		out = append(out, bookingFromRow(r))
	}
	return out, nil
}

// bookingDigests reads a booking's two link digests, the one read that returns a digest:
// the room a booked call opens carries both (the file note).
func (s *Store) bookingDigests(ctx context.Context, owner, siteAccount, callID string) (guest, host string, err error) {
	call, err := langparser.RenderCall("callsScheduledCallDigestsById", map[string]any{"id": memql.BareShortId(callID)})
	rows, err := s.readBookings(ctx, owner, siteAccount, "the booking's link digests", call, err)
	if err != nil {
		return "", "", err
	}
	if len(rows) == 0 {
		return "", "", fmt.Errorf("calls: the booking %s is gone", callID)
	}
	guest, host = rowString(rows[0], "guestDigest"), rowString(rows[0], "hostDigest")
	if guest == "" || host == "" {
		return "", "", fmt.Errorf("calls: the booking %s carries no links", callID)
	}
	return guest, host, nil
}

// newBooking is what a booking's create writes: digests of its links, never the links.
type newBooking struct {
	BufferedStart, BufferedEnd                                     time.Time
	PublicBooking                                                  string
	DelegationID                                                   string
	UsageConfig, UsageOperation, UsageDigest, UsageRequests        string
	ID, SiteID, KeyID, Title, GuestDigest, HostDigest, CalendarUID string
	Start, End                                                     time.Time
	// CapacityGeneration is the generation of the hold written before the row
	// (zero for a first booking, which writes no field).
	CapacityGeneration int
	// UsageReservedCents is the booking's maximum cost, set aside from the first
	// write (bookingReserve); 0 writes no field.
	UsageReservedCents int64
}

func (s *Store) createBooking(ctx context.Context, owner, siteAccount string, n newBooking, versionTime time.Time) error {
	args := map[string]any{
		"calendarPending": true,
		"calendarRetryAt": versionStamp(versionTime),
		"historyPending":  true,
		"scheduledCallId": n.ID,
		"delegationId":    n.DelegationID,
		"siteId":          n.SiteID,
		"keyId":           n.KeyID,
		"start":           versionStamp(n.Start),
		"end":             versionStamp(n.End),
		"guestDigest":     n.GuestDigest,
		"hostDigest":      n.HostDigest,
		"calendarUid":     n.CalendarUID,
		"versionTime":     versionStamp(versionTime),
	}
	// Absent rather than empty: a call booked with no title has none.
	if n.Title != "" {
		args["title"] = n.Title
	}
	if !n.BufferedStart.IsZero() {
		args["bufferedStart"], args["bufferedEnd"] = versionStamp(n.BufferedStart), versionStamp(n.BufferedEnd)
	}
	if n.PublicBooking != "" {
		args["publicBooking"] = n.PublicBooking
	}
	if n.CapacityGeneration > 0 {
		args["capacityGeneration"] = n.CapacityGeneration
	}
	if n.UsageReservedCents > 0 {
		args["usageReservedCents"] = n.UsageReservedCents
	}
	if n.UsageConfig != "" {
		args["usageConfig"], args["usageOperation"], args["usageDigest"], args["usageRequests"] = n.UsageConfig, n.UsageOperation, n.UsageDigest, n.UsageRequests
	}
	call, err := langparser.RenderCall("createCallsScheduledCall", args)
	return s.writeBooking(ctx, owner, siteAccount, absent(scheduledCallConcept, n.ID), "the booking", call, err)
}

// updateBooking writes the named fields of a booking, against the version it was read at.
// Times are passed as time.Time and stamped here.
func (s *Store) updateBooking(ctx context.Context, owner, siteAccount string, prior bookingRow, fields map[string]any, versionTime time.Time) error {
	args := map[string]any{"scheduledCallId": prior.ID, "versionTime": versionStamp(versionTime)}
	for name, value := range fields {
		if stamp, isTime := value.(time.Time); isTime {
			value = versionStamp(stamp)
		}
		args[name] = value
	}
	if fields["title"] != nil || fields["start"] != nil || fields["end"] != nil || fields["status"] == callrules.BookingCancelled {
		args["calendarPending"], args["calendarRetryAt"] = true, versionStamp(versionTime)
	}
	for _, field := range []string{"title", "status", "start", "end", "roomId"} {
		if _, changed := fields[field]; changed {
			args["historyPending"] = true
		}
	}
	call, err := langparser.RenderCall("updateCallsScheduledCall", args)
	return s.writeBooking(ctx, owner, siteAccount, at(scheduledCallConcept, prior.ID, prior.Version), "the booking", call, err)
}

// writeBooking is one of a site's booking writes, as the site's owner, under the fence it
// is handed.
func (s *Store) writeBooking(ctx context.Context, owner, siteAccount string, fence func(context.Context) (context.Context, error), what, call string, rendered error) error {
	owned, ok := bookingsAs(ctx, owner, siteAccount)
	if !ok {
		return errNoOwner
	}
	fenced, err := fence(owned)
	if err != nil {
		return err
	}
	return s.write(fenced, what, call, rendered)
}

// ---------------------------------------------------------------------------
// the deployable's public host
// ---------------------------------------------------------------------------

// publicHost is the host a deployable's links are built on: its live custom domain when it
// has one, the first by hostname of several, and otherwise its own hostname. The site is
// read as its owner and its custom domains as the cluster acting (the file note); both
// fresh, since the links handed out are the only copies there will be.
func (s *Store) publicHost(ctx context.Context, owner, siteAccount, siteID string) (string, error) {
	destinations, err := callrules.InstalledDestinations()
	if err != nil {
		return "", err
	}
	expected, destination := "", frontdoor.WebServing
	if destinations.Website != "" {
		switch siteID {
		case destinations.Sandbox:
			siteID, expected, destination = destinations.Website, destinations.SandboxHost, frontdoor.WebSandbox
		case destinations.Production:
			siteID, expected = destinations.Website, destinations.ProductionHost
		}
	}
	owned, ok := asOwner(ctx, owner, siteAccount)
	if !ok {
		return "", errNoOwner
	}
	call, err := langparser.RenderCall("siteById", map[string]any{"siteId": memql.BareShortId(siteID)})
	rows, err := s.read(memql.ContextWithRootsOnlyRead(memql.ContextWithFreshRead(owned)), "the deployable", call, err)
	if err != nil {
		return "", err
	}
	if len(rows) == 0 {
		return "", fmt.Errorf("%w: the deployable cannot be read as its owner", callrules.ErrNotFound)
	}
	own := linkHost(rowString(rows[0], "hostname"))
	call, err = langparser.RenderCall("customDomainsForSite", map[string]any{"siteId": memql.BareShortId(siteID)})
	domains, err := s.readAsCluster(ctx, "the deployable's custom domains", call, err)
	if err != nil {
		return "", err
	}
	var live []string
	for _, d := range domains {
		host := linkHost(rowString(d, "hostname"))
		if frontdoor.WebDestination(rowString(d, "destination")) == destination && rowString(d, "status") == liveDomain && host != "" && memql.BareShortId(rowString(d, "siteId")) == memql.BareShortId(siteID) {
			live = append(live, host)
		}
	}
	if expected != "" {
		canonical := own
		if destination == frontdoor.WebSandbox {
			canonical = frontdoor.StorefrontTestingHost(own)
		}
		if expected == canonical {
			return expected, nil
		}
		for _, h := range live {
			if h == expected {
				return expected, nil
			}
		}
		return "", fmt.Errorf("the configured %s hostname has no active binding", destination)
	}
	if len(live) > 0 {
		sort.Strings(live)
		return live[0], nil
	}
	if own == "" {
		return "", fmt.Errorf("calls: the deployable %s has no hostname to build its links on", siteID)
	}
	return own, nil
}

// linkHost is a stored hostname as a link carries it: trimmed, lowercase, and without the
// root's trailing dot.
func linkHost(hostname string) string {
	return strings.TrimSuffix(strings.ToLower(strings.TrimSpace(hostname)), ".")
}
