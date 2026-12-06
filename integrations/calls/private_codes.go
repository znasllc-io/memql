package calls

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	callrules "github.com/znasllc-io/memql/component/calls"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
)

func validPrivateCodeRequest(req callrules.PrivateRoomRequest) bool {
	if !privateRoomIDShape.MatchString(req.ID) || req.ExpectedRevision < 1 || req.Room != nil || req.RequestID != "" {
		return false
	}
	switch req.Action {
	case callrules.PrivateRoomCodeCreate, callrules.PrivateRoomCodeReplace:
		_, expiry := callrules.PrivateRoomCodeLifetime(req.Expiry)
		return expiry && req.GuestLimit >= 1 && req.GuestLimit <= callrules.MaxPrivateRoomGuests
	case callrules.PrivateRoomCodeExpiry:
		_, expiry := callrules.PrivateRoomCodeLifetime(req.Expiry)
		return expiry && req.GuestLimit == 0
	case callrules.PrivateRoomCodeDisable:
		return req.GuestLimit == 0 && req.Expiry == ""
	}
	return false
}

// changePrivateRoomCode changes only the room's current code. The original code is
// returned by create and replace, never by a list or a later read of the room.
func (s *Service) changePrivateRoomCode(ctx context.Context, h keyHolder, req callrules.PrivateRoomRequest) (callrules.PrivateRoomResult, error) {
	empty := callrules.PrivateRoomResult{}
	site, now := h.site, s.now()
	if !callrules.PrivateRoomVerified(h.row.VerifiedAt, now) {
		return empty, callrules.Refuse(callrules.ErrForbidden, callrules.ReasonVerificationRequired, "check the Passkey again to change the room code")
	}
	room, err := s.store.privateRoom(ctx, site.OwnerUserID, site.AccountID, site.SiteID, req.ID)
	if err != nil {
		return empty, err
	}
	if !room.active() || room.KeyID != h.row.KeyID {
		return empty, callrules.ErrNotFound
	}
	if room.State.Revision != req.ExpectedRevision {
		return empty, callrules.Refuse(callrules.ErrConflict, callrules.ReasonPrivateRoomRevision, "the room changed since it was read")
	}
	if req.Action == callrules.PrivateRoomCodeCreate && room.CodeDigest != "" {
		return empty, callrules.Refuse(callrules.ErrConflict, "code_exists", "replace the room's current code instead")
	}
	if req.Action != callrules.PrivateRoomCodeCreate && (room.CodeDigest == "" || room.State.CodeGeneration < 1) {
		return empty, callrules.Refuse(callrules.ErrConflict, "code_not_enabled", "the room has no code to change")
	}
	open, err := s.privateVisitOpen(ctx, site, room.KeyID, room.ID)
	if err != nil {
		return empty, err
	}
	if open != nil {
		release, err := s.gates(ctx, roomGate(open.ID), serverGate(open.MediaServerID))
		if err != nil {
			return empty, err
		}
		defer release()
		ctx = memql.ContextWithFreshRead(ctx)
		room, err = s.store.privateRoom(ctx, site.OwnerUserID, site.AccountID, site.SiteID, req.ID)
		if err != nil || !room.active() || room.KeyID != h.row.KeyID {
			return empty, callrules.ErrNotFound
		}
		if room.State.Revision != req.ExpectedRevision {
			return empty, callrules.Refuse(callrules.ErrConflict, callrules.ReasonPrivateRoomRevision, "the room changed since it was read")
		}
		if err := s.revokePrivateCodeGuests(ctx, *open, now); err != nil {
			return empty, err
		}
	}
	plain := ""
	if req.Action == callrules.PrivateRoomCodeExpiry {
		lifetime, _ := callrules.PrivateRoomCodeLifetime(req.Expiry)
		room.State.CodeExpiresAt = now.Add(lifetime).UTC()
	} else if req.Action != callrules.PrivateRoomCodeDisable {
		lifetime, _ := callrules.PrivateRoomCodeLifetime(req.Expiry)
		var hint string
		plain, room.CodeDigest, hint, err = memql.MintAccessCode()
		if err != nil {
			return empty, err
		}
		room.State.CodeHint, room.State.CodeExpiresAt = hint, now.Add(lifetime).UTC()
		room.State.GuestLimit, room.State.Access = req.GuestLimit, callrules.PrivateAccessCode
		if req.Action == callrules.PrivateRoomCodeReplace {
			room.State.CodeGeneration++
		} else {
			room.State.CodeGeneration = 1
		}
	} else {
		room.CodeDigest, room.State.CodeHint = "", ""
		room.State.CodeExpiresAt, room.State.CodeGeneration, room.State.GuestLimit = time.Time{}, 0, 0
		room.State.Access = callrules.PrivateAccessOwner
	}
	room.State.Revision, room.State.UpdatedAt = room.State.Revision+1, now
	if err := s.store.savePrivateRoom(ctx, room, now); err != nil {
		return empty, err
	}
	answer, err := s.privateRoomAnswer(ctx, h)
	if err == nil && plain != "" {
		answer.Code = plain
	}
	return answer, err
}

