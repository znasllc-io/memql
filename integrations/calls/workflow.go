package calls

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"time"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/id"
)

// Workflow is the shared human/agent boundary. It never executes user scripts or
// model instructions. Definitions select bounded native primitives; every read
// and write is scoped to the authenticated account or an occupied seat's room.
func (s *Service) Workflow(ctx context.Context, site callrules.SiteRef, token string, req callrules.WorkflowRequest) (callrules.WorkflowResult, error) {
	out := callrules.WorkflowResult{ServerNow: s.now()}
	if workflowFacilitatorAction(req.Action) {
		if !workflowValidAssignment(req) {
			return out, callrules.ErrInvalid
		}
	} else if req.FacilitatorSeatID != "" || req.ExpectedFacilitationRevision != 0 || req.Action == "facilitator_options" && !reflect.DeepEqual(req, callrules.WorkflowRequest{Action: req.Action}) {
		return out, callrules.ErrInvalid
	}
	if (req.Action == "arm_turn_timer" || req.Action == "disarm_turn_timer" || req.Action == "evaluate_condition") && !validWorkflowGuardedAction(req) {
		return out, callrules.ErrInvalid
	}
	if req.ResourceBindings != nil && !slices.Contains([]string{"start", "change", "bind_booking"}, req.Action) {
		return out, callrules.ErrInvalid
	}
	if (req.BranchID == "") != (req.BranchVisitID == "") || req.BranchID != "" && (!callrules.ValidWorkflowID(req.BranchID) || !callrules.ValidWorkflowID(req.BranchVisitID) || !slices.Contains([]string{"next", "previous", "seek", "extend", "ack", "end_turn", "fallback"}, req.Action)) {
		return out, callrules.ErrInvalid
	}
	if req.Action == "fallback" && !callrules.ValidWorkflowFallbackRequest(req) {
		return out, callrules.ErrInvalid
	}
	site, err := checkSite(site)
	if err != nil {
		return out, err
	}
	if WorkflowScope(req.Action) == "" || req.Question != nil && !callrules.QuestionAction(req.Action) || req.Observation != nil && !callrules.ObservationAction(req.Action) || req.Presentation != nil && !callrules.PresentationAction(req.Action) {
		return out, callrules.ErrInvalid
	}
	if callrules.QuestionAction(req.Action) {
		return s.workflowQuestions(ctx, site, token, req)
	}
	if callrules.ObservationAction(req.Action) {
		return s.workflowObservations(ctx, site, token, req)
	}
	if callrules.PresentationAction(req.Action) {
		return s.workflowPresentation(ctx, site, token, req)
	}
	if req.Action == "bind_booking" || req.Action == "snapshot_binding" {
		return s.workflowBooking(ctx, site, token, req)
	}
	if slices.Contains([]string{"catalog", "list", "validate", "simulate", "save", "publish"}, req.Action) {
		return s.workflowLibrary(ctx, site, token, req)
	}
	return s.workflowRunCommand(ctx, site, token, req, true)
}

func WorkflowScope(action string) string {
	if workflowFacilitatorAction(action) {
		return "control"
	}
	if action == "facilitator_options" || action == "presentation_status" {
		return "skills_read"
	}
	if action == "presentation_set" || action == "presentation_clear" {
		return "skills_control"
	}
	if callrules.ObservationAction(action) {
		return "observations"
	}
	if callrules.QuestionAction(action) {
		return "questions"
	}
	switch action {
	case "catalog", "list", "validate", "simulate", "snapshot", "snapshot_binding":
		return "skills_read"
	case "save", "publish":
		return "skills_write"
	case "start", "pause", "resume", "next", "previous", "seek", "extend", "end_turn", "end_turn_mute", "arm_turn_timer", "disarm_turn_timer", "evaluate_condition", "change", "cancel", "ack", "handoff", "bind_booking", "fallback":
		return "skills_control"
	}
	return ""
}
func workflowDigest(req callrules.WorkflowRequest) string {
	raw, _ := json.Marshal(req)
	return string(id.NewUntracked().FromBytes(raw))
}
func workflowOperationSeen(v *workflowState, req callrules.WorkflowRequest, actor string) (bool, error) {
	if !callrules.ValidWorkflowID(req.IdempotencyKey) {
		return false, accountRefusal("workflow_idempotency_required")
	}
	for _, op := range v.Operations {
		if op.Key == req.IdempotencyKey && op.Actor == actor {
			if op.Digest != workflowDigest(req) {
				return false, accountRefusal("workflow_idempotency_conflict")
			}
			return true, nil
		}
	}
	if len(v.Operations) >= 1000 && req.Action != "pause" && req.Action != "cancel" && !workflowFacilitatorAction(req.Action) {
		return false, accountRefusal("workflow_operation_limit")
	}
	return false, nil
}
func workflowRecord(v *workflowState, req callrules.WorkflowRequest, actor string, revision int64, target ...string) {
	op := workflowOperation{Key: req.IdempotencyKey, Digest: workflowDigest(req), Actor: actor, Revision: revision}
	if len(target) > 0 {
		op.TargetID = target[0]
	}
	if len(v.Operations) >= 1000 {
		v.Operations = append([]workflowOperation(nil), v.Operations[len(v.Operations)-999:]...)
	}
	v.Operations = append(v.Operations, op)
}

