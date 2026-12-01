package calls

import (
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
)

func TestWorkflowOneFacilitatorBeforeAndDuringSkill(t *testing.T) {
	cw, k, _, start := workflowFixture(t, "single-facilitator", true)
	if cw == nil {
		return
	}
	ctx := context.Background()
	_, guest, err := cw.join(start.Call.GuestToken, "Guide")
	require.NoError(t, err)
	g, _, err := cw.svc.session(ctx, cw.ref, guest.Token, cw.clock.Now())
	require.NoError(t, err)
	host := k.result.Session.Token
	do := func(token string, req callrules.WorkflowRequest) callrules.WorkflowResult {
		t.Helper()
		out, e := cw.svc.Workflow(ctx, cw.ref, token, req)
		require.NoError(t, e)
		return out
	}
	snap := func(token string) callrules.WorkflowResult {
		return do(token, callrules.WorkflowRequest{Action: "snapshot"})
	}
	before := snap(host)
	require.True(t, before.Facilitation.IsFacilitator)
	require.Equal(t, "Host", before.Facilitation.DisplayName)
	require.False(t, snap(guest.Token).Facilitation.CanAssign)
	assign := callrules.WorkflowRequest{Action: "assign_facilitator", FacilitatorSeatID: g.SeatID, IdempotencyKey: "to-guide"}
	_, err = cw.svc.Workflow(ctx, cw.ref, guest.Token, assign)
	require.Error(t, err)
	moved := do(host, assign)
	require.Nil(t, moved.Run)
	require.Equal(t, g.SeatID, moved.Facilitation.SeatID)
	require.False(t, moved.Facilitation.IsFacilitator)
	replay := do(host, assign)
	require.Equal(t, moved.Facilitation.Revision, replay.Facilitation.Revision)
	options := do(guest.Token, callrules.WorkflowRequest{Action: "facilitator_options"})
	require.True(t, options.Facilitation.IsFacilitator)
	require.Greater(t, len(options.Catalog), 10)
	require.Len(t, options.Facilitation.Participants, 2)
	require.Empty(t, options.Catalog[0].Nodes)
	activate := callrules.WorkflowRequest{Action: "start", SkillID: "working-session", Version: 1, IdempotencyKey: "begin"}
	_, err = cw.svc.Workflow(ctx, cw.ref, host, activate)
	require.Error(t, err)
	active := do(guest.Token, activate)
	require.Contains(t, active.Run.AllowedActions, "pause")
	require.Equal(t, g.SeatID, active.Run.Bindings["facilitator"])
	require.NotContains(t, snap(host).Run.AllowedActions, "pause")
	pause := workflowCommand(active.Run, "pause", "old-facilitator-pause")
	reclaim := callrules.WorkflowRequest{Action: "reclaim_facilitator", IdempotencyKey: "back", ExpectedFacilitationRevision: moved.Facilitation.Revision}
	restored := do(host, reclaim)
	require.True(t, restored.Facilitation.IsFacilitator)
	require.Equal(t, before.Facilitation.SeatID, restored.Run.Bindings["facilitator"])
	require.Greater(t, restored.Run.ControlEpoch, active.Run.ControlEpoch)
	require.Contains(t, restored.Run.AllowedActions, "pause")
	_, err = cw.svc.Workflow(ctx, cw.ref, guest.Token, pause)
	require.Error(t, err)
	_, err = cw.svc.Workflow(ctx, cw.ref, guest.Token, workflowCommand(restored.Run, "pause", "fresh-but-former"))
	require.Error(t, err)
	require.False(t, snap(guest.Token).Facilitation.IsFacilitator)
	assign.IdempotencyKey = "outdated-assignment"
	_, err = cw.svc.Workflow(ctx, cw.ref, host, assign)
	require.ErrorContains(t, err, "workflow_facilitation_conflict")
	require.Equal(t, "paused", do(host, workflowCommand(restored.Run, "pause", "host-pause")).Run.Status)
}

