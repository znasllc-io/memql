package retention

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/uptrace/bun"
	callrules "github.com/znasllc-io/memql/component/calls"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/memql"
)

// calls_transcripts.go -- the native purge of a call's transcript (design record
// 2026-11-29-transcripts.md sections 4 and 6). Regression tests: calls_transcripts_db_test.go;
// integrations/calls transcript_purge_names_db_test.go pins the stateData names, payload keys
// and row ids read here against what the calls store writes.
//
// # Why deletion runs here
//
// The calls integration writes a transcript as versions of three @serverWritten concepts
// (integrations/calls transcript_store.go) and has no delete path: every write appends a
// version. Generic @retention cannot express the deadline either: it counts from each
// version's age, and a transcript lives until 30 days after its CALL ended, which only the
// close knows (it must record it as the state's deleteAt), so none of the three declares one. The
// design asks for a transcript's two deletions -- at its deadline, and "Remove my words" --
// to be one native purge of every row version (sections 4 and 6). This is that purge, beside
// retention's other native calls sweeps.
//
// # Why every version
//
// A version is a whole row. A segment's words (text, @secret) and a delivery's sealed address
// are in every version that carried them, so deleting only the newest would leave the older
// versions holding the same words. Every physical version of a removed row goes, and the
// purge then checks that none is left.
//
// # The emailed copies' part receipts (E8 fix round, M6 of its review)
//
// NOTHING DERIVED FROM A TRANSCRIPT'S WORDS OUTLIVES ITS DEADLINE (owner decision 2). Each part of
// a reader's emailed copy has a receipt, a v1:calls:invitationReceipt row that names the call and
// when a copy went, and whose newest version generic retention keeps for as long as the receipt
// lives (its @retention keeps the latest). The send keeps no hash of the words in it (its
// fingerprint names the part, integrations/calls transcriptPartFingerprint), and the deadline
// purge deletes every version of every part's receipt, so none of them outlives the transcript.
// Receipts of invitations to the call stay: no word of the transcript went into them, and their
// ids derive from nothing the purge holds.
//
// # Finding the rows without an index
//
// Nothing here adds an index or a lookup key to "MemoryNodes". The state's id is the room's
// id; a segment's id derives from (room, sequence) (callrules.TranscriptSegmentID) for each
// sequence 1..lastSequence; a delivery's from (room, Callkey) (callrules.TranscriptDeliveryID)
// for each Callkey on the state's emailKeys; and a part receipt's from (room, Callkey, part)
// (callrules.TranscriptPartReceiptID) for each such Callkey and each part from 1 to
// callrules.TranscriptMailPartLimit. That bound is the part bound: a copy's parts are reserved
// together in one minute's window of the site's transcript mail budget, so the send refuses a
// copy with more before it writes any receipt (integrations/calls sendTranscriptCopy), and a
// copy's parts are numbered from 1 with no gap. The receipts that exist are found a batch of
// derived ids at a time, so a copy of one part costs its share of one read. So THE STATE IS THE
// INDEX, AND IT GOES LAST: a purge stopped part way -- an error, the pass's deadline, a crash --
// leaves the state, and the next attempt derives the same ids and finds what is left. That
// holds because the calls integration keeps five rules, three of them in its per-minute close
// (integrations/calls transcript_delivery.go, closeTranscript):
//   - the close writes deleteAt, canonical UTC, in the same version that sets the status
//     closed (TestTranscriptClosesTenMinutesAfterTheCall). A deleteAt on a state that is not
//     closed is refused here, and the transcript kept;
//   - the close copies the room's receive sequence from its processing rate row into
//     lastSequence -- or, when that row has expired, the highest sequence it finds by reading
//     every derived id -- so that every saved segment is at or below it, and a closed
//     transcript takes no new segment (TestTranscriptClosesTenMinutesAfterTheCall, the
//     stranded case included). The purge still looks at the one place a later segment would
//     be, lastSequence+1, and keeps the transcript if one is there;
//   - no writer removes a Callkey from emailKeys. The email request adds the Callkey before it
//     writes the delivery, and nothing takes one off, so no delivery is left without a key
//     naming it, and so without the purge finding it, nor any part receipt;
//   - no part receipt is written past the part bound (sendTranscriptCopy refuses the copy
//     first). The purge still looks at the one place a later receipt of each Callkey would be,
//     part TranscriptMailPartLimit+1, and keeps the transcript if one is there;
//   - stateData and the rows spell what is read here as transcriptStoredState and the checks
//     below read it (integrations/calls TestTranscriptStateNamesThePurgeReads and
//     TestTranscriptRowsCarryThePayloadKeysThePurgeReads, a part receipt's binding and id
//     included), since this package cannot import that integration's types and a renamed field
//     would read here as empty.
//
// # The two purges
//
// At the deadline (the state is closed and its deleteAt has passed): every version of every
// segment, of every part receipt of every emailed copy, of every delivery and finally of the
// state (TestCallTranscriptPurgeDeletesEveryVersionAtTheDeadline,
// TestCallTranscriptPurgeDeletesThePartReceiptsAtTheDeadline). The hourly sweep finds these: its
// candidates are the states whose deleteAt is due, read with a durable cursor as the
// questions sweep reads its own.
//
// Before it, for "Remove my words": every version of each segment, up to the removal's
// through, whose speaker is a Callkey with an unpurged removal on the state; other speakers'
// lines, the deliveries and the state stay. Through is the room's receive sequence when the
// removal was recorded, and from that write no segment of the Callkey is saved again
// (integrations/calls seatSpeechStands), so the range holds every one of them; an agent's
// seat carries the Callkey that delegated it, so its lines go with its person's. The purge
// answers how many removals it purged and the state version it read them from, never a Callkey
// (M3 of the final engine review: the per-minute automation's run journal keeps every
// statement's result); the automation then marks purged, through callsTranscriptPurged and
// under the room's gate, every removal the state held at that version, which is what takes the
// state out of the due set (integrations/calls TestPurgeRequestsAreMarkedAfterThePurge and
// TestAPurgeMarksOnlyTheRemovalsItRead; component/automations/steps
// TestDeliverCallTranscriptsHandsEachPurgeOver).
//
// # The gate and the fences
//
// Both purges read the state under calls.room.<room>, the write gate every publish, admission,
// stop, removal and close of that room holds, fresh, so a removal's through and the segments
// it bounds are ordered. The deadline purge then keeps the gate for the whole purge: the call
// ended a month ago, and nothing of the transcript is written while it runs. The removal purge
// cannot: the call may still be live, a publish waits only a few seconds for that gate, and a
// publish held behind a scan of up to 10,000 sequences would lose its segment. So it releases
// the gate after reading the state and takes it again for each batch of transcriptPurgeBatch
// sequences. That is safe because what it deletes -- a removed Callkey's segments up to
// through -- was all saved before the removal was recorded, and none can be saved after it,
// a publish's duplicate repairing a missing segment included (speech authority is asked
// before the repair); a removal recorded meanwhile is purged on the next call, the state
// being due until it is. Each version is admitted (Admit, as every row retention deletes) and
// checked to belong to the transcript -- its site, owner and room; a segment's sequence, a
// delivery's Callkey and a part receipt's id -- before it is deleted by a statement fenced on the exact version
// read. A batch then requires that none of its rows has a version left, or, for a long row
// taken oldest first, that nothing newer than its newest appeared. Anything unexpected -- a
// version that changed, a row of another transcript under a derived id, a copy in
// "SecretMemoryNodes", a refused admission, more versions than a row can have -- keeps that
// batch whole and stops the purge with an error that names the room and no content.
// Batches already deleted stay deleted, and the state keeps the rest findable for the next
// pass. Nothing lives in process memory: the cursor is a shared row and the gate is the
// database's, so any replica runs any purge, and two replicas meeting at one room take turns
// at its gate.
//
// # Who runs it
//
// The hourly retireDeclaredConceptVersions sweep (sweepCallTranscripts, through Run, within at
// most a quarter of that pass), and the callTranscriptPurge builtin of the per-minute
// deliverCallTranscripts automation (dsl/calls/automations.memql), which hands it every
// transcript its pass answers -- a removal not yet purged, or a deletion date passed -- and
// whose handler (Integration.transcripts) refuses every other caller. The automation runs as
// its own ordinary engine actor, which that handler admits, and is deliberately not on the
// maintenance list; both purges then run as the retention maintenance principal.
const (
	callsTranscriptStateConcept    = "v1:calls:transcriptState"
	callsTranscriptSegmentConcept  = "v1:calls:transcriptSegment"
	callsTranscriptDeliveryConcept = "v1:calls:transcriptDelivery"
	callsInvitationReceiptConcept  = "v1:calls:invitationReceipt"
	// transcriptRetentionProgress is the hourly sweep's durable cursor in
	// concept_retention_progress.
	transcriptRetentionProgress = "MemoryNodes/v1:calls:transcriptState/expired-v1"
	// transcriptPurgeAutomation is the one automation the callTranscriptPurge builtin acts for.
	transcriptPurgeAutomation = "deliverCallTranscripts"
	// transcriptPurgeBatch bounds one transaction: derived segment ids, or versions of one row.
	transcriptPurgeBatch = 100
	// transcriptSegmentVersions bounds the versions one segment may have. The store writes a
	// segment once, with an absent fence, so a segment with more is unexpected storage.
	transcriptSegmentVersions = 4
	// transcriptStateDataBytes is the state's stateData bound (the concept's @maxLength).
	transcriptStateDataBytes = 262144
)

