package reviewspack

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"
	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/database"
	"github.com/znasllc-io/memql/component/database/dbtest"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/memql"
	memqldsl "github.com/znasllc-io/memql/dsl"
)

// Only the expensive scan's settings source is empty. Polling reads, writes,
// version fences, authorization and locks are the real engine and PostgreSQL.
// No order, invitation, Campaigns route or email provider can be reached.
type pollingDBReader struct {
	rowReader
	scans *atomic.Int32
}

func (r pollingDBReader) Rows(ctx context.Context, query string, args map[string]string) ([]map[string]any, error) {
	if query == "reviewSettingsAll" {
		r.scans.Add(1)
		return nil, nil
	}
	return r.rowReader.Rows(ctx, query, args)
}

func TestPollingDB(t *testing.T) {
	if reachable, err := dbtest.EnsureSchema(context.Background()); err != nil {
		t.Fatal(err)
	} else if !reachable {
		dbtest.Unreachable(t, "review polling", dbtest.DSN(), nil)
		return
	}
	memqldsl.RegisterTree(Domain, Tree())
	t.Cleanup(func() { memqldsl.UnregisterTree(Domain) })
	if _, err := memql.LoadUnifiedConcepts(nil); err != nil {
		t.Fatal(err)
	}
	now := dueNow
	var scans atomic.Int32
	var dbs []*bun.DB
	var engines []*memql.MemQLEngine
	var providers []*Provider
	for i := 0; i < 2; i++ {
		db := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dbtest.DSN()))), pgdialect.New())
		dbs = append(dbs, db)
		t.Cleanup(func() { _ = db.Close() })
		gate, err := database.NewGatePool(dbtest.DSN(), 2)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = gate.Close() })
		eng, err := memql.New(db)
		if err != nil {
			t.Fatal(err)
		}
		eng.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
		if err := eng.Init(memorynodes.DefaultRegistry()); err != nil {
			t.Fatal(err)
		}
		created, err := NewProvider(memql.PluginContext{Engine: eng, GateDB: func() *sql.DB { return gate }, BunDB: func() *bun.DB { return db }})
		if err != nil {
			t.Fatal(err)
		}
		p := created.(*Provider)
		p.now = func() time.Time { return now }
		p.reader = pollingDBReader{p.reader, &scans}
		if err := eng.RegisterIntegration(p); err != nil {
			t.Fatal(err)
		}
		engines = append(engines, eng)
		providers = append(providers, p)
	}
	clear := func() {
		t.Helper()
		if _, err := dbs[0].ExecContext(context.Background(), `DELETE FROM "MemoryNodes" WHERE concept = ? AND id = ?`, pollingConcept, pollingConcept+":"+pollingRowID); err != nil {
			t.Fatal(err)
		}
	}
	clear()
	t.Cleanup(clear)
	op := operatorCtxFor("polling-db-operator")
	sys := auth.ContextWithSystemActor(context.Background(), pollingActor)
	if body := pollingStatusBody(t, providers[0]); body["intervalMinutes"] != float64(15) {
		t.Fatalf("absent default: %v", body)
	}
	if _, err := providers[0].cancelPollingOverride(op, nil, 0); err != nil {
		t.Fatal(err)
	}
	if body := pollingStatusBody(t, providers[1]); body["startedAt"] != "" || body["expiresAt"] != "" {
		t.Fatalf("initial cancel dates: %v", body)
	}
	// Initial normal admission has no optional override dates; the real schema
	// must accept that row, and replicas must observe its timestamp immediately.
	pollingPoll(t, providers[0])
	pollingPoll(t, providers[1])
	if scans.Load() != 1 {
		t.Fatalf("initial duplicate scan: %d", scans.Load())
	}
	// Fill a sibling's ordinary result cache before a change on the first node.
	if _, err := (&engineRowReader{engine: engines[1]}).Rows(sys, "reviewInvitationPolling", nil); err != nil {
		t.Fatal(err)
	}
	pollingStart(t, providers[0], 1, 300)
	if body := pollingStatusBody(t, providers[1]); body["intervalMinutes"] != float64(1) {
		t.Fatalf("stale sibling status: %v", body)
	}
	now = now.Add(time.Minute)
	var wg sync.WaitGroup
	errs := make(chan error, 2)
	for _, p := range providers {
		wg.Add(1)
		go func() { defer wg.Done(); _, err := p.pollDueRequests(fromAutomation(), nil, 0); errs <- err }()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	if scans.Load() != 2 {
		t.Fatalf("independent engines admitted duplicate: %d", scans.Load())
	}
	old, err := providers[0].currentPolling(sys)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := providers[1].cancelPollingOverride(op, nil, 0); err != nil {
		t.Fatal(err)
	}
	if body := pollingStatusBody(t, providers[0]); body["overrideActive"] != false || body["intervalMinutes"] != float64(15) || body["startedAt"] != "" || body["expiresAt"] != "" {
		t.Fatalf("cancel not visible on sibling: %v", body)
	}
	now = now.Add(time.Minute)
	pollingPoll(t, providers[0])
	if scans.Load() != 2 {
		t.Fatal("cancel admitted another fast scan")
	}
	// A late writer from a lost session cannot undo the cancellation.
	err = providers[0].writer.Write(memql.ContextWithRowVersionFence(sys, pollingConcept, pollingRowID, old.version), "putReviewInvitationPolling", map[string]any{"intervalMinutes": 1, "startedAt": pollingTimestamp(old.started), "expiresAt": pollingTimestamp(old.expires), "lastStartedAt": pollingTimestamp(old.lastStarted)})
	if !errors.Is(err, memql.ErrRowVersionChanged) && (err == nil || !strings.Contains(err.Error(), memql.ErrRowVersionChanged.Error())) {
		t.Fatalf("stale write: %v", err)
	}
	// New provider with no in-memory state preserves the deadline; an expired
	// override is ineffective without a cleanup write or another browser visit.
	pollingStart(t, providers[0], 1, 1)
	now = now.Add(time.Minute)
	restarted := *providers[1]
	if body := pollingStatusBody(t, &restarted); body["overrideActive"] != false || body["intervalMinutes"] != float64(15) {
		t.Fatalf("restart at expiry: %v", body)
	}
	pollingPoll(t, &restarted)
	if scans.Load() != 2 {
		t.Fatal("expiry admitted another fast scan")
	}
	now = dueNow.Add(16 * time.Minute)
	pollingPoll(t, &restarted)
	if scans.Load() != 3 {
		t.Fatal("normal scan after expiry was not admitted")
	}
	// Operators cannot bypass the bounded builtin with raw insertion or its
	// server-only mutation; moderators cannot use any of the operator APIs.
	for _, role := range []auth.Role{auth.RoleOwner, auth.RoleAdmin, auth.RoleDeveloper, auth.RoleWriter} {
		ctx := auth.ContextWithToken(auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: "polling-db-person", Role: role}), &auth.TokenInfo{Subject: "polling-db-person"})
		for q, want := range map[string]string{
			`insert("v1:reviews:invitationPolling", id="cluster", payload={"intervalMinutes":1})`: "@serverWritten requires internal origin",
			`putReviewInvitationPolling(intervalMinutes:1)`:                                       `function "putReviewInvitationPolling" is server-only`,
		} {
			if _, err := engines[0].Execute(ctx, q); err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%s client bypass call %s: got %v, want %q", role, q, err, want)
			}
		}
		if role == auth.RoleWriter {
			for q, want := range map[string]string{
				`builtin reviewsPollingStatus()`:                                             "only the cluster's operators",
				`builtin reviewsStartPollingOverride(intervalMinutes:1,durationMinutes:300)`: "only the cluster's operators",
				`builtin reviewsCancelPollingOverride()`:                                     "only the cluster's operators",
				`builtin reviewsPollDueRequests()`:                                           "not by a client",
			} {
				if _, err := engines[0].Execute(ctx, q); err == nil || !strings.Contains(err.Error(), want) {
					t.Errorf("moderator call %s: got %v, want %q", q, err, want)
				}
			}
		}
	}
	if body := pollingStatusBody(t, providers[1]); body["overrideActive"] != false {
		t.Fatalf("refused client writes changed row: %v", body)
	}
}
