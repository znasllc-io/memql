package calls

import (
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"time"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
)

// capacity.go -- what the installation can carry at once, read from configuration.
//
// # Why configuration and not a measurement
//
// The capacity ledger (capacity_store.go) refuses a booking whose near-term window
// would hold more than the installation carries, and an instant start waits in line or is
// offered other times against it (capacity_open.go), so the limit must be a number an
// operator stands behind, not a reading that moves under a booking already promised.
// Three values make it, each from the place that already owns it:
//
//   - seats: the sum of the seats of every media server that is not removed, active or
//     DRAINING (MEMQL_CALLS_MEDIA_SEATS names the bootstrap server's). A drain for a
//     resize is temporary, and refusing every near-term booking while it lasts would
//     refuse what can be avoided; a removed server carries nothing, and an installation
//     with no server left has no media capacity, so near-term bookings stay refused
//     there (no call could be hosted). Only the ledger counts a draining server: placing
//     a live room still goes to active servers alone (service.go), unchanged.
//   - calls and a lower seat ceiling: only when commerce is on, the admission envelope's
//     MaxOpenCalls and MaxParticipants. The ledger is the only place they are enforced:
//     commerceCapacity decides money alone (commerce_admission.go), so a call over them
//     waits for its time or is offered another instead of being refused call_capacity.
//     Commerce off means no envelope: seats stand alone and calls are 0, which the rules
//     read as no limit on calls (callrules.Capacity).
//   - talk load: MEMQL_CALLS_TRANSCRIPTION_TALKERS, how many talkers the speech worker
//     can transcribe at once, in hundredths (EnvTranscriptionTalkers).
//
// Invariant: capacityOn reads the media servers fresh from the graph on every call and
// holds no copy, so a server added, drained or retired changes the answer at once on
// every replica. The talkers value is the one process-start value: it is read once by
// the plug-in factory (plugin.go), which runs on every node type, and a bad value refuses that node's boot rather than
// meaning "unlimited".
//
// Tests: capacity_test.go (parsing, the lower-of rule). capacityOn itself is the thin
// join of the store read to capacityFrom and is exercised with the ledger tests
// (capacity_booking_db_test.go, capacity_open_db_test.go: TestOpenCallLimitIsTheLedgers
// holds MaxOpenCalls and MaxParticipants to the ledger, a start over either waiting with
// the dimension named and never refused call_capacity).

// EnvTranscriptionTalkers is the speech worker's capacity: decimal talkers it can
// transcribe at once. Unset means none, so no transcribed call fits a ledger booking.
const EnvTranscriptionTalkers = "MEMQL_CALLS_TRANSCRIPTION_TALKERS"

// maxTranscriptionTalkers bounds the value well inside an int; no installation runs a
// million simultaneous talkers, and a typo past it should refuse rather than saturate.
const maxTranscriptionTalkers = 1000000

// TranscriptionTalkersFromEnv reads EnvTranscriptionTalkers as hundredths of a talker:
// "16.5" is 1650, "" is 0. It refuses a negative, a value with more than two decimals,
// and anything that is not a plain decimal number, naming the variable and never
// repeating a more than short value. A nil getenv reads the process environment.
func TranscriptionTalkersFromEnv(getenv func(string) string) (int, error) {
	if getenv == nil {
		getenv = os.Getenv
	}
	raw := strings.TrimSpace(getenv(EnvTranscriptionTalkers))
	if raw == "" {
		return 0, nil
	}
	bad := fmt.Errorf("calls: %s must be a non-negative number of talkers with at most two decimals, such as 16.5", EnvTranscriptionTalkers)
	whole, frac, _ := strings.Cut(raw, ".")
	if whole == "" || len(frac) > 2 || strings.Contains(raw, ".") && frac == "" {
		return 0, bad
	}
	for _, part := range []string{whole, frac} {
		for _, r := range part {
			if r < '0' || r > '9' {
				return 0, bad
			}
		}
	}
	w, err := strconv.Atoi(whole)
	if err != nil || w > maxTranscriptionTalkers {
		return 0, bad
	}
	hundredths := w * 100
	if frac != "" {
		f, _ := strconv.Atoi((frac + "0")[:2])
		hundredths += f
	}
	return hundredths, nil
}

