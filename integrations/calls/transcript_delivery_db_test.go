package calls

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
	callrules "github.com/znasllc-io/memql/component/calls"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/component/secret"
	"github.com/znasllc-io/memql/integrations/email"
)

// transcript_delivery_db_test.go -- Task E8 of the call transcripts build (design record
// 2026-11-29-transcripts.md, sections 5, 6, 8, 9 and 10): the per-minute pass closes a
// transcript ten minutes after its call ends, recording its end, its deletion date, its last
// receive sequence and the time the media worker stopped covering the call before it ended;
// it sends each requested copy by email once, one receipt per part, across passes, replicas
// and a lease hand-over; it never sends a copy whose outcome nobody can know, one with nothing
// in it, or one whose reader the host removed; transcript mail has its own budget and its own
// retry schedule; and it hands each removal of words to the native purge until the purge is
// marked done. Invitations and booking confirmations for a transcribed call say so.
//
// The mail provider is the only fake (transcriptMailbox). Receipts, budgets, gates, fences
// and the rows are the real engine and database, and a second Service holding none of the
// first one's state (processingReplica) decides the same.
//
// Postgres-gated like the rest of the package: MEMQL_REQUIRE_DB=1 turns a skip into a
// failure. Three need no database: TestLongTranscriptSplitsIntoNumberedParts,
// TestThePassSendsThroughTheInstallationsEmail and the first half of TestTranscriptMailBody.

// transcriptMailbox records every message it is handed. fail decides what the provider
// answers for a message (nil: accepted); entered and proceed, when set, hold the first send
// until the test lets it go. Its DeliveryOutcome is the provider's own record, as Azure keeps
// one: a message it accepted is reported accepted, anything else as not known.
type transcriptMailbox struct {
	mu       sync.Mutex
	messages []email.Message
	accepted map[string]bool
	fail     func(email.Message) error
	entered  chan struct{}
	proceed  chan struct{}
}

func (m *transcriptMailbox) Send(ctx context.Context, msg email.Message, as email.SendAs) error {
	m.mu.Lock()
	m.messages = append(m.messages, msg)
	fail, entered, proceed := m.fail, m.entered, m.proceed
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
	}
	return err
}

