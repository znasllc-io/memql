package calls

import (
	"context"
	"encoding/json"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"time"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
)

// private_visit.go -- A PRIVATE ROOM'S VISIT: the call a saved private room opens, who may
// take a seat in it, and how it ends. Design record: memql-callkey
// docs/design/2026-12-01-private-rooms.md, including its code, approved-agent and watch rules.
// The saved room is private_rooms.go's; the rule that decides a seat is the pure
// module's (component/calls private_room.go, DecidePrivateSeat).
//
// # A visit is an ordinary configured call, marked
//
// Entering a saved room opens a VISIT: a configured, quoted, metered call with its own
// reserve, meter, hard end, settlement and history entry (usage_quote.go, usage_start.go),
// whose room row names the saved room (v1:calls:room.privateRoomId, roomRow.private).
// That one field, written at creation and by no update, is what every closure below
// reads. It is a field of its own and not part of the configuration, so a configuration
// that cannot be decoded can never make a private call read as an ordinary one.
//
// THE ENGINE WORKS A VISIT'S CONFIGURATION OUT FROM THE SAVED ROOM, AND A REQUEST CANNOT
// WIDEN IT (callrules.PrivateVisitConfiguration): two owner seats, one exact-room agent,
// one live camera and the chosen code-guest places; resource sharing when the room has
// cameras, Insights only when the
// owner turned it on for the room, never transcription, never family mode. The quote
// names the room in place of a configuration and seals what the engine worked out with
// the room's revision; the start works it out again, under the Callkey's gates, and
// refuses a quote whose room changed since (quote_expired).
//
// # Who may take a seat
//
// THREE PLACES WRITE A SEAT, and each asks DecidePrivateSeat before DecideJoin, from rows
// read fresh under the call's gates: the opening of a visit (openRoom, through
// privateOpeningAllowed), a join (joinGated, through privateJoinAllowed) and the start of
// a source (startResource, through privateSourceAllowed, which the switch asks too before
// it stops the live camera). A refusal comes before a seat, a session or a guest Callkey
// is written and before the join attempt is counted. Anybody who is not the room's own
// signed-in Callkey is answered the one 404 a link that opens nothing gets
// (privateSeatRefusal); the owner's own reasons are in the pure module's file note.
//
// # The closures, and where each is held
//
//   - NO LINKS. A visit is opened with no guest and no host link, so its row stores no
//     digest of one (startPrivate hands openRoom none, and createRoom writes none) and a
//     start answers the call's id and no token (privateStartAnswer). Link recovery and an
//     email invitation are refused private_room (invitation_link.go, invitation.go).
//   - NOBODY WAITS TO BE LET IN. Nothing but the rule writes a seat, so no newcomer gets
//     even a waiting one. The call is also stored locked and refuses unlock and admit
//     (host.go setLock, admit), which is what an older replica that does not know the
//     mark would still honour (the record's never table, row 18). The media server's own
//     line, when it has no seat free, still applies to the owner.
//   - HOSTING NEVER MOVES TO ANOTHER CALLKEY. Every human owner seat hosts. A room-approved
//     agent is non-hosting beside the owner and hosts only its unattended watch. No co-host
//     or hand-over to another key holder runs (host.go keyHolderIn, handOver).
//   - OWNER ABSENCE ENDS THE VISIT, EXCEPT THE APPROVED WATCH. The last human owner leaving
//     ends it owner_left unless privateWatchContinues finds the exact active hosting viewing.
//     That exception removes code guests; a camera, guest or agent without it keeps nothing
//     open. No grace, keep-running or wrap-up applies. A dropped owner connection is first
//     reconciled under the ordinary absence lifetime before the same decision runs.
//   - NO BOOKING. A private quote starts a visit and nothing else: readCallQuote refuses
//     it for schedule/reschedule. Only its exact approved watch agent's private start may
//     use it, within the grant's limits (private_agent_opening.go).
//   - HISTORY. The owning Callkey's history entry rejoins an open visit as any other join
//     of the owner does, under the rule; nothing is recovered from the entry (service.go
//     Join). No other Callkey has an entry to ask with, and the rule would refuse it.
//   - NO TRANSCRIPT AND NO PROCESSING. The configuration never carries transcription, the
//     call refuses processing_consent, and it is never eligible for a processing lease
//     (processing.go), so the worker's sampler is never let in. The reconcile pass removes
//     ordinary identities without seats; only the exact current viewing's short hidden
//     capture connection is exempt, and only while its authority and binding remain live.
//   - OFF UNTIL TURNED ON. A deployable's privateRooms policy switch is off by default;
//     without it no room is saved, quoted, opened or newly entered (privateRoomHolder,
//     privateSeatAllowed). A visit already open keeps every closure whatever the switch
//     says, since they read the call's own mark.
//
// # Multi-node
//
// Nothing here is kept in memory. Who is asking, the saved room, the call's seats and
// its queue entries are read fresh under the gates each decision already takes: the
// Callkey's account and key gates, the call's room gate and its server's. A room saved
// or removed on one replica and a visit opened on another meet at the key gate; a seat
// taken on one replica is counted by a join on the other at the room gate. The database
// tests run every row of the record's never table on two service instances.

