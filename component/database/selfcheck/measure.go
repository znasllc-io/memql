package selfcheck

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"
)

// measure.go -- the reads behind each value. Every one is a plain SELECT on the
// catalog or the statistics views, through the check's read-only session.
//
// None reads TimescaleDB's own catalog tables (_timescaledb_catalog): their
// columns changed between the 2.27 and 2.29 the test databases run (the chunk
// table lost schema_name and table_name for relid, chunk_index went away), and
// production upgrades TimescaleDB on its own schedule. Chunks are found through
// pg_inherits, which is how TimescaleDB attaches them, and their creation time
// through timescaledb_information.chunks, its public view.

// The table the check reads, unqualified as the engine names it, so the
// session's search_path decides which (a test points it at a copy).
const hypertable = `'"MemoryNodes"'::regclass`

type shapeReading struct {
	chunks          int
	indexesPerChunk int
}

// measureShape counts the hypertable's chunks and the most indexes any chunk
// carries: a read that names the hypertable is planned over that many.
func measureShape(ctx context.Context, conn *sql.Conn, opts Options) (shapeReading, error) {
	var s shapeReading
	err := readOnly(ctx, conn, opts, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT count(*), coalesce(max(indexes), 0) FROM (
			SELECT (SELECT count(*) FROM pg_index i WHERE i.indrelid = inh.inhrelid) AS indexes
			FROM pg_inherits inh WHERE inh.inhparent = `+hypertable+`) chunks`).Scan(&s.chunks, &s.indexesPerChunk)
	})
	return s, err
}

type usageReading struct {
	unused, unjudged []string
	statsSince       time.Time
}

// indexUsageSQL reads every index of the hypertable with its scans summed over
// its chunk copies, how many copies were matched (-1 when a copy's name could
// belong to more than one index), whether it enforces a constraint, and
// whether it provably existed $1 ago.
//
// HOW A CHUNK'S COPY IS MATCHED TO ITS INDEX. TimescaleDB records the link in
// no catalog a reader can rely on across versions, and names the copy
// <chunk>_<index>, or <chunk id>_<n>_<constraint> for the copy of an index
// that backs a constraint, cut at PostgreSQL's 63 bytes. So a copy is matched
// by that name. Two indexes whose names agree for as long as the cut leaves
// would both claim the same copy; an index with such a copy is marked
// ambiguous and is not judged, whatever its counts say. A copy PostgreSQL had
// to rename on a collision matches no index, so its index's copies fall short
// of the chunk count and judgeUnused does not judge it either.
//
// HOW AN INDEX'S AGE IS PROVEN. PostgreSQL keeps no creation time for an index,
// but object ids are handed out in order, and TimescaleDB records when each
// chunk was created. An index with a lower id than a chunk created at least $1
// ago existed before that chunk, so it has existed at least that long. An index
// built after the newest such chunk cannot be proven old and is not judged; the
// cost is that a new index waits for the next chunk (up to its width, four
// weeks) plus the minimum age. Object ids wrap after about four billion; an
// installation that wrapped would see a new index read as old for one pass of
// the counter, which is centuries of ordinary use away.
//
// timescaledb_information.chunks is read once, for this hypertable's chunks
// only: a lookup per chunk would read the whole view, every hypertable's
// chunks, once for each.
const indexUsageSQL = `
WITH created AS (
  SELECT chunk_schema, chunk_name, chunk_creation_time
  FROM timescaledb_information.chunks
  WHERE format('%I.%I', hypertable_schema, hypertable_name)::regclass = ` + hypertable + `
), chunks AS (
  SELECT c.oid, c.relname, cr.chunk_creation_time AS created
  FROM pg_inherits inh
  JOIN pg_class c ON c.oid = inh.inhrelid
  JOIN pg_namespace n ON n.oid = c.relnamespace
  LEFT JOIN created cr ON cr.chunk_schema = n.nspname AND cr.chunk_name = c.relname
  WHERE inh.inhparent = ` + hypertable + `
), proof AS (
  SELECT max(oid) FILTER (WHERE created <= $1) AS oid FROM chunks
), indexes AS (
  SELECT ic.oid, ic.relname AS name,
         (i.indisunique OR i.indisprimary OR i.indisexclusion
           OR EXISTS (SELECT 1 FROM pg_constraint k WHERE k.conindid = ic.oid)) AS enforces
  FROM pg_index i JOIN pg_class ic ON ic.oid = i.indexrelid
  WHERE i.indrelid = ` + hypertable + `
), matched AS (
  SELECT ix.name, ci.oid AS copy, count(*) OVER (PARTITION BY ci.oid) AS claimants
  FROM chunks ch
  JOIN pg_index ci_index ON ci_index.indrelid = ch.oid
  JOIN pg_class ci ON ci.oid = ci_index.indexrelid
  JOIN indexes ix ON ci.relname = left(ch.relname || '_' || ix.name, 63)
                  OR ci.relname = left(substring(ci.relname from '^[0-9]+_[0-9]+_') || ix.name, 63)
), copies AS (
  SELECT m.name, count(*) AS copies, coalesce(sum(s.idx_scan), 0) AS scans, bool_or(m.claimants > 1) AS ambiguous
  FROM matched m LEFT JOIN pg_stat_user_indexes s ON s.indexrelid = m.copy
  GROUP BY m.name
)
SELECT ix.name,
       coalesce(cp.scans, 0) + coalesce(rs.idx_scan, 0),
       CASE WHEN coalesce(cp.ambiguous, false) THEN -1 ELSE coalesce(cp.copies, 0) END,
       ix.enforces,
       coalesce(proof.oid IS NOT NULL AND ix.oid < proof.oid, false),
       (SELECT count(*) FROM chunks)
FROM indexes ix
LEFT JOIN copies cp USING (name)
LEFT JOIN pg_stat_user_indexes rs ON rs.indexrelid = ix.oid
CROSS JOIN proof
ORDER BY ix.name`

// statisticsSinceSQL is when the statistics an index's scans are counted in
// began. PostgreSQL 15 and later keep them across a clean restart and drop
// them after a crash or a reset: a crash resets the shared statistics
// (pg_stat_bgwriter.stats_reset is then the recovery's instant) and drops the
// per-table ones, and pg_stat_reset() stamps the database's own. The later of
// the two is therefore no earlier than the oldest scan count can be.
const statisticsSinceSQL = `SELECT nullif(greatest(
  coalesce((SELECT stats_reset FROM pg_stat_database WHERE datname = current_database()), '-infinity'::timestamptz),
  coalesce((SELECT stats_reset FROM pg_stat_bgwriter), '-infinity'::timestamptz)), '-infinity'::timestamptz)`

// measureIndexUsage judges which of the hypertable's indexes are unused.
func measureIndexUsage(ctx context.Context, conn *sql.Conn, opts Options) (usageReading, error) {
	var u usageReading
	now := opts.Now().UTC()
	var usage []indexUsage
	chunks := 0
	statsOldEnough := false
	err := readOnly(ctx, conn, opts, func(tx *sql.Tx) error {
		var since sql.NullTime
		if err := tx.QueryRowContext(ctx, statisticsSinceSQL).Scan(&since); err != nil {
			return fmt.Errorf("statistics start: %w", err)
		}
		if since.Valid {
			u.statsSince = since.Time.UTC()
			statsOldEnough = !u.statsSince.After(now.Add(-opts.MinUnusedAge))
		}
		rows, err := tx.QueryContext(ctx, indexUsageSQL, now.Add(-opts.MinUnusedAge))
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var row indexUsage
			if err := rows.Scan(&row.name, &row.scans, &row.copies, &row.enforcesConstraint, &row.oldEnough, &chunks); err != nil {
				return err
			}
			usage = append(usage, row)
		}
		return rows.Err()
	})
	if err != nil {
		return u, err
	}
	u.unused, u.unjudged = judgeUnused(usage, chunks, statsOldEnough)
	return u, nil
}

// Statement statistics states.
const (
	// StatementsAvailable: pg_stat_statements is loaded and readable.
	StatementsAvailable = "available"
	// StatementsNotCreated: the extension does not exist in this database.
	// The check never creates it; an installation turns it on (memql-znas:
	// pg_stat_statements.* parameters, which restart the database once).
	StatementsNotCreated = "not_created"
	// StatementsNotLoaded: the extension exists but the library is not in
	// shared_preload_libraries, so its view refuses every read.
	StatementsNotLoaded = "not_loaded"
	// StatementsUnreadable: the view exists and is loaded but a read failed.
	StatementsUnreadable = "unreadable"
)

// Statements is what pg_stat_statements says about this database's statements
// since its own last reset.
type Statements struct {
	State string
	// TrackPlanning is pg_stat_statements.track_planning. Off, every planning
	// time it reports is zero.
	TrackPlanning bool
	// Since is the view's last reset; zero when unknown.
	Since time.Time
	// Calls, PlanMS and ExecMS are summed over every statement.
	Calls, PlanMS, ExecMS float64
	// Top are the most expensive statements by planning plus execution time.
	Top []Statement
}

// Statement is one normalized statement: pg_stat_statements replaces its
// constants with $n, so its text carries no value a caller sent.
type Statement struct {
	Calls, PlanMS, ExecMS float64
	Query                 string
}

// sqlstateNotInPrerequisiteState is what the view answers when the library is
// not preloaded ("pg_stat_statements must be loaded via
// shared_preload_libraries").
const sqlstateNotInPrerequisiteState = "55000"

// measureStatements reads pg_stat_statements when it is there. A missing
// extension or library is a state, not a failure: the check says so and goes
// on. Only an unexpected failure to read a loaded view is returned.
func measureStatements(ctx context.Context, conn *sql.Conn, opts Options) (Statements, error) {
	var schema string
	err := readOnly(ctx, conn, opts, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT n.nspname FROM pg_extension e JOIN pg_namespace n ON n.oid = e.extnamespace
			WHERE e.extname = 'pg_stat_statements'`).Scan(&schema)
	})
	if errors.Is(err, sql.ErrNoRows) {
		return Statements{State: StatementsNotCreated}, nil
	}
	if err != nil {
		return Statements{State: StatementsUnreadable}, err
	}
	view := quoteIdent(schema) + ".pg_stat_statements"
	thisDatabase := ` WHERE dbid = (SELECT oid FROM pg_database WHERE datname = current_database())`
	s := Statements{State: StatementsAvailable}
	err = readOnly(ctx, conn, opts, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT coalesce(sum(calls), 0), coalesce(sum(total_plan_time), 0), coalesce(sum(total_exec_time), 0)
			FROM `+view+thisDatabase).Scan(&s.Calls, &s.PlanMS, &s.ExecMS)
	})
	if sqlState(err) == sqlstateNotInPrerequisiteState {
		return Statements{State: StatementsNotLoaded}, nil
	}
	if err != nil {
		return Statements{State: StatementsUnreadable}, err
	}
	// The view's own reset time is from extension version 1.9 (PostgreSQL 14);
	// an older one simply has none, which is not a failure of the reading.
	_ = readOnly(ctx, conn, opts, func(tx *sql.Tx) error {
		var since sql.NullTime
		if err := tx.QueryRowContext(ctx, `SELECT stats_reset FROM `+quoteIdent(schema)+`.pg_stat_statements_info`).Scan(&since); err == nil && since.Valid {
			s.Since = since.Time.UTC()
		}
		return nil
	})
	err = readOnly(ctx, conn, opts, func(tx *sql.Tx) error {
		var track sql.NullString
		if err := tx.QueryRowContext(ctx, `SELECT current_setting('pg_stat_statements.track_planning', true)`).Scan(&track); err != nil {
			return err
		}
		s.TrackPlanning = track.String == "on"
		rows, err := tx.QueryContext(ctx, `SELECT calls, total_plan_time, total_exec_time, query FROM `+view+thisDatabase+`
			ORDER BY total_plan_time + total_exec_time DESC LIMIT $1`, opts.TopStatements)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var st Statement
			var query sql.NullString
			if err := rows.Scan(&st.Calls, &st.PlanMS, &st.ExecMS, &query); err != nil {
				return err
			}
			st.Query = statementText(query.String)
			s.Top = append(s.Top, st)
		}
		return rows.Err()
	})
	return s, err
}

// sessionsOpened reads how many sessions this database has had established
// (pg_stat_database.sessions, PostgreSQL 14 and later) and when, by the real
// clock: the window is waited, not judged.
func sessionsOpened(ctx context.Context, conn *sql.Conn, opts Options) (float64, time.Time, error) {
	var sessions float64
	err := readOnly(ctx, conn, opts, func(tx *sql.Tx) error {
		return tx.QueryRowContext(ctx, `SELECT sessions FROM pg_stat_database WHERE datname = current_database()`).Scan(&sessions)
	})
	return sessions, time.Now(), err
}

// sessionsOpenedSince waits until opts.ChurnWindow has passed since the first
// count, reads it again, and returns the new sessions a minute. The check's
// own session was opened before the first count, so it is not among them; a
// monitor that connects to this database during the window is.
func sessionsOpenedSince(ctx context.Context, conn *sql.Conn, opts Options, from float64, at time.Time) (float64, error) {
	if wait := time.Until(at.Add(opts.ChurnWindow)); wait > 0 {
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return 0, ctx.Err()
		case <-timer.C:
		}
	}
	to, now, err := sessionsOpened(ctx, conn, opts)
	if err != nil {
		return 0, err
	}
	minutes := now.Sub(at).Minutes()
	if minutes <= 0 {
		return 0, errors.New("no time passed between the two counts")
	}
	return (to - from) / minutes, nil
}

func quoteIdent(name string) string {
	quoted := `"`
	for _, r := range name {
		if r == '"' {
			quoted += `""`
			continue
		}
		quoted += string(r)
	}
	return quoted + `"`
}

// sqlState is a PostgreSQL error's SQLSTATE, or "" for any other error.
func sqlState(err error) string {
	var pgErr interface{ Field(byte) string }
	if errors.As(err, &pgErr) {
		return pgErr.Field('C')
	}
	return ""
}
