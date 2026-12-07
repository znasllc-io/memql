package calls

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/id"
	"github.com/znasllc-io/memql/integrations/email"

	callrules "github.com/znasllc-io/memql/component/calls"
)

// service.go -- the calls service: a key holder unlocks a session, starts a call and is
// seated as its host; people join by link, wait behind a lock or in the media server's
// queue, poll, and leave (design sections 7.7, 8 and 10). The rules are the pure
// module's (component/calls); this file reads the state they decide from, under the
// locks that make that state one replica's at a time, and writes what they decided. A
// host's controls and how a call ends are host.go's, booked calls schedule.go's, the
// media server's webhooks events.go's, and the pass that repairs every call against its
// media server reconcile.go's.
//
// # Bearer secrets, and what a stranger costs
//
// A key, a session token and a call's two links are bearer secrets. Each is stored
// only as calls.Digest under the keys' pepper and looked up within one deployable, so
// a secret of one deployable opens nothing at another. Original random secrets are
// handed out once; an active host can recover a separate, deterministic guest-only
// alias (invitation_link.go). No plain secret is stored or logged. A presented secret's SHAPE is checked before
// anything is read (a key must parse, calls.ParseKey; a token or a link must be exactly
// what NewToken makes of calls.TokenBytes, calls.TokenWellFormed), so a guess of the wrong
// shape costs no read. The calls route family asks the same two rules before it reads the
// site, so the shape a route refuses unread and the shape this service refuses are one
// rule.
//
// A SESSION IS READ AGAIN ON EVERY CALL. Start, Queue and Leave take the Session a
// caller holds and trust only its token and its deployable: the row the token names
// is read, and an ended or expired one is ErrNoSession, so a forged Session value
// opens nothing its token does not.
//
// # Multi-node: whose lock guards what
//
// Every replica runs this service over one database, so a decision is made under
// cross-replica write gates (memql.AcquireWriteGates, advisory locks), from reads
// answered by the database (memql.ContextWithFreshRead), and written at a version after
// the one it read (memql.VersionTimeAfter), fenced on that version (rooms.go). Each of
// the three alone was measured insufficient (memql#5431).
//
//   - "calls.room.<id>" serializes one call: its seats, its join count, its lock.
//   - "calls.server.<id>" serializes one media server: its seats are shared by every
//     call placed on it, whichever deployable each is for, and the queue for them is
//     the server's. Two calls have two room gates, so without this one two joins to
//     two calls could each take the server's last seat.
//   - "calls.key.<id>" serializes one key's calls and bookings: Start takes it so it opens
//     no call while any room of the key is open, and booking or moving a call takes it
//     because the overlap check spans every booking of the key. Where one call per key
//     holds, and where it does not, is schedule.go's file note.
//   - "calls.scheduled.<id>" serializes one booking: its moves, its cancel and the join
//     that opens its room, so two first joins on two replicas open one room, and the end
//     of that room, which marks the booking ended: a decision that may end a call -- a
//     leave, a host's end, reconciliation -- takes the booking and room gates together
//     (host.go endGates).
//
// Every write that takes or frees a server seat or changes a queue entry holds the
// room's gate and the server's together; so does every host control that writes, since
// a lock or an admission changes who stands in the server's queue. Every decision names
// its complete set in one call; gates canonicalizes a copy in lexicographic order.
// Callers must not establish their own order: Questions, observations and mute effects
// used to take room before account, opposite native media forwarding, and deadlocked
// across replicas. A room's server never changes after placement, so it is read before
// the gates are taken and the room is read again inside them. The separate family-media
// and agent-admission coordination gates remain outer, single-purpose reservations;
// they are never added to an inner decision's complete authority set.
//
// THE GATES TAKE A BOUNDED SHARE OF THE PROCESS'S GATE POOL (gates): at
// most callsGateShare calls decisions hold a write-gate connection at once in one process,
// and the rest wait in the process for a slot, so a burst of decisions behind one server's
// lock never holds the connections every other feature's write gates in the process need.
//
// # Capacity and the queue
//
// A server's free seats are its seats less the admitted and in-call seats of its open
// rooms (serverLoad.free). A new ask is handed DecideJoin's capacity as those free seats
// less the live waiters who drain before it (calls.OrderQueue: class, then arrival), so
// nobody jumps the line. An ask's class is its CALL'S STATE (serverLoad.classFor):
// joining a call somebody holds a seat in is ClassRunningCall, and otherwise it is the
// call's own class -- ClassScheduledDue for a booked call, ClassNewCall for an ad hoc
// one, a new call's host included -- so a call's guests never drain ahead of its own
// queued host. A waiter is promoted only on its OWN poll (Queue), when its
// place in line is inside the free seats, because only its poll's reply can carry its
// pass; Leave frees a seat and promotes nobody. A waiter that has not polled for its
// deployable's QueueEntryTTL is not counted, and its entry is marked expired when a
// request of its own call next holds the gates, or by reconciliation's pass, whichever
// comes first. A waiter in a locked call that does not pass the lock (no host seat, and
// not admitted by a host: seatRow.passesLock) is HELD: it keeps its entry and its arrival
// while it polls, but counts in nobody's place until its call is unlocked or a host
// admits it, so a lock never keeps a free seat from the rest of the line
// (serverLoad.queue).
//
// # Join attempts
//
// A room counts its join attempts on its own row (calls.CountJoinAttempt), under its
// gate, so every replica counts the same attempts. Every join that passes validation
// counts, a rejoin and a refused one included, and the count is checked before
// DecideJoin; the attempt past the limit is refused with the time until the window
// ends, and writes nothing. A host's Start is the room's first.
//
// # What survives a failure part-way
//
// Writes run in an order chosen so a failure part-way leaves nothing that blocks a
// retry. Opening a call -- Start, or a booked call's first join -- opens the media room
// before any row (placeRoom) and writes the room row LAST (openRoom, the one place a call's
// room is opened): a room row whose seat was never written would be an open call with
// nobody in it, and Start refuses its key while any room of the key is open. A join writes
// the room's count first (the attempt counts whatever follows), then the session, then the
// seat: a session pointing at a seat that was never written is seated nowhere, which the
// next join reads as free. Ending a call writes its seats, its queue entries and its
// booking before the room (host.go endRows), so an end cut short leaves an open call that
// the next attempt ends again.
//
// A MEDIA SERVER CAN LOSE A ROOM THE ROWS SAY IS OPEN -- its empty-room timeout, a
// restart -- so every pass into an open call is handed out only after the call's media
// room is opened again (ensureMediaRoom), after the gates. A failure there hands out no
// pass and leaves the admission written, and the seat's next ask opens the room again.

// tokenBytes is the randomness in a session token and in each link (calls.TokenBytes:
// 160 bits, spelled as 32 symbols by calls.NewToken).
const tokenBytes = callrules.TokenBytes

// identityBytes is the randomness in a seat's media identity. An identity is a
// participant's name on the media server, which every participant sees, so it is
// random rather than the seat's row id, and never the display name: clients label a
// participant by its kind and identity alone.
const identityBytes = callrules.MediaIdentityBytes

// The bounds on what a person types at a join: a name other participants see and the
// version of the terms they accept.
const (
	maxDisplayNameRunes  = 64
	maxTermsVersionRunes = 64
)

// Service is the calls service. New builds it beside the integration's operator acts,
// over the same store, gate pool, pepper, clock and randomness.
type Service struct {
	lifecycle *lifecycleScans
	// repair is the capacity repair's own state (capacity_reconcile.go); nil judges every
	// pass. A pointer because a Service is copied by value.
	repair              *repairState
	portraitMaintenance *portraitMaintenanceState
	portraitStorage     PortraitStorage
	guestRetirement     *guestRetirementScan
	commerce            func() CommerceConfig
	// testerCodes decides a tester's typed code for a simulated result
	// (integrations/siteaccess, the calls-testers gate).
	testerCodes      TesterCodes
	store            *Store
	gateDB           func() *sql.DB
	pepper           func(context.Context) ([]byte, error)
	random           io.Reader
	now              func() time.Time
	media            func(MediaServer, MediaCredential) (MediaBackend, error)
	logger           *slog.Logger
	invitationSender func() email.Sender
	captureCamera    func(context.Context, roomRow, resourceLease, bool) ([]byte, error)
	// talkLoad is the speech worker's capacity in hundredths of a talker, read once at
	// start (capacity.go).
	talkLoad int
}

// ---------------------------------------------------------------------------
// unlock and sessions
// ---------------------------------------------------------------------------

// Unlock opens a host session with a key: the key must parse, be one of this
// deployable's, and be active. The session lives a day (calls.SessionLifetime) and is
// seated nowhere until it starts or joins a call.
func (s *Service) Unlock(ctx context.Context, site callrules.SiteRef, key string) (callrules.Session, error) {
	site, err := checkSite(site)
	if err != nil {
		return callrules.Session{}, err
	}
	raw, err := callrules.ParseKey(key)
	if err != nil {
		// ParseKey names the rule a spelling broke, never the key.
		return callrules.Session{}, fmt.Errorf("%w: %s", callrules.ErrInvalid, err.Error())
	}
	pepper, err := s.pepperOr(ctx, callrules.ErrNotFound)
	if err != nil {
		return callrules.Session{}, err
	}
	found, err := s.store.KeyByDigest(ctx, site.OwnerUserID, site.AccountID, site.SiteID, callrules.Digest(pepper, raw[:]))
	if err != nil {
		return callrules.Session{}, err
	}
	if found == nil {
		return callrules.Session{}, fmt.Errorf("%w: no key of this deployable matches", callrules.ErrNotFound)
	}
	if found.UserHandle != "" || found.Kind == "guest" {
		return callrules.Session{}, callrules.Refuse(callrules.ErrForbidden, "passkey_required", "this key requires a passkey")
	}
	if !keyActive(found.Status) {
		// The holder proved the key, so saying why it opens nothing tells them nothing
		// they could not learn by holding it.
		return callrules.Session{}, fmt.Errorf("%w: the key is %s", callrules.ErrForbidden, found.Status)
	}
	token, err := callrules.NewToken(s.random, tokenBytes)
	if err != nil {
		return callrules.Session{}, err
	}
	now := s.now()
	row := newSession{
		ID: id.NewShortId(), SiteID: site.SiteID, TokenDigest: callrules.Digest(pepper, []byte(token)),
		Kind: callrules.SessionHost, KeyID: found.ID, ExpiresAt: now.Add(callrules.SessionLifetime),
	}
	if err := s.store.createSession(ctx, site.OwnerUserID, site.AccountID, row, now); err != nil {
		return callrules.Session{}, err
	}
	return callrules.Session{Token: token, Kind: row.Kind, KeyID: row.KeyID, ExpiresAt: row.ExpiresAt, Site: site}, nil
}

// Session resolves a session token on one deployable. An unknown, ended or expired
// session, or a token of the wrong shape, is ErrNoSession.
func (s *Service) Session(ctx context.Context, site callrules.SiteRef, token string) (callrules.Session, error) {
	site, err := checkSite(site)
	if err != nil {
		return callrules.Session{}, fmt.Errorf("%w: %v", callrules.ErrNoSession, err)
	}
	row, _, err := s.session(ctx, site, token, s.now())
	if err != nil {
		return callrules.Session{}, err
	}
	return sessionOf(row, strings.TrimSpace(token), site), nil
}

// session reads the stored session a presented token names, refusing one of the wrong
// shape before anything is read, and an unknown, ended or expired one after.
func (s *Service) session(ctx context.Context, site callrules.SiteRef, token string, now time.Time) (*sessionRow, []byte, error) {
	token = strings.TrimSpace(token)
	if !callrules.TokenWellFormed(token) {
		return nil, nil, fmt.Errorf("%w: no session token of that shape is ever issued", callrules.ErrNoSession)
	}
	pepper, err := s.pepperOr(ctx, callrules.ErrNoSession)
	if err != nil {
		return nil, nil, err
	}
	row, err := s.store.sessionByDigest(ctx, site.OwnerUserID, site.AccountID, site.SiteID, callrules.Digest(pepper, []byte(token)))
	if err != nil {
		return nil, nil, err
	}
	if !row.usable(now) {
		return nil, nil, fmt.Errorf("%w: the session is unknown, ended or expired", callrules.ErrNoSession)
	}
	return row, pepper, nil
}

func sessionOf(row *sessionRow, token string, site callrules.SiteRef) callrules.Session {
	return callrules.Session{
		Token: token, Kind: row.Kind, KeyID: row.KeyID, SeatID: row.SeatID, RoomID: row.RoomID,
		ExpiresAt: row.ExpiresAt, Site: site,
	}
}

// ---------------------------------------------------------------------------
// start
// ---------------------------------------------------------------------------

// Start opens a call with a key holder's session and seats its holder as the call's
// host: on the active media server with the most free seats, in a media room named by
// the room's short id with a place for every person, every agent and the sampler. The
// host is admitted or, when the server is full, queued behind everyone joining a call
// already running. Start opens no call while any room of the key is open, booked or not.
// It does not look at the key's bookings, though, and a booked call's room opens whatever
// else the key has open, so a key can still have two rooms open at once (schedule.go's
// file note, "One call per key").
func (s *Service) Start(ctx context.Context, sess callrules.Session, body callrules.StartBody) (result callrules.StartResult, resultErr error) {
	defer func() {
		if resultErr == nil && result.Call.ID != "" {
			s.observeSessionHistory(ctx, sess)
		}
	}()
	title, err := checkTitle(body.Title)
	if err != nil {
		return callrules.StartResult{}, err
	}
	name, confirm, err := checkJoiner(body.Name, body.Confirm)
	if err != nil {
		return callrules.StartResult{}, err
	}
	h, err := s.keyHolderOf(ctx, sess)
	if err != nil {
		return callrules.StartResult{}, err
	}
	// A START THAT NAMES A SAVED PRIVATE ROOM OPENS A VISIT OF IT, by its own path
	// (private_visit.go startPrivate): who may open is asked before anything else, the
	// configuration is the saved room's, and no link is made.
	if body.PrivateRoomID != "" {
		return s.startPrivate(ctx, sess, body, h, name, confirm)
	}
	policy, err := s.store.PolicyFor(ctx, h.site.OwnerUserID, h.site.AccountID, h.site.SiteID)
	if err != nil {
		return callrules.StartResult{}, err
	}
	if body.QuoteID != "" || policy.CallConfiguration && h.row.CredentialID != "" {
		return s.startConfigured(ctx, sess, body, h, policy, title, name, confirm)
	}
	// The gated phase asks all of this again. Asking first, without the gates, is what
	// keeps a refused Start from taking a lock or opening a media room.
	if refused, err := s.openRefusal(ctx, h.site, h.row.KeyID, h.row, true); err != nil {
		return callrules.StartResult{Join: refused}, err
	}
	placed, refused, err := s.placeRoom(ctx, policy)
	if err != nil {
		return callrules.StartResult{Join: refused}, err
	}
	links, err := s.mintLinks()
	if err != nil {
		return callrules.StartResult{}, err
	}
	links.ID = placed.roomID
	identity, err := callrules.NewToken(s.random, identityBytes)
	if err != nil {
		return callrules.StartResult{}, err
	}
	ask := joinAsk{name: name, confirm: confirm, asHost: true, pepper: h.pepper, token: strings.TrimSpace(sess.Token)}
	host, seat, err := s.startGated(ctx, h, policy, placed.server, ask, roomOpening{
		roomID: placed.roomID, identity: identity, keyID: h.row.KeyID, host: true, class: callrules.ClassNewCall, title: title,
		guestDigest: callrules.Digest(h.pepper, []byte(links.GuestToken)), hostDigest: callrules.Digest(h.pepper, []byte(links.HostToken)),
	})
	if err != nil || host.Outcome == callrules.OutcomeRefuse {
		return callrules.StartResult{Join: host}, err
	}
	if host.Outcome == callrules.OutcomeAdmit {
		if host, err = s.admittedWithFunding(ctx, h.site.OwnerUserID, h.site.AccountID, placed.server, placed.credential, placed.roomID, seat, policy); err != nil {
			return callrules.StartResult{}, err
		}
	}
	// A plain start is a call with no configured length, so an opener that waits for capacity
	// here is offered no times, RetryAfter alone (capacity_open.go, Ruling 31). A configured
	// start and a private visit answer from their poll (Queue), which adds their alternatives
	// once the gates are released (waitAlternatives).
	return callrules.StartResult{Call: links, Join: host}, nil
}

