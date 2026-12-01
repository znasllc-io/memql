package calls

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/znasllc-io/memql/component/auth"
	callrules "github.com/znasllc-io/memql/component/calls"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/component/secret"
	"github.com/znasllc-io/memql/integrations/email"
)

// transcript_delivery.go -- the transcripts' per-minute close-and-send pass (design record
// 2026-11-29-transcripts.md sections 4, 5, 6, 8, 9 and 10, decision 6; Task E8). The engine's
// deliverCallTranscripts automation (dsl/calls/automations.memql) runs it every minute on one
// bff replica behind the cluster lease calls-transcripts, through callsTranscriptsDeliver
// (DeliverTranscripts), then hands each transcript it answers to retention's native purge
// (callTranscriptPurge, component/retention calls_transcripts.go) and marks purged exactly the
// Callkeys the purge answers (callsTranscriptPurged, markTranscriptPurged). Regression tests:
// transcript_delivery_db_test.go (database, with a second Service holding none of the first
// one's state); the automation's recipe in component/automations/steps
// automation_calls_transcripts_corpus_test.go (TestDeliverCallTranscriptsHandsEachPurgeOver);
// the placement in app/automation_schedule_placement_test.go
// (TestCallTranscriptDeliveryRunsOnlyOnElectedBFF).
//
// # Which transcripts, and as whom
//
// The pass reads the transcripts with work left (callsTranscriptsDue: not closed, a pending
// email request, or a removal of words not yet purged), every deployable's at once, as the
// cluster acting, and acts on each as the site owner its state names: the rows of a call are
// that owner's, read and written with internal origin (rooms.go rowsAs). The set is small by
// construction: a transcript leaves it when it is closed with nothing pending. Each one is
// decided on its own, and one that cannot be -- a row that does not decode, a write that loses
// its fence, a gate that stays busy -- is logged by its room and a fixed reason and left due
// for the next pass, which is a minute away: the pass still answers the purges of every other
// transcript, because an error would stop the automation before it purged anything.
//
// # The close (closeTranscript)
//
// A transcript closes ten minutes after its call ended (callrules.TranscriptCloseDelay: time
// for "Remove my words", and no mail while people are still leaving). A call whose room cannot
// be found, or that never ended, closes 25 hours after it opened (transcriptStrandedClose): no
// call runs past 24 hours, so it is taken to have ended at the latest it could have
// (transcriptLongestCall), and the transcript is not held open for ever by a room row that
// will not end. Before taking the room's gate the pass asks the room, fresh, whether the close
// is due, so a call in progress costs one read and never its room's lock, which every publish
// waits for. Under the room gate, with the state, the room, the rate row, the seats and the
// processing journal read fresh, the close writes ONE version of the state that:
//
//   - says closed, with the call's end (EndedAt), when it closed (ClosedAt) and its deletion
//     date 30 days after the end (DeleteAt, canonical UTC through versionStamp). They are in
//     the same version because the native purge reads the newest version only: a closed state
//     without a deletion date would never be a sweep candidate, and the purge refuses a
//     deletion date on a state that is not closed;
//   - copies the room's receive sequence from its processing rate row into LastSequence. Every
//     saved segment took its sequence from that row, under this same gate, so every one is at or
//     below it, which is what the purge and every reader derive the segment ids from; and a
//     closed transcript takes no new segment (transcript_capture.go), so it never grows past
//     it. A rate row that is gone (it keeps two days, so only a pass stopped for about a day
//     loses it, or a room nothing was ever published in) is replaced by reading every derived
//     id up to callrules.TranscriptSegmentLimit, a hundred at a time: the same guarantee at a
//     hundred reads, paid once per such call;
//   - notes the time the media worker stopped covering the call before it ended, as a
//     "paused" gap, by the same rule a worker's answer notes a pause with (uncoveredSpeech):
//     from the journal's CoveredUntil (the room's opening if no worker ever answered) to the
//     end, only while a seat with speech authority was in the call, and only when longer than
//     callrules.TranscriptPauseThreshold. No worker answer comes after the end, so nothing else
//     would note it. A stopped transcript notes no pause (nothing could have been saved).
//
// "Remove my words" and every email request end at the close (transcript_closed): from this
// write on, what an email holds is fixed.
//
// # The email (sendTranscriptCopy, composeTranscriptMail)
//
// Each pending request is decided after the close, in this order:
//
//  1. Its Callkey must still read the transcript: in Readers and not in RemovedReaders. A host
//     removal writes the reader's removal first and then cancels the request (removeGated,
//     transcriptReaderRemoved), and that cancel can fail; so the pass asks the reader rules
//     again, under the room gate, and a request whose reader no longer reads ends cancelled,
//     its address cleared. The same check is asked again, with the request still pending,
//     before every part's provider call (the authorize callback). ARCHIVING THE CALL'S HISTORY
//     ENTRY DOES NOT CANCEL A REQUEST (controller ruling at E8, the E6 ruling restated):
//     archiving ends reading in History (design section 6), and the copy the person explicitly
//     asked for is still sent, so the send reads no history entry at all.
//  2. A copy that would hold no line ends not_sent, its address cleared: nothing was saved, or
//     every saved line is a Callkey's that removed its words (design section 8: "If nothing was
//     transcribed by close, no email is sent and the address is deleted"). Removals end at the
//     close, so this cannot change on a later pass.
//  3. Each part's receipt (below) says what became of it: a part accepted or captured is never
//     sent again; a part whose outcome nobody can know ends the request uncertain, its address
//     cleared, and no later part is sent; a part in flight on another replica leaves the request
//     for a later pass.
//  4. A request still unsent TranscriptMailRetryWindow after the close ends not_sent, its
//     address cleared.
//  5. Otherwise, when its retry time has come, the transcript budget is reserved for every part
//     still to send at once (reserveMail), and the parts are sent in order.
//
// The message is plain text: the call's title, its date and UTC time range, the speakers of the
// lines it holds, the transcript header, the gaps, how many participants removed their words
// (never who), then "[HH:MM:SS] Name: text" lines in receive order, all times UTC (the server
// does not know the reader's zone; plan ruling). No link, image, HTML or tracking. A Callkey
// that removed its words has no line and is not among the speakers; every reader is sent the
// same lines, the reader who removed their own words included. A transcript longer than
// callrules.TranscriptMailPartBytes is split into numbered parts of whole lines, each carrying
// the same head, subject "Transcript: <title> (part i of n)". The composition depends only on
// rows that are fixed from the close on, so every pass composes the same parts.
//
// # One receipt per part, never twice (deliverMail, invitation.go)
//
// Each part goes through the invitation receipt path under transcriptMailPolicy, its receipt
// keyed transcriptPartKey(room, key, part) and its provider intent "calls-transcript-" plus that
// key: the receipt is written "attempting" under its own gate and the room gate before the
// provider is asked, so a repeated pass, a second replica or a lease hand-over that finds it
// answers from it (invitationReplay) instead of sending: "pending" while the attempt may still
// be in flight, then "sent" if the provider's own record says it took the message, and
// otherwise unknown. A part's final status is written after the provider answers; when that
// write is lost the receipt stays "attempting", the request stays pending, and a later pass
// decides it from the receipt -- so an answer lost after the send is never resent, and is
// "sent" when the provider can say so and uncertain when it cannot. A part's receipt names the
// call's room, as an invitation's does, and the invitations' per-call cap counts receipts by
// room; the two never meet, because a part is sent only after the call ended, when nobody can
// invite to it any more.
//
// THE BUDGET IS RESERVED FOR ALL OF A COPY'S PARTS TOGETHER (controller ruling at E8), before
// the first is sent, so a long transcript is never split across budget windows. A reservation
// the provider then refuses, or a pass stopped part way, leaves those attempts spent: the
// budget only overcounts. Transcript mail has its own budget row and gate
// (callrules.TranscriptMailSiteMinute and TranscriptMailSiteDay per site), so invitations and
// transcripts never spend each other's (design section 8). A refused reservation, a provider
// that did not accept a part (the receipt says so, "retryable"), a sender that is not
// available and a refused provider reservation all make the request wait: Attempts counts
// those passes and NextAttemptAt is 1, 2, 4 and 8 minutes later, then every 15
// (transcriptRetryDelay), until the retry window ends.
//
// A MIXED OUTCOME ENDS AS ITS WORST PART. A request is "sent" (or "captured", when every part
// was captured) only when every part was accepted. When some parts were accepted and a later one
// never is -- the provider keeps refusing it until the retry window passes -- the request ends
// not_sent: the copy did not arrive whole, the reader can download the transcript from History
// instead, and Parts records how many parts the provider did take. When a part's outcome is
// unknown the request ends uncertain, whatever came before it. The two kinds of incomplete copy
// are held by TestTranscriptMailHasItsOwnBudget (one part taken, the next refused until the
// window passed) and TestUnknownSendIsNeverRepeated (a later part's outcome unknown).
//
// THE SENDER is the installation's email transport, resolved from the engine's integrations
// when a part is sent (plugin.go mailSenderFor): the builtin runs on the integration's own
// service, which the HTTP surface's copy with its sender (WithInvitationSender) never reaches
// (TestThePassSendsThroughTheInstallationsEmail). With no sender available a request waits on
// its retry schedule like any other unsent one.
//
// # Across nodes
//
// Nothing here lives in process memory: every decision reads its rows fresh under the gate it
// holds -- the room gate for the state and the deliveries (every publish, admission, stop,
// removal, email request and host removal of that room holds it too), the transcript budget's
// site gate for the budget, a part's receipt gate for the receipt -- and every write is fenced on
// the version read (memql#5431). No gate is held across a provider call, and no gate is taken
// while another is held. Two passes at once (a lease hand-over) close a transcript once, and
// each part of each copy is sent at most once; the one cost is a budget reservation made twice
// for parts the other pass sends.
//
// No path here reaches a vendor speech or model service (decision 6; vendor_gate_test.go): the
// words were transcribed by the media worker, and the email is the installation's own transport.
//
// KNOWN LIMITATIONS: a copy composed differently by a newer engine mid-delivery (a change to
// this file deployed between two parts) would mix the two compositions; a reservation repeated
// by two overlapping passes overcounts the budget; and a stranded call's pause is measured from a
// processing journal that keeps one day, so a room left open past it is noted as paused from its
// opening.

