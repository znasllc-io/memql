package calls

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
	callrules "github.com/znasllc-io/memql/component/calls"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/memql"
	// The native purge's plug-in, so a test runs the per-minute recipe whole (nativePurge).
	_ "github.com/znasllc-io/memql/component/retention"
	"github.com/znasllc-io/memql/component/secret"
	"github.com/znasllc-io/memql/integrations/email"
)

// transcript_delivery_db_test.go -- Task E8 of the call transcripts build (design record
// 2026-11-29-transcripts.md, sections 5, 6, 8, 9 and 10) and its first fix round: the per-minute
// pass closes a transcript ten minutes after its call ends, recording its end, its deletion date,
// its last receive sequence and the time the media worker stopped covering the call before it
// ended; it sends each requested copy by email once, one receipt per part, across passes,
// replicas and a lease hand-over; it never sends a copy whose outcome nobody can know, one with
// nothing in it, or one whose reader the host removed; transcript mail has its own budget and
// its own retry schedule, which holds however long a pass takes; a provider's own wait and its
// permanent refusals spend no budget; a slow provider holds back no close and no purge; a part's
// receipt holds nothing derived from the words; and it hands each removal of words to the native
// purge until the purge is marked done. Invitations and booking confirmations for a transcribed
// call say so. The final engine fix wave adds: the purge and the mark name no Callkey (M3); a
// retry is due in the pass it names whichever second that pass starts; a provider record that
// cannot be asked leaves a copy pending; only a refusal about the message or its recipient ends a
// copy at once; the title is fixed at the close; the send half starts with the oldest copy; and a
// throttle that names no wait holds its part a minute.
//
// The mail provider is the only fake (transcriptMailbox). Receipts, budgets, gates, fences
// and the rows are the real engine and database, and a second Service holding none of the
// first one's state (processingReplica) decides the same.
//
// THE PASS IS CLUSTER-WIDE: it reads every deployable's due transcripts, so in a shared database
// it also acts on what other tests left. Every assertion here is about the test's own call:
// messages are counted by the intents of the call's own deliveries (deliveryCall.sent), and a
// pass fails a test only on an error naming the test's room (deliverPass).
//
// Postgres-gated like the rest of the package: MEMQL_REQUIRE_DB=1 turns a skip into a
// failure. These need no database: TestLongTranscriptSplitsIntoNumberedParts,
// TestThePassSendsThroughTheInstallationsEmail, TestTranscriptAttemptDueTakesHalfAPassOfSlack,
// TestOnlyARefusalAboutTheMessageOrTheRecipientEndsACopy, TestTheSendHalfStartsWithTheOldestCopy,
// TestARemovalIsAtOrBeforeTheVersionThatRecordedIt and the first half of TestTranscriptMailBody.

// transcriptMailbox records every message it is handed. fail decides what the provider
// answers for a message (nil: accepted); lost, when it answers true for a message the provider
// accepted, loses the provider's answer (the sender is told an error that says nothing, while
// the provider's own record says it took the message); entered and proceed, when set, hold the
// first send until the test lets it go. Its DeliveryOutcome is the provider's own record, as
// Azure keeps one: a message it accepted is reported accepted, anything else as not known;
// record, when set, answers instead (a record that cannot be read, or one that says the provider
// never took the message).
type transcriptMailbox struct {
	mu       sync.Mutex
	messages []email.Message
	accepted map[string]bool
	fail     func(email.Message) error
	lost     func(email.Message) bool
	record   func(email.Message) (email.Outcome, error)
	entered  chan struct{}
	proceed  chan struct{}
}

func (m *transcriptMailbox) Send(ctx context.Context, msg email.Message, as email.SendAs) error {
	m.mu.Lock()
	m.messages = append(m.messages, msg)
	fail, lost, entered, proceed := m.fail, m.lost, m.entered, m.proceed
	m.entered = nil
	m.mu.Unlock()
	if as.Address != "" || as.FromName != "" {
		return errors.New("the sender identity is the transport's own")
	}
	if entered != nil {
		close(entered)
		select {
		case <-proceed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	var err error
	if fail != nil {
		err = fail(msg)
	}
	if err == nil {
		m.mu.Lock()
		if m.accepted == nil {
			m.accepted = map[string]bool{}
		}
		m.accepted[msg.IntentID] = true
		m.mu.Unlock()
		if lost != nil && lost(msg) {
			return errors.New("the connection closed after the provider took the request")
		}
	}
	return err
}

func (m *transcriptMailbox) DeliveryOutcome(_ context.Context, msg email.Message, _ email.SendAs) (email.Outcome, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.record != nil {
		return m.record(msg)
	}
	if m.accepted[msg.IntentID] {
		return email.OutcomeAccepted, nil
	}
	return email.OutcomeUnknown, nil
}

func (m *transcriptMailbox) sent() []email.Message {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]email.Message(nil), m.messages...)
}

// forgetfulMailbox is a provider that keeps no record of what it was handed (SMTP, Graph):
// what became of a message whose answer was lost can never be learned from it.
type forgetfulMailbox struct{ box *transcriptMailbox }

func (f forgetfulMailbox) Send(ctx context.Context, msg email.Message, as email.SendAs) error {
	return f.box.Send(ctx, msg, as)
}

// deliveryCall is a transcribed call with its host and a guest in it, both microphones leased,
// and the host having said `said` lines through the worker: the services send through box.
type deliveryCall struct {
	cw          *callWorld
	room, token string
	host, guest callrules.Session
	lease       processingBundle
	box         *transcriptMailbox
	svc         *Service
}

func newDeliveryCall(t *testing.T, said int) *deliveryCall {
	t.Helper()
	cw, _, host, start, _ := transcribedProcessingFixture(t, 30)
	if cw == nil {
		return nil
	}
	// The call's own mail rows and transcript rows go with the test, so a later test's pass,
	// which is cluster-wide, finds nothing of this one.
	t.Cleanup(func() {
		concepts := []string{invitationConcept, invitationBudgetConcept, transcriptStateConcept, transcriptSegmentConcept, transcriptDeliveryConcept}
		for _, site := range cw.sites {
			_, _ = cw.db.NewDelete().TableExpr(`"MemoryNodes"`).Where("concept IN (?)", bun.In(concepts)).Where("payload->>'siteId' = ?", siteConcept+":"+site).Exec(context.Background())
		}
	})
	room := start.Call.ID
	hostID := admissionOf(t, cw, host)
	guest, guestID := captureGuest(t, cw.svc, cw, start, "Guest")
	cw.media.setPresent(room, person(hostID, microphone("TR_host_mic")), person(guestID, microphone("TR_guest_mic")))
	b := captureLease(t, cw.svc, cw, room, "")
	c := &deliveryCall{cw: cw, room: room, token: start.Call.GuestToken, host: host, guest: guest, lease: b, box: &transcriptMailbox{}}
	c.svc = cw.svc.WithInvitationSender(func() email.Sender { return c.box })
	for n := range said {
		c.say(t, "TR_host_mic", n)
	}
	return c
}

// say publishes the nth line of one leased microphone.
func (c *deliveryCall) say(t *testing.T, track string, n int) {
	t.Helper()
	from := int64(n) * 16000
	out, err := publishUnder(c.cw.svc, c.cw, c.lease, spoken(c.lease, leasedTrack(t, c.lease, track), from, from+16000))
	requirePublished(t, out, err, "a transcribed call's words are saved")
}

// replica is a second Service with none of the first one's state, sending through sender.
func (c *deliveryCall) replica(t *testing.T, sender email.Sender) *Service {
	t.Helper()
	return processingReplica(t, c.cw).WithInvitationSender(func() email.Sender { return sender })
}

// ask is a reader's email request for its own copy.
func (c *deliveryCall) ask(t *testing.T, sess callrules.Session, address string) {
	t.Helper()
	_, err := transcriptAct(t, c.svc, sess, callrules.HistoryActionRequest{Action: "transcript_email", ID: historyEntryFor(t, c.cw, sess.KeyID, c.room), Email: address})
	require.NoError(t, err)
}

// endAndWait ends the call and moves the clock to the moment its transcript closes.
func (c *deliveryCall) endAndWait(t *testing.T) {
	t.Helper()
	require.NoError(t, c.cw.act(c.host, callrules.HostEnd, ""))
	c.cw.clock.Advance(callrules.TranscriptCloseDelay)
}

// delivery is a reader's delivery row, read fresh.
func (c *deliveryCall) delivery(t *testing.T, sess callrules.Session) *transcriptDelivery {
	t.Helper()
	d := deliveryOf(t, c.cw, c.room, sess.KeyID)
	require.NotNil(t, d, "the reader asked for no copy")
	return d
}

// sent is every message the provider was handed for this call's copies, in order: those whose
// intent names one of the call's own deliveries (partIntent; M7 of the E8 review), so a message
// the cluster-wide pass sent for another test's leftover transcript is not counted here.
func (c *deliveryCall) sent() []email.Message {
	var out []email.Message
	for _, m := range c.box.sent() {
		for _, key := range []string{c.host.KeyID, c.guest.KeyID} {
			if strings.HasPrefix(m.IntentID, transcriptMailPolicy.IntentPrefix+callrules.TranscriptDeliveryID(c.room, key)+"p") {
				out = append(out, m)
				break
			}
		}
	}
	return out
}

// count is how many messages the provider was handed for this call's copies.
func (c *deliveryCall) count() int { return len(c.sent()) }

// pass runs one pass on a replica, failing only on an error naming this call (deliverPass).
func (c *deliveryCall) pass(t *testing.T, svc *Service) []map[string]any {
	t.Helper()
	return deliverPass(t, svc, c.room)
}

// receipt is one part's receipt of a reader's copy, read fresh.
func (c *deliveryCall) receipt(t *testing.T, sess callrules.Session, part int) *invitationReceipt {
	t.Helper()
	r, err := c.cw.svc.store.invitationByID(memql.ContextWithFreshRead(context.Background()), c.cw.owner, "", transcriptPartKey(c.room, sess.KeyID, part))
	require.NoError(t, err)
	return r
}

// requireFinished asserts a delivery reached a final status with its address cleared and no
// retry left, and that the address it held is stored nowhere in the clear.
func requireFinished(t *testing.T, cw *callWorld, d *transcriptDelivery, status, address string) {
	t.Helper()
	require.Equal(t, status, d.Status)
	require.Empty(t, d.SealedEmail, "a finished request keeps no address")
	require.False(t, d.FinishedAt.IsZero())
	require.True(t, d.NextAttemptAt.IsZero(), "a finished request has no retry")
	if address != "" {
		for _, table := range []string{`"MemoryNodes"`, `"SecretMemoryNodes"`} {
			var n int
			require.NoError(t, cw.db.NewRaw(`SELECT count(*) FROM `+table+` WHERE payload::text ILIKE ?`, "%"+address+"%").Scan(context.Background(), &n))
			require.Zero(t, n, "the address is stored in the clear in %s", table)
		}
	}
}

// deliverPass runs one pass on a replica and answers the transcripts it hands to the purge. The
// pass acts on every deployable's due transcripts, another test's leftovers in a shared database
// among them, and names the room of every transcript it could not close or send, so it fails the
// test only on an error naming room (M7 of the E8 review).
func deliverPass(t *testing.T, svc *Service, room string) []map[string]any {
	t.Helper()
	out, err := svc.DeliverTranscripts(context.Background())
	require.NotNil(t, out, "the pass could not read the due transcripts: %v", err)
	requireNoFailureNaming(t, err, room)
	purges, ok := out["purges"].([]map[string]any)
	require.True(t, ok, "the pass answers purges as a list: %#v", out)
	return purges
}

// requireNoFailureNaming fails when one of the failures a pass joined names room.
func requireNoFailureNaming(t *testing.T, err error, room string) {
	t.Helper()
	failures := []error{err}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		failures = joined.Unwrap()
	}
	for _, failure := range failures {
		if failure != nil {
			require.NotContains(t, failure.Error(), room, "the pass failed on this test's call")
		}
	}
}

// partIntent is the provider intent of one part of a reader's copy.
func partIntent(room, key string, part int) string {
	return transcriptMailPolicy.IntentPrefix + transcriptPartKey(room, key, part)
}

// writeLongLines saves n segments of one speaker straight through the store, each `size`
// characters long, from sequence 1: a transcript long enough to need several email parts. It
// writes no rate row, so the close finds the last sequence by reading the derived ids.
func writeLongLines(t *testing.T, cw *callWorld, room, key, name string, n, size int) {
	t.Helper()
	at := cw.clock.Now()
	for i := 1; i <= n; i++ {
		text := fmt.Sprintf("Line %d ", i) + strings.Repeat("x", size)
		g := transcriptSegment{ID: callrules.TranscriptSegmentID(room, int64(i)), SiteID: cw.site, RoomID: room, TrackID: "TR_long", SegmentID: fmt.Sprintf("long-%d", i), SpeakerSeatID: "seat-long", SpeakerKeyID: key, SpeakerName: name, SpeakerKind: string(callrules.KindPerson), Language: "en", Text: text[:size], Sequence: int64(i), Epoch: 1, StartSample: int64(i) * 16000, EndSample: int64(i+1) * 16000, ReceivedAt: at}
		require.NoError(t, cw.svc.store.saveTranscriptSegment(context.Background(), cw.owner, "", g))
	}
}

// exhaustTranscriptBudget spends the site's whole day of transcript mail now: every reservation
// is refused until the day's window ends.
func exhaustTranscriptBudget(t *testing.T, cw *callWorld) {
	t.Helper()
	ctx := context.Background()
	now := cw.clock.Now()
	b, err := cw.svc.store.invitationBudget(memql.ContextWithFreshRead(ctx), cw.owner, "", transcriptMailPolicy.Scope, cw.site)
	require.NoError(t, err)
	if b == nil {
		b = &invitationBudget{Scope: transcriptMailPolicy.Scope, SiteID: cw.site}
	}
	b.MinuteStart, b.DayStart, b.MinuteCount, b.DayCount = now, now, 0, callrules.TranscriptMailSiteDay
	require.NoError(t, cw.svc.store.writeInvitationBudget(ctx, cw.owner, "", *b, now))
}

// transcriptBudgetSpent is how many transcript mail attempts the site's budget counts in its
// current day.
func transcriptBudgetSpent(t *testing.T, cw *callWorld) int {
	t.Helper()
	b, err := cw.svc.store.invitationBudget(memql.ContextWithFreshRead(context.Background()), cw.owner, "", transcriptMailPolicy.Scope, cw.site)
	require.NoError(t, err)
	if b == nil {
		return 0
	}
	return b.DayCount
}

