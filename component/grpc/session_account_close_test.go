package memql

// A switch closes the session's streams, and a busy stream catches a missed
// announcement (account switching, Task 1.6; session_account_close.go). These
// drive the real Stream loop with a scripted stream, so the status the client
// reads is the one gRPC would deliver. The hop across nodes is
// session_account_hop_test.go.

import (
	"context"
	"sync"
	"testing"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/events"
	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
)

// bindingStream hands the server one request, so the stream resolves its
// actor and binds its session's account, then blocks like an idle client. It
// records the trailer the server sets.
type bindingStream struct {
	*captureStream
	first   *memqlv1.MemqlClientMessage
	extra   chan *memqlv1.MemqlClientMessage
	once    sync.Once
	tmu     sync.Mutex
	trailer metadata.MD
}

func (s *bindingStream) Recv() (*memqlv1.MemqlClientMessage, error) {
	var msg *memqlv1.MemqlClientMessage
	s.once.Do(func() { msg = s.first })
	if msg != nil {
		return msg, nil
	}
	select {
	case extra := <-s.extra:
		return extra, nil
	case <-s.ctx.Done():
		return nil, s.ctx.Err()
	}
}

func (s *bindingStream) SetTrailer(md metadata.MD) {
	s.tmu.Lock()
	s.trailer = md
	s.tmu.Unlock()
}

func (s *bindingStream) closeReason() string {
	s.tmu.Lock()
	defer s.tmu.Unlock()
	if v := s.trailer.Get(CloseReasonTrailer); len(v) == 1 {
		return v[0]
	}
	return ""
}

// serviceOverAccounts is a service whose streams read src, resolving the
// person as account_stream_test does, with a real bus for announcements.
func serviceOverAccounts(t *testing.T, src sessionAccountSource, bus *events.Bus) *service {
	t.Helper()
	s, _ := gateTestSession(t, newRealDSLEngine(t), auth.RoleWriter)
	svc := s.service
	svc.sessionAccountSource = src
	svc.eventBus = bus
	svc.identityResolver = auth.NewIdentityResolver(myAccessUserLookup(func(context.Context, string) (any, error) {
		return []map[string]any{{"role": "writer", "displayName": "Account stream"}}, nil
	}), s.logger)
	return svc
}

// openStream runs svc.Stream for a person's own session sid and waits until it
// has bound the session's account (is in the registry). The result channel
// carries what Stream returned.
func openStream(t *testing.T, svc *service, sid string) (*bindingStream, <-chan error) {
	t.Helper()
	ctx, cancel := context.WithCancel(auth.ContextWithClaims(
		auth.ContextWithToken(context.Background(), &auth.TokenInfo{Subject: accountStreamUser}), ownClaims(sid)))
	t.Cleanup(cancel)
	ss := &bindingStream{
		captureStream: &captureStream{ctx: ctx},
		extra:         make(chan *memqlv1.MemqlClientMessage, 1),
		first: &memqlv1.MemqlClientMessage{MessageId: "m1", Payload: &memqlv1.MemqlClientMessage_ExecuteQuery{
			ExecuteQuery: &memqlv1.ExecuteQueryMsg{RequestId: "r1", Query: "query nothing"}}},
	}
	done := make(chan error, 1)
	before := svc.sessionStreams.size()
	go func() { done <- svc.Stream(ss) }()
	deadline := time.Now().Add(5 * time.Second)
	for svc.sessionStreams.size() == before {
		if time.Now().After(deadline) {
			t.Fatalf("the stream for session %s never bound its account", sid)
		}
		time.Sleep(5 * time.Millisecond)
	}
	return ss, done
}

func announce(bus *events.Bus, sid string) {
	bus.Publish(events.NewEvent(events.TopicSessionAccountChangedFor(sid), events.KindSessionAccountChanged,
		map[string]any{"sessionId": sid, "userId": accountStreamUser}))
}

func awaitStreamEnd(t *testing.T, done <-chan error, within time.Duration) (error, bool) {
	t.Helper()
	select {
	case err := <-done:
		return err, true
	case <-time.After(within):
		return nil, false
	}
}