// startGated is Start's own checks under the key's, the new room's and the server's
// gates -- the holder's session still opens anything, and openRefusal again, the key's
// open rooms included -- and then the opening every call shares (openRoom). It answers
// the host's admission without a pass (the caller mints it once the gates are released)
// and the host's seat.
func (s *Service) startGated(ctx context.Context, h keyHolder, policy callrules.Policy, server MediaServer, ask joinAsk, o roomOpening) (callrules.JoinResult, seatRow, error) {
	release, err := s.gates(ctx, accountGate(h.row.KeyID), keyGate(h.row.KeyID), commerceGlobalGate, roomGate(o.roomID), serverGate(server.ID))
	if err != nil {
		return callrules.JoinResult{}, seatRow{}, err
	}
	defer release()
	fresh := memql.ContextWithFreshRead(ctx)
	now := s.now()
	current, err := s.store.sessionByID(fresh, h.site.OwnerUserID, h.site.AccountID, h.row.ID)
	if err != nil {
		return callrules.JoinResult{}, seatRow{}, err
	}
	if !current.usable(now) {
		return callrules.JoinResult{}, seatRow{}, fmt.Errorf("%w: the session ended", callrules.ErrNoSession)
	}
	if o.configuration != nil {
		existing, err := s.store.roomByID(fresh, h.site.OwnerUserID, h.site.AccountID, o.roomID)
		if err != nil {
			return callrules.JoinResult{}, seatRow{}, err
		}
		if existing != nil {
			if existing.KeyID != current.KeyID || existing.SiteID != h.site.SiteID || existing.UsageDigest != o.usageDigest {
				return callrules.JoinResult{}, seatRow{}, fundingConflict("idempotency_conflict")
			}
			return callrules.JoinResult{}, seatRow{}, nil
		}
	}
	if o.configuration != nil {
		if err := s.delegatedConfigurationAllowed(fresh, h.site, current.KeyID, *o.configuration, time.Time{}); err != nil {
			return callrules.JoinResult{}, seatRow{}, err
		}
		if err := s.retireUnopenedSeats(fresh, h.site.OwnerUserID, h.site.AccountID, o.roomID); err != nil {
			return callrules.JoinResult{}, seatRow{}, err
		}
	}
	if o.quoteID != "" {
		// The quote, again, under the gates: one that expired while the media room was
		// being placed starts nothing. A private visit's quote is read by its own reader,
		// since the general one refuses it (usage_quote.go readCallQuote).
		var err error
		if o.privateRoomID != "" {
			_, err = s.readPrivateQuote(h, o.quoteID)
		} else {
			_, err = s.readCallQuote(h, o.quoteID, false)
		}
		if err != nil {
			return callrules.JoinResult{}, seatRow{}, err
		}
	}
	if refused, err := s.openRefusal(fresh, h.site, current.KeyID, current, true); err != nil {
		return refused, seatRow{}, err
	}
	result, _, seat, err := s.openRoom(fresh, h.site, server, policy, current, ask, o, callrules.Session{}, nil, now)
	return result, seat, err
}

// ---------------------------------------------------------------------------
// opening a call's room, which Start and a booked call's first join share
// ---------------------------------------------------------------------------

// keyHolder is a session a key opened, on its deployable, with the pepper its call's links
// are digested under: who starts a call, and who books, moves or cancels one.
type keyHolder struct {
	site   callrules.SiteRef
	row    *sessionRow
	pepper []byte
}

// keyHolderOf resolves the session presented to start, book, move or cancel a call. Only
// its token and its deployable are trusted (the file note); the key's state is asked
// under the gates (openRefusal, heldKey).
func (s *Service) keyHolderOf(ctx context.Context, sess callrules.Session) (keyHolder, error) {
	site, err := checkSite(sess.Site)
	if err != nil {
		return keyHolder{}, fmt.Errorf("%w: %v", callrules.ErrNoSession, err)
	}
	row, pepper, err := s.session(ctx, site, sess.Token, s.now())
	if err != nil {
		return keyHolder{}, err
	}
	// A legacy host session or a credential-backed persistent key is necessary,
	// not sufficient: openRefusal also checks hosting entitlement (with commerce on,
	// an account with no commerce state is refused funding_required). A host
	// invitation's unfunded guest key does not acquire that entitlement from its seat
	// authority.
	if row.KeyID == "" || (row.Kind != callrules.SessionHost && row.CredentialID == "") {
		return keyHolder{}, fmt.Errorf("%w: only a session opened with a key starts, books, moves or cancels a call", callrules.ErrForbidden)
	}
	return keyHolder{site: site, row: row, pepper: pepper}, nil
}

// openRefusal is what refuses opening a call's room before anything is placed, asked
// again under the gates: a key that is not the deployable's or not active (a frozen or
// banned key opens no new call, booked or not), and a session seated in a call still
// running (one browser is in one call at a time). With oneCallPerKey -- Start -- a key
// with a call open is refused too, and the key's state comes first, so a holder starting
// again in their own open call hears that the key is in a call. A booked call's first
// join does not ask it here: legacy back-to-back bookings may open while the previous
// call runs. Simulated funding checks every opening under the payer key gate instead
// (fundingForOpening), including a guest opening a scheduled room.
func (s *Service) openRefusal(ctx context.Context, site callrules.SiteRef, keyID string, held *sessionRow, oneCallPerKey bool) (callrules.JoinResult, error) {
	if err := s.delegatedEffectAllowed(ctx, site, keyID); err != nil {
		return callrules.JoinResult{}, err
	}
	// Starting or opening a call is ordinary hosting, so the host check applies
	// (commerceHostAllowed): the host's 18+ declaration is enough, and only a
	// financial hold, a blocked (under-18) result, a provider-mode mismatch or an
	// account with no commerce state (funding_required) refuses it.
	if err := s.commerceHostAllowed(ctx, site, keyID); err != nil {
		return callrules.JoinResult{}, err
	}
	// An agent's start, or its opening of a booked call (one its host booked
	// included), is the agent's act, and everything an agent does keeps the
	// completed age check. agentAuthority asks the check when the request arrives,
	// without the gates. Asking it here as well means the ungated ask before
	// placement refuses before a media room exists, and the gated asks in startGated
	// and openGated read it fresh under the key and global gates a Didit withdrawal
	// also takes, so a proof withdrawn after the request was authenticated stops the
	// opening. delegatedEffectAllowed above has already tied the grant to keyID, so
	// this asks the responsible account's check. Regression:
	// TestAgentOpeningRechecksTheAgeCheckAfterAuthentication.
	if ctx.Value(agentCallContext{}) != nil {
		if err := s.commerceAdultAllowed(ctx, site, keyID); err != nil {
			return callrules.JoinResult{}, err
		}
	}
	if c := s.commerceConfig(site.SiteID); c.enabled() {
		if err := c.admission(s.now()); err != nil {
			return callrules.JoinResult{}, err
		}
	}
	opens, err := s.keyOpensCalls(ctx, site, keyID)
	if err != nil {
		return callrules.JoinResult{}, err
	}
	if !opens {
		if err := s.fundingKeyRefusal(ctx, site, keyID); err != nil {
			return refuseJoin(callrules.ReasonOf(err)), err
		}
		return refuseJoin(callrules.ReasonKeyNotActive), fmt.Errorf("%w: the key opens no new call", callrules.ErrForbidden)
	}
	if oneCallPerKey {
		open, err := s.store.openRoomsForKey(ctx, site.OwnerUserID, site.AccountID, keyID)
		if err != nil {
			return callrules.JoinResult{}, err
		}
		if len(open) > 0 {
			return refuseJoin(callrules.ReasonKeyInCall), fmt.Errorf("%w: the key already has a call open", callrules.ErrConflict)
		}
	}
	if held == nil {
		return callrules.JoinResult{}, nil
	}
	busy, err := s.seatedElsewhere(ctx, site.OwnerUserID, site.AccountID, held, "")
	if err != nil {
		return callrules.JoinResult{}, err
	}
	if busy {
		return refuseJoin(callrules.ReasonInAnotherCall), fmt.Errorf("%w: the session is in another call", callrules.ErrConflict)
	}
	return callrules.JoinResult{}, nil
}

// keyOpensCalls requires an active same-site key and hosting entitlement. Simulated
// wallets require the operator switch and either funded, claimed preview access
// or a current legacy pass; room admission checks its time ceiling separately.
// Cancellation requires ownership, not spending entitlement.
func (s *Service) keyOpensCalls(ctx context.Context, site callrules.SiteRef, keyID string) (bool, error) {
	key, err := s.store.keyByID(ctx, site.OwnerUserID, site.AccountID, keyID)
	if err != nil {
		return false, err
	}
	if key == nil || key.SiteID != site.SiteID || !keyActive(key.Status) {
		return false, nil
	}
	wallet, err := s.simulatedWallet(ctx, site.OwnerUserID, site.AccountID, site.SiteID, keyID)
	if err != nil {
		return false, err
	}
	if wallet == nil {
		return key.Kind != "guest", nil
	}
	policy, err := s.store.PolicyFor(ctx, site.OwnerUserID, site.AccountID, site.SiteID)
	if err != nil {
		return false, err
	}
	preview, err := s.usagePreviewEligible(ctx, site, keyID, wallet, policy)
	if err != nil || preview {
		return preview, err
	}
	return policy.SimulatedFunding && wallet.Pass != nil && !s.now().Before(wallet.Pass.ActivatedAt) && s.now().Before(wallet.Pass.ExpiresAt), nil
}

// mintLinks is a call's two link secrets, guest and host, each handed out once and stored
// only as its digest: a started call's (Start) and a booked call's (Schedule, and the
// Reschedule that replaces them).
func (s *Service) mintLinks() (callrules.CallLinks, error) {
	var links callrules.CallLinks
	var err error
	if links.GuestToken, err = callrules.NewToken(s.random, tokenBytes); err != nil {
		return links, err
	}
	if links.HostToken, err = callrules.NewToken(s.random, tokenBytes); err != nil {
		return links, err
	}
	return links, nil
}

// placedRoom is where a new call is placed: its media server, the server's credential,
// and the room's id, which names its media room too.
type placedRoom struct {
	server     MediaServer
	credential MediaCredential
	roomID     string
}

// placeRoom places a new call on the active media server with the most free seats and
// opens its media room there, named by the new room's id, with a place for every person,
// every agent and the sampler. No server taking new calls is a refusal, answered beside
// its error.
//
// THE MEDIA ROOM BEFORE ANY ROW, and outside the gates. Before any row so a room that could
// not be opened leaves nothing behind; outside the gates because the server's gate
// serializes every admission on the server, and a network call under it would hold all of
// them up. A gated check that refuses after this leaves an empty media room, which the
// server closes on its own.
func (s *Service) placeRoom(ctx context.Context, policy callrules.Policy) (placedRoom, callrules.JoinResult, error) {
	return s.placeNamedRoom(ctx, policy, id.NewShortId())
}
func (s *Service) placeNamedRoom(ctx context.Context, policy callrules.Policy, roomID string) (placedRoom, callrules.JoinResult, error) {
	server, err := s.place(ctx)
	if err != nil {
		return placedRoom{}, callrules.JoinResult{}, err
	}
	if server == nil {
		return placedRoom{}, refuseJoin(callrules.ReasonNoMediaServer), fmt.Errorf("%w: no media server is taking new calls", callrules.ErrConflict)
	}
	credential, err := s.credential(ctx, *server)
	if err != nil {
		return placedRoom{}, callrules.JoinResult{}, err
	}
	backend, err := s.media(*server, credential)
	if err != nil {
		return placedRoom{}, callrules.JoinResult{}, fmt.Errorf("calls: reach media server %s: %w", server.ID, err)
	}
	placed := placedRoom{server: *server, credential: credential, roomID: roomID}
	if err := backend.CreateRoom(ctx, placed.roomID, mediaRoomLimit(policy)); err != nil {
		return placedRoom{}, callrules.JoinResult{}, fmt.Errorf("calls: open the call's media room: %w", err)
	}
	return placed, callrules.JoinResult{}, nil
}

// roomOpening is a new call's room as the opening decides it: everything Start and a booked
// call's first join decide differently, and nothing else.
type roomOpening struct {
	configuration               *callrules.CallConfiguration
	usageOperation, usageDigest string
	quoteID                     string
	roomID, identity, mediaRoom string               // the room, which names its media room; the opener's media identity
	keyID                       string               // the key the call runs on
	host, locked                bool                 // the opener takes a host seat; the room opens locked
	class                       callrules.QueueClass // the opener's place in the server's queue when it is full
	guestDigest, hostDigest     string               // the room's links
	scheduledCallID             string               // the booking a booked call's room is opened for
	// booking is that booking's row, read under its gate (schedule.go openGated): its
	// room's capacity hold replaces the booking's (capacity_open.go holdOpening).
	booking *bookingRow
	title   string
	// privateRoomID is the saved private room a visit is opened from, or "": an opening
	// that names one is asked the private seat rule before anything else (openRoom).
	privateRoomID string
}

