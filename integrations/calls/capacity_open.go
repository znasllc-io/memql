package calls

import (
	"context"
	"maps"
	"slices"
	"time"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
)

// capacity_open.go -- a new call's opening against the capacity ledger (design
// 2026-11-30-calls-capacity.md, "Instant starts wait in line"; plan task E7).
//
// # What a call holds
//
// Every opening holds [now, now + its length) for its load (openingShape): a configured
// call its configuration's seats, one call and its talk load (callrules.ConfiguredLoad)
// for its configured minutes; a call with no configuration the deployable's room as its
// funding allows it (callrules.UnconfiguredLoad over fundedPolicy), for its booking's
// length when it is a booked call's, the preview's 180 minutes for a usage preview, and
// otherwise a day (openEndedMinutes): it has no end of its own, and the hold repair is to
// keep the hold of an open-ended room ahead of it while the room is open (repairHolds,
// capacity_reconcile.go: it extends the hold to a day ahead once under half a day is left, so
// a call open for three days still counts; TestRepairExtendsAnOpenEndedHold).
// A private room's visit is a configured call, so it holds its ParticipantLimit seats and
// one call for the visit's minutes.
//
// # A booked call always opens
//
// Its booking held its time since it was made (capacity.go reserveBooking), so whatever
// took the pool past capacity since -- a lowered media server, another booked call opened
// late -- is no reason to refuse the call its booking promised. Its room's hold replaces
// the booking's: written before the room row (openRoom), the booking's removed after the
// booking row says it started (releaseBookingQuietly). A call opened late still runs its
// whole length from its opening, so its hold may reach past its booked end; when that part
// does not fit beside the other holds, the hold is written anyway and marked overrun, and
// an "overrun" capacity event is counted for the dimension that was short. A booked call
// is still refused for money or admission, by the checks before this one.
//
// # An instant start: four answers
//
//   - A call larger than the whole pool (Shortfall beside no hold) is refused capacity_full
//     naming the dimension. No wait would let it in, so it is not queued. When talk load
//     alone is short and the call is transcribed, the same call without transcription, now,
//     is offered.
//   - A call whose whole window fits beside the holds and the claims of the openers ahead
//     of it (below) writes its hold before its room row and is decided as before.
//   - A call that fits now for some allowed length (callrules.LongestFitNow over the
//     lengths a call may be configured to, 10 minutes or a multiple of 15) but not for its
//     own is refused capacity_reserved: what would run out, FitsNowMinutes, the next times
//     the full call can be booked (bookingCapacityRefusal, its hold opening ten minutes
//     early), and RetryAfter. Nothing is opened or held. A private visit cannot be booked
//     and its length is its saved room's, so it is offered the next times the whole visit
//     fits if it is started then, and no shorter call. A call with no configured length is
//     offered no times, RetryAfter alone (below, Ruling 31).
//   - A call with nothing free for even ten minutes opens its room with NO hold, marked
//     capacityWaiting, and its opener waits in the capacity line (queue, reason
//     "capacity", Resource naming what is short, Alternatives the next times the whole
//     call fits: below); a "start_waited" capacity event is counted once, at the opening,
//     never on a poll. An agent's camera watch is the
//     exception: it has nobody to wait, so it is refused capacity_full with RetryAfter, and
//     opens nothing, so no closed visit is left behind and no money is set aside (the
//     agent's delegated operation was reserved before, as for every agent start, and is
//     kept for a retry of the same operation).
//
// # The capacity line
//
// The openers waiting for capacity are the line, in the media server's queue order
// (callrules.OrderQueue over the held entries; serverLoad.capacityLine). A waiting opener
// is admitted on its OWN poll (Queue, or an agent's re-join) when it is first among the
// waiters whose whole window fits and its media server can seat it: each opener ahead whose
// whole window fits now claims it (claimsAhead), the poller's window must fit beside the
// holds and those claims, and the server's line must have a seat for the opener were the
// call admitted now (serverLoad.seatsOpener). So an opener too big to fit now does not block
// a smaller one behind it, and one behind cannot take what an opener ahead would get on its
// next poll. A new start stands behind the whole line. Only the opener's own seat (the
// room's HostSeatID: every instant start seats its opener as its host) takes the turn; the
// call's other waiters -- a guest by link, a guest by a private room's code, an approved
// agent -- wait with it (openerWaitAnswer, no Resource and no alternatives), and come in by
// their own polls once the opener is admitted.
//
// An opener whose window fits the ledger while its media server has no seat for it stays
// waiting with nothing written -- no hold, no admission, no deadline -- and is told seats are
// short and to ask again in 30 seconds (capacityTurn, Ruling 28): its time starts when it is
// in, as the waiting screen promises, never while it waits in the server's line.
//
// The admission writes the hold [admitted, admitted + length) and then the room
// (capacityWaiting false, capacityAdmittedAt), so a crash between leaves a hold that
// over-counts until the hold repair finds the room still waiting and removes the hold once it
// is two minutes old (repairHolds, capacity_reconcile.go; TestAuditLeavesAWaitingCallWithoutAHold),
// never an admitted call with no hold.
//
// # What a waiting opener is offered
//
// The opener's own answer, at the opening and on every poll of its own, carries up to three
// next times its whole call fits (Alternatives; waitAlternatives, Ruling 29), searched as an
// opening's refusal searches them (openingAlternatives): 15-minute steps over 14 days, never
// past the deployable's horizon, beside every hold the search can meet and the claims of the
// openers ahead of it. A call that can be booked is offered the times it can be booked, its
// hold opening ten minutes early, and, short of talk load alone, first the same call now
// without transcription; a private visit is offered the times its whole visit fits if it is
// started then. The holds are read once the decision's gates are released, so the offer can
// be a moment stale (a booking made from it is judged again), and a read that fails omits
// the offer, never the answer. Nobody else's answer carries one, and neither does an opener
// the ledger has room for that waits only for a media seat: the ledger would offer now.
//
// A CALL WITH NO CONFIGURED LENGTH IS OFFERED NO TIMES (Ruling 31), on its capacity_reserved
// refusal and on its waiting answer, which carry RetryAfter alone. The length it holds is not
// one its host chose: an open-ended call holds a day, past the longest call a deployable lets
// anybody book (maxScheduledMinutes, 480 minutes by default), and a usage preview holds its
// grant's 180 minutes. Times to book it at would name a call nobody asked for and the
// booking would refuse. holdOpening and capacityTurn build no offer for it (a room with no
// UsageConfig is one), and its refusal carries no Alternatives.
//
// # Starting without transcription while waiting
//
// A transcribed call that waits for talk load alone (Shortfall asks seats, then calls, then
// talk load, so its seats and its call fit) starts without transcription in place (Ruling
// 30): its opener makes the host control stop_transcription while it waits (host.go's one
// exception), which writes the call's transcript state stopped under the room's gate
// (transcript_capture.go). A waiting call holds nothing to lower, so the ledger reads the
// state instead: a waiting call's shape has no talk load once its transcript is stopped
// (waitingShape, in capacityTurn and claimsAhead), and the opener's next poll is judged, and
// its hold written, without it. It stays the same call: the guests waiting in it stay in
// line with it, nothing of its money changes, and a later join asks for no transcript
// agreement. The wait's offer is searched from the same shape, so the offer of the call now
// without transcription is gone from the next answer. Regression tests:
// TestStartingAWaitingCallWithoutTranscription and
// TestOnlyTheOpenerStopsAWaitingCallsTranscription.
//
// # When to ask again
//
// A waiting opener is told the time until its whole window first fits beside what is held
// (firstWholeFit: now, or the end of a hold, since the load only falls when a hold ends; so
// an exact time, not the 15-minute grid of the booking alternatives), never under 30
// seconds (capacityRetryFloor) and never over half the place's lifetime
// (capacityWaitCeiling): a waiter who asks when told keeps its place in line, and a place
// that lapses makes the call look abandoned (roomView.stillWaiting) to the empty-room rule
// and the host-left countdown. A deployable may set QueueEntryTTL as low as 10 seconds, so
// every entry of a waiting call lives at least 60 seconds (queueEntryLifetime): an opener's
// shortest answer, 30 seconds, then still keeps it. An opener waiting only for a media seat
// is told 30 seconds. The call's other waiters are told 30 seconds, or half the deployable's
// QueueEntryTTL when that is shorter (openerWaitAnswer): once the opener is admitted their
// entries live QueueEntryTTL again, and a waiter told 30 seconds would find its place lapsed
// on its first poll after the admission. A refusal's RetryAfter is the time until the whole
// call first fits over the 14 days alternatives are searched in (14 days when nothing fits
// there), at least 30 seconds.
//
// # A call's time starts at its admission
//
// A waiting call's funding deadline does not run (roomRow.deadlineWaits: fundingRoomAllowed
// and reconcileFunding skip it) and is re-set to admitted + its length when it is admitted;
// every other limit pinned to a call's start counts from roomRow.callStart.
//
// # Gates and order
//
// Every ledger decision holds commerceGlobalGate, the gate every booking decision holds
// (reserveBooking), so two decisions never both take the last of the pool. An opening
// decides inside openRoom under the opening's whole set (startGated, openGated). A waiting
// opener's poll adds capacityGates (the payer's account and key gates and commerceGlobalGate)
// to the room's and server's in ONE s.gates call (pollGated, joinGated); the call's other
// waiters decide nothing about the ledger and take no more than before. The ledger decision
// in openRoom comes after the private seat rule (privateOpeningAllowed), so a stranger
// naming somebody's private room on a full installation is told nothing more and writes,
// holds and counts nothing. Holds are read with direct SQL (capacity_store.go) and rooms
// with memql.ContextWithFreshRead. A capacityOn refusal or a ledger read failure fails the
// decision; it is never read as an empty ledger. A waiting opener's stop of its transcription
// takes the room's gate alone, as a running call's does: the opener's poll holds that gate
// too, so it reads the stop or comes before it, and another opener's poll, reading the
// state outside that gate for its claims (claimsAhead), sees the talk load counted or
// dropped; a stop only lowers a load, so the race can only count too much.
//
// Known limits: the capacity line is per media server, which is the ledger's one pool while
// an installation runs one; a waiter's shape uses its deployable's policy as it is at the
// admission, not at the opening; an opener held for a media seat keeps its place in the
// capacity line but not in the media server's line, so a later arrival on the server can
// take the seat that frees first; a host who comes back to a waiting call on another
// session waits with the guests, and the call is left to its countdown if its opener's
// session is gone, and only the opener can stop the call's transcription while it waits (a
// host by the host link waiting with it cannot until the call is admitted); RetryAfter
// assumes every call runs to its limit.
//
// Regression tests (capacity_open_db_test.go): TestUnconfiguredRoomHoldsOpenEnded,
// TestEndingACallReleasesItsHold, TestStopTranscriptionFreesTalkLoad,
// TestInstantStartThatFitsHolds, TestInstantStartWaitsWhenNothingFitsNow,
// TestWaitingStartIsAdmittedWhenACallEndsAndItsTimeStartsThen,
// TestInstantStartIntoReservedTimeOffersAShorterCall, TestBookedCallOpensEvenWhenFull,
// TestLateBookedCallHoldsItsOverrun, TestLoweredCapacityKeepsRunningCalls,
// TestAStrangerNamingAPrivateRoomOnAFullInstallationLearnsNothing,
// TestNobodyEntersACallWhoseOpenerWaitsForCapacity,
// TestConfiguredAndPrivateStartsWaitingForCapacityAnswerTheResource,
// TestADayLongCallAdmittedAfterAWaitRunsItsWholeLength,
// TestAgentWatchOpeningOnAFullInstallationLeavesNoClosedVisitBehind,
// TestOpenCallLimitIsTheLedgers, TestAWaitingOpenerIsAdmittedOnlyWhenItsMediaServerSeatsIt,
// TestAWaitingOpenerIsOfferedTheNextTimesItsWholeCallFits,
// TestAGuestOfAWaitingCallAsksAgainWithinHalfItsPlacesLifetime,
// TestStartingAWaitingCallWithoutTranscription (the calls.md cue for a call waiting on talk
// load alone), TestOnlyTheOpenerStopsAWaitingCallsTranscription and
// TestACallWithNoConfiguredLengthIsOfferedNoTimes; codeGuestPassesLock:
// TestACodeGuestBehindAFullMediaServerWaitsInLineNotAtTheLock (private_code_db_test.go).