const (
	// transcriptsAutomation is the automation the transcript builtins act for
	// (dsl/calls/automations.memql), and the one component/retention's callTranscriptPurge
	// admits.
	transcriptsAutomation = "deliverCallTranscripts"
	// transcriptMailHeader is the transcript header every copy carries, word for word as
	// History, the download and the panel show it (plan constraint, decision of 30 November).
	transcriptMailHeader = "Automatic transcript; some words may be missing or wrong; times are approximate."
	// transcriptLongestCall is the longest a call can run; transcriptStrandedClose is when a
	// transcript whose call cannot be found, or never ended, closes (the file note).
	transcriptLongestCall   = 24 * time.Hour
	transcriptStrandedClose = 25 * time.Hour
	// transcriptMailSpeakerBytes bounds the speakers line, so the head of a part always leaves
	// room for its lines: past it the line ends ", and N more".
	transcriptMailSpeakerBytes = 16_384
)

// transcriptRetryDelay is how long a request waits after its nth unsuccessful attempt: 1, 2, 4
// and 8 minutes, then every 15 (plan constant: retried for TranscriptMailRetryWindow).
func transcriptRetryDelay(attempts int) time.Duration {
	switch {
	case attempts <= 1:
		return time.Minute
	case attempts == 2:
		return 2 * time.Minute
	case attempts == 3:
		return 4 * time.Minute
	case attempts == 4:
		return 8 * time.Minute
	}
	return 15 * time.Minute
}

// transcriptPartKey is the receipt key of one part (from 1) of a reader's emailed copy. The
// plan wrote it TranscriptDeliveryID(room, key)+":"+part; it is joined with "p" instead,
// because a colon in a bare row id is read as a concept separator: the engine composes
// "<concept>:<id>" only for an id without one (memql resolveFullId), so a receipt keyed with a
// colon would be written and looked up under different ids. Letters and digits only, like the
// delivery id it extends.
func transcriptPartKey(room, key string, part int) string {
	return fmt.Sprintf("%sp%d", callrules.TranscriptDeliveryID(room, key), part)
}

