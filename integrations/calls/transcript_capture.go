package calls

import (
	"context"
	"slices"
	"sort"
	"time"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
)

// transcript_capture.go -- a transcribed call's words saved as they are published, the host's
// stop, the pauses the transcript notes, and what a seat is told about its transcript (design
// record 2026-11-29-transcripts.md sections 1, 3, 5 and 10, decision 6; Task E5). Regression
// tests: transcript_publish_db_test.go (database, with a second Service holding none of the
// first one's state) and transcript_capture_test.go (the pure rules).
//
// # Saving on publish (processingPublish)
//
// A transcript the publish accepts is a transcribed call's speech under an open transcript,
// from a seat whose latest join recorded the agreement and whose Callkey is a reader that has
// neither removed its words nor been removed (seatSpeechAllowed answers all of it, for a live
// or a departed track), so its words are saved, inside the room gate the publish holds and
// before the broadcast, in this order:
//
//  1. the publication is taken on the room's rate row, which takes the segment's receive
//     sequence in the same write (takeProcessingPublication; why the sequence lives there is
//     at processingRateState);
//  2. the track's receipt is written with that sequence;
//  3. the segment row is saved under TranscriptSegmentID(room, sequence), with the seat's
//     server-stamped name and Callkey and the receive time (saveTranscriptLine);
//  4. the caption is broadcast.
//
// THE RECEIPT COMES BEFORE THE SEGMENT so a failure between them is healed and never doubled:
// the worker's retry of the same result is a duplicate of the receipt, and a duplicate that
// names a sequence saves the segment again under it (an absent-fenced write, success when the
// row is already there) at the time it was first received, without a second broadcast. Saved
// the other way round, a receipt lost after its segment would make the retry take a new
// sequence and save the same words twice. A sequence spent by a publication that failed before
// its receipt is a hole a reader skips. Nothing here is kept in memory: the sequence, the
// receipt and the segment are rows read fresh under the room gate, so a duplicate on another
// replica repairs exactly the row this one meant to write.
//
// THE BOUNDS (callrules.TranscriptSegmentLimit segments, TranscriptTextLimit bytes). Past
// either, the caption is still broadcast, nothing more is saved for the rest of the call, and
// the transcript notes one "limit" gap saying when it stopped.
//
// No path here, or anywhere in the calls integration, sends a transcript's words to a vendor
// speech or model service (decision 6; vendor_gate_test.go fails the build on one).
//
// # The stop (stopTranscription)
//
// A host stops transcription for everyone and the rest of the call (section 1: a host can
// stop it, never start it). Under the room gate, with the host asked again fresh: the
// transcript state becomes stopped with a "stopped" gap, then a lease that holds speech is
// revoked and its sampler disconnected once the gate is released. What was said before the
// stop stays in the transcript; later joiners agree to nothing (transcriptConsentAllowed) and
// a rejoin cannot reopen it (a state that left "open" never returns to it).
//
// A CALL THAT WAITS FOR CAPACITY (Ruling 30). Its opener may make the stop while it waits
// (host.go's one exception): that is how it starts the call without transcription when the
// ledger is short of talk load. The same write happens, with nothing to revoke (nobody is
// admitted, so no lease and no hold exist), and the stopped state is what drops the call's
// talk load: the ledger reads it for a waiting call (capacity_open.go waitingShape), so the
// opener's next poll is judged without transcription, in the same call, beside the guests
// already waiting in it, with nothing of its funding changed. The state records no opening
// (transcriptOpening): a call's start is its admission, which has not come, and the stranded
// close measures 25 hours from the opening (transcript_delivery.go transcriptEnd), so an
// opening stamped while the call waited would close a call that waited long before it ended.
// The admission's reader write records it (recordTranscriptReader). Regression test:
// TestStartingAWaitingCallWithoutTranscription (capacity_open_db_test.go).
//
// # Pauses (noteUncoveredSpeech, noteTranscriptPause)
//
// A pause is time when somebody in the call could have been transcribed and no live lease
// covered the room: the worker was down or over capacity. The processing journal's
// CoveredUntil says how far the worker's last answer covered the room; a grant or a no-track
// answer more than TranscriptPauseThreshold past it notes the uncovered time, restricted to
// when a seat with speech authority was in the call (speechSpans). A room nobody in it can be
// transcribed in is not discovered by the worker, so its coverage lapses without an outage,
// and that time is not noted. An outage running into the call's end is the close's to note:
// no worker answer comes after the end to note it here, so the per-minute pass
// (transcript_delivery.go, closeTranscript) applies the same rule (uncoveredSpeech) from
// CoveredUntil to the call's end, in the write that closes the transcript.

