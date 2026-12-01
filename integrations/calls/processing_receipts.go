package calls

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	callrules "github.com/znasllc-io/memql/component/calls"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/id"
)

const processingReceiptConcept = "v1:calls:processingReceipt"
const processingRateConcept = "v1:calls:processingRate"

// Each track keeps at most three tiny output receipts, independently of room
// size. Visual observations have no downstream effect and need no replay row.
// One-day retention covers the complete maximum 24-hour call: a receipt cannot
// be older than its call, and expired calls reject before consulting receipts.
//
// A receipt row belongs to ONE TRACK GENERATION: the room, the track and the track's own
// epoch (design 2026-11-29-transcripts section 3). A track keeps its epoch while other
// tracks join, leave or change, so its duplicate and stale checks carry across those
// renewals; a new generation of the track (it returned, it changed, the lease rotated) has a
// new epoch and starts a fresh row, because the worker's decoder restarts sample positions at
// 0 for each new track epoch and the stale check compares positions.
type processingTrackReceipts struct {
	ID, SiteID, RoomID, TrackID string
	Epoch                       int64
	Version                     time.Time
	Receipts                    map[string]processingReceipt
}

func processingReceiptID(room, track string, epoch int64) string {
	return string(id.NewUntracked().FromBytes([]byte(fmt.Sprintf("%s\x00%s\x00%d", room, track, epoch))))
}

// processingReceipts reads the receipts of one track generation: epoch is that track's own
// epoch, never the room's counter.
func (s *Store) processingReceipts(ctx context.Context, owner, siteAccount string, j *processingJournal, track string, epoch int64) (*processingTrackReceipts, error) {
	out := &processingTrackReceipts{ID: processingReceiptID(j.RoomID, track, epoch), SiteID: j.SiteID, RoomID: j.RoomID, TrackID: track, Epoch: epoch, Receipts: map[string]processingReceipt{}}
	call, e := langparser.RenderCall("callsProcessingReceiptById", map[string]any{"id": out.ID})
	rows, e := s.readAs(auth.ContextWithInternalOrigin(memql.ContextWithFreshRead(ctx)), owner, siteAccount, "processing replay metadata", call, e)
	if e != nil {
		return nil, e
	}
	if len(rows) == 0 {
		// An older server kept receipts in the journal when every track carried the
		// journal's epoch, and the next renewal rotates them away; until then they are
		// honored for that generation only.
		if epoch == j.Epoch {
			for _, kind := range []string{"transcript", "text_tone", "incomplete"} {
				if old, ok := j.LegacyReceipts[track+":"+kind]; ok {
					out.Receipts[kind] = old
				}
			}
		}
		return out, nil
	}
	r := rows[0]
	raw := rowString(r, "receiptData")
	if memql.BareShortId(rowString(r, "siteId")) != j.SiteID || memql.BareShortId(rowString(r, "roomId")) != j.RoomID || rowString(r, "trackId") != track || int64(rowInt(r, "epoch")) != epoch || len(raw) > 4096 || json.Unmarshal([]byte(raw), &out.Receipts) != nil || len(out.Receipts) > 3 {
		return nil, accountRefusal("processing_unavailable")
	}
	if out.Receipts == nil {
		out.Receipts = map[string]processingReceipt{}
	}
	out.Version = rowTime(r, "createdAt")
	return out, nil
}

func (s *Store) saveProcessingReceipts(ctx context.Context, owner, siteAccount string, r *processingTrackReceipts, now time.Time) error {
	raw, e := json.Marshal(r.Receipts)
	if e != nil || len(raw) > 4096 || len(r.Receipts) > 3 {
		return accountRefusal("processing_limit")
	}
	v := memql.VersionTimeAfter(r.Version, now)
	call, e := langparser.RenderCall("saveCallsProcessingReceipt", map[string]any{"stateId": r.ID, "versionTime": versionStamp(v), "siteId": r.SiteID, "roomId": r.RoomID, "trackId": r.TrackID, "epoch": r.Epoch, "receiptData": string(raw)})
	fence := absent(processingReceiptConcept, r.ID)
	if !r.Version.IsZero() {
		fence = at(processingReceiptConcept, r.ID, r.Version)
	}
	e = s.writeAs(auth.ContextWithInternalOrigin(ctx), owner, siteAccount, fence, "processing replay metadata", call, e)
	if e == nil {
		r.Version = v
	}
	return e
}

