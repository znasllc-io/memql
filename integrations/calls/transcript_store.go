package calls

import (
	"context"
	"encoding/json"
	"slices"
	"time"
	"unicode/utf8"

	"github.com/znasllc-io/memql/component/auth"
	callrules "github.com/znasllc-io/memql/component/calls"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
)

// Transcript storage (design record 2026-11-29-transcripts.md, Task E1). Three concepts
// hold a call's transcript; this file is the only code that reads or writes them.
//
//   - transcriptState: ONE row per room, its id the room's id, so every replica finds
//     it by id with no index. It holds the lifecycle and the lists a decision needs.
//     Writes are version-fenced like saveProcessing; the caller holds the room or
//     history gate and reads fresh, which is what makes the read-modify-write safe
//     across replicas (memql#5431: a lock, a fresh read and a fence, none alone).
//   - transcriptSegment: one row per saved segment, id derived from (room, sequence),
//     written with an ABSENT fence, so a retried publish is idempotent and a different
//     segment under a taken id is refused rather than overwritten.
//   - transcriptDelivery: one row per (room, reader key) email request, version-fenced.
//
// None carries @retention: the native purge deletes them 30 days after the call
// (callrules.TranscriptRetention), because a TTL cannot know the call's end. None of
// them ever lives in process memory. The segments are found by id, the states by id
// or by the small `due` set, so nothing here adds an index or lookup key to
// "MemoryNodes".
//
// WHOSE ROWS, AND THE MARK (client approval). Each of the three is a record of its site,
// as every v1:calls kind is (@belongsTo via siteId, @serverWritten; the client boundary's
// TestTheRowsThatFollowAnOrganizationRowAreClassified lists them): it follows the site's
// account and is never its owner's own row. So every read and write below borrows the
// site's owner through readAs or writeAs, marked as unattended work for the account the
// caller passes beside the owner (store.go ownerContext, which says where each account
// comes from). The work is the row's own, never the owner's wish: a call's words saved as
// they are published, its readers, its stop and its pauses, a reader's History actions,
// the close and the copies readers asked for, all for people holding a key or a call's
// link, who are nobody to MemQL. Unmarked, a deployable whose owner its client account
// never placed could not save, read or send any transcript. Each of the six is counted
// on the unattended gate's list (unattended_callers_test.go, readAs and writeAs).
const (
	transcriptStateConcept    = "v1:calls:transcriptState"
	transcriptSegmentConcept  = "v1:calls:transcriptSegment"
	transcriptDeliveryConcept = "v1:calls:transcriptDelivery"
)

// transcriptRemoval records one reader's removal of their own words: the segments
// with a sequence up to Through are theirs to withdraw, Purged says every one has
// been deleted. A removal that is not Purged keeps the state due.
type transcriptRemoval struct {
	KeyID   string
	At      time.Time
	Through int64
	Purged  bool
}

// transcriptState is the decoded row. Lists and gaps live in the stateData JSON;
// Status, Due and DeleteAt are top-level fields so the due query and the purge can
// filter on them without opening the JSON.
type transcriptState struct {
	ID, SiteID, OwnerUserID, RoomID, Status          string
	OpenedAt, StoppedAt, EndedAt, ClosedAt, DeleteAt time.Time
	LastSequence                                     int64
	Due                                              bool
	Readers, AgentGrants, RemovedReaders, EmailKeys  []string
	Removals                                         []transcriptRemoval
	Gaps                                             []callrules.TranscriptGap
	// Title is the call's title as the close wrote it, which every emailed copy is composed
	// from (transcript_delivery.go closeTranscript; Minor 4 of the E8 fix-round re-review).
	Title   string
	Version time.Time
	// AccountID is the MemQL account the state records, its site's (the engine copies the
	// site's account onto every calls row it files), beside OwnerUserID: the per-minute pass
	// and the purge's mark read the state as the cluster and borrow its owner marked for this
	// account (store.go ownerContext). Empty for a state filed before account recording began.
	AccountID string
}