// transcriptRefusal is the purge's error: what it found, never a row's content, and that the
// records were kept. transcriptInRoom adds the room it is about.
func transcriptRefusal(what string) error {
	return fmt.Errorf("call transcript retention %s; records preserved", what)
}

// transcriptInRoom names the room an error is about, so an operator can trace it: a bare room
// id names a call, not anything said in it. Quoted, so an id that is not one cannot break the
// line it is logged on.
func transcriptInRoom(room string, err error) error {
	if err == nil {
		return nil
	}
	return fmt.Errorf("%w (room %q)", err, room)
}

// transcriptBinding names the transcript a row belongs to: its site, owner and room, bare.
type transcriptBinding struct{ site, owner, room string }

// transcriptRowFields are the fields every transcript row carries, in whichever spelling
// the store wrote them (a relationship field is stored canonical, the owner bare).
type transcriptRowFields struct {
	SiteID      string `json:"siteId"`
	OwnerUserID string `json:"ownerUserId"`
	RoomID      string `json:"roomId"`
}

func (p transcriptRowFields) binding() transcriptBinding {
	return transcriptBinding{site: memql.BareShortId(p.SiteID), owner: memql.BareShortId(p.OwnerUserID), room: memql.BareShortId(p.RoomID)}
}

// transcriptIDShape is the shape of a bare id the purge derives row ids from.
func transcriptIDShape(v string) bool {
	return v != "" && len(v) <= 256 && !strings.ContainsAny(v, " \t\r\n\x00")
}

