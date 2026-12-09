package calls

import (
	"context"
	"errors"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/integrations/email"
)

type watchAuthorityPauseEngine struct {
	Engine
	entered chan struct{}
	resume  chan struct{}
	once    sync.Once
}

func (e *watchAuthorityPauseEngine) Execute(ctx context.Context, query string) (any, error) {
	if strings.Contains(query, "callsCameraViewingById(") {
		e.once.Do(func() {
			close(e.entered)
			<-e.resume
		})
	}
	return e.Engine.Execute(ctx, query)
}

type watchSender struct {
	mu       sync.Mutex
	messages []email.Message
}

func (s *watchSender) Send(_ context.Context, message email.Message, _ email.SendAs) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.messages = append(s.messages, message)
	return nil
}

func (s *watchSender) all() []email.Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]email.Message(nil), s.messages...)
}

type watchWorld struct {
	*privateWorld
	credential string
	grantID    string
	room       callrules.PrivateRoomInfo
	camera     callrules.ResourceInfo
	entered    callrules.StartResult
	owner      callrules.Session
	agent      callrules.JoinResult
}

func newWatchWorld(t *testing.T, stillsOnly bool) *watchWorld {
	t.Helper()
	pw := newPrivateWorld(t, "camera-watch", true)
	if pw == nil {
		return nil
	}
	_, err := pw.builtin(actorContext(pw.developer, auth.RoleDeveloper), "callsPolicySet", map[string]any{"siteId": pw.site, "cameraWatch": 1})
	require.NoError(t, err)
	storedPolicy, err := pw.svc.store.policyRowFor(context.Background(), pw.owner, "", pw.site)
	require.NoError(t, err)
	require.NotNil(t, storedPolicy)
	require.Equal(t, 1, storedPolicy.Values["cameraWatch"], "stored policy values: %#v", storedPolicy.Values)
	camera := pw.camera("Front door")
	room := pw.saved("Garage", camera.ID)
	grant := delegationTestRequest(pw.callWorld)
	grant.Scopes = []string{"join", "message", "frames", "notify"}
	grant.ResourceIDs = []string{camera.ID}
	grant.PrivateRoomIDs = []string{room.ID}
	grant.FramePaceSeconds = 30
	grant.FrameRecipient = "My agent on Anthropic's API"
	grant.FrameDeclaration = callrules.CameraWatchDeclarationVersion
	grant.StillsOnly = stillsOnly
	grant.NotifyAlerts = true
	grant.MaxParticipants = 8
	credential, grantID := delegationTestGrant(t, pw.callWorld, pw.k, grant)
	entered, owner := pw.entered(room.ID)
	answer, err := delegationTestAgent(t, pw.callWorld, pw.replica, context.Background(), pw.ref, credential, callrules.AgentRequest{Action: "join", PrivateRoomID: room.ID, Name: "Scout", IdempotencyKey: "watch-agent-join-0001"})
	require.NoError(t, err)
	agent := answer.(callrules.JoinResult)
	require.Equal(t, callrules.OutcomeAdmit, agent.Outcome)
	require.False(t, agent.Host)
	if stillsOnly {
		require.Empty(t, agent.Pass)
		require.Empty(t, agent.URL)
	} else {
		require.NotEmpty(t, agent.Pass)
	}
	return &watchWorld{privateWorld: pw, credential: credential, grantID: grantID, room: room, camera: camera, entered: entered, owner: owner, agent: agent}
}

func (w *watchWorld) act(svc *Service, request callrules.AgentRequest) (any, error) {
	return svc.Agent(context.Background(), w.ref, w.credential, request)
}

func (w *watchWorld) publish(t *testing.T) {
	t.Helper()
	started, err := w.live(w.svc, w.owner, w.entered.Call.ID, w.camera, "start")
	require.NoError(t, err)
	w.media.setPresent(w.entered.Call.ID, MediaParticipant{Identity: w.entered.Join.Identity, SID: "PA_owner"}, MediaParticipant{Identity: started.Publication.Identity, SID: "PA_camera", Tracks: []MediaTrack{{SID: "camera-track", Source: "camera"}}})
	require.NoError(t, w.svc.ReconcileResources(context.Background()))
}

func (w *watchWorld) capture(svc *Service, picture []byte, err error) {
	svc.captureCamera = func(context.Context, roomRow, resourceLease, bool) ([]byte, error) { return picture, err }
}

