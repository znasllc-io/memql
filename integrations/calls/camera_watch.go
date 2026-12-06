package calls

import (
	"context"
	"encoding/base64"
	"slices"
	"time"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
)

func (s *Service) cameraAuthority(ctx context.Context, sess callrules.Session, roomID string) (roomRow, seatRow, *delegationRow, error) {
	none := roomRow{}
	held, _, err := s.session(ctx, sess.Site, sess.Token, s.now())
	if err != nil {
		return none, seatRow{}, nil, err
	}
	seat, room, err := s.seatAndRoom(ctx, sess.Site.OwnerUserID, sess.Site.AccountID, held)
	if err != nil || seat == nil || room == nil || room.ID != roomID || !room.open() || !seat.occupying() {
		return none, seatRow{}, nil, callrules.ErrNotFound
	}
	if seat.Kind != string(callrules.KindAgent) {
		return none, seatRow{}, nil, accountRefusal("frames_not_agent")
	}
	grantID := agentContextGrant(ctx)
	grant, err := s.store.delegation(ctx, sess.Site.OwnerUserID, sess.Site.AccountID, grantID)
	if err != nil || grant == nil {
		return none, seatRow{}, nil, callrules.ErrNotFound
	}
	now := s.now()
	if grant.KeyID != room.KeyID || grant.SiteID != room.SiteID || !grant.State.RevokedAt.IsZero() || !now.Before(grant.State.Request.ExpiresAt) || !slices.Contains(grant.State.Request.Scopes, "frames") || !callrules.CameraWatchShape(grant.State.Request) {
		return none, seatRow{}, nil, accountRefusal("frames_not_approved")
	}
	policy, err := s.store.PolicyFor(ctx, sess.Site.OwnerUserID, sess.Site.AccountID, sess.Site.SiteID)
	if err != nil || !policy.CameraWatch {
		return none, seatRow{}, nil, accountRefusal("camera_watch_disabled")
	}
	if room.private() {
		saved, err := s.store.privateRoom(ctx, sess.Site.OwnerUserID, sess.Site.AccountID, room.SiteID, room.PrivateRoomID)
		if err != nil || !saved.active() || saved.KeyID != room.KeyID || !slices.Contains(grant.State.Request.PrivateRoomIDs, saved.ID) {
			return none, seatRow{}, nil, callrules.ErrNotFound
		}
	}
	return *room, *seat, grant, nil
}

func (s *Service) cameraView(ctx context.Context, sess callrules.Session, req callrules.CameraViewRequest) (callrules.CameraViewing, error) {
	if !callrules.ValidCameraViewRequest(req) {
		return callrules.CameraViewing{}, callrules.ErrInvalid
	}
	room, seat, grant, err := s.cameraAuthority(ctx, sess, req.RoomID)
	if err != nil {
		return callrules.CameraViewing{}, err
	}
	return s.changeCameraViewing(ctx, room, seat, grant, req, false)
}

// changeCameraViewing opens or changes one viewing, or lets its agent close it.
// A person's hold is separate and is never lifted by an agent's open request.
func (s *Service) changeCameraViewing(ctx context.Context, room roomRow, agentSeat seatRow, grant *delegationRow, req callrules.CameraViewRequest, byHost bool) (callrules.CameraViewing, error) {
	none := callrules.CameraViewing{}
	if !callrules.ValidCameraViewRequest(req) {
		return none, callrules.ErrInvalid
	}
	release, err := s.gates(ctx, roomGate(room.ID))
	if err != nil {
		return none, err
	}
	defer release()
	fresh := memql.ContextWithFreshRead(ctx)
	current, err := s.store.roomByID(fresh, room.OwnerUserID, room.AccountID, room.ID)
	if err != nil || current == nil || !current.open() {
		return none, callrules.ErrNotFound
	}
	seat, err := s.store.seatByID(fresh, room.OwnerUserID, room.AccountID, agentSeat.ID)
	if err != nil || seat == nil || !seat.occupying() || seat.RoomID != room.ID {
		return none, accountRefusal("agent_admission_closed")
	}
	grant, err = s.store.delegation(fresh, room.OwnerUserID, room.AccountID, grant.ID)
	if err != nil || grant == nil || grant.KeyID != room.KeyID || !grant.State.RevokedAt.IsZero() || !s.now().Before(grant.State.Request.ExpiresAt) || !slices.Contains(grant.State.Request.Scopes, "frames") || !callrules.CameraWatchShape(grant.State.Request) {
		return none, accountRefusal("frames_not_approved")
	}
	row, err := s.store.cameraViewing(fresh, room.OwnerUserID, room.AccountID, room.SiteID, room.ID)
	if err != nil {
		return none, err
	}
	now := s.now()
	if row == nil {
		if req.Action == "close" {
			return none, callrules.ErrNotFound
		}
		row = &cameraViewingRow{ID: cameraViewingID(room.SiteID, room.ID), SiteID: room.SiteID, KeyID: room.KeyID, AccountID: room.AccountID, State: cameraViewingState{CameraViewing: callrules.CameraViewing{ID: cameraViewingID(room.SiteID, room.ID), RoomID: room.ID, AgentSeatID: seat.ID, AgentName: seat.DisplayName, OpenedAt: now}, GrantID: grant.ID, ApprovalDigest: delegationApprovalDigest(grant)}}
	} else if row.State.AgentSeatID != seat.ID {
		return none, accountRefusal("frame_viewing_exists")
	}
	if req.Action == "close" {
		if row.State.State == "closed" {
			return row.State.CameraViewing, nil
		}
		row.State.State, row.State.ClosedAt, row.State.UpdatedAt = "closed", now, now
	} else {
		if row.State.Held && !byHost {
			return none, accountRefusal("frame_held")
		}
		if req.IntervalSeconds < grant.State.Request.FramePaceSeconds {
			return none, accountRefusal("frame_pace_too_fast")
		}
		state := row.State.State
		if state == "" || state == "closed" {
			state = "open"
			row.State.OpenedAt = now
			row.State.ClosedAt = time.Time{}
			// A new viewing after an ordinary close starts its own sequence. No old
			// picture or turn is carried into it.
			_, _ = s.gateDB().ExecContext(fresh, `DELETE FROM calls_camera_viewing_clock WHERE viewing_id = $1`, row.ID)
		}
		row.State.State, row.State.Recipient, row.State.StillsOnly = state, grant.State.Request.FrameRecipient, grant.State.Request.StillsOnly
		row.State.IntervalSeconds, row.State.Note, row.State.UpdatedAt = req.IntervalSeconds, req.Note, now
	}
	if err := s.store.saveCameraViewing(fresh, room.OwnerUserID, room.AccountID, row, now); err != nil {
		return none, err
	}
	return row.State.CameraViewing, nil
}

