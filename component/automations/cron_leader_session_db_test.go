package automations

import (
	"bytes"
	"context"
	"database/sql/driver"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/uptrace/bun"
)

// cron_leader_session_db_test.go -- the leader's lease session carries its own
// idle bound (cronLeaderIdleSessionTimeout), so a holder that goes silent
// without closing its connection loses its leases in about half a minute
// instead of after the database's TCP keepalive (about 2 h 11 min on
// production's defaults, measured 2026-11-29).
//
//	every (re)connect carries the bound     TestCronLeaderBoundsItsSessionOnEveryConnection
//	the server drops a silent holder        TestTheServerDropsASilentLeaseHolder
//	an unbounded session still competes     TestALeaderThatCannotBoundItsSessionStillCompetes

// sessionSetting reads one setting on the leader's own session, the only
// connection that can show what was set on it.
func sessionSetting(t *testing.T, ctx context.Context, leader *CronLeader, name string) (value string, pid int) {
	t.Helper()
	if leader.conn == nil {
		t.Fatal("the leader holds no session")
	}
	if err := leader.conn.QueryRowContext(ctx, "SELECT current_setting($1), pg_backend_pid()", name).Scan(&value, &pid); err != nil {
		t.Fatalf("read %s on the leader's session: %v", name, err)
	}
	return value, pid
}

// TestCronLeaderBoundsItsSessionOnEveryConnection: the bound is set where the
// session is obtained, so the first connection carries it and so does the one a
// leader opens after losing its session.
func TestCronLeaderBoundsItsSessionOnEveryConnection(t *testing.T) {
	db := openTestDB(t)
	t.Cleanup(func() { _ = db.Close() })
	leader := NewScopedCronLeader(fmt.Sprintf("bounded-%d", time.Now().UnixNano()), func() *bun.DB { return db }, nil)
	t.Cleanup(leader.cleanup)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	leader.poll(ctx)
	got, firstPID := sessionSetting(t, ctx, leader, "idle_session_timeout")
	if got != "30s" {
		t.Fatalf("the leader's session has idle_session_timeout %q; want 30s", got)
	}

	// Lose the session the way database/sql does on a broken connection; the
	// next poll demotes and the one after reconnects.
	if err := leader.conn.Raw(func(any) error { return driver.ErrBadConn }); !errors.Is(err, driver.ErrBadConn) {
		t.Fatal(err)
	}
	leader.poll(ctx)
	leader.poll(ctx)
	got, secondPID := sessionSetting(t, ctx, leader, "idle_session_timeout")
	if secondPID == firstPID {
		t.Fatalf("the leader kept backend %d; the test meant to make it reconnect", firstPID)
	}
	if got != "30s" {
		t.Fatalf("the session the leader reconnected on has idle_session_timeout %q; want 30s", got)
	}
}

// TestTheServerDropsASilentLeaseHolder is the gap the bound closes. The first
// leader takes the lease and then sends nothing while its connection stays open,
// as a holder whose machine or network vanished does: no FIN reaches the
// server, and without the bound the server keeps the session, and the lock, for
// as long as TCP keepalive takes. With it, the server ends the idle session and
// another replica's poll takes the lease.
func TestTheServerDropsASilentLeaseHolder(t *testing.T) {
	db := openTestDB(t)
	t.Cleanup(func() { _ = db.Close() })
	getter := func() *bun.DB { return db }
	scope := fmt.Sprintf("silent-%d", time.Now().UnixNano())
	silent := NewScopedCronLeader(scope, getter, nil)
	silent.idleSessionTimeout = time.Second // the production bound is 30 s; one second keeps the test short
	survivor := NewScopedCronLeader(scope, getter, nil)
	t.Cleanup(silent.cleanup)
	t.Cleanup(survivor.cleanup)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	silent.poll(ctx)
	survivor.poll(ctx)
	if !silent.IsLeader() || survivor.IsLeader() {
		t.Fatal("fixture: the first leader did not take the lease alone")
	}

	deadline := time.Now().Add(15 * time.Second)
	for !survivor.IsLeader() {
		if time.Now().After(deadline) {
			t.Fatal("the server kept the silent holder's session and its lock; no other replica could take the lease")
		}
		time.Sleep(200 * time.Millisecond)
		survivor.poll(ctx)
	}

	// The silent leader learns on its next ping that the server ended its
	// session, and stops claiming the lease.
	silent.poll(ctx)
	if silent.IsLeader() {
		t.Fatal("the silent holder still claims the lease after the server ended its session")
	}
}

// TestALeaderThatCannotBoundItsSessionStillCompetes: failing to set the bound
// costs one warning and nothing else. The lease still works, with the old gap.
// PostgreSQL refuses an out-of-range value here; a server without the setting
// (older than 14) refuses it the same way, and so would a broken statement.
func TestALeaderThatCannotBoundItsSessionStillCompetes(t *testing.T) {
	db := openTestDB(t)
	t.Cleanup(func() { _ = db.Close() })
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	leader := NewScopedCronLeader(fmt.Sprintf("unbounded-%d", time.Now().UnixNano()), func() *bun.DB { return db }, logger)
	leader.idleSessionTimeout = -time.Millisecond
	t.Cleanup(leader.cleanup)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	leader.poll(ctx)
	leader.poll(ctx) // a keepalive poll on the same session must not warn again

	if !leader.IsLeader() {
		t.Fatalf("a leader whose session could not be bounded stopped competing; log:\n%s", logs.String())
	}
	if n := strings.Count(logs.String(), "level=WARN"); n != 1 {
		t.Fatalf("got %d warning(s) for one session that could not be bounded; want exactly 1. log:\n%s", n, logs.String())
	}
	if got, _ := sessionSetting(t, ctx, leader, "idle_session_timeout"); got != "0" {
		t.Errorf("the refused bound left idle_session_timeout %q on the session; want the server's 0", got)
	}
}
