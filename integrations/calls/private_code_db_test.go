package calls

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
)

func createRoomCode(t *testing.T, pw *privateWorld, room callrules.PrivateRoomInfo, action string, guestLimit int, expiry string) callrules.PrivateRoomResult {
	t.Helper()
	out, err := pw.svc.PrivateRoom(context.Background(), pw.ref, pw.first.Token, callrules.PrivateRoomRequest{
		Action: action, ID: room.ID, ExpectedRevision: room.Revision, GuestLimit: guestLimit, Expiry: expiry,
	})
	require.NoError(t, err)
	return out
}

func joinRoomCode(svc *Service, pw *privateWorld, code string) (callrules.JoinResult, callrules.Session, error) {
	return svc.Join(context.Background(), pw.ref, nil, callrules.JoinBody{RoomCode: code, Name: "Guest", Confirm: confirmed})
}

func TestPrivateRoomCodeAdmitsOnlyCurrentGuestsWhileOwnerIsPresent(t *testing.T) {
	pw := newPrivateWorld(t, "private-code-admission", true)
	if pw == nil {
		return
	}
	camera := pw.camera("Front door")
	saved := pw.saved("Garage", camera.ID)
	created := createRoomCode(t, pw, saved, callrules.PrivateRoomCodeCreate, 2, "1h")
	require.Regexp(t, `^[0-9A-Z]{5}(?:-[0-9A-Z]{5}){4}$`, created.Code)
	require.Len(t, created.Rooms, 1)
	code := created.Rooms[0].Code
	require.NotNil(t, code)
	require.Equal(t, callrules.PrivateAccessCode, created.Rooms[0].Access)
	require.Equal(t, created.Code[len(created.Code)-4:], code.LastFour)
	require.Equal(t, 2, code.GuestLimit)
	require.Equal(t, 1, code.Generation)
	require.WithinDuration(t, time.Now().UTC().Add(time.Hour), code.ExpiresAt, 2*time.Minute)
	row := pw.row(privateRoomConcept, saved.ID)
	blob, err := json.Marshal(row)
	require.NoError(t, err)
	require.NotContains(t, string(blob), created.Code)
	require.NotContains(t, string(blob), memql.NormalizeAccessCode(created.Code))
	require.Equal(t, memql.AccessCodeDigest(created.Code), row["codeDigest"])
	require.NotContains(t, rowString(row, "stateData"), memql.AccessCodeDigest(created.Code))
	require.NotContains(t, rowString(row, "stateData"), created.Code)
	quote, err := pw.quote(pw.svc, pw.first, saved.ID)
	require.NoError(t, err)
	require.Equal(t, 6, quote.ParticipantLimit, "two owner seats, one approved agent, one camera and two guests")
	entered, owner := pw.entered(saved.ID)
	require.Empty(t, entered.Call.GuestToken)
	require.Empty(t, entered.Call.HostToken)

	before := pw.snapshot()
	_, _, err = joinRoomCode(pw.replica, pw, created.Code+"wrong")
	requireNothingHere(t, err, "a wrong code")
	require.Equal(t, before, pw.snapshot(), "a wrong code wrote or counted something")
	guest, guestSession, err := joinRoomCode(pw.replica, pw, created.Code)
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, guest.Outcome)
	require.NotEmpty(t, guestSession.Token)
	seats, err := pw.svc.store.seatsForRoom(context.Background(), pw.owner, "", entered.Call.ID)
	require.NoError(t, err)
	var guestSeat seatRow
	for _, seat := range seats {
		if seat.Identity == guest.Identity {
			guestSeat = seat
		}
	}
	require.Equal(t, 1, guestSeat.PrivateCodeGeneration)
	require.False(t, guestSeat.Host)
	_, err = pw.svc.SessionCall(context.Background(), guestSession)
	require.NoError(t, err)

	// The code holder cannot keep or reopen the room once its owner leaves.
	require.NoError(t, pw.svc.Leave(context.Background(), owner))
	_, _, err = joinRoomCode(pw.replica, pw, created.Code)
	requireRefusal(t, err, callrules.ErrConflict, callrules.ReasonRoomClosed, "a code with no owner present")
}