func TestAnAnnouncementClosesTheSessionsStreams(t *testing.T) {
	src := &fakeSessionAccounts{answers: map[string]auth.SessionAccount{
		"sess-x": {Account: "a", SetBy: auth.SessionAccountChosen},
		"sess-y": {Account: "a", SetBy: auth.SessionAccountChosen},
	}}
	bus := events.NewBus()
	t.Cleanup(bus.Close)
	svc := serviceOverAccounts(t, src, bus)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	svc.startSessionAccountAnnouncements(ctx)

	x1, doneX1 := openStream(t, svc, "sess-x")
	x2, doneX2 := openStream(t, svc, "sess-x")
	_, doneY := openStream(t, svc, "sess-y")

	// A message of the same topic with another kind is not an announcement: an
	// authored event step can publish one and must close nobody's stream.
	bus.Publish(events.NewEvent(events.TopicSessionAccountChangedFor("sess-x"), events.KindMessage,
		map[string]any{"sessionId": "sess-x"}))
	if _, ended := awaitStreamEnd(t, doneX1, 200*time.Millisecond); ended {
		t.Fatal("an event of the wrong kind closed a stream")
	}

	announce(bus, "sess-x")
	for i, c := range []struct {
		done <-chan error
		ss   *bindingStream
	}{{doneX1, x1}, {doneX2, x2}} {
		err, ended := awaitStreamEnd(t, c.done, 2*time.Second)
		if !ended {
			t.Fatalf("stream %d of the session was not closed by its announcement", i)
		}
		if st, _ := status.FromError(err); st.Code() != codes.Aborted || st.Message() != "account_switched" {
			t.Fatalf("stream %d ended with %v, want Aborted account_switched", i, err)
		}
		if got := c.ss.closeReason(); got != "account_switched" {
			t.Fatalf("stream %d trailer reason %q", i, got)
		}
	}
	if _, ended := awaitStreamEnd(t, doneY, 300*time.Millisecond); ended {
		t.Fatal("another session's stream was closed")
	}
	if n := svc.sessionStreams.size(); n != 1 {
		t.Fatalf("the registry holds %d streams, want the one still open", n)
	}
}

// Rows the stream was written before the switch can still be answering: the
// close waits, bounded, for requests in flight so the switch's own reply is
// written first.
func TestAClosingStreamLetsItsRequestsAnswerFirst(t *testing.T) {
	svc := serviceOverAccounts(t, &fakeSessionAccounts{}, nil)
	s, _ := gateTestSession(t, nil, auth.RoleWriter)
	s.service = svc
	s.activeRequests.Store("in-flight", context.CancelFunc(func() {}))
	go func() { time.Sleep(150 * time.Millisecond); s.activeRequests.Delete("in-flight") }()
	start := time.Now()
	if err := s.finishWithVerdict(accountSwitchedStatus()); !isAccountSwitched(err) {
		t.Fatalf("got %v", err)
	}
	if d := time.Since(start); d < 120*time.Millisecond || d > accountSwitchedDrain+200*time.Millisecond {
		t.Fatalf("waited %v for a request that finished at 150ms", d)
	}
	s.activeRequests.Store("stuck", context.CancelFunc(func() {}))
	start = time.Now()
	s.finishWithVerdict(accountSwitchedStatus())
	if d := time.Since(start); d > accountSwitchedDrain+300*time.Millisecond {
		t.Fatalf("a stuck request held the close for %v; the drain must be bounded", d)
	}
}

