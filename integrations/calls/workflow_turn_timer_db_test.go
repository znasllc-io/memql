package calls

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
)

func armTestTurn(t *testing.T, f muteFixture) (*callrules.WorkflowRun, callrules.WorkflowRequest) {
	t.Helper()
	require.Contains(t, f.run.AllowedActions, "arm_turn_timer")
	req := workflowCommand(f.run, "arm_turn_timer", "arm-speaker")
	result := workflowDo(t, f.cw, f.key, req)
	require.NotNil(t, result.Run.TurnTimerEndsAt)
	require.Contains(t, result.Run.AllowedActions, "disarm_turn_timer")
	require.Empty(t, f.cw.media.mutes())
	stateID := workflowStateID(f.cw.site, "run", f.start.Call.ID)
	t.Cleanup(func() { f.cw.svc.store.turnTimers.cancel(stateID) })
	return result.Run, req
}

func TestWorkflowTurnTimerSurvivesDroppedFacilitatorAndReplicaRace(t *testing.T) {
	f := workflowMuteTurnFixture(t, 60, true)
	if f.cw == nil {
		return
	}
	ctx := context.Background()
	_, err := f.cw.svc.Workflow(ctx, f.cw.ref, f.guest.Token, workflowCommand(f.run, "arm_turn_timer", "guest-timer"))
	require.ErrorIs(t, err, callrules.ErrForbidden)
	_, req := armTestTurn(t, f)
	initial := f.state(t)
	room, err := f.cw.svc.store.roomByID(ctx, f.cw.owner, "", f.start.Call.ID)
	require.NoError(t, err)
	host, err := f.cw.svc.store.seatByID(ctx, f.cw.owner, "", room.HostSeatID)
	require.NoError(t, err)
	now := f.cw.clock.Now()
	require.NoError(t, f.cw.svc.store.updateSeat(ctx, f.cw.owner, "", *host, map[string]any{"status": seatLeft, "leftAt": now, "absentSince": now}, memql.VersionTimeAfter(host.Version, now)))
	peer := allowanceReplica(t, f.cw)
	peer.commerce = func() CommerceConfig { return *f.config }
	peer.media = f.cw.svc.media
	f.cw.clock.Advance(59 * time.Second)
	require.NoError(t, peer.workflowReconcileMute(ctx, f.cw.owner, "", initial.ID))
	defer peer.store.turnTimers.cancel(initial.ID)
	require.Empty(t, f.cw.media.mutes())
	f.cw.clock.Advance(time.Second)
	var wg sync.WaitGroup
	errors := make(chan error, 2)
	for _, s := range []*Service{peer, f.cw.svc} {
		wg.Add(1)
		go func(s *Service) { defer wg.Done(); errors <- s.workflowReconcileMute(ctx, f.cw.owner, "", initial.ID) }(s)
	}
	wg.Wait()
	close(errors)
	for err := range errors {
		require.NoError(t, err)
	}
	v := f.state(t)
	require.Nil(t, v.Mute)
	require.Nil(t, v.Run.TurnTimerEndsAt)
	require.Equal(t, "finish", v.Run.NodeID)
	require.Equal(t, "completed", workflowMuteOperation(v, req, initial.Mute.SessionID).Effect.Status)
	require.Len(t, f.cw.media.mutes(), 1)
	require.Equal(t, initial.Mute.TargetIdentity, f.cw.media.mutes()[0].Identity)
	require.Equal(t, "mic-1", f.cw.media.mutes()[0].Track)
	require.NoError(t, peer.workflowReconcileMute(ctx, f.cw.owner, "", initial.ID))
	require.Len(t, f.cw.media.mutes(), 1)
}

func TestWorkflowTurnTimerCancelsChangedAuthorityOrMedia(t *testing.T) {
	for _, action := range []string{"disarm_turn_timer", "pause", "explicit-leave", "replacement-microphone", "expired"} {
		t.Run(action, func(t *testing.T) {
			f := workflowMuteTurnFixture(t, 60, true)
			if f.cw == nil {
				return
			}
			r, _ := armTestTurn(t, f)
			v := f.state(t)
			switch action {
			case "disarm_turn_timer", "pause":
				workflowDo(t, f.cw, f.key, workflowCommand(r, action, "stop-timer"))
			case "explicit-leave":
				require.NoError(t, f.cw.svc.Leave(context.Background(), *f.key.result.Session))
			case "replacement-microphone":
				replaced := person(v.Mute.TargetIdentity, MediaTrack{SID: "mic-2", Source: "microphone"})
				replaced.SID = v.Mute.ParticipantSID
				f.cw.media.setPresent(f.start.Call.ID, replaced)
			case "expired":
				f.cw.clock.Advance(65 * time.Second)
			}
			f.cw.clock.Advance(60 * time.Second)
			require.NoError(t, f.cw.svc.workflowReconcileMute(context.Background(), f.cw.owner, "", v.ID))
			require.Empty(t, f.cw.media.mutes())
			v = f.state(t)
			require.Nil(t, v.Mute)
			require.Nil(t, v.Run.TurnTimerEndsAt)
			require.Equal(t, "turn", v.Run.NodeID)
		})
	}
}

func TestWorkflowTurnTimerWakeupWithoutClient(t *testing.T) {
	f := workflowMuteTurnFixture(t, 3, true)
	if f.cw == nil {
		return
	}
	base, start := f.cw.clock.Now(), time.Now()
	f.cw.svc.now = func() time.Time { return base.Add(time.Since(start)) }
	armTestTurn(t, f)
	require.Eventually(t, func() bool { v := f.state(t); return v.Run.NodeID == "finish" }, 10*time.Second, 150*time.Millisecond)
	require.Len(t, f.cw.media.mutes(), 1)
	require.Equal(t, "mic-1", f.cw.media.mutes()[0].Track)
}