// capacityFrom is the rule capacityOn applies, over values: seats and the talkers
// already summed and parsed, and the commerce envelope as configured.
func capacityFrom(seats, talkLoad int, commerce CommerceConfig) callrules.Capacity {
	c := callrules.Capacity{Seats: seats, TalkLoad: talkLoad}
	if commerce.enabled() {
		if commerce.MaxParticipants > 0 && commerce.MaxParticipants < c.Seats {
			c.Seats = commerce.MaxParticipants
		}
		c.Calls = commerce.MaxOpenCalls
	}
	return c
}

// capacityOn is what this installation carries now, as a decision for siteID sees it.
// A store failure is returned, never answered as zero capacity: a ledger decision that
// cannot read its limit must refuse to decide, not refuse everything.
//
// WHY IT TAKES A SITE. The commerce envelope is configured per site
// (commerceConfig: the sandbox destination runs mock, the production destination
// live, any other site has commerce off), while the media seats and the ledger's holds
// are one installation-wide pool. A decision for a site applies that site's envelope
// to the whole pool: every hold counts, and the envelope's limits apply only when the
// deciding site's commerce is on.
//
// NO DECISION ON AN INVALID ENVELOPE. When the site's commerce is on and its envelope
// refuses admission (an envelope that does not parse, the production destination without
// live mode, a missing MAX_OPEN_CALLS or MAX_PARTICIPANTS, a stale one), capacityOn
// returns the refusal admission(now) gives. capacityFrom would otherwise read the zero
// limits such an envelope carries as NO limit (Shortfall treats Calls = 0 as unlimited),
// so bookings would be judged against no call limit while every opening is refused
// admission_unavailable. A site with commerce off keeps the media seats alone (Ruling
// 20). Regression test: TestCapacityOnRefusesToDecideOnAnInvalidEnvelope.
func (s *Service) capacityOn(ctx context.Context, siteID string) (callrules.Capacity, error) {
	commerce := s.commerceConfig(siteID)
	if commerce.enabled() {
		if err := commerce.admission(s.now()); err != nil {
			return callrules.Capacity{}, err
		}
	}
	servers, err := s.store.MediaServersNotRemoved(ctx)
	if err != nil {
		return callrules.Capacity{}, err
	}
	seats := 0
	for _, server := range servers {
		seats += server.Seats
	}
	return capacityFrom(seats, s.talkLoad, commerce), nil
}

// capacityOrRefusal is capacityOn for the capacity report: an admission refusal (an envelope
// that does not parse, a stale one, a missing limit) is answered as the refusal's reason with
// the media seats and talkers alone, and only a store failure is an error. The report treats the
// refusal as data (capacity_notices.go, final review I3a) and never words limits from the
// seats-only capacity it returns here.
func (s *Service) capacityOrRefusal(ctx context.Context, siteID string) (callrules.Capacity, string, error) {
	commerce := s.commerceConfig(siteID)
	refused := ""
	if commerce.enabled() {
		if err := commerce.admission(s.now()); err != nil {
			refused = callrules.ReasonOf(err)
			if refused == "" {
				refused = "admission_unavailable"
			}
			commerce = CommerceConfig{}
		}
	}
	servers, err := s.store.MediaServersNotRemoved(ctx)
	if err != nil {
		return callrules.Capacity{}, "", err
	}
	seats := 0
	for _, server := range servers {
		seats += server.Seats
	}
	return capacityFrom(seats, s.talkLoad, commerce), refused, nil
}

// ---------------------------------------------------------------------------
// reservations in booking and moving (design 2026-11-30-calls-capacity.md,
// "The reservation ledger", E4)
// ---------------------------------------------------------------------------

// alternativeStep, alternativeSpan and alternativeLimit are how a refused booking is
// offered other times: tried every 15 minutes, for up to 14 days after the time asked
// for, at most three of them (design, "Answers instead of bare refusals").
const (
	alternativeStep  = 15 * time.Minute
	alternativeSpan  = 14 * 24 * time.Hour
	alternativeLimit = 3
)

