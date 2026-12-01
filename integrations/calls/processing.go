package calls

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/id"
)

// processing.go -- who may have what processed, and the session's processing status.
//
// # Speech, safety and text tone (design 2026-11-29-transcripts section 3; Task E4)
//
// Speech is not a consent. In a transcribed call every admitted seat's microphone is
// transcribed under the agreement the seat gave at its join (seatRow.TranscriptNotice,
// Task E3), for as long as the transcript is open and the seat's Callkey is a recorded
// reader that has neither removed its words nor been removed by the host; in a call that is
// not transcribed no speech is processed at all. Camera and screen safety checks stay a
// per-admission opt-in, and so does text tone, which reads the transcript and so needs the
// call's transcription. seatAuthorities is the one place that answers all three, for the
// lease, the publish recheck, the sampler exemption, room discovery and the session status
// alike, so they cannot disagree. Regression tests: processing_capture_db_test.go.

// seatAuthority is what one admission may have processed now. Occupying says the seat
// holds its place in the room; Speech, Safety and Insights are explained at seatAuthorities.
type seatAuthority struct{ Occupying, Speech, Safety, Insights bool }

// seatAuthorities answers, for each admission of the given seats, what a lease may carry
// for it. Its reads use the caller's context, and t is the caller's read of the transcript
// state (nil when the call is not transcribed or has no state yet). Its callers are the lease
// (processingLease), the publish recheck (processing_publish.go), the sampler exemption
// (processingSampler), the session status (processingStatus) and room discovery
// (handleProcessingRooms); consent does not call it and asks processingSeatAuthorized. The
// lease and publish decisions pass a fresh read (memql.ContextWithFreshRead) taken under the
// room gate, which is what makes them safe across replicas; room discovery passes its own
// context and only nominates rooms, which the lease then decides.
//
// THE MAP IS KEYED BY MEDIA IDENTITY, ONE ADMISSION, not by seat. A seat that leaves and
// comes back is a new identity, so a track of its earlier admission finds no entry here and
// reads as departed (processingWithdrawn), never as withdrawn; a seat with no identity has
// no entry.
//
//   - Speech: the call is transcribed and its transcript is open; the seat occupies the room
//     with an agreement recorded at its latest join; its Callkey is in Readers and neither in
//     a removal of words nor in RemovedReaders; its sign-in still stands; and an agent seat's
//     grant, read from the agentData its admission wrote, belongs to this site and key, is
//     unexpired, unrevoked, still the approval the seat was admitted under, and carries the
//     transcript declaration. No processing consent and no processing scope: the agreement
//     takes their place for speech (design section 3, last bullet).
//   - Safety: the seat's own camera and screen choice under today's consent rule
//     (processingSeatAuthorized: this admission's consent, its sign-in, and an agent's
//     grant with the processing scope).
//   - Insights: Speech, an Insights call, and the seat's own text-tone choice under the same
//     consent rule (so an agent also needs its processing scope).
func (s *Service) seatAuthorities(ctx context.Context, r roomRow, seats []seatRow, j *processingJournal, t *transcriptState) (map[string]seatAuthority, error) {
	config, transcribed := roomTranscription(r)
	open := transcribed && t != nil && t.Status == "open"
	grants := grantReads{}
	out := make(map[string]seatAuthority, len(seats))
	for _, seat := range seats {
		if seat.Identity == "" {
			continue
		}
		if !seat.occupying() {
			if _, taken := out[seat.Identity]; !taken {
				out[seat.Identity] = seatAuthority{}
			}
			continue
		}
		a := seatAuthority{Occupying: true}
		c := j.consent(seat)
		if !open && !c.Safety && !c.Insights {
			out[seat.Identity] = a
			continue
		}
		signedIn, err := s.seatCredentialStands(ctx, r, seat)
		if err != nil {
			return nil, err
		}
		if signedIn {
			if a.Speech, err = s.seatSpeechStands(ctx, r, seat, open, t, grants); err != nil {
				return nil, err
			}
			consented := false
			if c.Safety || c.Insights {
				if consented, err = s.consentStands(ctx, r, seat, c, grants); err != nil {
					return nil, err
				}
			}
			a.Safety = c.Safety && consented
			a.Insights = a.Speech && config.Insights && c.Insights && consented
		}
		out[seat.Identity] = a
	}
	return out, nil
}

