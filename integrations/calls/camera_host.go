package calls

import (
	"context"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
)

func (s *Service) hostCameraViewing(ctx context.Context, sess callrules.Session, req callrules.HostActionRequest) error {
	if ctx.Value(agentCallContext{}) != nil {
		return accountRefusal("human_host_required")
	}
	host, err := s.hostOf(ctx, sess)
	if err != nil || host.seat.Kind != string(callrules.KindPerson) {
		return accountRefusal("human_host_required")
	}
	if req.Action != callrules.HostViewSet && req.Viewing != nil || req.Action == callrules.HostViewSet && req.Viewing == nil {
		return callrules.ErrInvalid
	}
	row, err := s.store.cameraViewing(memql.ContextWithFreshRead(ctx), host.room.OwnerUserID, host.room.AccountID, host.room.SiteID, host.room.ID)
	if err != nil {
		return err
	}
	if req.Action == callrules.HostViewSet {
		if req.Viewing.RoomID != host.room.ID {
			return callrules.ErrInvalid
		}
		seatID := req.Seat
		if seatID == "" && row != nil {
			seatID = row.State.AgentSeatID
		}
		seat, err := s.store.seatByID(ctx, host.room.OwnerUserID, host.room.AccountID, seatID)
		if err != nil || seat == nil || seat.Kind != string(callrules.KindAgent) {
			return callrules.ErrNotFound
		}
		grant, err := s.store.delegation(ctx, host.room.OwnerUserID, host.room.AccountID, stillsSeatGrant(seat.AgentData))
		if err != nil || grant == nil {
			return callrules.ErrNotFound
		}
		_, err = s.changeCameraViewing(ctx, host.room, *seat, grant, *req.Viewing, true)
		return err
	}
	if row == nil || row.State.State == "closed" {
		return nil
	}
	now := s.now()
	switch req.Action {
	case callrules.HostViewHold:
		if !row.State.Held {
			row.State.BeforeHold = row.State.State
		}
		row.State.Held, row.State.State = true, "held"
	case callrules.HostViewRelease:
		row.State.Held = false
		if row.State.State == "held" {
			row.State.State = row.State.BeforeHold
			if row.State.State == "" || row.State.State == "held" || row.State.State == "closed" {
				row.State.State = "open"
			}
		}
		row.State.BeforeHold = ""
	default:
		return callrules.ErrInvalid
	}
	row.State.UpdatedAt = now
	return s.store.saveCameraViewing(ctx, host.room.OwnerUserID, host.room.AccountID, row, now)
}
