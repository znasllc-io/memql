package calls

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	callrules "github.com/znasllc-io/memql/component/calls"
)

// Workflow-owned permission intent, not a snapshot to blindly restore. Native
// grants are recomputed on release so this policy never grants another role's
// permissions or reactivates a device. Provider confirmations bind SID + grant.
type presentationIntent struct {
	RunID, VisitID   string
	Revision         int64
	Active, Pending  bool
	Reason           string
	Presenter        presentationAdmission
	Audience         callrules.PublicationPermissions
	Speaker          presentationAdmission
	SpeakerExpiresAt time.Time
	Applied          map[string]presentationApplied
}
type presentationAdmission struct {
	SeatID, Identity, Name, Kind, ResourceID, LeaseID string
	JoinedAt                                          time.Time
}
type presentationApplied struct {
	SID, GrantDigest string
	Grant            callrules.GrantSpec
}

func (p presentationAdmission) matches(seat seatRow) bool {
	return p.SeatID == seat.ID && p.Identity == seat.Identity && p.JoinedAt.Equal(seat.JoinedAt) && seat.occupying()
}
func (s *Service) presentationAdmission(ctx context.Context, r roomRow, seat seatRow) (presentationAdmission, callrules.GrantSpec, error) {
	return s.presentationAdmissionForSeats(ctx, r, seat, nil)
}

func (s *Service) presentationAdmissionForSeats(ctx context.Context, r roomRow, seat seatRow, seats *[]seatRow) (presentationAdmission, callrules.GrantSpec, error) {
	p := presentationAdmission{SeatID: seat.ID, Identity: seat.Identity, Name: seat.DisplayName, Kind: seat.Kind, JoinedAt: seat.JoinedAt}
	base, e := callrules.GrantFor(callrules.SeatKind(seat.Kind))
	if e != nil {
		return p, base, e
	}
	base.CanPublishData = base.CanPublishData && r.MessageProtocol != callrules.MessageProtocol
	if seat.PrivateCodeGeneration > 0 {
		base.CanPublish, base.Sources = true, []string{"microphone"}
	}
	if !seat.occupying() || seat.RoomID != r.ID {
		return p, base, accountRefusal("presentation_admission_changed")
	}
	resource, e := s.mediaResourceSeatAllowed(ctx, r, seat)
	if e != nil {
		return p, base, e
	}
	if resource {
		d, e := s.store.resourceState(ctx, r.OwnerUserID, r.AccountID, r.SiteID, seat.KeyID)
		if e != nil {
			return p, base, e
		}
		for _, l := range d.State.Leases {
			if l.Identity == seat.Identity && l.SeatID == seat.ID && l.RoomID == r.ID && l.active() {
				source := resourceSource(d, l.ResourceID)
				if source == nil {
					return p, base, accountRefusal("presentation_resource_changed")
				}
				p.Kind, p.ResourceID, p.LeaseID = "resource", l.ResourceID, l.ID
				base = callrules.GrantSpec{RoomJoin: true, CanPublish: true, CanSubscribe: false, Sources: []string{"screen_share", "screen_share_audio"}}
				if source.Kind == "camera" || source.Kind == "microphone" {
					base.Sources = []string{"microphone", "camera"}
				}
				return p, base, nil
			}
		}
		return p, base, accountRefusal("presentation_resource_changed")
	}
	b, e := s.mediaSeatBinding(ctx, r, seat)
	if e != nil {
		return p, base, e
	}
	if e = s.checkMediaBindingSeats(ctx, r, b, true, seats); e != nil {
		return p, base, e
	}
	return p, base, nil
}

// Only concrete native loss releases workflow-owned permissions. A failed read
// is not evidence that a presenter left or that the account lost entitlement.
func (s *Service) presentationCurrent(ctx context.Context, r roomRow, p presentationAdmission, seats *[]seatRow) (bool, error) {
	seat, e := s.store.seatByID(ctx, r.OwnerUserID, r.AccountID, p.SeatID)
	if e != nil {
		return false, e
	}
	if seat == nil || !p.matches(*seat) {
		return false, nil
	}
	if p.ResourceID != "" {
		// An owner-revoked resource has no browser session to inspect. Its
		// exact durable lease proves loss, while an unreadable resource row
		// remains unknown. DeleteIngress completion is still independently
		// required by presentationResourcesMatch before any new presenter.
		d, e := s.store.resourceState(ctx, r.OwnerUserID, r.AccountID, r.SiteID, seat.KeyID)
		if e != nil {
			return false, e
		}
		current := false
		for _, lease := range d.State.Leases {
			if lease.ID == p.LeaseID && lease.ResourceID == p.ResourceID && lease.RoomID == r.ID && lease.SeatID == p.SeatID && lease.Identity == p.Identity {
				current = (lease.Status == "awaiting_source" || lease.Status == "publishing") && s.now().Before(lease.ExpiresAt)
				break
			}
		}
		if !current {
			return false, nil
		}
	}
	current, _, e := s.presentationAdmissionForSeats(ctx, r, *seat, seats)
	if e != nil {
		switch callrules.ReasonOf(e) {
		case "presentation_admission_changed", "presentation_resource_changed", "media_admission_closed", "media_session_closed", "media_account_closed", "delegation_inactive", "delegation_scope", "agent_acceptance_required", "agent_approval_changed", "agent_review_expired", "agent_review_closed", "agent_admission_closed":
			return false, nil
		default:
			// In particular media_session_unavailable can mean an inconsistent
			// inventory, not a proven departure. Unknown/corrupt state stays closed.
			return false, e
		}
	}
	return current.ResourceID == p.ResourceID && current.LeaseID == p.LeaseID, nil
}
func (s *Service) presentationEffective(ctx context.Context, r roomRow, v *workflowState) (bool, string, error) {
	return s.presentationEffectiveForSeats(ctx, r, v, nil)
}