// transcriptGapLimit bounds the pauses one transcript notes: past it a new pause merges into
// the last one (addTranscriptGap). A stop and a reached bound are each noted once, beside it.
const transcriptGapLimit = 100

// transcriptionNotOn refuses a stop in a call that is not transcribed: the request is well
// formed but the call's state refuses it.
func transcriptionNotOn() error {
	return callrules.Refuse(callrules.ErrConflict, "transcription_not_on", "this call is not being transcribed")
}

// saveTranscriptLine saves one published segment under its receive sequence: the room, the
// speaking seat and its Callkey, the seat's name as the lease stamped it (never the worker's),
// the track generation, the sample positions and the words, received at now. The caller holds
// the room gate and wrote the receipt naming the sequence first (the file note); saving the
// same segment again is success, so a duplicate's repair can call it unconditionally.
func (s *Service) saveTranscriptLine(ctx context.Context, room roomRow, seat seatRow, track processingTrack, ev processingEvent, sequence int64, now time.Time) error {
	kind := seat.Kind
	if kind == "" {
		kind = string(callrules.KindPerson)
	}
	g := transcriptSegment{ID: callrules.TranscriptSegmentID(room.ID, sequence), SiteID: room.SiteID, OwnerUserID: room.OwnerUserID, RoomID: room.ID, TrackID: track.TrackID, SegmentID: ev.SegmentID, SpeakerSeatID: seat.ID, SpeakerKeyID: seat.KeyID, SpeakerName: track.DisplayName, SpeakerKind: kind, Language: ev.Language, Text: ev.Text, Sequence: sequence, Epoch: track.Epoch, StartSample: ev.StartSample, EndSample: ev.EndSample, ReceivedAt: now}
	return s.store.saveTranscriptSegment(ctx, room.OwnerUserID, room.AccountID, g)
}