func TestPrivateRoomCodeSurvivesAnOrdinaryEditAndCurrentCodeReentry(t *testing.T) {
	pw := newPrivateWorld(t, "private-code-reentry", true)
	if pw == nil {
		return
	}
	saved := pw.saved("Garage", pw.camera("Front door").ID)
	created := createRoomCode(t, pw, saved, callrules.PrivateRoomCodeCreate, 2, "1d")
	edited := created.Rooms[0]
	spec := callrules.PrivateRoomSpec{Name: "Garage and workshop", Cameras: []string{edited.Cameras[0].ID}, VisitMinutes: 30, Access: callrules.PrivateAccessOwner}
	answer, err := pw.replica.PrivateRoom(context.Background(), pw.ref, pw.first.Token, callrules.PrivateRoomRequest{Action: callrules.PrivateRoomSave, ID: saved.ID, ExpectedRevision: edited.Revision, Room: &spec})
	require.NoError(t, err)
	require.Equal(t, callrules.PrivateAccessCode, answer.Rooms[0].Access)
	require.Equal(t, edited.Code, answer.Rooms[0].Code)
	require.Equal(t, memql.AccessCodeDigest(created.Code), pw.row(privateRoomConcept, saved.ID)["codeDigest"])

	entered, _ := pw.entered(saved.ID)
	_, session, err := joinRoomCode(pw.replica, pw, created.Code)
	require.NoError(t, err)
	require.NoError(t, pw.svc.Leave(context.Background(), session))
	rejoined, session, err := pw.replica.Join(context.Background(), pw.ref, &session, callrules.JoinBody{RoomCode: created.Code, Name: "Guest", Confirm: confirmed})
	require.NoError(t, err)
	seats, err := pw.svc.store.seatsForRoom(context.Background(), pw.owner, "", entered.Call.ID)
	require.NoError(t, err)
	var seat *seatRow
	for i := range seats {
		if seats[i].Identity == rejoined.Identity {
			seat = &seats[i]
		}
	}
	require.NotNil(t, seat)
	require.Equal(t, 1, seat.PrivateCodeGeneration)
	require.False(t, seat.Host)

	require.NoError(t, pw.svc.Leave(context.Background(), session))
	replaced := createRoomCode(t, pw, answer.Rooms[0], callrules.PrivateRoomCodeReplace, 2, "1d")
	_, _, err = pw.replica.Join(context.Background(), pw.ref, &session, callrules.JoinBody{RoomCode: replaced.Code, Name: "Guest", Confirm: confirmed})
	require.ErrorIs(t, err, callrules.ErrForbidden, "a removed session cannot be resurrected even with the replacement code")
	fresh, freshSession, err := joinRoomCode(pw.svc, pw, replaced.Code)
	require.NoError(t, err)
	require.NotEqual(t, rejoined.Identity, fresh.Identity)
	require.NotEqual(t, session.Token, freshSession.Token)
}

func TestPrivateRoomCodeReplacementAndDisableRemoveGuestSeats(t *testing.T) {
	pw := newPrivateWorld(t, "private-code-revoke", true)
	if pw == nil {
		return
	}
	saved := pw.saved("Garage", pw.camera("Front door").ID)
	created := createRoomCode(t, pw, saved, callrules.PrivateRoomCodeCreate, 1, "1d")
	entered, _ := pw.entered(saved.ID)
	guest, _, err := joinRoomCode(pw.replica, pw, created.Code)
	require.NoError(t, err)
	replaced := createRoomCode(t, pw, created.Rooms[0], callrules.PrivateRoomCodeReplace, 2, "7d")
	require.NotEqual(t, created.Code, replaced.Code)
	require.Equal(t, 3, replaced.Rooms[0].Revision)
	require.Equal(t, 2, replaced.Rooms[0].Code.Generation)
	require.Equal(t, 2, replaced.Rooms[0].Code.GuestLimit)
	require.Contains(t, pw.media.removals(), fakeMediaRemoval{Server: BootstrapMediaServerID, Room: entered.Call.ID, Identity: guest.Identity})
	_, _, err = joinRoomCode(pw.replica, pw, created.Code)
	requireNothingHere(t, err, "the replaced code")
	second, _, err := joinRoomCode(pw.replica, pw, replaced.Code)
	require.NoError(t, err)
	disabled := createRoomCode(t, pw, replaced.Rooms[0], callrules.PrivateRoomCodeDisable, 0, "")
	require.Equal(t, callrules.PrivateAccessOwner, disabled.Rooms[0].Access)
	require.Nil(t, disabled.Rooms[0].Code)
	require.Contains(t, pw.media.removals(), fakeMediaRemoval{Server: BootstrapMediaServerID, Room: entered.Call.ID, Identity: second.Identity})
	_, _, err = joinRoomCode(pw.replica, pw, replaced.Code)
	requireNothingHere(t, err, "the disabled code")
}

