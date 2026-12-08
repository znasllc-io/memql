package memql

// session_account_announce.go -- A SWITCH ANNOUNCES ITSELF (account switching,
// Task 1.6; design record docs/superpowers/specs/2026-12-01-account-switching-design.md,
// section 12).
//
// The session's account is a row in Postgres, and the switch commits there.
// What a switch cannot reach by itself is the state other nodes keep ABOUT that
// row: a stream's copy (component/grpc closes it) and this node's two-second
// HTTP memo (BoundSessionAccount). Nothing travels between nodes implicitly, so:
//
//   - accountSwitch publishes sessionaccount.changed.<sessionId> after the
//     row's transaction committed;
//   - ONE broadcast routing rule (component/node/routing_session_account.go)
//     forwards it to every node, because default-deny would otherwise keep it
//     on the node that made the switch;
//   - every node's subscriber (StartSessionAccountSubscriber, started by Init)
//     forgets its memo for that session; component/grpc's own subscriber closes
//     that session's open streams with `account_switched`.
//
// THE ANNOUNCEMENT IS AN OPTIMISATION OF LATENCY, NOT THE TRUTH. A node that
// misses it (a mesh link down while the switch happens) is caught by the
// two-second bounds: the HTTP memo expires, and a busy stream re-reads its row
// (session_account_stream.go). The payload names the session and the person
// and carries no account: each receiver reads the row itself.
//
// The subscriber requires the kind as well as the topic. The kind is minted
// only here; an authored event step cannot select it (steps.mapEventKind), so
// a DSL publish on the topic closes nothing.
//
// Regression tests: session_account_announce_test.go; the hop is
// component/grpc session_account_hop_test.go.

import (
	"context"

	"github.com/znasllc-io/memql/component/events"
)

// sessionAccountChangedPattern is what every node subscribes to. `#` so a
// future segment cannot silently stop matching.
const sessionAccountChangedPattern = events.TopicSessionAccountChanged + ".#"

// PublishSessionAccountChanged announces that sessionID (bare) now acts in
// another account, for the person userID. Called after the switch committed.
func (e *MemQLEngine) PublishSessionAccountChanged(sessionID, userID string) {
	if e == nil || e.eventBus == nil {
		return
	}
	sessionID, userID = BareShortId(sessionID), BareShortId(userID)
	e.eventBus.Publish(events.NewEvent(
		events.TopicSessionAccountChangedFor(sessionID),
		events.KindSessionAccountChanged,
		map[string]any{"sessionId": sessionID, "userId": userID},
	))
}

// SessionAccountChangedFrom is the session an announcement names, and whether
// ev is one: the kind AND the topic must agree, and the payload must name a
// session. component/grpc reads announcements through it.
func SessionAccountChangedFrom(ev events.Event) (sessionID string, ok bool) {
	if ev.Kind != events.KindSessionAccountChanged {
		return "", false
	}
	sid, _ := ev.Payload["sessionId"].(string)
	sid = BareShortId(sid)
	return sid, sid != ""
}

// StartSessionAccountSubscriber drops this node's memo of a session's account
// when an announcement arrives, local or bridged from a peer. Scoped to ctx.
func (e *MemQLEngine) StartSessionAccountSubscriber(ctx context.Context) {
	if e == nil || e.eventBus == nil {
		return
	}
	unsubscribe := e.eventBus.Subscribe(sessionAccountChangedPattern, func(ev events.Event) {
		if sid, ok := SessionAccountChangedFrom(ev); ok {
			e.ForgetSessionAccount(sid)
		}
	}, events.WithSubscriberName("session:account:changed"))
	if unsubscribe == nil {
		return
	}
	go func() {
		<-ctx.Done()
		unsubscribe()
	}()
}
