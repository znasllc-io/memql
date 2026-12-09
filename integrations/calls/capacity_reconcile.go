package calls

import (
	"context"
	"errors"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
)

// The capacity ledger's repair, audit and operator reads (design
// 2026-11-30-calls-capacity.md, "The reservation ledger" and "Operator reads"; plan task
// E8). Holds are written before the row they cover and removed after it, so a crash leaves
// a hold that over-counts and never a row that holds nothing; this file is the half that
// brings the ledger back to the rows, in three passes with three different questions.
//
//	repairHolds   every 30 seconds, inside the reconcile pass: which holds no longer mean
//	              anything (remove), which mean a call that is still open past its hold
//	              (extend), which are old history (trim).
//	auditHolds    once a day (auditCallsCapacity, 04:50) and once after a release: which
//	              bookings and open calls have no hold and should (restore).
//	capacityDays and the holds read (operator.go): what the ledger holds, for a runbook
//	              and for checking a rollout.
//
// WHY TWO PASSES AND NOT ONE. Removing is cheap and urgent (an orphan hold takes capacity
// from people who ask), and each judgement is about one hold and its one source, so the
// repair walks the holds. Restoring needs the opposite walk, from every open call and
// upcoming booking to its hold, which reads every booking of every owner; that is a daily
// cost, not a thirty-second one. The audit is also how the ledger is first filled: a call
// that was open when this engine version first started holds nothing until the audit
// restores its hold, and an operator can run it once after a release (callsCapacityAudit)
// rather than wait for the 04:50 run.
//
// UNDER WHICH GATES. A hold that is removed, extended or restored is one a capacity
// decision may be reading, so each action takes commerceGlobalGate (the gate every ledger
// decision holds, so a decision reads the ledger either before or after the change, never
// in the middle) and its source's own gate (the room's or the booking's), then reads the
// hold and the source again and judges again: a pass that was slow to get here does not
// act on what it saw a moment ago. A hold that needs nothing takes no gate. Two replicas
// running a pass at once repeat each other and nothing else; the reconcile automation's
// lease makes that rare, and the gates make it harmless.
//
// WHAT A PASS READS (Ruling 34). The reconcile pass has already read the media servers
// and each server's open rooms; the repair takes them from it (reconcileTally) and reads
// only what Reconcile did not (a server whose read failed, a room that is not open). A room
// hold is judged on every pass: a room ends, waits or changes within a pass. A BOOKING hold
// is judged at most once every bookingJudgeEvery (10 minutes) per replica, and one whose
// window has ended is never source-read at all (the trim removes it a week after its end).
// WHY THAT IS ENOUGH: a booking hold's source changes only through booking writes (cancel,
// move, start, end), and every one of them removes or moves the hold under the same gates in
// the same step, so the repair is only the backstop for a crash between the two writes. What
// it costs: a hold such a crash leaves can make a time look full for up to 10 minutes (plus
// the two-minute age) instead of 30 seconds. Alternative rejected: one indexed read per
// booking hold every 30 seconds, linear in everything booked within the horizon, every pass,
// on a path whose only job is a crash backstop.
//
// A booked or configured call that opened and has no hold is restored with the window its
// opening held (restoreRoomHold), cut to start no earlier than now: decisions only ever ask
// about time from now on.
//
// Regression tests: capacity_reconcile_db_test.go.

const (
	// holdOrphanAge is how old a hold must be before its missing or finished source makes
	// it an orphan: a hold is written before its row, so a younger one may simply be a row
	// that has not been written yet (the write order's gap).
	holdOrphanAge = 2 * time.Minute
	// holdKeptAfterEnd is how long a hold stays in the table after its window ends, for
	// diagnosis (callsCapacityHolds); a pass trims what ended before that.
	holdKeptAfterEnd = 7 * 24 * time.Hour
	// openEndedRefill is how little may be left of an open-ended room's hold before it is
	// extended, and openEndedHold how far ahead it is extended to (a day: the length it was
	// first written with). Extending only when under half a day is left keeps a long call
	// to two writes a day instead of one every pass.
	openEndedRefill = 12 * time.Hour
	openEndedHold   = time.Duration(openEndedMinutes) * time.Minute
	// repairPage is how many holds a pass reads at a time.
	repairPage = 200
	// bookingJudgeEvery is how seldom a replica judges the holds of bookings still to come
	// (Ruling 34, the file note).
	bookingJudgeEvery = 10 * time.Minute
)

