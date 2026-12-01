package calls

import (
	"context"
	"encoding/hex"
	"sync"
	"time"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
)

// Each outstanding read watches one authenticated resource state. The store
// wakes all local readers after a successful commit. A bounded wait also picks
// up writes on other replicas and repairs notifications missed on reconnect.
type resourceChanges struct {
	mu      sync.Mutex
	waiting map[string]*resourceWaiters
}

type resourceWaiters struct {
	done  chan struct{}
	count int
}

func (c *resourceChanges) subscribe(id string) (<-chan struct{}, func()) {
	c.mu.Lock()
	if c.waiting == nil {
		c.waiting = make(map[string]*resourceWaiters)
	}
	w := c.waiting[id]
	if w == nil {
		w = &resourceWaiters{done: make(chan struct{})}
		c.waiting[id] = w
	}
	w.count++
	c.mu.Unlock()
	return w.done, func() {
		c.mu.Lock()
		defer c.mu.Unlock()
		w.count--
		if w.count == 0 && c.waiting[id] == w {
			delete(c.waiting, id)
		}
	}
}

func (c *resourceChanges) notify(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if w := c.waiting[id]; w != nil {
		delete(c.waiting, id)
		close(w.done)
	}
}

func resourceLibraryCursor(d *resourceRow) string {
	return callrules.HistoryDigest(nil, "resource-library", d.ID, versionStamp(d.Version))
}

func (s *Service) WatchResources(ctx context.Context, sess callrules.Session, after string) (callrules.ResourceWatchResult, error) {
	var empty callrules.ResourceWatchResult
	if len(after) != 64 {
		return empty, callrules.ErrInvalid
	}
	if _, err := hex.DecodeString(after); err != nil {
		return empty, callrules.ErrInvalid
	}
	h, err := s.authenticatedKey(memql.ContextWithFreshRead(ctx), sess)
	if err != nil {
		return empty, err
	}
	id := resourceStateID(h.site.SiteID, h.row.KeyID)
	changed, unsubscribe := s.store.resourceChanges.subscribe(id)
	defer unsubscribe()
	read := func() (callrules.ResourceWatchResult, error) {
		d, err := s.store.resourceState(memql.ContextWithFreshRead(ctx), h.site.OwnerUserID, h.site.AccountID, h.site.SiteID, h.row.KeyID)
		if err != nil {
			return empty, err
		}
		return callrules.ResourceWatchResult{LibraryCursor: resourceLibraryCursor(d)}, nil
	}
	// Subscribe before the first read so a commit cannot fall in a gap.
	current, err := read()
	if err != nil || current.LibraryCursor != after {
		return current, err
	}
	timer := time.NewTimer(8 * time.Second)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return empty, ctx.Err()
	case <-changed:
	case <-timer.C:
	}
	// No database connection or write gate is held while waiting.
	if _, err := s.authenticatedKey(memql.ContextWithFreshRead(ctx), sess); err != nil {
		return empty, err
	}
	return read()
}
