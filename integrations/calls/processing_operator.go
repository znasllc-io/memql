package calls

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/znasllc-io/memql/component/auth"
	callrules "github.com/znasllc-io/memql/component/calls"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/id"
)

type processingBundle struct {
	LeaseID       string            `json:"lease_id"`
	Revision      int64             `json:"revision"`
	ExpiresAt     int64             `json:"expires_at"`
	RoomID        string            `json:"room_id"`
	MediaRoom     string            `json:"media_room"`
	MediaURL      string            `json:"media_url"`
	MediaToken    string            `json:"media_token"`
	MediaIdentity string            `json:"media_identity"`
	FamilyCall    bool              `json:"family_call"`
	Tracks        []processingTrack `json:"tracks"`
}

// The pinned self-hosted media configuration permits ten simultaneous video
// subscriptions per participant. Past it the lease drops EVERY visual track before
// minting its sampler token and says so (status reason processing_visual_capacity): a
// larger track budget must never imply silent visual coverage, and a partial set would
// check some people's cameras and not others'. Speech is never refused for it (design
// 2026-11-29-transcripts section 3; processingTracksFor). Keep this conservative limit
// across providers until their receive path is independently qualified.
const processingVisualPublicationLimit = 10

// Results are ephemeral to a run: only a transcribed call's segments are saved, natively, as
// its transcript (transcript_capture.go). Refuse run contexts before parsing anything because a
// run journal persists its statements and results, including tokens or captions.
//
// WHO MAY CALL THE THREE PROCESSING BUILTINS. Two kinds of caller, and no other.
//
//   - A CLUSTER OWNER's own session (the path before E10, unchanged, client boundary included):
//     the site is read under the caller, so a deployable of a client account that never admitted
//     the owner reads as absent and answers processing_not_available.
//   - A SPEECH WORKER's credential (auth.CallsWorker, Task E10). It is judged here, on EVERY
//     call, never trusted from the stream's admission: the stored credential is re-read fresh and
//     must be unrevoked and unexpired (workerStands), so a revoked worker stops at its next call
//     on any replica. It reaches any deployable, in any account, whose calls policy has
//     processingEnabled on, read as the deployment under internal origin because the worker is no
//     person and the client boundary judges people; a deployable with processing off answers
//     processing_not_available, and so does one that does not exist (a worker learns nothing about
//     which ids exist). The engine's pin (component/memql calls_worker_pin.go) has already refused
//     every other construct, so this is the only place the worker's reach is decided.
//
// It returns the context the rest of the call must run under (the worker marker cleared, so
// the engine does not refuse the call's own inner reads: the pin guards what a worker may ask
// for, not what the engine does to answer), the site, and the lease owner string: the cluster
// owner's user:identity as before, or worker:<credentialId>:<managerId> for a worker. A lease
// belongs to the credential AND the manager that holds it, so two credentials running one
// manager id never renew each other's leases (engine Ruling 5, carried from E9). A publish
// carries no manager id: its owner ends in ":" and the lease path completes it from the lease's
// recorded manager (leaseOwnedBy).
//
// Tested: worker_credential_db_test.go; processing_db_test.go for the cluster owner's path.
func (i *Integration) processingOperator(ctx context.Context, args map[string]any, allowed ...string) (context.Context, *siteView, string, error) {
	if e := refuseInARun(ctx, "Processing is available only to the trusted worker outside runs."); e != nil {
		return ctx, nil, "", e
	}
	worker, isWorker := auth.CallsWorkerFrom(ctx)
	a, ok := auth.AccessFromContext(ctx)
	if !isWorker && (!ok || a == nil || !a.IsClusterOwner()) {
		return ctx, nil, "", accountRefusal("processing_operator_required")
	}
	for k := range args {
		found := false
		for _, v := range allowed {
			if k == v {
				found = true
			}
		}
		if !found {
			return ctx, nil, "", callrules.ErrInvalid
		}
	}
	siteID, ok := args["siteId"].(string)
	if !ok || siteID == "" || len(siteID) > 128 {
		return ctx, nil, "", callrules.ErrInvalid
	}
	roomID, ok := args["roomId"].(string)
	if !ok || roomID == "" || len(roomID) > 128 {
		return ctx, nil, "", callrules.ErrInvalid
	}
	if isWorker {
		return i.workerProcessingCaller(ctx, worker, siteID, args)
	}
	site, e := i.siteFor(memql.ContextWithFreshRead(ctx), siteID)
	if e != nil {
		return ctx, nil, "", accountRefusal("processing_not_available")
	}
	return ctx, site, a.UserId + ":" + a.IdentityId, nil
}

