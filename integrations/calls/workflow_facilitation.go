package calls

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"time"

	callrules "github.com/znasllc-io/memql/component/calls"
)

// The seat generation prevents a returning participant from inheriting an old assignment.
type workflowFacilitatorAssignment struct {
	RoomID    string
	SeatID    string
	Admission string
	Revision  int64
}

func workflowValidFacilitation(v *workflowState) bool {
	a := v.Facilitation
	if a == nil {
		return v.Kind != "run" || v.Run != nil
	}
	return v.Kind == "run" && (v.Run == nil || a.RoomID == v.Run.RoomID) &&
		callrules.ValidWorkflowID(a.RoomID) && a.Revision > 0 && ((a.SeatID == "" && a.Admission == "") || (callrules.ValidWorkflowID(a.SeatID) && a.Admission != ""))
}

func workflowFacilitates(v *workflowState, room roomRow, actor seatRow) bool {
	return actor.occupying() && workflowDesignatedFacilitator(v, room, actor)
}

func workflowDesignatedFacilitator(v *workflowState, room roomRow, actor seatRow) bool {
	if actor.RoomID != room.ID {
		return false
	}
	if v != nil && v.Facilitation != nil && v.Facilitation.SeatID != "" {
		a := v.Facilitation
		return a.RoomID == room.ID && a.SeatID == actor.ID && a.Admission == workflowMuteAdmission(actor)
	}
	return actor.Host && actor.ID == room.HostSeatID
}

func workflowFacilitatorAction(action string) bool {
	return action == "assign_facilitator" || action == "reclaim_facilitator"
}

func workflowValidAssignment(req callrules.WorkflowRequest) bool {
	return req.ExpectedFacilitationRevision >= 0 && callrules.ValidWorkflowID(req.IdempotencyKey) &&
		(req.Action == "assign_facilitator" && callrules.ValidWorkflowID(req.FacilitatorSeatID) ||
			req.Action == "reclaim_facilitator" && req.FacilitatorSeatID == "") &&
		reflect.DeepEqual(req, callrules.WorkflowRequest{Action: req.Action, FacilitatorSeatID: req.FacilitatorSeatID, ExpectedFacilitationRevision: req.ExpectedFacilitationRevision, IdempotencyKey: req.IdempotencyKey})
}

func workflowGrantRoom(d *delegationRow, room roomRow) bool {
	if len(d.State.Request.RoomIDs) != 0 {
		return slices.Contains(d.State.Request.RoomIDs, room.ID)
	}
	return delegationOwnsSource(d, "room", room.ID) || delegationOwnsSource(d, "booking", room.ScheduledCallID)
}

// A managed camera and a reviewed agent both occupy a seat of kind agent. Only
// the latter has a grant tied to this admission, purpose and Code of Conduct.
func (s *Service) workflowEligibleFacilitator(ctx context.Context, room roomRow, seat seatRow, run *callrules.WorkflowRun) bool {
	if !seat.occupying() || seat.RoomID != room.ID {
		return false
	}
	if seat.Kind == string(callrules.KindPerson) {
		return true
	}
	if seat.Kind != string(callrules.KindAgent) {
		return false
	}
	eligible, err := s.workflowAdmittedAgentFacilitator(ctx, room, seat, run)
	return err == nil && eligible
}

func (s *Service) workflowAdmittedAgentFacilitator(ctx context.Context, room roomRow, seat seatRow, run *callrules.WorkflowRun) (bool, error) {
	var proof struct{ GrantID, ApprovalDigest string }
	if json.Unmarshal([]byte(seat.AgentData), &proof) != nil || proof.GrantID == "" {
		return false, nil
	}
	d, err := s.store.delegation(ctx, room.OwnerUserID, room.AccountID, proof.GrantID)
	if err != nil {
		return false, err
	}
	if d == nil || d.SiteID != room.SiteID || d.KeyID != seat.KeyID || !d.State.RevokedAt.IsZero() || !s.now().Before(d.State.Request.ExpiresAt) ||
		delegationApprovalDigest(d) != proof.ApprovalDigest || !slices.Contains(d.State.Request.Scopes, "skills_control") || !workflowGrantRoom(d, room) ||
		(run != nil && !workflowTerminal(run) && !delegationAllowsSkill(d, run.DefinitionID, run.DefinitionVersion)) {
		return false, nil
	}
	accepted := slices.ContainsFunc(d.State.Acceptances, func(a delegationAcceptance) bool {
		return a.SeatID == seat.ID && a.RoomID == room.ID && a.JoinedAt.Equal(seat.JoinedAt) && checkAgentAcceptance(d, &a.Acceptance) == nil
	})
	return accepted, nil
}