// privateSeatRefusal is how one answer of DecidePrivateSeat reads to its caller (the pure
// module's file note): the one 404 with no reason for anybody who is not the room's own
// signed-in Callkey, and the owner's own reasons otherwise.
func privateSeatRefusal(reason string) error {
	switch reason {
	case callrules.ReasonVerificationRequired:
		return callrules.Refuse(callrules.ErrForbidden, callrules.ReasonVerificationRequired, "check the Passkey again to enter the room")
	case "room_full":
		return callrules.Refuse(callrules.ErrConflict, "room_full", "both of the owner's seats in the room are taken")
	case callrules.ReasonPrivateRoomCamera:
		return callrules.Refuse(callrules.ErrConflict, callrules.ReasonPrivateRoomCamera, "the source is not one of this room's cameras")
	}
	return fmt.Errorf("%w: nothing here opens for this request", callrules.ErrNotFound)
}

// privateOwnerSeat distinguishes the person's seats from a hosting watch agent.
// The agent may host its approved unattended viewing, but is never owner presence.
func privateOwnerSeat(seat seatRow) bool {
	return seat.Host && seat.Kind == string(callrules.KindPerson)
}

// privateOwnerPresent reports whether an owner seat is in the call, or still waits for a
// media seat with a live place in the server's line. It is what keeps a private call
// open: a camera's seat does not, and neither does a seat that stopped polling.
func (v roomView) privateOwnerPresent(now time.Time) bool {
	for _, seat := range v.seats {
		if privateOwnerSeat(seat) && (seat.occupying() || v.stillWaiting(seat, now)) {
			return true
		}
	}
	return false
}

// privateSeatAllowed asks the rule for a person's seat in a private call, from rows read
// fresh under the call's gates. roomID is the call, or "" for the opening of a visit,
// which has no seats yet. held is the session presented, as the caller read it under
// the gates, or nil.
func (s *Service) privateAgentAllowed(ctx context.Context, site callrules.SiteRef, keyID, roomID string, now time.Time) (bool, error) {
	grantID, delegated := ctx.Value(agentCallContext{}).(string)
	accepted, ok := ctx.Value(agentAcceptedContext{}).(callrules.AgentAcceptance)
	if !delegated || !ok {
		return false, nil
	}
	grant, err := s.store.delegation(ctx, site.OwnerUserID, site.AccountID, grantID)
	if err != nil || grant == nil || grant.KeyID != keyID || grant.SiteID != site.SiteID || !grant.State.RevokedAt.IsZero() || !now.Before(grant.State.Request.ExpiresAt) {
		return false, err
	}
	if err := checkAgentAcceptance(grant, &accepted); err != nil {
		return false, nil
	}
	room, err := s.store.roomByID(ctx, site.OwnerUserID, site.AccountID, roomID)
	if err != nil || room == nil || room.PrivateRoomID == "" {
		return false, err
	}
	saved, err := s.store.privateRoom(ctx, site.OwnerUserID, site.AccountID, site.SiteID, room.PrivateRoomID)
	if err != nil || !saved.active() || saved.KeyID != keyID {
		return false, err
	}
	return slices.Contains(grant.State.Request.PrivateRoomIDs, saved.ID), nil
}

