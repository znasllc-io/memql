package calls

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"
	"github.com/znasllc-io/memql/component/auth"
	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
)

// private_rooms_db_test.go -- saved private rooms and the visits they open
// (private_rooms.go, private_visit.go), against a real engine and a real database, on TWO
// service instances over that one database. Design record: memql-callkey
// docs/design/2026-12-01-private-rooms.md, build step 1 (the room for its owner alone).
// The record's never table has a test per row in private_never_db_test.go; this file
// holds the fixture they share and the tests of what a room and a visit ARE.
//
// WHY TWO INSTANCES. Nothing about a private room may live in a replica's memory: who
// may enter, what a room names and whether its visit is open are rows. So each test
// makes a decision on one instance (pw.svc) and asks the other (pw.replica), which has
// its own Service and its own write-gate pool and shares only the database.
//
// Postgres-gated: an unreachable database skips, and MEMQL_REQUIRE_DB=1 turns the skip
// into a failure.

// privateWorld is one test's deployable with private rooms: a funded, age-checked Callkey
// signed in with its Passkey, a second service instance, and a fake for the gateway a
// camera's ingress is made on.
type privateWorld struct {
	*callWorld
	k accountTestKey
	// first is the owner's session on their first device: the one that registered the
	// Callkey, whose Passkey check is as old as the registration until a test moves the clock.
	first   callrules.Session
	replica *Service
	sources *resourceProviderFake
	nonce   int
}

// newPrivateWorld builds the world. With on false the deployable's privateRooms switch is
// left as it ships, off.
func newPrivateWorld(t *testing.T, name string, on bool) *privateWorld {
	t.Helper()
	cw, k, c := commerceFixture(t, name)
	return privateWorldOver(t, cw, k, c, on)
}

// newLedgerPrivateWorld is newPrivateWorld over a ledger world (newLedgerWorld): its
// capacity is exactly the given seats, for a test about the capacity ledger.
func newLedgerPrivateWorld(t *testing.T, name string, seats int) *privateWorld {
	t.Helper()
	cw, k, c := ledgerCommerceFixture(t, name, seats)
	return privateWorldOver(t, cw, k, c, true)
}

func privateWorldOver(t *testing.T, cw *callWorld, k accountTestKey, c *CommerceConfig, on bool) *privateWorld {
	t.Helper()
	if cw == nil {
		return nil
	}
	t.Cleanup(func() {
		for _, site := range cw.sites {
			_, _ = cw.db.NewDelete().TableExpr(`"MemoryNodes"`).
				Where("concept IN (?)", bun.In([]string{privateRoomConcept, resourceConcept, processingConcept, mediaSignalConcept, historyConcept})).
				Where("payload->>'siteId' = ?", siteConcept+":"+site).Exec(context.Background())
		}
	})
	if on {
		_, err := cw.builtin(actorContext(cw.developer, auth.RoleDeveloper), "callsPolicySet", map[string]any{"siteId": cw.site, "privateRooms": 1})
		require.NoError(t, err)
	}
	// Credit and a passed age check: a room with cameras uses a source, which needs both.
	commerceVerified(t, cw, k)
	sources := &resourceProviderFake{values: map[string]*ResourceIngress{}}
	installResourceFake(cw.svc, sources)
	replica := questionReplica(t, cw, c, 0)
	replica.testerCodes = cw.svc.testerCodes
	installResourceFake(replica, sources)
	return &privateWorld{callWorld: cw, k: k, first: *k.result.Session, replica: replica, sources: sources}
}

// next is a fresh operation id for whatever a test does next.
func (pw *privateWorld) next(what string) string {
	pw.nonce++
	return fmt.Sprintf("private-%s-%06d", what, pw.nonce)
}

// camera registers one source in the owner's library.
func (pw *privateWorld) camera(label string) callrules.ResourceInfo {
	pw.t.Helper()
	return pw.cameraOf(pw.first, label)
}

// cameraOf registers one source in the library of a session's own Callkey.
func (pw *privateWorld) cameraOf(sess callrules.Session, label string) callrules.ResourceInfo {
	pw.t.Helper()
	spec := resourceTestSpec()
	spec.Label, spec.Kind = label, "camera"
	out, err := pw.svc.Resource(context.Background(), pw.ref, sess.Token, callrules.ResourceRequest{Action: "register", RequestID: pw.next("camera"), Resource: &spec})
	require.NoError(pw.t, err)
	return out.Resources[len(out.Resources)-1]
}

// saved creates one room on the first instance and answers it as its owner reads it.
func (pw *privateWorld) saved(name string, cameras ...string) callrules.PrivateRoomInfo {
	pw.t.Helper()
	out, err := pw.svc.PrivateRoom(context.Background(), pw.ref, pw.first.Token, callrules.PrivateRoomRequest{
		Action: callrules.PrivateRoomSave, RequestID: pw.next("room"), Room: &callrules.PrivateRoomSpec{Name: name, Cameras: cameras},
	})
	require.NoError(pw.t, err)
	for _, room := range out.Rooms {
		if room.Name == name {
			return room
		}
	}
	pw.t.Fatalf("the saved room %q is not in its owner's list: %+v", name, out.Rooms)
	return callrules.PrivateRoomInfo{}
}

// rooms is the owner's list, as one instance answers it.
func (pw *privateWorld) rooms(svc *Service, sess callrules.Session) []callrules.PrivateRoomInfo {
	pw.t.Helper()
	out, err := svc.PrivateRoom(context.Background(), pw.ref, sess.Token, callrules.PrivateRoomRequest{Action: callrules.PrivateRoomList})
	require.NoError(pw.t, err)
	return out.Rooms
}

// quote asks one instance to price a visit of a room for a session.
func (pw *privateWorld) quote(svc *Service, sess callrules.Session, roomID string) (*callrules.CallQuote, error) {
	out, err := svc.Account(context.Background(), pw.ref, sess.Token, &callrules.AccountRequest{Action: "quote_call", AccountID: pw.k.result.Account.AccountID, PrivateRoomID: roomID})
	return out.Quote, err
}

// enter opens a visit of a room: a quote, then a start that names the room, on one instance.
func (pw *privateWorld) enter(svc *Service, sess callrules.Session, roomID string) (callrules.StartResult, error) {
	quote, err := pw.quote(svc, sess, roomID)
	if err != nil {
		return callrules.StartResult{}, err
	}
	return svc.Start(context.Background(), sess, callrules.StartBody{Name: "Owner", Confirm: confirmed, QuoteID: quote.QuoteID, IdempotencyKey: pw.next("visit"), PrivateRoomID: roomID})
}

// entered is a visit the owner opened on the first instance and was admitted to, with
// the owner's session as it stands afterwards (seated).
func (pw *privateWorld) entered(roomID string) (callrules.StartResult, callrules.Session) {
	pw.t.Helper()
	start, err := pw.enter(pw.svc, pw.first, roomID)
	require.NoError(pw.t, err)
	require.Equal(pw.t, callrules.OutcomeAdmit, start.Join.Outcome, "the owner was not admitted to their own room: %+v", start.Join)
	sess, err := pw.svc.Session(context.Background(), pw.ref, pw.first.Token)
	require.NoError(pw.t, err)
	return start, sess
}

// signIn is the owner on another device: a new Passkey sign-in, seated nowhere.
func (pw *privateWorld) signIn() callrules.Session {
	pw.t.Helper()
	signed, err := accountAssert(pw.t, pw.callWorld, pw.k, "", "login", "")
	require.NoError(pw.t, err)
	return *signed.Session
}

// joinRoom is a join that names a saved private room, on one instance.
func (pw *privateWorld) joinRoom(svc *Service, sess *callrules.Session, roomID string) (callrules.JoinResult, callrules.Session, error) {
	return svc.Join(context.Background(), pw.ref, sess, callrules.JoinBody{PrivateRoomID: roomID, Name: "Owner again", Confirm: confirmed})
}

// live starts one of the room's cameras from a session's owner seat, on one instance.
func (pw *privateWorld) live(svc *Service, sess callrules.Session, callID string, camera callrules.ResourceInfo, action string) (callrules.ResourceResult, error) {
	return svc.Resource(context.Background(), pw.ref, sess.Token, callrules.ResourceRequest{
		Action: action, ResourceID: camera.ID, RoomID: callID, ExpectedRevision: camera.Revision, RequestID: pw.next("lease"),
	})
}