// holdVerdict is what the repair decides about one hold.
type holdVerdict int

const (
	holdKeep holdVerdict = iota
	holdRemove
	holdExtend
)

// openEnded is whether a room has no end of its own: no configuration, not a booked
// call (whose hold is its booking's length), not a usage preview (180 minutes) and not a
// private room's visit (a configured call). Only such a room's hold is extended while it is
// open; any other call's hold is exactly as long as the call may run.
func openEnded(r roomRow) bool {
	return r.UsageConfig == "" && r.ScheduledCallID == "" && !r.private() && r.FundingMode != usagePreviewMode
}

// judgeHold is the repair's decision about one hold at now, from the hold, its source row
// (the room for a room hold, the booking for a booking hold; nil when there is none) and
// nothing else. WHY EACH BRANCH:
//
//   - A booking hold stands only for the booking's CURRENT generation while the booking is
//     scheduled. A cancelled, ended or started booking's hold is the one a failed release
//     left (opening a booked call replaces it with the room's), and an old generation is
//     the one a move's release left. Both only over-count, so they are removed once old.
//   - A room hold stands while its room is open and admitted. An ended room's hold is
//     the one a failed removal left; a room that still waits for capacity holds nothing by
//     design (the opener's turn writes its hold, then the room), so a hold beside a waiting
//     room is a crash between the two writes and goes once old.
//   - An open-ended room's hold is extended while less than openEndedRefill of it is left.
//   - An unknown kind is never touched.
func judgeHold(h holdRow, room *roomRow, booking *bookingRow, now time.Time) (holdVerdict, time.Time) {
	old := now.Sub(h.CreatedAt) >= holdOrphanAge
	switch h.Kind {
	case "booking":
		if booking == nil || booking.status() != callrules.BookingScheduled || booking.CapacityGeneration != h.Generation {
			if old {
				return holdRemove, time.Time{}
			}
		}
	case "room":
		switch {
		case room == nil || !room.open() || room.CapacityWaiting:
			if old {
				return holdRemove, time.Time{}
			}
		case openEnded(*room) && h.Window.End.Before(now.Add(openEndedRefill)):
			return holdExtend, now.Add(openEndedHold)
		}
	}
	return holdKeep, time.Time{}
}

// repairSeen is what the reconcile pass read this pass, handed to the repair so it reads
// nothing twice: the servers not removed, the open rooms of those it read, and which
// servers' rooms those are. A nil *repairSeen means a repair that reads for itself.
type repairSeen struct {
	servers []MediaServer
	rooms   map[string]roomRow
	read    map[string]bool
}

// openRooms is every open room on every media server not removed, by id: the rooms the
// reconcile pass read, plus those of any server it did not read (a failed read, or a repair
// that runs on its own).
func (s *Service) openRooms(ctx context.Context, seen *repairSeen) (map[string]roomRow, error) {
	out := map[string]roomRow{}
	var servers []MediaServer
	if seen != nil {
		for id, r := range seen.rooms {
			out[id] = r
		}
		servers = seen.servers
	} else {
		var err error
		if servers, err = s.store.MediaServersNotRemoved(ctx); err != nil {
			return nil, err
		}
	}
	for _, server := range servers {
		if seen != nil && seen.read[server.ID] {
			continue
		}
		rooms, err := s.store.openRoomsOn(ctx, server)
		if err != nil {
			return nil, err
		}
		for _, r := range rooms {
			out[r.ID] = r
		}
	}
	return out, nil
}