// passClock is a service clock that runs on while a pass works, as a pass in production reads a
// later time at every step: each read is step after the last, counted from the test clock's
// time when the pass began (newPass), which a test moves on the minute as the cron does. It
// stops 20 seconds into a pass: the cluster-wide pass first reads every leftover transcript other
// tests left in a shared database, each read moving the clock, and a pass that ran past its send
// window (30 seconds) would start no copy for reasons that have nothing to do with the test.
type passClock struct {
	mu    sync.Mutex
	base  func() time.Time
	step  time.Duration
	reads int
}

func (p *passClock) now() time.Time {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.reads++
	return p.base().Add(min(time.Duration(p.reads)*p.step, 20*time.Second))
}

func (p *passClock) newPass() {
	p.mu.Lock()
	p.reads = 0
	p.mu.Unlock()
}

// receiptReadsFailing refuses the next reads of an invitation receipt (callsInvitationById), as
// many as it is armed for, as a database briefly unable to answer them would, and passes
// everything else through.
type receiptReadsFailing struct {
	Engine
	armed atomic.Int32
}

func (e *receiptReadsFailing) Execute(ctx context.Context, query string) (any, error) {
	if strings.Contains(query, "callsInvitationById(") {
		for n := e.armed.Load(); n > 0; n = e.armed.Load() {
			if e.armed.CompareAndSwap(n, n-1) {
				return nil, errors.New("test: the receipt read was refused")
			}
		}
	}
	return e.Engine.Execute(ctx, query)
}

// transcriptsAutomationContext is the deliverCallTranscripts automation's own actor, at internal origin,
// as the executor mints it for the engine's tree.
func transcriptsAutomationContext() context.Context {
	ctx := context.Background()
	return auth.ContextWithInternalOrigin(auth.ContextWithAccess(ctx, auth.AutomationActor(auth.AutomationOriginEngine, transcriptsAutomation)))
}

// TestTranscriptClosesTenMinutesAfterTheCall: design section 9. Nine minutes after the call the
// transcript is still open; at ten the pass closes it, on whichever replica runs it, recording
// the call's end, its deletion date 30 days after it (canonical UTC, in the version that
// closes it), the room's last receive sequence and, when the worker stopped covering the call
// before it ended while somebody could be transcribed, that time as a pause. A call whose room
// never ended, or cannot be found, closes 25 hours after it opened, taken to have ended 24 hours
// after it opened, with every saved segment at or below its last sequence; an open call notes
// its final pause to that end.
func TestTranscriptClosesTenMinutesAfterTheCall(t *testing.T) {
	t.Run("ten minutes after the end, with the final pause", func(t *testing.T) {
		c := newDeliveryCall(t, 3)
		if c == nil {
			return
		}
		cw, room := c.cw, c.room
		coveredUntil := journalOf(t, cw, room).CoveredUntil
		// The worker goes away; the call goes on for two minutes and the host ends it.
		cw.clock.Advance(2 * time.Minute)
		require.NoError(t, cw.act(c.host, callrules.HostEnd, ""))
		ended := mustProcessingRoom(t, cw, room)
		require.False(t, ended.open())

		cw.clock.Advance(callrules.TranscriptCloseDelay - time.Minute)
		c.pass(t, c.svc)
		st := mustTranscriptState(t, cw, room)
		require.Equal(t, "open", st.Status, "nine minutes after the call the transcript is still open")
		require.True(t, st.DeleteAt.IsZero())
		require.Empty(t, st.Gaps)

		cw.clock.Advance(time.Minute)
		closedAt := cw.clock.Now()
		c.pass(t, c.replica(t, c.box))
		st = mustTranscriptState(t, cw, room)
		require.Equal(t, "closed", st.Status)
		require.True(t, st.EndedAt.Equal(ended.EndedAt), "the end is the call's")
		require.True(t, st.ClosedAt.Equal(closedAt))
		require.True(t, st.DeleteAt.Equal(persistedCallTime(ended.EndedAt.Add(callrules.TranscriptRetention))), "deleted 30 days after the call")
		require.EqualValues(t, 3, st.LastSequence)
		require.EqualValues(t, rateOf(t, cw, room).TranscriptSequence, st.LastSequence, "the last sequence is the rate row's")
		require.False(t, st.Due, "a closed transcript with nothing left to do leaves the pass's work")
		payload, _ := latestPayload(t, cw.db, transcriptStateConcept, transcriptStateConcept+":"+room)
		require.Equal(t, "closed", payload["status"])
		stored, _ := payload["deleteAt"].(string)
		parsed, err := time.Parse(time.RFC3339Nano, stored)
		require.NoError(t, err)
		require.Equal(t, parsed.UTC().Format(time.RFC3339Nano), stored, "deleteAt is canonical UTC, as the purge compares it")
		require.Len(t, st.Gaps, 1, "the worker's outage ran into the end of the call")
		require.Equal(t, "paused", st.Gaps[0].Kind)
		requireStamp(t, coveredUntil, st.Gaps[0].From, "the pause starts where the coverage ended")
		requireStamp(t, ended.EndedAt, st.Gaps[0].To, "and runs to the end of the call")

		// A reader reads it now; another pass changes nothing.
		page, err := transcriptAct(t, cw.svc, c.guest, callrules.HistoryActionRequest{Action: "transcript_read", ID: historyEntryFor(t, cw, c.guest.KeyID, room)})
		require.NoError(t, err)
		require.Equal(t, "available", page.Status)
		require.Equal(t, []int64{1, 2, 3}, sequencesOf(page.Lines))
		version := st.Version
		cw.clock.Advance(time.Minute)
		c.pass(t, c.svc)
		require.True(t, mustTranscriptState(t, cw, room).Version.Equal(version), "a closed transcript is not written again")
	})

	t.Run("covered to the end, no pause", func(t *testing.T) {
		c := newDeliveryCall(t, 1)
		if c == nil {
			return
		}
		c.endAndWait(t)
		c.pass(t, c.svc)
		st := mustTranscriptState(t, c.cw, c.room)
		require.Equal(t, "closed", st.Status)
		require.Empty(t, st.Gaps, "the worker covered the call until it ended")
	})

	t.Run("a call whose room cannot be found closes 25 hours after it opened", func(t *testing.T) {
		cw := newCallWorld(t, "transcript-stranded", 30)
		if cw == nil {
			return
		}
		ctx := context.Background()
		t.Cleanup(func() {
			_, _ = cw.db.NewDelete().TableExpr(`"MemoryNodes"`).Where("concept IN (?)", bun.In([]string{transcriptStateConcept, transcriptSegmentConcept, transcriptDeliveryConcept})).Where("payload->>'siteId' = ?", siteConcept+":"+cw.site).Exec(context.Background())
		})
		room, opened := transcriptRoomID(), cw.clock.Now()
		st := &transcriptState{ID: room, SiteID: cw.site, OwnerUserID: cw.owner, RoomID: room, Status: "open", OpenedAt: opened, Readers: []string{"key-1"}}
		st.recomputeDue(nil)
		require.NoError(t, cw.svc.store.saveTranscriptState(ctx, cw.owner, "", st, opened))
		// No rate row says how far the sequence went: a hole of more than a hundred lies
		// between the second segment and the last.
		for _, n := range []int64{1, 2, 150} {
			require.NoError(t, cw.svc.store.saveTranscriptSegment(ctx, cw.owner, "", transcriptSegmentFixture(cw, room, n, fmt.Sprintf("words %d", n))))
		}
		cw.clock.Advance(25*time.Hour - time.Minute)
		deliverPass(t, cw.svc, room)
		require.Equal(t, "open", mustTranscriptState(t, cw, room).Status)
		cw.clock.Advance(time.Minute)
		deliverPass(t, cw.svc, room)
		st = mustTranscriptState(t, cw, room)
		require.Equal(t, "closed", st.Status, "a room that cannot be found closes 25 hours after it opened")
		require.True(t, st.EndedAt.Equal(opened.Add(24*time.Hour)), "taken to have ended at the latest a call can last")
		require.True(t, st.DeleteAt.Equal(persistedCallTime(st.EndedAt.Add(callrules.TranscriptRetention))))
		require.EqualValues(t, 150, st.LastSequence, "every saved segment is at or below the last sequence")
		require.Empty(t, st.Gaps)
	})

	// M8(b) of the E8 review: a call whose room is still open -- its seats still in it, its host
	// never ended it -- is closed the same way, and the final pause runs from where the worker's
	// coverage ended to that end, while seats with speech authority were in the call
	// (finalTranscriptPause, judged by their authority now).
	t.Run("an open call that never ended closes 25 hours after it opened, with its final pause", func(t *testing.T) {
		c := newDeliveryCall(t, 1)
		if c == nil {
			return
		}
		cw, room := c.cw, c.room
		require.True(t, mustProcessingRoom(t, cw, room).open())
		opened := mustTranscriptState(t, cw, room).OpenedAt
		require.False(t, opened.IsZero())
		coveredUntil := journalOf(t, cw, room).CoveredUntil
		cw.advanceTo(opened.Add(25*time.Hour - time.Minute))
		c.pass(t, c.svc)
		require.Equal(t, "open", mustTranscriptState(t, cw, room).Status, "an open call's transcript stays open until 25 hours after it opened")
		cw.advanceTo(opened.Add(25 * time.Hour))
		c.pass(t, c.replica(t, c.box))
		st := mustTranscriptState(t, cw, room)
		require.Equal(t, "closed", st.Status)
		require.True(t, st.EndedAt.Equal(opened.Add(24*time.Hour)), "taken to have ended at the latest a call can last")
		require.True(t, st.DeleteAt.Equal(persistedCallTime(st.EndedAt.Add(callrules.TranscriptRetention))))
		require.EqualValues(t, 1, st.LastSequence)
		require.Len(t, st.Gaps, 1, "the worker stopped covering the call a day before that end, while both seats could be transcribed")
		require.Equal(t, "paused", st.Gaps[0].Kind)
		requireStamp(t, coveredUntil, st.Gaps[0].From, "the pause starts where the coverage ended")
		requireStamp(t, opened.Add(24*time.Hour), st.Gaps[0].To, "and runs to the end the close recorded")
		require.True(t, mustProcessingRoom(t, cw, room).open(), "the close records an end on the transcript, not on the room")
	})
}

// TestOneEmailPerRequest: design sections 9 and 10. Each requested copy is sent exactly once:
// across two passes on two replicas, two replicas at once, and a lease hand-over in which a
// pass stopped after the part's receipt was written (and the provider took the message). A
// finished send clears the address; the reader's status shows how it ended.
func TestOneEmailPerRequest(t *testing.T) {
	t.Run("two passes on two replicas", func(t *testing.T) {
		c := newDeliveryCall(t, 2)
		if c == nil {
			return
		}
		cw := c.cw
		c.ask(t, c.guest, " Guest.Copy@Example.TEST ")
		c.ask(t, c.host, "host.copy@example.test")
		c.endAndWait(t)
		other := c.replica(t, c.box)
		c.pass(t, c.svc)
		require.Equal(t, 2, c.count())
		c.pass(t, other)
		cw.clock.Advance(time.Hour)
		c.pass(t, other)
		c.pass(t, c.svc)
		sent := c.sent()
		require.Len(t, sent, 2, "one message per request, whichever pass or replica runs next")
		recipients := []string{sent[0].To, sent[1].To}
		require.ElementsMatch(t, []string{"guest.copy@example.test", "host.copy@example.test"}, recipients)
		ended := mustProcessingRoom(t, cw, c.room)
		for _, m := range sent {
			require.Equal(t, "Transcript: "+callTitle(ended.Title, ended.OpenedAt), m.Subject)
			require.Empty(t, m.HTMLBody)
		}
		for sess, address := range map[*callrules.Session]string{&c.guest: "guest.copy@example.test", &c.host: "host.copy@example.test"} {
			d := c.delivery(t, *sess)
			requireFinished(t, cw, d, "sent", address)
			require.Equal(t, 1, d.Parts)
			require.Zero(t, d.Attempts)
			status, err := transcriptAct(t, c.svc, *sess, callrules.HistoryActionRequest{Action: "transcript_status", ID: historyEntryFor(t, cw, sess.KeyID, c.room)})
			require.NoError(t, err)
			require.Equal(t, &callrules.HistoryTranscriptEmail{Address: "", Status: "sent"}, status.Email)
		}
		require.False(t, mustTranscriptState(t, cw, c.room).Due)
	})

	t.Run("two replicas at once", func(t *testing.T) {
		c := newDeliveryCall(t, 1)
		if c == nil {
			return
		}
		c.ask(t, c.guest, "guest@example.test")
		c.endAndWait(t)
		c.box.entered, c.box.proceed = make(chan struct{}), make(chan struct{})
		entered, proceed := c.box.entered, c.box.proceed
		first := make(chan error, 1)
		go func() {
			_, err := c.svc.DeliverTranscripts(context.Background())
			first <- err
		}()
		select {
		case <-entered:
		case err := <-first:
			t.Fatalf("the first pass did not reach the provider: %v", err)
		case <-time.After(30 * time.Second):
			t.Fatal("the first pass did not reach the provider")
		}
		c.pass(t, c.replica(t, c.box))
		require.Equal(t, 1, c.count(), "the other replica finds the part in flight and sends nothing")
		require.Equal(t, "pending", c.delivery(t, c.guest).Status)
		close(proceed)
		requireNoFailureNaming(t, <-first, c.room)
		requireFinished(t, c.cw, c.delivery(t, c.guest), "sent", "guest@example.test")
		c.pass(t, c.replica(t, c.box))
		require.Equal(t, 1, c.count())
	})

	t.Run("a lease hand-over after the receipt was written", func(t *testing.T) {
		c := newDeliveryCall(t, 1)
		if c == nil {
			return
		}
		cw := c.cw
		c.ask(t, c.guest, "guest@example.test")
		c.endAndWait(t)
		// The pass on the first replica sends, and stops before it records the answer: its
		// write of the part's final status never lands.
		broken, engine := failingService(cw, "updateCallsInvitation")
		c.pass(t, broken.WithInvitationSender(func() email.Sender { return c.box }))
		require.Positive(t, engine.failures)
		require.Equal(t, 1, c.count())
		receipt := c.receipt(t, c.guest, 1)
		require.NotNil(t, receipt)
		require.Equal(t, "attempting", receipt.Status, "the receipt was written before the provider was asked")
		d := c.delivery(t, c.guest)
		require.Equal(t, "pending", d.Status, "an outcome not yet known is not a final status")
		require.NotEmpty(t, d.SealedEmail)

		// The lease moves to the other replica. While the attempt may still be in flight it
		// sends nothing; once it is not, the provider's record says the message was taken.
		other := c.replica(t, c.box)
		c.pass(t, other)
		require.Equal(t, 1, c.count())
		require.Equal(t, "pending", c.delivery(t, c.guest).Status)
		cw.clock.Advance(time.Minute)
		c.pass(t, other)
		require.Equal(t, 1, c.count(), "the part is never sent again")
		requireFinished(t, cw, c.delivery(t, c.guest), "sent", "guest@example.test")
	})

	t.Run("captured by the local transport", func(t *testing.T) {
		c := newDeliveryCall(t, 1)
		if c == nil {
			return
		}
		cw := c.cw
		capture := bookingTestCaptureSender(t, cw)
		svc := cw.svc.WithInvitationSender(func() email.Sender { return capture })
		c.ask(t, c.guest, "guest.capture@example.test")
		c.endAndWait(t)
		c.pass(t, svc)
		c.pass(t, c.replica(t, capture))
		requireFinished(t, cw, c.delivery(t, c.guest), "captured", "guest.capture@example.test")
		var stored []memorynodes.MemoryNode
		require.NoError(t, cw.db.NewSelect().Model(&stored).Where("concept = ?", "v1:email:capturedMessage").Scan(context.Background()))
		found := 0
		for _, row := range stored {
			var payload map[string]any
			require.NoError(t, json.Unmarshal(row.Payload, &payload))
			sealed, _ := payload["encryptedValue"].(string)
			plain, err := secret.Decrypt(sealed)
			if err != nil {
				continue // another test's master key
			}
			var message email.Message
			require.NoError(t, json.Unmarshal([]byte(plain), &message))
			if message.IntentID != partIntent(c.room, c.guest.KeyID, 1) {
				continue
			}
			found++
			id := row.ID
			t.Cleanup(func() {
				_, _ = cw.db.NewDelete().Model((*memorynodes.MemoryNode)(nil)).Where("concept = ? AND id = ?", "v1:email:capturedMessage", id).Exec(context.Background())
			})
			require.Equal(t, "guest.capture@example.test", message.To)
		}
		require.Equal(t, 1, found, "the capture transport stores exactly one message for the request")
	})
}