const (
	// capacityReason is the queue reason of a capacity wait: DecideJoin's own for a full
	// media server (component/calls admit.go). An opener's answer adds the ledger's
	// Resource, which is what tells the two apart.
	capacityReason = "capacity"
	// capacityRetryFloor is the shortest RetryAfter an opener's capacity answer carries, and
	// what an opener waiting only for a media seat is told. The call's other waiters may be
	// told less (openerWaitAnswer), never more.
	capacityRetryFloor = 30 * time.Second
	// openEndedMinutes is how long a call with no end of its own holds from its opening:
	// a day, the longest configured call.
	openEndedMinutes = 1440
)

// capacityWaitCeiling is the longest a waiting opener is told to wait before it asks
// again: half its place's lifetime (queueEntryLifetime), so an opener who asks when told
// keeps its place in line.
func capacityWaitCeiling(policy callrules.Policy) time.Duration {
	return max(capacityRetryFloor, policy.QueueEntryTTL/2)
}

// queueEntryLifetime is how long a queue entry of room lives without a poll: its
// deployable's QueueEntryTTL, and at least twice capacityRetryFloor while the room waits
// for capacity, since an opener's capacity answer says to ask again in 30 seconds or more
// (the call's other waiters are told no more than that).
func queueEntryLifetime(room roomRow, ttl time.Duration) time.Duration {
	if room.CapacityWaiting {
		return max(ttl, 2*capacityRetryFloor)
	}
	return ttl
}