func (s *Service) privateSeatAllowed(ctx context.Context, site callrules.SiteRef, keyID, roomID string, held *sessionRow, byLink bool, now time.Time) error {
	ask := callrules.PrivateSeatAsk{ByLink: byLink, Delegated: ctx.Value(agentCallContext{}) != nil, Now: now}
	if held != nil {
		ask.OwnSession, ask.VerifiedAt = ownAccountSession(held, keyID, now), held.VerifiedAt
	}
	if roomID != "" {
		room, err := s.store.roomByID(ctx, site.OwnerUserID, site.AccountID, roomID)
		if err != nil {
			return err
		}
		if room == nil {
			return privateSeatRefusal(callrules.PrivateSeatNotFound)
		}
		v, err := s.viewRoom(ctx, *room)
		if err != nil {
			return err
		}
		ask.PrivateAgent, err = s.privateAgentAllowed(ctx, site, keyID, roomID, now)
		if err != nil {
			return err
		}
		ask.OwnerPresent = v.privateOwnerPresent(now)
		for _, seat := range v.seats {
			if !privateOwnerSeat(seat) {
				continue
			}
			// The session's own seat, still in the call or waiting for a media seat, is a
			// reconnect: nothing new is admitted, so it is counted against nothing.
			if held != nil && held.SeatID == seat.ID && held.RoomID == room.ID && seat.placed() {
				ask.Reconnect = true
				continue
			}
			if seat.occupying() || v.stillWaiting(seat, now) {
				ask.OwnerSeats++
			}
		}
	}
	admit, reason := callrules.DecidePrivateSeat(ask)
	if !admit {
		return privateSeatRefusal(reason)
	}
	if ask.Reconnect {
		return nil
	}
	// A NEW ADMISSION NEEDS THE SWITCH ON, asked after the rule so that only the room's own
	// signed-in Callkey is ever told that private rooms are off here. A reconnect does not
	// ask: the visit is open already, and turning the switch off opens no new one.
	policy, err := s.store.PolicyFor(ctx, site.OwnerUserID, site.AccountID, site.SiteID)
	if err != nil {
		return err
	}
	if !policy.PrivateRooms {
		return privateRoomsDisabled()
	}
	return nil
}

// privateOpeningAllowed is the rule for the opening of a visit (openRoom's ask, before
// DecideJoin and before anything is written): the opener is the room's own signed-in
// Callkey with a fresh Passkey check, the saved room still opens something, and the
// configuration the room is about to be created with is exactly what the saved room
// works out to now. The caller holds the Callkey's gates, which every save and removal
// of a room also takes, so the room cannot change between this read and the write.
func (s *Service) privateOpeningAllowed(ctx context.Context, site callrules.SiteRef, held *sessionRow, o roomOpening, now time.Time) error {
	if o.scheduledCallID != "" || o.guestDigest != "" || o.hostDigest != "" || !o.locked || !o.host || o.configuration == nil {
		// A private call is never a booking's, never has a link, and opens locked with its
		// opener hosting it. An opening shaped any other way is not one this file made.
		return privateSeatRefusal(callrules.PrivateSeatNotFound)
	}
	if ctx.Value(agentCallContext{}) != nil {
		if err := s.privateAgentOpeningAllowed(ctx, site, o.keyID, o.privateRoomID, now); err != nil {
			return err
		}
	} else if err := s.privateSeatAllowed(ctx, site, o.keyID, "", held, false, now); err != nil {
		return err
	}
	_, configured, err := s.privateVisitConfiguration(ctx, site, o.keyID, o.privateRoomID)
	if err != nil {
		return err
	}
	if configured != *o.configuration {
		return callrules.Refuse(callrules.ErrConflict, "quote_expired", "the room changed since it was quoted; review a fresh quote")
	}
	return nil
}

// privateJoinAllowed is the rule for a join into a private call (joinGated's ask, before
// the join attempt is counted and before anything is written). held is the session the
// join presented, read again here, fresh, under the gates.
func (s *Service) privateJoinAllowed(ctx context.Context, site callrules.SiteRef, room roomRow, held *sessionRow, ask joinAsk, now time.Time) error {
	if ask.roomCode != "" {
		return s.privateCodeJoinAllowed(ctx, site, room, held, ask, now)
	}
	var current *sessionRow
	if held != nil {
		var err error
		if current, err = s.store.sessionByID(ctx, site.OwnerUserID, site.AccountID, held.ID); err != nil {
			return err
		}
	}
	return s.privateSeatAllowed(ctx, site, room.KeyID, room.ID, current, ask.link != "", now)
}