func transcriptStateRowID(room string) string {
	return callsTranscriptStateConcept + ":" + room
}

func transcriptSegmentRowID(room string, sequence int64) string {
	return callsTranscriptSegmentConcept + ":" + callrules.TranscriptSegmentID(room, sequence)
}

func transcriptDeliveryRowID(room, key string) string {
	return callsTranscriptDeliveryConcept + ":" + callrules.TranscriptDeliveryID(room, key)
}

func transcriptReceiptRowID(room, key string, part int) string {
	return callsInvitationReceiptConcept + ":" + callrules.TranscriptPartReceiptID(room, key, part)
}

// transcriptStoredState is the part of a state's stateData the purge reads, by the names
// integrations/calls writes (transcriptStateData, transcript_store.go).
type transcriptStoredState struct {
	LastSequence int64    `json:"lastSequence"`
	EmailKeys    []string `json:"emailKeys"`
	Removals     []struct {
		KeyID   string `json:"keyId"`
		Through int64  `json:"through"`
		Purged  bool   `json:"purged"`
	} `json:"removals"`
}

// transcriptRemoval is one "Remove my words" the state records.
type transcriptRemoval struct {
	key     string
	through int64
	purged  bool
}

// transcriptPurgeState is what the purge reads from a state's newest version.
type transcriptPurgeState struct {
	transcriptBinding
	deleteAt     time.Time
	lastSequence int64
	emailKeys    []string
	removals     []transcriptRemoval
}

// transcriptStateOf reads the newest version of a state. A deletion date is only ever written
// by the close, together with the closed status, so one on a state that is not closed is
// unexpected; and it must be a canonical UTC instant, which the sweep's candidate query
// compares as text.
func transcriptStateOf(row memorynodes.MemoryNode) (transcriptPurgeState, error) {
	var st transcriptPurgeState
	invalid := transcriptRefusal("state invalid")
	room := strings.TrimPrefix(row.ID, callsTranscriptStateConcept+":")
	var p struct {
		transcriptRowFields
		Status    string `json:"status"`
		DeleteAt  string `json:"deleteAt"`
		StateData string `json:"stateData"`
	}
	if row.Concept != callsTranscriptStateConcept || row.Type != memorynodes.NodeTypeObject || room == row.ID || row.CreatedAt.IsZero() || json.Unmarshal(row.Payload, &p) != nil {
		return st, invalid
	}
	st.transcriptBinding = p.binding()
	if !transcriptIDShape(st.site) || !transcriptIDShape(st.owner) || st.room != room || !transcriptIDShape(room) {
		return st, invalid
	}
	switch p.Status {
	case "open", "stopped", "closed":
	default:
		return st, invalid
	}
	if p.DeleteAt != "" {
		at, err := time.Parse(time.RFC3339Nano, p.DeleteAt)
		if err != nil || at.UTC().Format(time.RFC3339Nano) != p.DeleteAt || p.Status != "closed" {
			return st, invalid
		}
		st.deleteAt = at
	}
	var data transcriptStoredState
	if len(p.StateData) > transcriptStateDataBytes || json.Unmarshal([]byte(p.StateData), &data) != nil || data.LastSequence < 0 || data.LastSequence > callrules.TranscriptSegmentLimit ||
		len(data.EmailKeys) > callrules.TranscriptReaderLimit || len(data.Removals) > callrules.TranscriptReaderLimit {
		return st, invalid
	}
	st.lastSequence = data.LastSequence
	for _, key := range data.EmailKeys {
		key = memql.BareShortId(key)
		if !transcriptIDShape(key) {
			return st, invalid
		}
		st.emailKeys = append(st.emailKeys, key)
	}
	for _, r := range data.Removals {
		key := memql.BareShortId(r.KeyID)
		if !transcriptIDShape(key) || r.Through < 0 || r.Through > callrules.TranscriptSegmentLimit {
			return st, invalid
		}
		st.removals = append(st.removals, transcriptRemoval{key: key, through: r.Through, purged: r.Purged})
	}
	return st, nil
}

// transcriptStateVersionCheck checks that a version of the state belongs to the transcript b.
// An older version's lists do not matter (it goes too); its binding does.
func transcriptStateVersionCheck(b transcriptBinding) func(memorynodes.MemoryNode) error {
	id := transcriptStateRowID(b.room)
	return func(row memorynodes.MemoryNode) error {
		var p transcriptRowFields
		if row.Concept != callsTranscriptStateConcept || row.ID != id || row.Type != memorynodes.NodeTypeObject || json.Unmarshal(row.Payload, &p) != nil || p.binding() != b {
			return transcriptRefusal("state version binding mismatch")
		}
		return nil
	}
}

// transcriptDeliveryCheck checks that a version of a delivery is the Callkey key's copy of the
// transcript b.
func transcriptDeliveryCheck(b transcriptBinding, key string) func(memorynodes.MemoryNode) error {
	id := transcriptDeliveryRowID(b.room, key)
	return func(row memorynodes.MemoryNode) error {
		var p struct {
			transcriptRowFields
			KeyID string `json:"keyId"`
		}
		if row.Concept != callsTranscriptDeliveryConcept || row.ID != id || row.Type != memorynodes.NodeTypeObject || json.Unmarshal(row.Payload, &p) != nil || p.binding() != b || memql.BareShortId(p.KeyID) != key {
			return transcriptRefusal("delivery binding mismatch")
		}
		return nil
	}
}

