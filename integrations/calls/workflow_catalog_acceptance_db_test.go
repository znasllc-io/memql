package calls

import (
	"context"
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	callrules "github.com/znasllc-io/memql/component/calls"
)

// Drive published templates through the same persisted requests and per-seat read
// projections as the player. Only the SFU track inventory and ingress are simulated.
func TestWorkflowCatalogDatabaseFacilitatorAndParticipant(t *testing.T) {
	definitions, err := workflowCatalog()
	require.NoError(t, err)
	require.NotEmpty(t, definitions)
	for _, definition := range definitions {
		d := definition
		t.Run(fmt.Sprintf("%s/v%d", d.ID, d.Version), func(t *testing.T) {
			cw, key, start, _ := workflowResourceFixture(t, "catalog-"+d.ID)
			if cw == nil {
				return
			}
			ctx := context.Background()
			host, err := cw.svc.hostOf(ctx, *key.result.Session)
			require.NoError(t, err)
			firstJoin, first, err := cw.join(start.Call.GuestToken, "First participant")
			require.NoError(t, err)
			secondJoin, second, err := cw.join(start.Call.GuestToken, "Second participant")
			require.NoError(t, err)
			sessions := []callrules.Session{*key.result.Session, first, second}
			media := []MediaParticipant{}
			for i, id := range []string{start.Join.Identity, firstJoin.Identity, secondJoin.Identity} {
				p := person(id, MediaTrack{SID: fmt.Sprintf("microphone-%d", i), Source: "microphone"}, MediaTrack{SID: fmt.Sprintf("camera-%d", i), Source: "camera"}, MediaTrack{SID: fmt.Sprintf("screen-%d", i), Source: "screen_share"})
				p.SID = fmt.Sprintf("participant-%d", i)
				media = append(media, p)
			}
			roleBindings := map[string]string{}
			speakers := []string{first.SeatID, second.SeatID}
			slot := 0
			for _, role := range d.Roles {
				if role.ID == "facilitator" || role.ID == "supervisor" {
					roleBindings[role.ID] = host.seat.ID
					continue
				}
				roleBindings[role.ID] = speakers[slot%len(speakers)]
				slot++
			}
			resources := map[string]callrules.WorkflowResourceRef{}
			publications := map[string]string{}
			for _, slot := range d.Resources {
				spec := resourceTestSpec()
				spec.Label = slot.Label
				spec.Kind = slot.Kind
				reg, err := cw.svc.Resource(ctx, cw.ref, key.result.Session.Token, callrules.ResourceRequest{Action: "register", RequestID: "catalog-register-source-" + slot.ID, Resource: &spec})
				require.NoError(t, err)
				require.NotEmpty(t, reg.Resources)
				source := reg.Resources[0]
				resources[slot.ID] = callrules.WorkflowResourceRef{ResourceID: source.ID, Revision: source.Revision}
				pub := workflowResourcePublish(t, cw, key, start.Call.ID, source, "catalog-publish-source-"+slot.ID)
				publications[slot.ID] = pub.Identity
				media = append(media, MediaParticipant{Identity: pub.Identity, SID: "ingress-" + slot.ID, Tracks: []MediaTrack{{SID: "source-" + slot.ID, Source: slot.Source}}})
			}
			cw.media.setPresent(start.Call.ID, media...)
			// Every published choice must be usable. Each built-in presently has at
			// most one condition; run additional paths from a fresh pinned run.
			paths := 1
			for _, node := range d.Nodes {
				if node.Type == "condition" {
					paths = max(paths, len(callrules.WorkflowNext(d, node.ID)))
				}
			}
			for path := 0; path < paths; path++ {
				label := fmt.Sprintf("path-%d-", path)
				req := callrules.WorkflowRequest{Action: "start", SkillID: d.ID, Version: d.Version, Bindings: roleBindings, ResourceBindings: resources, IdempotencyKey: label + "start"}
				if path > 0 {
					previous := workflowDo(t, cw, key, callrules.WorkflowRequest{Action: "snapshot"}).Run
					req.RunID = previous.ID
					req.ExpectedRevision = previous.Revision
					req.ExpectedEpoch = previous.ControlEpoch
				}
				current := workflowDo(t, cw, key, req).Run
				require.NotNil(t, current)
				require.Equal(t, d.Version, current.DefinitionVersion)
				seen := []string{}
				for step := 0; step < 100; step++ {
					views := []*callrules.WorkflowRun{current}
					for _, participant := range sessions[1:] {
						out, err := cw.svc.Workflow(ctx, cw.ref, participant.Token, callrules.WorkflowRequest{Action: "snapshot"})
						require.NoError(t, err)
						require.NotNil(t, out.Run)
						require.Equal(t, current.NodeID, out.Run.NodeID)
						require.Equal(t, current.VisitID, out.Run.VisitID)
						require.Equal(t, current.Status, out.Run.Status)
						for _, forbidden := range []string{"next", "seek", "pause", "end_turn_mute", "arm_turn_timer", "evaluate_condition"} {
							require.NotContains(t, out.Run.AllowedActions, forbidden)
						}
						require.Empty(t, out.Run.ResourceBindings)
						node, _ := callrules.WorkflowNodeByID(out.Run.Definition, out.Run.NodeID)
						if current.Status == "running" && len(node.Requirements.ResourceIDs) == 1 {
							require.Equal(t, publications[node.Requirements.ResourceIDs[0]], out.Run.FeaturedResourceIdentity)
						}
						views = append(views, out.Run)
					}
					seen = append(seen, current.NodeID)
					if current.Status == "completed" {
						break
					}
					require.Equal(t, "running", current.Status, "%s blockers %v", current.NodeID, current.Blockers)
					next, actor := catalogForward(t, views, path, label+fmt.Sprint(step))
					expectedPath := ""
					if next.Action == "evaluate_condition" {
						node, _ := callrules.WorkflowNodeByID(current.Definition, current.NodeID)
						require.NotNil(t, node.Condition)
						require.NotContains(t, current.AllowedActions, "next")
						require.NotContains(t, current.AllowedActions, "end_turn")
						expectedPath = node.Condition.YesNodeID
						if path > 0 {
							source := "screen_share"
							if node.Condition.Test == "camera_published" {
								source = "camera"
							}
							inventory := slices.Clone(media)
							for i, p := range inventory {
								inventory[i].Tracks = slices.DeleteFunc(slices.Clone(p.Tracks), func(tr MediaTrack) bool { return tr.Source == source })
							}
							cw.media.setPresent(start.Call.ID, inventory...)
							expectedPath = node.Condition.NoNodeID
						}
					}
					_, err := cw.svc.Workflow(ctx, cw.ref, sessions[actor].Token, next)
					require.NoError(t, err, "action %s on %s", next.Action, current.NodeID)
					current = workflowDo(t, cw, key, callrules.WorkflowRequest{Action: "snapshot"}).Run
					if expectedPath != "" {
						require.Equal(t, expectedPath, current.NodeID)
					}
				}
				require.Equal(t, "completed", current.Status, "visits %v", seen)
				t.Logf("%s v%d path %d completed; visits %v", d.Title, d.Version, path+1, seen)
			}
		})
	}
}