// TestUnknownSendIsNeverRepeated: design section 9 and the plan's review focus 5. A send whose
// provider outcome nobody can know -- an answer that says nothing, or a crash after the send
// with no provider record -- ends uncertain with its address cleared, and no later pass sends
// it, or any later part of the same copy, again.
func TestUnknownSendIsNeverRepeated(t *testing.T) {
	t.Run("an answer that says nothing", func(t *testing.T) {
		c := newDeliveryCall(t, 1)
		if c == nil {
			return
		}
		cw := c.cw
		c.box.fail = func(email.Message) error { return errors.New("the connection closed after the request was written") }
		c.ask(t, c.guest, "guest@example.test")
		c.endAndWait(t)
		c.pass(t, c.svc)
		require.Equal(t, 1, c.count())
		requireFinished(t, cw, c.delivery(t, c.guest), "uncertain", "guest@example.test")
		require.Equal(t, "unknown", c.receipt(t, c.guest, 1).Status)
		c.box.fail = nil
		cw.clock.Advance(time.Hour)
		c.pass(t, c.svc)
		c.pass(t, c.replica(t, c.box))
		require.Equal(t, 1, c.count(), "an unknown outcome is never sent again")
		require.Equal(t, "uncertain", c.delivery(t, c.guest).Status)
		require.False(t, mustTranscriptState(t, cw, c.room).Due)
	})

	t.Run("a crash after the send, with no provider record", func(t *testing.T) {
		c := newDeliveryCall(t, 1)
		if c == nil {
			return
		}
		cw := c.cw
		forgetful := forgetfulMailbox{box: c.box}
		c.ask(t, c.guest, "guest@example.test")
		c.endAndWait(t)
		broken, _ := failingService(cw, "updateCallsInvitation")
		c.pass(t, broken.WithInvitationSender(func() email.Sender { return forgetful }))
		require.Equal(t, 1, c.count())
		require.Equal(t, "pending", c.delivery(t, c.guest).Status)
		cw.clock.Advance(time.Minute)
		other := c.replica(t, forgetful)
		c.pass(t, other)
		requireFinished(t, cw, c.delivery(t, c.guest), "uncertain", "guest@example.test")
		cw.clock.Advance(time.Hour)
		c.pass(t, other)
		require.Equal(t, 1, c.count(), "a message that may have gone is never sent again")
	})

	t.Run("a later part's outcome unknown", func(t *testing.T) {
		c := newDeliveryCall(t, 0)
		if c == nil {
			return
		}
		cw := c.cw
		writeLongLines(t, cw, c.room, c.host.KeyID, "Host", 100, 4000)
		c.box.fail = func(m email.Message) error {
			if strings.Contains(m.Subject, "(part 2 of ") {
				return errors.New("the request timed out")
			}
			return nil
		}
		c.ask(t, c.guest, "guest@example.test")
		c.endAndWait(t)
		c.pass(t, c.svc)
		sent := c.sent()
		require.Len(t, sent, 2, "the first part was taken, the second's answer was lost, the third never went")
		require.Contains(t, sent[0].Subject, "(part 1 of 3)")
		require.Contains(t, sent[1].Subject, "(part 2 of 3)")
		d := c.delivery(t, c.guest)
		requireFinished(t, cw, d, "uncertain", "guest@example.test")
		require.Equal(t, 1, d.Parts, "parts counts what the provider took")
		c.box.fail = nil
		cw.clock.Advance(time.Hour)
		c.pass(t, c.svc)
		require.Equal(t, 2, c.count())
	})
}

// TestALostFinalStatusIsDecidedFromTheProvidersRecord: M3 of the E8 review. A part's send that
// answers "unknown" because only the write of its final status was lost leaves the copy pending,
// whatever the age of the receipt's attempt, and so does a re-read of the receipt that fails: the
// next pass decides the part from the provider's own record (invitationReplay), so a part the
// provider took is counted sent and the parts after it follow, each once. Only a receipt that
// itself says unknown -- the provider's answer said nothing -- ends the copy uncertain, after
// the provider's record is asked once more: a part it says it took counts as sent.
func TestALostFinalStatusIsDecidedFromTheProvidersRecord(t *testing.T) {
	// The review's scenario: the provider accepts part 1 of 3 after a send long enough that the
	// receipt is past its 30-second in-flight time, then the finalization's wait for the receipt's
	// gate fails (ErrWriteGateBusy: the test holds the gate from another session).
	t.Run("the finalization's gate wait fails after the provider accepted a part", func(t *testing.T) {
		c := newDeliveryCall(t, 0)
		if c == nil {
			return
		}
		cw := c.cw
		writeLongLines(t, cw, c.room, c.host.KeyID, "Host", 100, 4000)
		c.ask(t, c.guest, "guest@example.test")
		c.endAndWait(t)
		var hold func()
		t.Cleanup(func() {
			if hold != nil {
				hold()
			}
		})
		c.box.fail = func(m email.Message) error {
			if hold == nil && strings.Contains(m.Subject, "(part 1 of ") {
				cw.clock.Advance(31 * time.Second)
				release, err := memql.AcquireWriteGate(context.Background(), sharedBoot.gates, invitationGate(transcriptPartKey(c.room, c.guest.KeyID, 1)))
				require.NoError(t, err)
				hold = release
			}
			return nil
		}
		c.pass(t, c.svc)
		hold()
		hold = func() {}
		require.Equal(t, 1, c.count(), "part 1 went, and the copy waits on its outcome")
		require.Equal(t, "attempting", c.receipt(t, c.guest, 1).Status, "its final status was never written")
		d := c.delivery(t, c.guest)
		require.Equal(t, "pending", d.Status, "a final status that was not written is not an unknown outcome")
		require.NotEmpty(t, d.SealedEmail)

		cw.clock.Advance(time.Minute)
		c.pass(t, c.replica(t, c.box))
		sent := c.sent()
		require.Len(t, sent, 3, "part 1 is never sent again, and parts 2 and 3 follow")
		for i, m := range sent {
			require.Contains(t, m.Subject, fmt.Sprintf("(part %d of 3)", i+1))
		}
		require.Equal(t, "sent", c.receipt(t, c.guest, 1).Status, "the provider's record decided part 1")
		d = c.delivery(t, c.guest)
		requireFinished(t, cw, d, "sent", "guest@example.test")
		require.Equal(t, 3, d.Parts)
	})

	// The finalization's read of the receipt fails, so its final status is not written, and the
	// re-read after the send fails too.
	t.Run("a re-read that fails leaves the copy pending", func(t *testing.T) {
		c := newDeliveryCall(t, 1)
		if c == nil {
			return
		}
		cw := c.cw
		c.ask(t, c.guest, "guest@example.test")
		c.endAndWait(t)
		store := *cw.svc.store
		reads := &receiptReadsFailing{Engine: store.engine}
		store.engine = reads
		broken := *cw.svc
		broken.store = &store
		c.box.fail = func(email.Message) error {
			cw.clock.Advance(31 * time.Second)
			reads.armed.Store(2)
			return nil
		}
		// A read the database refused is the pass's failure to report, so this pass is not
		// required to name no failure of the call.
		out, _ := broken.WithInvitationSender(func() email.Sender { return c.box }).DeliverTranscripts(context.Background())
		require.NotNil(t, out)
		require.Zero(t, reads.armed.Load(), "both reads after the send were refused")
		require.Equal(t, 1, c.count())
		d := c.delivery(t, c.guest)
		require.Equal(t, "pending", d.Status, "a receipt nobody could read is no unknown outcome")
		require.NotEmpty(t, d.SealedEmail)

		c.box.fail = nil
		cw.clock.Advance(time.Minute)
		c.pass(t, c.replica(t, c.box))
		require.Equal(t, 1, c.count(), "never sent again")
		requireFinished(t, cw, c.delivery(t, c.guest), "sent", "guest@example.test")
	})

	// The provider took part 2 but its answer said nothing, so the receipt says unknown; the
	// provider's own record, asked once more before the copy would end uncertain, says it took
	// it, and part 3 follows.
	t.Run("an unknown answer the provider's record says was taken", func(t *testing.T) {
		c := newDeliveryCall(t, 0)
		if c == nil {
			return
		}
		cw := c.cw
		writeLongLines(t, cw, c.room, c.host.KeyID, "Host", 100, 4000)
		c.box.lost = func(m email.Message) bool { return strings.Contains(m.Subject, "(part 2 of ") }
		c.ask(t, c.guest, "guest@example.test")
		c.endAndWait(t)
		c.pass(t, c.svc)
		sent := c.sent()
		require.Len(t, sent, 3, "each part once: part 2 is asked of the provider's record, not sent again")
		for i, m := range sent {
			require.Contains(t, m.Subject, fmt.Sprintf("(part %d of 3)", i+1))
		}
		require.Equal(t, "sent", c.receipt(t, c.guest, 2).Status)
		d := c.delivery(t, c.guest)
		requireFinished(t, cw, d, "sent", "guest@example.test")
		require.Equal(t, 3, d.Parts)
	})
}

// lostFirstPart sends a three-part copy whose first part the provider accepts after a send long
// enough that its receipt is past its in-flight time, while the finalization's wait for the
// receipt's gate fails (the test holds the gate from another session): the receipt stays
// attempting and the copy pending, to be decided from the provider's record at a later pass.
func lostFirstPart(t *testing.T) *deliveryCall {
	t.Helper()
	c := newDeliveryCall(t, 0)
	if c == nil {
		return nil
	}
	cw := c.cw
	writeLongLines(t, cw, c.room, c.host.KeyID, "Host", 100, 4000)
	c.ask(t, c.guest, "guest@example.test")
	c.endAndWait(t)
	var hold func()
	t.Cleanup(func() {
		if hold != nil {
			hold()
		}
	})
	c.box.fail = func(m email.Message) error {
		if hold == nil && strings.Contains(m.Subject, "(part 1 of ") {
			cw.clock.Advance(31 * time.Second)
			release, err := memql.AcquireWriteGate(context.Background(), sharedBoot.gates, invitationGate(transcriptPartKey(c.room, c.guest.KeyID, 1)))
			require.NoError(t, err)
			hold = release
		}
		return nil
	}
	c.pass(t, c.svc)
	hold()
	hold = func() {}
	c.box.fail = nil
	require.Equal(t, 1, c.count())
	require.Equal(t, "attempting", c.receipt(t, c.guest, 1).Status)
	require.Equal(t, "pending", c.delivery(t, c.guest).Status)
	return c
}

