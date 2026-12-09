package calls

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/id"
)

const processingTopic = "callkey.processing.v1"

type processingPublisher interface {
	PublishProcessing(context.Context, string, []byte, []string) error
}
type processingReceipt struct {
	Digest, EventID, Segment string
	Position                 int64
	At                       time.Time
	// Sequence is the receive sequence a transcript's saved segment took (Task E5), 0 for a
	// result that saved nothing (another kind, or a transcript past the call's bounds). A
	// duplicate of this receipt saves the segment again under it when its row is missing
	// (transcript_capture.go's file note).
	Sequence int64 `json:",omitempty"`
}
type processingEvent struct {
	Kind            string                 `json:"kind"`
	RoomID          string                 `json:"room_id"`
	ParticipantID   string                 `json:"participant_id"`
	MediaIdentity   string                 `json:"media_identity"`
	TrackID         string                 `json:"track_id"`
	DisplayName     string                 `json:"display_name"`
	Epoch           int64                  `json:"epoch"`
	ConsentRevision string                 `json:"consent_revision"`
	Source          string                 `json:"source"`
	StartSample     int64                  `json:"start_sample,omitempty"`
	EndSample       int64                  `json:"end_sample,omitempty"`
	Text            string                 `json:"text,omitempty"`
	Language        string                 `json:"language,omitempty"`
	SegmentID       string                 `json:"transcript_segment_id,omitempty"`
	CapturedAt      float64                `json:"captured_at,omitempty"`
	Sequence        int64                  `json:"sequence,omitempty"`
	Observation     *processingObservation `json:"observation,omitempty"`
	Label           string                 `json:"label,omitempty"`
	Score           float64                `json:"score,omitempty"`
	Uncertainty     string                 `json:"uncertainty,omitempty"`
	Provenance      string                 `json:"provenance,omitempty"`
	Scope           string                 `json:"scope,omitempty"`
	Reason          string                 `json:"reason,omitempty"`
	// Live is a transcript's optional "pushed as a live caption" flag (Ruling 12). false means
	// the line is saved to the transcript and never broadcast: the engine's epoch is a counter,
	// not a clock, so it cannot tell a late line the worker caught up on from a live one. Absent
	// means live, as before. Accepted on a transcript only.
	Live *bool `json:"live,omitempty"`
}

// droppedReason is the incomplete event the worker sends for speech its catch-up queue
// dropped unheard: the range is on the same 16 kHz track clock a transcript uses
// (start_sample, end_sample, accepted on incomplete only with this reason).
const droppedReason = "catch_up_dropped"

func (e processingEvent) droppedRange() bool {
	return e.Kind == "incomplete" && e.Reason == droppedReason
}

// speechKind reports whether the event is judged like a transcript: by its speaker's speech
// authority without presence, accepted for a departed track within the grace, and never
// needing the media server's view of publications. A dropped range is speech's own gap.
func (e processingEvent) speechKind() bool { return e.Kind == "transcript" || e.droppedRange() }

type processingObservation struct {
	Score float64        `json:"nsfw_score"`
	Model string         `json:"model_revision"`
	Hash  processingHash `json:"hash_check"`
}
type processingHash struct {
	Status     string   `json:"status"`
	Provider   string   `json:"provider"`
	Candidates []string `json:"candidate_ids"`
}