// snapshot is everything a refused request must leave alone: how many session, key, seat,
// queue entry and room rows the site has, and each room's join count. A request that
// wrote any of them, or was counted as a join attempt, changes it.
func (pw *privateWorld) snapshot() string {
	pw.t.Helper()
	counts := ""
	for _, concept := range []string{sessionConcept, keyConcept, seatConcept, queueEntryConcept, roomConcept, invitationLinkConcept, scheduledCallConcept} {
		rows := pw.rowsOf(concept)
		versions := 0
		for rowID := range rows {
			versions += pw.versions(concept, rowID)
		}
		counts += fmt.Sprintf("%s=%d/%d ", concept, len(rows), versions)
	}
	return counts
}

// requireNothingHere is the one answer a private room gives anybody who is not its own
// signed-in Callkey: the miss a link that opens nothing gets, with no reason.
func requireNothingHere(t *testing.T, err error, what string) {
	t.Helper()
	require.ErrorIs(t, err, callrules.ErrNotFound, "%s was not answered as a miss: %v", what, err)
	require.Empty(t, callrules.ReasonOf(err), "%s was told a reason, which a miss never carries", what)
}

// requireRefusal checks a refusal's class and its reason, and says what was refused.
func requireRefusal(t *testing.T, err error, class error, reason, what string) {
	t.Helper()
	require.ErrorIs(t, err, class, "%s: %v", what, err)
	require.Equal(t, reason, callrules.ReasonOf(err), "%s: %v", what, err)
}

// ---------------------------------------------------------------------------
// the saved room
// ---------------------------------------------------------------------------

// TestPrivateRoomsAreSavedListedAndRemoved: a Callkey's own signed-in session saves a
// room, edits it and removes it, each decision made on one instance and read on the
// other; the rows hold a derived id, the definition and no secret; a create is answered
// again for the same request and refused for another definition; a camera must be a
// source of the owner's own library; and a removed room's id is never given to a new room.
func TestPrivateRoomsAreSavedListedAndRemoved(t *testing.T) {
	pw := newPrivateWorld(t, "private-saved", true)
	if pw == nil {
		return
	}
	ctx := context.Background()
	front, back := pw.camera("Front door"), pw.camera("Back yard")

	create := callrules.PrivateRoomRequest{Action: callrules.PrivateRoomSave, RequestID: pw.next("room"), Room: &callrules.PrivateRoomSpec{Name: "  Garage  ", Cameras: []string{back.ID, front.ID}}}
	out, err := pw.svc.PrivateRoom(ctx, pw.ref, pw.first.Token, create)
	require.NoError(t, err)
	require.Len(t, out.Rooms, 1)
	garage := out.Rooms[0]
	require.Regexp(t, privateRoomIDShape, garage.ID)
	require.Equal(t, "Garage", garage.Name)
	require.Equal(t, callrules.PrivateRoomDefaultMinutes, garage.VisitMinutes, "a room that names no length does not take the record's hour")
	require.Equal(t, callrules.PrivateAccessOwner, garage.Access)
	require.Equal(t, 1, garage.Revision)
	require.False(t, garage.Open)
	require.Len(t, garage.Cameras, 2)
	require.Equal(t, []string{back.ID, front.ID}, []string{garage.Cameras[0].ID, garage.Cameras[1].ID}, "the cameras are not in the room's order")
	require.Equal(t, "Back yard", garage.Cameras[0].Label)
	require.Equal(t, callrules.CurrentPrivateRoomLimits(), out.Limits)

	// The rows: the room at its derived id and the Callkey's list at its own, both the
	// site owner's, with the definition and nothing a stranger could present.
	stored := pw.row(privateRoomConcept, garage.ID)
	require.Equal(t, privateRoomKindRoom, stored["kind"])
	require.Equal(t, privateRoomActive, stored["status"])
	require.Equal(t, pw.k.result.Account.KeyID, bare(stored["keyId"]))
	require.Equal(t, pw.owner, bare(stored["ownerUserId"]))
	index := pw.row(privateRoomConcept, privateRoomIndexID(pw.site, pw.k.result.Account.KeyID))
	require.Equal(t, privateRoomKindIndex, index["kind"])
	require.Contains(t, index["stateData"], garage.ID)

	// The create's reply was lost and it is sent again, to the other instance: the room
	// it made, and no second one.
	again, err := pw.replica.PrivateRoom(ctx, pw.ref, pw.first.Token, create)
	require.NoError(t, err)
	require.Len(t, again.Rooms, 1)
	require.Equal(t, garage.ID, again.Rooms[0].ID)
	require.Equal(t, 1, pw.versions(privateRoomConcept, garage.ID), "a retried create wrote the room again")
	// The same request id for another definition is a conflict, and writes nothing.
	other := create
	other.Room = &callrules.PrivateRoomSpec{Name: "Shed"}
	_, err = pw.replica.PrivateRoom(ctx, pw.ref, pw.first.Token, other)
	requireRefusal(t, err, callrules.ErrConflict, callrules.ReasonPrivateRoomRequest, "a request id used for another room")

	// A camera is a source of the owner's own library, named by its id and nothing else.
	_, err = pw.svc.PrivateRoom(ctx, pw.ref, pw.first.Token, callrules.PrivateRoomRequest{Action: callrules.PrivateRoomSave, RequestID: pw.next("room"), Room: &callrules.PrivateRoomSpec{Name: "Attic", Cameras: []string{"rtsp-address-of-a-camera"}}})
	requireRefusal(t, err, callrules.ErrConflict, callrules.ReasonPrivateRoomCamera, "a camera that is no source of the library")

	// An edit made on the second instance is what the first one lists.
	edit := callrules.PrivateRoomRequest{Action: callrules.PrivateRoomSave, ID: garage.ID, ExpectedRevision: 1, Room: &callrules.PrivateRoomSpec{Name: "Garage door", Cameras: []string{front.ID}, VisitMinutes: 30, Insights: true}}
	_, err = pw.replica.PrivateRoom(ctx, pw.ref, pw.first.Token, edit)
	require.NoError(t, err)
	listed := pw.rooms(pw.svc, pw.first)
	require.Len(t, listed, 1)
	require.Equal(t, "Garage door", listed[0].Name)
	require.Equal(t, 30, listed[0].VisitMinutes)
	require.True(t, listed[0].Insights)
	require.Equal(t, 2, listed[0].Revision)
	require.Len(t, listed[0].Cameras, 1)
	// The same edit again changes nothing; an edit decided from the old revision is refused.
	edit.ExpectedRevision = 2
	_, err = pw.svc.PrivateRoom(ctx, pw.ref, pw.first.Token, edit)
	require.NoError(t, err)
	require.Equal(t, 2, pw.versions(privateRoomConcept, garage.ID), "an edit that changed nothing wrote a version")
	stale := callrules.PrivateRoomRequest{Action: callrules.PrivateRoomSave, ID: garage.ID, ExpectedRevision: 1, Room: &callrules.PrivateRoomSpec{Name: "Old tab"}}
	_, err = pw.svc.PrivateRoom(ctx, pw.ref, pw.first.Token, stale)
	requireRefusal(t, err, callrules.ErrConflict, callrules.ReasonPrivateRoomRevision, "an edit from a stale revision")

	// A source that leaves the library is no longer one of the room's cameras to show.
	_, err = pw.svc.Resource(ctx, pw.ref, pw.first.Token, callrules.ResourceRequest{Action: "unregister", ResourceID: front.ID, ExpectedRevision: front.Revision})
	require.NoError(t, err)
	require.Empty(t, pw.rooms(pw.replica, pw.first)[0].Cameras)

	// ANOTHER CALLKEY of the same deployable, signed in with its own Passkey, sees none of
	// this and can touch none of it: every answer is its own empty list or a miss.
	neighbour := accountRegister(t, pw.callWorld, newSoftwareAuthenticator(t))
	require.Empty(t, pw.rooms(pw.replica, *neighbour.result.Session))
	for name, req := range map[string]callrules.PrivateRoomRequest{
		"an edit":    {Action: callrules.PrivateRoomSave, ID: garage.ID, ExpectedRevision: 2, Room: &callrules.PrivateRoomSpec{Name: "Mine now"}},
		"a removal":  {Action: callrules.PrivateRoomRemove, ID: garage.ID, ExpectedRevision: 2},
		"an unknown": {Action: callrules.PrivateRoomRemove, ID: privateRoomID(pw.site, "nobody", "nothing"), ExpectedRevision: 1},
	} {
		_, err := pw.replica.PrivateRoom(ctx, pw.ref, neighbour.result.Session.Token, req)
		requireNothingHere(t, err, name+" of another Callkey's room")
	}
	require.Equal(t, "Garage door", pw.rooms(pw.svc, pw.first)[0].Name)

	// A removal on the first instance: the second lists nothing, the row stays as a
	// removed one, and its id is taken for good, so the request that made it makes no new room.
	_, err = pw.svc.PrivateRoom(ctx, pw.ref, pw.first.Token, callrules.PrivateRoomRequest{Action: callrules.PrivateRoomRemove, ID: garage.ID, ExpectedRevision: 2})
	require.NoError(t, err)
	require.Empty(t, pw.rooms(pw.replica, pw.first))
	require.Equal(t, privateRoomRemoved, pw.row(privateRoomConcept, garage.ID)["status"])
	_, err = pw.replica.PrivateRoom(ctx, pw.ref, pw.first.Token, create)
	requireRefusal(t, err, callrules.ErrConflict, callrules.ReasonPrivateRoomRequest, "the request id of a removed room")
	_, err = pw.quote(pw.replica, pw.first, garage.ID)
	requireNothingHere(t, err, "a quote for a removed room")
}