// deadlineWaits reports whether the room's funding deadline is not running yet: the room
// waits for capacity, and its funding counts from its call's start, as both funding modes
// a room may open with do (a usage preview or a configured call; fundingRoomAllowed admits
// no other, a pass included).
func (r roomRow) deadlineWaits() bool {
	return r.CapacityWaiting && (r.FundingMode == usagePreviewMode || r.FundingMode == usageMeteredMode)
}

// openingShape is what a call holds once it is admitted: its load, for minutes from the
// moment it is.
type openingShape struct {
	load    callrules.Load
	minutes int
}

// window is the span the call holds when admitted at at.
func (sh openingShape) window(at time.Time) callrules.Interval {
	return callrules.Interval{Start: at, End: at.Add(time.Duration(sh.minutes) * time.Minute)}
}

// shapeOf is an opening's shape. policy is the deployable's policy as funding applies it
// (fundedPolicy), which openRoom has already done.
//
// A PRIVATE CALL CARRIES NO TALK LOAD (Ruling 23). It is never processed (processingRoomEligible
// keeps it out of the worker's rooms), so reserving transcription for it would hold speech
// capacity nothing can use. Today a private visit is opened unconfigured, which carries none;
// the guard makes that a rule of the shape and not an accident of how visits are opened
// (TestAPrivateCallCarriesNoTalkLoad).
func shapeOf(o roomOpening, policy callrules.Policy, funding roomFunding) openingShape {
	if o.configuration != nil {
		sh := openingShape{load: callrules.ConfiguredLoad(*o.configuration), minutes: o.configuration.DurationMinutes}
		if o.privateRoomID != "" {
			sh.load.TalkLoad = 0
		}
		return sh
	}
	sh := openingShape{load: callrules.UnconfiguredLoad(policy), minutes: openEndedMinutes}
	switch {
	case o.booking != nil:
		if m := int(o.booking.End.Sub(o.booking.Start) / time.Minute); m >= 1 && m <= openEndedMinutes {
			sh.minutes = m
		}
	case funding.FundingMode == usagePreviewMode:
		sh.minutes = int(usagePreviewDuration / time.Minute)
	}
	return sh
}

// shapeOfRoom is a waiting room's shape, as shapeOf decided it at its opening: a room
// that waits is never a booked call's, so only its configuration and its funding say.
func shapeOfRoom(room roomRow, policy callrules.Policy) (openingShape, error) {
	if room.UsageConfig != "" {
		c, err := decodeUsageConfig(room.UsageConfig)
		if err != nil {
			return openingShape{}, err
		}
		sh := openingShape{load: callrules.ConfiguredLoad(c), minutes: c.DurationMinutes}
		if room.private() {
			sh.load.TalkLoad = 0 // Ruling 23: see shapeOf
		}
		return sh, nil
	}
	sh := openingShape{load: callrules.UnconfiguredLoad(fundedPolicy(policy, room.roomFunding)), minutes: openEndedMinutes}
	if room.FundingMode == usagePreviewMode {
		sh.minutes = int(usagePreviewDuration / time.Minute)
	}
	return sh, nil
}