// openRoom decides a new call's first seat and writes the call. The caller holds the new
// room's gate and its server's, behind its own first gate (a key's or a booking's), has
// read the opener's session fresh under them (held, nil for a joiner who brought none) and
// has asked what refuses its kind of opening. This is what every opening asks alike:
//
//   - the server again, since a drain between placement and the gate takes it out of
//     placement (the opener asks again and is placed elsewhere);
//   - the server's load, read under its gate, and the opener's place in its queue, in the
//     opening's class;
//   - the opener's seat as the room's first join attempt (calls.CountJoinAttempt);
//   - DecideJoin over an empty room, locked or not.
//
// THE WRITES RUN session, seat, queue entry, then whatever the caller writes before the
// room (beforeRoom: a booked call marks its booking started), and the ROOM LAST: a room
// row whose seat was never written would be an open call with nobody in it, refusing its
// key's Start while it stayed open.
// It answers the opener's admission without a pass (minted once the gates are released), a
// wait or a place in the queue, the session the opener now holds, and their seat.
func (s *Service) openRoom(ctx context.Context, site callrules.SiteRef, server MediaServer, policy callrules.Policy, held *sessionRow, ask joinAsk, o roomOpening, out callrules.Session, beforeRoom func(context.Context, time.Time) error, now time.Time) (callrules.JoinResult, callrules.Session, seatRow, error) {
	// A PRIVATE ROOM'S VISIT IS OPENED ONLY BY THE ROOM'S OWN SIGNED-IN CALLKEY
	// (private_visit.go privateOpeningAllowed, over callrules.DecidePrivateSeat): asked
	// first, from rows read fresh under the gates the caller holds, so a refused opening
	// is told nothing else about the call it could not open and writes nothing at all.
	// Every other opening names no private room and is not asked.
	if o.privateRoomID != "" {
		if err := s.privateOpeningAllowed(ctx, site, held, o, now); err != nil {
			return refuseJoin(callrules.ReasonOf(err)), out, seatRow{}, err
		}
	}
	if err := s.commerceOpeningAllowed(ctx, site, o.keyID, o.configuration); err != nil {
		return refuseJoin(callrules.ReasonOf(err)), out, seatRow{}, err
	}
	owner := site.OwnerUserID
	siteAccount := site.AccountID
	var funding roomFunding
	var allowance callrules.KeyAllowance
	var err error
	if o.configuration != nil {
		funding, allowance, err = s.configuredFunding(ctx, site, o.keyID, o.scheduledCallID, *o.configuration, now)
		funding.UsageOperation, funding.UsageDigest = o.usageOperation, o.usageDigest
	} else {
		funding, allowance, err = s.fundingForOpening(ctx, site, o.keyID, now)
	}
	if err != nil {
		return refuseJoin(callrules.ReasonOf(err)), out, seatRow{}, err
	}
	// THE TRANSCRIPT AGREEMENT, for every opening alike (design 2026-11-29-transcripts
	// section 2): after the configuration's own refusals above, transcription_unavailable
	// among them (a call that cannot open is not one to agree to), and before the first
	// write below. A room that is opening has no transcript state yet, so the opener of a
	// transcribed call always agrees; the seat records what applied (transcriptAgreed).
	var configured callrules.CallConfiguration
	if o.configuration != nil {
		configured = *o.configuration
	}
	if err := transcriptConsentAllowed(configured, nil, ask.confirm); err != nil {
		return refuseJoin(callrules.ReasonOf(err)), out, seatRow{}, err
	}
	ask.confirm = transcriptAgreed(configured, nil, ask.confirm)
	policy = fundedPolicy(policy, funding)
	placed, err := s.store.MediaServerByID(ctx, server.ID)
	if err != nil {
		return callrules.JoinResult{}, out, seatRow{}, err
	}
	if placed == nil || placed.State != "active" {
		return refuseJoin(callrules.ReasonNoMediaServer), out, seatRow{}, fmt.Errorf("%w: the media server stopped taking new calls", callrules.ErrConflict)
	}
	load, err := s.store.loadOn(ctx, *placed)
	if err != nil {
		return callrules.JoinResult{}, out, seatRow{}, err
	}
	ttls, err := s.queueLifetimes(ctx, site, policy, load)
	if err != nil {
		return callrules.JoinResult{}, out, seatRow{}, err
	}
	live, heldBack, _ := load.queue(now, ttls)
	// THE CAPACITY LEDGER (capacity_open.go holdOpening), under the opening's whole gate
	// set, commerceGlobalGate among it: after the private seat rule and every refusal of
	// money or admission above, so a stranger, or an opener who could not pay, learns
	// nothing about the installation's capacity and writes, holds and counts nothing; and
	// before the first write below. A booked call is never refused here. An instant start
	// that fits gets the hold written before its room row (below); one with nothing free
	// for ten minutes opens its room waiting, with no hold; one that fits now only for a
	// shorter call is refused capacity_reserved.
	opening, err := s.holdOpening(ctx, site, o, shapeOf(o, policy, funding), load.capacityLine(heldBack), load, policy, now)
	if err != nil {
		// A start turned away for lack of capacity is counted, once per opening attempt (this
		// runs on the opening only; a waiting opener's poll is capacityTurn and records
		// nothing). The dimension is the one the refusal names (its Resource, the one the
		// ledger found short); every capacity refusal holdOpening builds sets one; were one
		// ever to name none it is counted under seats, the dimension every opening needs, so it is
		// never dropped from the count (final review I1). Best effort: it never changes the refusal.
		var turned *callrules.Refusal
		if errors.As(err, &turned) && (turned.Reason == callrules.ReasonCapacityFull || turned.Reason == callrules.ReasonCapacityReserved) {
			dimension := turned.Resource
			if dimension == "" {
				dimension = string(callrules.DimSeats)
			}
			s.noteCapacityEvent(ctx, eventStartRefused, dimension, site.SiteID, now)
		}
		return refuseJoin(callrules.ReasonOf(err)), out, seatRow{}, err
	}
	window, ok, retry := callrules.CountJoinAttempt(callrules.JoinWindow{}, now, policy.RoomJoinsPerMinute, callrules.JoinWindowLength)
	if !ok {
		return rateRefusal(retry), out, seatRow{}, fmt.Errorf("%w: the room takes no join attempts", callrules.ErrConflict)
	}
	arrives := arrival(now, live, heldBack)
	entry := callrules.QueueEntry{ID: id.NewShortId(), Class: o.class, EnqueuedAt: arrives, LastPollAt: arrives}
	position := placeInLine(live, entry)
	decision := callrules.DecideJoin(callrules.RoomState{Locked: o.locked}, callrules.JoinAsk{Kind: callrules.KindPerson, Host: o.host}, policy, load.free()-position)
	if decision.Outcome == callrules.OutcomeRefuse {
		// An empty room refuses its opener only under a policy with no people, which the
		// cluster's bounds forbid; refused rather than seated if it ever does.
		return refuseJoin(decision.Reason), out, seatRow{}, fmt.Errorf("%w: %s", callrules.ErrConflict, decision.Reason)
	}
	// AN OPENER WAITING FOR CAPACITY IS QUEUED, whatever the media server would say: its
	// seat waits and its entry is held out of the server's line (serverLoad.queue) until
	// its own poll is admitted by the ledger (answerWaiting).
	if opening.wait != nil && (decision.Outcome == callrules.OutcomeAdmit || decision.Outcome == callrules.OutcomeQueue) {
		decision = callrules.Decision{Outcome: callrules.OutcomeQueue, Reason: capacityReason}
	}

	seat := seatRow{
		ID: id.NewShortId(), RoomID: o.roomID, Identity: o.identity, Kind: delegatedSeatKind(ctx),
		DisplayName: ask.name, Status: seatWaiting, Host: o.host, KeyID: held.keyHeld(), CredentialID: held.credentialHeld(),
	}
	joinedAt := time.Time{}
	if decision.Outcome == callrules.OutcomeAdmit {
		seat.Status, joinedAt = seatAdmitted, persistedCallTime(now)
		seat.JoinedAt = joinedAt
		if funding.bounded() {
			funding.FundingStartedAt, funding.FundingDeadline = now, allowance.AvailableUntil
		}
	}
	out, refused, err := s.seatJoiner(ctx, site, held, ask, out, seat.ID, o.roomID, now)
	if err != nil {
		return refused, out, seatRow{}, err
	}
	seat.KeyID = out.KeyID
	if err := s.store.createSeat(ctx, owner, siteAccount, newSeat{
		ID: seat.ID, SiteID: site.SiteID, RoomID: o.roomID, Identity: seat.Identity, Kind: seat.Kind,
		DisplayName: seat.DisplayName, Status: seat.Status, Host: seat.Host, Confirm: ask.confirm, JoinedAt: joinedAt,
		KeyID: seat.KeyID, CredentialID: seat.CredentialID,
	}, now); err != nil {
		return callrules.JoinResult{}, out, seatRow{}, err
	}
	if decision.Outcome == callrules.OutcomeQueue {
		if err := s.store.createQueueEntry(ctx, owner, siteAccount, newQueueEntry{
			ID: entry.ID, SiteID: site.SiteID, RoomID: o.roomID, SeatID: seat.ID, KeyID: o.keyID,
			Class: entry.Class, EnqueuedAt: entry.EnqueuedAt,
		}, now); err != nil {
			return callrules.JoinResult{}, out, seatRow{}, err
		}
	}
	// THE ROOM'S HOLD BEFORE ITS ROW, so an open call is never without one: a failure
	// after it leaves a hold that over-counts until capacity_reconcile.go's repairHolds
	// removes it (two minutes after it was written, when no open room covers it), never a
	// running call the ledger does not see. A retried start writes the same hold again (putHold is an upsert keyed
	// on the room).
	if opening.hold != nil {
		if err := s.store.putHold(ctx, *opening.hold); err != nil {
			return callrules.JoinResult{}, out, seatRow{}, err
		}
	}
	if beforeRoom != nil {
		if err := beforeRoom(ctx, now); err != nil {
			return callrules.JoinResult{}, out, seatRow{}, err
		}
	}
	mediaRoom := o.mediaRoom
	if mediaRoom == "" {
		mediaRoom = o.roomID
	}
	hostSeat, originalHostKind := "", ""
	if seat.Host {
		hostSeat, originalHostKind = seat.ID, seat.Kind
	}
	if err := s.store.createRoom(ctx, owner, siteAccount, newRoom{
		roomFunding: funding,
		ID:          o.roomID, SiteID: site.SiteID, Deployable: site.Deployable, KeyID: o.keyID,
		MediaServerID: server.ID, MediaRoom: mediaRoom, HostSeatID: hostSeat, OriginalHostKind: originalHostKind,
		GuestDigest: o.guestDigest, HostDigest: o.hostDigest, ScheduledCallID: o.scheduledCallID, Locked: o.locked,
		PrivateRoomID: o.privateRoomID, CapacityWaiting: opening.wait != nil,
		OpenedAt: now, Window: window, Title: callTitle(o.title, now),
	}, now); err != nil {
		return callrules.JoinResult{}, out, seatRow{}, err
	}
	// AFTER THE ROOM ROW, nothing here can fail the opening: the booking's hold, which the
	// room's now replaces (removed once the booking row says it started, beforeRoom), and
	// the capacity events, counted once per opening and never on a poll.
	if o.booking != nil {
		s.releaseBookingQuietly(ctx, *o.booking)
	}
	if opening.overrun != "" {
		s.noteCapacityEvent(ctx, "overrun", string(opening.overrun), site.SiteID, now)
	}
	if opening.wait != nil {
		s.noteCapacityEvent(ctx, "start_waited", string(opening.wait.resource), site.SiteID, now)
	}
	// AN ADMITTED OPENER IS THE TRANSCRIPT'S FIRST READER, and its admission writes the
	// state, opened when the room opened (design section 7). After the room row, so a
	// state never names a room that was not written; a waiting or queued opener becomes a
	// reader on the poll that admits it (answerWaiting).
	if decision.Outcome == callrules.OutcomeAdmit {
		// The room as just written, with the site's account beside its owner: the reader is
		// recorded under the same marked borrow the room was created under (store.go
		// ownerContext), so a site whose owner its client account never placed still files
		// its first transcript state.
		opened := roomRow{ID: o.roomID, SiteID: site.SiteID, OwnerUserID: owner, AccountID: siteAccount, OpenedAt: persistedCallTime(now), roomFunding: funding, PrivateRoomID: o.privateRoomID}
		if err := s.recordTranscriptReader(ctx, opened, seat, now); err != nil {
			return callrules.JoinResult{}, out, seatRow{}, err
		}
	}
	switch {
	case opening.wait != nil && decision.Outcome == callrules.OutcomeQueue:
		return opening.wait.answer(), out, seat, nil
	case decision.Outcome == callrules.OutcomeQueue:
		return queued(decision.Reason, position, policy), out, seat, nil
	case decision.Outcome == callrules.OutcomeWait:
		return waited(decision.Reason, policy), out, seat, nil
	}
	return callrules.JoinResult{Outcome: callrules.OutcomeAdmit}, out, seat, nil
}

// place is the active media server with the most free seats, ties broken by id. Nil is
// no server taking new calls. The loads it reads are a hint, taken without the gates:
// the chosen server's load is read again under its gate before anything is decided.
func (s *Service) place(ctx context.Context) (*MediaServer, error) {
	servers, err := s.store.ActiveMediaServers(ctx)
	if err != nil {
		return nil, err
	}
	sort.Slice(servers, func(a, b int) bool { return servers[a].ID < servers[b].ID })
	var best *MediaServer
	bestFree := 0
	for i := range servers {
		load, err := s.store.loadOn(ctx, servers[i])
		if err != nil {
			return nil, err
		}
		// Strictly more, so of two servers with the same free seats the first by id wins.
		if free := load.free(); best == nil || free > bestFree {
			best, bestFree = &servers[i], free
		}
	}
	return best, nil
}

// ---------------------------------------------------------------------------
// join
// ---------------------------------------------------------------------------

// Join seats a person in a call: by its guest link, by its host link (a host seat), or,
// with neither, in the call the presented session is seated in. A booked call's link
// that finds no room is answered from the booking, and its first join inside the
// booking's window opens the room (schedule.go). A session already seated in the call
// keeps its seat and its media identity; a person with no usable session gets one of
// their own, which the result carries so a route can set it.
//
// The answer is an admission with a pass, a wait behind a lock, a place in the media
// server's queue, or a refusal with its reason. A refusal returns its JoinResult with
// ErrEnded or ErrConflict; a wait and a queue are not errors.
func (s *Service) Join(ctx context.Context, site callrules.SiteRef, sess *callrules.Session, body callrules.JoinBody) (result callrules.JoinResult, session callrules.Session, resultErr error) {
	defer func() {
		if resultErr == nil && session.KeyID != "" {
			s.observeSessionHistory(ctx, session)
		}
	}()
	none := callrules.Session{}
	if body.Family || body.FamilyToken != "" {
		return s.joinFamily(ctx, site, sess, body)
	}
	name, confirm, err := checkJoiner(body.Name, body.Confirm)
	if err != nil {
		return callrules.JoinResult{}, none, err
	}
	if body.RoomCode != "" {
		return s.joinPrivateCode(ctx, site, sess, body, name, confirm)
	}
	// A JOIN THAT NAMES A SAVED PRIVATE ROOM is its owner's other device, and names no
	// link and no history entry (private_visit.go joinPrivate).
	if body.PrivateRoomID != "" {
		return s.joinPrivate(ctx, site, sess, body, name, confirm)
	}
	guestLink, hostLink := strings.TrimSpace(body.Token), strings.TrimSpace(body.HostToken)
	if body.HistoryID != "" && (!historyIDValid(body.HistoryID) || guestLink != "" || hostLink != "") {
		return callrules.JoinResult{}, none, callrules.ErrInvalid
	}
	if guestLink != "" && hostLink != "" {
		return callrules.JoinResult{}, none, fmt.Errorf("%w: a join presents one link, not both", callrules.ErrInvalid)
	}
	link, asHost := guestLink, false
	if hostLink != "" {
		link, asHost = hostLink, true
	}
	presented := sess != nil && strings.TrimSpace(sess.Token) != ""
	if body.HistoryID != "" && !presented {
		return callrules.JoinResult{}, none, callrules.ErrNoSession
	}
	if link == "" && !presented {
		return callrules.JoinResult{}, none, fmt.Errorf("%w: a join names its call, with a link or a session seated in it", callrules.ErrInvalid)
	}
	if link != "" && !callrules.TokenWellFormed(link) {
		return callrules.JoinResult{}, none, fmt.Errorf("%w: no link of that shape is ever issued", callrules.ErrNotFound)
	}
	site, err = checkSite(site)
	if err != nil {
		return callrules.JoinResult{}, none, err
	}
	miss := callrules.ErrNotFound
	if link == "" {
		miss = callrules.ErrNoSession
	}
	pepper, err := s.pepperOr(ctx, miss)
	if err != nil {
		return callrules.JoinResult{}, none, err
	}
	now := s.now()
	owner := site.OwnerUserID
	siteAccount := site.AccountID

	// The presented session, when it still opens anything. One that does not is no
	// session at all: with a link the join is a first join and makes a new one.
	var held *sessionRow
	if presented {
		token := strings.TrimSpace(sess.Token)
		if callrules.TokenWellFormed(token) {
			found, err := s.store.sessionByDigest(ctx, owner, siteAccount, site.SiteID, callrules.Digest(pepper, []byte(token)))
			if err != nil {
				return callrules.JoinResult{}, none, err
			}
			if found.usable(now) {
				child, e := s.store.familyForSession(ctx, owner, siteAccount, site.SiteID, found.ID)
				if e != nil {
					return callrules.JoinResult{}, none, e
				}
				if child != nil {
					return callrules.JoinResult{}, none, accountRefusal("family_invitation_required")
				}
				held = found
			}
		}
	}
	policy, err := s.store.PolicyFor(ctx, owner, siteAccount, site.SiteID)
	if err != nil {
		return callrules.JoinResult{}, none, err
	}
	if policy.RequirePasskeys && (held == nil || held.CredentialID == "") {
		return callrules.JoinResult{}, none, callrules.Refuse(callrules.ErrNoSession, "passkey_required", "sign in before joining")
	}
	ask := joinAsk{name: name, confirm: confirm, asHost: asHost, pepper: pepper, link: link, historyID: body.HistoryID}
	if presented {
		ask.token = strings.TrimSpace(sess.Token)
	}
	var room *roomRow
	if ask.historyID != "" {
		room, err = s.roomFromHistory(ctx, site, held, ask.historyID)
		if held != nil {
			ask.historyKeyID = held.KeyID
		}
	} else {
		room, err = s.roomFor(ctx, site, pepper, link, asHost, held)
	}
	if errors.Is(err, errLinkOpensNoRoom) {
		// A LINK THAT FINDS NO ROOM MAY BE A BOOKED CALL'S, whose room its first join
		// opens (schedule.go).
		return s.joinBooking(ctx, site, sess, held, ask)
	}
	if err != nil {
		return callrules.JoinResult{}, held.state(sess, site), err
	}
	if room.private() && ask.historyID != "" {
		// A PRIVATE VISIT IS REJOINED FROM HISTORY AS ANY OTHER JOIN OF ITS OWNER, and nothing
		// is recovered from the entry: the entry only named the call. History recovery
		// re-binds the newest seat of the asker's Callkey to the asking session, and in a
		// private call a camera's seat is the Callkey's too, so recovery could hand a
		// person the camera's seat. The join below takes the session's own seat when it
		// holds one, or a new owner seat under the rule (joinGated), which is what "only
		// the owning Callkey's entry rejoins" means. Another Callkey has no entry for the
		// call to ask with, and the rule is what would refuse it if it somehow held one:
		// that one place decides, and nothing here decides beside it.
		ask.historyID, ask.historyKeyID, ask.asHost = "", "", true
	}
	return s.joinRoom(ctx, site, *room, sess, held, ask)
}