// workerProcessingCaller is processingOperator's worker half (see its note).
func (i *Integration) workerProcessingCaller(ctx context.Context, w auth.CallsWorker, siteID string, args map[string]any) (context.Context, *siteView, string, error) {
	if e := i.workerStands(ctx, w); e != nil {
		return ctx, nil, "", e
	}
	inner := auth.WithoutCallsWorker(ctx)
	site, e := i.workerSite(inner, siteID)
	if e != nil {
		return ctx, nil, "", e
	}
	manager := ""
	if v, present := args["managerId"]; present && v != nil {
		// parseManagerReport validates the whole report; the owner only needs the id, and
		// only a valid one, or the call is invalid.
		m, ok := v.(string)
		if !ok || !managerIDPattern.MatchString(m) {
			return ctx, nil, "", callrules.ErrInvalid
		}
		manager = m
	}
	return inner, site, workerLeaseOwner(w.CredentialID, manager), nil
}

// workerLeaseOwner is a worker's lease owner string: the credential and the manager.
func workerLeaseOwner(credentialID, managerID string) string {
	return "worker:" + credentialID + ":" + managerID
}

// leaseOwnedBy says whether a stored lease belongs to the actor a call names. For a worker's
// publish (owner ending in ":", no manager id on the call) the lease's own recorded manager
// completes it; everything else is plain equality.
func leaseOwnedBy(lease processingLeaseState, actor string) bool {
	if strings.HasPrefix(actor, "worker:") && strings.HasSuffix(actor, ":") {
		return lease.Owner == actor+lease.Manager
	}
	return lease.Owner == actor
}

// credentialOfLeaseOwner is the worker credential a lease owner string names, empty for the
// cluster owner's own path (workerReport.CredentialID, engine Ruling 5).
func credentialOfLeaseOwner(owner string) string {
	rest, ok := strings.CutPrefix(owner, "worker:")
	if !ok {
		return ""
	}
	credential, _, _ := strings.Cut(rest, ":")
	return credential
}

// workerSite reads the deployable a worker names, as the deployment, and answers it only
// when its calls policy has processing on. Absent, unreadable, system-owned and processing-off
// are one answer, processing_not_available.
func (i *Integration) workerSite(ctx context.Context, siteID string) (*siteView, error) {
	cluster, err := asCluster(ctx)
	if err != nil {
		return nil, accountRefusal("processing_unavailable")
	}
	site, err := i.store.siteForCaller(memql.ContextWithFreshRead(cluster), siteID)
	if err != nil {
		return nil, accountRefusal("processing_unavailable")
	}
	if site == nil || site.SystemOwned {
		return nil, accountRefusal("processing_not_available")
	}
	policy, err := i.store.PolicyFor(memql.ContextWithFreshRead(ctx), site.OwnerUserID, site.AccountID, site.ID)
	if err != nil {
		return nil, accountRefusal("processing_unavailable")
	}
	if !policy.ProcessingEnabled {
		return nil, accountRefusal("processing_not_available")
	}
	return site, nil
}
func (i *Integration) handleProcessingLease(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	ctx, site, actor, e := i.processingOperator(ctx, args, "siteId", "roomId", "leaseId", "reset", "maxTracks", "managerId", "capacityTalkers", "backlogSeconds", "oldestLagMs")
	if e != nil {
		return nil, e
	}
	leaseID := ""
	if v, exists := args["leaseId"]; exists && v != nil {
		var ok bool
		leaseID, ok = v.(string)
		if !ok || len(leaseID) > 128 {
			return nil, callrules.ErrInvalid
		}
	}
	reset := false
	if v, exists := args["reset"]; exists && v != nil {
		var ok bool
		reset, ok = v.(bool)
		if !ok {
			return nil, callrules.ErrInvalid
		}
	}
	if reset && leaseID == "" {
		return nil, callrules.ErrInvalid
	}
	maxTracks, ok := wholeNumber(args["maxTracks"])
	if !ok || maxTracks < 0 || maxTracks > 300 {
		return nil, callrules.ErrInvalid
	}
	report, e := parseManagerReport(args)
	if e != nil {
		return nil, e
	}
	out, e := i.service.processingLeaseFor(ctx, callrules.SiteRef{SiteID: site.ID, OwnerUserID: site.OwnerUserID, AccountID: site.AccountID}, args["roomId"].(string), actor, leaseID, reset, maxTracks, report)
	if e != nil {
		return nil, e
	}
	raw, _ := json.Marshal(out)
	var payload map[string]any
	if json.Unmarshal(raw, &payload) != nil {
		return nil, accountRefusal("processing_unavailable")
	}
	return i.node("processingLease", payload)
}
func (i *Integration) handleProcessingPublish(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	ctx, site, actor, e := i.processingOperator(ctx, args, "siteId", "roomId", "leaseId", "revision", "event")
	if e != nil {
		return nil, e
	}
	leaseID, ok := args["leaseId"].(string)
	if !ok || leaseID == "" || len(leaseID) > 128 {
		return nil, callrules.ErrInvalid
	}
	// Use the same numeric normalizer as bounded policy arguments; fractional values reject.
	revision, ok := processingInteger(args["revision"])
	if !ok || revision < 1 {
		return nil, callrules.ErrInvalid
	}
	raw, e := json.Marshal(args["event"])
	if e != nil || len(raw) > 16384 {
		return nil, callrules.ErrInvalid
	}
	ev, e := decodeProcessingEvent(raw)
	if e != nil {
		return nil, e
	}
	receipt, e := i.service.processingPublish(ctx, callrules.SiteRef{SiteID: site.ID, OwnerUserID: site.OwnerUserID, AccountID: site.AccountID}, args["roomId"].(string), actor, leaseID, revision, ev)
	if e != nil {
		return nil, e
	}
	return i.node("processingPublish", receipt)
}