func TestWorkflowTurnTimerRevokesGuestAgentOnHostReclaimOrReviewerRevocation(t *testing.T) {
	for _, change := range []string{"host-reclaim", "reviewer-revoked", "admission-revoked", "no-change"} {
		t.Run(change, func(t *testing.T) {
			f := workflowMuteTurnFixture(t, 60, true)
			if f.cw == nil {
				return
			}
			ctx := context.Background()
			cleanupDelegationTestRows(t, f.cw)
			t.Cleanup(func() {
				_, _ = f.cw.db.NewDelete().TableExpr(`"MemoryNodes"`).Where("concept=?", agentAdmissionConcept).Where("payload->>'siteId'=?", siteConcept+":"+f.cw.site).Exec(ctx)
			})
			owner := accountRegister(t, f.cw, newSoftwareAuthenticator(t))
			commerceVerified(t, f.cw, owner)
			input := delegationTestRequest(f.cw)
			input.Scopes = []string{"read", "join", "control", "skills_read", "skills_control"}
			input.RoomIDs = []string{f.start.Call.ID}
			input.SkillVersions = []callrules.SkillVersionAuthority{{SkillID: f.run.DefinitionID, Version: 1}}
			token, _ := delegationTestGrant(t, f.cw, owner, input)
			pending := requestGuestAgent(t, f.cw, token, f.start, "timer-agent-request")
			roster, err := f.cw.svc.SessionCall(ctx, *f.key.result.Session)
			require.NoError(t, err)
			require.Len(t, roster.PendingAgents, 1)
			require.NoError(t, f.cw.svc.Host(ctx, *f.key.result.Session, callrules.HostActionRequest{Action: "agent_approve", RequestID: pending.RequestID, ReviewDigest: roster.PendingAgents[0].ReviewDigest}))
			_, err = f.cw.svc.Agent(ctx, f.cw.ref, token, callrules.AgentRequest{Action: "guest_join", GuestToken: f.start.Call.GuestToken, CallID: f.start.Call.ID, RequestID: pending.RequestID, IdempotencyKey: "timer-agent-admit", Acceptance: acceptedAgent(t, f.cw, token)})
			require.NoError(t, err)
			snap := workflowDo(t, f.cw, f.key, callrules.WorkflowRequest{Action: "snapshot"})
			var seat string
			for _, candidate := range snap.Facilitation.Candidates {
				if candidate.Kind == string(callrules.KindAgent) {
					seat = candidate.SeatID
				}
			}
			require.NotEmpty(t, seat)
			snap = workflowDo(t, f.cw, f.key, callrules.WorkflowRequest{Action: "assign_facilitator", FacilitatorSeatID: seat, IdempotencyKey: "timer-agent-assignment", ExpectedFacilitationRevision: snap.Facilitation.Revision})
			req := workflowCommand(snap.Run, "arm_turn_timer", "timer-agent-arm")
			_, err = f.cw.svc.Agent(ctx, f.cw.ref, token, callrules.AgentRequest{Action: "workflow", Workflow: &req})
			require.NoError(t, err)
			initial := f.state(t)
			require.NotNil(t, initial.Mute)
			require.NotEmpty(t, initial.Mute.ReviewerCredential)
			require.Equal(t, seat, initial.Mute.ActorSeatID)
			defer f.cw.svc.store.turnTimers.cancel(initial.ID)
			switch change {
			case "host-reclaim":
				newRole := workflowDo(t, f.cw, f.key, callrules.WorkflowRequest{Action: "reclaim_facilitator", ExpectedFacilitationRevision: snap.Facilitation.Revision, IdempotencyKey: "take-back-armed"})
				req = workflowCommand(newRole.Run, "arm_turn_timer", "stale-agent-tries-again")
				_, err = f.cw.svc.Agent(ctx, f.cw.ref, token, callrules.AgentRequest{Action: "workflow", Workflow: &req})
				require.Error(t, err)
			case "reviewer-revoked":
				cred, err := f.cw.svc.store.credentialByID(ctx, f.cw.owner, "", f.key.result.Credentials[0].ID)
				require.NoError(t, err)
				require.NoError(t, f.cw.svc.store.updateCredential(ctx, f.cw.owner, "", *cred, map[string]any{"revokedAt": versionStamp(f.cw.clock.Now())}, f.cw.clock.Now()))
			case "admission-revoked":
				j, err := f.cw.svc.store.agentAdmissions(ctx, f.cw.owner, "", f.start.Call.ID)
				require.NoError(t, err)
				j.find(pending.RequestID).Status = "denied"
				require.NoError(t, f.cw.svc.store.saveAgentAdmissions(ctx, f.cw.owner, "", j, f.cw.clock.Now()))
			}
			f.cw.clock.Advance(60 * time.Second)
			require.NoError(t, f.cw.svc.workflowReconcileMute(ctx, f.cw.owner, "", initial.ID))
			v := f.state(t)
			require.Nil(t, v.Mute)
			if change == "no-change" {
				require.Equal(t, "finish", v.Run.NodeID)
				require.Len(t, f.cw.media.mutes(), 1)
				require.Equal(t, "mic-1", f.cw.media.mutes()[0].Track)
			} else {
				require.Equal(t, "turn", v.Run.NodeID)
				require.Empty(t, f.cw.media.mutes())
			}
		})
	}
}