// stopTranscription is the host control stop_transcription (the file note). Idempotent: a
// stopped transcript is not written again. It is refused transcription_not_on in a call that
// is not transcribed.
func (s *Service) stopTranscription(ctx context.Context, h acting) error {
	release, err := s.gates(ctx, roomGate(h.room.ID))
	if err != nil {
		return err
	}
	oldIdentity := ""
	defer func() {
		release()
		if oldIdentity != "" {
			s.disconnectProcessing(ctx, h.room, oldIdentity)
		}
	}()
	fresh := memql.ContextWithFreshRead(ctx)
	room, err := s.stillHost(fresh, h)
	if err != nil {
		return err
	}
	if _, transcribed := roomTranscription(room); !transcribed {
		return transcriptionNotOn()
	}
	owner, siteAccount, now := room.OwnerUserID, room.AccountID, s.now()
	t, err := s.store.transcriptState(fresh, owner, siteAccount, room.ID)
	if err != nil {
		return err
	}
	if t == nil {
		// A transcribed call whose first admission did not get to write the state (its
		// reader write failed), or whose opener stops it while the call waits for capacity
		// (host.go's one exception: nobody is admitted yet), is stopped all the same: the
		// state is written stopped, and later admissions record their readers into it. A
		// waiting call records no opening yet (transcriptOpening).
		t = &transcriptState{ID: room.ID, SiteID: room.SiteID, RoomID: room.ID, Status: "open", OpenedAt: transcriptOpening(room)}
	}
	switch t.Status {
	case "closed":
		return transcriptionNotOn()
	case "open":
		t.Status, t.StoppedAt = "stopped", now
		addTranscriptGap(t, callrules.TranscriptGap{Kind: "stopped", From: transcriptStamp(now)})
		t.recomputeDue(nil)
		if err := s.store.saveTranscriptState(fresh, owner, siteAccount, t, now); err != nil {
			return err
		}
	}
	// THE CALL'S TALK LOAD IS FREED ONCE ITS TRANSCRIPT IS STOPPED (capacity_open.go): the
	// stopped state is written above and a stop is never undone, so the ledger gives the
	// call's transcription room to other calls. After the state, for the write order a
	// hold's removal keeps. Best effort and outside commerceGlobalGate: lowering a hold can
	// only make a decision that raced it count too much, never take what a call holds, and a
	// failure leaves the hold counting too much until the call ends and its hold goes. A call
	// that waits for capacity has no hold, so this changes no row: its talk load is dropped by
	// the stopped state itself, which the ledger reads for a waiting call (waitingShape), so
	// the opener's next poll, under this room's gate, is judged without it, and the hold its
	// admission writes carries none.
	if err := s.store.setHoldTalkLoad(fresh, roomHoldID(room.ID), 0); err != nil {
		s.logger.Warn("calls: a stopped transcript's talk load was not released from its call's capacity hold",
			"room", room.ID, "err", err)
	}
	// THE STATE FIRST, THEN THE LEASE. The stopped state is what every publish and renewal
	// reads (seatSpeechAllowed, seatAuthorities), so from this write on no transcript is
	// accepted or saved on any replica. The journal revoke is what cuts the media: a stop
	// withdraws the speech authority of every seat still in the call, and the rotation rule
	// (processingLease) answers a withdrawal by ending the lease and disconnecting its sampler,
	// the guarantee that a worker loses media it lost authority for. Doing it here, at once,
	// rather than leaving it to the next renewal up to ten seconds away, is the "Transcribing"
	// indicator going off meaning the worker hears nobody. A lease holding no speech (cameras
	// only, or none) lost nothing and is left alone. A stop retried after its state write
	// landed and its revoke did not reaches here again and finishes the revoke. The sampler is
	// disconnected even if the journal write below fails: the state already withdrew its
	// authority, so reconciliation no longer exempts it (processingSampler) and the next
	// renewal rotates the lease anyway.
	j, err := s.store.processing(fresh, owner, siteAccount, room.ID)
	if err != nil || j == nil || j.Lease.ID == "" || !slices.ContainsFunc(j.Lease.Tracks, func(track processingTrack) bool { return track.TranscriptionAllowed }) {
		return err
	}
	oldIdentity = j.Lease.Identity
	j.revoke()
	return s.store.saveProcessing(fresh, owner, siteAccount, j, now)
}

// noteTranscriptPause records time a reader should not take as silence on the room's
// transcript (callrules.TranscriptGap): a "paused" stretch from..to, or, with a zero to, the
// moment the transcript reached a bound ("limit"). The caller holds the room gate; the state is
// read fresh and written at a version after the one read. A call with no transcript state,
// or a gap addTranscriptGap does not take, writes nothing.
func (s *Service) noteTranscriptPause(ctx context.Context, owner, siteAccount string, room roomRow, from, to time.Time, kind string) error {
	fresh := memql.ContextWithFreshRead(ctx)
	t, err := s.store.transcriptState(fresh, owner, siteAccount, room.ID)
	if err != nil || t == nil {
		return err
	}
	if !addTranscriptGap(t, callrules.TranscriptGap{Kind: kind, From: transcriptStamp(from), To: transcriptStamp(to)}) {
		return nil
	}
	t.recomputeDue(nil)
	return s.store.saveTranscriptState(fresh, owner, siteAccount, t, s.now())
}