// waitingShape is a waiting room's shape as the ledger judges it now: shapeOfRoom, with no
// talk load once its transcript is stopped (Ruling 30). The opener of a waiting call may
// stop its transcription (host.go's one exception; transcript_capture.go), which writes the
// stopped state under the room's gate and lowers no hold, since a waiting call holds none;
// so a waiting call's shape asks the state, as a running call's lowered hold answers for it.
// A stop is never undone, so a state read stopped stays stopped. Only a configuration that
// carries talk load is asked, one read per transcribed waiting call. A state that cannot be
// read fails the shape, as a configuration that cannot be read does.
func (s *Service) waitingShape(ctx context.Context, room roomRow, policy callrules.Policy) (openingShape, error) {
	sh, err := shapeOfRoom(room, policy)
	if err != nil || sh.load.TalkLoad == 0 {
		return sh, err
	}
	t, err := s.store.transcriptState(ctx, room.OwnerUserID, room.AccountID, room.ID)
	if err != nil {
		return openingShape{}, err
	}
	if t != nil && t.Status == "stopped" {
		sh.load.TalkLoad = 0
	}
	return sh, nil
}

// capacityLine is the calls on this media server whose openers wait for capacity, in the
// order they wait: the waiting entries of their opening seats, among the entries the queue
// split held (serverLoad.queue), in the server's queue order. A call whose opener's place
// lapsed is not in it until the opener asks again, at the back.
func (l serverLoad) capacityLine(held []callrules.QueueEntry) []string {
	rows := make(map[string]queueEntryRow, len(l.entries))
	for _, entry := range l.entries {
		rows[entry.ID] = entry
	}
	var line []string
	seen := map[string]bool{}
	for _, entry := range callrules.OrderQueue(held) {
		row := rows[entry.ID]
		room, ok := l.rooms[row.RoomID]
		if !ok || !room.CapacityWaiting || room.HostSeatID == "" || row.SeatID != room.HostSeatID || seen[room.ID] {
			continue
		}
		seen[room.ID] = true
		line = append(line, room.ID)
	}
	return line
}

// standingHolds is the ledger's holds over w as a decision for roomID sees them: without
// the room's own hold (a retried configured start's room is its operation, so a hold an
// earlier attempt wrote before failing is its own) and, for a booked call, without its
// booking's holds of any generation, which its room's replaces.
func (s *Service) standingHolds(ctx context.Context, roomID, bookingID string, w callrules.Interval) ([]callrules.Hold, error) {
	rows, err := s.store.holdsOverlapping(ctx, mediaPool, w)
	if err != nil {
		return nil, err
	}
	own := roomHoldID(roomID)
	holds := make([]callrules.Hold, 0, len(rows))
	for _, r := range rows {
		if r.HoldID == own || bookingID != "" && r.Kind == "booking" && r.SourceID == bookingID {
			continue
		}
		holds = append(holds, callrules.Hold{ID: r.HoldID, Window: r.Window, Load: r.Load, Overrun: r.Overrun})
	}
	return holds, nil
}

// claimsAhead is what the openers ahead in the line would take if each were admitted at
// now, in line order: an opener whose whole window fits beside the holds and the claims
// before it claims that window; one that does not fit claims nothing, so it holds up
// nobody behind it. Each opener's shape is read under its own deployable's policy, without
// its talk load once its opener stopped its transcription (waitingShape). A room whose
// configuration or transcript state cannot be read claims nothing: its own turn fails the
// same way.
func (s *Service) claimsAhead(ctx context.Context, load serverLoad, ahead []string, holds []callrules.Hold, capacity callrules.Capacity, now time.Time) ([]callrules.Hold, error) {
	var claims []callrules.Hold
	policies := map[string]callrules.Policy{}
	for _, roomID := range ahead {
		room := load.rooms[roomID]
		policy, ok := policies[room.SiteID]
		if !ok {
			var err error
			if policy, err = s.store.PolicyFor(ctx, room.OwnerUserID, room.AccountID, room.SiteID); err != nil {
				return nil, err
			}
			policies[room.SiteID] = policy
		}
		sh, err := s.waitingShape(ctx, room, policy)
		if err != nil {
			continue
		}
		w := sh.window(now)
		beside := append(slices.Clip(holds), claims...)
		if _, fits := callrules.Shortfall(beside, w, sh.load, capacity); fits {
			claims = append(claims, callrules.Hold{ID: roomHoldID(roomID), Window: w, Load: sh.load})
		}
	}
	return claims, nil
}

// firstWholeFit is the first moment in [from, until] at which a call of shape sh fits
// beside holds: from itself, or the end of a hold, since what is held only falls when a
// hold ends. The caller read every hold that can overlap a window starting by until.
func firstWholeFit(holds []callrules.Hold, from, until time.Time, sh openingShape, c callrules.Capacity) (time.Time, bool) {
	candidates := []time.Time{from}
	for _, h := range holds {
		if h.Window.End.After(from) && !h.Window.End.After(until) {
			candidates = append(candidates, h.Window.End)
		}
	}
	slices.SortFunc(candidates, func(a, b time.Time) int { return a.Compare(b) })
	for _, t := range candidates {
		if _, fits := callrules.Shortfall(holds, sh.window(t), sh.load, c); fits {
			return t, true
		}
	}
	return time.Time{}, false
}

// retryAfterFit is RetryAfter for a call that fits again at the moment firstWholeFit found
// (ok), or fallback when it found none: never under capacityRetryFloor.
func retryAfterFit(at time.Time, ok bool, now time.Time, fallback time.Duration) time.Duration {
	if !ok {
		return max(fallback, capacityRetryFloor)
	}
	return max(at.Sub(now), capacityRetryFloor)
}

