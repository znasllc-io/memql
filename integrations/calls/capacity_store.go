package calls

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/uptrace/bun"
	callrules "github.com/znasllc-io/memql/component/calls"
)

// The capacity ledger's store (design 2026-11-30-calls-capacity.md, "The
// reservation ledger"): SQL side tables created by migration
// 20261206000000_calls_capacity, never "MemoryNodes". Holds are read with direct
// SQL, not through the engine, because their one question is a time range.
// Callers write a hold BEFORE the row it covers and remove it AFTER that row
// says it is gone, so a crash leaves a hold that expires, never a row that
// holds nothing.

// mediaPool is the capacity pool while an installation runs one media server.
const mediaPool = "media"

// longestHold bounds how long any hold can be: the longest configured call
// (1,440 minutes) plus the 10 minutes a booked call opens early. It is what
// turns "overlaps [s, e)" into one (pool, starts_at) index range.
const longestHold = 1450 * time.Minute

// holdRow is one reservation as stored.
type holdRow struct {
	HoldID     string
	Pool       string
	SiteID     string
	Kind       string // "booking" or "room"
	SourceID   string
	Generation int
	Window     callrules.Interval
	Load       callrules.Load
	Overrun    bool
	// CreatedAt is when the row was first written, read only by holdsPage (the repair
	// pass judges a hold's age by it); a hold being written leaves it zero.
	CreatedAt time.Time
}

// bookingHoldID is deterministic so a retried write is the same row.
func bookingHoldID(bookingID string, generation int) string {
	return fmt.Sprintf("booking:%s:%d", bookingID, generation)
}

// roomHoldID is the hold of an open room.
func roomHoldID(roomID string) string { return "room:" + roomID }

var errNoCapacityDB = errors.New("calls: the capacity ledger has no database")

func (s *Store) ledger() (*bun.DB, error) {
	if s.ledgerDB == nil {
		return nil, errNoCapacityDB
	}
	db := s.ledgerDB()
	if db == nil {
		return nil, errNoCapacityDB
	}
	return db, nil
}

const holdColumns = `hold_id, pool, site_id, kind, source_id, generation, starts_at, ends_at, seats, calls, talk_load, overrun`

func scanHolds(rows interface {
	Next() bool
	Scan(...any) error
	Err() error
	Close() error
}) ([]holdRow, error) {
	defer rows.Close()
	var out []holdRow
	for rows.Next() {
		var h holdRow
		if err := rows.Scan(&h.HoldID, &h.Pool, &h.SiteID, &h.Kind, &h.SourceID, &h.Generation,
			&h.Window.Start, &h.Window.End, &h.Load.Seats, &h.Load.Calls, &h.Load.TalkLoad, &h.Overrun); err != nil {
			return nil, err
		}
		h.Window.Start, h.Window.End = h.Window.Start.UTC(), h.Window.End.UTC()
		out = append(out, h)
	}
	return out, rows.Err()
}

// holdsOverlapping returns the pool's holds that overlap the half-open window w:
// a hold that ends at w.Start or starts at w.End does not. The lower bound on
// starts_at is the longest a hold can be, so the query is one index range.
func (s *Store) holdsOverlapping(ctx context.Context, pool string, w callrules.Interval) ([]holdRow, error) {
	db, err := s.ledger()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx,
		`SELECT `+holdColumns+` FROM calls_capacity_holds
		 WHERE pool = ? AND starts_at >= ? AND starts_at < ? AND ends_at > ?
		 ORDER BY starts_at, hold_id`,
		pool, w.Start.Add(-longestHold).UTC(), w.End.UTC(), w.Start.UTC())
	if err != nil {
		return nil, err
	}
	return scanHolds(rows)
}

// putHold writes a hold, replacing the one with the same id (a retry or a
// re-extension is the same row; created_at is kept).
//
// A hold whose end is not after its start, or that is longer than longestHold, is
// refused and nothing is written: holdsOverlapping's one index range would never
// return such a hold for a window starting more than longestHold after its start,
// so capacity checks would undercount.
func (s *Store) putHold(ctx context.Context, h holdRow) error {
	if !h.Window.End.After(h.Window.Start) {
		return fmt.Errorf("calls: hold %s refused: its end is not after its start", h.HoldID)
	}
	if h.Window.End.Sub(h.Window.Start) > longestHold {
		return fmt.Errorf("calls: hold %s refused: its window is longer than the longest hold, %s", h.HoldID, longestHold)
	}
	db, err := s.ledger()
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx,
		`INSERT INTO calls_capacity_holds (`+holdColumns+`)
		 VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		 ON CONFLICT (hold_id) DO UPDATE SET
		   pool = EXCLUDED.pool, site_id = EXCLUDED.site_id, kind = EXCLUDED.kind,
		   source_id = EXCLUDED.source_id, generation = EXCLUDED.generation,
		   starts_at = EXCLUDED.starts_at, ends_at = EXCLUDED.ends_at,
		   seats = EXCLUDED.seats, calls = EXCLUDED.calls, talk_load = EXCLUDED.talk_load,
		   overrun = EXCLUDED.overrun`,
		h.HoldID, h.Pool, h.SiteID, h.Kind, h.SourceID, h.Generation,
		h.Window.Start.UTC(), h.Window.End.UTC(), h.Load.Seats, h.Load.Calls, h.Load.TalkLoad, h.Overrun)
	return err
}

