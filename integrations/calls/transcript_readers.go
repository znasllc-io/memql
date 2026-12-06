package calls

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
)

// transcript_readers.go -- the transcript agreement at every join, and the readers recorded
// at admission (design record 2026-11-29-transcripts.md, sections 2, 7 and 10, decision 3;
// Task E3). Regression tests: transcript_consent_db_test.go.
//
// # The agreement
//
// A join into a transcribed call carries the version of the transcript notice the person
// agreed to (Confirmation.Transcript): every join, the host's start and every rejoin
// included, because the seat records what its latest join confirmed, as it records the
// terms version. Without it the join is refused transcription_consent_required before
// anything is written, and the client shows the notice and resubmits. Where it is asked:
//
//   - a join of a room that exists (joinGated), under the room's gate, after the room is
//     read fresh and before the join attempt is counted -- the attempt count is a write;
//   - an opening, Start or a booked call's first join (openRoom), under the opening's
//     gates and after the configuration's own refusals, before the first write. Both
//     openings also ask it once before a media room is placed (startConfigured,
//     joinBooking), so a refused opening takes no lock and places no room;
//   - an agent's: the confirmation it carries is its human-approved grant's declaration
//     (DelegationRequest.TranscriptNotice), and its join of its own booking takes the
//     paths above with it. A delegated start or schedule is refused before usage is
//     reserved (Agent) and again under the native gates against the fresh grant
//     (delegatedConfigurationAllowed); a guest agent's review request before it is recorded
//     (agentRequestJoin), so the host is never asked to review a join that would be refused,
//     and its join before its one-shot admission attempt is persisted (agentGuestJoin), so a
//     declaration lost after the review spends no host review;
//   - a booking an agent made opens only while its grant still carries the declaration
//     (joinBooking, bookingDeclarationAllowed, before a media room is placed): the agent
//     itself is refused transcription_consent_required, and a person opening it
//     agent_transcript_declaration_missing, since the grant lacks the agreement, not them.
//
// A stopped or closed transcript asks nothing: nobody is transcribed any more, and the host
// can stop transcription but never start it (design section 1), so a state that left
// "open" never returns to it. A call with no configuration, or one whose configuration
// does not decode, is not transcribed: processingRoomEligible leases nothing in it.
//
// THE SEAT RECORDS THE AGREEMENT ONLY WHERE IT APPLIED. A join into a call that is not
// being transcribed records an empty notice version even when a page sent one, so a seat
// never claims an agreement to a call that was not being transcribed at that join (the
// concept's rule). The lease asks the state as well as the seat (seatAuthorities,
// processing.go): speech needs the transcript open AND the seat's recorded agreement.
//
// # The readers
//
// A Callkey becomes a reader when one of its seats is admitted: right after the admission
// is written, under the same room gate, its key is added to the state's Readers, and an
// agent seat's grant to AgentGrants (the agent's seat carries the Callkey that delegated
// it, decision 3). A seat that only waits in the lobby is not, until a poll admits it.
// The first admission writes the state. Nothing lives in process memory: the state row,
// read fresh and written at a version after the one read, under the room gate every
// admission holds, is the one truth every replica reads (memql#5431: a lock, a fresh read
// and a fence, none alone).
//
// A FAILED READER WRITE FAILS THE JOIN after its admission was written. The seat stays
// admitted but is not transcribed (the lease takes speech only from a reader,
// seatAuthorities, plan ruling) until a later admission of it records the key: the
// client's retry rejoins (joinGated), and a poll that hands an admitted seat a fresh pass
// (pollGated) records it too, which is how a start whose reader write failed is healed by
// the start's own replay (configuredStartAnswer).

// roomTranscription is a room's configuration and whether it is a transcribed call. A
// room with no configuration (legacy pass and preview rooms) or one whose stored
// configuration does not decode is not: processingRoomEligible leases nothing in such a
// room, so nothing in it is transcribed and nobody needs to agree.
func roomTranscription(r roomRow) (callrules.CallConfiguration, bool) {
	c, err := decodeUsageConfig(r.UsageConfig)
	return c, err == nil && c.Transcription
}

// transcriptOpening is the opening a transcript state records: the call's start
// (roomRow.callStart), or none while the call waits for capacity, whose start is its
// admission, still to come. Only a waiting opener's stop writes a state before any
// admission (transcript_capture.go); the first admission records the opening then
// (recordTranscriptReader), and a state with none is measured from the room's
// (transcriptEnd).
func transcriptOpening(r roomRow) time.Time {
	if r.CapacityWaiting {
		return time.Time{}
	}
	return r.callStart()
}

