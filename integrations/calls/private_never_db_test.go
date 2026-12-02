package calls

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/id"
)

// private_never_db_test.go -- WHAT MUST NEVER HAPPEN in a private room, one test per row
// of the design record's never table (memql-callkey docs/design/2026-12-01-private-rooms.md,
// "What must never happen"), each named for its row and run against the database on two
// service instances (private_rooms_db_test.go's privateWorld), so a decision made on one
// replica holds on the other.
//
// THIS STEP COVERS ROWS 1 TO 9 AND 15 TO 19. Rows 10 to 12 are the room code's (the
// record's step 2), row 13 an approved agent's (step 4; that no agent enters at all yet
// is TestAPrivateRoomAdmitsNoAgentYet) and row 14 the connector's (step 3). Row 19's
// exception, the engine's short still connection, belongs to the camera watch record and
// is not built: here no identity without a seat is let into a private room at all.
//
// A REFUSED REQUEST WRITES NOTHING, and most tests say so with a snapshot of the site's
// calls rows taken before the attempts and compared after (privateWorld.snapshot): no
// session, no guest Callkey, no seat, no queue entry, no link alias, no booking, and no
// new version of the room, which is what a counted join attempt writes.

// plantedSeat is a seat written straight through the store, with a session that holds
// it: what a replica that predates private rooms, or a bug, could have written, and
// nothing the service writes in a private call. The tests use it to show that the
// closures hold even with such a row in place.
type plantedSeat struct {
	seat    string
	session callrules.Session
}

func (pw *privateWorld) plant(callID, status, keyID string) plantedSeat {
	pw.t.Helper()
	ctx := context.Background()
	now := pw.clock.Now()
	seatID, sessionID := id.NewShortId(), id.NewShortId()
	identity, err := callrules.NewToken(rand.Reader, identityBytes)
	require.NoError(pw.t, err)
	token, err := callrules.NewToken(rand.Reader, tokenBytes)
	require.NoError(pw.t, err)
	seat := newSeat{ID: seatID, SiteID: pw.site, RoomID: callID, Identity: identity, Kind: string(callrules.KindPerson), DisplayName: "Planted", Status: status, KeyID: keyID, Confirm: confirmed}
	if status != seatWaiting {
		seat.JoinedAt = now
	}
	require.NoError(pw.t, pw.calls.store.createSeat(ctx, pw.owner, "", seat, now))
	require.NoError(pw.t, pw.calls.store.createSession(ctx, pw.owner, "", newSession{
		ID: sessionID, SiteID: pw.site, TokenDigest: callrules.Digest(pw.pepper(), []byte(token)), Kind: callrules.SessionGuest,
		KeyID: keyID, SeatID: seatID, RoomID: callID, ExpiresAt: now.Add(time.Hour),
	}, now))
	return plantedSeat{seat: seatID, session: callrules.Session{Token: token, Site: pw.ref}}
}

// neighbour is another Callkey of the same deployable, signed in with its own Passkey
// and funded, so it can hold an ordinary call of its own.
func (pw *privateWorld) neighbour() accountTestKey {
	pw.t.Helper()
	k := accountRegister(pw.t, pw.callWorld, newSoftwareAuthenticator(pw.t))
	commercePurchase(pw.t, pw.callWorld, k, pw.next("purchase"))
	return k
}

// verifiedNeighbour is a neighbour that has passed the age check as well, so that it has
// everything a source of its own needs: credit, the check and a Passkey session.
func (pw *privateWorld) verifiedNeighbour() accountTestKey {
	pw.t.Helper()
	k := pw.neighbour()
	begun := commerceBeginVerification(pw.t, pw.callWorld, k, pw.next("verify"))
	commerceDo(pw.t, pw.callWorld, k, callrules.AccountRequest{Action: "mock_verification_complete", OperationID: begun.Lifecycle.Verification.ID, Outcome: "approved", TesterCode: testTesterCode})
	return k
}

// ordinaryCall is an ordinary configured call a Callkey starts, with its two links.
func (pw *privateWorld) ordinaryCall(k accountTestKey) callrules.StartResult {
	pw.t.Helper()
	quote := commerceDo(pw.t, pw.callWorld, k, callrules.AccountRequest{Action: "quote_call", ParticipantLimit: 4, DurationMinutes: 30})
	start, err := pw.svc.Start(context.Background(), *k.result.Session, callrules.StartBody{Name: "Neighbour", Confirm: confirmed, QuoteID: quote.Quote.QuoteID, IdempotencyKey: pw.next("ordinary")})
	require.NoError(pw.t, err)
	require.NotEmpty(pw.t, start.Call.GuestToken)
	require.NotEmpty(pw.t, start.Call.HostToken)
	return start
}

// instances is both service instances, by name, for an attempt each must refuse alike.
func (pw *privateWorld) instances() map[string]*Service {
	return map[string]*Service{"the first instance": pw.svc, "the second instance": pw.replica}
}

// TestPrivateRow01NoLinkOfTheVisit. Row 1: a guest or host link of the visit. None is
// made and no digest is stored; every token of a link's shape finds nothing; link
// recovery and email invitations are refused.
func TestPrivateRow01NoLinkOfTheVisit(t *testing.T) {
	pw := newPrivateWorld(t, "private-row01", true)
	if pw == nil {
		return
	}
	ctx := context.Background()
	room := pw.saved("Garage")
	start, owner := pw.entered(room.ID)
	callID := start.Call.ID

	// The start answered the call's id and no token, and the row holds no digest of one.
	require.Equal(t, callrules.CallLinks{ID: callID}, start.Call, "a private start answered a link's secret")
	stored := pw.row(roomConcept, callID)
	for _, field := range []string{"guestDigest", "hostDigest"} {
		_, has := stored[field]
		require.False(t, has, "a private call's room row stores %s", field)
	}
	require.Equal(t, true, stored["locked"], "a private call is not stored locked")
	require.Empty(t, pw.rowsOf(invitationLinkConcept))

	// EVERY TOKEN OF A LINK'S SHAPE FINDS NOTHING: the pair an ordinary configured start
	// would have derived for this very operation, the alias link recovery would have
	// derived for this room, and one nobody ever issued. As a guest link and as a host
	// link, on both instances, each is the one miss and writes nothing.
	pepper := pw.pepper()
	derived := configuredLinks(pepper, callID)
	never, err := callrules.NewToken(rand.Reader, tokenBytes)
	require.NoError(t, err)
	tokens := map[string]string{
		"the guest link an ordinary start would derive": derived.GuestToken,
		"the host link an ordinary start would derive":  derived.HostToken,
		"the alias link recovery would derive":          callrules.InvitationLinkToken(pepper, pw.owner, pw.site, callID),
		"a token nobody issued":                         never,
	}
	before := pw.snapshot()
	for what, token := range tokens {
		for where, svc := range pw.instances() {
			for kind, body := range map[string]callrules.JoinBody{
				"as a guest link": {Token: token, Name: "Stranger", Confirm: confirmed},
				"as a host link":  {HostToken: token, Name: "Stranger", Confirm: confirmed},
			} {
				_, handed, err := svc.Join(ctx, pw.ref, nil, body)
				requireNothingHere(t, err, fmt.Sprintf("%s %s on %s", what, kind, where))
				require.Empty(t, handed.Token, "%s %s on %s was handed a session", what, kind, where)
			}
			// The owner, already in the room, presenting the same token: still nothing.
			_, _, err := svc.Join(ctx, pw.ref, &owner, callrules.JoinBody{Token: token, Name: "Owner", Confirm: confirmed})
			requireNothingHere(t, err, what+" presented by the owner on "+where)
		}
	}
	require.Equal(t, before, pw.snapshot(), "a token of a link's shape wrote something")

	// LINK RECOVERY AND EMAIL INVITATIONS ARE REFUSED, to the owner himself, on the
	// instance that did not open the visit, and neither writes an alias or a receipt.
	_, err = pw.replica.InvitationLink(ctx, owner, callrules.InvitationLinkRequest{Identity: start.Join.Identity})
	requireRefusal(t, err, callrules.ErrForbidden, callrules.ReasonPrivateRoom, "link recovery in a private call")
	for what, token := range tokens {
		_, err = pw.replica.Invite(ctx, owner, callrules.InviteRequest{Email: "guest@example.test", Token: token})
		requireRefusal(t, err, callrules.ErrForbidden, callrules.ReasonPrivateRoom, "an email invitation carrying "+what)
	}
	require.Equal(t, before, pw.snapshot(), "a refused recovery or invitation wrote something")
	require.Empty(t, pw.rowsOf(invitationLinkConcept), "a guest alias was written for a private call")
	require.Empty(t, pw.rowsOf(invitationConcept), "an invitation receipt was written for a private call")
	require.Len(t, pw.seatsIn(callID), 1)
}