// transcriptEnd is the end a transcript's close records and the moment it closes (the file
// note): the room's end and TranscriptCloseDelay after it; for a room that cannot be found or
// never ended, the latest the call can have run and transcriptStrandedClose after it opened. A
// state that recorded no opening is measured from the room's, and with neither from its own
// newest version, the last thing known to have happened in the call.
func transcriptEnd(t *transcriptState, room *roomRow) (end, closeAt time.Time) {
	if room != nil && !room.open() && !room.EndedAt.IsZero() {
		return room.EndedAt, room.EndedAt.Add(callrules.TranscriptCloseDelay)
	}
	opened := t.OpenedAt
	if opened.IsZero() && room != nil {
		opened = room.OpenedAt
	}
	if opened.IsZero() {
		opened = t.Version
	}
	return opened.Add(transcriptLongestCall), opened.Add(transcriptStrandedClose)
}

// transcriptPurgeDue is whether the native purge has work on a transcript: a removal of words
// not yet marked purged, or a deletion date that has passed (the purge then deletes it whole;
// the hourly sweep does too, and whichever comes first finds the other's work done).
func transcriptPurgeDue(t *transcriptState, now time.Time) bool {
	return slices.ContainsFunc(t.Removals, func(r transcriptRemoval) bool { return !r.Purged }) || transcriptExpired(t, now)
}

// transcriptStillReads is the reader rule a send asks again (ruling 3 at E8): the Callkey is a
// recorded reader the host has not taken off.
func transcriptStillReads(t *transcriptState, key string) bool {
	return slices.Contains(t.Readers, key) && !slices.Contains(t.RemovedReaders, key)
}

// DeliverTranscripts is one pass (the file note): every transcript with work left, closed when
// due and its requested copies sent, and the transcripts the native purge has work on, as
// {purges: [{siteId, roomId}]} -- an empty list, never null. It answers an error only beside
// that answer: when the due set cannot be read at all the answer is nil; otherwise the error
// joins what failed for single transcripts, each already logged, and the answer still holds
// every purge, so the automation purges the rest.
func (s *Service) DeliverTranscripts(ctx context.Context) (map[string]any, error) {
	purges := []map[string]any{}
	var failures []error
	cursor := ""
	for page := 0; ; page++ {
		if err := ctx.Err(); err != nil {
			failures = append(failures, err)
			break
		}
		states, skipped, next, err := s.store.transcriptsDue(ctx, cursor)
		if err != nil {
			if page == 0 {
				return nil, err
			}
			failures = append(failures, err)
			break
		}
		for _, room := range skipped {
			s.logger.Warn("calls: a due transcript state could not be read; the next pass tries again", "component", pluginName, "room", room)
			failures = append(failures, fmt.Errorf("calls: the transcript state of room %q could not be read", room))
		}
		for _, listed := range states {
			purge, err := s.deliverTranscript(ctx, listed)
			if purge {
				purges = append(purges, map[string]any{"siteId": listed.SiteID, "roomId": listed.RoomID})
			}
			if err != nil {
				s.logger.Warn("calls: a transcript could not be closed or sent; the next pass tries again", "component", pluginName, "room", listed.RoomID, "reason", failureReason(err))
				failures = append(failures, fmt.Errorf("calls: transcript of room %q: %w", listed.RoomID, err))
			}
		}
		if next == "" {
			break
		}
		cursor = next
	}
	return map[string]any{"purges": purges}, errors.Join(failures...)
}

// deliverTranscript is one transcript's turn of the pass (the file note): whether the purge has
// work on it, decided from the newest state read, and what failed. A transcript whose close is
// not due yet is decided from the listed state and a fresh read of its room, without its gate.
func (s *Service) deliverTranscript(ctx context.Context, listed *transcriptState) (bool, error) {
	purge := transcriptPurgeDue(listed, s.now())
	if listed.Status != "closed" {
		room, err := s.store.roomByID(memql.ContextWithFreshRead(ctx), listed.OwnerUserID, listed.RoomID)
		if err != nil {
			return purge, err
		}
		if _, closeAt := transcriptEnd(listed, room); s.now().Before(closeAt) {
			return purge, nil
		}
	}
	plan, err := s.closeAndPlan(ctx, listed)
	if err != nil || plan == nil {
		return purge, err
	}
	sent, sendErr := s.sendTranscriptCopies(ctx, plan)
	if !sent {
		return plan.purge, sendErr
	}
	return plan.purge, errors.Join(sendErr, s.settleTranscriptDue(ctx, listed.OwnerUserID, listed.RoomID))
}

// transcriptPlan is what one transcript's turn decided under its room gate: the state as
// written, the room (nil when it cannot be found), whether the purge has work on it, and the
// requests still to send.
type transcriptPlan struct {
	state  *transcriptState
	room   *roomRow
	purge  bool
	copies []*transcriptDelivery
}