// TestACallkeyKeepsAtMostEightPrivateRooms: the ninth is refused, on whichever instance
// it is asked, and a removal makes room for one more. A list that names a room which was
// never written, as a create cut short leaves it, is read without it and counted without it.
func TestACallkeyKeepsAtMostEightPrivateRooms(t *testing.T) {
	pw := newPrivateWorld(t, "private-eight", true)
	if pw == nil {
		return
	}
	ctx := context.Background()
	// A create cut short between its two writes: the list names a room with no row.
	keyID := pw.k.result.Account.KeyID
	dangling := privateRoomID(pw.site, keyID, "a-create-that-never-finished")
	index, err := pw.calls.store.privateRoomIndexFor(ctx, pw.owner, "", pw.site, keyID)
	require.NoError(t, err)
	index.Rooms = []string{dangling}
	require.NoError(t, pw.calls.store.savePrivateRoomIndex(ctx, index, pw.clock.Now()))
	require.Empty(t, pw.rooms(pw.replica, pw.first), "a room that was never written is listed")

	var last callrules.PrivateRoomInfo
	for i := range callrules.MaxPrivateRooms {
		svc := pw.svc
		if i%2 == 1 {
			svc = pw.replica
		}
		out, err := svc.PrivateRoom(ctx, pw.ref, pw.first.Token, callrules.PrivateRoomRequest{Action: callrules.PrivateRoomSave, RequestID: pw.next("room"), Room: &callrules.PrivateRoomSpec{Name: fmt.Sprintf("Room %d", i+1)}})
		require.NoError(t, err, "room %d of eight was refused", i+1)
		require.Len(t, out.Rooms, i+1)
		last = out.Rooms[i]
	}
	listed := pw.rooms(pw.replica, pw.first)
	require.Len(t, listed, callrules.MaxPrivateRooms)
	require.Equal(t, "Room 1", listed[0].Name, "the list is not in the order the rooms were made")
	require.NotContains(t, pw.row(privateRoomConcept, privateRoomIndexID(pw.site, keyID))["stateData"], dangling, "the next save of the list kept the room that was never written")

	ninth := callrules.PrivateRoomRequest{Action: callrules.PrivateRoomSave, RequestID: pw.next("room"), Room: &callrules.PrivateRoomSpec{Name: "Room 9"}}
	for name, svc := range map[string]*Service{"the first instance": pw.svc, "the second instance": pw.replica} {
		_, err := svc.PrivateRoom(ctx, pw.ref, pw.first.Token, ninth)
		requireRefusal(t, err, callrules.ErrConflict, callrules.ReasonPrivateRoomLimit, "a ninth room on "+name)
	}
	_, err = pw.replica.PrivateRoom(ctx, pw.ref, pw.first.Token, callrules.PrivateRoomRequest{Action: callrules.PrivateRoomRemove, ID: last.ID, ExpectedRevision: last.Revision})
	require.NoError(t, err)
	out, err := pw.svc.PrivateRoom(ctx, pw.ref, pw.first.Token, ninth)
	require.NoError(t, err)
	require.Len(t, out.Rooms, callrules.MaxPrivateRooms)
}

// TestPrivateRoomRequestsAreHeldToTheirShape: an action takes its own fields and no
// others, and a malformed one is refused before anything is read or written.
func TestPrivateRoomRequestsAreHeldToTheirShape(t *testing.T) {
	pw := newPrivateWorld(t, "private-shape", true)
	if pw == nil {
		return
	}
	room := pw.saved("Garage")
	spec := &callrules.PrivateRoomSpec{Name: "Shed"}
	before := len(pw.rowsOf(privateRoomConcept))
	for name, req := range map[string]callrules.PrivateRoomRequest{
		"no action":                         {},
		"an unknown action":                 {Action: "share"},
		"a list that names a room":          {Action: callrules.PrivateRoomList, ID: room.ID},
		"a save with no room":               {Action: callrules.PrivateRoomSave, RequestID: "private-room-shape-0001"},
		"a create with no request id":       {Action: callrules.PrivateRoomSave, Room: spec},
		"a create with a short request id":  {Action: callrules.PrivateRoomSave, RequestID: "short", Room: spec},
		"a create that names a revision":    {Action: callrules.PrivateRoomSave, RequestID: "private-room-shape-0002", ExpectedRevision: 1, Room: spec},
		"an edit with a request id":         {Action: callrules.PrivateRoomSave, ID: room.ID, ExpectedRevision: 1, RequestID: "private-room-shape-0003", Room: spec},
		"an edit with no revision":          {Action: callrules.PrivateRoomSave, ID: room.ID, Room: spec},
		"an edit of an id of another shape": {Action: callrules.PrivateRoomSave, ID: "garage", ExpectedRevision: 1, Room: spec},
		"a removal that carries a room":     {Action: callrules.PrivateRoomRemove, ID: room.ID, ExpectedRevision: 1, Room: spec},
		"a removal with no revision":        {Action: callrules.PrivateRoomRemove, ID: room.ID},
		"a name that is blank":              {Action: callrules.PrivateRoomSave, RequestID: "private-room-shape-0004", Room: &callrules.PrivateRoomSpec{Name: "  "}},
		"a visit of twenty minutes":         {Action: callrules.PrivateRoomSave, RequestID: "private-room-shape-0005", Room: &callrules.PrivateRoomSpec{Name: "Shed", VisitMinutes: 20}},
		"access by a code":                  {Action: callrules.PrivateRoomSave, RequestID: "private-room-shape-0006", Room: &callrules.PrivateRoomSpec{Name: "Shed", Access: "code"}},
	} {
		_, err := pw.replica.PrivateRoom(context.Background(), pw.ref, pw.first.Token, req)
		require.ErrorIs(t, err, callrules.ErrInvalid, "%s was not refused as malformed: %v", name, err)
	}
	require.Len(t, pw.rowsOf(privateRoomConcept), before, "a malformed request wrote a row")
}

// ---------------------------------------------------------------------------
// the visit
// ---------------------------------------------------------------------------

