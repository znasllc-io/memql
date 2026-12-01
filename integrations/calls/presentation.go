package calls

import (
	"context"
	"maps"
	"reflect"
	"slices"
	"time"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
)

func (s *Service) workflowPresentation(ctx context.Context, site callrules.SiteRef, token string, req callrules.WorkflowRequest) (callrules.WorkflowResult, error) {
	out := callrules.WorkflowResult{ServerNow: s.now()}
	if !callrules.ValidPresentationRequest(req) {
		return out, callrules.ErrInvalid
	}
	held, _, e := s.session(ctx, site, token, s.now())
	if e != nil {
		return out, e
	}
	seat, hint, e := s.seatAndRoom(ctx, site.OwnerUserID, site.AccountID, held)
	if e != nil {
		return out, e
	}
	if hint == nil || seat == nil || !seat.occupying() {
		return out, notHost()
	}
	// Each phase uses a newly verified membership, including caller credentials
	// after any provider I/O. Reconcile and project under the same gates to
	// avoid serializing another full read of a result we already hold.
	committed := false
	e = s.mediaSignalGatedSeats(ctx, *hint, mediaSignalBinding{}, func(ctx context.Context, room roomRow, seats []seatRow) error {
		v, e := s.store.workflowState(ctx, site.OwnerUserID, site.AccountID, workflowStateID(site.SiteID, "run", room.ID))
		if e != nil {
			return e
		}
		if e = s.reconcilePresentationGated(ctx, room, seats, v); e != nil {
			return e
		}
		// Provider I/O may overlap independent credential/session revocation.
		// Use the freshly checked rows for every mutation and projection below.
		actor, e := s.readWorkflowActor(ctx, site, token, *held, *seat, room, req.Action)
		if e != nil {
			return e
		}
		held, seat := actor.session, actor.seat
		if v == nil || v.Run == nil {
			return accountRefusal("workflow_run_required")
		}
		if req.Action == "presentation_status" {
			out.Presentation = s.presentationProjectionForSeats(ctx, room, v, *seat, &seats)
			return nil
		}
		if !workflowFacilitates(v, room, *seat) {
			return notHost()
		}
		if e = s.workflowAgentVersionAllowed(ctx, site, held.KeyID, room, req, v.Run); e != nil {
			return e
		}
		seen, e := workflowOperationSeen(v, req, held.ID)
		if e != nil {
			return e
		}
		if seen {
			out.Presentation = s.presentationProjectionForSeats(ctx, room, v, *seat, &seats)
			return nil
		}
		if req.RunID != v.Run.ID || req.ExpectedRevision != v.Run.Revision || req.ExpectedEpoch != v.Run.ControlEpoch || req.Presentation.VisitID != v.Run.VisitID {
			return accountRefusal("workflow_revision_conflict")
		}
		if agentContextGrant(ctx) != "" && v.Run.Hold == "human" {
			return accountRefusal("workflow_human_control_hold")
		}
		revision := int64(0)
		if v.Presentation != nil {
			revision = v.Presentation.Revision
		}
		if req.Presentation.ExpectedRevision != revision {
			return accountRefusal("presentation_revision_conflict")
		}
		if req.Action == "presentation_set" {
			// The run's pinned definition decides the account check (workflowEntitlement).
			if e = s.workflowEntitlement(ctx, site, room, &v.Run.Definition); e != nil {
				return e
			}
			n, ok := callrules.WorkflowNodeByID(v.Run.Definition, v.Run.NodeID)
			if !ok || n.Type != "presentation" || workflowTerminal(v.Run) {
				return accountRefusal("presentation_step_required")
			}
			presenter, e := s.store.seatByID(ctx, room.OwnerUserID, room.AccountID, req.Presentation.PresenterSeatID)
			if e != nil {
				return e
			}
			if presenter == nil {
				return accountRefusal("presentation_admission_changed")
			}
			bound, _, e := s.presentationAdmissionForSeats(ctx, room, *presenter, &seats)
			if e != nil {
				return e
			}
			if e = s.presentationResourcesMatch(ctx, room, bound); e != nil {
				return e
			}
			p := &presentationIntent{RunID: v.Run.ID, VisitID: v.Run.VisitID, Revision: revision + 1, Active: true, Pending: true, Presenter: bound, Audience: *req.Presentation.Audience, Applied: map[string]presentationApplied{}}
			if v.Presentation != nil {
				p.Applied = maps.Clone(v.Presentation.Applied)
			}
			if req.Presentation.SpeakerSeatID != "" {
				speaker, e := s.store.seatByID(ctx, room.OwnerUserID, room.AccountID, req.Presentation.SpeakerSeatID)
				if e != nil {
					return e
				}
				if speaker == nil {
					return accountRefusal("presentation_speaker_unavailable")
				}
				p.Speaker, _, e = s.presentationAdmissionForSeats(ctx, room, *speaker, &seats)
				if e != nil {
					return e
				}
				if p.Speaker.Kind == "resource" || speaker.ID == presenter.ID {
					return accountRefusal("presentation_speaker_unavailable")
				}
				p.SpeakerExpiresAt = s.now().Add(time.Duration(req.Presentation.SpeakerSeconds) * time.Second)
			}
			v.Presentation = p
		} else {
			if v.Presentation == nil {
				v.Presentation = &presentationIntent{RunID: v.Run.ID, VisitID: v.Run.VisitID, Revision: 1, Applied: map[string]presentationApplied{}}
			} else {
				v.Presentation.Revision++
			}
			v.Presentation.Active = false
			v.Presentation.Pending = true
			v.Presentation.Reason = ""
			v.Presentation.Speaker = presentationAdmission{}
			v.Presentation.SpeakerExpiresAt = time.Time{}
		}
		v.Run.Revision++
		workflowRecord(v, req, held.ID, v.Run.Revision)
		if e = s.store.saveWorkflow(ctx, room.OwnerUserID, room.AccountID, v, s.now()); e != nil {
			return e
		}
		committed = true
		return nil
	})
	if e != nil || !committed {
		return out, e
	}
	// The new policy is durable before contacting the provider. Pending work
	// can be resumed by a different replica without replaying the mutation.
	e = s.mediaSignalGatedSeats(ctx, *hint, mediaSignalBinding{}, func(ctx context.Context, room roomRow, seats []seatRow) error {
		v, e := s.store.workflowState(ctx, room.OwnerUserID, room.AccountID, workflowStateID(room.SiteID, "run", room.ID))
		if e != nil {
			return e
		}
		if e = s.reconcilePresentationGated(ctx, room, seats, v); e != nil {
			return e
		}
		actor, e := s.readWorkflowActor(ctx, site, token, *held, *seat, room, req.Action)
		if e != nil {
			return e
		}
		seat := actor.seat
		out.Presentation = s.presentationProjectionForSeats(ctx, room, v, *seat, &seats)
		return nil
	})
	return out, e
}