// transcriptAgreementApplies is whether a join into a call needs the transcript agreement:
// a transcribed call whose transcript is open, or has no state yet (an opening's first
// admission writes it).
func transcriptAgreementApplies(c callrules.CallConfiguration, t *transcriptState) bool {
	return c.Transcription && (t == nil || t.Status == "open")
}

// transcriptConsentAllowed is the agreement rule (design section 2): nil when the call is
// not transcribed or its transcript is stopped or closed; otherwise the confirmation must
// carry the notice version the person agreed to. Its shape was checked where it arrived
// (checkJoiner, ValidDelegation); the version itself is the client's copy, recorded as
// sent (plan ruling), so it is not compared with a version the server holds.
func transcriptConsentAllowed(c callrules.CallConfiguration, t *transcriptState, confirm callrules.Confirmation) error {
	if !transcriptAgreementApplies(c, t) || confirm.Transcript != "" {
		return nil
	}
	return callrules.Refuse(callrules.ErrInvalid, "transcription_consent_required", "agree to this call being transcribed to join it")
}

// transcriptAgreed is the confirmation a seat records: the notice version where the
// agreement applied, and none where it did not (the file note).
func transcriptAgreed(c callrules.CallConfiguration, t *transcriptState, confirm callrules.Confirmation) callrules.Confirmation {
	if !transcriptAgreementApplies(c, t) {
		confirm.Transcript = ""
	}
	return confirm
}

// transcriptReaderLimit is the refusal of a Callkey that would be one reader too many
// (callrules.TranscriptReaderLimit): a bound of the call, as room_full is, so a conflict.
func transcriptReaderLimit() error {
	return callrules.Refuse(callrules.ErrConflict, "transcript_reader_limit", "this call's transcript has as many readers as it can take")
}

// transcriptJoinAllowed is the transcript part of a join's gate into a room that exists:
// joinGated asks it before the join attempt is counted, agentGuestJoin before its one-shot
// attempt is persisted, each under the room's gate and with the room read fresh. It reads
// the transcript state fresh, refuses a join without the agreement and one past the reader
// bound, and answers the confirmation the seat records. key is the joiner's Callkey: ""
// for a joiner who brings no session, whose new guest key is never yet a reader.
func (s *Service) transcriptJoinAllowed(ctx context.Context, room roomRow, key string, confirm callrules.Confirmation) (callrules.Confirmation, error) {
	c, transcribed := roomTranscription(room)
	if !transcribed {
		return transcriptAgreed(c, nil, confirm), nil
	}
	t, err := s.store.transcriptState(ctx, room.OwnerUserID, room.AccountID, room.ID)
	if err != nil {
		return confirm, err
	}
	if err := transcriptConsentAllowed(c, t, confirm); err != nil {
		return confirm, err
	}
	// THE READER BOUND REFUSES A JOIN BEFORE IT WRITES ANYTHING. A joiner whose Callkey
	// would be one reader too many is refused here, rather than admitted and then refused
	// by recordTranscriptReader with its seat already written and no pass handed out. A
	// waiter's own poll asks the same bound before its admission is written
	// (transcriptReaderAllowed, from answerWaiting), and recordTranscriptReader's refusal stays
	// the backstop. A closed transcript takes no reader, so it has no bound to reach.
	if t != nil && t.Status != "closed" && len(t.Readers) >= callrules.TranscriptReaderLimit && !slices.Contains(t.Readers, key) {
		return confirm, transcriptReaderLimit()
	}
	return transcriptAgreed(c, t, confirm), nil
}