func (s *Service) cameraGap(ctx context.Context, room roomRow, row *cameraViewingRow, reason string, now time.Time) error {
	if row.State.State == "held" || row.State.State == "closed" {
		return nil
	}
	if reason != "" {
		if row.State.State == "waiting" && len(row.State.Gaps) > 0 && row.State.Gaps[len(row.State.Gaps)-1].Until.IsZero() {
			return nil
		}
		row.State.State = "waiting"
		row.State.Gaps = append(row.State.Gaps, cameraGap{From: now, Reason: reason})
	} else if row.State.State == "waiting" {
		row.State.State = "open"
		if len(row.State.Gaps) > 0 {
			row.State.Gaps[len(row.State.Gaps)-1].Until = now
		}
	} else {
		return nil
	}
	row.State.UpdatedAt = now
	return s.store.saveCameraViewing(ctx, room.OwnerUserID, room.AccountID, row, now)
}

func (s *Service) cameraFrame(ctx context.Context, sess callrules.Session, req callrules.CameraFrameRequest) (callrules.CameraFrameResult, error) {
	none := callrules.CameraFrameResult{}
	if !callrules.ValidCameraFrameRequest(req) {
		return none, callrules.ErrInvalid
	}
	room, seat, grant, err := s.cameraAuthority(ctx, sess, req.RoomID)
	if err != nil {
		return none, err
	}
	reserve, release, prepared, answer, err := s.prepareCameraFrame(ctx, room, seat, grant, true)
	if err != nil || answer.Reason != "" {
		return answer, err
	}
	if !reserve {
		return answer, nil
	}
	settled := false
	defer func() {
		if !settled {
			release()
		}
	}()
	capture := s.captureCamera
	if capture == nil {
		capture = s.captureApprovedCamera
	}
	picture, captureErr := capture(ctx, room, prepared.lease, req.Full)
	now := s.now()
	if captureErr != nil || ctx.Err() != nil || len(picture) == 0 || len(picture) > 512<<10 {
		_ = s.finishCameraTurn(ctx, prepared.viewingID, prepared.reserved, now, false, 0)
		if ctx.Err() != nil {
			return none, ctx.Err()
		}
		return callrules.CameraFrameResult{Reason: "frame_unavailable", RetryAfterMs: 5000}, nil
	}
	// No provider call or capture can turn an old approval into a picture after
	// revocation, a person's hold, a source stop or the call's end.
	room, seat, grant, err = s.cameraAuthority(memql.ContextWithFreshRead(ctx), sess, req.RoomID)
	if err == nil {
		_, _, check, refusal, checkErr := s.prepareCameraFrame(memql.ContextWithFreshRead(ctx), room, seat, grant, false)
		err = checkErr
		if refusal.Reason != "" {
			err = accountRefusal(refusal.Reason)
		} else if check.viewingID != prepared.viewingID || check.lease.ID != prepared.lease.ID || check.lease.Identity != prepared.lease.Identity {
			err = accountRefusal("frame_source_changed")
		}
	}
	if err != nil {
		_ = s.finishCameraTurn(ctx, prepared.viewingID, prepared.reserved, now, false, 0)
		return none, err
	}
	interval := time.Duration(prepared.intervalSeconds) * time.Second
	if err := s.finishCameraTurn(ctx, prepared.viewingID, prepared.reserved, now, true, interval); err != nil {
		return none, err
	}
	settled = true
	clock, err := s.readCameraClock(ctx, prepared.viewingID)
	if err != nil {
		return none, err
	}
	return callrules.CameraFrameResult{Image: base64.StdEncoding.EncodeToString(picture), CapturedAt: now, ResourceID: prepared.lease.ResourceID, Sequence: clock.ServedCount, NextStillAt: clock.NextTurnAt, SourceLiveUntil: prepared.lease.ExpiresAt}, nil
}

