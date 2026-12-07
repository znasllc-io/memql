package calls

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/automations"
	"github.com/znasllc-io/memql/component/automations/steps"
	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/database"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/core/common"
)

// capacity_notices_db_test.go -- the owner's capacity notices (capacity_notices.go, the
// notice logic in dsl/calls/logic.memql and its two automations, plan task E11) against a real
// engine and database. Nothing leaves this machine: the mail is a fake notifier, and the Discord
// post is a staged row nobody drains.
//
// runPass is the notifyCallsCapacity automation's body spelled in Go: it asks the report, runs
// the same logics the automation runs through the engine's own logic runner, and sends each
// notice through the real builtin handler. It exists for the cadence tests, which need to move
// the clock between passes; the SHIPPED automations are run by the engine's own executor in
// TestTheShippedNoticeAutomationSendsThroughTheEngine and its monthly sibling, so a wrong field
// name or an actor mismatch cannot hide behind this replica. TestTheNoticeAutomationsCallWhatThePassRuns
// holds the automation source to the replica's shape.

// noticeSink is the fake notifier: what would have been mailed.
type noticeSink struct {
	mu   sync.Mutex
	sent []CapacityNotice
	err  error
	// delay holds a send open, so two concurrent sends overlap the way two slow mails do.
	delay time.Duration
	// hook, when set, answers a send instead of the default (a send that hangs).
	hook func(context.Context, CapacityNotice) error
}

func (n *noticeSink) notify(ctx context.Context, c CapacityNotice) error {
	if n.hook != nil {
		if err := n.hook(ctx, c); err != nil {
			return err
		}
	}
	time.Sleep(n.delay)
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.err != nil {
		return n.err
	}
	n.sent = append(n.sent, c)
	return nil
}

func (n *noticeSink) kinds() []string {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := []string{}
	for _, c := range n.sent {
		out = append(out, c.Kind)
	}
	return out
}

func (n *noticeSink) last() CapacityNotice {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.sent[len(n.sent)-1]
}

func (n *noticeSink) fail(err error) {
	n.mu.Lock()
	n.err = err
	n.mu.Unlock()
}

func automationCtx(name string, suffix string) context.Context {
	ctx := auth.ContextWithInternalOrigin(auth.ContextWithAccess(context.Background(), auth.AutomationActor(auth.AutomationOriginEngine, name)))
	return common.ContextWithRun(ctx, common.RunContext{RunId: "run-" + suffix})
}

// noticeWorld is a ledger world whose calls integration has a fake notifier and the logic
// runner the notice automations need.
func noticeWorld(t *testing.T, name string) (*callWorld, *noticeSink) {
	t.Helper()
	cw := newLedgerWorld(t, name, worldSeats)
	if cw == nil {
		return nil, nil
	}
	previous := cw.eng.LogicRunner()
	cw.eng.SetLogicRunner(automations.NewLogicRunner(cw.eng, steps.NewRegistry(), cw.eng.Logger))
	t.Cleanup(func() { cw.eng.SetLogicRunner(previous) })
	clearNotices(t, cw)
	sink := &noticeSink{}
	cw.calls.SetCapacityNotifier(sink.notify)
	cw.calls.resolveVariable = func(context.Context, string) (string, error) { return "<@&4242>", nil }
	return cw, sink
}

func clearNotices(t *testing.T, cw *callWorld) {
	t.Helper()
	for _, q := range []string{`DELETE FROM calls_capacity_notice_log`, `DELETE FROM calls_capacity_notice_claims`, `DELETE FROM calls_capacity_events`,
		`DELETE FROM calls_processing_workers`, `DELETE FROM calls_processing_room_leases`} {
		_, err := cw.db.ExecContext(context.Background(), q)
		require.NoError(t, err)
	}
}

// noticeReplica is another node's integration over the same database, with its own gate pool
// and notifier, on the world's clock.
func noticeReplica(t *testing.T, cw *callWorld) (*Integration, *noticeSink) {
	t.Helper()
	pool, err := database.NewGatePool(sharedBoot.dsn, database.DefaultGatePoolSize)
	require.NoError(t, err)
	t.Cleanup(func() { _ = pool.Close() })
	in := New(Deps{Engine: liveEngine{cw.eng}, GateDB: func() *sql.DB { return pool }, BunDB: func() *bun.DB { return cw.db },
		TranscriptionTalkers: cw.svc.talkLoad, ResolveSystemSecret: cw.eng.ResolveSystemSecret, Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		Now: cw.clock.Now, NewMediaBackend: cw.media.backend})
	sink := &noticeSink{}
	in.SetCapacityNotifier(sink.notify)
	return in, sink
}

func readDSL(t *testing.T, file string) string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("..", "..", "dsl", "calls", file))
	require.NoError(t, err)
	return string(raw)
}

func nodeMap(t *testing.T, raw json.RawMessage) map[string]any {
	t.Helper()
	var out map[string]any
	require.NoError(t, json.Unmarshal(raw, &out))
	return out
}