// addTranscriptGap adds one gap to a state's list, reporting whether the list changed. A stop
// and a reached bound are noted once each (a stop is final, and past the bound nothing more is
// saved). A pause is noted only while the transcript is open and has not reached its bound,
// since a pause after either would describe time nothing could have been saved in. A pause
// that starts at or before the end of the last pause extends it: that is a note retried after
// a failed lease write, which must not count the same outage twice. Past transcriptGapLimit
// gaps a new pause merges into the last one, so the list stays bounded at the cost of
// overstating that last pause. A closed transcript takes nothing.
func addTranscriptGap(t *transcriptState, g callrules.TranscriptGap) bool {
	if t.Status == "closed" {
		return false
	}
	noted := func(kind string) bool {
		return slices.ContainsFunc(t.Gaps, func(o callrules.TranscriptGap) bool { return o.Kind == kind })
	}
	switch g.Kind {
	case "stopped", "limit":
		if noted(g.Kind) {
			return false
		}
		t.Gaps = append(t.Gaps, g)
		return true
	case "paused":
		from, okFrom := transcriptParse(g.From)
		to, okTo := transcriptParse(g.To)
		if t.Status != "open" || noted("limit") || !okFrom || !okTo || from.IsZero() || !to.After(from) {
			return false
		}
		n := len(t.Gaps)
		if n > 0 && t.Gaps[n-1].Kind == "paused" {
			last := &t.Gaps[n-1]
			if lastTo, ok := transcriptParse(last.To); ok && (!from.After(lastTo) || n >= transcriptGapLimit) {
				if !to.After(lastTo) {
					return false
				}
				last.To = g.To
				return true
			}
		}
		if n >= transcriptGapLimit {
			return false
		}
		t.Gaps = append(t.Gaps, g)
		return true
	}
	return false
}

// noteUncoveredSpeech is the pause rule at a worker's answer (processingLease, a grant or a
// no-track answer), under the room gate, before the answer advances CoveredUntil: when the
// answer comes more than TranscriptPauseThreshold after coveredUntil (the room's opening for a
// room no worker has answered yet), each stretch of that time in which somebody could have
// been transcribed (speechSpans) and that is itself longer than the threshold is noted as a
// pause. Seats, authority and t are the lease's own fresh reads. Only an open transcript has
// pauses.
//
// WHY THE SPANS. A room nobody in it can be transcribed in -- everyone left while a booked
// call waits for its host, nobody admitted yet, the only seat left lost its sign-in -- is not
// discovered by the worker (handleProcessingRooms), so CoveredUntil stops advancing although
// nothing is wrong; when a speaker arrives the grant finds a long lapse that is not an
// outage. The spans keep exactly the uncovered time when a seat with speech authority was in
// the call, so a worker that is merely not needed notes nothing, and a speaker who left during
// a real outage counts until they left.
func (s *Service) noteUncoveredSpeech(ctx context.Context, room roomRow, seats []seatRow, authority map[string]seatAuthority, t *transcriptState, coveredUntil, now time.Time) error {
	for _, span := range uncoveredSpeech(room, seats, authority, t, coveredUntil, now) {
		if err := s.noteTranscriptPause(ctx, room.OwnerUserID, room.AccountID, room, span.from, span.to, "paused"); err != nil {
			return err
		}
	}
	return nil
}

// uncoveredSpeech is the pause rule's answer (noteUncoveredSpeech's note): the stretches of
// [coveredUntil, now] -- from the room's opening for a room no worker answered -- in which
// somebody could have been transcribed (speechSpans), each longer than TranscriptPauseThreshold,
// when the whole lapse is. Nothing for a transcript that is not open. Pure: the worker's answer
// notes these at once, and the transcript's close (transcript_delivery.go) notes the ones that
// ran into the call's end, with now as the end, inside the same write that closes it.
func uncoveredSpeech(room roomRow, seats []seatRow, authority map[string]seatAuthority, t *transcriptState, coveredUntil, now time.Time) []transcriptSpan {
	if t == nil || t.Status != "open" {
		return nil
	}
	from := coveredUntil
	if from.IsZero() {
		from = room.callStart()
	}
	if from.IsZero() || now.Sub(from) <= callrules.TranscriptPauseThreshold {
		return nil
	}
	var out []transcriptSpan
	for _, span := range speechSpans(seats, authority, t, from, now) {
		if span.to.Sub(span.from) > callrules.TranscriptPauseThreshold {
			out = append(out, span)
		}
	}
	return out
}