// TestAProvidersRecordThatCannotBeAskedLeavesTheCopyPending: Minor 2 of the E8 fix-round
// re-review (controller ruling for the final fix wave). A part whose final status was lost is
// decided from the provider's own record at a later pass. When that pass cannot reach the sender,
// or cannot read its record, nothing is known yet: the copy stays pending with its address, the
// pass reports the room, and the next pass asks again. Only a record that answers unknown, or the
// end of the retry window, ends the copy uncertain. A record that says the provider never took a
// part has it sent again on the copy's schedule.
func TestAProvidersRecordThatCannotBeAskedLeavesTheCopyPending(t *testing.T) {
	// unaskedPass runs a pass whose replay cannot ask the provider's record: the pass reports it,
	// and the copy is still pending, its address kept, its part not sent again.
	unaskedPass := func(t *testing.T, c *deliveryCall, svc *Service) {
		t.Helper()
		out, err := svc.DeliverTranscripts(context.Background())
		require.NotNil(t, out)
		require.ErrorIs(t, err, errMailRecordUnreadable, "the pass reports the record it could not ask")
		d := c.delivery(t, c.guest)
		require.Equal(t, "pending", d.Status, "a record nobody could ask is no unknown outcome")
		require.NotEmpty(t, d.SealedEmail)
		require.Equal(t, "attempting", c.receipt(t, c.guest, 1).Status)
		require.Equal(t, 1, c.count(), "nothing is sent while the record cannot be asked")
	}

	t.Run("a sender that cannot be reached", func(t *testing.T) {
		c := lostFirstPart(t)
		if c == nil {
			return
		}
		c.cw.clock.Advance(time.Minute)
		unaskedPass(t, c, c.replica(t, nil))
		c.cw.clock.Advance(time.Minute)
		c.pass(t, c.replica(t, c.box))
		sent := c.sent()
		require.Len(t, sent, 3, "part 1 is never sent again, and parts 2 and 3 follow")
		for i, m := range sent {
			require.Contains(t, m.Subject, fmt.Sprintf("(part %d of 3)", i+1))
		}
		d := c.delivery(t, c.guest)
		requireFinished(t, c.cw, d, "sent", "guest@example.test")
		require.Equal(t, 3, d.Parts)
	})

	t.Run("a record that cannot be read", func(t *testing.T) {
		c := lostFirstPart(t)
		if c == nil {
			return
		}
		c.box.record = func(email.Message) (email.Outcome, error) {
			return email.OutcomeUnknown, errors.New("test: the provider's record could not be read")
		}
		c.cw.clock.Advance(time.Minute)
		unaskedPass(t, c, c.svc)
		c.box.record = nil
		c.cw.clock.Advance(time.Minute)
		c.pass(t, c.svc)
		require.Len(t, c.sent(), 3)
		d := c.delivery(t, c.guest)
		requireFinished(t, c.cw, d, "sent", "guest@example.test")
		require.Equal(t, 3, d.Parts)
	})

	t.Run("a record that answers unknown", func(t *testing.T) {
		c := lostFirstPart(t)
		if c == nil {
			return
		}
		c.box.record = func(email.Message) (email.Outcome, error) { return email.OutcomeUnknown, nil }
		c.cw.clock.Advance(time.Minute)
		c.pass(t, c.svc)
		d := c.delivery(t, c.guest)
		requireFinished(t, c.cw, d, "uncertain", "guest@example.test")
		require.Zero(t, d.Parts)
		require.Equal(t, 1, c.count(), "an outcome nobody can know is never sent again")
	})

	t.Run("the retry window ends while the record cannot be asked", func(t *testing.T) {
		c := lostFirstPart(t)
		if c == nil {
			return
		}
		closedAt := mustTranscriptState(t, c.cw, c.room).ClosedAt
		c.cw.clock.Advance(time.Minute)
		unaskedPass(t, c, c.replica(t, nil))
		c.cw.advanceTo(closedAt.Add(callrules.TranscriptMailRetryWindow))
		out, _ := c.replica(t, nil).DeliverTranscripts(context.Background())
		require.NotNil(t, out)
		d := c.delivery(t, c.guest)
		requireFinished(t, c.cw, d, "uncertain", "guest@example.test")
		require.Zero(t, d.Parts)
		require.Equal(t, 1, c.count(), "never sent again")
	})

	t.Run("a record that says the provider never took the part", func(t *testing.T) {
		c := newDeliveryCall(t, 1)
		if c == nil {
			return
		}
		c.box.fail = func(email.Message) error { return errors.New("test: the request timed out") }
		c.box.record = func(email.Message) (email.Outcome, error) { return email.OutcomeNotAccepted, nil }
		c.ask(t, c.guest, "guest@example.test")
		c.endAndWait(t)
		c.pass(t, c.svc)
		require.Equal(t, 1, c.count())
		d := c.delivery(t, c.guest)
		require.Equal(t, "pending", d.Status, "a part the provider says it never took ends nothing")
		require.Equal(t, 1, d.Attempts)
		require.Equal(t, "retryable", c.receipt(t, c.guest, 1).Status, "the provider's record says the part may be sent again")
		c.box.fail, c.box.record = nil, nil
		c.cw.advanceTo(d.NextAttemptAt)
		c.pass(t, c.svc)
		require.Equal(t, 2, c.count(), "the part nobody received is sent again, once")
		requireFinished(t, c.cw, c.delivery(t, c.guest), "sent", "guest@example.test")
	})
}

// unregisteredSenderRefusal is the sentence the email integration refuses a sender with when the
// organization's domain has not registered it, which email.SenderRefusal names "unregistered"
// (TestOnlyARefusalAboutTheMessageOrTheRecipientEndsACopy checks that it still does).
const unregisteredSenderRefusal = "choose a verified sender belonging to this organization"

// TestAnInstallationRefusalRetriesOnTheSchedule: Minor 3 of the E8 fix-round re-review
// (controller ruling for the final fix wave). Only a refusal about the message or its recipient
// ends a copy not_sent at once. A refusal about the installation -- a rotated access key (401), a
// sender whose verification lapsed -- refuses every message until an operator fixes it, so the copy
// waits on its schedule within the retry window and goes once the installation is fixed.
func TestAnInstallationRefusalRetriesOnTheSchedule(t *testing.T) {
	for name, refusal := range map[string]error{
		"a rotated access key":        &email.SendError{StatusCode: http.StatusUnauthorized, Permanent: true, NotAccepted: true, Detail: "Azure did not accept the message"},
		"a sender no longer verified": &email.SendError{Permanent: true, NotAccepted: true, Detail: unregisteredSenderRefusal},
	} {
		t.Run(name, func(t *testing.T) {
			c := newDeliveryCall(t, 1)
			if c == nil {
				return
			}
			cw := c.cw
			c.box.fail = func(email.Message) error { return refusal }
			c.ask(t, c.guest, "guest@example.test")
			c.endAndWait(t)
			closedAt := cw.clock.Now()
			c.pass(t, c.svc)
			require.Equal(t, 1, c.count())
			d := c.delivery(t, c.guest)
			require.Equal(t, "pending", d.Status, "a refusal about the installation does not end the copy")
			require.NotEmpty(t, d.SealedEmail)
			require.Equal(t, 1, d.Attempts)
			require.True(t, d.NextAttemptAt.Equal(closedAt.Add(time.Minute)), "retried on the schedule: %s", d.NextAttemptAt)
			require.Equal(t, "retryable", c.receipt(t, c.guest, 1).Status)

			c.box.fail = nil // the operator fixed the installation
			cw.advanceTo(d.NextAttemptAt)
			c.pass(t, c.replica(t, c.box))
			require.Equal(t, 2, c.count())
			requireFinished(t, cw, c.delivery(t, c.guest), "sent", "guest@example.test")
		})
	}
}

// TestOnlyARefusalAboutTheMessageOrTheRecipientEndsACopy: mailRefusedForGood, which needs no
// database. A permanent refusal about the message or its recipient ends a copy; one about the
// installation (a credential, a permission, a sender or resource the provider does not find, a
// sender configuration a person fixes), a throttle, a server error and an error nobody classified
// do not.
func TestOnlyARefusalAboutTheMessageOrTheRecipientEndsACopy(t *testing.T) {
	require.Equal(t, "unregistered", email.SenderRefusal(&email.SendError{Permanent: true, NotAccepted: true, Detail: unregisteredSenderRefusal}), "the email integration still names the refusal these tests write")
	for name, c := range map[string]struct {
		err     error
		forGood bool
	}{
		"a refused recipient (400)":             {&email.SendError{StatusCode: http.StatusBadRequest, Permanent: true, NotAccepted: true}, true},
		"a message too large (413)":             {&email.SendError{StatusCode: http.StatusRequestEntityTooLarge, Permanent: true, NotAccepted: true}, true},
		"a recipient refused before submission": {&email.SendError{Permanent: true, NotAccepted: true, Detail: "recipient address is invalid"}, true},
		"a rotated access key (401)":            {&email.SendError{StatusCode: http.StatusUnauthorized, Permanent: true, NotAccepted: true}, false},
		"a credential without permission (403)": {&email.SendError{StatusCode: http.StatusForbidden, Permanent: true, NotAccepted: true}, false},
		"a sender the provider does not find":   {&email.SendError{StatusCode: http.StatusNotFound, Permanent: true, NotAccepted: true}, false},
		"a proxy that wants credentials":        {&email.SendError{StatusCode: http.StatusProxyAuthRequired, Permanent: true, NotAccepted: true}, false},
		"a sender no longer verified":           {&email.SendError{Permanent: true, NotAccepted: true, Detail: unregisteredSenderRefusal}, false},
		"a throttle":                            {&email.SendError{StatusCode: http.StatusTooManyRequests, Throttled: true, NotAccepted: true}, false},
		"a server error":                        {&email.SendError{StatusCode: http.StatusBadGateway, NotAccepted: true}, false},
		"an error nobody classified":            {errors.New("test: something failed"), false},
	} {
		require.Equal(t, c.forGood, mailRefusedForGood(c.err), name)
	}
}

// TestARenameAfterTheCloseChangesNoPart: Minor 4 of the E8 fix-round re-review (controller ruling
// for the final fix wave). The composition is fixed at the close: the title the close used is
// recorded on the transcript state, and every part of every copy is composed from it. Here part 2
// of a two-part copy is refused, and the host renames the ended call to a title long enough to move
// the boundary between the parts by a line; the retried part 2 is the part 2 composed before, so no
// line is repeated or dropped at the boundary, and the new title is in no part.
func TestARenameAfterTheCloseChangesNoPart(t *testing.T) {
	c := newDeliveryCall(t, 0)
	if c == nil {
		return
	}
	ctx := context.Background()
	cw := c.cw
	writeLongLines(t, cw, c.room, c.host.KeyID, "Host", 800, 250)
	c.box.fail = func(m email.Message) error {
		if strings.Contains(m.Subject, "(part 2 of ") {
			return &email.SendError{NotAccepted: true, Detail: "test: the mailbox is not taking mail now"}
		}
		return nil
	}
	c.ask(t, c.guest, "guest@example.test")
	c.endAndWait(t)
	c.pass(t, c.svc)
	sent := c.sent()
	require.Len(t, sent, 2, "part 1 taken, part 2 refused")
	require.Contains(t, sent[1].Subject, "(part 2 of 2)")
	d := c.delivery(t, c.guest)
	require.Equal(t, "pending", d.Status)

	renamed := strings.Repeat("\U0001F600", 80)
	_, err := cw.svc.HistoryAction(ctx, c.host, callrules.HistoryActionRequest{Action: "rename", ID: historyEntryFor(t, cw, c.host.KeyID, c.room), Title: &renamed})
	require.NoError(t, err)
	room, err := cw.svc.store.roomByID(memql.ContextWithFreshRead(ctx), cw.owner, "", c.room)
	require.NoError(t, err)
	require.Equal(t, renamed, room.Title, "the ended call was renamed")
	firstLine := func(m email.Message) string {
		i := strings.Index(m.TextBody, "] Host: Line ")
		require.GreaterOrEqual(t, i, 0)
		return m.TextBody[i+len("] Host: Line ") : i+len("] Host: Line ")+4]
	}
	// The rename would move the boundary: composed under the new title, part 2 starts a line early.
	st := mustTranscriptState(t, cw, c.room)
	require.NotEmpty(t, st.Title, "the close records the title it composed with")
	require.NotEqual(t, renamed, st.Title)
	require.Equal(t, "Transcript: "+st.Title+" (part 2 of 2)", sent[1].Subject)
	lines, err := cw.svc.transcriptMailLines(ctx, cw.owner, "", st)
	require.NoError(t, err)
	moved := composeTranscriptMail(renamed, room.OpenedAt, st.EndedAt, st.Gaps, len(st.Removals), lines)
	require.Len(t, moved, 2)
	require.NotEqual(t, firstLine(sent[1]), firstLine(moved[1]), "the test's lines are such that the new title moves the boundary")

	c.box.fail = nil
	cw.advanceTo(d.NextAttemptAt)
	c.pass(t, c.replica(t, c.box))
	sent = c.sent()
	require.Len(t, sent, 3)
	require.Equal(t, sent[1].Subject, sent[2].Subject, "the retried part 2 carries the title the close used")
	require.Equal(t, sent[1].TextBody, sent[2].TextBody, "the retried part 2 is the part 2 composed before")
	for _, m := range sent {
		require.NotContains(t, m.Subject+m.TextBody, renamed, "a rename after the close is in no part")
	}
	requireFinished(t, cw, c.delivery(t, c.guest), "sent", "guest@example.test")
}

// TestEmptyTranscriptSendsNothing: design section 8, "If nothing was transcribed by close, no
// email is sent and the address is deleted" -- nothing saved at all, or every saved line a
// Callkey's that removed its words.
func TestEmptyTranscriptSendsNothing(t *testing.T) {
	t.Run("nothing was said", func(t *testing.T) {
		c := newDeliveryCall(t, 0)
		if c == nil {
			return
		}
		c.ask(t, c.guest, "guest@example.test")
		c.endAndWait(t)
		c.pass(t, c.svc)
		require.Zero(t, c.count())
		d := c.delivery(t, c.guest)
		requireFinished(t, c.cw, d, "not_sent", "guest@example.test")
		require.Zero(t, d.Parts)
		st := mustTranscriptState(t, c.cw, c.room)
		require.Equal(t, "closed", st.Status)
		require.Zero(t, st.LastSequence)
		require.False(t, st.Due)
	})

	t.Run("every line was a participant's who removed their words", func(t *testing.T) {
		c := newDeliveryCall(t, 0)
		if c == nil {
			return
		}
		ctx := context.Background()
		c.say(t, "TR_guest_mic", 0)
		c.say(t, "TR_guest_mic", 1)
		c.ask(t, c.host, "host@example.test")
		require.NoError(t, c.cw.svc.Leave(ctx, c.guest))
		_, err := transcriptAct(t, c.svc, c.guest, callrules.HistoryActionRequest{Action: "transcript_remove", ID: historyEntryFor(t, c.cw, c.guest.KeyID, c.room), Acknowledged: true})
		require.NoError(t, err)
		c.endAndWait(t)
		c.pass(t, c.svc)
		require.Zero(t, c.count())
		requireFinished(t, c.cw, c.delivery(t, c.host), "not_sent", "host@example.test")
	})
}

// TestCancelledRequestIsNotSent: design section 7. A participant the host removed before the
// close is sent nothing; and when the removal recorded the reader's removal but its cancel of
// the request failed, the pass asks the reader rules again before sending and cancels it.
func TestCancelledRequestIsNotSent(t *testing.T) {
	t.Run("removed by the host before the close", func(t *testing.T) {
		c := newDeliveryCall(t, 1)
		if c == nil {
			return
		}
		c.ask(t, c.guest, "guest@example.test")
		require.NoError(t, c.cw.act(c.host, callrules.HostRemove, c.guest.SeatID))
		before := c.delivery(t, c.guest)
		require.Equal(t, "cancelled", before.Status)
		c.endAndWait(t)
		c.pass(t, c.svc)
		require.Zero(t, c.count())
		after := c.delivery(t, c.guest)
		require.Equal(t, "cancelled", after.Status)
		require.True(t, after.Version.Equal(before.Version), "a cancelled request is not written again")
	})

	t.Run("the removal's cancel failed", func(t *testing.T) {
		c := newDeliveryCall(t, 1)
		if c == nil {
			return
		}
		ctx := context.Background()
		c.ask(t, c.guest, "guest@example.test")
		broken, _ := failingService(c.cw, "saveCallsTranscriptDelivery")
		require.Error(t, broken.Host(ctx, c.host, callrules.HostActionRequest{Action: callrules.HostRemove, Seat: c.guest.SeatID}))
		require.Contains(t, mustTranscriptState(t, c.cw, c.room).RemovedReaders, c.guest.KeyID, "the reader's removal was recorded first")
		require.Equal(t, "pending", c.delivery(t, c.guest).Status, "its cancel did not land")
		c.endAndWait(t)
		c.pass(t, c.svc)
		require.Zero(t, c.count(), "a reader the host removed is sent nothing")
		requireFinished(t, c.cw, c.delivery(t, c.guest), "cancelled", "guest@example.test")
	})
}