// privateSourceAllowed is the rule for a camera's seat (startResource's ask, before
// DecideJoin; the switch asks it too, before it stops the camera that is live): the
// asker is the room's own signed-in Callkey, holds an owner seat in the call now, and
// names one of the room's saved cameras. h is the asker as the caller read it under the
// gates.
func (s *Service) privateSourceAllowed(ctx context.Context, h keyHolder, room roomRow, resourceID string) error {
	now := s.now()
	ask := callrules.PrivateSeatAsk{Source: true, Delegated: ctx.Value(agentCallContext{}) != nil, Now: now}
	ask.OwnSession = ownAccountSession(h.row, room.KeyID, now)
	if h.row != nil && h.row.SeatID != "" && h.row.RoomID == room.ID {
		seat, err := s.store.seatByID(ctx, room.OwnerUserID, room.AccountID, h.row.SeatID)
		if err != nil {
			return err
		}
		ask.OwnerSeated = seat != nil && seat.RoomID == room.ID && privateOwnerSeat(*seat) && seat.occupying()
	}
	saved, err := s.store.privateRoom(ctx, room.OwnerUserID, room.AccountID, room.SiteID, room.PrivateRoomID)
	if err != nil {
		return err
	}
	ask.Camera = saved.active() && saved.KeyID == room.KeyID && slices.Contains(saved.State.Cameras, resourceID)
	if allowed, err := s.privateAgentSourceAllowed(ctx, h, room, resourceID); err != nil {
		return err
	} else if allowed {
		return nil
	}
	if admit, reason := callrules.DecidePrivateSeat(ask); !admit {
		return privateSeatRefusal(reason)
	}
	return nil
}

// ---------------------------------------------------------------------------
// the quote
// ---------------------------------------------------------------------------

// privateVisitConfiguration reads a saved room of one Callkey and works out the
// configuration of its visits (callrules.PrivateVisitConfiguration). A room of another
// Callkey, a removed one and one that never was are one miss.
func (s *Service) privateVisitConfiguration(ctx context.Context, site callrules.SiteRef, keyID, privateRoomID string) (*privateRoomRow, callrules.CallConfiguration, error) {
	saved, err := s.store.privateRoom(ctx, site.OwnerUserID, site.AccountID, site.SiteID, privateRoomID)
	if err != nil {
		return nil, callrules.CallConfiguration{}, err
	}
	if !saved.active() || saved.KeyID != keyID {
		return nil, callrules.CallConfiguration{}, fmt.Errorf("%w: no private room of this Callkey has that id", callrules.ErrNotFound)
	}
	cameras := 0
	if len(saved.State.Cameras) > 0 {
		library, err := s.store.resourceState(ctx, site.OwnerUserID, site.AccountID, site.SiteID, keyID)
		if err != nil {
			return nil, callrules.CallConfiguration{}, err
		}
		cameras = len(privateRoomCameras(saved, library))
	}
	return saved, callrules.PrivateVisitConfiguration(cameras, saved.State.VisitMinutes, saved.State.Insights, saved.State.GuestLimit), nil
}

