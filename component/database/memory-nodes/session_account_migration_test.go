package memoryNodes

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/uptrace/bun/driver/pgdriver"
)

// TestSessionAccountMigrationRoundTrips runs the session-account migration both
// ways inside a transaction that is rolled back, over TEMPORARY copies of the
// two tables (CREATE TABLE becomes CREATE TEMP TABLE, so a database that already
// ran the migration is not disturbed and nothing is left behind). Up creates
// session_account and account_last_used with their columns, primary keys, the
// set_by CHECK and the user_id index; down removes both.
func TestSessionAccountMigrationRoundTrips(t *testing.T) {
	dsn := os.Getenv("MEMQL_DATABASE_DSN")
	if dsn == "" {
		if os.Getenv("MEMQL_REQUIRE_DB") == "1" {
			t.Fatal("MEMQL_DATABASE_DSN is required")
		}
		t.Skip("requires Postgres")
	}
	read := func(name string) string {
		t.Helper()
		b, err := os.ReadFile("migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
	up := strings.ReplaceAll(read("20261201100000_session_account.up.sql"), "CREATE TABLE", "CREATE TEMP TABLE")
	down := read("20261201100000_session_account.down.sql")

	db := sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dsn)))
	defer db.Close()
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	// One connection for the whole test: temporary tables belong to it.
	conn, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	exec := func(q string, args ...any) error {
		_, err := tx.ExecContext(ctx, q, args...)
		return err
	}
	mustExec := func(q string, args ...any) {
		t.Helper()
		if err := exec(q, args...); err != nil {
			t.Fatalf("%v\n%s", err, q)
		}
	}
	// columns lists "name type [not null] [default]" for a temporary table, in
	// declaration order, or "" when the table does not exist.
	columns := func(table string) string {
		t.Helper()
		var out sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT string_agg(attname || ' ' || format_type(atttypid, atttypmod) ||
				CASE WHEN attnotnull THEN ' not null' ELSE '' END || CASE WHEN atthasdef THEN ' default' ELSE '' END, ', ' ORDER BY attnum)
			FROM pg_attribute WHERE attrelid = to_regclass('pg_temp.' || $1) AND attnum > 0 AND NOT attisdropped`, table).Scan(&out)
		if err != nil {
			t.Fatal(err)
		}
		return out.String
	}
	primaryKey := func(table string) string {
		t.Helper()
		var out sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT string_agg(a.attname, ',' ORDER BY a.attnum) FROM pg_index i
			JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY (i.indkey)
			WHERE i.indrelid = to_regclass('pg_temp.' || $1) AND i.indisprimary`, table).Scan(&out)
		if err != nil {
			t.Fatal(err)
		}
		return out.String
	}
	userIndex := func() string {
		t.Helper()
		var out sql.NullString
		err := tx.QueryRowContext(ctx, `SELECT string_agg(a.attname, ',' ORDER BY a.attnum) FROM pg_index i
			JOIN pg_class c ON c.oid = i.indexrelid
			JOIN pg_attribute a ON a.attrelid = i.indrelid AND a.attnum = ANY (i.indkey)
			WHERE i.indrelid = to_regclass('pg_temp.session_account') AND NOT i.indisprimary AND c.relname = 'session_account_user_idx'`).Scan(&out)
		if err != nil {
			t.Fatal(err)
		}
		return out.String
	}

	for _, table := range []string{"session_account", "account_last_used"} {
		if got := columns(table); got != "" {
			t.Fatalf("%s must not exist before up, got %q", table, got)
		}
	}

	mustExec(up)
	const wantSession = "session_id text not null, user_id text not null, account_id text not null default, set_by text not null, set_at timestamp with time zone not null, node_id text not null default"
	if got := columns("session_account"); got != wantSession {
		t.Fatalf("session_account columns:\n got %s\nwant %s", got, wantSession)
	}
	const wantLast = "user_id text not null, account_id text not null, set_at timestamp with time zone not null"
	if got := columns("account_last_used"); got != wantLast {
		t.Fatalf("account_last_used columns:\n got %s\nwant %s", got, wantLast)
	}
	if got := primaryKey("session_account"); got != "session_id" {
		t.Fatalf("session_account primary key: got %q", got)
	}
	if got := primaryKey("account_last_used"); got != "user_id" {
		t.Fatalf("account_last_used primary key: got %q", got)
	}
	if got := userIndex(); got != "user_id" {
		t.Fatalf("session_account must be indexed on user_id, got %q", got)
	}

	// The three set_by values are admitted, and the account and node default to ''.
	for _, by := range []string{"default", "chosen", "door"} {
		mustExec(`INSERT INTO session_account(session_id, user_id, set_by, set_at) VALUES ($1, 'u1', $1, now())`, by)
	}
	var account, node string
	if err := tx.QueryRowContext(ctx, `SELECT account_id, node_id FROM session_account WHERE session_id = 'door'`).Scan(&account, &node); err != nil {
		t.Fatal(err)
	}
	if account != "" || node != "" {
		t.Fatalf("account_id and node_id default to empty, got %q and %q", account, node)
	}
	// A refused insert aborts the transaction, so it runs under a savepoint.
	mustExec(`SAVEPOINT bad`)
	if err := exec(`INSERT INTO session_account(session_id, user_id, set_by, set_at) VALUES ('s-other', 'u1', 'other', now())`); err == nil {
		t.Fatal("set_by 'other' must be refused by the CHECK constraint")
	}
	mustExec(`ROLLBACK TO SAVEPOINT bad`)
	mustExec(`INSERT INTO account_last_used(user_id, account_id, set_at) VALUES ('u1', 'acct-1', now())`)

	mustExec(down)
	for _, table := range []string{"session_account", "account_last_used"} {
		if got := columns(table); got != "" {
			t.Fatalf("down must remove %s, got %q", table, got)
		}
	}
}
