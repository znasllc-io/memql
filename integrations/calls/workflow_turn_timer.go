package calls

import (
	"context"
	"reflect"
	"sync"
	"time"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
)

func validWorkflowGuardedAction(r callrules.WorkflowRequest) bool {
	return callrules.ValidWorkflowID(r.RunID) && r.ExpectedEpoch > 0 && r.ExpectedRevision > 0 && callrules.ValidWorkflowID(r.IdempotencyKey) && reflect.DeepEqual(r, callrules.WorkflowRequest{Action: r.Action, RunID: r.RunID, ExpectedEpoch: r.ExpectedEpoch, ExpectedRevision: r.ExpectedRevision, IdempotencyKey: r.IdempotencyKey})
}
func workflowTurnDeadline(r *callrules.WorkflowRun) time.Time {
	return r.AnchorAt.Add(time.Duration(r.DurationSeconds-r.ElapsedSeconds) * time.Second)
}
func (m *workflowMuteIntent) waitingForTimer() bool { return !m.TimerDue.IsZero() && !m.TimerClaimed }

// The persisted deadline is bound to the exact pinned visit. A mismatched
// deadline must never become an authority to deliver a media command.
func workflowValidMuteTiming(r *callrules.WorkflowRun, m *workflowMuteIntent) bool {
	if m.TimerDue.IsZero() {
		return m.Request.Action == "end_turn_mute" && !m.TimerClaimed && r.TurnTimerEndsAt == nil
	}
	node, ok := callrules.WorkflowNodeByID(r.Definition, r.NodeID)
	if !ok || m.Request.Action != "arm_turn_timer" || !validWorkflowGuardedAction(m.Request) || node.OnTimeout != "end_turn_mute" || r.Parallel != nil || r.DurationSeconds <= 0 || !m.TimerDue.Equal(workflowTurnDeadline(r)) || !m.ExpiresAt.Equal(m.TimerDue.Add(time.Minute)) || !m.DispatchUntil.After(m.TimerDue) {
		return false
	}
	if m.TimerClaimed {
		return r.TurnTimerEndsAt == nil
	}
	return !m.Done && m.Next == 0 && r.TurnTimerEndsAt != nil && r.TurnTimerEndsAt.Equal(m.TimerDue)
}

type workflowWakeup struct {
	key   string
	timer *time.Timer
}
type workflowTurnTimers struct {
	mu      sync.Mutex
	entries map[string]*workflowWakeup
}

func (t *workflowTurnTimers) cancel(id string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if prior := t.entries[id]; prior != nil {
		prior.timer.Stop()
		delete(t.entries, id)
	}
}

// Exact in-process wakeups are only hints. Every dispatcher claims the durable
// intent under native gates, and every active replica may rediscover a timer.
func (s *Service) scheduleWorkflowTurn(owner, siteAccount string, v *workflowState) {
	t := s.store.turnTimers
	id, key, due := v.ID, workflowDigest(v.Mute.Request), v.Mute.TimerDue
	t.mu.Lock()
	defer t.mu.Unlock()
	if prior := t.entries[id]; prior != nil {
		if prior.key == key {
			return
		}
		prior.timer.Stop()
	}
	if t.entries == nil {
		t.entries = make(map[string]*workflowWakeup)
	}
	entry := &workflowWakeup{key: key}
	t.entries[id] = entry
	entry.timer = time.AfterFunc(due.Sub(s.now()), func() {
		t.mu.Lock()
		if t.entries[id] != entry {
			t.mu.Unlock()
			return
		}
		delete(t.entries, id)
		t.mu.Unlock()
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		_ = s.workflowReconcileMute(ctx, owner, siteAccount, id)
	})
}

func (s *Service) fireWorkflowTurnTimer(ctx context.Context, owner, siteAccount string, hint *workflowState) error {
	room, err := s.store.roomByID(memql.ContextWithFreshRead(ctx), owner, siteAccount, hint.Run.RoomID)
	if err != nil {
		return err
	}
	if room == nil {
		return s.workflowMuteMissingRoom(ctx, owner, siteAccount, hint)
	}
	// Replacing a microphone, republishing under a different participant SID, or
	// losing the next step's required media must never redirect a timed effect.
	people, inventoryErr := s.workflowMuteInventory(ctx, *room)
	release, err := s.gates(ctx, workflowMuteGates(room.ID, hint.Mute)...)
	if err != nil {
		return err
	}
	defer release()
	fresh := memql.ContextWithFreshRead(ctx)
	v, err := s.store.workflowState(fresh, owner, siteAccount, hint.ID)
	if err != nil || v == nil || v.Mute == nil || !v.Mute.waitingForTimer() || workflowDigest(v.Mute.Request) != workflowDigest(hint.Mute.Request) {
		return err
	}
	room, err = s.store.roomByID(fresh, owner, siteAccount, v.Run.RoomID)
	if err != nil {
		return err
	}
	m := v.Mute
	now := s.now()
	if now.Before(m.TimerDue) {
		s.scheduleWorkflowTurn(owner, siteAccount, v)
		return nil
	}
	reject := func(reason string) error {
		workflowMuteFinish(v, "cancelled", reason)
		v.Run.Revision++
		return s.store.saveWorkflow(fresh, owner, siteAccount, v, now)
	}
	if room == nil || !now.Before(m.ExpiresAt.Add(-10*time.Second)) {
		return reject("workflow_turn_timer_elapsed")
	}
	site := callrules.SiteRef{SiteID: v.SiteID, OwnerUserID: owner, AccountID: siteAccount}
	if err := s.workflowMuteAuthority(fresh, site, *room, v); err != nil {
		return reject("workflow_authority_changed")
	}
	if inventoryErr != nil {
		return reject("workflow_media_unavailable")
	}
	if pinned, _ := workflowPinnedMicrophones(m, people); !pinned {
		return reject("workflow_microphones_changed")
	}
	for _, node := range []string{v.Run.NodeID, m.TargetNodeID} {
		blockers, err := s.workflowRequirementsObserved(fresh, site, *room, *v.Run, node, people, true)
		if err != nil {
			return err
		}
		if len(blockers) > 0 {
			return reject("workflow_requirements_unavailable")
		}
	}
	m.TimerClaimed = true
	m.DispatchUntil = minTime(now.Add(20*time.Second), m.ExpiresAt.Add(-time.Second))
	v.Run.TurnTimerEndsAt = nil
	workflowMuteStatus(v, "pending", "")
	if err = s.store.saveWorkflow(fresh, owner, siteAccount, v, now); err != nil {
		return err
	}
	// Only the successful durable claimant may deliver provider commands.
	release()
	s.workflowDispatchMute(ctx, owner, siteAccount, v.ID, workflowDigest(m.Request))
	return s.workflowReconcileMute(ctx, owner, siteAccount, v.ID)
}