func (cw *callWorld) runLogic(name string, args map[string]any) map[string]any {
	cw.t.Helper()
	call, err := langparser.RenderCall(name, args)
	require.NoError(cw.t, err)
	res, err := cw.eng.Execute(automationCtx(noticeAutomation, cw.suffix), "logic "+call)
	require.NoError(cw.t, err, "logic %s", name)
	out, ok := res.OutputPayload().(map[string]any)
	if !ok {
		raw, _ := json.Marshal(res.OutputPayload())
		require.NoError(cw.t, json.Unmarshal(raw, &out), "logic %s answered %T", name, res.OutputPayload())
	}
	return out
}

// passResult is one notify call's answer, with the notice that was asked.
type passResult struct {
	Kind   string
	Sent   bool
	Reason string
	Level  int
	Result map[string]any
}

// runPass is one notifyCallsCapacity pass through integration in, at the world's clock.
func (cw *callWorld) runPass(in *Integration) []passResult {
	cw.t.Helper()
	ctx := automationCtx(noticeAutomation, cw.suffix)
	nodes, err := in.handleCapacityReport(ctx, nil, 0)
	require.NoError(cw.t, err)
	report := nodeMap(cw.t, nodes[0].Payload)
	var out []passResult
	send := func(n any) {
		m, ok := n.(map[string]any)
		if !ok || m == nil {
			return
		}
		args := map[string]any{"kind": m["kind"], "subject": m["subject"], "body": m["body"], "mention": m["mention"], "level": m["level"]}
		got, err := in.handleCapacityNotify(ctx, args, 0)
		require.NoError(cw.t, err, "notify %v", m["kind"])
		r := nodeMap(cw.t, got[0].Payload)
		reason, _ := r["reason"].(string)
		sent, _ := r["sent"].(bool)
		lvl, _ := wholeNumber(m["level"])
		out = append(out, passResult{Kind: m["kind"].(string), Sent: sent, Reason: reason, Level: int(lvl), Result: r})
	}
	destination := report["destination"]
	for _, d := range report["dimensions"].([]any) {
		plan := cw.runLogic("capacityDimensionNotices", map[string]any{"dim": d, "destination": destination, "nearDays": report["nearTermDays"]})
		send(plan["over"])
		send(plan["hot"])
		send(plan["atcap"])
	}
	speech := cw.runLogic("capacityTranscriptionNotices", map[string]any{"transcription": report["transcription"], "destination": destination})
	send(speech["unavailable"])
	send(speech["behind"])
	send(cw.runLogic("capacityEnvelopeNotice", map[string]any{"envelope": report["envelope"], "destination": destination}))
	for _, c := range report["credentials"].([]any) {
		send(cw.runLogic("capacityCredentialNotice", map[string]any{"credential": c}))
	}
	return out
}

// runMonthly is one reportCallsCapacityMonthly fire through integration in, at the world's clock:
// the report, the logic's verdict on whether the month's report is due, and the send. It answers
// the notify result, or nil when the report was not due.
func (cw *callWorld) runMonthly(in *Integration) *passResult {
	cw.t.Helper()
	ctx := automationCtx(noticeMonthlyAutomation, cw.suffix)
	nodes, err := in.handleCapacityReport(ctx, nil, 0)
	require.NoError(cw.t, err)
	plan := cw.runLogic("capacityMonthlyReport", map[string]any{"report": nodeMap(cw.t, nodes[0].Payload)})
	if due, _ := plan["due"].(bool); !due {
		return nil
	}
	got, err := in.handleCapacityNotify(ctx, map[string]any{"kind": noticeMonthlyKind, "subject": plan["subject"], "body": plan["body"], "mention": false}, 0)
	require.NoError(cw.t, err)
	r := nodeMap(cw.t, got[0].Payload)
	reason, _ := r["reason"].(string)
	sent, _ := r["sent"].(bool)
	return &passResult{Kind: noticeMonthlyKind, Sent: sent, Reason: reason, Result: r}
}

func sentKinds(results []passResult) []string {
	out := []string{}
	for _, r := range results {
		if r.Sent {
			out = append(out, r.Kind)
		}
	}
	return out
}

func levelOf(results []passResult, kind string) int {
	for _, r := range results {
		if r.Kind == kind {
			// A hot notice records its level with the busiest day's number beside it.
			return r.Level % hotDayFactor
		}
	}
	return -1
}

