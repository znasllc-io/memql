package clustere2e

// authored_trigger_boundary_db_test.go -- an event fires the authored
// automation of a person the client boundary judges only for a row that person
// may read, or for a row of the account the automation belongs to, and fires
// it where the write happened, once (client approval, Task B7).
//
// # WHAT WAS BROKEN
//
// An authored automation runs as its author, and an event handed it the
// triggering row's fields before the author's authority was asked anything
// (component/automations/authored_scheduler.go, subscribeEvent: the args were
// bound, then the @filter, then the run). A primary person outside a client
// account could not read that client's rows, and their automation was handed
// them anyway, as arguments it could copy anywhere.
//
// # WHAT THIS PROVES
//
// Two engines over one Postgres, each with its own pool, bus, authored
// scheduler, cluster guard and the production authored runner, and the
// trigger gate the node wires (automations.AuthoredTriggerGate over the
// engine). The buses are joined by newMeshLink (the real routing decision),
// and the trigger is v1:todos:todo, a concept the mesh does not forward, so a
// row's event is heard only where it was written. Account recording is on,
// so each to-do is recorded under the account of the person who wrote it.
// Against real rows:
//
//   - dev, a primary developer in no client account, has an automation on
//     to-dos. A client's member writes a to-do on node A (recorded under the
//     client account) and a primary admin writes one on node B (recorded under
//     the primary account): the automation runs once, for the second, on node
//     B, and the run is claimed once across the two nodes. Node A asked the
//     gate and was refused.
//   - The same automation armed from a bundle whose stored row is recorded
//     under the client account runs for both rows, once each, each where it
//     was written.
//   - The same automation armed by the client's own member runs for the
//     client's row, as on main, and for the primary account's (Task B16 puts
//     that to the owner: the boundary judges primary staff only).
//
// # WHY THIS FILE CARRIES NO BUILD TAG
//
// email_rule_arming_db_test.go says why: it is Postgres-gated, CI's db-tests
// lane runs it with MEMQL_REQUIRE_DB=1, and it writes only to the private
// schema emailReplicaDSN makes.
//
// # HOW TO CONFIRM IT IS LOAD-BEARING
//
// Drop the TriggerGate from the scheduler's options and dev's automation runs
// for the client's to-do on node A ("ran for the client's to-do"). Make
// AuthoredTriggerAllowed answer from the owner's allowed set alone and the
// automation of the client's account never runs on node A.

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/uptrace/bun"
	"github.com/uptrace/bun/dialect/pgdialect"
	"github.com/uptrace/bun/driver/pgdriver"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/automations"
	automationSteps "github.com/znasllc-io/memql/component/automations/steps"
	"github.com/znasllc-io/memql/component/database/dbtest"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/events"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
)

// triggerReplica is one node wired the way app/engine_authored.go wires one:
// the production authored runner (claim and all) behind the scheduler's Run
// hook, and the node's trigger gate in front of it.
type triggerReplica struct {
	db        *bun.DB
	bus       *events.Bus
	eng       *memql.MemQLEngine
	scheduler *automations.AuthoredScheduler
	guard     *automations.ClusterExecutionGuard

	mu        sync.Mutex
	ranFor    map[string][]string // automation name -> the to-dos it ran for here
	claimed   map[string]int      // automation name -> execution claims won here
	prevented map[string]int      // automation name -> duplicate execution claims refused here
	refused   map[string][]string // bundle id -> the to-dos the gate refused here
}

// Claim records counters for the named automation, as the firing test's
// replica does.
func (r *triggerReplica) Claim(ctx context.Context, name, key string) bool {
	claimed := r.guard.Claim(ctx, name, key)
	r.mu.Lock()
	defer r.mu.Unlock()
	if claimed {
		r.claimed[name]++
	} else {
		r.prevented[name]++
	}
	return claimed
}

func (r *triggerReplica) ran(name string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := append([]string(nil), r.ranFor[name]...)
	sort.Strings(out)
	return out
}