// TestArchivingDoesNotCancelACopy: design section 6 and the ruling at E8 (M8 of its review). A
// reader who archives the call's History entry after asking for a copy, before the transcript
// closes, ends their reading in History and is still sent the copy they asked for: the send
// reads no History entry.
func TestArchivingDoesNotCancelACopy(t *testing.T) {
	c := newDeliveryCall(t, 1)
	if c == nil {
		return
	}
	cw := c.cw
	c.ask(t, c.guest, "guest@example.test")
	require.NoError(t, cw.act(c.host, callrules.HostEnd, ""))
	entry := historyEntryFor(t, cw, c.guest.KeyID, c.room)
	archiveEntry(t, cw, c.guest, entry)
	_, err := transcriptAct(t, cw.svc, c.guest, callrules.HistoryActionRequest{Action: "transcript_status", ID: entry})
	require.Error(t, err, "an archived entry reads no transcript")
	cw.clock.Advance(callrules.TranscriptCloseDelay)
	c.pass(t, c.svc)
	sent := c.sent()
	require.Len(t, sent, 1, "archiving ended reading, not the copy the reader asked for")
	require.Equal(t, "guest@example.test", sent[0].To)
	requireFinished(t, cw, c.delivery(t, c.guest), "sent", "guest@example.test")
}

// TestTranscriptMailHasItsOwnBudget: design section 8. With the site's invitation budget used
// up a transcript copy still goes; with the transcript budget used up the request waits,
// retries after 1, 2, 4 and 8 minutes and then every 15, and ends not_sent, its address
// cleared, once TranscriptMailRetryWindow has passed since the close.
func TestTranscriptMailHasItsOwnBudget(t *testing.T) {
	t.Run("invitations used up, transcripts still go", func(t *testing.T) {
		c := newDeliveryCall(t, 1)
		if c == nil {
			return
		}
		ctx := context.Background()
		cw := c.cw
		now := cw.clock.Now()
		require.NoError(t, cw.svc.store.writeInvitationBudget(ctx, cw.owner, "", invitationBudget{Scope: invitationMailPolicy.Scope, SiteID: cw.site, MinuteStart: now, DayStart: now, MinuteCount: invitationSiteMinute, DayCount: invitationSiteDay}, now))
		_, err := c.svc.Invite(ctx, c.host, callrules.InviteRequest{Email: "late@example.test", Token: c.token})
		var limit *callrules.InvitationLimit
		require.ErrorAs(t, err, &limit, "the invitation budget is used up")
		c.ask(t, c.guest, "guest@example.test")
		c.endAndWait(t)
		c.pass(t, c.svc)
		require.Equal(t, 1, c.count(), "the transcript copy went anyway")
		requireFinished(t, cw, c.delivery(t, c.guest), "sent", "guest@example.test")
		fresh := memql.ContextWithFreshRead(ctx)
		invites, err := cw.svc.store.invitationBudget(fresh, cw.owner, "", invitationMailPolicy.Scope, cw.site)
		require.NoError(t, err)
		require.Equal(t, invitationSiteDay, invites.DayCount, "the invitations' budget is not the transcripts'")
		require.Equal(t, 1, transcriptBudgetSpent(t, cw))
	})

	t.Run("transcripts used up, retried on the schedule, then not sent", func(t *testing.T) {
		c := newDeliveryCall(t, 1)
		if c == nil {
			return
		}
		cw := c.cw
		c.ask(t, c.guest, "guest@example.test")
		c.endAndWait(t)
		closedAt := cw.clock.Now()
		exhaustTranscriptBudget(t, cw)
		c.pass(t, c.svc)
		d := c.delivery(t, c.guest)
		require.Equal(t, "pending", d.Status)
		require.Equal(t, 1, d.Attempts)
		require.True(t, d.NextAttemptAt.Equal(closedAt.Add(time.Minute)), "the first retry is a minute later: %s", d.NextAttemptAt)
		cw.clock.Advance(30 * time.Second)
		c.pass(t, c.svc)
		require.Equal(t, 1, c.delivery(t, c.guest).Attempts, "nothing is tried before its time")
		for attempt, delay := range []time.Duration{2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 15 * time.Minute, 15 * time.Minute} {
			cw.advanceTo(c.delivery(t, c.guest).NextAttemptAt)
			retriedAt := cw.clock.Now()
			c.pass(t, c.replica(t, c.box))
			d = c.delivery(t, c.guest)
			require.Equal(t, attempt+2, d.Attempts)
			require.True(t, d.NextAttemptAt.Equal(retriedAt.Add(delay)), "retry %d waits %s: %s", attempt+2, delay, d.NextAttemptAt)
		}
		require.Zero(t, c.count())
		cw.advanceTo(closedAt.Add(callrules.TranscriptMailRetryWindow))
		exhaustTranscriptBudget(t, cw)
		c.pass(t, c.svc)
		require.Zero(t, c.count())
		requireFinished(t, cw, c.delivery(t, c.guest), "not_sent", "guest@example.test")
		require.False(t, mustTranscriptState(t, cw, c.room).Due)
	})

	// ONE RESERVATION FOR EVERY PART (controller ruling at E8): a copy of three parts, with room
	// for one more attempt in the site's minute, waits whole for the next window rather than
	// sending its first part now and the rest a minute later.
	t.Run("a long copy waits for room for all its parts", func(t *testing.T) {
		c := newDeliveryCall(t, 0)
		if c == nil {
			return
		}
		ctx := context.Background()
		cw := c.cw
		writeLongLines(t, cw, c.room, c.host.KeyID, "Host", 100, 4000)
		c.ask(t, c.guest, "guest@example.test")
		c.endAndWait(t)
		now := cw.clock.Now()
		require.NoError(t, cw.svc.store.writeInvitationBudget(ctx, cw.owner, "", invitationBudget{Scope: transcriptMailPolicy.Scope, SiteID: cw.site, MinuteStart: now, DayStart: now, MinuteCount: callrules.TranscriptMailSiteMinute - 1, DayCount: callrules.TranscriptMailSiteMinute - 1}, now))
		c.pass(t, c.svc)
		require.Zero(t, c.count(), "no part goes until all three fit")
		d := c.delivery(t, c.guest)
		require.Equal(t, "pending", d.Status)
		require.Equal(t, 1, d.Attempts)
		budget, err := cw.svc.store.invitationBudget(memql.ContextWithFreshRead(ctx), cw.owner, "", transcriptMailPolicy.Scope, cw.site)
		require.NoError(t, err)
		require.Equal(t, callrules.TranscriptMailSiteMinute-1, budget.MinuteCount, "a refused reservation spends nothing")
		cw.advanceTo(d.NextAttemptAt)
		c.pass(t, c.svc)
		sent := c.sent()
		require.Len(t, sent, 3, "the whole copy goes in the next window")
		for i, m := range sent {
			require.Contains(t, m.Subject, fmt.Sprintf("(part %d of 3)", i+1))
		}
		d = c.delivery(t, c.guest)
		requireFinished(t, cw, d, "sent", "guest@example.test")
		require.Equal(t, 3, d.Parts)
		budget, err = cw.svc.store.invitationBudget(memql.ContextWithFreshRead(ctx), cw.owner, "", transcriptMailPolicy.Scope, cw.site)
		require.NoError(t, err)
		require.Equal(t, 3, budget.MinuteCount, "three attempts reserved at once in the new window")
		require.Equal(t, callrules.TranscriptMailSiteMinute+2, budget.DayCount)
	})

	// A MIXED OUTCOME (the file note of transcript_delivery.go): the first part was taken, the
	// second is refused until the retry window passes. The copy did not arrive whole, so the
	// request ends not_sent, and parts says how many the provider took; the part it took is
	// never sent again.
	t.Run("one part taken, the next refused until the window passed", func(t *testing.T) {
		c := newDeliveryCall(t, 0)
		if c == nil {
			return
		}
		cw := c.cw
		writeLongLines(t, cw, c.room, c.host.KeyID, "Host", 100, 4000)
		c.box.fail = func(m email.Message) error {
			if strings.Contains(m.Subject, "(part 2 of ") {
				return &email.SendError{NotAccepted: true, Detail: "the mailbox is not taking mail now"}
			}
			return nil
		}
		c.ask(t, c.guest, "guest@example.test")
		c.endAndWait(t)
		closedAt := cw.clock.Now()
		c.pass(t, c.svc)
		d := c.delivery(t, c.guest)
		require.Equal(t, "pending", d.Status)
		require.Equal(t, 1, d.Attempts)
		require.Equal(t, 1, d.Parts, "the first part was taken")
		cw.advanceTo(d.NextAttemptAt)
		c.pass(t, c.replica(t, c.box))
		d = c.delivery(t, c.guest)
		require.Equal(t, 2, d.Attempts)
		cw.advanceTo(closedAt.Add(callrules.TranscriptMailRetryWindow))
		c.pass(t, c.svc)
		d = c.delivery(t, c.guest)
		requireFinished(t, cw, d, "not_sent", "guest@example.test")
		require.Equal(t, 1, d.Parts)
		first := 0
		for _, m := range c.sent() {
			require.NotContains(t, m.Subject, "(part 3 of ", "no part after a refused one is sent")
			if strings.Contains(m.Subject, "(part 1 of ") {
				first++
			}
		}
		require.Equal(t, 1, first, "the part the provider took is never sent again")
	})
}

// TestTranscriptRetriesKeepTheirScheduleWhenThePassTakesTime: M1 of the E8 review. A pass takes
// time -- every step reads the clock later -- and the next pass, a minute on, reaches a request
// at another moment of its minute. A request the budget turned away is still tried again 1, 2,
// 4 and 8 minutes later, then every 15, counted in passes: here every pass starts on the minute,
// as the cron starts it, and the service's clock moves 100 ms at every read.
func TestTranscriptRetriesKeepTheirScheduleWhenThePassTakesTime(t *testing.T) {
	c := newDeliveryCall(t, 1)
	if c == nil {
		return
	}
	cw := c.cw
	c.ask(t, c.guest, "guest@example.test")
	c.endAndWait(t)
	exhaustTranscriptBudget(t, cw)
	clock := &passClock{base: cw.clock.Now, step: 100 * time.Millisecond}
	drifting := *c.svc
	drifting.now = clock.now
	var triedAt []int
	for minute := 0; minute <= 45; minute++ {
		if minute > 0 {
			cw.clock.Advance(time.Minute)
		}
		clock.newPass()
		before := c.delivery(t, c.guest).Attempts
		c.pass(t, &drifting)
		if c.delivery(t, c.guest).Attempts > before {
			triedAt = append(triedAt, minute)
		}
	}
	require.Equal(t, []int{0, 1, 3, 7, 15, 30, 45}, triedAt, "tried at the close, then 1, 2, 4 and 8 minutes later, then every 15")
	require.Zero(t, c.count())
	require.Equal(t, "pending", c.delivery(t, c.guest).Status)
}

// TestTranscriptRetriesKeepTheirScheduleWhicheverSecondAPassStarts: Minor 1 of the E8 fix-round
// re-review. Passes do not start at the same second of their minute: the scheduler, the lease and
// the automation take a varying time to reach the builtin. A retry is stamped from the start of
// the pass that tried it, so when that pass started later in its minute than the pass the retry
// names, the stamp lies after that pass's start; transcriptPassSlack, half a pass, is what still
// makes it due there (transcriptAttemptDue). Here the passes of even minutes start 20 seconds into
// their minute and those of odd minutes 2 seconds in, so the retries stamped at the close (minute
// 0) and at minute 30 name a pass that starts 18 seconds before their stamp. An exact comparison
// takes those a pass late; the schedule holds.
func TestTranscriptRetriesKeepTheirScheduleWhicheverSecondAPassStarts(t *testing.T) {
	c := newDeliveryCall(t, 1)
	if c == nil {
		return
	}
	cw := c.cw
	c.ask(t, c.guest, "guest@example.test")
	c.endAndWait(t)
	exhaustTranscriptBudget(t, cw)
	offset := 20 * time.Second
	clock := &passClock{base: func() time.Time { return cw.clock.Now().Add(offset) }, step: 100 * time.Millisecond}
	late := *c.svc
	late.now = clock.now
	var triedAt []int
	for minute := 0; minute <= 45; minute++ {
		if minute > 0 {
			cw.clock.Advance(time.Minute)
		}
		offset = 20 * time.Second
		if minute%2 == 1 {
			offset = 2 * time.Second
		}
		clock.newPass()
		before := c.delivery(t, c.guest).Attempts
		c.pass(t, &late)
		if c.delivery(t, c.guest).Attempts > before {
			triedAt = append(triedAt, minute)
		}
	}
	require.Equal(t, []int{0, 1, 3, 7, 15, 30, 45}, triedAt, "each retry in the pass it names, whichever second of its minute that pass started")
	require.Zero(t, c.count())
}

// TestTheSendHalfStartsWithTheOldestCopy: N-b of the E8 fix-round re-review, which needs no
// database. The send half orders the plans, and each plan's copies, by how long each copy has been
// waiting (its next attempt's time, or when it was asked for when it was never tried), so a copy
// the send window left waiting is among the first the next pass sends, whatever its room's id.
func TestTheSendHalfStartsWithTheOldestCopy(t *testing.T) {
	at := time.Date(2026, 12, 1, 14, 0, 0, 0, time.UTC)
	copyOf := func(key string, requested, next time.Time) *transcriptDelivery {
		return &transcriptDelivery{KeyID: key, RequestedAt: requested, NextAttemptAt: next}
	}
	plans := []*transcriptPlan{
		{state: &transcriptState{RoomID: "room-a"}, copies: []*transcriptDelivery{
			copyOf("a-retried", at.Add(-20*time.Minute), at),
			copyOf("a-new", at.Add(-time.Minute), time.Time{}),
		}},
		{state: &transcriptState{RoomID: "room-b"}, copies: []*transcriptDelivery{
			copyOf("b-left-waiting", at.Add(-15*time.Minute), time.Time{}),
		}},
		{state: &transcriptState{RoomID: "room-c"}, copies: []*transcriptDelivery{
			copyOf("c-due-later", at.Add(-30*time.Minute), at.Add(time.Minute)),
		}},
	}
	transcriptSendOrder(plans)
	var order []string
	for _, plan := range plans {
		for _, d := range plan.copies {
			order = append(order, plan.state.RoomID+"/"+d.KeyID)
		}
	}
	require.Equal(t, []string{"room-b/b-left-waiting", "room-a/a-new", "room-a/a-retried", "room-c/c-due-later"}, order)
}

