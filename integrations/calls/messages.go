package calls

import (
	"cmp"
	"context"
	"encoding/json"
	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
	"slices"
	"strconv"
	"time"
)

type applicationPublisher interface {
	PublishApplicationMessage(context.Context, string, []byte, []string) error
}

// messageRoomReady counts the call's day from its start (roomRow.callStart), so a call
// that waited for capacity keeps its messages for its whole length.
func messageRoomReady(r roomRow, now time.Time) bool {
	start := r.callStart()
	return r.MessageProtocol == callrules.MessageProtocol && r.open() && !start.IsZero() && now.Before(start.Add(24*time.Hour)) && fundingRoomAllowed(r, now) == nil
}
func (s *Service) ensureMessageReceipt(ctx context.Context, room roomRow, seat seatRow) error {
	if room.MessageProtocol != callrules.MessageProtocol {
		return nil
	}
	if !messageRoomReady(room, s.now()) {
		return accountRefusal("messages_unavailable")
	}
	r, e := s.store.messageReceipt(ctx, room, seat)
	if e != nil {
		return e
	}
	if r == nil {
		if seat.MessageIdentity == seat.Identity {
			return accountRefusal("messages_unavailable")
		}
		r = &messageReceipt{ID: messageReceiptID(room, seat), SiteID: room.SiteID, RoomID: room.ID, SeatID: seat.ID, Identity: seat.Identity, JoinedAt: seat.JoinedAt, ExpiresAt: room.callStart().Add(25 * time.Hour), State: messageReceiptState{Status: "ready"}}
		if e = s.store.saveMessageReceipt(ctx, room.OwnerUserID, room.AccountID, r, s.now()); e != nil {
			return e
		}
	}
	if seat.MessageIdentity != seat.Identity {
		return s.store.updateSeat(ctx, room.OwnerUserID, room.AccountID, seat, map[string]any{"messageIdentity": seat.Identity}, s.now())
	}
	return nil
}
func (s *Service) messageStatus(ctx context.Context, r roomRow, seat seatRow, seats []seatRow) (*callrules.MessageStatus, error) {
	if r.MessageProtocol != callrules.MessageProtocol {
		return &callrules.MessageStatus{Protocol: callrules.MessageProtocol, Reason: "message_legacy_room", ReactionCatalogDigest: callrules.ReactionCatalogDigest, Hands: []string{}, HandSequences: map[string]int64{}, Signals: []callrules.MessageSignal{}, SignalSequences: map[string]int64{}, ObservedAt: s.now().UnixMilli()}, nil
	}
	out := &callrules.MessageStatus{Protocol: callrules.MessageProtocol, ReactionCatalogDigest: callrules.ReactionCatalogDigest, Hands: []string{}, HandSequences: map[string]int64{}, Signals: []callrules.MessageSignal{}, SignalSequences: map[string]int64{}, ObservedAt: s.now().UnixMilli()}
	receipt, e := s.store.messageReceipt(ctx, r, seat)
	if e != nil {
		return nil, e
	}
	if receipt == nil || !messageRoomReady(r, s.now()) || !s.now().Before(receipt.ExpiresAt) {
		return out, nil
	}
	out.Available = true
	out.NextSequence = receipt.State.Sequence + 1
	receiptIDs := []string{}
	for _, member := range seats {
		if member.occupying() {
			receiptIDs = append(receiptIDs, messageReceiptID(r, member))
		}
	}
	rows, e := s.store.messageAuthorityBatch(ctx, r.OwnerUserID, r.AccountID, "callsMessageReceipts", messageReceiptConcept, receiptIDs)
	if e != nil {
		return nil, e
	}
	for _, member := range seats {
		if !member.occupying() {
			continue
		}
		row := rows[messageReceiptID(r, member)]
		if row == nil {
			continue
		}
		receipt, e := decodeMessageReceipt(row, r, member)
		if e != nil {
			return nil, e
		}
		if !s.now().Before(receipt.ExpiresAt) {
			continue
		}
		out.HandSequences[member.Identity] = receipt.State.HandSequence
		if receipt.State.HandRaised {
			out.Hands = append(out.Hands, member.Identity)
			if out.HandRaisedAt == nil {
				out.HandRaisedAt = map[string]int64{}
			}
			// A hand raised before this was recorded falls back to its last change.
			raisedAt := receipt.State.HandRaisedAt
			if raisedAt == 0 {
				raisedAt = receipt.State.HandAt
			}
			out.HandRaisedAt[member.Identity] = raisedAt
		}
		out.SignalSequences[member.Identity] = receipt.State.SignalSequence
		if receipt.State.Signal != "" {
			out.Signals = append(out.Signals, callrules.MessageSignal{Identity: member.Identity, Signal: receipt.State.Signal, RaisedAt: receipt.State.SignalRaisedAt})
		}
	}
	// First raised first, and one order on every screen when two share an instant.
	slices.SortFunc(out.Signals, func(a, b callrules.MessageSignal) int {
		return cmp.Or(cmp.Compare(a.RaisedAt, b.RaisedAt), cmp.Compare(a.Identity, b.Identity))
	})

	if _, agent := ctx.Value(agentCallContext{}).(string); agent {
		d, e := s.store.delegation(ctx, r.OwnerUserID, r.AccountID, ctx.Value(agentCallContext{}).(string))
		if e != nil {
			return nil, e
		}
		if d == nil || !slices.Contains(d.State.Request.Scopes, "message") {
			out.Available = false
		}
	}
	return out, nil
}

