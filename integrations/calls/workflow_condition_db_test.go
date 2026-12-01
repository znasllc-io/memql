package calls

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"
	callrules "github.com/znasllc-io/memql/component/calls"
)

func TestObservedDecisionUsesCurrentPresenterPublicationAndRefusesUnreadableInventory(t *testing.T) {
	for _, test := range []string{"screen_shared", "camera_published"} {
		t.Run(test, func(t *testing.T) {
			f := workflowMuteFixture(t)
			if f.cw == nil {
				return
			}
			ctx := context.Background()
			d, err := f.cw.svc.workflowDefinition(ctx, f.cw.ref, f.key.result.Account.KeyID, callrules.WorkflowRequest{SkillID: "screen-share-check", Version: 1})
			require.NoError(t, err)
			d.ID = "decision-fixture"
			d.Version = 0
			d.Revision = 0
			d.Status = ""
			d.Nodes[1].Condition.Test = test
			workflowDo(t, f.cw, f.key, callrules.WorkflowRequest{Action: "publish", Definition: &d, IdempotencyKey: "publish-decision"})
			req := workflowCommand(f.run, "change", "begin-decision")
			req.SkillID = d.ID
			req.Version = 1
			req.Bindings = map[string]string{"presenter": f.guest.SeatID}
			r := workflowDo(t, f.cw, f.key, req).Run
			r = workflowDo(t, f.cw, f.key, workflowCommand(r, "next", "reach-check")).Run
			require.Contains(t, r.AllowedActions, "evaluate_condition")
			require.NotContains(t, r.AllowedActions, "next")
			choice := workflowCommand(r, "next", "manual-route")
			choice.NodeID = "walkthrough"
			_, err = f.cw.svc.Workflow(ctx, f.cw.ref, f.key.result.Session.Token, choice)
			require.ErrorContains(t, err, "workflow_observation_required")
			req = workflowCommand(r, "evaluate_condition", "read-check")
			choice = req
			choice.NodeID = "walkthrough"
			_, err = f.cw.svc.Workflow(ctx, f.cw.ref, f.key.result.Session.Token, choice)
			require.ErrorIs(t, err, callrules.ErrInvalid)
			_, err = f.cw.svc.Workflow(ctx, f.cw.ref, f.guest.Token, req)
			require.ErrorIs(t, err, callrules.ErrForbidden)
			f.cw.svc.media = f.backend(nil, func(context.Context, string) ([]MediaParticipant, error) {
				return nil, errors.New("temporarily unavailable")
			})
			_, err = f.cw.svc.Workflow(ctx, f.cw.ref, f.key.result.Session.Token, req)
			require.ErrorContains(t, err, "workflow_media_unavailable")
			require.Equal(t, r.Revision, f.state(t).Run.Revision)
			f.cw.svc.media = f.backend(nil, nil)
			source := "camera"
			if test == "screen_shared" {
				source = "screen_share"
			}
			guest, err := f.cw.svc.store.seatByID(ctx, f.cw.owner, "", f.guest.SeatID)
			require.NoError(t, err)
			yesTrack := MediaTrack{SID: "video-1", Source: source}
			other := person(f.start.Join.Identity, yesTrack)
			unknown := person("unadmitted-camera", yesTrack)
			muted := person(guest.Identity, MediaTrack{SID: "muted", Source: source, Muted: true})
			f.cw.media.setPresent(f.start.Call.ID, unknown, other, muted)
			no := workflowDo(t, f.cw, f.key, req).Run
			require.Equal(t, "outline", no.NodeID)
			back := workflowCommand(no, "previous", "revisit-decision")
			r = workflowDo(t, f.cw, f.key, back).Run
			require.Equal(t, "check", r.NodeID)
			f.cw.media.setPresent(f.start.Call.ID, person(guest.Identity, yesTrack))
			yesReq := workflowCommand(r, "evaluate_condition", "observed-share")
			yes := workflowDo(t, f.cw, f.key, yesReq).Run
			require.Equal(t, "walkthrough", yes.NodeID)
			f.cw.media.setPresent(f.start.Call.ID)
			replay := workflowDo(t, f.cw, f.key, yesReq).Run
			require.Equal(t, yes.Revision, replay.Revision)
			require.Equal(t, "walkthrough", replay.NodeID)
			require.Empty(t, f.cw.media.mutes())
		})
	}
}