// TestRunningHotNoticeOnceUntilItWorsens: 80% of the seats booked ahead is told once; the same
// level ten minutes later is not told again; 90% and then 100% are told, each once; a week at
// the same level tells it again.
func TestRunningHotNoticeOnceUntilItWorsens(t *testing.T) {
	cw, sink := noticeWorld(t, "notehot")
	if cw == nil {
		return
	}
	base := cw.farBase()
	cw.fill(base, 60, worldSeats*80/100, 0)
	first := cw.runPass(cw.calls)
	require.Equal(t, []string{"hot:seats"}, sentKinds(first))
	require.Equal(t, []string{"hot:seats"}, sink.kinds())
	require.Contains(t, sink.last().Subject, "80%")
	require.Contains(t, sink.last().Body, "default destination", "the notice names the envelope it reports under")

	cw.clock.Advance(10 * time.Minute)
	require.Empty(t, sentKinds(cw.runPass(cw.calls)), "the same level was told twice")

	cw.fill(base, 60, worldSeats*10/100, 0)
	cw.clock.Advance(10 * time.Minute)
	ninety := cw.runPass(cw.calls)
	require.Equal(t, []string{"hot:seats"}, sentKinds(ninety))
	require.Equal(t, 90, levelOf(ninety, "hot:seats"))

	cw.fill(base, 60, worldSeats*10/100, 0)
	cw.clock.Advance(10 * time.Minute)
	full := cw.runPass(cw.calls)
	require.Equal(t, []string{"hot:seats"}, sentKinds(full))
	require.Equal(t, 100, levelOf(full, "hot:seats"))
	require.True(t, sink.last().Mention, "a full pool calls the owner out")

	cw.clock.Advance(6 * 24 * time.Hour)
	require.Empty(t, sentKinds(cw.runPass(cw.calls)), "told again before the week was out")
	cw.clock.Advance(25 * time.Hour)
	require.Equal(t, []string{"hot:seats"}, sentKinds(cw.runPass(cw.calls)), "a week at one level is told again")
}

// TestOverCapacityAheadDaily: more booked ahead than the pool carries is told at once and then
// once a day, and is not also told as running hot.
func TestOverCapacityAheadDaily(t *testing.T) {
	cw, sink := noticeWorld(t, "noteover")
	if cw == nil {
		return
	}
	cw.fill(cw.farBase(), 60, worldSeats*12/10, 0)
	require.Equal(t, []string{"over:seats"}, sentKinds(cw.runPass(cw.calls)))
	require.Contains(t, sink.last().Subject, "120%")
	cw.clock.Advance(2 * time.Hour)
	require.Empty(t, sentKinds(cw.runPass(cw.calls)))
	cw.clock.Advance(23 * time.Hour)
	require.Equal(t, []string{"over:seats"}, sentKinds(cw.runPass(cw.calls)))
}

// TestAtCapacityNowHourlyWithCounts: a full pool is told once an hour per dimension, with the
// refusals counted since the previous notice of the kind.
func TestAtCapacityNowHourlyWithCounts(t *testing.T) {
	cw, sink := noticeWorld(t, "noteatcap")
	if cw == nil {
		return
	}
	ctx := context.Background()
	now := cw.clock.Now()
	cw.fill(now.Add(-time.Minute), 240, worldSeats, 0)
	for range 2 {
		require.NoError(t, cw.calls.store.recordCapacityEvent(ctx, "booking_refused", "seats", cw.site, now))
	}
	require.NoError(t, cw.calls.store.recordCapacityEvent(ctx, "start_waited", "seats", cw.site, now))
	first := cw.runPass(cw.calls)
	require.Contains(t, sentKinds(first), "atcap:seats")
	body := ""
	for _, c := range sink.sent {
		if c.Kind == "atcap:seats" {
			body = c.Body
		}
	}
	require.Contains(t, body, "2 bookings refused, 0 starts turned away, 1 call made to wait")

	cw.clock.Advance(30 * time.Minute)
	require.NotContains(t, sentKinds(cw.runPass(cw.calls)), "atcap:seats", "told twice inside the hour")

	require.NoError(t, cw.calls.store.recordCapacityEvent(ctx, "booking_refused", "seats", cw.site, cw.clock.Now()))
	cw.clock.Advance(31 * time.Minute)
	again := cw.runPass(cw.calls)
	require.Contains(t, sentKinds(again), "atcap:seats")
	for _, c := range sink.sent {
		if c.Kind == "atcap:seats" {
			body = c.Body
		}
	}
	require.Contains(t, body, "1 booking refused, 0 starts turned away, 0 calls made to wait", "the counts restart at the previous notice, and one is not \"1 bookings\"")
}

// TestTranscriptionUnavailableAfterTwoMinutesWithoutALease: a transcribed call open less than
// two minutes is not unavailable; open longer with no live lease it is, told hourly; a live
// lease on it ends the notice.
func TestTranscriptionUnavailableAfterTwoMinutesWithoutALease(t *testing.T) {
	cw, sink := noticeWorld(t, "notespeech")
	if cw == nil {
		return
	}
	ctx := context.Background()
	now := cw.clock.Now()
	require.NoError(t, cw.calls.store.putHold(ctx, holdRow{
		HoldID: "room:notespeech-" + cw.suffix, Pool: mediaPool, SiteID: cw.site, Kind: "room", SourceID: "notespeech-" + cw.suffix,
		Window: callrules.Interval{Start: now, End: now.Add(3 * time.Hour)}, Load: callrules.Load{Seats: 2, Calls: 1, TalkLoad: 102},
	}))
	require.NotContains(t, sentKinds(cw.runPass(cw.calls)), "transcription_unavailable", "told inside the two minutes")
	cw.clock.Advance(3 * time.Minute)
	require.Contains(t, sentKinds(cw.runPass(cw.calls)), "transcription_unavailable")
	require.Contains(t, sink.last().Body, "no speech worker leasing")
	cw.clock.Advance(10 * time.Minute)
	require.NotContains(t, sentKinds(cw.runPass(cw.calls)), "transcription_unavailable", "told twice inside the hour")

	require.NoError(t, cw.calls.store.putRoomLease(ctx, "notespeech-"+cw.suffix, "mgr-1", 102, cw.clock.Now().Add(time.Hour)))
	cw.clock.Advance(2 * time.Hour)
	require.NoError(t, cw.calls.store.putRoomLease(ctx, "notespeech-"+cw.suffix, "mgr-1", 102, cw.clock.Now().Add(time.Hour)))
	require.NotContains(t, sentKinds(cw.runPass(cw.calls)), "transcription_unavailable", "a leased call was called unavailable")
}