// TestARemovalIsAtOrBeforeTheVersionThatRecordedIt: transcriptRemovalAtOrBefore, which needs no
// database. A removal's time keeps nanoseconds while a state version is a microsecond, so the
// version that recorded a removal can read a little before the removal's own time; the mark
// compares them to the microsecond, or that removal would never be marked (M3 of the final engine
// review).
func TestARemovalIsAtOrBeforeTheVersionThatRecordedIt(t *testing.T) {
	at := time.Date(2026, 12, 1, 14, 0, 0, 123456789, time.UTC)
	version := memql.VersionTimeAfter(time.Time{}, at)
	require.True(t, at.After(version), "the version that recorded the removal reads before its time")
	require.True(t, transcriptRemovalAtOrBefore(transcriptRemoval{At: at}, version), "a removal is at or before the version that recorded it")
	require.True(t, transcriptRemovalAtOrBefore(transcriptRemoval{At: at.Add(-time.Second)}, version))
	require.True(t, transcriptRemovalAtOrBefore(transcriptRemoval{}, version), "a removal with no recorded time")
	require.False(t, transcriptRemovalAtOrBefore(transcriptRemoval{At: version.Add(time.Microsecond)}, version), "a removal recorded after the version")
}

// TestTranscriptAttemptDueTakesHalfAPassOfSlack: the bounds of transcriptAttemptDue, which needs
// no database. A request never tried is due; a stamp less than half a pass (transcriptPassSlack)
// after a pass's start is due in that pass, whichever side of the start it lies; a stamp half a
// pass or more after it waits for the next pass, so nothing is taken a pass early.
func TestTranscriptAttemptDueTakesHalfAPassOfSlack(t *testing.T) {
	start := time.Date(2026, 12, 1, 14, 0, 2, 0, time.UTC)
	for _, c := range []struct {
		name string
		next time.Time
		due  bool
	}{
		{"never tried", time.Time{}, true},
		{"stamped by a pass that started 18 s later in its minute", start.Add(18 * time.Second), true},
		{"stamped just under half a pass ahead", start.Add(transcriptPassSlack - time.Microsecond), true},
		{"stamped by a pass that started earlier in its minute", start.Add(-18 * time.Second), true},
		{"half a pass ahead: the next pass's", start.Add(transcriptPassSlack), false},
		{"a whole pass ahead", start.Add(time.Minute), false},
	} {
		require.Equal(t, c.due, transcriptAttemptDue(c.next, start), c.name)
	}
}

// TestAProvidersWaitOrRefusalSpendsNoBudget: M4 of the E8 review. A part the provider asked to
// wait for (a throttle's Retry-After) is not due until that wait is over: the copy waits for the
// later of its own schedule and the wait, and until then no budget is reserved and the provider
// is not asked. A part the provider refused for good (SendError.Permanent: these bytes would be
// refused again) ends the copy not_sent at once, its address cleared, instead of a day of
// retries.
func TestAProvidersWaitOrRefusalSpendsNoBudget(t *testing.T) {
	t.Run("a wait the provider named", func(t *testing.T) {
		c := newDeliveryCall(t, 1)
		if c == nil {
			return
		}
		cw := c.cw
		throttled := false
		c.box.fail = func(email.Message) error {
			if throttled {
				return nil
			}
			throttled = true
			return &email.SendError{Throttled: true, NotAccepted: true, RetryAfter: time.Hour, Detail: "slow down"}
		}
		c.ask(t, c.guest, "guest@example.test")
		c.endAndWait(t)
		closedAt := cw.clock.Now()
		c.pass(t, c.svc)
		require.Equal(t, 1, c.count())
		receipt := c.receipt(t, c.guest, 1)
		require.Equal(t, "retryable", receipt.Status)
		require.True(t, receipt.RetryAt.Equal(closedAt.Add(time.Hour)), "the provider's wait is on the receipt: %s", receipt.RetryAt)
		spent := transcriptBudgetSpent(t, cw)
		require.Equal(t, 1, spent)
		d := c.delivery(t, c.guest)
		require.Equal(t, 1, d.Attempts)

		cw.advanceTo(d.NextAttemptAt)
		c.pass(t, c.svc)
		require.Equal(t, 1, c.count(), "the provider is not asked before its wait is over")
		require.Equal(t, spent, transcriptBudgetSpent(t, cw), "no budget is reserved for a part that cannot go yet")
		d = c.delivery(t, c.guest)
		require.Equal(t, "pending", d.Status)
		require.False(t, d.NextAttemptAt.Before(receipt.RetryAt), "the copy waits for the provider's wait: %s", d.NextAttemptAt)

		cw.advanceTo(d.NextAttemptAt)
		c.pass(t, c.replica(t, c.box))
		require.Equal(t, 2, c.count())
		require.Equal(t, spent+1, transcriptBudgetSpent(t, cw))
		requireFinished(t, cw, c.delivery(t, c.guest), "sent", "guest@example.test")
	})

	// N-c of the E8 fix-round re-review: a throttle that names no wait (no Retry-After), arriving
	// ten seconds into the pass. Azure holds such a delivery for a minute itself, so the part's
	// receipt waits that minute (transcriptThrottleWait), and the copy's attempt at the pass a
	// minute on, which starts before the minute is over, reserves no budget and does not ask the
	// provider; the copy goes at its next attempt after the wait.
	t.Run("a throttle that names no wait", func(t *testing.T) {
		c := newDeliveryCall(t, 1)
		if c == nil {
			return
		}
		cw := c.cw
		throttled := false
		var attemptedAt time.Time
		c.box.fail = func(email.Message) error {
			if throttled {
				return nil
			}
			cw.clock.Advance(10 * time.Second)
			throttled, attemptedAt = true, cw.clock.Now()
			return &email.SendError{StatusCode: http.StatusTooManyRequests, Throttled: true, NotAccepted: true, Detail: "test: slow down"}
		}
		c.ask(t, c.guest, "guest@example.test")
		c.endAndWait(t)
		c.pass(t, c.svc)
		require.Equal(t, 1, c.count())
		receipt := c.receipt(t, c.guest, 1)
		require.Equal(t, "retryable", receipt.Status)
		require.True(t, receipt.RetryAt.Equal(attemptedAt.Add(transcriptThrottleWait)), "the provider's own minute is on the receipt: %s", receipt.RetryAt)
		spent := transcriptBudgetSpent(t, cw)
		d := c.delivery(t, c.guest)

		cw.advanceTo(d.NextAttemptAt)
		c.pass(t, c.svc)
		require.Equal(t, 1, c.count(), "the provider is not asked within its minute")
		require.Equal(t, spent, transcriptBudgetSpent(t, cw), "no budget is reserved for a part that cannot go yet")
		d = c.delivery(t, c.guest)
		require.Equal(t, "pending", d.Status)

		cw.advanceTo(d.NextAttemptAt)
		c.pass(t, c.replica(t, c.box))
		require.Equal(t, 2, c.count())
		requireFinished(t, cw, c.delivery(t, c.guest), "sent", "guest@example.test")
	})

	t.Run("a refusal the provider says is for good", func(t *testing.T) {
		c := newDeliveryCall(t, 1)
		if c == nil {
			return
		}
		cw := c.cw
		c.box.fail = func(email.Message) error {
			return &email.SendError{StatusCode: 400, Permanent: true, NotAccepted: true, Detail: "the mailbox does not exist"}
		}
		c.ask(t, c.guest, "guest@example.test")
		c.endAndWait(t)
		c.pass(t, c.svc)
		require.Equal(t, 1, c.count())
		d := c.delivery(t, c.guest)
		requireFinished(t, cw, d, "not_sent", "guest@example.test")
		require.Zero(t, d.Parts)
		require.Zero(t, d.Attempts, "ended at once, not retried")
		require.Equal(t, "retryable", c.receipt(t, c.guest, 1).Status, "the receipt says the provider did not take it")
		require.False(t, mustTranscriptState(t, cw, c.room).Due)
		cw.clock.Advance(time.Hour)
		c.pass(t, c.svc)
		require.Equal(t, 1, c.count(), "a copy refused for good is not tried again")
		require.Equal(t, 1, transcriptBudgetSpent(t, cw))
	})
}

// TestASlowSenderHoldsBackNoCloseOrPurge: M5 of the E8 review. A pass closes every due transcript
// before it sends anything, and starts no new copy once transcriptSendWindow of it has gone, so a
// provider that takes its time costs no close and keeps the purges within the pass. Here each
// send takes 31 seconds (past the provider's own limit), both readers of one call asked for
// copies, and another call, listed after it, is due to close with a removal of words to purge.
// The second copy waits, pending, for the next pass.
func TestASlowSenderHoldsBackNoCloseOrPurge(t *testing.T) {
	c := newDeliveryCall(t, 1)
	if c == nil {
		return
	}
	ctx := context.Background()
	cw := c.cw
	c.ask(t, c.host, "host@example.test")
	c.ask(t, c.guest, "guest@example.test")
	c.endAndWait(t)
	// The other call's room cannot be found and it opened 25 hours ago, so it is due to close;
	// its id sorts after every room id the service makes, so the pass lists it after this call.
	other := "zzzz" + transcriptRoomID()
	require.Greater(t, other, c.room)
	t.Cleanup(func() {
		_, _ = cw.db.NewDelete().TableExpr(`"MemoryNodes"`).Where("concept = ?", transcriptStateConcept).Where("id = ?", transcriptStateConcept+":"+other).Exec(context.Background())
	})
	opened := cw.clock.Now().Add(-25 * time.Hour)
	st := &transcriptState{ID: other, SiteID: cw.site, OwnerUserID: cw.owner, RoomID: other, Status: "open", OpenedAt: opened, Readers: []string{"key-gone"},
		Removals: []transcriptRemoval{{KeyID: "key-gone", At: opened.Add(time.Hour)}}}
	st.recomputeDue(nil)
	require.NoError(t, cw.svc.store.saveTranscriptState(ctx, cw.owner, "", st, cw.clock.Now()))
	c.box.fail = func(email.Message) error {
		cw.clock.Advance(31 * time.Second)
		return nil
	}
	start := cw.clock.Now()
	purges := c.pass(t, c.svc)
	require.Contains(t, purges, map[string]any{"siteId": cw.site, "roomId": other}, "the other call's removal is handed to the purge by this pass")
	closed := mustTranscriptState(t, cw, other)
	require.Equal(t, "closed", closed.Status)
	require.True(t, closed.ClosedAt.Equal(start), "closed before any copy was sent: %s", closed.ClosedAt)
	require.Equal(t, 1, c.count(), "no new copy starts once the send window has gone")
	require.LessOrEqual(t, cw.clock.Now().Sub(start), time.Minute, "the pass ends within its minute")
	require.Equal(t, "sent", c.delivery(t, c.host).Status)
	waiting := c.delivery(t, c.guest)
	require.Equal(t, "pending", waiting.Status, "the second copy waits for the next pass")
	require.Zero(t, waiting.Attempts, "and was not tried")

	cw.clock.Advance(time.Minute)
	c.pass(t, c.replica(t, c.box))
	require.Equal(t, 2, c.count())
	requireFinished(t, cw, c.delivery(t, c.guest), "sent", "guest@example.test")
}

// TestAPartReceiptHoldsNoWords: owner decision 2 (nothing derived from a transcript's words
// outlives its 30-day deadline), M6 of the E8 review. A transcript part's receipt fingerprint is
// taken over the part's key, its number, the copy's part count and the composition version,
// never over its subject or body, and so it does not change when a part's text does.
func TestAPartReceiptHoldsNoWords(t *testing.T) {
	t.Run("through the pass", func(t *testing.T) {
		c := newDeliveryCall(t, 1)
		if c == nil {
			return
		}
		c.ask(t, c.guest, "guest@example.test")
		c.endAndWait(t)
		c.pass(t, c.svc)
		sent := c.sent()
		require.Len(t, sent, 1)
		key := transcriptPartKey(c.room, c.guest.KeyID, 1)
		receipt := c.receipt(t, c.guest, 1)
		require.Equal(t, transcriptPartFingerprint(key, 1, 1), receipt.Fingerprint)
		require.NotEqual(t, callrules.InvitationFingerprint(sent[0].Subject, sent[0].TextBody, sent[0].HTMLBody), receipt.Fingerprint, "the fingerprint is not taken over the words")
		var fingerprints []string
		require.NoError(t, c.cw.db.NewRaw(`SELECT payload->>'fingerprint' FROM "MemoryNodes" WHERE concept=? AND id=?`, invitationConcept, invitationConcept+":"+key).Scan(context.Background(), &fingerprints))
		require.Len(t, fingerprints, 2, "attempting, then sent")
		for _, f := range fingerprints {
			require.Equal(t, receipt.Fingerprint, f, "no version holds a fingerprint of the words")
		}
	})

	t.Run("a part retried after its text changed keeps its fingerprint", func(t *testing.T) {
		c := newDeliveryCall(t, 0)
		if c == nil {
			return
		}
		ctx := context.Background()
		cw := c.cw
		site := callrules.SiteRef{SiteID: cw.site, OwnerUserID: cw.owner}
		key := transcriptPartKey(c.room, c.guest.KeyID, 1)
		part := &mailPart{Fingerprint: transcriptPartFingerprint(key, 1, 1)}
		allow := func(context.Context) error { return nil }
		composed := func(text string) func(context.Context) (email.Message, error) {
			return func(context.Context) (email.Message, error) {
				return email.Message{To: "guest@example.test", Subject: "Transcript: Call", TextBody: text}, nil
			}
		}
		c.box.fail = func(email.Message) error { return &email.SendError{NotAccepted: true, Detail: "not now"} }
		_, err := c.svc.deliverMail(ctx, transcriptMailPolicy, site, c.room, roomGate(c.room), key, part, allow, composed("The words as first composed."))
		require.ErrorIs(t, err, callrules.ErrInvitationUnavailable)
		first := c.receipt(t, c.guest, 1)
		require.Equal(t, "retryable", first.Status)
		c.box.fail = nil
		cw.clock.Advance(time.Minute)
		got, err := c.svc.deliverMail(ctx, transcriptMailPolicy, site, c.room, roomGate(c.room), key, part, allow, composed("The words composed again, otherwise."))
		require.NoError(t, err)
		require.Equal(t, "sent", got.Status)
		second := c.receipt(t, c.guest, 1)
		require.Equal(t, first.Fingerprint, second.Fingerprint, "a change to the part's text changes no stored fingerprint")
		require.Equal(t, part.Fingerprint, first.Fingerprint, "the fingerprint is the part's own")
		sent := c.sent()
		require.Len(t, sent, 2)
		require.False(t, sent[1].Revised, "the same part, not a revised one")
	})

	t.Run("the fingerprint names the part, its copy and the composition", func(t *testing.T) {
		key := transcriptPartKey("room-a", "key-a", 1)
		fp := transcriptPartFingerprint(key, 1, 3)
		require.Regexp(t, `^[0-9a-f]{64}$`, fp, "the receipt's fingerprint field takes a SHA-256 in hex")
		require.Equal(t, fp, transcriptPartFingerprint(key, 1, 3))
		for name, other := range map[string]string{
			"another part's key":  transcriptPartFingerprint(transcriptPartKey("room-a", "key-a", 2), 1, 3),
			"another part number": transcriptPartFingerprint(key, 2, 3),
			"another part count":  transcriptPartFingerprint(key, 1, 2),
		} {
			require.NotEqual(t, fp, other, name)
		}
	})
}