// transcriptReceiptCheck checks that a version of a receipt is the one under id, a part of one of
// the transcript b's emailed copies: its site, owner and room. Only its binding is read; it holds
// no address, link or words.
func transcriptReceiptCheck(b transcriptBinding, id string) func(memorynodes.MemoryNode) error {
	return func(row memorynodes.MemoryNode) error {
		var p transcriptRowFields
		if row.Concept != callsInvitationReceiptConcept || row.ID != id || row.Type != memorynodes.NodeTypeObject || json.Unmarshal(row.Payload, &p) != nil || p.binding() != b {
			return transcriptRefusal("receipt binding mismatch")
		}
		return nil
	}
}

// transcriptSpeaker checks that a version of a segment is sequence n of the transcript b and
// answers its speaker's Callkey, "" when the segment names none.
func transcriptSpeaker(row memorynodes.MemoryNode, b transcriptBinding, n int64) (string, error) {
	var p struct {
		transcriptRowFields
		Sequence     int64  `json:"sequence"`
		SpeakerKeyID string `json:"speakerKeyId"`
	}
	if row.Concept != callsTranscriptSegmentConcept || row.ID != transcriptSegmentRowID(b.room, n) || row.Type != memorynodes.NodeTypeObject || json.Unmarshal(row.Payload, &p) != nil || p.binding() != b || p.Sequence != n {
		return "", transcriptRefusal("segment binding mismatch")
	}
	return memql.BareShortId(p.SpeakerKeyID), nil
}

// sweepCallTranscripts is the hourly pass over transcripts past their deadline: the states
// whose deleteAt is due, at most a page a pass, each purged whole by purgeCallTranscript.
//
// The cursor is the questions sweep's, for its reasons: a page of transcripts the pass must
// keep (a refused admission, an unexpected row) must not pin every later one, so the cursor
// moves past each candidate examined and wraps after a short page, giving the kept ones
// another turn; the shared lease makes progress survive a replica change, and its generation
// stops a slow claimant from rewinding a replacement's cursor. One difference: a candidate
// the pass's deadline interrupted is examined first next time, not skipped until the wrap.
//
// staged-data: MUST-NOT-GATE -- the deadline covers every physical version, staged ones
// included; hiding a staged version would keep a transcript's words or a sealed address past
// the date the notice promises. Every candidate and version still passes the row-admission check.
func (s *Sweeper) sweepCallTranscripts(ctx context.Context, now time.Time, dry bool, report *Report) (result error) {
	if _, err := s.Concepts.Get(callsTranscriptStateConcept); err != nil {
		return nil
	}
	progress := &cursor{}
	nextID := ""
	if !dry {
		var err error
		progress, err = s.claim(ctx, transcriptRetentionProgress)
		if err != nil {
			return transcriptRefusal("progress unavailable")
		}
		if progress == nil {
			return nil
		}
		nextID = progress.ID
		defer func() {
			release, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			defer cancel()
			if _, err := s.DB.ExecContext(release, `UPDATE concept_retention_progress SET cursor_at=NULL,cursor_id=?,lease_until=clock_timestamp() WHERE policy=? AND generation=?`, nextID, transcriptRetentionProgress, progress.Generation); err != nil {
				result = errors.Join(result, fmt.Errorf("call transcript retention progress could not be saved"))
			}
		}()
	}
	var candidates []memorynodes.MemoryNode
	// The deletion date is canonical UTC (transcriptStateOf): the whole-second prefix selects
	// candidates as text, and the full instant is checked in Go. A date is never cast in SQL,
	// where a malformed one would surface as a driver error.
	err := s.DB.NewRaw(`SELECT latest.* FROM (
 SELECT DISTINCT ON (id) * FROM "MemoryNodes" WHERE concept=? ORDER BY id,"createdAt" DESC
 ) latest WHERE id>? AND left(payload->>'deleteAt',19) <= ? ORDER BY id LIMIT ?`, callsTranscriptStateConcept, progress.ID, now.UTC().Format("2006-01-02T15:04:05"), pageSize).Scan(ctx, &candidates)
	if err != nil {
		return transcriptRefusal("candidates unavailable")
	}
	report.Scanned += len(candidates)
	var failures []error
	for _, candidate := range candidates {
		if err := ctx.Err(); err != nil {
			return errors.Join(append(failures, err)...)
		}
		previous := nextID
		nextID = candidate.ID
		room := strings.TrimPrefix(candidate.ID, callsTranscriptStateConcept+":")
		if !s.Admit(ctx, candidate) {
			failures = append(failures, transcriptInRoom(room, transcriptRefusal("row admission refused")))
			continue
		}
		st, err := transcriptStateOf(candidate)
		if err != nil {
			failures = append(failures, transcriptInRoom(room, err))
			continue
		}
		if st.deleteAt.IsZero() || now.Before(st.deleteAt) {
			continue
		}
		if _, _, err := s.purgeCallTranscript(ctx, st.site, st.room, now, dry, report); err != nil {
			if ctx.Err() != nil {
				nextID = previous
				return errors.Join(append(failures, err)...)
			}
			failures = append(failures, err)
		}
	}
	if len(candidates) < pageSize {
		nextID = ""
	}
	return errors.Join(failures...)
}