// TestNoticeSentOnceAcrossTwoReplicas: two replicas run a pass at the same moment over the same
// owed notice; exactly one mail goes and exactly one send is recorded.
func TestNoticeSentOnceAcrossTwoReplicas(t *testing.T) {
	cw, sinkA := noticeWorld(t, "notetwo")
	if cw == nil {
		return
	}
	other, sinkB := noticeReplica(t, cw)
	cw.fill(cw.farBase(), 60, worldSeats*80/100, 0)
	var wg sync.WaitGroup
	for _, in := range []*Integration{cw.calls, other} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cw.runPass(in)
		}()
	}
	wg.Wait()
	require.Equal(t, 1, len(sinkA.kinds())+len(sinkB.kinds()), "the notice went %v and %v", sinkA.kinds(), sinkB.kinds())
	var n int
	require.NoError(t, cw.db.QueryRowContext(context.Background(), `SELECT count(*) FROM calls_capacity_notice_log WHERE kind = 'hot:seats'`).Scan(&n))
	require.Equal(t, 1, n)
}

// notifyDirect is one callsCapacityNotify call as the notice automation makes it.
func notifyDirect(t *testing.T, cw *callWorld, kind string) map[string]any {
	t.Helper()
	name := noticeAutomation
	if kind == noticeMonthlyKind {
		name = noticeMonthlyAutomation
	}
	got, err := cw.calls.handleCapacityNotify(automationCtx(name, cw.suffix), map[string]any{"kind": kind, "subject": "s " + kind, "body": "b " + kind}, 0)
	require.NoError(t, err)
	return nodeMap(t, got[0].Payload)
}

// TestEmailCapOfFourADay: a fifth notice inside a day is not mailed but is recorded and goes to
// Discord; the monthly report is mailed whatever the cap.
func TestEmailCapOfFourADay(t *testing.T) {
	cw, sink := noticeWorld(t, "notecap")
	if cw == nil {
		return
	}
	kinds := []string{"over:seats", "over:calls", "over:talk_load", "hot:seats", "hot:calls"}
	var results []map[string]any
	for _, k := range kinds {
		results = append(results, notifyDirect(t, cw, k))
	}
	require.Len(t, sink.kinds(), 4, "more than four emails in a day")
	for _, r := range results[:4] {
		require.Equal(t, true, r["emailed"])
	}
	require.Equal(t, true, results[4]["sent"])
	require.Equal(t, false, results[4]["emailed"])
	require.Equal(t, true, results[4]["emailCapped"], "the cap was not named")
	var n int
	require.NoError(t, cw.db.QueryRowContext(context.Background(), `SELECT count(*) FROM calls_capacity_notice_log WHERE kind = 'hot:calls'`).Scan(&n))
	require.Equal(t, 1, n, "a capped notice is still recorded")

	monthly := notifyDirect(t, cw, noticeMonthlyKind)
	require.Equal(t, true, monthly["emailed"], "the monthly report counts against no cap")
	cw.clock.Advance(25 * time.Hour)
	require.Equal(t, true, notifyDirect(t, cw, "atcap:seats")["emailed"], "the cap is per rolling day")
}