// TestAFullBudgetReadsNoLines: N4 of the E8 review. With the site's transcript budget used up, a
// copy nothing of which was sent can only wait, so the pass schedules its next attempt without
// reading the transcript's lines: here every segment read would fail.
func TestAFullBudgetReadsNoLines(t *testing.T) {
	c := newDeliveryCall(t, 2)
	if c == nil {
		return
	}
	cw := c.cw
	c.ask(t, c.guest, "guest@example.test")
	c.endAndWait(t)
	closedAt := cw.clock.Now()
	exhaustTranscriptBudget(t, cw)
	broken, engine := failingService(cw, "callsTranscriptSegmentsByIds")
	c.pass(t, broken.WithInvitationSender(func() email.Sender { return c.box }))
	require.Zero(t, engine.failures, "no line was read")
	d := c.delivery(t, c.guest)
	require.Equal(t, "pending", d.Status)
	require.Equal(t, 1, d.Attempts)
	require.True(t, d.NextAttemptAt.Equal(closedAt.Add(time.Minute)), "it waits on its schedule: %s", d.NextAttemptAt)
	require.Zero(t, c.count())
}

// TestLongTranscriptSplitsIntoNumberedParts: design section 8, "A very long transcript is split
// across a few numbered emails". Every part is plain text of at most TranscriptMailPartBytes,
// numbered in its subject and body, carries the header, and holds whole lines, in order, each
// exactly once. A short transcript is one unnumbered message.
func TestLongTranscriptSplitsIntoNumberedParts(t *testing.T) {
	at := time.Date(2026, 11, 30, 14, 0, 0, 0, time.UTC)
	var lines []callrules.TranscriptLine
	var want []string
	for i := range 3000 {
		speaker := []string{"Host", "Guest"}[i%2]
		line := callrules.TranscriptLine{Sequence: int64(i + 1), At: at.Add(time.Duration(i) * time.Second).Format(time.RFC3339Nano), Speaker: speaker, Text: strings.Repeat("word ", 30) + strconv.Itoa(i)}
		lines = append(lines, line)
		want = append(want, "["+at.Add(time.Duration(i)*time.Second).Format("15:04:05")+"] "+speaker+": "+line.Text)
	}
	parts := composeTranscriptMail("Weekly sync", at, at.Add(time.Hour), nil, 0, lines)
	require.Greater(t, len(parts), 2)
	var seen []string
	for i, part := range parts {
		require.Equal(t, fmt.Sprintf("Transcript: Weekly sync (part %d of %d)", i+1, len(parts)), part.Subject)
		require.LessOrEqual(t, len(part.TextBody), callrules.TranscriptMailPartBytes)
		require.Empty(t, part.HTMLBody)
		require.Contains(t, part.TextBody, transcriptMailHeader)
		require.Contains(t, part.TextBody, fmt.Sprintf("\nPart %d of %d.\n", i+1, len(parts)))
		for _, line := range strings.Split(part.TextBody, "\n") {
			if strings.HasPrefix(line, "[") {
				seen = append(seen, line)
			}
		}
	}
	require.Equal(t, want, seen, "every line once, whole and in order")

	short := composeTranscriptMail("Weekly sync", at, at.Add(time.Hour), nil, 0, lines[:3])
	require.Len(t, short, 1)
	require.Equal(t, "Transcript: Weekly sync", short[0].Subject)
	require.NotContains(t, short[0].TextBody, "Part 1 of")
}

// TestTranscriptMailBody: design section 8. The message is plain text: the title, the date and
// UTC time range, the speakers, the transcript header, the gaps, the number of participants who
// removed their words, then time-stamped lines, with no link, image or tracking. Through the
// pass, a participant who removed their words is neither among the speakers nor in a line.
func TestTranscriptMailBody(t *testing.T) {
	start := time.Date(2026, 11, 30, 14, 0, 0, 0, time.UTC)
	gaps := []callrules.TranscriptGap{
		{Kind: "paused", From: "2026-11-30T14:05:10Z", To: "2026-11-30T14:06:00.5Z"},
		{Kind: "stopped", From: "2026-11-30T14:30:00Z"},
	}
	lines := []callrules.TranscriptLine{
		{Sequence: 1, At: "2026-11-30T14:00:05.25Z", Speaker: "Host", Text: "Good afternoon."},
		{Sequence: 3, At: "2026-11-30T14:00:09Z", Speaker: "Guest", Text: "Hello there,\nfrom here."},
		{Sequence: 4, At: "2026-11-30T14:00:12Z", Speaker: "Host", Text: "Welcome."},
	}
	parts := composeTranscriptMail("Weekly\nsync", start, start.Add(45*time.Minute), gaps, 1, lines)
	require.Len(t, parts, 1)
	require.Equal(t, "Transcript: Weekly sync", parts[0].Subject, "a title is one line of text")
	require.Equal(t, "Weekly sync\n"+
		"30 November 2026, 14:00 to 14:45 UTC\n"+
		"Speakers: Host, Guest\n"+
		"\n"+
		"Automatic transcript; some words may be missing or wrong; times are approximate.\n"+
		"Transcription paused from 14:05:10 to 14:06:00 UTC.\n"+
		"Transcription was stopped by the host at 14:30:00 UTC.\n"+
		"One participant removed their words.\n"+
		"\n"+
		"[14:00:05] Host: Good afternoon.\n"+
		"[14:00:09] Guest: Hello there, from here.\n"+
		"[14:00:12] Host: Welcome.\n", parts[0].TextBody)
	require.Empty(t, parts[0].HTMLBody)

	overnight := composeTranscriptMail("Late call", start.Add(9*time.Hour+30*time.Minute), start.Add(10*time.Hour+15*time.Minute), []callrules.TranscriptGap{{Kind: "limit", From: "2026-12-01T00:10:00Z"}}, 2, lines[:1])
	require.Len(t, overnight, 1)
	require.Contains(t, overnight[0].TextBody, "\n30 November 2026, 23:30 to 1 December 2026, 00:15 UTC\n")
	require.Contains(t, overnight[0].TextBody, "\nTranscription reached its limit at 00:10:00 UTC.\n")
	require.Contains(t, overnight[0].TextBody, "\n2 participants removed their words.\n")

	// N2 of the E8 review: Unicode format characters -- bidi overrides and isolates, zero-width
	// characters -- are dropped from a title and a name, where they could reorder or hide the
	// text of their line in a mail client; the words keep theirs (a zero-width non-joiner is
	// part of how some languages are written).
	sneaky := composeTranscriptMail("Week\u202Ely\u200B sync", start, start.Add(time.Minute), nil, 0, []callrules.TranscriptLine{
		{Sequence: 1, At: "2026-11-30T14:00:05Z", Speaker: "\u2066Ho\u202Dst\u2069\uFEFF", Text: "Ke\u200Cyboard."},
	})
	require.Len(t, sneaky, 1)
	require.Equal(t, "Transcript: Weekly sync", sneaky[0].Subject)
	require.True(t, strings.HasPrefix(sneaky[0].TextBody, "Weekly sync\n"))
	require.Contains(t, sneaky[0].TextBody, "\nSpeakers: Host\n")
	require.Contains(t, sneaky[0].TextBody, "\n[14:00:05] Host: Ke\u200Cyboard.\n")

	// Through the pass: the guest removed their words.
	c := newDeliveryCall(t, 0)
	if c == nil {
		return
	}
	ctx := context.Background()
	c.say(t, "TR_host_mic", 0)
	c.say(t, "TR_guest_mic", 1)
	c.say(t, "TR_host_mic", 2)
	c.ask(t, c.host, "host@example.test")
	require.NoError(t, c.cw.svc.Leave(ctx, c.guest))
	_, err := transcriptAct(t, c.svc, c.guest, callrules.HistoryActionRequest{Action: "transcript_remove", ID: historyEntryFor(t, c.cw, c.guest.KeyID, c.room), Acknowledged: true})
	require.NoError(t, err)
	c.endAndWait(t)
	c.pass(t, c.svc)
	sent := c.sent()
	require.Len(t, sent, 1)
	body := sent[0].TextBody
	require.Equal(t, "host@example.test", sent[0].To)
	require.Contains(t, body, "\n"+transcriptMailHeader+"\n")
	require.Contains(t, body, "\nOne participant removed their words.\n")
	require.Contains(t, body, "\nSpeakers: Host\n", "a participant who removed their words is not named")
	require.Contains(t, body, "Host: Words between 0 and 16000\n")
	require.Contains(t, body, "Host: Words between 32000 and 48000\n")
	require.NotContains(t, body, "Words between 16000 and 32000", "the removed participant's line is absent")
	require.NotContains(t, body, "Guest")
	for _, link := range []string{"http", "://", "www.", "<"} {
		require.NotContains(t, body, link)
	}
}

// nativePurge is component/retention's callTranscriptPurge handler over the test database, built
// from its registered plug-in as an engine builds it, so a test can run the per-minute recipe whole:
// the pass, the native purge, then the mark.
func nativePurge(t *testing.T, cw *callWorld) func(context.Context, map[string]any, int) ([]memorynodes.MemoryNode, error) {
	t.Helper()
	for _, plugin := range memql.RegisteredPlugins() {
		if plugin.Name != "retention" {
			continue
		}
		provider, err := plugin.Factory(memql.PluginContext{
			Concepts:          memorynodes.DefaultRegistry(),
			BunDB:             func() *bun.DB { return cw.db },
			GateDB:            func() *sql.DB { return sharedBoot.gates },
			AdmitSourceRow:    memql.AdmitSourceRow,
			InvalidateConcept: func(string) {},
			Logger:            slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		require.NoError(t, err)
		for _, capability := range provider.Capabilities() {
			if capability.Name == "transcripts" {
				return capability.Handler
			}
		}
	}
	t.Fatal("the retention plug-in registers no transcripts capability")
	return nil
}

// purgeAs runs the native purge as the per-minute automation does and answers its result: how
// many removals it purged and the state version it read them from.
func purgeAs(t *testing.T, purge func(context.Context, map[string]any, int) ([]memorynodes.MemoryNode, error), site, room string, keys ...string) (int, string) {
	t.Helper()
	nodes, err := purge(transcriptsAutomationContext(), map[string]any{"siteId": site, "roomId": room}, 0)
	require.NoError(t, err)
	require.Len(t, nodes, 1)
	for _, key := range keys {
		require.NotContains(t, string(nodes[0].Payload), key, "the purge's answer names a Callkey")
	}
	var out struct {
		Purged       int    `json:"purged"`
		StateVersion string `json:"stateVersion"`
	}
	require.NoError(t, json.Unmarshal(nodes[0].Payload, &out))
	return out.Purged, out.StateVersion
}

// requireNamesNoCallkey fails when a builtin's answer, as the automation would bind it, holds one
// of the Callkeys.
func requireNamesNoCallkey(t *testing.T, rows []map[string]any, keys ...string) {
	t.Helper()
	raw, err := json.Marshal(rows)
	require.NoError(t, err)
	for _, key := range keys {
		require.NotContains(t, string(raw), key, "a statement result names a Callkey")
	}
}

// TestPurgeRequestsAreMarkedAfterThePurge: design section 4, the E7 contract and M3 of the final
// engine review. A removal of words not yet purged is handed to the native purge on every pass
// until callsTranscriptPurged marks it, then never again; the purge answers how many removals it
// purged and the state version it read them from, and the mark, handed that version, marks every
// removal recorded at or before it. No statement result of the recipe -- the pass's, the purge's
// or the mark's -- names a Callkey, because the automation's run journal keeps them. Both calls
// builtins act for the engine's own deliverCallTranscripts automation at internal origin and
// refuse everyone else before they read anything.
func TestPurgeRequestsAreMarkedAfterThePurge(t *testing.T) {
	c := newDeliveryCall(t, 1)
	if c == nil {
		return
	}
	ctx := context.Background()
	cw := c.cw
	keys := []string{c.host.KeyID, c.guest.KeyID}
	c.say(t, "TR_guest_mic", 1)
	require.NoError(t, cw.svc.Leave(ctx, c.guest))
	_, err := transcriptAct(t, c.svc, c.guest, callrules.HistoryActionRequest{Action: "transcript_remove", ID: historyEntryFor(t, cw, c.guest.KeyID, c.room), Acknowledged: true})
	require.NoError(t, err)
	want := map[string]any{"siteId": cw.site, "roomId": c.room}
	require.Contains(t, c.pass(t, c.svc), want, "a removal not yet purged is handed to the purge")
	require.Contains(t, c.pass(t, c.replica(t, c.box)), want, "and handed over again until it is marked")

	internal := func(ac *auth.AccessContext) context.Context {
		return auth.ContextWithInternalOrigin(auth.ContextWithAccess(ctx, ac))
	}
	version := mustTranscriptState(t, cw, c.room).Version
	mark := map[string]any{"siteId": cw.site, "roomId": c.room, "stateVersion": version.Format(time.RFC3339Nano)}
	for name, caller := range map[string]context.Context{
		"the site's owner":                       actorContext(cw.owner, auth.RoleWriter),
		"the cluster's operator":                 actorContext(cw.operator, auth.RoleOwner),
		"another automation":                     internal(auth.AutomationActor(auth.AutomationOriginEngine, reconcileAutomation)),
		"a pack's automation of the same name":   internal(auth.AutomationActor(auth.AutomationOriginOther, transcriptsAutomation)),
		"the retention principal":                internal(auth.MaintenanceActor(auth.AutomationOriginEngine, "retireDeclaredConceptVersions")),
		"the automation without internal origin": auth.ContextWithClientOrigin(auth.ContextWithAccess(ctx, auth.AutomationActor(auth.AutomationOriginEngine, transcriptsAutomation))),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := cw.calls.handleTranscriptsDeliver(caller, nil, 0)
			require.Error(t, err, "%s ran the pass", name)
			_, err = cw.calls.handleTranscriptPurged(caller, mark, 0)
			require.Error(t, err, "%s marked a removal", name)
		})
	}
	_, err = cw.builtin(actorContext(cw.owner, auth.RoleWriter), "callsTranscriptPurged", mark)
	require.Error(t, err, "a person marked a removal through the engine")
	_, err = cw.builtin(transcriptsAutomationContext(), "callsTranscriptPurged", map[string]any{"siteId": cw.site, "roomId": c.room, "stateVersion": "yesterday"})
	require.Error(t, err, "a state version that is not a time marks nothing")
	require.True(t, mustTranscriptState(t, cw, c.room).Version.Equal(version), "a refused caller wrote nothing")

	// The pass's own builtin, as its automation, through the engine: sites and rooms only.
	rows, err := cw.builtin(transcriptsAutomationContext(), "callsTranscriptsDeliver", nil)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	requireNamesNoCallkey(t, rows, keys...)
	raw, err := json.Marshal(rows[0]["purges"])
	require.NoError(t, err)
	require.Contains(t, string(raw), c.room)

	segment := segmentAt(t, cw, c.room, 2)
	require.NotNil(t, segment, "the guest's line is saved")
	require.Equal(t, c.guest.KeyID, segment.SpeakerKeyID)

	// The native purge deletes the guest's line and answers a count and the version it read.
	purge := nativePurge(t, cw)
	purged, stateVersion := purgeAs(t, purge, cw.site, c.room, keys...)
	require.Equal(t, 1, purged)
	require.Equal(t, version.UTC().Format(time.RFC3339Nano), stateVersion, "the version the purge read under the room gate")
	require.Nil(t, segmentAt(t, cw, c.room, 2), "the removed Callkey's line is deleted")
	require.NotNil(t, segmentAt(t, cw, c.room, 1), "the host's line stays")

	rows, err = cw.builtin(transcriptsAutomationContext(), "callsTranscriptPurged", map[string]any{"siteId": cw.site, "roomId": c.room, "stateVersion": stateVersion})
	require.NoError(t, err)
	requireNamesNoCallkey(t, rows, keys...)
	require.EqualValues(t, 1, rows[0]["marked"])
	st := mustTranscriptState(t, cw, c.room)
	require.Len(t, st.Removals, 1)
	require.True(t, st.Removals[0].Purged, "the removal the purge read is marked")
	require.True(t, st.Due, "the call is still open")
	require.NotContains(t, c.pass(t, c.svc), want, "a marked removal is not handed over again")
	rows, err = cw.builtin(transcriptsAutomationContext(), "callsTranscriptPurged", map[string]any{"siteId": cw.site, "roomId": c.room, "stateVersion": stateVersion})
	require.NoError(t, err)
	require.EqualValues(t, 0, rows[0]["marked"], "marking it again marks nothing")

	// Closed with nothing left, the transcript leaves the pass's work; a mark for a transcript
	// already deleted (the purge at its deadline answers no version, but a late mark may come)
	// writes nothing.
	c.endAndWait(t)
	c.pass(t, c.svc)
	require.False(t, mustTranscriptState(t, cw, c.room).Due)
	_, err = cw.db.NewDelete().TableExpr(`"MemoryNodes"`).Where("concept = ? AND id = ?", transcriptStateConcept, transcriptStateConcept+":"+c.room).Exec(ctx)
	require.NoError(t, err)
	rows, err = cw.builtin(transcriptsAutomationContext(), "callsTranscriptPurged", map[string]any{"siteId": cw.site, "roomId": c.room, "stateVersion": stateVersion})
	require.NoError(t, err)
	require.EqualValues(t, 0, rows[0]["marked"])
	require.Nil(t, mustTranscriptState(t, cw, c.room))
}

