package memql

// readiness_registration_watch_db_test.go -- the heartbeat filter judged
// through the REAL write path (production 0.32.5, 2026-11-29).
//
// The filter shipped in 0.32.5 with unit and bus tests that built their own
// events, and they built only .updated ones. A real write to an existing row
// also publishes .created, marked firstVersion false (executor_mutation.go),
// and the filter let every .created through as "a machine paired", so in
// production every heartbeat still started a readiness pass on every pod
// (about 400 per pod in 40 minutes, the same rate as before the filter).
//
// So this test publishes nothing itself. The engine writes a registration
// with the machine's own mutations -- createWorkerRegistration, then the
// updateWorkerLastSeen a heartbeat flush renders (component/worker
// EngineStore.UpdateLastSeen) -- and the watch judges exactly what each write
// put on the bus. Both storage shapes run: heartbeats appended as versions,
// and heartbeats recorded as liveness observations, which is what production
// does (migration 20261106150000_worker_registration_observations).

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/events"
)

func TestARegistrationHeartbeatWriteAsksForNoReadinessPass(t *testing.T) {
	for _, observations := range []bool{false, true} {
		name := "heartbeats stored as versions"
		if observations {
			name = "heartbeats stored as observations"
		}
		t.Run(name, func(t *testing.T) {
			eng, _, db, _, ctx := livenessEngines(t)
			applyLivenessMigration(t, ctx, db, "20261013060000_reconcile_observations.up.sql")
			applyLivenessMigration(t, ctx, db, "20261106150000_worker_registration_observations.up.sql")
			if observations {
				_, err := db.ExecContext(ctx, `UPDATE memory_liveness_storage SET enabled=true`)
				require.NoError(t, err)
			}
			bus := events.NewBus()
			t.Cleanup(bus.Close)
			eng.SetEventBus(bus)

			// The production window, so the watch counts the machine online
			// exactly as a pass would; the beats below are milliseconds apart.
			watch := newRegistrationWatch(registrationWatchWindow, registrationQuietGrace, time.Now, nil)
			t.Cleanup(watch.stop)

			type judged struct {
				topic        string
				firstVersion any
				pass         bool
			}
			var mu sync.Mutex
			var heard []judged
			for _, pattern := range readinessRegistrationPatterns() {
				unsubscribe := bus.Subscribe(pattern, func(ev events.Event) {
					j := judged{topic: ev.Topic, firstVersion: ev.Payload["firstVersion"], pass: watch.observe(ev)}
					mu.Lock()
					heard = append(heard, j)
					mu.Unlock()
				})
				if unsubscribe != nil {
					t.Cleanup(unsubscribe)
				}
			}
			// published waits for what one write put on the bus: the bus
			// delivers each event on its own goroutine, so they can land after
			// the mutation returns. At least one event, then a quiet spell.
			published := func(t *testing.T, step string) []judged {
				t.Helper()
				deadline := time.Now().Add(10 * time.Second)
				last, changed := -1, time.Now()
				for {
					mu.Lock()
					n := len(heard)
					mu.Unlock()
					if n != last {
						last, changed = n, time.Now()
					}
					if n > 0 && time.Since(changed) > 300*time.Millisecond {
						mu.Lock()
						out := heard
						heard = nil
						mu.Unlock()
						return out
					}
					if time.Now().After(deadline) {
						t.Fatalf("%s published no registration event", step)
					}
					time.Sleep(20 * time.Millisecond)
				}
			}
			anyPass := func(js []judged) bool {
				for _, j := range js {
					if j.pass {
						return true
					}
				}
				return false
			}

			owner := auth.ContextWithUserActor(context.Background(), "worker-owner")
			workerID := runMutation(t, owner, eng, "createWorkerRegistration", map[string]any{
				"registrationId": "heartbeat-filter", "registeredAt": time.Now().UTC().Format(time.RFC3339Nano),
				"identityId": "credential", "name": "Heartbeat filter", "capabilities": []string{"HEADLESS"}, "concurrency": map[string]any{},
			})
			require.True(t, anyPass(published(t, "the pairing")), "a machine paired must recompute")

			beat := func(t *testing.T, node string, active int) []judged {
				t.Helper()
				runMutation(t, owner, eng, "updateWorkerLastSeen", map[string]any{
					"registrationId": workerID, "lastSeenAt": time.Now().UTC().Format(time.RFC3339Nano),
					"connectedNodeId": node, "activeCount": active,
				})
				return published(t, "a heartbeat")
			}

			// The first beat connects the machine, and the replica holding its
			// stream is a fact a pass reads.
			require.True(t, anyPass(beat(t, "agent-a", 0)), "the machine connecting must recompute")

			laterCreated := 0
			for i := 1; i <= 3; i++ {
				for _, j := range beat(t, "agent-a", i) {
					require.False(t, j.pass, "heartbeat %d's %s event (firstVersion %v) asked for a readiness pass", i, j.topic, j.firstVersion)
					if strings.HasPrefix(j.topic, events.TopicGraphNodeCreated+".") && j.firstVersion == false {
						laterCreated++
					}
				}
			}
			// The shape that broke production must be the one under test: if a
			// heartbeat stops publishing .created, this test has to be rethought,
			// not left passing.
			require.Positive(t, laterCreated, "no heartbeat published a .created event marked firstVersion false")

			// And the same path still carries a real change.
			require.True(t, anyPass(beat(t, "agent-b", 4)), "the machine's stream moving to another replica must recompute")
		})
	}
}