// processingRateState is the room's processing rate row, decoded: the per-second publication
// counter every publish spends, and the transcript's receive sequence, its saved text bytes and
// when it reached a bound (design 2026-11-29-transcripts sections 5 and 10; Task E5).
//
// WHY THE TRANSCRIPT'S SEQUENCE LIVES ON THIS ROW. Every publish already writes it, under the
// room gate, at a version after the one it read; advancing the sequence in that same write
// costs no extra write and no extra fence, and two replicas publishing at once take sequences
// in the order the gate serialises them. The transcript state would be the obvious home, but a
// write per segment there is the growing document replicas would race on (design section 10),
// and it would contend with the stop, the readers and the removals that share that row. A
// saved segment's row id derives from (room, sequence) (callrules.TranscriptSegmentID), so the
// segments are found by id with no index or lookup key; a sequence whose save failed is a hole
// a reader skips. The row keeps two days (the concept's @retention) so the close, up to ten
// minutes after a call of up to 24 hours, can still read the final sequence.
type processingRateState struct {
	SiteID, RoomID                      string
	Second                              int64
	Count                               int
	TranscriptSequence, TranscriptBytes int64
	TranscriptLimitAt, Version          time.Time
}

// processingRate reads a room's rate row, fresh; nil when nothing was ever published in it.
// site and room are bare ids; a row naming another is refused.
func (s *Store) processingRate(ctx context.Context, owner, siteAccount, site, room string) (*processingRateState, error) {
	call, e := langparser.RenderCall("callsProcessingRateById", map[string]any{"id": room})
	rows, e := s.readAs(auth.ContextWithInternalOrigin(memql.ContextWithFreshRead(ctx)), owner, siteAccount, "processing rate metadata", call, e)
	if e != nil || len(rows) == 0 {
		return nil, e
	}
	r := rows[0]
	out := &processingRateState{SiteID: memql.BareShortId(rowString(r, "siteId")), RoomID: memql.BareShortId(rowString(r, "roomId")), Second: int64(rowInt(r, "rateSecond")), Count: rowInt(r, "rateCount"), TranscriptSequence: int64(rowInt(r, "transcriptSequence")), TranscriptBytes: int64(rowInt(r, "transcriptBytes")), TranscriptLimitAt: rowTime(r, "transcriptLimitAt"), Version: rowTime(r, "createdAt")}
	if out.SiteID != site || out.RoomID != room || out.TranscriptSequence < 0 || out.TranscriptBytes < 0 {
		return nil, accountRefusal("processing_unavailable")
	}
	return out, nil
}

