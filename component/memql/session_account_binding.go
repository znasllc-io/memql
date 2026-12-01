package memql

// session_account_binding.go -- THE SESSION'S ACCOUNT, AS A REQUEST SERVED FOR
// A PERSON ASKS FOR IT (account switching, Task 1.5; design record
// docs/superpowers/specs/2026-12-01-account-switching-design.md, sections 6 and
// 12).
//
// SessionAccountFor rebuilds the person's account list on every call, which is
// right at stream open and at a token rotation and too heavy for every HTTP
// request a signed-in page makes (a Library page of thumbnails is dozens). The
// HTTP routes therefore ask BoundSessionAccount, which keeps an answer on this
// node for two seconds.
//
// WHY TWO SECONDS. Section 12 of the record promises that a switch made
// through one replica is acting everywhere within two seconds. The cross-node
// announcement (Task 1.6) drops an entry at once (ForgetSessionAccount); this
// bound is what keeps the promise when an announcement is lost, and it is the
// same bound a stream's judged memo uses. THE TRUTH STAYS IN POSTGRES: the
// cache holds no fact the table does not, it only spares a read, and nothing
// else in the engine reads it. A failed read is never cached, so an error is
// retried by the next request instead of being kept for two seconds.
//
// BOUNDED. An entry is a few dozen bytes, but sessions are many and a node
// lives for weeks, so the map is swept of expired entries when it grows past
// boundSessionSweepAt, and if it is still past boundSessionHardCap after that
// the oldest are dropped. Dropping an entry only costs a read.
//
// Regression tests: session_account_binding_test.go.

import (
	"context"
	"sync"
	"time"

	"github.com/znasllc-io/memql/component/auth"
)

const (
	// boundSessionTTL is section 12's window.
	boundSessionTTL = 2 * time.Second
	// boundSessionSweepAt is the size at which expired entries are removed.
	boundSessionSweepAt = 1024
	// boundSessionHardCap is the size past which the oldest entries go even if
	// unexpired, so a flood of distinct sessions cannot grow the map for ever.
	boundSessionHardCap = 8192
)

type boundSessionEntry struct {
	userID  string
	door    string
	value   auth.SessionAccount
	expires time.Time
}

// boundSessionCache is the per-node memo. The zero value works.
type boundSessionCache struct {
	mu      sync.Mutex
	entries map[string]boundSessionEntry
	now     func() time.Time // a test's clock; nil is the wall clock
}

func (c *boundSessionCache) clock() time.Time {
	if c.now != nil {
		return c.now()
	}
	return time.Now()
}

// sweepLocked removes expired entries, then the soonest-to-expire ones past the
// hard cap. Caller holds c.mu.
func (c *boundSessionCache) sweepLocked(now time.Time) {
	for k, v := range c.entries {
		if !now.Before(v.expires) {
			delete(c.entries, k)
		}
	}
	for len(c.entries) > boundSessionHardCap {
		var oldestKey string
		var oldest time.Time
		for k, v := range c.entries {
			if oldestKey == "" || v.expires.Before(oldest) {
				oldestKey, oldest = k, v.expires
			}
		}
		delete(c.entries, oldestKey)
	}
}

// BoundSessionAccount answers the account the session sessionID acts in for
// userID, from this node's two-second memo or else from SessionAccountFor. An
// entry answers only for the person and door it was read for: a caller naming
// another person is never served an answer read for the first (SessionAccountFor
// then refuses the mismatch itself), and a different door is a different
// question.
func (e *MemQLEngine) BoundSessionAccount(ctx context.Context, sessionID, userID, door string) (auth.SessionAccount, error) {
	if e == nil {
		return auth.SessionAccount{}, errSessionAccountUnavailable
	}
	sessionID = BareShortId(sessionID)
	userID = BareShortId(userID)
	door = BareShortId(door)
	c := &e.boundSessions
	now := c.clock()
	c.mu.Lock()
	if ent, ok := c.entries[sessionID]; ok && now.Before(ent.expires) && ent.userID == userID && ent.door == door {
		c.mu.Unlock()
		return ent.value, nil
	}
	c.mu.Unlock()

	got, err := e.SessionAccountFor(ctx, sessionID, userID, door)
	if err != nil {
		return auth.SessionAccount{}, err
	}
	c.mu.Lock()
	if c.entries == nil {
		c.entries = map[string]boundSessionEntry{}
	}
	if len(c.entries) >= boundSessionSweepAt {
		c.sweepLocked(now)
	}
	c.entries[sessionID] = boundSessionEntry{userID: userID, door: door, value: got, expires: now.Add(boundSessionTTL)}
	c.mu.Unlock()
	return got, nil
}

// ForgetSessionAccount drops one session's entry so the next request reads the
// row. A switch calls it on the node that made it, and Task 1.6's announcement
// calls it on every other node.
func (e *MemQLEngine) ForgetSessionAccount(sessionID string) {
	c := &e.boundSessions
	c.mu.Lock()
	delete(c.entries, BareShortId(sessionID))
	c.mu.Unlock()
}
