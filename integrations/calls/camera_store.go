package calls

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"github.com/znasllc-io/memql/component/auth"
	callrules "github.com/znasllc-io/memql/component/calls"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
	"time"
)

const cameraViewingConcept = "v1:calls:cameraViewing"

type cameraGap struct {
	From, Until time.Time
	Reason      string
}

type cameraViewingState struct {
	callrules.CameraViewing
	GrantID        string
	ApprovalDigest string
	BeforeHold     string      `json:",omitempty"`
	Gaps           []cameraGap `json:",omitempty"`
}

type cameraViewingRow struct {
	ID, SiteID, KeyID, AccountID string
	Version                      time.Time
	State                        cameraViewingState
}

func cameraViewingID(siteID, roomID string) string {
	return callrules.HistoryDigest(nil, "camera-viewing", siteID, roomID)[:32]
}

func (s *Store) cameraViewing(ctx context.Context, owner, siteAccount, siteID, roomID string) (*cameraViewingRow, error) {
	id := cameraViewingID(siteID, roomID)
	call, err := langparser.RenderCall("callsCameraViewingById", map[string]any{"id": id})
	rows, err := s.readAs(auth.ContextWithInternalOrigin(ctx), owner, siteAccount, "a camera viewing", call, err)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	row := &cameraViewingRow{ID: id, SiteID: memql.BareShortId(rowString(rows[0], "siteId")), KeyID: memql.BareShortId(rowString(rows[0], "keyId")), AccountID: memql.BareShortId(rowString(rows[0], "accountId")), Version: rowTime(rows[0], "createdAt")}
	data := rowString(rows[0], "stateData")
	if len(data) > 16384 || json.Unmarshal([]byte(data), &row.State) != nil || row.SiteID != siteID || row.KeyID == "" || row.State.ID != id || row.State.RoomID != roomID || row.State.AgentSeatID == "" || !callrules.ValidCameraWatchPace(row.State.IntervalSeconds) {
		return nil, accountRefusal("camera_viewing_unavailable")
	}
	if row.AccountID == "" {
		row.AccountID = memql.BareShortId(siteAccount)
	}
	return row, nil
}

func (s *Store) saveCameraViewing(ctx context.Context, owner, siteAccount string, row *cameraViewingRow, now time.Time) error {
	data, err := json.Marshal(row.State)
	if err != nil || len(data) > 16384 {
		return accountRefusal("camera_viewing_unavailable")
	}
	version := memql.VersionTimeAfter(row.Version, now)
	call, err := langparser.RenderCall("saveCallsCameraViewing", map[string]any{"rowId": row.ID, "versionTime": versionStamp(version), "siteId": row.SiteID, "keyId": row.KeyID, "stateData": string(data)})
	fence := absent(cameraViewingConcept, row.ID)
	if !row.Version.IsZero() {
		fence = at(cameraViewingConcept, row.ID, row.Version)
	}
	if err := s.writeAs(auth.ContextWithInternalOrigin(ctx), owner, siteAccount, fence, "the camera viewing", call, err); err != nil {
		return err
	}
	row.Version = version
	return nil
}

// The SQL clock is intentionally outside the append-only graph. It holds only
// timing and a count, and is updated in place under the viewing's room gate.
type cameraClock struct {
	NextTurnAt   time.Time
	LastServedAt time.Time
	ServedCount  int64
}

func (s *Service) reserveCameraTurn(ctx context.Context, viewingID string, interval time.Duration, now time.Time) (time.Time, bool, error) {
	due := now.Add(interval)
	var reserved time.Time
	err := s.gateDB().QueryRowContext(ctx, `INSERT INTO calls_camera_viewing_clock (viewing_id, next_turn_at)
	 VALUES ($1, $2)
	 ON CONFLICT (viewing_id) DO UPDATE SET next_turn_at = EXCLUDED.next_turn_at
	 WHERE calls_camera_viewing_clock.next_turn_at <= $3
	 RETURNING next_turn_at`, viewingID, due, now).Scan(&reserved)
	if err == nil {
		return reserved, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return time.Time{}, false, err
	}
	var next time.Time
	if err := s.gateDB().QueryRowContext(ctx, `SELECT next_turn_at FROM calls_camera_viewing_clock WHERE viewing_id = $1`, viewingID).Scan(&next); err != nil {
		return time.Time{}, false, err
	}
	return next, false, nil
}

func (s *Service) finishCameraTurn(ctx context.Context, viewingID string, reserved time.Time, now time.Time, served bool, interval time.Duration) error {
	if served {
		result, err := s.gateDB().ExecContext(ctx, `UPDATE calls_camera_viewing_clock SET served_count = served_count + 1, last_served_at = $1, next_turn_at = $2 WHERE viewing_id = $3 AND next_turn_at = $4`, now, now.Add(interval), viewingID, reserved)
		if err != nil {
			return err
		}
		changed, err := result.RowsAffected()
		if err != nil || changed != 1 {
			return accountRefusal("frame_turn_lost")
		}
		return nil
	}
	_, err := s.gateDB().ExecContext(ctx, `UPDATE calls_camera_viewing_clock SET next_turn_at = $1 WHERE viewing_id = $2 AND next_turn_at = $3`, now.Add(5*time.Second), viewingID, reserved)
	return err
}

func (s *Service) readCameraClock(ctx context.Context, viewingID string) (cameraClock, error) {
	var out cameraClock
	var last *time.Time
	err := s.gateDB().QueryRowContext(ctx, `SELECT next_turn_at, last_served_at, served_count FROM calls_camera_viewing_clock WHERE viewing_id = $1`, viewingID).Scan(&out.NextTurnAt, &last, &out.ServedCount)
	out.LastServedAt = time.Time{}
	if last != nil {
		out.LastServedAt = *last
	}
	return out, err
}