// TestDiscordRowNamesTheSecretNotTheURL: the staged post names the globalSecret and carries no
// URL anywhere, and the mention variable leads the post when the notice asks for it.
func TestDiscordRowNamesTheSecretNotTheURL(t *testing.T) {
	cw, _ := noticeWorld(t, "notediscord")
	if cw == nil {
		return
	}
	ctx := context.Background()
	// The fake sealed secret and the staged row live in the shared table: take both away when
	// the test ends, by the secret's name and by the staged row's concept, never by a scan of
	// every row.
	t.Cleanup(func() {
		_, _ = cw.db.NewDelete().TableExpr(`"MemoryNodes"`).Where("concept = ?", globalSecretConcept).
			Where("payload->>'name' = ?", noticeDiscordSecret).Exec(context.Background())
		_, _ = cw.db.NewDelete().TableExpr(`"MemoryNodes"`).Where("concept = ?", "v1:platform:outboundRequest").
			Where("payload::text LIKE ?", "%Subject "+cw.suffix+"%").Exec(context.Background())
	})
	const hook = "https://discord.test/api/webhooks/1234/TOKENMARKERNEVERINARROW"
	require.NoError(t, cw.calls.store.sealSecret(ctx, noticeDiscordSecret, hook, "capacity notice test webhook"))
	got, err := cw.calls.handleCapacityNotify(automationCtx(noticeAutomation, cw.suffix), map[string]any{
		"kind": "over:seats", "subject": "Subject " + cw.suffix, "body": "Body line", "mention": true}, 0)
	require.NoError(t, err)
	r := nodeMap(t, got[0].Payload)
	require.Equal(t, true, r["discord"])

	var payloads []string
	require.NoError(t, cw.db.NewSelect().TableExpr(`"MemoryNodes"`).ColumnExpr(`payload::text`).
		Where("concept = ?", "v1:platform:outboundRequest").
		Where(`payload::text LIKE ?`, "%Subject "+cw.suffix+"%").Scan(ctx, &payloads))
	require.NotEmpty(t, payloads, "no staged row")
	joined := strings.Join(payloads, "\n")
	require.Contains(t, joined, `"targetSecret": "CALLS_NOTIFY_DISCORD"`)
	require.Contains(t, joined, "secret:CALLS_NOTIFY_DISCORD")
	require.Contains(t, joined, "<@&4242>", "the mention leads the post")
	require.NotContains(t, joined, "TOKENMARKERNEVERINARROW")
	require.NotContains(t, joined, "discord.test")
	// The webhook URL may sit only in the sealed secret's ciphertext, never in plain text.
	require.Zero(t, countRowsContaining(t, cw, "TOKENMARKERNEVERINARROW"), "the webhook URL is readable in a stored row")
}

func countRowsContaining(t *testing.T, cw *callWorld, text string) int {
	t.Helper()
	n, err := cw.db.NewSelect().TableExpr(`"MemoryNodes"`).Where(`payload::text LIKE ?`, "%"+text+"%").Count(context.Background())
	require.NoError(t, err)
	return int(n)
}

// TestMonthlyReportCarriesTheLookAhead: the monthly report names the busiest day of each of the
// next eight weeks, every dimension, and the destination it reports under; only its own
// automation may send it.
func TestMonthlyReportCarriesTheLookAhead(t *testing.T) {
	cw, sink := noticeWorld(t, "notemonthly")
	if cw == nil {
		return
	}
	cw.fill(cw.farBase(), 60, worldSeats/2, 0)
	ctx := automationCtx(noticeMonthlyAutomation, cw.suffix)
	nodes, err := cw.calls.handleCapacityReport(ctx, nil, 0)
	require.NoError(t, err)
	report := nodeMap(t, nodes[0].Payload)
	plan := cw.runLogic("capacityMonthlyReport", map[string]any{"report": report})
	require.Equal(t, true, plan["due"], "a monthly report never sent is due")
	got, err := cw.calls.handleCapacityNotify(ctx, map[string]any{"kind": noticeMonthlyKind, "subject": plan["subject"], "body": plan["body"], "mention": false}, 0)
	require.NoError(t, err)
	require.Equal(t, true, nodeMap(t, got[0].Payload)["sent"])
	body := sink.last().Body
	for w := 1; w <= 8; w++ {
		require.Contains(t, body, "Week "+string(rune('0'+w))+":")
	}
	require.Contains(t, body, "seats: capacity")
	require.Contains(t, body, "transcription talk load: capacity")
	require.Contains(t, body, "default destination")
	require.Contains(t, body, "(50%)", "the booked day's peak is in the look-ahead")

	_, err = cw.calls.handleCapacityNotify(automationCtx(noticeAutomation, cw.suffix), map[string]any{"kind": noticeMonthlyKind, "subject": "s", "body": "b"}, 0)
	require.Error(t, err, "the notice automation sent the monthly report")
	_, err = cw.calls.handleCapacityNotify(automationCtx(noticeMonthlyAutomation, cw.suffix), map[string]any{"kind": "over:seats", "subject": "s", "body": "b"}, 0)
	require.Error(t, err, "the monthly automation sent another kind")
	_, err = cw.calls.handleCapacityNotify(auth.ContextWithInternalOrigin(auth.ContextWithAccess(context.Background(), auth.AutomationActor(auth.AutomationOriginOther, noticeAutomation))), map[string]any{"kind": "over:seats", "subject": "s", "body": "b"}, 0)
	require.Error(t, err, "a pack's automation of the same name sent a notice")
}