// transcriptStateData is what stateData holds. Times are RFC3339 text so a zero time
// is simply absent.
type transcriptStateData struct {
	OpenedAt       string                    `json:"openedAt,omitempty"`
	StoppedAt      string                    `json:"stoppedAt,omitempty"`
	EndedAt        string                    `json:"endedAt,omitempty"`
	ClosedAt       string                    `json:"closedAt,omitempty"`
	LastSequence   int64                     `json:"lastSequence,omitempty"`
	Readers        []string                  `json:"readers,omitempty"`
	AgentGrants    []string                  `json:"agentGrants,omitempty"`
	RemovedReaders []string                  `json:"removedReaders,omitempty"`
	EmailKeys      []string                  `json:"emailKeys,omitempty"`
	Removals       []transcriptRemovalData   `json:"removals,omitempty"`
	Gaps           []callrules.TranscriptGap `json:"gaps,omitempty"`
	Title          string                    `json:"title,omitempty"`
}
type transcriptRemovalData struct {
	KeyID   string `json:"keyId"`
	At      string `json:"at"`
	Through int64  `json:"through"`
	Purged  bool   `json:"purged,omitempty"`
}

const transcriptStateBytes = 262144

func transcriptStamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}
func transcriptParse(v string) (time.Time, bool) {
	if v == "" {
		return time.Time{}, true
	}
	t, e := time.Parse(time.RFC3339Nano, v)
	return t.UTC(), e == nil
}

// recomputeDue sets Due: the state is due while it is not closed, while a delivery
// named in EmailKeys is still pending, or while a removal has not been purged. The
// map is the status of each delivery by reader key; a key with no delivery row is not
// pending. Every writer of a state calls this just before saving, so the per-minute
// pass finds exactly the transcripts that still have work and the due set stays small.
func (t *transcriptState) recomputeDue(deliveries map[string]string) {
	due := t.Status != "closed"
	for _, key := range t.EmailKeys {
		if deliveries[key] == "pending" {
			due = true
		}
	}
	for _, r := range t.Removals {
		if !r.Purged {
			due = true
		}
	}
	t.Due = due
}

func (t *transcriptState) encode() (string, error) {
	d := transcriptStateData{OpenedAt: transcriptStamp(t.OpenedAt), StoppedAt: transcriptStamp(t.StoppedAt), EndedAt: transcriptStamp(t.EndedAt), ClosedAt: transcriptStamp(t.ClosedAt), LastSequence: t.LastSequence, Readers: t.Readers, AgentGrants: t.AgentGrants, RemovedReaders: t.RemovedReaders, EmailKeys: t.EmailKeys, Gaps: t.Gaps}
	d.Title = t.Title
	for _, r := range t.Removals {
		d.Removals = append(d.Removals, transcriptRemovalData{KeyID: r.KeyID, At: transcriptStamp(r.At), Through: r.Through, Purged: r.Purged})
	}
	raw, e := json.Marshal(d)
	if e != nil || len(raw) > transcriptStateBytes || len(t.Readers) > callrules.TranscriptReaderLimit || len(t.Gaps) > 2*callrules.TranscriptSegmentLimit {
		return "", accountRefusal("processing_limit")
	}
	return string(raw), nil
}