// shorterLengths is every length a call may be configured to (callrules
// ValidCallConfiguration: ten minutes, or a multiple of 15) shorter than minutes.
func shorterLengths(minutes int) []int {
	var out []int
	if minutes > 10 {
		out = append(out, 10)
	}
	for m := 15; m < minutes; m += 15 {
		out = append(out, m)
	}
	return out
}

// openingDecision is the ledger's answer to an opening: the hold to write before the room
// row (nil when the opener waits), the dimension a booked call's hold ran past capacity in
// (overrun, "" for none), or the opener's wait.
type openingDecision struct {
	hold    *holdRow
	overrun callrules.Dimension
	wait    *capacityWait
}

// capacityWait is a waiting opener's place in the capacity line: what is short, its place
// counted from one, when to ask again, and what its alternatives are searched from (offer,
// nil for none; waitAlternatives).
type capacityWait struct {
	resource   callrules.Dimension
	position   int
	retryAfter time.Duration
	offer      *waitOffer
}

// waitOffer is a waiting opener's decision as its alternatives need it (Ruling 29): the
// call's shape and whether it is a private visit, the capacity and the claims of the
// openers ahead of it (claimsAhead) it was judged against, the deployable's policy (its
// horizon), and the moment it was decided at.
type waitOffer struct {
	roomID     string
	private    bool
	sh         openingShape
	capacity   callrules.Capacity
	claims     []callrules.Hold
	policy     callrules.Policy
	start, now time.Time
}

// answer is the opener's reply while it waits. Its alternatives are added once the gates
// are released (waitAlternatives).
func (w capacityWait) answer() callrules.JoinResult {
	return callrules.JoinResult{Outcome: callrules.OutcomeQueue, Reason: capacityReason, Position: w.position, RetryAfter: w.retryAfter, Resource: string(w.resource)}
}

// openerWaitAnswer is the reply to anybody else waiting in a call whose opener waits for
// capacity: the call's place in the capacity line (behind the whole line when its opener's
// place lapsed), and to ask again in capacityRetryFloor, or in half the deployable's
// QueueEntryTTL when that is shorter. It names no Resource and offers no alternatives: only
// the opener's own poll asks the ledger.
//
// AT MOST HALF THE PLACE'S LIFETIME AFTER THE ADMISSION (review Minor 12). While the call
// waits, its entries live at least 60 seconds (queueEntryLifetime); once the opener is
// admitted they live the deployable's QueueEntryTTL again, which may be as short as 10
// seconds. A waiter told 30 seconds would then find its place lapsed on the poll after the
// admission and ask again at the back of the line. Told half the lifetime, a waiter who asks
// when told keeps its place on either side of the admission (refreshPoll records its polls
// at least every half lifetime, or every minute when that is sooner).
func openerWaitAnswer(line []string, roomID string, policy callrules.Policy) callrules.JoinResult {
	position := slices.Index(line, roomID)
	if position < 0 {
		position = len(line)
	}
	return callrules.JoinResult{Outcome: callrules.OutcomeQueue, Reason: capacityReason, Position: position + 1, RetryAfter: min(capacityRetryFloor, policy.QueueEntryTTL/2)}
}