// narrowing: GUARDED -- the float arm requires 0 <= x <= 1e12 before either
// int64 conversion, then refuses fractional values. Invalid numbers are rejected,
// not saturated or interpreted as an unset zero; callers apply operation bounds.
func processingInteger(v any) (int64, bool) {
	switch x := v.(type) {
	case int:
		return int64(x), true
	case int64:
		return x, true
	case float64:
		if x >= 0 && x <= 1e12 && float64(int64(x)) == x {
			return int64(x), true
		}
	case json.Number:
		n, e := x.Int64()
		return n, e == nil
	}
	return 0, false
}

// processingLease grants, renews or refuses the trusted worker's lease of one room's
// tracks, under the room gate, from rows read fresh, so any replica decides the same
// (design 2026-11-29-transcripts sections 3 and 10; Task E4).
//
// WHAT A LEASE HOLDS. A microphone whose admission has speech authority, muted or not:
// a muted microphone sends no audio, and keeping it leased is what lets a speaker who mutes
// mid-sentence finish (the worker flushes on mute) and lets their next words after unmuting
// be heard from the first frame. A camera or screen whose admission chose safety checks,
// while it is unmuted. Past the visual limit every visual track is dropped and speech
// carries on (processingTracksFor).
//
// THE ROTATION RULE. The lease rotates -- a new lease id, a new sampler identity, the old
// sampler disconnected, every track a new epoch -- only when it is not alive (expired or
// none), the worker asks for a reset, an older server's receipts are still in the journal,
// or an admission still in the room lost speech or safety authority one of its tracks had
// (processingWithdrawn: a withdrawn consent, a host stop, removed words, a revoked sign-in
// or grant). Joins, leaves, mutes, the visual limit and text-tone changes update the lease
// in place: same id and sampler, each unchanged track keeps its epoch, each new or changed
// track takes the next value of the room's counter, and a speech track's prior generation
// moves to Departed both when the track drops (its seat left, its publication ended) and when
// it changes in place. A departure needs no forced disconnect because the departed
// publisher's media is gone; a withdrawal still disconnects, because that is the guarantee a
// worker loses media it lost authority for.
//
// COVERAGE AND PAUSES. Every grant and no-track answer advances the journal's CoveredUntil,
// and a capacity refusal brings it back to now; a grant or no-track answer that comes more
// than TranscriptPauseThreshold after it first notes the uncovered time somebody could have
// been transcribed in as a transcript pause (noteUncoveredSpeech, Task E5).
func (s *Service) processingLease(ctx context.Context, site callrules.SiteRef, roomID, actor, leaseID string, reset bool, maxTracks int) (processingBundle, error) {
	return s.processingLeaseFor(ctx, site, roomID, actor, leaseID, reset, maxTracks, nil)
}