// reserveBooking is a booking's capacity decision and its hold, for the generation of
// the hold the caller names in b.CapacityGeneration (a first booking's is 0; a move's
// is the booking's current one plus one). The caller holds the decision's gate set,
// which includes commerceGlobalGate, and calls this AFTER every other check passed and
// BEFORE it writes the booking row: the hold before the row it covers, so a crash
// leaves a hold that the reconcile pass expires, never a row that holds nothing.
//
// WHY ONLY THE NEAR TERM IS CHECKED. The owner decided to reserve freely: a start
// before now + the site's near-term window (callrules.InNearTerm, strictly before)
// must fit under every capacity dimension, and any later start is always accepted. Its
// hold is written either way, so a later reservation inside the window sees it and the
// reconcile and warning passes can count what is promised. A live call is never cut:
// nothing here touches a room.
//
// A MOVE NEVER COLLIDES WITH ITSELF. The holds read for the check leave out every hold
// of this booking (any generation), so a move into a window that overlaps its old one
// does not count the old hold against it; a move from beyond the near term into a full
// near-term time is refused like a new booking. The previous generation's hold is
// removed by the caller after the row is written (releaseBooking).
//
// WHAT A REFUSAL OFFERS (bookingAlternatives). A booking's hold opens
// ScheduledCallOpensEarly before its start (BookingHoldWindow), so alternatives are
// searched over HOLD windows and the early minutes are added back to each result: a
// candidate that would run its early minutes into a neighbour's hold is never offered.
// When talk load alone is short and the call is transcribed, the first alternative is the
// same time without transcription, if that fits. The search reads only holds; it does not
// look at the key's own bookings or its calendar, which the caller's other checks already
// passed for the requested time.
//
// THE ALTERNATIVES ARE JUDGED OVER EVERY HOLD THEY CAN MEET (Ruling 27). The decision
// reads only the holds over the asked window, but a hold that misses that window can
// still fill a later time the search would offer, and a refusal that offered it would
// send the person round to a booking this same check then refuses. So a refusal reads the
// holds again over the whole search: from the asked hold window's start to the last
// candidate's end (alternativeSpan past it, plus the call's hold length). One more index
// range read, on a refusal only; the decision stays on the asked window, which the wide
// read could not change. A wide read that fails fails the booking, as the narrow one does:
// an answer is never built on a ledger that could not be read. Regression test:
// TestAlternativesSkipATimeAHoldOutsideTheAskedWindowFills.
//
// The hold is written with a deterministic id, so a retried booking is the same row.
func (s *Service) reserveBooking(ctx context.Context, b bookingRow, demand callrules.Load, now time.Time, policy callrules.Policy) (holdRow, error) {
	window := callrules.BookingHoldWindow(b.Start, b.End)
	hold := holdRow{
		HoldID: bookingHoldID(b.ID, b.CapacityGeneration), Pool: mediaPool, SiteID: b.SiteID, Kind: "booking",
		SourceID: b.ID, Generation: b.CapacityGeneration, Window: window, Load: demand,
	}
	if callrules.InNearTerm(now, b.Start, policy.CapacityNearTerm) {
		fresh := memql.ContextWithFreshRead(ctx)
		capacity, err := s.capacityOn(fresh, b.SiteID)
		if err != nil {
			return holdRow{}, err
		}
		rows, err := s.store.holdsOverlapping(ctx, mediaPool, window)
		if err != nil {
			return holdRow{}, err
		}
		if dim, fits := callrules.Shortfall(holdsExcept(rows, b.ID), window, demand, capacity); !fits {
			s.noteCapacityEvent(ctx, eventBookingRefused, string(dim), b.SiteID, now)
			wide, err := s.store.holdsOverlapping(ctx, mediaPool, callrules.Interval{
				Start: window.Start, End: window.Start.Add(alternativeSpan + window.End.Sub(window.Start)),
			})
			if err != nil {
				return holdRow{}, err
			}
			return holdRow{}, bookingCapacityRefusal(dim, holdsExcept(wide, b.ID), b, demand, capacity, now, policy)
		}
	}
	if err := s.store.putHold(ctx, hold); err != nil {
		return holdRow{}, err
	}
	return hold, nil
}

