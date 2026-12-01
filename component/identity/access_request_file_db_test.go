package identity

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"

	"github.com/znasllc-io/memql/component/database/dbtest"
	concept "github.com/znasllc-io/memql/component/database/memory-nodes"
	memqlengine "github.com/znasllc-io/memql/component/memql"
)

// access_request_file_db_test.go -- an address keeps one pending access
// request (FileAccessRequest; client approval design, step 4; Task FX1, E2's
// concern 3), through two real engines over the shared database, as two
// identity replicas over one cluster: the query the store reads, its pending
// filter and its case-blind narrowing, and the advisory lock that keeps two
// attempts at once from filing two rows. Every address is unique to its run,
// and every row a test writes is removed after it.

// accessRequestStores is two identity stores, each over an engine of its own
// on the shared database, and both with the direct connection the address
// lock is taken on.
func accessRequestStores(t *testing.T) (*Store, *Store, *bun.DB) {
	t.Helper()
	dsn := dbtest.DSN()
	db := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dsn))), pgdialect.New())
	if err := db.PingContext(context.Background()); err != nil {
		dbtest.Unreachable(t, "one pending access request per address", dsn, err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := memqlengine.LoadUnifiedConcepts(nil); err != nil {
		t.Fatalf("LoadUnifiedConcepts: %v", err)
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	store := func() *Store {
		eng, err := memqlengine.New(db)
		if err != nil {
			t.Fatalf("engine New: %v", err)
		}
		eng.Logger = logger
		if err := eng.Init(concept.DefaultRegistry()); err != nil {
			t.Fatalf("engine Init: %v", err)
		}
		return &Store{Engine: eng, Logger: logger, DirectDB: func() *sql.DB { return db.DB }}
	}
	return store(), store(), db
}

// requestsOf is the ids of the access requests filed for an address, in any
// letter case, newest version of each, by status.
func requestsOf(t *testing.T, db *bun.DB, email string) map[string]string {
	t.Helper()
	var rows []concept.MemoryNode
	if err := db.NewSelect().Model(&rows).DistinctOn("id").Where("concept = ?", "v1:identity:accessRequest").
		Where("lower(payload->>'email') = lower(?)", email).OrderExpr(`id, "createdAt" DESC`).Scan(context.Background()); err != nil {
		t.Fatal(err)
	}
	out := map[string]string{}
	for _, row := range rows {
		var p struct {
			Status string `json:"status"`
		}
		if err := json.Unmarshal(row.Payload, &p); err != nil {
			t.Fatal(err)
		}
		out[memqlengine.BareShortId(row.ID)] = p.Status
	}
	return out
}

// forgetRequestsOf removes every row of an address's requests after the test.
func forgetRequestsOf(t *testing.T, db *bun.DB, email string) {
	t.Cleanup(func() {
		_, _ = db.NewDelete().Model((*concept.MemoryNode)(nil)).Where("concept = ?", "v1:identity:accessRequest").
			Where("lower(payload->>'email') = lower(?)", email).Exec(context.Background())
	})
}

// decideRequest writes a new version of a request with status, as a review
// or the expiry sweep writes one.
func decideRequest(t *testing.T, db *bun.DB, requestID, email, status string) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"email": email, "status": status, "name": "", "additionalContext": "", "riskScore": 0, "riskSignals": "", "sourceIP": "", "userAgent": "",
	})
	if err != nil {
		t.Fatal(err)
	}
	row := concept.MemoryNode{ID: "v1:identity:accessRequest:" + requestID, Concept: "v1:identity:accessRequest", Type: concept.NodeTypeObject,
		CreatedAt: time.Now().UTC(), CreatedBy: "access-request-test", Schema: []byte(`{}`), Payload: payload}
	if _, err := db.NewInsert().Model(&row).Exec(context.Background()); err != nil {
		t.Fatal(err)
	}
}

func file(t *testing.T, s *Store, requestID, email string) (string, bool) {
	t.Helper()
	id, filed, err := s.FileAccessRequest(ContextWithSystemCredentialActor(t.Context()), requestID, email, "Waiting", "", 0, "", "203.0.113.7", "test-agent")
	if err != nil {
		t.Fatalf("FileAccessRequest(%s, %s): %v", requestID, email, err)
	}
	return memqlengine.BareShortId(id), filed
}

