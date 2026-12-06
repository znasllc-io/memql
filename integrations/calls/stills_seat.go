package calls

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
)

func stillsSeatGrant(raw string) string {
	var value struct {
		GrantID string `json:"grantId"`
	}
	if len(raw) > 4096 || json.Unmarshal([]byte(raw), &value) != nil {
		return ""
	}
	return value.GrantID
}

func (s *Service) stillsSeatCurrent(ctx context.Context, room roomRow, seat seatRow, now time.Time) (bool, error) {
	grantID := stillsSeatGrant(seat.AgentData)
	if grantID == "" || seat.Kind != string(callrules.KindAgent) {
		return false, nil
	}
	grant, err := s.store.delegation(ctx, room.OwnerUserID, room.AccountID, grantID)
	if err != nil || grant == nil || grant.KeyID != room.KeyID || grant.SiteID != room.SiteID || !grant.State.RevokedAt.IsZero() || !now.Before(grant.State.Request.ExpiresAt) {
		return false, err
	}
	if room.private() {
		saved, err := s.store.privateRoom(ctx, room.OwnerUserID, room.AccountID, room.SiteID, room.PrivateRoomID)
		if err != nil || !saved.active() || saved.KeyID != room.KeyID {
			return false, err
		}
		if grant.State.Request.PrivateRoomIDs == nil || !slices.Contains(grant.State.Request.PrivateRoomIDs, saved.ID) {
			return false, nil
		}
	}
	return true, nil
}

// touchStillsSeat records bounded proof of tool activity. It never refreshes a
// stale seat, and it never issues a media pass or changes a grant.
func (s *Service) touchStillsSeat(ctx context.Context, sess callrules.Session) error {
	held, _, err := s.session(ctx, sess.Site, sess.Token, s.now())
	if err != nil || held == nil || held.SeatID == "" || held.RoomID == "" {
		return err
	}
	release, err := s.gates(ctx, roomGate(held.RoomID))
	if err != nil {
		return err
	}
	defer release()
	fresh := memql.ContextWithFreshRead(ctx)
	seat, room, err := s.seatAndRoom(fresh, sess.Site.OwnerUserID, sess.Site.AccountID, held)
	if err != nil || seat == nil || room == nil || !seat.StillsOnly || !seat.occupying() {
		return err
	}
	now := s.now()
	if seat.ToolCallAt.IsZero() || now.Sub(seat.ToolCallAt) >= callrules.DefaultPolicy().PassTTL {
		return accountRefusal("stills_seat_inactive")
	}
	current, err := s.stillsSeatCurrent(fresh, *room, *seat, now)
	if err != nil || !current {
		return accountRefusal("delegation_inactive")
	}
	if now.Sub(seat.ToolCallAt) < time.Minute {
		return nil
	}
	return s.store.updateSeat(fresh, sess.Site.OwnerUserID, sess.Site.AccountID, *seat, map[string]any{"toolCallAt": now}, memql.VersionTimeAfter(seat.Version, now))
}