func TestCameraWatchViewingFramesHoldAndStillsSeatLifecycle(t *testing.T) {
	w := newWatchWorld(t, true)
	if w == nil {
		return
	}
	view, err := w.act(w.replica, callrules.AgentRequest{Action: "view", Viewing: &callrules.CameraViewRequest{Action: "open", RoomID: w.entered.Call.ID, IntervalSeconds: 30, Note: "Watch the gate"}})
	require.NoError(t, err)
	require.Equal(t, 30, view.(callrules.CameraViewing).IntervalSeconds)
	frame, err := w.act(w.replica, callrules.AgentRequest{Action: "frame", Frame: &callrules.CameraFrameRequest{RoomID: w.entered.Call.ID}})
	require.NoError(t, err)
	require.Equal(t, "frame_source_not_live", frame.(callrules.CameraFrameResult).Reason)
	w.publish(t)
	w.capture(w.replica, []byte{1, 2, 3}, nil)
	frame, err = w.act(w.replica, callrules.AgentRequest{Action: "frame", Frame: &callrules.CameraFrameRequest{RoomID: w.entered.Call.ID}})
	require.NoError(t, err)
	first := frame.(callrules.CameraFrameResult)
	require.Equal(t, "AQID", first.Image)
	require.Equal(t, w.camera.ID, first.ResourceID)
	require.EqualValues(t, 1, first.Sequence)
	clock, clockErr := w.replica.readCameraClock(context.Background(), cameraViewingID(w.site, w.entered.Call.ID))
	require.NoError(t, clockErr)
	require.Equal(t, first.CapturedAt.Add(30*time.Second), clock.NextTurnAt)
	frame, err = w.act(w.svc, callrules.AgentRequest{Action: "frame", Frame: &callrules.CameraFrameRequest{RoomID: w.entered.Call.ID}})
	require.NoError(t, err)
	require.Equal(t, "frame_not_due", frame.(callrules.CameraFrameResult).Reason)
	w.clock.Advance(29 * time.Second)
	frame, err = w.act(w.replica, callrules.AgentRequest{Action: "frame", Frame: &callrules.CameraFrameRequest{RoomID: w.entered.Call.ID}})
	require.NoError(t, err)
	require.Equal(t, "frame_not_due", frame.(callrules.CameraFrameResult).Reason)
	w.clock.Advance(time.Second)
	w.capture(w.svc, []byte{4, 5, 6}, nil)
	frame, err = w.act(w.svc, callrules.AgentRequest{Action: "frame", Frame: &callrules.CameraFrameRequest{RoomID: w.entered.Call.ID}})
	require.NoError(t, err)
	require.EqualValues(t, 2, frame.(callrules.CameraFrameResult).Sequence)
	require.NoError(t, w.svc.Host(context.Background(), w.owner, callrules.HostActionRequest{Action: callrules.HostViewHold}))
	frame, err = w.act(w.replica, callrules.AgentRequest{Action: "frame", Frame: &callrules.CameraFrameRequest{RoomID: w.entered.Call.ID}})
	require.NoError(t, err)
	require.Equal(t, "frame_held", frame.(callrules.CameraFrameResult).Reason)
	_, err = w.act(w.replica, callrules.AgentRequest{Action: "view", Viewing: &callrules.CameraViewRequest{Action: "open", RoomID: w.entered.Call.ID, IntervalSeconds: 30}})
	require.Error(t, err, "the agent lifted a person's hold")
	require.NoError(t, w.svc.Host(context.Background(), w.owner, callrules.HostActionRequest{Action: callrules.HostViewRelease}))
	w.clock.Advance(30 * time.Second)
	_, err = w.act(w.svc, callrules.AgentRequest{Action: "frame", Frame: &callrules.CameraFrameRequest{RoomID: w.entered.Call.ID}})
	require.NoError(t, err)
	_, err = w.svc.Delegation(context.Background(), w.ref, w.first.Token, &callrules.DelegationRequest{Action: "revoke", GrantID: w.grantID})
	require.NoError(t, err)
	_, err = w.act(w.replica, callrules.AgentRequest{Action: "frame", Frame: &callrules.CameraFrameRequest{RoomID: w.entered.Call.ID}})
	require.Error(t, err)
	history, err := w.svc.History(context.Background(), w.owner, callrules.HistoryRequest{Limit: 50, Period: 30})
	require.NoError(t, err)
	foundHistory := false
	for _, call := range history.Calls {
		if call.Title == "Garage" {
			foundHistory = true
			require.NotNil(t, call.StillsServed)
			require.EqualValues(t, 3, *call.StillsServed)
		}
	}
	require.True(t, foundHistory)
	for _, concept := range []string{cameraViewingConcept, seatConcept, roomConcept} {
		for _, row := range w.rowsOf(concept) {
			require.NotContains(t, rowString(row, "stateData"), "AQID")
			require.NotContains(t, rowString(row, "stateData"), "BAUG")
		}
	}
}

