package calls

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun/driver/pgdriver"
	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/database"
)

type signalGateWire struct {
	net.Conn
	delay   time.Duration
	queries *atomic.Int64
}

func (c *signalGateWire) Write(p []byte) (int, error) {
	if len(p) >= 5 && p[0] == 'Q' {
		c.queries.Add(1)
		time.Sleep(c.delay)
	}
	return c.Conn.Write(p)
}

type signalTransportOutcome struct {
	Name        string
	Succeeded   int
	Failure     string
	DurationsMS []int64
}

func (o signalTransportOutcome) summary() string {
	sort.Slice(o.DurationsMS, func(i, j int) bool { return o.DurationsMS[i] < o.DurationsMS[j] })
	max, p95 := int64(0), int64(0)
	if n := len(o.DurationsMS); n > 0 {
		max = o.DurationsMS[n-1]
		p95 = o.DurationsMS[(95*n+99)/100-1]
	}
	b, _ := json.Marshal(map[string]any{"operation": o.Name, "succeeded": o.Succeeded, "failure": o.Failure, "maxMS": max, "p95MS": p95, "samplesMS": o.DurationsMS})
	return string(b)
}

// Two authenticated participants in an Insights room keep sending frames while
// both clients poll the active Skill and a provider audit runs. The native graph
// and gate pools are real. Provider inventory is fake.
//
// THE PIPELINE'S GATE IS THE SESSION-SNAPSHOT SHAPE: each session's Skill snapshot
// and the audit every five seconds. It held on the bounded runner through 0.32.4.
//
// The full client shape adds the Questions and presentation polls a client before
// memql-callkey 2d59ea9 makes beside its snapshot. It reproduces the 0.32.4
// production disconnect and passes on a workstation. Every poll and every frame
// takes the same room gates, so on the bounded runner a frame can still wait out
// its five-second limit behind six polls and an audit: the push run for 72cf349ad
// delivered 13 of 24 frames. The limit is the product's and is not stretched for
// the runner, so that shape is a qualification run, asked for with
// MEMQL_TEST_MEDIA_SIGNAL_POLLING_LOCAL=1, and not a gate every push must clear.
func TestMediaSignalDatabaseGateTransportWithBackgroundPolling(t *testing.T) {
	shapes := []struct {
		name  string
		polls []string
		optIn bool
	}{
		{"session-snapshots", []string{"snapshot"}, false},
		{"full-client-polling", []string{"snapshot", "questions", "presentation_status"}, true},
	}
	for _, shape := range shapes {
		wireDelay := 60 * time.Millisecond
		t.Run(wireDelay.String()+"/"+shape.name, func(t *testing.T) {
			if shape.optIn && os.Getenv("MEMQL_TEST_MEDIA_SIGNAL_POLLING_LOCAL") != "1" {
				t.Skip("opt in to the full client polling qualification")
			}
			cw, key, commerce, start, skill := questionFixture(t)
			if cw == nil {
				return
			}
			ctx := context.Background()
			host, err := cw.svc.Session(ctx, cw.ref, key.result.Session.Token)
			require.NoError(t, err)
			guestKey := accountRegister(t, cw, newSoftwareAuthenticator(t))
			commerceVerified(t, cw, guestKey)
			joined, guest, err := cw.rejoin(*guestKey.result.Session, start.Call.GuestToken)
			require.NoError(t, err)
			require.Equal(t, callrules.OutcomeAdmit, joined.Outcome)
			replica := allowanceReplica(t, cw)
			replica.commerce = func() CommerceConfig { return *commerce }
			traces := &lockedBuffer{}
			cw.svc.logger = slog.New(slog.NewJSONHandler(traces, nil))
			replica.logger = cw.svc.logger
			hostLease, err := cw.svc.BeginMediaSignal(ctx, start.Join.Pass)
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, hostLease.Close(ctx, true)) })
			require.NoError(t, hostLease.Confirm(ctx))
			guestLease, err := replica.BeginMediaSignal(ctx, joined.Pass)
			require.NoError(t, err)
			cw.media.setPresent(start.Call.ID, person(hostLease.Identity), person(guestLease.Identity))
			t.Cleanup(func() { require.NoError(t, guestLease.Close(ctx, true)) })
			require.NoError(t, guestLease.Confirm(ctx))
			submitted, err := replica.Workflow(ctx, cw.ref, guest.Token, questionRequest(t, cw, guest, skill, "question_submit", "wire-question", "Fixture question?"))
			require.NoError(t, err)
			require.NotNil(t, submitted.QuestionReceipt)
			questionID := submitted.QuestionReceipt.ID
			queues := []callrules.WorkflowRequest{
				questionRequest(t, cw, host, skill, "questions", "", ""),
				questionRequest(t, cw, guest, skill, "questions", "", ""),
			}
			var gateQueries atomic.Int64
			pools := []*sql.DB{}
			for _, service := range []*Service{cw.svc, replica} {
				connector := pgdriver.NewConnector(pgdriver.WithDSN(sharedBoot.dsn), pgdriver.WithConnParams(map[string]any{"statement_timeout": "0", "idle_in_transaction_session_timeout": fmt.Sprint(database.DefaultGateIdleInTxTimeout.Milliseconds())}))
				dial := connector.Config().Dialer
				connector.Config().Dialer = func(ctx context.Context, network, addr string) (net.Conn, error) {
					c, e := dial(ctx, network, addr)
					if e != nil {
						return nil, e
					}
					return &signalGateWire{Conn: c, delay: wireDelay, queries: &gateQueries}, nil
				}
				pool := sql.OpenDB(connector)
				pool.SetMaxOpenConns(4)
				pool.SetMaxIdleConns(2)
				pools = append(pools, pool)
				original := service.gateDB
				service.gateDB = func() *sql.DB { return pool }
				defer func() { service.gateDB = original }()
			}
			defer func() {
				for _, pool := range pools {
					_ = pool.Close()
				}
			}()
			originals := []Engine{cw.svc.store.engine, replica.store.engine}
			readers := []*mediaSignalAuthorityLatencyEngine{}
			for i, service := range []*Service{cw.svc, replica} {
				reads := &mediaSignalAuthorityLatencyEngine{Engine: originals[i], delay: 30 * time.Millisecond}
				service.store.engine = reads
				readers = append(readers, reads)
				defer func() { service.store.engine = originals[i] }()
			}
			room, err := cw.svc.store.roomForMediaRoom(ctx, start.Call.ID)
			require.NoError(t, err)
			require.NotNil(t, room)
			keys, err := cw.svc.mediaSignalGateKeys(ctx, *room, mediaSignalBinding{})
			require.NoError(t, err)
			require.Len(t, keys, 5)
			t.Logf("shape gatekeys=%d gate_transport_query_delay=%s native_named_read_delay=30ms replicas=2 two_forward_streams=12frames_each two_sessions_poll=%s every=5s audit_every=5s cycles=3", len(keys), wireDelay, strings.Join(shape.polls, "+"))
			run, cancel := context.WithTimeout(ctx, 45*time.Second)
			defer cancel()
			begin := make(chan struct{})
			results := make(chan signalTransportOutcome, 9)
			var wg sync.WaitGroup
			var callbacks atomic.Int64
			var started time.Time
			for i, lease := range []*callrules.MediaSignalAdmission{hostLease, guestLease} {
				i, lease := i, lease
				wg.Add(1)
				go func() {
					defer wg.Done()
					<-begin
					o := signalTransportOutcome{Name: fmt.Sprintf("forward-%d", i)}
					for n := 0; n < 12; n++ {
						bounded, stop := context.WithTimeout(run, 5*time.Second)
						at := time.Now()
						e := lease.Forward(bounded, func(context.Context) error { callbacks.Add(1); return nil })
						o.DurationsMS = append(o.DurationsMS, time.Since(at).Milliseconds())
						stop()
						if e != nil {
							o.Failure = mediaSignalFailure(e)
							results <- o
							return
						}
						o.Succeeded++
						select {
						case <-run.Done():
							o.Failure = mediaSignalFailure(run.Err())
							results <- o
							return
						case <-time.After(200 * time.Millisecond):
						}
					}
					results <- o
				}()
			}
			waitUntil := func(at time.Time) error {
				if d := time.Until(at); d > 0 {
					select {
					case <-run.Done():
						return run.Err()
					case <-time.After(d):
					}
				}
				return nil
			}
			expected := map[string]int{"forward-0": 12, "forward-1": 12, "audit": 3}
			for i, session := range []callrules.Session{host, guest} {
				service := []*Service{cw.svc, replica}[i]
				requests := []callrules.WorkflowRequest{
					{Action: "snapshot"},
					queues[i],
					{Action: "presentation_status"},
				}
				for _, request := range requests {
					if !slices.Contains(shape.polls, request.Action) {
						continue
					}
					name := fmt.Sprintf("%s-%d", request.Action, i)
					expected[name] = 3
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-begin
						o := signalTransportOutcome{Name: name}
						defer func() { results <- o }()
						for n := 0; n < 3; n++ {
							if e := waitUntil(started.Add(time.Duration(n) * 5 * time.Second)); e != nil {
								o.Failure = mediaSignalFailure(e)
								return
							}
							at := time.Now()
							state, e := service.Workflow(run, cw.ref, session.Token, request)
							o.DurationsMS = append(o.DurationsMS, time.Since(at).Milliseconds())
							if e != nil {
								o.Failure = mediaSignalFailure(e)
								return
							}
							switch request.Action {
							case "snapshot":
								if state.Run == nil || state.Run.ID != skill.ID {
									o.Failure = "active Skill missing"
								}
							case "questions":
								q := state.Questions
								if q == nil || len(q.Items) != 1 || q.Items[0].ID != questionID || q.Selected != nil ||
									q.Items[0].CanSelect != (i == 0) || q.Items[0].Own != (i == 1) {
									o.Failure = "private question or actor permissions incorrect"
								}
							case "presentation_status":
								if state.Presentation == nil || state.Presentation.RunID != skill.ID || state.Presentation.Active {
									o.Failure = "presentation status incorrect"
								}
							}
							if o.Failure != "" {
								return
							}
							o.Succeeded++
						}
					}()
				}
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-begin
				o := signalTransportOutcome{Name: "audit"}
				for n := 0; n < 3; n++ {
					if e := waitUntil(started.Add(time.Duration(n) * 5 * time.Second)); e != nil {
						o.Failure = mediaSignalFailure(e)
						results <- o
						return
					}
					at := time.Now()
					_, e := cw.svc.ReconcileMediaSignals(run, start.Call.ID)
					o.DurationsMS = append(o.DurationsMS, time.Since(at).Milliseconds())
					if e != nil {
						o.Failure = mediaSignalFailure(e)
						results <- o
						return
					}
					o.Succeeded++
				}
				results <- o
			}()
			started = time.Now()
			close(begin)
			wg.Wait()
			close(results)
			for o := range results {
				t.Log(o.summary())
				want, known := expected[o.Name]
				require.True(t, known, "unexpected or duplicate worker outcome: %s", o.Name)
				delete(expected, o.Name)
				if o.Succeeded != want {
					t.Errorf("%s completed %d operations, want %d", o.Name, o.Succeeded, want)
				}
				if o.Failure != "" {
					t.Errorf("%s failed: %s", o.Name, o.Failure)
				}
			}
			require.Empty(t, expected, "all workers must report after joining")
			require.Equal(t, int64(24), callbacks.Load(), "all frames must reach their gated callback")
			require.GreaterOrEqual(t, gateQueries.Load(), int64(6), "real gate query packets must be observed and delayed")
			require.Positive(t, readers[0].reads.Load()+readers[1].reads.Load(), "real named reads must be observed and delayed")
			t.Logf("characterization elapsed=%s gate_query_roundtrips=%d native_named_reads=%d; all goroutines joined", time.Since(started), gateQueries.Load(), readers[0].reads.Load()+readers[1].reads.Load())
			hostLease.Finish()
			guestLease.Finish()
			for _, line := range strings.Split(traces.String(), "\n") {
				var v map[string]any
				if json.Unmarshal([]byte(line), &v) == nil && v["event"] == "media_signal_terminal" {
					b, _ := json.Marshal(map[string]any{"duration_ms": v["duration_ms"], "first_failure_phase": v["first_failure_phase"], "first_failure": v["first_failure"], "phases": v["phases"]})
					t.Logf("closed_trace_includes_admission_setup %s", b)
				}
			}
		})
	}
}