// slotsThatFit is the booking page's slot list with the near-term slots that would land in
// a full time left out, so a visitor is offered what reserveBooking would accept.
//
// WHY THE SAME RULE, AND ONLY THE NEAR TERM. A slot is judged exactly as reserveBooking
// judges a booking of it: over its HOLD window (BookingHoldWindow, which opens
// ScheduledCallOpensEarly before the start, so a slot whose first minutes run into a full
// time is left out), against capacityOn the page's site, for starts strictly before
// now + the near-term window. Later slots are listed whenever the host is free: capacity
// planning, not refusal, governs them (owner decision 8, reserve freely).
//
// ONE READ. The holds are read once for the span from the first near-term slot's hold
// window to the last one's end and each slot is decided in memory; a read per slot would
// be a query per candidate time on a public, unauthenticated route. A hold of the booking
// being moved (except, the managed booking's id; empty for a new one) is left out, as a
// move leaves out its own holds.
//
// WHY NO GATES. This is a read that decides nothing: a slot listed here is checked again,
// under the decision's gates, by the booking or move that takes it, and a list that is a
// moment stale can only offer a time that is then refused as slot_unavailable. A store or
// capacity read failure is the request's failure, never an empty list: "no slots" would
// tell a visitor the host is closed when the truth is that this node could not look.
//
// Regression tests: booking_page_db_test.go (TestSlotsInTheNearTermSkipFullTimes and its
// neighbours).
func (s *Service) slotsThatFit(ctx context.Context, siteID, except string, now time.Time, slots []time.Time, minutes int, demand callrules.Load, policy callrules.Policy) ([]time.Time, error) {
	length := time.Duration(minutes) * time.Minute
	var span callrules.Interval
	for _, start := range slots {
		if !callrules.InNearTerm(now, start, policy.CapacityNearTerm) {
			continue
		}
		w := callrules.BookingHoldWindow(start, start.Add(length))
		if span.End.IsZero() || w.Start.Before(span.Start) {
			span.Start = w.Start
		}
		if w.End.After(span.End) {
			span.End = w.End
		}
	}
	if span.End.IsZero() {
		return slots, nil
	}
	capacity, err := s.capacityOn(memql.ContextWithFreshRead(ctx), siteID)
	if err != nil {
		return nil, err
	}
	rows, err := s.store.holdsOverlapping(ctx, mediaPool, span)
	if err != nil {
		return nil, err
	}
	holds := holdsExcept(rows, except)
	fits := make([]time.Time, 0, len(slots))
	for _, start := range slots {
		if callrules.InNearTerm(now, start, policy.CapacityNearTerm) {
			if _, ok := callrules.Shortfall(holds, callrules.BookingHoldWindow(start, start.Add(length)), demand, capacity); !ok {
				continue
			}
		}
		fits = append(fits, start)
	}
	return fits, nil
}

// holdsExcept is rows as the rules read them, without the holds of the booking except
// (every generation; "" leaves none out): a booking or a move is never judged against its
// own holds.
func holdsExcept(rows []holdRow, except string) []callrules.Hold {
	holds := make([]callrules.Hold, 0, len(rows))
	for _, r := range rows {
		if except != "" && r.Kind == "booking" && r.SourceID == except {
			continue
		}
		holds = append(holds, callrules.Hold{ID: r.HoldID, Window: r.Window, Load: r.Load, Overrun: r.Overrun})
	}
	return holds
}

// bookingCapacityRefusal is the capacity_full answer for a booking: the short
// dimension and up to three other times the same call would fit (reserveBooking), judged
// over holds, which hold every hold the search can meet.
func bookingCapacityRefusal(dim callrules.Dimension, holds []callrules.Hold, b bookingRow, demand callrules.Load, capacity callrules.Capacity, now time.Time, policy callrules.Policy) error {
	return &callrules.Refusal{
		Class: callrules.ErrConflict, Reason: callrules.ReasonCapacityFull, Resource: string(dim),
		Detail:       "the time asked for is full: " + string(dim) + " would run out",
		Alternatives: bookingAlternatives(dim, holds, b.Start, b.End, callrules.BookingHoldWindow(b.Start, b.End), demand, capacity, now, policy),
	}
}