// holdOpening is an opening's ledger decision (the file note). The caller holds the
// opening's gate set, commerceGlobalGate included, has asked the private seat rule, and
// writes nothing before this answers; it writes the hold returned before the room row.
// line is the capacity line on the opening's media server; load is that server's load.
// A refusal is a *callrules.Refusal; any other error is a failure to decide.
func (s *Service) holdOpening(ctx context.Context, site callrules.SiteRef, o roomOpening, sh openingShape, line []string, load serverLoad, policy callrules.Policy, now time.Time) (openingDecision, error) {
	start := persistedCallTime(now)
	w := sh.window(start)
	hold := &holdRow{HoldID: roomHoldID(o.roomID), Pool: mediaPool, SiteID: site.SiteID, Kind: "room", SourceID: o.roomID, Window: w, Load: sh.load}

	if o.booking != nil {
		// Never refused: only the part past the booked end, which the booking never held,
		// is asked, and only to mark it.
		tail := callrules.Interval{Start: o.booking.End, End: w.End}
		if start.After(tail.Start) {
			tail.Start = start
		}
		if !tail.End.After(tail.Start) {
			return openingDecision{hold: hold}, nil
		}
		capacity, err := s.capacityOn(memql.ContextWithFreshRead(ctx), site.SiteID)
		if err != nil {
			return openingDecision{}, err
		}
		holds, err := s.standingHolds(ctx, o.roomID, o.booking.ID, tail)
		if err != nil {
			return openingDecision{}, err
		}
		if dim, fits := callrules.Shortfall(holds, tail, sh.load, capacity); !fits {
			hold.Overrun = true
			return openingDecision{hold: hold, overrun: dim}, nil
		}
		return openingDecision{hold: hold}, nil
	}

	// A start now is judged by capacityNow: while the speech worker is behind, no new
	// transcribed call fits (processing_capacity.go). The booked branch above and every
	// booking use capacityOn and are unaffected.
	// The "could this ever fit" test below is against the installation's real capacity
	// (capacityOn): a behind worker closes the door for two minutes, it does not make a
	// call larger than the installation, so it must not be refused as one.
	structural, err := s.capacityOn(memql.ContextWithFreshRead(ctx), site.SiteID)
	if err != nil {
		return openingDecision{}, err
	}
	capacity, err := s.capacityNow(memql.ContextWithFreshRead(ctx), site.SiteID)
	if err != nil {
		return openingDecision{}, err
	}
	if dim, fits := callrules.Shortfall(nil, w, sh.load, structural); !fits {
		refusal := &callrules.Refusal{
			Class: callrules.ErrConflict, Reason: callrules.ReasonCapacityFull, Resource: string(dim),
			Detail: "the call is larger than this installation can carry: " + string(dim) + " would run out with nothing else running",
		}
		if dim == callrules.DimTalkLoad && sh.load.TalkLoad > 0 {
			plain := sh.load
			plain.TalkLoad = 0
			if _, ok := callrules.Shortfall(nil, w, plain, capacity); ok {
				refusal.Alternatives = []callrules.Alternative{{StartsAt: start, Minutes: sh.minutes}}
			}
		}
		return openingDecision{}, refusal
	}
	ceiling := capacityWaitCeiling(policy)
	// Every hold that can overlap a window starting by now + the ceiling.
	narrow, err := s.standingHolds(ctx, o.roomID, "", callrules.Interval{Start: start, End: start.Add(longestHold + ceiling)})
	if err != nil {
		return openingDecision{}, err
	}
	claims, err := s.claimsAhead(ctx, load, line, narrow, capacity, start)
	if err != nil {
		return openingDecision{}, err
	}
	beside := append(narrow, claims...)
	dim, fits := callrules.Shortfall(beside, w, sh.load, capacity)
	if fits {
		return openingDecision{hold: hold}, nil
	}
	fitsNow := callrules.LongestFitNow(beside, start, sh.load, capacity, shorterLengths(sh.minutes))
	agentWatch := o.privateRoomID != "" && ctx.Value(agentCallContext{}) != nil
	if fitsNow < 10 && !agentWatch {
		retry := capacityWaitCeiling(policy)
		if at, ok := firstWholeFit(beside, start, start.Add(ceiling), sh, capacity); ok {
			retry = min(retryAfterFit(at, ok, now, ceiling), ceiling)
		}
		// A call with no configured length is offered no times (the file note, Ruling 31).
		var offer *waitOffer
		if o.configuration != nil {
			offer = &waitOffer{roomID: o.roomID, private: o.privateRoomID != "", sh: sh, capacity: capacity, claims: claims, policy: policy, start: start, now: now}
		}
		return openingDecision{wait: &capacityWait{resource: dim, position: len(line) + 1, retryAfter: retry, offer: offer}}, nil
	}

	// A refusal: every hold that can overlap a window starting in the span alternatives
	// are searched in, from the ten early minutes of the first booking time on.
	length := time.Duration(sh.minutes) * time.Minute
	wide, err := s.standingHolds(ctx, o.roomID, "", callrules.Interval{
		Start: start.Add(-callrules.ScheduledCallOpensEarly), End: start.Add(alternativeSpan + length),
	})
	if err != nil {
		return openingDecision{}, err
	}
	wide = append(wide, claims...)
	at, ok := firstWholeFit(wide, start, start.Add(alternativeSpan), sh, capacity)
	refusal := &callrules.Refusal{Class: callrules.ErrConflict, Resource: string(dim), RetryAfter: retryAfterFit(at, ok, now, alternativeSpan)}
	if o.configuration != nil {
		// A call with no configured length is offered no times, RetryAfter alone (the file
		// note, Ruling 31); an agent's watch is a private visit, so it always has one.
		refusal.Alternatives = openingAlternatives(dim, wide, o.privateRoomID != "", sh, capacity, start, now, policy)
	}
	if fitsNow < 10 {
		// An agent's watch with nothing free now: nobody would wait for it.
		refusal.Reason = callrules.ReasonCapacityFull
		refusal.Detail = "nothing is free now: " + string(dim) + " would run out"
		return openingDecision{}, refusal
	}
	refusal.Reason = callrules.ReasonCapacityReserved
	refusal.FitsNowMinutes = fitsNow
	refusal.Detail = "the call fits now for a shorter time only: " + string(dim) + " is reserved later in its time"
	return openingDecision{}, refusal
}

