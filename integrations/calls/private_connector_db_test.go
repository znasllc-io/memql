package calls

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
)

func TestPrivateConnectorReadsOnlyItsApprovedLiveLeaseAndRevocationEndsIt(t *testing.T) {
	pw := newPrivateWorld(t, "private-connector", true)
	if pw == nil {
		return
	}
	ctx := context.Background()
	camera := pw.camera("Front door")
	room := pw.saved("Garage", camera.ID)
	entered, owner := pw.entered(room.ID)
	started, err := pw.live(pw.svc, owner, entered.Call.ID, camera, "start")
	require.NoError(t, err)
	request := delegationTestRequest(pw.callWorld)
	request.Label = "Camera connector"
	request.Scopes = []string{"resources_publish"}
	request.ResourceIDs = []string{camera.ID}
	request.PrivateRoomIDs = []string{room.ID}
	credential, grantID := delegationTestGrant(t, pw.callWorld, pw.k, request)
	before := len(pw.seatsIn(entered.Call.ID))
	answer, err := pw.replica.Agent(ctx, pw.ref, credential, callrules.AgentRequest{Action: "private_lease", PrivateRoomID: room.ID, ResourceID: camera.ID})
	require.NoError(t, err)
	lease, ok := answer.(callrules.PrivateLease)
	require.True(t, ok)
	require.Equal(t, started.Publication.URL, lease.URL)
	require.Equal(t, started.Publication.StreamKey, lease.StreamKey)
	require.Equal(t, started.Publication.ExpiresAt, lease.ExpiresAt)
	encoded, err := json.Marshal(answer)
	require.NoError(t, err)
	var fields map[string]any
	require.NoError(t, json.Unmarshal(encoded, &fields))
	require.Equal(t, []string{"expiresAt", "streamKey", "url"}, slices.Sorted(maps.Keys(fields)))
	require.Len(t, pw.seatsIn(entered.Call.ID), before, "the connector took a call seat")
	state, err := pw.svc.store.resourceState(ctx, pw.owner, "", pw.site, pw.k.result.Session.KeyID)
	require.NoError(t, err)
	require.Equal(t, grantID, state.State.Leases[0].ConnectorGrantID)

	_, err = pw.replica.Agent(ctx, pw.ref, credential, callrules.AgentRequest{Action: "private_lease", PrivateRoomID: room.ID, ResourceID: "another-camera"})
	require.Error(t, err)
	_, err = pw.replica.Agent(ctx, pw.ref, credential, callrules.AgentRequest{Action: "private_lease", PrivateRoomID: "00000000000000000000000000000000", ResourceID: camera.ID})
	require.ErrorIs(t, err, callrules.ErrNotFound)
	_, err = pw.replica.Agent(ctx, pw.ref, credential, callrules.AgentRequest{Action: "session"})
	require.Error(t, err, "a publish-only connector cannot read a call session")
	_, err = pw.svc.Delegation(ctx, pw.ref, pw.first.Token, &callrules.DelegationRequest{Action: "revoke", GrantID: grantID})
	require.NoError(t, err)
	_, err = pw.replica.Agent(ctx, pw.ref, credential, callrules.AgentRequest{Action: "private_lease", PrivateRoomID: room.ID, ResourceID: camera.ID})
	require.Error(t, err)
	require.NoError(t, pw.svc.ReconcileResources(ctx))
	state, err = pw.svc.store.resourceState(memql.ContextWithFreshRead(ctx), pw.owner, "", pw.site, pw.k.result.Session.KeyID)
	require.NoError(t, err)
	require.Equal(t, "stopped", state.State.Leases[0].Status)
	require.Empty(t, pw.sources.values)
}
