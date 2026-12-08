package memql

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"log/slog"
	"testing"
	"time"

	"github.com/znasllc-io/memql/core/id"
)

// Real migrated tables and real MemoryNodes versions: the property under test
// is which stored sessions the sweep judges ended, not a fake storage interface.
func retentionTestLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func retentionFields(now time.Time, changes map[string]any) map[string]any {
	row := map[string]any{
		"revokedAt":            "",
		"expiresAt":            now.Add(24 * time.Hour).Format(time.RFC3339Nano),
		"lastRefreshedAt":      now.Format(time.RFC3339Nano),
		"firstAuthenticatedAt": now.Format(time.RFC3339Nano),
		"createdAt":            now.Format(time.RFC3339Nano),
	}
	for key, value := range changes {
		row[key] = value
	}
	return row
}

type retentionSessionSeed struct {
	name      string
	canonical bool
	ended     bool
	versions  []map[string]any
}

func seedRetentionSession(t *testing.T, db *sql.DB, suffix string, seed retentionSessionSeed, now time.Time) string {
	t.Helper()
	sessionID := "sess-" + seed.name + "-" + suffix
	if _, err := db.ExecContext(context.Background(), `
INSERT INTO session_account (session_id, user_id, account_id, set_by, set_at, node_id)
VALUES ($1, $2, 'client', 'chosen', $3, 'node-a')`, sessionID, "person-"+suffix, now); err != nil {
		t.Fatalf("session_account %s: %v", seed.name, err)
	}
	for i, fields := range seed.versions {
		storedID := sessionID
		if seed.canonical {
			storedID = "v1:identity:authSession:" + sessionID
		}
		payload := map[string]any{"id": storedID}
		for key, value := range fields {
			payload[key] = value
		}
		encoded, err := json.Marshal(payload)
		if err != nil {
			t.Fatal(err)
		}
		versionAt := now.Add(-time.Hour).Add(time.Duration(i) * time.Second)
		if _, err := db.ExecContext(context.Background(), `
INSERT INTO "MemoryNodes" (id, "createdAt", "createdBy", schema, payload, metadata, "type", concept)
VALUES ($1, $2, 'test', '{}'::jsonb, $3::jsonb, '{}'::jsonb, 'object', 'v1:identity:authSession')`, storedID, versionAt, string(encoded)); err != nil {
			t.Fatalf("authSession %s version %d: %v", seed.name, i, err)
		}
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM session_account WHERE session_id = $1`, sessionID)
		_, _ = db.Exec(`DELETE FROM "MemoryNodes" WHERE concept = 'v1:identity:authSession' AND id IN ($1, $2)`, sessionID, "v1:identity:authSession:"+sessionID)
	})
	return sessionID
}

func retentionSessionExists(t *testing.T, db *sql.DB, sessionID string) bool {
	t.Helper()
	var count int
	if err := db.QueryRow(`SELECT count(*) FROM session_account WHERE session_id = $1`, sessionID).Scan(&count); err != nil {
		t.Fatal(err)
	}
	return count == 1
}

func TestSessionAccountRetentionDeletesOnlyEndedSessionsAndKeepsLastAccount(t *testing.T) {
	engine := sessionAccountCast(t)
	db := engine.database().DB
	suffix := id.NewShortId()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	live := func(changes map[string]any) map[string]any { return retentionFields(now, changes) }

	seeds := []retentionSessionSeed{
		// The malformed row sorts first: it must not block the valid expired
		// rows behind it or become evidence of an ended session itself.
		{name: "a-malformed", versions: []map[string]any{live(map[string]any{"expiresAt": "not-a-timestamp"})}},
		{name: "b-revoked", canonical: true, ended: true, versions: []map[string]any{
			live(nil),
			live(map[string]any{"revokedAt": now.Add(-25 * time.Hour).Format(time.RFC3339Nano)}),
		}},
		{name: "c-latest-live", versions: []map[string]any{
			live(map[string]any{"revokedAt": now.Add(-25 * time.Hour).Format(time.RFC3339Nano)}),
			live(nil),
		}},
		{name: "d-expired", ended: true, versions: []map[string]any{live(map[string]any{
			"expiresAt": now.Add(-25 * time.Hour).Format(time.RFC3339Nano),
		})}},
		// Recently expired is still within the safety window: a refresh that
		// validated just before the deadline must not lose the account choice.
		{name: "d2-recently-ended", versions: []map[string]any{live(map[string]any{
			"expiresAt": now.Add(-time.Minute).Format(time.RFC3339Nano),
		})}},
		{name: "e-idle", ended: true, versions: []map[string]any{live(map[string]any{
			"lastRefreshedAt": now.Add(-15*24*time.Hour - 25*time.Hour).Format(time.RFC3339Nano),
		})}},
		{name: "f-max-age", ended: true, versions: []map[string]any{live(map[string]any{
			"firstAuthenticatedAt": now.Add(-90*24*time.Hour - 25*time.Hour).Format(time.RFC3339Nano),
		})}},
		{name: "g-max-created-at", ended: true, versions: []map[string]any{live(map[string]any{
			"firstAuthenticatedAt": "",
			"createdAt":            now.Add(-90*24*time.Hour - 25*time.Hour).Format(time.RFC3339Nano),
		})}},
		{name: "h-live", versions: []map[string]any{live(nil)}},
		{name: "i-missing-session-row"},
		{name: "j-no-idle-stamp", versions: []map[string]any{live(map[string]any{"lastRefreshedAt": ""})}},
		{name: "k-canonical-expired", canonical: true, ended: true, versions: []map[string]any{live(map[string]any{
			"expiresAt": now.Add(-25 * time.Hour).Format(time.RFC3339Nano),
		})}},
	}

	wantDeleted := 0
	for _, seed := range seeds {
		seedRetentionSession(t, db, suffix, seed, now)
		if seed.ended {
			wantDeleted++
		}
	}
	if _, err := db.Exec(`
INSERT INTO account_last_used (user_id, account_id, set_at) VALUES ($1, 'client', $2)
ON CONFLICT (user_id) DO UPDATE SET account_id = EXCLUDED.account_id, set_at = EXCLUDED.set_at`, "person-"+suffix, now); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = db.Exec(`DELETE FROM account_last_used WHERE user_id = $1`, "person-"+suffix) })

	pruner := &SessionAccountPruner{
		DB:          func() *sql.DB { return db },
		IdleTimeout: 14 * 24 * time.Hour,
		MaxAge:      90 * 24 * time.Hour,
		BatchSize:   3,
		Logger:      retentionTestLogger(),
		Now:         func() time.Time { return now },
	}
	deleted, err := pruner.PruneOnce(context.Background())
	if err != nil {
		t.Fatalf("PruneOnce: %v", err)
	}
	if deleted != int64(wantDeleted) {
		t.Errorf("deleted = %d, want %d", deleted, wantDeleted)
	}
	for _, seed := range seeds {
		sessionID := "sess-" + seed.name + "-" + suffix
		if got := retentionSessionExists(t, db, sessionID); got == seed.ended {
			t.Errorf("%s: session row exists = %v, ended = %v", seed.name, got, seed.ended)
		}
	}
	var lastAccount string
	if err := db.QueryRow(`SELECT account_id FROM account_last_used WHERE user_id = $1`, "person-"+suffix).Scan(&lastAccount); err != nil {
		t.Fatalf("account_last_used was not kept: %v", err)
	}
	if lastAccount != "client" {
		t.Errorf("account_last_used = %q, want client", lastAccount)
	}
}

func TestSessionAccountRetentionHonoursTheLease(t *testing.T) {
	engine := sessionAccountCast(t)
	db := engine.database().DB
	suffix := id.NewShortId()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	sessionID := seedRetentionSession(t, db, suffix, retentionSessionSeed{
		name: "lease", ended: true,
		versions: []map[string]any{retentionFields(now, map[string]any{
			"expiresAt": now.Add(-25 * time.Hour).Format(time.RFC3339Nano),
		})},
	}, now)

	holder, err := db.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer holder.Rollback()
	var held bool
	if err := holder.QueryRow(`SELECT pg_try_advisory_xact_lock($1)`, sessionAccountRetentionLeaseKey).Scan(&held); err != nil || !held {
		t.Fatalf("test could not hold the lease: held=%v err=%v", held, err)
	}
	pruner := &SessionAccountPruner{
		DB: func() *sql.DB { return db }, Logger: retentionTestLogger(),
		MaxAge: 90 * 24 * time.Hour, IdleTimeout: 14 * 24 * time.Hour,
		Now: func() time.Time { return now },
	}
	deleted, err := pruner.PruneOnce(context.Background())
	if err != nil || deleted != 0 {
		t.Fatalf("while another replica holds the lease: deleted=%d err=%v", deleted, err)
	}
	if !retentionSessionExists(t, db, sessionID) {
		t.Fatal("a replica that did not hold the lease deleted the session row")
	}
	if err := holder.Rollback(); err != nil {
		t.Fatal(err)
	}
	deleted, err = pruner.PruneOnce(context.Background())
	if err != nil || deleted != 1 {
		t.Fatalf("after the lease was released: deleted=%d err=%v", deleted, err)
	}
	if retentionSessionExists(t, db, sessionID) {
		t.Fatal("the expired row survived once the lease was available")
	}
}

func TestSessionAccountRetentionHonoursDisabledLimits(t *testing.T) {
	engine := sessionAccountCast(t)
	db := engine.database().DB
	suffix := id.NewShortId()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	old := now.Add(-100 * 24 * time.Hour).Format(time.RFC3339Nano)
	sessionID := seedRetentionSession(t, db, suffix, retentionSessionSeed{
		name: "disabled-limits",
		versions: []map[string]any{retentionFields(now, map[string]any{
			"firstAuthenticatedAt": old, "lastRefreshedAt": old,
		})},
	}, now)
	pruner := &SessionAccountPruner{
		DB: func() *sql.DB { return db }, Logger: retentionTestLogger(),
		Now: func() time.Time { return now },
	}
	deleted, err := pruner.PruneOnce(context.Background())
	if err != nil || deleted != 0 {
		t.Fatalf("disabled limits deleted=%d err=%v", deleted, err)
	}
	if !retentionSessionExists(t, db, sessionID) {
		t.Fatal("a disabled idle/absolute limit ended a session")
	}
}

func TestSessionAccountRetentionKeepsMalformedSessionJSON(t *testing.T) {
	engine := sessionAccountCast(t)
	db := engine.database().DB
	suffix := id.NewShortId()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	sessionID := "sess-malformed-json-" + suffix
	if _, err := db.Exec(`INSERT INTO session_account (session_id, user_id, account_id, set_by, set_at) VALUES ($1, 'person', 'client', 'chosen', $2)`, sessionID, now); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO "MemoryNodes" (id, "createdAt", "createdBy", schema, payload, metadata, "type", concept) VALUES ($1, $2, 'test', '{}'::jsonb, '{not-json'::jsonb, '{}'::jsonb, 'object', 'v1:identity:authSession')`, sessionID, now); err == nil {
		t.Fatal("PostgreSQL accepted malformed JSON; the fixture cannot exercise the Go decoder")
	}
	// JSONB quite properly rejects malformed JSON at storage. Exercise the
	// decoder's guard with a JSON string instead: valid JSON, wrong row shape.
	if _, err := db.Exec(`INSERT INTO "MemoryNodes" (id, "createdAt", "createdBy", schema, payload, metadata, "type", concept) VALUES ($1, $2, 'test', '{}'::jsonb, '"not-a-row"'::jsonb, '{}'::jsonb, 'object', 'v1:identity:authSession')`, sessionID, now); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = db.Exec(`DELETE FROM session_account WHERE session_id = $1`, sessionID)
		_, _ = db.Exec(`DELETE FROM "MemoryNodes" WHERE id = $1`, sessionID)
	})
	pruner := &SessionAccountPruner{DB: func() *sql.DB { return db }, Logger: retentionTestLogger(), Now: func() time.Time { return now }}
	if _, err := pruner.PruneOnce(context.Background()); err != nil {
		t.Fatalf("a wrong-shaped session row aborted the sweep: %v", err)
	}
	if !retentionSessionExists(t, db, sessionID) {
		t.Fatal("a wrong-shaped session row was treated as ended")
	}
}

