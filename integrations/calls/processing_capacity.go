package calls

import (
	"context"
	"encoding/base64"
	"fmt"
	"math"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	callrules "github.com/znasllc-io/memql/component/calls"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
)

// Transcription by talk load (design 2026-11-30-calls-capacity.md, Task E9).
//
// WHAT THIS DECIDES. The speech worker runs one or more managers, each declaring how many
// talkers it can transcribe at once. A lease call carries that report (processingLeaseFor);
// a NEW speech lease is granted while the manager's live leases' talk load plus the room's
// stays within its declared capacity and its oldest waiting speech is under
// processingManagerLagBound old. A renewal of a lease a manager already holds is never
// refused for either reason: ending a lease cuts speech mid-call, which is worse than the
// overload it would relieve, and the manager's own catch-up queue is what sheds load (it
// drops the oldest speech and says so, below). Admission is where the engine can say no
// without cutting anyone.
//
// WHICH LOAD COUNTS. A room's expected talk load is its configuration's
// (100 + participantLimit hundredths, callrules.TalkLoadFor), read from the room row, not
// from the capacity ledger: the lease decision writes no hold and needs no ledger gate, and
// a room row is already what the lease reads fresh under the room's gate. It is 0 for a
// private call (never processed: Ruling 23), for a call whose transcript was stopped (the
// ledger gives that load back too, stopTranscription) and for a lease that carries no
// speech track (cameras and screens are not talk load). The load is recorded per room
// (calls_processing_room_leases) so a manager's leased load is one indexed sum.
//
// CROSS-REPLICA. The sum and the grant are one decision under the room's gate AND the
// manager's gate (managerGate), taken together in one s.gates call, so two replicas leasing
// two rooms to one manager cannot both pass on the same remaining capacity. The state lives
// in Postgres and the journal, never in process memory (TestAnotherReplicaSeesTheManagersLoad).
//
// A MANAGER'S REPORT IS ADVISORY EVIDENCE, NOT A CREDENTIAL. It is the worker's own claim of
// how much it can carry; a lie only refuses or over-leases that worker's own rooms. What
// authorizes a lease is the operator authority processingOperator already requires.
//
// DROPPED SPEECH CLOSES NEW TRANSCRIBED STARTS (capacityNow). A manager that dropped speech
// unheard is behind; for processingBehindWindow after the last drop the installation
// answers talk-load capacity equal to what is already committed, so a new transcribed start
// waits or is offered the same call without transcription. Bookings are judged by capacityOn
// and are not affected: a booking is a promise about a later time, and the worker is
// expected to have caught up by then. Tests: processing_capacity_db_test.go.

const (
	// processingManagerLagBound is how old a manager's oldest waiting speech may be for the
	// engine to hand it another room.
	processingManagerLagBound = 3 * time.Minute
	// processingBehindWindow is how long after dropped speech new transcribed starts stay
	// closed.
	processingBehindWindow = 2 * time.Minute
	// eventTranscriptionBehind is the capacity event a dropped range records.
	eventTranscriptionBehind = "transcription_behind"
)

var managerIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,128}$`)

// managerGate serializes lease grants to one speech manager across replicas.
func managerGate(managerID string) string { return "calls.manager." + managerID }

// managerReport is the capacity half of a lease call, whole or not at all.
type managerReport struct {
	ManagerID       string
	CapacityTalkers int // whole talkers declared; the ledger's unit is CapacityTalkers * 100
	BacklogSeconds  int
	OldestLag       time.Duration
}

// capacityHundredths is the declared capacity in the ledger's unit.
func (m managerReport) capacityHundredths() int { return m.CapacityTalkers * 100 }

// parseManagerReport reads the four lease arguments. None present is no report (nil); some
// but not all, or a value out of range, is invalid: the engine hands out rooms by talk load
// and cannot use half a report. The bounds are the worker's own (control.py).
func parseManagerReport(args map[string]any) (*managerReport, error) {
	names := []string{"managerId", "capacityTalkers", "backlogSeconds", "oldestLagMs"}
	present := 0
	for _, n := range names {
		if v, ok := args[n]; ok && v != nil {
			present++
		}
	}
	if present == 0 {
		return nil, nil
	}
	if present != len(names) {
		return nil, callrules.ErrInvalid
	}
	id, ok := args["managerId"].(string)
	if !ok || !managerIDPattern.MatchString(id) {
		return nil, callrules.ErrInvalid
	}
	talkers, ok := processingInteger(args["capacityTalkers"])
	if !ok || talkers < 1 || talkers > 1000 {
		return nil, callrules.ErrInvalid
	}
	var backlog float64
	switch v := args["backlogSeconds"].(type) {
	case float64:
		backlog = v
	case int:
		backlog = float64(v)
	case int64:
		backlog = float64(v)
	default:
		return nil, callrules.ErrInvalid
	}
	if math.IsNaN(backlog) || backlog < 0 || backlog > 1e6 {
		return nil, callrules.ErrInvalid
	}
	lagMs, ok := processingInteger(args["oldestLagMs"])
	if !ok || lagMs < 0 || lagMs > 86400000 {
		return nil, callrules.ErrInvalid
	}
	return &managerReport{ManagerID: id, CapacityTalkers: int(talkers), BacklogSeconds: int(math.Ceil(backlog)), OldestLag: time.Duration(lagMs) * time.Millisecond}, nil
}

// roomTalkLoad is the talk load a room's lease carries: its configured load when it is
// transcribed and its transcript still open, else 0 (the file note). transcript is the
// room's state, nil when it has none.
func roomTalkLoad(room roomRow, policy callrules.Policy, transcript *transcriptState) int {
	if room.private() {
		return 0
	}
	sh, err := shapeOfRoom(room, policy)
	if err != nil || sh.load.TalkLoad == 0 {
		return 0
	}
	if transcript != nil && transcript.Status != "open" {
		return 0
	}
	return sh.load.TalkLoad
}

// carriesSpeech reports whether any leased track is a transcribed microphone.
func carriesSpeech(tracks []processingTrack) bool {
	return slices.ContainsFunc(tracks, func(t processingTrack) bool { return t.TranscriptionAllowed })
}

// capacityNow is capacityOn for a decision about a start NOW (an instant start and the
// waiting call's turn): while a worker reported dropped speech in the last
// processingBehindWindow, the talk-load capacity is what is already committed at this
// moment, so no new transcribed call fits and one that wants transcription waits or is
// offered the same call without it. It only ever lowers capacity. Seats and calls are
// unchanged, and bookings use capacityOn and never see it.
func (s *Service) capacityNow(ctx context.Context, siteID string) (callrules.Capacity, error) {
	capacity, err := s.capacityOn(ctx, siteID)
	if err != nil {
		return capacity, err
	}
	now := s.now()
	behind, err := s.store.transcriptionBehindSince(ctx, now.Add(-processingBehindWindow))
	if err != nil {
		return callrules.Capacity{}, err
	}
	if !behind {
		return capacity, nil
	}
	holds, err := s.store.holdsOverlapping(ctx, mediaPool, callrules.Interval{Start: now, End: now.Add(time.Second)})
	if err != nil {
		return callrules.Capacity{}, err
	}
	committed := 0
	for _, h := range holds {
		committed += h.Load.TalkLoad
	}
	if committed < capacity.TalkLoad {
		capacity.TalkLoad = committed
	}
	return capacity, nil
}

// noteDroppedRange handles the worker's catch_up_dropped event (processingPublish): the
// range's wall-clock span becomes a "paused" transcript gap, the manager that held the
// lease is counted as having dropped speech, and a transcription_behind event closes new
// transcribed starts for processingBehindWindow. The caller holds the room gate. Failure to
// record the event fails the publish, which the worker retries: it is what closes starts.
func (s *Service) noteDroppedRange(ctx context.Context, room roomRow, j *processingJournal, ev processingEvent, now time.Time) error {
	if from, to, ok := droppedSpan(ev, now); ok {
		if err := s.noteTranscriptPause(ctx, room.OwnerUserID, room.AccountID, room, from, to, "paused"); err != nil {
			return err
		}
	}
	if err := s.store.recordCapacityEvent(ctx, eventTranscriptionBehind, "talk_load", room.SiteID, now); err != nil {
		return err
	}
	if j.Lease.Manager != "" {
		if err := s.store.addWorkerDropped(ctx, j.Lease.Manager, now); err != nil {
			return err
		}
	}
	return nil
}

// droppedSpan is the wall-clock span of a dropped range. Samples are on the track's own
// 16 kHz clock, counted from the track generation's start; the engine knows when a
// generation was leased (the lease's expiry less its TTL is the latest it could have been
// granted, and the track's receipts carry no clock), so the span is anchored at now: the
// range ends no later than now and covers (end - start) samples before it. That
// OVERSTATES nothing (a gap says "do not read this as silence", and the span is the
// duration the worker said it lost) but can place it up to the catch-up lag late, which the
// worker's lag bound keeps small. ok is false for a range that has no positive length.
func droppedSpan(ev processingEvent, now time.Time) (time.Time, time.Time, bool) {
	d := time.Duration(ev.EndSample-ev.StartSample) * time.Second / 16000
	if d <= 0 {
		return time.Time{}, time.Time{}, false
	}
	return now.Add(-d), now, true
}

// roomsCursor is an opaque page cursor of handleProcessingRooms: the rank and id of the
// last room returned, so the next page starts after it in the same total order.
func encodeRoomsCursor(rank int, roomID string) string {
	return base64.RawURLEncoding.EncodeToString([]byte(fmt.Sprintf("%d:%s", rank, roomID)))
}

func decodeRoomsCursor(c string) (int, string, bool) {
	raw, err := base64.RawURLEncoding.DecodeString(c)
	if err != nil {
		return 0, "", false
	}
	rank, id, ok := strings.Cut(string(raw), ":")
	n, err := strconv.Atoi(rank)
	if !ok || err != nil || id == "" || n < 0 || n > 1 {
		return 0, "", false
	}
	return n, id, true
}

// releaseRoomLease removes a revoked lease's recorded load. Best effort: the row expires
// with the lease anyway, so a failure only keeps the load counted for up to processingTTL.
// Only a lease granted with a report recorded one.
func (s *Service) releaseRoomLease(ctx context.Context, roomID, manager string) {
	if manager == "" {
		return
	}
	if err := s.store.deleteRoomLease(ctx, roomID); err != nil {
		s.logger.Warn("calls: a revoked lease's talk load was not released; it expires with the lease", "room", roomID, "err", err)
	}
}

// rankedRoom is a discovered room with its place in the discovery order: rank 0 is a room
// inside its reservation, rank 1 every other.
type rankedRoom struct {
	rank int
	id   string
}

// pageRankedRooms sorts rooms into discovery order and returns the page that follows the
// cursor (everything, when paged is false), and the cursor of the next page, "" on the last.
func pageRankedRooms(rooms []rankedRoom, paged bool, afterRank int, afterID string, size int) ([]rankedRoom, string) {
	sorted := slices.Clone(rooms)
	slices.SortFunc(sorted, func(a, b rankedRoom) int {
		if a.rank != b.rank {
			return a.rank - b.rank
		}
		return strings.Compare(a.id, b.id)
	})
	if paged {
		sorted = slices.DeleteFunc(sorted, func(r rankedRoom) bool {
			return r.rank < afterRank || r.rank == afterRank && r.id <= afterID
		})
	}
	if len(sorted) <= size {
		return sorted, ""
	}
	page := sorted[:size]
	last := page[len(page)-1]
	return page, encodeRoomsCursor(last.rank, last.id)
}

// processingRoomsWalkLimit is how many 100-room candidate pages discovery reads at most.
const processingRoomsWalkLimit = 100

// processingCandidates is every open room of a site, in id order, walking the engine's
// cursor past the query's first 100.
func (s *Store) processingCandidates(ctx context.Context, owner, siteAccount, siteID string) ([]map[string]any, error) {
	call, err := langparser.RenderCall("callsProcessingRoomCandidates", map[string]any{"siteId": siteID})
	if err != nil {
		return nil, fmt.Errorf("calls: render the read of eligible processing rooms: %w", scrubbed(err))
	}
	owned, ok := rowsAs(auth.ContextWithInternalOrigin(memql.ContextWithFreshRead(ctx)), owner, siteAccount)
	if !ok {
		return nil, errNoOwner
	}
	var out []map[string]any
	cursor, seen := "", map[string]bool{}
	for range processingRoomsWalkLimit {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		result, err := s.engine.Execute(memql.ContextWithCursor(memql.ContextWithRootsOnlyRead(owned), cursor), "query "+call)
		if err != nil {
			return nil, fmt.Errorf("calls: read eligible processing rooms: %w", scrubbed(err))
		}
		executed, rows, err := accountingInventoryPage(result)
		if err != nil {
			return nil, err
		}
		out = append(out, rows...)
		next := ""
		if executed.GetMeta() != nil {
			next = executed.GetMeta().Cursor
		}
		if next == "" {
			if executed.GetMeta() != nil && executed.GetMeta().HasMore {
				return nil, accountRefusal("processing_unavailable")
			}
			return out, nil
		}
		if seen[next] || len(rows) == 0 {
			return nil, accountRefusal("processing_unavailable")
		}
		seen[next], cursor = true, next
	}
	return nil, accountRefusal("processing_unavailable")
}