func TestWorkflowDelegatedGuestCanSetAndClearPresenter(t *testing.T) {
	f := newPresentationFixture(t, "delegated-presenter")
	if f.cw == nil {
		return
	}
	ctx := context.Background()
	assigned := workflowDo(t, f.cw, f.key, callrules.WorkflowRequest{
		Action: "assign_facilitator", FacilitatorSeatID: f.guest.SeatID, IdempotencyKey: "delegate-stage",
	})
	require.False(t, assigned.Presentation.CanControl)
	request := f.request(t, "presentation_set", "guest-presents", f.guest.SeatID)
	request.Presentation.Audience = &callrules.PublicationPermissions{Microphone: true, Camera: true, ScreenShare: true}
	_, err := f.cw.svc.Workflow(ctx, f.cw.ref, f.key.result.Session.Token, request)
	require.ErrorIs(t, err, callrules.ErrForbidden)
	applied, err := f.cw.svc.Workflow(ctx, f.cw.ref, f.guest.Token, request)
	require.NoError(t, err)
	require.True(t, applied.Presentation.Active)
	require.True(t, applied.Presentation.CanControl)
	require.Equal(t, f.guest.SeatID, applied.Presentation.PresenterSeatID)
	require.Equal(t, "applied", applied.Presentation.Enforcement)
	require.True(t, f.present(t, f.start.Join.Identity), "unrestricted audience retains its original connection")
	require.True(t, f.present(t, f.guestJoin.Identity))
	clear := f.request(t, "presentation_clear", "guest-clears-stage", "")
	cleared, err := f.cw.svc.Workflow(ctx, f.cw.ref, f.guest.Token, clear)
	require.NoError(t, err)
	require.False(t, cleared.Presentation.Active)
	reclaimed := workflowDo(t, f.cw, f.key, callrules.WorkflowRequest{
		Action: "reclaim_facilitator", ExpectedFacilitationRevision: assigned.Facilitation.Revision, IdempotencyKey: "reclaim-stage",
	})
	require.True(t, reclaimed.Presentation.CanControl)
	_, err = f.cw.svc.Workflow(ctx, f.cw.ref, f.guest.Token, f.request(t, "presentation_set", "former-facilitator", f.guest.SeatID))
	require.ErrorIs(t, err, callrules.ErrForbidden)
}

func TestWorkflowPresenterChangeReplaysAfterPostcommitGateBusy(t *testing.T) {
	f := newPresentationFixture(t, "presenter-replay-busy")
	if f.cw == nil {
		return
	}
	ctx := context.Background()
	assigned := workflowDo(t, f.cw, f.key, callrules.WorkflowRequest{
		Action: "assign_facilitator", FacilitatorSeatID: f.guest.SeatID, IdempotencyKey: "assign-before-busy",
	})
	request := f.request(t, "presentation_set", "present-despite-reconnect", f.guest.SeatID)
	svc := f.cw.svc

	// The first phase records the policy and operation together. Hold the real room
	// lock on a separate connection before the second phase can confirm enforcement.
	pool := svc.gateDB
	defer func() { svc.gateDB = pool }()
	gates := 0
	var release func()
	svc.gateDB = func() *sql.DB {
		gates++
		if gates == 2 {
			var err error
			release, err = memql.AcquireWriteGates(ctx, pool(), roomGate(f.start.Call.ID))
			require.NoError(t, err)
			t.Cleanup(release)
		}
		return pool()
	}
	_, err := svc.Workflow(ctx, f.cw.ref, f.guest.Token, request)
	require.ErrorIs(t, err, memql.ErrWriteGateBusy)
	svc.gateDB = pool
	require.NotNil(t, release)
	release()

	stateID := workflowStateID(f.cw.site, "run", f.start.Call.ID)
	state, err := svc.store.workflowState(memql.ContextWithFreshRead(ctx), f.cw.owner, "", stateID)
	require.NoError(t, err)
	require.NotNil(t, state)
	require.True(t, state.Presentation.Pending)
	require.Equal(t, request.ExpectedRevision+1, state.Run.Revision)
	revision := state.Presentation.Revision
	operations := len(state.Operations)

	receipt, err := svc.Workflow(ctx, f.cw.ref, f.guest.Token, request)
	require.NoError(t, err)
	require.Equal(t, revision, receipt.Presentation.Revision)
	require.Equal(t, "applied", receipt.Presentation.Enforcement)
	require.Equal(t, f.guest.SeatID, receipt.Presentation.PresenterSeatID)
	require.False(t, f.present(t, f.start.Join.Identity), "the audience's old unrestricted connection was removed")
	state, err = svc.store.workflowState(memql.ContextWithFreshRead(ctx), f.cw.owner, "", stateID)
	require.NoError(t, err)
	require.Len(t, state.Operations, operations)
	require.Equal(t, request.ExpectedRevision+1, state.Run.Revision)

	workflowDo(t, f.cw, f.key, callrules.WorkflowRequest{
		Action: "reclaim_facilitator", ExpectedFacilitationRevision: assigned.Facilitation.Revision, IdempotencyKey: "reclaim-after-busy",
	})
	_, err = svc.Workflow(ctx, f.cw.ref, f.guest.Token, request)
	require.ErrorIs(t, err, callrules.ErrForbidden, "even a recorded request must recheck the current facilitator")
}

