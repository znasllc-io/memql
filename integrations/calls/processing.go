package calls

import (
	"cmp"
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
// call's transcription. seatAuthorities is the one place that answers all three, for every
// decision that asks (its callers are listed at it), so they cannot disagree. A session poll
// asks it for the asking seat alone, and only to say that no worker holds a lease; the speakers
// a seat is told about come from the lease's own record of what it processes
// (processingSpeakers), so a poll's cost does not grow with the room. Regression tests:
// processing_capture_db_test.go.

// seatAuthority is what one admission may have processed now. Occupying says the seat
// holds its place in the room; Speech, Safety and Insights are explained at seatAuthorities.
type seatAuthority struct{ Occupying, Speech, Safety, Insights bool }

// seatAuthorities answers, for each admission of the given seats, what a lease may carry
// for it. Its reads use the caller's context, and t is the caller's read of the transcript
// state (nil when the call is not transcribed or has no state yet). Its callers:
//   - the lease (processingLease), for every seat of the room;
//   - the publish recheck of a camera, screen, text-tone or incomplete result
//     (processing_publish.go), for the publishing seat alone;
//   - the sampler exemption (processingSampler), for the leased seats;
//   - room discovery (handleProcessingRooms), one seat at a time until one has something to
//     process;
//   - the session status (processingStatus), for the asking seat alone, and only when no
//     worker holds a lease (final engine review M4);
//   - the transcript's close (transcript_delivery.go finalTranscriptPause), for the seats of a
//     room whose outage ran into the call's end, to note that last pause.
//
// Consent does not call it and asks processingSeatAuthorized. The lease, the publish and the
// close pass a fresh read (memql.ContextWithFreshRead) taken under the room gate, which is
// what makes them safe across replicas; room discovery passes its own context and only
// nominates rooms, which the lease then decides, and the session status only words a reason.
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
	// A PRIVATE CALL IS NEVER PROCESSED (private_visit.go's file note): it is never leased
	// to the worker, so no sampler is ever let into it or exempted from reconciliation.
	// Neither is a call whose opener waits for capacity (capacity_open.go): nobody is in it,
	// and its talk load is held only once it is admitted.
	if !p.ProcessingEnabled || !r.open() || familyRoom(r) || r.private() || !r.bounded() || r.CapacityWaiting || fundingRoomAllowed(r, now) != nil {
		return false
	}
	c, e := decodeUsageConfig(r.UsageConfig)
	return e == nil && c.ParticipationMode != familyMode
}

// processingEndGrace reports whether a room that ended is still within ProcessingSpeechGrace
// of its end (processingCallEnd, from its journal j, which may be nil) and was otherwise
// eligible: the end of a call is a departure for every speech track, so words already heard
// when the media room was deleted are kept (the worker drains its final lease instead of
// stopping). Only transcripts are accepted then (processingPublish). Funding is not asked
// again: it was valid when the final lease was granted, the room's media is gone, and an
// allowance that ran out is often exactly why the room ended.
func processingEndGrace(r roomRow, p callrules.Policy, j *processingJournal, now time.Time) bool {
	if !p.ProcessingEnabled || r.open() || r.EndedAt.IsZero() || !now.Before(processingCallEnd(r, j).Add(callrules.ProcessingSpeechGrace)) || familyRoom(r) || r.private() || !r.bounded() {
		return false
	}
	c, e := decodeUsageConfig(r.UsageConfig)
	return e == nil && c.ParticipationMode != familyMode
}

// processingCallEnd is the moment the final speech grace counts from: the later of the room's
// recorded end and the moment that end was written (processingJournal.EndWrittenAt), never
// later than the moment the end was written. After End call the two agree. After a firm
// wrap-up, a spent allowance, or a host's End or the last leave after a firm deadline, the
// room records the settlement cutoff, which can be a whole reconcile interval (30 seconds),
// or more after a failed media deletion, before the media room was deleted; counting from it
// would spend the grace before the media went (final engine review M1).
func processingCallEnd(r roomRow, j *processingJournal) time.Time {
	if j != nil && j.EndWrittenAt.After(r.EndedAt) {
		return j.EndWrittenAt
	}
	return r.EndedAt
}