// quotePrivateRoom is the account route's quote_call for a saved private room: the
// request names the room in place of a configuration, and the engine prices what the
// saved room works out to. A quote that names a room and a configuration is refused
// (private_room_configuration): the room decides, and a request cannot add transcription,
// seats or minutes to it.
func (s *Service) quotePrivateRoom(ctx context.Context, site callrules.SiteRef, token string, req callrules.AccountRequest) (callrules.AccountResult, error) {
	var none callrules.AccountResult
	if !reflect.DeepEqual(req, callrules.AccountRequest{Action: req.Action, AccountID: req.AccountID, PrivateRoomID: req.PrivateRoomID}) {
		return none, callrules.Refuse(callrules.ErrInvalid, callrules.ReasonPrivateRoomConfiguration, "a private room's quote names the room and no configuration")
	}
	if req.AccountID == "" || len(req.AccountID) > 128 {
		return none, callrules.ErrInvalid
	}
	if _, _, err := s.privateRoomHolder(ctx, site, token); err != nil {
		return none, err
	}
	// The checks every configured quote makes of its account: the expected account, an
	// active claimed Callkey, a credential-backed session.
	h, err := s.fundingHolder(ctx, site, token, req.AccountID)
	if err != nil {
		return none, err
	}
	policy, err := s.store.PolicyFor(ctx, site.OwnerUserID, site.AccountID, site.SiteID)
	if err != nil {
		return none, err
	}
	saved, c, err := s.privateVisitConfiguration(ctx, h.site, h.row.KeyID, req.PrivateRoomID)
	if err != nil {
		return none, err
	}
	if (c.Insights || c.Resources) && s.commerceConfig(site.SiteID).admission(s.now()) != nil {
		return none, callrules.Refuse(callrules.ErrInvalid, "insights_unavailable", "Insights guidance requires a fresh funded service envelope")
	}
	if err := configuredPolicyAllows(policy, c); err != nil {
		return none, err
	}
	// A room with cameras uses a source, which keeps the completed age check, as every
	// resource-sharing quote does (quoteCall).
	if c.Resources {
		if err := s.commerceHostAllowed(ctx, site, h.row.KeyID); err != nil {
			return none, err
		}
		if err := s.commerceAdultAllowed(ctx, site, h.row.KeyID); err != nil {
			return none, err
		}
	}
	out, err := s.accountSnapshot(ctx, site, token)
	if err != nil {
		return out, err
	}
	expires := s.now().Add(usageQuoteLifetime).UTC()
	data, _ := json.Marshal(usageQuotePayload{SiteID: site.SiteID, KeyID: h.row.KeyID, Configuration: c, ExpiresAt: expires, PrivateRoomID: saved.ID, PrivateRoomRevision: saved.State.Revision})
	out.Quote = &callrules.CallQuote{
		CallConfiguration: c, PrivateRoomID: saved.ID, QuoteID: callrules.SealHistoryToken(h.pepper, "call-quote", data),
		RateMicroDollarsPerMinute: callrules.ConfigurationRate(c, c.ParticipantLimit), MaxCostCents: callrules.PreviewReservation(c),
		ExpiresAt: expires, ExpiresInMs: usageQuoteLifetime.Milliseconds(),
	}
	return out, nil
}

// readPrivateQuote opens a quote made for a saved private room (quotePrivateRoom). Every
// other reader of a quote goes through readCallQuote, which refuses one, so a private
// quote starts a visit and nothing else.
func (s *Service) readPrivateQuote(h keyHolder, token string) (usageQuotePayload, error) {
	var p usageQuotePayload
	data, ok := callrules.OpenHistoryToken(h.pepper, "call-quote", token)
	if !ok || json.Unmarshal(data, &p) != nil || p.SiteID != h.site.SiteID || p.KeyID != h.row.KeyID || p.PrivateRoomID == "" || !callrules.ValidCallConfiguration(p.Configuration) {
		return usageQuotePayload{}, callrules.Refuse(callrules.ErrInvalid, "invalid_quote", "request a new call quote")
	}
	if !s.now().Before(p.ExpiresAt) {
		return usageQuotePayload{}, callrules.Refuse(callrules.ErrConflict, "quote_expired", "review a fresh quote before entering the room")
	}
	return p, nil
}

// ---------------------------------------------------------------------------
// the opening
// ---------------------------------------------------------------------------

