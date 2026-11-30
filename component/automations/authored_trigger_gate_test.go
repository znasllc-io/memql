package automations_test

// authored_trigger_gate_test.go -- the trigger gate of authored automations
// (client approval, Task B7). An event hands an authored automation the
// triggering row's fields before anything runs under its author, so the
// scheduler asks the gate first, and a refused event binds nothing, runs
// nothing and tells the breaker nothing. A forwarded copy never reaches the
// gate (its origin decides), a scheduled firing has no row to ask about, and
// with no gate (every other test of this package) nothing changes.
//
// What the gate answers is the engine's (memql.MemQLEngine.
// AuthoredTriggerAllowed, client_boundary_trigger_db_test.go); the
// AuthoredTriggerGate tests below pin what the node's gate hands it.

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/znasllc-io/memql/component/automations"
	concept "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/events"
)

// gateCall is one question the scheduler put to its trigger gate.
type gateCall struct {
	owner, bundle, topic string
	payload              map[string]any
}

// recordingGate answers every question with answer and records it.
type recordingGate struct {
	mu     sync.Mutex
	answer bool
	calls  []gateCall
}

func (g *recordingGate) gate(owner, bundle string, ev *events.Event) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	call := gateCall{owner: owner, bundle: bundle}
	if ev != nil {
		call.topic, call.payload = ev.Topic, ev.Payload
	}
	g.calls = append(g.calls, call)
	return g.answer
}

func (g *recordingGate) asked() []gateCall {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]gateCall(nil), g.calls...)
}

// lockedBuffer is a log sink a test reads while the scheduler writes.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func newTriggerGatedScheduler(t *testing.T, bus *events.Bus, run automations.RunAutomationFunc, gate func(string, string, *events.Event) bool, logs *lockedBuffer) *automations.AuthoredScheduler {
	t.Helper()
	opts := automations.AuthoredSchedulerOptions{
		Loader:      automations.NewLoader(automations.LoaderOptions{Registry: concept.DefaultRegistry()}),
		EventBus:    bus,
		Run:         run,
		TriggerGate: gate,
	}
	if logs != nil {
		opts.Logger = slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	}
	s, err := automations.NewAuthoredScheduler(opts)
	if err != nil {
		t.Fatalf("NewAuthoredScheduler: %v", err)
	}
	t.Cleanup(s.Stop)
	return s
}

// An automation whose args contract REQUIRES the row's title, so an event
// without one is refused when its fields are bound: the refusal's own Warn is
// how a test sees that binding happened.
const titledTodoSrc = `
@trigger(event="node.created", concept="v1:todos:todo")
automation onTitledTodo {
  args {
    title string @required
  }
  run := logic sandboxNoopLogic(event: event)
}`

const argsRefusal = "automation refused to fire: event payload violates its declared args contract"

func gatedTodoCreated(id string, fields map[string]any) events.Event {
	payload := map[string]any{"id": id, "nodeId": id, "concept": "v1:todos:todo", "payload": fields}
	for k, v := range fields {
		payload[k] = v
	}
	return events.NewEvent("graph.node.created.v1:todos:todo", events.KindNodeCreated, payload)
}