// processingLeaseFor is processingLease for a manager that reported its capacity
// (processing_capacity.go says what that decides); a nil report is a lease granted with no
// talk-load decision, as before.
func (s *Service) processingLeaseFor(ctx context.Context, site callrules.SiteRef, roomID, actor, leaseID string, reset bool, maxTracks int, report *managerReport) (processingBundle, error) {
	none := processingBundle{}
	fresh := memql.ContextWithFreshRead(ctx)
	hint, e := s.store.roomByID(fresh, site.OwnerUserID, site.AccountID, roomID)
	if e != nil {
		return none, e
	}
	if hint == nil || hint.SiteID != site.SiteID {
		return none, callrules.ErrNotFound
	}
	backend, e := s.backendFor(fresh, *hint)
	if e != nil || backend == nil {
		return none, accountRefusal("processing_unavailable")
	}
	if _, ok := backend.(processingPublisher); !ok {
		return none, accountRefusal("processing_unavailable")
	}
	observed, e := backend.Participants(ctx, hint.MediaRoom)
	if e != nil {
		return none, accountRefusal("processing_unavailable")
	}
	server, e := s.store.MediaServerByID(fresh, hint.MediaServerID)
	if e != nil || server == nil {
		return none, accountRefusal("processing_unavailable")
	}
	credential, e := s.credential(fresh, *server)
	if e != nil {
		return none, e
	}
	// THE GATE SET. The room's, and with a report the manager's too: the talk-load decision
	// sums the manager's leases across rooms, so two replicas leasing two rooms to one
	// manager must serialize on it. One call names both (gates sorts them, so no order can
	// deadlock). No ledger write happens here, so commerceGlobalGate is not part of it.
	keys := []string{roomGate(roomID)}
	if report != nil {
		keys = append(keys, managerGate(report.ManagerID))
	}
	release, e := s.gates(ctx, keys...)
	if e != nil {
		return none, e
	}
	oldIdentity := ""
	defer func() {
		release()
		if oldIdentity != "" {
			s.disconnectProcessing(ctx, *hint, oldIdentity)
		}
	}()
	// The manager's report is stored whatever the answer is (advisory evidence for the
	// operator's reads; no decision reads it back: the arguments of the call itself decide).
	leasedOther, leasedNow := 0, 0
	if report != nil {
		defer func() {
			err := s.store.touchWorkerReport(fresh, workerReport{ManagerID: report.ManagerID, CredentialID: credentialOfLeaseOwner(actor), Capacity: report.capacityHundredths(), Leased: leasedNow,
				BacklogSeconds: report.BacklogSeconds, OldestLag: report.OldestLag, At: s.now()})
			if err != nil {
				s.logger.Warn("calls: a speech manager's report was not stored", "manager", report.ManagerID, "err", err)
			}
		}()
	}
	room, e := s.store.roomByID(fresh, site.OwnerUserID, site.AccountID, roomID)
	if e != nil {
		return none, e
	}
	if room == nil || room.SiteID != site.SiteID || room.MediaServerID != hint.MediaServerID {
		return none, callrules.ErrNotFound
	}
	policy, e := s.store.PolicyFor(fresh, site.OwnerUserID, site.AccountID, site.SiteID)
	if e != nil {
		return none, e
	}
	// An ended or ineligible room is refused before the journal is touched, so the final
	// lease stays as it was: its speech tracks drain under it (processingEndGrace).
	if !processingRoomEligible(*room, policy, s.now()) {
		return none, accountRefusal("processing_not_available")
	}
	j, e := s.store.processing(fresh, site.OwnerUserID, site.AccountID, roomID)
	if e != nil {
		return none, e
	}
	if j == nil {
		j = newProcessing(*room)
	}
	now := s.now()
	alive := j.Lease.ID != "" && now.Before(j.Lease.ExpiresAt)
	// BUSY ACROSS MANAGERS: a live lease belongs to the manager it was granted to. Two
	// managers share the operator's identity, so the owner check alone would let one renew
	// or reset the other's lease by naming its id; the manager recorded on the lease is
	// what keeps their rooms apart (TestAdmissionLeaseOnAnotherManagersRoomIsBusy).
	//
	// A CALL WITH NO MANAGER ID IS NOT ANY MANAGER (E10, engine Ruling 5 carried from E9): it may
	// not renew a lease another manager holds. Before, an absent report skipped this check, so a
	// bare call by the shared operator identity could renew (and so take over) a lease the
	// manager recorded on it; a lease granted with no manager records none and is unaffected.
	// A worker's owner string carries its manager too, which settles the same question per credential.
	otherManager := alive && j.Lease.Manager != "" && (report == nil || j.Lease.Manager != report.ManagerID)
	if alive && (leaseID != j.Lease.ID || !leaseOwnedBy(j.Lease, actor) || otherManager) {
		return none, accountRefusal("processing_lease_busy")
	}
	if reset && (!alive || leaseID != j.Lease.ID || !leaseOwnedBy(j.Lease, actor)) {
		return none, accountRefusal("processing_lease_expired")
	}
	seats, e := s.store.seatsForRoom(fresh, site.OwnerUserID, site.AccountID, roomID)
	if e != nil {
		return none, e
	}
	var transcript *transcriptState
	if _, transcribed := roomTranscription(*room); transcribed {
		if transcript, e = s.store.transcriptState(fresh, site.OwnerUserID, site.AccountID, roomID); e != nil {
			return none, e
		}
	}
	authority, e := s.seatAuthorities(fresh, *room, seats, j, transcript)
	if e != nil {
		return none, e
	}
	tracks, visualCapped, e := processingTracksFor(*room, j, seats, authority, observed)
	if e != nil {
		return none, e
	}
	reason := ""
	if visualCapped {
		reason = "processing_visual_capacity"
	}
	pruned := j.pruneDeparted(now)
	// The worker's own budget is a capacity refusal of the whole room, as before: the lease
	// ends (with its departed tracks). OVER CAPACITY IS NOT COVERAGE: the revoked lease no
	// longer covers the room, so CoveredUntil comes back to now -- only ever back, never
	// forward, so a refusal repeated each second keeps the first one's time -- and the next
	// grant notes the whole time the room was over capacity while somebody could have been
	// transcribed as a pause (noteUncoveredSpeech), instead of only what outlasted the revoked
	// lease's expiry, up to about forty seconds of cut speech otherwise.
	if maxTracks == 0 || len(tracks) > maxTracks {
		oldIdentity = j.Lease.Identity
		s.releaseRoomLease(fresh, roomID, j.Lease.Manager)
		j.revoke()
		j.Reason = "processing_capacity"
		if j.CoveredUntil.After(now) {
			j.CoveredUntil = now
		}
		if e = s.store.saveProcessing(fresh, site.OwnerUserID, site.AccountID, j, now); e != nil {
			return none, e
		}
		return none, accountRefusal("processing_capacity")
	}
	withdrawn := processingWithdrawn(j.Lease.Tracks, authority)
	rotate := !alive || reset || len(j.LegacyReceipts) > 0 || withdrawn
	if len(tracks) == 0 {
		// THE NO-TRACK ANSWER. When the lease's speakers departed (their seats left, their
		// microphones ended) the lease keeps its id, owner and sampler identity while their
		// speech drains: its tracks move to Departed and stay publishable for the grace,
		// even after the lease's own expiry, until the grace ends. Otherwise -- nothing
		// departed, a withdrawal, a reset, an old server's receipts, or a lease that expired
		// with tracks it never drained -- the lease ends as before, disconnecting its sampler.
		changed := pruned
		if j.Lease.ID != "" {
			speechLeft := slices.ContainsFunc(j.Lease.Tracks, func(t processingTrack) bool { return t.TranscriptionAllowed })
			drain := !reset && len(j.LegacyReceipts) == 0 && !withdrawn &&
				(alive && (speechLeft || len(j.Departed) > 0) || !alive && len(j.Lease.Tracks) == 0 && len(j.Departed) > 0)
			switch {
			case drain && len(j.Lease.Tracks) > 0:
				j.depart(j.Lease.Tracks, nil, now)
				j.Lease.Tracks = nil
				changed = true
			case !drain:
				oldIdentity = j.Lease.Identity
				s.releaseRoomLease(fresh, roomID, j.Lease.Manager)
				j.revoke()
				changed = true
			}
		}
		if j.Reason != reason {
			j.Reason, changed = reason, true
		}
		// A worker back after an outage may find nothing to lease (the speakers left or
		// unpublished meanwhile); the time it was away while somebody could have been
		// transcribed is noted all the same, before this answer covers the room again.
		if e = s.noteUncoveredSpeech(fresh, *room, seats, authority, transcript, j.CoveredUntil, now); e != nil {
			return none, e
		}
		// The worker asked and nothing was there: the room is covered. Written at most
		// about every fifteen seconds, since a worker retries an empty room each second.
		if j.CoveredUntil.Before(now.Add(processingTTL / 2)) {
			j.CoveredUntil, changed = now.Add(processingTTL), true
		}
		if changed {
			if e = s.store.saveProcessing(fresh, site.OwnerUserID, site.AccountID, j, now); e != nil {
				return none, e
			}
		}
		return none, accountRefusal("processing_no_consent")
	}
	// THE TALK-LOAD DECISION (processing_capacity.go). Only a grant that adds speech load to
	// the manager is judged: a new lease, or a renewal of a lease that carried no speech until
	// now. A lease the manager already holds with speech is never refused here.
	speech := carriesSpeech(tracks)
	load := 0
	if speech {
		load = roomTalkLoad(*room, policy, transcript)
	}
	if report != nil {
		leasedOther, e = s.store.leasedLoadOf(fresh, report.ManagerID, roomID, now)
		if e != nil {
			return none, e
		}
		leasedNow = leasedOther
		if load > 0 && (!alive || !carriesSpeech(j.Lease.Tracks)) {
			switch {
			case report.OldestLag >= processingManagerLagBound:
				if s.transcriptionRefusedDue(roomID, report.ManagerID, now) {
					s.noteCapacityEvent(fresh, "transcription_refused", "lag", site.SiteID, now)
				}
				return none, accountRefusal("processing_manager_behind")
			case leasedOther+load > report.capacityHundredths():
				if s.transcriptionRefusedDue(roomID, report.ManagerID, now) {
					s.noteCapacityEvent(fresh, "transcription_refused", string(callrules.DimTalkLoad), site.SiteID, now)
				}
				return none, accountRefusal("processing_manager_capacity")
			}
		}
		leasedNow = leasedOther + load
	}
	if rotate {
		oldIdentity = j.Lease.Identity
		j.revoke()
		j.Lease.ID, e = callrules.NewToken(s.random, tokenBytes)
		if e != nil {
			return none, e
		}
		j.Lease.Identity = "sampler-" + id.NewShortId()
		j.Lease.Owner = actor
	}
	if report != nil {
		j.Lease.Manager = report.ManagerID
	}
	j.depart(j.Lease.Tracks, tracks, now)
	j.Lease.ExpiresAt = now.Add(processingTTL)
	for n := range tracks {
		// PER-TRACK EPOCHS. A track the lease already held, unchanged, keeps its epoch, so
		// the worker carries on with it (same decoder positions, same receipts). A new or
		// changed track -- including one returning after it left, and every track after a
		// rotation -- takes the next value of the room's counter, so its epoch is new for
		// that track and never above the revision the bundle reports.
		prior := slices.IndexFunc(j.Lease.Tracks, func(t processingTrack) bool { return t.TrackID == tracks[n].TrackID })
		switch {
		case prior >= 0 && sameProcessingTracks([]processingTrack{j.Lease.Tracks[prior]}, []processingTrack{tracks[n]}):
			tracks[n].Epoch = j.Lease.Tracks[prior].Epoch
		case prior >= 0:
			// AN IN-PLACE CHANGE: the track stays leased under a new epoch because its
			// authority changed without being withdrawn -- most often the person's own
			// processing choice (a new consent revision, text tone on or off) or a rename.
			// Its prior speech generation departs for the grace, transcripts only, so words
			// of it already in flight are kept: a person's own choice must not cut their
			// speech. A camera or screen has no grace.
			j.depart([]processingTrack{j.Lease.Tracks[prior]}, nil, now)
			j.Epoch++
			tracks[n].Epoch = j.Epoch
		default:
			// A NEW OR RETURNING TRACK: generations it left behind in Departed are superseded
			// (the worker cancels a retiring generation when the track is listed again).
			j.undepart(tracks[n].TrackID)
			j.Epoch++
			tracks[n].Epoch = j.Epoch
		}
		tracks[n].ExpiresAt = j.Lease.ExpiresAt.Unix()
	}
	j.Reason = reason
	j.Lease.Tracks = tracks
	// PAUSE ON GRANT (design section 3, "Gaps"; transcript_capture.go). The grant ends any
	// time nothing covered the room: before it advances CoveredUntil, the uncovered stretch in
	// which somebody could have been transcribed is noted on the transcript as a pause, when
	// longer than TranscriptPauseThreshold. The note is written before the journal, so a
	// journal write that fails leaves the next attempt to extend the same pause rather than
	// lose it (addTranscriptGap merges a retried note).
	if e = s.noteUncoveredSpeech(fresh, *room, seats, authority, transcript, j.CoveredUntil, now); e != nil {
		return none, e
	}
	if j.Lease.ExpiresAt.After(j.CoveredUntil) {
		j.CoveredUntil = j.Lease.ExpiresAt
	}
	proof, e := s.mediaSamplerProof(fresh, *room, j)
	if e != nil {
		return processingBundle{}, e
	}
	token, e := MintPass(credential.Key, credential.Secret, callrules.KindSampler, room.MediaRoom, j.Lease.Identity, "Callkey processing", map[string]string{mediaAdmissionAttribute: proof}, processingTTL)
	if e != nil {
		return none, e
	}
	// The load the lease carries is recorded BEFORE the journal that grants it (write order:
	// what covers, then what is covered), so a crash between them leaves load that expires
	// with the lease and never a lease that carries none.
	if report != nil {
		if e = s.store.putRoomLease(fresh, room.ID, report.ManagerID, load, j.Lease.ExpiresAt); e != nil {
			return none, e
		}
	}
	if e = s.store.saveProcessing(fresh, site.OwnerUserID, site.AccountID, j, now); e != nil {
		return none, e
	}
	// The revision is the room's counter: at least every track's own epoch.
	return processingBundle{LeaseID: j.Lease.ID, Revision: j.Epoch, ExpiresAt: j.Lease.ExpiresAt.Unix(), RoomID: room.ID, MediaRoom: room.MediaRoom, MediaURL: server.PublicURL, MediaToken: token, MediaIdentity: j.Lease.Identity, Tracks: tracks}, nil
}