func (s *Service) presentationProjection(ctx context.Context, room roomRow, v *workflowState, actor seatRow) *callrules.PresentationStatus {
	return s.presentationProjectionForSeats(ctx, room, v, actor, nil)
}

func (s *Service) presentationProjectionForSeats(ctx context.Context, room roomRow, v *workflowState, actor seatRow, roster *[]seatRow) *callrules.PresentationStatus {
	if v == nil || v.Run == nil {
		return nil
	}
	out := &callrules.PresentationStatus{RunID: v.Run.ID, VisitID: v.Run.VisitID, Audience: callrules.PublicationPermissions{Microphone: true, Camera: true, ScreenShare: true}, Enforcement: "applied", ServerNow: s.now()}
	canControl := workflowFacilitates(v, room, actor) && s.workflowAgentAllowed(ctx, callrules.SiteRef{SiteID: room.SiteID, OwnerUserID: room.OwnerUserID, AccountID: room.AccountID}, actor.KeyID, "presentation_set") == nil
	if canControl && agentContextGrant(ctx) != "" {
		canControl = s.workflowAgentVersionAllowed(ctx, callrules.SiteRef{SiteID: room.SiteID, OwnerUserID: room.OwnerUserID, AccountID: room.AccountID}, actor.KeyID, room, callrules.WorkflowRequest{Action: "presentation_set"}, v.Run) == nil
	}
	n, ok := callrules.WorkflowNodeByID(v.Run.Definition, v.Run.NodeID)
	out.CanControl = canControl && (v.Presentation != nil || ok && n.Type == "presentation" && !workflowTerminal(v.Run))
	if p := v.Presentation; p != nil {
		out.Revision = p.Revision
		out.Active = p.Active
		out.Reason = p.Reason
		if p.Pending {
			out.Enforcement = "pending"
		}
		if p.Active {
			out.PresenterSeatID = p.Presenter.SeatID
			out.PresenterIdentity = p.Presenter.Identity
			out.PresenterName = p.Presenter.Name
			out.ResourceID = p.Presenter.ResourceID
			out.Audience = p.Audience
		}
		if p.Active && p.Speaker.SeatID != "" {
			out.SpeakerSeatID = p.Speaker.SeatID
			out.SpeakerName = p.Speaker.Name
			out.SpeakerIdentity = p.Speaker.Identity
			expires := p.SpeakerExpiresAt
			out.SpeakerExpiresAt = &expires
		}
	}
	if out.CanControl {
		var seats []seatRow
		var e error
		if roster != nil {
			seats = *roster
		} else {
			seats, e = s.store.seatsForRoom(ctx, room.OwnerUserID, room.AccountID, room.ID)
		}
		if e == nil {
			for _, seat := range seats {
				if !seat.occupying() {
					continue
				}
				p, _, e := s.presentationAdmissionForSeats(ctx, room, seat, roster)
				if e != nil {
					continue
				}
				out.Choices = append(out.Choices, callrules.PresentationChoice{SeatID: p.SeatID, Name: p.Name, Identity: p.Identity, Kind: p.Kind, ResourceID: p.ResourceID})
			}
		}
	}
	return out
}

