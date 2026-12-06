package calls

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
)

func TestResourceRenewKeepsOnlyAPublishingLeaseLiveWithinTheCall(t *testing.T) {
	cw, k, started, provider := resourceFixture(t, "resource-renew")
	if cw == nil {
		return
	}
	ctx := context.Background()
	source := registerTestResource(t, cw, k, "resource-renew-register")
	start, err := cw.svc.Resource(ctx, cw.ref, k.result.Session.Token, callrules.ResourceRequest{Action: "start", RoomID: started.Call.ID, ResourceID: source.ID, ExpectedRevision: 1, RequestID: "resource-renew-start"})
	require.NoError(t, err)
	original := *start.Publication
	renew := callrules.ResourceRequest{Action: "renew", RoomID: started.Call.ID, ResourceID: source.ID, ExpectedRevision: source.Revision}
	_, err = cw.svc.Resource(ctx, cw.ref, k.result.Session.Token, renew)
	require.Equal(t, "resource_not_publishing", callrules.ReasonOf(err))
	state, err := cw.svc.store.resourceState(ctx, cw.owner, "", cw.site, k.result.Session.KeyID)
	require.NoError(t, err)
	require.Equal(t, original.ExpiresAt, state.State.Leases[0].ExpiresAt)

	cw.media.setPresent(started.Call.ID, MediaParticipant{Identity: original.Identity, SID: "PA_source", Tracks: []MediaTrack{{SID: "track-source", Source: "camera"}}})
	require.NoError(t, cw.svc.ReconcileResources(ctx))
	cw.clock.Advance(14 * time.Minute)
	replica := allowanceReplica(t, cw)
	installResourceFake(replica, provider)
	renewed, err := replica.Resource(ctx, cw.ref, k.result.Session.Token, renew)
	require.NoError(t, err)
	require.Nil(t, renewed.Publication, "renewal never returns the stream key again")
	require.Equal(t, cw.clock.Now().Add(15*time.Minute), *renewed.Resources[0].ExpiresAt)
	require.Equal(t, "publishing", renewed.Resources[0].Status)
	require.Equal(t, 1, provider.created, "renewal created a replacement ingress")

	cw.clock.Advance(2 * time.Minute)
	renewed, err = cw.svc.Resource(ctx, cw.ref, k.result.Session.Token, renew)
	require.NoError(t, err)
	room, err := cw.svc.store.roomByID(memql.ContextWithFreshRead(ctx), cw.owner, "", started.Call.ID)
	require.NoError(t, err)
	require.Equal(t, room.FundingDeadline, *renewed.Resources[0].ExpiresAt, "renewal stopped at the funded call end")
	require.Equal(t, original.LeaseID, renewed.Resources[0].LeaseID)
	require.Equal(t, original.Identity, renewed.Resources[0].Identity)
	require.Equal(t, original.StreamKey, provider.values[room.MediaRoom+":"+original.LeaseID].StreamKey)

	cw.clock.Advance(15 * time.Minute)
	_, err = replica.Resource(ctx, cw.ref, k.result.Session.Token, renew)
	require.Error(t, err)
	require.NoError(t, cw.svc.ReconcileResources(ctx))
	require.Empty(t, provider.values)
}