// startPrivate opens a visit of a saved private room and seats its owner as the call's
// host. It is a configured start (usage_start.go startConfigured) with four differences,
// each a closure of the file note: who may open is asked first and again under the
// gates; the configuration is the saved room's and the quote must still agree with it;
// no link is made and no digest stored; and the room opens locked, named for its saved
// room. The reply is the call's id and what became of the owner's seat, and no token.
func (s *Service) startPrivate(ctx context.Context, sess callrules.Session, body callrules.StartBody, h keyHolder, name string, confirm callrules.Confirmation) (callrules.StartResult, error) {
	var none callrules.StartResult
	// A visit is named for its room, so a start that brings a title of its own is malformed.
	if strings.TrimSpace(body.Title) != "" {
		return none, fmt.Errorf("%w: a private room's visit takes its room's name", callrules.ErrInvalid)
	}
	operation, err := configuredOperation(h.pepper, h.site.SiteID, h.row.KeyID, "start", body.IdempotencyKey)
	if err != nil {
		return none, err
	}
	digest := configuredRequestDigest(h.pepper, "start", body)
	fresh := memql.ContextWithFreshRead(ctx)
	owner, siteAccount := h.site.OwnerUserID, h.site.AccountID
	// A committed start whose reply was lost replays from its room, before the quote's
	// expiry is asked, as a configured start's does.
	existing, err := s.store.roomByID(fresh, owner, siteAccount, operation)
	if err != nil {
		return none, err
	}
	if existing != nil {
		return s.privateStartAnswer(ctx, sess, h, *existing, digest)
	}
	// WHO MAY OPEN, asked before the quote is read or a media room placed, so a stranger
	// who names a room learns nothing and costs no placement. openRoom asks it again
	// under the gates, from the session as it stands there.
	current, err := s.store.sessionByID(fresh, owner, siteAccount, h.row.ID)
	if err != nil {
		return none, err
	}
	if ctx.Value(agentCallContext{}) != nil {
		if err := s.privateAgentOpeningAllowed(fresh, h.site, h.row.KeyID, body.PrivateRoomID, s.now()); err != nil {
			return none, err
		}
	} else if err := s.privateSeatAllowed(fresh, h.site, h.row.KeyID, "", current, false, s.now()); err != nil {
		return none, err
	}
	quote, err := s.readPrivateQuote(h, body.QuoteID)
	if err != nil {
		return none, err
	}
	saved, c, err := s.privateVisitConfiguration(fresh, h.site, h.row.KeyID, body.PrivateRoomID)
	if err != nil {
		return none, err
	}
	if quote.PrivateRoomID != saved.ID {
		return none, callrules.Refuse(callrules.ErrInvalid, "invalid_quote", "request a new call quote")
	}
	if quote.PrivateRoomRevision != saved.State.Revision || quote.Configuration != c {
		return none, callrules.Refuse(callrules.ErrConflict, "quote_expired", "the room changed since it was quoted; review a fresh quote")
	}
	// Resource sharing keeps the completed age check when a quote is used, before a media
	// room is placed (startConfigured's reason); commerceOpeningAllowed asks it again
	// under the gates.
	if c.Resources {
		if err = s.commerceAdultAllowed(fresh, h.site, h.row.KeyID); err != nil {
			return none, err
		}
	}
	policy, err := s.store.PolicyFor(fresh, owner, siteAccount, h.site.SiteID)
	if err != nil {
		return none, err
	}
	if err = configuredPolicyAllows(policy, c); err != nil {
		return none, err
	}
	if refused, err := s.openRefusal(ctx, h.site, h.row.KeyID, h.row, true); err != nil {
		// A sibling may have committed this same start after the first lookup.
		if won, e := s.store.roomByID(fresh, owner, siteAccount, operation); e == nil && won != nil {
			return s.privateStartAnswer(ctx, sess, h, *won, digest)
		}
		return callrules.StartResult{Join: refused}, err
	}
	policy.MaxPeople, policy.MaxAgents = c.ParticipantLimit, callrules.PrivateRoomAgentSeats
	placed, refused, err := s.placeNamedRoom(ctx, policy, operation)
	if err != nil {
		return callrules.StartResult{Join: refused}, err
	}
	identity, err := callrules.NewToken(s.random, identityBytes)
	if err != nil {
		return none, err
	}
	ask := joinAsk{name: name, confirm: confirm, asHost: true, pepper: h.pepper, token: sess.Token}
	// NO LINK IS MADE: guestDigest and hostDigest stay empty, so the room row stores none.
	// LOCKED: nothing but the rule seats anybody, and an older replica that does not know
	// the mark still makes a newcomer wait.
	if _, _, err = s.startGated(ctx, h, policy, placed.server, ask, roomOpening{
		roomID: operation, mediaRoom: placed.roomID, identity: identity, keyID: h.row.KeyID, host: true, locked: true,
		class: callrules.ClassNewCall, title: saved.State.Name, configuration: &c, quoteID: body.QuoteID,
		usageOperation: operation, usageDigest: digest, privateRoomID: saved.ID,
	}); err != nil {
		return none, err
	}
	existing, err = s.store.roomByID(fresh, owner, siteAccount, operation)
	if err != nil || existing == nil {
		return none, err
	}
	return s.privateStartAnswer(ctx, sess, h, *existing, digest)
}

