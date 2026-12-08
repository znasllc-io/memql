package memql

// A switch announces itself (account switching, Task 1.6;
// session_account_announce.go). The announcement's wire (routing rule, bridge,
// stream close) is component/node and component/grpc session_account_hop_test.go.

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/events"
)

func collectAnnouncements(bus *events.Bus) (get func() []events.Event) {
	var mu sync.Mutex
	var got []events.Event
	bus.Subscribe(sessionAccountChangedPattern, func(ev events.Event) {
		mu.Lock()
		got = append(got, ev)
		mu.Unlock()
	})
	return func() []events.Event { mu.Lock(); defer mu.Unlock(); return append([]events.Event(nil), got...) }
}

// accountSwitch publishes one announcement naming the session and the person,
// after the row committed, and a refused switch publishes none.
func TestASwitchAnnouncesItselfAfterTheRowCommits(t *testing.T) {
	e := sessionAccountCast(t)
	bus := events.NewBus()
	t.Cleanup(bus.Close)
	e.SetEventBus(bus)
	announced := collectAnnouncements(bus)

	ctx := signedIn(t, e, "primary-owner", auth.RoleOwner, "sid-ann", nil)
	_, err := callAccountBuiltin(e, ctx, `accountSwitch(accountId: "nobody-has-this")`)
	require.Error(t, err)
	time.Sleep(100 * time.Millisecond)
	require.Empty(t, announced(), "a refused switch announced itself")

	_, err = callAccountBuiltin(e, ctx, `accountSwitch(accountId: "client")`)
	require.NoError(t, err)
	require.Eventually(t, func() bool { return len(announced()) == 1 }, 2*time.Second, 10*time.Millisecond)
	ev := announced()[0]
	require.Equal(t, events.KindSessionAccountChanged, ev.Kind)
	require.Equal(t, events.TopicSessionAccountChangedFor("sid-ann"), ev.Topic)
	sid, ok := SessionAccountChangedFrom(ev)
	require.True(t, ok)
	require.Equal(t, "sid-ann", sid)
	require.Equal(t, "primary-owner", ev.Payload["userId"])
	require.Equal(t, "client", storedSessionAccount(t, e, "sid-ann").AccountID, "the row is committed before the announcement")
}

// Only the real kind is an announcement, and a heard one drops this node's
// memo so the next HTTP request reads the row (no database needed).
func TestAnAnnouncementDropsTheNodesMemoOfTheSession(t *testing.T) {
	e := &MemQLEngine{}
	bus := events.NewBus()
	t.Cleanup(bus.Close)
	e.SetEventBus(bus)
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	e.StartSessionAccountSubscriber(ctx)

	seed := func() {
		e.boundSessions.mu.Lock()
		e.boundSessions.entries = map[string]boundSessionEntry{
			"s1": {userID: "u", value: auth.SessionAccount{Account: "a"}, expires: time.Now().Add(time.Minute)},
			"s2": {userID: "u", value: auth.SessionAccount{Account: "a"}, expires: time.Now().Add(time.Minute)},
		}
		e.boundSessions.mu.Unlock()
	}
	has := func(sid string) bool {
		e.boundSessions.mu.Lock()
		defer e.boundSessions.mu.Unlock()
		_, ok := e.boundSessions.entries[sid]
		return ok
	}
	seed()
	bus.Publish(events.NewEvent(events.TopicSessionAccountChangedFor("s1"), events.KindMessage, map[string]any{"sessionId": "s1"}))
	time.Sleep(100 * time.Millisecond)
	require.True(t, has("s1"), "an event of the wrong kind dropped a memo")

	e.PublishSessionAccountChanged("s1", "u")
	require.Eventually(t, func() bool { return !has("s1") }, 2*time.Second, 10*time.Millisecond)
	require.True(t, has("s2"), "another session's memo was dropped")
}