// closeAndPlan closes the transcript when its close is due and decides its pending requests'
// reader rule, under the room gate with every row read fresh (the file note, "The close" and
// step 1 of "The email"). Nil when the state is gone (purged meanwhile).
func (s *Service) closeAndPlan(ctx context.Context, listed *transcriptState) (*transcriptPlan, error) {
	owner, roomID := listed.OwnerUserID, listed.RoomID
	release, err := s.gates(ctx, roomGate(roomID))
	if err != nil {
		return nil, err
	}
	defer release()
	fresh := memql.ContextWithFreshRead(ctx)
	t, err := s.store.transcriptState(fresh, owner, roomID)
	if err != nil || t == nil {
		return nil, err
	}
	// The listing named the site and the owner; a state that now says otherwise is not the
	// transcript the pass meant to act on, and neither is a room of another site under its id.
	if t.SiteID != listed.SiteID || (t.OwnerUserID != "" && t.OwnerUserID != owner) {
		return nil, accountRefusal("processing_unavailable")
	}
	t.OwnerUserID = owner
	room, err := s.store.roomByID(fresh, owner, roomID)
	if err != nil {
		return nil, err
	}
	if room != nil && (room.SiteID != t.SiteID || room.OwnerUserID != owner) {
		return nil, accountRefusal("processing_unavailable")
	}
	deliveries, err := s.transcriptDeliveries(fresh, owner, t)
	if err != nil {
		return nil, err
	}
	now := s.now()
	plan := &transcriptPlan{state: t, room: room}
	if t.Status != "closed" {
		end, closeAt := transcriptEnd(t, room)
		if now.Before(closeAt) {
			plan.purge = transcriptPurgeDue(t, now)
			return plan, nil
		}
		if err := s.closeTranscript(fresh, t, room, end, now, deliveries); err != nil {
			return nil, err
		}
	}
	plan.purge = transcriptPurgeDue(t, now)
	for _, key := range t.EmailKeys {
		d := deliveries[key]
		if d == nil || d.Status != "pending" {
			continue
		}
		if !transcriptStillReads(t, key) {
			// Ruling 3 at E8: a host removal's cancel may have failed after its reader write.
			d.Status, d.SealedEmail, d.NextAttemptAt, d.FinishedAt = "cancelled", "", time.Time{}, now
			if err := s.store.saveTranscriptDelivery(fresh, owner, d, now); err != nil {
				return nil, err
			}
			continue
		}
		plan.copies = append(plan.copies, d)
	}
	// A closed transcript leaves the due set once nothing is pending and every removal is
	// purged; a state left due by a pass that stopped part way is settled here.
	due := t.Due
	t.recomputeDue(transcriptDeliveryStatuses(deliveries))
	if t.Due != due {
		if err := s.store.saveTranscriptState(fresh, owner, t, now); err != nil {
			return nil, err
		}
	}
	return plan, nil
}

// closeTranscript writes the close (the file note, "The close"): one version of the state,
// closed, with its end, its deletion date, its last receive sequence and the final pause. The
// caller holds the room gate and read t, room and deliveries fresh under it.
func (s *Service) closeTranscript(ctx context.Context, t *transcriptState, room *roomRow, end, now time.Time, deliveries map[string]*transcriptDelivery) error {
	owner := t.OwnerUserID
	last, err := s.transcriptLastSequence(ctx, owner, t)
	if err != nil {
		return err
	}
	if room != nil && t.Status == "open" {
		spans, err := s.finalTranscriptPause(ctx, *room, t, end)
		if err != nil {
			return err
		}
		for _, span := range spans {
			addTranscriptGap(t, callrules.TranscriptGap{Kind: "paused", From: transcriptStamp(span.from), To: transcriptStamp(span.to)})
		}
	}
	t.Status, t.EndedAt, t.ClosedAt, t.DeleteAt, t.LastSequence = "closed", end, now, end.Add(callrules.TranscriptRetention), last
	t.recomputeDue(transcriptDeliveryStatuses(deliveries))
	return s.store.saveTranscriptState(ctx, owner, t, now)
}

// transcriptLastSequence is the room's last receive sequence: its processing rate row's, which
// every saved segment took its sequence from under the room gate; or, when that row is gone,
// the highest sequence saved, found by reading every derived id up to the call's bound (the
// file note). Never below what the state already recorded.
func (s *Service) transcriptLastSequence(ctx context.Context, owner string, t *transcriptState) (int64, error) {
	rate, err := s.store.processingRate(ctx, owner, t.SiteID, t.RoomID)
	if err != nil {
		return 0, err
	}
	if rate != nil {
		return max(t.LastSequence, rate.TranscriptSequence), nil
	}
	last := t.LastSequence
	for from := int64(1); from <= callrules.TranscriptSegmentLimit; from += 100 {
		ids := make([]string, 0, 100)
		for n := from; n < from+100 && n <= callrules.TranscriptSegmentLimit; n++ {
			ids = append(ids, callrules.TranscriptSegmentID(t.RoomID, n))
		}
		rows, err := s.store.transcriptSegments(ctx, owner, ids)
		if err != nil {
			return 0, err
		}
		for _, g := range rows {
			if g.RoomID == t.RoomID && g.Sequence > last {
				last = g.Sequence
			}
		}
	}
	return last, nil
}

// finalTranscriptPause is the time the worker stopped covering the call before it ended
// (uncoveredSpeech, from the journal's CoveredUntil to end), read fresh under the room gate the
// caller holds. A seat still in a room that never ended is judged by its speech authority now,
// as a worker's answer judges it.
func (s *Service) finalTranscriptPause(ctx context.Context, room roomRow, t *transcriptState, end time.Time) ([]transcriptSpan, error) {
	owner := t.OwnerUserID
	seats, err := s.store.seatsForRoom(ctx, owner, room.ID)
	if err != nil {
		return nil, err
	}
	j, err := s.store.processing(ctx, owner, room.ID)
	if err != nil {
		return nil, err
	}
	var coveredUntil time.Time
	if j != nil {
		coveredUntil = j.CoveredUntil
	} else {
		j = newProcessing(room)
	}
	var authority map[string]seatAuthority
	if slices.ContainsFunc(seats, func(seat seatRow) bool { return seat.occupying() }) {
		if authority, err = s.seatAuthorities(ctx, room, seats, j, t); err != nil {
			return nil, err
		}
	}
	return uncoveredSpeech(room, seats, authority, t, coveredUntil, end), nil
}

// transcriptDeliveries reads the delivery of every Callkey on the state's EmailKeys, fresh, by
// its derived id: nil for a key whose request was never written (the request writes the key
// first). A row naming another call or Callkey under the id is refused.
func (s *Service) transcriptDeliveries(ctx context.Context, owner string, t *transcriptState) (map[string]*transcriptDelivery, error) {
	out := make(map[string]*transcriptDelivery, len(t.EmailKeys))
	for _, key := range t.EmailKeys {
		d, err := s.store.transcriptDelivery(ctx, owner, callrules.TranscriptDeliveryID(t.RoomID, key))
		if err != nil {
			return nil, err
		}
		if d != nil && (d.KeyID != key || d.RoomID != t.RoomID || d.SiteID != t.SiteID) {
			return nil, accountRefusal("processing_unavailable")
		}
		out[key] = d
	}
	return out, nil
}