// Scope and expiry are reread under the operation's gate. The outer agent
// dispatcher supplies the grant ID, never a user-controlled request field.
func (s *Service) workflowAgentAllowed(ctx context.Context, site callrules.SiteRef, key, action string) error {
	grantID, agent := ctx.Value(agentCallContext{}).(string)
	if !agent {
		return nil
	}
	d, err := s.store.delegation(ctx, site.OwnerUserID, site.AccountID, grantID)
	if err != nil {
		return err
	}
	if d == nil || d.SiteID != site.SiteID || d.KeyID != key || !d.State.RevokedAt.IsZero() || !s.now().Before(d.State.Request.ExpiresAt) {
		return accountRefusal("delegation_inactive")
	}
	if !slices.Contains(d.State.Request.Scopes, WorkflowScope(action)) || (action == "end_turn_mute" || action == "arm_turn_timer" || action == "disarm_turn_timer" || action == "presentation_set" || action == "presentation_clear") && !slices.Contains(d.State.Request.Scopes, "control") {
		return accountRefusal("delegation_scope")
	}
	return s.commerceAdultAllowed(ctx, site, key)
}
func (s *Service) workflowAgentVersionAllowed(ctx context.Context, site callrules.SiteRef, key string, room roomRow, req callrules.WorkflowRequest, run *callrules.WorkflowRun) error {
	if err := s.workflowAgentAllowed(ctx, site, key, req.Action); err != nil {
		return err
	}
	grantID, agent := ctx.Value(agentCallContext{}).(string)
	if !agent || WorkflowScope(req.Action) != "skills_control" {
		return nil
	}
	d, err := s.store.delegation(memql.ContextWithFreshRead(ctx), site.OwnerUserID, site.AccountID, grantID)
	if err != nil {
		return err
	}
	if d == nil {
		return accountRefusal("delegation_inactive")
	}
	skill, version := req.SkillID, req.Version
	if req.Action != "start" && req.Action != "change" {
		if run == nil {
			return accountRefusal("workflow_run_required")
		}
		skill, version = run.DefinitionID, run.DefinitionVersion
	}
	if !delegationAllowsSkill(d, skill, version) {
		return accountRefusal("delegation_skill_version")
	}
	if !workflowGrantRoom(d, room) {
		return accountRefusal("delegation_room_scope")
	}
	return nil
}

// workflowEffectiveDefinitions copies defs for a response, each reporting its
// effective age-check requirement (callrules.WithEffectiveAdultVerification).
// The catalog and stored library versions are copied, never rewritten: the
// published-version digests stay as they are, and a version saved before the
// field existed is reported as its structure requires.
func workflowEffectiveDefinitions(defs []callrules.WorkflowDefinition) []callrules.WorkflowDefinition {
	if defs == nil {
		return nil
	}
	out := make([]callrules.WorkflowDefinition, len(defs))
	for i, d := range defs {
		out[i] = callrules.WithEffectiveAdultVerification(d)
	}
	return out
}

func (s *Service) workflowLibrary(ctx context.Context, site callrules.SiteRef, token string, req callrules.WorkflowRequest) (callrules.WorkflowResult, error) {
	out := callrules.WorkflowResult{ServerNow: s.now()}
	h, err := s.authenticatedKey(ctx, callrules.Session{Site: site, Token: token})
	if err != nil {
		return out, err
	}
	locks := []string{accountGate(h.row.KeyID)}
	release, err := s.gates(ctx, locks...)
	if err != nil {
		return out, err
	}
	defer release()
	ctx = memql.ContextWithFreshRead(ctx)
	h, err = s.authenticatedKey(ctx, callrules.Session{Site: site, Token: token})
	if err != nil {
		return out, err
	}
	if err = s.workflowAgentAllowed(ctx, site, h.row.KeyID, req.Action); err != nil {
		return out, err
	}
	if req.Action == "catalog" {
		catalog, err := workflowCatalog()
		if err != nil {
			return out, err
		}
		out.Catalog = workflowEffectiveDefinitions(catalog)
		return out, nil
	}
	if req.Action == "validate" || req.Action == "simulate" {
		if req.Definition == nil {
			return out, callrules.ErrInvalid
		}
		// Judge the bytes a save would store (below), so validate predicts save.
		d := callrules.WithEffectiveAdultVerification(*req.Definition)
		out.Issues = callrules.ValidateWorkflow(d)
		if req.Action == "simulate" && len(out.Issues) == 0 {
			sim := callrules.SimulateWorkflow(d)
			out.Simulation = &sim
		}
		return out, nil
	}
	sid := workflowStateID(site.SiteID, "library", h.row.KeyID)
	v, err := s.store.workflowState(ctx, site.OwnerUserID, site.AccountID, sid)
	if err != nil {
		return out, err
	}
	if v == nil {
		v = &workflowState{ID: sid, SiteID: site.SiteID, KeyID: h.row.KeyID, Kind: "library", Definitions: []callrules.WorkflowDefinition{}, Operations: []workflowOperation{}}
	}
	if v.SiteID != site.SiteID || v.KeyID != h.row.KeyID || v.Kind != "library" {
		return out, accountRefusal("workflow_state_unavailable")
	}
	out.Definitions = workflowEffectiveDefinitions(v.Definitions)
	if req.Action == "list" {
		return out, nil
	}
	if req.Definition == nil {
		return out, callrules.ErrInvalid
	}
	seen, err := workflowOperationSeen(v, req, h.row.ID)
	if err != nil {
		return out, err
	}
	if seen {
		target := req.Definition.ID
		revision := int64(0)
		for _, op := range v.Operations {
			if op.Key == req.IdempotencyKey && op.Actor == h.row.ID {
				target = op.TargetID
				revision = op.Revision
			}
		}
		for i := len(v.Definitions) - 1; i >= 0; i-- {
			if v.Definitions[i].ID == target && v.Definitions[i].Revision == revision {
				d := callrules.WithEffectiveAdultVerification(v.Definitions[i])
				out.Definition = &d
				break
			}
		}
		return out, nil
	}
	d := *req.Definition
	if d.ID == "" {
		d.ID = id.NewShortId()
	}
	// The saved or published version stores the effective age-check requirement
	// (memql-callkey docs/design/2026-11-29-age-check-scope.md, decision 4): a
	// supervisor step or a source slot sets the field whatever the author sent, so
	// the stored definition says what the engine enforces. The gates recompute it
	// from the structure anyway (callrules.WorkflowNeedsAdultVerification); this is
	// the record. Set before validation, so the 128 KiB bound is judged on the
	// bytes that are stored and loading the library never refuses them.
	d = callrules.WithEffectiveAdultVerification(d)
	out.Issues = callrules.ValidateWorkflow(d)
	if len(out.Issues) > 0 {
		return out, nil
	}
	catalog, err := workflowCatalog()
	if err != nil {
		return out, err
	}
	for _, builtin := range catalog {
		if d.ID == builtin.ID {
			return out, accountRefusal("workflow_copy_builtin")
		}
	}
	priorIndex := -1
	var revision int64
	maxVersion := 0
	for i, p := range v.Definitions {
		if p.ID == d.ID {
			if p.Revision > revision {
				revision = p.Revision
			}
			if p.Status == "published" && p.Version > maxVersion {
				maxVersion = p.Version
			}
			if p.Status == "draft" {
				priorIndex = i
			}
		}
	}
	if req.ExpectedRevision != revision {
		return out, accountRefusal("workflow_revision_conflict")
	}
	d.Revision = revision + 1
	d.Status = "draft"
	d.Version = maxVersion + 1
	if req.Action == "publish" {
		d.Status = "published"
	}
	if priorIndex >= 0 {
		v.Definitions[priorIndex] = d
	} else {
		if len(v.Definitions) >= 96 {
			return out, accountRefusal("workflow_library_limit")
		}
		v.Definitions = append(v.Definitions, d)
	}
	workflowRecord(v, req, h.row.ID, d.Revision, d.ID)
	if err = s.workflowAgentAllowed(ctx, site, h.row.KeyID, req.Action); err != nil {
		return out, err
	}
	if err = s.store.saveWorkflow(ctx, site.OwnerUserID, site.AccountID, v, s.now()); err != nil {
		return out, err
	}
	out.Definition = &d
	out.Definitions = workflowEffectiveDefinitions(v.Definitions)
	return out, nil
}

