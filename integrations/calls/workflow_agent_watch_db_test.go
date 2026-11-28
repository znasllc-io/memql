package calls

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
	callrules "github.com/znasllc-io/memql/component/calls"
)

func TestAgentFacilitatesWildlifeWatchWithOwnersNamedCamera(t *testing.T) {
	cw, owner, meeting, provider := workflowResourceFixture(t, "agent-watch-camera")
	if cw == nil {
		return
	}
	ctx := context.Background()
	cleanupDelegationTestRows(t, cw)
	t.Cleanup(func() {
		_, _ = cw.db.NewDelete().TableExpr(`"MemoryNodes"`).Where("concept = ?", agentAdmissionConcept).
			Where("payload->>'siteId' = ?", siteConcept+":"+cw.site).Exec(ctx)
	})
	register := func(label, key string) callrules.ResourceInfo {
		spec := resourceTestSpec()
		spec.Kind, spec.Label = "camera", label
		out, err := cw.svc.Resource(ctx, cw.ref, owner.result.Session.Token, callrules.ResourceRequest{Action: "register", RequestID: key, Resource: &spec})
		require.NoError(t, err)
		for _, resource := range out.Resources {
			if resource.Label == label {
				return resource
			}
		}
		t.Fatal("registered camera missing")
		return callrules.ResourceInfo{}
	}
	camera := register("Owner's nest camera", "register-nest-camera")
	other := register("Owner's second camera", "register-other-camera")
	grant := delegationTestRequest(cw)
	grant.Scopes = []string{"read", "join", "skills_read", "skills_control", "resources_read"}
	grant.RoomIDs = []string{meeting.Call.ID}
	grant.SkillVersions = []callrules.SkillVersionAuthority{{SkillID: "wildlife-watch", Version: 1}}
	grant.ResourceIDs = []string{camera.ID}
	credential, _ := delegationTestGrant(t, cw, owner, grant)
	pending := requestGuestAgent(t, cw, credential, meeting, "request-watch-admission")
	hostView, err := cw.svc.SessionCall(ctx, *owner.result.Session)
	require.NoError(t, err)
	require.Len(t, hostView.PendingAgents, 1)
	require.NoError(t, cw.svc.Host(ctx, *owner.result.Session, callrules.HostActionRequest{Action: "agent_approve", RequestID: pending.RequestID, ReviewDigest: hostView.PendingAgents[0].ReviewDigest}))
	_, err = cw.svc.Agent(ctx, cw.ref, credential, callrules.AgentRequest{Action: "guest_join", GuestToken: meeting.Call.GuestToken, CallID: meeting.Call.ID, RequestID: pending.RequestID, IdempotencyKey: "admit-watch-agent", Acceptance: acceptedAgent(t, cw, credential)})
	require.NoError(t, err)
	focus := workflowDo(t, cw, owner, callrules.WorkflowRequest{Action: "snapshot"}).Facilitation
	require.Len(t, focus.Candidates, 1)
	require.Equal(t, "agent", focus.Candidates[0].Kind)
	workflowDo(t, cw, owner, callrules.WorkflowRequest{Action: "assign_facilitator", FacilitatorSeatID: focus.Candidates[0].SeatID, ExpectedFacilitationRevision: focus.Revision, IdempotencyKey: "delegate-watch-guidance"})
	agent := func(request callrules.WorkflowRequest) (callrules.WorkflowResult, error) {
		out, err := cw.svc.Agent(ctx, cw.ref, credential, callrules.AgentRequest{Action: "workflow", Workflow: &request})
		if err != nil {
			return callrules.WorkflowResult{}, err
		}
		return out.(callrules.WorkflowResult), nil
	}
	start := func(source callrules.ResourceInfo, key string) callrules.WorkflowRequest {
		return callrules.WorkflowRequest{Action: "start", SkillID: "wildlife-watch", Version: 1, IdempotencyKey: key,
			ResourceBindings: map[string]callrules.WorkflowResourceRef{"camera": {ResourceID: source.ID, Revision: source.Revision}}}
	}
	_, err = agent(start(other, "deny-second-camera"))
	require.ErrorContains(t, err, "delegation_resource_scope")
	current, err := agent(start(camera, "start-nest-watch"))
	require.NoError(t, err)
	require.Equal(t, "welcome", current.Run.NodeID)
	require.Equal(t, "wildlife-watch", current.Run.DefinitionID)
	require.Equal(t, 1, current.Run.DefinitionVersion)
	require.Zero(t, provider.created, "starting guidance must not create an ingress")
	joined, viewer, err := cw.join(meeting.Call.GuestToken, "Viewer")
	require.NoError(t, err)
	require.True(t, joined.JoinMuted)
	snapshot := func() callrules.WorkflowResult {
		out, err := cw.svc.Workflow(ctx, cw.ref, viewer.Token, callrules.WorkflowRequest{Action: "snapshot"})
		require.NoError(t, err)
		require.NotNil(t, out.Run)
		return out
	}
	require.Empty(t, snapshot().Run.FeaturedResourceIdentity)
	pub := workflowResourcePublish(t, cw, owner, meeting.Call.ID, camera, "owner-starts-camera")
	cw.media.setPresent(meeting.Call.ID, MediaParticipant{Identity: pub.Identity, SID: "camera-ingress", Tracks: []MediaTrack{{SID: "public-camera-video", Source: "camera"}}})
	require.Empty(t, snapshot().Run.FeaturedResourceIdentity, "a published source is featured only at a step that requests it")
	current, err = agent(workflowCommand(current.Run, "next", "enter-watch-step"))
	require.NoError(t, err)
	require.Equal(t, "watch", current.Run.NodeID)
	public := snapshot()
	require.Equal(t, "running", public.Run.Status)
	require.Equal(t, pub.Identity, public.Run.FeaturedResourceIdentity)
	require.Empty(t, public.Run.ResourceBindings)
	require.Empty(t, public.ResourceOptions)
	serialized, err := json.Marshal(public)
	require.NoError(t, err)
	for _, private := range []string{camera.ID, other.ID, camera.Label, other.Label, pub.LeaseID, pub.StreamKey} {
		require.NotEmpty(t, private)
		require.NotContains(t, string(serialized), private)
	}
	require.Equal(t, 1, provider.created, "only the owner's explicit resource start creates an ingress")
	cw.media.setPresent(meeting.Call.ID)
	offline := snapshot()
	require.Empty(t, offline.Run.FeaturedResourceIdentity, "a viewer must not feature an inactive feed")
	require.Equal(t, 1, provider.created, "an offline source must not be restarted by guidance")
}
