package calls

import (
	"context"
	"fmt"
	"slices"
	"time"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
)

// workflowEntitlement is asked by every skill action, at each step and by the
// reconciliation pass, under the gates that action holds. The room's own rules
// come first; the paying account's check last.
//
// d is the definition the action runs under: the run's pinned definition, or
// the one being started or changed. nil means no run exists and asks only the
// host check. Which account check applies is the owner's rule for skills
// (memql-callkey docs/design/2026-11-29-age-check-scope.md, decisions 4 and 5): a
// skill whose effective requirement is set, by its requiresAdultVerification
// field or, whatever the field says, by a supervisor step (a verified adult must
// hold that role) or an external source (sources keep the check), needs the
// account's completed age check (commerceAdultAllowed). Every other skill runs
// on the host's 18+ declaration, so it takes the host check ordinary hosting
// takes (commerceHostAllowed: a blocked result, a financial hold or a mode
// mismatch still refuse). Both read the commerce state fresh and nothing is
// kept in memory, so every replica answers the same and a proof withdrawn
// mid-run stops the next action of a skill that needs it. Agents are judged
// separately and always need the check (workflowAgentAllowed). Regression:
// TestSkillsNeedTheAgeCheckOnlyWhenTheyRequireIt (age_check_scope_db_test.go).
func (s *Service) workflowEntitlement(ctx context.Context, site callrules.SiteRef, room roomRow, d *callrules.WorkflowDefinition) error {
	// Family/children's Skills remain a separate consent, entitlement and
	// safety decision. A future billing flag must not silently enable them.
	if familyRoom(room) {
		return accountRefusal("workflow_family_unavailable")
	}
	cfg, err := decodeUsageConfig(room.UsageConfig)
	if err != nil || !cfg.Insights || room.FundingMode != usageMeteredMode || room.UsageReservedCents <= 0 {
		return accountRefusal("workflow_insights_required")
	}
	if !room.open() || !s.now().Before(room.FundingDeadline) {
		return accountRefusal("workflow_call_deadline")
	}
	if err = s.commerceConfig(site.SiteID).admission(s.now()); err != nil {
		return err
	}
	if d != nil && callrules.WorkflowNeedsAdultVerification(*d) {
		return s.commerceAdultAllowed(ctx, site, room.KeyID)
	}
	return s.commerceHostAllowed(ctx, site, room.KeyID)
}
func (s *Service) workflowBindings(ctx context.Context, site callrules.SiteRef, room roomRow, d callrules.WorkflowDefinition, bindings map[string]string) error {
	if len(bindings) > 16 {
		return callrules.ErrInvalid
	}
	seats, err := s.store.seatsForRoom(ctx, site.OwnerUserID, site.AccountID, room.ID)
	if err != nil {
		return err
	}
	for role, seatID := range bindings {
		declared := false
		for _, r := range d.Roles {
			if r.ID == role {
				declared = true
			}
		}
		found := false
		for _, seat := range seats {
			if seat.ID == seatID && seat.occupying() {
				found = true
			}
		}
		if !declared || !found {
			return accountRefusal("workflow_invalid_binding")
		}
	}
	for _, r := range d.Roles {
		if r.Required && bindings[r.ID] == "" {
			return accountRefusal("workflow_role_required")
		}
	}
	return nil
}

// Actual live tracks and verified adult account evidence satisfy readiness.
// A camera is never treated as identity proof; an agent cannot be a supervisor.
func (s *Service) workflowRequirements(ctx context.Context, site callrules.SiteRef, room roomRow, r callrules.WorkflowRun, nodeID string) ([]string, error) {
	n, ok := callrules.WorkflowNodeByID(r.Definition, nodeID)
	if !ok {
		return nil, callrules.ErrInvalid
	}
	var participants []MediaParticipant
	available := true
	if n.Requirements.Video || n.Requirements.ScreenShare || n.Requirements.SupervisorRoleID != "" || len(n.Requirements.ResourceIDs) > 0 {
		var err error
		participants, err = s.workflowMuteInventory(ctx, room)
		available = err == nil
	}
	return s.workflowRequirementsObserved(ctx, site, room, r, nodeID, participants, available)
}