// purgeCallTranscript purges the transcript of room on site, under the room's write gate
// (the file note). Past the state's deletion date it deletes every version of every segment,
// every delivery and finally the state, and answers no removal and no state version: no state
// is left to mark. Before it, it deletes every version of each segment of a Callkey with an
// unpurged removal, up to the removal's through, and answers how many such removals it purged
// (none in a dry run, which deletes nothing) and the version of the state it read them from
// under the gate. A room with no transcript state -- never transcribed, or already purged -- is
// nothing to do. The deleted versions are counted in report: the transcript as Eligible when
// any was (or, in a dry run, would be) deleted, the versions as Deleted. Every error names the
// room.
//
// A COUNT AND A VERSION, NEVER A CALLKEY (M3 of the final engine review; design sections 4 and
// 5: removals are counted, never named). The per-minute automation binds every builtin's answer
// as a statement result, and its run journal keeps those results, archived, in rows a cluster
// owner reads; a list of the Callkeys that removed their words would name them there, call by
// call, past the transcript's deadline. So the purge answers the version it read, and the mark
// (integrations/calls callsTranscriptPurged) marks every removal the state held at that version.
//
// The gate is held for the whole deadline purge, and only for the read of the state and then
// batch by batch for a removal (the file note's "The gate and the fences").
func (s *Sweeper) purgeCallTranscript(ctx context.Context, siteID, roomID string, now time.Time, dry bool, report *Report) (removals int, stateVersion time.Time, err error) {
	site, room := memql.BareShortId(siteID), memql.BareShortId(roomID)
	defer func() { err = transcriptInRoom(room, err) }()
	if !transcriptIDShape(site) || !transcriptIDShape(room) {
		return 0, time.Time{}, transcriptRefusal("needs a site and a room")
	}
	pool, err := memql.ResolveWriteGatePool(s.GateDB, "call transcript retention", "the retention plug-in takes it from PluginContext.GateDB")
	if err != nil {
		return 0, time.Time{}, err
	}
	gate := func() (func(), error) { return memql.AcquireWriteGate(ctx, pool, "calls.room."+room) }
	release, err := gate()
	if err != nil {
		return 0, time.Time{}, err
	}
	latest, st, err := s.transcriptStateUnderGate(ctx, site, room)
	if err != nil || latest == nil {
		release()
		return 0, time.Time{}, err
	}
	counts := map[string]int{}
	defer s.tallyTranscriptPurge(report, counts, dry)
	if !st.deleteAt.IsZero() && !now.Before(st.deleteAt) {
		defer release()
		return 0, time.Time{}, s.purgeExpiredTranscript(ctx, *latest, st, counts, dry)
	}
	release()
	if removals, err = s.purgeRemovedWords(ctx, st, gate, counts, dry); err != nil {
		return 0, time.Time{}, err
	}
	return removals, latest.CreatedAt, nil
}

// transcriptStateUnderGate reads, admits and checks the newest version of room's state, which
// must be of site; nil when the room has none. The caller holds the room's gate.
//
// staged-data: MUST-NOT-GATE -- the state read here decides what is deleted; hiding a staged
// version would let a transcript outlive its date or keep a removed participant's words.
func (s *Sweeper) transcriptStateUnderGate(ctx context.Context, site, room string) (*memorynodes.MemoryNode, transcriptPurgeState, error) {
	var latest memorynodes.MemoryNode
	err := s.DB.NewSelect().TableExpr(`"MemoryNodes"`).ColumnExpr("*").Where("concept=? AND id=?", callsTranscriptStateConcept, transcriptStateRowID(room)).OrderExpr(`"createdAt" DESC`).Limit(1).Scan(ctx, &latest)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, transcriptPurgeState{}, nil
	}
	if err != nil {
		return nil, transcriptPurgeState{}, transcriptRefusal("state unavailable")
	}
	if !s.Admit(ctx, latest) {
		return nil, transcriptPurgeState{}, transcriptRefusal("row admission refused")
	}
	st, err := transcriptStateOf(latest)
	if err != nil {
		return nil, st, err
	}
	// The caller names the site the transcript is of; a state of another site is not the
	// transcript it meant, whatever the room id says.
	if st.site != site {
		return nil, st, transcriptRefusal("state names another site")
	}
	return &latest, st, nil
}

// purgeExpiredTranscript deletes a transcript past its deadline: its segments, its emailed
// copies' part receipts, its deliveries, then its state, the index to all three, last. The
// caller holds the room's gate for all of it and decided on latest, the state's newest version.
func (s *Sweeper) purgeExpiredTranscript(ctx context.Context, latest memorynodes.MemoryNode, st transcriptPurgeState, counts map[string]int, dry bool) error {
	// A segment past the recorded sequence, or a part receipt past the part bound, is one the
	// purge would never find again once the state is gone (the file note), so the transcript is
	// kept rather than half deleted.
	beyond, err := s.DB.NewSelect().TableExpr(`"MemoryNodes"`).Where("concept=? AND id=?", callsTranscriptSegmentConcept, transcriptSegmentRowID(st.room, st.lastSequence+1)).Count(ctx)
	if err != nil {
		return transcriptRefusal("segments unavailable")
	}
	if beyond != 0 {
		return transcriptRefusal("found a segment past the recorded sequence")
	}
	if err := s.transcriptNoReceiptPastTheBound(ctx, st); err != nil {
		return err
	}
	n, err := s.purgeTranscriptSegments(ctx, st, st.lastSequence, func(int64, string) bool { return true }, nil, dry)
	counts[callsTranscriptSegmentConcept] += n
	if err != nil {
		return err
	}
	n, err = s.purgeTranscriptReceipts(ctx, st, dry)
	counts[callsInvitationReceiptConcept] += n
	if err != nil {
		return err
	}
	for _, key := range st.emailKeys {
		n, err := s.purgeTranscriptRow(ctx, callsTranscriptDeliveryConcept, transcriptDeliveryRowID(st.room, key), nil, transcriptDeliveryCheck(st.transcriptBinding, key), dry)
		counts[callsTranscriptDeliveryConcept] += n
		if err != nil {
			return err
		}
	}
	n, err = s.purgeTranscriptRow(ctx, callsTranscriptStateConcept, latest.ID, &latest, transcriptStateVersionCheck(st.transcriptBinding), dry)
	counts[callsTranscriptStateConcept] += n
	return err
}