// TestPrivateRow02ALinkOfAnotherCallOrAnEarlierVisit. Row 2: a link names one call. A
// private visit has none, and another call's link opens that call only.
func TestPrivateRow02ALinkOfAnotherCallOrAnEarlierVisit(t *testing.T) {
	pw := newPrivateWorld(t, "private-row02", true)
	if pw == nil {
		return
	}
	ctx := context.Background()
	room := pw.saved("Garage")
	// An earlier visit of the same room, opened and closed.
	earlier, owner := pw.entered(room.ID)
	require.NoError(t, pw.svc.Leave(ctx, owner))
	require.Equal(t, callrules.EndReasonOwnerLeft, pw.row(roomConcept, earlier.Call.ID)["endReason"])
	// A neighbour's ordinary call on the same deployable, with both of its links.
	next := pw.neighbour()
	ordinary := pw.ordinaryCall(next)
	// The room is entered again: a new call, a new media room, a new identity.
	visit, owner := pw.entered(room.ID)
	require.NotEqual(t, earlier.Call.ID, visit.Call.ID)
	require.NotEqual(t, earlier.Join.Identity, visit.Join.Identity)

	// The neighbour's links open the neighbour's call, on either instance, and only it.
	_, guest, err := pw.replica.Join(ctx, pw.ref, nil, callrules.JoinBody{Token: ordinary.Call.GuestToken, Name: "Guest", Confirm: confirmed})
	require.NoError(t, err)
	require.Equal(t, ordinary.Call.ID, guest.RoomID)
	_, cohost, err := pw.svc.Join(ctx, pw.ref, nil, callrules.JoinBody{HostToken: ordinary.Call.HostToken, Name: "Cohost", Confirm: confirmed})
	require.NoError(t, err)
	require.Equal(t, ordinary.Call.ID, cohost.RoomID)
	require.Len(t, pw.seatsIn(visit.Call.ID), 1, "another call's link seated somebody in the private visit")

	// Those sessions, and the neighbour's own signed-in one, name the private room: a
	// miss each, with nothing written. Holding a link of some call opens no other.
	before := pw.snapshot()
	for who, sess := range map[string]callrules.Session{
		"a guest of the neighbour's call":         guest,
		"a holder of the neighbour's host link":   cohost,
		"the neighbour's own signed-in session":   *next.result.Session,
		"the neighbour's guest, on its old token": {Token: guest.Token, Site: pw.ref},
	} {
		for where, svc := range pw.instances() {
			_, _, err := pw.joinRoom(svc, &sess, room.ID)
			requireNothingHere(t, err, who+" naming the private room on "+where)
		}
	}
	// The earlier visit left nothing that opens this one: the tokens its operation would
	// have derived, and its recovery alias, find nothing, for it or for the new visit.
	pepper := pw.pepper()
	for _, callID := range []string{earlier.Call.ID, visit.Call.ID} {
		links := configuredLinks(pepper, callID)
		for _, body := range []callrules.JoinBody{
			{Token: links.GuestToken, Name: "Stranger", Confirm: confirmed},
			{HostToken: links.HostToken, Name: "Stranger", Confirm: confirmed},
			{Token: callrules.InvitationLinkToken(pepper, pw.owner, pw.site, callID), Name: "Stranger", Confirm: confirmed},
		} {
			_, _, err := pw.replica.Join(ctx, pw.ref, nil, body)
			requireNothingHere(t, err, "a token shaped for visit "+callID)
		}
	}
	require.Equal(t, before, pw.snapshot(), "a link of another call or an earlier visit wrote something")

	// The owner's own session, with no link, is in the visit that is open and no other.
	back, _, err := pw.replica.Join(ctx, pw.ref, &owner, callrules.JoinBody{Name: "Owner", Confirm: confirmed})
	require.NoError(t, err)
	require.Equal(t, visit.Join.Identity, back.Identity)
	require.Len(t, pw.seatsIn(visit.Call.ID), 1)
}

// TestPrivateRow03Knocking. Row 3: a newcomer cannot take even a waiting seat, and admit
// and unlock are refused.
func TestPrivateRow03Knocking(t *testing.T) {
	pw := newPrivateWorld(t, "private-row03", true)
	if pw == nil {
		return
	}
	ctx := context.Background()
	room := pw.saved("Garage")
	start, owner := pw.entered(room.ID)
	callID := start.Call.ID
	next := pw.neighbour()
	typed, err := pw.svc.Unlock(ctx, pw.ref, pw.mintKey("active"))
	require.NoError(t, err)

	// Whoever knocks, however: nobody takes a seat, waiting or otherwise, and nothing is
	// written, the room's join count included.
	before := pw.snapshot()
	for where, svc := range pw.instances() {
		_, _, err := svc.Join(ctx, pw.ref, nil, callrules.JoinBody{PrivateRoomID: room.ID, Name: "Nobody", Confirm: confirmed})
		require.ErrorIs(t, err, callrules.ErrNoSession, "a join with no session on %s", where)
		for who, sess := range map[string]callrules.Session{
			"another Callkey, signed in": *next.result.Session,
			"a typed key's session":      typed,
		} {
			_, _, err := pw.joinRoom(svc, &sess, room.ID)
			requireNothingHere(t, err, who+" knocking on "+where)
			// Opening the room is no way round the door either.
			_, err = svc.Start(ctx, sess, callrules.StartBody{Name: "Knocker", Confirm: confirmed, QuoteID: "not-a-quote", IdempotencyKey: pw.next("knock"), PrivateRoomID: room.ID})
			require.Error(t, err, "%s opened the room on %s", who, where)
			_, err = svc.Account(ctx, pw.ref, sess.Token, &callrules.AccountRequest{Action: "quote_call", AccountID: sess.KeyID, PrivateRoomID: room.ID})
			require.Error(t, err, "%s was quoted the room on %s", who, where)
		}
	}
	require.Equal(t, before, pw.snapshot(), "knocking wrote something")
	told, err := pw.replica.SessionCall(ctx, owner)
	require.NoError(t, err)
	require.Empty(t, told.Roster.Waiting, "somebody waits to be let into a private call")
	require.Len(t, told.Roster.InCall, 1)

	// ADMIT AND UNLOCK ARE REFUSED, even with a waiting seat in place that nothing of this
	// service wrote. Locking again is no failure, and the call stays locked.
	waiter := pw.plant(callID, seatWaiting, "")
	for where, svc := range pw.instances() {
		err := svc.Host(ctx, owner, callrules.HostActionRequest{Action: callrules.HostAdmit, Seat: waiter.seat})
		requireRefusal(t, err, callrules.ErrForbidden, callrules.ReasonPrivateRoom, "admit on "+where)
		err = svc.Host(ctx, owner, callrules.HostActionRequest{Action: callrules.HostUnlock})
		requireRefusal(t, err, callrules.ErrForbidden, callrules.ReasonPrivateRoom, "unlock on "+where)
		require.NoError(t, svc.Host(ctx, owner, callrules.HostActionRequest{Action: callrules.HostLock}))
	}
	require.Equal(t, true, pw.row(roomConcept, callID)["status"] == "open" && pw.row(roomConcept, callID)["locked"] == true, "the private call is no longer open and locked")
	// The planted waiter polls: it waits behind the lock, and is never let in.
	for where, svc := range pw.instances() {
		res, err := svc.Queue(ctx, waiter.session)
		require.NoError(t, err)
		require.Equal(t, callrules.OutcomeWait, res.Outcome, "a waiter was let into a private call on %s", where)
		require.Empty(t, res.Pass)
	}
	planted := pw.row(seatConcept, waiter.seat)
	require.Equal(t, seatWaiting, planted["status"])
	require.True(t, rowTime(planted, "letInAt").IsZero(), "a waiter in a private call was admitted past its lock")
}

// TestPrivateRow04NoHostLinkCoHostOrHandOver. Row 4: no host link exists, only a seat of
// the room's own Callkey hosts, and the hand-over never runs.
func TestPrivateRow04NoHostLinkCoHostOrHandOver(t *testing.T) {
	pw := newPrivateWorld(t, "private-row04", true)
	if pw == nil {
		return
	}
	ctx := context.Background()
	front := pw.camera("Front door")
	room := pw.saved("Garage", front.ID)
	start, owner := pw.entered(room.ID)
	callID := start.Call.ID
	_, err := pw.live(pw.replica, owner, callID, front, "start")
	require.NoError(t, err)
	stored := pw.row(roomConcept, callID)
	_, hasHostLink := stored["hostDigest"]
	require.False(t, hasHostLink, "a private call has a host link")
	require.Equal(t, owner.SeatID, bare(stored["hostSeatId"]))

	// Only the owner's seats host: the camera's seat does not.
	for seatID, seat := range pw.seatsIn(callID) {
		require.Equal(t, seatID == owner.SeatID, seat["host"] == true, "seat %s (%v) hosts wrongly", seatID, seat["kind"])
	}

	// A KEY HOLDER'S SEAT IN THE CALL, which nothing of this service writes: an active
	// Callkey that could host a call of its own. In an ordinary call it would be handed a
	// hostless call at once. In a private one the hand-over never runs.
	next := pw.neighbour()
	holder := pw.plant(callID, seatInCall, next.result.Account.KeyID)
	fresh := memql.ContextWithFreshRead(ctx)
	for where, svc := range pw.instances() {
		visit, err := svc.store.roomByID(fresh, pw.owner, "", callID)
		require.NoError(t, err)
		v, err := svc.viewRoom(fresh, *visit)
		require.NoError(t, err)
		to, err := svc.keyHolderIn(fresh, v)
		require.NoError(t, err)
		require.Nil(t, to, "a key holder was chosen to take over a private call on %s", where)
		// With the funding that would also refuse it taken out of the picture, the private
		// mark alone still names nobody, and the same view without the mark names the holder:
		// the check is the mark's, not an accident of every visit being funded.
		unfunded := v
		unfunded.room.roomFunding = roomFunding{}
		to, err = svc.keyHolderIn(fresh, unfunded)
		require.NoError(t, err)
		require.Nil(t, to, "the private mark alone did not stop a hand-over on %s", where)
		unmarked := unfunded
		unmarked.room.PrivateRoomID = ""
		to, err = svc.keyHolderIn(fresh, unmarked)
		require.NoError(t, err)
		require.NotNil(t, to, "the control view names no key holder, so the two checks above prove nothing")
		// And the write a hand-over makes is refused outright.
		var seat seatRow
		for _, s := range v.seats {
			if s.ID == holder.seat {
				seat = s
			}
		}
		requireRefusal(t, svc.handOver(fresh, v, seat, pw.clock.Now()), callrules.ErrForbidden, callrules.ReasonPrivateRoom, "a hand-over in a private call on "+where)
	}
	require.NotEqual(t, true, pw.row(seatConcept, holder.seat)["host"], "a key holder's seat was made a host")

	// The owner is gone from the media server and a pass finds a key holder in the call:
	// no hand-over, and once the owner's seat is closed the call ends, owner_left.
	pw.media.setPresent(callID, person(rowString(pw.row(seatConcept, holder.seat), "identity")))
	require.NoError(t, pw.replica.Reconcile(ctx))
	pw.clock.Advance(callrules.DefaultPolicy().PassTTL)
	require.NoError(t, pw.svc.Reconcile(ctx))
	ended := pw.row(roomConcept, callID)
	require.Equal(t, "ended", ended["status"], "a key holder kept a private call open after its owner was gone")
	require.Equal(t, callrules.EndReasonOwnerLeft, ended["endReason"])
	require.Equal(t, owner.SeatID, bare(ended["hostSeatId"]), "hosting moved")
	require.NotEqual(t, true, pw.row(seatConcept, holder.seat)["host"])
}