// seatSpeechAllowed is Speech for one seat without its presence half: the seat need not
// occupy the room. A publish asks it for a speech track that departed (its seat left, its
// publication ended, the call ended), because a departure is not a withdrawal, while every
// withdrawal -- a host stop, a removal of words, a host's removal, a revoked sign-in or
// grant -- still answers false.
func (s *Service) seatSpeechAllowed(ctx context.Context, r roomRow, seat seatRow, t *transcriptState) (bool, error) {
	_, transcribed := roomTranscription(r)
	if !transcribed || t == nil || t.Status != "open" {
		return false, nil
	}
	signedIn, err := s.seatCredentialStands(ctx, r, seat)
	if err != nil || !signedIn {
		return false, err
	}
	return s.seatSpeechStands(ctx, r, seat, true, t, grantReads{})
}

// seatSpeechStands is the transcript half of Speech for a seat whose sign-in stands.
func (s *Service) seatSpeechStands(ctx context.Context, r roomRow, seat seatRow, open bool, t *transcriptState, grants grantReads) (bool, error) {
	if !open || seat.TranscriptNotice == "" || seat.KeyID == "" || !slices.Contains(t.Readers, seat.KeyID) || slices.Contains(t.RemovedReaders, seat.KeyID) || slices.ContainsFunc(t.Removals, func(m transcriptRemoval) bool { return m.KeyID == seat.KeyID }) {
		return false, nil
	}
	if seat.Kind != string(callrules.KindAgent) {
		return true, nil
	}
	var b messageAgentBinding
	if len(seat.AgentData) > 4096 || json.Unmarshal([]byte(seat.AgentData), &b) != nil || b.GrantID == "" {
		return false, nil
	}
	d, err := grants.read(ctx, s.store, r.OwnerUserID, r.AccountID, b.GrantID)
	if err != nil {
		return false, err
	}
	return s.grantStands(r, seat, d, b.ApprovalDigest) && d.State.Request.TranscriptNotice != "", nil
}

// consentStands is today's consent rule for a seat whose sign-in stands: the consent was
// given by this admission, and an agent's under a live grant with the processing scope.
func (s *Service) consentStands(ctx context.Context, r roomRow, seat seatRow, c processingConsent, grants grantReads) (bool, error) {
	if c.Identity != seat.Identity || !c.JoinedAt.Equal(seat.JoinedAt) {
		return false, nil
	}
	if seat.Kind != string(callrules.KindAgent) {
		return true, nil
	}
	if c.GrantID == "" {
		return false, nil
	}
	d, err := grants.read(ctx, s.store, r.OwnerUserID, r.AccountID, c.GrantID)
	if err != nil {
		return false, err
	}
	return s.grantStands(r, seat, d, c.ApprovalDigest) && slices.Contains(d.State.Request.Scopes, "processing"), nil
}

// seatCredentialStands reports whether the seat's sign-in still belongs to its key on
// this site. A seat with no credential (a link guest) has nothing to revoke.
func (s *Service) seatCredentialStands(ctx context.Context, r roomRow, seat seatRow) (bool, error) {
	if seat.CredentialID == "" {
		return true, nil
	}
	cred, err := s.store.authenticationBinding(ctx, r.OwnerUserID, r.AccountID, seat.CredentialID)
	if err != nil {
		return false, err
	}
	return cred != nil && cred.RevokedAt.IsZero() && cred.KeyID == seat.KeyID && cred.SiteID == r.SiteID, nil
}

// grantStands reports whether an agent seat's grant still stands: the same site and key,
// unexpired, unrevoked, and still the human-approved authority (its approval digest) the
// seat recorded.
func (s *Service) grantStands(r roomRow, seat seatRow, d *delegationRow, digest string) bool {
	return d != nil && digest != "" && d.State.RevokedAt.IsZero() && s.now().Before(d.State.Request.ExpiresAt) && d.SiteID == r.SiteID && d.KeyID == seat.KeyID && delegationApprovalDigest(d) == digest
}

// grantReads holds the grants one decision has read, by id, so an agent's grant is read
// once for its speech and its consent. It lives for one call and is never shared.
type grantReads map[string]*delegationRow

func (g grantReads) read(ctx context.Context, store *Store, owner, siteAccount, grant string) (*delegationRow, error) {
	if d, seen := g[grant]; seen {
		return d, nil
	}
	d, err := store.delegation(ctx, owner, siteAccount, grant)
	if err != nil {
		return nil, err
	}
	g[grant] = d
	return d, nil
}