func (s *Service) workflowDefinition(ctx context.Context, site callrules.SiteRef, key string, req callrules.WorkflowRequest) (callrules.WorkflowDefinition, error) {
	catalog, err := workflowCatalog()
	if err != nil {
		return callrules.WorkflowDefinition{}, err
	}
	v, err := s.store.workflowState(ctx, site.OwnerUserID, site.AccountID, workflowStateID(site.SiteID, "library", key))
	if err != nil {
		return callrules.WorkflowDefinition{}, err
	}
	if v != nil {
		if v.SiteID != site.SiteID || v.KeyID != key || v.Kind != "library" {
			return callrules.WorkflowDefinition{}, accountRefusal("workflow_state_unavailable")
		}
		catalog = append(catalog, v.Definitions...)
	}
	for _, d := range catalog {
		if d.ID == req.SkillID && d.Version == req.Version && d.Status == "published" && len(callrules.ValidateWorkflow(d)) == 0 {
			return d, nil
		}
	}
	return callrules.WorkflowDefinition{}, accountRefusal("workflow_published_version_required")
}

func workflowTerminal(r *callrules.WorkflowRun) bool {
	return r.Status == "cancelled" || r.Status == "completed"
}
func workflowFreeze(r *callrules.WorkflowRun, now time.Time) {
	workflowParallelFreeze(r, now)
	r.ElapsedSeconds = callrules.WorkflowElapsed(*r, now)
	r.AnchorAt = time.Time{}
}
func workflowEvent(r *callrules.WorkflowRun, kind, msg string, now time.Time) {
	sequence := int64(1)
	if len(r.Events) > 0 {
		sequence = r.Events[len(r.Events)-1].Sequence + 1
	}
	n, _ := callrules.WorkflowNodeByID(r.Definition, r.NodeID)
	r.Events = append(r.Events, callrules.WorkflowEvent{ID: fmt.Sprintf("%s-%d", r.ID, sequence), Sequence: sequence, At: now, Type: kind, NodeID: r.NodeID, VisitID: r.VisitID, Message: msg, Visibility: n.Visibility, RoleID: n.RoleID})
	if len(r.Events) > 256 {
		r.Events = append([]callrules.WorkflowEvent(nil), r.Events[len(r.Events)-256:]...)
	}
}
func workflowEnter(r *callrules.WorkflowRun, nodeID string, now time.Time, actions ...string) {
	action := "next"
	if len(actions) > 0 {
		action = actions[0]
	}
	workflowParallelArchive(r, now, action)
	if r.VisitID != "" {
		workflowAppendVisit(r, workflowCurrentVisit(r, action, nodeID, now))
	}
	r.Readiness = nil
	n, _ := callrules.WorkflowNodeByID(r.Definition, nodeID)
	r.NodeID = nodeID
	r.VisitNumber++
	r.VisitID = fmt.Sprintf("%s-v%d", r.ID, r.VisitNumber)
	r.ElapsedSeconds = 0
	r.AnchorAt = now
	r.DurationSeconds = n.DurationSeconds
	r.AcknowledgedSeatIDs = []string{}
	r.Blockers = []string{}
	r.Status = "running"
	if n.Type == "finish" {
		r.Status = "completed"
		r.AnchorAt = time.Time{}
	}
	workflowEvent(r, "step_entered", n.Label, now)
	workflowParallelEnter(r, now)
}

