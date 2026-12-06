package memql

// session_account_retention.go -- REMOVE THE SESSION ROW, KEEP THE PERSON'S
// LAST ACCOUNT (account switching, Task 1.9).
//
// session_account is useful only while its v1:identity:authSession stands. This
// daily pass removes rows whose LATEST session version proves that the session
// ended at least 24 hours ago: revoked, past expiresAt, past the configured
// idle limit, or past the configured absolute limit. The limits are identity's,
// supplied by the app; the absolute rule uses firstAuthenticatedAt and falls
// back to the session row's createdAt exactly as the refresh path does. The
// safety window keeps an expiry-boundary refresh out of deletion, and every
// DELETE carries a latest-version fence in case one commits during the sweep.
//
// A missing session row or malformed JSON/timestamp is NOT evidence of an ended
// session. It stays for a later pass. This matters during a rolling deploy and
// after a restore: guessing from unreadable data would erase a live session's
// choice while saying nothing about whether its credential stands.
//
// account_last_used is deliberately untouched. It is a person's preference for
// their NEXT session, not state belonging to the session that just ended.
//
// MULTI-NODE. The job runs on every identity replica, but one transaction takes
// a PostgreSQL advisory xact lock before reading anything. A replica that does
// not get the lease skips; a holder that crashes releases it automatically.
// Batches bound each read, while the single transaction makes one sweep atomic
// and holds the lease until the work commits. Only session_account is deleted;
// no graph row, graph event or subscriber notification is involved.
//
// Regression tests: session_account_retention_db_test.go.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"
)

const (
	defaultSessionAccountRetentionInterval  = 24 * time.Hour
	defaultSessionAccountRetentionBatchSize = 1000

	// sessionAccountRetentionSafetyWindow keeps a recently-ended session's row
	// for 24 hours after the end condition. Refresh can validate just before an
	// expiry boundary and commit just after it; deleting only long-ended rows
	// keeps that ordinary race away from retention. The latest-version fence in
	// deleteEndedSessionAccounts covers a refresh landing during the sweep.
	sessionAccountRetentionSafetyWindow = 24 * time.Hour

	// sessionAccountRetentionLeaseKey is a stable cluster-wide lock name in
	// PostgreSQL's bigint advisory-lock namespace ("memql_SA"). Do not reuse or
	// change it: replicas running adjacent releases must exclude one another.
	sessionAccountRetentionLeaseKey int64 = 0x6d656d716c5f5341
)

// SessionAccountPruner removes session_account rows of ended sessions. DB must
// resolve the direct handle: the lease and every statement of its sweep must
// stay on one PostgreSQL transaction, which a transaction-mode pooler cannot
// promise across separate transactions.
type SessionAccountPruner struct {
	DB func() *sql.DB

	// IdleTimeout and MaxAge are identity's current session limits. Zero or a
	// negative value disables that limit, matching identity's refresh rules.
	IdleTimeout time.Duration
	MaxAge      time.Duration

	// Interval defaults to daily. BatchSize defaults to 1000 session rows.
	Interval  time.Duration
	BatchSize int
	Logger    *slog.Logger

	// Now is injectable for tests. Nil uses the current UTC time.
	Now func() time.Time

	// beforeDelete is a test-only seam for a refresh committing between a
	// batch read and its DELETE. It is nil in production.
	beforeDelete func()
}

// Run sweeps immediately and then on every Interval until ctx ends. The
// immediate pass matters on a pod that restarts more often than the interval.
func (p *SessionAccountPruner) Run(ctx context.Context) {
	p.sweep(ctx)
	ticker := time.NewTicker(p.interval())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			p.sweep(ctx)
		}
	}
}

// PruneOnce performs one leased sweep and returns the number of removed
// session_account rows. Another replica holding the lease is a clean skip, not
// an error. Any statement error rolls the whole sweep back.
func (p *SessionAccountPruner) PruneOnce(ctx context.Context) (int64, error) {
	deleted, _, err := p.pruneOnce(ctx)
	return deleted, err
}

func (p *SessionAccountPruner) sweep(ctx context.Context) {
	started := p.now()
	deleted, leased, err := p.pruneOnce(ctx)
	if errors.Is(err, context.Canceled) {
		return
	}
	if err != nil {
		p.log().Warn("session account retention sweep failed",
			slog.String("error", err.Error()), slog.String("component", "identity"))
		return
	}
	if !leased {
		p.log().Info("session account retention lease held by another replica",
			slog.String("component", "identity"))
		return
	}
	// Include the zero-row run: otherwise an idle table and a job that never
	// ran are indistinguishable to an operator reading the logs.
	p.log().Info("session account retention sweep",
		slog.Int64("deleted", deleted), slog.Duration("took", p.now().Sub(started)),
		slog.String("component", "identity"))
}