func plainProcessingText(s string, max int) bool {
	if !utf8.ValidString(s) || utf8.RuneCountInString(s) > max {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) && r != '\n' && r != '\t' || unicode.Is(unicode.Cf, r) {
			return false
		}
	}
	return true
}
func decodeProcessingEvent(raw []byte) (processingEvent, error) {
	var ev processingEvent
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if d.Decode(&ev) != nil {
		return ev, callrules.ErrInvalid
	}
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(raw, &fields)
	allowed := []string{"kind", "room_id", "participant_id", "media_identity", "track_id", "display_name", "epoch", "consent_revision", "source"}
	switch ev.Kind {
	case "transcript":
		allowed = append(allowed, "start_sample", "end_sample", "text", "language", "transcript_segment_id", "live")
	case "visual_observation":
		allowed = append(allowed, "captured_at", "sequence", "observation")
	case "text_tone":
		allowed = append(allowed, "transcript_segment_id", "label", "score", "uncertainty", "provenance", "scope")
	case "incomplete":
		allowed = append(allowed, "reason", "transcript_segment_id")
		if ev.Reason == droppedReason {
			allowed = append(allowed, "start_sample", "end_sample")
		}
	default:
		return ev, callrules.ErrInvalid
	}
	for k := range fields {
		if !slices.Contains(allowed, k) {
			return ev, callrules.ErrInvalid
		}
	}
	for _, s := range []string{ev.RoomID, ev.ParticipantID, ev.MediaIdentity, ev.TrackID, ev.ConsentRevision} {
		if s == "" || len(s) > 128 || !plainProcessingText(s, 128) {
			return ev, callrules.ErrInvalid
		}
	}
	if len(ev.SegmentID) > 128 || !plainProcessingText(ev.SegmentID, 128) {
		return ev, callrules.ErrInvalid
	}
	if ev.Epoch < 1 || ev.Epoch > 1e12 || !plainProcessingText(ev.DisplayName, 80) {
		return ev, callrules.ErrInvalid
	}
	switch ev.Kind {
	case "transcript":
		if ev.StartSample < 0 || ev.EndSample <= ev.StartSample || ev.EndSample > 16000*86400 || ev.EndSample-ev.StartSample > 16000*90 || strings.TrimSpace(ev.Text) == "" || !plainProcessingText(ev.Text, 4096) || ev.SegmentID != fmt.Sprintf("%d:%d:%d", ev.Epoch, ev.StartSample, ev.EndSample) {
			return ev, callrules.ErrInvalid
		}
		if ev.Language != "" {
			if len(ev.Language) < 2 || len(ev.Language) > 3 {
				return ev, callrules.ErrInvalid
			}
			for _, c := range ev.Language {
				if c < 'a' || c > 'z' {
					return ev, callrules.ErrInvalid
				}
			}
		}
	case "visual_observation":
		o := ev.Observation
		if o == nil || math.IsNaN(o.Score) || o.Score < 0 || o.Score > 1 || ev.Sequence < 0 || ev.Sequence > 1<<53 || o.Model == "" || !plainProcessingText(o.Model, 128) || !plainProcessingText(o.Hash.Provider, 128) || len(o.Hash.Candidates) > 16 || !slices.Contains([]string{"unavailable", "low_quality", "no_candidate", "candidate", "fixture_only"}, o.Hash.Status) {
			return ev, callrules.ErrInvalid
		}
		for _, c := range o.Hash.Candidates {
			if !plainProcessingText(c, 128) {
				return ev, callrules.ErrInvalid
			}
		}
	case "text_tone":
		if !slices.Contains([]string{"positive wording", "negative wording", "mixed or neutral wording"}, ev.Label) || math.IsNaN(ev.Score) || ev.Score < -1 || ev.Score > 1 || ev.Uncertainty != "uncalibrated" || ev.Scope != "text wording only; not a participant assessment" || !plainProcessingText(ev.Provenance, 128) || ev.Provenance == "" || len(ev.SegmentID) > 128 {
			return ev, callrules.ErrInvalid
		}
	case "incomplete":
		if ev.Reason == "" || len(ev.Reason) > 128 {
			return ev, callrules.ErrInvalid
		}
		for _, r := range ev.Reason {
			if r != '_' && (r < 'a' || r > 'z') {
				return ev, callrules.ErrInvalid
			}
		}
		if ev.droppedRange() && (ev.StartSample < 0 || ev.EndSample <= ev.StartSample || ev.EndSample > 16000*86400) {
			return ev, callrules.ErrInvalid
		}
	}
	return ev, nil
}