func (s *Service) presentationEffectiveForSeats(ctx context.Context, r roomRow, v *workflowState, seats *[]seatRow) (bool, string, error) {
	if v == nil || v.Run == nil || v.Presentation == nil || !v.Presentation.Active {
		return false, "", nil
	}
	p := v.Presentation
	if p.RunID != v.Run.ID || p.VisitID != v.Run.VisitID || workflowTerminal(v.Run) {
		return false, "presentation_visit_finished", nil
	}
	n, ok := callrules.WorkflowNodeByID(v.Run.Definition, v.Run.NodeID)
	if !ok || n.Type != "presentation" {
		return false, "presentation_visit_finished", nil
	}
	// The run's pinned definition decides the account check (workflowEntitlement).
	if e := s.workflowEntitlement(ctx, callrules.SiteRef{SiteID: r.SiteID, OwnerUserID: r.OwnerUserID, AccountID: r.AccountID}, r, &v.Run.Definition); e != nil {
		switch callrules.ReasonOf(e) {
		case "workflow_insights_required":
			// The shared admission refusal also covers malformed configuration.
			// Only a successfully decoded configuration proves entitlement loss.
			if _, decodeErr := decodeUsageConfig(r.UsageConfig); decodeErr != nil {
				return false, "", decodeErr
			}
		// funding_required is the host check's durable answer for an account with
		// no commerce state, which the completed-check refusal used to cover.
		case "workflow_family_unavailable", "workflow_call_deadline", "commerce_disabled", "adult_verification_required", "age_requirement_not_met", "payment_review_required", "provider_mode_changed", "funding_required":
		default:
			// A transient commerce read, unknown inventory or stale operator
			// envelope cannot widen a durable policy or start a competing source.
			return false, "", e
		}
		return false, "presentation_insights_unavailable", nil
	}
	current, e := s.presentationCurrent(ctx, r, p.Presenter, seats)
	if e != nil {
		return false, "", e
	}
	if !current {
		return false, "presentation_presenter_unavailable", nil
	}
	return true, "", nil
}
func workflowInvalidatePresentation(v *workflowState, now time.Time) {
	p := v.Presentation
	if p == nil {
		return
	}
	if p.Active && (v.Run == nil || workflowTerminal(v.Run) || p.RunID != v.Run.ID || p.VisitID != v.Run.VisitID) {
		p.Active = false
		p.Pending = true
		p.Reason = "presentation_visit_finished"
		p.Revision++
	}
	if p.Speaker.SeatID != "" && !now.Before(p.SpeakerExpiresAt) {
		p.Speaker = presentationAdmission{}
		p.SpeakerExpiresAt = time.Time{}
		p.Pending = true
		p.Revision++
	}
}
func workflowValidPresentation(v *workflowState) bool {
	p := v.Presentation
	if p == nil {
		return true
	}
	if v.Kind != "run" || p.Revision < 1 || !callrules.ValidWorkflowID(p.RunID) || !callrules.ValidWorkflowID(p.VisitID) || len(p.Applied) > 128 {
		return false
	}
	if p.Active && (p.Presenter.SeatID == "" || p.Presenter.Identity == "" || p.Presenter.JoinedAt.IsZero()) {
		return false
	}
	return p.Speaker.SeatID == "" || p.Speaker.Identity != "" && !p.Speaker.JoinedAt.IsZero() && !p.SpeakerExpiresAt.IsZero()
}
func presentationGrant(base callrules.GrantSpec, p *presentationIntent, seat seatRow, now time.Time) callrules.GrantSpec {
	if p == nil || !p.Active || p.Presenter.matches(seat) {
		return base
	}
	allow := p.Audience
	if p.Speaker.matches(seat) && now.Before(p.SpeakerExpiresAt) {
		allow.Microphone = true
	}
	base.Sources = slices.DeleteFunc(slices.Clone(base.Sources), func(source string) bool {
		switch source {
		case "microphone":
			return !allow.Microphone
		case "camera":
			return !allow.Camera
		case "screen_share", "screen_share_audio":
			return !allow.ScreenShare
		default:
			return true
		}
	})
	base.CanPublish = len(base.Sources) > 0
	return base
}
func mediaGrantDigest(spec callrules.GrantSpec) string {
	raw, _ := json.Marshal(spec)
	return callrules.HistoryDigest(nil, "native-media-permissions", string(raw))
}