// capacityTurn is a waiting opener's turn at the ledger, on its own poll (the file note's
// line): its whole window from now beside the holds and the claims of the openers ahead of
// it, and a seat for it on its media server (seatable, serverLoad.seatsOpener). When both
// hold, the hold is written and then the room, which stops waiting from now
// (capacityAdmittedAt) and, when its funding counts from its call's start, has its deadline
// set to now + its length; the room as written is returned. Otherwise the opener's wait.
// The caller holds capacityGates beside the room's and server's gates and read the room
// and load fresh under them, and asked seatable from that load.
//
// THE MEDIA SERVER IS ASKED TOO (Ruling 28; design, "Instant starts wait in line": the
// whole window must fit "both the ledger and the media server's free seats", and the time
// limit is set at that admission). Admitted on the ledger alone, an opener whose server is
// full would wait in the server's line with its hold written and its time running, which
// the waiting screen's promise ("Its time starts when you're in") forbids. So when the
// ledger fits and the server cannot seat the opener, nothing is written: no hold, no
// admission, no deadline. The opener is told seats are short (the media server's are) and
// to ask again in capacityRetryFloor, since a media seat frees when somebody leaves, which
// no hold predicts, and is offered no alternatives: the ledger would offer now. Asked from
// the load the caller read under the server's gate, which every admission on the server
// holds, so the poll that admits finds the seat this found. What it costs: the opener keeps
// its place in the capacity line but not in the server's line, so a later arrival on the
// server can take a freed seat first (the file note's known limits). Regression test:
// TestAWaitingOpenerIsAdmittedOnlyWhenItsMediaServerSeatsIt.
func (s *Service) capacityTurn(ctx context.Context, site callrules.SiteRef, room roomRow, policy callrules.Policy, load serverLoad, line []string, seatable bool, now time.Time) (roomRow, *capacityWait, error) {
	capacity, err := s.capacityNow(memql.ContextWithFreshRead(ctx), room.SiteID)
	if err != nil {
		return room, nil, err
	}
	sh, err := s.waitingShape(ctx, room, policy)
	if err != nil {
		return room, nil, err
	}
	start := persistedCallTime(now)
	w := sh.window(start)
	ceiling := capacityWaitCeiling(policy)
	spot := slices.Index(line, room.ID)
	if spot < 0 {
		spot = len(line)
	}
	narrow, err := s.standingHolds(ctx, room.ID, "", callrules.Interval{Start: start, End: start.Add(longestHold + ceiling)})
	if err != nil {
		return room, nil, err
	}
	claims, err := s.claimsAhead(ctx, load, line[:spot], narrow, capacity, start)
	if err != nil {
		return room, nil, err
	}
	beside := append(narrow, claims...)
	// A call with no configured length is offered no times (the file note, Ruling 31).
	var offer *waitOffer
	if room.UsageConfig != "" {
		offer = &waitOffer{roomID: room.ID, private: room.private(), sh: sh, capacity: capacity, claims: claims, policy: policy, start: start, now: now}
	}
	if dim, fits := callrules.Shortfall(beside, w, sh.load, capacity); !fits {
		retry := ceiling
		if at, ok := firstWholeFit(beside, start, start.Add(ceiling), sh, capacity); ok {
			retry = min(retryAfterFit(at, ok, now, ceiling), ceiling)
		}
		return room, &capacityWait{resource: dim, position: spot + 1, retryAfter: retry, offer: offer}, nil
	}
	if !seatable {
		// No offer: the ledger has room for the whole call now, so every time it would
		// offer starts now, and what is short is the media server's seats, which free when
		// somebody leaves and which no hold predicts (waitAlternatives).
		return room, &capacityWait{resource: callrules.DimSeats, position: spot + 1, retryAfter: capacityRetryFloor}, nil
	}
	if err := s.store.putHold(ctx, holdRow{
		HoldID: roomHoldID(room.ID), Pool: mediaPool, SiteID: room.SiteID, Kind: "room", SourceID: room.ID, Window: w, Load: sh.load,
	}); err != nil {
		return room, nil, err
	}
	fields := map[string]any{"capacityWaiting": false, "capacityAdmittedAt": start}
	if room.deadlineWaits() {
		fields["fundingDeadline"] = w.End
		room.FundingDeadline = w.End
	}
	version := memql.VersionTimeAfter(room.Version, now)
	if err := s.store.updateRoom(ctx, room.OwnerUserID, room.AccountID, room, fields, version); err != nil {
		return room, nil, err
	}
	room.CapacityWaiting, room.CapacityAdmittedAt, room.Version = false, start, version
	return room, nil, nil
}

// admittedLifetimes is ttls once roomID is admitted, for the decision that admits it: each
// of the call's entries keeps, for that decision, the lifetime it had while the call waited
// (queueEntryLifetime), so an entry alive a moment ago is not lapsed by the admission
// itself. The ones that lapsed while it waited were split out before.
func admittedLifetimes(ttls func(roomRow) time.Duration, roomID string) func(roomRow) time.Duration {
	return func(r roomRow) time.Duration {
		if r.ID == roomID {
			return max(ttls(r), 2*capacityRetryFloor)
		}
		return ttls(r)
	}
}

// seatsOpener reports whether the media server would seat a waiting call's opener were the
// call admitted now (Ruling 28, capacityTurn): the call's entries back in the server's line
// at their own arrivals (admittedLifetimes), the opener's own entry where it stands, or a new
// one at the back when its place lapsed (placeOf), and DecideJoin over the free seats after
// the line ahead of it, as the admitting poll then decides it (answerWaiting). The opener's
// seat is the room's host seat, so it passes any lock. It writes nothing and changes nothing
// of l: the rooms are cloned before the call's is marked admitted.
func (l serverLoad) seatsOpener(room roomRow, opener seatRow, policy callrules.Policy, ttls func(roomRow) time.Duration, now time.Time) bool {
	room.CapacityWaiting = false
	admitted := l
	admitted.rooms = maps.Clone(l.rooms)
	admitted.rooms[room.ID] = room
	live, held, _ := admitted.queue(now, admittedLifetimes(ttls, room.ID))
	_, _, _, position := admitted.placeOf(room, opener.ID, live, held, now)
	ask := callrules.JoinAsk{Kind: fundedSeatKind(room, callrules.SeatKind(opener.Kind)), Host: opener.passesLock()}
	return callrules.DecideJoin(admitted.roomState(room), ask, policy, admitted.free()-position).Outcome == callrules.OutcomeAdmit
}

// openingAlternatives is the next times a call of shape sh, opened at start, could have its
// whole length instead, beside holds, which must hold every hold the search can meet (the
// caller reads [start - ScheduledCallOpensEarly, start + alternativeSpan + its length)). A
// call that can be booked is offered the times it can be booked (bookingAlternatives: its
// hold opening ten minutes early, never past the horizon, and for a transcribed call short
// of talk load alone, first the same call now without transcription, judged over the window
// it would hold now). A private visit is never booked and its length and its transcription
// are its saved room's, so it is offered the next times the whole visit fits if it is
// started then, transcribed as it is, and nothing shorter or untranscribed (the owner
// changes the saved room for that). Used by an opening's refusal and a waiting opener's
// answer alike (waitAlternatives), so both offer the same times.
func openingAlternatives(dim callrules.Dimension, holds []callrules.Hold, private bool, sh openingShape, capacity callrules.Capacity, start, now time.Time, policy callrules.Policy) []callrules.Alternative {
	w := sh.window(start)
	if !private {
		return bookingAlternatives(dim, holds, start, w.End, w, sh.load, capacity, now, policy)
	}
	var out []callrules.Alternative
	for _, t := range callrules.NextFits(holds, start, sh.minutes, sh.load, capacity, alternativeStep, alternativeSpan, alternativeLimit) {
		out = append(out, callrules.Alternative{StartsAt: t, Minutes: sh.minutes, Transcription: sh.load.TalkLoad > 0})
	}
	return out
}