// processingPublish accepts one result of the trusted worker under the room gate, after
// rechecking the authority it was produced under from rows read fresh (design
// 2026-11-29-transcripts sections 3 and 10; Task E4).
//
// THE LEASE: the lease id and owner it was granted to, and a revision in [1, room
// counter]. A revision older than the counter is fine: a track keeps its epoch while
// others join, leave or change, so a worker that has not yet renewed still publishes for
// its unchanged tracks. THE TRACK: the event's epoch is that track's OWN epoch, never
// another track's, and at most the revision it came with; the receipts and the stale check
// below are keyed by it, because the worker's decoder restarts sample positions at 0 for
// each new track epoch.
//
// DEPARTED SPEECH (transcripts only; cameras, screens and text tone have no grace). A
// transcript is still accepted, under the same lease id and owner, for a speech track that
//   - a renewal moved to Departed (its seat left, its publication ended, or it changed in
//     place under a new epoch and this is its prior generation), until
//     ProcessingSpeechGrace after that renewal, whether or not the lease has expired since;
//   - is still in the current, live lease although its seat has left or its publication
//     vanished: the lease is at most processingTTL old and listed it then, which is within
//     the grace because processingTTL <= ProcessingSpeechGrace (pinned in
//     processing_store.go);
//   - belongs to the final lease of a call that ended less than the grace ago
//     (processingEndGrace), even after the lease expired: the end of a call is a departure
//     for every speech track. The grace counts from the later of the room's recorded end
//     and the moment that end was written (processingCallEnd): a firm wrap-up or a spent
//     allowance records its cutoff as the end, up to a reconcile interval before the media
//     room was deleted.
//
// A departure is not a withdrawal, so a departed transcript still needs its seat's speech
// authority without the presence half (seatSpeechAllowed): a host stop, a removal of
// words, a host's removal, a revoked sign-in or grant refuse it.
//
// SAVING (Task E5). Every transcript accepted here is saved as a transcript segment, inside
// this room gate and before the broadcast: the rate row takes its receive sequence, the
// receipt records it, the segment row is written, then the caption is sent; a duplicate whose
// receipt names a sequence repairs a missing segment; past the call's bounds the caption is
// still sent and nothing is saved (transcript_capture.go's file note).
func (s *Service) processingPublish(ctx context.Context, site callrules.SiteRef, roomID, actor, leaseID string, revision int64, ev processingEvent) (map[string]any, error) {
	fresh := memql.ContextWithFreshRead(ctx)
	hint, e := s.store.roomByID(fresh, site.OwnerUserID, site.AccountID, roomID)
	if e != nil {
		return nil, e
	}
	if hint == nil || hint.SiteID != site.SiteID {
		return nil, callrules.ErrNotFound
	}
	backend, e := s.backendFor(fresh, *hint)
	if e != nil || backend == nil {
		return nil, accountRefusal("processing_unavailable")
	}
	sender, ok := backend.(processingPublisher)
	if !ok {
		return nil, accountRefusal("processing_unavailable")
	}
	// Only the exact per-seat recheck of a camera, screen, text-tone or incomplete result
	// reads what the media server shows; a transcript is judged by its speaker's speech
	// authority, which does not depend on the publication still being there.
	var observed []MediaParticipant
	if !ev.speechKind() {
		if observed, e = backend.Participants(ctx, hint.MediaRoom); e != nil {
			return nil, accountRefusal("processing_unavailable")
		}
	}
	release, e := s.gates(ctx, roomGate(roomID))
	if e != nil {
		return nil, e
	}
	defer release()
	room, e := s.store.roomByID(fresh, site.OwnerUserID, site.AccountID, roomID)
	if e != nil {
		return nil, e
	}
	if room == nil || room.SiteID != site.SiteID || room.MediaServerID != hint.MediaServerID {
		return nil, callrules.ErrNotFound
	}
	p, e := s.store.PolicyFor(fresh, site.OwnerUserID, site.AccountID, site.SiteID)
	if e != nil {
		return nil, e
	}
	now := s.now()
	eligible := processingRoomEligible(*room, p, now)
	if !eligible && !ev.speechKind() {
		return nil, accountRefusal("processing_not_available")
	}
	j, e := s.store.processing(fresh, site.OwnerUserID, site.AccountID, roomID)
	if e != nil {
		return nil, e
	}
	// The end grace is decided after the journal is read: it counts from the later of the
	// room's recorded end and the moment that end was written, which the journal holds
	// (processingCallEnd; final engine review M1).
	ending := false
	if !eligible {
		if !processingEndGrace(*room, p, j, now) {
			return nil, accountRefusal("processing_not_available")
		}
		ending = true
	}
	if j == nil || j.Lease.ID == "" || j.Lease.ID != leaseID || !leaseOwnedBy(j.Lease, actor) || revision < 1 || revision > j.Epoch {
		return nil, accountRefusal("processing_lease_expired")
	}
	// The packet's expiry: the lease's for a live track, the end of the grace for speech
	// that departed (zero when the track is live).
	var departedUntil time.Time
	// A track generation is its id AND its own epoch: a track that changed in place is
	// leased under its new epoch while its prior generation may still be in Departed.
	var track *processingTrack
	for n := range j.Lease.Tracks {
		if j.Lease.Tracks[n].TrackID == ev.TrackID && j.Lease.Tracks[n].Epoch == ev.Epoch {
			track = &j.Lease.Tracks[n]
			break
		}
	}
	switch {
	case track != nil && ending:
		departedUntil = processingCallEnd(*room, j).Add(callrules.ProcessingSpeechGrace)
	case track != nil && !now.Before(j.Lease.ExpiresAt):
		return nil, accountRefusal("processing_lease_expired")
	case track == nil:
		d, found := j.departed(ev.TrackID, ev.Epoch)
		if !found {
			return nil, accountRefusal("processing_authority_changed")
		}
		departedUntil = d.At.Add(callrules.ProcessingSpeechGrace)
		if !ev.speechKind() || !now.Before(departedUntil) {
			return nil, accountRefusal("processing_tracks_changed")
		}
		track = &d.Track
	}
	if ev.RoomID != room.ID || ev.ParticipantID != track.ParticipantID || ev.MediaIdentity != track.MediaIdentity || ev.Source != track.Source || ev.ConsentRevision != track.ConsentRevision || ev.Epoch != track.Epoch || ev.Epoch > revision {
		return nil, accountRefusal("processing_authority_changed")
	}
	if ev.speechKind() && !track.TranscriptionAllowed || ev.Kind == "text_tone" && !track.InsightsAllowed || ev.Kind == "visual_observation" && !track.SafetyAllowed {
		return nil, accountRefusal("processing_not_consented")
	}
	// Recheck only this speaker's current native admission, credential, consent
	// and publication. A result does not need to reread every other account.
	seat, e := s.store.seatByID(fresh, room.OwnerUserID, room.AccountID, track.ParticipantID)
	if e != nil {
		return nil, e
	}
	if seat == nil || seat.RoomID != room.ID {
		return nil, accountRefusal("processing_tracks_changed")
	}
	var transcript *transcriptState
	if _, transcribed := roomTranscription(*room); transcribed {
		if transcript, e = s.store.transcriptState(fresh, room.OwnerUserID, room.AccountID, room.ID); e != nil {
			return nil, e
		}
	}
	if ev.speechKind() {
		// Speech authority without presence: whether the speaker is still here, muted or
		// gone, the words it said under the lease count unless authority was withdrawn.
		allowed, e := s.seatSpeechAllowed(fresh, *room, *seat, transcript)
		if e != nil {
			return nil, e
		}
		if !allowed {
			return nil, accountRefusal("processing_tracks_changed")
		}
	} else {
		// A camera, screen, text-tone or incomplete result needs the track exactly as the
		// seat's current authority and publications would lease it now, so a withdrawn or
		// changed choice refuses an older result before the next renewal catches up.
		authority, e := s.seatAuthorities(fresh, *room, []seatRow{*seat}, j, transcript)
		if e != nil {
			return nil, e
		}
		current, _, e := processingTracksFor(*room, j, []seatRow{*seat}, authority, observed)
		if e != nil {
			return nil, e
		}
		valid := false
		for _, candidate := range current {
			if candidate.TrackID == track.TrackID && sameProcessingTracks([]processingTrack{candidate}, []processingTrack{*track}) {
				valid = true
				break
			}
		}
		if !valid {
			return nil, accountRefusal("processing_tracks_changed")
		}
	}
	if ev.Kind == "visual_observation" && (ev.CapturedAt < float64(now.Unix())-30 || ev.CapturedAt > float64(now.Unix())+1) {
		return nil, callrules.ErrInvalid
	}
	// Visual scores are observations only: there is no broadcast, stored finding,
	// or automatic enforcement. Retrying one cannot repeat a downstream effect,
	// so only the compact shared rate counter is written, never a result receipt.
	if ev.Kind == "visual_observation" {
		if _, _, e = s.store.takeProcessingPublication(fresh, site.OwnerUserID, site.AccountID, j, now, 0); e != nil {
			if callrules.ReasonOf(e) == "processing_rate_limited" {
				return map[string]any{"status": "rate_limited"}, nil
			}
			return nil, e
		}
		return map[string]any{"status": "published", "event_id": id.NewShortId()}, nil
	}
	ev.DisplayName = track.DisplayName // never trust worker-supplied attribution
	raw, e := json.Marshal(ev)
	if e != nil {
		return nil, callrules.ErrInvalid
	}
	digest := string(id.NewUntracked().FromBytes(raw))
	// Receipts belong to this track generation: its own epoch (ev.Epoch == track.Epoch).
	receipts, e := s.store.processingReceipts(fresh, site.OwnerUserID, site.AccountID, j, ev.TrackID, track.Epoch)
	if e != nil {
		return nil, e
	}
	// A dropped range has a receipt slot of its own: it must not replace the track's last
	// ordinary incomplete receipt (whose one-second spacing it is exempt from), and its own
	// retry is told apart by its digest, so one range is counted once.
	slot := ev.Kind
	if ev.droppedRange() {
		slot = droppedReason
	}
	prior, had := receipts.Receipts[slot]
	if had && prior.Digest == digest {
		// A DUPLICATE REPAIRS A MISSING SEGMENT. The receipt is written before the segment
		// (transcript_capture.go's file note), so a save that failed after it leaves a receipt
		// naming a sequence and no row; the worker's retry lands here, on whichever replica,
		// and saves the same words under that sequence at the time they were first received.
		// Saving an existing row again is success, so this is safe on every duplicate. It is
		// never broadcast again. Speech authority was asked above, so a duplicate after a stop
		// or a removal of words saves nothing.
		if ev.Kind == "transcript" && prior.Sequence > 0 {
			if e = s.saveTranscriptLine(fresh, *room, *seat, *track, ev, prior.Sequence, prior.At); e != nil {
				return nil, e
			}
		}
		return map[string]any{"status": "duplicate", "event_id": prior.EventID}, nil
	}
	if ev.Kind == "transcript" && had && ev.StartSample < prior.Position {
		return map[string]any{"status": "stale"}, nil
	}
	if ev.Kind == "text_tone" {
		spoken, ok := receipts.Receipts["transcript"]
		if !ok || spoken.Segment != ev.SegmentID || had && prior.Segment == ev.SegmentID {
			return map[string]any{"status": "stale"}, nil
		}
	}
	if ev.Kind == "incomplete" && !ev.droppedRange() && had && s.now().Sub(prior.At) < time.Second {
		return map[string]any{"status": "rate_limited"}, nil
	}
	// SAVING (design sections 5 and 10; transcript_capture.go's file note). Every transcript
	// accepted here is saved: seatSpeechAllowed has already answered that the call is
	// transcribed, its transcript open, and the speaker an agreed reader that removed nothing.
	// Its receive sequence is taken with the publication, in the same rate-row write.
	at := s.now()
	saveBytes := 0
	if ev.Kind == "transcript" {
		saveBytes = len(ev.Text)
	}
	sequence, limitAt, e := s.store.takeProcessingPublication(fresh, site.OwnerUserID, site.AccountID, j, at, saveBytes)
	if e != nil {
		if callrules.ReasonOf(e) == "processing_rate_limited" {
			return map[string]any{"status": "rate_limited"}, nil
		}
		return nil, e
	}
	if !limitAt.IsZero() {
		// PAST THE BOUNDS the caption is still broadcast and nothing is saved; the transcript
		// says when saving stopped, once (addTranscriptGap), at the moment the rate row
		// recorded reaching the bound. Noted before the receipt, so a failed note fails this
		// publish and its retry, not being a duplicate, notes it again at that same moment.
		if e = s.noteTranscriptPause(fresh, site.OwnerUserID, site.AccountID, *room, limitAt, time.Time{}, "limit"); e != nil {
			return nil, e
		}
	}
	// A DROPPED RANGE'S EFFECTS COME BEFORE ITS RECEIPT (processing_capacity.go noteDroppedRange):
	// the gap note merges a retry and the behind event is harmless twice, whereas a receipt
	// written first would turn a failed effect's retry into a duplicate that does nothing.
	if ev.droppedRange() {
		if e = s.noteDroppedRange(fresh, *room, j, ev, at); e != nil {
			return nil, e
		}
	}
	receipt := processingReceipt{Digest: digest, EventID: id.NewShortId(), Segment: ev.SegmentID, At: at, Sequence: sequence}
	if ev.Kind == "transcript" {
		receipt.Position = ev.EndSample
	}
	receipts.Receipts[slot] = receipt
	// The receipt (digest, position and the segment's sequence) is persisted before the
	// segment and the send: a retry is then a duplicate, which repairs a missing segment and is
	// never sent twice. An uncertain send may lose one live caption, never the saved segment.
	if e = s.store.saveProcessingReceipts(fresh, site.OwnerUserID, site.AccountID, receipts, at); e != nil {
		return nil, e
	}
	if sequence > 0 {
		if e = s.saveTranscriptLine(fresh, *room, *seat, *track, ev, sequence, at); e != nil {
			return nil, e
		}
	}
	// A dropped range and a line the worker caught up on are saved, not captioned: nothing is
	// broadcast for either (Rulings 12 and 13), so a late line never reads as live speech.
	if ev.droppedRange() || ev.Kind == "transcript" && ev.Live != nil && !*ev.Live {
		return map[string]any{"status": "published", "event_id": receipt.EventID}, nil
	}
	var packet map[string]any
	_ = json.Unmarshal(raw, &packet)
	packet["event_id"] = receipt.EventID
	packet["published_at"] = s.now().Unix()
	packet["expires_at"] = j.Lease.ExpiresAt.Unix()
	if !departedUntil.IsZero() {
		packet["expires_at"] = departedUntil.Unix()
	}
	if ev.Kind == "transcript" {
		packet["start_sample"] = ev.StartSample
		packet["end_sample"] = ev.EndSample
	}
	if ev.Kind == "text_tone" {
		packet["score"] = ev.Score
	}
	seats, e := s.store.seatsForRoom(fresh, site.OwnerUserID, site.AccountID, room.ID)
	if e != nil {
		return nil, e
	}
	recipients := []string{}
	for _, seat := range seats {
		if seat.occupying() {
			recipients = append(recipients, seat.Identity)
		}
	}
	payload, _ := json.Marshal(packet)
	// A short server data send shares the admission/consent gate, so consent cannot
	// commit withdrawn and then have an earlier result published afterwards.
	sendCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if len(recipients) > 0 {
		if e = sender.PublishProcessing(sendCtx, room.MediaRoom, payload, recipients); e != nil {
			return nil, accountRefusal("processing_delivery_uncertain")
		}
	}
	return map[string]any{"status": "published", "event_id": receipt.EventID}, nil
}
