package calls

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strconv"
	"time"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/component/secret"
)

// transcript_history.go -- a transcribed call's transcript after the call: who reads it and
// how, the email request, "Remove my words", the host's removal of a reader, what History
// says of it, and what an agent reads (design record 2026-11-29-transcripts.md sections 4, 7,
// 8, 9 and 10, decisions 3 and 6; Task E6). Regression tests: transcript_history_db_test.go
// (database, with a second Service holding none of the first one's state) and
// component/server calls_transcript_handler_test.go (the wire).
//
// Everything here is an action on the existing POST /calls/history route, or the agent
// route's transcript action: no new route. Every answer is a JSON object carrying
// `transcript` (callrules.HistoryTranscript), never an empty body.
//
// # Who reads
//
// A reader is a Callkey recorded in the state's Readers when one of its seats was admitted
// (transcript_readers.go), that the host has not taken off (RemovedReaders), asking through
// its own history entry for the call, which must not be archived: archiving is how a person
// ends their own access (design section 6), and restoring the entry gives it back while the
// transcript lasts. transcriptForHistory decides it, reading the entry's room and the state
// fresh on whichever replica asks. A Callkey with no entry for the call -- one whose seats only
// waited in the lobby, or another Callkey naming somebody else's entry -- finds nothing
// (ErrNotFound), and one with an entry that is no reader is refused transcript_not_reader.
//
// The transcript is read only once it closed (the per-minute pass closes it ten minutes after
// the call, transcript_delivery.go): before that an answer is "pending" with when it will be
// available and no line; once the state is gone (deleted 30 days after the call by the native purge, Task E7)
// it is "unavailable". THE 30-DAY PROMISE HOLDS AT READ TIME: a state past its deleteAt reads
// exactly as a deleted one (transcriptExpired), lines, History summary and all, however late
// the purge runs. A participant who removed their words still reads everyone else's.
//
// # Reading, paged
//
// transcript_read answers one page: the sequences cursor..cursor+TranscriptReadPage-1, at most
// LastSequence (copied onto the state at the close), each read by its derived id
// (TranscriptSegmentID), in receive order. A sequence with no row -- a publication that failed
// before its receipt -- is skipped, and so is every line of a Callkey that removed its words,
// at once, whether or not the purge has deleted its rows yet. A page also stops early before
// it holds transcriptReadPageBytes of encoded lines, so the transcript's 512 KiB of text can
// never make one answer too large to read (the Callkey app refuses an answer over 512,000
// characters); the cursor then names the first line it left out. The cursor is the next
// sequence, in decimal, absent after the last page. A page therefore holds at most
// TranscriptReadPage lines, possibly none, and each takes at most two reads by id.
//
// # The email request (requestTranscriptEmail)
//
// A reader asks for its own copy until the transcript closes (transcript_closed after; the
// per-minute pass sends it from the close on, transcript_delivery.go): the address, checked as
// an invitation's recipient and
// lowercased, is sealed (sealBookingEmail) on the reader's delivery row
// (TranscriptDeliveryID(room, key)) and the Callkey joins the state's EmailKeys, which is how
// the pass finds it. One address per Callkey per call: a second request replaces the address
// and the request time, and the same address again writes nothing. The status shows the
// address and the delivery's status to that Callkey alone; an agent never sees it.
//
// # Remove my words (removeTranscriptWords)
//
// After leaving, and until the transcript closes (transcript_closed after: copies may already
// have been emailed), a participant removes everything their Callkey's seats said in the call,
// an agent's seats delegated by that Callkey included (decision 3). It is refused
// transcript_remove_in_call while any seat of the Callkey occupies the room: leaving is how a
// person stops being transcribed, so a removal never has later speech to exclude (design
// section 4). It must be acknowledged, as archiving is. It records a removal on the state:
// the Callkey, when, and Through, the room's current receive sequence read from its processing
// rate row (the state's LastSequence is only written at the close), which bounds the segments
// the purge deletes (Task E7). From that write on: every read leaves the Callkey's lines out;
// the speech rules refuse its in-flight segments and lease no microphone of a seat of it, a
// rejoin included (seatSpeechStands reads Removals), so nothing of it is saved again in this
// call; and the state stays due until the purge marks the removal done. A second removal
// writes nothing.
//
// # The host's removal (transcriptReaderRemoved)
//
// When the host removes a seat (removeGated, under the room gate), its Callkey is taken off
// the readers (RemovedReaders) and its pending email is cancelled, the address cleared,
// unless another seat of the same Callkey still occupies the call: readers are Callkeys, and a
// Callkey still in the call -- the host removing their own agent, a guest whose agent was
// removed -- keeps reading the call everyone in it reads, and keeps being transcribed. The
// removal of its last seat takes it off. A Callkey that is no reader (its seats only waited)
// read nothing and asked for nothing, so nothing is recorded for it and it spends no state
// bytes. Readers keeps the record of who was one. From then on the Callkey reads nothing, asks
// for nothing, and its in-flight segments are refused (seatSpeechStands reads RemovedReaders).
// An agent seat the host removes takes its grant off AgentGrants in any case, its person's
// seat in the call or not: the agent is the participant removed, and its grant is what it
// reads through (final engine review, E6 M9).
//
// THIS RECORD IS WRITTEN BEFORE THE SEAT, the state first and then the delivery, each part
// skipped once done. A failure leaves the seat in the call and in the host's roster, so the
// host removes it again and the retry finishes what is left; once the seat is written, the
// identity is disconnected whatever fails after it (remove). The state goes first so that a
// failure between the two never leaves a reader whose request was cancelled: a removed
// reader's still-pending delivery is never sent (the per-minute pass asks the reader rules
// again under the room gate and cancels it, and asks them again before every part it sends:
// transcript_delivery.go, TestCancelledRequestIsNotSent), and the retry cancels it too. KNOWN LIMITATION: a Callkey taken off stays off
// for the rest of the call, even if a host later admits another seat of it.
//
// # Across nodes
//
// Nothing here lives in process memory. The email request and the removal take the history
// entry's gate and the room's gate together (s.gates sorts them; no other path holds a room
// gate while it takes an entry gate), then read the session, the entry, the room, the state,
// the seats, the rate row and the delivery again, fresh, and write the state and the delivery
// at a version after the one they read (memql#5431: a lock, a fresh read and a fence). The
// room gate is what every publish, admission, stop and host removal holds, so a removal's
// Through and a publish's sequence are ordered, and the pass's close (transcript_delivery.go,
// under the same room gate) cannot interleave with a request. Reads take no gate; they read fresh and check
// the session again before answering, as History does.