// TestAVisitIsConfiguredFromItsSavedRoom: the engine works a visit's configuration out
// from the saved room and a request cannot widen it. The quote names the room in place
// of a configuration and is refused with one beside it; the start is held to that quote
// and to the room as it stands; the call is an ordinary metered one, named for its room,
// with the reserve the record's Money section gives.
func TestAVisitIsConfiguredFromItsSavedRoom(t *testing.T) {
	pw := newPrivateWorld(t, "private-configured", true)
	if pw == nil {
		return
	}
	ctx := context.Background()
	front := pw.camera("Front door")
	plain, watched := pw.saved("Study"), pw.saved("Garage", front.ID)
	account := pw.k.result.Account.AccountID

	// A room with no cameras: two owner seats and the one approved-agent place. The
	// full three-place hour reserves 45 cents; actual use still meters connected seats.
	quote, err := pw.quote(pw.svc, pw.first, plain.ID)
	require.NoError(t, err)
	require.Equal(t, callrules.CallConfiguration{ParticipantLimit: 3, DurationMinutes: 60, RateVersion: callrules.PreviewRateVersion}, quote.CallConfiguration)
	require.Equal(t, plain.ID, quote.PrivateRoomID)
	require.EqualValues(t, 45, quote.MaxCostCents)
	// A room with cameras: one more seat for the live camera, and resource sharing. The
	// The two owners, approved-agent place and camera reserve 75 cents for an hour.
	quote, err = pw.quote(pw.replica, pw.first, watched.ID)
	require.NoError(t, err)
	require.Equal(t, callrules.CallConfiguration{ParticipantLimit: 4, DurationMinutes: 60, Resources: true, RateVersion: callrules.GuidanceRateVersion}, quote.CallConfiguration)
	require.EqualValues(t, 75, quote.MaxCostCents)
	require.False(t, quote.Transcription)

	// A QUOTE NAMES THE ROOM IN PLACE OF A CONFIGURATION. Anything beside the room is
	// refused, transcription first among them, so a request cannot add to what the room says.
	for name, widen := range map[string]func(*callrules.AccountRequest){
		"transcription":        func(r *callrules.AccountRequest) { r.Transcription = true },
		"guided skills":        func(r *callrules.AccountRequest) { r.Insights = true },
		"more seats":           func(r *callrules.AccountRequest) { r.ParticipantLimit = 8 },
		"more minutes":         func(r *callrules.AccountRequest) { r.DurationMinutes = 1440 },
		"resource sharing":     func(r *callrules.AccountRequest) { r.Resources = true },
		"a participation mode": func(r *callrules.AccountRequest) { r.ParticipationMode = "supervised_family" },
	} {
		req := callrules.AccountRequest{Action: "quote_call", AccountID: account, PrivateRoomID: plain.ID}
		widen(&req)
		_, err := pw.replica.Account(ctx, pw.ref, pw.first.Token, &req)
		requireRefusal(t, err, callrules.ErrInvalid, callrules.ReasonPrivateRoomConfiguration, "a private quote that also names "+name)
	}
	// Only a quote names a room: no other account action carries one.
	_, err = pw.svc.Account(ctx, pw.ref, pw.first.Token, &callrules.AccountRequest{Action: "logout", PrivateRoomID: plain.ID})
	require.ErrorIs(t, err, callrules.ErrInvalid)

	// THE START IS HELD TO THE QUOTE AND TO THE ROOM. An ordinary quote starts no visit;
	// a private quote starts nothing but a visit of its own room; a title is the room's.
	ordinary, err := pw.svc.Account(ctx, pw.ref, pw.first.Token, &callrules.AccountRequest{Action: "quote_call", AccountID: account, ParticipantLimit: 8, DurationMinutes: 1440})
	require.NoError(t, err)
	before := pw.snapshot()
	_, err = pw.replica.Start(ctx, pw.first, callrules.StartBody{Name: "Owner", Confirm: confirmed, QuoteID: ordinary.Quote.QuoteID, IdempotencyKey: pw.next("visit"), PrivateRoomID: watched.ID})
	requireRefusal(t, err, callrules.ErrInvalid, "invalid_quote", "a visit started with an ordinary quote of eight seats and a day")
	_, err = pw.replica.Start(ctx, pw.first, callrules.StartBody{Name: "Owner", Confirm: confirmed, QuoteID: quote.QuoteID, IdempotencyKey: pw.next("visit"), PrivateRoomID: plain.ID})
	requireRefusal(t, err, callrules.ErrInvalid, "invalid_quote", "a visit of one room started with another room's quote")
	_, err = pw.replica.Start(ctx, pw.first, callrules.StartBody{Name: "Owner", Confirm: confirmed, QuoteID: quote.QuoteID, IdempotencyKey: pw.next("visit")})
	requireRefusal(t, err, callrules.ErrForbidden, callrules.ReasonPrivateRoom, "an ordinary start with a private room's quote")
	_, err = pw.replica.Start(ctx, pw.first, callrules.StartBody{Name: "Owner", Confirm: confirmed, Title: "My own title", QuoteID: quote.QuoteID, IdempotencyKey: pw.next("visit"), PrivateRoomID: watched.ID})
	require.ErrorIs(t, err, callrules.ErrInvalid, "a visit took a title of its own")
	require.Equal(t, before, pw.snapshot(), "a refused start wrote something")

	// The room is edited on one instance after it was quoted; the start, on the other,
	// refuses the quote it no longer agrees with.
	_, err = pw.svc.PrivateRoom(ctx, pw.ref, pw.first.Token, callrules.PrivateRoomRequest{Action: callrules.PrivateRoomSave, ID: watched.ID, ExpectedRevision: watched.Revision, Room: &callrules.PrivateRoomSpec{Name: "Garage", Cameras: []string{front.ID}, VisitMinutes: 30}})
	require.NoError(t, err)
	_, err = pw.replica.Start(ctx, pw.first, callrules.StartBody{Name: "Owner", Confirm: confirmed, QuoteID: quote.QuoteID, IdempotencyKey: pw.next("visit"), PrivateRoomID: watched.ID})
	requireRefusal(t, err, callrules.ErrConflict, "quote_expired", "a visit started with a quote older than the room's last edit")
	require.Equal(t, before, pw.snapshot(), "a start with a stale quote wrote something")

	// A REAL PRIVATE START FITS THE START ROUTE'S CAP, which the route reads the body under
	// (component/server, memql.CallsScheduleBodyBytes): the sealed quote of a room with a
	// camera, the longest idempotency key the service takes and a long name beside it.
	fits, err := pw.quote(pw.svc, pw.first, watched.ID)
	require.NoError(t, err)
	body, err := json.Marshal(map[string]any{
		"privateRoomId": watched.ID, "quoteId": fits.QuoteID, "idempotencyKey": strings.Repeat("k", 128), "name": strings.Repeat("n", 256),
		"confirm": map[string]any{"adult": true, "noMinors": true, "terms": "2026-11-17", "transcript": "2026-11-30"},
	})
	require.NoError(t, err)
	require.Less(t, int64(len(body)), memql.CallsScheduleBodyBytes/2, "a private start is close to the start route's cap: its quote token is %d bytes", len(fits.QuoteID))

	// A fresh quote opens the visit: an ordinary metered call, named for its room.
	start, sess := pw.entered(watched.ID)
	room := pw.row(roomConcept, start.Call.ID)
	require.Equal(t, watched.ID, bare(room["privateRoomId"]))
	require.Equal(t, usageMeteredMode, room["fundingMode"])
	require.Equal(t, "Garage", room["title"])
	config, err := decodeUsageConfig(rowString(room, "usageConfig"))
	require.NoError(t, err)
	require.Equal(t, callrules.CallConfiguration{ParticipantLimit: 4, DurationMinutes: 30, Resources: true, RateVersion: callrules.GuidanceRateVersion}, config)
	require.EqualValues(t, 38, rowInt(room, "usageReservedCents"), "half an hour of the four-place room reserves 37.5 cents, rounded up")
	require.Equal(t, pw.clock.Now().Add(30*time.Minute), rowTime(room, "fundingDeadline"), "the visit ends at the length its room names")
	account1, err := pw.replica.Account(ctx, pw.ref, pw.first.Token, nil)
	require.NoError(t, err)
	require.EqualValues(t, 38, *account1.Account.ReservedCents)
	// One visit of a room, and one open call of the Callkey, at a time.
	second, err := pw.enter(pw.replica, pw.signIn(), watched.ID)
	require.ErrorIs(t, err, callrules.ErrConflict, "a second visit opened while the first was open")
	require.Equal(t, callrules.ReasonKeyInCall, second.Join.Reason, "a second visit was refused for another reason: %v", err)
	listed := pw.rooms(pw.replica, pw.first)
	for _, r := range listed {
		require.Equal(t, r.ID == watched.ID, r.Open, "the list does not say which room is open")
	}
	// A saved room is not changed or removed while its visit is open.
	_, err = pw.replica.PrivateRoom(ctx, pw.ref, pw.first.Token, callrules.PrivateRoomRequest{Action: callrules.PrivateRoomRemove, ID: watched.ID, ExpectedRevision: 2})
	requireRefusal(t, err, callrules.ErrConflict, callrules.ReasonPrivateRoomOpen, "a removal while the room is open")
	_, err = pw.replica.PrivateRoom(ctx, pw.ref, pw.first.Token, callrules.PrivateRoomRequest{Action: callrules.PrivateRoomSave, ID: watched.ID, ExpectedRevision: 2, Room: &callrules.PrivateRoomSpec{Name: "Renamed"}})
	requireRefusal(t, err, callrules.ErrConflict, callrules.ReasonPrivateRoomOpen, "an edit while the room is open")

	// The owner's history shows the visit as a call they hosted, by the room's name.
	page := completeHistory(t, pw.callWorld, sess)
	require.Len(t, page.Calls, 1)
	require.Equal(t, "Garage", page.Calls[0].Title)
	require.Equal(t, "host", page.Calls[0].Role)
}

