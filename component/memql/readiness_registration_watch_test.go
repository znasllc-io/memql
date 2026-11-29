package memql

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/znasllc-io/memql/component/events"
)

// readiness_registration_watch_test.go -- a machine's heartbeat is not a
// readiness change (production, 2026-11-29). Every registration write used to
// start a full readiness pass on every pod; these cases pin which writes still
// do and which no longer do, and that a machine going silent is still noticed
// within its online window.

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = c.t.Add(d)
}

// registrationRow is the flattened payload a v1:worker:registration update
// event carries (executor_mutation.go copies every payload field onto the
// event): the fields readiness reads, plus the heartbeat's own.
func registrationRow(id string, lastSeen time.Time) map[string]any {
	return map[string]any{
		"id":              id,
		"ownerUserId":     "v1:identity:user:owner-1",
		"labels":          map[string]any{"model:qwen3": "true", "os": "darwin"},
		"operatorLabels":  map[string]any{},
		"apps":            []any{map[string]any{"id": "claude-code", "signedIn": true, "allowed": true, "readiness": "ready"}},
		"connectedNodeId": "agent-a",
		"lastSeenAt":      lastSeen.UTC().Format(time.RFC3339Nano),
		"rttMs":           float64(31),
		"activeCount":     float64(0),
	}
}

func updated(row map[string]any) events.Event {
	return events.NewEvent(events.TopicNodeUpdated(WorkerRegistrationConcept), events.KindNodeUpdated, row)
}

func copyRow(row map[string]any) map[string]any {
	out := make(map[string]any, len(row))
	for k, v := range row {
		out[k] = v
	}
	return out
}

func newTestWatch(clock *fakeClock, window time.Duration) (*registrationWatch, *atomic.Int32) {
	var notified atomic.Int32
	w := newRegistrationWatch(window, 0, clock.now, func(string) { notified.Add(1) })
	return w, &notified
}

func TestAHeartbeatIsNotAReadinessChange(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 11, 29, 1, 0, 0, 0, time.UTC)}
	w, _ := newTestWatch(clock, time.Minute)
	t.Cleanup(w.stop)
	id := "v1:worker:registration:m-1"

	if !w.observe(updated(registrationRow(id, clock.now()))) {
		t.Fatal("the first sighting of a registration since this node started must recompute")
	}
	for i := 0; i < 5; i++ {
		clock.advance(15 * time.Second)
		row := registrationRow(id, clock.now())
		row["rttMs"] = float64(30 + i)
		row["activeCount"] = float64(i)
		if w.observe(updated(row)) {
			t.Fatalf("heartbeat %d (only lastSeenAt, rtt and activeCount moved) started a readiness pass", i+1)
		}
	}
}

func TestEachFactReadinessReadsIsAChange(t *testing.T) {
	cases := map[string]func(map[string]any){
		"apps":                  func(r map[string]any) { r["apps"] = []any{} },
		"labels":                func(r map[string]any) { r["labels"] = map[string]any{"os": "darwin"} },
		"operatorLabels":        func(r map[string]any) { r["operatorLabels"] = map[string]any{"model:llama": "true"} },
		"ownerUserId":           func(r map[string]any) { r["ownerUserId"] = "v1:identity:user:owner-2" },
		"revokedAt":             func(r map[string]any) { r["revokedAt"] = "2026-11-29T01:00:30Z" },
		"connectedNodeId clear": func(r map[string]any) { delete(r, "connectedNodeId") },
		"connectedNodeId moved": func(r map[string]any) { r["connectedNodeId"] = "agent-b" },
	}
	for name, change := range cases {
		t.Run(name, func(t *testing.T) {
			clock := &fakeClock{t: time.Date(2026, 11, 29, 1, 0, 0, 0, time.UTC)}
			w, _ := newTestWatch(clock, time.Minute)
			t.Cleanup(w.stop)
			id := "v1:worker:registration:m-1"
			w.observe(updated(registrationRow(id, clock.now())))
			clock.advance(15 * time.Second)
			row := copyRow(registrationRow(id, clock.now()))
			change(row)
			if !w.observe(updated(row)) {
				t.Fatalf("a change of %s did not start a readiness pass", name)
			}
			clock.advance(15 * time.Second)
			again := copyRow(registrationRow(id, clock.now()))
			change(again)
			if w.observe(updated(again)) {
				t.Fatalf("the heartbeat after the %s change started another pass", name)
			}
		})
	}
}