// joinRoom is a join of a call whose room exists: refused once the call has ended, and
// otherwise decided and written under its gates, an admission's pass minted after them.
func (s *Service) joinRoom(ctx context.Context, site callrules.SiteRef, room roomRow, sess *callrules.Session, held *sessionRow, ask joinAsk) (callrules.JoinResult, callrules.Session, error) {
	if !room.open() {
		return refuseJoin(callrules.ReasonCallEnded), held.state(sess, site), fmt.Errorf("%w: the call has ended", callrules.ErrEnded)
	}
	policy, err := s.store.PolicyFor(ctx, site.OwnerUserID, site.AccountID, site.SiteID)
	if err != nil {
		return callrules.JoinResult{}, held.state(sess, site), err
	}
	// The server's own row is read before the gates, fresh: no gate of this service
	// guards it (the bootstrap writes it under its own), so a read under them would be no
	// fresher. What the gates guard is the load on it, which is read under them.
	server, err := s.store.MediaServerByID(ctx, room.MediaServerID)
	if err != nil {
		return callrules.JoinResult{}, held.state(sess, site), err
	}
	if server == nil {
		return callrules.JoinResult{}, held.state(sess, site), fmt.Errorf("calls: the media server of call %s is gone", room.ID)
	}
	credential, err := s.credential(ctx, *server)
	if err != nil {
		return callrules.JoinResult{}, held.state(sess, site), err
	}
	// A waiting opener's re-join is answered as its poll is, its alternatives included,
	// read once the gates are released (capacity_open.go waitAlternatives).
	var wait capacityWait
	ask.wait = &wait
	result, out, seat, err := s.joinGated(ctx, site, room, *server, policy, held, ask)
	if err == nil && wait.offer != nil {
		result.Alternatives = s.waitAlternatives(ctx, &wait)
	}
	if err != nil || result.Outcome != callrules.OutcomeAdmit {
		return result, out, err
	}
	if err := s.ensureMediaRoom(ctx, *server, credential, room, policy); err != nil {
		return callrules.JoinResult{}, out, err
	}
	if result, err = s.admittedWithFunding(ctx, site.OwnerUserID, site.AccountID, *server, credential, room.ID, seat, policy); err != nil {
		// THE REFUSAL KEEPS ITS REASON. A join let in under the gates can still be
		// refused here, when the host ended the call (or the admission changed)
		// between the gates and the pass. That join is owed the answer one arriving
		// a moment later gets, "ended" with call_ended, and not an ended with no
		// reason: the check above returns the refusal it decided, and dropping it
		// left the caller with an error and nothing to tell the person. On any
		// other failure the result is empty, and no pass ever rides an error.
		return result, out, err
	}
	return result, out, nil
}

// ensureMediaRoom opens a call's media room on its server, with the call's limits, before
// EVERY pass into a call already open is handed out: a join's, a rejoin's, and the pass a
// poll hands a seat that is let in or already in. Start and a booked call's first join
// open the room as they place it (placeRoom), just before their own pass.
//
// WHY BEFORE EVERY PASS, AND NOT ONLY A SEAT ALONE IN THE CALL'S. A media server opens no
// room a connection names (deploy/media runs it with room.auto_create false, so nobody
// connects a room into being without the call's limits), and a room the call opened can
// be gone by the time a pass is used: the server closes a room nobody has been in for its
// empty-room timeout (a host queued that long, a call whose people all left while somebody
// waited), and a server that restarts forgets every room it held while everybody in the
// call reconnects at once, each with a fresh pass. The rule this replaces reopened the room
// only for a seat alone in the call, which left every seat of a restarted call refused,
// since none of them is alone, and left the second of two people let in one after the
// other into an empty room free to connect before the first one's reopening landed.
// Opening a room the server still holds is answered with that room unchanged
// (livekit-server v1.13.7 RoomManager.CreateRoom returns a room it holds before its
// allocator is reached), so a room still open costs one control call per pass, and a pass
// is handed out only when a seat is let in or comes back for a fresh one, never on a
// waiting seat's poll.
//
// OUTSIDE THE GATES, as every media call is: a media server slow to answer must not hold
// up its server's admissions. A failure hands out no pass and undoes nothing the gates
// wrote: the seat stays admitted, and its next ask, a poll or a rejoin, opens the room
// again before it is handed one.
func (s *Service) ensureMediaRoom(ctx context.Context, server MediaServer, credential MediaCredential, room roomRow, policy callrules.Policy) error {
	if room.bounded() {
		latest, err := s.store.roomByID(memql.ContextWithFreshRead(ctx), room.OwnerUserID, room.AccountID, room.ID)
		if err != nil {
			return err
		}
		if latest == nil || !latest.open() {
			return callrules.ErrEnded
		}
		room = *latest
		if err := fundingRoomAllowed(room, s.now()); err != nil {
			return err
		}
		policy = fundedPolicy(policy, room.roomFunding)
	}
	backend, err := s.media(server, credential)
	if err != nil {
		return fmt.Errorf("calls: reach media server %s: %w", server.ID, err)
	}
	if familyRoom(room) {
		return s.ensureFamilyMedia(ctx, room)
	}
	if err := backend.CreateRoom(ctx, room.MediaRoom, mediaRoomLimit(policy)); err != nil {
		return fmt.Errorf("calls: open the call's media room: %w", err)
	}
	return nil
}

// mediaRoomLimit is how many connections a call's media room admits: every person, every
// agent and the sampler.
func mediaRoomLimit(policy callrules.Policy) uint32 {
	return uint32(max(policy.MaxPeople, 0) + max(policy.MaxAgents, 0) + 1)
}

// joinAsk is what a join brings to its gated phase.
type joinAsk struct {
	name    string
	confirm callrules.Confirmation
	asHost  bool   // the host link was presented
	link    string // the link presented, guest or host, or "" for a join by session
	token   string // the presented session's token, when one was presented
	pepper  []byte
	// Recovery carries only an account-scoped lookup. Recheck it after acquiring
	// the admission gates; a projection's remembered role is never authority.
	historyID, historyKeyID string
	roomCode                string
	codeGeneration          int
	stillsOnly              bool
	// wait receives a waiting opener's wait when that is the answer (waitingAsk.waited), so
	// joinRoom adds its alternatives once the gates are released; nil offers none.
	wait *capacityWait
}

// errLinkOpensNoRoom is a link that finds no room on the deployable: no call of this
// deployable has it, or it is a booked call's whose room nobody has opened yet.
var errLinkOpensNoRoom = fmt.Errorf("%w: the link opens no call on this deployable", callrules.ErrNotFound)

// roomFor is the call a join names: by its link, or the call the session is seated in.
func (s *Service) roomFor(ctx context.Context, site callrules.SiteRef, pepper []byte, link string, asHost bool, held *sessionRow) (*roomRow, error) {
	owner := site.OwnerUserID
	siteAccount := site.AccountID
	if link != "" {
		room, err := s.store.roomByLink(ctx, owner, siteAccount, site.SiteID, callrules.Digest(pepper, []byte(link)), asHost)
		if err != nil {
			return nil, err
		}
		if room == nil {
			return nil, errLinkOpensNoRoom
		}
		return room, nil
	}
	if held == nil {
		return nil, fmt.Errorf("%w: the session is unknown, ended or expired", callrules.ErrNoSession)
	}
	if held.SeatID == "" {
		return nil, fmt.Errorf("%w: the session is seated in no call", callrules.ErrNotFound)
	}
	seat, err := s.store.seatByID(ctx, owner, siteAccount, held.SeatID)
	if err != nil {
		return nil, err
	}
	if seat == nil {
		return nil, fmt.Errorf("%w: the session's seat is gone", callrules.ErrNotFound)
	}
	room, err := s.store.roomByID(ctx, owner, siteAccount, seat.RoomID)
	if err != nil {
		return nil, err
	}
	if room == nil {
		return nil, fmt.Errorf("%w: the session's call is gone", callrules.ErrNotFound)
	}
	return room, nil
}