func TestWorkflowHostDelegatesToVersionPinnedGuestAgent(t *testing.T) {
	cw, host, _, start := workflowFixture(t, "guest-agent-facilitator", true)
	if cw == nil {
		return
	}
	ctx := context.Background()
	cleanupDelegationTestRows(t, cw)
	t.Cleanup(func() {
		_, _ = cw.db.NewDelete().TableExpr(`"MemoryNodes"`).Where("concept=?", agentAdmissionConcept).Where("payload->>'siteId'=?", siteConcept+":"+cw.site).Exec(ctx)
	})
	owner := accountRegister(t, cw, newSoftwareAuthenticator(t))
	commerceVerified(t, cw, owner)
	input := delegationTestRequest(cw)
	input.Scopes = []string{"read", "join", "skills_read", "skills_control"}
	input.RoomIDs = []string{start.Call.ID}
	input.SkillVersions = []callrules.SkillVersionAuthority{{SkillID: "working-session", Version: 1}}
	token, grantID := delegationTestGrant(t, cw, owner, input)
	pending := requestGuestAgent(t, cw, token, start, "facilitator-request")
	hostView, err := cw.svc.SessionCall(ctx, *host.result.Session)
	require.NoError(t, err)
	require.Len(t, hostView.PendingAgents, 1)
	require.NoError(t, cw.svc.Host(ctx, *host.result.Session, callrules.HostActionRequest{Action: "agent_approve", RequestID: pending.RequestID, ReviewDigest: hostView.PendingAgents[0].ReviewDigest}))
	_, err = cw.svc.Agent(ctx, cw.ref, token, callrules.AgentRequest{Action: "guest_join", GuestToken: start.Call.GuestToken, CallID: start.Call.ID, RequestID: pending.RequestID, IdempotencyKey: "facilitator-admit", Acceptance: acceptedAgent(t, cw, token)})
	require.NoError(t, err)
	act := func(req callrules.WorkflowRequest) (any, error) {
		return cw.svc.Agent(ctx, cw.ref, token, callrules.AgentRequest{Action: "workflow", Workflow: &req})
	}
	focus := workflowDo(t, cw, host, callrules.WorkflowRequest{Action: "snapshot"})
	require.Len(t, focus.Facilitation.Candidates, 1)
	candidate := focus.Facilitation.Candidates[0]
	require.Equal(t, string(callrules.KindAgent), candidate.Kind)
	activate := callrules.WorkflowRequest{Action: "start", SkillID: "working-session", Version: 1, IdempotencyKey: "agent-start"}
	_, err = act(activate)
	require.Error(t, err)
	assigned := workflowDo(t, cw, host, callrules.WorkflowRequest{Action: "assign_facilitator", FacilitatorSeatID: candidate.SeatID, IdempotencyKey: "choose-agent"})
	options, err := act(callrules.WorkflowRequest{Action: "facilitator_options"})
	require.NoError(t, err)
	require.Len(t, options.(callrules.WorkflowResult).Catalog, 1)
	r, err := act(activate)
	require.NoError(t, err)
	run := r.(callrules.WorkflowResult).Run
	require.Equal(t, candidate.SeatID, run.Bindings["facilitator"])
	change := workflowCommand(run, "change", "unapproved-skill")
	change.SkillID = "interview"
	change.Version = 1
	_, err = act(change)
	require.ErrorContains(t, err, "delegation_skill_version")
	_, err = act(workflowCommand(run, "end_turn_mute", "no-media-control"))
	require.ErrorContains(t, err, "delegation_scope")
	reclaimed := workflowDo(t, cw, host, callrules.WorkflowRequest{Action: "reclaim_facilitator", ExpectedFacilitationRevision: assigned.Facilitation.Revision, IdempotencyKey: "human-reclaim"})
	require.True(t, reclaimed.Facilitation.IsFacilitator)
	_, err = act(workflowCommand(reclaimed.Run, "pause", "no-longer-facilitator"))
	require.Error(t, err)
	again := workflowDo(t, cw, host, callrules.WorkflowRequest{Action: "assign_facilitator", FacilitatorSeatID: candidate.SeatID, ExpectedFacilitationRevision: reclaimed.Facilitation.Revision, IdempotencyKey: "delegate-again"})
	_, err = cw.svc.Delegation(ctx, cw.ref, owner.result.Session.Token, &callrules.DelegationRequest{Action: "revoke", GrantID: grantID})
	require.NoError(t, err)
	recovered := workflowDo(t, cw, host, callrules.WorkflowRequest{Action: "snapshot"})
	require.True(t, recovered.Facilitation.IsFacilitator)
	require.Empty(t, recovered.Facilitation.Candidates)
	require.Greater(t, recovered.Facilitation.Revision, again.Facilitation.Revision)
}