func TestCameraWatchFailedCaptureReturnsItsTurnAndReplicasShareIt(t *testing.T) {
	w := newWatchWorld(t, false)
	if w == nil {
		return
	}
	_, err := w.act(w.svc, callrules.AgentRequest{Action: "view", Viewing: &callrules.CameraViewRequest{Action: "open", RoomID: w.entered.Call.ID, IntervalSeconds: 30}})
	require.NoError(t, err)
	w.publish(t)
	w.capture(w.svc, nil, errors.New("capture unavailable"))
	frame, err := w.act(w.svc, callrules.AgentRequest{Action: "frame", Frame: &callrules.CameraFrameRequest{RoomID: w.entered.Call.ID}})
	require.NoError(t, err)
	require.Equal(t, "frame_unavailable", frame.(callrules.CameraFrameResult).Reason)
	frame, err = w.act(w.replica, callrules.AgentRequest{Action: "frame", Frame: &callrules.CameraFrameRequest{RoomID: w.entered.Call.ID}})
	require.NoError(t, err)
	require.Equal(t, "frame_not_due", frame.(callrules.CameraFrameResult).Reason)
	w.clock.Advance(5 * time.Second)
	w.capture(w.replica, []byte{7}, nil)
	frame, err = w.act(w.replica, callrules.AgentRequest{Action: "frame", Frame: &callrules.CameraFrameRequest{RoomID: w.entered.Call.ID}})
	require.NoError(t, err)
	require.EqualValues(t, 1, frame.(callrules.CameraFrameResult).Sequence)
}

func TestPrivateAgentOpensOnlyAnApprovedWatchAndOwnerDepartureRemovesGuests(t *testing.T) {
	pw := newPrivateWorld(t, "private-agent-watch-opening", true)
	if pw == nil {
		return
	}
	_, err := pw.builtin(actorContext(pw.developer, auth.RoleDeveloper), "callsPolicySet", map[string]any{"siteId": pw.site, "cameraWatch": 1})
	require.NoError(t, err)
	camera := pw.camera("Front door")
	room := pw.saved("Garage", camera.ID)
	grant := delegationTestRequest(pw.callWorld)
	grant.Scopes = []string{"host", "join", "frames", "resources_publish", "resources_control"}
	grant.ResourceIDs = []string{camera.ID}
	grant.PrivateRoomIDs = []string{room.ID}
	grant.FramePaceSeconds = 30
	grant.FrameRecipient = "Owner's own agent"
	grant.FrameDeclaration = callrules.CameraWatchDeclarationVersion
	grant.MaxParticipants = 8
	credential, grantID := delegationTestGrant(t, pw.callWorld, pw.k, grant)
	quoted, err := pw.replica.Agent(context.Background(), pw.ref, credential, callrules.AgentRequest{Action: "quote", PrivateRoomID: room.ID})
	require.NoError(t, err)
	quote := quoted.(*callrules.CallQuote)
	require.Equal(t, room.ID, quote.PrivateRoomID)
	require.LessOrEqual(t, quote.MaxCostCents, grant.MaxCallCents)
	started, err := delegationTestAgent(t, pw.callWorld, pw.replica, context.Background(), pw.ref, credential, callrules.AgentRequest{Action: "start", PrivateRoomID: room.ID, QuoteID: quote.QuoteID, Name: "Scout", IdempotencyKey: "private-watch-start-0001"})
	if err != nil {
		sid := callrules.HistoryDigest(nil, "private-agent-session-row", pw.site, grantID)[:32]
		current, readErr := pw.svc.store.sessionByID(context.Background(), pw.owner, "", sid)
		roomID, seatID := "", ""
		if current != nil {
			roomID, seatID = current.RoomID, current.SeatID
		}
		t.Fatalf("agent start: %v; session exists=%v room=%q seat=%q read=%v", err, current != nil, roomID, seatID, readErr)
	}
	opened := started.(callrules.StartResult)
	require.True(t, opened.Join.Host)
	require.Empty(t, opened.Call.GuestToken)
	require.Empty(t, opened.Call.HostToken)
	otherCamera := pw.camera("Back door")
	_, err = pw.replica.Agent(context.Background(), pw.ref, credential, callrules.AgentRequest{Action: "resource", Resource: &callrules.ResourceRequest{Action: "start", ResourceID: otherCamera.ID, RoomID: opened.Call.ID, ExpectedRevision: otherCamera.Revision, RequestID: "private-watch-other-camera"}})
	require.Error(t, err, "the hosting grant cannot select an unapproved camera")
	publication, err := pw.replica.Agent(context.Background(), pw.ref, credential, callrules.AgentRequest{Action: "resource", Resource: &callrules.ResourceRequest{Action: "start", ResourceID: camera.ID, RoomID: opened.Call.ID, ExpectedRevision: camera.Revision, RequestID: "private-watch-own-camera"}})
	require.NoError(t, err)
	lease := publication.(callrules.ResourceResult).Publication
	require.NotNil(t, lease)
	require.Equal(t, camera.ID, lease.ResourceID)
	_, err = pw.replica.Agent(context.Background(), pw.ref, credential, callrules.AgentRequest{Action: "view", Viewing: &callrules.CameraViewRequest{Action: "open", RoomID: opened.Call.ID, IntervalSeconds: 30}})
	require.NoError(t, err)
	owner, err := pw.svc.Session(context.Background(), pw.ref, pw.first.Token)
	require.NoError(t, err)
	joined, owner, err := pw.joinRoom(pw.svc, &owner, room.ID)
	require.NoError(t, err)
	require.True(t, joined.Host)
	created := createRoomCode(t, pw, room, callrules.PrivateRoomCodeCreate, 1, "1h")
	guest, _, err := joinRoomCode(pw.replica, pw, created.Code)
	require.NoError(t, err)
	require.NoError(t, pw.svc.Leave(context.Background(), owner))
	require.Equal(t, "open", pw.row(roomConcept, opened.Call.ID)["status"], "the approved watch ended with its owner")
	seats, err := pw.svc.store.seatsForRoom(context.Background(), pw.owner, "", opened.Call.ID)
	require.NoError(t, err)
	for _, seat := range seats {
		if seat.Identity == guest.Identity {
			require.Equal(t, seatRemoved, seat.Status)
		}
	}
	rejoined, owner, err := pw.joinRoom(pw.replica, &owner, room.ID)
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, rejoined.Outcome)
	secondGuest, _, err := joinRoomCode(pw.svc, pw, created.Code)
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, secondGuest.Outcome)
	pw.media.setPresent(opened.Call.ID, MediaParticipant{Identity: opened.Join.Identity, SID: "PA_agent"}, MediaParticipant{Identity: lease.Identity, SID: "PA_camera"})
	pw.clock.Advance(callrules.DefaultPolicy().PassTTL + time.Second)
	require.NoError(t, pw.replica.Reconcile(context.Background()))
	pw.clock.Advance(callrules.DefaultPolicy().PassTTL + time.Second)
	require.NoError(t, pw.replica.Reconcile(context.Background()))
	require.Equal(t, "open", pw.row(roomConcept, opened.Call.ID)["status"], "the reconciled owner absence kept the approved watch")
	seats, err = pw.svc.store.seatsForRoom(context.Background(), pw.owner, "", opened.Call.ID)
	require.NoError(t, err)
	foundSecondGuest := false
	for _, seat := range seats {
		if seat.Identity == secondGuest.Identity {
			foundSecondGuest = true
			require.Equal(t, seatRemoved, seat.Status, "seat after reconcile: %+v; now %s", seat, pw.clock.Now())
		}
	}
	require.True(t, foundSecondGuest)
	_, err = pw.svc.Delegation(context.Background(), pw.ref, pw.first.Token, &callrules.DelegationRequest{Action: "revoke", GrantID: grantID})
	require.NoError(t, err)
	require.NoError(t, pw.replica.Reconcile(context.Background()))
	require.Equal(t, "ended", pw.row(roomConcept, opened.Call.ID)["status"])
}