// transcriptDeliveryStatuses is each request's status by Callkey, what recomputeDue reads.
func transcriptDeliveryStatuses(deliveries map[string]*transcriptDelivery) map[string]string {
	out := make(map[string]string, len(deliveries))
	for key, d := range deliveries {
		if d != nil {
			out[key] = d.Status
		}
	}
	return out
}

// settleTranscriptDue works out again, under the room gate, whether a closed transcript still has
// work, once its turn's sends have finished what they could, and writes it when it changed.
func (s *Service) settleTranscriptDue(ctx context.Context, owner, roomID string) error {
	release, err := s.gates(ctx, roomGate(roomID))
	if err != nil {
		return err
	}
	defer release()
	fresh := memql.ContextWithFreshRead(ctx)
	t, err := s.store.transcriptState(fresh, owner, roomID)
	if err != nil || t == nil || t.Status != "closed" {
		return err
	}
	deliveries, err := s.transcriptDeliveries(fresh, owner, t)
	if err != nil {
		return err
	}
	due := t.Due
	t.recomputeDue(transcriptDeliveryStatuses(deliveries))
	if t.Due == due {
		return nil
	}
	return s.store.saveTranscriptState(fresh, owner, t, s.now())
}

// sendTranscriptCopies sends the plan's requests whose time has come (the file note, "The
// email"), and says whether any was tried, so a pass that only found requests waiting for
// their next attempt does not take the room's gate again: the lines are read once, outside
// every gate (they are fixed from the close on), and composed once; each request then gets
// its own address on the same parts.
func (s *Service) sendTranscriptCopies(ctx context.Context, plan *transcriptPlan) (bool, error) {
	t, now := plan.state, s.now()
	// The retry window runs from the close. A closed state always records when it closed; one
	// that does not is measured from its newest write, never from the zero time, which would
	// end every request at once.
	closedAt := t.ClosedAt
	if closedAt.IsZero() {
		closedAt = t.Version
	}
	windowEnd := closedAt.Add(callrules.TranscriptMailRetryWindow)
	var due []*transcriptDelivery
	for _, d := range plan.copies {
		if d.NextAttemptAt.IsZero() || !now.Before(d.NextAttemptAt) || !now.Before(windowEnd) {
			due = append(due, d)
		}
	}
	if len(due) == 0 {
		return false, nil
	}
	lines, err := s.transcriptMailLines(ctx, t.OwnerUserID, t)
	if err != nil {
		return true, err
	}
	var failures []error
	if len(lines) == 0 {
		// Step 2: nothing to send, ever.
		for _, d := range due {
			failures = append(failures, s.finishTranscriptDelivery(ctx, t.OwnerUserID, t.RoomID, d.ID, "not_sent", 0))
		}
		return true, errors.Join(failures...)
	}
	opened, title := t.OpenedAt, ""
	if plan.room != nil {
		title = plan.room.Title
		if !plan.room.OpenedAt.IsZero() {
			opened = plan.room.OpenedAt
		}
	}
	parts := composeTranscriptMail(callTitle(title, opened), opened, t.EndedAt, t.Gaps, len(t.Removals), lines)
	for _, d := range due {
		failures = append(failures, s.sendTranscriptCopy(ctx, t, d, parts, windowEnd))
	}
	return true, errors.Join(failures...)
}

// transcriptMailLines is every line a copy holds: the saved segments 1..LastSequence, read by
// their derived ids, in receive order, without the lines of every Callkey that removed its
// words (purged or not), as a reader's page leaves them out. A sequence with no row is a hole.
func (s *Service) transcriptMailLines(ctx context.Context, owner string, t *transcriptState) ([]callrules.TranscriptLine, error) {
	removed := map[string]bool{}
	for _, r := range t.Removals {
		removed[r.KeyID] = true
	}
	var lines []callrules.TranscriptLine
	for from := int64(1); from <= t.LastSequence; from += 100 {
		ids := make([]string, 0, 100)
		for n := from; n < from+100 && n <= t.LastSequence; n++ {
			ids = append(ids, callrules.TranscriptSegmentID(t.RoomID, n))
		}
		rows, err := s.store.transcriptSegments(memql.ContextWithFreshRead(ctx), owner, ids)
		if err != nil {
			return nil, err
		}
		sort.Slice(rows, func(a, b int) bool { return rows[a].Sequence < rows[b].Sequence })
		for _, g := range rows {
			if g.RoomID != t.RoomID || g.ID != callrules.TranscriptSegmentID(t.RoomID, g.Sequence) {
				return nil, accountRefusal("processing_unavailable")
			}
			if removed[g.SpeakerKeyID] {
				continue
			}
			lines = append(lines, callrules.TranscriptLine{Sequence: g.Sequence, At: transcriptStamp(g.ReceivedAt), Speaker: g.SpeakerName, Text: g.Text})
		}
	}
	return lines, nil
}

