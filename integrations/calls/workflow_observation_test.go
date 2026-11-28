package calls

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	callrules "github.com/znasllc-io/memql/component/calls"
)

func TestWorkflowObservationProjectsOnlyVisiblePinnedVideo(t *testing.T) {
	now := time.Now().UTC()
	expiry := now.Add(time.Hour)
	catalog, err := workflowCatalog()
	require.NoError(t, err)
	var def callrules.WorkflowDefinition
	for _, d := range catalog {
		if d.ID == "wildlife-watch" {
			def = d
			break
		}
	}
	require.True(t, def.AudienceJoinsMuted)
	var step callrules.WorkflowNode
	for _, n := range def.Nodes {
		if len(n.Requirements.ResourceIDs) > 0 {
			step = n
			break
		}
	}
	require.NotEmpty(t, step.ID)
	slot := step.Requirements.ResourceIDs[0]
	r := callrules.WorkflowRun{ID: "watch", Definition: def, Status: "running", NodeID: step.ID, ResourceBindings: map[string]callrules.WorkflowResourceBinding{slot: {WorkflowResourceRef: callrules.WorkflowResourceRef{ResourceID: "host-only", Revision: 2}, LeaseID: "not-public", Identity: "live-camera", ExpiresAt: &expiry}}}
	guest := seatRow{ID: "viewer"}
	visible := workflowProjection(r, guest, false, now)
	require.Equal(t, "live-camera", visible.FeaturedResourceIdentity)
	require.Nil(t, visible.ResourceBindings)
	require.Empty(t, workflowProjection(r, guest, false, expiry).FeaturedResourceIdentity)
	r.Status = "paused"
	require.Empty(t, workflowProjection(r, guest, false, now).FeaturedResourceIdentity)
	r.Status = "running"
	for i, n := range r.Definition.Nodes {
		if n.ID == step.ID {
			r.Definition.Nodes[i].Visibility = "host"
		}
	}
	for i, e := range r.Definition.Edges {
		if e.Source == step.ID || e.Target == step.ID {
			r.Definition.Edges[i].Label = "Host decision"
		}
	}
	private := workflowProjection(r, guest, false, now)
	require.Empty(t, private.FeaturedResourceIdentity)
	host := workflowProjection(r, seatRow{ID: "host", Host: true}, false, now)
	require.Equal(t, "live-camera", host.FeaturedResourceIdentity)
	for i, e := range private.Definition.Edges {
		if e.Source == step.ID || e.Target == step.ID {
			require.Empty(t, e.Label)
			require.Equal(t, "Host decision", host.Definition.Edges[i].Label)
		}
	}
}

func TestWorkflowObservationQuietAdmissionBeforeAndDuringScheduledSkill(t *testing.T) {
	cw, k, _, initial := workflowFixture(t, "quiet-admission", true)
	if cw == nil {
		return
	}
	ctx := context.Background()
	require.False(t, initial.Join.JoinMuted)
	normal, _, err := cw.join(initial.Call.GuestToken, "Normal guest")
	require.NoError(t, err)
	require.False(t, normal.JoinMuted)
	require.NoError(t, cw.svc.Host(ctx, *k.result.Session, callrules.HostActionRequest{Action: callrules.HostEnd}))
	quote, err := cw.svc.Account(ctx, cw.ref, k.result.Session.Token, &callrules.AccountRequest{Action: "quote_call", AccountID: k.result.Account.KeyID, ParticipantLimit: 6, DurationMinutes: 10, Insights: true})
	require.NoError(t, err)
	b, err := cw.svc.Schedule(ctx, *k.result.Session, callrules.ScheduleRequest{Start: cw.clock.Now().Add(10 * time.Minute), Minutes: 10, QuoteID: quote.Quote.QuoteID, IdempotencyKey: "schedule-quiet-skill"})
	require.NoError(t, err)
	workflowDo(t, cw, k, callrules.WorkflowRequest{Action: "bind_booking", BookingID: b.ID, SkillID: "quiet-coworking", Version: 1, IdempotencyKey: "quiet-booking"})
	cw.clock.Advance(10 * time.Minute)
	host, _, err := cw.svc.Join(ctx, cw.ref, k.result.Session, callrules.JoinBody{HostToken: b.HostToken, Name: "Scheduled host", Confirm: confirmed})
	require.NoError(t, err)
	require.False(t, host.JoinMuted)
	require.NoError(t, cw.svc.Host(ctx, *k.result.Session, callrules.HostActionRequest{Action: callrules.HostUnlock}))
	first, _, err := cw.join(b.GuestToken, "Early viewer")
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, first.Outcome, first.Reason)
	require.True(t, first.JoinMuted)
	workflowDo(t, cw, k, callrules.WorkflowRequest{Action: "start", SkillID: "quiet-coworking", Version: 1, IdempotencyKey: "quiet-start"})
	late, _, err := cw.join(b.GuestToken, "Late viewer")
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, late.Outcome, late.Reason)
	require.True(t, late.JoinMuted)
}
