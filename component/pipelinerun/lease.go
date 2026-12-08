package pipelinerun

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/id"
	"github.com/znasllc-io/memql/core/logger"
)

// lease.go -- which replica drives a run (plan decision 10, design record
// D11).
//
// A run is driven by exactly one agent replica, and the run ROW says which:
// driverNodeId is the replica's MEMQL_NODE_ID and driverHeartbeatAt is when it
// last said it was still there. Nothing else decides it -- not an event, not
// memory -- because the replica that opened a run, the replicas that hear its
// events and the replica that recovers it are different processes.
//
// THE FOUR AUTHORITIES, from strongest to cheapest:
//
//   - A row-version fence in the mutation transaction: claims and receipts
//     compare their witness on the same connection that writes. Losing the
//     separate coordination session cannot let an old writer commit.
//   - The gate plus a fresh read (underLease): the claim, the heartbeat and
//     every write to the run row are a read-modify-write under RunGateKey, so
//     a claim and a renewal, or two claims, can never both decide from one
//     stale row. Each is ONE short section -- a fresh read and a write, one
//     gate, nothing nested, no call to GitHub or the runner inside -- because
//     the production gate holds a connection of a small direct pool and gives
//     up acquiring after five seconds (githubconnect.WithGate, driverGate).
//     Every journal write takes this gate too, serialized before acquisition
//     on this replica. The claim token changes even for the same node name.
//   - A fresh read with no gate (stillHolds): before an external call. It
//     refuses if ownership cannot be proved, but is not destination fencing;
//     external effects need their own idempotency/reconciliation contract.
//   - Memory (lease.isLost): once any of the above has seen another holder,
//     nothing of this drive writes again.
//
// A LOST LEASE STOPS EVERY WRITE AND CANCELS NOTHING. The replica that took
// the run over re-sends each step whose attempt in flight has no recorded end
// with the SAME attempt, which the runner re-attaches by (run, step key,
// attempt), and continues a step between two attempts at the next one, from
// its row (resume); cancelling what is in flight here would kill the work it
// is re-attaching to.

const (
	// leaseRenewEvery is how often a driver renews its lease.
	leaseRenewEvery = 30 * time.Second
	// leaseStaleAfter is how old a lease must be before another replica may
	// take the run over: four missed renewals.
	leaseStaleAfter = 120 * time.Second
	// unclaimedAfter is how long a queued run waits for its created event to
	// be claimed before recovery claims it instead.
	unclaimedAfter = 20 * time.Second
)

// errLeaseLost is a write refused because another replica holds the run now,
// or the run has ended under somebody else's hand.
var errLeaseLost = errors.New("pipelines: this replica no longer holds the run's lease")

// errRunFinished is a write refused because the run has ended under THIS
// replica's own hand: the heartbeat that ticks once more after the conclusion
// has nothing to renew, and nothing was lost.
var errRunFinished = errors.New("pipelines: the run has concluded")

// driveStopped reports an error that is the drive's own end rather than a
// failure to report: the lease lost, or the run concluded.
func driveStopped(err error) bool {
	return errors.Is(err, errLeaseLost) || errors.Is(err, errRunFinished)
}

// driveRegistry is the runs this node drives now. A run is reserved here
// BEFORE it is claimed, so two of this node's own events for one run can
// never start two drives of it, and released only when its drive returns.
type driveRegistry struct {
	mu     sync.Mutex
	active map[string]*lease
	// started counts the drives this node has started and not finished,
	// claimed or not (spawnDrive).
	started sync.WaitGroup
	// aborts are the runs whose drive on this node stopped short, and when
	// recovery may take each up again (recover.go).
	aborts map[string]abortRecord

	// gateMu admits ONE of this node's drives to a gate at a time
	// (driverGate).
	gateMu sync.Mutex
}

// driverGate runs fn under key's gate, for one of this node's drives at a
// time.
//
// The production gate holds a connection of the DIRECT database pool for its
// whole section -- a pool of four, one or two of which an agent's cron
// leaders already hold, whose waiters give up after five seconds -- so a node
// driving many runs takes the gate for one of them at a time, and every
// section the driver runs under it is a fresh read and a write: never a call
// to GitHub or to the runner, and never a second gate.
func (i *Integration) driverGate(ctx context.Context, d Deps, key string, fn func(context.Context) error) error {
	i.drives.gateMu.Lock()
	defer i.drives.gateMu.Unlock()
	return d.gate(ctx, key, fn)
}