// privateStartAnswer answers a visit's start, the first time or a replay: the call's id
// and what became of the owner's seat. NO TOKEN, of either link, because the call has no
// link. A room that is not this start's own, or not a private visit, is a conflict.
func (s *Service) privateStartAnswer(ctx context.Context, sess callrules.Session, h keyHolder, r roomRow, digest string) (callrules.StartResult, error) {
	if r.SiteID != h.site.SiteID || r.KeyID != h.row.KeyID || r.UsageDigest != digest || r.FundingMode != usageMeteredMode || !r.private() {
		return callrules.StartResult{}, fundingConflict("idempotency_conflict")
	}
	if !r.open() {
		return callrules.StartResult{}, callrules.ErrEnded
	}
	current, err := s.store.sessionByID(ctx, h.site.OwnerUserID, h.site.AccountID, h.row.ID)
	if err != nil {
		return callrules.StartResult{}, err
	}
	if current == nil || current.RoomID != r.ID {
		return callrules.StartResult{}, fundingConflict("call_already_started")
	}
	join, err := s.Queue(ctx, sess)
	if err != nil {
		return callrules.StartResult{}, fmt.Errorf("calls: answer the private visit's admission: %w", err)
	}
	return callrules.StartResult{Call: callrules.CallLinks{ID: r.ID}, Join: join}, nil
}

// ---------------------------------------------------------------------------
// the owner's other device
// ---------------------------------------------------------------------------

// joinPrivate is a join that names a saved private room: the owner's second device, or
// the first one coming back. It names no call, so the open visit is found from the
// Callkey's own open call, and the join is then decided like any other join of that call
// (joinGated, which asks the rule under the gates).
//
// WHAT IS ANSWERED BEFORE THE GATES, AND TO WHOM. Anybody who is not a signed-in session
// of the Callkey that owns the room is answered the one 404, before the room's state is
// looked at, so the route is no oracle for which room ids exist or are open. The owner
// is told what is true: private rooms are off here, or no visit of the room is open
// (room_closed), in which case their page opens one.
// joinPrivateAgent enters an owner-open visit by its per-room approval. There is
// deliberately no guest-link review; the accepted room grant is the admission review.
func (s *Service) joinPrivateAgent(ctx context.Context, site callrules.SiteRef, d *delegationRow, sess callrules.Session, req callrules.AgentRequest, pepper []byte) (any, error) {
	if !privateRoomIDShape.MatchString(req.PrivateRoomID) || req.CallID != "" || !reflect.DeepEqual(req, callrules.AgentRequest{Action: req.Action, PrivateRoomID: req.PrivateRoomID, Name: req.Name, IdempotencyKey: req.IdempotencyKey, Acceptance: req.Acceptance}) {
		return nil, callrules.ErrInvalid
	}
	saved, err := s.store.privateRoom(memql.ContextWithFreshRead(ctx), site.OwnerUserID, site.AccountID, site.SiteID, req.PrivateRoomID)
	if err != nil || !saved.active() || saved.KeyID != d.KeyID || !slices.Contains(d.State.Request.PrivateRoomIDs, saved.ID) {
		return nil, callrules.ErrNotFound
	}
	open, err := s.privateVisitOpen(memql.ContextWithFreshRead(ctx), site, saved.KeyID, saved.ID)
	if err != nil || open == nil {
		return nil, callrules.ErrNotFound
	}
	grant := d.State.Request
	name := strings.TrimSpace(req.Name)
	if name == "" {
		name = grant.Label
	}
	confirm := callrules.Confirmation{Adult: true, NoMinors: grant.Participation == "adults_only", Terms: grant.Terms, Participation: grant.Participation, AuthorityAccepted: grant.AuthorityAccepted, Transcript: grant.TranscriptNotice}
	held, _, err := s.session(ctx, site, sess.Token, s.now())
	if err != nil {
		return nil, err
	}
	result, _, err := s.joinRoom(ctx, site, *open, &sess, held, joinAsk{name: name, confirm: confirm, pepper: pepper, token: sess.Token, stillsOnly: d.State.Request.StillsOnly})
	return result, err
}