func (s *Store) privateRoomByCodeDigest(ctx context.Context, owner, siteAccount, siteID, digest string) (*privateRoomRow, error) {
	call, err := langparser.RenderCall("callsPrivateRoomByCodeDigest", map[string]any{"digest": digest})
	rows, err := s.readAs(auth.ContextWithInternalOrigin(ctx), owner, siteAccount, "a private room code", call, err)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	id := memql.BareShortId(rowString(rows[0], "id"))
	return s.privateRoom(ctx, owner, siteAccount, siteID, id)
}

// joinPrivateCode is the only route that turns a room code into a call seat. The
// code names the saved room; its open visit and the current generation decide admission.
func (s *Service) joinPrivateCode(ctx context.Context, site callrules.SiteRef, sess *callrules.Session, body callrules.JoinBody, name string, confirm callrules.Confirmation) (callrules.JoinResult, callrules.Session, error) {
	none := callrules.Session{}
	if body.Token != "" || body.HostToken != "" || body.HistoryID != "" || body.PrivateRoomID != "" || body.Family || body.FamilyToken != "" {
		return callrules.JoinResult{}, none, callrules.ErrInvalid
	}
	miss := fmt.Errorf("%w: nothing here opens for this request", callrules.ErrNotFound)
	if !memql.AccessCodeWellFormed(body.RoomCode) {
		return callrules.JoinResult{}, none, miss
	}
	site, err := checkSite(site)
	if err != nil {
		return callrules.JoinResult{}, none, err
	}
	saved, err := s.store.privateRoomByCodeDigest(ctx, site.OwnerUserID, site.AccountID, site.SiteID, memql.AccessCodeDigest(body.RoomCode))
	if err != nil || !saved.active() || saved.CodeDigest != memql.AccessCodeDigest(body.RoomCode) {
		return callrules.JoinResult{}, none, miss
	}
	now := s.now()
	expired := !now.Before(saved.State.CodeExpiresAt)
	open, err := s.privateVisitOpen(memql.ContextWithFreshRead(ctx), site, saved.KeyID, saved.ID)
	if err != nil {
		return callrules.JoinResult{}, none, err
	}
	if open == nil {
		if expired {
			return callrules.JoinResult{}, none, callrules.Refuse(callrules.ErrEnded, "code_expired", "that room code has expired")
		}
		return callrules.JoinResult{}, none, callrules.Refuse(callrules.ErrConflict, callrules.ReasonRoomClosed, "the room is not open now")
	}
	pepper, err := s.pepperOr(ctx, callrules.ErrNotFound)
	if err != nil {
		return callrules.JoinResult{}, none, err
	}
	var held *sessionRow
	if sess != nil && callrules.TokenWellFormed(strings.TrimSpace(sess.Token)) {
		held, _, err = s.session(ctx, site, sess.Token, now)
		if err != nil {
			held = nil
		}
	}
	ask := joinAsk{name: name, confirm: confirm, pepper: pepper, roomCode: body.RoomCode, codeGeneration: saved.State.CodeGeneration}
	if held != nil {
		ask.token = strings.TrimSpace(sess.Token)
	}
	return s.joinRoom(ctx, site, *open, sess, held, ask)
}