// The gate is asked first, with the construct's owner and bundle and the
// event itself. Refused, nothing is bound (no args refusal is recorded for an
// event that would fail its contract), nothing runs and the breaker hears
// nothing. Admitted, the automation runs once; and with no gate, once, as
// before.
func TestAnEventTheGateRefusesBindsNothingAndRunsNothing(t *testing.T) {
	loadConceptsForAuthored(t)
	const owner = "v1:identity:user:gated-owner"
	construct := authoredAutomationConstruct(owner, "onTitledTodo", titledTodoSrc)

	t.Run("refused", func(t *testing.T) {
		bus := events.NewBus()
		t.Cleanup(bus.Close)
		rec, gate, logs := &runRecorder{}, &recordingGate{answer: false}, &lockedBuffer{}
		// Every run fails and one failure trips, so a refused event that ran
		// anyway would trip the breaker.
		breaker := automations.NewAuthoredBreaker(1, func(automations.BreakerTripInfo) {
			t.Error("a refused event reached the breaker")
		})
		failing := func(ctx context.Context, a *automations.Automation, ev *events.Event) error {
			_ = rec.run(ctx, a, ev)
			return errors.New("the automation ran")
		}
		s, err := automations.NewAuthoredScheduler(automations.AuthoredSchedulerOptions{
			Loader:      automations.NewLoader(automations.LoaderOptions{Registry: concept.DefaultRegistry()}),
			EventBus:    bus,
			Run:         failing,
			Breaker:     breaker,
			TriggerGate: gate.gate,
			Logger:      slog.New(slog.NewTextHandler(logs, &slog.HandlerOptions{Level: slog.LevelDebug})),
		})
		if err != nil {
			t.Fatalf("NewAuthoredScheduler: %v", err)
		}
		t.Cleanup(s.Stop)
		if err := s.Activate(construct); err != nil {
			t.Fatalf("Activate: %v", err)
		}

		bus.PublishSync(gatedTodoCreated("v1:todos:todo:untitled", map[string]any{"done": false}))
		bus.PublishSync(gatedTodoCreated("v1:todos:todo:titled", map[string]any{"title": "Water the plants"}))

		if rec.count() != 0 {
			t.Fatalf("a refused event ran the automation %d times", rec.count())
		}
		calls := gate.asked()
		if len(calls) != 2 {
			t.Fatalf("the gate was asked %d times for two events, want 2", len(calls))
		}
		for _, c := range calls {
			if c.owner != owner || c.bundle != construct.BundleId || c.topic != "graph.node.created.v1:todos:todo" {
				t.Fatalf("the gate was asked %+v, want the construct's owner %q and bundle %q and the event", c, owner, construct.BundleId)
			}
		}
		if calls[1].payload["title"] != "Water the plants" {
			t.Fatalf("the gate was not handed the event as it was published: %+v", calls[1].payload)
		}
		if strings.Contains(logs.String(), argsRefusal) {
			t.Fatalf("a refused event's fields were bound (the args contract refused it):\n%s", logs.String())
		}
		// One line per refused event, at debug level, naming the owner, the
		// automation and the topic: a Warn per event would drown the log.
		refusals := 0
		for _, line := range strings.Split(logs.String(), "\n") {
			if !strings.Contains(line, "authored automation not handed an event its owner may not read") {
				continue
			}
			refusals++
			if !strings.Contains(line, "level=DEBUG") || !strings.Contains(line, "owner="+owner) ||
				!strings.Contains(line, "automation=onTitledTodo") || !strings.Contains(line, "topic=graph.node.created.v1:todos:todo") {
				t.Fatalf("a refusal is said as %q, want one debug line naming the owner, the automation and the topic", line)
			}
		}
		if refusals != 2 {
			t.Fatalf("two refused events were said %d times, want once each:\n%s", refusals, logs.String())
		}
		if !breaker.Allow(owner, "onTitledTodo") {
			t.Fatal("a refused event tripped the breaker")
		}
	})

	t.Run("admitted", func(t *testing.T) {
		bus := events.NewBus()
		t.Cleanup(bus.Close)
		rec, gate, logs := &runRecorder{}, &recordingGate{answer: true}, &lockedBuffer{}
		s := newTriggerGatedScheduler(t, bus, rec.run, gate.gate, logs)
		if err := s.Activate(construct); err != nil {
			t.Fatalf("Activate: %v", err)
		}
		bus.PublishSync(gatedTodoCreated("v1:todos:todo:titled", map[string]any{"title": "Water the plants"}))
		if rec.count() != 1 {
			t.Fatalf("an admitted event ran the automation %d times, want once", rec.count())
		}
		// Control for "binds nothing" above: once the gate admits it, an event
		// without the required field is refused when it is bound.
		bus.PublishSync(gatedTodoCreated("v1:todos:todo:untitled", map[string]any{"done": false}))
		if !strings.Contains(logs.String(), argsRefusal) || rec.count() != 1 {
			t.Fatalf("control: an admitted event's fields were not bound (runs %d):\n%s", rec.count(), logs.String())
		}
	})

	t.Run("no gate", func(t *testing.T) {
		bus := events.NewBus()
		t.Cleanup(bus.Close)
		rec := &runRecorder{}
		s := newTriggerGatedScheduler(t, bus, rec.run, nil, nil)
		if err := s.Activate(construct); err != nil {
			t.Fatalf("Activate: %v", err)
		}
		bus.PublishSync(gatedTodoCreated("v1:todos:todo:titled", map[string]any{"title": "Water the plants"}))
		if rec.count() != 1 {
			t.Fatalf("with no gate the event ran the automation %d times, want once, as before", rec.count())
		}
	})
}

// A forwarded copy of an event is its origin's to decide, so it never reaches
// the gate, and nothing runs; the event that happened here does.
func TestARemoteEventNeverReachesTheGate(t *testing.T) {
	loadConceptsForAuthored(t)
	bus := events.NewBus()
	t.Cleanup(bus.Close)
	rec, gate := &runRecorder{}, &recordingGate{answer: true}
	s := newTriggerGatedScheduler(t, bus, rec.run, gate.gate, nil)
	if err := s.Activate(authoredAutomationConstruct(originOwner, "onTitledTodo", titledTodoSrc)); err != nil {
		t.Fatalf("Activate: %v", err)
	}

	forwarded := gatedTodoCreated("v1:todos:todo:elsewhere", map[string]any{"title": "Elsewhere"})
	forwarded.OriginNodeId = "node-a"
	bus.PublishSync(forwarded)
	if n := len(gate.asked()); n != 0 || rec.count() != 0 {
		t.Fatalf("a forwarded copy reached the gate %d times and ran %d times; its origin decides it", n, rec.count())
	}

	bus.PublishSync(gatedTodoCreated("v1:todos:todo:here", map[string]any{"title": "Here"}))
	if n := len(gate.asked()); n != 1 || rec.count() != 1 {
		t.Fatalf("control: the event that happened here reached the gate %d times and ran %d times, want once each", n, rec.count())
	}
}