type cameraPreparedFrame struct {
	viewingID       string
	lease           resourceLease
	reserved        time.Time
	intervalSeconds int
}

func (s *Service) prepareCameraFrame(ctx context.Context, room roomRow, seat seatRow, grant *delegationRow, reserveTurn bool) (bool, func(), cameraPreparedFrame, callrules.CameraFrameResult, error) {
	answer := callrules.CameraFrameResult{}
	release, err := s.gates(ctx, roomGate(room.ID))
	if err != nil {
		return false, func() {}, cameraPreparedFrame{}, answer, err
	}
	fresh := memql.ContextWithFreshRead(ctx)
	row, err := s.store.cameraViewing(fresh, room.OwnerUserID, room.AccountID, room.SiteID, room.ID)
	if err != nil {
		release()
		return false, func() {}, cameraPreparedFrame{}, answer, err
	}
	if row == nil || row.State.State == "closed" {
		release()
		return false, func() {}, cameraPreparedFrame{}, callrules.CameraFrameResult{Reason: "frame_no_viewing"}, nil
	}
	if row.State.AgentSeatID != seat.ID || row.State.GrantID != grant.ID {
		release()
		return false, func() {}, cameraPreparedFrame{}, callrules.CameraFrameResult{Reason: "frame_viewing_exists"}, nil
	}
	if row.State.Held || row.State.State == "held" {
		release()
		return false, func() {}, cameraPreparedFrame{}, callrules.CameraFrameResult{Reason: "frame_held"}, nil
	}
	now := s.now()
	state, err := s.store.resourceState(fresh, room.OwnerUserID, room.AccountID, room.SiteID, room.KeyID)
	if err != nil {
		release()
		return false, func() {}, cameraPreparedFrame{}, answer, err
	}
	var live *resourceLease
	for i := range state.State.Leases {
		lease := &state.State.Leases[i]
		if lease.RoomID == room.ID && lease.active() && lease.Status == "publishing" && now.Before(lease.ExpiresAt) {
			live = lease
		}
	}
	if live == nil {
		err := s.cameraGap(fresh, room, row, "frame_source_not_live", now)
		release()
		return false, func() {}, cameraPreparedFrame{}, callrules.CameraFrameResult{Reason: "frame_source_not_live"}, err
	}
	source := resourceSource(state, live.ResourceID)
	if source == nil || source.Kind != "camera" || !slices.Contains(grant.State.Request.ResourceIDs, live.ResourceID) {
		release()
		return false, func() {}, cameraPreparedFrame{}, callrules.CameraFrameResult{Reason: "frame_camera_not_approved"}, nil
	}
	sourceChanged := row.State.CameraID != live.ResourceID || row.State.CameraName != source.Label || row.State.CameraIdentity != live.Identity
	row.State.CameraID, row.State.CameraName, row.State.CameraIdentity = live.ResourceID, source.Label, live.Identity
	if row.State.State == "waiting" {
		if err := s.cameraGap(fresh, room, row, "", now); err != nil {
			release()
			return false, func() {}, cameraPreparedFrame{}, answer, err
		}
	} else if sourceChanged {
		row.State.UpdatedAt = now
		if err := s.store.saveCameraViewing(fresh, room.OwnerUserID, room.AccountID, row, now); err != nil {
			release()
			return false, func() {}, cameraPreparedFrame{}, answer, err
		}
	}
	interval := time.Duration(row.State.IntervalSeconds) * time.Second
	prepared := cameraPreparedFrame{viewingID: row.ID, lease: *live, intervalSeconds: row.State.IntervalSeconds}
	if !reserveTurn {
		release()
		return false, func() {}, prepared, answer, nil
	}
	reserved, ok, err := s.reserveCameraTurn(fresh, row.ID, interval, now)
	if err != nil {
		release()
		return false, func() {}, cameraPreparedFrame{}, answer, err
	}
	if !ok {
		release()
		wait := max(1, int(reserved.Sub(now).Milliseconds()))
		return false, func() {}, cameraPreparedFrame{}, callrules.CameraFrameResult{Reason: "frame_not_due", RetryAfterMs: int64(wait)}, nil
	}
	prepared.reserved = reserved
	release()
	return true, func() {
		if err := s.finishCameraTurn(context.Background(), row.ID, reserved, s.now(), false, 0); err != nil {
			s.logger.Warn("calls: an unfinished camera turn could not be returned", "viewing", row.ID, "reason", failureReason(err))
		}
	}, prepared, answer, nil
}