// privateCodeJoinAllowed rechecks the room's code and generation under the same
// room gate as the admission. A guest is never promoted to a host by this path.
func (s *Service) privateCodeJoinAllowed(ctx context.Context, site callrules.SiteRef, room roomRow, held *sessionRow, ask joinAsk, now time.Time) error {
	saved, err := s.store.privateRoom(ctx, site.OwnerUserID, site.AccountID, site.SiteID, room.PrivateRoomID)
	if err != nil {
		return err
	}
	if !saved.active() || saved.KeyID != room.KeyID || saved.CodeDigest != memql.AccessCodeDigest(ask.roomCode) {
		return callrules.ErrNotFound
	}
	if !now.Before(saved.State.CodeExpiresAt) {
		if err := s.revokePrivateCodeGuests(ctx, room, now); err != nil {
			return err
		}
		return callrules.Refuse(callrules.ErrEnded, "code_expired", "that room code has expired")
	}
	if ask.codeGeneration != saved.State.CodeGeneration || saved.State.CodeGeneration < 1 {
		return callrules.ErrNotFound
	}
	if ctx.Value(agentCallContext{}) != nil {
		return callrules.ErrNotFound
	}
	v, err := s.viewRoom(ctx, room)
	if err != nil {
		return err
	}
	ownerPresent, guests := false, 0
	for _, seat := range v.seats {
		if privateOwnerSeat(seat) && (seat.occupying() || v.stillWaiting(seat, now)) {
			ownerPresent = true
		}
		if seat.PrivateCodeGeneration > 0 && (seat.occupying() || v.stillWaiting(seat, now)) {
			if held != nil && held.SeatID == seat.ID && held.RoomID == room.ID && seat.PrivateCodeGeneration == saved.State.CodeGeneration {
				return nil
			}
			guests++
		}
	}
	if !ownerPresent {
		return callrules.Refuse(callrules.ErrConflict, callrules.ReasonRoomClosed, "the owner is not in the room now")
	}
	if guests >= saved.State.GuestLimit {
		return callrules.Refuse(callrules.ErrConflict, "room_full", "the room's guest places are taken")
	}
	return nil
}

// revokePrivateCodeGuests removes guest seats while the caller holds the room and
// server gates. Disconnects happen best-effort; reconciliation repeats them.
func (s *Service) revokePrivateCodeGuests(ctx context.Context, room roomRow, now time.Time) error {
	seats, err := s.store.seatsForRoom(ctx, room.OwnerUserID, room.AccountID, room.ID)
	if err != nil {
		return err
	}
	for _, seat := range seats {
		if seat.PrivateCodeGeneration < 1 || seat.Status == seatRemoved {
			continue
		}
		if err := s.transcriptReaderRemoved(ctx, room, seat, now); err != nil {
			return err
		}
		fields := map[string]any{"status": seatRemoved}
		if seat.placed() {
			fields["leftAt"] = now
		}
		if err := s.store.updateSeat(ctx, room.OwnerUserID, room.AccountID, seat, fields, memql.VersionTimeAfter(seat.Version, now)); err != nil {
			return err
		}
		if seat.Status == seatWaiting {
			if err := s.giveUpPlace(ctx, room.OwnerUserID, room.AccountID, room.ID, seat.ID, now); err != nil {
				return err
			}
		}
		if err := s.disconnect(ctx, room, seat.Identity); err != nil {
			s.logger.Warn("calls: a room-code guest's media identity could not be disconnected", "room", room.ID, "seat", seat.ID, "reason", failureReason(err))
		}
	}
	return nil
}