// A scheduled firing has no row, so there is nothing to ask: a gate that
// refuses everything is never consulted, and the schedule runs.
func TestAScheduledFiringIsNotGated(t *testing.T) {
	loadConceptsForAuthored(t)
	bus := events.NewBus()
	t.Cleanup(bus.Close)
	rec, gate := &runRecorder{}, &recordingGate{answer: false}
	s := newTriggerGatedScheduler(t, bus, rec.run, gate.gate, nil)
	if err := s.Activate(authoredAutomationConstruct(originOwner, "everySecondSweep", everySecondSrc)); err != nil {
		t.Fatalf("Activate: %v", err)
	}
	if !eventuallyTrue(3*time.Second, func() bool { return rec.count() >= 1 }) {
		t.Fatal("a schedule behind a gate that refuses every event never ran")
	}
	if n := len(gate.asked()); n != 0 {
		t.Fatalf("a scheduled firing asked the gate %d times", n)
	}
}

// judgeCall is one question the node's gate put to the engine.
type judgeCall struct {
	owner, bundle, concept, id string
	payload                    map[string]any
	deadline                   bool
}

type recordingJudge struct {
	mu     sync.Mutex
	answer bool
	calls  []judgeCall
}

func (j *recordingJudge) AuthoredTriggerAllowed(ctx context.Context, owner, bundleID, concept, rowID string, payload map[string]any) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	_, deadline := ctx.Deadline()
	j.calls = append(j.calls, judgeCall{owner, bundleID, concept, rowID, payload, deadline})
	return j.answer
}

// The node's gate (app/engine_authored.go) asks the engine about the row a
// graph event carries: the concept off the TOPIC (a payload field of the same
// name cannot answer for it), the row's id, and the row's own payload, the
// nested copy when the event carries one. An event whose topic names no
// concept is no row's and passes without a question.
func TestTheNodesTriggerGateAsksAboutTheRowTheEventCarries(t *testing.T) {
	judge := &recordingJudge{answer: false}
	gate := automations.AuthoredTriggerGate(judge)
	stored := map[string]any{"ownerUserId": "v1:identity:user:client-owner", "accountId": "third", "title": "Storefront"}

	created := events.NewEvent("graph.node.created.v1:platform:site", events.KindNodeCreated, map[string]any{
		"id": "v1:platform:site:s1", "nodeId": "v1:platform:site:s1", "concept": "v1:todos:todo",
		"ownerUserId": "v1:identity:user:client-owner", "accountId": "third", "title": "Storefront", "payload": stored,
	})
	if gate("v1:identity:user:dev", "v1:authoring:bundle:b1", &created) {
		t.Fatal("the gate did not return the engine's answer")
	}
	updated := events.NewEvent("graph.node.updated.v1:notes:note", events.KindNodeUpdated, map[string]any{
		"nodeId": "v1:notes:note:n1", "accountId": "third", "ownerUserId": "dev",
	})
	gate("dev", "b2", &updated)
	custom := events.NewEvent("deploy.requested", events.KindMessage, map[string]any{"accountId": "third"})
	judge.answer = true
	if !gate("dev", "b3", &custom) {
		t.Fatal("an event that is no row's was refused")
	}
	if !gate("dev", "b3", nil) {
		t.Fatal("no event was refused")
	}

	judge.mu.Lock()
	calls := append([]judgeCall(nil), judge.calls...)
	judge.mu.Unlock()
	if len(calls) != 2 {
		t.Fatalf("the engine was asked %d times, want twice (the two row events): %+v", len(calls), calls)
	}
	first := calls[0]
	if first.owner != "v1:identity:user:dev" || first.bundle != "v1:authoring:bundle:b1" ||
		first.concept != "v1:platform:site" || first.id != "v1:platform:site:s1" {
		t.Fatalf("the engine was asked %+v, want the owner, the bundle, the concept off the topic and the row's id", first)
	}
	if _, flattened := first.payload["payload"]; flattened || first.payload["accountId"] != "third" || len(first.payload) != len(stored) {
		t.Fatalf("the engine was handed %v, want the row's own payload", first.payload)
	}
	if !first.deadline {
		t.Fatal("the engine was asked on a context with no deadline; a read that hangs would hold the event's delivery")
	}
	second := calls[1]
	if second.concept != "v1:notes:note" || second.id != "v1:notes:note:n1" || second.payload["accountId"] != "third" {
		t.Fatalf("an event with no nested payload: asked %+v, want the concept, the nodeId and the event's own fields", second)
	}
}