func (r *triggerReplica) claims(name string) (claimed, prevented int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.claimed[name], r.prevented[name]
}

func (r *triggerReplica) refusedFor(bundle string) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.refused[bundle]...)
}

func eventRowID(ev *events.Event) string {
	if ev == nil {
		return ""
	}
	id, _ := ev.Payload["id"].(string)
	return memql.BareShortId(id)
}

func newTriggerReplica(t *testing.T, dsn string) *triggerReplica {
	t.Helper()
	db := bun.NewDB(sql.OpenDB(pgdriver.NewConnector(pgdriver.WithDSN(dsn))), pgdialect.New())
	ping, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := db.PingContext(ping); err != nil {
		_ = db.Close()
		dbtest.Unreachable(t, "authored trigger boundary across replicas", dsn, err)
		return nil
	}
	t.Cleanup(func() { _ = db.Close() })

	logger := quietFiringLogger()
	eng, err := memql.New(db)
	if err != nil {
		t.Fatal(err)
	}
	eng.Logger = logger
	if err := eng.Init(memorynodes.DefaultRegistry()); err != nil {
		t.Fatal(err)
	}
	r := &triggerReplica{
		db: db, bus: events.NewBus(), eng: eng,
		guard:  automations.NewClusterExecutionGuard(func() *bun.DB { return db }, logger),
		ranFor: map[string][]string{}, claimed: map[string]int{}, prevented: map[string]int{}, refused: map[string][]string{},
	}
	t.Cleanup(r.bus.Close)
	eng.SetEventBus(r.bus)
	// Recording is what puts a to-do under its writer's account; with it off,
	// as in every other test, no to-do records one and every row fires.
	eng.SetAccountStampingEnabled(true)

	run := automations.NewAuthoredRunner(automations.AuthoredRunnerOptions{
		Logger: logger, Engine: eng, EventBus: r.bus,
		StepRegistry: automationSteps.NewRegistry(), ClusterGuard: r,
	})
	// The gate the node wires, observed: what it refused here, by bundle.
	gate := automations.AuthoredTriggerGate(eng)
	scheduler, err := automations.NewAuthoredScheduler(automations.AuthoredSchedulerOptions{
		Loader:   automations.NewLoader(automations.LoaderOptions{Registry: memorynodes.DefaultRegistry()}),
		EventBus: r.bus,
		Run: func(ctx context.Context, a *automations.Automation, ev *events.Event) error {
			r.mu.Lock()
			r.ranFor[a.Name] = append(r.ranFor[a.Name], eventRowID(ev))
			r.mu.Unlock()
			return run(ctx, a, ev)
		},
		TriggerGate: func(owner, bundle string, ev *events.Event) bool {
			ok := gate(owner, bundle, ev)
			if !ok {
				r.mu.Lock()
				r.refused[bundle] = append(r.refused[bundle], eventRowID(ev))
				r.mu.Unlock()
			}
			return ok
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(scheduler.Stop)
	r.scheduler = scheduler
	return r
}

// plantBundle writes a v1:authoring:bundle row the way an arming leaves one,
// directly: the account a bundle records is the engine's to fill in, so a
// write through the engine could not state it.
func plantBundle(t *testing.T, db *bun.DB, bundleID, owner, account string) {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"ownerUserId": owner, "accountId": account, "title": "To-do follow-up", "status": "active",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.ExecContext(context.Background(),
		`INSERT INTO "MemoryNodes" (id, "createdAt", "createdBy", concept, type, schema, payload, provenance)
		 VALUES (?, ?, 'test-fixture', 'v1:authoring:bundle', 'object', '{}', ?, '{"kind":"system","name":"test-fixture"}')`,
		bundleID, time.Now().UTC().Truncate(time.Microsecond), string(payload)); err != nil {
		t.Fatalf("plant bundle %s: %v", bundleID, err)
	}
}

func TestAnEventFiresAnOutsideAuthorsAutomationOnlyForRowsTheyMayRead(t *testing.T) {
	dsn := emailReplicaDSN(t)
	if _, err := memql.LoadUnifiedConcepts(nil); err != nil {
		t.Fatal(err)
	}
	a := newTriggerReplica(t, dsn)
	b := newTriggerReplica(t, dsn)
	if a == nil || b == nil {
		return
	}
	link := newMeshLink(t, "node-a", a.bus, "node-b", b.bus)
	ctx := context.Background()
	q := langparser.QuoteString

	// --- The cast ---
	suffix := strconv.FormatInt(time.Now().UnixNano(), 36)
	dev, admin, member := "trigger-dev-"+suffix, "trigger-admin-"+suffix, "trigger-member-"+suffix
	client := "trigger-client-" + suffix
	system := auth.ContextWithInternalOrigin(auth.ContextWithAccess(ctx, auth.SystemActor("authored-trigger-boundary-test")))
	system = auth.ContextWithToken(system, &auth.TokenInfo{Subject: "authored-trigger-boundary-test"})
	for _, person := range []struct{ id, role string }{{dev, "developer"}, {admin, "admin"}, {member, "viewer"}} {
		if _, err := a.eng.Execute(system, fmt.Sprintf(`insert("v1:identity:user", id=%s, payload={"displayName":%s,"primaryEmail":%s,"role":%s,"active":true})`,
			q(person.id), q(person.id), q(person.id+"@example.test"), q(person.role))); err != nil {
			t.Fatalf("seed %s: %v", person.id, err)
		}
	}
	// The client account, owned by its own member, who is in its group.
	dbtest.SeedClientAccount(t, a.db.DB, client, "Trigger client", member)
	as := func(user, role string) context.Context {
		return auth.ContextWithToken(auth.ContextWithAccess(ctx, &auth.AccessContext{UserId: user, Role: auth.Role(role)}),
			&auth.TokenInfo{Subject: user})
	}

	// --- Three automations on to-dos, armed on both nodes ---
	const src = `
@trigger(event="node.created", concept="v1:todos:todo")
automation %s {
  return true
}`
	outside, ofTheClient, ofTheMember := "devOnTodo", "devOnClientTodo", "memberOnTodo"
	outsideBundle := "v1:authoring:bundle:trigger-dev-" + suffix
	clientBundle := "v1:authoring:bundle:trigger-client-" + suffix
	memberBundle := "v1:authoring:bundle:trigger-member-" + suffix
	plantBundle(t, a.db, clientBundle, dev, client)
	for _, r := range []*triggerReplica{a, b} {
		for _, c := range []*memql.AuthoredConstruct{
			{OwnerUserId: dev, Kind: "automation", Name: outside, BundleId: outsideBundle, Version: 1, Source: fmt.Sprintf(src, outside)},
			{OwnerUserId: dev, Kind: "automation", Name: ofTheClient, BundleId: clientBundle, Version: 1, Source: fmt.Sprintf(src, ofTheClient)},
			{OwnerUserId: member, Kind: "automation", Name: ofTheMember, BundleId: memberBundle, Version: 1, Source: fmt.Sprintf(src, ofTheMember)},
		} {
			if err := r.scheduler.Activate(c); err != nil {
				t.Fatalf("arm %s: %v", c.Name, err)
			}
		}
	}

	// --- A client's to-do on node A, the primary account's on node B ---
	clientTodo, selfTodo := "trigger-client-todo-"+suffix, "trigger-self-todo-"+suffix
	if _, err := a.eng.Execute(as(member, "viewer"), fmt.Sprintf(`mutation createTodo(todoId: %s, title: "Count the stock")`, q(clientTodo))); err != nil {
		t.Fatalf("the client's member writes a to-do on node A: %v", err)
	}
	if _, err := b.eng.Execute(as(admin, "admin"), fmt.Sprintf(`mutation createTodo(todoId: %s, title: "Review the release")`, q(selfTodo))); err != nil {
		t.Fatalf("a primary admin writes a to-do on node B: %v", err)
	}
	for _, c := range []struct{ id, account string }{{clientTodo, client}, {selfTodo, "self"}} {
		var recorded string
		if err := a.db.QueryRowContext(ctx, `SELECT COALESCE(payload->>'accountId', '') FROM "MemoryNodes"
			WHERE concept = 'v1:todos:todo' AND id IN (?, ?) ORDER BY "createdAt" DESC LIMIT 1`, c.id, "v1:todos:todo:"+c.id).Scan(&recorded); err != nil {
			t.Fatalf("read to-do %s: %v", c.id, err)
		}
		if memql.BareShortId(recorded) != c.account {
			t.Fatalf("precondition: to-do %s is recorded under %q, want %q", c.id, recorded, c.account)
		}
	}

	settled := armingEventually(20*time.Second, func() bool {
		return len(b.ran(outside)) == 1 && len(a.ran(ofTheClient)) == 1 && len(b.ran(ofTheClient)) == 1 &&
			len(a.ran(ofTheMember)) == 1 && len(b.ran(ofTheMember)) == 1 && len(a.refusedFor(outsideBundle)) == 1
	})
	time.Sleep(500 * time.Millisecond) // a second firing would land right behind the first
	if !settled {
		t.Logf("not settled after 20s; the assertions below say what is missing")
	}
	if n := link.count("graph.node.created.v1:todos:todo"); n != 0 {
		t.Fatalf("a to-do event crossed the mesh (%d); this test needs a trigger the mesh does not forward", n)
	}

	// The outside author's automation: the primary account's to-do only.
	if got := a.ran(outside); len(got) != 0 {
		t.Fatalf("dev's automation ran for the client's to-do on node A (%v): its owner may not read that row", got)
	}
	if got := a.refusedFor(outsideBundle); len(got) != 1 || got[0] != clientTodo {
		t.Fatalf("node A's gate refused %v for dev's automation, want the client's to-do", got)
	}
	if got := b.ran(outside); len(got) != 1 || got[0] != selfTodo {
		t.Fatalf("dev's automation ran %v on node B, want once, for the primary account's to-do", got)
	}
	claimedA, preventedA := a.claims(outside)
	claimedB, preventedB := b.claims(outside)
	if claimedA+claimedB != 1 || preventedA+preventedB != 0 {
		t.Fatalf("dev's automation was claimed %d times and refused a claim %d times across the nodes, want one claim",
			claimedA+claimedB, preventedA+preventedB)
	}

	// Recorded under the client account: both rows, each where it was written.
	if got := a.ran(ofTheClient); len(got) != 1 || got[0] != clientTodo {
		t.Fatalf("the automation of the client's account ran %v on node A, want once, for the client's to-do", got)
	}
	if got := b.ran(ofTheClient); len(got) != 1 || got[0] != selfTodo {
		t.Fatalf("the automation of the client's account ran %v on node B, want once, for the primary account's to-do", got)
	}
	if got := a.refusedFor(clientBundle); len(got) != 0 {
		t.Fatalf("node A's gate refused %v for the automation of the client's account", got)
	}
	claimedA, _ = a.claims(ofTheClient)
	claimedB, _ = b.claims(ofTheClient)
	if claimedA != 1 || claimedB != 1 {
		t.Fatalf("the automation of the client's account was claimed %d times on A and %d on B, want once each", claimedA, claimedB)
	}

	// The client's own member: not judged, so every row, as on main.
	if got := a.ran(ofTheMember); len(got) != 1 || got[0] != clientTodo {
		t.Fatalf("the member's automation ran %v on node A, want once, for the client's to-do", got)
	}
	if got := b.ran(ofTheMember); len(got) != 1 || got[0] != selfTodo {
		t.Fatalf("the member's automation ran %v on node B, want once, for the primary account's to-do (as on main)", got)
	}
	if got := append(a.refusedFor(memberBundle), b.refusedFor(memberBundle)...); len(got) != 0 {
		t.Fatalf("the gate refused %v for a client member's automation; the boundary never judges them", got)
	}
}