// Message handles content only in memory. Only opaque replay/rate metadata reaches DSL.
func (s *Service) Message(ctx context.Context, sess callrules.Session, q callrules.MessageRequest) (callrules.MessageResult, error) {
	none := callrules.MessageResult{}
	if !callrules.ValidMessage(q) {
		return none, callrules.ErrInvalid
	}
	site, e := checkSite(sess.Site)
	if e != nil {
		return none, e
	}
	row, pepper, e := s.session(ctx, site, sess.Token, s.now())
	if e != nil {
		return none, e
	}
	keys := []string{roomGate(q.RoomID)}
	if row.KeyID != "" {
		keys = append(keys, accountGate(row.KeyID), keyGate(row.KeyID))
	}
	release, e := s.gates(ctx, keys...)
	if e != nil {
		return none, e
	}
	defer release()
	fresh := memql.ContextWithFreshRead(ctx)
	current, _, e := s.session(fresh, site, sess.Token, s.now())
	if e != nil {
		return none, e
	}
	if current.ID != row.ID || current.KeyID != row.KeyID {
		return none, callrules.ErrNoSession
	}
	seat, room, e := s.seatAndRoom(fresh, site.OwnerUserID, site.AccountID, current)
	if e != nil {
		return none, e
	}
	if seat == nil || room == nil || room.SiteID != site.SiteID || room.ID != q.RoomID || seat.Identity != q.Identity || !seat.occupying() {
		return none, accountRefusal("message_admission_changed")
	}
	if !messageRoomReady(*room, s.now()) {
		return none, accountRefusal("messages_unavailable")
	}
	if e = s.agentSeatAllowed(fresh, *room, *seat); e != nil {
		return none, e
	}
	if e = s.familySeatAllowedLocked(fresh, *room, *seat); e != nil {
		return none, e
	}
	if q.Kind == "clear" {
		if e = s.messageClearAllowed(fresh, *room, *seat); e != nil {
			return none, e
		}
	}
	deadline, e := s.departureDeadline(fresh, *room, s.now())
	if e != nil {
		return none, e
	}
	if !deadline.IsZero() && !s.now().Before(deadline) {
		return none, accountRefusal("message_admission_changed")
	}
	r, e := s.store.messageReceipt(fresh, *room, *seat)
	if e != nil {
		return none, e
	}
	if r == nil || !s.now().Before(r.ExpiresAt) {
		return none, accountRefusal("messages_unavailable")
	}
	raw, _ := json.Marshal(q)
	digest := callrules.HistoryDigest(pepper, "application-message", site.SiteID, room.ID, seat.ID, seat.Identity, string(raw))
	result := callrules.MessageResult{Sequence: q.Sequence, NextSequence: r.State.Sequence + 1}
	if q.Sequence == r.State.Sequence && r.State.Sequence > 0 {
		if digest != r.State.Digest {
			return none, accountRefusal("message_request_changed")
		}
		result.Status = "duplicate"
		result.EventID = r.State.EventID
		return result, nil
	}
	if q.Sequence != r.State.Sequence+1 {
		result.Status = "stale"
		return result, nil
	}
	now := s.now()
	at := max(now.UnixMilli(), r.State.ChatAt, r.State.ReactionAt, r.State.HandAt, r.State.SignalAt, r.State.ClearAt)
	last, interval := r.State.ChatAt, int64(1000)
	switch q.Kind {
	case "reaction":
		last = r.State.ReactionAt
	case "hand":
		last, interval = r.State.HandAt, 400
	case "signal":
		last, interval = r.State.SignalAt, 400
	case "clear":
		last, interval = r.State.ClearAt, 400
	}
	if last > 0 && at-last < interval {
		result.Status = "rate_limited"
		result.RetryAfterMS = interval - (at - last)
		return result, nil
	}
	backend, e := s.backendFor(fresh, *room)
	if e != nil {
		return none, e
	}
	publisher, ok := backend.(applicationPublisher)
	if !ok {
		result.Status = "unavailable"
		return result, nil
	}
	members, e := s.store.seatsForRoom(fresh, site.OwnerUserID, site.AccountID, room.ID)
	if e != nil {
		return none, e
	}
	recipients, e := s.messageRecipients(fresh, *room, members)
	if e != nil {
		return none, e
	}
	if !slices.Contains(recipients, seat.Identity) {
		return none, accountRefusal("message_admission_changed")
	}
	if len(recipients) == 0 || len(recipients) > 100 {
		result.Status = "unavailable"
		return result, nil
	}
	eventID := callrules.HistoryDigest(pepper, "application-message-event", room.ID, seat.ID, seat.Identity, strconv.FormatInt(q.Sequence, 10))
	packet := callrules.MessagePacket{Protocol: callrules.MessageProtocol, EventID: eventID, RoomID: room.ID, SeatID: seat.ID, Identity: seat.Identity, Name: seat.DisplayName, ParticipantKind: seat.Kind, Sequence: q.Sequence, PublishedAt: now.Unix(), ExpiresAt: now.Add(30 * time.Second).Unix(), Kind: q.Kind, Text: q.Text, Reaction: q.Reaction, Raised: q.Raised, Signal: q.Signal, Signals: q.Signals, Target: q.Target}
	payload, _ := json.Marshal(packet)
	if len(payload) > 10<<10 {
		return none, callrules.ErrInvalid
	}
	// The independent budget uses version-fenced CAS, not another gate connection. The room gate
	// still fences current-admission authority through the bounded send.
	wait, e := s.store.takeMessageRate(fresh, site.OwnerUserID, site.AccountID, "server", room.MediaServerID, int64(len(payload)*len(recipients)), now)
	if e == nil && wait == 0 {
		wait, e = s.store.takeMessageRate(fresh, site.OwnerUserID, site.AccountID, "room", room.ID, int64(len(payload)*len(recipients)), now)
	}
	if e != nil {
		result.Status = "unavailable"
		return result, nil
	}
	if wait > 0 {
		result.Status = "rate_limited"
		result.RetryAfterMS = wait.Milliseconds()
		return result, nil
	}
	r.State.Sequence = q.Sequence
	r.State.Digest = digest
	r.State.EventID = eventID
	r.State.Status = "attempted"
	switch q.Kind {
	case "chat":
		r.State.ChatAt = at
	case "reaction":
		r.State.ReactionAt = at
	case "hand":
		// The queue keeps the first raise: raising a raised hand again does not
		// send its holder to the back.
		if !*q.Raised {
			r.State.HandRaisedAt = 0
		} else if !r.State.HandRaised || r.State.HandRaisedAt == 0 {
			r.State.HandRaisedAt = at
		}
		r.State.HandAt = at
		r.State.HandSequence = q.Sequence
		r.State.HandRaised = *q.Raised
	case "signal":
		// A person holds one signal besides a hand. Raising the one already held
		// keeps its place; raising another replaces it and goes to the back.
		if !*q.Raised {
			r.State.Signal, r.State.SignalRaisedAt = "", 0
		} else if r.State.Signal != *q.Signal || r.State.SignalRaisedAt == 0 {
			r.State.Signal, r.State.SignalRaisedAt = *q.Signal, at
		}
		r.State.SignalAt = at
		r.State.SignalSequence = q.Sequence
	case "clear":
		// Others first: a failure there leaves this attempt unrecorded, so the
		// same request can be sent again and lowers what is still up.
		if e = s.lowerSignals(fresh, *room, *seat, members, q); e != nil {
			return none, e
		}
		if q.Target == nil || *q.Target == seat.Identity {
			r.State.lower(q.Signals)
		}
		r.State.ClearAt = at
	}
	if e = s.store.saveMessageReceipt(fresh, site.OwnerUserID, site.AccountID, r, now); e != nil {
		return none, e
	}
	result.EventID = eventID
	result.NextSequence = q.Sequence + 1

	sendCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	if e = publisher.PublishApplicationMessage(sendCtx, room.MediaRoom, payload, recipients); e != nil {
		result.Status = "delivery_uncertain"
		return result, nil
	}
	result.Status = "published"
	return result, nil
}