func (s *Service) reconcilePresentation(ctx context.Context, hint roomRow) error {
	// Idle Skills snapshots must not take every room/member gate merely to
	// discover that no presentation exists. This fresh read can authorize only
	// a no-op, never a grant or a write. A concurrently created policy owns its
	// enforcement and each media operation still reads it under its gates.
	// Any existing policy (including inactive/pending restoration) takes the
	// original path and is read again after acquiring the complete gate set.
	prior, err := s.store.workflowState(memql.ContextWithFreshRead(ctx), hint.OwnerUserID, hint.AccountID, workflowStateID(hint.SiteID, "run", hint.ID))
	if err != nil || prior == nil || prior.Presentation == nil {
		return err
	}
	return s.mediaSignalGatedSeats(ctx, hint, mediaSignalBinding{}, func(ctx context.Context, room roomRow, seats []seatRow) error {
		v, e := s.store.workflowState(ctx, room.OwnerUserID, room.AccountID, workflowStateID(room.SiteID, "run", room.ID))
		if e != nil {
			return e
		}
		return s.reconcilePresentationGated(ctx, room, seats, v)
	})
}

func (s *Service) reconcilePresentationGated(ctx context.Context, room roomRow, seats []seatRow, v *workflowState) error {
	if v == nil || v.Presentation == nil {
		return nil
	}
	p := v.Presentation
	saved := *p
	saved.Applied = maps.Clone(p.Applied)
	saveChanged := func() error {
		if reflect.DeepEqual(saved, *p) {
			return nil
		}
		if err := s.store.saveWorkflow(ctx, room.OwnerUserID, room.AccountID, v, s.now()); err != nil {
			return err
		}
		saved = *p
		saved.Applied = maps.Clone(p.Applied)
		return nil
	}
	// Any external change must have a durable pending fence *before* the
	// provider is called. A successful inventory read alone needs no write.
	fence := func() error {
		p.Pending = true
		return saveChanged()
	}
	workflowInvalidatePresentation(v, s.now())
	if p.Active {
		active, reason, e := s.presentationEffectiveForSeats(ctx, room, v, &seats)
		if e != nil {
			return e
		}
		if !active {
			p.Active = false
			p.Pending = true
			p.Revision++
			p.Reason = reason
		}
	}
	if p.Speaker.SeatID != "" {
		current, e := s.presentationCurrent(ctx, room, p.Speaker, &seats)
		if e != nil {
			return e
		}
		if !current {
			p.Speaker = presentationAdmission{}
			p.SpeakerExpiresAt = time.Time{}
			p.Pending = true
			p.Revision++
		}
	}
	if p.Applied == nil {
		p.Applied = map[string]presentationApplied{}
	}
	if e := saveChanged(); e != nil {
		return e
	}
	bounded, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	backend, e := s.backendFor(bounded, room)
	if e != nil {
		return fence()
	}
	present, e := backend.Participants(bounded, room.MediaRoom)
	if e != nil {
		p.Reason = "presentation_media_unavailable"
		return fence()
	}
	permissions, capable := backend.(MediaPermissionBackend)
	journal, e := s.store.mediaSignals(ctx, room)
	if e != nil {
		if err := fence(); err != nil {
			return err
		}
		return e
	}
	journalChanged := false
	pending := false
	if p.Active && s.presentationResourcesMatch(ctx, room, p.Presenter) != nil {
		pending = true
		p.Reason = "presentation_stop_other_resources"
	}
	seen := map[string]bool{}
	for _, participant := range present {
		var seat *seatRow
		for i := range seats {
			if seats[i].Identity == participant.Identity && seats[i].occupying() {
				seat = &seats[i]
				break
			}
		}
		if seat == nil {
			continue
		}
		_, base, e := s.presentationAdmissionForSeats(ctx, room, *seat, &seats)
		if e != nil {
			pending = true
			continue
		}
		prior := base
		if confirmed := p.Applied[participant.Identity]; confirmed.SID == participant.SID && confirmed.Grant.RoomJoin {
			prior = confirmed.Grant
		}
		for _, intent := range journal.Intents {
			if intent.Binding.Identity == participant.Identity && intent.State == "active" {
				prior = s.signalIntentGrant(room, intent)
				break
			}
		}
		if p.Active {
			base = presentationGrant(base, p, *seat, s.now())
		}
		digest := mediaGrantDigest(base)
		seen[participant.Identity] = true
		if mediaPermissionNarrows(prior, base) {
			if p.Applied[participant.Identity].SID != participant.SID && s.presentationAwaitingConfirm(ctx, room, seats, journal, participant, base) {
				pending = true
				p.Reason = "presentation_handshake_pending"
				delete(p.Applied, participant.Identity)
				continue
			}
			if err := fence(); err != nil {
				return err
			}
			settled, err := s.drainMediaPermission(bounded, room, journal, participant.Identity, "")
			if err != nil || !settled {
				pending = true
				p.Reason = "presentation_disconnect_pending"
			}
			delete(p.Applied, participant.Identity)
			delete(seen, participant.Identity)
			continue
		}
		last := p.Applied[participant.Identity]
		if last.SID != participant.SID || last.GrantDigest != digest {
			if !capable {
				pending = true
				p.Reason = "presentation_provider_unavailable"
				continue
			}
			if err := fence(); err != nil {
				return err
			}
			if _, e = permissions.UpdatePermissions(bounded, room.MediaRoom, participant.Identity, base); e != nil {
				pending = true
				p.Reason = "presentation_permission_pending"
				continue
			}
			p.Applied[participant.Identity] = presentationApplied{SID: participant.SID, GrantDigest: digest, Grant: base}
		}
		for i := range journal.Intents {
			intent := &journal.Intents[i]
			if intent.Binding.Identity == participant.Identity && intent.State == "active" && (!intent.Grant.RoomJoin || intent.GrantDigest != digest) {
				journalChanged = true
				intent.GrantDigest = digest
				intent.Grant = base
			}
		}
	}
	for identity := range p.Applied {
		if !seen[identity] {
			delete(p.Applied, identity)
		}
	}
	for _, intent := range journal.Intents {
		if intent.State == "pending" || intent.State == "uncertain" {
			pending = true
			p.Reason = "presentation_handshake_pending"
		}
	}
	if journalChanged {
		if err := fence(); err != nil {
			return err
		}
		if e = s.store.saveMediaSignals(ctx, room, journal, s.now()); e != nil {
			return e
		}
	}
	p.Pending = pending
	if !pending && slices.Contains([]string{"presentation_media_unavailable", "presentation_provider_unavailable", "presentation_permission_pending", "presentation_handshake_pending", "presentation_disconnect_pending", "presentation_stop_other_resources"}, p.Reason) {
		p.Reason = ""
	}
	return saveChanged()
}