// joinGated is a join's decision and its writes, under the room's and the server's
// gates. It answers an admission without a pass (the caller opens the media room and
// mints the pass once the gates are released, ensureMediaRoom), the session the joiner
// now holds, and the seat.
//
// A HOST BACK IN THE CALL CLEARS THE COUNTDOWN. When the decision lets a host seat in --
// a host's re-entry, or anyone holding the host link -- and the room records that its
// last host left (hostLeftAt), the record is cleared in the same decision: the
// countdown runs only while nobody hosting the call is in it (host.go). A host who
// re-enters into the queue is not back yet, and clears nothing until their own poll lets
// them in (answerWaiting).
func (s *Service) joinGated(ctx context.Context, site callrules.SiteRef, room roomRow, server MediaServer, policy callrules.Policy, held *sessionRow, ask joinAsk) (callrules.JoinResult, callrules.Session, seatRow, error) {
	gateKeys := fundingAdmissionGates(room)
	if held != nil && held.KeyID != "" {
		if ask.historyID != "" {
			// Recovery also checks the attendee key. Multiple key locks must be
			// ordered before the room/server locks even when attendee and payer
			// differ, or two accounts recovering each other's calls could deadlock.
			keys := []string{keyGate(held.KeyID)}
			if room.bounded() && room.KeyID != held.KeyID {
				keys = append(keys, keyGate(room.KeyID))
			}
			sort.Strings(keys)
			gateKeys = append(keys, roomGate(room.ID), serverGate(room.MediaServerID))
		}
		gateKeys = append([]string{accountGate(held.KeyID)}, gateKeys...)
	}
	// A WAITING OPENER'S REJOIN TAKES ITS LEDGER TURN, as its poll does (pollGated), so it
	// holds the opening decision's gates too (capacityGates). Decided from the room read
	// before the gates: a room only stops waiting, so one read waiting here may have been
	// admitted since (the turn is then not taken) and one read admitted never waits again.
	ledgerTurn := room.CapacityWaiting && held != nil && held.SeatID != "" && held.SeatID == room.HostSeatID
	if ledgerTurn {
		gateKeys = uniqueGates(append(gateKeys, capacityGates(room)...)...)
	}
	release, err := s.gates(ctx, gateKeys...)
	if err != nil {
		return callrules.JoinResult{}, held.stateOf(ask.token, site), seatRow{}, err
	}
	defer release()
	fresh := memql.ContextWithFreshRead(ctx)
	owner := site.OwnerUserID
	siteAccount := site.AccountID
	now := s.now()

	current, err := s.store.roomByID(fresh, owner, siteAccount, room.ID)
	if err != nil {
		return callrules.JoinResult{}, held.stateOf(ask.token, site), seatRow{}, err
	}
	if current == nil {
		return callrules.JoinResult{}, held.stateOf(ask.token, site), seatRow{}, fmt.Errorf("%w: the call is gone", callrules.ErrNotFound)
	}
	if !current.open() {
		return refuseJoin("call_ended"), held.stateOf(ask.token, site), seatRow{}, fmt.Errorf("%w: the call has ended", callrules.ErrEnded)
	}
	// A SEAT IN A PRIVATE CALL IS GIVEN ONLY TO ITS ROOM'S OWN SIGNED-IN CALLKEY
	// (private_visit.go privateJoinAllowed, over callrules.DecidePrivateSeat). Asked here,
	// before the attempt is counted and before any other refusal can say something about
	// the call, so anybody else is answered the one 404 and has written nothing: no join
	// count, no session, no guest Callkey, no seat. Whoever passes is the owner, and every
	// seat of the owner's hosts the call, so no other seat ever does.
	if current.private() {
		if err := s.privateJoinAllowed(fresh, site, *current, held, ask, now); err != nil {
			return refuseJoin(callrules.ReasonOf(err)), held.stateOf(ask.token, site), seatRow{}, err
		}
		ask.asHost = ask.roomCode == "" && ctx.Value(agentCallContext{}) == nil
	}
	if _, err := s.departureDeadline(fresh, *current, now); err != nil {
		return refuseJoin(callrules.ReasonOf(err)), held.stateOf(ask.token, site), seatRow{}, err
	}
	if err := fundingRoomAllowed(*current, now); err != nil {
		return refuseJoin(callrules.ReasonOf(err)), held.stateOf(ask.token, site), seatRow{}, err
	}
	if err := s.familyJoinAllowed(fresh, *current, held, ask.asHost); err != nil {
		return refuseJoin(callrules.ReasonOf(err)), held.stateOf(ask.token, site), seatRow{}, err
	}
	if held != nil {
		if err := s.delegatedEffectAllowed(fresh, site, held.KeyID); err != nil {
			return refuseJoin(callrules.ReasonOf(err)), held.stateOf(ask.token, site), seatRow{}, err
		}
	}
	if err := s.guestAgentAdmissionAllowed(fresh, site, *current, held, ask.asHost); err != nil {
		return refuseJoin(callrules.ReasonOf(err)), held.stateOf(ask.token, site), seatRow{}, err
	}
	// THE TRANSCRIPT AGREEMENT IS ASKED BEFORE THE ATTEMPT IS COUNTED (design
	// 2026-11-29-transcripts section 2): a join into a transcribed call that lacks it is
	// refused before anything is written, the join count included, so a client that shows
	// the notice and resubmits has spent nothing. The rule reads the transcript state
	// fresh under this room's gate, which every writer of it holds, and decides what the
	// seat records (transcriptJoinAllowed). The reader bound refuses here too.
	confirm, err := s.transcriptJoinAllowed(fresh, *current, held.keyHeld(), ask.confirm)
	if err != nil {
		return refuseJoin(callrules.ReasonOf(err)), held.stateOf(ask.token, site), seatRow{}, err
	}
	ask.confirm = confirm
	policy = fundedPolicy(policy, current.roomFunding)
	// THE ATTEMPT IS COUNTED BEFORE ANYTHING IS DECIDED, and past the limit nothing is
	// written at all.
	window, ok, retry := callrules.CountJoinAttempt(current.Window, now, policy.RoomJoinsPerMinute, callrules.JoinWindowLength)
	if !ok {
		return rateRefusal(retry), held.stateOf(ask.token, site), seatRow{}, fmt.Errorf("%w: the call has taken its join attempts for this minute", callrules.ErrConflict)
	}
	counted := memql.VersionTimeAfter(current.Version, now)
	if err := s.store.countJoin(fresh, owner, siteAccount, *current, window, counted); err != nil {
		return callrules.JoinResult{}, held.stateOf(ask.token, site), seatRow{}, err
	}
	// The room as written: a second write to it in this decision (a host back in the
	// call) is fenced on this version, not on the one read.
	current.Version, current.Window = counted, window

	// The session and its seat, as they are now.
	var seat *seatRow
	if held != nil {
		if held, err = s.store.sessionByID(fresh, owner, siteAccount, held.ID); err != nil {
			return callrules.JoinResult{}, callrules.Session{}, seatRow{}, err
		}
		if !held.usable(now) {
			return callrules.JoinResult{}, callrules.Session{}, seatRow{}, callrules.Refuse(callrules.ErrConflict, "session_changed", "the session changed while joining")
		}
	}
	latestPolicy, err := s.store.PolicyFor(fresh, owner, siteAccount, site.SiteID)
	if err != nil {
		return callrules.JoinResult{}, callrules.Session{}, seatRow{}, err
	}
	if latestPolicy.RequirePasskeys && (held == nil || held.CredentialID == "") {
		return callrules.JoinResult{}, callrules.Session{}, seatRow{}, callrules.Refuse(callrules.ErrNoSession, "passkey_required", "sign in before joining")
	}
	if held != nil && held.SeatID != "" {
		if seat, err = s.store.seatByID(fresh, owner, siteAccount, held.SeatID); err != nil {
			return callrules.JoinResult{}, held.stateOf(ask.token, site), seatRow{}, err
		}
	}
	if ask.historyID != "" {
		if held == nil || held.KeyID != ask.historyKeyID {
			return callrules.JoinResult{}, callrules.Session{}, seatRow{}, callrules.ErrNoSession
		}
		resolved, e := s.roomFromHistory(fresh, site, held, ask.historyID)
		if e != nil {
			return refuseJoin(callrules.ReasonOf(e)), held.stateOf(ask.token, site), seatRow{}, e
		}
		if resolved.ID != current.ID {
			return callrules.JoinResult{}, held.stateOf(ask.token, site), seatRow{}, callrules.ErrNotFound
		}
		seat, e = s.recoverHistorySeat(fresh, site, *current, held, seat, now)
		if e != nil {
			return refuseJoin(callrules.ReasonOf(e)), held.stateOf(ask.token, site), seatRow{}, e
		}
		ask.asHost = current.KeyID == held.KeyID
	}
	out := held.stateOf(ask.token, site)

	reentry := false
	switch {
	case seat != nil && seat.RoomID == current.ID:
		switch {
		case seat.Status == seatRemoved:
			return refuseJoin(callrules.ReasonRemoved), out, seatRow{}, fmt.Errorf("%w: the host removed this seat", callrules.ErrForbidden)
		case seat.occupying():
			// A REJOIN: the same seat and identity, a fresh pass, nothing counted against
			// the room's size or the server's seats.
			rejoined, err := s.recordJoin(fresh, owner, siteAccount, *seat, ask, nil, now)
			if err != nil {
				return callrules.JoinResult{}, out, seatRow{}, err
			}
			if _, err := s.beginRoomFunding(fresh, *current, now); err != nil {
				return refuseJoin(callrules.ReasonOf(err)), out, seatRow{}, err
			}
			// Already a reader, so normally nothing is written; this is what records a
			// Callkey whose reader write failed after its admission (transcript_readers.go).
			if err := s.recordTranscriptReader(fresh, *current, rejoined, now); err != nil {
				return callrules.JoinResult{}, out, seatRow{}, err
			}
			return callrules.JoinResult{Outcome: callrules.OutcomeAdmit}, out, rejoined, nil
		case seat.Status == seatWaiting:
			// A WAITING SEAT STAYS WAITING: it keeps its seat, its queue entry and its
			// place in line, and is answered exactly as its poll would answer it, so a
			// rejoin can neither skip the line nor lose a place the poll would keep.
			recorded, err := s.recordJoin(fresh, owner, siteAccount, *seat, ask, nil, now)
			if err != nil {
				return callrules.JoinResult{}, out, seatRow{}, err
			}
			result, after, err := s.answerWaiting(fresh, site, *current, server, policy, recorded, now, waitingAsk{
				ledger: ledgerTurn,
				passes: ask.roomCode != "" || current.private() && ctx.Value(agentCallContext{}) != nil,
				waited: ask.wait,
			})
			return result, out, after, err
		default:
			// A seat that left takes a counted join, on the same row.
			reentry = true
		}
	case seat != nil && seat.placed():
		other, err := s.store.roomByID(fresh, owner, siteAccount, seat.RoomID)
		if err != nil {
			return callrules.JoinResult{}, out, seatRow{}, err
		}
		if other != nil && other.open() {
			return refuseJoin(callrules.ReasonInAnotherCall), out, seatRow{}, fmt.Errorf("%w: the session is in another call", callrules.ErrConflict)
		}
	}

	// A NEW JOIN, decided against the room and the server's load.
	load, err := s.store.loadOn(fresh, server)
	if err != nil {
		return callrules.JoinResult{}, out, seatRow{}, err
	}
	remembered, err := s.recordAbandonedHost(fresh, *current, load, policy, now)
	if err != nil {
		return callrules.JoinResult{}, out, seatRow{}, err
	}
	*current = remembered
	ttls, err := s.queueLifetimes(fresh, site, policy, load)
	if err != nil {
		return callrules.JoinResult{}, out, seatRow{}, err
	}
	live, behindLocks, expired := load.queue(now, ttls)
	if err := s.expire(fresh, owner, siteAccount, current.ID, expired, now); err != nil {
		return callrules.JoinResult{}, out, seatRow{}, err
	}
	host := ask.asHost || (reentry && seat.Host)
	// A seat a host admitted passes the lock on its way back in as a host does
	// (seatRow.passesLock); it is not a host for anything else.
	passes := host || ask.roomCode != "" || current.private() && ctx.Value(agentCallContext{}) != nil || (reentry && seat.passesLock())
	arrives := arrival(now, live, behindLocks)
	entry := callrules.QueueEntry{ID: id.NewShortId(), Class: load.classFor(*current), EnqueuedAt: arrives, LastPollAt: arrives}
	position := placeInLine(live, entry)
	decision := callrules.DecideJoin(load.roomState(*current), callrules.JoinAsk{Kind: callrules.KindPerson, Host: passes}, policy, load.free()-position)
	if decision.Outcome == callrules.OutcomeRefuse {
		return refuseJoin(decision.Reason), out, seatRow{}, fmt.Errorf("%w: %s", callrules.ErrConflict, decision.Reason)
	}
	// NOBODY ENTERS A CALL WHOSE OPENER WAITS FOR CAPACITY (capacity_open.go): whoever the
	// call would let in -- a guest by link, a guest by a private room's code, an approved
	// agent, a host on another session -- waits with it, held out of the media server's
	// line, and comes in by its own poll once the opener is admitted.
	capacityHeld := current.CapacityWaiting && (decision.Outcome == callrules.OutcomeAdmit || decision.Outcome == callrules.OutcomeQueue)
	if capacityHeld {
		decision = callrules.Decision{Outcome: callrules.OutcomeQueue, Reason: capacityReason}
	}

	taken := seatRow{
		ID: id.NewShortId(), RoomID: current.ID, Kind: delegatedSeatKind(ctx),
		DisplayName: ask.name, Status: seatWaiting, Host: host, KeyID: held.keyHeld(), CredentialID: held.credentialHeld(),
		PrivateCodeGeneration: ask.codeGeneration, StillsOnly: ask.stillsOnly,
	}
	if taken.StillsOnly {
		taken.ToolCallAt = now
	}
	if reentry {
		taken.ID, taken.KeyID, taken.LetInAt = seat.ID, seat.KeyID, seat.LetInAt
	}
	// A connection refresh keeps the identity above. An actual new admission
	// always gets a new one: delayed provider cleanup and webhooks from the
	// previous admission must never target this connection, even across replicas.
	if taken.Identity, err = callrules.NewToken(s.random, identityBytes); err != nil {
		return callrules.JoinResult{}, out, seatRow{}, err
	}
	joinedAt := time.Time{}
	if decision.Outcome == callrules.OutcomeAdmit {
		taken.Status, joinedAt = seatAdmitted, persistedCallTime(now)
		taken.JoinedAt = joinedAt
	}

	// The session first: a session pointing at a seat that was never written is seated
	// nowhere, which the next join reads as free.
	out, refused, err := s.seatJoiner(fresh, site, held, ask, out, taken.ID, current.ID, now)
	if err != nil {
		return refused, out, seatRow{}, err
	}
	taken.KeyID = out.KeyID
	if reentry {
		fields := map[string]any{"status": taken.Status, "host": taken.Host, "identity": taken.Identity, "lastSeenAt": "", "absentSince": "", "privateCodeGeneration": taken.PrivateCodeGeneration, "stillsOnly": taken.StillsOnly, "toolCallAt": taken.ToolCallAt}
		if !joinedAt.IsZero() {
			fields["joinedAt"] = joinedAt
		}
		// A seat that left and comes back to wait begins waiting again now: a host's roster
		// says since when (host.go), and the first wait's time would be a stint ago.
		if taken.Status == seatWaiting {
			fields["waitingSince"] = now
		}
		if _, err := s.recordJoin(fresh, owner, siteAccount, *seat, ask, fields, now); err != nil {
			return callrules.JoinResult{}, out, seatRow{}, err
		}
	} else if err := s.store.createSeat(fresh, owner, siteAccount, newSeat{
		ID: taken.ID, SiteID: site.SiteID, RoomID: current.ID, Identity: taken.Identity, Kind: taken.Kind,
		DisplayName: taken.DisplayName, Status: taken.Status, Host: taken.Host, Confirm: ask.confirm, JoinedAt: joinedAt,
		KeyID: taken.KeyID, CredentialID: taken.CredentialID, PrivateCodeGeneration: taken.PrivateCodeGeneration, StillsOnly: taken.StillsOnly, ToolCallAt: taken.ToolCallAt,
	}, now); err != nil {
		return callrules.JoinResult{}, out, seatRow{}, err
	}
	switch decision.Outcome {
	case callrules.OutcomeQueue:
		if err := s.store.createQueueEntry(fresh, owner, siteAccount, newQueueEntry{
			ID: entry.ID, SiteID: site.SiteID, RoomID: current.ID, SeatID: taken.ID, KeyID: current.KeyID,
			Class: entry.Class, EnqueuedAt: entry.EnqueuedAt,
		}, now); err != nil {
			return callrules.JoinResult{}, out, seatRow{}, err
		}
		if capacityHeld {
			return openerWaitAnswer(load.capacityLine(behindLocks), current.ID, policy), out, taken, nil
		}
		return queued(decision.Reason, position, policy), out, taken, nil
	case callrules.OutcomeWait:
		return waited(decision.Reason, policy), out, taken, nil
	}
	funded, err := s.beginRoomFunding(fresh, *current, now)
	if err != nil {
		return refuseJoin(callrules.ReasonOf(err)), out, seatRow{}, err
	}
	*current = funded
	if taken.Host {
		if err := s.hostIsIn(fresh, owner, siteAccount, *current, taken, now); err != nil {
			return callrules.JoinResult{}, out, seatRow{}, err
		}
	}
	// THE ADMITTED SEAT'S CALLKEY READS THE TRANSCRIPT (design section 7), recorded after
	// the admission is written and under the same room gate; a failure fails the join and
	// the retry records it (transcript_readers.go).
	if err := s.recordTranscriptReader(fresh, *current, taken, now); err != nil {
		return callrules.JoinResult{}, out, seatRow{}, err
	}
	return callrules.JoinResult{Outcome: callrules.OutcomeAdmit}, out, taken, nil
}

// hostIsIn records on a room what a host seat's admission changes, in one write fenced on
// the version the caller holds. A room neither change applies to is not written.
//
// The record that its last host left (hostLeftAt) is cleared: a host is in the call again,
// so the countdown stops.
//
// A room that names no host seat takes this one. A room is created naming its opener only
// when the opener is a host, and a booked call's guest may open the room before the host
// arrives (host.go: the host is whoever joins with the host link). Until this was recorded,
// such a room named no host for the rest of the call, and the two readers of hostSeatId
// refused the person who booked it: they were not the call's default facilitator
// (workflowDesignatedFacilitator), so they could neither run the booking's skill nor
// control what is presented, and the room had no family guardian seat (familyRoomState).
// A room that already names a host seat keeps it, whether that seat opened the room or was
// handed the call (handOver): a second host seat is a cohost, and one facilitator is decided
// by the seat the room names. A host who comes back as a new seat while the named seat is
// gone therefore reclaims the role explicitly (reclaim_facilitator); this does not move it
// for them.
func (s *Service) hostIsIn(ctx context.Context, owner, siteAccount string, room roomRow, seat seatRow, now time.Time) error {
	fields := map[string]any{}
	if !room.HostLeftAt.IsZero() {
		fields["hostLeftAt"] = ""
	}
	if room.HostSeatID == "" {
		fields["hostSeatId"] = seat.ID
	}
	if len(fields) == 0 {
		return nil
	}
	return s.store.updateRoom(ctx, owner, siteAccount, room, fields, memql.VersionTimeAfter(room.Version, now))
}