// lease is one run this node drives: what stops the drive, and why.
type lease struct {
	runID    string
	stop     chan struct{}
	stopOnce sync.Once
	// admitting closes when the drive stops admitting new work: at its stop (a
	// cancel or a lost lease), and earlier, when a step's cleanup could not be
	// confirmed and the drive only drains (closeAdmission). Every step's
	// executor call carries it (pipelines.WithAdmission, drive), and so does
	// every wait of the drive for something new to begin: a workflow slot, the
	// delay before a retry.
	admitting chan struct{}
	admitOnce sync.Once
	lost      atomic.Bool
	cancelled atomic.Bool
}

func newLease(runID string) *lease {
	return &lease{runID: runID, stop: make(chan struct{}), admitting: make(chan struct{})}
}

// cancel asks the drive to cancel the run: the runner told to stop, what is
// unfinished recorded cancelled, the run concluded cancelled. A lease already
// lost is not this node's to cancel.
func (l *lease) cancel() {
	if l.lost.Load() {
		return
	}
	l.cancelled.Store(true)
	l.stopOnce.Do(func() { close(l.stop) })
	l.closeAdmission()
}

// lose stops the drive without one more write: another replica holds the run.
func (l *lease) lose() {
	l.lost.Store(true)
	l.stopOnce.Do(func() { close(l.stop) })
	l.closeAdmission()
}

// closeAdmission ends the drive's admission of new work without stopping the
// drive: what is in flight drains, and nothing new is handed to a machine or a
// Job (component/pipelines/admission.go says what the executor does with it).
// It is the first half of a cleanup failure (runDriver.failCleanup); the stop
// that follows the drain (steer) closes nothing more.
func (l *lease) closeAdmission() { l.admitOnce.Do(func() { close(l.admitting) }) }

// admits reports whether the drive still admits new work.
func (l *lease) admits() bool {
	select {
	case <-l.admitting:
		return false
	default:
		return true
	}
}

func (l *lease) isLost() bool { return l.lost.Load() }

// stoppable is ctx bounded by d AND by the drive's stop -- a cancel or a lost
// lease -- whichever comes first: a call to GitHub never outlives the drive
// that made it, and never waits without end (a tarball client has no timeout
// of its own; its caller's context bounds it).
func (dr *runDriver) stoppable(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
	bounded, cancel := context.WithTimeout(ctx, d)
	go func() {
		select {
		case <-dr.lease.stop:
			cancel()
		case <-bounded.Done():
		}
	}()
	return bounded, cancel
}

// isCancelled reports a cancel this drive must carry out: asked, and the
// lease still this node's.
func (l *lease) isCancelled() bool { return l.cancelled.Load() && !l.lost.Load() }

// reserve marks runID as driven by this node, or answers nil when it already
// is.
func (i *Integration) reserve(runID string) *lease {
	r := &i.drives
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.active == nil {
		r.active = map[string]*lease{}
	}
	if _, busy := r.active[runID]; busy {
		return nil
	}
	l := newLease(runID)
	r.active[runID] = l
	return l
}

// release ends a reservation.
func (i *Integration) release(l *lease) {
	r := &i.drives
	r.mu.Lock()
	if r.active[l.runID] == l {
		delete(r.active, l.runID)
	}
	r.mu.Unlock()
}

// spawnDrive claims and drives runID in a goroutine of its own, counted, so
// waitForDrives sees it from the moment it is started rather than from the
// moment it is claimed.
func (i *Integration) spawnDrive(runID string) {
	i.drives.started.Add(1)
	go func() {
		defer i.drives.started.Done()
		i.claimAndDrive(runID)
	}()
}

// driving is the lease of a run this node drives now, or nil.
func (i *Integration) driving(runID string) *lease {
	r := &i.drives
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.active[bareID(runID)]
}