const mediaJoinFingerprintAttribute = "memql.calls.join"

func mediaJoinFingerprint(intentID string) string {
	return callrules.HistoryDigest(nil, "guarded-publication-join", intentID)
}

// A provider may already show the new participant while its guarded handshake
// is waiting for Confirm's gates. Only this exact, born-restricted participant
// may wait for confirmation. A pending token alone says nothing about which
// connection is publishing; any ambiguity falls back to the normal drain.
func (s *Service) presentationAwaitingConfirm(ctx context.Context, room roomRow, seats []seatRow, journal *mediaSignalJournal, participant MediaParticipant, want callrules.GrantSpec) bool {
	if participant.SID == "" || participant.joinFingerprint == "" || participant.joinPermission == nil {
		return false
	}
	var pending *mediaSignalIntent
	for i := range journal.Intents {
		intent := &journal.Intents[i]
		if intent.Binding.Identity != participant.Identity {
			continue
		}
		now := s.now()
		if pending != nil || intent.State != "pending" || !intent.AbsentBeforeIssue || !intent.Grant.RoomJoin || intent.GrantDigest != mediaGrantDigest(intent.Grant) ||
			now.Before(intent.CreatedAt) || !now.Before(intent.ExpiresAt) || intent.ExpiresAt.Sub(intent.CreatedAt) > mediaHandshakeTTL ||
			intent.Binding.Kind != participant.Kind || mediaJoinFingerprint(intent.ID) != participant.joinFingerprint {
			return false
		}
		pending = intent
	}
	if pending == nil || !permissionReadbackMatches(participant.joinPermission, pending.Grant) || mediaPermissionNarrows(pending.Grant, want) {
		return false
	}
	for _, track := range participant.Tracks {
		if !slices.Contains(pending.Grant.Sources, track.Source) {
			return false
		}
	}
	return s.checkMediaBindingSeats(ctx, room, pending.Binding, true, &seats) == nil && s.now().Before(pending.ExpiresAt)
}

func mediaPermissionNarrows(prior, next callrules.GrantSpec) bool {
	if prior.CanSubscribe && !next.CanSubscribe || prior.CanPublishData && !next.CanPublishData || prior.CanUpdateOwnMetadata && !next.CanUpdateOwnMetadata {
		return true
	}
	if !prior.CanPublish {
		return false
	}
	if !next.CanPublish {
		return true
	}
	if len(prior.Sources) == 0 {
		return true
	}
	for _, source := range prior.Sources {
		if !slices.Contains(next.Sources, source) {
			return true
		}
	}
	return false
}
func (s *Service) signalIntentGrant(r roomRow, intent mediaSignalIntent) callrules.GrantSpec {
	if intent.Grant.RoomJoin {
		return intent.Grant
	}
	// Earlier native journals stored only the digest. Their maximum possible
	// grant is the admission kind's native base; never assume it was narrower.
	base, _ := callrules.GrantFor(callrules.SeatKind(intent.Binding.Kind))
	base.CanPublishData = base.CanPublishData && r.MessageProtocol != callrules.MessageProtocol
	return base
}

