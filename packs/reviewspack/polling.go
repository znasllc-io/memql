package reviewspack

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/memql"
)

const (
	pollingConcept            = "v1:reviews:invitationPolling"
	pollingRowID              = "cluster"
	pollingActor              = "reviews-invitation-polling"
	defaultPollingMinutes     = 15
	maxPollingDurationMinutes = 24 * 60
)

// The package's minute heartbeat does only this admission check until a scan
// is due. The one durable row is shared by agent replicas and operator calls;
// neither a browser timer nor an in-memory revert job owns expiry. An expired
// or invalid override is already ineffective even before another write occurs.
type pollingState struct {
	interval                               int
	started, expires, lastStarted, version time.Time
}

func (s pollingState) active(now time.Time) bool {
	return s.interval >= 1 && s.interval < defaultPollingMinutes && !s.started.IsZero() &&
		!s.expires.IsZero() && !now.Before(s.started) && now.Before(s.expires) &&
		s.expires.After(s.started) && s.expires.Sub(s.started) <= maxPollingDurationMinutes*time.Minute
}

func (s pollingState) effectiveInterval(now time.Time) int {
	if s.active(now) {
		return s.interval
	}
	return defaultPollingMinutes
}

// The last admission's UTC minute slot, not a process start or override edit,
// anchors the cadence. Cancelling or expiring a fast interval immediately makes
// the next admission wait until 15 minutes after that slot. Work already
// admitted may finish, including its existing request/send locks.
func (s pollingState) nextEligible(now time.Time) time.Time {
	if s.lastStarted.IsZero() {
		return now
	}
	next := s.lastStarted.Add(time.Duration(s.effectiveInterval(now)) * time.Minute)
	if s.active(now) && !next.Before(s.expires) {
		next = s.lastStarted.Add(defaultPollingMinutes * time.Minute)
	}
	if next.Before(now) {
		return now
	}
	return next
}