// waitForDrives blocks until every drive this node started has returned, or
// ctx ends. A test's way to know a drive is over; production never waits.
func (i *Integration) waitForDrives(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		i.drives.started.Wait()
		close(done)
	}()
	select {
	case <-done:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

// claimable reports whether nodeID may take r's lease now: r is not finished,
// and nobody holds it, or nodeID itself does (this replica's previous process:
// the node id is the pod's name, which a restarted container keeps, and a
// run in this process's memory is reserved before it ever gets here), or its
// holder has not renewed it for leaseStaleAfter.
func claimable(r Run, nodeID string, now time.Time) bool {
	if r.Finished() {
		return false
	}
	holder := strings.TrimSpace(r.DriverNodeID)
	if holder == "" || holder == nodeID {
		return true
	}
	return leaseStale(r, now)
}

// leaseStale reports whether r's holder stopped renewing its lease. A holder
// that never wrote a heartbeat holds nothing.
func leaseStale(r Run, now time.Time) bool {
	return r.DriverHeartbeatAt.IsZero() || now.Sub(r.DriverHeartbeatAt) >= leaseStaleAfter
}

// claim takes runID's lease for this node: under the run's gate, a FRESH read
// (this node's result cache may hold a row another replica has since
// claimed), and when claimable the write of driverNodeId and
// driverHeartbeatAt. It answers the claimed row, or false when the run is
// finished, gone, another replica's, or held: by the operator's admission, or
// behind the push run that holds its pipeline's push lane (push_lane.go).
//
// Whether the run is a push-lane member is decided first, with no gate held
// (pushLaneMember): it evaluates the run's saved policy snapshot, which is more
// than a gated section should do, and it rests on fields a run never changes.
func (i *Integration) claim(ctx context.Context, d Deps, runID string) (Run, bool, error) {
	return i.claimInLane(ctx, d, runID, i.pushLaneMember(ctx, d, runID))
}

// claimInLane is claim with the run's push-lane membership already decided
// (claimAndDrive decides it once, and keeps it for the hand-off after the
// drive concludes).
func (i *Integration) claimInLane(ctx context.Context, d Deps, runID string, laneMember bool) (Run, bool, error) {
	var (
		claimed Run
		ok      bool
		holder  string
	)
	err := i.driverGate(ctx, d, RunGateKey(runID), func(gctx context.Context) error {
		r, err := d.Store.RunByID(memql.ContextWithFreshRead(gctx), runID)
		if err != nil || r == nil {
			return err
		}
		now := d.now()
		if !claimable(*r, d.NodeID, now) {
			return nil
		}
		// THE PUSH LANE (push_lane.go, design record 2026-11-05 D4). A lane
		// run that has not started is held while another push run of its
		// pipeline executes: no write at all, so it stays queued with no
		// driver and its time limit, which counts from its start, has not
		// begun. The lane is read fresh, under this run's gate and no other:
		// two runs claimed at the same instant on two replicas can both find
		// it free and both start, which costs a runner and nothing else. A
		// STARTED run is never held -- a takeover after a lost replica must
		// not wait on the lane -- and neither is a run asked to stop. A lane
		// that cannot be read is not a free lane: the claim fails, and
		// recovery tries again. Before admission, so a held run never asks it.
		if laneMember && notStarted(*r) {
			held, err := pushLaneHolder(gctx, d, *r, now)
			if err != nil {
				return fmt.Errorf("pipelines: the push lane could not be read; run remains queued: %w", err)
			}
			if held != "" {
				holder = held
				return nil
			}
		}
		if r.Status == StatusQueued && r.StartedAt.IsZero() && !r.CancelRequested && d.AdmitRun != nil {
			allowed, err := d.AdmitRun(now)
			if err != nil {
				return fmt.Errorf("pipelines: new run admission is unavailable; run remains queued: %w", err)
			}
			if !allowed {
				return nil
			}
		}
		claimID := id.NewShortId()
		wctx := runWriteContext(gctx, *r)
		if err := d.Store.UpdateRun(wctx, r.OwnerUserID, r.ID, RunPatch{
			DriverNodeID: ptr(d.NodeID), DriverLeaseID: ptr(claimID), DriverHeartbeatAt: ptr(now),
		}); err != nil {
			return err
		}
		r.DriverNodeID, r.DriverLeaseID, r.DriverHeartbeatAt = d.NodeID, claimID, now
		claimed, ok = *r, true
		return nil
	})
	if holder != "" {
		// Debug: every agent replica hears a run's created event and tries
		// it, and recovery leaves a held run to its lane, so this is said once
		// per replica per opening, never every minute.
		d.Logger.Debug("pipelines: another push run of the pipeline holds the push lane; this one waits until it finishes",
			"component", "pipelinerun", logger.Subject(RunConcept, bareID(runID)), "holder", holder)
	}
	return claimed, ok, err
}

// underLease runs fn under the run's gate after a fresh read proves this node
// still holds the lease, handing fn the row as it stands. It answers
// errLeaseLost, and runs nothing, when another replica holds the run or the
// run has ended -- and from then on the lease is lost in memory too.
func (dr *runDriver) underLease(ctx context.Context, fn func(gctx context.Context, current Run) error) error {
	if dr.lease.isLost() {
		return errLeaseLost
	}
	return dr.i.driverGate(ctx, dr.d, RunGateKey(dr.runID), func(gctx context.Context) error {
		r, err := dr.d.Store.RunByID(memql.ContextWithFreshRead(gctx), dr.runID)
		if err != nil {
			return err
		}
		if !dr.owns(r) {
			dr.loseLease(r)
			return errLeaseLost
		}
		if r.Finished() {
			return errRunFinished
		}
		if dr.lease.isLost() {
			return errLeaseLost
		}
		return fn(runWriteContext(gctx, *r), *r)
	})
}

// owns compares a claim, not just a node: restarted containers keep their
// pod name. Legacy rows become writable only after a claim mints a token.
func (dr *runDriver) owns(r *Run) bool {
	return r != nil && dr.claimID != "" && r.DriverNodeID == dr.d.NodeID && r.DriverLeaseID == dr.claimID
}

// journalFenceAttempts bounds how often one journal write decides again after
// the run row moved under it while this replica still held the run.
const journalFenceAttempts = 3

// guardJournal puts each individual receipt, intent and driver record under
// the same gate as a claim. No external call or heartbeat shutdown holds the
// gate.
//
// IT ALSO SAYS WHOSE THE RUN'S LIVENESS IS: this lease's. The work run is
// opened without a heartbeat and never beaten (workjournal's
// WithRunnerOwnedLiveness), because nothing judges a pipeline's work run by
// one -- integrations/work's sweep reads it past (runnerOwnsRecovery) and the
// claim below judges driverHeartbeatAt on the pipelines run. Before
// 2026-11-08 the journal's goroutine beat it every 20 s and renew every 30 s,
// each a whole version of the row (6,912 versions of 25 runs in a day on
// production). Takeover is unchanged: it reads this row's lease and the work
// run's step rows, never the work run's beat.
//
// A WITNESS THAT MOVED IS NOT YET ANOTHER HOLDER. The fence refuses a write
// whose run row changed after the read that authorized it, and two things
// change it: another process's claim, and this replica's own write whose
// reply was lost -- a heartbeat the client gave up on and the server committed
// anyway, which the next write waits for on the run's advisory lock. Treating
// every refusal as another holder stopped a healthy drive during a database
// stall (run 9892b7ef, 2026-10-11). Only a fresh read tells the two apart:
// another claim loses the lease; this replica's own claim decides again on
// the row as it stands, a bounded number of times; a row that cannot be read
// proves neither, and the write simply did not land.
func (dr *runDriver) guardJournal() {
	dr.d.Journal = dr.d.Journal.WithRunnerOwnedLiveness().WithWriteGuard(func(ctx context.Context, write func(context.Context) error) error {
		var err error
		for range journalFenceAttempts {
			err = dr.underLease(ctx, func(gctx context.Context, _ Run) error { return write(gctx) })
			if !errors.Is(err, memql.ErrRowVersionChanged) {
				return err
			}
			r, readErr := dr.d.Store.RunByID(memql.ContextWithFreshRead(ctx), dr.runID)
			if readErr != nil {
				return err
			}
			if !dr.owns(r) {
				dr.loseLease(r)
				return errLeaseLost
			}
		}
		return err
	})
}

// stillHolds is a fresh ownership check before an external call. It refuses
// on an unreadable lease. This is not destination fencing: a process may pause
// after this read, so external effects still require destination reconciliation.
// Journal writes use underLease instead, keeping the read and write together.
func (dr *runDriver) stillHolds(ctx context.Context) bool {
	if dr.lease.isLost() {
		return false
	}
	r, err := dr.d.Store.RunByID(memql.ContextWithFreshRead(ctx), dr.runID)
	if err != nil {
		return false
	}
	if !dr.owns(r) {
		dr.loseLease(r)
		return false
	}
	// A run this replica concluded is held and over: nothing more to write.
	return !r.Finished()
}

// loseLease records, once, that another replica holds the run.
func (dr *runDriver) loseLease(current *Run) {
	if dr.lease.isLost() {
		return
	}
	holder, status := "", ""
	if current != nil {
		holder, status = current.DriverNodeID, current.Status
	}
	dr.d.Logger.Warn("pipelines: this replica no longer holds the run's lease; it stops driving it and writes nothing more",
		"component", "pipelinerun", logger.Subject(RunConcept, dr.runID), "node", dr.d.NodeID,
		"holder", holder, "status", status)
	dr.lease.lose()
}

// heartbeat renews the lease every HeartbeatEvery until ctx ends, the lease is
// lost, or the run has concluded. It keeps renewing after a cancel and through
// the conclusion: concluding takes a moment -- calls to GitHub among it -- and
// a lease left to go stale there would let another replica take the run over
// mid-conclusion.
func (dr *runDriver) heartbeat(ctx context.Context) {
	t := time.NewTicker(dr.d.HeartbeatEvery)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		if dr.lease.isLost() || !dr.renew(ctx) {
			return
		}
		if dr.run.Qualification != nil && !dr.lease.isCancelled() {
			checkCtx, done := context.WithTimeout(ctx, githubCallTimeout)
			err := dr.qualificationFence(checkCtx)
			done()
			if err != nil && !errors.Is(err, errQualificationCheckPending) {
				dr.lease.cancel()
			}
		}
	}
}

