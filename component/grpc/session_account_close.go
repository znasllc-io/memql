package memql

// session_account_close.go -- A SWITCH CLOSES THE SESSION'S OTHER STREAMS
// (account switching, Task 1.6; design record
// docs/superpowers/specs/2026-12-01-account-switching-design.md, sections 4 and
// 12).
//
// WHY STREAMS CLOSE INSTEAD OF REBINDING. A stream's subscriptions, its judged
// scope and every live collection the client holds were built for the account
// it opened in. Moving a stream to another account in place would leave all of
// that answering for the old one; closing it makes the client dial again, and
// the new stream binds the session's account from the row (the shell reloads
// behind its loading screen, record section 4).
//
// THE REGISTRY. A stream is registered under its session's bare id while it
// binds a session account (resetSessionAccountLocked) and leaves it when it
// ends or is rebound to another session (a rotation onto another session's
// token). It holds one pointer per open stream, so it is bounded by the open
// streams and holds nothing after they end. Per node: another node's streams
// are reached by the announcement (sessionaccount.changed.*, broadcast by
// component/node/routing_session_account.go), which every node's service hears
// through its own bus subscription (startSessionAccountAnnouncements).
//
// HOW A STREAM CLOSES. Through the verdict channel stream_standing.go already
// uses (standingLost), which Stream's loop turns into the RPC's end. The status
// is Aborted with the message `account_switched` (AccountSwitchedReason), and
// the same word rides the trailer `memql-close-reason`, so a client can tell it
// from an Unauthenticated end (which means "refresh your token") and from a
// network failure (which means "retry"); the browser bridge copies it onto the
// WebSocket close reason (component/server/memqlws). The request that made the
// switch rides one of these streams, so the loop first lets requests in flight
// answer, for at most accountSwitchedDrain: a stream closed under its own
// switch would lose the reply the shell is waiting for.
//
// THE BACKSTOP. An announcement can be lost (a mesh link down). A BUSY stream
// notices anyway: each time a request context is built or an event is fanned
// out, if two seconds passed since this stream last read its row, it reads it
// (checkSessionAccountLocked) and closes when the account changed. An IDLE
// stream reads nothing, because nothing is acting in the wrong account on it;
// it is caught by its next request or event. Only the account is compared: a
// session choosing the account it is already in leaves its streams standing.
// (Not built here: closing for a lost place, `account_left`, Task 4.8.)
//
// Regression tests: session_account_close_test.go, session_account_hop_test.go.

import (
	"context"
	"sync"
	"time"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"

	"github.com/znasllc-io/memql/component/events"
	memqlengine "github.com/znasllc-io/memql/component/memql"
)

const (
	// AccountSwitchedReason is the reason a stream closed because its session's
	// account changed: the status message, and the trailer's value.
	AccountSwitchedReason = "account_switched"
	// CloseReasonTrailer is the trailer key carrying the reason.
	CloseReasonTrailer = "memql-close-reason"

	// accountSwitchedDrain bounds how long a closing stream lets requests in
	// flight finish first (see the header). Inside section 12's two seconds.
	accountSwitchedDrain = 500 * time.Millisecond
)

// accountSwitchedStatus is the verdict a stream ends with.
func accountSwitchedStatus() error {
	return status.Error(codes.Aborted, AccountSwitchedReason)
}

// isAccountSwitched reports whether err is that verdict.
func isAccountSwitched(err error) bool {
	st, ok := status.FromError(err)
	return ok && st.Code() == codes.Aborted && st.Message() == AccountSwitchedReason
}

// sessionStreamRegistry holds the open streams by bare session id. The zero
// value works.
type sessionStreamRegistry struct {
	mu    sync.Mutex
	bySid map[string]map[*streamSession]struct{}
}

func (r *sessionStreamRegistry) add(sid string, s *streamSession) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.bySid == nil {
		r.bySid = map[string]map[*streamSession]struct{}{}
	}
	set := r.bySid[sid]
	if set == nil {
		set = map[*streamSession]struct{}{}
		r.bySid[sid] = set
	}
	set[s] = struct{}{}
}

func (r *sessionStreamRegistry) remove(sid string, s *streamSession) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if set := r.bySid[sid]; set != nil {
		delete(set, s)
		if len(set) == 0 {
			delete(r.bySid, sid)
		}
	}
}