// repairState is one replica's memory of the repair: when it last judged the holds of
// bookings still to come, and how many booking rows it has read (a test asks the second).
type repairState struct {
	mu               sync.Mutex
	lastBookingJudge time.Time
	bookingReads     atomic.Int64
	// refusedAt is when a transcription_refused event was last recorded for a room and a
	// manager (transcriptionRefusedDue).
	refusedAt map[string]time.Time
}

// transcriptionRefusedEvery is how often one room and manager may add a transcription_refused
// event. A saturated or lagging speech worker asks for the same room on every poll (about a
// second), and each refusal used to write a row: the events table grew by a row per room per
// poll and the notice pass counts it every five minutes (final review I2). One a minute keeps the
// evidence (the refusal happened, and for how long) at a sixtieth of the rows. The limit is per
// replica (a refusal may land on any bff), so at most one row per replica per minute, which still
// bounds the table.
const transcriptionRefusedEvery = time.Minute

// transcriptionRefusedDue says whether a transcription_refused event for this room and manager
// should be written at now, and records that it is. Entries older than the interval are dropped
// when the map grows, so it holds only rooms refused in the last minute.
func (s *Service) transcriptionRefusedDue(roomID, managerID string, now time.Time) bool {
	st := s.repair
	if st == nil {
		return true
	}
	key := roomID + "|" + managerID
	st.mu.Lock()
	defer st.mu.Unlock()
	if at, ok := st.refusedAt[key]; ok && now.Sub(at) < transcriptionRefusedEvery {
		return false
	}
	if st.refusedAt == nil {
		st.refusedAt = map[string]time.Time{}
	}
	if len(st.refusedAt) >= 256 {
		for k, at := range st.refusedAt {
			if now.Sub(at) >= transcriptionRefusedEvery {
				delete(st.refusedAt, k)
			}
		}
	}
	st.refusedAt[key] = now
	return true
}