// seatJoiner records on the joiner's session the seat a join gave them: a new session
// for a joiner who brought none, with an unclaimed guest key and the invitation's
// guest/host seat authority, or their existing session fenced on its read version.
// It answers the session the joiner now holds; a session another join moved at the same
// moment is a refusal, which it answers beside the error.
func (s *Service) seatJoiner(ctx context.Context, site callrules.SiteRef, held *sessionRow, ask joinAsk, out callrules.Session, seatID, roomID string, now time.Time) (callrules.Session, callrules.JoinResult, error) {
	owner := site.OwnerUserID
	siteAccount := site.AccountID
	if held == nil {
		token, err := callrules.NewToken(s.random, tokenBytes)
		if err != nil {
			return out, callrules.JoinResult{}, err
		}
		kind := callrules.SessionGuest
		if ask.asHost {
			// A host link grants authority in this call. Its unfunded guest key
			// starts nothing (Start) and books nothing (Schedule).
			kind = callrules.SessionHost
		}
		// A successful anonymous invitation gets a stable zero-balance key.
		// Its placeholder spelling is undisclosed and cannot unlock anything;
		// only this HttpOnly session can later claim it with a passkey.
		keyID := id.NewShortId()
		raw, _, err := callrules.NewKey(s.random)
		if err != nil {
			return out, callrules.JoinResult{}, err
		}
		if err := s.store.createKey(ctx, owner, siteAccount, newKey{ID: keyID, SiteID: site.SiteID, Digest: callrules.Digest(ask.pepper, raw[:]), Kind: "guest", IssuedAt: now}, now); err != nil {
			return out, callrules.JoinResult{}, err
		}
		created := newSession{
			ID: id.NewShortId(), KeyID: keyID, SiteID: site.SiteID, TokenDigest: callrules.Digest(ask.pepper, []byte(token)),
			Kind: kind, SeatID: seatID, RoomID: roomID, ExpiresAt: now.Add(callrules.SessionLifetime),
		}
		if err := s.store.createSession(ctx, owner, siteAccount, created, now); err != nil {
			return out, callrules.JoinResult{}, err
		}
		return callrules.Session{Token: token, Kind: kind, KeyID: keyID, SeatID: seatID, RoomID: roomID, ExpiresAt: created.ExpiresAt, Site: site}, callrules.JoinResult{}, nil
	}
	// Written even when the seat is the session's own (a re-entry): the write is what
	// makes two joins moving one session at once meet on its version, under whichever
	// two room gates they hold.
	if err := s.store.seatSession(ctx, owner, siteAccount, held, seatID, roomID, memql.VersionTimeAfter(held.Version, now)); err != nil {
		if errors.Is(err, memql.ErrRowVersionChanged) {
			return out, refuseJoin(callrules.ReasonInAnotherCall), s.movedSession(err)
		}
		return out, callrules.JoinResult{}, err
	}
	// Rebuild from persisted authority: instant Start supplies an empty out, while
	// joins may carry an earlier snapshot. Both must keep the held key identity.
	out = held.stateOf(ask.token, site)
	out.SeatID, out.RoomID = seatID, roomID
	return out, callrules.JoinResult{}, nil
}

// recordJoin writes what a join confirmed onto a seat it keeps -- the name, the three
// confirmations and the transcript notice version, the host flag when the host link was
// presented -- together with any fields the caller sets, and only when something changed,
// so a rejoin with nothing new writes nothing. It answers the seat as written.
func (s *Service) recordJoin(ctx context.Context, owner, siteAccount string, seat seatRow, ask joinAsk, fields map[string]any, now time.Time) (seatRow, error) {
	if fields == nil {
		fields = map[string]any{}
	}
	// Preserve the approved purpose throughout one admission. A deliberate new
	// entry captures the newly approved purpose; token refresh does not rewrite it.
	if _, reentry := fields["joinedAt"]; reentry && seat.Kind == string(callrules.KindAgent) {
		if data := agentPresentation(ctx); data != "" {
			fields["agentData"], seat.AgentData = data, data
		}
	}
	if seat.DisplayName != ask.name {
		fields["displayName"], seat.DisplayName = ask.name, ask.name
	}
	if seat.ConfirmAdult != ask.confirm.Adult || seat.ConfirmNoMinors != ask.confirm.NoMinors || seat.Participation != ask.confirm.Participation || seat.AuthorityAccepted != ask.confirm.AuthorityAccepted || seat.TermsVersion != ask.confirm.Terms {
		fields["confirmAdult"], fields["confirmNoMinors"], fields["termsVersion"] = ask.confirm.Adult, ask.confirm.NoMinors, ask.confirm.Terms
		fields["participation"], fields["authorityAccepted"] = ask.confirm.Participation, ask.confirm.AuthorityAccepted
		seat.ConfirmAdult, seat.ConfirmNoMinors, seat.TermsVersion = ask.confirm.Adult, ask.confirm.NoMinors, ask.confirm.Terms
		seat.Participation, seat.AuthorityAccepted = ask.confirm.Participation, ask.confirm.AuthorityAccepted
	}
	// The transcript notice version is recorded as the terms version is (design
	// 2026-11-29-transcripts section 2): what this join carried, written when it changed.
	// The join's gate emptied it where the call was not being transcribed, so a rejoin
	// after a host's stop clears an earlier agreement rather than keeping it as current.
	if seat.TranscriptNotice != ask.confirm.Transcript {
		fields["transcriptNotice"], seat.TranscriptNotice = ask.confirm.Transcript, ask.confirm.Transcript
	}
	if ask.asHost && !seat.Host {
		fields["host"], seat.Host = true, true
	}
	if status, ok := fields["status"].(string); ok {
		seat.Status = status
	}
	if identity, ok := fields["identity"].(string); ok {
		seat.Identity = identity
	}
	if joinedAt, ok := fields["joinedAt"].(time.Time); ok {
		seat.JoinedAt = persistedCallTime(joinedAt)
	}
	if host, ok := fields["host"].(bool); ok {
		seat.Host = host
	}
	if len(fields) == 0 {
		return seat, nil
	}
	version := memql.VersionTimeAfter(seat.Version, now)
	if err := s.store.updateSeat(ctx, owner, siteAccount, seat, fields, version); err != nil {
		return seatRow{}, err
	}
	// The seat as written, at the version written: a second write to it in the same
	// decision (a waiter's admission) is fenced on this one.
	seat.Version = version
	return seat, nil
}

// ---------------------------------------------------------------------------
// queue
// ---------------------------------------------------------------------------

// Queue is a waiting seat's poll. A seat whose turn has come -- its place in the media
// server's line inside the free seats, and nothing about its call refusing it -- is
// admitted with a pass; one that is still waiting is told its place and when to ask
// again. A seat already admitted is handed a fresh pass, which is how a waiter whose
// promotion reply was lost gets in, and a seat the host let in gets its pass.
func (s *Service) Queue(ctx context.Context, sess callrules.Session) (result callrules.JoinResult, resultErr error) {
	defer func() {
		if resultErr == nil && result.Outcome == callrules.OutcomeAdmit {
			s.observeSessionHistory(ctx, sess)
		}
	}()
	site, err := checkSite(sess.Site)
	if err != nil {
		return callrules.JoinResult{}, fmt.Errorf("%w: %v", callrules.ErrNoSession, err)
	}
	row, _, err := s.session(ctx, site, sess.Token, s.now())
	if err != nil {
		return callrules.JoinResult{}, err
	}
	seat, room, err := s.seatAndRoom(ctx, site.OwnerUserID, site.AccountID, row)
	if err != nil {
		return callrules.JoinResult{}, err
	}
	if seat == nil || room == nil {
		return callrules.JoinResult{}, fmt.Errorf("%w: the session is waiting for no call", callrules.ErrNotFound)
	}
	if !room.open() {
		return refuseJoin("call_ended"), fmt.Errorf("%w: the call has ended", callrules.ErrEnded)
	}
	policy, err := s.store.PolicyFor(ctx, site.OwnerUserID, site.AccountID, site.SiteID)
	if err != nil {
		return callrules.JoinResult{}, err
	}
	// Before the gates, for Join's reason.
	server, err := s.store.MediaServerByID(ctx, room.MediaServerID)
	if err != nil {
		return callrules.JoinResult{}, err
	}
	if server == nil {
		return callrules.JoinResult{}, fmt.Errorf("calls: the media server of call %s is gone", room.ID)
	}
	credential, err := s.credential(ctx, *server)
	if err != nil {
		return callrules.JoinResult{}, err
	}
	// The opener of a call waiting for capacity takes its ledger turn on this poll
	// (answerWaiting); read before the gates, for joinGated's reason. A wait it is answered
	// carries the next times its whole call fits, read once the gates are released
	// (capacity_open.go waitAlternatives).
	ledger := room.CapacityWaiting && seat.ID == room.HostSeatID
	var wait capacityWait
	result, after, err := s.pollGated(ctx, site, *room, *server, policy, seat.ID, ledger, &wait)
	if err == nil && wait.offer != nil {
		result.Alternatives = s.waitAlternatives(ctx, &wait)
	}
	if err != nil || result.Outcome != callrules.OutcomeAdmit {
		return result, err
	}
	if err := s.ensureMediaRoom(ctx, *server, credential, *room, policy); err != nil {
		return callrules.JoinResult{}, err
	}
	return s.admittedWithFunding(ctx, site.OwnerUserID, site.AccountID, *server, credential, room.ID, after, policy)
}

// pollGated is a poll's decision and its writes, under the room's and the server's
// gates. It answers as joinGated does: an admission without a pass, and the seat.
//
// ledger is true for the poll of a call's opener while the call waits for capacity: the
// poll then holds the opening decision's gates as well (capacityGates: the payer's account
// and key gates and commerceGlobalGate) in the SAME s.gates call, so its ledger turn
// (capacity_open.go capacityTurn) decides under the set every other ledger decision holds,
// and takes them in the one global order. wait receives the opener's wait when that is the
// answer (answerWaiting), for the caller to add its alternatives after the gates.
func (s *Service) pollGated(ctx context.Context, site callrules.SiteRef, room roomRow, server MediaServer, policy callrules.Policy, seatID string, ledger bool, wait *capacityWait) (callrules.JoinResult, seatRow, error) {
	gateKeys := fundingAdmissionGates(room)
	if ledger {
		gateKeys = uniqueGates(append(gateKeys, capacityGates(room)...)...)
	}
	release, err := s.gates(ctx, gateKeys...)
	if err != nil {
		return callrules.JoinResult{}, seatRow{}, err
	}
	defer release()
	fresh := memql.ContextWithFreshRead(ctx)
	owner := site.OwnerUserID
	siteAccount := site.AccountID
	now := s.now()
	current, err := s.store.roomByID(fresh, owner, siteAccount, room.ID)
	if err != nil {
		return callrules.JoinResult{}, seatRow{}, err
	}
	if current == nil {
		return callrules.JoinResult{}, seatRow{}, fmt.Errorf("%w: the call is gone", callrules.ErrNotFound)
	}
	if !current.open() {
		return refuseJoin("call_ended"), seatRow{}, fmt.Errorf("%w: the call has ended", callrules.ErrEnded)
	}
	if _, err := s.departureDeadline(fresh, *current, now); err != nil {
		return refuseJoin(callrules.ReasonOf(err)), seatRow{}, err
	}
	if err := fundingRoomAllowed(*current, now); err != nil {
		return refuseJoin(callrules.ReasonOf(err)), seatRow{}, err
	}
	policy = fundedPolicy(policy, current.roomFunding)
	seat, err := s.store.seatByID(fresh, owner, siteAccount, seatID)
	if err != nil {
		return callrules.JoinResult{}, seatRow{}, err
	}
	if seat != nil {
		if err := s.delegatedEffectAllowed(fresh, site, seat.KeyID); err != nil {
			return refuseJoin(callrules.ReasonOf(err)), seatRow{}, err
		}
	}
	switch {
	case seat == nil:
		return callrules.JoinResult{}, seatRow{}, fmt.Errorf("%w: the seat is gone", callrules.ErrNotFound)
	case seat.Status == seatRemoved:
		return refuseJoin(callrules.ReasonRemoved), seatRow{}, fmt.Errorf("%w: the host removed this seat", callrules.ErrForbidden)
	case seat.occupying():
		if _, err := s.beginRoomFunding(fresh, *current, now); err != nil {
			return refuseJoin(callrules.ReasonOf(err)), seatRow{}, err
		}
		// A fresh pass for a seat already admitted. Normally its Callkey is a reader and
		// nothing is written; this records one whose reader write failed, which is how a
		// start's replay (configuredStartAnswer, a poll) heals it (transcript_readers.go).
		if err := s.recordTranscriptReader(fresh, *current, *seat, now); err != nil {
			return callrules.JoinResult{}, seatRow{}, err
		}
		return callrules.JoinResult{Outcome: callrules.OutcomeAdmit}, *seat, nil
	case seat.Status != seatWaiting:
		return callrules.JoinResult{}, seatRow{}, fmt.Errorf("%w: the seat has left the call", callrules.ErrNotFound)
	}
	// An approved agent polls by joining again (joinGated); a poll that is an agent's is its
	// re-join's twin and passes a private call's lock as that join does.
	return s.answerWaiting(fresh, site, *current, server, policy, *seat, now, waitingAsk{
		ledger: ledger,
		passes: current.private() && ctx.Value(agentCallContext{}) != nil,
		waited: wait,
	})
}