func transcriptStateFromRow(r map[string]any) (*transcriptState, error) {
	t := &transcriptState{ID: memql.BareShortId(rowString(r, "id")), SiteID: memql.BareShortId(rowString(r, "siteId")), OwnerUserID: memql.BareShortId(rowString(r, "ownerUserId")), AccountID: memql.BareShortId(rowString(r, "accountId")), RoomID: memql.BareShortId(rowString(r, "roomId")), Status: rowString(r, "status"), Due: rowBool(r, "due"), DeleteAt: rowTime(r, "deleteAt"), Version: rowTime(r, "createdAt")}
	raw := rowString(r, "stateData")
	var d transcriptStateData
	if len(raw) > transcriptStateBytes || json.Unmarshal([]byte(raw), &d) != nil || t.ID == "" || t.ID != t.RoomID || t.SiteID == "" || t.Version.IsZero() || !slices.Contains([]string{"open", "stopped", "closed"}, t.Status) || len(d.Readers) > callrules.TranscriptReaderLimit {
		return nil, accountRefusal("processing_unavailable")
	}
	var ok [4]bool
	t.OpenedAt, ok[0] = transcriptParse(d.OpenedAt)
	t.StoppedAt, ok[1] = transcriptParse(d.StoppedAt)
	t.EndedAt, ok[2] = transcriptParse(d.EndedAt)
	t.ClosedAt, ok[3] = transcriptParse(d.ClosedAt)
	if !ok[0] || !ok[1] || !ok[2] || !ok[3] {
		return nil, accountRefusal("processing_unavailable")
	}
	t.LastSequence, t.Readers, t.AgentGrants, t.RemovedReaders, t.EmailKeys, t.Gaps = d.LastSequence, d.Readers, d.AgentGrants, d.RemovedReaders, d.EmailKeys, d.Gaps
	t.Title = d.Title
	for _, r := range d.Removals {
		at, valid := transcriptParse(r.At)
		if !valid {
			return nil, accountRefusal("processing_unavailable")
		}
		t.Removals = append(t.Removals, transcriptRemoval{KeyID: r.KeyID, At: at, Through: r.Through, Purged: r.Purged})
	}
	return t, nil
}

// transcriptState reads a room's transcript state, fresh and by id: nil when the call
// was never transcribed. The state id is the room id.
func (s *Store) transcriptState(ctx context.Context, owner, siteAccount, room string) (*transcriptState, error) {
	call, e := langparser.RenderCall("callsTranscriptById", map[string]any{"id": room})
	rows, e := s.readAs(auth.ContextWithInternalOrigin(memql.ContextWithFreshRead(ctx)), owner, siteAccount, "transcript authority", call, e)
	if e != nil || len(rows) == 0 {
		return nil, e
	}
	t, e := transcriptStateFromRow(rows[0])
	if e != nil {
		return nil, e
	}
	if t.ID != room {
		return nil, accountRefusal("processing_unavailable")
	}
	return t, nil
}

// saveTranscriptState writes a new version of a state under a version fence: absent
// for the first write, at the version it read for every later one, so two replicas
// that read the same version cannot both win. Callers hold the room or history gate.
func (s *Store) saveTranscriptState(ctx context.Context, owner, siteAccount string, t *transcriptState, now time.Time) error {
	raw, e := t.encode()
	if e != nil {
		return e
	}
	v := memql.VersionTimeAfter(t.Version, now)
	args := map[string]any{"stateId": t.ID, "versionTime": versionStamp(v), "siteId": t.SiteID, "roomId": t.RoomID, "status": t.Status, "due": t.Due, "stateData": raw}
	// A DELETION DATE IS NEVER CLEARED. An insert at an existing id inherits every field it
	// omits (the engine's read-merge, memql#1709), so a state read without one keeps the date
	// its row has. No writer needs to clear it: only the close writes it, and a closed state
	// never reopens.
	if !t.DeleteAt.IsZero() {
		args["deleteAt"] = versionStamp(t.DeleteAt)
	}
	call, e := langparser.RenderCall("saveCallsTranscript", args)
	fence := absent(transcriptStateConcept, t.ID)
	if !t.Version.IsZero() {
		fence = at(transcriptStateConcept, t.ID, t.Version)
	}
	e = s.writeAs(auth.ContextWithInternalOrigin(ctx), owner, siteAccount, fence, "transcript authority", call, e)
	if e == nil {
		t.Version = v
	}
	return e
}

// transcriptSegment is one saved segment. The row holds words: it is never logged and
// never leaves except through the native reader projection.
type transcriptSegment struct {
	ID, SiteID, OwnerUserID, RoomID, TrackID, SegmentID, SpeakerSeatID, SpeakerKeyID, SpeakerName, SpeakerKind, Language, Text string
	Sequence, Epoch, StartSample, EndSample                                                                                    int64
	ReceivedAt                                                                                                                 time.Time
}