// TestPrivateRow05NoBookingNoBookingPageNoCalendarFile. Row 5: a private room is none of
// them. Its quote books nothing and moves no booking, and no agent starts with it.
func TestPrivateRow05NoBookingNoBookingPageNoCalendarFile(t *testing.T) {
	pw := newPrivateWorld(t, "private-row05", true)
	if pw == nil {
		return
	}
	ctx := context.Background()
	room := pw.saved("Garage")
	quote, err := pw.quote(pw.svc, pw.first, room.ID)
	require.NoError(t, err)
	when := pw.clock.Now().Add(2 * time.Hour).Truncate(time.Second)

	// An ordinary booking of the same Callkey, to try to move onto the private quote.
	ordinary := commerceDo(t, pw.callWorld, pw.k, callrules.AccountRequest{Action: "quote_call", ParticipantLimit: 2, DurationMinutes: 60})
	booked, err := pw.svc.Schedule(ctx, pw.first, callrules.ScheduleRequest{QuoteID: ordinary.Quote.QuoteID, IdempotencyKey: pw.next("booking"), Start: when, Minutes: 60, Title: "Ordinary"})
	require.NoError(t, err)
	before := pw.snapshot()

	for where, svc := range pw.instances() {
		_, err := svc.Schedule(ctx, pw.first, callrules.ScheduleRequest{QuoteID: quote.QuoteID, IdempotencyKey: pw.next("booking"), Start: when.Add(3 * time.Hour), Minutes: 60, Title: "Private"})
		requireRefusal(t, err, callrules.ErrForbidden, callrules.ReasonPrivateRoom, "a booking made with a private room's quote on "+where)
		_, err = svc.Reschedule(ctx, pw.first, booked.ID, callrules.ScheduleRequest{QuoteID: quote.QuoteID, IdempotencyKey: pw.next("booking"), Start: when.Add(4 * time.Hour), Minutes: 60, Title: "Private"})
		requireRefusal(t, err, callrules.ErrForbidden, callrules.ReasonPrivateRoom, "a booking moved onto a private room's quote on "+where)
		// Every reader of a quote but the private start goes through this one function: a
		// configured start, a booking, a move and an agent's start or booking.
		h, err := svc.authenticatedKey(ctx, pw.first)
		require.NoError(t, err)
		_, err = svc.readCallQuote(h, quote.QuoteID, true)
		requireRefusal(t, err, callrules.ErrForbidden, callrules.ReasonPrivateRoom, "the general quote reader on "+where)
	}
	require.Equal(t, before, pw.snapshot(), "a refused booking wrote something")
	require.Len(t, pw.rowsOf(scheduledCallConcept), 1, "a booking was written for a private room")

	// The visit itself names no booking, and a booking's link opens only its booking.
	start, _ := pw.entered(room.ID)
	visit := pw.row(roomConcept, start.Call.ID)
	_, hasBooking := visit["scheduledCallId"]
	require.False(t, hasBooking, "a private visit names a booking")
	for _, body := range []callrules.JoinBody{
		{Token: booked.GuestToken, Name: "Guest", Confirm: confirmed},
		{HostToken: booked.HostToken, Name: "Host", Confirm: confirmed},
	} {
		_, _, err := pw.replica.Join(ctx, pw.ref, nil, body)
		require.Error(t, err, "a booking two hours away opened something")
	}
	require.Len(t, pw.seatsIn(start.Call.ID), 1, "a booking's link seated somebody in the private visit")
}

// TestPrivateRow06SomebodysHistoryEntry. Row 6: only the owning Callkey's entry rejoins,
// under rule 1. Nothing is recovered from the entry: the camera's seat, which is the
// Callkey's too, is never handed to a person.
func TestPrivateRow06SomebodysHistoryEntry(t *testing.T) {
	pw := newPrivateWorld(t, "private-row06", true)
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
	page := completeHistory(t, pw.callWorld, owner)
	require.Len(t, page.Calls, 1)
	entry := page.Calls[0].ID

	// The owner's other device, signed in a moment ago, rejoins from History on the
	// other instance: its own new owner seat, which hosts, and not the camera's seat,
	// though the camera's seat is the newest seat of the Callkey in the call.
	phone := pw.signIn()
	joined, phone, err := historyJoin(t, pw.replica, phone, entry)
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, joined.Outcome)
	require.True(t, joined.Host)
	require.NotContains(t, []string{lease.Publication.Identity, start.Join.Identity}, joined.Identity, "a history rejoin was handed another seat's media identity")
	seats := pw.seatsIn(callID)
	require.Len(t, seats, 3)
	require.Equal(t, "person", seats[phone.SeatID]["kind"])
	for seatID, seat := range seats {
		if seat["kind"] == "agent" {
			require.Equal(t, lease.Publication.Identity, seat["identity"], "the camera's seat %s was changed by a history rejoin", seatID)
			require.Equal(t, "Front door", seat["displayName"])
		}
	}

	// ANOTHER CALLKEY has no entry of this call, and naming the owner's entry is a miss.
	// If it somehow held an entry of its own that named the call (written here straight
	// through the store: the service writes none), the seat rule is what refuses it, with
	// the same miss, and nothing is recovered or written.
	next := pw.neighbour()
	foreign := historyRow{
		ID: callrules.HistoryDigest(nil, "an-entry-nobody-wrote", callID), SiteID: pw.site, OwnerUserID: pw.owner, KeyID: next.result.Account.KeyID,
		SourceKind: "room", SourceID: callID, Title: "Garage", Role: "guest", Status: "active", StartedAt: pw.clock.Now(),
	}
	foreign.OrderKey = historyOrder(foreign.StartedAt, foreign.ID)
	require.NoError(t, pw.calls.store.createHistory(ctx, pw.owner, "", foreign, pw.clock.Now()))
	before := pw.snapshot()
	for where, svc := range pw.instances() {
		_, _, err := historyJoin(t, svc, *next.result.Session, entry)
		require.ErrorIs(t, err, callrules.ErrNotFound, "another Callkey rejoined from the owner's history entry on %s", where)
		_, handed, err := historyJoin(t, svc, *next.result.Session, foreign.ID)
		requireNothingHere(t, err, "another Callkey's own entry that names the visit, on "+where)
		require.Empty(t, handed.SeatID, "another Callkey was seated by an entry on %s", where)
	}
	require.Equal(t, before, pw.snapshot())
	require.Len(t, pw.seatsIn(callID), 3)

	// UNDER RULE 1: a third device is refused the same way a join by the room is, the
	// Passkey first when the last check is old. The first device, whose seat is still in
	// the call, reconnects from its entry with no Passkey check at all.
	tablet := pw.signIn()
	pw.clock.Advance(callrules.PrivateRoomVerificationAge + time.Minute)
	_, _, err = historyJoin(t, pw.svc, tablet, entry)
	requireRefusal(t, err, callrules.ErrForbidden, callrules.ReasonVerificationRequired, "a history rejoin with an old Passkey check")
	_, err = accountAssert(t, pw.callWorld, pw.k, tablet.Token, "verify", "")
	require.NoError(t, err)
	_, _, err = historyJoin(t, pw.replica, tablet, entry)
	requireRefusal(t, err, callrules.ErrConflict, "room_full", "a third owner seat by way of History")
	again, _, err := historyJoin(t, pw.replica, owner, entry)
	require.NoError(t, err)
	require.Equal(t, start.Join.Identity, again.Identity, "the first device did not reconnect on its own seat")
	require.Len(t, pw.seatsIn(callID), 3)

	// Once the visit has ended the entry rejoins nothing.
	require.NoError(t, pw.svc.Host(ctx, owner, callrules.HostActionRequest{Action: callrules.HostEnd}))
	_, _, err = historyJoin(t, pw.replica, owner, entry)
	require.ErrorIs(t, err, callrules.ErrEnded)
}