// stampProcessingEnd records on a transcribed room's processing journal the moment its end is
// written, for the final speech grace (processingCallEnd). endRows calls it under the gates it
// holds, the room's among them, just before it writes the room, so every end path records it.
//
// WHY THE MOMENT IS RECORDED rather than derived in the publish from the final lease, as
// max(endedAt, the lease's last renewal) -- the review's other option, which needs no write:
//   - a renewal can be up to ten seconds before the media room is deleted, so that rule
//     leaves a worker's drain as little as twenty of its thirty seconds;
//   - a spent allowance refuses every renewal from its deadline on, so the last renewal is
//     before the recorded end and that rule changes nothing for it;
//   - the moment endRows runs comes after the path's deletion of the media room, where it has
//     one, which is what the grace is measured from (an empty room's end deletes the media
//     room afterwards, or never, and records now as endedAt, so the moment adds nothing there).
//
// It costs one journal read for a transcribed room's end, and one write only when a lease is
// held: a room with no lease accepts no publish, so there is nothing to grace. BEST EFFORT:
// the end of a call never fails or waits on processing metadata, so a read or write that fails
// (a journal that does not decode, a version another writer moved) is logged and the grace
// counts from the recorded end, as it did before. The journal is written fenced on the
// version read, and every writer of it holds the room gate, as endRows does.
func (s *Service) stampProcessingEnd(ctx context.Context, r roomRow, written time.Time) {
	if _, transcribed := roomTranscription(r); !transcribed {
		return
	}
	j, err := s.store.processing(ctx, r.OwnerUserID, r.AccountID, r.ID)
	if err == nil && (j == nil || j.Lease.ID == "") {
		return
	}
	if err == nil {
		j.EndWrittenAt = written
		err = s.store.saveProcessing(ctx, r.OwnerUserID, r.AccountID, j, written)
	}
	if err != nil && s.logger != nil {
		s.logger.Warn("calls: the moment a call's end was written could not be recorded; its final speech grace counts from the recorded end", "component", pluginName, "room", r.ID, "reason", failureReason(err))
	}
}

// processingStatus is one seat's view of its call's processing, which every occupying seat's
// session poll asks (SessionCall). capabilities.transcription says the call's speech is
// transcribed now (a transcribed call whose transcript is open) and capabilities.insights that
// text tone may be chosen; consent is the asking seat's own processing choices; speakers is
// what the lease processes now (processingSpeakers).
//
// ONLY THE ASKING SEAT'S AUTHORITY IS WORKED OUT, and only when its answer is needed: to tell a
// seat whose media should be processed that no worker holds a lease (final engine review M4
// and its ruling). Working out every seat's authority on every poll read one sign-in per
// signed-in seat, and every seat polls (each one every 10 seconds, a host every 3), so a call's
// reads grew with the square of its size: about 1,000 a second for a 100-person call. The
// speakers come from the journal the poll reads anyway, so a poll costs the same whatever the
// room's size. What a seat is told about others is the lease's own record of the authority
// the last renewal found, at most one renewal (10 seconds) old; the gate that decides what is
// processed is still the lease and the publish recheck, which read every authority fresh.
func (s *Service) processingStatus(ctx context.Context, r roomRow, seat seatRow) (*callrules.ProcessingStatus, error) {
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
	if j != nil {
		out.Epoch = j.Epoch
		out.Reason = j.Reason
		out.Consent = j.consent(seat).ProcessingConsent
		out.Active = out.Eligible && j.Lease.ID != "" && now.Before(j.Lease.ExpiresAt)
	}
	// A seat whose media should be processed is told when no worker has held a lease for
	// longer than a lease lives: since the journal last changed, or since the room opened
	// when no worker ever leased it (a transcribed call needs no consent, so it may have no
	// journal before a worker's first lease). Only here is the asking seat's own authority
	// needed, so only here is it worked out.
	if out.Eligible && !out.Active && out.Reason == "" {
		since, journal := r.callStart(), j
		if j != nil {
			since = j.Version
		} else {
			journal = newProcessing(r)
		}
		if now.Sub(since) > processingTTL {
			authority, e := s.seatAuthorities(ctx, r, []seatRow{seat}, journal, t)
			if e != nil {
				return nil, e
			}
			if mine := authority[seat.Identity]; mine.Speech || mine.Safety {
				out.Reason = "processing_worker_unavailable"
			}
		}
	}
	out.Speakers = processingSpeakers(j, now)
	return out, nil
}