// One pending request per address, on either replica and in any letter case;
// a request that was decided or expired is history, and the next attempt files
// a new one.
func TestAnAddressKeepsOnePendingAccessRequest(t *testing.T) {
	a, b, db := accessRequestStores(t)
	stamp := fmt.Sprint(time.Now().UnixNano())
	email := "waiting-" + stamp + "@acme.test"
	forgetRequestsOf(t, db, email)

	id, filed := file(t, a, "ar-"+stamp+"-1", email)
	if !filed || id != "ar-"+stamp+"-1" {
		t.Fatalf("the first attempt answered (%s, %v), want its own request filed", id, filed)
	}
	id, filed = file(t, b, "ar-"+stamp+"-2", strings.ToUpper(email))
	if filed || id != "ar-"+stamp+"-1" {
		t.Fatalf("an attempt on the other replica, in capitals, answered (%s, %v), want the pending request and nothing filed", id, filed)
	}
	if got := requestsOf(t, db, email); len(got) != 1 {
		t.Fatalf("the address has %d requests, want 1: %v", len(got), got)
	}

	for i, status := range []string{"rejected", "approved", "expired"} {
		decideRequest(t, db, id, email, status)
		next := fmt.Sprintf("ar-%s-%d", stamp, 3+i)
		got, filed := file(t, b, next, email)
		if !filed || got != next {
			t.Fatalf("an attempt after the request was %s answered (%s, %v), want a new request filed", status, got, filed)
		}
		id = got
	}
	if got := requestsOf(t, db, email); len(got) != 4 {
		t.Fatalf("the address has %d requests, want 4 (one per decision, the last pending): %v", len(got), got)
	}

	// The database narrows by a substring and the match is exact: a waiting
	// address that contains another is not that one.
	short := "short-" + stamp + "@acme.test"
	long := "x" + short
	forgetRequestsOf(t, db, short)
	forgetRequestsOf(t, db, long)
	if _, filed := file(t, a, "ar-"+stamp+"-long", long); !filed {
		t.Fatal("the longer address filed nothing")
	}
	if id, filed := file(t, b, "ar-"+stamp+"-short", short); !filed {
		t.Fatalf("an address a waiting one contains was taken for it (%s)", id)
	}
}

// Two replicas at once: while one holds the address's lock and files, an
// attempt on the other waits for it, then reads the request filed meanwhile
// and files nothing. The lock is held here from a connection of the test's own,
// as a replica in the middle of filing holds it.
func TestAnAttemptOnAnotherReplicaWaitsAndReusesTheRequestFiledMeanwhile(t *testing.T) {
	a, b, db := accessRequestStores(t)
	stamp := fmt.Sprint(time.Now().UnixNano())
	email := "race-" + stamp + "@acme.test"
	forgetRequestsOf(t, db, email)
	ctx := context.Background()

	holder, err := db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	released := false
	t.Cleanup(func() {
		if !released {
			_ = holder.Rollback()
		}
	})
	if _, err := holder.ExecContext(ctx, "SELECT pg_advisory_xact_lock(?, ?)", accessRequestAddressLockClass, magicLinkGateKey(strings.ToLower(strings.TrimSpace(email)))); err != nil {
		t.Fatal(err)
	}

	type answer struct {
		id    string
		filed bool
		err   error
	}
	done := make(chan answer, 1)
	go func() {
		// In capitals: one address, one lock, whatever case it is typed in.
		id, filed, err := b.FileAccessRequest(ContextWithSystemCredentialActor(ctx), "ar-"+stamp+"-b", strings.ToUpper(email), "", "", 0, "", "", "")
		done <- answer{memqlengine.BareShortId(id), filed, err}
	}()
	deadline := time.Now().Add(5 * time.Second)
	for {
		var waiting int
		if err := db.NewRaw(`SELECT count(*) FROM pg_locks WHERE locktype = 'advisory' AND NOT granted AND classid = ?::oid AND objsubid = 2`,
			int64(accessRequestAddressLockClass)).Scan(ctx, &waiting); err != nil {
			t.Fatal(err)
		}
		if waiting > 0 {
			break
		}
		select {
		case got := <-done:
			t.Fatalf("the attempt finished (%+v) without waiting for the address's lock", got)
		default:
		}
		if time.Now().After(deadline) {
			t.Fatal("the attempt on the other replica never waited for the address's lock")
		}
		time.Sleep(20 * time.Millisecond)
	}

	// The holder files, as the replica holding the lock does, then lets go.
	if err := a.CreateAccessRequest(ContextWithSystemCredentialActor(ctx), "ar-"+stamp+"-a", email, "", "", 0, "", "", ""); err != nil {
		t.Fatal(err)
	}
	if err := holder.Rollback(); err != nil {
		t.Fatal(err)
	}
	released = true

	got := <-done
	if got.err != nil || got.filed || got.id != "ar-"+stamp+"-a" {
		t.Fatalf("the waiting attempt answered %+v, want the request filed meanwhile and nothing filed", got)
	}
	if rows := requestsOf(t, db, email); len(rows) != 1 {
		t.Fatalf("the address has %d requests, want 1: %v", len(rows), rows)
	}
}