// processingWithdrawn is the rotation rule's test (design section 3): true when an
// admission that still occupies the room lost Speech or Safety that one of its old leased
// tracks had. A track whose admission left (its seat left, rejoined as a new identity, or is
// gone) is a departure, not a withdrawal; so are mutes, the visual limit and text-tone
// changes, which change or drop tracks without taking authority from an admission still in
// the room.
func processingWithdrawn(old []processingTrack, authority map[string]seatAuthority) bool {
	for _, track := range old {
		a, ok := authority[track.MediaIdentity]
		if !ok || !a.Occupying {
			continue
		}
		if track.TranscriptionAllowed && !a.Speech || track.SafetyAllowed && !a.Safety {
			return true
		}
	}
	return false
}

func processingRoomEligible(r roomRow, p callrules.Policy, now time.Time) bool {
	if !p.ProcessingEnabled || !r.open() || familyRoom(r) || !r.bounded() || fundingRoomAllowed(r, now) != nil {
		return false
	}
	c, e := decodeUsageConfig(r.UsageConfig)
	return e == nil && c.ParticipationMode != familyMode
}

// processingEndGrace reports whether a room that ended is still within ProcessingSpeechGrace
// of its end and was otherwise eligible: the end of a call is a departure for every speech
// track, so words already heard when the host pressed End are kept (the worker drains its
// final lease instead of stopping). Only transcripts are accepted then (processingPublish).
// Funding is not asked again: it was valid when the final lease was granted, the room's
// media is gone, and an allowance that ran out is often exactly why the room ended.
func processingEndGrace(r roomRow, p callrules.Policy, now time.Time) bool {
	if !p.ProcessingEnabled || r.open() || r.EndedAt.IsZero() || !now.Before(r.EndedAt.Add(callrules.ProcessingSpeechGrace)) || familyRoom(r) || !r.bounded() {
		return false
	}
	c, e := decodeUsageConfig(r.UsageConfig)
	return e == nil && c.ParticipationMode != familyMode
}

// processingStatus is one seat's view of its call's processing. capabilities.transcription
// says the call's speech is transcribed now (a transcribed call whose transcript is open)
// and capabilities.insights that text tone may be chosen; speakers lists every admission
// whose media is processed, each with transcription true when its speech is (every seat
// with speech authority, one that never saved a choice included, revision "0").
func (s *Service) processingStatus(ctx context.Context, r roomRow, seat seatRow, seats []seatRow) (*callrules.ProcessingStatus, error) {
	p, e := s.store.PolicyFor(ctx, r.OwnerUserID, r.AccountID, r.SiteID)
	if e != nil {
		return nil, e
	}
	now := s.now()
	out := &callrules.ProcessingStatus{Available: p.ProcessingEnabled, Eligible: processingRoomEligible(r, p, now), Consent: callrules.ProcessingConsent{Revision: "0"}, Speakers: []callrules.ProcessingSpeaker{}}
	j, e := s.store.processing(ctx, r.OwnerUserID, r.AccountID, r.ID)
	if e != nil {
		return out, e
	}
	if j == nil && !p.ProcessingEnabled {
		return nil, nil
	}
	config, transcribed := roomTranscription(r)
	var t *transcriptState
	if transcribed {
		if t, e = s.store.transcriptState(ctx, r.OwnerUserID, r.AccountID, r.ID); e != nil {
			return nil, e
		}
	}
	speech := transcribed && t != nil && t.Status == "open"
	if out.Eligible {
		out.Capabilities = callrules.ProcessingCapabilities{Safety: true, Transcription: speech, Insights: speech && config.Insights}
	}
	// A transcribed call needs no consent, so it may have no journal before a worker's
	// first lease; its speakers are listed all the same, from an empty journal's consents.
	journal := j
	if journal == nil {
		journal = newProcessing(r)
	}
	authority, e := s.seatAuthorities(ctx, r, seats, journal, t)
	if e != nil {
		return nil, e
	}
	if j != nil {
		out.Epoch = j.Epoch
		out.Reason = j.Reason
		out.Consent = j.consent(seat).ProcessingConsent
		out.Active = out.Eligible && j.Lease.ID != "" && now.Before(j.Lease.ExpiresAt)
	}
	// A seat whose media should be processed is told when no worker has held a lease for
	// longer than a lease lives: since the journal last changed, or since the room opened
	// when no worker ever leased it (a transcribed call writes no journal for a consent).
	mine := authority[seat.Identity]
	if out.Eligible && !out.Active && out.Reason == "" && (mine.Speech || mine.Safety) {
		since := r.OpenedAt
		if j != nil {
			since = j.Version
		}
		if now.Sub(since) > processingTTL {
			out.Reason = "processing_worker_unavailable"
		}
	}
	for _, member := range seats {
		if !member.occupying() {
			continue
		}
		a := authority[member.Identity]
		if !a.Speech && !a.Safety {
			continue
		}
		out.Speakers = append(out.Speakers, callrules.ProcessingSpeaker{Seat: member.ID, Identity: member.Identity, ConsentRevision: journal.consent(member).Revision, Transcription: a.Speech, Insights: a.Insights})
	}
	return out, nil
}