// Evaluate fresh native membership against one already captured provider snapshot.
// This performs no provider I/O, so a final effect commit can use its room gate
// without admitting a departed/re-entered next speaker or supervisor from stale rows.
func (s *Service) workflowRequirementsObserved(ctx context.Context, site callrules.SiteRef, room roomRow, r callrules.WorkflowRun, nodeID string, participants []MediaParticipant, available bool) ([]string, error) {
	n, ok := callrules.WorkflowNodeByID(r.Definition, nodeID)
	if !ok {
		return nil, callrules.ErrInvalid
	}
	blockers := []string{}
	if !n.Requirements.Video && !n.Requirements.ScreenShare && n.Requirements.SupervisorRoleID == "" {
		// Instructions and ordinary turns need no media roster. Check just the
		// bound seat, if any, then resolve the separate exact resource leases.
		if n.RoleID != "" {
			var member *seatRow
			if seatID := r.Bindings[n.RoleID]; seatID != "" {
				var err error
				member, err = s.store.seatByID(ctx, site.OwnerUserID, site.AccountID, seatID)
				if err != nil {
					return nil, err
				}
			}
			if member == nil || member.RoomID != room.ID || !member.occupying() {
				blockers = append(blockers, "assigned_participant_unavailable")
			}
		}
		resources, err := s.workflowResourceRequirements(ctx, site, room, r, n, participants, available)
		return append(blockers, resources...), err
	}
	seats, err := s.store.seatsForRoom(ctx, site.OwnerUserID, site.AccountID, room.ID)
	if err != nil {
		return nil, err
	}
	byID := map[string]seatRow{}
	for _, seat := range seats {
		if seat.occupying() {
			byID[seat.ID] = seat
		}
	}
	if n.RoleID != "" {
		if _, ok := byID[r.Bindings[n.RoleID]]; !ok {
			blockers = append(blockers, "assigned_participant_unavailable")
		}
	}
	supervisor := n.Requirements.SupervisorRoleID
	if supervisor != "" {
		seat, ok := byID[r.Bindings[supervisor]]
		if !ok || seat.Kind != string(callrules.KindPerson) || !seat.Host || seat.KeyID == "" || s.commerceAdultAllowed(ctx, site, seat.KeyID) != nil {
			blockers = append(blockers, "verified_human_supervisor_required")
		}
	}
	if n.Requirements.Video || n.Requirements.ScreenShare || supervisor != "" {
		if !available {
			return append(blockers, "media_readiness_unavailable"), nil
		}
		video, share := false, false
		supervisorPresent := false
		for _, p := range participants {
			var seat seatRow
			found := false
			for _, s := range seats {
				if s.Identity == p.Identity && s.occupying() {
					seat = s
					found = true
					break
				}
			}
			if found && supervisor != "" && seat.ID == r.Bindings[supervisor] {
				supervisorPresent = true
			}
			if !found || n.RoleID != "" && seat.ID != r.Bindings[n.RoleID] {
				continue
			}
			for _, track := range p.Tracks {
				if !track.Muted && track.Source == "camera" {
					video = true
				}
				if !track.Muted && track.Source == "screen_share" {
					share = true
				}
			}
		}
		if supervisor != "" && !supervisorPresent {
			blockers = append(blockers, "supervisor_not_connected")
		}
		if n.Requirements.Video && !video {
			blockers = append(blockers, "camera_required")
		}
		if n.Requirements.ScreenShare && !share {
			blockers = append(blockers, "presentation_source_required")
		}
	}
	resources, err := s.workflowResourceRequirements(ctx, site, room, r, n, participants, available)
	if err != nil {
		return nil, err
	}
	blockers = append(blockers, resources...)
	return blockers, nil
}