func TestCameraWatchHostSetUsesItsRoomAndReleaseRestoresWaiting(t *testing.T) {
	w := newWatchWorld(t, true)
	if w == nil {
		return
	}
	_, err := w.act(w.svc, callrules.AgentRequest{Action: "view", Viewing: &callrules.CameraViewRequest{Action: "open", RoomID: w.entered.Call.ID, IntervalSeconds: 30}})
	require.NoError(t, err)
	frame, err := w.act(w.svc, callrules.AgentRequest{Action: "frame", Frame: &callrules.CameraFrameRequest{RoomID: w.entered.Call.ID}})
	require.NoError(t, err)
	require.Equal(t, "frame_source_not_live", frame.(callrules.CameraFrameResult).Reason)
	seats, err := w.svc.store.seatsForRoom(context.Background(), w.privateWorld.owner, "", w.entered.Call.ID)
	require.NoError(t, err)
	agentSeatID := ""
	for _, seat := range seats {
		if seat.Kind == string(callrules.KindAgent) {
			agentSeatID = seat.ID
		}
	}
	require.NotEmpty(t, agentSeatID)
	err = w.svc.Host(context.Background(), w.owner, callrules.HostActionRequest{Action: callrules.HostViewSet, Seat: agentSeatID, Viewing: &callrules.CameraViewRequest{Action: "open", RoomID: w.entered.Call.ID, IntervalSeconds: 4}})
	require.ErrorIs(t, err, callrules.ErrInvalid)
	err = w.svc.Host(context.Background(), w.owner, callrules.HostActionRequest{Action: callrules.HostViewSet, Seat: agentSeatID, Viewing: &callrules.CameraViewRequest{Action: "open", RoomID: "another-room", IntervalSeconds: 30}})
	require.ErrorIs(t, err, callrules.ErrInvalid)
	require.NoError(t, w.svc.Host(context.Background(), w.owner, callrules.HostActionRequest{Action: callrules.HostViewSet, Seat: agentSeatID, Viewing: &callrules.CameraViewRequest{Action: "open", RoomID: w.entered.Call.ID, IntervalSeconds: 30, Note: "Watch the gate"}}))
	require.NoError(t, w.svc.Host(context.Background(), w.owner, callrules.HostActionRequest{Action: callrules.HostViewHold}))
	require.NoError(t, w.svc.Host(context.Background(), w.owner, callrules.HostActionRequest{Action: callrules.HostViewHold}), "a repeated hold keeps the original state")
	require.NoError(t, w.svc.Host(context.Background(), w.owner, callrules.HostActionRequest{Action: callrules.HostViewRelease}))
	viewing, err := w.svc.store.cameraViewing(context.Background(), w.privateWorld.owner, "", w.site, w.entered.Call.ID)
	require.NoError(t, err)
	require.Equal(t, "waiting", viewing.State.State)
	require.Empty(t, viewing.State.BeforeHold)
}

