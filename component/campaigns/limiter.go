package campaigns

import (
	"sync"
	"time"
)

// limiter.go -- OUR rate limit. The provider's is a separate mechanism
// (integrations/email/senderror.go classifies the 429; worker.go parks the
// job until its Retry-After passes), and the issue is explicit that both
// are needed.
//
// # Why both, when either alone looks sufficient
//
// Reacting to 429s alone means DISCOVERING the limit by exceeding it, on
// every send, forever. Each discovery costs a refused request, and a
// refused request is not free: some providers count it against the same
// quota, and a send loop that treats "refused" as "retry now" turns one
// throttle into a storm the recipient eventually sees as duplicates.
//
// Pacing alone means never adapting: the provider's limit varies by
// mailbox, tenant and time of day, and a fixed local rate is either too
// slow (most of the time) or still too fast (exactly when it matters).
//
// So: pace to stay under the expected limit, and obey the provider when
// the expectation is wrong.
//
// # Why a token bucket and not a sleep between sends
//
// A bucket allows a burst up to its capacity after an idle period, which
// is what makes a small campaign go out promptly instead of being drip-fed
// at the steady-state rate. It is also what a provider's own limiter
// looks like, so pacing against the same shape is more accurate than
// pacing against a smooth one.
//
// # Scope: per process, and one process drains
//
// The bucket is not a distributed counter: every replica has its own, and a
// shared one would put a database write on the hot path of every message.
// What makes the configured rate the CLUSTER's rate for the drain is that one
// replica drains at a time, the holder of the drain lease (drain_lease.go).
// Before the lease every replica drained with its own bucket, and successive
// batches of one campaign could come from different replicas with full
// buckets: the send claim admits one replica per batch, not one bucket per
// campaign, so N replicas could emit up to N times the configured rate.
//
// Two things still add to the holder's rate, stated rather than hidden: a
// single send made through a builtin draws on the bucket of the node the call
// reached, and a node that takes the lease over may start with a full bucket,
// one minute's allowance. The provider's own 429 handling covers both.

// rateLimiter is a token bucket refilled continuously at ratePerMinute.
type rateLimiter struct {
	mu       sync.Mutex
	capacity float64
	tokens   float64
	perSec   float64
	last     time.Time
	now      func() time.Time // test seam
}

// newRateLimiter builds a bucket at the given rate. Capacity is one
// minute's worth, so an idle worker may send a minute's allowance at once
// and then settles to the steady rate.
func newRateLimiter(ratePerMinute int, now func() time.Time) *rateLimiter {
	if ratePerMinute <= 0 {
		ratePerMinute = 1
	}
	if now == nil {
		now = time.Now
	}
	capacity := float64(ratePerMinute)
	return &rateLimiter{
		capacity: capacity,
		tokens:   capacity,
		perSec:   capacity / 60,
		last:     now(),
		now:      now,
	}
}

// Allow consumes one token, reporting whether the send may proceed.
// Non-blocking: the caller ends its batch rather than sleeping, so the
// cross-replica claim is released promptly and a stalled batch cannot
// hold a campaign hostage for the length of its lease.
func (l *rateLimiter) Allow() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if elapsed := now.Sub(l.last); elapsed > 0 {
		l.tokens += elapsed.Seconds() * l.perSec
		if l.tokens > l.capacity {
			l.tokens = l.capacity
		}
		l.last = now
	}
	if l.tokens < 1 {
		return false
	}
	l.tokens--
	return true
}

// SetRate changes the steady-state rate, keeping whatever tokens are
// already in the bucket (clamped to the new capacity).
//
// Exists for the warming ramp (memql#3462), which is the only thing that
// moves this at runtime. Tokens are KEPT rather than reset because a ramp
// step is a change of pace, not a fresh start: refilling the bucket on
// every advance would hand out a free burst each time the ramp moved, and
// draining it would stall a send for a minute every time the evidence said
// things were going well.
func (l *rateLimiter) SetRate(ratePerMinute int) {
	if ratePerMinute <= 0 {
		ratePerMinute = 1
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	l.capacity = float64(ratePerMinute)
	l.perSec = l.capacity / 60
	if l.tokens > l.capacity {
		l.tokens = l.capacity
	}
}

// Rate reports the current steady-state rate per minute.
func (l *rateLimiter) Rate() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return int(l.capacity)
}
