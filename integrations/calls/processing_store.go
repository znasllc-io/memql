package calls

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	callrules "github.com/znasllc-io/memql/component/calls"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
)

const processingConcept = "v1:calls:processingState"
const processingTTL = 30 * time.Second

// A publish accepts a still-leased speech track whose seat left or whose publication
// vanished as departed only while its lease lives (processingPublish): the lease listed the
// track at its last renewal, at most processingTTL ago, and that bound stays inside the speech
// grace only while processingTTL <= ProcessingSpeechGrace. This constant expression pins it at
// compile time: converting a negative duration to uint64 does not compile.
const _ = uint64(callrules.ProcessingSpeechGrace - processingTTL)

// Durable metadata only: no tokens, media, model output or transcript text.
//
// Every replica decides a lease or a publication from this row alone, read fresh under the
// room gate (processingLease, processingPublish); nothing about a lease lives in process
// memory, so a renewal on one replica and a publish on another agree (design
// 2026-11-29-transcripts section 10).
type processingJournal struct {
	Reason             string
	ID, SiteID, RoomID string
	Version            time.Time `json:"-"`
	// Epoch is the room's counter. Each leased track carries its own epoch, the value the
	// counter had when that track generation was first leased: a new or changed track
	// advances the counter and takes its value, an unchanged track keeps its epoch across
	// renewals. The bundle's revision is the counter, so it is at least every track's
	// epoch, which the media worker requires (it refuses a lease otherwise).
	Epoch    int64
	Consents map[string]processingConsent
	Lease    processingLeaseState
	// Read compatibility only. The next renewal replaces the old lease generation;
	// until then publication must still honor receipts issued by the previous server.
	LegacyReceipts map[string]processingReceipt `json:"Receipts,omitempty"`
	LegacySecond   int64                        `json:"RateSecond,omitempty"`
	LegacyCount    int                          `json:"RateCount,omitempty"`
	// Departed is the speech track generations a renewal set aside, each with the time of
	// that renewal: a track dropped because its seat left or its publication ended, and the
	// prior generation of a track that changed in place under a new epoch (a person's own
	// processing choice, a rename). Their transcripts stay publishable under this lease
	// until At + ProcessingSpeechGrace, so words already heard, queued or being recognised
	// are kept. Bounded (processingDepartedLimit), pruned past the grace at every renewal,
	// and emptied by a rotation: a new sampler identity means the worker cancelled
	// everything it held.
	Departed []processingDeparted `json:",omitempty"`
	// CoveredUntil is how far a worker's answer covers the room: it advances to the lease's
	// expiry on every grant and on every no-track answer (the worker asked and nothing was
	// there to process), and a capacity refusal, which revokes the lease, brings it back to
	// now (never forward). The transcript's pause gaps read it: a
	// grant or no-track answer more than TranscriptPauseThreshold past it first notes, as a
	// pause, the uncovered time somebody could have been transcribed in (noteUncoveredSpeech,
	// Task E5); one running into the call's end is noted by the transcript's close
	// (transcript_delivery.go closeTranscript), from here to the call's end.
	CoveredUntil time.Time
	// EndWrittenAt is the moment endRows wrote the call's end, recorded when a lease was held
	// then (stampProcessingEnd). The room's endedAt can be earlier than that moment: a firm
	// wrap-up deadline or a spent allowance is recorded as the settlement cutoff, which the
	// reconcile pass reaches only at its first run after it, or later after a failed media
	// deletion. The final speech grace counts from the later of the two (processingCallEnd),
	// because it keeps speech already heard when the media room is deleted, and the end is
	// written after the path's deletion of the media room, where it has one (final engine review
	// M1; an empty room's end deletes it afterwards, or never, and records now as endedAt, so the
	// moment adds nothing there). Zero for a call that has not ended, one whose end found no
	// lease, and one whose record failed: the grace then counts from endedAt, as it did before.
	EndWrittenAt time.Time `json:",omitzero"`
}

// processingDeparted is one speech track a renewal dropped as a departure, and when.
type processingDeparted struct {
	Track processingTrack
	At    time.Time
}

// processingDepartedLimit bounds Departed like the lease's own track inventory.
const processingDepartedLimit = 300

type processingConsent struct {
	callrules.ProcessingConsent
	Identity                string
	JoinedAt                time.Time
	GrantID, ApprovalDigest string
}
type processingLeaseState struct {
	ID, Identity, Owner string
	// Manager is the speech manager the lease was granted to (the lease call's managerId),
	// "" for a lease granted without a report. Two managers run under one operator identity,
	// so Owner alone cannot say whose a lease is; a lease call naming another manager is
	// refused processing_lease_busy even when it names this lease's id (processing_capacity.go).
	Manager   string `json:",omitempty"`
	ExpiresAt time.Time
	Tracks    []processingTrack
}
type processingTrack struct {
	RoomID               string `json:"room_id"`
	ParticipantID        string `json:"participant_id"`
	MediaIdentity        string `json:"media_identity"`
	TrackID              string `json:"track_id"`
	DisplayName          string `json:"display_name"`
	Epoch                int64  `json:"epoch"`
	ConsentRevision      string `json:"consent_revision"`
	ExpiresAt            int64  `json:"expires_at"`
	Source               string `json:"source"`
	SafetyAllowed        bool   `json:"safety_allowed"`
	TranscriptionAllowed bool   `json:"transcription_allowed"`
	InsightsAllowed      bool   `json:"insights_allowed"`
}