// transcriptReceiptIDs are the receipt row ids of every part an emailed copy of the transcript can
// have: for each Callkey on its email list, the parts 1..callrules.TranscriptMailPartLimit (the
// file note's bound).
func transcriptReceiptIDs(st transcriptPurgeState) []string {
	ids := make([]string, 0, len(st.emailKeys)*callrules.TranscriptMailPartLimit)
	for _, key := range st.emailKeys {
		for part := 1; part <= callrules.TranscriptMailPartLimit; part++ {
			ids = append(ids, transcriptReceiptRowID(st.room, key, part))
		}
	}
	return ids
}

// transcriptNoReceiptPastTheBound refuses a transcript with a part receipt past the part bound for
// one of its Callkeys: the send never writes one (integrations/calls refuses a copy of more parts
// than one budget window holds before any receipt), so one there is unexpected storage, and it
// would outlive the deadline once the state, the index to it, is gone.
func (s *Sweeper) transcriptNoReceiptPastTheBound(ctx context.Context, st transcriptPurgeState) error {
	for from := 0; from < len(st.emailKeys); from += transcriptPurgeBatch {
		var ids []string
		for _, key := range st.emailKeys[from:min(from+transcriptPurgeBatch, len(st.emailKeys))] {
			ids = append(ids, transcriptReceiptRowID(st.room, key, callrules.TranscriptMailPartLimit+1))
		}
		past, err := s.DB.NewSelect().TableExpr(`"MemoryNodes"`).Where("concept=? AND id IN (?)", callsInvitationReceiptConcept, bun.In(ids)).Count(ctx)
		if err != nil {
			return transcriptRefusal("receipts unavailable")
		}
		if past != 0 {
			return transcriptRefusal("found a part receipt past the part bound")
		}
	}
	return nil
}

// purgeTranscriptReceipts deletes every version of every part receipt of the transcript's
// emailed copies (transcriptReceiptIDs; the file note), and answers how many versions it deleted
// (in a dry run, would delete), those of receipts finished before an error included. The ids that
// have a row are found transcriptPurgeBatch at a time, so a copy's absent parts cost no more than
// their share of one read; each receipt found is deleted whole by purgeTranscriptRow -- every
// version admitted and checked to be this transcript's, fenced on the version read, a long one in
// turns -- because a receipt gains a version at every attempt of its part, and generic retention
// trims its superseded versions only a day after they are written.
func (s *Sweeper) purgeTranscriptReceipts(ctx context.Context, st transcriptPurgeState, dry bool) (int, error) {
	ids := transcriptReceiptIDs(st)
	removed := 0
	for from := 0; from < len(ids); from += transcriptPurgeBatch {
		if err := ctx.Err(); err != nil {
			return removed, err
		}
		var found []string
		if err := s.DB.NewSelect().TableExpr(`"MemoryNodes"`).ColumnExpr("DISTINCT id").Where("concept=? AND id IN (?)", callsInvitationReceiptConcept, bun.In(ids[from:min(from+transcriptPurgeBatch, len(ids))])).OrderExpr("id").Scan(ctx, &found); err != nil {
			return removed, transcriptRefusal("receipts unavailable")
		}
		for _, id := range found {
			n, err := s.purgeTranscriptRow(ctx, callsInvitationReceiptConcept, id, nil, transcriptReceiptCheck(st.transcriptBinding, id), dry)
			removed += n
			if err != nil {
				return removed, err
			}
		}
	}
	return removed, nil
}

// purgeRemovedWords deletes the words of every Callkey with an unpurged removal (the file
// note) and answers how many Callkeys those are; in a dry run it deletes nothing and answers
// none. The caller has released the room's gate; gate takes it again for each batch, so a live
// call's publishes are never held behind the whole scan.
func (s *Sweeper) purgeRemovedWords(ctx context.Context, st transcriptPurgeState, gate func() (func(), error), counts map[string]int, dry bool) (int, error) {
	through := map[string]int64{}
	var keys []string
	var upTo int64
	for _, r := range st.removals {
		if r.purged {
			continue
		}
		if _, seen := through[r.key]; !seen {
			keys = append(keys, r.key)
		}
		through[r.key] = max(through[r.key], r.through)
		upTo = max(upTo, r.through)
	}
	if len(keys) == 0 {
		return 0, nil
	}
	n, err := s.purgeTranscriptSegments(ctx, st, upTo, func(sequence int64, speaker string) bool {
		last, removed := through[speaker]
		return removed && sequence <= last
	}, gate, dry)
	counts[callsTranscriptSegmentConcept] += n
	if err != nil || dry {
		return 0, err
	}
	return len(keys), nil
}