// TestNoPrimaryOwnerSettlesWithoutSending: with nobody to mail, the notice is recorded as sent
// with no email and is not asked about again; a send that FAILS is not recorded and is tried
// again after thirty minutes, and not before.
func TestNoPrimaryOwnerSettlesWithoutSending(t *testing.T) {
	cw, sink := noticeWorld(t, "notenobody")
	if cw == nil {
		return
	}
	sink.fail(ErrNoCapacityNoticeRecipient)
	r := notifyDirect(t, cw, "over:seats")
	require.Equal(t, true, r["sent"])
	require.Equal(t, false, r["emailed"])
	require.Empty(t, sink.kinds())
	var emailed int
	require.NoError(t, cw.db.QueryRowContext(context.Background(), `SELECT count(*) FROM calls_capacity_notice_log WHERE kind = 'over:seats' AND NOT emailed`).Scan(&emailed))
	require.Equal(t, 1, emailed, "the settled notice was not recorded")
	cw.fill(cw.farBase(), 60, worldSeats*12/10, 0)
	require.Empty(t, sentKinds(cw.runPass(cw.calls)), "a settled notice was asked about again inside its day")

	boom := errors.New("mail server down")
	sink.fail(boom)
	first := notifyDirect(t, cw, "hot:seats")
	require.Equal(t, false, first["sent"])
	require.Equal(t, "send_failed", first["reason"])
	sink.fail(nil)
	cw.clock.Advance(10 * time.Minute)
	require.Equal(t, "claimed", notifyDirect(t, cw, "hot:seats")["reason"], "tried again inside the thirty minutes")
	cw.clock.Advance(25 * time.Minute)
	require.Equal(t, true, notifyDirect(t, cw, "hot:seats")["sent"], "not tried again after the thirty minutes")
}

// TestTheNoticeAutomationsCallWhatThePassRuns holds the automations' source to the calls
// runPass makes, so the tests above exercise the shipped decisions.
func TestTheNoticeAutomationsCallWhatThePassRuns(t *testing.T) {
	src := readDSL(t, "automations.memql")
	for _, want := range []string{
		`@trigger(schedule="0 */5 * * * *", node="bff", lease="calls-capacity-notices")`,
		`@trigger(schedule="0 */30 * * * *", node="bff", lease="calls-capacity-monthly")`,
		"automation notifyCallsCapacity", "automation reportCallsCapacityMonthly",
		"logic capacityDimensionNotices(", "logic capacityTranscriptionNotices(", "logic capacityCredentialNotice(", "logic capacityEnvelopeNotice(", "logic capacityMonthlyReport(",
		"builtin callsCapacityReport()", "builtin callsCapacityNotify(",
	} {
		require.Contains(t, src, want)
	}
}

// runShipped runs the SHIPPED automation by name through the engine's own loader and executor,
// which install the automation's own engine actor and call the engine's own builtin dispatch,
// into the integration the engine registered (the shared boot's), moved onto the world's clock
// with the world's fake notifier. A wrong field name, a nil test or an actor-name mismatch with
// noticeAutomation fails here, which the Go replica above could not see.
func (cw *callWorld) runShipped(name string, sink *noticeSink) *automations.AutomationExecution {
	cw.t.Helper()
	reg := sharedBoot.in
	prevClock, prevNotify, prevVar := reg.clock, reg.capacityNotifier(), reg.resolveVariable
	reg.clock, reg.resolveVariable = cw.clock.Now, cw.calls.resolveVariable
	reg.SetCapacityNotifier(sink.notify)
	cw.t.Cleanup(func() { reg.clock, reg.resolveVariable = prevClock, prevVar; reg.SetCapacityNotifier(prevNotify) })
	previous := cw.eng.LogicRunner()
	cw.eng.SetLogicRunner(automations.NewLogicRunner(cw.eng, steps.NewRegistry(), cw.eng.Logger))
	defer cw.eng.SetLogicRunner(previous)

	loader := automations.NewLoader(automations.LoaderOptions{Logger: cw.eng.Logger})
	automation, err := loader.LoadByName(name)
	require.NoError(cw.t, err)
	exec := automations.NewExecutor(automations.ExecutorOptions{Engine: cw.eng, Logger: cw.eng.Logger, StepRegistry: steps.NewRegistry()})
	defer exec.Close()
	result, err := exec.Execute(context.Background(), automation, "test")
	require.NoError(cw.t, err)
	require.Equal(cw.t, "completed", result.Status, "the shipped automation %s failed: %s", name, result.Error)
	return result
}

// TestTheShippedNoticeAutomationSendsThroughTheEngine: the real notifyCallsCapacity, run by the
// engine's executor as itself, mails the hot notice once and records it.
func TestTheShippedNoticeAutomationSendsThroughTheEngine(t *testing.T) {
	cw, sink := noticeWorld(t, "noteshipped")
	if cw == nil {
		return
	}
	cw.fill(cw.farBase(), 60, worldSeats*80/100, 0)
	cw.runShipped("notifyCallsCapacity", sink)
	require.Equal(t, []string{"hot:seats"}, sink.kinds(), "the shipped automation mailed something else")
	cw.runShipped("notifyCallsCapacity", sink)
	require.Len(t, sink.kinds(), 1, "told again on the next pass")
}

// TestTheShippedMonthlyAutomationSendsTheReport: the real reportCallsCapacityMonthly mails the
// monthly kind and nothing else.
func TestTheShippedMonthlyAutomationSendsTheReport(t *testing.T) {
	cw, sink := noticeWorld(t, "noteshippedm")
	if cw == nil {
		return
	}
	cw.runShipped("reportCallsCapacityMonthly", sink)
	require.Equal(t, []string{noticeMonthlyKind}, sink.kinds())
	require.Contains(t, sink.last().Body, "Week 1:")
}