// transcriptReadPageBytes bounds the encoded lines of one transcript_read page (the file note).
const transcriptReadPageBytes = 262_144

// transcriptNotReader refuses a Callkey that may not read this call's transcript (the file
// note): it never was a reader, the host removed it, or its history entry is archived.
func transcriptNotReader() error {
	return callrules.Refuse(callrules.ErrForbidden, "transcript_not_reader", "this Callkey cannot read this call's transcript")
}

// transcriptClosed refuses a request the transcript no longer takes: an email request or a
// removal after it closed.
func transcriptClosed() error {
	return callrules.Refuse(callrules.ErrConflict, "transcript_closed", "this call's transcript has closed")
}

// transcriptRemoveInCall refuses a removal while a seat of the Callkey is still in the call.
func transcriptRemoveInCall() error {
	return callrules.Refuse(callrules.ErrConflict, "transcript_remove_in_call", "leave the call before removing your words")
}

// transcriptCursorValid is the shape of a transcript_read cursor: absent, or a sequence in
// canonical decimal (no sign, no leading zero). Its range is checked against the transcript.
func transcriptCursorValid(c string) bool {
	if c == "" {
		return true
	}
	if len(c) > 9 || c[0] == '0' {
		return false
	}
	for _, r := range c {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// historyRoom is the room a history entry names: its own for a room entry, its booking's once
// the booking opened one. Nil for a booking that never opened a room. The room must be this
// site's and, for a booking entry, the booking's own.
func (s *Service) historyRoom(ctx context.Context, h keyHolder, entry historyRow) (*roomRow, error) {
	roomID := entry.SourceID
	switch entry.SourceKind {
	case "room":
	case "booking":
		b, err := s.store.bookingByID(ctx, h.site.OwnerUserID, h.site.AccountID, entry.SourceID)
		if err != nil {
			return nil, err
		}
		if b == nil || b.SiteID != h.site.SiteID || b.RoomID == "" {
			return nil, nil
		}
		roomID = b.RoomID
	default:
		return nil, callrules.ErrNotFound
	}
	room, err := s.store.roomByID(ctx, h.site.OwnerUserID, h.site.AccountID, roomID)
	if err != nil || room == nil {
		return nil, err
	}
	if room.SiteID != h.site.SiteID || room.OwnerUserID != h.site.OwnerUserID || (entry.SourceKind == "booking" && room.ScheduledCallID != entry.SourceID) {
		return nil, callrules.ErrNotFound
	}
	return room, nil
}

// transcriptForHistory decides whether the entry's Callkey reads its call's transcript (the
// file note, "Who reads"), and answers the transcript state and the room. An archived entry is
// no reader; a call that is not transcribed refuses transcription_not_on. A nil state with no
// error is a transcribed call with no transcript to read: deleted, past its deletion deadline,
// or (while the room is open) not yet written by a first admission; nobody is a reader of it.
// The caller passes a fresh context.
func (s *Service) transcriptForHistory(ctx context.Context, h keyHolder, entry historyRow) (*transcriptState, roomRow, error) {
	if !entry.ArchivedAt.IsZero() {
		return nil, roomRow{}, transcriptNotReader()
	}
	room, err := s.historyRoom(ctx, h, entry)
	if err != nil {
		return nil, roomRow{}, err
	}
	if room == nil {
		return nil, roomRow{}, transcriptionNotOn()
	}
	if _, transcribed := roomTranscription(*room); !transcribed {
		return nil, *room, transcriptionNotOn()
	}
	t, err := s.store.transcriptState(ctx, h.site.OwnerUserID, h.site.AccountID, room.ID)
	if err != nil || t == nil {
		return nil, *room, err
	}
	// Past its deadline the transcript is deleted for every reader, whether or not the purge
	// has reached it yet (the file note: the 30-day promise holds at read time).
	if transcriptExpired(t, s.now()) {
		return nil, *room, nil
	}
	if !slices.Contains(t.Readers, h.row.KeyID) || slices.Contains(t.RemovedReaders, h.row.KeyID) {
		return nil, *room, transcriptNotReader()
	}
	return t, *room, nil
}

// transcriptExpired reports whether a transcript is past its deletion deadline (set at the
// close, 30 days after the call), when it reads as deleted.
func transcriptExpired(t *transcriptState, now time.Time) bool {
	return t != nil && !t.DeleteAt.IsZero() && !now.Before(t.DeleteAt)
}

// transcriptHistoryEntry is the session's own history entry by id. A seat's session names its
// entry before History has necessarily written it (transcriptCallStatus derives the id, and
// the projection after a join is bounded and best effort), so an entry not found yet is
// projected from the session's current or most recent seat, as History's first read does,
// and asked again. Somebody else's entry is still not found.
func (s *Service) transcriptHistoryEntry(ctx context.Context, h keyHolder, id string) (*historyRow, error) {
	row, err := s.ownedHistory(ctx, h, id)
	if !errors.Is(err, callrules.ErrNotFound) {
		return row, err
	}
	if err := s.observeCurrentHistory(ctx, h); err != nil {
		return nil, err
	}
	return s.ownedHistory(ctx, h, id)
}

// transcriptHistoryAction runs a transcript history action, its fields already checked
// (HistoryAction).
func (s *Service) transcriptHistoryAction(ctx context.Context, sess callrules.Session, h keyHolder, req callrules.HistoryActionRequest) (callrules.HistoryActionResult, error) {
	none := callrules.HistoryActionResult{}
	entry, err := s.transcriptHistoryEntry(ctx, h, req.ID)
	if err != nil {
		return none, err
	}
	var out *callrules.HistoryTranscript
	switch req.Action {
	case "transcript_status", "transcript_read":
		out, err = s.readTranscript(ctx, sess, h, *entry, req.Action == "transcript_read", req.Cursor, "")
	case "transcript_email":
		mailbox, _ := callrules.InvitationRecipient(req.Email)
		out, err = s.transcriptRequest(ctx, sess, h, *entry, func(fresh context.Context, t *transcriptState, room roomRow) error {
			return s.requestTranscriptEmail(fresh, h, t, room, mailbox)
		})
	case "transcript_remove":
		out, err = s.transcriptRequest(ctx, sess, h, *entry, func(fresh context.Context, t *transcriptState, room roomRow) error {
			return s.removeTranscriptWords(fresh, h, t, room)
		})
	default:
		err = callrules.ErrInvalid
	}
	if err != nil {
		return none, err
	}
	return callrules.HistoryActionResult{Transcript: out}, nil
}

// readTranscript answers transcript_status, or with page a transcript_read page from cursor,
// for the entry's Callkey. grant is the agent's grant when an agent reads (agentTranscript): it
// must be one of the transcript's AgentGrants, and the answer carries no email. Reads take no
// gate; the session (and an agent's grant) is checked again after the reads, so authority lost
// meanwhile receives nothing.
func (s *Service) readTranscript(ctx context.Context, sess callrules.Session, h keyHolder, entry historyRow, page bool, cursor, grant string) (*callrules.HistoryTranscript, error) {
	fresh := memql.ContextWithFreshRead(ctx)
	t, room, err := s.transcriptForHistory(fresh, h, entry)
	if err != nil {
		return nil, err
	}
	// AN AGENT READS ONLY A CALL ITS OWN GRANT'S SEAT WAS ADMITTED TO (decision 3, the plan's
	// ruling): its Callkey being a reader, through its person or another of its agents, is not
	// enough. With no state there is no transcript to guard, and no line in the answer.
	if grant != "" && t != nil && !slices.Contains(t.AgentGrants, grant) {
		return nil, transcriptNotReader()
	}
	out := transcriptAnswer(entry, room, t, h.row.KeyID)
	if grant == "" {
		if err := s.transcriptEmailOf(fresh, h, room, out); err != nil {
			return nil, err
		}
	}
	if page && out.Status == "available" {
		if out.Lines, out.Cursor, err = s.transcriptPage(fresh, h.site.OwnerUserID, h.site.AccountID, room.ID, t, cursor); err != nil {
			return nil, err
		}
	}
	if err := s.recheckHistoryAuthority(fresh, sess, h); err != nil {
		return nil, err
	}
	return out, nil
}

// transcriptAnswer is what the entry's Callkey is told of the transcript, its email and lines
// aside: "pending" until the close, with when it will be available once the call ended (the
// pass closes it within a minute of that); "available" after, with its deletion deadline and
// gaps; "unavailable" when there is no state (deleted) for a call that ended. The count of
// participants who removed their words never names them; WordsRemoved is this Callkey's own.
func transcriptAnswer(entry historyRow, room roomRow, t *transcriptState, key string) *callrules.HistoryTranscript {
	out := &callrules.HistoryTranscript{Title: entry.Title, StartedAt: transcriptStamp(room.OpenedAt), EndedAt: transcriptStamp(room.EndedAt)}
	switch {
	case t == nil && room.open():
		out.Status = "pending"
	case t == nil:
		out.Status = "unavailable"
	case t.Status == "closed":
		out.Status, out.DeleteAt, out.Gaps = "available", transcriptStamp(t.DeleteAt), t.Gaps
	default:
		out.Status = "pending"
		if !room.open() && !room.EndedAt.IsZero() {
			out.AvailableAt = transcriptStamp(room.EndedAt.Add(callrules.TranscriptCloseDelay))
		}
	}
	if t != nil {
		out.RemovedParticipants = len(t.Removals)
		out.WordsRemoved = slices.ContainsFunc(t.Removals, func(m transcriptRemoval) bool { return m.KeyID == key })
	}
	return out
}

// transcriptEmailOf adds the entry Callkey's own delivery, if it asked for one: the address it
// gave, opened from its seal while the send is pending, and the delivery's status. An address
// that no longer opens (the master key changed) is shown empty rather than failing the read.
func (s *Service) transcriptEmailOf(ctx context.Context, h keyHolder, room roomRow, out *callrules.HistoryTranscript) error {
	d, err := s.store.transcriptDelivery(ctx, h.site.OwnerUserID, h.site.AccountID, callrules.TranscriptDeliveryID(room.ID, h.row.KeyID))
	if err != nil || d == nil || d.KeyID != h.row.KeyID || d.RoomID != room.ID {
		return err
	}
	address := ""
	if d.SealedEmail != "" {
		opened, err := secret.Decrypt(d.SealedEmail)
		if err != nil {
			if s.logger != nil {
				s.logger.Warn("calls: a transcript delivery address no longer opens", "component", pluginName, "room", room.ID)
			}
		} else {
			address = opened
		}
	}
	out.Email = &callrules.HistoryTranscriptEmail{Address: address, Status: d.Status}
	return nil
}

// transcriptPage is one page of a closed transcript from cursor (the file note, "Reading,
// paged"): its lines and the next page's cursor, "" after the last. A cursor outside
// 1..LastSequence is refused.
func (s *Service) transcriptPage(ctx context.Context, owner, siteAccount, room string, t *transcriptState, cursor string) ([]callrules.TranscriptLine, string, error) {
	from := int64(1)
	if cursor != "" {
		n, err := strconv.ParseInt(cursor, 10, 64)
		if err != nil || n < 1 || n > t.LastSequence {
			return nil, "", callrules.Refuse(callrules.ErrInvalid, "cursor_invalid", "read the transcript again from its first page")
		}
		from = n
	}
	if t.LastSequence < from {
		return nil, "", nil
	}
	to := min(from+callrules.TranscriptReadPage-1, t.LastSequence)
	saved := make(map[int64]transcriptSegment, to-from+1)
	for batch := from; batch <= to; batch += 100 {
		ids := make([]string, 0, 100)
		for n := batch; n <= min(batch+99, to); n++ {
			ids = append(ids, callrules.TranscriptSegmentID(room, n))
		}
		rows, err := s.store.transcriptSegments(ctx, owner, siteAccount, ids)
		if err != nil {
			return nil, "", err
		}
		for _, g := range rows {
			if g.RoomID != room || g.ID != callrules.TranscriptSegmentID(room, g.Sequence) {
				return nil, "", accountRefusal("processing_unavailable")
			}
			saved[g.Sequence] = g
		}
	}
	lines := []callrules.TranscriptLine{}
	size, next := 0, to+1
	for n := from; n <= to; n++ {
		g, ok := saved[n]
		if !ok || slices.ContainsFunc(t.Removals, func(m transcriptRemoval) bool { return m.KeyID == g.SpeakerKeyID }) {
			continue
		}
		line := callrules.TranscriptLine{Sequence: n, At: transcriptStamp(g.ReceivedAt), Speaker: g.SpeakerName, Text: g.Text}
		encoded, err := json.Marshal(line)
		if err != nil {
			return nil, "", err
		}
		if len(lines) > 0 && size+len(encoded) > transcriptReadPageBytes {
			next = n
			break
		}
		lines, size = append(lines, line), size+len(encoded)
	}
	if next > t.LastSequence {
		return lines, "", nil
	}
	return lines, strconv.FormatInt(next, 10), nil
}

// transcriptRequest runs one of the writes a reader asks for (the email request, the removal)
// under the entry's and the room's gates (the file note, "Across nodes"), with the session,
// the entry, the room and the state read again fresh under them, and answers the transcript
// as it then stands. The state must still be one the Callkey reads and that is not closed.
func (s *Service) transcriptRequest(ctx context.Context, sess callrules.Session, h keyHolder, entry historyRow, write func(context.Context, *transcriptState, roomRow) error) (*callrules.HistoryTranscript, error) {
	room, err := s.historyRoom(memql.ContextWithFreshRead(ctx), h, entry)
	if err != nil {
		return nil, err
	}
	if room == nil {
		return nil, transcriptionNotOn()
	}
	release, err := s.gates(ctx, historyGate(entry.ID), roomGate(room.ID))
	if err != nil {
		return nil, err
	}
	defer release()
	fresh := memql.ContextWithFreshRead(ctx)
	if err := s.recheckHistoryAuthority(fresh, sess, h); err != nil {
		return nil, err
	}
	current, err := s.ownedHistory(fresh, h, entry.ID)
	if err != nil {
		return nil, err
	}
	t, again, err := s.transcriptForHistory(fresh, h, *current)
	if err != nil {
		return nil, err
	}
	if again.ID != room.ID {
		return nil, callrules.ErrConflict
	}
	// No state: while the room is open no admission has recorded a reader yet, so this
	// Callkey is none; once it ended, the transcript is long closed and deleted.
	if t == nil && again.open() {
		return nil, transcriptNotReader()
	}
	if t == nil || t.Status == "closed" {
		return nil, transcriptClosed()
	}
	if err := write(fresh, t, again); err != nil {
		return nil, err
	}
	out := transcriptAnswer(*current, again, t, h.row.KeyID)
	if err := s.transcriptEmailOf(fresh, h, again, out); err != nil {
		return nil, err
	}
	return out, nil
}

// requestTranscriptEmail records the Callkey's email request (the file note): the state first,
// so its EmailKeys never misses a delivery that exists (a key there with no delivery row is
// simply not pending), then the delivery with the sealed address. Under transcriptRequest's
// gates.
func (s *Service) requestTranscriptEmail(ctx context.Context, h keyHolder, t *transcriptState, room roomRow, mailbox string) error {
	owner, siteAccount, key, now := h.site.OwnerUserID, h.site.AccountID, h.row.KeyID, s.now()
	id := callrules.TranscriptDeliveryID(room.ID, key)
	d, err := s.store.transcriptDelivery(ctx, owner, siteAccount, id)
	if err != nil {
		return err
	}
	if d != nil && (d.KeyID != key || d.RoomID != room.ID) {
		return accountRefusal("processing_unavailable")
	}
	if d != nil && d.Status == "pending" && slices.Contains(t.EmailKeys, key) {
		if current, err := secret.Decrypt(d.SealedEmail); err == nil && current == mailbox {
			return nil
		}
	}
	sealed, err := sealBookingEmail(mailbox)
	if err != nil {
		return err
	}
	if !slices.Contains(t.EmailKeys, key) {
		t.EmailKeys = append(t.EmailKeys, key)
		// Open or stopped, the state is due whatever its deliveries say (recomputeDue).
		t.recomputeDue(nil)
		if err := s.store.saveTranscriptState(ctx, owner, siteAccount, t, now); err != nil {
			return err
		}
	}
	if d == nil {
		d = &transcriptDelivery{ID: id, SiteID: room.SiteID, RoomID: room.ID, KeyID: key}
	}
	// Before the close nothing was attempted, so a replaced request starts over.
	d.Status, d.SealedEmail, d.RequestedAt = "pending", sealed, now
	d.Attempts, d.Parts, d.NextAttemptAt, d.FinishedAt = 0, 0, time.Time{}, time.Time{}
	return s.store.saveTranscriptDelivery(ctx, owner, siteAccount, d, now)
}

// removeTranscriptWords records the Callkey's removal of its words (the file note, "Remove my
// words"). Under transcriptRequest's gates; the seats and the rate row are read fresh under
// the room gate every publish holds, so no segment of the Callkey can take a sequence past
// Through.
func (s *Service) removeTranscriptWords(ctx context.Context, h keyHolder, t *transcriptState, room roomRow) error {
	owner, siteAccount, key := h.site.OwnerUserID, h.site.AccountID, h.row.KeyID
	seats, err := s.store.seatsForRoom(ctx, owner, siteAccount, room.ID)
	if err != nil {
		return err
	}
	for _, seat := range seats {
		if seat.KeyID == key && seat.occupying() {
			return transcriptRemoveInCall()
		}
	}
	if slices.ContainsFunc(t.Removals, func(m transcriptRemoval) bool { return m.KeyID == key }) {
		return nil
	}
	rate, err := s.store.processingRate(ctx, owner, siteAccount, room.SiteID, room.ID)
	if err != nil {
		return err
	}
	through := int64(0)
	if rate != nil {
		through = rate.TranscriptSequence
	}
	now := s.now()
	t.Removals = append(t.Removals, transcriptRemoval{KeyID: key, At: now, Through: through})
	t.recomputeDue(nil)
	return s.store.saveTranscriptState(ctx, owner, siteAccount, t, now)
}

// transcriptReaderRemoved takes the Callkey of a seat the host is removing off the
// transcript's readers and cancels its pending email (the file note, "The host's removal").
// removeGated calls it under the room gate BEFORE the seat's removal is written, with room and
// the seats read fresh: the state first, then the delivery, each skipped once done, so a retry
// after a failure finishes what is left and a removal fully recorded writes nothing. The seat
// being removed still occupies the room here, so only the Callkey's other seats are asked.
//
// AN AGENT SEAT'S GRANT LEAVES AgentGrants WHATEVER ITS CALLKEY'S OTHER SEATS (design section 7;
// the final engine review's E6 M9 row). The agent is the participant the host removed, and its
// grant is what lets it read through the agent route (readTranscript); a Callkey still in the
// call through its person's seat keeps reading, as a person, but its removed agent no longer
// does. A host who admits the same agent again records its grant again (recordTranscriptReader):
// that admission is the host's own decision.
func (s *Service) transcriptReaderRemoved(ctx context.Context, room roomRow, seat seatRow, now time.Time) error {
	if _, transcribed := roomTranscription(room); !transcribed || seat.KeyID == "" {
		return nil
	}
	owner, siteAccount, key := room.OwnerUserID, room.AccountID, seat.KeyID
	grant := ""
	if seat.Kind == string(callrules.KindAgent) {
		grant = seatGrantID(seat.AgentData)
	}
	seats, err := s.store.seatsForRoom(ctx, owner, siteAccount, room.ID)
	if err != nil {
		return err
	}
	stays := slices.ContainsFunc(seats, func(other seatRow) bool { return other.ID != seat.ID && other.KeyID == key && other.occupying() })
	if stays && grant == "" {
		return nil
	}
	t, err := s.store.transcriptState(ctx, owner, siteAccount, room.ID)
	if err != nil || t == nil || t.Status == "closed" {
		return err
	}
	changed := false
	if grant != "" && slices.Contains(t.AgentGrants, grant) {
		t.AgentGrants = slices.DeleteFunc(slices.Clone(t.AgentGrants), func(g string) bool { return g == grant })
		changed = true
	}
	// A Callkey that is no reader never read or asked for anything: there is nothing to take
	// back, and recording it would only spend the state's bounded bytes. A Callkey still in the
	// call keeps reading.
	reader := !stays && slices.Contains(t.Readers, key)
	if reader && !slices.Contains(t.RemovedReaders, key) {
		t.RemovedReaders = append(t.RemovedReaders, key)
		changed = true
	}
	if changed {
		// Open or stopped, the state is due whatever its deliveries say (recomputeDue).
		t.recomputeDue(nil)
		if err := s.store.saveTranscriptState(ctx, owner, siteAccount, t, now); err != nil {
			return err
		}
	}
	if !reader || !slices.Contains(t.EmailKeys, key) {
		return nil
	}
	d, err := s.store.transcriptDelivery(ctx, owner, siteAccount, callrules.TranscriptDeliveryID(room.ID, key))
	if err != nil || d == nil || d.Status != "pending" {
		return err
	}
	d.Status, d.SealedEmail, d.NextAttemptAt, d.FinishedAt = "cancelled", "", time.Time{}, now
	return s.store.saveTranscriptDelivery(ctx, owner, siteAccount, d, now)
}

// historyAnswer is an entry as History lists it (historyReply), with its transcript summary.
func (s *Service) historyAnswer(ctx context.Context, h keyHolder, row historyRow) callrules.HistoryCall {
	reply := s.historyReply(h, row)
	reply.StillsServed = s.cameraStillsHistory(ctx, h, row)
	reply.Transcript = s.transcriptSummary(ctx, h, row)
	return reply
}

// transcriptSummary is a transcribed call's transcript as the entry's Callkey's History shows
// it (callrules.HistoryTranscriptSummary), nil for an entry of a call that is not transcribed:
// unavailable on an archived entry, and otherwise decided by transcriptSummaryOf from the
// entry's room and transcript state, read fresh. Only an entry marked Transcribed costs a
// read.
//
// A SUMMARY THAT CANNOT BE READ SAYS UNAVAILABLE. It is a read beside the entry, so a failure
// -- a state row that does not decode, a room that cannot be found -- is logged and degrades
// this entry's summary alone: it never fails the History list, nor reports a failure for a
// rename, archive or restore already written. The transcript actions read the same rows and
// still answer a failure.
func (s *Service) transcriptSummary(ctx context.Context, h keyHolder, row historyRow) *callrules.HistoryTranscriptSummary {
	if !row.Transcribed {
		return nil
	}
	unavailable := &callrules.HistoryTranscriptSummary{Status: "unavailable"}
	if !row.ArchivedAt.IsZero() {
		return unavailable
	}
	fresh := memql.ContextWithFreshRead(ctx)
	room, err := s.historyRoom(fresh, h, row)
	var t *transcriptState
	if err == nil && room != nil {
		t, err = s.store.transcriptState(fresh, h.site.OwnerUserID, h.site.AccountID, room.ID)
	}
	if err != nil {
		if s.logger != nil {
			s.logger.Warn("calls: a history entry's transcript summary could not be read; it says unavailable", "component", pluginName, "reason", failureReason(err))
		}
		return unavailable
	}
	if room == nil {
		return unavailable
	}
	if transcriptExpired(t, s.now()) {
		t = nil
	}
	return transcriptSummaryOf(*room, t, h.row.KeyID)
}

// transcriptSummaryOf: while the call runs, pending (a Callkey not yet a reader may still be
// admitted); once it ended, pending with when it will be available for a reader until the
// close, then available to a reader; unavailable to a Callkey that is no reader (its seats
// never got in) or that the host removed, and once the state is gone (t nil: deleted, or past
// its deadline).
func transcriptSummaryOf(room roomRow, t *transcriptState, key string) *callrules.HistoryTranscriptSummary {
	switch {
	case t == nil && room.open():
		return &callrules.HistoryTranscriptSummary{Status: "pending"}
	case t == nil || slices.Contains(t.RemovedReaders, key):
		return &callrules.HistoryTranscriptSummary{Status: "unavailable"}
	case room.open() && t.Status != "closed":
		return &callrules.HistoryTranscriptSummary{Status: "pending"}
	case !slices.Contains(t.Readers, key):
		return &callrules.HistoryTranscriptSummary{Status: "unavailable"}
	case t.Status == "closed":
		return &callrules.HistoryTranscriptSummary{Status: "available"}
	}
	out := &callrules.HistoryTranscriptSummary{Status: "pending"}
	if !room.EndedAt.IsZero() {
		out.AvailableAt = transcriptStamp(room.EndedAt.Add(callrules.TranscriptCloseDelay))
	}
	return out
}

// agentTranscript is the agent route's transcript action (decision 3): under the separately
// approved transcripts scope, which Agent has asked, one page of the transcript of a call in
// the delegating Callkey's history (id), for a call one of this grant's seats was admitted to
// (readTranscript), never with the person's email.
func (s *Service) agentTranscript(ctx context.Context, sess callrules.Session, d *delegationRow, id, cursor string) (callrules.HistoryActionResult, error) {
	none := callrules.HistoryActionResult{}
	if !historyIDValid(id) || !transcriptCursorValid(cursor) {
		return none, callrules.ErrInvalid
	}
	h, err := s.authenticatedKey(ctx, sess)
	if err != nil {
		return none, err
	}
	if h.row.KeyID != d.KeyID {
		return none, callrules.ErrNoSession
	}
	entry, err := s.transcriptHistoryEntry(ctx, h, id)
	if err != nil {
		return none, err
	}
	out, err := s.readTranscript(ctx, sess, h, *entry, true, cursor, d.ID)
	if err != nil {
		return none, err
	}
	return callrules.HistoryActionResult{Transcript: out}, nil
}