func transcriptSegmentFromRow(r map[string]any) (transcriptSegment, error) {
	g := transcriptSegment{ID: memql.BareShortId(rowString(r, "id")), SiteID: memql.BareShortId(rowString(r, "siteId")), OwnerUserID: memql.BareShortId(rowString(r, "ownerUserId")), RoomID: memql.BareShortId(rowString(r, "roomId")), TrackID: rowString(r, "trackId"), SegmentID: rowString(r, "segmentId"), SpeakerSeatID: rowString(r, "speakerSeatId"), SpeakerKeyID: memql.BareShortId(rowString(r, "speakerKeyId")), SpeakerName: rowString(r, "speakerName"), SpeakerKind: rowString(r, "speakerKind"), Language: rowString(r, "language"), Text: rowString(r, "text"), Sequence: int64(rowInt(r, "sequence")), Epoch: int64(rowInt(r, "epoch")), StartSample: int64(rowInt(r, "startSample")), EndSample: int64(rowInt(r, "endSample")), ReceivedAt: rowTime(r, "receivedAt")}
	if g.ID == "" || g.RoomID == "" || g.Sequence < 1 {
		return g, accountRefusal("processing_unavailable")
	}
	return g, nil
}

// saveTranscriptSegment saves one segment with an ABSENT fence. An existing row with
// the same sequence, track and segment id is the same segment arriving again (a retried
// publish, a replica that lost the reply) and is success; a different segment under the
// id is refused, because a sequence names one thing for the life of the call. The
// caller holds the room gate and has already checked the call's segment and byte limits.
//
// THE TEXT BOUND COUNTS CHARACTERS, as the concept's @maxLength(4096) does and as a
// transcript event's text is bounded when it arrives (decodeProcessingEvent), so every text
// a publish accepts can be saved: the publish saves after its receipt is written, and a save
// refused for the text alone would fail the duplicate that repairs it on every retry.
func (s *Store) saveTranscriptSegment(ctx context.Context, owner, siteAccount string, g transcriptSegment) error {
	if g.RoomID == "" || g.Sequence < 1 || g.ID != callrules.TranscriptSegmentID(g.RoomID, g.Sequence) || g.Text == "" || utf8.RuneCountInString(g.Text) > 4096 {
		return accountRefusal("processing_unavailable")
	}
	existing, e := s.transcriptSegments(ctx, owner, siteAccount, []string{g.ID})
	if e != nil {
		return e
	}
	if len(existing) > 0 {
		old := existing[0]
		if old.Sequence == g.Sequence && old.TrackID == g.TrackID && old.SegmentID == g.SegmentID {
			return nil
		}
		return accountRefusal("processing_unavailable")
	}
	args := map[string]any{"stateId": g.ID, "versionTime": versionStamp(g.ReceivedAt), "siteId": g.SiteID, "roomId": g.RoomID, "trackId": g.TrackID, "segmentId": g.SegmentID, "sequence": g.Sequence, "epoch": g.Epoch, "startSample": g.StartSample, "endSample": g.EndSample, "speakerSeatId": g.SpeakerSeatID, "speakerName": g.SpeakerName, "speakerKind": g.SpeakerKind, "text": g.Text, "receivedAt": versionStamp(g.ReceivedAt)}
	if g.SpeakerKeyID != "" {
		args["speakerKeyId"] = g.SpeakerKeyID
	}
	if g.Language != "" {
		args["language"] = g.Language
	}
	call, e := langparser.RenderCall("saveCallsTranscriptSegment", args)
	return s.writeAs(auth.ContextWithInternalOrigin(ctx), owner, siteAccount, absent(transcriptSegmentConcept, g.ID), "transcript segment", call, e)
}