// transcriptSpan is a stretch of time, from..to.
type transcriptSpan struct{ from, to time.Time }

// speechSpans is when, within [from, to], somebody in the call could have been transcribed,
// merged and in order. A seat in the call now counts from its admission (JoinedAt) while it
// has speech authority now (seatAuthorities); a seat that has left counts from its admission to
// its leaving when its latest join recorded the agreement and its Callkey is a reader -- the
// authority it had while there, whatever withdrew it since. KNOWN LIMITATIONS: a seat row
// keeps only its latest stint, so an earlier stint of a seat that rejoined is not seen; a seat
// still in the call that lost its speech authority before the grant (its sign-in or grant was
// revoked, say) contributes no span for the outage, though it could have been transcribed for
// part of it, because authority is judged as it stands now; and a waiting seat never admitted
// counts nothing.
func speechSpans(seats []seatRow, authority map[string]seatAuthority, t *transcriptState, from, to time.Time) []transcriptSpan {
	var spans []transcriptSpan
	for _, seat := range seats {
		if seat.JoinedAt.IsZero() {
			continue
		}
		start, end := seat.JoinedAt, to
		switch {
		case seat.occupying():
			if seat.Identity == "" || !authority[seat.Identity].Speech {
				continue
			}
		case seat.LeftAt.After(seat.JoinedAt) && seat.TranscriptNotice != "" && seat.KeyID != "" && slices.Contains(t.Readers, seat.KeyID):
			end = seat.LeftAt
		default:
			continue
		}
		if start.Before(from) {
			start = from
		}
		if end.After(to) {
			end = to
		}
		if end.After(start) {
			spans = append(spans, transcriptSpan{from: start, to: end})
		}
	}
	sort.Slice(spans, func(a, b int) bool { return spans[a].from.Before(spans[b].from) })
	var merged []transcriptSpan
	for _, span := range spans {
		if n := len(merged); n > 0 && !span.from.After(merged[n-1].to) {
			if span.to.After(merged[n-1].to) {
				merged[n-1].to = span.to
			}
			continue
		}
		merged = append(merged, span)
	}
	return merged
}

// transcriptCallStatus is what an occupying seat of a transcribed call is told about its
// transcript (callrules.TranscriptCallStatus): "on" while it is open -- or has no state yet,
// which the agreement treats as open too (transcriptAgreementApplies) -- and "stopped", with
// when, after a host stopped it. HistoryID is the seat's own Callkey's history entry for the
// call, derived exactly as roomHistory derives it (historySource), so it needs no read and
// names the entry the history transcript actions take. Nil for a call that is not
// transcribed, a seat with no Callkey (no history entry to name; the client refuses an empty
// id) and a closed transcript, which an open call never has. A read; the caller passes a
// fresh context.
func (s *Service) transcriptCallStatus(ctx context.Context, room roomRow, seat seatRow, pepper []byte) (*callrules.TranscriptCallStatus, error) {
	if _, transcribed := roomTranscription(room); !transcribed || seat.KeyID == "" || !seat.occupying() {
		return nil, nil
	}
	t, err := s.store.transcriptState(ctx, room.OwnerUserID, room.AccountID, room.ID)
	if err != nil {
		return nil, err
	}
	kind, source := historySource(room)
	out := &callrules.TranscriptCallStatus{Status: "on", HistoryID: historyID(pepper, room.SiteID, seat.KeyID, kind, source)}
	switch {
	case t == nil || t.Status == "open":
	case t.Status == "stopped":
		out.Status, out.StoppedAt = "stopped", transcriptStamp(t.StoppedAt)
	default:
		return nil, nil
	}
	return out, nil
}