// recordTranscriptReader records the Callkey of a seat just admitted to a transcribed call
// as a reader of its transcript (design section 7), and an agent seat's grant (decision 3).
// The caller has written the admission and still holds the room's gate, which every
// admission and every writer of the state holds. It writes the state if there is none
// (open, opened at the call's start), records the call's start on a state a waiting opener
// stopped before any admission (transcriptOpening), writes nothing when the key, the grant
// and the opening are already recorded, and refuses transcript_reader_limit past the
// bound. A seat with no Callkey (a legacy link-only seat) reads nothing; a closed
// transcript takes no reader -- an open room never has one, so that is a guard, not a
// path. A transcript that is stopped still takes readers: a seat admitted after the stop
// is in the call, and the notice everyone agreed to gives the transcript to everyone in
// the call, later joiners included.
func (s *Service) recordTranscriptReader(ctx context.Context, room roomRow, seat seatRow, now time.Time) error {
	if _, transcribed := roomTranscription(room); !transcribed || seat.KeyID == "" {
		return nil
	}
	t, grant, err := s.transcriptReaderOf(memql.ContextWithFreshRead(ctx), room, seat)
	if err != nil {
		return err
	}
	if t == nil {
		t = &transcriptState{ID: room.ID, SiteID: room.SiteID, RoomID: room.ID, Status: "open", OpenedAt: transcriptOpening(room)}
	}
	if t.Status == "closed" {
		return nil
	}
	// A state its waiting opener stopped before the call was admitted recorded no opening
	// (transcriptOpening); the first admission after it records the call's start.
	opening := t.OpenedAt.IsZero() && !room.CapacityWaiting
	if opening {
		t.OpenedAt = room.callStart()
	}
	newKey, newGrant, err := transcriptReaderChange(t, seat.KeyID, grant)
	if err != nil || !newKey && !newGrant && !opening {
		return err
	}
	if newKey {
		t.Readers = append(t.Readers, seat.KeyID)
	}
	if newGrant {
		t.AgentGrants = append(t.AgentGrants, grant)
	}
	// Open or stopped, the state is due whatever its deliveries say (recomputeDue), so
	// the deliveries need not be read here.
	t.recomputeDue(nil)
	return s.store.saveTranscriptState(ctx, room.OwnerUserID, room.AccountID, t, now)
}

// transcriptReaderAllowed asks, BEFORE an admission is written, the bound recordTranscriptReader
// would refuse after it: transcript_reader_limit when the seat's Callkey, or an agent seat's
// grant, would be one reader too many (transcriptReaderChange). answerWaiting asks it, under
// the room's gate, before a waiter's poll writes its admission (final engine review M2), as
// transcriptJoinAllowed asks the bound before a join writes anything; recordTranscriptReader's
// own refusal stays the backstop. A call that is not transcribed, a seat with no Callkey, a call
// with no transcript state yet and a closed transcript have no bound to reach.
func (s *Service) transcriptReaderAllowed(ctx context.Context, room roomRow, seat seatRow) error {
	if _, transcribed := roomTranscription(room); !transcribed || seat.KeyID == "" {
		return nil
	}
	t, grant, err := s.transcriptReaderOf(memql.ContextWithFreshRead(ctx), room, seat)
	if err != nil || t == nil || t.Status == "closed" {
		return err
	}
	_, _, err = transcriptReaderChange(t, seat.KeyID, grant)
	return err
}

// transcriptReaderOf reads what recording seat as a reader of its transcribed call decides
// from, fresh: the transcript state (nil when no admission has written it yet) and the grant
// of an agent seat.
//
// THE GRANT IS READ FROM THE STORED SEAT. An admission writes the agent's grant into the
// seat's agentData in the same decision (createSeat, or recordJoin on a re-entry), and the
// caller's copy of the seat may predate that write.
func (s *Service) transcriptReaderOf(fresh context.Context, room roomRow, seat seatRow) (*transcriptState, string, error) {
	grant := ""
	if seat.Kind == string(callrules.KindAgent) {
		stored, err := s.store.seatByID(fresh, room.OwnerUserID, room.AccountID, seat.ID)
		if err != nil {
			return nil, "", err
		}
		if stored != nil {
			grant = seatGrantID(stored.AgentData)
		}
	}
	t, err := s.store.transcriptState(fresh, room.OwnerUserID, room.AccountID, room.ID)
	return t, grant, err
}

// transcriptReaderChange is what recording a Callkey (key) and an agent seat's grant as
// readers of t adds -- each only when not recorded yet -- or transcript_reader_limit when
// either would pass the bound (callrules.TranscriptReaderLimit, for keys and grants alike).
func transcriptReaderChange(t *transcriptState, key, grant string) (newKey, newGrant bool, err error) {
	newKey = !slices.Contains(t.Readers, key)
	newGrant = grant != "" && !slices.Contains(t.AgentGrants, grant)
	if (newKey && len(t.Readers) >= callrules.TranscriptReaderLimit) || (newGrant && len(t.AgentGrants) >= callrules.TranscriptReaderLimit) {
		return false, false, transcriptReaderLimit()
	}
	return newKey, newGrant, nil
}

// seatGrantID is the grant an agent seat was admitted under, from the agentData its
// admission wrote (agentPresentation), or "" for a seat that carries none.
func seatGrantID(raw string) string {
	var b messageAgentBinding
	if len(raw) > 4096 || json.Unmarshal([]byte(raw), &b) != nil {
		return ""
	}
	return b.GrantID
}