// sameProcessingTracks compares track lists as authority, ignoring each track's epoch and
// expiry: what the worker's same_authority compares.
func sameProcessingTracks(a, b []processingTrack) bool {
	a = append([]processingTrack(nil), a...)
	b = append([]processingTrack(nil), b...)
	for i := range a {
		a[i].Epoch = 0
		a[i].ExpiresAt = 0
	}
	for i := range b {
		b[i].Epoch = 0
		b[i].ExpiresAt = 0
	}
	return reflect.DeepEqual(a, b)
}

// processingTracksFor builds the tracks a lease may hold for these seats, from their
// authorities (seatAuthorities) and the publications the media server reports, sorted by
// track id, epochs unset. A microphone is leased for an admission with Speech, muted or
// not; a camera or screen for one with Safety, while unmuted. Text tone rides on the
// microphone (InsightsAllowed). The consent revision is the admission's processing choice
// revision, "0" when it never saved one, which the session's speakers list carries too.
//
// THE VISUAL LIMIT DROPS VISUAL TRACKS ONLY (design section 3). The pinned media
// configuration lets one participant subscribe to ten videos at once
// (processingVisualPublicationLimit). Past it every visual track is dropped, never a
// partial set that would cover some people's cameras and silently not others', and
// visualCapped tells the caller to say so; speech is never refused for it.
func processingTracksFor(r roomRow, j *processingJournal, seats []seatRow, authority map[string]seatAuthority, present []MediaParticipant) ([]processingTrack, bool, error) {
	tracks := []processingTrack{}
	seen := map[string]bool{}
	visual := 0
	for _, seat := range seats {
		a := authority[seat.Identity]
		if !a.Occupying || seat.Identity == "" || !a.Speech && !a.Safety {
			continue
		}
		c := j.consent(seat)
		for _, p := range present {
			if p.Identity != seat.Identity {
				continue
			}
			for _, t := range p.Tracks {
				if t.SID == "" || len(t.SID) > 128 || seen[t.SID] {
					continue
				}
				source := t.Source
				speech := source == "microphone" && a.Speech
				safety := (source == "camera" || source == "screen_share") && a.Safety && !t.Muted
				if !speech && !safety {
					continue
				}
				if source == "camera" && seat.Kind == string(callrules.KindAgent) {
					source = "agent_video"
				}
				if safety {
					visual++
				}
				seen[t.SID] = true
				tracks = append(tracks, processingTrack{RoomID: r.ID, ParticipantID: seat.ID, MediaIdentity: seat.Identity, TrackID: t.SID, DisplayName: seat.DisplayName, ConsentRevision: c.Revision, Source: source, SafetyAllowed: safety, TranscriptionAllowed: speech, InsightsAllowed: speech && a.Insights})
			}
		}
	}
	capped := visual > processingVisualPublicationLimit
	if capped {
		tracks = slices.DeleteFunc(tracks, func(t processingTrack) bool { return t.SafetyAllowed })
	}
	if len(tracks) > 300 {
		return nil, false, accountRefusal("processing_limit")
	}
	sort.Slice(tracks, func(i, j int) bool { return tracks[i].TrackID < tracks[j].TrackID })
	return tracks, capped, nil
}