func TestPrivateAgentOpeningRequiresExactWatchApprovalAndLimits(t *testing.T) {
	tests := []struct {
		name     string
		change   func(*callrules.DelegationRequest)
		want     error
		contains string
	}{
		{name: "start calls not approved", change: func(r *callrules.DelegationRequest) {
			r.Scopes = slices.DeleteFunc(r.Scopes, func(scope string) bool { return scope == "host" })
		}, contains: "delegation_scope"},
		{name: "room not approved", change: func(r *callrules.DelegationRequest) { r.PrivateRoomIDs = nil }, want: callrules.ErrNotFound},
		{name: "stills not approved", change: func(r *callrules.DelegationRequest) {
			r.Scopes = slices.DeleteFunc(r.Scopes, func(scope string) bool { return scope == "frames" })
			r.FramePaceSeconds, r.FrameRecipient, r.FrameDeclaration = 0, "", ""
		}, contains: "frames_not_approved"},
		{name: "reserve above the call limit", change: func(r *callrules.DelegationRequest) { r.MaxCallCents = 1 }, contains: "delegation_call_limit"},
		{name: "participant ceiling below the room", change: func(r *callrules.DelegationRequest) { r.MaxParticipants = 2 }, contains: "delegation_call_limit"},
		{name: "duration ceiling below the room", change: func(r *callrules.DelegationRequest) { r.MaxDurationMinutes = 10 }, contains: "delegation_call_limit"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			pw := newPrivateWorld(t, "private-agent-opening-refusal", true)
			if pw == nil {
				return
			}
			_, err := pw.builtin(actorContext(pw.developer, auth.RoleDeveloper), "callsPolicySet", map[string]any{"siteId": pw.site, "cameraWatch": 1})
			require.NoError(t, err)
			camera := pw.camera("Front door")
			room := pw.saved("Garage", camera.ID)
			grant := delegationTestRequest(pw.callWorld)
			grant.Scopes = []string{"host", "join", "frames"}
			grant.ResourceIDs, grant.PrivateRoomIDs = []string{camera.ID}, []string{room.ID}
			grant.FramePaceSeconds, grant.FrameRecipient, grant.FrameDeclaration = 30, "Owner's own agent", callrules.CameraWatchDeclarationVersion
			grant.MaxParticipants = 8
			test.change(&grant)
			credential, _ := delegationTestGrant(t, pw.callWorld, pw.k, grant)
			_, err = pw.replica.Agent(context.Background(), pw.ref, credential, callrules.AgentRequest{Action: "authority"})
			require.NoError(t, err)
			before := pw.snapshot()
			_, err = pw.replica.Agent(context.Background(), pw.ref, credential, callrules.AgentRequest{Action: "quote", PrivateRoomID: room.ID})
			if test.want != nil {
				require.ErrorIs(t, err, test.want)
			}
			require.ErrorContains(t, err, test.contains)
			require.Equal(t, before, pw.snapshot(), "a refused quote wrote call admission state")
		})
	}

	t.Run("another Callkey cannot quote the room", func(t *testing.T) {
		pw := newPrivateWorld(t, "private-agent-opening-wrong-key", true)
		if pw == nil {
			return
		}
		_, err := pw.builtin(actorContext(pw.developer, auth.RoleDeveloper), "callsPolicySet", map[string]any{"siteId": pw.site, "cameraWatch": 1})
		require.NoError(t, err)
		room := pw.saved("Garage", pw.camera("Front door").ID)
		neighbour := pw.verifiedNeighbour()
		other, err := pw.svc.PrivateRoom(context.Background(), pw.ref, neighbour.result.Session.Token, callrules.PrivateRoomRequest{Action: callrules.PrivateRoomSave, RequestID: pw.next("other-room"), Room: &callrules.PrivateRoomSpec{Name: "Other room"}})
		require.NoError(t, err)
		grant := delegationTestRequest(pw.callWorld)
		grant.PrivateRoomIDs = []string{other.Rooms[0].ID}
		credential, _ := delegationTestGrant(t, pw.callWorld, neighbour, grant)
		_, err = pw.replica.Agent(context.Background(), pw.ref, credential, callrules.AgentRequest{Action: "quote", PrivateRoomID: room.ID})
		require.ErrorIs(t, err, callrules.ErrNotFound)
	})

	t.Run("the watch switch is authoritative", func(t *testing.T) {
		pw := newPrivateWorld(t, "private-agent-opening-watch-off", true)
		if pw == nil {
			return
		}
		camera := pw.camera("Front door")
		room := pw.saved("Garage", camera.ID)
		grant := delegationTestRequest(pw.callWorld)
		grant.Scopes = []string{"host", "join", "frames"}
		grant.ResourceIDs, grant.PrivateRoomIDs = []string{camera.ID}, []string{room.ID}
		grant.FramePaceSeconds, grant.FrameRecipient, grant.FrameDeclaration = 30, "Owner's own agent", callrules.CameraWatchDeclarationVersion
		grant.MaxParticipants = 8
		credential, _ := delegationTestGrant(t, pw.callWorld, pw.k, grant)
		_, err := pw.replica.Agent(context.Background(), pw.ref, credential, callrules.AgentRequest{Action: "quote", PrivateRoomID: room.ID})
		require.ErrorContains(t, err, "camera_watch_disabled")
	})
}