func (s *Store) processing(ctx context.Context, owner, siteAccount, room string) (*processingJournal, error) {
	call, e := langparser.RenderCall("callsProcessingById", map[string]any{"id": room})
	rows, e := s.readAs(auth.ContextWithInternalOrigin(memql.ContextWithFreshRead(ctx)), owner, siteAccount, "processing authority", call, e)
	if e != nil || len(rows) == 0 {
		return nil, e
	}
	r := rows[0]
	raw := rowString(r, "stateData")
	var j processingJournal
	if len(raw) > 524288 || json.Unmarshal([]byte(raw), &j) != nil || j.ID != room || j.RoomID != room || j.SiteID != memql.BareShortId(rowString(r, "siteId")) || len(j.Consents) > 128 || len(j.Lease.Tracks) > 300 || len(j.Departed) > processingDepartedLimit || j.Epoch < 0 {
		return nil, accountRefusal("processing_unavailable")
	}
	j.Version = rowTime(r, "createdAt")
	if j.Consents == nil {
		j.Consents = map[string]processingConsent{}
	}
	return &j, nil
}
func (s *Store) saveProcessing(ctx context.Context, owner, siteAccount string, j *processingJournal, now time.Time) error {
	raw, e := json.Marshal(j)
	if e != nil || len(raw) > 524288 || len(j.Consents) > 128 || len(j.Lease.Tracks) > 300 || len(j.Departed) > processingDepartedLimit {
		return accountRefusal("processing_limit")
	}
	v := memql.VersionTimeAfter(j.Version, now)
	call, e := langparser.RenderCall("saveCallsProcessing", map[string]any{"stateId": j.ID, "versionTime": versionStamp(v), "siteId": j.SiteID, "roomId": j.RoomID, "stateData": string(raw)})
	fence := absent(processingConcept, j.ID)
	if !j.Version.IsZero() {
		fence = at(processingConcept, j.ID, j.Version)
	}
	e = s.writeAs(auth.ContextWithInternalOrigin(ctx), owner, siteAccount, fence, "processing authority", call, e)
	if e == nil {
		j.Version = v
	}
	return e
}
func newProcessing(r roomRow) *processingJournal {
	return &processingJournal{ID: r.ID, RoomID: r.ID, SiteID: r.SiteID, Consents: map[string]processingConsent{}}
}
func (j *processingJournal) consent(s seatRow) processingConsent {
	c := j.Consents[s.ID]
	if c.Identity != s.Identity || !c.JoinedAt.Equal(s.JoinedAt) {
		return processingConsent{ProcessingConsent: callrules.ProcessingConsent{Revision: "0"}}
	}
	return c
}

// revoke ends the lease: a rotation. The counter advances, so every track the next lease
// holds takes a new epoch, and the departed tracks go with the lease they belonged to.
// CoveredUntil is the room's, not the lease's, and stays.
func (j *processingJournal) revoke() {
	j.Reason = ""
	j.Epoch++
	j.Lease = processingLeaseState{}
	j.Departed = nil
	j.LegacyReceipts, j.LegacySecond, j.LegacyCount = nil, 0, 0
}

// depart moves the speech tracks of old that current does not list into Departed, at now:
// a departure (or, called with one track and no current list, a generation replaced in
// place), whose words already heard stay publishable for the grace. Cameras, screens and
// text tone have no grace. The oldest entries give way past the bound.
func (j *processingJournal) depart(old, current []processingTrack, now time.Time) bool {
	moved := false
	for _, track := range old {
		if !track.TranscriptionAllowed || slices.ContainsFunc(current, func(t processingTrack) bool { return t.TrackID == track.TrackID }) {
			continue
		}
		j.Departed = append(j.Departed, processingDeparted{Track: track, At: now})
		moved = true
	}
	if over := len(j.Departed) - processingDepartedLimit; over > 0 {
		j.Departed = append([]processingDeparted(nil), j.Departed[over:]...)
	}
	return moved
}

// undepart forgets a track's departed generations when the track is leased again: the new
// generation supersedes them, and the worker cancels a retiring one when it is re-listed.
func (j *processingJournal) undepart(track string) {
	j.Departed = slices.DeleteFunc(j.Departed, func(d processingDeparted) bool { return d.Track.TrackID == track })
}

// pruneDeparted drops departed tracks whose grace is over.
func (j *processingJournal) pruneDeparted(now time.Time) bool {
	before := len(j.Departed)
	j.Departed = slices.DeleteFunc(j.Departed, func(d processingDeparted) bool {
		return !now.Before(d.At.Add(callrules.ProcessingSpeechGrace))
	})
	return len(j.Departed) != before
}

// departed finds one departed generation of a track; the caller judges its grace.
func (j *processingJournal) departed(track string, epoch int64) (*processingDeparted, bool) {
	for n := range j.Departed {
		if j.Departed[n].Track.TrackID == track && j.Departed[n].Track.Epoch == epoch {
			return &j.Departed[n], true
		}
	}
	return nil, false
}