// TestAStartOfAVisitIsAnsweredOnceAndReplayed: a start whose reply was lost is sent again
// to the other instance and answers the same call, with no second room and no second
// reserve; the same operation for another room is a conflict.
func TestAStartOfAVisitIsAnsweredOnceAndReplayed(t *testing.T) {
	pw := newPrivateWorld(t, "private-replay", true)
	if pw == nil {
		return
	}
	ctx := context.Background()
	room := pw.saved("Garage")
	quote, err := pw.quote(pw.svc, pw.first, room.ID)
	require.NoError(t, err)
	body := callrules.StartBody{Name: "Owner", Confirm: confirmed, QuoteID: quote.QuoteID, IdempotencyKey: pw.next("visit"), PrivateRoomID: room.ID}
	start, err := pw.svc.Start(ctx, pw.first, body)
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, start.Join.Outcome)
	// The quote has expired by the time the reply is known lost: a committed start still replays.
	pw.clock.Advance(usageQuoteLifetime + time.Second)
	replay, err := pw.replica.Start(ctx, pw.first, body)
	require.NoError(t, err)
	require.Equal(t, start.Call, replay.Call)
	require.Equal(t, start.Join.Identity, replay.Join.Identity, "a replayed start answered another seat")
	require.Empty(t, replay.Call.GuestToken)
	require.Empty(t, replay.Call.HostToken)
	require.Len(t, pw.rowsOf(roomConcept), 1)
	require.Len(t, pw.seatsIn(start.Call.ID), 1)
	changed := body
	changed.Name = "Somebody else"
	_, err = pw.replica.Start(ctx, pw.first, changed)
	require.Equal(t, "idempotency_conflict", callrules.ReasonOf(err), "the same operation for a changed request: %v", err)
}

// TestTheOwnersSecondDeviceJoinsByTheRoom: a join that names the saved room seats the
// owner's other device in the visit that is open, as a second owner seat that hosts; a
// third is refused; a reconnect asks for no Passkey; and a room with no visit open says so.
func TestTheOwnersSecondDeviceJoinsByTheRoom(t *testing.T) {
	pw := newPrivateWorld(t, "private-second", true)
	if pw == nil {
		return
	}
	ctx := context.Background()
	room := pw.saved("Garage")
	phone := pw.signIn()
	_, _, err := pw.joinRoom(pw.replica, &phone, room.ID)
	requireRefusal(t, err, callrules.ErrConflict, callrules.ReasonRoomClosed, "a join of a room nobody has opened")

	start, computer := pw.entered(room.ID)
	joined, phone, err := pw.joinRoom(pw.replica, &phone, room.ID)
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, joined.Outcome)
	require.True(t, joined.Host, "the owner's second seat does not host")
	require.NotEmpty(t, joined.Pass)
	require.NotEqual(t, start.Join.Identity, joined.Identity, "two devices were given one media identity")
	require.Equal(t, start.Call.ID, phone.RoomID)
	seats := pw.seatsIn(start.Call.ID)
	require.Len(t, seats, 2)
	for seatID, seat := range seats {
		require.Equal(t, true, seat["host"], "owner seat %s does not host", seatID)
		require.Equal(t, "person", seat["kind"])
		require.Equal(t, pw.k.result.Account.KeyID, bare(seat["keyId"]))
	}
	// Both of the owner's seats are taken: a third device is told so, and takes nothing.
	tablet := pw.signIn()
	before := pw.snapshot()
	_, _, err = pw.joinRoom(pw.svc, &tablet, room.ID)
	requireRefusal(t, err, callrules.ErrConflict, "room_full", "a third owner seat")
	require.Equal(t, before, pw.snapshot(), "a refused third seat wrote something")

	// A reconnect, long after the last Passkey check, asks for nothing: by the room on one
	// instance and by the session alone on the other, on the same seat each time.
	pw.clock.Advance(callrules.PrivateRoomVerificationAge + time.Minute)
	again, _, err := pw.joinRoom(pw.svc, &phone, room.ID)
	require.NoError(t, err)
	require.Equal(t, joined.Identity, again.Identity, "a reconnect took a new seat")
	back, _, err := pw.replica.Join(ctx, pw.ref, &computer, callrules.JoinBody{Name: "Owner", Confirm: confirmed})
	require.NoError(t, err)
	require.Equal(t, start.Join.Identity, back.Identity)
	require.Len(t, pw.seatsIn(start.Call.ID), 2)

	// One device leaves and comes back: a new admission, so the Passkey is asked for
	// again, and after it is checked the seat is taken on its own row with a new identity.
	require.NoError(t, pw.replica.Leave(ctx, phone))
	require.Equal(t, "open", pw.row(roomConcept, start.Call.ID)["status"], "the visit ended while an owner seat was still in it")
	_, _, err = pw.joinRoom(pw.svc, &phone, room.ID)
	requireRefusal(t, err, callrules.ErrForbidden, callrules.ReasonVerificationRequired, "coming back after leaving, with an old Passkey check")
	_, err = accountAssert(t, pw.callWorld, pw.k, phone.Token, "verify", "")
	require.NoError(t, err)
	returned, _, err := pw.joinRoom(pw.replica, &phone, room.ID)
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, returned.Outcome)
	require.NotEqual(t, joined.Identity, returned.Identity, "a seat that left came back on its old media identity")
	require.Len(t, pw.seatsIn(start.Call.ID), 2, "coming back took a third seat row")
}

// TestAVisitEndsWhenItsOwnerLeaves: the call is open only while its owner is in it. The
// last owner seat leaving ends it at once, owner_left, with a camera still live: no
// host-left countdown, no keep-running, no wrap-up. The camera's lease is revoked, the
// media room deleted and the usage settled.
func TestAVisitEndsWhenItsOwnerLeaves(t *testing.T) {
	pw := newPrivateWorld(t, "private-owner-left", true)
	if pw == nil {
		return
	}
	ctx := context.Background()
	front := pw.camera("Front door")
	room := pw.saved("Garage", front.ID)
	start, computer := pw.entered(room.ID)
	callID := start.Call.ID
	phone := pw.signIn()
	_, phone, err := pw.joinRoom(pw.replica, &phone, room.ID)
	require.NoError(t, err)
	lease, err := pw.live(pw.replica, computer, callID, front, "start")
	require.NoError(t, err)
	require.NotNil(t, lease.Publication)
	require.Equal(t, 3, pw.admittedIn(callID), "two owner seats and the camera's")

	// Neither choice of how the call continues is offered, on either instance, and the
	// refusal leaves the seat where it was.
	for mode, svc := range map[string]*Service{callrules.LeaveKeepRunning: pw.svc, callrules.LeaveWrapUp: pw.replica} {
		told, err := svc.SessionCall(ctx, computer)
		require.NoError(t, err)
		err = svc.LeaveWithOptions(ctx, computer, callrules.LeaveRequest{Mode: mode, LeaveToken: told.LeaveToken, IdempotencyKey: pw.next("leave")})
		requireRefusal(t, err, callrules.ErrForbidden, callrules.ReasonPrivateRoom, "a leave that chooses "+mode)
	}
	require.Equal(t, 3, pw.admittedIn(callID))

	// The first owner seat leaves, with a bound leave that carries no mode, which any
	// other host would be asked to choose for. The other owner seat is still in the call:
	// it stays open, and nobody is shown a countdown.
	told, err := pw.svc.SessionCall(ctx, computer)
	require.NoError(t, err)
	require.NoError(t, pw.svc.LeaveWithOptions(ctx, computer, callrules.LeaveRequest{LeaveToken: told.LeaveToken, IdempotencyKey: pw.next("leave")}))
	open := pw.row(roomConcept, callID)
	require.Equal(t, "open", open["status"], "the visit ended while an owner seat was still in it")
	require.True(t, rowTime(open, "hostLeftAt").IsZero(), "a private call recorded a host-left time")
	stays, err := pw.replica.SessionCall(ctx, phone)
	require.NoError(t, err)
	require.True(t, stays.CountdownEndsAt.IsZero(), "a seat in a private call was shown a countdown")
	require.True(t, stays.Host)

	// The last owner seat leaves, on the other instance. The camera is still live, and
	// does not keep the call open: it ends now.
	pw.clock.Advance(4 * time.Minute)
	require.NoError(t, pw.replica.Leave(ctx, phone))
	ended := pw.row(roomConcept, callID)
	require.Equal(t, "ended", ended["status"], "the visit outlived its owner")
	require.Equal(t, callrules.EndReasonOwnerLeft, ended["endReason"])
	require.Equal(t, pw.clock.Now(), rowTime(ended, "endedAt"), "the visit did not end at once")
	require.True(t, rowTime(ended, "hostLeftAt").IsZero())
	require.Zero(t, pw.admittedIn(callID), "a seat is still in an ended visit")
	require.Contains(t, pw.media.deletions(), fakeMediaRef{Server: bare(ended["mediaServerId"]), Room: callID}, "the visit's media room was not deleted")
	require.Empty(t, pw.sources.values, "the camera's ingress outlived the visit")
	status, err := pw.svc.Resource(ctx, pw.ref, pw.first.Token, callrules.ResourceRequest{Action: "status"})
	require.NoError(t, err)
	require.Equal(t, "registered", status.Resources[0].Status, "the camera's lease outlived the visit")
	// The reserve is released and the room row carries the settlement.
	account, err := pw.svc.Account(ctx, pw.ref, pw.first.Token, nil)
	require.NoError(t, err)
	require.Zero(t, *account.Account.ReservedCents, "an ended visit still holds its reserve")
	require.NotNil(t, ended["usageCostCents"], "an ended visit was not settled")
	// Nothing rejoins an ended visit, and the room can be entered again as a new one.
	_, _, err = pw.joinRoom(pw.svc, &phone, room.ID)
	requireRefusal(t, err, callrules.ErrConflict, callrules.ReasonRoomClosed, "a join after the visit ended")
	next, err := pw.enter(pw.replica, pw.signIn(), room.ID)
	require.NoError(t, err)
	require.NotEqual(t, callID, next.Call.ID)
}