func TestSessionAccountRetentionDoesNotDeleteARefreshThatCommitsDuringTheSweep(t *testing.T) {
	engine := sessionAccountCast(t)
	db := engine.database().DB
	suffix := id.NewShortId()
	now := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	sessionID := seedRetentionSession(t, db, suffix, retentionSessionSeed{
		name: "refresh-race", ended: true,
		versions: []map[string]any{retentionFields(now, map[string]any{
			"expiresAt": now.Add(-25 * time.Hour).Format(time.RFC3339Nano),
		})},
	}, now)

	pruner := &SessionAccountPruner{
		DB: func() *sql.DB { return db }, Logger: retentionTestLogger(),
		Now: func() time.Time { return now },
	}
	pruner.beforeDelete = func() {
		// The old version was selected as long-ended. A refresh commits AFTER
		// that selection but BEFORE the DELETE: the version fence must notice.
		payload, err := json.Marshal(retentionFields(now, nil))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.Exec(`
INSERT INTO "MemoryNodes" (id, "createdAt", "createdBy", schema, payload, metadata, "type", concept)
VALUES ($1, $2, 'test', '{}'::jsonb, $3::jsonb, '{}'::jsonb, 'object', 'v1:identity:authSession')`, sessionID, now, string(payload)); err != nil {
			t.Fatalf("refresh version: %v", err)
		}
	}
	deleted, err := pruner.PruneOnce(context.Background())
	if err != nil {
		t.Fatalf("PruneOnce: %v", err)
	}
	if deleted != 0 {
		t.Errorf("deleted = %d, want 0 after a refresh landed in the selection gap", deleted)
	}
	if !retentionSessionExists(t, db, sessionID) {
		t.Fatal("the session renewed between selection and deletion lost its account row")
	}
}