// bookingJudgeDue says whether this replica judges the holds of bookings still to come on
// this pass, and records that it does (bookingJudgeEvery).
func (s *Service) bookingJudgeDue(now time.Time) bool {
	st := s.repair
	if st == nil {
		return true
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	if !st.lastBookingJudge.IsZero() && now.Sub(st.lastBookingJudge) < bookingJudgeEvery {
		return false
	}
	st.lastBookingJudge = now
	return true
}

// repairHolds is one repair pass over the ledger at now (see the file note): it removes
// the holds whose source says they mean nothing, extends the holds of open-ended calls that
// are still open, and trims holds that ended more than seven days ago. It tries every hold
// and answers the first failure with the counts of what it did.
func (s *Service) repairHolds(ctx context.Context, now time.Time) (removed, extended, trimmed int, err error) {
	return s.repairHoldsWith(ctx, now, nil)
}

// repairHoldsWith is repairHolds over what the reconcile pass already read (seen, or nil).
// Only the counts of repairs that were made are returned: a delete or extension that failed
// is the first error and counts nothing.
func (s *Service) repairHoldsWith(ctx context.Context, now time.Time, seen *repairSeen) (removed, extended, trimmed int, err error) {
	var first error
	note := func(e error) {
		if e != nil && first == nil {
			first = e
		}
	}
	for {
		n, e := s.store.deleteHoldsEndedBefore(ctx, now.Add(-holdKeptAfterEnd), repairPage)
		trimmed += n
		if e != nil {
			return removed, extended, trimmed, e
		}
		if n < repairPage {
			break
		}
	}
	// The three side tables the speech worker's leases and the notices write get their trims
	// here too (final review I2). A failure is the pass's first error but does not stop the
	// repairs below: a trim is housekeeping, a repair is correctness.
	note(s.trimSideTables(ctx, now))
	open, err := s.openRooms(ctx, seen)
	if err != nil {
		return removed, extended, trimmed, err
	}
	judgeBookings := s.bookingJudgeDue(now)
	after := ""
	for {
		page, e := s.store.holdsPage(ctx, after, repairPage)
		if e != nil {
			return removed, extended, trimmed, e
		}
		for _, h := range page {
			// A booking hold is judged only when due, and never once its window ended.
			if h.Kind == "booking" && (!judgeBookings || !h.Window.End.After(now)) {
				continue
			}
			verdict, e := s.repairOne(ctx, h, open, now)
			note(e)
			if e != nil {
				continue
			}
			switch verdict {
			case holdRemove:
				removed++
			case holdExtend:
				extended++
			}
		}
		if len(page) < repairPage {
			break
		}
		after = page[len(page)-1].HoldID
	}
	return removed, extended, trimmed, first
}

// holdSource reads the row a hold covers: from the open rooms already read when it is a
// room's, by id otherwise (a room that is not open, or on a server not removed from the
// list, and every booking). A missing source is (nil, nil, nil).
func (s *Service) holdSource(ctx context.Context, h holdRow, open map[string]roomRow) (*roomRow, *bookingRow, error) {
	switch h.Kind {
	case "room":
		if r, ok := open[memql.BareShortId(h.SourceID)]; ok {
			return &r, nil, nil
		}
		room, err := s.store.clusterRoom(ctx, h.SourceID)
		return room, nil, err
	case "booking":
		if s.repair != nil {
			s.repair.bookingReads.Add(1)
		}
		booking, err := s.store.clusterBooking(ctx, h.SourceID)
		return nil, booking, err
	}
	return nil, nil, nil
}

// repairOne judges one hold and, when it needs repair, takes its gates, judges it again
// from rows read under them and acts. It answers what it did.
func (s *Service) repairOne(ctx context.Context, h holdRow, open map[string]roomRow, now time.Time) (holdVerdict, error) {
	room, booking, err := s.holdSource(ctx, h, open)
	if err != nil {
		return holdKeep, err
	}
	if verdict, _ := judgeHold(h, room, booking, now); verdict == holdKeep {
		return holdKeep, nil
	}
	sourceGate := roomGate(h.SourceID)
	if h.Kind == "booking" {
		sourceGate = bookingGate(h.SourceID)
	}
	release, err := s.gates(ctx, commerceGlobalGate, sourceGate)
	if err != nil {
		return holdKeep, err
	}
	defer release()
	fresh, err := s.store.holdByID(ctx, h.HoldID)
	if err != nil || fresh == nil {
		return holdKeep, err
	}
	room, booking, err = s.holdSource(ctx, *fresh, map[string]roomRow{})
	if err != nil {
		return holdKeep, err
	}
	verdict, end := judgeHold(*fresh, room, booking, now)
	switch verdict {
	case holdRemove:
		return verdict, s.store.deleteHold(ctx, fresh.HoldID)
	case holdExtend:
		return verdict, s.store.extendHold(ctx, fresh.HoldID, end)
	}
	return holdKeep, nil
}

// repairHoldsQuietly is the repair pass as the reconcile pass runs it, over the servers and
// rooms it read: a replica with no ledger database has no ledger to repair and answers
// nothing, and the counts are logged when anything changed.
func (s *Service) repairHoldsQuietly(ctx context.Context, seen *repairSeen) error {
	removed, extended, trimmed, err := s.repairHoldsWith(ctx, s.now(), seen)
	if removed+extended+trimmed > 0 {
		s.logger.Info("calls: repaired the capacity ledger", "component", pluginName,
			"removed", removed, "extended", extended, "trimmed", trimmed)
	}
	if errors.Is(err, errNoCapacityDB) {
		return nil
	}
	return err
}

// ---------------------------------------------------------------------------
// the audit
// ---------------------------------------------------------------------------

// auditHolds is the daily audit at now: every upcoming booking and every open, admitted call
// that has no hold is given one, WRITTEN WITHOUT ASKING WHETHER IT FITS. The booking was
// accepted and the call is running; refusing either now would change nothing but the ledger's
// honesty, and a ledger that leaves them out lets the next decision overbook the pool. Each
// restoration is counted as a hold_restored_booking or hold_restored_room capacity event so the operator sees how often the
// write order's failure window was hit. It answers how many holds it wrote and the first
// failure.
//
// A CALL WHOSE OPENER WAITS FOR CAPACITY IS GIVEN NONE (Ruling 23): it holds nothing until
// its turn admits it, private visits included, so a hold for it would take capacity from
// callers ahead of it in the line.
func (s *Service) auditHolds(ctx context.Context, now time.Time) (added int, err error) {
	var first error
	bookings, e := s.auditBookings(ctx, now)
	added += bookings
	if e != nil {
		first = e
	}
	rooms, e := s.auditRooms(ctx, now)
	added += rooms
	if e != nil && first == nil {
		first = e
	}
	return added, first
}

// auditBookings walks every upcoming booking (callsLiveBookings, a cluster-wide scan) and
// restores the hold of each that lacks one for its current generation.
func (s *Service) auditBookings(ctx context.Context, now time.Time) (int, error) {
	added := 0
	var first error
	cursor := ""
	for {
		rows, next, err := s.store.lifecyclePage(ctx, "callsLiveBookings", cursor, 50)
		if err != nil {
			return added, err
		}
		for _, r := range rows {
			b := bookingFromRow(r)
			if b.ID == "" {
				continue
			}
			site := callrules.SiteRef{OwnerUserID: memql.BareShortId(rowString(r, "ownerUserId")), AccountID: memql.BareShortId(rowString(r, "accountId")), SiteID: b.SiteID}
			ok, err := s.restoreBookingHold(ctx, site, b, now)
			if err != nil && first == nil {
				first = err
			}
			if ok {
				added++
			}
		}
		if next == "" {
			return added, first
		}
		cursor = next
	}
}

// restoreBookingHold writes the hold a scheduled booking should have and has not.
func (s *Service) restoreBookingHold(ctx context.Context, site callrules.SiteRef, hint bookingRow, now time.Time) (bool, error) {
	if existing, err := s.store.holdByID(ctx, bookingHoldID(hint.ID, hint.CapacityGeneration)); err != nil || existing != nil {
		return false, err
	}
	release, err := s.gates(ctx, commerceGlobalGate, bookingGate(hint.ID))
	if err != nil {
		return false, err
	}
	defer release()
	b, err := s.store.clusterBooking(ctx, hint.ID)
	if err != nil || b == nil || b.status() != callrules.BookingScheduled || !now.Before(b.End) || b.SiteID != site.SiteID {
		return false, err
	}
	if existing, err := s.store.holdByID(ctx, bookingHoldID(b.ID, b.CapacityGeneration)); err != nil || existing != nil {
		return false, err
	}
	fresh := memql.ContextWithFreshRead(ctx)
	policy, err := s.store.PolicyFor(fresh, site.OwnerUserID, site.AccountID, b.SiteID)
	if err != nil {
		return false, err
	}
	demand := callrules.UnconfiguredLoad(policy)
	if b.UsageConfig != "" {
		c, err := decodeUsageConfig(b.UsageConfig)
		if err != nil {
			return false, err
		}
		demand = callrules.ConfiguredLoad(c)
	}
	hold := holdRow{
		HoldID: bookingHoldID(b.ID, b.CapacityGeneration), Pool: mediaPool, SiteID: b.SiteID, Kind: "booking",
		SourceID: b.ID, Generation: b.CapacityGeneration, Window: callrules.BookingHoldWindow(b.Start, b.End), Load: demand,
	}
	if err := s.store.putHold(ctx, hold); err != nil {
		return false, err
	}
	s.noteCapacityEvent(ctx, "hold_restored_booking", "", b.SiteID, now)
	return true, nil
}

// auditRooms restores the hold of every open, admitted call that lacks one.
func (s *Service) auditRooms(ctx context.Context, now time.Time) (int, error) {
	open, err := s.openRooms(ctx, nil)
	if err != nil {
		return 0, err
	}
	ids := make([]string, 0, len(open))
	for id := range open {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	added := 0
	var first error
	for _, id := range ids {
		room := open[id]
		if room.CapacityWaiting || !room.open() {
			continue
		}
		ok, err := s.restoreRoomHold(ctx, room, now)
		if err != nil && first == nil {
			first = err
		}
		if ok {
			added++
		}
	}
	return added, first
}

// restoreRoomHold writes the hold an open, admitted call should have and has not: the window
// its opening held, from now on. An open-ended call's is a day from now (the repair keeps it
// ahead of the call); a booked call with no configuration holds its booking's length from
// its opening, so one that opened late and still runs keeps counting; any other call's is
// its configured shape's window from its start. The part before now is dropped, and nothing
// is written when no part is left (the call is about to end).
func (s *Service) restoreRoomHold(ctx context.Context, hint roomRow, now time.Time) (bool, error) {
	if existing, err := s.store.holdByID(ctx, roomHoldID(hint.ID)); err != nil || existing != nil {
		return false, err
	}
	release, err := s.gates(ctx, commerceGlobalGate, roomGate(hint.ID))
	if err != nil {
		return false, err
	}
	defer release()
	room, err := s.store.clusterRoom(ctx, hint.ID)
	if err != nil || room == nil || !room.open() || room.CapacityWaiting {
		return false, err
	}
	if existing, err := s.store.holdByID(ctx, roomHoldID(room.ID)); err != nil || existing != nil {
		return false, err
	}
	fresh := memql.ContextWithFreshRead(ctx)
	policy, err := s.store.PolicyFor(fresh, room.OwnerUserID, room.AccountID, room.SiteID)
	if err != nil {
		return false, err
	}
	sh, err := s.waitingShape(fresh, *room, policy)
	if err != nil {
		return false, err
	}
	hold := holdRow{HoldID: roomHoldID(room.ID), Pool: mediaPool, SiteID: room.SiteID, Kind: "room", SourceID: room.ID, Load: sh.load}
	switch {
	case openEnded(*room):
		// No end of its own: a day from now, which the repair then keeps ahead of the call.
		hold.Window = callrules.Interval{Start: now, End: now.Add(openEndedHold)}
	case room.ScheduledCallID != "" && room.UsageConfig == "":
		// A booked call with no configuration held its booking's length from its OPENING
		// (shapeOf), so a call opened late still runs its whole length: rebuild that window
		// (an unusable length is the day shapeOf falls back to), not one that ends at the
		// booked end while the call is still running.
		minutes := openEndedMinutes
		b, err := s.store.clusterBooking(ctx, room.ScheduledCallID)
		if err != nil {
			return false, err
		}
		if b != nil {
			if m := int(b.End.Sub(b.Start) / time.Minute); m >= 1 && m <= openEndedMinutes {
				minutes = m
			}
		}
		hold.Window = openingShape{load: sh.load, minutes: minutes}.window(room.callStart())
	default:
		// A configured call, a booked configured call or a usage preview: the shape's
		// own window from its opening.
		hold.Window = sh.window(room.callStart())
	}
	// Decisions ask only about time from now on, so the part before now is dropped; a window
	// that has already ended holds nothing (the call is past what it held).
	if hold.Window.Start.Before(now) {
		hold.Window.Start = now
	}
	if !hold.Window.End.After(now) {
		return false, nil
	}
	if err := s.store.putHold(ctx, hold); err != nil {
		return false, err
	}
	s.noteCapacityEvent(ctx, "hold_restored_room", "", room.SiteID, now)
	return true, nil
}

// ---------------------------------------------------------------------------
// the operator reads
// ---------------------------------------------------------------------------

// capacityDay is one UTC day of the ledger: the most the holds reserve at any instant of it,
// per dimension, beside what the installation carries.
type capacityDay struct {
	Day      time.Time
	Peak     callrules.Load
	Capacity callrules.Capacity
}

// capacityDaysMax bounds how far ahead the read looks.
const capacityDaysMax = 90

// defaultDestination names the destination capacityDays reports under (Ruling 32). The
// capacity is the installation's one pool, but its limits are the commerce envelope of a
// destination, and the destinations differ (the sandbox runs mock, the production
// destination live, any other deployable commerce off). The read takes no site of its own,
// so it reports under the envelope commerceConfig resolves for a deployable with NO
// destination of its own: with destinations installed, that is commerce off (the media
// seats alone, and the production destination's limits are the production destination's
// to report); with none installed, the one envelope the environment configures. The answer
// names this so a reader never mistakes the numbers for the production destination's.
const defaultDestination = "default"

// capacityDays is each of days UTC days from the day of from: its peak load beside the
// installation's capacity under the default destination's envelope (defaultDestination). A
// capacity it cannot read, or an envelope that refuses to decide (an invalid one), is an
// error, never zero capacity.
func (s *Service) capacityDays(ctx context.Context, from time.Time, days int) ([]capacityDay, error) {
	if days < 1 || days > capacityDaysMax {
		return nil, callrules.ErrInvalid
	}
	first := from.UTC().Truncate(24 * time.Hour)
	end := first.Add(time.Duration(days) * 24 * time.Hour)
	capacity, err := s.capacityOn(memql.ContextWithFreshRead(ctx), "")
	if err != nil {
		return nil, err
	}
	rows, err := s.store.holdsOverlapping(ctx, mediaPool, callrules.Interval{Start: first, End: end})
	if err != nil {
		return nil, err
	}
	holds := holdsExcept(rows, "")
	out := make([]capacityDay, 0, days)
	for d := 0; d < days; d++ {
		day := first.Add(time.Duration(d) * 24 * time.Hour)
		out = append(out, capacityDay{
			Day:      day,
			Peak:     callrules.PeakLoad(holds, callrules.Interval{Start: day, End: day.Add(24 * time.Hour)}),
			Capacity: capacity,
		})
	}
	return out, nil
}

// The retention of the three side tables (docs/public/operate/calls.md, "Retention of the
// capacity tables"; final review I2). Each is trimmed in batches by the repair pass, the way the
// holds are, so a trim never holds a long statement.
//
//   - calls_processing_room_leases: a row whose lease expired more than a day ago. An expired
//     lease row already counts for nothing (every read filters on expires_at > now); it is kept a
//     day only so a diagnosis can see which manager held a room. liveLeasedRooms reads the table
//     by expires_at with no index on it (Ruling 44): this trim keeps the table near a day of
//     transcribed rooms, which the notice pass reads in full every five minutes cheaply.
//   - calls_capacity_events: a row older than capacityEventsKept (35 days, Ruling 43): longer
//     than any window a report reads today (24 hours) and than a monthly report that would count
//     the month's events, with a week of slack.
//   - calls_processing_workers: a row whose manager has not reported for a week. A worker that
//     is still running reports every few seconds, so this only drops managers that are gone.
const (
	capacityEventsKept  = 35 * 24 * time.Hour
	leaseRowsKeptAfter  = 24 * time.Hour
	workerRowsKeptAfter = 7 * 24 * time.Hour
)

// trimSideTables runs the three trims at now, each until a batch comes back short, and answers
// the first error (a failing table does not stop the others).
func (s *Service) trimSideTables(ctx context.Context, now time.Time) error {
	var first error
	for _, trim := range []struct {
		cut   time.Time
		batch func(context.Context, time.Time, int) (int, error)
	}{
		{now.Add(-leaseRowsKeptAfter), s.store.deleteRoomLeasesExpiredBefore},
		{now.Add(-capacityEventsKept), s.store.deleteCapacityEventsBefore},
		{now.Add(-workerRowsKeptAfter), s.store.deleteWorkersNotReportedSince},
	} {
		for {
			n, err := trim.batch(ctx, trim.cut, repairPage)
			if err != nil {
				if first == nil {
					first = err
				}
				break
			}
			if n < repairPage {
				break
			}
		}
	}
	return first
}