func TestPrivateAgentStartRechecksPrivateRoomsAfterQuote(t *testing.T) {
	pw := newPrivateWorld(t, "private-agent-rooms-off", true)
	if pw == nil {
		return
	}
	_, err := pw.builtin(actorContext(pw.developer, auth.RoleDeveloper), "callsPolicySet", map[string]any{"siteId": pw.site, "cameraWatch": 1})
	require.NoError(t, err)
	camera := pw.camera("Front door")
	room := pw.saved("Garage", camera.ID)
	grant := delegationTestRequest(pw.callWorld)
	grant.Scopes = []string{"host", "join", "frames"}
	grant.ResourceIDs, grant.PrivateRoomIDs = []string{camera.ID}, []string{room.ID}
	grant.FramePaceSeconds, grant.FrameRecipient, grant.FrameDeclaration = 30, "Owner's own agent", callrules.CameraWatchDeclarationVersion
	grant.MaxParticipants = 8
	credential, _ := delegationTestGrant(t, pw.callWorld, pw.k, grant)
	quoted, err := pw.replica.Agent(context.Background(), pw.ref, credential, callrules.AgentRequest{Action: "quote", PrivateRoomID: room.ID})
	require.NoError(t, err)
	quote := quoted.(*callrules.CallQuote)
	_, err = pw.builtin(actorContext(pw.developer, auth.RoleDeveloper), "callsPolicySet", map[string]any{"siteId": pw.site, "privateRooms": 0})
	require.NoError(t, err)
	before := pw.snapshot()
	_, err = delegationTestAgent(t, pw.callWorld, pw.replica, context.Background(), pw.ref, credential, callrules.AgentRequest{Action: "start", PrivateRoomID: room.ID, QuoteID: quote.QuoteID, Name: "Scout", IdempotencyKey: "private-watch-start-after-rooms-off"})
	require.ErrorContains(t, err, "private_rooms_disabled")
	require.Equal(t, before, pw.snapshot(), "a quote cannot open a visit after private rooms are switched off")
}

func TestCameraWatchNotifyRechecksRevocationAfterDeliveryGate(t *testing.T) {
	w := newWatchWorld(t, true)
	if w == nil {
		return
	}
	sender := &watchSender{}
	w.svc = w.svc.WithInvitationSender(func() email.Sender { return sender })
	w.replica = w.replica.WithInvitationSender(func() email.Sender { return sender })
	_, err := w.svc.Account(context.Background(), w.ref, w.first.Token, &callrules.AccountRequest{Action: "report_address_begin", Email: "owner@example.test"})
	require.NoError(t, err)
	mail := sender.all()
	require.Len(t, mail, 1)
	code := regexp.MustCompile(`\b[0-9]{6}\b`).FindString(mail[0].TextBody)
	_, err = w.svc.Account(context.Background(), w.ref, w.first.Token, &callrules.AccountRequest{Action: "report_address_confirm", Code: code})
	require.NoError(t, err)
	_, err = w.act(w.svc, callrules.AgentRequest{Action: "view", Viewing: &callrules.CameraViewRequest{Action: "open", RoomID: w.entered.Call.ID, IntervalSeconds: 30}})
	require.NoError(t, err)

	probe := &watchAuthorityPauseEngine{Engine: w.replica.store.engine, entered: make(chan struct{}), resume: make(chan struct{})}
	w.replica.store.engine = probe
	t.Cleanup(func() { w.replica.store.engine = probe.Engine })
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	finished := make(chan error, 1)
	go func() {
		_, err := w.act(w.replica, callrules.AgentRequest{Action: "notify", Notify: &callrules.CameraNotifyRequest{RoomID: w.entered.Call.ID, Kind: "report", Text: "This report must lose its authority before delivery.", IdempotencyKey: "watch-revoked-before-gate-0001"}})
		finished <- err
	}()
	select {
	case <-probe.entered:
	case <-ctx.Done():
		t.Fatal("the notification did not reach its initial viewing read")
	}
	_, revokeErr := w.svc.Delegation(ctx, w.ref, w.first.Token, &callrules.DelegationRequest{Action: "revoke", GrantID: w.grantID})
	close(probe.resume)
	require.NoError(t, revokeErr)
	select {
	case err := <-finished:
		require.Error(t, err, "revoking the grant ended its seat or its notification authority")
	case <-ctx.Done():
		t.Fatal("the notification did not finish after its viewing read resumed")
	}
	require.Empty(t, sender.all()[1:], "a revoked grant sent no report")
	metadata, err := w.svc.store.cameraReport(context.Background(), w.privateWorld.owner, "", w.site, w.k.result.Session.KeyID)
	require.NoError(t, err)
	require.Empty(t, metadata.State.Notifications, "a revoked grant reserved no notification")
}