// waitAlternatives is what a waiting opener is offered beside its wait (Ruling 29): up to
// three next times its whole call fits, searched as an opening's refusal searches them
// (openingAlternatives), over every hold the search can meet and the claims of the openers
// ahead of it as its decision saw them. A claim whose opener has since been admitted is
// that opener's hold, under the same id, and is counted once. The wait's RetryAfter is a
// poll hint, capped at half the place's lifetime, and a client cannot read holds, so this
// is how a waiting host learns when the call could be booked instead (Callkey's "Schedule
// for" offer). A wait with no offer is answered with none: an opener the ledger has room
// for, waiting for a seat on its media server (capacityTurn), would be offered now, and a
// call with no configured length is offered no times (the file note, Ruling 31).
//
// READ OUTSIDE THE GATES, once the decision has released them. The read spans 14 days of
// holds, and holding commerceGlobalGate across it -- the gate every opening, admission and
// booking on the installation waits for -- on every waiting opener's poll would slow every
// other decision. So the offer can be a moment stale. It is an offer: a booking made from
// it is judged again under its own gates (reserveBooking). A read that fails omits the
// offer and keeps the answer: the wait was decided and written under the gates, and
// failing the opener's poll for an optional offer would cost the opener its answer for
// nothing. Nothing is offered from a ledger that could not be read.
func (s *Service) waitAlternatives(ctx context.Context, w *capacityWait) []callrules.Alternative {
	if w == nil || w.offer == nil {
		return nil
	}
	o := w.offer
	length := time.Duration(o.sh.minutes) * time.Minute
	holds, err := s.standingHolds(ctx, o.roomID, "", callrules.Interval{
		Start: o.start.Add(-callrules.ScheduledCallOpensEarly), End: o.start.Add(alternativeSpan + length),
	})
	if err != nil {
		s.logger.Warn("calls: a waiting opener's alternatives could not be read; its answer offers none", "component", pluginName, "err", err)
		return nil
	}
	read := make(map[string]bool, len(holds))
	for _, h := range holds {
		read[h.ID] = true
	}
	for _, c := range o.claims {
		if !read[c.ID] {
			holds = append(holds, c)
		}
	}
	return openingAlternatives(w.resource, holds, o.private, o.sh, o.capacity, o.start, o.now, o.policy)
}

// codeGuestPassesLock reports whether a waiting seat that came in by a private room's code
// passes the visit's lock on its own poll, as its join did (private_codes.go
// privateCodeJoinAllowed): the code it came by is still the room's and has not expired, and
// an owner seat is in the visit or still waits to come in. Its join was let through the lock
// for that code; without this a queued code guest -- one behind a full media server, or
// behind an owner who waited for capacity -- would be held behind the lock its code opens.
// It writes nothing; a code that lapsed is refused by its next join.
func (s *Service) codeGuestPassesLock(ctx context.Context, room roomRow, seat seatRow, load serverLoad, policy callrules.Policy, now time.Time) (bool, error) {
	if !room.private() || !room.Locked || seat.PrivateCodeGeneration < 1 || seat.passesLock() {
		return false, nil
	}
	saved, err := s.store.privateRoom(ctx, room.OwnerUserID, room.AccountID, room.SiteID, room.PrivateRoomID)
	if err != nil {
		return false, err
	}
	if !saved.active() || saved.KeyID != room.KeyID || saved.State.CodeGeneration != seat.PrivateCodeGeneration || !now.Before(saved.State.CodeExpiresAt) {
		return false, nil
	}
	v := roomView{room: room, policy: policy}
	for _, other := range load.seats {
		if other.RoomID == room.ID {
			v.seats = append(v.seats, other)
		}
	}
	for _, entry := range load.entries {
		if entry.RoomID == room.ID {
			v.entries = append(v.entries, entry)
		}
	}
	return v.privateOwnerPresent(now), nil
}

// capacityGates is what a waiting opener's poll adds to the room's and server's gates so
// it decides the ledger under the opening decision's set (startGated): the payer's account
// and key gates and the gate every ledger decision holds.
func capacityGates(room roomRow) []string {
	return []string{accountGate(room.KeyID), keyGate(room.KeyID), commerceGlobalGate}
}

// uniqueGates is keys without repeats, in their first order (s.gates sorts them).
func uniqueGates(keys ...string) []string {
	out := make([]string, 0, len(keys))
	seen := make(map[string]bool, len(keys))
	for _, key := range keys {
		if !seen[key] {
			seen[key] = true
			out = append(out, key)
		}
	}
	return out
}

// waitingAsk is what a waiting seat's request brings to its decision (answerWaiting):
// whether the caller holds capacityGates, so the call's opener may take its ledger turn,
// whether the request passes the call's lock itself (a code guest's join with its code, an
// approved agent in a private call), as a new join of the same kind would, and where to put
// the opener's wait when the answer is that wait (waited, nil when the caller offers no
// alternatives), so the caller can add the opener's alternatives once the gates are
// released (waitAlternatives).
type waitingAsk struct {
	ledger bool
	passes bool
	waited *capacityWait
}