// sendTranscriptCopy is steps 3 to 5 of the file note for one request: what its parts'
// receipts say, the retry window, the request's retry time, one reservation for the parts still
// to send, and the sends, in order, each through the receipt path.
func (s *Service) sendTranscriptCopy(ctx context.Context, t *transcriptState, d *transcriptDelivery, parts []email.Message, windowEnd time.Time) error {
	owner, roomID, key := t.OwnerUserID, t.RoomID, d.KeyID
	site := callrules.SiteRef{SiteID: t.SiteID, OwnerUserID: owner}
	finish := func(status string, accepted int) error {
		return s.finishTranscriptDelivery(ctx, owner, roomID, d.ID, status, accepted)
	}
	address, err := secret.Decrypt(d.SealedEmail)
	if err != nil || address == "" {
		// An address that no longer opens (the master key changed) can never be sent to.
		s.logger.Warn("calls: a transcript email address no longer opens; the request ends not sent", "component", pluginName, "room", roomID)
		return finish("not_sent", 0)
	}
	if len(parts) > transcriptMailPolicy.SiteMinute || len(parts) > transcriptMailPolicy.SiteDay {
		// The parts are reserved together; more than one window holds can never be. The bounds
		// (segments, text, name lengths) keep a copy far below this, so this guards a change to
		// them rather than any transcript a call can save.
		return finish("not_sent", 0)
	}
	// authorize is asked before and after each part's receipt is written, under the room gate
	// (ruling 3 at E8): the transcript is closed, the Callkey still reads it, and the request is
	// still pending with the address the parts were addressed to.
	authorize := func(fresh context.Context) error {
		st, err := s.store.transcriptState(fresh, owner, roomID)
		if err != nil {
			return err
		}
		if st == nil || st.Status != "closed" || st.SiteID != t.SiteID {
			return callrules.ErrConflict
		}
		if !transcriptStillReads(st, key) {
			return transcriptNotReader()
		}
		current, err := s.store.transcriptDelivery(fresh, owner, d.ID)
		if err != nil {
			return err
		}
		if current == nil || current.Status != "pending" || current.SealedEmail != d.SealedEmail {
			return callrules.ErrConflict
		}
		return nil
	}
	send := func(i int) (callrules.InviteResult, error) {
		message := parts[i]
		message.To = address
		return s.deliverMail(ctx, transcriptMailPolicy, site, roomID, roomGate(roomID), transcriptPartKey(roomID, key, i+1), true, authorize, func(context.Context) (email.Message, error) { return message, nil })
	}
	// Step 3: what each part's receipt says. A receipt that is attempting or unknown is
	// answered from (deliverMail replays it, sending nothing); no receipt, or a retryable one,
	// is a part still to send.
	fresh := memql.ContextWithFreshRead(ctx)
	accepted, captured := 0, 0
	var todo []int
	for i := range parts {
		r, err := s.store.invitationByID(fresh, owner, transcriptPartKey(roomID, key, i+1))
		if err != nil {
			return err
		}
		switch {
		case r == nil || r.Status == "retryable":
			todo = append(todo, i)
			continue
		case r.Status == "sent" || r.Status == "captured":
		default:
			got, err := send(i)
			if err != nil {
				return err
			}
			switch {
			case got.Status == "pending":
				return nil
			case got.Status != "sent" && got.Status != "captured":
				return finish("uncertain", accepted)
			}
			r.Status = got.Status
		}
		accepted++
		if r.Status == "captured" {
			captured++
		}
	}
	whole := func() error {
		if captured == len(parts) {
			return finish("captured", accepted)
		}
		return finish("sent", accepted)
	}
	if len(todo) == 0 {
		return whole()
	}
	now := s.now()
	// Step 4: the retry window.
	if !now.Before(windowEnd) {
		return finish("not_sent", accepted)
	}
	if !d.NextAttemptAt.IsZero() && now.Before(d.NextAttemptAt) {
		return nil
	}
	// Step 5: one reservation for every part still to send, then the parts in order.
	if s.invitationSender == nil {
		return s.retryTranscriptDelivery(ctx, owner, roomID, d.ID, accepted)
	}
	if _, err := email.ResolveDeliverySender(fresh, s.invitationSender(), email.SendAs{}); err != nil {
		return s.retryTranscriptDelivery(ctx, owner, roomID, d.ID, accepted)
	}
	if err := s.reserveMail(ctx, transcriptMailPolicy, site, len(todo)); err != nil {
		var limited *callrules.InvitationLimit
		if !errors.As(err, &limited) {
			return err
		}
		return s.retryTranscriptDelivery(ctx, owner, roomID, d.ID, accepted)
	}
	for _, i := range todo {
		got, err := send(i)
		if err != nil {
			// Not taken this time -- the provider refused the part (its receipt says retryable),
			// the provider was busy, or the request changed under the send -- so the request
			// waits for its next attempt; a request no longer pending is left as it stands.
			return errors.Join(s.retryTranscriptDelivery(ctx, owner, roomID, d.ID, accepted), transcriptSendError(err))
		}
		switch got.Status {
		case "sent":
		case "captured":
			captured++
		case "pending":
			return nil
		default:
			// Unknown: unless the part's final status was merely not written (the receipt is
			// still a fresh attempt, which a later pass decides from the provider's record), the
			// outcome cannot be known, and no later part is sent.
			r, err := s.store.invitationByID(memql.ContextWithFreshRead(ctx), owner, transcriptPartKey(roomID, key, i+1))
			if err == nil && r != nil && r.Status == "attempting" && s.now().Sub(r.AttemptedAt) < invitationSendLimit {
				return nil
			}
			return finish("uncertain", accepted)
		}
		accepted++
	}
	return whole()
}

// transcriptSendError is what a part's refused send reports to the pass's log: a provider
// that did not take the part, or was busy, is the retry schedule's business and no failure of
// the pass; anything else is.
func transcriptSendError(err error) error {
	var limited *callrules.InvitationLimit
	if errors.Is(err, callrules.ErrInvitationUnavailable) || errors.As(err, &limited) {
		return nil
	}
	return err
}

// finishTranscriptDelivery ends a pending request with status, its address cleared and the
// parts the provider took recorded, under the room gate with the request read fresh: a request
// another pass already finished is left as it stands.
func (s *Service) finishTranscriptDelivery(ctx context.Context, owner, roomID, id, status string, accepted int) error {
	return s.updatePendingDelivery(ctx, owner, roomID, id, func(d *transcriptDelivery, now time.Time) {
		d.Status, d.SealedEmail, d.NextAttemptAt, d.FinishedAt, d.Parts = status, "", time.Time{}, now, accepted
	})
}

// retryTranscriptDelivery makes a pending request wait for its next attempt
// (transcriptRetryDelay), recording the parts the provider has taken so far.
func (s *Service) retryTranscriptDelivery(ctx context.Context, owner, roomID, id string, accepted int) error {
	return s.updatePendingDelivery(ctx, owner, roomID, id, func(d *transcriptDelivery, now time.Time) {
		d.Attempts++
		d.NextAttemptAt, d.Parts = now.Add(transcriptRetryDelay(d.Attempts)), accepted
	})
}