func TestPrivateRoomCodeGuestMediaIsMicrophoneAndDataOnly(t *testing.T) {
	seat := seatRow{Kind: string(callrules.KindPerson), Identity: "guest-identity", DisplayName: "Guest", PrivateCodeGeneration: 1}
	answer, err := admitted(MediaServer{PublicURL: "https://media.example.test"}, MediaCredential{Key: passKey, Secret: passSecret}, "private-room", seat, callrules.Policy{PassTTL: 2 * time.Minute}, true, "admission-proof")
	require.NoError(t, err)
	claims, _, _ := decodePass(t, answer.Pass)
	require.NotNil(t, claims.Video)
	require.True(t, claims.Video.GetCanPublish())
	require.True(t, claims.Video.GetCanSubscribe())
	require.False(t, claims.Video.GetCanPublishData(), "application chat uses the audited message route, not arbitrary peer data")
	require.Equal(t, []string{"microphone"}, claims.Video.CanPublishSources)
	require.False(t, answer.Host)
	require.False(t, claims.Video.RoomAdmin)
	require.False(t, claims.Video.Recorder)

	pw := newPrivateWorld(t, "private-code-grants", true)
	if pw == nil {
		return
	}
	camera := pw.camera("Front door")
	saved := pw.saved("Garage", camera.ID)
	created := createRoomCode(t, pw, saved, callrules.PrivateRoomCodeCreate, 1, "1h")
	entered, owner := pw.entered(saved.ID)
	_, err = pw.live(pw.svc, owner, entered.Call.ID, camera, "start")
	require.NoError(t, err)
	guest, guestSession, err := joinRoomCode(pw.replica, pw, created.Code)
	require.NoError(t, err)
	room, err := pw.svc.store.roomByID(context.Background(), pw.owner, "", entered.Call.ID)
	require.NoError(t, err)
	seats, err := pw.svc.store.seatsForRoom(context.Background(), pw.owner, "", entered.Call.ID)
	require.NoError(t, err)
	var current seatRow
	for _, candidate := range seats {
		if candidate.Identity == guest.Identity {
			current = candidate
		}
	}
	require.Equal(t, 1, current.PrivateCodeGeneration)
	binding := mediaSignalBinding{SeatID: current.ID, Identity: current.Identity, Kind: current.Kind}
	grant, err := pw.replica.currentMediaGrantForSeats(context.Background(), *room, binding, &seats)
	require.NoError(t, err)
	require.True(t, grant.CanPublish)
	require.False(t, grant.CanPublishData)
	require.True(t, grant.CanSubscribe)
	require.Equal(t, []string{"microphone"}, grant.Sources)
	widened := presentationGrant(grant, &presentationIntent{Active: true, Audience: callrules.PublicationPermissions{Microphone: true, Camera: true, ScreenShare: true}}, current, pw.clock.Now())
	require.Equal(t, []string{"microphone"}, widened.Sources)
	require.NotContains(t, widened.Sources, "camera")
	require.NotContains(t, widened.Sources, "screen_share")
	require.NotContains(t, widened.Sources, "screen_share_audio")

	metadata := pw.svc.privateRoomCall(context.Background(), *room, current, seats)
	require.Empty(t, metadata.Cameras)
	require.Nil(t, metadata.Code)
	require.Equal(t, "Front door", metadata.LiveCameraLabel)
	_, err = pw.svc.SessionCall(context.Background(), guestSession)
	require.NoError(t, err)
	pw.media.setPresent(entered.Call.ID, MediaParticipant{Identity: entered.Join.Identity, SID: "PA_owner"}, MediaParticipant{Identity: guest.Identity, SID: "PA_guest"})
	backend, err := pw.svc.backendFor(context.Background(), *room)
	require.NoError(t, err)
	messages := &messageTestMedia{MediaBackend: backend}
	pw.svc.media = func(MediaServer, MediaCredential) (MediaBackend, error) { return messages, nil }
	message, err := pw.svc.Message(context.Background(), guestSession, messageAsk(t, pw.callWorld, guestSession, 1, "private code guest chat"))
	require.NoError(t, err)
	require.Equal(t, "published", message.Status)
}