// TestPrivateRow07AStaleOrCopiedCallkeySession. Row 7: sessions are read fresh at every
// join and every pass; a revoked Passkey ends them and their seats; entering asks for
// the Passkey again when the last check is older than five minutes.
func TestPrivateRow07AStaleOrCopiedCallkeySession(t *testing.T) {
	pw := newPrivateWorld(t, "private-row07", true)
	if pw == nil {
		return
	}
	ctx := context.Background()
	room := pw.saved("Garage")

	// A SESSION WHOSE PASSKEY CHECK IS OLD opens nothing: not on the instance it signed in
	// on and not on the other. Its own quote still prices the room, since a quote opens
	// nothing; the start is what asks.
	pw.clock.Advance(callrules.PrivateRoomVerificationAge + time.Second)
	before := pw.snapshot()
	for where, svc := range pw.instances() {
		_, err := pw.enter(svc, pw.first, room.ID)
		requireRefusal(t, err, callrules.ErrForbidden, callrules.ReasonVerificationRequired, "opening the room with an old Passkey check on "+where)
	}
	require.Equal(t, before, pw.snapshot(), "a refused opening wrote something")
	require.Empty(t, pw.media.rooms(), "a refused opening placed a media room")
	// The Passkey is checked on the first instance; the room opens on the second.
	_, err := accountAssert(t, pw.callWorld, pw.k, pw.first.Token, "verify", "")
	require.NoError(t, err)
	start, err := pw.enter(pw.replica, pw.first, room.ID)
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, start.Join.Outcome)
	callID := start.Call.ID
	owner, err := pw.svc.Session(ctx, pw.ref, pw.first.Token)
	require.NoError(t, err)

	// A second device whose check has aged past five minutes is asked again, and the
	// check made on one instance lets it in on the other.
	phone := pw.signIn()
	pw.clock.Advance(callrules.PrivateRoomVerificationAge + time.Second)
	_, _, err = pw.joinRoom(pw.replica, &phone, room.ID)
	requireRefusal(t, err, callrules.ErrForbidden, callrules.ReasonVerificationRequired, "a second device with an old Passkey check")
	require.Len(t, pw.seatsIn(callID), 1)
	_, err = accountAssert(t, pw.callWorld, pw.k, phone.Token, "verify", "")
	require.NoError(t, err)
	_, phone, err = pw.joinRoom(pw.replica, &phone, room.ID)
	require.NoError(t, err)

	// A SIGN-OUT cannot be used to leave a seat behind: it is refused while seated.
	_, err = pw.svc.Account(ctx, pw.ref, phone.Token, &callrules.AccountRequest{Action: "logout"})
	require.Equal(t, callrules.ReasonInAnotherCall, callrules.ReasonOf(err), "a seated session signed out: %v", err)

	// A REVOKED PASSKEY ends every session it opened, on every instance, and its seats.
	// The owner adds a second Passkey, signs in with it on a tablet, and revokes the
	// first: both seats that the first Passkey opened leave, and with them the last owner
	// seat, so the visit ends, owner_left.
	begin, err := pw.svc.Account(ctx, pw.ref, phone.Token, &callrules.AccountRequest{Action: "add_begin"})
	require.NoError(t, err)
	challenge, rp, _ := accountCreation(t, begin)
	spare := newSoftwareAuthenticator(t)
	_, err = pw.replica.Account(ctx, pw.ref, phone.Token, &callrules.AccountRequest{Action: "add_finish", ChallengeID: begin.ChallengeID, Label: "Spare", Credential: spare.Attest(challenge, rp, "https://"+rp)})
	require.NoError(t, err)
	spareKey := pw.k
	spareKey.auth = spare
	tablet, err := accountAssert(t, pw.callWorld, spareKey, "", "login", "")
	require.NoError(t, err)
	_, err = pw.replica.Account(ctx, pw.ref, tablet.Session.Token, &callrules.AccountRequest{Action: "revoke", CredentialID: pw.k.result.Credentials[0].ID})
	require.NoError(t, err)
	ended := pw.row(roomConcept, callID)
	require.Equal(t, "ended", ended["status"], "a visit outlived the Passkey that opened every seat in it")
	require.Equal(t, callrules.EndReasonOwnerLeft, ended["endReason"])
	require.Zero(t, pw.admittedIn(callID))
	for who, sess := range map[string]callrules.Session{"the first device": owner, "the second device": phone} {
		for where, svc := range pw.instances() {
			_, err := svc.Session(ctx, pw.ref, sess.Token)
			require.ErrorIs(t, err, callrules.ErrNoSession, "%s still has a session on %s", who, where)
			_, _, err = pw.joinRoom(svc, &sess, room.ID)
			require.ErrorIs(t, err, callrules.ErrNoSession, "%s joined on %s after its Passkey was revoked", who, where)
			_, err = svc.Start(ctx, sess, callrules.StartBody{Name: "Copied", Confirm: confirmed, QuoteID: "not-a-quote", IdempotencyKey: pw.next("copied"), PrivateRoomID: room.ID})
			require.ErrorIs(t, err, callrules.ErrNoSession, "%s opened the room on %s after its Passkey was revoked", who, where)
		}
	}
	// The remaining Passkey, just used to sign in, opens the room again.
	again, err := pw.enter(pw.svc, *tablet.Session, room.ID)
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, again.Join.Outcome)
}

// TestPrivateRow08OtherSessionsOfTheSameCallkey. Row 8: a typed raw key, or a guest or
// host-link session of the same Callkey, is refused: not a person's own account session.
func TestPrivateRow08OtherSessionsOfTheSameCallkey(t *testing.T) {
	pw := newPrivateWorld(t, "private-row08", true)
	if pw == nil {
		return
	}
	ctx := context.Background()
	room := pw.saved("Garage")
	keyID := pw.k.result.Account.KeyID

	// A TYPED RAW KEY: the Callkey's own spelling, shown once at registration, opens no
	// session at all on a Callkey that has a Passkey.
	require.NotEmpty(t, pw.k.result.Key)
	for where, svc := range pw.instances() {
		_, err := svc.Unlock(ctx, pw.ref, pw.k.result.Key)
		require.ErrorIs(t, err, callrules.ErrForbidden, "the typed key opened a session on %s", where)
	}

	// SESSIONS OF THE SAME CALLKEY THAT ARE NOT A PERSON'S OWN ACCOUNT SESSION, written
	// straight through the store with the Callkey's own id on them: one with no credential
	// (what a key's or a link's session is), as a host and as a guest, and one that
	// carries the owner's credential but no sign-in stamp (what an agent's is).
	now := pw.clock.Now()
	others := map[string]callrules.Session{}
	for name, row := range map[string]newSession{
		"a host session with no credential":                          {Kind: callrules.SessionHost, KeyID: keyID},
		"a guest session with no credential":                         {Kind: callrules.SessionGuest, KeyID: keyID},
		"a session with the owner's credential and no sign-in stamp": {Kind: callrules.SessionGuest, KeyID: keyID, CredentialID: pw.k.result.Credentials[0].ID},
	} {
		token, err := callrules.NewToken(rand.Reader, tokenBytes)
		require.NoError(t, err)
		row.ID, row.SiteID, row.TokenDigest, row.ExpiresAt = id.NewShortId(), pw.site, callrules.Digest(pw.pepper(), []byte(token)), now.Add(time.Hour)
		require.NoError(t, pw.calls.store.createSession(ctx, pw.owner, "", row, now))
		others[name] = callrules.Session{Token: token, Site: pw.ref, KeyID: keyID}
	}
	// A quote of the room, as its owner holds one: the others try to open with it.
	quote, err := pw.quote(pw.svc, pw.first, room.ID)
	require.NoError(t, err)

	attempt := func(stage string) {
		before := pw.snapshot()
		for name, sess := range others {
			for where, svc := range pw.instances() {
				what := name + " " + stage + " on " + where
				_, err := svc.PrivateRoom(ctx, pw.ref, sess.Token, callrules.PrivateRoomRequest{Action: callrules.PrivateRoomList})
				require.Error(t, err, "%s listed the owner's rooms", what)
				_, err = pw.quote(svc, sess, room.ID)
				require.Error(t, err, "%s was quoted the room", what)
				_, err = svc.Start(ctx, sess, callrules.StartBody{Name: "Other", Confirm: confirmed, QuoteID: quote.QuoteID, IdempotencyKey: pw.next("other"), PrivateRoomID: room.ID})
				require.Error(t, err, "%s opened the room", what)
				require.NotEqual(t, callrules.ReasonVerificationRequired, callrules.ReasonOf(err), "%s was asked for a Passkey, as only the owner's own session is", what)
				_, _, err = pw.joinRoom(svc, &sess, room.ID)
				require.Error(t, err, "%s joined the room", what)
				require.NotEqual(t, callrules.ReasonVerificationRequired, callrules.ReasonOf(err), "%s was asked for a Passkey, as only the owner's own session is", what)
				require.NotEqual(t, callrules.ReasonRoomClosed, callrules.ReasonOf(err), "%s was told whether the room is open", what)
			}
		}
		require.Equal(t, before, pw.snapshot(), "a session that is not the owner's own wrote something, %s", stage)
	}
	attempt("while the room is closed")
	start, _ := pw.entered(room.ID)
	attempt("while the room is open")
	require.Len(t, pw.seatsIn(start.Call.ID), 1)
	require.Empty(t, pw.media.removals(), "no identity should have reached the media room to be removed")
}