// Narrowing is stronger than UpdateParticipant readback. Pinned LiveKit can
// schedule publication before its final source-permission check, so remove the
// old participant and fence its writers before claiming completed enforcement.
// Unknown handshakes remain pending even after one empty provider inventory.
func (s *Service) drainMediaPermission(ctx context.Context, r roomRow, j *mediaSignalJournal, identity, settledIntent string) (bool, error) {
	unknown := false
	for i := range j.Intents {
		v := &j.Intents[i]
		if v.Binding.Identity != identity {
			continue
		}
		if (v.State == "pending" || v.State == "uncertain") && v.ID != settledIntent {
			unknown = true
		} else {
			v.State = "draining"
		}
	}
	j.LastVerifiedAt = time.Time{}
	j.LastCleanupReason = "media_permissions_pending"
	if e := s.store.saveMediaSignals(ctx, r, j, s.now()); e != nil {
		return false, e
	}
	bounded, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	backend, e := s.backendFor(bounded, r)
	if e != nil {
		return false, accountRefusal("media_permissions_pending")
	}
	if e = backend.RemoveParticipant(bounded, r.MediaRoom, identity); e != nil {
		return false, accountRefusal("media_permissions_pending")
	}
	people, e := backend.Participants(bounded, r.MediaRoom)
	if e != nil {
		return false, accountRefusal("media_permissions_pending")
	}
	for _, person := range people {
		if person.Identity == identity {
			return false, accountRefusal("media_permissions_pending")
		}
	}
	if unknown {
		return false, nil
	}
	for i := len(j.Intents) - 1; i >= 0; i-- {
		if j.Intents[i].Binding.Identity == identity {
			j.remove(j.Intents[i].ID)
		}
	}
	if e = s.store.saveMediaSignals(ctx, r, j, s.now()); e != nil {
		return false, e
	}
	return true, nil
}
func (s *Service) currentMediaGrant(ctx context.Context, r roomRow, b mediaSignalBinding) (callrules.GrantSpec, error) {
	return s.currentMediaGrantForSeats(ctx, r, b, nil)
}

func (s *Service) currentMediaGrantForSeats(ctx context.Context, r roomRow, b mediaSignalBinding, seats *[]seatRow) (callrules.GrantSpec, error) {
	base, e := callrules.GrantFor(callrules.SeatKind(b.Kind))
	if e != nil {
		return base, e
	}
	base.CanPublishData = base.CanPublishData && r.MessageProtocol != callrules.MessageProtocol
	if b.Kind == string(callrules.KindSampler) {
		return base, nil
	}
	var privateGuest *seatRow
	if seats != nil {
		for _, seat := range *seats {
			if seat.ID == b.SeatID && seat.PrivateCodeGeneration > 0 {
				privateGuest = &seat
			}
		}
	} else if seat, err := s.store.seatByID(ctx, r.OwnerUserID, r.AccountID, b.SeatID); err != nil {
		return base, err
	} else if seat != nil && seat.PrivateCodeGeneration > 0 {
		privateGuest = seat
	}
	if privateGuest != nil {
		base.CanPublish, base.Sources = true, []string{"microphone"}
	}
	v, e := s.store.workflowState(ctx, r.OwnerUserID, r.AccountID, workflowStateID(r.SiteID, "run", r.ID))
	if e != nil {
		return base, e
	}
	active, _, e := s.presentationEffectiveForSeats(ctx, r, v, seats)
	if e != nil {
		return callrules.GrantSpec{}, e
	}
	if !active {
		return base, nil
	}
	if seats != nil {
		for _, seat := range *seats {
			if seat.ID == b.SeatID {
				return presentationGrant(base, v.Presentation, seat, s.now()), nil
			}
		}
		return base, accountRefusal("media_admission_closed")
	}
	seat, e := s.store.seatByID(ctx, r.OwnerUserID, r.AccountID, b.SeatID)
	if e != nil {
		return base, e
	}
	if seat == nil {
		return base, accountRefusal("media_admission_closed")
	}
	return presentationGrant(base, v.Presentation, *seat, s.now()), nil
}

// Managed ingress mints its own provider JWT on a private network. An active
// policy cannot pretend an UpdateParticipant would limit its next reconnect.
// Existing exact selected leases can retry; new competing starts/switches wait
// for explicit policy release. Device start remains the owner's own action.
func (s *Service) presentationResourceStartAllowed(ctx context.Context, r roomRow) error {
	v, e := s.store.workflowState(ctx, r.OwnerUserID, r.AccountID, workflowStateID(r.SiteID, "run", r.ID))
	if e != nil {
		return e
	}
	active, _, e := s.presentationEffective(ctx, r, v)
	if e != nil {
		return e
	}
	if active {
		return accountRefusal("presentation_stop_other_resources")
	}
	return nil
}

// Include preparing/revoking leases and departed seats. Until DeleteIngress is
// confirmed, their stream keys can still produce a private reconnect; the seat
// roster alone is therefore insufficient evidence for presenter exclusivity.
func (s *Service) presentationResourcesMatch(ctx context.Context, r roomRow, selected presentationAdmission) error {
	states, e := s.store.resourceStates(ctx)
	if e != nil {
		return e
	}
	for _, state := range states {
		for _, lease := range state.State.Leases {
			if lease.RoomID != r.ID || !lease.active() {
				continue
			}
			if selected.ResourceID != lease.ResourceID || selected.LeaseID != lease.ID || selected.Identity != lease.Identity || (lease.Status != "awaiting_source" && lease.Status != "publishing") {
				return accountRefusal("presentation_stop_other_resources")
			}
		}
	}
	return nil
}