// saveProcessingRate writes a new version of the rate row under a version fence: absent for
// the first write, at the version it read for every later one. AN INSERT AT AN EXISTING ID
// INHERITS EVERY FIELD IT OMITS (the engine's read-merge, memql#1709), so a field is cleared
// only by sending it empty or nil. Every write sends the transcript fields as read, the visual
// observations' writes included, so what a version holds never rests on the merge. A zero value
// is left out, which is how an older row reads it; leaving it out inherits the previous value,
// which is safe because the sequence and the bytes only grow and the limit moment is written
// once and never cleared.
func (s *Store) saveProcessingRate(ctx context.Context, owner, siteAccount string, r *processingRateState, now time.Time) error {
	v := memql.VersionTimeAfter(r.Version, now)
	args := map[string]any{"stateId": r.RoomID, "versionTime": versionStamp(v), "siteId": r.SiteID, "roomId": r.RoomID, "rateSecond": r.Second, "rateCount": r.Count}
	if r.TranscriptSequence > 0 {
		args["transcriptSequence"] = r.TranscriptSequence
	}
	if r.TranscriptBytes > 0 {
		args["transcriptBytes"] = r.TranscriptBytes
	}
	if !r.TranscriptLimitAt.IsZero() {
		args["transcriptLimitAt"] = versionStamp(r.TranscriptLimitAt)
	}
	call, e := langparser.RenderCall("saveCallsProcessingRate", args)
	fence := absent(processingRateConcept, r.RoomID)
	if !r.Version.IsZero() {
		fence = at(processingRateConcept, r.RoomID, r.Version)
	}
	e = s.writeAs(auth.ContextWithInternalOrigin(ctx), owner, siteAccount, fence, "processing rate metadata", call, e)
	if e == nil {
		r.Version = v
	}
	return e
}

// takeTranscript decides the receive sequence of one segment about to be saved, saveBytes of
// text: the next sequence, with its bytes added, unless the segment would pass the call's
// bounds (callrules.TranscriptSegmentLimit segments, TranscriptTextLimit bytes). Then nothing
// is saved, from that moment for the rest of the call -- even a later segment small enough to
// fit, so the transcript stops at one point rather than with holes -- and TranscriptLimitAt
// records the moment once. A publication that saves nothing (saveBytes 0) takes no sequence.
func (r *processingRateState) takeTranscript(saveBytes int, now time.Time) (sequence int64, limited bool) {
	if saveBytes <= 0 {
		return 0, false
	}
	if !r.TranscriptLimitAt.IsZero() {
		return 0, true
	}
	if r.TranscriptSequence >= callrules.TranscriptSegmentLimit || r.TranscriptBytes+int64(saveBytes) > callrules.TranscriptTextLimit {
		r.TranscriptLimitAt = now
		return 0, true
	}
	r.TranscriptSequence++
	r.TranscriptBytes += int64(saveBytes)
	return r.TranscriptSequence, false
}

// takeProcessingPublication spends one of the room's publications for this second, and, for
// a transcript segment to be saved (saveBytes > 0), takes its receive sequence in the same
// rate-row write (takeTranscript). When the call has reached a bound the sequence is 0 and
// limitAt is the moment the rate row recorded reaching it (transcriptLimitAt), which the
// limit gap is noted at: a publication whose note failed leaves the row's moment, so a later
// one notes the gap at when the bound was reached rather than at its own time. limitAt is zero
// otherwise. Called under the cross-replica room gate, with a version fence as a second guard.
// Failed sends and partial writes can spend quota, or leave a sequence unused, but never
// expand either. A refused (rate-limited) publication takes no sequence.
func (s *Store) takeProcessingPublication(ctx context.Context, owner, siteAccount string, j *processingJournal, now time.Time, saveBytes int) (sequence int64, limitAt time.Time, err error) {
	r, e := s.processingRate(ctx, owner, siteAccount, j.SiteID, j.RoomID)
	if e != nil {
		return 0, time.Time{}, e
	}
	if r == nil {
		r = &processingRateState{SiteID: j.SiteID, RoomID: j.RoomID}
		if j.LegacySecond == now.Unix() {
			r.Second, r.Count = j.LegacySecond, j.LegacyCount
		}
	}
	count := 0
	if r.Second == now.Unix() {
		count = r.Count
	}
	if count < 0 || count >= 16 {
		return 0, time.Time{}, accountRefusal("processing_rate_limited")
	}
	r.Second, r.Count = now.Unix(), count+1
	sequence, limited := r.takeTranscript(saveBytes, now)
	if e = s.saveProcessingRate(ctx, owner, siteAccount, r, now); e != nil {
		return 0, time.Time{}, e
	}
	if limited {
		limitAt = r.TranscriptLimitAt
	}
	return sequence, limitAt, nil
}