func (r *sessionStreamRegistry) streams(sid string) []*streamSession {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]*streamSession, 0, len(r.bySid[sid]))
	for s := range r.bySid[sid] {
		out = append(out, s)
	}
	return out
}

// size is the number of registered streams, for tests.
func (r *sessionStreamRegistry) size() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, set := range r.bySid {
		n += len(set)
	}
	return n
}

// closeSessionStreams ends every stream of the session sid on this node.
func (sv *service) closeSessionStreams(sid string) {
	if sv == nil {
		return
	}
	for _, s := range sv.sessionStreams.streams(memqlengine.BareShortId(sid)) {
		s.endForAccountSwitch("announcement")
	}
}

// startSessionAccountAnnouncements subscribes this service to the broadcast
// until ctx ends. A node with no bus has nothing to hear, and its streams rely
// on the backstop.
func (sv *service) startSessionAccountAnnouncements(ctx context.Context) {
	if sv == nil || sv.eventBus == nil {
		return
	}
	unsubscribe := sv.eventBus.Subscribe(events.TopicSessionAccountChanged+".#", func(ev events.Event) {
		if sid, ok := memqlengine.SessionAccountChangedFrom(ev); ok {
			sv.closeSessionStreams(sid)
		}
	}, events.WithSubscriberName("grpc:session:account:changed"))
	if unsubscribe == nil {
		return
	}
	go func() {
		<-ctx.Done()
		unsubscribe()
	}()
}

// endForAccountSwitch ends the stream with the account_switched verdict. It
// never blocks: the channel holds one verdict and a stream needs only one.
func (s *streamSession) endForAccountSwitch(how string) {
	if s == nil {
		return
	}
	s.accessMu.Lock()
	s.endForAccountSwitchLocked(how)
	s.accessMu.Unlock()
}

// endForAccountSwitchLocked records the terminal verdict before queuing it, so
// handleMessage and event fan-out refuse new work even while older requests
// drain. Caller holds accessMu (the backstop already does).
func (s *streamSession) endForAccountSwitchLocked(how string) {
	s.sessionAcct.switched = true
	if s.logger != nil {
		s.logger.Info("grpc: open stream ended, its session's account changed",
			"subject", s.identity.Subject, "how", how)
	}
	select {
	case s.standingLost <- accountSwitchedStatus():
	default:
	}
}

// registerSessionStreamLocked keeps the stream's registry entry in step with
// the session it is now bound to. Caller holds accessMu. A closed stream
// registers nowhere, so a rebinding that races shutdown cannot leak an entry.
func (s *streamSession) registerSessionStreamLocked(sid string) {
	sa := &s.sessionAcct
	if sa.registered == sid {
		return
	}
	if s.service == nil {
		return
	}
	if sa.registered != "" {
		s.service.sessionStreams.remove(sa.registered, s)
		sa.registered = ""
	}
	if sid != "" && !s.sessionAcctClosed {
		s.service.sessionStreams.add(sid, s)
		sa.registered = sid
	}
}

// leaveSessionStreams unregisters the stream for good, at its end.
func (s *streamSession) leaveSessionStreams() {
	s.accessMu.Lock()
	defer s.accessMu.Unlock()
	s.sessionAcctClosed = true
	s.registerSessionStreamLocked("")
}

// drainBeforeAccountSwitch waits, bounded, for requests in flight on this
// stream to finish, so the reply to the switch that closes it is written.
func (s *streamSession) drainBeforeAccountSwitch() {
	deadline := time.Now().Add(accountSwitchedDrain)
	for time.Now().Before(deadline) {
		busy := false
		s.activeRequests.Range(func(_, _ any) bool { busy = true; return false })
		if !busy {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// finishWithVerdict is what Stream does with a verdict from standingLost: an
// account switch drains and names its reason on the trailer; any other verdict
// is returned as it is.
func (s *streamSession) finishWithVerdict(err error) error {
	if isAccountSwitched(err) {
		s.drainBeforeAccountSwitch()
		if s.stream != nil {
			s.stream.SetTrailer(metadata.Pairs(CloseReasonTrailer, AccountSwitchedReason))
		}
	}
	return err
}
