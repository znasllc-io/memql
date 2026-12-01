package node

import (
	"testing"

	"github.com/znasllc-io/memql/component/events"
)

// The announcement must cross the mesh to every node type. It fails with the
// rule removed (default-deny), and with the topic moved under "session." (the
// block rule).
func TestSessionAccountAnnouncementBroadcasts(t *testing.T) {
	topic := events.TopicSessionAccountChangedFor("sess-1")
	forward, broadcast, target := ForwardDecisionFor(topic)
	if !forward || !broadcast || target != "" {
		t.Fatalf("%q: forward=%v broadcast=%v target=%q; a switch made through one replica would close nothing on the others", topic, forward, broadcast, target)
	}
	if f, _, _ := ForwardDecisionFor("session.account.changed.sess-1"); f {
		t.Fatal("the block rule on session.# no longer blocks; the topic choice rationale in routing_session_account.go is stale")
	}
}