// TestTranscriptionBehindEventsReachTheReportAndTheNotice: a dropped-speech event recorded by
// the real recording path (noteDroppedRange, dimension talk_load) is counted by the report,
// judged "behind" by the logic and named in the body. Before the fix the report read the
// undimensioned key and always counted 0.
func TestTranscriptionBehindEventsReachTheReportAndTheNotice(t *testing.T) {
	cw, sink := noticeWorld(t, "notebehind")
	if cw == nil {
		return
	}
	ctx := context.Background()
	cw.calls.service.noteDroppedRange(ctx, roomRow{SiteID: cw.site}, &processingJournal{}, processingEvent{}, cw.clock.Now())
	nodes, err := cw.calls.handleCapacityReport(automationCtx(noticeAutomation, cw.suffix), nil, 0)
	require.NoError(t, err)
	report := nodeMap(t, nodes[0].Payload)
	speech := report["transcription"].(map[string]any)
	require.EqualValues(t, 1, speech["behindEvents"], "the recorded event was not counted")
	plan := cw.runLogic("capacityTranscriptionNotices", map[string]any{"transcription": speech, "destination": report["destination"]})
	require.NotNil(t, plan["behind"], "no behind notice for a recorded dropped-speech event")
	cw.runPass(cw.calls)
	require.Contains(t, sink.kinds(), "transcription_behind")
	require.Contains(t, sink.last().Body, "1 dropped-speech events")
}

// TestTheEmailCapHoldsAcrossKindsOnTwoReplicas: with the day already at 3 mails, two DIFFERENT
// kinds sent at once from two service instances yield one mail and one capped notice, not two
// mails (a fifth would break the owner's cap).
func TestTheEmailCapHoldsAcrossKindsOnTwoReplicas(t *testing.T) {
	cw, sinkA := noticeWorld(t, "notecapconc")
	if cw == nil {
		return
	}
	other, sinkB := noticeReplica(t, cw)
	for _, k := range []string{"over:seats", "over:calls", "over:talk_load"} {
		notifyDirect(t, cw, k)
	}
	sinkA.mu.Lock()
	sinkA.sent = nil
	sinkA.mu.Unlock()
	sinkA.delay, sinkB.delay = 400*time.Millisecond, 400*time.Millisecond
	var wg sync.WaitGroup
	for in, k := range map[*Integration]string{cw.calls: "hot:seats", other: "hot:calls"} {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := in.handleCapacityNotify(automationCtx(noticeAutomation, cw.suffix), map[string]any{"kind": k, "subject": "s " + k, "body": "b " + k}, 0)
			require.NoError(t, err)
		}()
	}
	wg.Wait()
	require.Equal(t, 1, len(sinkA.kinds())+len(sinkB.kinds()), "the day went past four mails: %v %v", sinkA.kinds(), sinkB.kinds())
	var n int
	require.NoError(t, cw.db.QueryRowContext(context.Background(), `SELECT count(*) FROM calls_capacity_notice_log WHERE emailed`).Scan(&n))
	require.Equal(t, 4, n)
}

// hangUntil is a notifier hook that blocks a send of kind until release is closed, its context
// ends, or a safety bound passes (so a build without the fix fails instead of hanging).
func hangUntil(kind string, started chan<- struct{}, release <-chan struct{}) func(context.Context, CapacityNotice) error {
	return func(ctx context.Context, c CapacityNotice) error {
		if c.Kind != kind {
			return nil
		}
		started <- struct{}{}
		select {
		case <-release:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(15 * time.Second):
			return errors.New("test safety bound")
		}
	}
}

// TestAHungMailSendHoldsNoGate: a send that never returns delays no other kind's notice, and a
// calls decision on the same process still gets both of its write-gate slots (callsGateShare),
// because no gate is held across the network send.
func TestAHungMailSendHoldsNoGate(t *testing.T) {
	cw, sink := noticeWorld(t, "notehung")
	if cw == nil {
		return
	}
	started, release := make(chan struct{}, 1), make(chan struct{})
	sink.hook = hangUntil("hot:seats", started, release)
	hung := make(chan map[string]any, 1)
	go func() { hung <- notifyDirect(t, cw, "hot:seats") }()
	<-started

	begin := time.Now()
	other := notifyDirect(t, cw, "over:seats")
	require.Equal(t, true, other["sent"], "another kind's notice was delayed by the hung send")
	require.Less(t, time.Since(begin), 2*time.Second, "another kind waited on a gate the hung send held")

	// Both of the process's calls gate slots are free: two decisions hold gates at once.
	gctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	first, err := cw.calls.service.gates(gctx, "calls.test.slot.a")
	require.NoError(t, err, "the hung send holds one of the two calls gate slots")
	defer first()
	second, err := cw.calls.service.gates(gctx, "calls.test.slot.b")
	require.NoError(t, err, "the hung send halved call admission's gate capacity")
	second()

	close(release)
	require.Equal(t, true, (<-hung)["sent"])
}