// TestADroppedConnectionEndsAVisitByTheReconcileRule: a dropped connection is not a
// leave. The pass records an owner seat missing and closes nothing; the seat is closed
// only once it has stayed gone for a pass lifetime, as in every call, and the visit ends
// then, owner_left, with the camera still connected: its media room deleted first.
func TestADroppedConnectionEndsAVisitByTheReconcileRule(t *testing.T) {
	pw := newPrivateWorld(t, "private-dropped", true)
	if pw == nil {
		return
	}
	ctx := context.Background()
	front := pw.camera("Front door")
	room := pw.saved("Garage", front.ID)
	start, owner := pw.entered(room.ID)
	callID := start.Call.ID
	lease, err := pw.live(pw.svc, owner, callID, front, "start")
	require.NoError(t, err)
	everybody := []MediaParticipant{person(start.Join.Identity), person(lease.Publication.Identity, MediaTrack{SID: "TR_camera", Source: "camera"})}
	pw.media.setPresent(callID, everybody...)
	require.NoError(t, pw.replica.Reconcile(ctx))
	require.Equal(t, "in_call", pw.row(seatConcept, owner.SeatID)["status"])

	// The owner's connection drops; the camera keeps publishing. One pass records the
	// seat missing and ends nothing.
	grace := callrules.DefaultPolicy().PassTTL
	pw.clock.Advance(time.Minute)
	pw.media.setPresent(callID, everybody[1])
	require.NoError(t, pw.svc.Reconcile(ctx))
	require.Equal(t, "open", pw.row(roomConcept, callID)["status"], "one pass that missed the owner ended the visit")
	require.Equal(t, "in_call", pw.row(seatConcept, owner.SeatID)["status"])
	// Back within the grace, on the other instance: the visit carries on.
	pw.clock.Advance(grace - time.Second)
	pw.media.setPresent(callID, everybody...)
	require.NoError(t, pw.replica.Reconcile(ctx))
	require.Equal(t, "open", pw.row(roomConcept, callID)["status"])
	require.True(t, rowTime(pw.row(seatConcept, owner.SeatID), "absentSince").IsZero())

	// Gone for good. The pass that finds the seat missing for the whole grace closes it
	// and ends the visit, though the camera is still there.
	pw.clock.Advance(time.Minute)
	pw.media.setPresent(callID, everybody[1])
	require.NoError(t, pw.svc.Reconcile(ctx))
	pw.clock.Advance(grace - time.Second)
	require.NoError(t, pw.replica.Reconcile(ctx))
	require.Equal(t, "open", pw.row(roomConcept, callID)["status"], "the visit ended before the owner had been gone for a pass lifetime")
	pw.clock.Advance(time.Second)
	require.NoError(t, pw.replica.Reconcile(ctx))
	ended := pw.row(roomConcept, callID)
	require.Equal(t, "ended", ended["status"], "the visit outlived an owner gone for a pass lifetime")
	require.Equal(t, callrules.EndReasonOwnerLeft, ended["endReason"])
	require.Equal(t, "left", pw.row(seatConcept, owner.SeatID)["status"])
	require.Contains(t, pw.media.deletions(), fakeMediaRef{Server: bare(ended["mediaServerId"]), Room: callID})
	// The lease of an ended call is revoked by the resource pass, which every pass runs first.
	require.NoError(t, pw.svc.Reconcile(ctx))
	require.Empty(t, pw.sources.values, "the camera's ingress outlived the visit")
}

// TestNothingCountsDownInAPrivateCall: a private call has no host-left countdown. What
// starts one in an ad hoc call is a host who was still waiting for a media seat and gave
// up: the call records when its queued host abandoned the line and counts the grace from
// there (abandoned_host_db_test.go). A private call records nothing, shows no countdown
// to the owner's next device, and is ended by its own rule alone, owner_left. A host-left
// time already on the row, which a replica that predates private rooms could have
// written during its own pass, starts no countdown either and ends nothing.
func TestNothingCountsDownInAPrivateCall(t *testing.T) {
	pw := newPrivateWorld(t, "private-no-countdown", true)
	if pw == nil {
		return
	}
	ctx := context.Background()
	room := pw.saved("Garage")
	// The media server has one seat, and a neighbour's call holds it.
	cfg := testMediaConfig()
	cfg.Seats = 1
	_, err := pw.in.Bootstrap(ctx, cfg)
	require.NoError(t, err)
	filler := pw.ordinaryCall(pw.neighbour())
	require.Equal(t, callrules.OutcomeAdmit, filler.Join.Outcome)
	pw.media.setPresent(filler.Call.ID, person(filler.Join.Identity))

	// The owner opens a visit and waits in the server's line. A waiting owner seat keeps
	// the visit open through a pass, and is told its room.
	start, err := pw.enter(pw.svc, pw.first, room.ID)
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeQueue, start.Join.Outcome, "the owner was not queued on a full media server: %+v", start.Join)
	callID := start.Call.ID
	require.NoError(t, pw.replica.Reconcile(ctx))
	require.Equal(t, "open", pw.row(roomConcept, callID)["status"], "a pass ended a visit whose owner still waits for a media seat")
	told, err := pw.replica.SessionCall(ctx, pw.first)
	require.NoError(t, err)
	require.NotNil(t, told.PrivateRoom)
	require.True(t, told.CountdownEndsAt.IsZero())

	// The owner stops asking and the line's hold on their place runs out. Their other
	// device signs in and enters by the room, on the other instance. In an ad hoc call
	// this join is what freezes the abandonment on the row (recordAbandonedHost).
	ttl := callrules.DefaultPolicy().QueueEntryTTL
	pw.clock.Advance(ttl + time.Second)
	phone := pw.signIn()
	queued, phone, err := pw.joinRoom(pw.replica, &phone, room.ID)
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeQueue, queued.Outcome)
	require.True(t, rowTime(pw.row(roomConcept, callID), "hostLeftAt").IsZero(), "a private call recorded a host-left time")
	for where, svc := range pw.instances() {
		told, err := svc.SessionCall(ctx, phone)
		require.NoError(t, err)
		require.True(t, told.Host || told.PrivateRoom != nil)
		require.True(t, told.CountdownEndsAt.IsZero(), "the owner's next device was shown a countdown on %s", where)
		require.Empty(t, told.CountdownKind)
	}

	// A HOST-LEFT TIME ON THE ROW, long past the grace, as an older replica's pass could
	// have left it: no countdown is shown, and a pass on either instance ends nothing
	// while an owner seat still waits.
	fresh := memql.ContextWithFreshRead(ctx)
	visit, err := pw.calls.store.roomByID(fresh, pw.owner, "", callID)
	require.NoError(t, err)
	now := pw.clock.Now()
	require.NoError(t, pw.calls.store.updateRoom(ctx, pw.owner, "", *visit, map[string]any{"hostLeftAt": now.Add(-time.Hour)}, memql.VersionTimeAfter(visit.Version, now)))
	require.False(t, rowTime(pw.row(roomConcept, callID), "hostLeftAt").IsZero())
	for where, svc := range pw.instances() {
		told, err := svc.SessionCall(ctx, phone)
		require.NoError(t, err)
		require.True(t, told.CountdownEndsAt.IsZero(), "a host-left time on the row started a countdown in a private call on %s", where)
		require.Empty(t, told.CountdownKind)
		require.NoError(t, svc.Reconcile(ctx))
		require.Equal(t, "open", pw.row(roomConcept, callID)["status"], "a pass on %s ended a visit whose owner waits, by a host-left time", where)
	}

	// The second device gives up as well: the visit ends by its own rule, and says so.
	pw.clock.Advance(ttl + time.Second)
	require.NoError(t, pw.svc.Reconcile(ctx))
	ended := pw.row(roomConcept, callID)
	require.Equal(t, "ended", ended["status"], "a visit nobody waits for or sits in stayed open")
	require.Equal(t, callrules.EndReasonOwnerLeft, ended["endReason"])
	// The neighbour's call was never touched by any of it.
	require.Equal(t, "open", pw.row(roomConcept, filler.Call.ID)["status"])
}