// TestPrivateRow09AStaleMediaPass. Row 9: a pass names one media room and one identity
// and connects for 120 seconds; every visit is a new media room with new identities,
// deleted when the visit ends; the signalling guard rechecks the seat at every
// connection; and the reconcile pass disconnects any identity without a seat.
func TestPrivateRow09AStaleMediaPass(t *testing.T) {
	pw := newPrivateWorld(t, "private-row09", true)
	if pw == nil {
		return
	}
	ctx := context.Background()
	room := pw.saved("Garage")
	first, owner := pw.entered(room.ID)
	grants, lifetime := verifyPass(t, first.Join.Pass, testMediaConfig().APIKey, testAPISecret)
	require.Equal(t, first.Call.ID, grants.Video.Room, "the pass is for another media room")
	require.Equal(t, first.Join.Identity, grants.Identity)
	require.LessOrEqual(t, lifetime, callrules.DefaultPolicy().PassTTL)
	require.True(t, grants.Video.RoomJoin)
	require.False(t, grants.Video.RoomAdmin || grants.Video.RoomCreate || grants.Video.RoomList, "a person's pass administers the media room")

	// The visit ends: its media room is deleted, and the pass that named it opens no
	// signalling connection on either instance.
	require.NoError(t, pw.replica.Leave(ctx, owner))
	server := bare(pw.row(roomConcept, first.Call.ID)["mediaServerId"])
	require.Contains(t, pw.media.deletions(), fakeMediaRef{Server: server, Room: first.Call.ID})
	for where, svc := range pw.instances() {
		_, err := svc.BeginMediaSignal(ctx, first.Join.Pass)
		require.Error(t, err, "a pass of an ended visit opened a signalling connection on %s", where)
	}

	// The next visit of the same room is a new media room with a new identity, so the old
	// pass names neither.
	second, owner := pw.entered(room.ID)
	require.NotEqual(t, first.Call.ID, second.Call.ID)
	require.NotEqual(t, first.Join.Identity, second.Join.Identity)
	held, ok := pw.media.holding(server, second.Call.ID)
	require.True(t, ok, "the new visit has no media room of its own")
	require.EqualValues(t, 3, held.Max, "two owner seats and the sampler's place, which a private call never fills")
	for where, svc := range pw.instances() {
		_, err := svc.BeginMediaSignal(ctx, first.Join.Pass)
		require.Error(t, err, "the earlier visit's pass opened a connection into the next visit on %s", where)
	}
	// The current pass opens one, and loses it when its seat leaves: the guard reads the
	// seat again at every connection.
	lease, err := pw.replica.BeginMediaSignal(ctx, second.Join.Pass)
	require.NoError(t, err)
	require.Equal(t, second.Join.Identity, lease.Identity)

	// THE RECONCILE PASS DISCONNECTS ANY IDENTITY WITHOUT A SEAT: the earlier visit's
	// identity, turning up in the new media room on a pass that should be dead, is removed
	// by a pass on the other instance; the owner's own identity is left alone.
	pw.media.setPresent(second.Call.ID, person(second.Join.Identity), person(first.Join.Identity))
	require.NoError(t, pw.svc.Reconcile(ctx))
	require.Contains(t, pw.media.removals(), fakeMediaRemoval{Server: server, Room: second.Call.ID, Identity: first.Join.Identity})
	for _, removed := range pw.media.removals() {
		require.NotEqual(t, second.Join.Identity, removed.Identity, "the owner's own identity was disconnected")
	}
	require.Equal(t, "in_call", pw.row(seatConcept, owner.SeatID)["status"])
}

// TestPrivateRow15TheProcessingWorker. Row 15: a private call has no transcript and takes
// no processing choice, so it is never leased to the worker.
func TestPrivateRow15TheProcessingWorker(t *testing.T) {
	pw := newPrivateWorld(t, "private-row15", true)
	if pw == nil {
		return
	}
	ctx := context.Background()
	// The deployable has processing on, and the room has guided skills on: everything
	// that would make an ordinary call processable.
	_, err := pw.builtin(actorContext(pw.developer, auth.RoleDeveloper), "callsPolicySet", map[string]any{"siteId": pw.site, "processingEnabled": 1})
	require.NoError(t, err)
	out, err := pw.svc.PrivateRoom(ctx, pw.ref, pw.first.Token, callrules.PrivateRoomRequest{Action: callrules.PrivateRoomSave, RequestID: pw.next("room"), Room: &callrules.PrivateRoomSpec{Name: "Garage", Insights: true}})
	require.NoError(t, err)
	room := out.Rooms[0]

	// The quote refuses transcription, and what it seals carries none.
	_, err = pw.replica.Account(ctx, pw.ref, pw.first.Token, &callrules.AccountRequest{Action: "quote_call", AccountID: pw.k.result.Account.AccountID, PrivateRoomID: room.ID, Insights: true, Transcription: true})
	requireRefusal(t, err, callrules.ErrInvalid, callrules.ReasonPrivateRoomConfiguration, "a private room's quote that asks for transcription")
	quote, err := pw.quote(pw.replica, pw.first, room.ID)
	require.NoError(t, err)
	require.True(t, quote.Insights)
	require.False(t, quote.Transcription)

	start, owner := pw.entered(room.ID)
	callID := start.Call.ID
	fresh := memql.ContextWithFreshRead(ctx)
	policy, err := pw.calls.store.PolicyFor(fresh, pw.owner, "", pw.site)
	require.NoError(t, err)
	require.True(t, policy.ProcessingEnabled)
	visit, err := pw.calls.store.roomByID(fresh, pw.owner, "", callID)
	require.NoError(t, err)
	// THE CONTROL: the same call without the private mark is one the worker may lease, so
	// the refusals below are the mark's doing and not some other disqualification.
	unmarked := *visit
	unmarked.PrivateRoomID = ""
	require.True(t, processingRoomEligible(unmarked, policy, pw.clock.Now()), "the control call is not eligible, so the checks below prove nothing")
	require.False(t, processingRoomEligible(*visit, policy, pw.clock.Now()), "a private call is eligible for a processing lease")

	for where, svc := range pw.instances() {
		// No processing choice is taken, a withdrawal included.
		for _, choice := range []callrules.ProcessingConsentRequest{
			{RoomID: callID, Identity: start.Join.Identity, Revision: "0", Safety: true},
			{RoomID: callID, Identity: start.Join.Identity, Revision: "0"},
		} {
			err := svc.Host(ctx, owner, callrules.HostActionRequest{Action: "processing_consent", Processing: &choice})
			requireRefusal(t, err, callrules.ErrForbidden, callrules.ReasonPrivateRoom, "a processing choice on "+where)
		}
		// The worker asks for a lease of the room and is given none.
		_, err := svc.processingLease(ctx, pw.ref, callID, "operator", "", false, 100)
		require.Error(t, err, "a private call was leased to the worker on %s", where)
		// The session says so to the page: nothing is available to choose.
		told, err := svc.SessionCall(ctx, owner)
		require.NoError(t, err)
		if told.Processing != nil {
			require.False(t, told.Processing.Eligible)
			require.Empty(t, told.Processing.Speakers)
		}
		require.Nil(t, told.Transcript, "a private call has a transcript status")
		// Stopping a transcription that was never on is the ordinary refusal.
		err = svc.Host(ctx, owner, callrules.HostActionRequest{Action: callrules.HostStopTranscription})
		require.Equal(t, "transcription_not_on", callrules.ReasonOf(err))
	}
	require.Empty(t, pw.rowsOf(processingConcept), "a processing journal was written for a private call")
	require.Empty(t, pw.rowsOf(transcriptStateConcept), "a transcript was opened for a private call")
	require.Empty(t, rowString(pw.row(seatConcept, owner.SeatID), "transcriptNotice"))

	// AN ENDED VISIT IS NOT PROCESSED EITHER. An ordinary call takes words already heard
	// for a short grace after it ends; a private call's end opens no such window. The
	// control is again the same row without the mark.
	require.NoError(t, pw.replica.Leave(ctx, owner))
	ended, err := pw.calls.store.roomByID(fresh, pw.owner, "", callID)
	require.NoError(t, err)
	require.False(t, ended.open())
	unmarked = *ended
	unmarked.PrivateRoomID = ""
	require.True(t, processingEndGrace(unmarked, policy, nil, pw.clock.Now()), "the control call has no end grace, so the check below proves nothing")
	require.False(t, processingEndGrace(*ended, policy, nil, pw.clock.Now()), "an ended private call is within a processing grace")
}