// Observe changes only state that the server has proved stale. Restored media
// does not silently resume or replay a completed step/effect.
func (s *Service) workflowObserve(ctx context.Context, site callrules.SiteRef, room roomRow, r *callrules.WorkflowRun, now time.Time) (bool, error) {
	if workflowTerminal(r) {
		return false, nil
	}
	if !room.open() || !room.FundingDeadline.IsZero() && !now.Before(room.FundingDeadline) {
		workflowAbandonVisit(r, "call_ended", now)
		workflowParallelArchive(r, now, "call_ended")
		workflowFreeze(r, now)
		r.Status = "cancelled"
		r.Revision++
		r.ControlEpoch++
		workflowEvent(r, "call_ended", "The call ended; guidance stopped.", now)
		return true, nil
	}
	blockers := []string{}
	// The run's pinned definition decides the account check (workflowEntitlement).
	if err := s.workflowEntitlement(ctx, site, room, &r.Definition); err != nil {
		blockers = append(blockers, "insights_or_account_unavailable")
	}
	required, err := s.workflowRequirements(ctx, site, room, *r, r.NodeID)
	if err != nil {
		return false, err
	}
	waitChanged := workflowReadinessObserve(r.Definition, r.NodeID, r.VisitID, required, &r.Readiness, now)
	blockers = append(blockers, required...)
	if len(blockers) > 0 {
		changed := waitChanged || r.Status != "blocked" || !slices.Equal(r.Blockers, blockers)
		if changed {
			workflowFreeze(r, now)
			r.Status = "blocked"
			r.Blockers = blockers
			r.Revision++
			r.ControlEpoch++
			workflowEvent(r, "blocked", "Guidance blocked: check required media, supervision and Insights.", now)
		}
		return changed, nil
	}
	if len(r.Blockers) > 0 {
		r.Blockers = []string{}
		r.Revision++
		workflowEvent(r, "requirements_restored", "Requirements restored. A permitted resume is still required.", now)
		return true, nil
	}
	return s.workflowParallelObserve(ctx, site, room, r, now)
}

// Projection copies all slices before redaction: a participant read cannot mutate
// persisted definitions. Host-only and role-only text never enters that response.
func workflowProjection(run callrules.WorkflowRun, seat seatRow, agent bool, now time.Time) callrules.WorkflowRun {
	return workflowProjectionFor(run, seat, agent, now, seat.Host)
}