// tallyTranscriptPurge adds one purge to the report and drops the cached reads of every
// concept it deleted from.
func (s *Sweeper) tallyTranscriptPurge(report *Report, counts map[string]int, dry bool) {
	total := 0
	for concept, n := range counts {
		total += n
		if n > 0 && !dry {
			s.Invalidate(concept)
		}
	}
	if total > 0 {
		report.Eligible++
		if !dry {
			report.Deleted += total
		}
	}
}

// purgeTranscriptSegments goes through the transcript's sequences 1..upTo, transcriptPurgeBatch
// derived ids a transaction, and deletes every version of each saved segment doomed answers
// true for, given its sequence and its speaker's Callkey. A sequence with no row -- spent by a
// publication that failed before its receipt -- is a hole and is skipped. gate, when set, takes
// the room's gate for each batch and its release ends it (a removal's scan); without it the
// caller holds the gate throughout (the deadline purge). Answers how many versions it deleted,
// those of batches finished before an error included.
func (s *Sweeper) purgeTranscriptSegments(ctx context.Context, st transcriptPurgeState, upTo int64, doomed func(sequence int64, speaker string) bool, gate func() (func(), error), dry bool) (int, error) {
	removed := 0
	for from := int64(1); from <= upTo; from += transcriptPurgeBatch {
		if err := ctx.Err(); err != nil {
			return removed, err
		}
		to := min(from+transcriptPurgeBatch-1, upTo)
		sequences := make(map[string]int64, to-from+1)
		ids := make([]string, 0, to-from+1)
		for n := from; n <= to; n++ {
			id := transcriptSegmentRowID(st.room, n)
			sequences[id] = n
			ids = append(ids, id)
		}
		release := func() {}
		if gate != nil {
			held, err := gate()
			if err != nil {
				return removed, err
			}
			release = held
		}
		n, err := s.purgeTranscriptBatch(ctx, callsTranscriptSegmentConcept, ids, len(ids)*transcriptSegmentVersions, func(id string, versions []memorynodes.MemoryNode) (bool, error) {
			speaker := ""
			for i, version := range versions {
				got, err := transcriptSpeaker(version, st.transcriptBinding, sequences[id])
				if err != nil {
					return false, err
				}
				if i > 0 && got != speaker {
					return false, transcriptRefusal("segment versions disagree on the speaker")
				}
				speaker = got
			}
			return doomed(sequences[id], speaker), nil
		}, dry)
		release()
		removed += n
		if err != nil {
			return removed, err
		}
	}
	return removed, nil
}

// purgeTranscriptBatch deletes, in one transaction, every version of each of ids that decide
// answers true for, given all its versions. Every version read is admitted first; more than
// limit versions, a copy of a doomed row in "SecretMemoryNodes", a version changed since it was
// read or one left behind keeps the whole batch. Answers how many versions it deleted (in a dry
// run, would delete).
//
// staged-data: MUST-NOT-GATE -- a staged version of a doomed row holds the same words; hiding
// it would leave them behind and fail the batch's no-version-left check every pass.
func (s *Sweeper) purgeTranscriptBatch(ctx context.Context, concept string, ids []string, limit int, decide func(id string, versions []memorynodes.MemoryNode) (bool, error), dry bool) (int, error) {
	removed := 0
	err := s.DB.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var rows []memorynodes.MemoryNode
		if err := tx.NewSelect().TableExpr(`"MemoryNodes"`).ColumnExpr("*").Where("concept=? AND id IN (?)", concept, bun.In(ids)).OrderExpr(`id,"createdAt"`).Limit(int64(limit)+1).Scan(ctx, &rows); err != nil {
			return transcriptRefusal("versions unavailable")
		}
		if len(rows) > limit {
			return transcriptRefusal("exceeds bounded versions")
		}
		var doomed []memorynodes.MemoryNode
		var doomedIDs []string
		for start := 0; start < len(rows); {
			end := start + 1
			for end < len(rows) && rows[end].ID == rows[start].ID {
				end++
			}
			versions := rows[start:end]
			start = end
			for _, version := range versions {
				if !s.Admit(ctx, version) {
					return transcriptRefusal("row admission refused")
				}
			}
			ok, err := decide(versions[0].ID, versions)
			if err != nil {
				return err
			}
			if ok {
				doomed = append(doomed, versions...)
				doomedIDs = append(doomedIDs, versions[0].ID)
			}
		}
		if len(doomed) == 0 {
			return nil
		}
		if err := transcriptNoSecretCopy(ctx, tx, concept, doomedIDs); err != nil {
			return err
		}
		if dry {
			removed = len(doomed)
			return nil
		}
		for _, version := range doomed {
			if err := deleteTranscriptVersion(ctx, tx, version); err != nil {
				return err
			}
		}
		if left, err := tx.NewSelect().TableExpr(`"MemoryNodes"`).Where("concept=? AND id IN (?)", concept, bun.In(doomedIDs)).Count(ctx); err != nil || left != 0 {
			return transcriptRefusal("incomplete inventory")
		}
		removed = len(doomed)
		return nil
	})
	if err != nil {
		return 0, err
	}
	return removed, nil
}