// TestTheMediaServerClosingAPrivateRoomEndsItOnlyWithoutItsOwner: room_finished is the
// media server saying it closed the media room. An ordinary call ends then only when it
// is empty. A private call asks its own question: with an owner seat in it the call
// stays, and without one it ends owner_left, whatever other seat the rows still hold.
func TestTheMediaServerClosingAPrivateRoomEndsItOnlyWithoutItsOwner(t *testing.T) {
	pw := newPrivateWorld(t, "private-room-finished", true)
	if pw == nil {
		return
	}
	ctx := context.Background()
	room := pw.saved("Garage")
	finished := func(svc *Service, callID string) string {
		outcome, err := svc.applyMediaEvent(ctx, mediaEvent{Kind: eventRoomFinished, Room: callID, At: pw.clock.Now()})
		require.NoError(t, err)
		return outcome
	}

	// The owner is in the visit: the media room closing changes nothing, on either instance.
	start, owner := pw.entered(room.ID)
	for where, svc := range pw.instances() {
		require.Equal(t, outcomeIgnored, finished(svc, start.Call.ID), "a closed media room ended a visit its owner is in, on %s", where)
	}
	require.Equal(t, "open", pw.row(roomConcept, start.Call.ID)["status"])
	require.NoError(t, pw.svc.Leave(ctx, owner))

	// A visit whose owner waited for a media seat and gave up, holding a seat that is not
	// the owner's (planted: the service writes none). An ordinary call would not be empty
	// and would stay; this one has no owner in it, and ends, owner_left.
	cfg := testMediaConfig()
	cfg.Seats = 1
	_, err := pw.in.Bootstrap(ctx, cfg)
	require.NoError(t, err)
	filler := pw.ordinaryCall(pw.neighbour())
	require.Equal(t, callrules.OutcomeAdmit, filler.Join.Outcome)
	waiting, err := pw.enter(pw.svc, pw.first, room.ID)
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeQueue, waiting.Join.Outcome)
	callID := waiting.Call.ID
	// While the owner still waits, the visit stays.
	require.Equal(t, outcomeIgnored, finished(pw.replica, callID), "a closed media room ended a visit whose owner still waits for a seat")
	pw.plant(callID, seatInCall, "")
	pw.clock.Advance(callrules.DefaultPolicy().QueueEntryTTL + time.Second)
	require.Equal(t, outcomeEnded, finished(pw.replica, callID), "a visit with no owner in it outlived its media room")
	ended := pw.row(roomConcept, callID)
	require.Equal(t, "ended", ended["status"])
	require.Equal(t, callrules.EndReasonOwnerLeft, ended["endReason"])
	require.Zero(t, pw.admittedIn(callID))
}

// TestAVisitSettlesItsMinutesAndCarriesTheFractionToTheNext: a visit is billed as the
// call it is. It reserves the full room for its whole length, is metered from the
// connections the media server reports, and is settled when it ends, on whichever
// instance the owner leaves through. A two-minute look costs two minutes: half a cent,
// which no wallet entry can debit, is kept and carried to the next visit, where the
// second half makes the cent.
func TestAVisitSettlesItsMinutesAndCarriesTheFractionToTheNext(t *testing.T) {
	pw := newPrivateWorld(t, "private-settled", true)
	if pw == nil {
		return
	}
	ctx := context.Background()
	room := pw.saved("Study")
	keyID := pw.k.result.Account.KeyID
	wallet := func() *simulationWalletEntry {
		w, err := pw.svc.simulatedWallet(memql.ContextWithFreshRead(ctx), pw.owner, "", pw.site, keyID)
		require.NoError(t, err)
		require.NotNil(t, w)
		return w
	}
	opening := wallet()
	// look is one visit: the owner enters on one instance, the media server reports the
	// owner's connection for two minutes, and the owner leaves on the other instance.
	look := func(opens, closes *Service, sess callrules.Session, sid string) (string, roomRow) {
		start, err := pw.enter(opens, sess, room.ID)
		require.NoError(t, err)
		require.Equal(t, callrules.OutcomeAdmit, start.Join.Outcome)
		account, err := closes.Account(ctx, pw.ref, sess.Token, nil)
		require.NoError(t, err)
		require.EqualValues(t, 45, *account.Account.ReservedCents, "an hour of both owner seats and the approved-agent place is what this room reserves")
		pw.clock.Advance(time.Second)
		outcome, err := opens.applyMediaEvent(ctx, mediaEvent{Kind: eventParticipantJoined, Room: start.Call.ID, Identity: start.Join.Identity, ParticipantSID: sid, At: pw.clock.Now()})
		require.NoError(t, err)
		require.NotEqual(t, outcomeRemoved, outcome)
		pw.clock.Advance(2 * time.Minute)
		_, err = closes.applyMediaEvent(ctx, mediaEvent{Kind: eventParticipantLeft, Room: start.Call.ID, Identity: start.Join.Identity, ParticipantSID: sid, At: pw.clock.Now()})
		require.NoError(t, err)
		seated, err := closes.Session(ctx, pw.ref, sess.Token)
		require.NoError(t, err)
		require.NoError(t, closes.Leave(ctx, seated))
		ended := roomFromRow(pw.row(roomConcept, start.Call.ID))
		require.False(t, ended.open())
		require.Equal(t, callrules.EndReasonOwnerLeft, ended.EndReason)
		require.NotNil(t, ended.UsageCostCents, "an ended visit was not settled")
		account, err = opens.Account(ctx, pw.ref, sess.Token, nil)
		require.NoError(t, err)
		require.Zero(t, *account.Account.ReservedCents, "an ended visit still holds its reserve")
		return start.Call.ID, ended
	}

	// One owner for two minutes is half a cent: nothing is debited, and the half is kept.
	firstCall, first := look(pw.svc, pw.replica, pw.first, "PA_first_visit")
	require.Zero(t, *first.UsageCostCents)
	after := wallet()
	require.Equal(t, opening.BalanceCents, after.BalanceCents)
	require.EqualValues(t, opening.UsageRemainderUnits+usageUnitsPerCent/2, after.UsageRemainderUnits, "the first visit's half cent was not kept")

	// The next visit, opened on the other instance, is a new call. Its half cent meets the
	// one that was kept: one cent is debited and nothing is left over.
	secondCall, second := look(pw.replica, pw.svc, pw.signIn(), "PA_second_visit")
	require.NotEqual(t, firstCall, secondCall, "entering again did not open a new call")
	require.EqualValues(t, 1, *second.UsageCostCents)
	after = wallet()
	require.Equal(t, opening.BalanceCents-1, after.BalanceCents)
	require.Equal(t, opening.UsageRemainderUnits, after.UsageRemainderUnits)
}