// transcriptSegments reads at most 100 segments by id. An id with no row is simply
// absent from the answer; the order is by id.
func (s *Store) transcriptSegments(ctx context.Context, owner, siteAccount string, ids []string) ([]transcriptSegment, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	if len(ids) > 100 {
		return nil, accountRefusal("processing_limit")
	}
	call, e := langparser.RenderCall("callsTranscriptSegmentsByIds", map[string]any{"ids": ids})
	rows, e := s.readAs(auth.ContextWithInternalOrigin(memql.ContextWithFreshRead(ctx)), owner, siteAccount, "transcript segments", call, e)
	if e != nil {
		return nil, e
	}
	out := make([]transcriptSegment, 0, len(rows))
	for _, r := range rows {
		g, e := transcriptSegmentFromRow(r)
		if e != nil {
			return nil, e
		}
		if !slices.Contains(ids, g.ID) {
			return nil, accountRefusal("processing_unavailable")
		}
		out = append(out, g)
	}
	return out, nil
}

// transcriptDelivery is one reader's emailed copy. SealedEmail holds the sealed
// address while the send is pending and is cleared when the send finishes.
type transcriptDelivery struct {
	ID, SiteID, OwnerUserID, RoomID, KeyID, Status, SealedEmail string
	Attempts, Parts                                             int
	RequestedAt, NextAttemptAt, FinishedAt, Version             time.Time
}

// transcriptDelivery reads one delivery by id, fresh: nil when none was requested.
func (s *Store) transcriptDelivery(ctx context.Context, owner, siteAccount, id string) (*transcriptDelivery, error) {
	call, e := langparser.RenderCall("callsTranscriptDeliveryById", map[string]any{"id": id})
	rows, e := s.readAs(auth.ContextWithInternalOrigin(memql.ContextWithFreshRead(ctx)), owner, siteAccount, "transcript delivery", call, e)
	if e != nil || len(rows) == 0 {
		return nil, e
	}
	r := rows[0]
	d := &transcriptDelivery{ID: memql.BareShortId(rowString(r, "id")), SiteID: memql.BareShortId(rowString(r, "siteId")), OwnerUserID: memql.BareShortId(rowString(r, "ownerUserId")), RoomID: memql.BareShortId(rowString(r, "roomId")), KeyID: memql.BareShortId(rowString(r, "keyId")), Status: rowString(r, "status"), SealedEmail: rowString(r, "sealedEmail"), Attempts: rowInt(r, "attempts"), Parts: rowInt(r, "parts"), RequestedAt: rowTime(r, "requestedAt"), NextAttemptAt: rowTime(r, "nextAttemptAt"), FinishedAt: rowTime(r, "finishedAt"), Version: rowTime(r, "createdAt")}
	if d.ID != id || d.RoomID == "" || d.KeyID == "" || d.Version.IsZero() || !slices.Contains([]string{"pending", "sent", "captured", "not_sent", "uncertain", "cancelled"}, d.Status) {
		return nil, accountRefusal("processing_unavailable")
	}
	return d, nil
}

// saveTranscriptDelivery writes a new version of a delivery under a version fence,
// as saveTranscriptState does. The caller holds the delivery's gate.
func (s *Store) saveTranscriptDelivery(ctx context.Context, owner, siteAccount string, d *transcriptDelivery, now time.Time) error {
	if len(d.SealedEmail) > 2048 || d.RequestedAt.IsZero() {
		return accountRefusal("processing_unavailable")
	}
	v := memql.VersionTimeAfter(d.Version, now)
	args := map[string]any{"stateId": d.ID, "versionTime": versionStamp(v), "siteId": d.SiteID, "roomId": d.RoomID, "keyId": d.KeyID, "status": d.Status, "attempts": d.Attempts, "parts": d.Parts, "requestedAt": versionStamp(d.RequestedAt)}
	// AN INSERT AT AN EXISTING ID INHERITS EVERY FIELD IT OMITS (the engine's read-merge,
	// memql#1709), so a field is cleared only by sending it empty or nil: the sealed address
	// is sent even when empty (clearing it is the point of finishing a send), and a time that
	// no longer applies is sent as nil. Left out, the previous version's address would survive
	// the final status.
	args["sealedEmail"] = d.SealedEmail
	args["nextAttemptAt"], args["finishedAt"] = nil, nil
	if !d.NextAttemptAt.IsZero() {
		args["nextAttemptAt"] = versionStamp(d.NextAttemptAt)
	}
	if !d.FinishedAt.IsZero() {
		args["finishedAt"] = versionStamp(d.FinishedAt)
	}
	call, e := langparser.RenderCall("saveCallsTranscriptDelivery", args)
	fence := absent(transcriptDeliveryConcept, d.ID)
	if !d.Version.IsZero() {
		fence = at(transcriptDeliveryConcept, d.ID, d.Version)
	}
	e = s.writeAs(auth.ContextWithInternalOrigin(ctx), owner, siteAccount, fence, "transcript delivery", call, e)
	if e == nil {
		d.Version = v
	}
	return e
}