// purgeTranscriptRow deletes every version of one row -- the state, or one delivery -- oldest
// first, at most transcriptPurgeBatch versions a transaction, the newest last: a row with more
// versions than one transaction should hold (a state gains one for every reader admitted) is
// taken in turns. Every batch requires the newest version read at the start to be unchanged
// with nothing newer, admits and checks each version, refuses a copy in "SecretMemoryNodes",
// and the last batch requires no version to be left. expected, when set, is the newest version
// the caller decided on, which the row must still end at. Answers how many versions it deleted
// (in a dry run, would delete), those of batches finished before an error included.
//
// staged-data: MUST-NOT-GATE -- a staged version is a version of the same row; hiding it would
// leave a state or a sealed address behind after the deadline.
func (s *Sweeper) purgeTranscriptRow(ctx context.Context, concept, id string, expected *memorynodes.MemoryNode, check func(memorynodes.MemoryNode) error, dry bool) (int, error) {
	var newest memorynodes.MemoryNode
	err := s.DB.NewSelect().TableExpr(`"MemoryNodes"`).ColumnExpr("*").Where("concept=? AND id=?", concept, id).OrderExpr(`"createdAt" DESC`).Limit(1).Scan(ctx, &newest)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, nil
	}
	if err != nil {
		return 0, transcriptRefusal("versions unavailable")
	}
	if expected != nil && !sameQuestionSnapshot(newest, *expected) {
		return 0, transcriptRefusal("snapshot changed")
	}
	removed := 0
	var after time.Time // a dry run deletes nothing, so it pages past what it has read
	for {
		if err := ctx.Err(); err != nil {
			return removed, err
		}
		batch, final := 0, false
		err := s.DB.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
			q := tx.NewSelect().TableExpr(`"MemoryNodes"`).ColumnExpr("*").Where("concept=? AND id=?", concept, id).OrderExpr(`"createdAt"`).Limit(transcriptPurgeBatch)
			if !after.IsZero() {
				q = q.Where(`"createdAt">?`, after)
			}
			var rows []memorynodes.MemoryNode
			if err := q.Scan(ctx, &rows); err != nil {
				return transcriptRefusal("versions unavailable")
			}
			if len(rows) == 0 {
				return transcriptRefusal("snapshot changed")
			}
			if newer, err := tx.NewSelect().TableExpr(`"MemoryNodes"`).Where(`concept=? AND id=? AND "createdAt">?`, concept, id, newest.CreatedAt).Count(ctx); err != nil || newer != 0 {
				return transcriptRefusal("snapshot changed")
			}
			for _, row := range rows {
				if !s.Admit(ctx, row) {
					return transcriptRefusal("row admission refused")
				}
				if err := check(row); err != nil {
					return err
				}
			}
			last := rows[len(rows)-1]
			final = last.CreatedAt.Equal(newest.CreatedAt)
			if final && !sameQuestionSnapshot(last, newest) || !final && len(rows) < transcriptPurgeBatch {
				return transcriptRefusal("snapshot changed")
			}
			if err := transcriptNoSecretCopy(ctx, tx, concept, []string{id}); err != nil {
				return err
			}
			batch = len(rows)
			if dry {
				after = last.CreatedAt
				return nil
			}
			for _, row := range rows {
				if err := deleteTranscriptVersion(ctx, tx, row); err != nil {
					return err
				}
			}
			if final {
				if left, err := tx.NewSelect().TableExpr(`"MemoryNodes"`).Where("concept=? AND id=?", concept, id).Count(ctx); err != nil || left != 0 {
					return transcriptRefusal("incomplete inventory")
				}
			}
			return nil
		})
		if err != nil {
			return removed, err
		}
		removed += batch
		if final {
			return removed, nil
		}
	}
}

// transcriptNoSecretCopy refuses rows with a copy in "SecretMemoryNodes". @secret marks a
// field for redaction; these concepts live in "MemoryNodes" alone, so a second physical copy
// is unexpected, and deleting the first would leave the words in the second.
func transcriptNoSecretCopy(ctx context.Context, tx bun.Tx, concept string, ids []string) error {
	if count, err := tx.NewSelect().TableExpr(`"SecretMemoryNodes"`).Where("concept=? AND id IN (?)", concept, bun.In(ids)).Count(ctx); err != nil || count != 0 {
		return transcriptRefusal("unexpected storage")
	}
	return nil
}

// deleteTranscriptVersion deletes one version, fenced on every column it was read and
// admitted with: a version changed since -- another writer updating it in place -- matches
// nothing, and the batch is kept whole. Each statement names its version's exact time, so
// the database plans it against that version's chunk alone.
func deleteTranscriptVersion(ctx context.Context, tx bun.Tx, row memorynodes.MemoryNode) error {
	result, err := tx.NewDelete().TableExpr(`"MemoryNodes" AS old`).Where(`old.concept=? AND old.id=? AND old."createdAt"=? AND old.type=? AND old."createdBy"=? AND old.payload=?::jsonb`, row.Concept, row.ID, row.CreatedAt, row.Type, row.CreatedBy, string(row.Payload)).
		Where(`old.schema=?::jsonb AND old.metadata=?::jsonb AND old.provenance=?::jsonb`, string(row.Schema), string(row.Metadata), string(row.Provenance)).Exec(ctx)
	if err != nil {
		return transcriptRefusal("delete unavailable")
	}
	n, err := result.RowsAffected()
	if err != nil || n != 1 {
		return transcriptRefusal("snapshot changed")
	}
	return nil
}
