package calls

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/stretchr/testify/require"
	callrules "github.com/znasllc-io/memql/component/calls"
	"sync"
	"testing"
	"time"
)

type messageTestMedia struct {
	MediaBackend
	mu         sync.Mutex
	packets    [][]byte
	recipients [][]string
	fail       bool
	entered    chan struct{}
	unblock    chan struct{}
}

func (m *messageTestMedia) PublishApplicationMessage(ctx context.Context, _ string, b []byte, to []string) error {
	m.mu.Lock()
	m.packets = append(m.packets, append([]byte(nil), b...))
	m.recipients = append(m.recipients, append([]string(nil), to...))
	fail := m.fail
	entered, unblock := m.entered, m.unblock
	m.mu.Unlock()
	if entered != nil {
		select {
		case entered <- struct{}{}:
		default:
		}
		select {
		case <-unblock:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if fail {
		return errors.New("synthetic uncertain media response")
	}
	return nil
}
func messageFixture(t *testing.T) (*callWorld, callrules.Session, callrules.StartResult, *messageTestMedia) {
	cw, _, host, start, base := processingFixture(t, false)
	if cw == nil {
		return nil, host, start, nil
	}
	media := &messageTestMedia{MediaBackend: base.MediaBackend}
	cw.svc.media = func(MediaServer, MediaCredential) (MediaBackend, error) { return media, nil }
	return cw, host, start, media
}
func messageAsk(t *testing.T, cw *callWorld, sess callrules.Session, seq int64, text string) callrules.MessageRequest {
	t.Helper()
	state, e := cw.svc.SessionCall(context.Background(), sess)
	require.NoError(t, e)
	require.NotNil(t, state.Messages)
	require.True(t, state.Messages.Available)
	return callrules.MessageRequest{RoomID: state.RoomID, Identity: state.Identity, Sequence: seq, Kind: "chat", Text: &text}
}
func TestMessageRelayUnknownAttemptNeverRedispatchesOrStoresContent(t *testing.T) {
	cw, host, _, media := messageFixture(t)
	if cw == nil {
		return
	}
	ctx := context.Background()
	q := messageAsk(t, cw, host, 1, "benign private relay fixture secret sentence")
	media.fail = true
	r, e := cw.svc.Message(ctx, host, q)
	require.NoError(t, e)
	require.Equal(t, "delivery_uncertain", r.Status)
	retry, e := cw.svc.Message(ctx, host, q)
	require.NoError(t, e)
	require.Equal(t, "duplicate", retry.Status)
	require.Equal(t, r.EventID, retry.EventID)
	require.Len(t, media.packets, 1)
	changed := q
	newtext := "different benign text"
	changed.Text = &newtext
	_, e = cw.svc.Message(ctx, host, changed)
	require.ErrorContains(t, e, "message_request_changed")
	var packet callrules.MessagePacket
	require.NoError(t, json.Unmarshal(media.packets[0], &packet))
	require.Equal(t, q.Identity, packet.Identity)
	require.Equal(t, "person", packet.ParticipantKind)
	require.Equal(t, "benign private relay fixture secret sentence", *packet.Text)
	require.Equal(t, []string{q.Identity}, media.recipients[0])
	var count int
	require.NoError(t, cw.db.QueryRowContext(ctx, `SELECT count(*) FROM "MemoryNodes" WHERE payload::text LIKE ?`, "%benign private relay fixture secret sentence%").Scan(&count))
	require.Zero(t, count)
	receipt, e := cw.svc.store.roomByID(ctx, cw.owner, "", q.RoomID)
	require.NoError(t, e)
	seat, e := cw.svc.store.seatByID(ctx, cw.owner, "", packet.SeatID)
	require.NoError(t, e)
	stored, e := cw.svc.store.messageReceipt(ctx, *receipt, *seat)
	require.NoError(t, e)
	raw, _ := json.Marshal(stored.State)
	require.Less(t, len(raw), 1024)
	require.NotContains(t, string(raw), "benign")
}
func TestMessageRelayTwoReplicasOneAttemptAndBoundAdmission(t *testing.T) {
	cw, host, start, media := messageFixture(t)
	if cw == nil {
		return
	}
	ctx := context.Background()
	copyService := *cw.svc
	q := messageAsk(t, cw, host, 1, "one shared operation")
	results := make(chan callrules.MessageResult, 2)
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	for _, svc := range []*Service{cw.svc, &copyService} {
		wg.Add(1)
		go func(s *Service) { defer wg.Done(); r, e := s.Message(ctx, host, q); results <- r; errs <- e }(svc)
	}
	wg.Wait()
	close(results)
	close(errs)
	for e := range errs {
		require.NoError(t, e)
	}
	counts := map[string]int{}
	for r := range results {
		counts[r.Status]++
	}
	require.Equal(t, map[string]int{"published": 1, "duplicate": 1}, counts)
	require.Len(t, media.packets, 1)
	q.Sequence = 2
	q.RoomID = "another-room"
	_, e := cw.svc.Message(ctx, host, q)
	require.Error(t, e)
	q.RoomID = start.Call.ID
	q.Identity = "another-admission"
	_, e = cw.svc.Message(ctx, host, q)
	require.Error(t, e)
	q = messageAsk(t, cw, host, 2, "after departure")
	require.NoError(t, cw.svc.Leave(ctx, host))
	_, e = cw.svc.Message(ctx, host, q)
	require.Error(t, e)
	require.Len(t, media.packets, 1)
}
func TestMessageRelayRateAndHandSnapshot(t *testing.T) {
	cw, host, _, media := messageFixture(t)
	if cw == nil {
		return
	}
	ctx := context.Background()
	q := messageAsk(t, cw, host, 1, "rate fixture")
	var beforeSeats int
	require.NoError(t, cw.db.QueryRowContext(ctx, `SELECT count(*) FROM "MemoryNodes" WHERE concept=? AND payload->>'roomId'=?`, seatConcept, roomConcept+":"+q.RoomID).Scan(&beforeSeats))
	r, e := cw.svc.Message(ctx, host, q)
	require.NoError(t, e)
	require.Equal(t, "published", r.Status)
	q.Sequence = 2
	r, e = cw.svc.Message(ctx, host, q)
	require.NoError(t, e)
	require.Equal(t, "rate_limited", r.Status)
	require.EqualValues(t, 1000, r.RetryAfterMS)
	raised := true
	q.Kind = "hand"
	q.Text = nil
	q.Raised = &raised
	r, e = cw.svc.Message(ctx, host, q)
	require.NoError(t, e)
	require.Equal(t, "published", r.Status)
	state, e := cw.svc.SessionCall(ctx, host)
	require.NoError(t, e)
	require.Contains(t, state.Messages.Hands, q.Identity)
	require.EqualValues(t, 3, state.Messages.NextSequence)
	require.EqualValues(t, 2, state.Messages.HandSequences[q.Identity])
	cw.clock.Advance(time.Second)
	raised = false
	q.Sequence = 3
	r, e = cw.svc.Message(ctx, host, q)
	require.NoError(t, e)
	require.Equal(t, "published", r.Status)
	state, e = cw.svc.SessionCall(ctx, host)
	require.NoError(t, e)
	require.Empty(t, state.Messages.Hands)
	require.EqualValues(t, 3, state.Messages.HandSequences[q.Identity])
	require.Len(t, media.packets, 3)
	var afterSeats int
	require.NoError(t, cw.db.QueryRowContext(ctx, `SELECT count(*) FROM "MemoryNodes" WHERE concept=? AND payload->>'roomId'=?`, seatConcept, roomConcept+":"+q.RoomID).Scan(&afterSeats))
	require.Equal(t, beforeSeats, afterSeats, "hand changes must not create persistent seat versions")
	// Payloads are never stored; rate state does not depend on room roster size.
	var bytes int
	require.NoError(t, cw.db.QueryRowContext(ctx, `SELECT COALESCE(sum(octet_length(payload::text)),0) FROM "MemoryNodes" WHERE concept=? AND payload->>'scope'='room' AND payload->>'targetId'=?`, messageRateConcept, q.RoomID).Scan(&bytes))
	require.Less(t, bytes, 16000)
	var receiptMax, rateMax int
	require.NoError(t, cw.db.QueryRowContext(ctx, `SELECT COALESCE(max(octet_length(payload::text)),0) FROM "MemoryNodes" WHERE concept=?`, messageReceiptConcept).Scan(&receiptMax))
	require.NoError(t, cw.db.QueryRowContext(ctx, `SELECT COALESCE(max(octet_length(payload::text)),0) FROM "MemoryNodes" WHERE concept=?`, messageRateConcept).Scan(&rateMax))
	t.Logf("Stored JSON max bytes: receipt=%d, counter=%d; conservative accepted-attempt sum=%d (one receipt, two counters), excludes indexes/WAL", receiptMax, rateMax, receiptMax+2*rateMax)

}

// settleMessageBudget returns the shared media server's message budget to the
// wall clock once a test that moved its own clock ahead is done. The budget's
// window follows the latest time it has seen and every test here shares one
// media server, so a test that ended ahead of real time would leave the tests
// after it filling a window that never turns over.
func settleMessageBudget(t *testing.T, cw *callWorld) {
	t.Helper()
	t.Cleanup(func() {
		_, _ = cw.db.NewDelete().TableExpr(`"MemoryNodes"`).Where("concept = ?", messageRateConcept).Where("payload->>'scope' = 'server'").Exec(context.Background())
	})
}

// A facilitator takes hands in the order they went up. The order is the server's:
// every seat reads the same times, a refresh keeps them, and raising a raised hand
// again does not move its holder.
func TestMessageRelayHandsKeepTheOrderTheyWereRaised(t *testing.T) {
	cw, host, start, _ := messageFixture(t)
	if cw == nil {
		return
	}
	settleMessageBudget(t, cw)
	ctx := context.Background()
	_, guest, e := cw.join(start.Call.GuestToken, "Guest")
	require.NoError(t, e)
	hand := func(sess callrules.Session, raised bool) {
		t.Helper()
		state, e := cw.svc.SessionCall(ctx, sess)
		require.NoError(t, e)
		q := callrules.MessageRequest{RoomID: state.RoomID, Identity: state.Identity, Sequence: state.Messages.NextSequence, Kind: "hand", Raised: &raised}
		r, e := cw.svc.Message(ctx, sess, q)
		require.NoError(t, e)
		require.Equal(t, "published", r.Status)
	}
	before, e := cw.svc.SessionCall(ctx, host)
	require.NoError(t, e)
	require.Nil(t, before.Messages.HandRaisedAt, "nobody's hand is up")
	hand(guest, true)
	cw.clock.Advance(3 * time.Second)
	hand(host, true)
	cw.clock.Advance(2 * time.Second)
	hand(guest, true) // The guest raises again without lowering.
	hostView, e := cw.svc.SessionCall(ctx, host)
	require.NoError(t, e)
	guestView, e := cw.svc.SessionCall(ctx, guest)
	require.NoError(t, e)
	require.Equal(t, hostView.Messages.HandRaisedAt, guestView.Messages.HandRaisedAt, "every seat reads the same order")
	raised := hostView.Messages.HandRaisedAt
	require.Len(t, raised, 2)
	require.EqualValues(t, 3000, raised[hostView.Identity]-raised[guestView.Identity], "the guest was first, by the three seconds between the raises")
	cw.clock.Advance(time.Second)
	hand(guest, false)
	cw.clock.Advance(time.Second)
	hand(guest, true)
	hostView, e = cw.svc.SessionCall(ctx, host)
	require.NoError(t, e)
	raised = hostView.Messages.HandRaisedAt
	require.Greater(t, raised[guestView.Identity], raised[hostView.Identity], "lowering and raising again goes to the back")
	hand(host, false)
	hostView, e = cw.svc.SessionCall(ctx, host)
	require.NoError(t, e)
	require.NotContains(t, hostView.Messages.HandRaisedAt, hostView.Identity)
}

// A signal is held until its holder lowers it or somebody running the call does.
// Every seat reads one list, first raised first; a person holds one signal besides
// a hand; and only a host or the call's facilitator lowers what another person
// holds, one signal for one person or a set of them for everybody.
func TestMessageRelaySignalsAndTheFacilitatorsClear(t *testing.T) {
	cw, host, start, media := messageFixture(t)
	if cw == nil {
		return
	}
	settleMessageBudget(t, cw)
	ctx := context.Background()
	_, ana, e := cw.join(start.Call.GuestToken, "Ana")
	require.NoError(t, e)
	_, ben, e := cw.join(start.Call.GuestToken, "Ben")
	require.NoError(t, e)
	view := func(sess callrules.Session) callrules.SeatCall {
		t.Helper()
		state, e := cw.svc.SessionCall(ctx, sess)
		require.NoError(t, e)
		require.NotNil(t, state.Messages)
		return state
	}
	send := func(sess callrules.Session, change func(*callrules.MessageRequest)) (callrules.MessageResult, error) {
		t.Helper()
		cw.clock.Advance(time.Second)
		state := view(sess)
		q := callrules.MessageRequest{RoomID: state.RoomID, Identity: state.Identity, Sequence: state.Messages.NextSequence}
		change(&q)
		return cw.svc.Message(ctx, sess, q)
	}
	published := func(sess callrules.Session, change func(*callrules.MessageRequest)) {
		t.Helper()
		r, e := send(sess, change)
		require.NoError(t, e)
		require.Equal(t, "published", r.Status)
	}
	raise := func(sess callrules.Session, signal string) {
		t.Helper()
		up := true
		published(sess, func(q *callrules.MessageRequest) { q.Kind, q.Raised, q.Signal = "signal", &up, &signal })
	}
	hand := func(sess callrules.Session) {
		t.Helper()
		up := true
		published(sess, func(q *callrules.MessageRequest) { q.Kind, q.Raised = "hand", &up })
	}
	held := func(sess callrules.Session) []string {
		t.Helper()
		out := []string{}
		for _, signal := range view(sess).Messages.Signals {
			out = append(out, signal.Identity+" "+signal.Signal)
		}
		return out
	}
	hostID, anaID, benID := view(host).Identity, view(ana).Identity, view(ben).Identity

	require.Empty(t, view(host).Messages.Signals)
	require.NotNil(t, view(host).Messages.Signals, "an empty list, not a missing one")
	raise(ana, "yes")
	raise(ben, "more_time")
	raise(host, "yes")
	want := []string{anaID + " yes", benID + " more_time", hostID + " yes"}
	require.Equal(t, want, held(host), "first raised first")
	require.Equal(t, want, held(ben), "every seat reads the same list")

	first := view(host).Messages.Signals[0].RaisedAt
	raise(ana, "yes")
	require.Equal(t, first, view(host).Messages.Signals[0].RaisedAt, "raising the same signal again keeps its place")
	raise(ana, "no")
	require.Equal(t, []string{benID + " more_time", hostID + " yes", anaID + " no"}, held(host), "another signal replaces the first and goes to the back")

	down := false
	before := view(ben).Messages.SignalSequences[benID]
	published(ben, func(q *callrules.MessageRequest) { q.Kind, q.Raised = "signal", &down })
	require.Equal(t, []string{hostID + " yes", anaID + " no"}, held(host))
	require.Greater(t, view(ben).Messages.SignalSequences[benID], before, "a lowered signal is still that member's newest signal message")

	hand(ana)
	hand(ben)
	require.ElementsMatch(t, []string{anaID, benID}, view(host).Messages.Hands)
	require.Equal(t, []string{hostID + " yes", anaID + " no"}, held(host), "a hand and a signal are held side by side")

	// A guest who runs nothing lowers nobody's signal, and the refusal costs no sequence.
	next := view(ben).Messages.NextSequence
	_, e = send(ben, func(q *callrules.MessageRequest) { q.Kind, q.Signals = "clear", []string{"hand"} })
	require.ErrorContains(t, e, "message_clear_not_allowed")
	require.Equal(t, next, view(ben).Messages.NextSequence)
	require.ElementsMatch(t, []string{anaID, benID}, view(host).Messages.Hands)

	// The host calls on Ana and lowers her hand; Ben keeps his place and Ana keeps her answer.
	anaHandSequence := view(host).Messages.HandSequences[anaID]
	published(host, func(q *callrules.MessageRequest) { q.Kind, q.Signals, q.Target = "clear", []string{"hand"}, &anaID })
	require.Equal(t, []string{benID}, view(host).Messages.Hands)
	require.NotContains(t, view(ana).Messages.HandRaisedAt, anaID)
	require.Equal(t, anaHandSequence, view(ana).Messages.HandSequences[anaID], "her own sequence is hers; the read is what says the hand is down")
	require.Equal(t, []string{hostID + " yes", anaID + " no"}, held(ana))
	var packet callrules.MessagePacket
	require.NoError(t, json.Unmarshal(media.packets[len(media.packets)-1], &packet))
	require.Equal(t, "clear", packet.Kind)
	require.Equal(t, []string{"hand"}, packet.Signals)
	require.Equal(t, anaID, *packet.Target)
	require.Equal(t, hostID, packet.Identity)

	// Ana can raise her hand again and it is a new raise.
	hand(ana)
	raised := view(host).Messages.HandRaisedAt
	require.Greater(t, raised[anaID], raised[benID], "she goes behind Ben")

	// The host hands facilitation to Ana. A facilitator who is not a host clears the
	// answers for everybody, her own and the host's included, and no hand moves.
	seat, _, e := cw.svc.session(ctx, cw.ref, ana.Token, cw.clock.Now())
	require.NoError(t, e)
	_, e = cw.svc.Workflow(ctx, cw.ref, host.Token, callrules.WorkflowRequest{Action: "assign_facilitator", FacilitatorSeatID: seat.SeatID, IdempotencyKey: "signals-to-ana"})
	require.NoError(t, e)
	published(ana, func(q *callrules.MessageRequest) { q.Kind, q.Signals = "clear", []string{"yes", "no"} })
	require.Empty(t, held(host))
	require.ElementsMatch(t, []string{anaID, benID}, view(ben).Messages.Hands)
	// Ben, who is neither, is still refused.
	_, e = send(ben, func(q *callrules.MessageRequest) { q.Kind, q.Signals, q.Target = "clear", []string{"hand"}, &anaID })
	require.ErrorContains(t, e, "message_clear_not_allowed")

	// Lowering every hand takes the sender's own down too, and a target who holds
	// nothing or has left changes nothing.
	hand(host)
	published(host, func(q *callrules.MessageRequest) { q.Kind, q.Signals = "clear", []string{"hand"} })
	require.Empty(t, view(ben).Messages.Hands)
	gone := "nobody-here"
	published(host, func(q *callrules.MessageRequest) {
		q.Kind, q.Signals, q.Target = "clear", []string{"hand", "away"}, &gone
	})

	var receiptMax int
	require.NoError(t, cw.db.QueryRowContext(ctx, `SELECT COALESCE(max(octet_length(payload->>'receiptData')),0) FROM "MemoryNodes" WHERE concept=?`, messageReceiptConcept).Scan(&receiptMax))
	require.Less(t, receiptMax, 1024, "a receipt holding a hand and a signal stays inside its stored bound")
	t.Logf("largest stored receipt: %d bytes", receiptMax)
}