// TestPrivateRow16AnOperator. Row 16: no builtin seats anybody in a call, and no client
// reads a calls row.
func TestPrivateRow16AnOperator(t *testing.T) {
	pw := newPrivateWorld(t, "private-row16", true)
	if pw == nil {
		return
	}
	ctx := context.Background()
	front := pw.camera("Front door")
	room := pw.saved("Garage", front.ID)
	start, owner := pw.entered(room.ID)
	callID := start.Call.ID

	// NO CLIENT READS A CALLS ROW: the saved room, the visit and its seats come back to
	// nobody at client origin, whoever they are, though the server's own reader finds each.
	forms := map[string]string{
		"the saved room by id":    fmt.Sprintf(`concept==%s && id==%q`, privateRoomConcept, privateRoomConcept+":"+room.ID),
		"every saved room":        `concept==` + privateRoomConcept,
		"the visit's room by id":  fmt.Sprintf(`concept==%s && id==%q`, roomConcept, roomConcept+":"+callID),
		"the visit's seats":       fmt.Sprintf(`concept==%s && roomId==%q`, seatConcept, roomConcept+":"+callID),
		"the owner's source list": `concept==` + resourceConcept,
	}
	for name, query := range forms {
		res, err := pw.eng.Execute(auth.ContextWithInternalOrigin(actorContext(pw.owner, auth.RoleWriter)), query)
		require.NoError(t, err, "%s: the control read failed, so the refusals below prove nothing", name)
		require.NotEmpty(t, memql.MaterializeRows(res), "%s: the control read found nothing, so the refusals below prove nothing", name)
		for caller, client := range map[string]context.Context{
			"the site's owner":  actorContext(pw.owner, auth.RoleWriter),
			"a cluster owner":   actorContext(pw.operator, auth.RoleOwner),
			"the site's member": actorContext(pw.developer, auth.RoleDeveloper),
			"a stranger":        actorContext(pw.stranger, auth.RoleWriter),
		} {
			res, err := pw.eng.Execute(client, query)
			if err != nil {
				continue // a refusal is a refusal
			}
			rows := memql.MaterializeRows(res)
			raw, _ := json.Marshal(rows)
			require.Empty(t, rows, "%s read %s: %s", caller, name, raw)
		}
	}

	// NO BUILTIN SEATS ANYBODY. An operator, and a person who holds the deployable's calls
	// part, make every act the calls builtins give them, and the visit's seats are what
	// they were. A key they mint enters nothing: its session is not the room's own.
	before := pw.snapshot()
	seats := pw.seatsIn(callID)
	minted := ""
	for who, actor := range map[string]context.Context{
		"a cluster owner":              actorContext(pw.operator, auth.RoleOwner),
		"a holder of the calls part":   actorContext(pw.developer, auth.RoleDeveloper),
		"the site's owner as a writer": actorContext(pw.owner, auth.RoleWriter),
	} {
		_, _ = pw.builtin(actor, "callsMediaServers", map[string]any{})
		_, _ = pw.builtin(actor, "callsPolicySet", map[string]any{"siteId": pw.site, "maxPeople": 100})
		_, _ = pw.builtin(actor, "callsSiteEnable", map[string]any{"siteId": pw.site, "on": true})
		if rows, err := pw.builtin(actor, "callsTestKeyCreate", map[string]any{"siteId": pw.site, "label": "Operator " + who}); err == nil && len(rows) == 1 {
			minted = rowString(rows[0], "key")
		}
		// The cluster's own acts refuse everybody but their automation.
		_, err := pw.builtin(actor, "callsReconcile", map[string]any{})
		require.Error(t, err, "%s ran a reconcile pass", who)
	}
	require.Equal(t, seats, pw.seatsIn(callID), "a builtin changed who is seated in the private visit")
	require.NotEmpty(t, minted, "no test key was minted, so the checks below prove nothing")
	typed, err := pw.svc.Unlock(ctx, pw.ref, minted)
	require.NoError(t, err)
	before = pw.snapshot()
	for where, svc := range pw.instances() {
		_, _, err := pw.joinRoom(svc, &typed, room.ID)
		requireNothingHere(t, err, "an operator's minted key joining on "+where)
		_, err = svc.PrivateRoom(ctx, pw.ref, typed.Token, callrules.PrivateRoomRequest{Action: callrules.PrivateRoomList})
		require.Error(t, err, "an operator's minted key listed private rooms on %s", where)
		_, err = pw.live(svc, typed, callID, front, "start")
		require.Error(t, err, "an operator's minted key started a camera on %s", where)
	}
	require.Equal(t, before, pw.snapshot(), "an operator's key wrote something")
	require.Len(t, pw.seatsIn(callID), 1)
	told, err := pw.replica.SessionCall(ctx, owner)
	require.NoError(t, err)
	require.Len(t, told.Roster.InCall, 1)
}

// TestPrivateRow17APageThatOnlyHidesAButton. Row 17: every refusal is the service's. The
// page not offering something is not what refuses it. Each control a private room's
// screen leaves out is asked of the service directly, by the owner's own seat, on the
// instance that did not open the visit.
func TestPrivateRow17APageThatOnlyHidesAButton(t *testing.T) {
	pw := newPrivateWorld(t, "private-row17", true)
	if pw == nil {
		return
	}
	ctx := context.Background()
	front, stray := pw.camera("Front door"), pw.camera("Not in this room")
	room := pw.saved("Garage", front.ID)
	start, owner := pw.entered(room.ID)
	callID := start.Call.ID
	told, err := pw.svc.SessionCall(ctx, owner)
	require.NoError(t, err)
	quote, err := pw.quote(pw.svc, pw.first, room.ID)
	require.NoError(t, err)
	waiter := pw.plant(callID, seatWaiting, "")
	never, err := callrules.NewToken(rand.Reader, tokenBytes)
	require.NoError(t, err)
	b := pw.replica

	refused := map[string]struct {
		err    error
		class  error
		reason string
	}{}
	add := func(control string, err error, class error, reason string) {
		refused[control] = struct {
			err    error
			class  error
			reason string
		}{err, class, reason}
	}
	_, err = b.InvitationLink(ctx, owner, callrules.InvitationLinkRequest{Identity: start.Join.Identity})
	add("Add someone: recover a link", err, callrules.ErrForbidden, callrules.ReasonPrivateRoom)
	_, err = b.Invite(ctx, owner, callrules.InviteRequest{Email: "guest@example.test", Token: never})
	add("Add someone: send an invitation", err, callrules.ErrForbidden, callrules.ReasonPrivateRoom)
	add("Lock call: unlock", b.Host(ctx, owner, callrules.HostActionRequest{Action: callrules.HostUnlock}), callrules.ErrForbidden, callrules.ReasonPrivateRoom)
	add("Waiting to join: admit", b.Host(ctx, owner, callrules.HostActionRequest{Action: callrules.HostAdmit, Seat: waiter.seat}), callrules.ErrForbidden, callrules.ReasonPrivateRoom)
	add("Leave: keep call running", b.LeaveWithOptions(ctx, owner, callrules.LeaveRequest{Mode: callrules.LeaveKeepRunning, LeaveToken: told.LeaveToken, IdempotencyKey: pw.next("leave")}), callrules.ErrForbidden, callrules.ReasonPrivateRoom)
	add("Leave: give everyone five minutes", b.LeaveWithOptions(ctx, owner, callrules.LeaveRequest{Mode: callrules.LeaveWrapUp, LeaveToken: told.LeaveToken, IdempotencyKey: pw.next("leave")}), callrules.ErrForbidden, callrules.ReasonPrivateRoom)
	add("Insights: a processing choice", b.Host(ctx, owner, callrules.HostActionRequest{Action: "processing_consent", Processing: &callrules.ProcessingConsentRequest{RoomID: callID, Identity: start.Join.Identity, Revision: "0", Safety: true}}), callrules.ErrForbidden, callrules.ReasonPrivateRoom)
	_, err = b.Schedule(ctx, pw.first, callrules.ScheduleRequest{QuoteID: quote.QuoteID, IdempotencyKey: pw.next("booking"), Start: pw.clock.Now().Add(2 * time.Hour).Truncate(time.Second), Minutes: 60, Title: "Private"})
	add("Schedule call", err, callrules.ErrForbidden, callrules.ReasonPrivateRoom)
	_, err = pw.live(b, owner, callID, stray, "start")
	add("Sources: a source that is not the room's camera", err, callrules.ErrConflict, callrules.ReasonPrivateRoomCamera)
	_, err = b.PrivateRoom(ctx, pw.ref, pw.first.Token, callrules.PrivateRoomRequest{Action: callrules.PrivateRoomRemove, ID: room.ID, ExpectedRevision: room.Revision})
	add("Remove the room while it is open", err, callrules.ErrConflict, callrules.ReasonPrivateRoomOpen)
	for control, got := range refused {
		requireRefusal(t, got.err, got.class, got.reason, control)
	}

	// None of it changed the call: still open, still locked, one seat in it, one waiting
	// seat that was never let in, no alias, no booking.
	visit := pw.row(roomConcept, callID)
	require.Equal(t, "open", visit["status"])
	require.Equal(t, true, visit["locked"])
	require.Equal(t, 1, pw.admittedIn(callID))
	require.Equal(t, seatWaiting, pw.row(seatConcept, waiter.seat)["status"])
	require.Empty(t, pw.rowsOf(invitationLinkConcept))
	require.Empty(t, pw.rowsOf(scheduledCallConcept))
	require.Zero(t, pw.sources.created)
	// What the screen does keep still works: one Leave, which closes the room.
	require.NoError(t, b.LeaveWithOptions(ctx, owner, callrules.LeaveRequest{LeaveToken: told.LeaveToken, IdempotencyKey: pw.next("leave")}))
	require.Equal(t, callrules.EndReasonOwnerLeft, pw.row(roomConcept, callID)["endReason"])
}

