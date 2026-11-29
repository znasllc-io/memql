package database

// memory_nodes_chunk_interval.go -- "MemoryNodes" is kept in FOUR-WEEK chunks
// (owner decision, 2026-11-29).
//
// # Why the interval matters to every read
//
// "MemoryNodes" is append-only version history, and almost every read of it is
// "the latest version of ...", which no time bound narrows: the latest version
// of a row can sit in any chunk. So a read plans across EVERY chunk, and every
// chunk carries every index of the table (45 on 2026-11-29). TimescaleDB's
// default interval, which create_hypertable gave every installation, is seven
// days: one more chunk a week, for ever.
//
// Planning time grows FASTER than the chunk count. Measured on TimescaleDB
// 2.27.1 with this schema's indexes, the same latest-row read by id, warm,
// best of nine: 1.4 ms at 5 chunks, 3.9 ms at 16, 49 ms at 54 (a year of
// weekly chunks). Production on 2026-11-29 had 14 chunks and planned that read
// in 4-8 ms warm and 25-57 ms on a new connection, against 2-3 ms to execute
// it; its 2-vCPU database was CPU-saturated with almost no user traffic. Left
// weekly, every read would get slower every week whether or not anybody used
// the installation.
//
// # What changes, and what does not
//
//   - Only chunks created FROM NOW ON are four weeks wide. set_chunk_time_interval
//     updates one catalog row; it rewrites nothing, and every existing chunk
//     keeps its range and its rows
//     (TestAnInstallOnWeeklyChunksMovesToFourWeeksAndKeepsItsChunks).
//   - A year then adds 13 chunks instead of 52.
//   - The cost: a chunk is four times larger, so its indexes are too, and the
//     nightly closed-chunk compaction (reclaimClosedChunkSpace) rewrites a
//     bigger chunk, less often. The same width helps there as well: a row
//     deleted while its chunk is still the open one leaves space the next
//     inserts reuse, and a chunk open for four weeks covers every retention
//     window shorter than that.
//   - "SecretMemoryNodes" keeps what it had. Nobody decided anything for the
//     table that holds secrets, and it has no chunks to speak of.
//
// # Where it is applied, and why not in a migration
//
// In the post-migration hook, after the conversion, on every boot -- the place
// and the reason memory_nodes_compression.go gives: on a fresh install the
// migration set runs BEFORE "MemoryNodes" is a hypertable, so a migration could
// not set it there, and an applied migration never runs again.
//
// # An operator's own interval is left alone
//
// It acts only when the interval is exactly TimescaleDB's default, the value no
// one chose. Any other value is somebody's decision about their installation
// (TestAnOperatorsOwnChunkIntervalIsLeftAlone), recorded on the status node as
// "left at <interval>: not the default". To choose another width, set it once
// with set_chunk_time_interval and it stays; docs/public/operate/database-platform.md,
// "MemoryNodes chunk interval".
//
// # It never fails the boot
//
// The interval is an optimisation. A refusal (a lock it could not take within
// memoryNodesChunkIntervalLockTimeout, a catalog it could not read) is logged,
// recorded on the status node as "failed: ...", and retried by the next boot.
// Two nodes booting together may both set it; the call is idempotent.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"

	"github.com/uptrace/bun"
)

const (
	// memoryNodesChunkInterval is the width of the chunks "MemoryNodes" creates.
	memoryNodesChunkInterval = "28 days"
	// timescaleDefaultChunkInterval is what create_hypertable gives a table
	// when nobody says otherwise: the only value this file replaces.
	timescaleDefaultChunkInterval = "7 days"
	// memoryNodesChunkIntervalLockTimeout bounds how long the change may wait
	// for a lock, and so how long it could hold later queries behind it.
	memoryNodesChunkIntervalLockTimeout = "2s"
)

// What one boot made of it, as the status node records it.
const (
	chunkIntervalSetThisBoot    = "set to " + memoryNodesChunkInterval
	chunkIntervalAlready        = "already " + memoryNodesChunkInterval
	chunkIntervalNotAHypertable = "skipped: not a hypertable"
	chunkIntervalNoTimescaleDB  = "skipped: TimescaleDB is not installed"
	chunkIntervalFailedPrefix   = "failed: "
)

// ensureMemoryNodesChunkInterval moves "MemoryNodes" from TimescaleDB's default
// chunk interval to memoryNodesChunkInterval and reports what it did.
func ensureMemoryNodesChunkInterval(ctx context.Context, db *bun.DB, logger *slog.Logger) string {
	outcome, err := setMemoryNodesChunkInterval(ctx, db)
	if logger != nil {
		switch {
		case err != nil:
			logger.Warn("MemoryNodes chunk interval not set on this boot; the next boot tries again",
				"table", memoryNodesTableName, "want", memoryNodesChunkInterval, "error", err)
		case outcome == chunkIntervalSetThisBoot:
			logger.Info("MemoryNodes chunk interval set; chunks created from now on are this wide and existing chunks are unchanged",
				"table", memoryNodesTableName, "interval", memoryNodesChunkInterval, "was", timescaleDefaultChunkInterval)
		}
	}
	if err != nil {
		return chunkIntervalFailedPrefix + err.Error()
	}
	return outcome
}

func setMemoryNodesChunkInterval(ctx context.Context, db *bun.DB) (string, error) {
	if db == nil {
		return "", errors.New("no database handle")
	}
	var installed bool
	if err := db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM pg_extension WHERE extname = 'timescaledb')`).Scan(&installed); err != nil {
		return "", fmt.Errorf("check for the timescaledb extension: %w", err)
	}
	if !installed {
		return chunkIntervalNoTimescaleDB, nil
	}
	// The table is matched by the relation its quoted name RESOLVES to on this
	// connection, never by bare name, for hypertableCompression's reason.
	var wanted, isDefault bool
	var current string
	err := db.QueryRowContext(ctx, `
		SELECT d.time_interval = ?::interval, d.time_interval = ?::interval, d.time_interval::text
		  FROM timescaledb_information.dimensions AS d
		  JOIN pg_class AS c ON c.oid = to_regclass(?)
		  JOIN pg_namespace AS n ON n.oid = c.relnamespace
		 WHERE d.hypertable_schema = n.nspname
		   AND d.hypertable_name = c.relname
		   AND d.dimension_number = 1`,
		memoryNodesChunkInterval, timescaleDefaultChunkInterval, quoteIdentifier(memoryNodesTableName)).
		Scan(&wanted, &isDefault, &current)
	if errors.Is(err, sql.ErrNoRows) {
		return chunkIntervalNotAHypertable, nil
	}
	if err != nil {
		return "", fmt.Errorf("read the hypertable's dimension: %w", err)
	}
	switch {
	case wanted:
		return chunkIntervalAlready, nil
	case !isDefault:
		return "left at " + current + ": not the default", nil
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }() // no-op once Commit succeeds
	if _, err := tx.ExecContext(ctx, "SET LOCAL lock_timeout = '"+memoryNodesChunkIntervalLockTimeout+"'"); err != nil {
		return "", err
	}
	if _, err := tx.ExecContext(ctx, `SELECT set_chunk_time_interval(to_regclass(?), ?::interval)`,
		quoteIdentifier(memoryNodesTableName), memoryNodesChunkInterval); err != nil {
		return "", fmt.Errorf("set_chunk_time_interval: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return chunkIntervalSetThisBoot, nil
}
