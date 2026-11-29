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

// created is the graph.node.created event of a write, marked as the write
// path marks it (executor_mutation.go): the store is append-only, so EVERY
// write publishes .created, and firstVersion says whether this one
// materialised the row's first version. A write to an existing row publishes
// this with firstVersion false AND an .updated event carrying the same row.
func created(row map[string]any, firstVersion bool) events.Event {
	payload := copyRow(row)
	payload["firstVersion"] = firstVersion
	return events.NewEvent(events.TopicNodeCreated(WorkerRegistrationConcept), events.KindNodeCreated, payload)
}

// heartbeatWrite is everything one heartbeat flush publishes, in the order
// the write path publishes it.
func heartbeatWrite(row map[string]any) []events.Event {
	return []events.Event{created(row, false), updated(row)}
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

// WHAT A HEARTBEAT WRITE REALLY PUBLISHES (production 0.32.5, 2026-11-29):
// .created with firstVersion false, then .updated, both carrying the row. The
// watch judged only .updated and let every .created through as "a machine
// paired", so every heartbeat still started a pass on every pod: about 400 per
// pod in 40 minutes, the rate this watch was written to remove.
func TestAHeartbeatWriteIsNotAReadinessChange(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 11, 29, 1, 0, 0, 0, time.UTC)}
	w, _ := newTestWatch(clock, time.Minute)
	t.Cleanup(w.stop)
	id := "v1:worker:registration:m-1"

	if !w.observe(created(registrationRow(id, clock.now()), true)) {
		t.Fatal("a machine paired (the row's first version) must recompute")
	}
	for i := 0; i < 5; i++ {
		clock.advance(15 * time.Second)
		row := registrationRow(id, clock.now())
		row["rttMs"] = float64(30 + i)
		row["activeCount"] = float64(i)
		for _, ev := range heartbeatWrite(row) {
			if w.observe(ev) {
				t.Fatalf("heartbeat %d's %s event started a readiness pass", i+1, ev.Topic)
			}
		}
	}
}

// A node that starts after the machine paired first hears of it through a
// heartbeat. That is a first sighting, so it recomputes once -- on whichever
// of the write's two events arrives first -- and never again for a beat.
func TestALaterNodeCountsAHeartbeatAsAFirstSightingOnce(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 11, 29, 1, 0, 0, 0, time.UTC)}
	w, _ := newTestWatch(clock, time.Minute)
	t.Cleanup(w.stop)
	id := "v1:worker:registration:m-1"

	first := heartbeatWrite(registrationRow(id, clock.now()))
	if !w.observe(first[0]) {
		t.Fatal("the first sighting of a registration since this node started must recompute")
	}
	if w.observe(first[1]) {
		t.Fatal("the same write's second event is not a second sighting")
	}
	clock.advance(15 * time.Second)
	for _, ev := range heartbeatWrite(registrationRow(id, clock.now())) {
		if w.observe(ev) {
			t.Fatalf("the next heartbeat's %s event started a readiness pass", ev.Topic)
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
	// Either event of a write may arrive first, so each must notice a change
	// on its own: the .updated event, and the .created event of a later
	// version.
	shapes := map[string]func(map[string]any) events.Event{
		"updated":               updated,
		"created later version": func(row map[string]any) events.Event { return created(row, false) },
	}
	for name, change := range cases {
		for shape, event := range shapes {
			t.Run(name+" by "+shape, func(t *testing.T) {
				clock := &fakeClock{t: time.Date(2026, 11, 29, 1, 0, 0, 0, time.UTC)}
				w, _ := newTestWatch(clock, time.Minute)
				t.Cleanup(w.stop)
				id := "v1:worker:registration:m-1"
				w.observe(updated(registrationRow(id, clock.now())))
				clock.advance(15 * time.Second)
				row := copyRow(registrationRow(id, clock.now()))
				change(row)
				if !w.observe(event(row)) {
					t.Fatalf("a change of %s did not start a readiness pass", name)
				}
				clock.advance(15 * time.Second)
				again := copyRow(registrationRow(id, clock.now()))
				change(again)
				for _, ev := range heartbeatWrite(again) {
					if w.observe(ev) {
						t.Fatalf("the heartbeat after the %s change started another pass (%s)", name, ev.Topic)
					}
				}
			})
		}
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

// A row's first version is a machine paired, and a .created event that does
// not say which version it is (no firstVersion, or not a boolean) cannot be
// judged: both recompute even when the row's facts are already known. A
// delete always recomputes and forgets the registration.
func TestAPairedOrRemovedMachineRecomputes(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 11, 29, 1, 0, 0, 0, time.UTC)}
	w, _ := newTestWatch(clock, time.Minute)
	t.Cleanup(w.stop)
	id := "v1:worker:registration:m-1"
	row := registrationRow(id, clock.now())
	if !w.observe(created(row, true)) {
		t.Fatal("a paired machine must recompute")
	}
	if !w.observe(created(row, true)) {
		t.Fatal("a row's first version recomputes even when its facts are already known")
	}
	unmarked := events.NewEvent(events.TopicNodeCreated(WorkerRegistrationConcept), events.KindNodeCreated, copyRow(row))
	if !w.observe(unmarked) {
		t.Fatal("a .created event without firstVersion cannot be judged, so it must recompute")
	}
	notBool := copyRow(row)
	notBool["firstVersion"] = "false"
	if !w.observe(events.NewEvent(events.TopicNodeCreated(WorkerRegistrationConcept), events.KindNodeCreated, notBool)) {
		t.Fatal("a firstVersion that is not a boolean cannot be judged, so it must recompute")
	}
	idOnly := events.NewEvent(events.TopicNodeCreated(WorkerRegistrationConcept), events.KindNodeCreated, map[string]any{"id": id})
	if !w.observe(idOnly) {
		t.Fatal("a .created event carrying only the id must recompute")
	}
	deleted := events.NewEvent(events.TopicNodeDeleted(WorkerRegistrationConcept), events.KindNodeDeleted, map[string]any{"id": id})
	if !w.observe(deleted) {
		t.Fatal("a removed registration must recompute")
	}
	clock.advance(15 * time.Second)
	if !w.observe(updated(registrationRow(id, clock.now()))) {
		t.Fatal("after a delete the registration is unknown again, so its next update is a first sighting")
	}
}

// A row event too large for the mesh crosses it without its largest fields
// (component/node eventbridge_thin.go, events.PayloadOmittedFieldsKey). A
// fingerprint of what is left would read an omitted fact as absent on every
// thinned copy, and two thinned copies would agree although the fact changed,
// so a thinned event is not judged: it recomputes, as every event did before.
func TestAThinnedEventRecomputes(t *testing.T) {
	clock := &fakeClock{t: time.Date(2026, 11, 29, 1, 0, 0, 0, time.UTC)}
	w, _ := newTestWatch(clock, time.Minute)
	t.Cleanup(w.stop)
	id := "v1:worker:registration:m-1"
	w.observe(updated(registrationRow(id, clock.now())))
	for i := 0; i < 2; i++ {
		clock.advance(15 * time.Second)
		thinned := registrationRow(id, clock.now())
		delete(thinned, "apps")
		thinned[events.PayloadOmittedFieldsKey] = []any{"apps"}
		for _, ev := range heartbeatWrite(thinned) {
			if !w.observe(ev) {
				t.Fatalf("thinned copy %d (%s) was judged; an omitted fact cannot be compared", i+1, ev.Topic)
			}
		}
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
