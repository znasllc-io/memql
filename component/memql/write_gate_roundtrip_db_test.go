package memql

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/uptrace/bun/driver/pgdriver"
	"github.com/znasllc-io/memql/component/database"
	"github.com/znasllc-io/memql/component/database/dbtest"
)

// Delay the real PostgreSQL frontend query packet, not an authority result or
// fake driver. The earlier Calls latency oracle delayed Engine.Execute only;
// the separate gate connection's serial SQL round trips were still localhost.
// No packet contents are retained. Startup/authentication are not delayed.
type gateRoundtripConn struct {
	net.Conn
	delay   *atomic.Int64
	queries *atomic.Int64
}

func (c *gateRoundtripConn) Write(p []byte) (int, error) {
	if len(p) >= 5 && p[0] == 'Q' {
		c.queries.Add(1)
		time.Sleep(time.Duration(c.delay.Load()))
	}
	return c.Conn.Write(p)
}
func gateRoundtripPool(t *testing.T) (*sql.DB, *atomic.Int64, *atomic.Int64) {
	t.Helper()
	if !gateReachable(t) {
		return nil, nil, nil
	}
	delay, queries := new(atomic.Int64), new(atomic.Int64)
	connector := pgdriver.NewConnector(pgdriver.WithDSN(dbtest.DSN()), pgdriver.WithConnParams(map[string]any{
		"statement_timeout": "0", "idle_in_transaction_session_timeout": fmt.Sprint(database.DefaultGateIdleInTxTimeout.Milliseconds()), "lock_timeout": "5s",
	}))
	original := connector.Config().Dialer
	connector.Config().Dialer = func(ctx context.Context, network, addr string) (net.Conn, error) {
		c, e := original(ctx, network, addr)
		if e != nil {
			return nil, e
		}
		return &gateRoundtripConn{Conn: c, delay: delay, queries: queries}, nil
	}
	pool := sql.OpenDB(connector)
	pool.SetMaxOpenConns(1)
	pool.SetMaxIdleConns(1)
	t.Cleanup(func() { _ = pool.Close() })
	// Warm pool validation separately, as a running BFF has already done.
	release, e := AcquireWriteGates(context.Background(), pool, gateKey(t, "warm"))
	if e != nil {
		t.Fatal(e)
	}
	release()
	return pool, delay, queries
}

func TestWriteGateFiveKeysTransportLatency(t *testing.T) {
	pool, delay, queries := gateRoundtripPool(t)
	if pool == nil {
		return
	}
	keys := []string{gateKey(t, "room"), gateKey(t, "account-a"), gateKey(t, "key-a"), gateKey(t, "account-b"), gateKey(t, "key-b")}
	delay.Store(int64(120 * time.Millisecond))
	before := queries.Load()
	start := time.Now()
	release, err := AcquireWriteGatesWithin(context.Background(), pool, time.Second, keys...)
	elapsed := time.Since(start)
	used := queries.Load() - before
	delay.Store(0)
	if release != nil {
		defer release()
	}
	t.Logf("five actual keys: elapsed=%s frontend_query_roundtrips=%d injected_delay=120ms err=%v", elapsed, used, err)
	if err != nil {
		t.Fatalf("five uncontended keys spent their bound in gate SQL transport: %v", err)
	}
	if used != 2 {
		t.Fatalf("expected real BEGIN and one ordered lock-set statement, got %d round trips", used)
	}
	other := gateDB(t, 0)
	for _, key := range keys {
		if !lockedElsewhere(t, other, key) {
			t.Fatal("successful acquisition did not hold every requested key")
		}
	}
}

// The workload's room/member/reviewer/delegation set grows beyond five keys.
// Keep a real wire oracle at several request sizes: batching must not merely
// improve the original five-key fixture or bypass any requested lock.
func TestWriteGateBatchRequestSizes(t *testing.T) {
	for _, count := range []int{1, 5, 9, 17} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			pool, delay, queries := gateRoundtripPool(t)
			if pool == nil {
				return
			}
			keys := make([]string, count)
			for i := range keys {
				keys[i] = gateKey(t, fmt.Sprintf("member-%02d", i))
			}
			delay.Store(int64(80 * time.Millisecond))
			before, started := queries.Load(), time.Now()
			release, err := AcquireWriteGatesWithin(context.Background(), pool, 700*time.Millisecond, keys...)
			elapsed, used := time.Since(started), queries.Load()-before
			delay.Store(0)
			if release != nil {
				defer release()
			}
			t.Logf("keys=%d query_roundtrips=%d elapsed=%s wire_delay=80ms error=%v", count, used, elapsed, err)
			if err != nil {
				t.Fatalf("uncontended ordered set exhausted its transport budget: %v", err)
			}
			if used != 2 {
				t.Errorf("expected BEGIN plus one lock-set statement, got %d", used)
			}
			other := gateDB(t, 0)
			for _, key := range keys {
				if !lockedElsewhere(t, other, key) {
					t.Fatal("batch did not acquire every requested lock")
				}
			}
		})
	}
}