// TestOnlyTheRoomsCamerasGoLive: a camera's seat is given only for one of the room's
// saved cameras, started from an owner seat by the owner's own signed-in session. A
// source of the library that the room does not name is refused, and a switch to one
// stops nothing. The seat a camera takes does not host, and the session reply names the
// room, its cameras and the one that is live.
func TestOnlyTheRoomsCamerasGoLive(t *testing.T) {
	pw := newPrivateWorld(t, "private-cameras", true)
	if pw == nil {
		return
	}
	ctx := context.Background()
	front, back, stray := pw.camera("Front door"), pw.camera("Back yard"), pw.camera("Not in this room")
	room := pw.saved("Garage", front.ID, back.ID)
	start, owner := pw.entered(room.ID)
	callID := start.Call.ID

	// What the owner's seat is told before any camera is live.
	told, err := pw.replica.SessionCall(ctx, owner)
	require.NoError(t, err)
	require.NotNil(t, told.PrivateRoom)
	require.Equal(t, room.ID, told.PrivateRoom.ID)
	require.Equal(t, "Garage", told.PrivateRoom.Name)
	require.Equal(t, callrules.PrivateAccessOwner, told.PrivateRoom.Access)
	require.Len(t, told.PrivateRoom.Cameras, 2)
	require.Equal(t, []string{front.ID, back.ID}, []string{told.PrivateRoom.Cameras[0].ID, told.PrivateRoom.Cameras[1].ID})
	require.Empty(t, told.PrivateRoom.LiveCameraID)
	require.True(t, told.Host)
	require.NotNil(t, told.Roster)
	require.True(t, told.Roster.Locked, "a private call's roster says it is unlocked")
	require.Empty(t, told.Roster.Waiting)

	// A source the room does not name: refused on either instance, with nothing started.
	for name, svc := range map[string]*Service{"the first instance": pw.svc, "the second instance": pw.replica} {
		_, err := pw.live(svc, owner, callID, stray, "start")
		requireRefusal(t, err, callrules.ErrConflict, callrules.ReasonPrivateRoomCamera, "a source that is not the room's camera, on "+name)
	}
	require.Zero(t, pw.sources.created)
	require.Len(t, pw.seatsIn(callID), 1)

	// The room's own camera goes live. Its seat is the camera's: an agent-kind seat that
	// hosts nothing, counted in the call's size.
	first, err := pw.live(pw.replica, owner, callID, front, "start")
	require.NoError(t, err)
	require.NotNil(t, first.Publication)
	require.Equal(t, "whip", first.Publication.Protocol)
	cameraSeat := ""
	for seatID, seat := range pw.seatsIn(callID) {
		if seatID != owner.SeatID {
			cameraSeat = seatID
			require.Equal(t, "agent", seat["kind"])
			require.NotEqual(t, true, seat["host"], "a camera's seat hosts the call")
		}
	}
	require.NotEmpty(t, cameraSeat)
	told, err = pw.svc.SessionCall(ctx, owner)
	require.NoError(t, err)
	require.Equal(t, front.ID, told.PrivateRoom.LiveCameraID)
	require.Equal(t, "Front door", told.PrivateRoom.LiveCameraLabel)
	require.Empty(t, told.Agents, "a camera's seat was listed as an agent in the call")

	// A switch to a source the room does not name is refused BEFORE the live camera is
	// stopped: the camera that was live is still live, on the same lease and stream key.
	_, err = pw.live(pw.svc, owner, callID, stray, "switch")
	requireRefusal(t, err, callrules.ErrConflict, callrules.ReasonPrivateRoomCamera, "a switch to a source that is not the room's camera")
	require.Zero(t, pw.sources.deleted, "a refused switch stopped the live camera")
	told, err = pw.replica.SessionCall(ctx, owner)
	require.NoError(t, err)
	require.Equal(t, front.ID, told.PrivateRoom.LiveCameraID)

	// Choosing another of the room's cameras is the existing switch: one live at a time.
	second, err := pw.live(pw.svc, owner, callID, back, "switch")
	require.NoError(t, err)
	require.NotEqual(t, first.Publication.StreamKey, second.Publication.StreamKey)
	told, err = pw.replica.SessionCall(ctx, owner)
	require.NoError(t, err)
	require.Equal(t, back.ID, told.PrivateRoom.LiveCameraID)

	// A second device that is signed in but holds no seat in the call starts no camera:
	// the existing rule that only a host seat of the call does, which a private call keeps.
	elsewhere := pw.signIn()
	_, err = pw.live(pw.replica, elsewhere, callID, front, "switch")
	require.Error(t, err)
	require.Equal(t, back.ID, func() string {
		told, err := pw.svc.SessionCall(ctx, owner)
		require.NoError(t, err)
		return told.PrivateRoom.LiveCameraID
	}(), "a session with no seat in the call changed its camera")
}

// A saved-room approval is the agent's complete door review. It admits no other
// Callkey's agent, does not host beside its owner, and cannot open the room alone.
func TestAPrivateRoomAdmitsOnlyItsApprovedAgent(t *testing.T) {
	pw := newPrivateWorld(t, "private-approved-agent", true)
	if pw == nil {
		return
	}
	ctx := context.Background()
	room := pw.saved("Garage")
	started, owner := pw.entered(room.ID)
	approval := delegationTestRequest(pw.callWorld)
	approval.Label = "Scout"
	approval.Scopes = []string{"join", "message"}
	approval.PrivateRoomIDs = []string{room.ID}
	approval.MaxParticipants = 8
	credential, grantID := delegationTestGrant(t, pw.callWorld, pw.k, approval)
	answer, err := delegationTestAgent(t, pw.callWorld, pw.replica, ctx, pw.ref, credential, callrules.AgentRequest{Action: "join", PrivateRoomID: room.ID, Name: "Scout", IdempotencyKey: "private-agent-join-0001"})
	require.NoError(t, err)
	joined := answer.(callrules.JoinResult)
	require.Equal(t, callrules.OutcomeAdmit, joined.Outcome)
	require.False(t, joined.Host, "an agent does not host while its owner is present")
	require.Empty(t, pw.rowsOf(agentAdmissionConcept), "the per-room approval created a second door review")
	var agent *seatRow
	seats, err := pw.svc.store.seatsForRoom(ctx, pw.owner, "", started.Call.ID)
	require.NoError(t, err)
	for i := range seats {
		if seats[i].Identity == joined.Identity {
			agent = &seats[i]
		}
	}
	require.NotNil(t, agent)
	require.Equal(t, string(callrules.KindAgent), agent.Kind)
	require.False(t, agent.Host)
	presentation := parseAgentPresentation(agent.AgentData)
	require.Equal(t, approval.Purpose, presentation.Purpose)

	unapproved := approval
	unapproved.PrivateRoomIDs = nil
	otherCredential, _ := delegationTestGrant(t, pw.callWorld, pw.k, unapproved)
	_, err = delegationTestAgent(t, pw.callWorld, pw.svc, ctx, pw.ref, otherCredential, callrules.AgentRequest{Action: "join", PrivateRoomID: room.ID, Name: "Unapproved", IdempotencyKey: "private-agent-join-0002"})
	requireNothingHere(t, err, "the same Callkey's agent without this room")
	neighbour := pw.verifiedNeighbour()
	foreign := delegationTestRequest(pw.callWorld)
	foreign.Scopes = []string{"join"}
	otherRoom, err := pw.svc.PrivateRoom(ctx, pw.ref, neighbour.result.Session.Token, callrules.PrivateRoomRequest{Action: callrules.PrivateRoomSave, RequestID: pw.next("foreign-room"), Room: &callrules.PrivateRoomSpec{Name: "Other room"}})
	require.NoError(t, err)
	foreign.PrivateRoomIDs = []string{otherRoom.Rooms[0].ID}
	foreignCredential, _ := delegationTestGrant(t, pw.callWorld, neighbour, foreign)
	_, err = delegationTestAgent(t, pw.callWorld, pw.replica, ctx, pw.ref, foreignCredential, callrules.AgentRequest{Action: "join", PrivateRoomID: room.ID, Name: "Foreign", IdempotencyKey: "private-agent-join-0003"})
	requireNothingHere(t, err, "another Callkey's agent naming this room")

	pw.media.setPresent(started.Call.ID, MediaParticipant{Identity: started.Join.Identity, SID: "PA_owner"}, MediaParticipant{Identity: joined.Identity, SID: "PA_agent"})
	_, err = pw.svc.Delegation(ctx, pw.ref, pw.first.Token, &callrules.DelegationRequest{Action: "revoke", GrantID: grantID})
	require.NoError(t, err)
	require.NoError(t, pw.replica.Reconcile(ctx))
	require.NotEqual(t, seatAdmitted, pw.row(seatConcept, agent.ID)["status"], "revocation left the agent occupying its seat")
	require.Contains(t, pw.media.removals(), fakeMediaRemoval{Server: BootstrapMediaServerID, Room: started.Call.ID, Identity: joined.Identity})
	require.NoError(t, pw.svc.Leave(ctx, owner))
	_, err = delegationTestAgent(t, pw.callWorld, pw.replica, ctx, pw.ref, credential, callrules.AgentRequest{Action: "join", PrivateRoomID: room.ID, Name: "Scout", IdempotencyKey: "private-agent-join-0004"})
	require.Error(t, err, "a revoked agent opened or re-entered a closed room")
}

// TestPrivateVisitIsCheckedAgainstTheBookingsReserves: a visit opens through the shared
// configuredFunding, so (engine ledger Ruling 17) it needs the AVAILABLE balance to cover
// its own reserve like any ad hoc opening, and cannot take money an upcoming booking
// holds. Cancelling the booking returns the money and the same visit opens. This stands
// as a regression test of a rule the shared path already gives.
func TestPrivateVisitIsCheckedAgainstTheBookingsReserves(t *testing.T) {
	pw := newPrivateWorld(t, "private-visit-reserves", true)
	if pw == nil {
		return
	}
	plain := pw.saved("Study") // a 45-cent hour
	lowerBalanceTo(t, pw.callWorld, pw.k.result.Account.KeyID, 100)
	booked, err := reserveBook(t, pw.callWorld, pw.svc, pw.k, pw.first, 4, 60, 3, "visit")
	require.NoError(t, err)
	require.Equal(t, amounts{100, 60, 40}, accountAmounts(t, pw.callWorld, pw.first))
	_, err = pw.enter(pw.replica, pw.first, plain.ID)
	require.Equal(t, "insufficient_balance", callrules.ReasonOf(err), "a visit took money a booking holds: %v", err)
	require.NoError(t, pw.svc.Cancel(context.Background(), pw.first, booked.ID))
	start, err := pw.enter(pw.replica, pw.first, plain.ID)
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, start.Join.Outcome)
}