// TestPrivateRow18OffUntilTurnedOn. Row 18: private rooms are off for a deployable
// (privateRooms, off by default) until an operator turns them on, and a private call is
// stored locked, which is what a replica that predates the mark would still honour.
func TestPrivateRow18OffUntilTurnedOn(t *testing.T) {
	pw := newPrivateWorld(t, "private-row18", false)
	if pw == nil {
		return
	}
	ctx := context.Background()
	account := pw.k.result.Account.AccountID
	someRoom := privateRoomID(pw.site, account, "a-room-nobody-saved")

	// OFF BY DEFAULT: nothing of private rooms is offered, to the Callkey's own signed-in
	// session, on either instance, and nothing is written.
	off := func(stage string) {
		before := pw.snapshot()
		for where, svc := range pw.instances() {
			snapshot, err := svc.Account(ctx, pw.ref, pw.first.Token, nil)
			require.NoError(t, err)
			require.False(t, snapshot.Capabilities.PrivateRooms, "private rooms are offered %s on %s", stage, where)
			for name, req := range map[string]callrules.PrivateRoomRequest{
				"a list": {Action: callrules.PrivateRoomList},
				"a save": {Action: callrules.PrivateRoomSave, RequestID: pw.next("room"), Room: &callrules.PrivateRoomSpec{Name: "Garage"}},
			} {
				_, err := svc.PrivateRoom(ctx, pw.ref, pw.first.Token, req)
				requireRefusal(t, err, callrules.ErrForbidden, callrules.ReasonPrivateRoomsDisabled, name+" "+stage+" on "+where)
			}
			_, err = svc.Account(ctx, pw.ref, pw.first.Token, &callrules.AccountRequest{Action: "quote_call", AccountID: account, PrivateRoomID: someRoom})
			requireRefusal(t, err, callrules.ErrForbidden, callrules.ReasonPrivateRoomsDisabled, "a quote "+stage+" on "+where)
		}
		require.Equal(t, before, pw.snapshot(), "a request for private rooms wrote something %s", stage)
	}
	off("as shipped")
	require.Empty(t, pw.rowsOf(privateRoomConcept))

	// Turned on, through the operator's builtin: the other instance offers them at once,
	// since the switch is a row read on every request.
	turn := func(on int) {
		_, err := pw.builtin(actorContext(pw.developer, auth.RoleDeveloper), "callsPolicySet", map[string]any{"siteId": pw.site, "privateRooms": on})
		require.NoError(t, err)
	}
	turn(1)
	snapshot, err := pw.replica.Account(ctx, pw.ref, pw.first.Token, nil)
	require.NoError(t, err)
	require.True(t, snapshot.Capabilities.PrivateRooms)
	room := pw.saved("Garage")
	start, owner := pw.entered(room.ID)
	callID := start.Call.ID
	require.Equal(t, true, pw.row(roomConcept, callID)["locked"], "a private call is not stored locked")

	// WHAT THE LOCK IS FOR. A replica that predates private rooms does not know the mark;
	// what it knows is a locked call with no link. The worst it could write is a waiting
	// seat, and DecideJoin, which it does run, never lets one past a lock.
	waiter := pw.plant(callID, seatWaiting, "")
	visit, err := pw.calls.store.roomByID(memql.ContextWithFreshRead(ctx), pw.owner, "", callID)
	require.NoError(t, err)
	state := callrules.RoomState{Locked: visit.Locked, People: 1}
	require.Equal(t, callrules.OutcomeWait, callrules.DecideJoin(state, callrules.JoinAsk{Kind: callrules.KindPerson}, callrules.DefaultPolicy(), 10).Outcome)
	res, err := pw.replica.Queue(ctx, waiter.session)
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeWait, res.Outcome)

	// TURNED OFF AGAIN WHILE A VISIT IS OPEN. No new room, quote, visit or seat; the visit
	// that is open keeps every closure, because they read the call's own mark, and the
	// seat already in it reconnects.
	turn(0)
	off("after being turned off")
	phone := pw.signIn()
	for where, svc := range pw.instances() {
		_, _, err := pw.joinRoom(svc, &phone, room.ID)
		requireRefusal(t, err, callrules.ErrForbidden, callrules.ReasonPrivateRoomsDisabled, "a new owner seat with the switch off on "+where)
		_, err = svc.InvitationLink(ctx, owner, callrules.InvitationLinkRequest{Identity: start.Join.Identity})
		requireRefusal(t, err, callrules.ErrForbidden, callrules.ReasonPrivateRoom, "link recovery with the switch off on "+where)
		requireRefusal(t, svc.Host(ctx, owner, callrules.HostActionRequest{Action: callrules.HostUnlock}), callrules.ErrForbidden, callrules.ReasonPrivateRoom, "unlock with the switch off on "+where)
		back, _, err := svc.Join(ctx, pw.ref, &owner, callrules.JoinBody{Name: "Owner", Confirm: confirmed})
		require.NoError(t, err, "the seat already in the visit could not reconnect on %s", where)
		require.Equal(t, start.Join.Identity, back.Identity)
	}
	require.Len(t, pw.seatsIn(callID), 2, "the owner's seat and the planted waiter, and nobody else")
	// The visit still ends as a private one, and with the switch off none is opened after it.
	require.NoError(t, pw.replica.Leave(ctx, owner))
	require.Equal(t, callrules.EndReasonOwnerLeft, pw.row(roomConcept, callID)["endReason"])
	turn(1)
	quote, err := pw.quote(pw.svc, pw.first, room.ID)
	require.NoError(t, err)
	turn(0)
	_, err = pw.replica.Start(ctx, pw.first, callrules.StartBody{Name: "Owner", Confirm: confirmed, QuoteID: quote.QuoteID, IdempotencyKey: pw.next("visit"), PrivateRoomID: room.ID})
	requireRefusal(t, err, callrules.ErrForbidden, callrules.ReasonPrivateRoomsDisabled, "a visit opened with a quote from before the switch was turned off")
}

// TestPrivateRow19AnIdentityThatHoldsNoSeat. Row 19: disconnected by the reconcile pass,
// with no exemption. An ordinary call exempts the worker's sampler while it holds a live
// processing lease; a private call is never eligible for processing, so even a processing
// journal that names a live lease for an identity keeps it in nothing. The control shows
// that the same journal WOULD exempt the same identity in the same call without the mark.
func TestPrivateRow19AnIdentityThatHoldsNoSeat(t *testing.T) {
	pw := newPrivateWorld(t, "private-row19", true)
	if pw == nil {
		return
	}
	ctx := context.Background()
	_, err := pw.builtin(actorContext(pw.developer, auth.RoleDeveloper), "callsPolicySet", map[string]any{"siteId": pw.site, "processingEnabled": 1})
	require.NoError(t, err)
	front := pw.camera("Front door")
	room := pw.saved("Garage", front.ID)
	start, owner := pw.entered(room.ID)
	callID := start.Call.ID
	lease, err := pw.live(pw.svc, owner, callID, front, "start")
	require.NoError(t, err)
	server := bare(pw.row(roomConcept, callID)["mediaServerId"])

	// A processing journal for the room that names a live lease, as if the worker had
	// been granted one: written straight through the store, since the service grants none.
	fresh := memql.ContextWithFreshRead(ctx)
	visit, err := pw.calls.store.roomByID(fresh, pw.owner, "", callID)
	require.NoError(t, err)
	journal := newProcessing(*visit)
	journal.Lease = processingLeaseState{ID: "forged-lease", Identity: "sampler-identity", Owner: "operator", ExpiresAt: pw.clock.Now().Add(time.Hour),
		Tracks: []processingTrack{{RoomID: callID, ParticipantID: owner.SeatID, MediaIdentity: start.Join.Identity, TrackID: "TR_microphone"}}}
	require.NoError(t, pw.calls.store.saveProcessing(ctx, pw.owner, "", journal, pw.clock.Now()))
	unmarked := *visit
	unmarked.PrivateRoomID = ""
	for where, svc := range pw.instances() {
		control, err := svc.processingSampler(fresh, unmarked, "sampler-identity")
		require.NoError(t, err)
		require.True(t, control, "the forged lease would exempt nobody in an ordinary call either on %s, so the check below proves nothing", where)
		exempt, err := svc.processingSampler(fresh, *visit, "sampler-identity")
		require.NoError(t, err)
		require.False(t, exempt, "a sampler is exempt in a private call on %s", where)
	}

	// Who the media server shows: the owner, the room's live camera, the forged sampler, and
	// a stranger. A pass on the instance that opened nothing here disconnects the two that
	// hold no seat, and nobody who holds one.
	seated := []string{start.Join.Identity, lease.Publication.Identity}
	pw.media.setPresent(callID, person(seated[0]), person(seated[1], MediaTrack{SID: "TR_camera", Source: "camera"}), person("sampler-identity"), person("a-stranger"))
	require.NoError(t, pw.replica.Reconcile(ctx))
	removed := []string{}
	for _, removal := range pw.media.removals() {
		require.Equal(t, fakeMediaRef{Server: server, Room: callID}, fakeMediaRef{Server: removal.Server, Room: removal.Room})
		removed = append(removed, removal.Identity)
	}
	slices.Sort(removed)
	require.Equal(t, []string{"a-stranger", "sampler-identity"}, slices.Compact(removed), "the pass did not disconnect exactly the identities without a seat")
	require.Equal(t, "open", pw.row(roomConcept, callID)["status"])
	require.Equal(t, 2, pw.admittedIn(callID))

	// The media server's own word that an unseated identity connected is answered the same
	// way, on the other instance: removed, the sampler included.
	for _, identity := range []string{"sampler-identity", "another-stranger"} {
		outcome, err := pw.svc.applyMediaEvent(ctx, mediaEvent{Kind: eventParticipantJoined, Room: callID, Identity: identity, ParticipantSID: "PA_" + identity, At: pw.clock.Now().Add(time.Second)})
		require.NoError(t, err)
		require.Equal(t, outcomeRemoved, outcome, "%s joined a private call with no seat and was left in it", identity)
	}
}

