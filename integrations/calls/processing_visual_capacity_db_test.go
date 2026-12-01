package calls

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestProcessingVisualLimitDropsEveryVisualTrackAndSaysSo: the visual limit
// (processingVisualPublicationLimit) drops visual tracks only, every one of them, never a
// partial set, and says so in the status reason. In a call that is not transcribed nothing
// else is leased, so past the limit the answer is the no-track one: no sampler token is
// minted, and a live lease that grows past the limit ends at once with its sampler
// disconnected (no speech departed, so there is nothing to drain). The transcribed case,
// where speech carries on, is TestVisualLimitDropsOnlyVisualTracks.
func TestProcessingVisualLimitDropsEveryVisualTrackAndSaysSo(t *testing.T) {
	cw, _, host, start, _ := processingFixture(t, true)
	if cw == nil {
		return
	}
	ctx := context.Background()
	call := consentProcessing(t, cw, host, true, false)
	tracks := []MediaTrack{{SID: "TR_microphone", Source: "microphone"}}
	for n := 0; n < 11; n++ {
		source := "camera"
		if n%2 == 0 {
			source = "screen_share"
		}
		tracks = append(tracks, MediaTrack{SID: fmt.Sprintf("TR_visual_%02d", n), Source: source})
	}
	cw.media.setPresent(start.Call.ID, MediaParticipant{Identity: call.Identity, Tracks: tracks})
	refused, err := cw.svc.processingLease(ctx, cw.ref, start.Call.ID, "operator", "", false, 100)
	require.ErrorContains(t, err, "processing_no_consent")
	require.Empty(t, refused.MediaToken)
	j, err := cw.svc.store.processing(ctx, cw.owner, "", start.Call.ID)
	require.NoError(t, err)
	require.Empty(t, j.Lease.ID, "a lease with nothing to carry must not mint a sampler identity")
	require.Empty(t, j.Lease.Identity)
	require.Equal(t, "processing_visual_capacity", j.Reason)
	status, err := cw.svc.SessionCall(ctx, host)
	require.NoError(t, err)
	require.Equal(t, "processing_visual_capacity", status.Processing.Reason)

	// Ten visual publications fit: the visual cap is independent of the total publication
	// budget, and cameras and screen shares both count. The microphone of a call that is not
	// transcribed is never leased.
	cw.media.setPresent(start.Call.ID, MediaParticipant{Identity: call.Identity, Tracks: tracks[:11]})
	lease, err := cw.svc.processingLease(ctx, cw.ref, start.Call.ID, "operator", "", false, 100)
	require.NoError(t, err)
	require.Len(t, lease.Tracks, 10)
	for _, track := range lease.Tracks {
		require.True(t, track.SafetyAllowed)
		require.False(t, track.TranscriptionAllowed)
	}
	require.NotEmpty(t, lease.MediaToken)

	// Growth above the provider receive cap drops every visual track rather than renewing a
	// token while silently leaving the eleventh video pending. With no speech in the call
	// nothing is left to lease or drain, so the lease ends and its sampler is disconnected.
	cw.media.setPresent(start.Call.ID, MediaParticipant{Identity: call.Identity, Tracks: tracks})
	refused, err = cw.svc.processingLease(ctx, cw.ref, start.Call.ID, "operator", lease.LeaseID, false, 100)
	require.ErrorContains(t, err, "processing_no_consent")
	require.Empty(t, refused.MediaToken)
	j, err = cw.svc.store.processing(ctx, cw.owner, "", start.Call.ID)
	require.NoError(t, err)
	require.Empty(t, j.Lease.ID)
	require.Empty(t, j.Lease.Tracks)
	require.Empty(t, j.Departed, "cameras and screens have no grace")
	require.Equal(t, "processing_visual_capacity", j.Reason)
	require.Contains(t, cw.media.removals(), fakeMediaRemoval{Server: cw.media.created[0].Server, Room: start.Call.ID, Identity: lease.MediaIdentity})
	_, err = cw.svc.processingPublish(ctx, cw.ref, start.Call.ID, "operator", lease.LeaseID, lease.Revision, visualEvent(lease, cw.clock.Now()))
	require.ErrorContains(t, err, "processing_lease_expired")
}
