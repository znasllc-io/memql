package memql

// front_door_account.go -- WHICH ACCOUNT'S FRONT DOOR SERVED THIS REQUEST
// (account switching, Task 1.5; design record
// docs/superpowers/specs/2026-12-01-account-switching-design.md, section 2).
//
// The edge stamps the bare account whose app.<reservedName> door a request came
// through (frontdoor.DoorAccountHeader). A native client can also reach the bff
// directly through api.<reservedName>, which has no edge stamp. Both paths need
// the same answer: resolve the request's actual host against a LIVE door row,
// and when a header is present require it to name the SAME account. A live door
// somewhere else in the cluster proves nothing about this request's host.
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
// Regression tests: session_account_binding_test.go, plus the stream and HTTP
// binding tests that prove host/header agreement.

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/frontdoor"
)

// liveDoorTTL is how long a read of the live set is believed. Identity's
// doorCacheTTL is the same number for the same reason.
const liveDoorTTL = time.Minute

// liveDoorSet is the engine's memo of live doors: reserved name -> account for
// host resolution, and account -> present for the original live-door question.
// The zero value reads through the engine and the wall clock; a test sets read
// and now.
type liveDoorSet struct {
	// refreshMu serializes refreshes so a burst of streams opening on a cold
	// node costs one read, not one each.
	refreshMu sync.Mutex

	mu       sync.RWMutex
	doors    map[string]string
	accounts map[string]bool
	loaded   time.Time

	read func(ctx context.Context) (map[string]string, error)
	now  func() time.Time
}

func (d *liveDoorSet) clock() time.Time {
	if d.now != nil {
		return d.now()
	}
	return time.Now()
}

// liveDoorMaps returns the last good maps, refreshing the whole set when due.
// Maps replaced on refresh are immutable afterwards, so callers may read them
// after the lock is released.
func (e *MemQLEngine) liveDoorMaps(ctx context.Context) (map[string]string, map[string]bool) {
	d := &e.liveDoors
	d.mu.RLock()
	fresh := d.clock().Sub(d.loaded) < liveDoorTTL && !d.loaded.IsZero()
	d.mu.RUnlock()
	if !fresh {
		d.refreshMu.Lock()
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
				accounts := make(map[string]bool, len(set))
				for _, account := range set {
					accounts[account] = true
				}
				d.mu.Lock()
				d.doors, d.accounts, d.loaded = set, accounts, d.clock()
				d.mu.Unlock()
			}
			// err != nil: keep the last good set, leave `loaded` alone.
		}
		d.refreshMu.Unlock()
	}
	d.mu.RLock()
	defer d.mu.RUnlock()
	return d.doors, d.accounts
}

// LiveDoorAccount reports whether a live account front door names account (a
// bare id; the canonical spelling is accepted). An empty account is never a
// door.
func (e *MemQLEngine) LiveDoorAccount(ctx context.Context, account string) bool {
	account = BareShortId(strings.TrimSpace(account))
	if e == nil || account == "" {
		return false
	}
	_, accounts := e.liveDoorMaps(ctx)
	return accounts[account]
}

// DoorAccountForHost resolves app.<reservedName> (the edge) or
// api.<reservedName> (the bff directly) to the account of a live door. No other
// label and no unrecognized host answers an account. Callers that also hold an
// edge stamp must compare it with this answer, not merely check that the
// stamped account has a door somewhere.
func (e *MemQLEngine) DoorAccountForHost(ctx context.Context, host string) string {
	if e == nil {
		return ""
	}
	for _, role := range []frontdoor.AccountRole{frontdoor.AccountRoleAPI, frontdoor.AccountRoleApp} {
		reserved, ok := frontdoor.AccountReservedNameFromHost(host, role)
		if !ok {
			continue
		}
		doors, _ := e.liveDoorMaps(ctx)
		return doors[reserved]
	}
	return ""
}

// readLiveDoorAccounts reads every live door's reserved name and account as the
// cluster itself: accountFrontDoorsOpen is cluster-owner gated, and a person's
// stream must not need that to resolve its host. The context is detached from
// the caller's actor and cancellation-bound only by it.
func (e *MemQLEngine) readLiveDoorAccounts(ctx context.Context) (map[string]string, error) {
	res, err := e.Execute(auth.ContextWithInternalOrigin(systemActorContext(ctx)), "query accountFrontDoorsOpen()")
	if err != nil {
		return nil, err
	}
	out := map[string]string{}
	for _, row := range MaterializeRows(res) {
		if status, _ := row["status"].(string); status != "live" {
			continue
		}
		reserved, _ := row["reservedName"].(string)
		account := BareShortId(stringFromAny(row["accountId"]))
		if reserved != "" && account != "" {
			out[reserved] = account
		}
	}
	return out, nil
}