func (m *transcriptMailbox) DeliveryOutcome(_ context.Context, msg email.Message, _ email.SendAs) (email.Outcome, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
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

func (m *transcriptMailbox) count() int { return len(m.sent()) }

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
	t.Cleanup(func() {
		for _, site := range cw.sites {
			_, _ = cw.db.NewDelete().TableExpr(`"MemoryNodes"`).Where("concept IN (?, ?)", invitationConcept, invitationBudgetConcept).Where("payload->>'siteId' = ?", siteConcept+":"+site).Exec(context.Background())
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

// deliverPass runs one pass on a replica and answers the transcripts it hands to the purge.
func deliverPass(t *testing.T, svc *Service) []map[string]any {
	t.Helper()
	out, err := svc.DeliverTranscripts(context.Background())
	require.NoError(t, err)
	purges, ok := out["purges"].([]map[string]any)
	require.True(t, ok, "the pass answers purges as a list: %#v", out)
	return purges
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
		require.NoError(t, cw.svc.store.saveTranscriptSegment(context.Background(), cw.owner, g))
	}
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
// never ended, or cannot be found, closes 25 hours after it opened, with every saved segment
// at or below its last sequence.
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
		deliverPass(t, c.svc)
		st := mustTranscriptState(t, cw, room)
		require.Equal(t, "open", st.Status, "nine minutes after the call the transcript is still open")
		require.True(t, st.DeleteAt.IsZero())
		require.Empty(t, st.Gaps)

		cw.clock.Advance(time.Minute)
		closedAt := cw.clock.Now()
		deliverPass(t, c.replica(t, c.box))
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
		deliverPass(t, c.svc)
		require.True(t, mustTranscriptState(t, cw, room).Version.Equal(version), "a closed transcript is not written again")
	})

	t.Run("covered to the end, no pause", func(t *testing.T) {
		c := newDeliveryCall(t, 1)
		if c == nil {
			return
		}
		c.endAndWait(t)
		deliverPass(t, c.svc)
		st := mustTranscriptState(t, c.cw, c.room)
		require.Equal(t, "closed", st.Status)
		require.Empty(t, st.Gaps, "the worker covered the call until it ended")
	})

	t.Run("a call that never ended closes 25 hours after it opened", func(t *testing.T) {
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
		require.NoError(t, cw.svc.store.saveTranscriptState(ctx, cw.owner, st, opened))
		// No rate row says how far the sequence went: a hole of more than a hundred lies
		// between the second segment and the last.
		for _, n := range []int64{1, 2, 150} {
			require.NoError(t, cw.svc.store.saveTranscriptSegment(ctx, cw.owner, transcriptSegmentFixture(cw, room, n, fmt.Sprintf("words %d", n))))
		}
		cw.clock.Advance(25*time.Hour - time.Minute)
		deliverPass(t, cw.svc)
		require.Equal(t, "open", mustTranscriptState(t, cw, room).Status)
		cw.clock.Advance(time.Minute)
		deliverPass(t, cw.svc)
		st = mustTranscriptState(t, cw, room)
		require.Equal(t, "closed", st.Status, "a room that cannot be found closes 25 hours after it opened")
		require.True(t, st.EndedAt.Equal(opened.Add(24*time.Hour)), "taken to have ended at the latest a call can last")
		require.True(t, st.DeleteAt.Equal(persistedCallTime(st.EndedAt.Add(callrules.TranscriptRetention))))
		require.EqualValues(t, 150, st.LastSequence, "every saved segment is at or below the last sequence")
		require.Empty(t, st.Gaps)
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
		deliverPass(t, c.svc)
		require.Equal(t, 2, c.box.count())
		deliverPass(t, other)
		cw.clock.Advance(time.Hour)
		deliverPass(t, other)
		deliverPass(t, c.svc)
		sent := c.box.sent()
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
		deliverPass(t, c.replica(t, c.box))
		require.Equal(t, 1, c.box.count(), "the other replica finds the part in flight and sends nothing")
		require.Equal(t, "pending", c.delivery(t, c.guest).Status)
		close(proceed)
		require.NoError(t, <-first)
		requireFinished(t, c.cw, c.delivery(t, c.guest), "sent", "guest@example.test")
		deliverPass(t, c.replica(t, c.box))
		require.Equal(t, 1, c.box.count())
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
		deliverPass(t, broken.WithInvitationSender(func() email.Sender { return c.box }))
		require.Positive(t, engine.failures)
		require.Equal(t, 1, c.box.count())
		receipt, err := cw.svc.store.invitationByID(context.Background(), cw.owner, transcriptPartKey(c.room, c.guest.KeyID, 1))
		require.NoError(t, err)
		require.NotNil(t, receipt)
		require.Equal(t, "attempting", receipt.Status, "the receipt was written before the provider was asked")
		d := c.delivery(t, c.guest)
		require.Equal(t, "pending", d.Status, "an outcome not yet known is not a final status")
		require.NotEmpty(t, d.SealedEmail)

		// The lease moves to the other replica. While the attempt may still be in flight it
		// sends nothing; once it is not, the provider's record says the message was taken.
		other := c.replica(t, c.box)
		deliverPass(t, other)
		require.Equal(t, 1, c.box.count())
		require.Equal(t, "pending", c.delivery(t, c.guest).Status)
		cw.clock.Advance(time.Minute)
		deliverPass(t, other)
		require.Equal(t, 1, c.box.count(), "the part is never sent again")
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
		deliverPass(t, svc)
		deliverPass(t, c.replica(t, capture))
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
		deliverPass(t, c.svc)
		require.Equal(t, 1, c.box.count())
		requireFinished(t, cw, c.delivery(t, c.guest), "uncertain", "guest@example.test")
		receipt, err := cw.svc.store.invitationByID(context.Background(), cw.owner, transcriptPartKey(c.room, c.guest.KeyID, 1))
		require.NoError(t, err)
		require.Equal(t, "unknown", receipt.Status)
		c.box.fail = nil
		cw.clock.Advance(time.Hour)
		deliverPass(t, c.svc)
		deliverPass(t, c.replica(t, c.box))
		require.Equal(t, 1, c.box.count(), "an unknown outcome is never sent again")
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
		deliverPass(t, broken.WithInvitationSender(func() email.Sender { return forgetful }))
		require.Equal(t, 1, c.box.count())
		require.Equal(t, "pending", c.delivery(t, c.guest).Status)
		cw.clock.Advance(time.Minute)
		other := c.replica(t, forgetful)
		deliverPass(t, other)
		requireFinished(t, cw, c.delivery(t, c.guest), "uncertain", "guest@example.test")
		cw.clock.Advance(time.Hour)
		deliverPass(t, other)
		require.Equal(t, 1, c.box.count(), "a message that may have gone is never sent again")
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
		deliverPass(t, c.svc)
		sent := c.box.sent()
		require.Len(t, sent, 2, "the first part was taken, the second's answer was lost, the third never went")
		require.Contains(t, sent[0].Subject, "(part 1 of 3)")
		require.Contains(t, sent[1].Subject, "(part 2 of 3)")
		d := c.delivery(t, c.guest)
		requireFinished(t, cw, d, "uncertain", "guest@example.test")
		require.Equal(t, 1, d.Parts, "parts counts what the provider took")
		c.box.fail = nil
		cw.clock.Advance(time.Hour)
		deliverPass(t, c.svc)
		require.Equal(t, 2, c.box.count())
	})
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
		deliverPass(t, c.svc)
		require.Zero(t, c.box.count())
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
		deliverPass(t, c.svc)
		require.Zero(t, c.box.count())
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
		deliverPass(t, c.svc)
		require.Zero(t, c.box.count())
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
		deliverPass(t, c.svc)
		require.Zero(t, c.box.count(), "a reader the host removed is sent nothing")
		requireFinished(t, c.cw, c.delivery(t, c.guest), "cancelled", "guest@example.test")
	})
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
		require.NoError(t, cw.svc.store.writeInvitationBudget(ctx, cw.owner, invitationBudget{Scope: invitationMailPolicy.Scope, SiteID: cw.site, MinuteStart: now, DayStart: now, MinuteCount: invitationSiteMinute, DayCount: invitationSiteDay}, now))
		_, err := c.svc.Invite(ctx, c.host, callrules.InviteRequest{Email: "late@example.test", Token: c.token})
		var limit *callrules.InvitationLimit
		require.ErrorAs(t, err, &limit, "the invitation budget is used up")
		c.ask(t, c.guest, "guest@example.test")
		c.endAndWait(t)
		deliverPass(t, c.svc)
		require.Equal(t, 1, c.box.count(), "the transcript copy went anyway")
		requireFinished(t, cw, c.delivery(t, c.guest), "sent", "guest@example.test")
		fresh := memql.ContextWithFreshRead(ctx)
		invites, err := cw.svc.store.invitationBudget(fresh, cw.owner, invitationMailPolicy.Scope, cw.site)
		require.NoError(t, err)
		require.Equal(t, invitationSiteDay, invites.DayCount, "the invitations' budget is not the transcripts'")
		transcripts, err := cw.svc.store.invitationBudget(fresh, cw.owner, transcriptMailPolicy.Scope, cw.site)
		require.NoError(t, err)
		require.NotNil(t, transcripts)
		require.Equal(t, 1, transcripts.DayCount)
	})

	t.Run("transcripts used up, retried on the schedule, then not sent", func(t *testing.T) {
		c := newDeliveryCall(t, 1)
		if c == nil {
			return
		}
		ctx := context.Background()
		cw := c.cw
		c.ask(t, c.guest, "guest@example.test")
		c.endAndWait(t)
		closedAt := cw.clock.Now()
		exhaust := func() {
			now := cw.clock.Now()
			b, err := cw.svc.store.invitationBudget(memql.ContextWithFreshRead(ctx), cw.owner, transcriptMailPolicy.Scope, cw.site)
			require.NoError(t, err)
			if b == nil {
				b = &invitationBudget{Scope: transcriptMailPolicy.Scope, SiteID: cw.site}
			}
			b.MinuteStart, b.DayStart, b.MinuteCount, b.DayCount = now, now, 0, callrules.TranscriptMailSiteDay
			require.NoError(t, cw.svc.store.writeInvitationBudget(ctx, cw.owner, *b, now))
		}
		exhaust()
		deliverPass(t, c.svc)
		d := c.delivery(t, c.guest)
		require.Equal(t, "pending", d.Status)
		require.Equal(t, 1, d.Attempts)
		require.True(t, d.NextAttemptAt.Equal(closedAt.Add(time.Minute)), "the first retry is a minute later: %s", d.NextAttemptAt)
		cw.clock.Advance(30 * time.Second)
		deliverPass(t, c.svc)
		require.Equal(t, 1, c.delivery(t, c.guest).Attempts, "nothing is tried before its time")
		for attempt, delay := range []time.Duration{2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 15 * time.Minute, 15 * time.Minute} {
			cw.advanceTo(c.delivery(t, c.guest).NextAttemptAt)
			retriedAt := cw.clock.Now()
			deliverPass(t, c.replica(t, c.box))
			d = c.delivery(t, c.guest)
			require.Equal(t, attempt+2, d.Attempts)
			require.True(t, d.NextAttemptAt.Equal(retriedAt.Add(delay)), "retry %d waits %s: %s", attempt+2, delay, d.NextAttemptAt)
		}
		require.Zero(t, c.box.count())
		cw.advanceTo(closedAt.Add(callrules.TranscriptMailRetryWindow))
		exhaust()
		deliverPass(t, c.svc)
		require.Zero(t, c.box.count())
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
		require.NoError(t, cw.svc.store.writeInvitationBudget(ctx, cw.owner, invitationBudget{Scope: transcriptMailPolicy.Scope, SiteID: cw.site, MinuteStart: now, DayStart: now, MinuteCount: callrules.TranscriptMailSiteMinute - 1, DayCount: callrules.TranscriptMailSiteMinute - 1}, now))
		deliverPass(t, c.svc)
		require.Zero(t, c.box.count(), "no part goes until all three fit")
		d := c.delivery(t, c.guest)
		require.Equal(t, "pending", d.Status)
		require.Equal(t, 1, d.Attempts)
		budget, err := cw.svc.store.invitationBudget(memql.ContextWithFreshRead(ctx), cw.owner, transcriptMailPolicy.Scope, cw.site)
		require.NoError(t, err)
		require.Equal(t, callrules.TranscriptMailSiteMinute-1, budget.MinuteCount, "a refused reservation spends nothing")
		cw.advanceTo(d.NextAttemptAt)
		deliverPass(t, c.svc)
		sent := c.box.sent()
		require.Len(t, sent, 3, "the whole copy goes in the next window")
		for i, m := range sent {
			require.Contains(t, m.Subject, fmt.Sprintf("(part %d of 3)", i+1))
		}
		d = c.delivery(t, c.guest)
		requireFinished(t, cw, d, "sent", "guest@example.test")
		require.Equal(t, 3, d.Parts)
		budget, err = cw.svc.store.invitationBudget(memql.ContextWithFreshRead(ctx), cw.owner, transcriptMailPolicy.Scope, cw.site)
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
		deliverPass(t, c.svc)
		d := c.delivery(t, c.guest)
		require.Equal(t, "pending", d.Status)
		require.Equal(t, 1, d.Attempts)
		require.Equal(t, 1, d.Parts, "the first part was taken")
		cw.advanceTo(d.NextAttemptAt)
		deliverPass(t, c.replica(t, c.box))
		d = c.delivery(t, c.guest)
		require.Equal(t, 2, d.Attempts)
		cw.advanceTo(closedAt.Add(callrules.TranscriptMailRetryWindow))
		deliverPass(t, c.svc)
		d = c.delivery(t, c.guest)
		requireFinished(t, cw, d, "not_sent", "guest@example.test")
		require.Equal(t, 1, d.Parts)
		first := 0
		for _, m := range c.box.sent() {
			require.NotContains(t, m.Subject, "(part 3 of ", "no part after a refused one is sent")
			if strings.Contains(m.Subject, "(part 1 of ") {
				first++
			}
		}
		require.Equal(t, 1, first, "the part the provider took is never sent again")
	})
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
	deliverPass(t, c.svc)
	sent := c.box.sent()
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