func (s *Service) joinPrivate(ctx context.Context, site callrules.SiteRef, sess *callrules.Session, body callrules.JoinBody, name string, confirm callrules.Confirmation) (callrules.JoinResult, callrules.Session, error) {
	none := callrules.Session{}
	if strings.TrimSpace(body.Token) != "" || strings.TrimSpace(body.HostToken) != "" || body.HistoryID != "" {
		return callrules.JoinResult{}, none, fmt.Errorf("%w: a join names a private room or a link or a history entry, never two", callrules.ErrInvalid)
	}
	if sess == nil || strings.TrimSpace(sess.Token) == "" {
		return callrules.JoinResult{}, none, callrules.ErrNoSession
	}
	site, err := checkSite(site)
	if err != nil {
		return callrules.JoinResult{}, none, err
	}
	now := s.now()
	held, pepper, err := s.session(ctx, site, sess.Token, now)
	if err != nil {
		return callrules.JoinResult{}, none, err
	}
	miss := fmt.Errorf("%w: nothing here opens for this request", callrules.ErrNotFound)
	if ctx.Value(agentCallContext{}) != nil || !ownAccountSession(held, held.KeyID, now) || !privateRoomIDShape.MatchString(body.PrivateRoomID) {
		return callrules.JoinResult{}, held.state(sess, site), miss
	}
	saved, err := s.store.privateRoom(ctx, site.OwnerUserID, site.AccountID, site.SiteID, body.PrivateRoomID)
	if err != nil {
		return callrules.JoinResult{}, held.state(sess, site), err
	}
	if !saved.active() || saved.KeyID != held.KeyID {
		return callrules.JoinResult{}, held.state(sess, site), miss
	}
	room, err := s.privateVisitOpen(memql.ContextWithFreshRead(ctx), site, held.KeyID, saved.ID)
	if err != nil {
		return callrules.JoinResult{}, held.state(sess, site), err
	}
	if room == nil {
		refused := callrules.Refuse(callrules.ErrConflict, callrules.ReasonRoomClosed, "the room is not open now")
		return refuseJoin(callrules.ReasonRoomClosed), held.state(sess, site), refused
	}
	return s.joinRoom(ctx, site, *room, sess, held, joinAsk{name: name, confirm: confirm, asHost: true, pepper: pepper, token: strings.TrimSpace(sess.Token)})
}

// ---------------------------------------------------------------------------
// what a seat is told
// ---------------------------------------------------------------------------

// privateRoomCall is what a seat in a private call is told about its room
// (callrules.PrivateRoomCall): its name, and to an owner seat its cameras in order with
// the one that is live. The saved room is read fresh, so the list is the library's as it
// stands. A visit whose configuration reserved no camera seat lists none: a camera
// added to the library since cannot be started in it. A saved room that can no longer be
// read leaves the call's own title as the name and lists nothing, since a read that
// writes nothing must not fail a page's poll over a row the call no longer needs.
func (s *Service) privateRoomCall(ctx context.Context, room roomRow, seat seatRow, seats []seatRow) *callrules.PrivateRoomCall {
	out := &callrules.PrivateRoomCall{ID: room.PrivateRoomID, Name: callTitle(room.Title, room.OpenedAt), Access: callrules.PrivateAccessOwner}
	saved, err := s.store.privateRoom(ctx, room.OwnerUserID, room.AccountID, room.SiteID, room.PrivateRoomID)
	if err != nil || saved == nil || saved.KeyID != room.KeyID {
		return out
	}
	out.Name, out.Access, out.Revision = saved.State.Name, saved.State.Access, saved.State.Revision
	if privateOwnerSeat(seat) && saved.CodeDigest != "" {
		out.Code = privateRoomCodeInfo(saved, seats)
	}
	config, err := decodeUsageConfig(room.UsageConfig)
	if err != nil || !config.Resources || len(saved.State.Cameras) == 0 {
		return out
	}
	library, err := s.store.resourceState(ctx, room.OwnerUserID, room.AccountID, room.SiteID, room.KeyID)
	if err != nil {
		return out
	}
	cameras := privateRoomCameras(saved, library)
	for _, camera := range cameras {
		if camera.RoomID == room.ID && camera.LeaseID != "" {
			out.LiveCameraID, out.LiveCameraLabel = camera.ID, camera.Label
		}
	}
	// The list to choose from is the owner's. Any other seat is told the live camera's
	// name and nothing it could act on.
	if privateOwnerSeat(seat) && seat.occupying() {
		out.Cameras = cameras
	}
	return out
}
