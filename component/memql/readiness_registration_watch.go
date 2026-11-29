package memql

import (
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/znasllc-io/memql/component/events"
	"github.com/znasllc-io/memql/component/memql/readiness"
)

// A MACHINE'S HEARTBEAT IS NOT A READINESS CHANGE (production, 2026-11-29).
//
// # What it cost
//
// Every connected machine's v1:worker:registration row is written on its
// heartbeat flush, every 15 s (component/worker.HeartbeatBatchInterval), and
// the graph.node.updated event of that write is broadcast to every mesh node
// (component/node/routing.go). The readiness subscriber ran a FULL
// WriteModuleReadiness pass on every one of them, on every node, after its
// 2 s debounce. Production on 2026-11-29, 16 engine pods and a few machines:
// about 1.97 passes a second across the cluster (a planner pod: 484 passes in
// 54 minutes), each pass a dozen reads costing about 2.4 s of query time
// (allWorkersWithStatus twice, the embedder binding three times, the email
// connection state three times, staleClusterNodes, moduleReadinessAll ...).
// That was about half of all engine query time on a CPU-saturated 2-vCPU
// database, and it grew with machines x pods, not with anybody's use of the
// system. Of the passes that wrote rows in 40 minutes, 80 of 85 were started
// by a registration event.
//
// # What a pass actually reads from a registration
//
// readiness.RegistrationFacts: the owner, the machine's and the operator's
// labels (models and app doors), the app inventory, the replica holding its
// stream, when it was last seen and whether it is revoked. A heartbeat moves
// only lastSeenAt (and rtt, activeCount, capacity, hardware, setup, which no
// pass reads). lastSeenAt matters only through the online window
// (readiness.OnlineWindow): a machine is online while it is seen within it.
//
// # So a registration event starts a pass only when
//
//   - it is a created or deleted event (a machine paired or removed);
//   - the registration is new to this node since it started;
//   - any fact other than lastSeenAt differs from the one this node last heard
//     (fingerprinted, so an app signing out or a model label appearing counts);
//   - the machine was heard again after a gap longer than its online window,
//     so it was offline in between by readiness's own rule;
//   - the event does not carry the row at all (a path that publishes the id
//     alone), because then nothing can be judged and the old behaviour stands.
//
// # And silence, which writes nothing, is noticed on a timer
//
// A machine that stops beating without its stream closing cleanly (a laptop
// lid, a network drop) writes no row, so no event announces it. The watch
// keeps the newest lastSeenAt of every registration it counted online, and a
// timer fires when the earliest of them leaves the online window (plus a
// small grace): each one that has really gone silent is marked offline here
// and one pass runs, reason "registrationQuiet". A machine that keeps beating
// pushes its own deadline forward and never fires it. A clean disconnect does
// write (component/worker ClearConnectedNode blanks connectedNodeId), which is
// a changed fact and recomputes at once.
//
// # What it does NOT change
//
// The pass itself, its debounce, retry ladder and ten-minute safety net
// (readiness_recompute_subscriber.go) are untouched: a node that missed an
// event still converges within the safety net. The watch is memory on one
// node only, a hint about when to look; every pass still reads the
// registrations fresh from the database. Its state is lost on restart, which
// is safe: every registration is then new to the node, so the first event of
// each recomputes. It holds one small entry per registration id, removed on a
// delete event.
//
// Tests: readiness_registration_watch_test.go, and
// TestARegistrationHeartbeatOnTheBusDoesNotRewrite through the real bus.
type registrationWatch struct {
	window time.Duration
	grace  time.Duration
	now    func() time.Time
	notify func(reason string)

	mu      sync.Mutex
	seen    map[string]*registrationSighting
	timer   *time.Timer
	stopped bool
}

// registrationSighting is what this node last heard of one registration.
type registrationSighting struct {
	facts    string    // fingerprint of everything a pass reads but lastSeenAt
	lastSeen time.Time // zero when the row carried none
	live     bool      // online by readiness's rule when last heard or checked
}

// registrationQuietGrace is added to the online window before a silent machine
// is declared quiet, so a beat that is merely a little late (a flush riding a
// slow database write) does not cost a pass.
const registrationQuietGrace = 5 * time.Second

func newRegistrationWatch(window, grace time.Duration, now func() time.Time, notify func(string)) *registrationWatch {
	if now == nil {
		now = time.Now
	}
	return &registrationWatch{window: window, grace: grace, now: now, notify: notify, seen: map[string]*registrationSighting{}}
}