// transcriptsDue reads one page of the transcripts with work left, of every deployable
// (query callsTranscriptsDue), with the cursor to the next page ("" after the last). The set
// is small by construction: a state leaves it when it is closed with nothing pending, and a
// purged transcript's state is deleted.
//
// AS THE CLUSTER ACTING, as reconciliation reads the open rooms and guest retirement its
// candidates: the per-minute pass is handed no deployable, and the states are found by their
// due flag rather than by site, so one paged read covers the cluster and each state names the
// site owner its room's rows are read and written as (its ownerUserId), and the account that
// borrow is marked for (its accountId: the account the state records, read off the row in this
// same read, never anything a caller sent; store.go ownerContext). A row that does not
// decode, or names no owner, cannot be acted on: it is answered in skipped, by id, and the
// rest of the page still is, so one bad row cannot stop every other transcript's close.
func (s *Store) transcriptsDue(ctx context.Context, cursor string) (states []*transcriptState, skipped []string, next string, err error) {
	call, e := langparser.RenderCall("callsTranscriptsDue", map[string]any{})
	if e != nil {
		return nil, nil, "", accountRefusal("processing_unavailable")
	}
	cluster, e := clusterRowsAs(ctx)
	if e != nil {
		return nil, nil, "", e
	}
	result, e := s.engine.Execute(memql.ContextWithCursor(cluster, cursor), "query "+call)
	if e != nil {
		return nil, nil, "", accountRefusal("processing_unavailable")
	}
	out, rows, e := accountingInventoryPage(result)
	if e != nil {
		return nil, nil, "", accountRefusal("processing_unavailable")
	}
	next, e = memql.ResultPageCursor(out)
	if e != nil {
		return nil, nil, "", accountRefusal("processing_unavailable")
	}
	states = make([]*transcriptState, 0, len(rows))
	for _, r := range rows {
		t, e := transcriptStateFromRow(r)
		if e != nil || t.OwnerUserID == "" {
			skipped = append(skipped, memql.BareShortId(rowString(r, "id")))
			continue
		}
		states = append(states, t)
	}
	return states, skipped, next, nil
}

// transcriptStateAsCluster reads a room's transcript state by id as the cluster acting, fresh:
// for a caller handed only the site and the room (callsTranscriptPurged), which learns from the
// row whose rows they are, and the account it records, before it reads and writes as that owner
// marked for that account. Nil when there is none.
func (s *Store) transcriptStateAsCluster(ctx context.Context, room string) (*transcriptState, error) {
	call, e := langparser.RenderCall("callsTranscriptById", map[string]any{"id": room})
	rows, e := s.readAsCluster(ctx, "transcript authority", call, e)
	if e != nil || len(rows) == 0 {
		return nil, e
	}
	t, e := transcriptStateFromRow(rows[0])
	if e != nil {
		return nil, e
	}
	if t.ID != room || t.OwnerUserID == "" {
		return nil, accountRefusal("processing_unavailable")
	}
	return t, nil
}