func TestCameraWatchReportsUseConfirmedSealedAddressAndIdempotentReceipts(t *testing.T) {
	w := newWatchWorld(t, true)
	if w == nil {
		return
	}
	sender := &watchSender{}
	w.svc = w.svc.WithInvitationSender(func() email.Sender { return sender })
	w.replica = w.replica.WithInvitationSender(func() email.Sender { return sender })
	address := "owner@example.test"
	_, err := w.svc.Account(context.Background(), w.ref, w.first.Token, &callrules.AccountRequest{Action: "report_address_begin", Email: address})
	require.NoError(t, err)
	mail := sender.all()
	require.Len(t, mail, 1)
	match := regexp.MustCompile(`\b[0-9]{6}\b`).FindString(mail[0].TextBody)
	require.Len(t, match, 6)
	_, err = w.svc.Account(context.Background(), w.ref, w.first.Token, &callrules.AccountRequest{Action: "report_address_confirm", Code: "000000"})
	require.Error(t, err)
	confirmed, err := w.svc.Account(context.Background(), w.ref, w.first.Token, &callrules.AccountRequest{Action: "report_address_confirm", Code: match})
	require.NoError(t, err)
	require.Equal(t, "confirmed", confirmed.ReportAddress.Status)
	require.NotContains(t, confirmed.ReportAddress.Masked, address)
	_, err = w.act(w.svc, callrules.AgentRequest{Action: "view", Viewing: &callrules.CameraViewRequest{Action: "open", RoomID: w.entered.Call.ID, IntervalSeconds: 30}})
	require.NoError(t, err)
	alert, err := w.act(w.svc, callrules.AgentRequest{Action: "notify", Notify: &callrules.CameraNotifyRequest{RoomID: w.entered.Call.ID, Kind: "alert", Text: "A person is at the back door in this still.", IdempotencyKey: "watch-alert-0001"}})
	require.NoError(t, err)
	require.Equal(t, "sent", alert.(callrules.CameraNotifyResult).Status)
	reportRequest := &callrules.CameraNotifyRequest{RoomID: w.entered.Call.ID, Kind: "report", Text: "Two stills showed the back door. This is a sampled watch, not a safety guarantee.", IdempotencyKey: "watch-report-0001"}
	report, err := w.act(w.replica, callrules.AgentRequest{Action: "notify", Notify: reportRequest})
	require.NoError(t, err)
	require.Equal(t, "sent", report.(callrules.CameraNotifyResult).Status)
	_, err = w.act(w.svc, callrules.AgentRequest{Action: "notify", Notify: reportRequest})
	require.NoError(t, err)
	mail = sender.all()
	require.Len(t, mail, 3, "the retry did not send again")
	require.Contains(t, mail[2].TextBody, "What Scout wrote")
	require.Contains(t, mail[2].TextBody, "Callkey keeps no pictures")
	require.Empty(t, mail[2].HTMLBody)
	metadata, err := w.svc.store.cameraReport(context.Background(), w.privateWorld.owner, "", w.site, w.k.result.Session.KeyID)
	require.NoError(t, err)
	require.Len(t, metadata.State.Notifications, 2, "the replay did not append another notification")
	for _, receipt := range metadata.State.Notifications {
		require.Equal(t, "sent", receipt.Status)
	}
	for _, concept := range []string{cameraReportConcept, cameraViewingConcept, invitationConcept} {
		for _, row := range w.rowsOf(concept) {
			encoded := rowString(row, "stateData") + rowString(row, "fingerprint")
			require.NotContains(t, encoded, address)
			require.NotContains(t, encoded, reportRequest.Text)
		}
	}
	currentViewing, err := w.svc.store.cameraViewing(context.Background(), w.privateWorld.owner, "", w.site, w.entered.Call.ID)
	require.NoError(t, err)
	require.NoError(t, w.svc.Host(context.Background(), w.owner, callrules.HostActionRequest{Action: callrules.HostRemove, Seat: currentViewing.State.AgentSeatID}))
	_, err = w.act(w.svc, callrules.AgentRequest{Action: "notify", Notify: &callrules.CameraNotifyRequest{RoomID: w.entered.Call.ID, Kind: "report", Text: "A removed agent cannot send this", IdempotencyKey: "watch-removed-0001"}})
	require.Error(t, err)
	deliveryID := watchMailPolicy.IntentPrefix + callrules.HistoryDigest(nil, "camera-notify", w.grantID, reportRequest.IdempotencyKey)
	require.NoError(t, w.svc.applyCameraReportFeedback(context.Background(), email.AzureDeliveryReport{DeliveryID: deliveryID, Email: "old-address@example.test", Status: "bounced"}))
	stillCurrent, err := w.svc.store.cameraReport(context.Background(), w.privateWorld.owner, "", w.site, w.k.result.Session.KeyID)
	require.NoError(t, err)
	require.Equal(t, "confirmed", stillCurrent.State.Status, "a previous address's bounce cannot block its replacement")
	require.NoError(t, w.svc.applyCameraReportFeedback(context.Background(), email.AzureDeliveryReport{DeliveryID: deliveryID, Email: address, Status: "bounced"}))
	_, err = w.act(w.svc, callrules.AgentRequest{Action: "notify", Notify: &callrules.CameraNotifyRequest{RoomID: w.entered.Call.ID, Kind: "report", Text: "A later report", IdempotencyKey: "watch-after-bounce-0001"}})
	require.Error(t, err)
}