// processingRoomsPageSize is how many rooms one discovery answer carries.
const processingRoomsPageSize = 100

// handleProcessingRooms lists the rooms a site's worker has something to process in, 100 at
// a time in a total order, with a cursor to the next page (Ruling 13).
//
// THE ORDER (Task E9). Rooms INSIDE THEIR RESERVATION come first: a room whose capacity
// hold is not an overrun (a booked call inside its booking, an instant start the ledger
// fitted) was promised its speech, and a worker that cannot take every room must take those
// before the rooms the ledger never promised (an overrun past a booking's end, a room with
// no hold). Within a rank, by room id. The cursor names the rank and id of the last room
// returned, so a page continues exactly where the previous one stopped even while rooms
// open and close between pages; a room that changes rank between pages may be seen twice
// or late, never lost for good, because the worker asks again every few seconds.
//
// WHY ALL ELIGIBLE ROOMS ARE READ EACH TIME. The order is by a rank no query sorts on, and
// the candidates query pages by id (100 a page, walked by the engine's cursor, so a site with
// more than 100 open rooms is no longer cut off at the first page). Open rooms are bounded by
// the installation's seats, so the walk is bounded; processingRoomsWalkLimit stops a runaway.
func (i *Integration) handleProcessingRooms(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	if e := refuseInARun(ctx, "Processing is available only to the trusted worker outside runs."); e != nil {
		return nil, e
	}
	worker, isWorker := auth.CallsWorkerFrom(ctx)
	a, ok := auth.AccessFromContext(ctx)
	if !isWorker && (!ok || a == nil || !a.IsClusterOwner()) {
		return nil, accountRefusal("processing_operator_required")
	}
	if isWorker {
		// The worker half of processingOperator (its note): judged fresh on every call.
		if e := i.workerStands(ctx, worker); e != nil {
			return nil, e
		}
		ctx = auth.WithoutCallsWorker(ctx)
	}
	for k := range args {
		if k != "siteId" && k != "cursor" {
			return nil, callrules.ErrInvalid
		}
	}
	siteID, ok := args["siteId"].(string)
	if !ok || siteID == "" || len(siteID) > 128 {
		return nil, callrules.ErrInvalid
	}
	afterRank, afterID, paged := 0, "", false
	if v, exists := args["cursor"]; exists && v != nil {
		c, ok := v.(string)
		if !ok || len(c) > 512 {
			return nil, callrules.ErrInvalid
		}
		if afterRank, afterID, ok = decodeRoomsCursor(c); !ok {
			return nil, callrules.ErrInvalid
		}
		paged = true
	}
	var site *siteView
	var e error
	if isWorker {
		site, e = i.workerSite(ctx, siteID)
	} else {
		site, e = i.siteFor(memql.ContextWithFreshRead(ctx), siteID)
		if e != nil {
			return nil, accountRefusal("processing_not_available")
		}
	}
	if e != nil {
		return nil, e
	}
	p, e := i.store.PolicyFor(ctx, site.OwnerUserID, site.AccountID, site.ID)
	if e != nil {
		return nil, e
	}
	var ranked []rankedRoom
	if p.ProcessingEnabled {
		rooms, e := i.store.processingCandidates(ctx, site.OwnerUserID, site.AccountID, site.ID)
		if e != nil {
			return nil, e
		}
		for _, row := range rooms {
			r := roomFromRow(row)
			if r.SiteID != site.ID || !processingRoomEligible(r, p, i.now()) {
				continue
			}
			// A room is discovered when one admission in it has something to process, by
			// the same authorities the lease uses. A transcribed call needs no consent, so
			// it may have no journal yet: its speech still counts.
			j, e := i.store.processing(ctx, site.OwnerUserID, site.AccountID, r.ID)
			if e != nil {
				return nil, e
			}
			if j == nil {
				j = newProcessing(r)
			}
			var transcript *transcriptState
			if _, transcribed := roomTranscription(r); transcribed {
				if transcript, e = i.store.transcriptState(ctx, site.OwnerUserID, site.AccountID, r.ID); e != nil {
					return nil, e
				}
			}
			seats, e := i.store.seatsForRoom(ctx, site.OwnerUserID, site.AccountID, r.ID)
			if e != nil {
				return nil, e
			}
			found := false
			for _, seat := range seats {
				authority, e := i.service.seatAuthorities(ctx, r, []seatRow{seat}, j, transcript)
				if e != nil {
					return nil, e
				}
				if got := authority[seat.Identity]; got.Speech || got.Safety {
					found = true
					break
				}
			}
			if !found {
				continue
			}
			rank := 1
			hold, e := i.store.holdByID(ctx, roomHoldID(r.ID))
			if e != nil {
				return nil, e
			}
			if hold != nil && !hold.Overrun {
				rank = 0
			}
			ranked = append(ranked, rankedRoom{rank: rank, id: r.ID})
		}
	}
	page, next := pageRankedRooms(ranked, paged, afterRank, afterID, processingRoomsPageSize)
	out := make([]map[string]string, 0, len(page))
	for _, r := range page {
		out = append(out, map[string]string{"room_id": r.id})
	}
	answer := map[string]any{"rooms": out, "limit": processingRoomsPageSize}
	if next != "" {
		answer["cursor"] = next
	}
	return i.node("processingRooms", answer)
}