// TestAPurgeMarksOnlyTheRemovalsItRead: M3 of the final engine review. The mark is handed the state
// version the purge read, never a Callkey, and marks only the removals the state held at it. Here
// the guest removes its words and the native purge deletes them, reading the state at V; then the
// host, who also spoke, ends the call and removes theirs, recorded after V. The test's clock stands
// still, so the host's removal records a time at or before V, as a replica whose clock runs behind
// would: its time alone cannot tell it apart. The mark of V marks the guest's removal (its words are
// checked gone) and leaves the host's (its words are still there); the transcript stays due, and the
// next purge and mark finish it.
func TestAPurgeMarksOnlyTheRemovalsItRead(t *testing.T) {
	c := newDeliveryCall(t, 1)
	if c == nil {
		return
	}
	ctx := context.Background()
	cw := c.cw
	keys := []string{c.host.KeyID, c.guest.KeyID}
	remove := func(sess callrules.Session) {
		t.Helper()
		_, err := transcriptAct(t, c.svc, sess, callrules.HistoryActionRequest{Action: "transcript_remove", ID: historyEntryFor(t, cw, sess.KeyID, c.room), Acknowledged: true})
		require.NoError(t, err)
	}
	markAt := func(version string) any {
		t.Helper()
		rows, err := cw.builtin(transcriptsAutomationContext(), "callsTranscriptPurged", map[string]any{"siteId": cw.site, "roomId": c.room, "stateVersion": version})
		require.NoError(t, err)
		requireNamesNoCallkey(t, rows, keys...)
		return rows[0]["marked"]
	}
	c.say(t, "TR_guest_mic", 1)
	require.NoError(t, cw.svc.Leave(ctx, c.guest))
	remove(c.guest)
	purge := nativePurge(t, cw)
	purged, version := purgeAs(t, purge, cw.site, c.room, keys...)
	require.Equal(t, 1, purged)
	require.Nil(t, segmentAt(t, cw, c.room, 2), "the guest's line is deleted")

	require.NoError(t, cw.act(c.host, callrules.HostEnd, ""))
	remove(c.host)
	read, err := time.Parse(time.RFC3339Nano, version)
	require.NoError(t, err)
	st := mustTranscriptState(t, cw, c.room)
	require.Len(t, st.Removals, 2)
	require.True(t, st.Version.After(read), "the host's removal moved the state on")
	require.False(t, st.Removals[1].At.After(read), "the host's removal records a time at or before the version the purge read")

	require.EqualValues(t, 1, markAt(version), "only the removal the purge read is marked")
	st = mustTranscriptState(t, cw, c.room)
	require.True(t, st.Removals[0].Purged, "the guest's removal")
	require.False(t, st.Removals[1].Purged, "the host's removal, recorded after the purge's version, whose words are still there")
	require.True(t, st.Due)
	require.NotNil(t, segmentAt(t, cw, c.room, 1), "the host's line was not purged")
	require.Contains(t, c.pass(t, c.svc), map[string]any{"siteId": cw.site, "roomId": c.room}, "the unmarked removal is handed to the purge again")

	purged, again := purgeAs(t, purge, cw.site, c.room, keys...)
	require.Equal(t, 1, purged, "the host's removal")
	require.Nil(t, segmentAt(t, cw, c.room, 1), "the host's line is deleted")
	require.EqualValues(t, 1, markAt(again))
	st = mustTranscriptState(t, cw, c.room)
	require.True(t, st.Removals[0].Purged && st.Removals[1].Purged, "both removals are marked")
}

// TestTranscribedInvitationSaysSo: design section 2, "Invitation email: one line saying the call
// is transcribed and who gets the transcript". An invitation to a transcribed call -- started or
// booked -- and a booking confirmation for a transcribed meeting carry the line; an ordinary
// call's do not, nor does a cancellation.
func TestTranscribedInvitationSaysSo(t *testing.T) {
	const line = "This call is transcribed. Everyone in the call, and the people whose agents are in it, get the transcript."
	start := time.Date(2030, 11, 3, 6, 30, 0, 0, time.UTC)
	row := bookingRow{ID: "booking", Title: "Intro", CalendarUID: "booking@public.test", Start: start, End: start.Add(30 * time.Minute)}
	meta := pageBookingMetadata{TimeZone: "UTC"}
	public := callrules.PublicBooking{GuestURL: "https://public.test/#j=guest", ManageToken: "private-capability", Status: callrules.BookingScheduled}
	require.NotContains(t, bookingMail("public.test", "kai@example.test", row, meta, public).TextBody, line, "an ordinary booking")
	row.UsageConfig = encodeUsageConfig(callrules.CallConfiguration{ParticipantLimit: 2, DurationMinutes: 30, Insights: true, RateVersion: callrules.GuidanceRateVersion})
	require.NotContains(t, bookingMail("public.test", "kai@example.test", row, meta, public).TextBody, line, "an Insights booking that is not transcribed")
	row.UsageConfig = encodeUsageConfig(callrules.CallConfiguration{ParticipantLimit: 2, DurationMinutes: 30, Insights: true, Transcription: true, RateVersion: callrules.GuidanceRateVersion})
	confirmation := bookingMail("public.test", "kai@example.test", row, meta, public)
	require.NoError(t, confirmation.Validate())
	require.Contains(t, confirmation.TextBody, "\n\n"+line)
	public.Status = callrules.BookingCancelled
	require.NotContains(t, bookingMail("public.test", "kai@example.test", row, meta, public).TextBody, line, "a cancellation opens no call")

	cw, k := transcribedFixture(t, "transcript-invite-line")
	if cw == nil {
		return
	}
	ctx := context.Background()
	t.Cleanup(func() {
		for _, site := range cw.sites {
			_, _ = cw.db.NewDelete().TableExpr(`"MemoryNodes"`).Where("concept IN (?, ?)", invitationConcept, invitationBudgetConcept).Where("payload->>'siteId' = ?", siteConcept+":"+site).Exec(context.Background())
		}
	})
	mail := &invitationMail{}
	svc := cw.svc.WithInvitationSender(func() email.Sender { return mail })
	booked, err := cw.svc.Schedule(ctx, *k.result.Session, callrules.ScheduleRequest{Start: cw.clock.Now().Add(time.Hour), Minutes: 30, Title: "Transcribed", QuoteID: transcribedQuoteID(t, cw, k, true), IdempotencyKey: "transcript-invite-line-book"})
	require.NoError(t, err)
	_, err = svc.Invite(ctx, *k.result.Session, callrules.InviteRequest{Email: "booked@example.test", Token: booked.GuestToken, BookingID: booked.ID})
	require.NoError(t, err)
	host, started := transcribedCall(t, cw, k, "transcript-invite-line-0001")
	_, err = svc.Invite(ctx, host, callrules.InviteRequest{Email: "transcribed@example.test", Token: started.Call.GuestToken})
	require.NoError(t, err)
	cw.clock.Advance(time.Minute)
	require.NoError(t, cw.act(host, callrules.HostEnd, ""))
	plain, err := cw.svc.Start(ctx, host, callrules.StartBody{QuoteID: transcribedQuoteID(t, cw, k, false), IdempotencyKey: "transcript-invite-line-0002", Name: "Host", Confirm: confirmed})
	require.NoError(t, err)
	require.Equal(t, callrules.OutcomeAdmit, plain.Join.Outcome)
	host, err = cw.svc.Session(ctx, cw.ref, k.result.Session.Token)
	require.NoError(t, err)
	_, err = svc.Invite(ctx, host, callrules.InviteRequest{Email: "plain@example.test", Token: plain.Call.GuestToken})
	require.NoError(t, err)

	byRecipient := map[string]email.Message{}
	for _, m := range mail.messages {
		byRecipient[m.To] = m
	}
	require.Len(t, byRecipient, 3)
	for _, to := range []string{"booked@example.test", "transcribed@example.test"} {
		require.Contains(t, byRecipient[to].TextBody, "\n\n"+line, "%s: the invitation to a transcribed call says so", to)
		require.Contains(t, byRecipient[to].HTMLBody, "<p>"+line+"</p></body>", "%s: in both bodies", to)
	}
	require.NotContains(t, byRecipient["plain@example.test"].TextBody, line, "an ordinary call's invitation says nothing about a transcript")
	require.NotContains(t, byRecipient["plain@example.test"].HTMLBody, line)
}

// namedIntegrations is an engine's integrations by name, for mailSenderFor.
type namedIntegrations map[string]memql.IntegrationProvider

func (n namedIntegrations) IntegrationByName(name string) memql.IntegrationProvider { return n[name] }

// pluginEngine is an engine that can name its integrations and does nothing else: the
// plug-in's factory builds the integration without running a statement.
type pluginEngine struct {
	memql.IntegrationEngineAccess
	byName namedIntegrations
}

func (p pluginEngine) IntegrationByName(name string) memql.IntegrationProvider {
	return p.byName.IntegrationByName(name)
}

// TestThePassSendsThroughTheInstallationsEmail: the transcripts' builtin runs on the
// integration's own service, which the HTTP surface's copy with its sender never reaches, so the
// plug-in gives that service the installation's email sender, resolved from the engine's
// integrations when a send happens (an email integration registered after the plug-in was built
// is found). An engine with no email integration, or one that cannot name its integrations,
// gives no sender, and the pass then waits. The production engine, a *memql.MemQLEngine, is
// pinned to the lookup at compile time in plugin.go (M2 of the E8 review), so renaming its
// IntegrationByName stops the build rather than every transcript email.
func TestThePassSendsThroughTheInstallationsEmail(t *testing.T) {
	box := &transcriptMailbox{}
	byName := namedIntegrations{}
	send := mailSenderFor(byName)
	require.Nil(t, send(), "no email integration yet")
	byName["email"] = email.NewIntegration(box, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.Equal(t, email.Sender(box), send(), "resolved when the send happens, not when the plug-in was built")
	require.Nil(t, mailSenderFor(nil)())
	require.Nil(t, mailSenderFor(liveEngine{})(), "an engine that cannot name its integrations gives no sender")
	require.Nil(t, mailSenderFor((*memql.MemQLEngine)(nil))(), "the production engine's lookup is taken, and answers no email integration when it has none")

	var built *Integration
	for _, plugin := range memql.RegisteredPlugins() {
		if plugin.Name != pluginName {
			continue
		}
		provider, err := plugin.Factory(memql.PluginContext{
			Engine: pluginEngine{byName: byName},
			GateDB: func() *sql.DB { return nil },
			ResolveSystemSecret: func(context.Context, string) (string, error) {
				return "", errors.New("no secrets here")
			},
			Logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
		})
		require.NoError(t, err)
		built, _ = provider.(*Integration)
	}
	require.NotNil(t, built, "the calls plug-in is registered")
	require.NotNil(t, built.Service().invitationSender, "the service the transcripts' builtin runs on can send")
	require.Equal(t, email.Sender(box), built.Service().invitationSender())
}