// processingSpeakersLimit bounds the speakers a status lists. The Callkey app refuses a whole
// status that lists more (clients/callkey processing-contract.ts readProcessing). A call holds
// at most 100 participants (callrules.ValidCallConfiguration), so only speakers that departed
// within the grace can pass it, and they give way first: a live speaker is never left out.
const processingSpeakersLimit = 100

// processingSpeakers is the status's speakers: the seats whose media the room's lease processes
// now, read from the journal alone (final engine review M4 and its ruling). A seat is listed
// from the tracks of the live lease, with its media identity, the consent revision and the
// transcription and text-tone flags the lease gave its tracks, and then from every speech track
// that departed the lease less than ProcessingSpeechGrace ago, because a departure is not a
// withdrawal: the worker may still publish a departed speaker's last words, and a page listing
// the speaker shows them. Those are the tracks a publish can name now (processingPublish, which
// also asks each speaker's own authority again before it saves or broadcasts anything), so the
// list holds every speaker whose captions the engine may broadcast; a speaker whose authority
// was withdrawn since the last renewal stays listed until the next one, and the engine sends
// nothing of theirs meanwhile.
//
//   - One speaker per seat, and per media identity, which the app requires. The tracks of one
//     admission (a microphone, a camera, a screen, and a microphone that departed while its
//     camera stays) share its identity and consent revision and are merged: transcription and
//     text tone are true when one of them carries it.
//   - A seat with a live track takes its identity and revision from the live lease, and a
//     seat with only departed speech from its newest departed generation. A generation under
//     another identity or revision -- a microphone that departed under an older consent
//     revision, an earlier admission that left before a rejoin -- is not listed beside it, so
//     the app drops that generation's last captions (the saved transcript keeps them).
//   - Nobody is listed while no lease holds their track, before a worker's first lease
//     included: a seat appears at most one renewal (10 seconds) after it is admitted, its
//     speech starting under that lease.
func processingSpeakers(j *processingJournal, now time.Time) []callrules.ProcessingSpeaker {
	out := []callrules.ProcessingSpeaker{}
	if j == nil {
		return out
	}
	bySeat, identities := map[string]int{}, map[string]bool{}
	add := func(track processingTrack) {
		if n, ok := bySeat[track.ParticipantID]; ok {
			if out[n].Identity == track.MediaIdentity && out[n].ConsentRevision == track.ConsentRevision {
				out[n].Transcription = out[n].Transcription || track.TranscriptionAllowed
				out[n].Insights = out[n].Insights || track.InsightsAllowed
			}
			return
		}
		if len(out) >= processingSpeakersLimit || identities[track.MediaIdentity] {
			return
		}
		bySeat[track.ParticipantID], identities[track.MediaIdentity] = len(out), true
		out = append(out, callrules.ProcessingSpeaker{Seat: track.ParticipantID, Identity: track.MediaIdentity, ConsentRevision: track.ConsentRevision, Transcription: track.TranscriptionAllowed, Insights: track.InsightsAllowed})
	}
	if j.Lease.ID != "" && now.Before(j.Lease.ExpiresAt) {
		for _, track := range j.Lease.Tracks {
			add(track)
		}
	}
	departed := slices.Clone(j.Departed)
	slices.SortStableFunc(departed, func(a, b processingDeparted) int { return cmp.Compare(b.Track.Epoch, a.Track.Epoch) })
	for _, d := range departed {
		if now.Before(d.At.Add(callrules.ProcessingSpeechGrace)) {
			add(d.Track)
		}
	}
	return out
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
	// A PRIVATE CALL TAKES NO PROCESSING CHOICE, a withdrawal included: nothing in it is
	// ever processed, so there is nothing to consent to or to withdraw.
	if r.private() {
		return privateRefusal()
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