func workflowProjectionFor(run callrules.WorkflowRun, seat seatRow, agent bool, now time.Time, isFacilitator bool) callrules.WorkflowRun {
	r := run
	// Report the pinned definition's effective age-check requirement. A run
	// pinned from the catalog, or from a version saved before the field existed,
	// stores none; the stored run is not rewritten.
	r.Definition = callrules.WithEffectiveAdultVerification(run.Definition)
	if run.Readiness != nil {
		wait := *run.Readiness
		r.Readiness = &wait
	}
	if !seat.Host {
		r.ResourceBindings = nil
		r.Definition.Resources = slices.Clone(run.Definition.Resources)
		for i := range r.Definition.Resources {
			r.Definition.Resources[i].Label = "Required source"
			r.Definition.Resources[i].Kind = ""
		}
		r.PreviousRunExit = nil
	}
	workflowParallelProjection(&r, run, seat, agent, now, isFacilitator)
	if run.Repeat != nil {
		frame := *run.Repeat
		r.Repeat = &frame
	}
	r.SeekableNodeIDs = []string{}
	r.Definition.Nodes = append([]callrules.WorkflowNode(nil), run.Definition.Nodes...)
	r.Events = []callrules.WorkflowEvent{}
	r.AllowedActions = []string{}
	r.ServerNow = now
	r.ElapsedSeconds = callrules.WorkflowElapsed(run, now)
	r.OvertimeSeconds = 0
	if r.DurationSeconds > 0 && r.ElapsedSeconds > r.DurationSeconds {
		r.OvertimeSeconds = r.ElapsedSeconds - r.DurationSeconds
	}
	permitted := func(visibility, role string) bool {
		return seat.Host || visibility == "all" || visibility == "role" && r.Bindings[role] == seat.ID
	}
	if !seat.Host {
		r.Definition.Instructions = ""
		r.Definition.Materials, r.Definition.Inputs, r.Definition.Outputs = nil, nil, nil
	}
	privateNodes := make(map[string]bool)
	r.FeaturedResourceIdentity = ""
	for i, n := range r.Definition.Nodes {
		if n.ID == r.NodeID && permitted(n.Visibility, n.RoleID) && r.Status == "running" {
			r.FeaturedResourceIdentity = workflowFeaturedResource(run, n, now)
		}
		if !permitted(n.Visibility, n.RoleID) {
			privateNodes[n.ID] = true
			r.Definition.Nodes[i].Instructions = ""
			r.Definition.Nodes[i].Label = "Private step"
			r.Definition.Nodes[i].Condition = nil
			r.Definition.Nodes[i].OnTimeout = ""
			if n.ID == r.NodeID && !isFacilitator {
				r.TurnTimerEndsAt = nil
			}
			if n.Readiness != nil {
				spec := *n.Readiness
				spec.Help = ""
				r.Definition.Nodes[i].Readiness = &spec
			}
		}
	}
	if len(privateNodes) > 0 {
		r.Definition.Edges = slices.Clone(run.Definition.Edges)
		for index, edge := range r.Definition.Edges {
			if privateNodes[edge.Source] || privateNodes[edge.Target] {
				r.Definition.Edges[index].Label = ""
			}
		}
	}
	for _, event := range run.Events {
		if permitted(event.Visibility, event.RoleID) {
			r.Events = append(r.Events, event)
		}
	}
	for _, event := range workflowParallelOvertimeEvents(run, now) {
		if permitted(event.Visibility, event.RoleID) {
			r.Events = append(r.Events, event)
		}
	}
	if r.OvertimeSeconds > 0 {
		n, _ := callrules.WorkflowNodeByID(run.Definition, r.NodeID)
		if permitted(n.Visibility, n.RoleID) {
			message := fmt.Sprintf("%d seconds over the advisory time. End turn when ready.", r.OvertimeSeconds)
			if n.OnTimeout == "end_turn_mute" {
				message = "The speaker’s time is up."
			}
			r.Events = append(r.Events, callrules.WorkflowEvent{ID: r.VisitID + "-overtime", At: run.AnchorAt, Type: "overtime", NodeID: r.NodeID, VisitID: r.VisitID, Message: message, Visibility: n.Visibility, RoleID: n.RoleID})
		}
	}
	if len(r.Events) > 256 {
		r.Events = r.Events[len(r.Events)-256:]
	}
	if workflowTerminal(&r) {
		if isFacilitator && (!agent || r.Hold != "human") {
			r.AllowedActions = []string{"start", "change"}
		}
		return r
	}
	if agent && r.Hold == "human" {
		return r
	}
	if isFacilitator {
		r.AllowedActions = []string{"pause", "cancel", "change", "extend"}
		if r.Status != "running" && workflowResourceResumeCheckable(r.Blockers) {
			r.AllowedActions = append(r.AllowedActions, "resume")
		}
		if !agent && r.Hold == "human" {
			r.AllowedActions = append(r.AllowedActions, "handoff")
		}
		if _, err := workflowFallbackTarget(&r, now); err == nil {
			r.AllowedActions = append(r.AllowedActions, "fallback")
		}
		if r.Status != "blocked" && workflowAckReady(&r) {
			node, _ := callrules.WorkflowNodeByID(run.Definition, r.NodeID)
			if node.Condition != nil && r.Parallel == nil && r.Status == "running" {
				r.AllowedActions = append(r.AllowedActions, "evaluate_condition")
			}
			if node.Condition == nil && node.Type != "effect" && (r.Parallel == nil || workflowParallelJoined(&r)) {
				r.AllowedActions = append(r.AllowedActions, "next")
				if r.Parallel == nil {
					r.AllowedActions = append(r.AllowedActions, "end_turn")
				}
			}
			if workflowCanPrepareMuteNode(node) && node.RoleID != "" && r.Bindings[node.RoleID] != "" && r.Status == "running" && (r.Effect == nil || r.Effect.Status == "completed" || r.Effect.Status == "cancelled") {
				if r.TurnTimerEndsAt != nil {
					r.AllowedActions = append(r.AllowedActions, "disarm_turn_timer")
				} else {
					r.AllowedActions = append(r.AllowedActions, "end_turn_mute")
					if node.OnTimeout == "end_turn_mute" && workflowTurnDeadline(&run).After(now) {
						r.AllowedActions = append(r.AllowedActions, "arm_turn_timer")
					}
				}
			}
			if len(r.History) > 0 {
				r.AllowedActions = append(r.AllowedActions, "seek")
			}
			if workflowPreviousNode(&r) != "" {
				r.AllowedActions = append(r.AllowedActions, "previous")
			}
		}
	}
	n, _ := callrules.WorkflowNodeByID(run.Definition, r.NodeID)
	bound := n.RoleID != "" && r.Bindings[n.RoleID] == seat.ID
	if (bound || isFacilitator && n.RoleID == "") && (n.Type == "acknowledgment" || n.Requirements.Acknowledgment) && !slices.Contains(r.AcknowledgedSeatIDs, seat.ID) {
		r.AllowedActions = append(r.AllowedActions, "ack")
	}
	if !isFacilitator && bound && n.Type == "turn" && r.Status == "running" && workflowAckReady(&r) {
		r.AllowedActions = append(r.AllowedActions, "end_turn")
	}
	if slices.Contains(r.AllowedActions, "seek") {
		for _, id := range workflowSeekableNodes(&r) {
			node, ok := callrules.WorkflowNodeByID(run.Definition, id)
			if ok && permitted(node.Visibility, node.RoleID) {
				r.SeekableNodeIDs = append(r.SeekableNodeIDs, id)
			}
		}
	}
	if r.Parallel != nil {
		r.AllowedActions = slices.DeleteFunc(r.AllowedActions, func(action string) bool {
			return action == "extend" || action == "ack" || action == "end_turn" || action == "end_turn_mute" || action == "arm_turn_timer" || action == "disarm_turn_timer"
		})
		if isFacilitator && !slices.Contains(r.AllowedActions, "resume") {
			for _, branch := range r.Parallel.Branches {
				if branch.Status == "blocked" && workflowResourceResumeCheckable(branch.Blockers) {
					r.AllowedActions = append(r.AllowedActions, "resume")
					break
				}
			}
		}
	}
	if node, _ := callrules.WorkflowNodeByID(r.Definition, r.NodeID); node.Type == "effect" {
		r.AllowedActions = slices.DeleteFunc(r.AllowedActions, func(action string) bool { return action == "extend" })
	}
	return r
}