// bookingAlternatives is up to three other times a call from start to end, of demand, can
// be booked beside holds (reserveBooking's note): searched in 15-minute steps over its
// HOLD window, which opens ScheduledCallOpensEarly before its start, for up to 14 days and
// never past the deployable's horizon (a time the horizon would refuse is never offered),
// each with its early minutes added back. When talk load alone is short and the call is
// transcribed, the first is the same time without transcription, when that fits over
// asked: the window the call would hold at start, which is its hold window for a booking
// and [start, end) for a call opened now (openingAlternatives). holds must hold every hold
// that can overlap a candidate: the caller reads the whole search span.
func bookingAlternatives(dim callrules.Dimension, holds []callrules.Hold, start, end time.Time, asked callrules.Interval, demand callrules.Load, capacity callrules.Capacity, now time.Time, policy callrules.Policy) []callrules.Alternative {
	minutes := int(end.Sub(start) / time.Minute)
	transcribed := demand.TalkLoad > 0
	var out []callrules.Alternative
	if dim == callrules.DimTalkLoad && transcribed {
		plain := demand
		plain.TalkLoad = 0
		if _, fits := callrules.Shortfall(holds, asked, plain, capacity); fits {
			out = append(out, callrules.Alternative{StartsAt: start, Minutes: minutes})
		}
	}
	// Never offer a time the horizon would refuse: the search stops where it ends.
	span := alternativeSpan
	if policy.ScheduleHorizon > 0 {
		span = min(span, now.Add(policy.ScheduleHorizon).Sub(start))
	}
	if room := alternativeLimit - len(out); room > 0 && span > 0 {
		window := callrules.BookingHoldWindow(start, end)
		holdMinutes := int(window.End.Sub(window.Start) / time.Minute)
		for _, t := range callrules.NextFits(holds, window.Start, holdMinutes, demand, capacity, alternativeStep, span, room) {
			out = append(out, callrules.Alternative{
				StartsAt: t.Add(callrules.ScheduledCallOpensEarly), Minutes: minutes, Transcription: transcribed,
			})
		}
	}
	return out
}

// releaseBooking removes the hold of the booking's current generation, AFTER the
// booking row says it is cancelled, ended or moved on. A hold already gone is not an
// error. The caller decides whether a failure matters: a hold left behind over-counts
// until the reconcile pass deletes it (a source that is cancelled, ended or of another
// generation, once it is two minutes old), and never under-counts.
func (s *Service) releaseBooking(ctx context.Context, b bookingRow) error {
	return s.store.deleteHold(ctx, bookingHoldID(b.ID, b.CapacityGeneration))
}

// releaseBookingQuietly is releaseBooking for a caller whose own work already
// succeeded: a failure is logged, and the reconcile pass is the backstop. Returning it
// would tell a person their cancel failed when it had not.
func (s *Service) releaseBookingQuietly(ctx context.Context, b bookingRow) {
	if err := s.releaseBooking(ctx, b); err != nil {
		s.logger.Warn("calls: a booking's capacity hold was not removed; the reconcile pass will",
			"booking", b.ID, "generation", b.CapacityGeneration, "err", err)
	}
}

// The capacity events the notices count (capacity_notices.go), by kind.
const (
	eventBookingRefused = "booking_refused"
	// eventStartRefused is an instant start turned away at once: capacity_full (a call larger
	// than the installation, or an agent's watch with nothing free) or capacity_reserved (it
	// fits now only for a shorter time). Recorded once per opening attempt, in service.go, and
	// never by a waiting opener's poll, so a repeated poll is not a new refusal.
	eventStartRefused = "start_refused"
)

// noteCapacityEvent counts a refusal or warning for reports. It never fails the
// decision it describes.
func (s *Service) noteCapacityEvent(ctx context.Context, kind, dimension, siteID string, at time.Time) {
	if err := s.store.recordCapacityEvent(ctx, kind, dimension, siteID, at); err != nil {
		s.logger.Warn("calls: a capacity event was not recorded", "kind", kind, "err", err)
	}
}
