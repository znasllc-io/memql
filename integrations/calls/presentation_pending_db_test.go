package calls

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/livekit/protocol/livekit"
	"github.com/stretchr/testify/require"
	callrules "github.com/znasllc-io/memql/component/calls"
)

func TestPresentationDatabaseNewRestrictedJoinCanFinishWhileVisibleBeforeConfirm(t *testing.T) {
	f := newPresentationFixture(t, "presentation-restricted-pending")
	if f.cw == nil {
		return
	}
	ctx := context.Background()
	svc := f.cw.svc
	room := mustProcessingRoom(t, f.cw, f.start.Call.ID)
	req := f.request(t, "presentation_set", "disable-audience-microphone", f.hostSeat(t))
	req.Presentation.Audience = &callrules.PublicationPermissions{Camera: true, ScreenShare: true}
	applied := workflowDo(t, f.cw, f.key, req)
	require.Equal(t, "applied", applied.Presentation.Enforcement)
	require.False(t, f.present(t, f.guestJoin.Identity))

	pending, err := svc.BeginMediaSignal(ctx, f.guestJoin.Pass)
	require.NoError(t, err)
	data, err := base64.RawURLEncoding.DecodeString(strings.Split(pending.UpstreamToken, ".")[1])
	require.NoError(t, err)
	var claims struct{ Attributes map[string]string }
	require.NoError(t, json.Unmarshal(data, &claims))
	require.Equal(t, mediaJoinFingerprint(pending.IntentID), claims.Attributes[mediaJoinFingerprintAttribute])
	hostSession, _, err := svc.session(ctx, f.cw.ref, f.key.result.Session.Token, svc.now())
	require.NoError(t, err)
	want := f.desired(t, f.guestJoin.Pass)
	require.False(t, slices.Contains(want.Sources, "microphone"))
	permission, err := nativeParticipantPermission(want)
	require.NoError(t, err)
	guest := participantFrom(&livekit.ParticipantInfo{Identity: f.guestJoin.Identity, Sid: "PA_fresh", Attributes: claims.Attributes, Permission: permission})
	f.cw.media.setPresent(room.ID, MediaParticipant{Identity: f.start.Join.Identity, SID: "PA_host"}, guest)

	require.NoError(t, svc.mediaSignalGatedSeats(ctx, *room, mediaSignalBinding{}, callsGateWait, func(ctx context.Context, room roomRow, seats []seatRow) error {
		j, err := svc.store.mediaSignals(ctx, room)
		if err != nil {
			return err
		}
		require.True(t, svc.presentationAwaitingConfirm(ctx, room, seats, j, guest, want))
		wider := want
		wider.Sources = append(slices.Clone(want.Sources), "microphone")
		require.True(t, svc.presentationAwaitingConfirm(ctx, room, seats, j, guest, wider), "a newly allowed source waits for confirmed widening")
		narrower := want
		narrower.Sources = []string{"camera"}
		require.False(t, svc.presentationAwaitingConfirm(ctx, room, seats, j, guest, narrower), "new restrictions still fence the old pending grant")
		for name, alter := range map[string]func(*mediaSignalJournal, *mediaSignalIntent, *MediaParticipant){
			"overlapping unknown": func(j *mediaSignalJournal, v *mediaSignalIntent, _ *MediaParticipant) {
				other := *v
				other.State = "uncertain"
				j.Intents = append(j.Intents, other)
			},
			"legacy absence unknown": func(_ *mediaSignalJournal, v *mediaSignalIntent, _ *MediaParticipant) { v.AbsentBeforeIssue = false },
			"expired":                func(_ *mediaSignalJournal, v *mediaSignalIntent, _ *MediaParticipant) { v.ExpiresAt = svc.now() },
			"unbounded": func(_ *mediaSignalJournal, v *mediaSignalIntent, _ *MediaParticipant) {
				v.ExpiresAt = v.CreatedAt.Add(time.Hour)
			},
			"wrong session": func(_ *mediaSignalJournal, v *mediaSignalIntent, _ *MediaParticipant) {
				v.Binding.SessionID = hostSession.ID
			},
			"another handshake":     func(_ *mediaSignalJournal, _ *mediaSignalIntent, p *MediaParticipant) { p.joinFingerprint = "another" },
			"unverified permission": func(_ *mediaSignalJournal, _ *mediaSignalIntent, p *MediaParticipant) { p.joinPermission = nil },
			"forbidden publication": func(_ *mediaSignalJournal, _ *mediaSignalIntent, p *MediaParticipant) {
				p.Tracks = []MediaTrack{{SID: "TR_stale", Source: "microphone"}}
			},
			"broader readback": func(_ *mediaSignalJournal, _ *mediaSignalIntent, p *MediaParticipant) {
				broad, err := callrules.GrantFor(callrules.KindPerson)
				require.NoError(t, err)
				p.joinPermission, err = nativeParticipantPermission(broad)
				require.NoError(t, err)
			},
		} {
			copy := *j
			copy.Intents = slices.Clone(j.Intents)
			observed := guest
			alter(&copy, copy.find(pending.IntentID), &observed)
			require.False(t, svc.presentationAwaitingConfirm(ctx, room, seats, &copy, observed, want), name)
		}
		return nil
	}))
	// The provider participant is real from the reconciler's perspective, but a
	// competing replica has not yet obtained the gates for its guarded Confirm.
	state := workflowDo(t, f.cw, f.key, callrules.WorkflowRequest{Action: "presentation_status"})
	require.True(t, f.present(t, f.guestJoin.Identity))
	require.Equal(t, "pending", state.Presentation.Enforcement)
	require.Equal(t, "presentation_handshake_pending", state.Presentation.Reason)
	require.NoError(t, pending.Confirm(ctx))
	state = workflowDo(t, f.cw, f.key, callrules.WorkflowRequest{Action: "presentation_status"})
	require.Equal(t, "applied", state.Presentation.Enforcement)
	require.True(t, f.present(t, f.guestJoin.Identity))
	require.NoError(t, pending.Forward(ctx, func(context.Context) error { return nil }))
}