// Previous revisits the most recently retained graph ancestor, not the last
// journal entry. Every move appends a new visit, so using the journal tail would
// make repeated Previous alternate between two steps. In the validated DAG an
// ancestor always moves backward, including after a seek or a branch change.
// The bounded journal is never rewritten: when an earlier visit has aged out,
// Previous stops rather than inventing a visit or replaying its effects.
func workflowPreviousNode(r *callrules.WorkflowRun) string {
	parents := make(map[string][]string, len(r.Definition.Nodes))
	for _, edge := range r.Definition.Edges {
		parents[edge.Target] = append(parents[edge.Target], edge.Source)
	}
	ancestors := map[string]bool{}
	var visit func(string)
	visit = func(id string) {
		for _, parent := range parents[id] {
			if !ancestors[parent] {
				ancestors[parent] = true
				visit(parent)
			}
		}
	}
	visit(r.NodeID)
	regions := callrules.WorkflowRepeatRegions(r.Definition)
	for i := len(r.History) - 1; i >= 0; i-- {
		if ancestors[r.History[i].NodeID] && workflowRepeatRevisit(r, r.History[i], regions) {
			return r.History[i].NodeID
		}
	}
	return ""
}

func workflowAckReady(r *callrules.WorkflowRun) bool {
	n, _ := callrules.WorkflowNodeByID(r.Definition, r.NodeID)
	if n.Type != "acknowledgment" && !n.Requirements.Acknowledgment {
		return true
	}
	if n.RoleID != "" {
		return slices.Contains(r.AcknowledgedSeatIDs, r.Bindings[n.RoleID])
	}
	return len(r.AcknowledgedSeatIDs) > 0
}