// A machine heard from again after a gap longer than its online window was
// offline in between by readiness's own rule, and is online again now.
func TestAMachineHeardAgainAfterItsWindowClosedIsAChange(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 11, 29, 1, 0, 0, 0, time.UTC)}
	w, _ := newTestWatch(clock, 30*time.Second)
	t.Cleanup(w.stop)
	id := "v1:worker:registration:m-1"
	w.observe(updated(registrationRow(id, clock.now())))
	clock.advance(45 * time.Second)
	if !w.observe(updated(registrationRow(id, clock.now()))) {
		t.Fatal("a machine back after 45 s of silence (window 30 s) did not start a readiness pass")
	}
}

// Silence writes nothing, so no event announces it: the watch notices the
// window closing on its own, once.
func TestAMachineThatGoesQuietRecomputesOnce(t *testing.T) {
	var notified atomic.Int32
	var reasons sync.Map
	w := newRegistrationWatch(80*time.Millisecond, 10*time.Millisecond, time.Now, func(reason string) {
		notified.Add(1)
		reasons.Store(reason, true)
	})
	t.Cleanup(w.stop)
	w.observe(updated(registrationRow("v1:worker:registration:m-1", time.Now())))
	waitFor(t, 3*time.Second, "the quiet machine's pass", func() bool { return notified.Load() == 1 })
	if _, ok := reasons.Load("registrationQuiet"); !ok {
		t.Fatal("the pass a silent machine causes must say why: registrationQuiet")
	}
	time.Sleep(300 * time.Millisecond)
	if got := notified.Load(); got != 1 {
		t.Fatalf("a machine that stayed silent caused %d passes; it went offline once", got)
	}
}

// A machine that keeps beating is never declared quiet.
func TestABeatingMachineIsNeverQuiet(t *testing.T) {
	var notified atomic.Int32
	w := newRegistrationWatch(120*time.Millisecond, 10*time.Millisecond, time.Now, func(string) { notified.Add(1) })
	t.Cleanup(w.stop)
	id := "v1:worker:registration:m-1"
	for i := 0; i < 10; i++ {
		w.observe(updated(registrationRow(id, time.Now())))
		time.Sleep(40 * time.Millisecond)
	}
	if got := notified.Load(); got != 0 {
		t.Fatalf("a machine beating every 40 ms (window 120 ms) was declared quiet %d times", got)
	}
}

func TestCreatedAndDeletedAlwaysRecompute(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 11, 29, 1, 0, 0, 0, time.UTC)}
	w, _ := newTestWatch(clock, time.Minute)
	t.Cleanup(w.stop)
	id := "v1:worker:registration:m-1"
	created := events.NewEvent(events.TopicNodeCreated(WorkerRegistrationConcept), events.KindNodeCreated, map[string]any{"id": id})
	if !w.observe(created) {
		t.Fatal("a paired machine must recompute")
	}
	w.observe(updated(registrationRow(id, clock.now())))
	deleted := events.NewEvent(events.TopicNodeDeleted(WorkerRegistrationConcept), events.KindNodeDeleted, map[string]any{"id": id})
	if !w.observe(deleted) {
		t.Fatal("a removed registration must recompute")
	}
	clock.advance(15 * time.Second)
	if !w.observe(updated(registrationRow(id, clock.now()))) {
		t.Fatal("after a delete the registration is unknown again, so its next update is a first sighting")
	}
}

// An event that does not carry the row (a path that publishes the id alone)
// cannot be judged, so it recomputes, as every registration event did before.
func TestAnUpdateWithoutTheRowRecomputes(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 11, 29, 1, 0, 0, 0, time.UTC)}
	w, _ := newTestWatch(clock, time.Minute)
	t.Cleanup(w.stop)
	id := "v1:worker:registration:m-1"
	w.observe(updated(registrationRow(id, clock.now())))
	for i := 0; i < 2; i++ {
		if !w.observe(updated(map[string]any{"id": id})) {
			t.Fatal("an update carrying only the id must recompute")
		}
	}
	if !w.observe(updated(map[string]any{"ownerUserId": "v1:identity:user:owner-1"})) {
		t.Fatal("an update carrying no id must recompute")
	}
}

func TestAStoppedWatchNeverNotifies(t *testing.T) {
	var notified atomic.Int32
	w := newRegistrationWatch(40*time.Millisecond, 0, time.Now, func(string) { notified.Add(1) })
	w.observe(updated(registrationRow("v1:worker:registration:m-1", time.Now())))
	w.stop()
	time.Sleep(150 * time.Millisecond)
	if got := notified.Load(); got != 0 {
		t.Fatalf("a stopped watch notified %d times", got)
	}
}