// processingSeatAuthorized is today's consent rule for one seat: it occupies the room, the
// consent was given by this admission, its sign-in stands, and an agent's grant stands with
// the processing scope. It decides Safety and the consent half of Insights, never Speech.
func (s *Service) processingSeatAuthorized(ctx context.Context, r roomRow, seat seatRow, c processingConsent) (bool, error) {
	if !seat.occupying() || c.Identity != seat.Identity || !c.JoinedAt.Equal(seat.JoinedAt) {
		return false, nil
	}
	signedIn, err := s.seatCredentialStands(ctx, r, seat)
	if err != nil || !signedIn {
		return false, err
	}
	return s.consentStands(ctx, r, seat, c, grantReads{})
}
func (s *Service) processingConsent(ctx context.Context, sess callrules.Session, req callrules.HostActionRequest) error {
	q := req.Processing
	if q == nil || q.RoomID == "" || q.Identity == "" || q.Revision == "" || len(q.Revision) > 128 || req.Seat != "" || req.RequestID != "" || req.ReviewDigest != "" {
		return callrules.ErrInvalid
	}
	site, e := checkSite(sess.Site)
	if e != nil {
		return e
	}
	release, e := s.gates(ctx, roomGate(q.RoomID))
	if e != nil {
		return e
	}
	oldIdentity := ""
	var room *roomRow
	defer func() {
		release()
		if oldIdentity != "" && room != nil {
			s.disconnectProcessing(ctx, *room, oldIdentity)
		}
	}()
	fresh := memql.ContextWithFreshRead(ctx)
	row, _, e := s.session(fresh, site, sess.Token, s.now())
	if e != nil {
		return e
	}
	seat, r, e := s.seatAndRoom(fresh, site.OwnerUserID, site.AccountID, row)
	if e != nil {
		return e
	}
	room = r
	if seat == nil || r == nil || r.ID != q.RoomID || seat.Identity != q.Identity || !seat.occupying() || !r.open() {
		return accountRefusal("processing_admission_changed")
	}
	if e = s.delegatedEffectAllowed(fresh, site, seat.KeyID); e != nil {
		return e
	}
	p, e := s.store.PolicyFor(fresh, r.OwnerUserID, r.AccountID, r.SiteID)
	if e != nil {
		return e
	}
	j, e := s.store.processing(fresh, r.OwnerUserID, r.AccountID, r.ID)
	if e != nil {
		return e
	}
	if j == nil {
		j = newProcessing(*r)
	}
	prior := j.consent(*seat)
	if (q.Safety && !prior.Safety || q.Insights && !prior.Insights) && !processingRoomEligible(*r, p, s.now()) {
		return accountRefusal("processing_not_available")
	}
	if q.Insights && !prior.Insights {
		// TEXT TONE NEEDS THE CALL'S TRANSCRIPTION (design section 3): it reads the
		// transcript's words, so it is offered only in a transcribed Insights call whose
		// transcript is open, and never after a host stop.
		config, transcribed := roomTranscription(*r)
		if !config.Insights || !transcribed {
			return accountRefusal("processing_not_available")
		}
		t, e := s.store.transcriptState(fresh, r.OwnerUserID, r.AccountID, r.ID)
		if e != nil {
			return e
		}
		if t == nil || t.Status != "open" {
			return accountRefusal("processing_not_available")
		}
	}
	same := prior.Safety == q.Safety && prior.Insights == q.Insights
	if prior.Revision != q.Revision {
		if same {
			return nil
		}
		return accountRefusal("processing_consent_changed")
	}
	if same {
		return nil
	}
	// At most one current consent per live seat. Prune departed admission metadata.
	seats, e := s.store.seatsForRoom(fresh, r.OwnerUserID, r.AccountID, r.ID)
	if e != nil {
		return e
	}
	for key, c := range j.Consents {
		found := false
		for _, member := range seats {
			if member.ID == key && member.occupying() && member.Identity == c.Identity {
				found = true
				break
			}
		}
		if !found {
			delete(j.Consents, key)
		}
	}
	c := processingConsent{ProcessingConsent: callrules.ProcessingConsent{Revision: id.NewShortId(), Safety: q.Safety, Insights: q.Insights}, Identity: seat.Identity, JoinedAt: seat.JoinedAt}
	c.GrantID, _ = ctx.Value(agentCallContext{}).(string)
	c.ApprovalDigest, _ = ctx.Value(agentApprovalContext{}).(string)
	allowed, e := s.processingSeatAuthorized(fresh, *r, *seat, c)
	if e != nil {
		return e
	}
	if !allowed && (q.Safety || q.Insights) {
		return accountRefusal("processing_admission_changed")
	}
	j.Consents[seat.ID] = c
	// THE ROTATION RULE, consent half (design section 3). Only a safety withdrawal by an
	// admission that holds a leased camera or screen ends the lease here, at once,
	// disconnecting its sampler after the gate: withdrawal is the guarantee that a worker
	// loses media it lost authority for, and that camera's media is still flowing. A safety
	// withdrawal with no leased camera or screen (muted, unpublished, or dropped for the
	// visual limit) withdraws nothing the worker receives, so the consent is saved and the
	// lease left alone. Any other change -- adding safety, adding or withdrawing text tone --
	// takes effect at the next renewal by changing only this seat's tracks (each takes a
	// new epoch, its prior speech generation departing for the grace), and until then the
	// publish recheck refuses a text-tone result the consent no longer covers.
	leasedVisual := slices.ContainsFunc(j.Lease.Tracks, func(t processingTrack) bool { return t.MediaIdentity == seat.Identity && t.SafetyAllowed })
	if prior.Safety && !q.Safety && leasedVisual {
		oldIdentity = j.Lease.Identity
		j.revoke()
	}
	return s.store.saveProcessing(fresh, r.OwnerUserID, r.AccountID, j, s.now())
}
func (s *Service) disconnectProcessing(ctx context.Context, r roomRow, identity string) {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
	defer cancel()
	b, e := s.backendFor(cleanup, r)
	if e == nil && b != nil {
		_ = b.RemoveParticipant(cleanup, r.MediaRoom, identity)
	}
}