func (s *Service) workflowRunCommand(ctx context.Context, site callrules.SiteRef, token string, req callrules.WorkflowRequest, reconcile bool) (out callrules.WorkflowResult, resultErr error) {
	out = callrules.WorkflowResult{ServerNow: s.now()}
	ctx = memql.ContextWithFreshRead(ctx)
	held, _, err := s.session(ctx, site, token, s.now())
	if err != nil {
		return out, err
	}
	// Reconciliation only needs to discover the room once. The native
	// dispatchers still claim and recheck their actions under their own gates.
	if reconcile && req.Action == "snapshot" && held.RoomID != "" {
		if err = s.workflowReconcileMute(ctx, site.OwnerUserID, site.AccountID, workflowStateID(site.SiteID, "run", held.RoomID)); err != nil {
			return out, err
		}
	}
	seat, room, err := s.seatAndRoom(ctx, site.OwnerUserID, site.AccountID, held)
	if err != nil {
		return out, err
	}
	if room == nil || seat == nil || !seat.occupying() {
		if req.Action == "snapshot" {
			return out, nil
		}
		return out, notHost()
	}
	if reconcile {
		if err = s.reconcilePresentation(ctx, *room); err != nil {
			return out, err
		}
	}
	lockedRoomID := room.ID
	locks := []string{roomGate(lockedRoomID)}
	release, err := s.gates(ctx, locks...)
	if err != nil {
		return out, err
	}
	defer func() { release() }()
	ctx = memql.ContextWithFreshRead(ctx)
	actor, err := s.readWorkflowActor(ctx, site, token, *held, *seat, *room, req.Action)
	if err != nil {
		return out, err
	}
	held, seat, room = actor.session, actor.seat, actor.room
	sid := workflowStateID(site.SiteID, "run", room.ID)
	v, err := s.store.workflowState(ctx, site.OwnerUserID, site.AccountID, sid)
	if err != nil {
		return out, err
	}
	if v != nil && (v.Kind != "run" || v.SiteID != site.SiteID || v.KeyID != room.KeyID || v.Run != nil && v.Run.RoomID != room.ID || v.Facilitation != nil && v.Facilitation.RoomID != room.ID) {
		return out, accountRefusal("workflow_state_unavailable")
	}
	if v == nil {
		v = &workflowState{ID: sid, SiteID: site.SiteID, KeyID: room.KeyID, Kind: "run", Operations: []workflowOperation{}}
	}
	if err = s.workflowRestoreFacilitator(ctx, *room, v); err != nil {
		return out, err
	}
	if workflowFacilitatorAction(req.Action) {
		if err = s.workflowCurrentActor(ctx, site, token, *held, *seat, *room, req.Action); err != nil {
			return out, err
		}
		if err = s.workflowAssignFacilitator(ctx, *room, *seat, held.ID, v, req); err != nil {
			return out, err
		}
	}
	isFacilitator := workflowFacilitates(v, *room, *seat)
	out.Facilitation, err = s.workflowFacilitationView(ctx, *room, *seat, v, req.Action == "facilitator_options")
	if err != nil {
		return out, err
	}
	if room.ScheduledCallID != "" && (seat.Host || isFacilitator) {
		binding, e := s.workflowLiveBinding(ctx, site, *room)
		if e != nil {
			return out, e
		}
		out.Binding = binding
		if binding != nil && binding.HostFacilitates {
			if binding.Bindings == nil {
				binding.Bindings = map[string]string{}
			}
			binding.Bindings["facilitator"] = out.Facilitation.SeatID
		}
	}
	defer func() {
		var refs map[string]callrules.WorkflowResourceRef
		if v != nil && v.Run != nil {
			refs = workflowResourceRefs(v.Run.ResourceBindings)
		}
		s.workflowResourceProjection(ctx, site, room.KeyID, held.KeyID, room.ID, room.ScheduledCallID, &out, refs)
	}()
	agent := ctx.Value(agentCallContext{}) != nil
	changed := false
	if v.Run != nil {
		var observeErr error
		changed, observeErr = s.workflowObserve(ctx, site, *room, v.Run, s.now())
		if observeErr != nil {
			return out, observeErr
		}
	}
	// Observation may wait on the media provider. Recheck the caller before
	// persisting that observation or disclosing any private run/binding projection.
	if err = s.workflowCurrentActor(ctx, site, token, *held, *seat, *room, req.Action); err != nil {
		return callrules.WorkflowResult{ServerNow: s.now()}, err
	}
	if v.Run != nil {
		if changed {
			if err = s.store.saveWorkflow(ctx, site.OwnerUserID, site.AccountID, v, s.now()); err != nil {
				return out, err
			}
		}
		projected := s.workflowActorProjection(ctx, site, *room, *seat, v, s.now())
		out.Run = &projected
		out.Presentation = s.presentationProjection(ctx, *room, v, *seat)
	}
	approvedResources := map[string]callrules.WorkflowResourceRef(nil)
	var resourceSlots []callrules.WorkflowResourceSlot
	if v != nil && v.Run != nil {
		approvedResources = workflowResourceRefs(v.Run.ResourceBindings)
		resourceSlots = v.Run.Definition.Resources
	} else if out.Binding != nil {
		approvedResources = out.Binding.ResourceBindings
	}
	if seat.Host || isFacilitator {
		out.ResourceOptions, err = s.workflowResourceOptions(ctx, site, room.KeyID, held.KeyID, room.ID, room.ScheduledCallID, approvedResources, resourceSlots)
		if err != nil {
			return out, err
		}
	}
	if req.Action == "facilitator_options" {
		if !isFacilitator {
			return callrules.WorkflowResult{}, notHost()
		}
		out.Catalog, err = s.workflowFacilitatorOptions(ctx, site, *room)
		return out, err
	}
	if req.Action == "snapshot" || workflowFacilitatorAction(req.Action) {
		return out, nil
	}
	if !room.open() {
		return out, callEnded()
	}
	if !isFacilitator && req.Action != "ack" && req.Action != "end_turn" {
		return out, notHost()
	}
	seen, err := workflowOperationSeen(v, req, held.ID)
	if err != nil {
		return out, err
	}
	if seen {
		if req.Action == "end_turn_mute" || req.Action == "arm_turn_timer" {
			op := workflowMuteOperation(v, req, held.ID)
			if op == nil || op.Admission != workflowMuteAdmission(*seat) {
				return out, accountRefusal("workflow_actor_changed")
			}
			release()
			release = func() {}
			if err = s.workflowReconcileMute(ctx, site.OwnerUserID, site.AccountID, sid); err != nil {
				return out, err
			}
			return s.workflowMuteResponse(ctx, site, token, req, held.ID)
		}
		return out, nil
	}
	if v.Run == nil {
		if req.Action == "start" && out.Binding != nil && (req.SkillID != out.Binding.SkillID || req.Version != out.Binding.Version) {
			return out, accountRefusal("workflow_booking_version_required")
		}
		if req.Action != "start" || req.ExpectedRevision != 0 || req.ExpectedEpoch != 0 {
			return out, accountRefusal("workflow_run_required")
		}
	} else {
		if req.RunID != v.Run.ID || req.ExpectedRevision != v.Run.Revision || req.ExpectedEpoch != v.Run.ControlEpoch {
			return out, accountRefusal("workflow_revision_conflict")
		}
		if agent && v.Run.Hold == "human" {
			return out, accountRefusal("workflow_human_control_hold")
		}
		if workflowTerminal(v.Run) && req.Action != "start" && req.Action != "change" {
			return out, accountRefusal("workflow_finished")
		}
	}
	if err = s.workflowAgentVersionAllowed(ctx, site, held.KeyID, *room, req, v.Run); err != nil {
		return out, err
	}
	if v.Run != nil && !slices.Contains([]string{"pause", "cancel", "start", "change"}, req.Action) {
		if err = s.workflowResourceAuthority(ctx, site, room.KeyID, held.KeyID, room.ID, room.ScheduledCallID, workflowResourceRefs(v.Run.ResourceBindings), approvedResources); err != nil {
			return out, err
		}
	}
	if req.Action == "end_turn_mute" || req.Action == "arm_turn_timer" {
		if err = s.workflowPrepareMute(ctx, site, token, *held, *seat, *room, v, req); err != nil {
			return out, err
		}
		release()
		release = func() {}
		reserved, reserveErr := s.workflowReserveMute(ctx, site, v)
		if reserveErr != nil {
			return out, reserveErr
		}
		if reserved && req.Action == "arm_turn_timer" {
			s.scheduleWorkflowTurn(site.OwnerUserID, site.AccountID, v)
		} else if reserved {
			s.workflowDispatchMute(ctx, site.OwnerUserID, site.AccountID, sid, workflowDigest(req))
		}
		if err = s.workflowReconcileMute(ctx, site.OwnerUserID, site.AccountID, sid); err != nil {
			return out, err
		}
		return s.workflowMuteResponse(ctx, site, token, req, held.ID)
	}
	now := s.now()
	if req.Action == "change" && v.Run != nil && !workflowTerminal(v.Run) {
		// Commit the pause before validating the replacement. A failed change or
		// interrupted request must never leave the previous guidance running.
		// Retrying this old revision cannot install a replacement without review.
		workflowPauseForChange(v.Run, agent, now)
		if err = s.store.saveWorkflow(ctx, site.OwnerUserID, site.AccountID, v, now); err != nil {
			return out, err
		}
		projected := s.workflowActorProjection(ctx, site, *room, *seat, v, now)
		out.Run = &projected
	}
	if req.Action == "start" || req.Action == "change" {
		if v.Run != nil && !workflowTerminal(v.Run) && req.Action == "start" {
			return out, accountRefusal("workflow_already_running")
		}
		// The definition being started or changed decides the account check, so
		// it is resolved first (a read with no effect); the check still comes
		// before any resource check or binding and before the new run is written.
		// A change has already committed its pause above, refused or not.
		d, e := s.workflowDefinition(ctx, site, room.KeyID, req)
		if e != nil {
			return out, e
		}
		if err = s.workflowEntitlement(ctx, site, *room, &d); err != nil {
			return out, err
		}
		resourceRefs := req.ResourceBindings
		if req.Action == "start" && out.Binding != nil {
			if resourceRefs == nil {
				resourceRefs = out.Binding.ResourceBindings
			}
			if !reflect.DeepEqual(resourceRefs, out.Binding.ResourceBindings) && (len(resourceRefs) != 0 || len(out.Binding.ResourceBindings) != 0) {
				return out, accountRefusal("workflow_booking_resources_required")
			}
		}
		if err = s.workflowResourceAuthority(ctx, site, room.KeyID, held.KeyID, room.ID, room.ScheduledCallID, resourceRefs, approvedResources); err != nil {
			return out, err
		}
		if err = s.workflowCheckResourceRefs(ctx, site, room.KeyID, d, resourceRefs); err != nil {
			return out, err
		}
		if len(resourceRefs) > 0 {
			if err = s.resourceBudgetAllowed(*room); err != nil {
				return out, err
			}
		}
		bindings := req.Bindings
		if bindings == nil {
			bindings = map[string]string{}
		}
		if _, ok := bindings["facilitator"]; !ok {
			for _, role := range d.Roles {
				if role.ID == "facilitator" {
					bindings["facilitator"] = seat.ID
				}
			}
		}
		if err = s.workflowBindings(ctx, site, *room, d, bindings); err != nil {
			return out, err
		}
		if bindings["facilitator"] != "" && bindings["facilitator"] != seat.ID {
			return out, accountRefusal("workflow_facilitator_binding")
		}
		rev, epoch := int64(1), int64(1)
		if v.Run != nil {
			rev = v.Run.Revision + 1
			epoch = v.Run.ControlEpoch + 1
		}
		r := &callrules.WorkflowRun{ID: id.NewShortId(), RoomID: room.ID, DefinitionID: d.ID, DefinitionVersion: d.Version, Definition: d, Revision: rev, ControlEpoch: epoch, Status: "running", StartedAt: now, Bindings: bindings, Events: []callrules.WorkflowEvent{}, History: []callrules.WorkflowVisit{}}
		if req.Action == "change" && !agent {
			r.Hold = "human"
		}
		if req.Action == "change" && v.Run != nil && !workflowTerminal(v.Run) {
			r.PreviousRunExit = &callrules.WorkflowRunExit{RunID: v.Run.ID, NodeID: v.Run.NodeID, VisitID: v.Run.VisitID, Outcome: "abandoned", Action: "change", At: now}
		}
		r.ResourceBindings = workflowBoundResources(resourceRefs)
		workflowEnter(r, d.EntryNodeID, now)
		if err = s.workflowPinCurrentResources(ctx, site, *room, r); err != nil {
			return out, err
		}
		blockers, e := s.workflowRequirements(ctx, site, *room, *r, r.NodeID)
		if e != nil {
			return out, e
		}
		if len(blockers) > 0 {
			workflowFreeze(r, now)
			r.Status = "blocked"
			r.Blockers = blockers
			workflowEvent(r, "blocked", "Requirements need attention.", now)
		}
		workflowApplyReadiness(r, blockers, now)
		v.Kind = "run"
		v.Run = r
	} else {
		r := v.Run
		if r == nil {
			return out, accountRefusal("workflow_run_required")
		}
		if req.BranchID != "" {
			if err = s.workflowParallelCommand(ctx, site, *room, r, *seat, agent, req, now, isFacilitator); err != nil {
				return out, err
			}
		} else {
			if r.Parallel != nil && slices.Contains([]string{"extend", "ack", "end_turn"}, req.Action) {
				return out, accountRefusal("workflow_branch_required")
			}
			if !isFacilitator {
				n, _ := callrules.WorkflowNodeByID(r.Definition, r.NodeID)
				if n.RoleID == "" || r.Bindings[n.RoleID] != seat.ID {
					return out, notHost()
				}
				if req.Action == "end_turn" && r.Status != "running" {
					return out, accountRefusal("workflow_paused")
				}
				if req.Action == "end_turn" && n.Type != "turn" {
					return out, notHost()
				}
			}
			// A real human's intervention invalidates pending agent commands and requires
			// an explicit human resume/handoff. Merely rereading the epoch is insufficient.
			if !agent && isFacilitator && slices.Contains([]string{"pause", "previous", "next", "seek", "extend", "cancel", "fallback", "evaluate_condition"}, req.Action) {
				r.ControlEpoch++
				r.Hold = "human"
			}
			switch req.Action {
			case "disarm_turn_timer":
				if v.Mute == nil || !v.Mute.waitingForTimer() {
					return out, accountRefusal("workflow_timer_not_armed")
				}
				workflowMuteFinish(v, "cancelled", "workflow_timer_disarmed")
			case "pause":
				workflowFreeze(r, now)
				r.Status = "paused"
				workflowEvent(r, "paused", "Guidance paused. Call time and billing continue.", now)
			case "cancel":
				workflowAbandonVisit(r, "cancel", now)
				workflowFreeze(r, now)
				r.Status = "cancelled"
				r.Blockers = []string{}
				workflowEvent(r, "cancelled", "Guidance cancelled. The call remains open.", now)
			case "resume", "handoff":
				if req.Action == "handoff" && agent {
					return out, accountRefusal("workflow_human_handoff_required")
				}
				// The run's pinned definition decides whether the paying account needs the full age check or only the host check; re-asked on every command so a proof withdrawn mid-run stops the next action.
				if err = s.workflowEntitlement(ctx, site, *room, &r.Definition); err != nil {
					return out, err
				}
				if err = s.workflowPinCurrentResources(ctx, site, *room, r, req.Action == "resume"); err != nil {
					return out, err
				}
				if _, err = s.workflowParallelObserve(ctx, site, *room, r, now); err != nil {
					return out, err
				}
				blockers, e := s.workflowRequirements(ctx, site, *room, *r, r.NodeID)
				if e != nil {
					return out, e
				}
				if len(blockers) > 0 {
					return out, accountRefusal("workflow_requirements_unavailable")
				}
				if !agent {
					r.ControlEpoch++
					r.Hold = ""
				}
				if r.Status != "running" {
					r.AnchorAt = now
				}
				r.Status = "running"
				r.Blockers = []string{}
				r.Readiness = nil
				workflowParallelResume(r, now)
				workflowEvent(r, req.Action, "Guidance resumed with current authority.", now)
			case "extend":
				node, _ := callrules.WorkflowNodeByID(r.Definition, r.NodeID)
				if node.Type == "effect" {
					return out, callrules.ErrInvalid
				}
				if err = workflowValidateExtension(r.DurationSeconds, callrules.WorkflowElapsed(*r, now), req.Seconds, room.FundingDeadline, now); err != nil {
					return out, err
				}
				r.DurationSeconds += req.Seconds
				workflowEvent(r, "extended", "The host extended this step's advisory time.", now)
			case "ack":
				n, _ := callrules.WorkflowNodeByID(r.Definition, r.NodeID)
				if !req.Acknowledged || n.Type != "acknowledgment" && !n.Requirements.Acknowledgment {
					return out, callrules.ErrInvalid
				}
				if n.RoleID != "" && r.Bindings[n.RoleID] != seat.ID {
					return out, accountRefusal("workflow_acknowledgment_actor")
				}
				if !slices.Contains(r.AcknowledgedSeatIDs, seat.ID) {
					r.AcknowledgedSeatIDs = append(r.AcknowledgedSeatIDs, seat.ID)
					workflowEvent(r, "acknowledged", "The assigned participant acknowledged this step.", now)
				}
			case "fallback":
				// The run's pinned definition decides whether the paying account needs the full age check or only the host check; re-asked on every command so a proof withdrawn mid-run stops the next action.
				if err = s.workflowEntitlement(ctx, site, *room, &r.Definition); err != nil {
					return out, err
				}
				target, e := workflowFallbackTarget(r, now)
				if e != nil {
					return out, e
				}
				if err = s.workflowPinResourceLeases(ctx, site, *room, r, target); err != nil {
					return out, err
				}
				blockers, e := s.workflowRequirements(ctx, site, *room, *r, target)
				if e != nil {
					return out, e
				}
				if len(blockers) > 0 {
					return out, accountRefusal("workflow_requirements_unavailable")
				}
				workflowEnter(r, target, now, "fallback")
			case "next", "end_turn", "previous", "seek", "evaluate_condition":
				node, _ := callrules.WorkflowNodeByID(r.Definition, r.NodeID)
				if node.Condition != nil && (req.Action == "next" || req.Action == "end_turn") {
					return out, accountRefusal("workflow_observation_required")
				}
				if node.Type == "effect" && (req.Action == "next" || req.Action == "end_turn") {
					return out, accountRefusal("workflow_effect_required")
				}
				if r.Parallel != nil && req.Action == "next" && !workflowParallelJoined(r) {
					return out, accountRefusal("workflow_parallel_join_required")
				}
				// The run's pinned definition decides whether the paying account needs the full age check or only the host check; re-asked on every command so a proof withdrawn mid-run stops the next action.
				if err = s.workflowEntitlement(ctx, site, *room, &r.Definition); err != nil {
					return out, err
				}
				if !workflowAckReady(r) {
					return out, accountRefusal("workflow_acknowledgment_required")
				}
				if r.Status == "blocked" {
					return out, accountRefusal("workflow_requirements_unavailable")
				}
				target := req.NodeID
				if req.Action == "evaluate_condition" {
					if node.Condition == nil || r.Status != "running" || r.Parallel != nil {
						return out, accountRefusal("workflow_condition_unavailable")
					}
					target, err = s.workflowObservedTarget(ctx, site, *room, *r, node)
					if err != nil {
						return out, err
					}
				} else if req.Action == "previous" {
					target = workflowPreviousNode(r)
					if target == "" {
						return out, accountRefusal("workflow_no_previous")
					}
				} else if req.Action == "seek" {
					if !workflowCanSeek(r, target) {
						if r.Repeat != nil || workflowRepeatOwner(callrules.WorkflowRepeatRegions(r.Definition), target) != "" {
							return out, accountRefusal("workflow_repeat_navigation")
						}
						return out, accountRefusal("workflow_seek_requires_visited_step")
					}
				} else {
					next := workflowForwardTargets(r)
					if target == "" && len(next) == 1 {
						target = next[0]
					}
					if !slices.Contains(next, target) {
						if r.Repeat != nil {
							return out, accountRefusal("workflow_repeat_navigation")
						}
						return out, accountRefusal("workflow_branch_required")
					}
				}
				if err = s.workflowPinResourceLeases(ctx, site, *room, r, target); err != nil {
					return out, err
				}
				blockers, e := s.workflowRequirements(ctx, site, *room, *r, target)
				if e != nil {
					return out, e
				}
				targetNode, _ := callrules.WorkflowNodeByID(r.Definition, target)
				if len(blockers) > 0 && targetNode.Readiness == nil {
					return out, accountRefusal("workflow_requirements_unavailable")
				}
				wasPaused := r.Status == "paused"
				if !workflowMove(r, target, req.Action == "next" || req.Action == "end_turn" || req.Action == "evaluate_condition", now, req.Action) {
					return out, accountRefusal("workflow_repeat_navigation")
				}
				workflowApplyReadiness(r, blockers, now)
				if wasPaused && !workflowTerminal(r) && len(blockers) == 0 {
					workflowFreeze(r, now)
					r.Status = "paused"
				}
			default:
				return out, callrules.ErrInvalid
			}
		}
		r.Revision++
	}
	if v.Run.Parallel != nil {
		if req.BranchID == "" && slices.Contains([]string{"start", "change", "resume", "handoff", "next", "previous", "seek", "end_turn", "fallback", "evaluate_condition"}, req.Action) {
			if err = s.workflowPinCurrentResources(ctx, site, *room, v.Run); err != nil {
				return out, err
			}
		}
		if _, err = s.workflowParallelObserve(ctx, site, *room, v.Run, now); err != nil {
			return out, err
		}
	}
	// Media readiness may require a remote read. Refresh the credential after
	// that boundary, before committing even a purely local player transition.
	if err = s.workflowCurrentActor(ctx, site, token, *held, *seat, *room, req.Action); err != nil {
		return callrules.WorkflowResult{ServerNow: s.now()}, err
	}
	if slices.Contains([]string{"start", "change", "resume", "handoff", "next", "previous", "seek", "end_turn", "fallback", "evaluate_condition"}, req.Action) {
		// Asked again after the provider boundary above. v.Run is the run being
		// committed (for start or change, the new one), so its pinned definition
		// decides the account check.
		if err = s.workflowEntitlement(ctx, site, *room, &v.Run.Definition); err != nil {
			return out, err
		}
	}
	workflowRecord(v, req, held.ID, v.Run.Revision)
	if err = s.workflowAgentVersionAllowed(ctx, site, held.KeyID, *room, req, v.Run); err != nil {
		return out, err
	}
	if err = s.store.saveWorkflow(ctx, site.OwnerUserID, site.AccountID, v, now); err != nil {
		return out, err
	}
	projected := s.workflowActorProjection(ctx, site, *room, *seat, v, now)
	out.Run = &projected
	out.Presentation = s.presentationProjection(ctx, *room, v, *seat)
	out.ServerNow = now
	return out, nil
}