// TestTheThreeSeatWritersAskThePrivateSeatRule: three places write a seat (the opening of
// a call's room, a join, the start of a source), and each asks the one rule before it
// decides anything else. The public acts refuse a stranger earlier than these, by design,
// so this test hands each writer a stranger directly, under no earlier check, and holds
// it to refusing: with the miss a link that opens nothing gets, before a seat, a session
// or a guest Callkey is written and before the join attempt is counted.
func TestTheThreeSeatWritersAskThePrivateSeatRule(t *testing.T) {
	pw := newPrivateWorld(t, "private-writers", true)
	if pw == nil {
		return
	}
	ctx := context.Background()
	front, stray := pw.camera("Front door"), pw.camera("Not in this room")
	room := pw.saved("Garage", front.ID)
	start, owner := pw.entered(room.ID)
	callID := start.Call.ID
	// Another Callkey with everything a source of its own needs: credit, a passed age
	// check and a camera in its own library. Only the rule stands between it and a seat.
	next := pw.verifiedNeighbour()
	theirs := pw.cameraOf(*next.result.Session, "A neighbour's camera")
	typed, err := pw.svc.Unlock(ctx, pw.ref, pw.mintKey("active"))
	require.NoError(t, err)
	strangers := map[string]callrules.Session{
		"another Callkey, signed in with its own Passkey": *next.result.Session,
		"a typed key's session":                           typed,
	}
	// The owner again, signed in on a device that holds no seat in the visit.
	elsewhere := pw.signIn()
	fresh := memql.ContextWithFreshRead(ctx)
	now := pw.clock.Now()
	for where, svc := range pw.instances() {
		visit, err := svc.store.roomByID(fresh, pw.owner, "", callID)
		require.NoError(t, err)
		server, err := svc.store.MediaServerByID(fresh, visit.MediaServerID)
		require.NoError(t, err)
		policy, err := svc.store.PolicyFor(fresh, pw.owner, "", pw.site)
		require.NoError(t, err)
		config, err := decodeUsageConfig(visit.UsageConfig)
		require.NoError(t, err)
		before := pw.snapshot()

		// 1. A JOIN (joinGated), by a stranger's session and by nobody's.
		for who, sess := range strangers {
			held, pepper, err := svc.session(fresh, pw.ref, sess.Token, now)
			require.NoError(t, err)
			_, _, _, err = svc.joinGated(ctx, pw.ref, *visit, *server, policy, held, joinAsk{name: "Stranger", confirm: confirmed, asHost: true, pepper: pepper, token: sess.Token})
			requireNothingHere(t, err, "the gated join for "+who+" on "+where)
		}
		_, handed, _, err := svc.joinGated(ctx, pw.ref, *visit, *server, policy, nil, joinAsk{name: "Nobody", confirm: confirmed, pepper: pw.pepper(), link: "a-link-of-some-kind"})
		requireNothingHere(t, err, "the gated join for a link with no session on "+where)
		require.Empty(t, handed.Token, "a refused join handed out a session on %s", where)
		require.Equal(t, before, pw.snapshot(), "a refused join wrote something, or was counted, on %s", where)

		// 2. THE OPENING OF A ROOM (openRoom), named for the saved room by somebody else.
		identity, err := callrules.NewToken(rand.Reader, identityBytes)
		require.NoError(t, err)
		for who, sess := range strangers {
			held, pepper, err := svc.session(fresh, pw.ref, sess.Token, now)
			require.NoError(t, err)
			for whose, keyID := range map[string]string{"under the owner's Callkey": pw.k.result.Account.KeyID, "under the stranger's own Callkey": held.KeyID} {
				_, _, _, err = svc.openRoom(fresh, pw.ref, *server, policy, held, joinAsk{name: "Stranger", confirm: confirmed, asHost: true, pepper: pepper, token: sess.Token}, roomOpening{
					roomID: id.NewShortId(), identity: identity, keyID: keyID, host: true, locked: true, class: callrules.ClassNewCall,
					title: "Garage", configuration: &config, privateRoomID: room.ID,
				}, callrules.Session{}, nil, now)
				requireNothingHere(t, err, "the opening for "+who+" "+whose+" on "+where)
			}
		}
		// An opening that names the room but is shaped as no private opening is: with a
		// link's digest, unlocked, or for a booking. Even the owner's own session is refused.
		ownerRow, pepper, err := svc.session(fresh, pw.ref, owner.Token, now)
		require.NoError(t, err)
		for shape, o := range map[string]roomOpening{
			"with a guest link's digest": {guestDigest: callrules.Digest(pepper, []byte("a-guest-link")), host: true, locked: true},
			"with a host link's digest":  {hostDigest: callrules.Digest(pepper, []byte("a-host-link")), host: true, locked: true},
			"unlocked":                   {host: true},
			"for a booking":              {scheduledCallID: "a-booking", host: true, locked: true},
			"with no configuration":      {host: true, locked: true},
		} {
			o.roomID, o.identity, o.keyID, o.class, o.privateRoomID = id.NewShortId(), identity, pw.k.result.Account.KeyID, callrules.ClassNewCall, room.ID
			if shape != "with no configuration" {
				o.configuration = &config
			}
			_, _, _, err = svc.openRoom(fresh, pw.ref, *server, policy, ownerRow, joinAsk{name: "Owner", confirm: confirmed, asHost: true, pepper: pepper, token: owner.Token}, o, callrules.Session{}, nil, now)
			requireNothingHere(t, err, "an opening "+shape+" on "+where)
		}
		// A configuration wider than the saved room's is refused to the owner too.
		wider := config
		wider.ParticipantLimit = 8
		_, _, _, err = svc.openRoom(fresh, pw.ref, *server, policy, ownerRow, joinAsk{name: "Owner", confirm: confirmed, asHost: true, pepper: pepper, token: owner.Token}, roomOpening{
			roomID: id.NewShortId(), identity: identity, keyID: pw.k.result.Account.KeyID, host: true, locked: true, class: callrules.ClassNewCall,
			configuration: &wider, privateRoomID: room.ID,
		}, callrules.Session{}, nil, now)
		requireRefusal(t, err, callrules.ErrConflict, "quote_expired", "an opening with eight seats where the room works out to three, on "+where)
		require.Equal(t, before, pw.snapshot(), "a refused opening wrote something on %s", where)

		// 3. THE START OF A SOURCE (startResource). The public act asks the rule before it
		// gets here (Resource, so that a refused switch stops nothing), so the writer is
		// handed requests that ONLY THE RULE refuses: another Callkey starting the room's
		// camera or a camera of its own library, which has everything else a source's
		// start asks for, and the owner starting a source of their own library that the
		// room does not name. A writer that did not ask would start each of them.
		for who, sess := range strangers {
			h, err := svc.authenticatedKey(fresh, sess)
			require.NoError(t, err)
			library, err := svc.store.resourceState(fresh, pw.owner, "", pw.site, h.row.KeyID)
			require.NoError(t, err)
			for which, camera := range map[string]callrules.ResourceInfo{"the room's camera": front, "a camera of the neighbour's library": theirs} {
				_, err = svc.startResource(fresh, h, library, *visit, callrules.ResourceRequest{Action: "start", ResourceID: camera.ID, RoomID: callID, ExpectedRevision: camera.Revision, RequestID: pw.next("lease")})
				requireNothingHere(t, err, which+" started by "+who+" on "+where)
			}
		}
		ownerKey, err := svc.authenticatedKey(fresh, owner)
		require.NoError(t, err)
		ownLibrary, err := svc.store.resourceState(fresh, pw.owner, "", pw.site, ownerKey.row.KeyID)
		require.NoError(t, err)
		_, err = svc.startResource(fresh, ownerKey, ownLibrary, *visit, callrules.ResourceRequest{Action: "start", ResourceID: stray.ID, RoomID: callID, ExpectedRevision: stray.Revision, RequestID: pw.next("lease")})
		requireRefusal(t, err, callrules.ErrConflict, callrules.ReasonPrivateRoomCamera, "the owner's source that the room does not name, handed to the writer on "+where)
		// A CAMERA'S SEAT IS GIVEN ONLY FROM AN OWNER SEAT. The owner's own fresh sign-in on
		// a device that holds no seat in the visit starts nothing, though the camera is the
		// room's own.
		unseated, err := svc.authenticatedKey(fresh, elsewhere)
		require.NoError(t, err)
		_, err = svc.startResource(fresh, unseated, ownLibrary, *visit, callrules.ResourceRequest{Action: "start", ResourceID: front.ID, RoomID: callID, ExpectedRevision: front.Revision, RequestID: pw.next("lease")})
		requireNothingHere(t, err, "the room's camera started by the owner's session that holds no seat, on "+where)
		require.Equal(t, before, pw.snapshot(), "a refused source start wrote something on %s", where)
		require.Zero(t, pw.sources.created, "a refused source start reached the gateway on %s", where)
	}
	require.Len(t, pw.seatsIn(callID), 1)
	require.Empty(t, pw.rowsOf(queueEntryConcept))
}