// answerWaiting decides a waiting seat's turn and writes what came of it. The caller
// holds the room's and the server's gates and read the room and the seat fresh under
// them; the server's load is read here, under the same gates.
//
// A seat whose queue entry is still waiting -- in line, or held behind its call's lock
// (serverLoad.queue) -- keeps it: it asks with its own place in line, and its poll keeps
// the entry alive, so a waiter held through a lock is back in its place when the lock
// lifts. One without -- it waited behind a lock from the start, or its entry outlived
// its lifetime -- asks as a newcomer at the back of the line, in the class its call's
// state gives it now (serverLoad.classFor), as any new ask does. A seat a host admitted
// (host.go) passes the lock and is decided exactly so: admitted when the server has a
// seat for it after the line ahead, queued otherwise; its admission never handed out a
// pass, so this poll's reply is the only one that carries it.
//
// A CALL WHOSE OPENER WAITS FOR CAPACITY (capacity_open.go) answers first from the
// capacity line. The opener's own poll, made under the opening decision's gates
// (ask.ledger), takes its ledger turn: admitted only when the ledger fits and this load
// has a media seat for it (seatsOpener), the call's hold and its room are written and the
// seat is decided against the media server as any waiter is; not, it is told what is
// short, its place and when to ask again, and its wait goes to ask.waited for its
// alternatives. Every other waiter of the call is told the call's place in the line and to
// ask again in 30 seconds or half its place's lifetime (openerWaitAnswer), and keeps its
// own place.
func (s *Service) answerWaiting(ctx context.Context, site callrules.SiteRef, room roomRow, server MediaServer, policy callrules.Policy, seat seatRow, now time.Time, ask waitingAsk) (callrules.JoinResult, seatRow, error) {
	owner := site.OwnerUserID
	siteAccount := site.AccountID
	load, err := s.store.loadOn(ctx, server)
	if err != nil {
		return callrules.JoinResult{}, seatRow{}, err
	}
	room, err = s.recordAbandonedHost(ctx, room, load, policy, now)
	if err != nil {
		return callrules.JoinResult{}, seatRow{}, err
	}
	ttls, err := s.queueLifetimes(ctx, site, policy, load)
	if err != nil {
		return callrules.JoinResult{}, seatRow{}, err
	}
	live, held, expired := load.queue(now, ttls)
	if err := s.expire(ctx, owner, siteAccount, room.ID, expired, now); err != nil {
		return callrules.JoinResult{}, seatRow{}, err
	}
	var capacityAnswer *callrules.JoinResult
	var openerWait *capacityWait
	if room.CapacityWaiting {
		line := load.capacityLine(held)
		if ask.ledger && seat.ID == room.HostSeatID {
			// The media server is asked from this load, under its gate, before the ledger
			// turn may write anything (capacityTurn, Ruling 28).
			seatable := load.seatsOpener(room, seat, policy, ttls, now)
			admitted, wait, err := s.capacityTurn(ctx, site, room, policy, load, line, seatable, now)
			if err != nil {
				return refuseJoin(callrules.ReasonOf(err)), seatRow{}, err
			}
			if wait != nil {
				answer := wait.answer()
				capacityAnswer, openerWait = &answer, wait
			} else {
				// ADMITTED: the call's entries are back in the server's line at their own
				// arrivals, each with the lifetime it had while the call waited, for this
				// poll (admittedLifetimes); the ones that lapsed were marked above.
				room = admitted
				load.rooms[room.ID] = room
				live, held, _ = load.queue(now, admittedLifetimes(ttls, room.ID))
			}
		} else {
			answer := openerWaitAnswer(line, room.ID, policy)
			capacityAnswer = &answer
		}
	}
	// A held entry is placed by its own arrival among those in line: the place it takes
	// back when the lock lifts. While the lock holds, DecideJoin answers it "locked".
	entry, stored, kept, position := load.placeOf(room, seat.ID, live, held, now)
	// A host seat, and a seat a host admitted, pass the lock (seatRow.passesLock); so does a
	// waiter whose request passes it as a new join of its kind would (ask.passes), and a
	// waiter that came in by a private room's code that still opens the visit
	// (codeGuestPassesLock), whose join was let through the lock for that code.
	passes := seat.passesLock() || ask.passes
	if !passes {
		if passes, err = s.codeGuestPassesLock(ctx, room, seat, load, policy, now); err != nil {
			return callrules.JoinResult{}, seatRow{}, err
		}
	}
	decision := callrules.DecideJoin(load.roomState(room), callrules.JoinAsk{Kind: fundedSeatKind(room, callrules.SeatKind(seat.Kind)), Host: passes}, policy, load.free()-position)
	// While its opener waits for capacity, a waiter the call would let in is held with it.
	if capacityAnswer != nil && (decision.Outcome == callrules.OutcomeAdmit || decision.Outcome == callrules.OutcomeQueue) {
		decision = callrules.Decision{Outcome: callrules.OutcomeQueue, Reason: capacityReason}
	}

	switch decision.Outcome {
	case callrules.OutcomeAdmit:
		// THE READER BOUND IS ASKED BEFORE THE ADMISSION IS WRITTEN (final engine review M2),
		// as joinGated asks it before a join writes anything (transcriptJoinAllowed): a waiter
		// whose Callkey, or agent grant, would be one reader too many is refused
		// transcript_reader_limit and its seat stays waiting, with nothing of its admission
		// written; its place in line, if it holds one, is not refreshed and lapses as any
		// unpolled place does, and every later poll asks again. Admitted first, the seat was
		// stored admitted with no pass, recordTranscriptReader refused it after the write,
		// and every later poll refused it again from the branch for an admitted seat.
		if err := s.transcriptReaderAllowed(ctx, room, seat); err != nil {
			return refuseJoin(callrules.ReasonOf(err)), seatRow{}, err
		}
		admittedSeat := seat
		admittedSeat.Status, admittedSeat.JoinedAt = seatAdmitted, persistedCallTime(now)
		if err := s.store.updateSeat(ctx, owner, siteAccount, seat, map[string]any{"status": seatAdmitted, "joinedAt": now}, memql.VersionTimeAfter(seat.Version, now)); err != nil {
			return callrules.JoinResult{}, seatRow{}, err
		}
		if kept {
			if err := s.store.updateQueueEntry(ctx, owner, siteAccount, *stored, entryAdmitted, time.Time{}, memql.VersionTimeAfter(stored.Version, now)); err != nil {
				return callrules.JoinResult{}, seatRow{}, err
			}
		}
		room, err = s.beginRoomFunding(ctx, room, now)
		if err != nil {
			return refuseJoin(callrules.ReasonOf(err)), seatRow{}, err
		}
		if seat.Host {
			// A host is in the call: the countdown stops (joinGated's note), and a room
			// that named no host seat takes this one (hostIsIn).
			if err := s.hostIsIn(ctx, owner, siteAccount, room, admittedSeat, now); err != nil {
				return callrules.JoinResult{}, seatRow{}, err
			}
		}
		// A waiter's own poll is its admission: its Callkey reads the transcript from now
		// on (design section 7), never while it only waited in the lobby.
		if err := s.recordTranscriptReader(ctx, room, admittedSeat, now); err != nil {
			return callrules.JoinResult{}, seatRow{}, err
		}
		return callrules.JoinResult{Outcome: callrules.OutcomeAdmit}, admittedSeat, nil
	case callrules.OutcomeQueue, callrules.OutcomeWait:
		if kept {
			if err := s.refreshPoll(ctx, owner, siteAccount, *stored, policy, now); err != nil {
				return callrules.JoinResult{}, seatRow{}, err
			}
		} else if decision.Outcome == callrules.OutcomeQueue {
			// A lock-waiter let through into a full server, or a waiter back after its
			// entry expired: the back of the line.
			if err := s.store.createQueueEntry(ctx, owner, siteAccount, newQueueEntry{
				ID: entry.ID, SiteID: site.SiteID, RoomID: room.ID, SeatID: seat.ID, KeyID: room.KeyID,
				Class: entry.Class, EnqueuedAt: entry.EnqueuedAt,
			}, now); err != nil {
				return callrules.JoinResult{}, seatRow{}, err
			}
		}
		if decision.Outcome == callrules.OutcomeWait {
			return waited(decision.Reason, policy), seat, nil
		}
		if capacityAnswer != nil {
			// The opener's own wait goes to the caller, which adds its alternatives once the
			// gates are released (waitAlternatives); nobody else's answer carries any.
			if openerWait != nil && ask.waited != nil {
				*ask.waited = *openerWait
			}
			return *capacityAnswer, seat, nil
		}
		return queued(decision.Reason, position, policy), seat, nil
	}
	// The call can no longer take this seat (it filled while they waited): the seat
	// leaves, and its place in line goes to whoever is next.
	if err := s.store.updateSeat(ctx, owner, siteAccount, seat, map[string]any{"status": seatLeft, "leftAt": now}, memql.VersionTimeAfter(seat.Version, now)); err != nil {
		return callrules.JoinResult{}, seatRow{}, err
	}
	if kept {
		if err := s.store.updateQueueEntry(ctx, owner, siteAccount, *stored, entryExpired, time.Time{}, memql.VersionTimeAfter(stored.Version, now)); err != nil {
			return callrules.JoinResult{}, seatRow{}, err
		}
	}
	return refuseJoin(decision.Reason), seatRow{}, fmt.Errorf("%w: %s", callrules.ErrConflict, decision.Reason)
}

// refreshPoll records a waiter's poll on its entry -- at most once a minute, and twice
// within the entry's lifetime when the lifetime is shorter than two minutes -- so a
// waiter polling every few seconds writes one row version a minute rather than twenty,
// and an entry is never left to expire under a waiter who is still polling.
func (s *Service) refreshPoll(ctx context.Context, owner, siteAccount string, entry queueEntryRow, policy callrules.Policy, now time.Time) error {
	every := min(time.Minute, policy.QueueEntryTTL/2)
	seen := entry.LastPollAt
	if seen.IsZero() {
		seen = entry.EnqueuedAt
	}
	if now.Sub(seen) < every {
		return nil
	}
	return s.store.updateQueueEntry(ctx, owner, siteAccount, entry, "", now, memql.VersionTimeAfter(entry.Version, now))
}

// expire marks a call's queue entries that have outlived their lifetime. Only the call
// whose gate is held: another call's entries are left to a request of that call, and
// counted by nobody meanwhile (serverLoad.queue).
func (s *Service) expire(ctx context.Context, owner, siteAccount, roomID string, expired []queueEntryRow, now time.Time) error {
	for _, entry := range expired {
		if entry.RoomID != roomID {
			continue
		}
		if err := s.store.updateQueueEntry(ctx, owner, siteAccount, entry, entryExpired, time.Time{}, memql.VersionTimeAfter(entry.Version, now)); err != nil {
			return err
		}
	}
	return nil
}

// queueLifetimes is how long each waiting entry on a server lives without a poll: its
// OWN deployable's QueueEntryTTL, read once per deployable, since every call on the
// server shares the one queue and each deployable sets its own limits.
func (s *Service) queueLifetimes(ctx context.Context, site callrules.SiteRef, policy callrules.Policy, load serverLoad) (func(roomRow) time.Duration, error) {
	bySite := map[string]time.Duration{site.SiteID: policy.QueueEntryTTL}
	for _, entry := range load.entries {
		room := load.rooms[entry.RoomID]
		if !entry.waiting() || room.SiteID == "" {
			continue
		}
		if _, known := bySite[room.SiteID]; known {
			continue
		}
		theirs, err := s.store.PolicyFor(ctx, room.OwnerUserID, room.AccountID, room.SiteID)
		if err != nil {
			return nil, err
		}
		bySite[room.SiteID] = theirs.QueueEntryTTL
	}
	return func(room roomRow) time.Duration {
		ttl, ok := bySite[room.SiteID]
		if !ok {
			ttl = callrules.DefaultPolicy().QueueEntryTTL
		}
		// A call waiting for capacity tells its opener to ask again in 30 seconds or more,
		// and its other waiters in no more than that, so its entries live long enough to
		// keep their places (queueEntryLifetime).
		return queueEntryLifetime(room, ttl)
	}, nil
}

func entryID(entry *queueEntryRow) string {
	if entry == nil {
		return ""
	}
	return entry.ID
}

// ---------------------------------------------------------------------------
// leave
// ---------------------------------------------------------------------------

// Leave takes a session's seat out of its call: the seat is left and its queue entry,
// if it was waiting, expired. It frees the seat and promotes nobody, since only a
// waiter's own poll can carry its pass. A seat that held a media server's seat has its
// identity disconnected, so a client that left without hanging up does not stay in the
// call on a seat the server counts as free. Leaving a seat that is gone already, or
// with a session seated nowhere, is not an error: the state asked for holds.
//
// THE LAST PERSON LEAVING ENDS THE CALL: when nobody is left in it and nobody waits to
// come in, it ends at once, empty, its booking with it (host.go endRows), and its media
// room is deleted -- a booked call only after its booked end, since before that an emptied
// booked call waits for its host (host.go endsEmpty). Otherwise, when the seat was the last
// host seat in the call, the room records when the host left (hostLeftAt), and the
// host-left countdown reconciliation applies runs from then -- a booked call's from its
// booked start when that is later (host.go's file note).
//
// THIS ROUTE IS THE HANG-UP, and the only thing that closes a seat at once. A media
// server's participant_left is not a leave: a page refreshed and a tab closed disconnect
// as a hang-up does, so a disconnect only records the seat's last sign of life, and
// reconciliation closes the seat if it stays gone (events.go).
func (s *Service) Leave(ctx context.Context, sess callrules.Session) error {
	site, err := checkSite(sess.Site)
	if err != nil {
		return fmt.Errorf("%w: %v", callrules.ErrNoSession, err)
	}
	row, _, err := s.session(ctx, site, sess.Token, s.now())
	if err != nil {
		return err
	}
	seat, room, err := s.seatAndRoom(ctx, site.OwnerUserID, site.AccountID, row)
	if err != nil || seat == nil || room == nil {
		return err
	}
	if familyRoom(*room) && seat.KeyID == room.KeyID && seat.Host {
		return s.closeFamily(ctx, *room, "family_guardian_left")
	}
	s.checkpointUsage(ctx, *room)
	left, ended, err := s.leaveGated(ctx, site.OwnerUserID, site.AccountID, *room, seat.ID)
	if err != nil || left == nil {
		return err
	}
	s.finishLeave(ctx, *room, *left, ended)
	return nil
}

func (s *Service) finishLeave(ctx context.Context, room roomRow, left seatRow, ended bool) {
	// After the gates: a media server slow to answer must not hold up the server's
	// admissions. Best effort, and logged by the room and seat only.
	if left.occupying() {
		if err := s.disconnect(ctx, room, left.Identity); err != nil {
			s.logger.Warn("calls: a seat left but its media identity could not be disconnected", "component", pluginName,
				"room", room.ID, "seat", left.ID, "reason", failureReason(err))
		}
	}
	// Nobody is in an empty call by the rows' account, so its media room is cleared up
	// rather than ended: best effort, as a media server closes an empty room itself.
	if ended {
		if err := s.deleteMediaRoom(ctx, room); err != nil {
			s.logger.Warn("calls: a call ended empty but its media room could not be deleted", "component", pluginName,
				"room", room.ID, "reason", failureReason(err))
		}
	}
}

// leaveGated writes a seat's leaving under its call's gates (host.go endGates, since the
// leave may end the call), and answers the seat as it was, or nil when it had left
// already, and whether the call ended with it.
func (s *Service) leaveGated(ctx context.Context, owner, siteAccount string, room roomRow, seatID string) (*seatRow, bool, error) {
	return s.leaveGatedOptions(ctx, owner, siteAccount, room, seatID, nil)
}

func (s *Service) leaveGatedOptions(ctx context.Context, owner, siteAccount string, room roomRow, seatID string, departure *departureWrite) (*seatRow, bool, error) {
	release, err := s.gates(ctx, endGates(room)...)
	if err != nil {
		return nil, false, err
	}
	defer release()
	fresh := memql.ContextWithFreshRead(ctx)
	now := s.now()
	seat, err := s.store.seatByID(fresh, owner, siteAccount, seatID)
	if err != nil || seat == nil {
		return nil, false, err
	}
	current, err := s.store.roomByID(fresh, owner, siteAccount, room.ID)
	if err != nil || current == nil {
		return nil, false, err
	}
	fields := map[string]any{}
	replay := false
	if departure != nil {
		fields, replay, err = s.departureFields(fresh, *current, *seat, *departure, now)
		if err != nil {
			return nil, false, err
		}
		// A replay must not start cleanup for an already-visible re-entry.
		// Original cleanup targets the previous admission's media identity.
		if replay && (seat.placed() || !current.open()) {
			return nil, false, nil
		}
	} else if !seat.placed() {
		return nil, false, nil
	}
	if !replay {
		leftAt := now
		if departure != nil {
			leftAt = memql.VersionTimeAfter(seat.LeftAt, now)
		}
		fields["status"], fields["leftAt"], fields["absentSince"] = seatLeft, leftAt, "" // An explicit leave ends any pending facilitator timer authority.
		if err := s.store.updateSeat(fresh, owner, siteAccount, *seat, fields, memql.VersionTimeAfter(seat.Version, now)); err != nil {
			return nil, false, err
		}
	}
	if seat.Status == seatWaiting {
		if err := s.giveUpPlace(fresh, owner, siteAccount, room.ID, seat.ID, now); err != nil {
			return nil, false, err
		}
	}
	if !current.open() {
		return seat, false, nil
	}
	// A replay resumes any interrupted empty-room settlement or media cleanup.
	if replay {
		seat.Status = seatAdmitted
	}
	// The call as the leave left it: the seat just written is out of it.
	v, err := s.viewRoom(fresh, *current)
	if err != nil {
		return seat, false, err
	}
	// A PRIVATE CALL IS OPEN ONLY WHILE ITS OWNER IS IN IT (private_visit.go's file note):
	// when the seat that just left was the last owner seat, the call ends here, at once,
	// owner_left. No countdown is stamped, nobody takes it over, and a camera's seat
	// still in it does not keep it open, which the empty rule below would let it do. The
	// rows are written under these gates and the media room is deleted after them
	// (finishLeave), as an empty call's is: the person hanging up is not made to wait for
	// a media server, and a source lease the deletion misses is revoked by the next
	// resource pass, which stops every lease of an ended call.
	if current.private() {
		if v.privateOwnerPresent(now) {
			return seat, false, nil
		}
		continues, err := s.privateWatchContinues(fresh, *current, now)
		if err != nil {
			return seat, false, err
		}
		if continues {
			if err := s.revokePrivateCodeGuests(fresh, *current, now); err != nil {
				return seat, false, err
			}
			return seat, false, nil
		}
		if err := s.endRows(fresh, v, callrules.EndReasonOwnerLeft, now); err != nil {
			return seat, false, err
		}
		return seat, true, nil
	}
	ends, err := s.endsEmpty(fresh, v, now)
	if err != nil {
		return seat, false, err
	}
	if ends {
		if err := s.endRows(fresh, v, callrules.EndReasonEmpty, now); err != nil {
			return seat, false, err
		}
		return seat, true, nil
	}
	// An ad hoc host abandoning the queue starts the same grace as a host leaving
	// media, once no other host is still in line. A later requeue must not restart it.
	if seat.Host && !v.hostPresent() && current.HostLeftAt.IsZero() &&
		(seat.occupying() || (current.ScheduledCallID == "" && !v.hostComing(now))) {
		if err := s.store.updateRoom(fresh, owner, siteAccount, *current, map[string]any{"hostLeftAt": now}, memql.VersionTimeAfter(current.Version, now)); err != nil {
			return seat, false, err
		}
	}
	return seat, false, nil
}