func pollingTimestamp(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func (s pollingState) payload(now time.Time) map[string]any {
	active := s.active(now)
	interval := 0
	if active {
		interval = s.interval
	}
	return map[string]any{
		"mayManage":              true,
		"defaultIntervalMinutes": defaultPollingMinutes, "intervalMinutes": s.effectiveInterval(now),
		"overrideActive": active, "overrideIntervalMinutes": interval,
		"startedAt": pollingTimestamp(s.started), "expiresAt": pollingTimestamp(s.expires),
		"lastStartedAt": pollingTimestamp(s.lastStarted), "nextEligibleAt": pollingTimestamp(s.nextEligible(now)),
		"serverNow": pollingTimestamp(now),
	}
}

func requirePollingOperator(ctx context.Context) error {
	ac, ok := auth.AccessFromContext(ctx)
	if !ok || strings.TrimSpace(ac.UserId) == "" || !auth.IsClusterOperator(ac.Role) {
		return fmt.Errorf("reviews: only the cluster's operators control invitation polling")
	}
	return nil
}

func databasePollingCoordinator(resolve func() *sql.DB) requestCoordinator {
	return func(ctx context.Context, _ string) (requestLease, error) {
		db, err := memql.ResolveWriteGatePool(resolve, "reviews polling", "wire PluginContext.GateDB")
		if err != nil {
			return nil, err
		}
		return memql.AcquireGateHold(ctx, db, 0, "reviews/polling/cluster")
	}
}

func (p *Provider) currentPolling(ctx context.Context) (pollingState, error) {
	rows, err := p.rowsFor(memql.ContextWithFreshRead(ctx), "reviewInvitationPolling", map[string]string{})
	if err != nil {
		return pollingState{}, err
	}
	if len(rows) == 0 {
		return pollingState{}, nil
	}
	if len(rows) != 1 {
		return pollingState{}, fmt.Errorf("reviews: invitation polling lookup is ambiguous")
	}
	r := rows[0]
	s := pollingState{started: asTime(r["startedAt"]), expires: asTime(r["expiresAt"]), lastStarted: asTime(r["lastStartedAt"]), version: asTime(r["createdAt"])}
	if interval, err := intSetting(r["intervalMinutes"], 1, 14, "temporary polling is 1 to 14 whole minutes"); err == nil {
		s.interval = interval.(int)
	}
	// The engine read-merges omitted fields into an existing row. Cancellation
	// therefore records interval=0 as its durable marker; historical dates may
	// remain stored, but must not reappear as an expired override in status.
	if s.interval == 0 {
		s.started, s.expires = time.Time{}, time.Time{}
	}
	if s.version.IsZero() {
		return pollingState{}, fmt.Errorf("reviews: invitation polling has no version witness")
	}
	if raw := strings.TrimSpace(asString(r["lastStartedAt"])); raw != "" && s.lastStarted.IsZero() {
		return pollingState{}, fmt.Errorf("reviews: invitation polling has an invalid admission clock")
	}
	return s, nil
}

func (p *Provider) pollingStatus(ctx context.Context, _ map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	if err := requirePollingOperator(ctx); err != nil {
		return nil, err
	}
	s, err := p.currentPolling(auth.ContextWithSystemActor(ctx, pollingActor))
	if err != nil {
		return nil, err
	}
	return receipt("v1:reviews:pollingStatus", pollingRowID, s.payload(p.clock()))
}

// All writers use one short shared gate and a fresh version witness. The gate
// is released before the order scan so cancellation never waits for a mailbox,
// and a lost gate session cannot commit an old setting over a later cancellation.
func (p *Provider) changePolling(ctx context.Context, change func(*pollingState, time.Time) bool) (pollingState, time.Time, bool, error) {
	if p.coordinatePolling == nil {
		return pollingState{}, time.Time{}, false, fmt.Errorf("reviews: polling coordination is unavailable")
	}
	bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	hold, err := p.coordinatePolling(bounded, pollingRowID)
	if err != nil {
		return pollingState{}, time.Time{}, false, err
	}
	defer hold.Release()
	held := memql.ContextWithFreshRead(auth.ContextWithSystemActor(hold.Context(bounded), pollingActor))
	s, err := p.currentPolling(held)
	if err != nil {
		return pollingState{}, time.Time{}, false, err
	}
	now := p.clock()
	changed := change(&s, now)
	if !changed {
		return s, now, false, nil
	}
	if err := hold.Verify(held); err != nil {
		return pollingState{}, time.Time{}, false, err
	}
	write := map[string]any{"intervalMinutes": s.interval}
	for key, value := range map[string]time.Time{"startedAt": s.started, "expiresAt": s.expires, "lastStartedAt": s.lastStarted} {
		if !value.IsZero() {
			write[key] = pollingTimestamp(value)
		}
	}
	if p.writer == nil {
		return pollingState{}, time.Time{}, false, fmt.Errorf("reviews: polling persistence is unavailable")
	}
	if err := p.writer.Write(memql.ContextWithRowVersionFence(held, pollingConcept, pollingRowID, s.version), "putReviewInvitationPolling", write); err != nil {
		return pollingState{}, time.Time{}, false, err
	}
	return s, now, true, nil
}

func (p *Provider) startPollingOverride(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	if err := requirePollingOperator(ctx); err != nil {
		return nil, err
	}
	interval, err := intSetting(args["intervalMinutes"], 1, 14, "temporary polling is 1 to 14 whole minutes")
	if err != nil {
		return nil, fmt.Errorf("reviews: intervalMinutes %w", err)
	}
	duration, err := intSetting(args["durationMinutes"], 1, maxPollingDurationMinutes, "a polling override lasts 1 to 1440 whole minutes (at most 24 hours)")
	if err != nil {
		return nil, fmt.Errorf("reviews: durationMinutes %w", err)
	}
	s, now, _, err := p.changePolling(ctx, func(s *pollingState, now time.Time) bool {
		s.interval, s.started, s.expires = interval.(int), now, now.Add(time.Duration(duration.(int))*time.Minute)
		return true
	})
	if err != nil {
		return nil, err
	}
	return receipt("v1:reviews:pollingStatus", pollingRowID, s.payload(now))
}

func (p *Provider) cancelPollingOverride(ctx context.Context, _ map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	if err := requirePollingOperator(ctx); err != nil {
		return nil, err
	}
	s, now, _, err := p.changePolling(ctx, func(s *pollingState, _ time.Time) bool {
		s.interval, s.started, s.expires = 0, time.Time{}, time.Time{}
		return true
	})
	if err != nil {
		return nil, err
	}
	return receipt("v1:reviews:pollingStatus", pollingRowID, s.payload(now))
}

func (p *Provider) pollDueRequests(ctx context.Context, _ map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	if !auth.OriginFromContext(ctx).IsInternal() {
		return nil, fmt.Errorf("reviews: reviewsPollDueRequests is run by the store's automation, not by a client")
	}
	s, now, admitted, err := p.changePolling(ctx, func(s *pollingState, now time.Time) bool {
		if !s.lastStarted.IsZero() && now.Before(s.lastStarted.Add(time.Duration(s.effectiveInterval(now))*time.Minute)) {
			return false
		}
		// Cron callbacks have subsecond jitter. Persist the admission's minute
		// slot, or a callback a few milliseconds earlier than the previous one
		// would skip an entire interval (including every other one-minute tick).
		s.lastStarted = now.Truncate(time.Minute)
		return true
	})
	if err != nil {
		return nil, err
	}
	if !admitted {
		body := s.payload(now)
		body["admitted"] = false
		return receipt("v1:reviews:pollingStatus", pollingRowID, body)
	}
	// Deliberately use the original context: the short admission lock and its
	// timeout are over; existing per-request coordination owns the scan itself.
	return p.sendDueRequests(ctx, map[string]any{}, 0)
}