// messageClearAllowed admits the people who run the call: a host seat, or the
// seat the room's skill names as its facilitator, a person or an approved agent.
// Nobody else lowers what another participant holds.
func (s *Service) messageClearAllowed(ctx context.Context, room roomRow, seat seatRow) error {
	if seat.Host {
		return nil
	}
	v, e := s.store.workflowState(ctx, room.OwnerUserID, room.AccountID, workflowStateID(room.SiteID, "run", room.ID))
	if e != nil {
		return e
	}
	if v == nil || !workflowFacilitates(v, room, seat) {
		return accountRefusal("message_clear_not_allowed")
	}
	return nil
}

// lowerSignals takes the named signals down for the other occupying members,
// one target or everybody. It runs inside the room gate every message holds, so
// a member's own message and this change to their receipt never interleave. A
// target who has left, or who holds none of the signals, changes nothing.
func (s *Service) lowerSignals(ctx context.Context, room roomRow, sender seatRow, members []seatRow, q callrules.MessageRequest) error {
	ids := []string{}
	for _, member := range members {
		if member.occupying() && member.ID != sender.ID && (q.Target == nil || *q.Target == member.Identity) {
			ids = append(ids, messageReceiptID(room, member))
		}
	}
	rows, e := s.store.messageAuthorityBatch(ctx, room.OwnerUserID, room.AccountID, "callsMessageReceipts", messageReceiptConcept, ids)
	if e != nil {
		return e
	}
	now := s.now()
	for _, member := range members {
		row := rows[messageReceiptID(room, member)]
		if row == nil || !member.occupying() || member.ID == sender.ID || (q.Target != nil && *q.Target != member.Identity) {
			continue
		}
		receipt, e := decodeMessageReceipt(row, room, member)
		if e != nil {
			return e
		}
		if !now.Before(receipt.ExpiresAt) || !receipt.State.lower(q.Signals) {
			continue
		}
		if e = s.store.saveMessageReceipt(ctx, room.OwnerUserID, room.AccountID, receipt, now); e != nil {
			return e
		}
	}
	return nil
}