// A backstop discovered while dispatching an inbox message takes the same
// finalization path as a selected verdict: drain first, then attach the reason.
func TestABackstopCloseDrainsAndSetsTheTrailerOnTheRealStream(t *testing.T) {
	src := &fakeSessionAccounts{answers: map[string]auth.SessionAccount{
		"sess-backstop": {Account: "a", SetBy: auth.SessionAccountChosen},
	}}
	svc := serviceOverAccounts(t, src, nil)
	ss, done := openStream(t, svc, "sess-backstop")
	sessions := svc.sessionStreams.streams("sess-backstop")
	if len(sessions) != 1 {
		t.Fatalf("registered streams = %d, want 1", len(sessions))
	}
	s := sessions[0]
	s.activeRequests.Store("in-flight", context.CancelFunc(func() {}))
	go func() { time.Sleep(150 * time.Millisecond); s.activeRequests.Delete("in-flight") }()

	src.mu.Lock()
	src.answers["sess-backstop"] = auth.SessionAccount{Account: "b", SetBy: auth.SessionAccountChosen}
	src.mu.Unlock()
	backdate(s)
	start := time.Now()
	ss.extra <- &memqlv1.MemqlClientMessage{MessageId: "m2", Payload: &memqlv1.MemqlClientMessage_ExecuteQuery{
		ExecuteQuery: &memqlv1.ExecuteQueryMsg{RequestId: "r2", Query: "not valid memql"},
	}}
	err, ended := awaitStreamEnd(t, done, 2*time.Second)
	if !ended {
		t.Fatal("the real stream did not close after the backstop")
	}
	if !isAccountSwitched(err) {
		t.Fatalf("the real stream returned %v, want account_switched", err)
	}
	if elapsed := time.Since(start); elapsed < 120*time.Millisecond || elapsed > accountSwitchedDrain+300*time.Millisecond {
		t.Fatalf("the real stream did not drain its in-flight request first: %v", elapsed)
	}
	if got := ss.closeReason(); got != "account_switched" {
		t.Fatalf("trailer reason = %q, want account_switched", got)
	}
}

// backdate makes the stream's last read old enough for the backstop.
func backdate(s *streamSession) {
	s.accessMu.Lock()
	s.sessionAcct.readAt = time.Now().Add(-3 * sessionAccountRetryEvery)
	s.accessMu.Unlock()
}

func verdictOf(s *streamSession) error {
	select {
	case err := <-s.standingLost:
		return err
	default:
		return nil
	}
}

func boundStream(t *testing.T, src *fakeSessionAccounts, sid string) *streamSession {
	t.Helper()
	s := accountStream(t, src, ownClaims(sid), nil)
	s.service.engine = gateTestEngine(t)
	s.standingLost = make(chan error, 1)
	if _, actor := s.callerContext(); actor == nil {
		t.Fatal("the stream resolved no actor")
	}
	return s
}

func TestABusyStreamCatchesAMissedAnnouncement(t *testing.T) {
	src := &fakeSessionAccounts{answers: map[string]auth.SessionAccount{"sess-b": {Account: "a", SetBy: auth.SessionAccountChosen}}}
	s := boundStream(t, src, "sess-b")
	reads := len(src.calls())

	// The row changes with no announcement. A request inside two seconds reads
	// nothing: the bound is a bound on reads.
	src.mu.Lock()
	src.answers["sess-b"] = auth.SessionAccount{Account: "b", SetBy: auth.SessionAccountChosen}
	src.mu.Unlock()
	s.callerContext()
	if len(src.calls()) != reads || verdictOf(s) != nil {
		t.Fatal("a request inside the two-second bound read the row or closed the stream")
	}

	// After two seconds, message dispatch itself reads the row. The triggering
	// message is refused BEFORE its handler can execute with the old account.
	backdate(s)
	envelope := &memqlv1.MemqlClientMessage{Payload: &memqlv1.MemqlClientMessage_ExecuteQuery{
		ExecuteQuery: &memqlv1.ExecuteQueryMsg{Query: "not valid memql"},
	}}
	if err := s.handleMessage(envelope); !isAccountSwitched(err) {
		t.Fatalf("the triggering message returned %v, want account_switched", err)
	}
	if err := verdictOf(s); !isAccountSwitched(err) {
		t.Fatalf("verdict %v, want account_switched after the row changed", err)
	}
	if err := s.handleMessage(envelope); !isAccountSwitched(err) {
		t.Fatalf("a later message slipped through after the verdict: %v", err)
	}
	if ctx, _ := s.callerContext(); func() bool { _, ok := boundAccount(t, ctx); return ok }() {
		t.Fatal("a new context still carried the old account after the verdict")
	}

	// An event being fanned out is busy too. It stops at the same verdict and
	// does not reach a matching subscriber.
	src.mu.Lock()
	src.answers["sess-b"] = auth.SessionAccount{Account: "a", SetBy: auth.SessionAccountChosen}
	src.mu.Unlock()
	s2 := boundStream(t, src, "sess-b")
	src.mu.Lock()
	src.answers["sess-b"] = auth.SessionAccount{Account: "b", SetBy: auth.SessionAccountChosen}
	src.mu.Unlock()
	backdate(s2)
	s2.subscriptions.Store("sub-1", &subscriptionInfo{patterns: []string{"custom.*"}})
	s2.handleBusEvent(events.NewEvent("custom.event", events.KindMessage, map[string]any{}))
	if err := verdictOf(s2); !isAccountSwitched(err) {
		t.Fatalf("an event on a busy stream did not catch the change: %v", err)
	}
	if sent := s2.stream.(*captureStream).sent; len(sent) != 0 {
		t.Fatalf("an event was delivered after the account changed: %+v", sent)
	}
}