// disconnect asks a call's media server to drop one identity from its media room.
func (s *Service) disconnect(ctx context.Context, room roomRow, identity string) error {
	backend, err := s.backendFor(ctx, room)
	if err != nil || backend == nil {
		return err
	}
	return backend.RemoveParticipant(ctx, room.MediaRoom, identity)
}

// ---------------------------------------------------------------------------
// shared by the acts
// ---------------------------------------------------------------------------

// seatAndRoom is a session's seat and that seat's call, or nils for a session seated
// nowhere or a seat or call that is gone.
func (s *Service) seatAndRoom(ctx context.Context, owner, siteAccount string, row *sessionRow) (*seatRow, *roomRow, error) {
	if row.SeatID == "" {
		return nil, nil, nil
	}
	seat, err := s.store.seatByID(ctx, owner, siteAccount, row.SeatID)
	if err != nil || seat == nil {
		return nil, nil, err
	}
	room, err := s.store.roomByID(ctx, owner, siteAccount, seat.RoomID)
	if err != nil || room == nil {
		return nil, nil, err
	}
	return seat, room, nil
}

// seatedElsewhere reports whether a session holds a seat, in a call other than roomID,
// that is still in its call or waiting to be, in a call still open: one browser is in
// one call at a time.
func (s *Service) seatedElsewhere(ctx context.Context, owner, siteAccount string, row *sessionRow, roomID string) (bool, error) {
	if row.SeatID == "" {
		return false, nil
	}
	seat, err := s.store.seatByID(ctx, owner, siteAccount, row.SeatID)
	if err != nil || seat == nil || seat.RoomID == roomID || !seat.placed() {
		return false, err
	}
	other, err := s.store.roomByID(ctx, owner, siteAccount, seat.RoomID)
	if err != nil || other == nil {
		return false, err
	}
	return other.open(), nil
}

// movedSession is the answer to a session whose version changed under a join that held
// its call's gates: another join, under another call's gates, seated it at the same
// moment.
func (s *Service) movedSession(err error) error {
	return fmt.Errorf("%w: the session was seated in another call at the same moment: %w", callrules.ErrConflict, err)
}

// gates takes one decision's complete write-gate set in canonical lexicographic order,
// within the calls share of the process's gate pool. Copy before sorting: callers may
// retain their input for later authority-set comparisons or another operation.
//
// A BOUNDED SHARE OF THE POOL. The gate pool is the process's, every
// write gate of every feature takes its connection there (component/database gate_pool.go:
// four per process), and a gate holds its connection from the moment it asks for its
// locks, waiting included. Calls decisions serialize on a few locks -- every join, poll and
// leave of one media server's calls on calls.server.<id>, across both replicas -- so a
// burst of them waiting behind one lock would hold the whole pool, and every other
// feature's write gate in the process (an artifact upload, a campaign link) would wait
// out its six seconds and answer busy. So at most callsGateShare calls decisions hold a
// gate connection at once, and the rest wait HERE, in the process, for a slot, rather
// than in the pool.
//
// THE WAIT IS THE GATE'S OWN, SHARED. A decision waits callsGateWait in all, a slot first
// and then its locks with what is left, so it waits no longer than a gate alone would; one
// that finds no slot in time answers memql.ErrWriteGateBusy, exactly as a gate that could
// not be taken answers: nothing attempted, try again. The slot is given back with the
// gates. COST: under a burst, calls decisions queue a little longer in the process; the
// share is per pool and at most half of a pool of two or more (gateSlotsFor).
func (s *Service) gates(ctx context.Context, keys ...string) (func(), error) {
	keys = append([]string(nil), keys...)
	sort.Strings(keys)
	pool, err := memql.ResolveWriteGatePool(s.gateDB, "calls: a call's admission", "the calls plug-in takes it from PluginContext.GateDB")
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(callsGateWait)
	if callerDeadline, ok := ctx.Deadline(); ok && callerDeadline.Before(deadline) {
		deadline = callerDeadline
	}
	wait, cancel := context.WithDeadline(ctx, deadline)
	defer cancel()
	slots := gateSlotsFor(pool)
	select {
	case slots <- struct{}{}:
	case <-wait.Done():
		return nil, fmt.Errorf("%w: calls decisions hold their share of this process's write gates (%d), and none was given back in time: %w",
			memql.ErrWriteGateBusy, cap(slots), wait.Err())
	}
	left := time.Until(deadline)
	if left <= 0 {
		<-slots
		return nil, fmt.Errorf("%w: the wait for a calls write gate ran out: %w", memql.ErrWriteGateBusy, context.DeadlineExceeded)
	}
	release, err := memql.AcquireWriteGatesWithin(ctx, pool, left, keys...)
	if err != nil {
		<-slots
		return nil, err
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			release()
			<-slots
		})
	}, nil
}

// callsGateShare is how many of one process's write-gate connections calls decisions may
// hold at once: two of the bff's four (database.DefaultGatePoolSize).
const callsGateShare = 2

// callsGateWait is how long a calls decision waits, in all, for a slot of the share and
// then for its gates: the six seconds a write gate waits by default (component/memql
// write_gate.go writeGateWait).
const callsGateWait = 6 * time.Second

// callsGateSlots is each gate pool's calls share: one counting channel per pool.
var callsGateSlots sync.Map // *sql.DB -> chan struct{}

// gateSlotsFor is the calls share of one gate pool, made the first time the pool is seen:
// callsGateShare slots, and at most half the pool, so a pool configured smaller than the
// bff's keeps a connection for everything else. A pool of one connection
// (MEMQL_DB_GATE_POOL_SIZE=1) gets one slot: holding its only connection back from calls
// would refuse every call, so there calls take their turn on it with everything else.
func gateSlotsFor(pool *sql.DB) chan struct{} {
	if slots, ok := callsGateSlots.Load(pool); ok {
		return slots.(chan struct{})
	}
	share := callsGateShare
	if size := pool.Stats().MaxOpenConnections; size > 0 {
		share = max(1, min(share, size/2))
	}
	slots, _ := callsGateSlots.LoadOrStore(pool, make(chan struct{}, share))
	return slots.(chan struct{})
}

func keyGate(keyID string) string       { return "calls.key." + memql.BareShortId(keyID) }
func roomGate(roomID string) string     { return "calls.room." + memql.BareShortId(roomID) }
func serverGate(serverID string) string { return "calls.server." + memql.BareShortId(serverID) }

// pepperOr is the key pepper, or miss for a cluster whose media bootstrap never ran:
// with no pepper no key, session or link was ever issued, so whatever was presented
// opens nothing.
func (s *Service) pepperOr(ctx context.Context, miss error) ([]byte, error) {
	pepper, err := s.pepper(ctx)
	if errors.Is(err, errNoPepper) {
		return nil, fmt.Errorf("%w: calls are not set up on this cluster", miss)
	}
	return pepper, err
}

// credential is the API key pair a media server's passes are signed with and its
// control API is called with, read from the sealed secret its row names.
func (s *Service) credential(ctx context.Context, server MediaServer) (MediaCredential, error) {
	if strings.TrimSpace(server.CredentialSecret) == "" {
		return MediaCredential{}, fmt.Errorf("calls: media server %s names no credential", server.ID)
	}
	plaintext, err := s.store.resolveSecret(ctx, server.CredentialSecret)
	if err != nil {
		return MediaCredential{}, quietly("calls: read the credential of media server "+server.ID, err)
	}
	return ParseMediaCredential(plaintext)
}

// admitted is an admission's reply: the server's public address, a pass for the seat's
// identity in the call's media room, and the pass's lifetime.
func admitted(server MediaServer, credential MediaCredential, mediaRoom string, seat seatRow, policy callrules.Policy, relay bool, proof string) (callrules.JoinResult, error) {
	var pass string
	var err error
	if seat.StillsOnly {
		return callrules.JoinResult{Outcome: callrules.OutcomeAdmit, Identity: seat.Identity, Host: seat.Host, ExpiresIn: policy.PassTTL}, nil
	}
	if seat.PrivateCodeGeneration > 0 {
		grant, grantErr := callrules.GrantFor(callrules.SeatKind(seat.Kind))
		if grantErr != nil {
			return callrules.JoinResult{}, grantErr
		}
		grant.Sources = []string{"microphone"}
		grant.CanPublish = true
		grant.CanPublishData = grant.CanPublishData && !relay
		pass, err = mintPassWithSpec(credential.Key, credential.Secret, callrules.SeatKind(seat.Kind), mediaRoom, seat.Identity, seat.DisplayName, map[string]string{mediaAdmissionAttribute: proof}, policy.PassTTL, grant)
	} else {
		pass, err = mintPass(credential.Key, credential.Secret, callrules.SeatKind(seat.Kind), mediaRoom, seat.Identity, seat.DisplayName, map[string]string{mediaAdmissionAttribute: proof}, policy.PassTTL, !relay)
	}
	if err != nil {
		return callrules.JoinResult{}, err
	}
	return callrules.JoinResult{
		Outcome: callrules.OutcomeAdmit, URL: server.PublicURL, Pass: pass, Identity: seat.Identity,
		Host: seat.Host, ExpiresIn: policy.PassTTL,
	}, nil
}

func refuseJoin(reason string) callrules.JoinResult {
	return callrules.JoinResult{Outcome: callrules.OutcomeRefuse, Reason: reason}
}

func rateRefusal(retryAfter time.Duration) callrules.JoinResult {
	refused := refuseJoin(callrules.ReasonRate)
	refused.RetryAfter = retryAfter
	return refused
}

// queued is a place in line, counted from one.
func queued(reason string, position int, policy callrules.Policy) callrules.JoinResult {
	return callrules.JoinResult{Outcome: callrules.OutcomeQueue, Reason: reason, Position: position + 1, RetryAfter: policy.QueuePoll}
}

func waited(reason string, policy callrules.Policy) callrules.JoinResult {
	return callrules.JoinResult{Outcome: callrules.OutcomeWait, Reason: reason, RetryAfter: policy.QueuePoll}
}

// state is the session a join answers when it decided nothing: the one presented, if
// it was usable, and none otherwise.
func (r *sessionRow) state(presented *callrules.Session, site callrules.SiteRef) callrules.Session {
	if r == nil || presented == nil {
		return callrules.Session{}
	}
	return sessionOf(r, strings.TrimSpace(presented.Token), site)
}

func (r *sessionRow) stateOf(token string, site callrules.SiteRef) callrules.Session {
	if r == nil {
		return callrules.Session{}
	}
	return sessionOf(r, token, site)
}

// keyHeld is the key a session was opened with, or "" for a link's session or none: what
// a seat the session takes records (seatRow.KeyID), from the session row and never from
// the request.
func (r *sessionRow) keyHeld() string {
	if r == nil {
		return ""
	}
	return r.KeyID
}

// keyActive is the key concept's rule: an absent status reads as active.
func keyActive(status string) bool { return status == "" || status == "active" }

// checkSite holds a SiteRef to what every act needs: a deployable, and the owner its
// calls rows belong to. Ids are taken bare, as the calls rows and queries compare them.
// A deployable with no owner holds no calls rows, so nothing on it can be found.
func checkSite(site callrules.SiteRef) (callrules.SiteRef, error) {
	site.SiteID = memql.BareShortId(strings.TrimSpace(site.SiteID))
	site.OwnerUserID = memql.BareShortId(strings.TrimSpace(site.OwnerUserID))
	site.AccountID = memql.BareShortId(strings.TrimSpace(site.AccountID))
	site.Deployable = strings.TrimSpace(site.Deployable)
	if site.SiteID == "" {
		return site, fmt.Errorf("%w: no deployable is named", callrules.ErrInvalid)
	}
	if site.OwnerUserID == "" {
		return site, fmt.Errorf("%w: the deployable has no owner", callrules.ErrNotFound)
	}
	return site, nil
}

// checkJoiner holds what a person brings to a seat: a name other participants can read,
// and all three confirmations every seat records -- 18 or older, no one under 18 on
// their camera or screen, and the terms version they accept -- plus, when present, the
// transcript notice version they agreed to. Anything missing or malformed is ErrInvalid,
// before anything is read or written. Whether a join NEEDS the transcript agreement is not
// asked here: only the room's configuration and transcript state, read under its gate,
// can say (transcript_readers.go).
// checkDisplayName validates display text without inventing age or consent evidence.
func checkDisplayName(name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" || utf8.RuneCountInString(name) > maxDisplayNameRunes || strings.IndexFunc(name, unicode.IsControl) >= 0 {
		return "", fmt.Errorf("%w: a name of 1 to %d characters is needed", callrules.ErrInvalid, maxDisplayNameRunes)
	}
	return name, nil
}

func checkJoiner(name string, c callrules.Confirmation) (string, callrules.Confirmation, error) {
	if c.Participation == "children_present" {
		return "", c, callrules.Refuse(callrules.ErrInvalid, "family_consent_required", "use an approved supervised family invitation")
	}
	var err error
	name, err = checkDisplayName(name)
	if err != nil {
		return "", c, err
	}
	if !c.Adult {
		return "", c, fmt.Errorf("%w: the person has not confirmed they are 18 or older", callrules.ErrInvalid)
	}
	if c.Participation != "" && c.Participation != "adults_only" && c.Participation != "children_present" {
		return "", c, callrules.ErrInvalid
	}
	if c.Participation == "children_present" && !c.AuthorityAccepted {
		return "", c, callrules.Refuse(callrules.ErrInvalid, "child_authority_required", "an adult supervisor must acknowledge participation authority")
	}
	if c.Participation == "adults_only" && !c.NoMinors {
		return "", c, callrules.ErrInvalid
	}
	if c.Participation != "children_present" && !c.NoMinors {
		return "", c, fmt.Errorf("%w: the person has not confirmed that no one under 18 will appear on their camera or screen", callrules.ErrInvalid)
	}
	c.Terms = strings.TrimSpace(c.Terms)
	if c.Terms == "" || utf8.RuneCountInString(c.Terms) > maxTermsVersionRunes || strings.IndexFunc(c.Terms, unicode.IsControl) >= 0 {
		return "", c, fmt.Errorf("%w: the terms version the person accepts is needed", callrules.ErrInvalid)
	}
	// The transcript agreement is checked like the terms version (design
	// 2026-11-29-transcripts section 2, plan ruling): trimmed, then at most 64 runes and
	// no control characters. Absent is not an error here; a transcribed call refuses it.
	c.Transcript = strings.TrimSpace(c.Transcript)
	if c.Transcript != "" && !callrules.ValidTranscriptNotice(c.Transcript) {
		return "", c, fmt.Errorf("%w: the transcript notice version is malformed", callrules.ErrInvalid)
	}
	return name, c, nil
}

func (r *sessionRow) credentialHeld() string {
	if r == nil {
		return ""
	}
	return r.CredentialID
}