func TestWriteGateBatchKeepsKeyDataParameterized(t *testing.T) {
	pool := deployedGatePool(t, 1)
	if pool == nil {
		return
	}
	other := gateDB(t, 0)
	keys := []string{gateKey(t, "ordinary"), gateKey(t, "quote' $1 $$ ; SELECT 1 --"), gateKey(t, "é\\backslash")}
	keys = append(keys, keys[1]) // Reentrant duplicate keys keep the original semantics.
	hold, err := AcquireGateHold(context.Background(), pool, time.Second, keys...)
	if err != nil {
		t.Fatal(err)
	}
	defer hold.Release()
	if err := hold.Verify(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, key := range keys {
		if !lockedElsewhere(t, other, key) {
			t.Fatal("a key's data changed the SQL or its lock identity")
		}
	}
	hold.Release()
	for _, key := range keys {
		if lockedElsewhere(t, other, key) {
			t.Fatal("release left a requested lock behind")
		}
	}
}

func TestWriteGateBatchLargeKeySets(t *testing.T) {
	for _, count := range []int{64, 256, 1024} {
		t.Run(fmt.Sprint(count), func(t *testing.T) {
			pool, _, queries := gateRoundtripPool(t)
			if pool == nil {
				return
			}
			keys := make([]string, count)
			for i := range keys {
				keys[i] = gateKey(t, fmt.Sprintf("large-%04d", i))
			}
			before, started := queries.Load(), time.Now()
			hold, err := AcquireGateHold(context.Background(), pool, 3*time.Second, keys...)
			elapsed, used := time.Since(started), queries.Load()-before
			if err != nil {
				t.Fatalf("large ordered set: %v", err)
			}
			defer hold.Release()
			t.Logf("keys=%d query_roundtrips=%d elapsed=%s", count, used, elapsed)
			if used != 2 {
				t.Fatalf("large sets still require one lock statement, got %d queries", used)
			}
			const ownLocks = `SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND granted
				AND pid = pg_backend_pid() AND objsubid = 2 AND classid = 1296387409::oid`
			var held int
			if err = hold.tx.QueryRow(ownLocks).Scan(&held); err != nil || held != count {
				t.Fatalf("held %d of %d distinct test keys: %v", held, count, err)
			}
			other := gateDB(t, 0)
			for _, i := range []int{0, count / 2, count - 1} {
				if !lockedElsewhere(t, other, keys[i]) {
					t.Fatal("large batch missed a sampled key")
				}
			}
			hold.Release()
			if err = pool.QueryRow(ownLocks).Scan(&held); err != nil || held != 0 {
				t.Fatalf("released large set retained %d locks: %v", held, err)
			}
		})
	}
}

func TestWriteGateBatchCanceledWaitReleasesPrefix(t *testing.T) {
	pool := deployedGatePool(t, 1)
	if pool == nil {
		return
	}
	other := gateDB(t, 0)
	keys := []string{gateKey(t, "before"), gateKey(t, "blocked"), gateKey(t, "after")}
	unlock := holder(t, other, keys[1])
	defer unlock()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() {
		hold, err := AcquireGateHold(ctx, pool, 2*time.Second, keys...)
		if hold != nil {
			hold.Release()
		}
		done <- err
	}()
	// Always join the only child, including a failed observer assertion.
	defer func() { cancel(); <-done }()
	until := time.Now().Add(time.Second)
	for waiters(t, other, keys[1]) == 0 {
		if time.Now().After(until) {
			t.Fatal("batch never reached the held second key")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !lockedElsewhere(t, other, keys[0]) || lockedElsewhere(t, other, keys[2]) {
		t.Fatal("batch did not preserve prefix/next-key ordering")
	}
	cancel()
	err := <-done
	done <- err // Leave the joined result for the cleanup's single receive.
	if !errors.Is(err, ErrWriteGateBusy) || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled batch returned %v", err)
	}
	if lockedElsewhere(t, other, keys[0]) || waiters(t, other, keys[1]) != 0 || lockedElsewhere(t, other, keys[2]) {
		t.Fatal("canceled batch retained a prefix lock or server waiter")
	}
}

func TestWriteGateTimeoutConfiguredBeforeLockAndTransactionLocal(t *testing.T) {
	pool, _, _ := gateRoundtripPool(t)
	if pool == nil {
		return
	}
	other := gateDB(t, 0)
	key := gateKey(t, "held")
	unlock := holder(t, other, key)
	start := time.Now()
	release, err := AcquireWriteGatesWithin(context.Background(), pool, 150*time.Millisecond, key)
	if release != nil {
		release()
	}
	elapsed := time.Since(start)
	if !errors.Is(err, ErrWriteGateBusy) || sqlState(err) != "55P03" {
		t.Fatalf("held lock must use new 150ms server timeout, got %v", err)
	}
	if elapsed > time.Second {
		t.Fatalf("used inherited5s timeout rather than per-key bound: %s", elapsed)
	}
	if n := waiters(t, other, key); n != 0 {
		t.Fatalf("%d waiters remain", n)
	}
	unlock()
	var timeout string
	if err := pool.QueryRow("SHOW lock_timeout").Scan(&timeout); err != nil {
		t.Fatal(err)
	}
	if timeout != "5s" {
		t.Fatalf("transaction-local timeout leaked to warm session: %s", timeout)
	}
	release, err = AcquireWriteGatesWithin(context.Background(), pool, time.Second, key)
	if err != nil {
		t.Fatal(err)
	}
	release()
	if lockedElsewhere(t, other, key) {
		t.Fatal("released lock remains held")
	}
}

func TestWriteGateLaterKeyUsesRemainingWait(t *testing.T) {
	pool := deployedGatePool(t, 1)
	if pool == nil {
		return
	}
	other := gateDB(t, 0)
	first, second := gateKey(t, "first"), gateKey(t, "second")
	unlockFirst := holder(t, other, first)
	unlockSecond := holder(t, other, second)
	defer unlockSecond()
	timer := time.AfterFunc(600*time.Millisecond, unlockFirst)
	defer timer.Stop()
	started := time.Now()
	release, err := AcquireWriteGatesWithin(context.Background(), pool, time.Second, first, second)
	if release != nil {
		release()
	}
	if !errors.Is(err, ErrWriteGateBusy) {
		t.Fatalf("second held key must exhaust the original wait: %v", err)
	}
	if elapsed := time.Since(started); elapsed > 1400*time.Millisecond {
		t.Fatalf("later key restarted the wait: %s", elapsed)
	}
	if lockedElsewhere(t, other, first) || waiters(t, other, first) != 0 || waiters(t, other, second) != 0 {
		t.Fatal("failed multi-key acquisition left a partial hold or waiter")
	}
}

func TestWriteGateBorrowedTransactionRetainsEveryLock(t *testing.T) {
	pool := deployedGatePool(t, 1)
	if pool == nil {
		return
	}
	other := gateDB(t, 0)
	keys := []string{gateKey(t, "outer"), gateKey(t, "inner-a"), gateKey(t, "inner-b")}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	outer, err := AcquireGateHold(ctx, pool, time.Second, keys[0])
	if err != nil {
		t.Fatal(err)
	}
	defer outer.Release()
	inner, err := AcquireWriteGatesWithin(outer.Context(ctx), pool, time.Second, keys[1:]...)
	if err != nil {
		t.Fatal(err)
	}
	inner()
	for _, key := range keys {
		if !lockedElsewhere(t, other, key) {
			t.Fatal("inner release lost a lock owned by the outer transaction")
		}
	}
	outer.Release()
	for _, key := range keys {
		if lockedElsewhere(t, other, key) {
			t.Fatal("outer release left a borrowed lock held")
		}
	}
}

func TestWriteGateBatchBorrowedTimeoutLeavesOuterCleanupOwner(t *testing.T) {
	pool := deployedGatePool(t, 1)
	if pool == nil {
		return
	}
	ctx := context.Background()
	other := gateDB(t, 0)
	keys := []string{gateKey(t, "outer"), gateKey(t, "inner-free"), gateKey(t, "inner-held")}
	unlock := holder(t, other, keys[2])
	defer unlock()
	outer, err := AcquireGateHold(ctx, pool, time.Second, keys[0])
	if err != nil {
		t.Fatal(err)
	}
	defer outer.Release()
	inner, err := AcquireGateHold(outer.Context(ctx), pool, 150*time.Millisecond, keys[1:]...)
	if inner != nil {
		inner.Release()
		t.Fatal("held nested key unexpectedly acquired")
	}
	if !errors.Is(err, ErrWriteGateBusy) || sqlState(err) != "55P03" {
		t.Fatalf("nested timeout returned %v", err)
	}
	if pool.Stats().InUse != 1 {
		t.Fatal("borrowed acquisition changed the outer connection's owner")
	}
	// PostgreSQL aborted the transaction on lock_timeout; a later outer write
	// must fail closed. The outer holder still performs connection cleanup.
	if err := outer.Verify(ctx); !errors.Is(err, ErrWriteGateLost) {
		t.Fatalf("aborted outer transaction verified: %v", err)
	}
	outer.Release()
	if pool.Stats().InUse != 0 {
		t.Fatal("outer release retained its connection")
	}
	release, err := AcquireWriteGatesWithin(ctx, pool, time.Second, keys[:2]...)
	if err != nil {
		t.Fatalf("outer cleanup did not restore the pool: %v", err)
	}
	release()
}