// Called under the room gate. Identity alone is insufficient: only the exact live native
// lease for an eligible room exempts a sampler from reconciliation, while it carries at
// least one track (or speech that departed it is still draining within the grace) and no
// admission still in the room has lost authority one of its tracks had
// (processingWithdrawn, the same authorities the lease uses). A departure does not end the
// exemption: the departed publisher's media is gone, the next renewal drops its track, and
// a sampler kept connected through a drain is still connected when the next speaker joins
// under the same lease. The exemption still ends when the lease expires, even mid-drain, so
// a drained lease's sampler stays at most the grace (a lease lives processingTTL, which is no
// longer than the grace). A withdrawal ends it too, so reconciliation disconnects a sampler
// the renewal has not rotated yet.
func (s *Service) processingSampler(ctx context.Context, r roomRow, identity string) (bool, error) {
	j, e := s.store.processing(ctx, r.OwnerUserID, r.AccountID, r.ID)
	if e != nil || j == nil {
		return false, e
	}
	now := s.now()
	draining := slices.ContainsFunc(j.Departed, func(d processingDeparted) bool { return now.Before(d.At.Add(callrules.ProcessingSpeechGrace)) })
	if j.Lease.Identity != identity || j.Lease.ID == "" || !now.Before(j.Lease.ExpiresAt) || len(j.Lease.Tracks) == 0 && !draining {
		return false, nil
	}
	p, e := s.store.PolicyFor(ctx, r.OwnerUserID, r.AccountID, r.SiteID)
	if e != nil || !processingRoomEligible(r, p, s.now()) {
		return false, e
	}
	seats, e := s.store.seatsForRoom(ctx, r.OwnerUserID, r.AccountID, r.ID)
	if e != nil {
		return false, e
	}
	leased := []seatRow{}
	for _, seat := range seats {
		if slices.ContainsFunc(j.Lease.Tracks, func(t processingTrack) bool { return t.ParticipantID == seat.ID }) {
			leased = append(leased, seat)
		}
	}
	var t *transcriptState
	if _, transcribed := roomTranscription(r); transcribed {
		if t, e = s.store.transcriptState(ctx, r.OwnerUserID, r.AccountID, r.ID); e != nil {
			return false, e
		}
	}
	authority, e := s.seatAuthorities(ctx, r, leased, j, t)
	if e != nil {
		return false, e
	}
	return !processingWithdrawn(j.Lease.Tracks, authority), nil
}