// A closed admission cannot retain the role on a later entry. A temporary
// transport absence may keep its existing seat until the room retires it.
func (s *Service) workflowRestoreFacilitator(ctx context.Context, room roomRow, v *workflowState) error {
	a := v.Facilitation
	if a == nil || a.SeatID == "" {
		if v.Run != nil && v.Run.Bindings["facilitator"] != "" && v.Run.Bindings["facilitator"] != room.HostSeatID {
			workflowSetFacilitator(v, room, nil, s.now())
			return s.store.saveWorkflow(ctx, room.OwnerUserID, room.AccountID, v, s.now())
		}
		return nil
	}
	member, err := s.store.seatByID(ctx, room.OwnerUserID, room.AccountID, a.SeatID)
	if err != nil {
		return err
	}
	if member != nil && workflowDesignatedFacilitator(v, room, *member) && (member.occupying() || member.Status == seatLeft && !member.AbsentSince.IsZero()) {
		if member.Kind != string(callrules.KindAgent) {
			return nil
		}
		eligible, e := s.workflowAdmittedAgentFacilitator(ctx, room, *member, v.Run)
		if e != nil {
			return e
		}
		if eligible {
			return nil
		}
	}
	workflowSetFacilitator(v, room, nil, s.now())
	return s.store.saveWorkflow(ctx, room.OwnerUserID, room.AccountID, v, s.now())
}

func (s *Service) workflowAssignmentAllowed(ctx context.Context, room roomRow, actor seatRow, v *workflowState) bool {
	if !actor.Host || !room.open() {
		return false
	}
	if agentContextGrant(ctx) == "" {
		return actor.Kind == string(callrules.KindPerson)
	}
	if !s.workflowEligibleFacilitator(ctx, room, actor, v.Run) {
		return false
	}
	site := callrules.SiteRef{SiteID: room.SiteID, OwnerUserID: room.OwnerUserID, AccountID: room.AccountID}
	return s.workflowAgentAllowed(ctx, site, actor.KeyID, "assign_facilitator") == nil && (v.Run == nil || v.Run.Hold != "human")
}

func workflowParticipant(seat seatRow) callrules.WorkflowParticipant {
	return callrules.WorkflowParticipant{SeatID: seat.ID, DisplayName: seat.DisplayName, Kind: seat.Kind}
}

func (s *Service) workflowFacilitationView(ctx context.Context, room roomRow, actor seatRow, v *workflowState, options bool) (*callrules.WorkflowFacilitation, error) {
	out := &callrules.WorkflowFacilitation{IsFacilitator: workflowFacilitates(v, room, actor), CanAssign: s.workflowAssignmentAllowed(ctx, room, actor, v)}
	var run *callrules.WorkflowRun
	if v != nil {
		run = v.Run
		if v.Facilitation != nil {
			out.Revision = v.Facilitation.Revision
		}
	}
	// The live player polls each admitted browser. Only a host choosing a
	// successor or a facilitator requesting role options needs the full roster.
	if !out.CanAssign && !(options && out.IsFacilitator) {
		current := &actor
		if !out.IsFacilitator {
			target := room.HostSeatID
			if v != nil && v.Facilitation != nil && v.Facilitation.SeatID != "" {
				target = v.Facilitation.SeatID
			}
			if target == "" {
				return out, nil
			}
			var err error
			current, err = s.store.seatByID(ctx, room.OwnerUserID, room.AccountID, target)
			if err != nil {
				return nil, err
			}
		}
		if current != nil && workflowFacilitates(v, room, *current) {
			out.SeatID, out.DisplayName, out.Kind = current.ID, current.DisplayName, current.Kind
		}
		return out, nil
	}
	seats, err := s.store.seatsForRoom(ctx, room.OwnerUserID, room.AccountID, room.ID)
	if err != nil {
		return nil, err
	}
	for _, seat := range seats {
		if !seat.occupying() {
			continue
		}
		member := workflowParticipant(seat)
		if workflowFacilitates(v, room, seat) {
			out.SeatID, out.DisplayName, out.Kind = member.SeatID, member.DisplayName, member.Kind
		}
		if options && out.IsFacilitator && (seat.Kind == string(callrules.KindPerson) || seat.Kind == string(callrules.KindAgent) && parseAgentPresentation(seat.AgentData).Purpose != "") {
			out.Participants = append(out.Participants, member)
		}
		if out.CanAssign && seat.ID != actor.ID && s.workflowEligibleFacilitator(ctx, room, seat, run) {
			out.Candidates = append(out.Candidates, member)
		}
	}
	return out, nil
}