// TestATimedOutSendGivesItsPlaceBackAndIsRetried: a send that outlasts the bound is cancelled,
// the day's mail count does not keep its place, nothing is recorded, and the claim is retried
// after thirty minutes.
func TestATimedOutSendGivesItsPlaceBackAndIsRetried(t *testing.T) {
	cw, sink := noticeWorld(t, "notetimeout")
	if cw == nil {
		return
	}
	previous := noticeSendTimeout
	noticeSendTimeout = 300 * time.Millisecond
	t.Cleanup(func() { noticeSendTimeout = previous })
	started, release := make(chan struct{}, 4), make(chan struct{})
	sink.hook = hangUntil("hot:seats", started, release)
	first := notifyDirect(t, cw, "hot:seats")
	require.Equal(t, false, first["sent"])
	require.Equal(t, "send_failed", first["reason"])
	var n int
	require.NoError(t, cw.db.QueryRowContext(context.Background(), `SELECT count(*) FROM calls_capacity_notice_log`).Scan(&n))
	require.Zero(t, n, "a timed-out send kept its place in the log")

	close(release)
	cw.clock.Advance(10 * time.Minute)
	require.Equal(t, "claimed", notifyDirect(t, cw, "hot:seats")["reason"])
	cw.clock.Advance(25 * time.Minute)
	require.Equal(t, true, notifyDirect(t, cw, "hot:seats")["sent"], "not retried after the thirty minutes")
	require.Equal(t, []string{"hot:seats"}, sink.kinds())
}

// TestACancelledParentStillGivesItsPlaceBack: the caller's context is cancelled while the mail
// hangs (a shutdown, a lost lease). The reservation is still released, so the kind is retried
// after thirty minutes instead of waiting out its cadence behind a phantom send.
func TestACancelledParentStillGivesItsPlaceBack(t *testing.T) {
	cw, sink := noticeWorld(t, "notecancel")
	if cw == nil {
		return
	}
	started, release := make(chan struct{}, 1), make(chan struct{})
	sink.hook = hangUntil("hot:seats", started, release)
	ctx, cancel := context.WithCancel(automationCtx(noticeAutomation, cw.suffix))
	defer cancel()
	type answer struct {
		out map[string]any
		err error
	}
	done := make(chan answer, 1)
	go func() {
		got, err := cw.calls.handleCapacityNotify(ctx, map[string]any{"kind": "hot:seats", "subject": "s", "body": "b"}, 0)
		if err != nil {
			done <- answer{err: err}
			return
		}
		done <- answer{out: nodeMap(t, got[0].Payload)}
	}()
	<-started
	cancel()
	got := <-done
	require.NoError(t, got.err, "the release failed under the cancelled context")
	require.Equal(t, "send_failed", got.out["reason"])
	var n int
	require.NoError(t, cw.db.QueryRowContext(context.Background(), `SELECT count(*) FROM calls_capacity_notice_log`).Scan(&n))
	require.Zero(t, n, "a cancelled send left its place in the log")

	close(release)
	cw.clock.Advance(35 * time.Minute)
	require.Equal(t, true, notifyDirect(t, cw, "hot:seats")["sent"], "not retried after the thirty minutes")
}

// TestAnAbandonedReservationCountsAsFailed: a pending reservation older than the send bound plus
// slack (a process died mid-send) does not count toward the day's cap and its kind is sent again
// on the next pass; a fresh one still counts and still holds its kind.
func TestAnAbandonedReservationCountsAsFailed(t *testing.T) {
	cw, sink := noticeWorld(t, "noteabandon")
	if cw == nil {
		return
	}
	ctx := context.Background()
	now := cw.clock.Now()
	insert := func(kind string, age time.Duration, pending bool) {
		at := now.Add(-age)
		_, err := cw.db.ExecContext(ctx, `INSERT INTO calls_capacity_notice_log (at, kind, level, emailed, discord, pending) VALUES (?, ?, 0, TRUE, FALSE, ?)`, at, kind, pending)
		require.NoError(t, err)
		require.NoError(t, cw.calls.store.claimNotice(ctx, kind, at))
	}
	// Two real mails today, one abandoned reservation (3 minutes old, inside the 4-minute
	// dedupe), one fresh reservation (10 seconds old).
	for _, k := range []string{"over:seats", "over:calls"} {
		insert(k, time.Hour, false)
	}
	insert("hot:seats", 3*time.Minute, true)
	insert("hot:calls", 10*time.Second, true)

	require.Equal(t, "recent", notifyDirect(t, cw, "hot:calls")["reason"], "a fresh reservation no longer holds its kind")
	got := notifyDirect(t, cw, "hot:seats")
	require.Equal(t, true, got["sent"], "an abandoned reservation held its kind: %v", got)
	require.Equal(t, true, got["emailed"], "an abandoned reservation still counted toward the cap (2 real + 1 fresh = 3 leaves a place)")
	require.Equal(t, []string{"hot:seats"}, sink.kinds())
}