func TestPrivateRoomCodeExpiryKeepsTheSameCodeAndRevokesItsGuests(t *testing.T) {
	pw := newPrivateWorld(t, "private-code-retime", true)
	if pw == nil {
		return
	}
	saved := pw.saved("Garage", pw.camera("Front door").ID)
	created := createRoomCode(t, pw, saved, callrules.PrivateRoomCodeCreate, 1, "1h")
	entered, _ := pw.entered(saved.ID)
	guest, _, err := joinRoomCode(pw.replica, pw, created.Code)
	require.NoError(t, err)
	before := pw.row(privateRoomConcept, saved.ID)
	digest := rowString(before, "codeDigest")
	var oldState privateRoomState
	require.NoError(t, json.Unmarshal([]byte(rowString(before, "stateData")), &oldState))

	retimed := createRoomCode(t, pw, created.Rooms[0], callrules.PrivateRoomCodeExpiry, 0, "30d")
	require.Empty(t, retimed.Code, "changing an expiry must not reveal or mint a code")
	require.Equal(t, callrules.PrivateAccessCode, retimed.Rooms[0].Access)
	require.Equal(t, oldState.CodeGeneration, retimed.Rooms[0].Code.Generation)
	require.Equal(t, oldState.GuestLimit, retimed.Rooms[0].Code.GuestLimit)
	require.Equal(t, 0, retimed.Rooms[0].Code.Guests)
	require.WithinDuration(t, pw.clock.Now().Add(30*24*time.Hour), retimed.Rooms[0].Code.ExpiresAt, time.Second)
	after := pw.row(privateRoomConcept, saved.ID)
	require.Equal(t, digest, rowString(after, "codeDigest"))
	var newState privateRoomState
	require.NoError(t, json.Unmarshal([]byte(rowString(after, "stateData")), &newState))
	require.Equal(t, oldState.CodeGeneration, newState.CodeGeneration)
	require.Equal(t, oldState.CodeHint, newState.CodeHint)
	require.Equal(t, oldState.GuestLimit, newState.GuestLimit)
	require.Contains(t, pw.media.removals(), fakeMediaRemoval{Server: BootstrapMediaServerID, Room: entered.Call.ID, Identity: guest.Identity})
	_, _, err = joinRoomCode(pw.replica, pw, created.Code)
	require.NoError(t, err, "the same code remains usable at its new expiry")
}

func TestPrivateRoomCodeExpiryClosesGuests(t *testing.T) {
	pw := newPrivateWorld(t, "private-code-expiry", true)
	if pw == nil {
		return
	}
	saved := pw.saved("Garage", pw.camera("Front door").ID)
	created := createRoomCode(t, pw, saved, callrules.PrivateRoomCodeCreate, 1, "1h")
	entered, _ := pw.entered(saved.ID)
	guest, _, err := joinRoomCode(pw.replica, pw, created.Code)
	require.NoError(t, err)
	pw.clock.Advance(time.Hour + time.Second)
	_, _, err = joinRoomCode(pw.replica, pw, created.Code)
	requireRefusal(t, err, callrules.ErrEnded, "code_expired", "the expired code")
	require.Contains(t, pw.media.removals(), fakeMediaRemoval{Server: BootstrapMediaServerID, Room: entered.Call.ID, Identity: guest.Identity})
}

// TestACodeGuestBehindAFullMediaServerWaitsInLineNotAtTheLock: a guest who came in by a
// private room's code and was queued behind a full media server passes the visit's lock on
// its own polls as its join did (capacity_open.go codeGuestPassesLock): it waits in the
// server's line for a seat, told "capacity", rather than behind the lock its code opens,
// told "locked", and is admitted on its next poll once a seat frees. The visit's media
// server has two seats: the owner takes one and a neighbour's call the other.
func TestACodeGuestBehindAFullMediaServerWaitsInLineNotAtTheLock(t *testing.T) {
	cw, k, c := commerceOver(t, newCallWorld(t, "private-code-full", 2))
	pw := privateWorldOver(t, cw, k, c, true)
	if pw == nil {
		return
	}
	ctx := context.Background()
	saved := pw.saved("Garage")
	created := createRoomCode(t, pw, saved, callrules.PrivateRoomCodeCreate, 1, "1h")
	pw.entered(saved.ID)
	neighbour := pw.neighbour()
	pw.ordinaryCall(neighbour)

	joined, guest, err := joinRoomCode(pw.replica, pw, created.Code)
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeQueue, joined.Outcome, "a code guest was seated on a full media server: %+v", joined)
	require.Equal(t, "capacity", joined.Reason)
	polled, err := pw.svc.Queue(ctx, guest)
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeQueue, polled.Outcome, "a queued code guest was held behind the lock its code opens: %+v", polled)
	require.Equal(t, "capacity", polled.Reason)

	seated, err := pw.svc.Session(ctx, pw.ref, neighbour.result.Session.Token)
	require.NoError(t, err)
	require.NoError(t, pw.svc.Leave(ctx, seated))
	polled, err = pw.replica.Queue(ctx, guest)
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, polled.Outcome, "the code guest still waits once a seat freed: %+v", polled)
}