// renew is one heartbeat: the gated read-modify-write of driverHeartbeatAt,
// the cancel request read off the same row, and -- once, after a takeover --
// the work run's driving node (RecordDriver). The work run is not beaten: the
// lease written here is its liveness (guardJournal). It answers false when
// there is nothing left to renew: the lease is lost, or the run concluded.
//
// THE RENEWAL IS A CURRENT OBSERVATION, NOT A VERSION, where the cluster has
// switched pipeline-run observation storage on (migration
// 20261108190000_pipeline_run_lease_observations, memorynodes.HasLiveness):
// because the patch names driverHeartbeatAt ALONE, the database replaces the
// run's one row in memory_liveness instead of appending a whole version with
// its policySnapshot. Nothing here depends on which: every read below and in
// claim merges that row, so a takeover judges the newest renewal, and the
// row-version fence compares the newest createdAt across both tables, so a
// write decided before a renewal is refused. Add a field to this patch and
// every renewal is a version again. Pinned on two engines by
// TestLeaseRenewalsAreObservationsAcrossTwoReplicas.
func (dr *runDriver) renew(ctx context.Context) bool {
	cancelAsked := false
	err := dr.underLease(ctx, func(gctx context.Context, current Run) error {
		cancelAsked = current.CancelRequested
		return dr.d.Store.UpdateRun(gctx, current.OwnerUserID, current.ID, RunPatch{DriverHeartbeatAt: ptr(dr.d.now())})
	})
	switch {
	case errors.Is(err, errLeaseLost), errors.Is(err, errRunFinished):
		return false
	case err != nil:
		// Not a lost lease: a gate or a write that failed. The next beat
		// tries again; four in a row and another replica may take over,
		// which the beat after that will see.
		dr.d.Logger.Warn("pipelines: a lease renewal failed; the next one retries",
			"component", "pipelinerun", logger.Subject(RunConcept, dr.runID), "error", err)
		return true
	}
	if cancelAsked {
		dr.lease.cancel()
	}
	// The work run's node is a record, not the lease: a failed write is
	// logged by the journal and tried again at the next renewal, and a lost
	// lease is found by the next renewal's own fresh read.
	_ = dr.work().RecordDriver(ctx)
	return true
}