func (p *SessionAccountPruner) pruneOnce(ctx context.Context) (deleted int64, leased bool, err error) {
	if err := ctx.Err(); err != nil {
		return 0, false, err
	}
	if p.DB == nil {
		return 0, false, errors.New("session account retention: no database handle")
	}
	db := p.DB()
	if db == nil {
		return 0, false, errors.New("session account retention: database handle is nil")
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return 0, false, fmt.Errorf("session account retention: begin: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if err := tx.QueryRowContext(ctx, `SELECT pg_try_advisory_xact_lock($1)`, sessionAccountRetentionLeaseKey).Scan(&leased); err != nil {
		return 0, false, fmt.Errorf("session account retention: acquire lease: %w", err)
	}
	if !leased {
		return 0, false, nil
	}

	now := p.now()
	cursor := ""
	limit := p.batchSize()
	var unreadable int64
	for {
		if err := ctx.Err(); err != nil {
			return 0, true, err
		}
		batch, err := readSessionAccountRetentionBatch(ctx, tx, cursor, limit)
		if err != nil {
			return 0, true, err
		}
		ended := make([]sessionAccountRetentionCandidate, 0, len(batch))
		for _, candidate := range batch {
			isEnded, bad := sessionAccountRetentionEnded(candidate.payload, now, p.IdleTimeout, p.MaxAge)
			if bad {
				unreadable++
			}
			if isEnded {
				ended = append(ended, candidate)
			}
		}
		if len(ended) > 0 {
			if p.beforeDelete != nil {
				p.beforeDelete()
			}
			n, err := deleteEndedSessionAccounts(ctx, tx, ended)
			if err != nil {
				return 0, true, err
			}
			deleted += n
		}
		if len(batch) < limit {
			break
		}
		cursor = batch[len(batch)-1].sessionID
	}
	if unreadable > 0 {
		p.log().Warn("session account retention kept rows with unreadable session data",
			slog.Int64("rows", unreadable), slog.String("component", "identity"))
	}
	if err := tx.Commit(); err != nil {
		return 0, true, fmt.Errorf("session account retention: commit: %w", err)
	}
	return deleted, true, nil
}

type sessionAccountRetentionCandidate struct {
	sessionID string
	payload   []byte
	version   time.Time
}

// readSessionAccountRetentionBatch reads a keyset page. The lateral join sees
// only the newest authSession version, in either the bare spelling a first
// token carries or the canonical spelling a refreshed token carries. An older
// revocation or expiry must not delete a session whose newest version stands.
//
// staged-data: MUST-NOT-GATE -- authSession is engine-owned identity state,
// not promoted authoring data. Gating this read could hide an ended session
// and leave its session_account row permanently unprunable, while withholding
// no data from a caller: the sweep alone sees the payload.
func readSessionAccountRetentionBatch(ctx context.Context, tx *sql.Tx, after string, limit int) ([]sessionAccountRetentionCandidate, error) {
	rows, err := tx.QueryContext(ctx, `
SELECT sa.session_id, latest.payload, latest."createdAt"
  FROM session_account sa
  LEFT JOIN LATERAL (
    SELECT n.payload, n."createdAt"
      FROM "MemoryNodes" n
     WHERE n.concept = 'v1:identity:authSession'
       AND n.id IN (sa.session_id, 'v1:identity:authSession:' || sa.session_id)
     ORDER BY n."createdAt" DESC
     LIMIT 1
  ) latest ON true
 WHERE sa.session_id > $1
 ORDER BY sa.session_id
 LIMIT $2`, after, limit)
	if err != nil {
		return nil, fmt.Errorf("session account retention: read batch: %w", err)
	}
	defer rows.Close()
	var out []sessionAccountRetentionCandidate
	for rows.Next() {
		var candidate sessionAccountRetentionCandidate
		var version sql.NullTime
		if err := rows.Scan(&candidate.sessionID, &candidate.payload, &version); err != nil {
			return nil, fmt.Errorf("session account retention: scan batch: %w", err)
		}
		candidate.version = version.Time
		out = append(out, candidate)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("session account retention: iterate batch: %w", err)
	}
	return out, nil
}

// sessionAccountRetentionEnded mirrors refresh/rotate.go's end conditions,
// then waits one safety window before calling the row disposable. The second
// return reports malformed evidence. It does not veto a different, well-formed
// condition that independently proves the session ended.
func sessionAccountRetentionEnded(payload []byte, now time.Time, idleTimeout, maxAge time.Duration) (ended, unreadable bool) {
	if len(payload) == 0 {
		// No authSession row is unknown, not ended. Never infer deletion from it.
		return false, false
	}
	var row struct {
		RevokedAt          string `json:"revokedAt"`
		ExpiresAt          string `json:"expiresAt"`
		LastRefreshedAt    string `json:"lastRefreshedAt"`
		FirstAuthenticated string `json:"firstAuthenticatedAt"`
		CreatedAt          string `json:"createdAt"`
	}
	if err := json.Unmarshal(payload, &row); err != nil {
		return false, true
	}

	if strings.TrimSpace(row.RevokedAt) != "" {
		revoked, ok := parseSessionAccountRetentionTime(row.RevokedAt)
		if !ok {
			unreadable = true
		} else if now.After(revoked.Add(sessionAccountRetentionSafetyWindow)) {
			return true, false
		}
	}
	if strings.TrimSpace(row.ExpiresAt) != "" {
		expires, ok := parseSessionAccountRetentionTime(row.ExpiresAt)
		if !ok {
			unreadable = true
		} else if now.After(expires.Add(sessionAccountRetentionSafetyWindow)) {
			return true, unreadable
		}
	}
	if idleTimeout > 0 && strings.TrimSpace(row.LastRefreshedAt) != "" {
		last, ok := parseSessionAccountRetentionTime(row.LastRefreshedAt)
		if !ok {
			unreadable = true
		} else if now.After(last.Add(idleTimeout).Add(sessionAccountRetentionSafetyWindow)) {
			return true, unreadable
		}
	}
	if maxAge > 0 {
		first, ok := parseSessionAccountRetentionTime(row.FirstAuthenticated)
		if strings.TrimSpace(row.FirstAuthenticated) != "" && !ok {
			unreadable = true
		}
		if !ok {
			// Phase 1 rows did not stamp firstAuthenticatedAt. Refresh reuses
			// createdAt; use that same stored field, never the version time of
			// the latest refresh (which would restart the 90-day clock).
			first, ok = parseSessionAccountRetentionTime(row.CreatedAt)
			if strings.TrimSpace(row.CreatedAt) != "" && !ok {
				unreadable = true
			}
		}
		if ok && now.After(first.Add(maxAge).Add(sessionAccountRetentionSafetyWindow)) {
			return true, unreadable
		}
	}
	return false, unreadable
}

func parseSessionAccountRetentionTime(value string) (time.Time, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, false
	}
	parsed, err := time.Parse(time.RFC3339Nano, value)
	return parsed, err == nil
}