// updatePendingDelivery changes a request that is still pending, under the room gate every
// writer of a request holds, read fresh and written at a version after the one read.
func (s *Service) updatePendingDelivery(ctx context.Context, owner, roomID, id string, change func(*transcriptDelivery, time.Time)) error {
	release, err := s.gates(ctx, roomGate(roomID))
	if err != nil {
		return err
	}
	defer release()
	fresh := memql.ContextWithFreshRead(ctx)
	d, err := s.store.transcriptDelivery(fresh, owner, id)
	if err != nil || d == nil || d.Status != "pending" {
		return err
	}
	now := s.now()
	change(d, now)
	return s.store.saveTranscriptDelivery(fresh, owner, d, now)
}

// markTranscriptPurged marks purged every removal of words the native purge answered for one
// transcript (callsTranscriptPurged), and works out again whether the transcript has work left,
// under the room gate with the state read fresh. It marks exactly the named Callkeys: a Callkey
// records one removal, recorded before the purge read the state, so the purge deleted every one
// of its lines (no segment of it is saved after its removal). Nothing named, a transcript
// already deleted (the purge at the deadline deletes the state and names nobody) or a Callkey
// with no unpurged removal writes nothing. The state is found as the cluster acting, since the
// builtin is handed only the site and the room, and is then read and written as its owner.
func (s *Service) markTranscriptPurged(ctx context.Context, site, roomID string, keys []string) (int, error) {
	site, roomID = memql.BareShortId(site), memql.BareShortId(roomID)
	if len(keys) == 0 {
		return 0, nil
	}
	listed, err := s.store.transcriptStateAsCluster(ctx, roomID)
	if err != nil || listed == nil {
		return 0, err
	}
	if listed.SiteID != site {
		return 0, accountRefusal("processing_unavailable")
	}
	owner := listed.OwnerUserID
	release, err := s.gates(ctx, roomGate(roomID))
	if err != nil {
		return 0, err
	}
	defer release()
	fresh := memql.ContextWithFreshRead(ctx)
	t, err := s.store.transcriptState(fresh, owner, roomID)
	if err != nil || t == nil {
		return 0, err
	}
	if t.SiteID != site {
		return 0, accountRefusal("processing_unavailable")
	}
	named := map[string]bool{}
	for _, key := range keys {
		named[memql.BareShortId(key)] = true
	}
	marked := 0
	for i := range t.Removals {
		if !t.Removals[i].Purged && named[t.Removals[i].KeyID] {
			t.Removals[i].Purged = true
			marked++
		}
	}
	if marked == 0 {
		return 0, nil
	}
	var statuses map[string]string
	if t.Status == "closed" {
		deliveries, err := s.transcriptDeliveries(fresh, owner, t)
		if err != nil {
			return 0, err
		}
		statuses = transcriptDeliveryStatuses(deliveries)
	}
	t.recomputeDue(statuses)
	if err := s.store.saveTranscriptState(fresh, owner, t, s.now()); err != nil {
		return 0, err
	}
	return marked, nil
}

// composeTranscriptMail renders a transcript as plain-text email parts, To left for the caller
// (the file note, "The email"): one part when it fits callrules.TranscriptMailPartBytes, else
// numbered parts of whole lines, each with the same head and "Part i of n.". Every text is made
// one line (control characters become spaces), so a word, a name or a title can never start a
// line of its own or reach a header; times are UTC. A single line longer than a part, which the
// bounds on a segment's text and a name's length make impossible, would be sent in a part of
// its own.
func composeTranscriptMail(title string, start, end time.Time, gaps []callrules.TranscriptGap, removed int, lines []callrules.TranscriptLine) []email.Message {
	if title = transcriptMailText(title); title == "" {
		title = "Call"
	}
	subject := "Transcript: " + title
	rendered := make([]string, 0, len(lines))
	var speakers []string
	seen := map[string]bool{}
	for _, line := range lines {
		speaker := transcriptMailText(line.Speaker)
		if speaker == "" {
			speaker = "Participant"
		}
		if !seen[speaker] {
			seen[speaker] = true
			speakers = append(speakers, speaker)
		}
		rendered = append(rendered, "["+transcriptMailClock(line.At)+"] "+speaker+": "+transcriptMailText(line.Text)+"\n")
	}
	head := func(part, of int) string {
		var b strings.Builder
		b.WriteString(title + "\n")
		b.WriteString(transcriptMailRange(start, end) + "\n")
		b.WriteString(transcriptMailSpeakers(speakers) + "\n")
		if of > 1 {
			fmt.Fprintf(&b, "Part %d of %d.\n", part, of)
		}
		b.WriteString("\n" + transcriptMailHeader + "\n")
		for _, g := range gaps {
			if line := transcriptGapLine(g); line != "" {
				b.WriteString(line + "\n")
			}
		}
		if line := transcriptRemovedLine(removed); line != "" {
			b.WriteString(line + "\n")
		}
		b.WriteString("\n")
		return b.String()
	}
	if whole := head(1, 1) + strings.Join(rendered, ""); len(whole) <= callrules.TranscriptMailPartBytes {
		return []email.Message{{Subject: subject, TextBody: whole}}
	}
	// Each part holds as many whole lines as fit beside the longest head a part can have: one
	// numbered with as many digits as there are lines, since no copy has more parts than lines.
	budget := callrules.TranscriptMailPartBytes - len(head(len(rendered), len(rendered)))
	var chunks [][]string
	var current []string
	size := 0
	for _, line := range rendered {
		if len(current) > 0 && size+len(line) > budget {
			chunks, current, size = append(chunks, current), nil, 0
		}
		current, size = append(current, line), size+len(line)
	}
	if len(current) > 0 {
		chunks = append(chunks, current)
	}
	out := make([]email.Message, len(chunks))
	for i, chunk := range chunks {
		out[i] = email.Message{Subject: fmt.Sprintf("%s (part %d of %d)", subject, i+1, len(chunks)), TextBody: head(i+1, len(chunks)) + strings.Join(chunk, "")}
	}
	return out
}

// transcriptMailText is a text made one line of plain text: valid UTF-8, every control
// character a space, runs of white space one space.
func transcriptMailText(v string) string {
	v = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return ' '
		}
		return r
	}, strings.ToValidUTF8(v, ""))
	return strings.Join(strings.Fields(v), " ")
}

// transcriptMailClock is an RFC 3339 time as a UTC time of day, HH:MM:SS.
func transcriptMailClock(v string) string {
	at, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return "--:--:--"
	}
	return at.UTC().Format("15:04:05")
}