// TestPurgeRequestsAreMarkedAfterThePurge: design section 4 and the E7 contract. A removal of
// words not yet purged is handed to the purge on every pass until callsTranscriptPurged marks
// it, then never again. Both builtins act for the engine's own deliverCallTranscripts
// automation at internal origin and refuse everyone else before they read anything.
func TestPurgeRequestsAreMarkedAfterThePurge(t *testing.T) {
	c := newDeliveryCall(t, 1)
	if c == nil {
		return
	}
	ctx := context.Background()
	cw := c.cw
	c.say(t, "TR_guest_mic", 1)
	require.NoError(t, cw.svc.Leave(ctx, c.guest))
	_, err := transcriptAct(t, c.svc, c.guest, callrules.HistoryActionRequest{Action: "transcript_remove", ID: historyEntryFor(t, cw, c.guest.KeyID, c.room), Acknowledged: true})
	require.NoError(t, err)
	want := map[string]any{"siteId": cw.site, "roomId": c.room}
	require.Contains(t, deliverPass(t, c.svc), want, "a removal not yet purged is handed to the purge")
	require.Contains(t, deliverPass(t, c.replica(t, c.box)), want, "and handed over again until it is marked")

	internal := func(ac *auth.AccessContext) context.Context {
		return auth.ContextWithInternalOrigin(auth.ContextWithAccess(ctx, ac))
	}
	mark := map[string]any{"siteId": cw.site, "roomId": c.room, "keys": []any{c.guest.KeyID}}
	version := mustTranscriptState(t, cw, c.room).Version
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
	_, err = cw.builtin(actorContext(cw.owner, auth.RoleWriter), "callsTranscriptPurged", map[string]any{"siteId": cw.site, "roomId": c.room, "keys": []string{c.guest.KeyID}})
	require.Error(t, err, "a person marked a removal through the engine")
	require.True(t, mustTranscriptState(t, cw, c.room).Version.Equal(version), "a refused caller wrote nothing")

	// The pass's own builtin, as its automation, through the engine.
	rows, err := cw.builtin(transcriptsAutomationContext(), "callsTranscriptsDeliver", nil)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	raw, err := json.Marshal(rows[0]["purges"])
	require.NoError(t, err)
	require.Contains(t, string(raw), c.room)

	// Nothing named, or a Callkey with no removal, marks nothing.
	for _, keys := range [][]string{{}, {c.host.KeyID}} {
		rows, err := cw.builtin(transcriptsAutomationContext(), "callsTranscriptPurged", map[string]any{"siteId": cw.site, "roomId": c.room, "keys": keys})
		require.NoError(t, err)
		require.EqualValues(t, 0, rows[0]["marked"])
	}
	require.True(t, mustTranscriptState(t, cw, c.room).Version.Equal(version), "nothing to mark writes nothing")

	rows, err = cw.builtin(transcriptsAutomationContext(), "callsTranscriptPurged", map[string]any{"siteId": cw.site, "roomId": c.room, "keys": []string{c.guest.KeyID}})
	require.NoError(t, err)
	require.EqualValues(t, 1, rows[0]["marked"])
	st := mustTranscriptState(t, cw, c.room)
	require.Len(t, st.Removals, 1)
	require.True(t, st.Removals[0].Purged, "the removal the purge answered is marked")
	require.True(t, st.Due, "the call is still open")
	require.NotContains(t, deliverPass(t, c.svc), want, "a marked removal is not handed over again")
	rows, err = cw.builtin(transcriptsAutomationContext(), "callsTranscriptPurged", map[string]any{"siteId": cw.site, "roomId": c.room, "keys": []string{c.guest.KeyID}})
	require.NoError(t, err)
	require.EqualValues(t, 0, rows[0]["marked"], "marking it again marks nothing")

	// Closed with nothing left, the transcript leaves the pass's work; a mark for a transcript
	// already deleted (the purge at its deadline answers no Callkey, but a late mark may come)
	// writes nothing.
	c.endAndWait(t)
	deliverPass(t, c.svc)
	require.False(t, mustTranscriptState(t, cw, c.room).Due)
	_, err = cw.db.NewDelete().TableExpr(`"MemoryNodes"`).Where("concept = ? AND id = ?", transcriptStateConcept, transcriptStateConcept+":"+c.room).Exec(ctx)
	require.NoError(t, err)
	rows, err = cw.builtin(transcriptsAutomationContext(), "callsTranscriptPurged", map[string]any{"siteId": cw.site, "roomId": c.room, "keys": []string{c.guest.KeyID}})
	require.NoError(t, err)
	require.EqualValues(t, 0, rows[0]["marked"])
	require.Nil(t, mustTranscriptState(t, cw, c.room))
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
// gives no sender, and the pass then waits.
func TestThePassSendsThroughTheInstallationsEmail(t *testing.T) {
	box := &transcriptMailbox{}
	byName := namedIntegrations{}
	send := mailSenderFor(byName)
	require.Nil(t, send(), "no email integration yet")
	byName["email"] = email.NewIntegration(box, slog.New(slog.NewTextHandler(io.Discard, nil)))
	require.Equal(t, email.Sender(box), send(), "resolved when the send happens, not when the plug-in was built")
	require.Nil(t, mailSenderFor(nil)())
	require.Nil(t, mailSenderFor(liveEngine{})(), "an engine that cannot name its integrations gives no sender")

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