// deleteHold removes a hold; a hold already gone is not an error.
func (s *Store) deleteHold(ctx context.Context, holdID string) error {
	db, err := s.ledger()
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `DELETE FROM calls_capacity_holds WHERE hold_id = ?`, holdID)
	return err
}

// setHoldTalkLoad changes a hold's talk load (the host stopped transcription).
func (s *Store) setHoldTalkLoad(ctx context.Context, holdID string, talk int) error {
	db, err := s.ledger()
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `UPDATE calls_capacity_holds SET talk_load = ? WHERE hold_id = ?`, talk, holdID)
	return err
}

// extendHold moves a hold's end (an open-ended room is extended while it is open)
// and keeps the longest-hold invariant itself: starts_at moves forward to the later
// of its current value and (end - longestHold), in the same UPDATE. Moving the start
// is safe because capacity decisions only ever ask about windows from now on, so the
// part of an open room's hold further back than the longest hold is history that no
// decision reads. Without it, repeated extension would push ends_at past
// starts_at + longestHold and holdsOverlapping would silently omit the hold.
func (s *Store) extendHold(ctx context.Context, holdID string, end time.Time) error {
	db, err := s.ledger()
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx, `UPDATE calls_capacity_holds SET ends_at = ?, starts_at = GREATEST(starts_at, ?::timestamptz) WHERE hold_id = ?`,
		end.UTC(), end.Add(-longestHold).UTC(), holdID)
	return err
}

// holdsPage lists holds in hold_id order after the given id (empty for the first
// page), for the sweeps that walk the whole ledger. Each carries its CreatedAt.
func (s *Store) holdsPage(ctx context.Context, after string, limit int) ([]holdRow, error) {
	db, err := s.ledger()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx,
		`SELECT `+holdColumns+`, created_at FROM calls_capacity_holds WHERE hold_id > ? ORDER BY hold_id LIMIT ?`, after, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []holdRow
	for rows.Next() {
		var h holdRow
		if err := rows.Scan(&h.HoldID, &h.Pool, &h.SiteID, &h.Kind, &h.SourceID, &h.Generation,
			&h.Window.Start, &h.Window.End, &h.Load.Seats, &h.Load.Calls, &h.Load.TalkLoad, &h.Overrun, &h.CreatedAt); err != nil {
			return nil, err
		}
		h.Window.Start, h.Window.End, h.CreatedAt = h.Window.Start.UTC(), h.Window.End.UTC(), h.CreatedAt.UTC()
		out = append(out, h)
	}
	return out, rows.Err()
}

// holdByID is one hold as stored, with its CreatedAt, or nil. Read straight from the
// table, as every hold read is.
func (s *Store) holdByID(ctx context.Context, holdID string) (*holdRow, error) {
	db, err := s.ledger()
	if err != nil {
		return nil, err
	}
	var h holdRow
	rows, err := db.QueryContext(ctx,
		`SELECT `+holdColumns+`, created_at FROM calls_capacity_holds WHERE hold_id = ?`, holdID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	if !rows.Next() {
		return nil, rows.Err()
	}
	if err := rows.Scan(&h.HoldID, &h.Pool, &h.SiteID, &h.Kind, &h.SourceID, &h.Generation,
		&h.Window.Start, &h.Window.End, &h.Load.Seats, &h.Load.Calls, &h.Load.TalkLoad, &h.Overrun, &h.CreatedAt); err != nil {
		return nil, err
	}
	h.Window.Start, h.Window.End, h.CreatedAt = h.Window.Start.UTC(), h.Window.End.UTC(), h.CreatedAt.UTC()
	return &h, rows.Err()
}

// deleteHoldsEndedBefore removes at most limit holds that ended before t and says
// how many went; the caller loops until it returns less than limit.
func (s *Store) deleteHoldsEndedBefore(ctx context.Context, t time.Time, limit int) (int, error) {
	db, err := s.ledger()
	if err != nil {
		return 0, err
	}
	res, err := db.ExecContext(ctx,
		`DELETE FROM calls_capacity_holds WHERE hold_id IN
		   (SELECT hold_id FROM calls_capacity_holds WHERE ends_at < ? ORDER BY ends_at LIMIT ?)`,
		t.UTC(), limit)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	return int(n), err
}

// recordCapacityEvent counts one refusal or warning for reports.
func (s *Store) recordCapacityEvent(ctx context.Context, kind, dimension, siteID string, at time.Time) error {
	db, err := s.ledger()
	if err != nil {
		return err
	}
	_, err = db.ExecContext(ctx,
		`INSERT INTO calls_capacity_events (at, kind, dimension, site_id) VALUES (?, ?, ?, ?)`,
		at.UTC(), kind, dimension, siteID)
	return err
}

// capacityEventCounts counts the events at or after since, keyed by kind, or by
// "kind:dimension" when the event named a dimension.
func (s *Store) capacityEventCounts(ctx context.Context, since time.Time) (map[string]int, error) {
	db, err := s.ledger()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx,
		`SELECT kind, dimension, count(*) FROM calls_capacity_events WHERE at >= ? GROUP BY kind, dimension`, since.UTC())
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int{}
	for rows.Next() {
		var kind, dimension string
		var n int
		if err := rows.Scan(&kind, &dimension, &n); err != nil {
			return nil, err
		}
		key := kind
		if dimension != "" {
			key += ":" + dimension
		}
		out[key] += n
	}
	return out, rows.Err()
}