// transcriptMailRange is the call's date and UTC time range: "30 November 2026, 14:00 to 14:45
// UTC", the end's date written too when the call ran past midnight.
func transcriptMailRange(start, end time.Time) string {
	from, to := start.UTC(), end.UTC()
	out := from.Format("2 January 2006, 15:04")
	switch {
	case end.IsZero() || to.Before(from):
	case to.Year() == from.Year() && to.YearDay() == from.YearDay():
		out += " to " + to.Format("15:04")
	default:
		out += " to " + to.Format("2 January 2006, 15:04")
	}
	return out + " UTC"
}

// transcriptMailSpeakers is the speakers line, in order of first word, within
// transcriptMailSpeakerBytes.
func transcriptMailSpeakers(speakers []string) string {
	out := "Speakers: "
	for i, name := range speakers {
		next := name
		if i > 0 {
			next = ", " + name
		}
		if len(out)+len(next) > transcriptMailSpeakerBytes {
			return fmt.Sprintf("%s, and %d more", out, len(speakers)-i)
		}
		out += next
	}
	return out
}

// transcriptGapLine is one gap as a sentence, in the wording History uses, times UTC.
func transcriptGapLine(g callrules.TranscriptGap) string {
	from := transcriptMailClock(g.From)
	switch g.Kind {
	case "paused":
		if g.To != "" {
			return "Transcription paused from " + from + " to " + transcriptMailClock(g.To) + " UTC."
		}
		return "Transcription paused at " + from + " UTC."
	case "stopped":
		return "Transcription was stopped by the host at " + from + " UTC."
	case "limit":
		return "Transcription reached its limit at " + from + " UTC."
	}
	return ""
}

// transcriptRemovedLine says how many participants removed their words, never who (design
// section 4), in the wording History uses.
func transcriptRemovedLine(n int) string {
	switch {
	case n <= 0:
		return ""
	case n == 1:
		return "One participant removed their words."
	}
	return fmt.Sprintf("%d participants removed their words.", n)
}

// transcriptsAutomationCalling is the one caller the transcript builtins admit: the engine's own
// deliverCallTranscripts automation, at internal origin (handleReconcile's rule).
func transcriptsAutomationCalling(ctx context.Context) bool {
	ac, ok := auth.AccessFromContext(ctx)
	return ok && ac != nil && auth.IsEngineAutomationActor(ac, transcriptsAutomation) && auth.OriginFromContext(ctx).IsInternal()
}

// transcriptBuiltinResult is a transcript builtin's answer, one synthetic node whose payload
// the automation's statement binds.
func transcriptBuiltinResult(id string, payload any) ([]memorynodes.MemoryNode, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	return []memorynodes.MemoryNode{{ID: id, Concept: "integration:calls:" + id, Type: memorynodes.NodeTypeObject, CreatedAt: time.Now().UTC(), Payload: raw}}, nil
}

// handleTranscriptsDeliver is the callsTranscriptsDeliver builtin: one pass, for the engine's own
// deliverCallTranscripts automation and nobody else.
//
// THE AUTOMATION, AT INTERNAL ORIGIN, AND ONLY IT (handleReconcile's rule). A pass reads every
// deployable's transcripts and sends their copies as each one's owner, so no person may start
// one, whatever part they hold, and neither may the cluster's operator, the cluster acting
// outside that automation, the retention maintenance principal, another automation, or an
// automation of the same name from a pack or a runtime domain: auth.IsEngineAutomationActor
// admits the actor the executor mints for an automation of the engine's own tree, and no other.
// The automation is deliberately NOT on the maintenance list: its own reader actor is what this
// check, and component/retention's callTranscriptPurge, admit. The check comes before anything
// is read; the builtin declares no capability for that reason (dsl/calls/builtins.memql).
//
// What failed for single transcripts is logged by the pass and left due for the next one; the
// answer still carries every purge, so the automation is never stopped by one call.
func (i *Integration) handleTranscriptsDeliver(ctx context.Context, _ map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	if !transcriptsAutomationCalling(ctx) {
		return nil, refuse("Call transcripts are closed and sent by the cluster's own deliverCallTranscripts automation, every minute. Nothing else runs that pass.")
	}
	out, err := i.service.DeliverTranscripts(ctx)
	if out == nil {
		return nil, err
	}
	return transcriptBuiltinResult("transcriptsDeliver", out)
}

// handleTranscriptPurged is the callsTranscriptPurged builtin, for the same one caller as
// handleTranscriptsDeliver and for its reason: it marks removals purged after the native purge
// answered them (markTranscriptPurged). Returns {marked}.
func (i *Integration) handleTranscriptPurged(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	if !transcriptsAutomationCalling(ctx) {
		return nil, refuse("A transcript's removals are marked purged by the cluster's own deliverCallTranscripts automation, after the purge. Nothing else marks them.")
	}
	site, _ := args["siteId"].(string)
	room, _ := args["roomId"].(string)
	keys, ok := transcriptKeysArg(args["keys"])
	if !ok || strings.TrimSpace(site) == "" || strings.TrimSpace(room) == "" {
		return nil, refuse("Name the call's deployable, its room and the Callkeys the purge answered.")
	}
	marked, err := i.service.markTranscriptPurged(ctx, site, room, keys)
	if err != nil {
		return nil, err
	}
	return transcriptBuiltinResult("transcriptPurged", map[string]any{"marked": marked})
}

// transcriptKeysArg is the keys argument as Callkey ids: a list of non-empty strings, at most
// one per possible reader.
func transcriptKeysArg(v any) ([]string, bool) {
	var raw []any
	switch list := v.(type) {
	case nil:
		return nil, true
	case []string:
		for _, s := range list {
			raw = append(raw, s)
		}
	case []any:
		raw = list
	default:
		return nil, false
	}
	if len(raw) > callrules.TranscriptReaderLimit {
		return nil, false
	}
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		key, ok := item.(string)
		if key = strings.TrimSpace(key); !ok || key == "" || len(key) > 256 {
			return nil, false
		}
		out = append(out, key)
	}
	return out, true
}
