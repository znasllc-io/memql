package memql

// front_door_account.go -- IS THIS ACCOUNT'S FRONT DOOR LIVE (account
// switching, Task 1.5; design record
// docs/superpowers/specs/2026-12-01-account-switching-design.md, section 2).
//
// The edge stamps the bare id of the account whose front door a request came
// through (frontdoor.DoorAccountHeader), and a session starts in that account
// when its person is in it. The bff and the stream cannot take the header on
// trust: anything that reaches the bff's own API host can write it. So a header
// counts only when a live v1:platform:accountFrontDoor row names that account,
// which is the fact the edge itself resolved the host from.
//
// THE RULE IS IDENTITY'S, copied on purpose (component/identity/frontdoor.go,
// DoorResolver): the whole live set is read, as a system actor, at most once a
// minute, because a per-account read would be a database read an
// unauthenticated caller can drive by choosing a header. A refresh that fails
// keeps the last good set and does NOT extend its lifetime: clearing it would
// make every session ignore its door for as long as the database is down, and
// marking it fresh would hide a permanent failure behind a set that never
// changes again. A failed refresh is retried by the next caller.
//
// What is lost to a stale answer is bounded and harmless: a door that went live
// less than a minute ago is ignored (the session falls to the defaults of
// section 2), and one that stopped being live less than a minute ago is still
// believed, which can only start a session in an account its person is in
// (SessionAccountFor checks membership). Nothing is narrowed by this in Push 1.
//
// Regression tests: front_door_account_test.go.

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/znasllc-io/memql/component/auth"
)

// liveDoorTTL is how long a read of the live set is believed. Identity's
// doorCacheTTL is the same number for the same reason.
const liveDoorTTL = time.Minute

// liveDoorSet is the engine's memo of which accounts have a live door. The
// zero value reads through the engine and the wall clock; a test sets read and
// now.
type liveDoorSet struct {
	// refreshMu serializes refreshes so a burst of streams opening on a cold
	// node costs one read, not one each.
	refreshMu sync.Mutex

	mu       sync.RWMutex
	accounts map[string]bool
	loaded   time.Time

	read func(ctx context.Context) (map[string]bool, error)
	now  func() time.Time
}

func (d *liveDoorSet) clock() time.Time {
	if d.now != nil {
		return d.now()
	}
	return time.Now()
}

// LiveDoorAccount reports whether a live account front door names account (a
// bare id; the canonical spelling is accepted). An empty account is never a
// door.
func (e *MemQLEngine) LiveDoorAccount(ctx context.Context, account string) bool {
	account = BareShortId(strings.TrimSpace(account))
	if e == nil || account == "" {
		return false
	}
	d := &e.liveDoors
	d.mu.RLock()
	fresh := d.clock().Sub(d.loaded) < liveDoorTTL && !d.loaded.IsZero()
	live := d.accounts[account]
	d.mu.RUnlock()
	if fresh {
		return live
	}

	d.refreshMu.Lock()
	defer d.refreshMu.Unlock()
	// Another caller may have refreshed while this one waited.
	d.mu.RLock()
	fresh = !d.loaded.IsZero() && d.clock().Sub(d.loaded) < liveDoorTTL
	d.mu.RUnlock()
	if !fresh {
		read := d.read
		if read == nil {
			read = e.readLiveDoorAccounts
		}
		set, err := read(ctx)
		if err == nil {
			d.mu.Lock()
			d.accounts = set
			d.loaded = d.clock()
			d.mu.Unlock()
		}
		// err != nil: keep the last good set, leave `loaded` alone (above).
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.accounts[account]
}

// readLiveDoorAccounts reads every live door's account as the cluster itself:
// accountFrontDoorsOpen is cluster-owner gated, and a person's stream must not
// need that to learn whether a door is live. The context is detached from the
// caller's actor and cancellation-bound only by it.
func (e *MemQLEngine) readLiveDoorAccounts(ctx context.Context) (map[string]bool, error) {
	res, err := e.Execute(auth.ContextWithInternalOrigin(systemActorContext(ctx)), "query accountFrontDoorsOpen()")
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, row := range MaterializeRows(res) {
		if status, _ := row["status"].(string); status != "live" {
			continue
		}
		if id, _ := row["accountId"].(string); id != "" {
			out[BareShortId(id)] = true
		}
	}
	return out, nil
}