func TestWorkflowMultipleHostSeatsHaveOneFacilitator(t *testing.T) {
	now := time.Unix(100, 0).UTC()
	room := roomRow{ID: "call", HostSeatID: "opening-host"}
	opener := seatRow{ID: "opening-host", RoomID: "call", Kind: "person", Identity: "one", JoinedAt: now, Status: seatInCall, Host: true}
	cohost := seatRow{ID: "other-host", RoomID: "call", Kind: "person", Identity: "two", JoinedAt: now, Status: seatInCall, Host: true}
	require.True(t, workflowFacilitates(nil, room, opener))
	require.False(t, workflowFacilitates(nil, room, cohost))
	state := &workflowState{Kind: "run"}
	workflowSetFacilitator(state, room, &cohost, now)
	require.False(t, workflowFacilitates(state, room, opener))
	require.True(t, workflowFacilitates(state, room, cohost))
	reentered := cohost
	reentered.JoinedAt = now.Add(time.Minute)
	require.False(t, workflowFacilitates(state, room, reentered))
	workflowSetFacilitator(state, room, nil, now)
	require.True(t, workflowFacilitates(state, room, opener))
	require.False(t, workflowFacilitates(state, room, cohost))
}

func TestWorkflowDecisionProjectionKeepsPrivatePredicatesAndTimeoutsOffGuestMap(t *testing.T) {
	now := time.Now()
	d := callrules.WorkflowDefinition{Nodes: []callrules.WorkflowNode{
		{ID: "check", Type: "condition", Visibility: "host", Condition: &callrules.WorkflowConditionSpec{Test: "screen_shared", YesNodeID: "speak", NoNodeID: "done"}},
		{ID: "speak", Type: "turn", RoleID: "speaker", Visibility: "role", OnTimeout: "end_turn_mute"},
		{ID: "done", Type: "finish", Visibility: "all"},
	}, Edges: []callrules.WorkflowEdge{{Source: "check", Target: "speak", Label: "Yes"}, {Source: "check", Target: "done", Label: "No"}}}
	run := callrules.WorkflowRun{Definition: d, NodeID: "check", Bindings: map[string]string{"speaker": "speaker-seat"}, Status: "running", Events: []callrules.WorkflowEvent{}}
	guest := workflowProjectionFor(run, seatRow{ID: "other"}, false, now, false)
	require.Nil(t, guest.Definition.Nodes[0].Condition)
	require.Empty(t, guest.Definition.Edges[0].Label)
	require.Empty(t, guest.Definition.Nodes[1].OnTimeout)
	delegate := workflowProjectionFor(run, seatRow{ID: "speaker-seat"}, false, now, true)
	require.Contains(t, delegate.AllowedActions, "evaluate_condition")
	require.Nil(t, delegate.Definition.Nodes[0].Condition)
	require.Equal(t, "end_turn_mute", delegate.Definition.Nodes[1].OnTimeout)
	require.NotNil(t, run.Definition.Nodes[0].Condition)
}

func TestWorkflowCompetingAssignmentsChooseOneFacilitator(t *testing.T) {
	cw, host, config, call := workflowFixture(t, "competing-facilitators", true)
	if cw == nil {
		return
	}
	ctx := context.Background()
	_, first, e := cw.join(call.Call.GuestToken, "First guide")
	require.NoError(t, e)
	_, second, e := cw.join(call.Call.GuestToken, "Second guide")
	require.NoError(t, e)
	peer := allowanceReplica(t, cw)
	peer.commerce = func() CommerceConfig { return *config }
	errs := make(chan error, 2)
	start := make(chan struct{})
	for i, svc := range []*Service{cw.svc, peer} {
		target := []callrules.Session{first, second}[i]
		go func() {
			<-start
			_, err := svc.Workflow(ctx, cw.ref, host.result.Session.Token, callrules.WorkflowRequest{Action: "assign_facilitator", FacilitatorSeatID: target.SeatID, IdempotencyKey: "assign-" + target.SeatID})
			errs <- err
		}()
	}
	close(start)
	wins := 0
	for range 2 {
		if err := <-errs; err != nil {
			require.ErrorContains(t, err, "workflow_facilitation_conflict")
		} else {
			wins++
		}
	}
	require.Equal(t, 1, wins)
	views := []callrules.Session{*host.result.Session, first, second}
	controllers := 0
	selected := ""
	for _, session := range views {
		out, err := peer.Workflow(ctx, cw.ref, session.Token, callrules.WorkflowRequest{Action: "snapshot"})
		require.NoError(t, err)
		if selected == "" {
			selected = out.Facilitation.SeatID
		}
		require.Equal(t, selected, out.Facilitation.SeatID)
		require.EqualValues(t, 1, out.Facilitation.Revision)
		if out.Facilitation.IsFacilitator {
			controllers++
			require.Equal(t, selected, session.SeatID)
		}
	}
	require.Equal(t, 1, controllers)
}