func catalogForward(t *testing.T, views []*callrules.WorkflowRun, path int, nonce string) (callrules.WorkflowRequest, int) {
	t.Helper()
	host := views[0]
	if slices.Contains(host.AllowedActions, "evaluate_condition") {
		return workflowCommand(host, "evaluate_condition", nonce), 0
	}
	for actor, view := range views {
		if view.Parallel != nil {
			for _, b := range view.Parallel.Branches {
				for _, a := range []string{"ack", "next", "end_turn"} {
					if !slices.Contains(b.AllowedActions, a) {
						continue
					}
					req := parallelCommand(view, b.ID, a, nonce)
					req.Acknowledged = a == "ack"
					return req, actor
				}
			}
		}
		if slices.Contains(view.AllowedActions, "ack") {
			req := workflowCommand(view, "ack", nonce)
			req.Acknowledged = true
			return req, actor
		}
	}
	if slices.Contains(host.AllowedActions, "next") {
		req := workflowCommand(host, "next", nonce)
		targets := workflowForwardTargets(host)
		require.NotEmpty(t, targets)
		req.NodeID = targets[path%len(targets)]
		return req, 0
	}
	t.Fatalf("no allowed path at %s (actions %v)", host.NodeID, host.AllowedActions)
	return callrules.WorkflowRequest{}, 0
}