type workflowActor struct {
	session *sessionRow
	seat    *seatRow
	room    *roomRow
}

// The room gate fences normal admission changes, but account-session,
// credential and grant revocation can commit independently while provider I/O
// is pending. Use the same checked session/agent rules as request admission and
// require its exact seat generation and role before returning private guidance.
func (s *Service) workflowCurrentActor(ctx context.Context, site callrules.SiteRef, token string, held sessionRow, seat seatRow, room roomRow, action string) error {
	_, err := s.readWorkflowActor(ctx, site, token, held, seat, room, action)
	return err
}

// Return the rows that passed the fresh authorization check. A caller holding
// the room gate can use those rows for its projection without reading the
// session, credential and membership twice in immediate succession.
func (s *Service) readWorkflowActor(ctx context.Context, site callrules.SiteRef, token string, held sessionRow, seat seatRow, room roomRow, action string) (*workflowActor, error) {
	fresh := memql.ContextWithFreshRead(ctx)
	// Both lookups start from the previously authenticated seat. Recheck their
	// exact association below before using any rows, including across reentry.
	var current *sessionRow
	var member *seatRow
	var currentRoom *roomRow
	var sessionErr, membershipErr error
	callReadPair(func() {
		current, _, sessionErr = s.session(fresh, site, token, s.now())
	}, func() {
		member, currentRoom, membershipErr = s.seatAndRoom(fresh, site.OwnerUserID, site.AccountID, &held)
	})
	if sessionErr != nil {
		return nil, sessionErr
	}
	if current.ID != held.ID || current.KeyID != held.KeyID || current.CredentialID != held.CredentialID || current.RoomID != room.ID || current.SeatID != seat.ID {
		return nil, callrules.ErrNoSession
	}
	if err := s.workflowAgentAllowed(fresh, site, current.KeyID, action); err != nil {
		return nil, err
	}
	if membershipErr != nil {
		return nil, membershipErr
	}
	if member == nil || currentRoom == nil || currentRoom.ID != room.ID || currentRoom.SiteID != site.SiteID || !member.occupying() || member.ID != seat.ID || member.Identity != seat.Identity || !member.JoinedAt.Equal(seat.JoinedAt) || member.Host != seat.Host || member.Kind != seat.Kind {
		return nil, callrules.ErrNoSession
	}
	if member.Kind == string(callrules.KindAgent) {
		b, e := s.mediaSeatBinding(fresh, *currentRoom, *member)
		if e != nil {
			return nil, e
		}
		if b.SessionID != held.ID || b.GrantID == "" || b.GrantID != agentContextGrant(fresh) || b.ApprovalDigest != agentContextApproval(fresh) {
			return nil, accountRefusal("workflow_actor_changed")
		}
		if err := s.checkMediaBinding(fresh, *currentRoom, b); err != nil {
			return nil, err
		}
	} else if err := s.agentSeatAllowed(fresh, *currentRoom, *member); err != nil {
		return nil, err
	}
	return &workflowActor{session: current, seat: member, room: currentRoom}, nil
}