func deleteEndedSessionAccounts(ctx context.Context, tx *sql.Tx, candidates []sessionAccountRetentionCandidate) (int64, error) {
	// The version fence is part of the DELETE, not another read before it. A
	// refresh that commits ANY newer authSession version between the batch read
	// and this statement makes the candidate ineligible. The next pass judges
	// that new version instead of deleting a renewed session's account.
	//
	// staged-data: MUST-NOT-GATE -- this fence must see EVERY newer identity
	// version. Hiding one would delete a renewed session's account row; the
	// sweep returns no graph data to any caller.
	//
	// Explicit value pairs rather than a Go slice parameter: pgdriver does not
	// encode a bare []string as a PostgreSQL array. One batch stays far below
	// the protocol's parameter limit.
	var statement strings.Builder
	args := make([]any, 0, 2*len(candidates))
	statement.WriteString(`DELETE FROM session_account AS sa USING (VALUES `)
	for i, candidate := range candidates {
		if i > 0 {
			statement.WriteByte(',')
		}
		fmt.Fprintf(&statement, "($%d,$%d)", 2*i+1, 2*i+2)
		args = append(args, candidate.sessionID, candidate.version)
	}
	statement.WriteString(`) AS candidates(session_id, latest_version)
WHERE sa.session_id = candidates.session_id
  AND NOT EXISTS (
    SELECT 1
      FROM "MemoryNodes" AS n
     WHERE n.concept = 'v1:identity:authSession'
       AND n.id IN (sa.session_id, 'v1:identity:authSession:' || sa.session_id)
       AND n."createdAt" > candidates.latest_version::timestamptz
  )`)
	result, err := tx.ExecContext(ctx, statement.String(), args...)
	if err != nil {
		return 0, fmt.Errorf("session account retention: delete ended sessions: %w", err)
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("session account retention: deleted count: %w", err)
	}
	return deleted, nil
}

func (p *SessionAccountPruner) interval() time.Duration {
	if p.Interval <= 0 {
		return defaultSessionAccountRetentionInterval
	}
	return p.Interval
}

func (p *SessionAccountPruner) batchSize() int {
	if p.BatchSize <= 0 {
		return defaultSessionAccountRetentionBatchSize
	}
	return p.BatchSize
}

func (p *SessionAccountPruner) now() time.Time {
	if p.Now != nil {
		return p.Now().UTC()
	}
	return time.Now().UTC()
}

func (p *SessionAccountPruner) log() *slog.Logger {
	if p.Logger != nil {
		return p.Logger
	}
	return slog.Default()
}