// observe answers whether ev needs a readiness pass now, and records what it
// learned from it.
func (w *registrationWatch) observe(ev events.Event) bool {
	if w == nil {
		return true
	}
	id, _ := ev.Payload["id"].(string)
	id = strings.TrimSpace(id)
	switch {
	case strings.HasPrefix(ev.Topic, events.TopicGraphNodeDeleted+"."):
		w.forget(id)
		return true
	case !strings.HasPrefix(ev.Topic, events.TopicGraphNodeUpdated+"."):
		// Created, or a topic this watch does not know: a machine paired is
		// always a change. Its facts are learned from its first update.
		return true
	}
	if id == "" {
		return true
	}
	facts, lastSeen, live, ok := registrationReadinessFacts(ev.Payload, w.now(), w.window)
	if !ok {
		return true
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	prev := w.seen[id]
	w.seen[id] = &registrationSighting{facts: facts, lastSeen: lastSeen, live: live}
	w.rescheduleLocked()
	switch {
	case prev == nil:
		return true
	case prev.facts != facts:
		return true
	case prev.live != live:
		return true
	case !prev.lastSeen.IsZero() && !lastSeen.IsZero() && lastSeen.Sub(prev.lastSeen) > w.window:
		return true
	}
	return false
}

func (w *registrationWatch) forget(id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	delete(w.seen, id)
	w.rescheduleLocked()
}

// rescheduleLocked arms one timer for the earliest moment any registration
// counted online could leave its window. Callers hold w.mu.
func (w *registrationWatch) rescheduleLocked() {
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
	if w.stopped {
		return
	}
	var earliest time.Time
	for _, s := range w.seen {
		if !s.live || s.lastSeen.IsZero() {
			continue
		}
		if earliest.IsZero() || s.lastSeen.Before(earliest) {
			earliest = s.lastSeen
		}
	}
	if earliest.IsZero() {
		return
	}
	wait := earliest.Add(w.window + w.grace).Sub(w.now())
	if wait < 0 {
		wait = 0
	}
	w.timer = time.AfterFunc(wait, w.checkQuiet)
}

// checkQuiet marks every registration that has really left its window offline
// and asks for one pass if any did. A timer stopped after it began firing may
// still call this; it re-checks under the lock, so it is idempotent.
func (w *registrationWatch) checkQuiet() {
	w.mu.Lock()
	if w.stopped {
		w.mu.Unlock()
		return
	}
	now := w.now()
	quiet := false
	for _, s := range w.seen {
		if s.live && !s.lastSeen.IsZero() && now.Sub(s.lastSeen) > w.window {
			s.live = false
			quiet = true
		}
	}
	w.rescheduleLocked()
	w.mu.Unlock()
	if quiet && w.notify != nil {
		w.notify("registrationQuiet")
	}
}

func (w *registrationWatch) stop() {
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	w.stopped = true
	if w.timer != nil {
		w.timer.Stop()
		w.timer = nil
	}
}

// registrationReadinessFacts reads, off a registration update event's
// flattened row, the fingerprint of every fact a readiness pass reads except
// lastSeenAt (readiness.RegistrationFacts), the lastSeenAt itself, and whether
// the machine is online by readiness's rule now. ok is false when the event
// does not carry the row (no ownerUserId, which every registration has), so
// the caller cannot judge it.
//
// connectedNodeId is fingerprinted by value although online() reads only its
// presence: a stream moving to another replica is a reconnect, rare and worth
// one pass, and fingerprinting the presence alone would make this the one
// place that decides it never matters.
func registrationReadinessFacts(row map[string]any, now time.Time, window time.Duration) (facts string, lastSeen time.Time, live bool, ok bool) {
	if _, has := row["ownerUserId"]; !has {
		return "", time.Time{}, false, false
	}
	str := func(k string) string {
		s, _ := row[k].(string)
		return strings.TrimSpace(s)
	}
	raw, err := json.Marshal(struct {
		Owner          string `json:"o"`
		Labels         any    `json:"l"`
		OperatorLabels any    `json:"ol"`
		Apps           any    `json:"a"`
		Connected      string `json:"c"`
		Revoked        string `json:"r"`
	}{str("ownerUserId"), row["labels"], row["operatorLabels"], row["apps"], str("connectedNodeId"), str("revokedAt")})
	if err != nil {
		return "", time.Time{}, false, false
	}
	if s := str("lastSeenAt"); s != "" {
		if t, perr := time.Parse(time.RFC3339Nano, s); perr == nil {
			lastSeen = t
		}
	}
	live = str("revokedAt") == "" && str("connectedNodeId") != "" &&
		(lastSeen.IsZero() || now.Sub(lastSeen) <= window)
	return string(raw), lastSeen, live, true
}

// The production window is readiness's own (readiness.OnlineWindow), so the
// watch and the pass never disagree about when a machine is online.
var registrationWatchWindow = readiness.OnlineWindow