// TestAgentsCameraWatchIsCheckedAgainstTheBookingsReserves is the camera-watch twin of
// TestPrivateVisitIsCheckedAgainstTheBookingsReserves: an agent opening an approved watch
// of a room with a camera (a 75-cent hour) needs the available balance to cover it, so it
// cannot take money an upcoming booking holds.
func TestAgentsCameraWatchIsCheckedAgainstTheBookingsReserves(t *testing.T) {
	pw := newPrivateWorld(t, "private-agent-watch-reserves", true)
	if pw == nil {
		return
	}
	_, err := pw.builtin(actorContext(pw.developer, auth.RoleDeveloper), "callsPolicySet", map[string]any{"siteId": pw.site, "cameraWatch": 1})
	require.NoError(t, err)
	camera := pw.camera("Front door")
	room := pw.saved("Garage", camera.ID)
	grant := delegationTestRequest(pw.callWorld)
	grant.Scopes = []string{"host", "join", "frames"}
	grant.ResourceIDs, grant.PrivateRoomIDs = []string{camera.ID}, []string{room.ID}
	grant.FramePaceSeconds, grant.FrameRecipient, grant.FrameDeclaration = 30, "Owner's own agent", callrules.CameraWatchDeclarationVersion
	grant.MaxParticipants = 8
	credential, _ := delegationTestGrant(t, pw.callWorld, pw.k, grant)
	lowerBalanceTo(t, pw.callWorld, pw.k.result.Account.KeyID, 100)
	booked, err := reserveBook(t, pw.callWorld, pw.svc, pw.k, pw.first, 4, 60, 3, "watch")
	require.NoError(t, err)
	require.Equal(t, amounts{100, 60, 40}, accountAmounts(t, pw.callWorld, pw.first))
	quoted, err := pw.replica.Agent(context.Background(), pw.ref, credential, callrules.AgentRequest{Action: "quote", PrivateRoomID: room.ID})
	require.NoError(t, err)
	quote := quoted.(*callrules.CallQuote)
	_, err = delegationTestAgent(t, pw.callWorld, pw.replica, context.Background(), pw.ref, credential, callrules.AgentRequest{Action: "start", PrivateRoomID: room.ID, QuoteID: quote.QuoteID, Name: "Scout", IdempotencyKey: "watch-reserve-start-0001"})
	require.Equal(t, "insufficient_balance", callrules.ReasonOf(err), "an agent's watch took money a booking holds: %v", err)
	require.NoError(t, pw.svc.Cancel(context.Background(), pw.first, booked.ID))
	_, err = delegationTestAgent(t, pw.callWorld, pw.replica, context.Background(), pw.ref, credential, callrules.AgentRequest{Action: "start", PrivateRoomID: room.ID, QuoteID: quote.QuoteID, Name: "Scout", IdempotencyKey: "watch-reserve-start-0002"})
	require.NoError(t, err)
}