func TestABusyStreamWhoseAccountDidNotChangeStaysOpen(t *testing.T) {
	src := &fakeSessionAccounts{answers: map[string]auth.SessionAccount{"sess-c": {Account: "a", SetBy: auth.SessionAccountDefault}}}
	s := boundStream(t, src, "sess-c")
	src.mu.Lock()
	src.answers["sess-c"] = auth.SessionAccount{Account: "a", SetBy: auth.SessionAccountChosen}
	src.mu.Unlock()
	backdate(s)
	s.callerContext()
	if verdictOf(s) != nil {
		t.Fatal("choosing the account the session was already in closed its streams")
	}
	// A failed read keeps the stream open and bound.
	src.fail(context.DeadlineExceeded)
	backdate(s)
	s.callerContext()
	if verdictOf(s) != nil {
		t.Fatal("a failed backstop read closed the stream")
	}
}

func TestAnIdleStreamReadsNothing(t *testing.T) {
	src := &fakeSessionAccounts{answers: map[string]auth.SessionAccount{"sess-i": {Account: "a", SetBy: auth.SessionAccountChosen}}}
	s := boundStream(t, src, "sess-i")
	reads := len(src.calls())
	backdate(s) // two seconds and more pass with no request and no event
	time.Sleep(100 * time.Millisecond)
	if got := len(src.calls()); got != reads {
		t.Fatalf("an idle stream read its row %d times", got-reads)
	}
	if verdictOf(s) != nil {
		t.Fatal("an idle stream was closed")
	}
}

func TestARotationToAnotherSessionMovesTheStreamInTheRegistry(t *testing.T) {
	_, _, issueSession, v := newRotateAuthFixtureWithSessions(t)
	src := &fakeSessionAccounts{answers: map[string]auth.SessionAccount{
		"sess-a": {Account: "a", SetBy: auth.SessionAccountChosen},
		"sess-b": {Account: "b", SetBy: auth.SessionAccountChosen},
	}}
	s := boundStream(t, src, "sess-a")
	s.service.verifier = v
	s.closeChan = make(chan struct{})
	reg := &s.service.sessionStreams
	has := func(sid string) bool {
		for _, got := range reg.streams(sid) {
			if got == s {
				return true
			}
		}
		return false
	}
	if !has("sess-a") || reg.size() != 1 {
		t.Fatal("the stream is not registered under its session")
	}
	rotate := func(token string) {
		t.Helper()
		if err := s.handleRotateAuth(&memqlv1.MemqlClientMessage{MessageId: "rot"}, &memqlv1.RotateAuthMsg{AccessToken: token}); err != nil {
			t.Fatal(err)
		}
		if reply := s.stream.(*captureStream).lastSent().GetRotateAuthResult(); reply == nil || !reply.GetOk() {
			t.Fatalf("rotation refused: %+v", reply)
		}
	}
	rotate(issueSession(accountStreamUser, "a@example.com", "writer", "sess-b"))
	if has("sess-a") || !has("sess-b") || reg.size() != 1 {
		t.Fatalf("after a rotation the stream is under sess-a=%v sess-b=%v (size %d)", has("sess-a"), has("sess-b"), reg.size())
	}
	// An announcement for the old session no longer reaches it.
	s.service.closeSessionStreams("sess-a")
	if verdictOf(s) != nil {
		t.Fatal("the old session's announcement closed a stream that left it")
	}
	rotate(issueSession(accountStreamUser, "a@example.com", "writer", ""))
	if reg.size() != 0 {
		t.Fatalf("a rotation to a credential with no session left %d registered", reg.size())
	}
	// A stream that ended registers nowhere, however late a rebinding is.
	s.leaveSessionStreams()
	s.accessMu.Lock()
	s.registerSessionStreamLocked("sess-a")
	s.accessMu.Unlock()
	if reg.size() != 0 {
		t.Fatal("an ended stream registered again")
	}
}