// ReconcileWorkflows is called by the existing durable thirty-second calls pass.
// No browser or in-process timer owns a workflow clock. The bounded active-run
// projection excludes historical runs, libraries and bookings; its cursor advances
// after every completed page, including held runs and per-row errors. Every mutation
// is freshly read under its room gate. This is the first released workflow schema;
// pre-release fixtures without projections are replaced by normal native writes.
func (s *Service) ReconcileWorkflows(ctx context.Context) error {
	if s.lifecycle == nil {
		return fmt.Errorf("calls: workflow scanner is unavailable")
	}
	return s.lifecycle.workflows.run(ctx, s.store, "callsWorkflowStates", 200, func(row map[string]any) error {
		owner := memql.BareShortId(rowString(row, "ownerUserId"))
		siteAccount := memql.BareShortId(rowString(row, "accountId"))
		stateID := memql.BareShortId(rowString(row, "id"))
		if owner == "" || stateID == "" {
			return accountRefusal("workflow_state_unavailable")
		}
		v, err := s.store.workflowState(memql.ContextWithFreshRead(ctx), owner, siteAccount, stateID)
		if err != nil {
			return err
		}
		if v == nil || v.Kind != "run" || !workflowActive(v) {
			return nil
		}
		return s.workflowReconcileOne(ctx, owner, siteAccount, v)
	})
}
func (s *Service) workflowReconcileOne(ctx context.Context, owner, siteAccount string, v *workflowState) error {
	roomHint, err := s.store.roomByID(memql.ContextWithFreshRead(ctx), owner, siteAccount, v.Run.RoomID)
	if err != nil {
		return err
	}
	if roomHint == nil {
		return accountRefusal("workflow_room_unavailable")
	}
	if err := s.reconcilePresentation(ctx, *roomHint); err != nil {
		return err
	}
	if workflowTerminal(v.Run) {
		return nil
	}
	if err := s.workflowReconcileMute(ctx, owner, siteAccount, v.ID); err != nil {
		return err
	}
	release, err := s.gates(ctx, roomGate(v.Run.RoomID))
	if err != nil {
		return err
	}
	defer release()
	fresh := memql.ContextWithFreshRead(ctx)
	v, err = s.store.workflowState(fresh, owner, siteAccount, v.ID)
	if err != nil || v == nil || v.Run == nil {
		return err
	}
	room, err := s.store.roomByID(fresh, owner, siteAccount, v.Run.RoomID)
	if err != nil {
		return err
	}
	if room == nil {
		return accountRefusal("workflow_room_unavailable")
	}
	site := callrules.SiteRef{SiteID: v.SiteID, OwnerUserID: owner, AccountID: siteAccount}
	changed, err := s.workflowObserve(fresh, site, *room, v.Run, s.now())
	if err != nil {
		return err
	}
	if changed {
		return s.store.saveWorkflow(fresh, owner, siteAccount, v, s.now())
	}
	return nil
}