func workflowSetFacilitator(v *workflowState, room roomRow, seat *seatRow, now time.Time) {
	a := &workflowFacilitatorAssignment{RoomID: room.ID, Revision: 1}
	if v.Facilitation != nil {
		a.Revision = v.Facilitation.Revision + 1
	}
	target := room.HostSeatID
	if seat != nil {
		target = seat.ID
		a.SeatID = seat.ID
		a.Admission = workflowMuteAdmission(*seat)
	}
	v.Facilitation = a
	if r := v.Run; r != nil {
		if slices.ContainsFunc(r.Definition.Roles, func(role callrules.WorkflowRole) bool { return role.ID == "facilitator" }) {
			if r.Bindings == nil {
				r.Bindings = map[string]string{}
			}
			r.Bindings["facilitator"] = target
		}
		r.Revision++
		r.ControlEpoch++
		r.Hold = ""
		workflowEvent(r, "facilitator_changed", "The call facilitator changed.", now)
	}
}

func (s *Service) workflowAssignFacilitator(ctx context.Context, room roomRow, actor seatRow, session string, v *workflowState, req callrules.WorkflowRequest) error {
	if !s.workflowAssignmentAllowed(ctx, room, actor, v) {
		return notHost()
	}
	seen, err := workflowOperationSeen(v, req, session)
	if err != nil || seen {
		return err
	}
	var revision int64
	if v.Facilitation != nil {
		revision = v.Facilitation.Revision
	}
	if req.ExpectedFacilitationRevision != revision {
		return accountRefusal("workflow_facilitation_conflict")
	}
	target := &actor
	if req.Action == "assign_facilitator" {
		target, err = s.store.seatByID(ctx, room.OwnerUserID, room.AccountID, req.FacilitatorSeatID)
		if err != nil {
			return err
		}
	}
	if target == nil || !s.workflowEligibleFacilitator(ctx, room, *target, v.Run) {
		return accountRefusal("workflow_facilitator_unavailable")
	}
	workflowSetFacilitator(v, room, target, s.now())
	workflowRecord(v, req, session, v.Facilitation.Revision)
	return s.store.saveWorkflow(ctx, room.OwnerUserID, room.AccountID, v, s.now())
}

func (s *Service) workflowFacilitatorOptions(ctx context.Context, site callrules.SiteRef, room roomRow) ([]callrules.WorkflowDefinition, error) {
	defs, err := workflowCatalog()
	if err != nil {
		return nil, err
	}
	lib, err := s.store.workflowState(ctx, site.OwnerUserID, site.AccountID, workflowStateID(site.SiteID, "library", room.KeyID))
	if err != nil {
		return nil, err
	}
	if lib != nil {
		if lib.Kind != "library" || lib.SiteID != site.SiteID || lib.KeyID != room.KeyID {
			return nil, accountRefusal("workflow_state_unavailable")
		}
		defs = append(slices.Clone(defs), lib.Definitions...)
	}
	var grant *delegationRow
	if id := agentContextGrant(ctx); id != "" {
		grant, err = s.store.delegation(ctx, site.OwnerUserID, site.AccountID, id)
		if err != nil {
			return nil, err
		}
		if grant == nil || !workflowGrantRoom(grant, room) {
			return nil, accountRefusal("delegation_room_scope")
		}
	}
	result := []callrules.WorkflowDefinition{}
	for _, d := range defs {
		if d.Status != "published" || grant != nil && !delegationAllowsSkill(grant, d.ID, d.Version) {
			continue
		}
		// A summary has no steps, so its age-check requirement is computed from the
		// full definition here; a reader cannot recompute it from the summary.
		result = append(result, callrules.WorkflowDefinition{ID: d.ID, Version: d.Version, Revision: d.Revision, Title: d.Title, Status: d.Status, RequiresInsights: d.RequiresInsights, RequiresAdultVerification: callrules.WorkflowNeedsAdultVerification(d), Roles: d.Roles, Resources: d.Resources, Nodes: []callrules.WorkflowNode{}, Edges: []callrules.WorkflowEdge{}})
	}
	return result, nil
}

func (s *Service) workflowActorProjection(ctx context.Context, site callrules.SiteRef, room roomRow, actor seatRow, v *workflowState, now time.Time) callrules.WorkflowRun {
	agent := agentContextGrant(ctx) != ""
	out := workflowProjectionFor(*v.Run, actor, agent, now, workflowFacilitates(v, room, actor))
	if !agent {
		return out
	}
	if err := s.workflowAgentVersionAllowed(ctx, site, actor.KeyID, room, callrules.WorkflowRequest{Action: "next"}, v.Run); err != nil {
		out.AllowedActions = []string{}
		if out.Parallel != nil {
			for i := range out.Parallel.Branches {
				out.Parallel.Branches[i].AllowedActions = []string{}
			}
		}
		return out
	}
	if s.workflowAgentAllowed(ctx, site, actor.KeyID, "end_turn_mute") != nil {
		out.AllowedActions = slices.DeleteFunc(out.AllowedActions, func(action string) bool {
			return action == "end_turn_mute" || action == "arm_turn_timer" || action == "disarm_turn_timer"
		})
	}
	return out
}
