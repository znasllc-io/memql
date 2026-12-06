package work

// dispatch.go -- the thing that takes a compiled run and RUNS it (memql#5054).
//
// # What was missing
//
// A goal opened a run in `compiling`, the compile pass recorded the template
// it chose and flipped the run to `running`, and then nothing happened. There
// was no path from a run in `running` to its automation executing. Measured
// four ways in the issue; the shortest of them is that
// `dsl/work/automations.memql` has exactly two triggers and both are
// `schedule=`.
//
// The symptom was a FALSE one, which is why it survived: a run nothing
// executes writes no heartbeat, so the abandoned sweep closed it about a
// minute later with `run_abandoned` -- the same message a genuine node loss
// produces. A goal was accepted, briefly said running, and then reported that
// the node running it had gone away.
//
// # The shape, and why it is not the other two
//
// A run reaches execution by EVENT plus CLAIM:
//
//	the run row goes to `running`
//	  -> graph.node.updated.v1:work:run  (already broadcast, routing.go)
//	    -> every agent replica sees it
//	      -> exactly one wins the claim
//	        -> that one executes the automation onto the run row
//
// A run whose owner chose Apps narrows who competes: an agent holding none of
// that owner's eligible machine streams yields before the claim, because a
// whole-step App session cannot move once a replica has admitted it
// (PrepareDispatch in app/work_app_dispatch.go). Auto and policy chains can fall
// back to another source, so they keep this shape unchanged.
//
// Two alternatives were weighed and are worse:
//
//   - **The compiler dispatches directly.** Simplest to write, and wrong by
//     the design record: section H puts compile on the planner node and steps
//     on the agent node, so the planner would be executing agent work. It also
//     dispatches nothing for a run that reaches `running` any other way -- the
//     sweep's due-timer release at sweep.go being the one that exists today.
//   - **A cross-node forward, planner to agent.** Correct, and it buys a new
//     NodeService message pair, a routing rule and a receiving handler to do
//     what a broadcast event this repo ALREADY forwards does for free.
//
// # The claim is the whole of the correctness argument
//
// Broadcast rules are `TargetType: ""`, so every replica sees every run
// event. Without a claim, N agent replicas execute one run N times -- and a
// run's steps have side effects, so that is not a wasted cycle, it is a
// duplicated effect.
//
// The claim is Postgres-backed (`automation_execution_claims`, one row per
// (name, key), the PK doing the arbitration) rather than an in-process map.
// That distinction is not theoretical: `TrainSpecialistDispatcher.claim` --
// one of the dispatchers this epic deletes -- guards with a `map[string]struct{}`
// under a mutex, which arbitrates beautifully within one pod and not at all
// between two.
//
// It is TTL-leased rather than once-ever so that a claim cannot outlive the
// cluster: an unleased row is one no peer could ever retake, so the run id it
// names becomes permanently undispatchable.
//
// The lease is deliberately LONGER than the window the abandoned sweep judges
// by, and that ordering decides which of two silent runs is recoverable:
//
//   - **Nobody ever claimed it** -- every agent replica was down when the run
//     flipped to `running`, so the event reached nobody. The claim is FREE,
//     and the sweep's backstop (redispatchStale) hands it to a live replica.
//     This is the case that was being closed as a node loss.
//   - **A replica claimed it and died.** The lease is still held when the run
//     goes stale, so the backstop is refused and the run is abandoned, which
//     is what it is. Shortening the lease to recover this case would hand a
//     run to a second replica while the first was still -- by the sweep's own
//     definition -- alive, and a run's steps have side effects.
//
// So the second case is closed rather than healed, on purpose. `run_abandoned`
// on a run whose node died is an accurate answer; on a run nobody picked up it
// was not.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/events"
	"github.com/znasllc-io/memql/component/pipelines"
	"github.com/znasllc-io/memql/component/workjournal"
)

// runClaimTTL is the claim lease.
//
// It is deliberately LONGER than the window the abandoned sweep judges by: the
// sweep closes a run whose heartbeat has gone stale, so a lease shorter than
// that window would hand a run to a second replica while the first was still,
// by the sweep's own definition, alive. Derived from that constant rather than
// written as a number, so the two cannot drift apart silently.
const runClaimTTL = 4 * DefaultAbandonedAfterSeconds * time.Second

// Dispatcher executes the automation a compiled run names.
//
// A SEAM, for the reason Compiler is one: executing an automation needs the
// automation Loader, a step registry and an Executor, none of which this
// package has or should acquire -- they are assembled in app/, which is also
// where the build tag deciding "is this an agent node" lives.
type Dispatcher interface {
	// Dispatch executes one run's automation. Called on a DETACHED
	// goroutine, so it must not assume the caller's context is live, and it
	// reports its own outcome onto the run rather than returning it.
	Dispatch(ctx context.Context, req DispatchRequest)
}

// DispatchRequest is everything the executor side needs, read off the run row
// once so the seam does no graph reads of its own.
type DispatchRequest struct {
	// Recovery is set by the sweep, a freshly rechecked automatic wait, or an
	// exact stale-state recovery hint; never by an ordinary graph event.
	Recovery bool
	// AppPlacement is set only after the execution seam reads the owned journal.
	// RecoverySnapshot binds a recovery hint to the exact stale run state.
	AppPlacement     bool
	AppRouteHint     bool
	RecoverySnapshot string
	RunId            string
	GoalId           string
	OwnerUserId      string
	AutomationName   string
	Variables        map[string]any

	// Status is what the event said the run was. It is a HINT, not a fact:
	// the seam re-reads the row under the journal's actor and refuses if it
	// has moved. Carried so the seam can say what it was told when the two
	// disagree, which is the difference between "a race" and "a bug".
	Status string

	// RerunRequestId is the re-run request the event's row carried
	// (run.rerun.requestId, epic memql#5414), empty for every other run. The
	// claim is keyed on it -- see runClaimKey -- and the seam serves the
	// request only under a claim for that request.
	RerunRequestId string
	// HumanResumeId binds an answered question to its own once-only claim.
	HumanResumeId string
	// HumanResumeRecovery is set only by the execution seam after a fresh
	// stale-heartbeat check. It permits leased takeover of the SAME answer claim if its prior
	// claimant died before recording the resumed intent. No second key is used.
	HumanResumeRecovery bool
	// InferenceWait binds automatic availability recovery to one exact wait.
	// The timer is only a hint; CanDispatchStoredRun checks the current row
	// after the durable claim, including its approval and due timestamp.
	InferenceWait string
	// TriggeredBy is the run's triggeredBy, as the event or the sweep's row
	// read carried it. Unlike Status it is not a hint: createWorkRun writes it
	// once and updateWorkRun does not accept it, so every copy of it is the
	// stored value. It is what marks a run another runner owns (runnerOwned):
	// a procedure's replay run or a pipeline's run.
	TriggeredBy string
	// RetryWait is the `since` of the failure path's `retry` wait this dispatch
	// serves (memql#5664), set only by that wait's own serving (serveRetry)
	// for a run no re-run request can be written for. The claim is keyed on it
	// (runClaimKey), so the claim an earlier execution still holds on the bare
	// run id does not hold the retry back, and the seam admits the waiting run
	// only while it is still parked on that very wait (CanDispatchStoredRun).
	RetryWait string
}

// ProcedureReplayTriggerPrefix marks a run a learned procedure's REPLAY RUNNER
// opened: its triggeredBy is `procedure:<mode>` (integrations/procedure,
// replay.go). Such a run is that runner's and never this dispatcher's (epic
// memql#5408).
//
// It names an automation -- the construct it replays -- and carries no goal,
// which is exactly the shape the sweep's backstop offers back on recovery and
// the admission below takes. Taken, it is run a SECOND time: the template
// executor cannot load a procedure's bundle as a template, so it FAILS the live
// replay `automation_not_runnable`, and the terminal status releases the
// replay's workbench mid-step. So no recovery path offers one, and neither
// check of the admission takes one. The one judgment the sweep still makes of
// a replay run is the one it makes of every run: its heartbeat.
//
// integrations/procedure cannot be imported from here -- it imports this
// package through integrations/planner -- so it spells the prefix itself, and
// its learn_test.go pins the two spellings together.
const ProcedureReplayTriggerPrefix = "procedure:"

// isProcedureReplay reports a triggeredBy a learned procedure's replay runner
// wrote.
func isProcedureReplay(triggeredBy string) bool {
	return strings.HasPrefix(strings.TrimSpace(triggeredBy), ProcedureReplayTriggerPrefix)
}

// IsDriverOwnedRun reports a run whose DRIVER writes and runs it, so this
// dispatcher never may: a procedure's replay run (ProcedureReplayTriggerPrefix),
// a pipeline's run (pipelines.WorkTriggerPrefix, epic memql#5477), and a
// Go-written journal (workjournal.TriggerPrefix) -- the Library's analysis
// pass, the D7 delegate's child run, and an app session's recording.
//
// A journal has exactly the shape this dispatcher takes for compiled goal work
// -- `running`, a goal, and an automationName that is a template WORD naming no
// automation -- and until it carried the marker, every agent replica claimed
// each one a millisecond after it opened, could not load the template, and
// failed it automation_not_runnable over what its driver was recording. Every
// admission here asks this: the subscriber before the claim, dispatchRun,
// CanDispatchStoredRun, the sweep's recovery paths, and the privileged re-read
// (app/work_run_fence.go), which asks it of the STORED row because an id-only
// event carries no triggeredBy at all.
func IsDriverOwnedRun(triggeredBy string) bool {
	by := strings.TrimSpace(triggeredBy)
	return isProcedureReplay(by) || isPipelineRun(by) || strings.HasPrefix(by, workjournal.TriggerPrefix)
}

// isPipelineRun reports a triggeredBy the pipelines driver wrote:
// `pipeline:<mode>` (pipelines.WorkTriggerPrefix, the one spelling of the
// prefix; epic memql#5477). The driver opens the run through the work journal
// on an agent node and executes its steps against the registered executor,
// under a lease of its own on the pipelines run.
func isPipelineRun(triggeredBy string) bool {
	return strings.HasPrefix(strings.TrimSpace(triggeredBy), pipelines.WorkTriggerPrefix)
}

// runnerOwnsRecovery reports a run whose runner judges its LIVENESS as well,
// so the sweep must not judge it at all: a pipeline's run. The pipelines
// driver claims a silent run back under its own lease and resumes it from the
// journal, so the sweep abandoning or re-dispatching the work run would
// contradict a judgment already made elsewhere. A procedure's replay run is
// runner-owned but not this: its heartbeat is still the sweep's to judge.
func runnerOwnsRecovery(triggeredBy string) bool {
	return isPipelineRun(triggeredBy)
}

// CanDispatchStoredRun rechecks an event or explicit recovery request against
// the authoritative row. Ordinary journals belong to their scheduler; only
// the sweep can take one over. A waiting run is eligible solely for a retry
// that is DUE and explicitly requested, never a stale event: a due inference
// wait bound by its exact identity, or a due `retry` wait the failure path parked on
// (memql#5664), asked for by that wait's own serving (serveRetry) and only
// while the run is still parked on the very wait it names (RetryWait) -- a
// dispatch for one failure never serves the next. A replan or repair wait is
// never eligible here: it is the planner's remedy, not an execution. A
// driver-owned run is never eligible (IsDriverOwnedRun).
func (r DispatchRequest) CanDispatchStoredRun(goalId, status string, waitingOn map[string]any, now time.Time) bool {
	if IsDriverOwnedRun(r.TriggeredBy) {
		return false
	}
	if status == runStatusRunning {
		return r.Status == runStatusRunning && (strings.TrimSpace(goalId) != "" || r.Recovery)
	}
	if status == runStatusWaiting && r.Status == runStatusWaiting && r.Recovery {
		if due, inference := inferenceRetryDue(map[string]any{"waitingOn": waitingOn}, now); inference {
			return due && r.GoalId == goalId && r.InferenceWait != "" && r.InferenceWait == inferenceWaitIdentity(waitingOn)
		}
		due, retry := failureRetryDue(waitingOn, now)
		since := strings.TrimSpace(r.RetryWait)
		return retry && due && since != "" && since == rowString(waitingOn, "since")
	}
	return false
}

// RunClaimer is the cross-replica gate. Satisfied by
// *automations.ClusterExecutionGuard, which is what app/ installs; declared
// as a local interface so this package does not import the automations
// package for one method.
type RunClaimer interface {
	ClaimWithTTL(ctx context.Context, name, dedupKey string, ttl time.Duration) bool
}

// SetDispatcher installs the execution surface. Called once, from the node
// that runs steps. First call wins, as SetCompiler does.
func (i *Integration) SetDispatcher(d Dispatcher) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.dispatcher == nil {
		i.dispatcher = d
	}
}

// SetRunClaimer installs the cross-replica claim.
//
// A nil claimer does NOT mean "claim nothing". Dispatch refuses without one:
// see dispatchRun. That is the opposite of the usual nil-is-degraded rule in
// this package, and deliberately so -- every other nil seam here costs a
// feature, while this one costs exactly-once on side effects.
func (i *Integration) SetRunClaimer(c RunClaimer) {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.runClaimer == nil {
		i.runClaimer = c
	}
}

func (i *Integration) dispatcherRef() Dispatcher {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.dispatcher
}

func (i *Integration) runClaimerRef() RunClaimer {
	i.mu.RLock()
	defer i.mu.RUnlock()
	return i.runClaimer
}

// HandleRunEvent is the event-bus subscriber for
// graph.node.{created,updated}.v1:work:run.
//
// It is deliberately cheap and total: almost every run event is one this
// node should ignore (a step boundary's heartbeat, a terminal close, a run
// belonging to a status that wants nothing), and the claim -- the only
// expensive part -- is reached by a small minority.
//
// # This subscriber is fed by its own writes, and that is fine
//
// Executing a run writes step rows and updates the run row, each of which
// broadcasts another v1:work:run event that arrives back here. The claim is
// what closes the loop: the first event claims and every later one loses.
// Without it this is an infinite dispatch cycle through the graph, which is
// the failure `journalSkipsAutomation` exists to prevent on the automation
// side.
func (i *Integration) HandleRunEvent(ev events.Event) {
	if ev.Topic == events.TopicWorkRunRecovery {
		i.handleAppRecovery(ev)
		return
	}
	req, ok := runEventFields(ev)
	if !ok {
		return
	}
	if req.Status == runStatusCompiling {
		if i.compilerRef() != nil {
			go i.dispatchCompile(context.Background(), CompileRequest{RunId: req.RunId, OwnerUserId: req.OwnerUserId})
		}
		return
	}
	if req.Status == runStatusWaiting {
		// A WAITING RUN IS NEVER EXECUTED DIRECTLY FROM AN EVENT -- a replan or
		// repair wait is HANDED TO ITS REMEDY from one (failure_waits.go). The
		// sweep that would otherwise serve it runs on the general cron leader,
		// which can be any node type, so a remedy only a planner holds would
		// wait for a planner to lead; this event reaches every planner replica
		// the moment the failure path writes the wait, and the claim keeps the
		// remedy to one of them.
		if i.remedyRef() != nil && !IsDriverOwnedRun(req.TriggeredBy) {
			if kind, since, ok := remedyWaitOf(ev); ok {
				go i.handOffRemedy(context.Background(), kind, req.RunId, req.OwnerUserId, since)
			}
		}
		// A RETRY WAIT IS ARMED FROM ITS EVENT ON EVERY AGENT (memql#5664),
		// for the moment its backoff ends. The sweep alone served it, and the
		// sweep runs on the general cron leader: a cluster whose leader ran no
		// steps never retried anything, and one whose leader did retried only
		// once the failing execution's claim had lapsed. serveRetry's claim
		// keeps the retry to one replica.
		if i.dispatcherRef() != nil && !IsDriverOwnedRun(req.TriggeredBy) {
			if since, resumeAt, ok := retryWaitOf(ev); ok {
				i.armRetry(req.RunId, req.OwnerUserId, since, resumeAt)
			}
			payload, _ := ev.Payload["payload"].(map[string]any)
			i.armInferenceWait(req.RunId, req.OwnerUserId, rowMap(payload, "waitingOn"))
		}
		return
	}
	// `running` is the ONLY dispatchable status, and the list is not an
	// oversight:
	//   compiling -- no template yet; dispatching would run nothing
	//   waiting   -- parked on a person, a timer or a subrun. The sweep
	//                flips it back to `running` when the timer is due, and
	//                THAT write is the event that dispatches it.
	//   succeeded/failed/cancelled/abandoned -- terminal
	if req.Status != runStatusRunning {
		return
	}
	// A run in `running` with no automation name is the compile-failed
	// shape: nothing to execute, and inventing something is worse than
	// leaving it for the sweep to close.
	//
	// An id-only event is the exception and passes through: it carried no
	// payload to read a name OUT of, so an empty name there means "not
	// stated", not "not set". runEventFields marks that case by leaving
	// everything but the id and the status blank.
	// Ordinary automation runs are journals of work the scheduler already
	// owns. Only goal-backed work is dispatched in the reverse direction.
	// An id-only event must be checked against the persisted row by the
	// dispatcher; absence from a full row payload is conclusive here.
	if (req.AutomationName == "" || strings.TrimSpace(req.GoalId) == "") && !req.idOnly() {
		return
	}
	// A run its driver owns is not this dispatcher's, however goal-backed it
	// looks (IsDriverOwnedRun). Checked here as well as in dispatchRun so a
	// journal's own writes -- every step of a Library pass -- cost no
	// goroutine per event on every replica.
	if IsDriverOwnedRun(req.TriggeredBy) {
		return
	}
	if i.dispatcherRef() == nil {
		// Not an executing node. Silent by design -- every bff and identity
		// replica sees this event, and a log line per run event per replica
		// is noise that would drown the one case that matters.
		return
	}
	go func() { _ = i.dispatchRun(context.WithoutCancel(context.Background()), req) }()
}

// DispatchRun is the entry the sweep's backstop uses: it knows only a run id,
// because it found the run by reading rows rather than by being told. The rest
// of the request is filled in behind the seam's privileged read.
//
// It reports whether it CLAIMED the run, which is the sweep's whole decision:
// a claimed run has a live replica on it and must not be abandoned this pass.
func (i *Integration) DispatchRun(ctx context.Context, runId, ownerUserId string) bool {
	return i.dispatchRun(ctx, DispatchRequest{
		Recovery:    true,
		RunId:       runId,
		OwnerUserId: ownerUserId,
		Status:      runStatusRunning,
	})
}

// dispatchRun claims a run and hands it to the executor.
//
// The event is a hint for arbitration; the execution seam reloads the journal
// and checks its current status before running it. A stale event therefore
// costs one unused claim rather than starting the same work on every replica.
//
// Reserved test personas first restore their bounded grant through
// runOwnerActor's fixed service read. That read only bootstraps authority; its
// service context never reaches the claim, journal loader or dispatcher.
// The journal is then read under the restored session, including its current
// validity and ownership checks.
func (i *Integration) dispatchRun(ctx context.Context, req DispatchRequest) bool {
	d := i.dispatcherRef()
	if d == nil {
		return false
	}
	if IsDriverOwnedRun(req.TriggeredBy) {
		// Refused BEFORE the claim: the run is its driver's -- a replay
		// runner's, the pipelines driver's or a journal's (IsDriverOwnedRun)
		// -- and a lease taken for it would be one this node never uses.
		// Silent, because the refusal is the design rather than an incident:
		// on an event there is nothing to say, and on recovery the caller --
		// the sweep's backstop -- goes on to judge the run by its heartbeat and
		// says what it did. A pipeline's run never reaches the backstop at all
		// (runnerOwnsRecovery).
		return false
	}
	var err error
	ctx, err = i.runOwnerActor(ctx, req.RunId, req.OwnerUserId)
	if err != nil {
		i.noteRunFailure("work dispatch: could not restore intake authority", req.RunId, err)
		return false
	}
	i.forgetRunFailure("work dispatch: could not restore intake authority", req.RunId)
	claimer := i.runClaimerRef()
	if claimer == nil {
		// REFUSED, not degraded. Running unclaimed on a multi-replica agent
		// deployment executes one run once per replica, and a run's steps
		// have side effects -- the duplicate is a second email, a second
		// file, a second charge. A run that does not start is VISIBLE (it
		// sits at `running` and the sweep closes it saying so); a run that
		// ran three times is not.
		i.log().Error("work: a run is dispatchable but no cross-replica claim is installed; REFUSING to execute it rather than risk running it once per replica",
			"component", "work.dispatch", "run", req.RunId)
		return false
	}

	// A human answer may arrive before the original executor has persisted
	// its suspended step. The execution seam can wait for that receipt before
	// consuming the answer claim; its recovery path preserves the durable wakeup.
	if preparer, ok := d.(interface {
		PrepareDispatch(context.Context, DispatchRequest) (DispatchRequest, bool)
	}); ok {
		var ready bool
		req, ready = preparer.PrepareDispatch(ctx, req)
		if !ready {
			return false
		}
	}

	// The claim key is the RUN ID, which is the identity of the work. Keying
	// on the automation name instead would let one run of a template block
	// every other run of the same template.
	key, ttl := runClaimKey(req)
	if req.AppPlacement {
		// A peer may have been offered this stale run while the sweep was
		// deciding to abandon it. Fresh admission and the claim share the
		// sweep's decision gate; the actual execution still rechecks its journal.
		if !i.claimAppRun(ctx, req, claimer, key, ttl) {
			return false
		}
	} else if !claimer.ClaimWithTTL(ctx, runClaimName, key, ttl) {
		return false
	}

	i.log().Info("work: claimed a run for execution",
		"component", "work.dispatch", "run", req.RunId,
		"automation", req.AutomationName, "goal", req.GoalId, "node", selfNodeId())

	// The owner's authority is borrowed for the whole execution, so every row
	// the run writes belongs to the person who asked for it. A blank owner is
	// left blank on purpose -- a present-and-empty owner is the deployment's
	// own run, and ownerActor says so.
	d.Dispatch(ownerActor(ctx, req.OwnerUserId), req)
	return true
}

// runClaimKey is the key a dispatch claims under, and its lease: the run id
// under runClaimTTL, and for a re-run the request too, with no lease (epic
// memql#5414).
//
// A re-run executes a FINISHED run again under its own id, usually within
// minutes of the run's first dispatch -- a person reads the answer and asks
// for another. Keyed on the run id alone, that dispatch would meet the first
// execution's lease (runClaimTTL, four minutes from its claim), every replica
// would lose, and the sweep, finding the run silent and the lease held, would
// close it as abandoned. Each request is a new unit of work on the run, so each
// claims for itself; the seam refuses to serve a request under a claim taken
// for another (or for none), which keeps one request to one replica.
//
// The request's claim is ONCE, not leased. A re-run resumes a run with no
// failed step -- the one refusal that stops an ordinary run's own receipt
// events, arriving after its lease has lapsed, from starting it a second time
// on another replica between two of its steps -- so a leased request claim
// would let a re-run longer than the lease be taken over while it ran. Once
// means only the first claimant serves it from an event. A claimant that dies
// is not stranded by that: its heartbeat goes stale, and the sweep's recovery
// claims the RUN (leased, as ever) and resumes the request where it stopped.
//
// A RETRY THE FAILURE PATH PARKED ON claims under its wait (RetryWait), leased
// like the run's own claim: the failing execution took the bare run id at its
// dispatch and holds it for runClaimTTL, while the retry's backoff is thirty
// seconds, so a retry claimed on the run id waited out the lease. It is only
// ever a run no event dispatches (serveRetry): a goal's run is released under a
// re-run request instead, which its own events claim under.
// Availability recovery likewise claims its exact wait under a leased key;
// it must not reuse a saved rerun's already-consumed once-only request claim.
func runClaimKey(req DispatchRequest) (string, time.Duration) {
	// Recovery uses the leased run claim after the execution heartbeat expires.
	if !req.Recovery || req.HumanResumeRecovery {
		if id := strings.TrimSpace(req.HumanResumeId); id != "" {
			ttl := time.Duration(0)
			if req.HumanResumeRecovery {
				// Compete on the original answer row, never an alternate run key.
				// A fresh answer claimant fences stale sweeps before intent exists.
				ttl = runClaimTTL
			}
			return req.RunId + "#answer:" + id + "#rerun:" + strings.TrimSpace(req.RerunRequestId), ttl
		}
	}
	if id := strings.TrimSpace(req.RerunRequestId); id != "" {
		return req.RunId + "#rerun:" + id, 0
	}
	if since := strings.TrimSpace(req.RetryWait); since != "" {
		return req.RunId + "#retry:" + since, runClaimTTL
	}
	if wait := strings.TrimSpace(req.InferenceWait); wait != "" {
		// The projection returns canonical IDs; event adapters can return bare
		// IDs. Preserve the native canonical claim spelling across both paths.
		return "v1:work:run:" + bareRunId(req.RunId) + "#inference:" + wait, runClaimTTL
	}
	return req.RunId, runClaimTTL
}

// idOnly reports the shape runEventFields produces for an event that carried
// no row payload: an id and a presumed status, and nothing else.
func (r DispatchRequest) idOnly() bool {
	return r.AutomationName == "" && r.OwnerUserId == "" && r.GoalId == "" && r.Variables == nil
}

// runClaimName is the claim namespace. The guard keys on (name, dedupKey), and
// every other caller passes an automation name there -- passing a fixed
// namespace instead keeps run claims from ever colliding with an automation's
// own execution claim for a run whose template happens to share the id.
const runClaimName = "work.run.dispatch"

// runEventFields pulls what the subscriber decides on out of the event
// envelope, which carries the row id at the top level and the payload under
// "payload" (the shape every graph.node.* subscriber in the tree reads).
func runEventFields(ev events.Event) (DispatchRequest, bool) {
	if ev.Payload == nil {
		return DispatchRequest{}, false
	}
	runId, _ := ev.Payload["id"].(string)
	if runId == "" {
		return DispatchRequest{}, false
	}
	req := DispatchRequest{RunId: runId}
	payload, _ := ev.Payload["payload"].(map[string]any)
	if payload == nil {
		// An id-only event. The tier that produces one is `granted`, which
		// work rows are not -- but rather than assume, answer "dispatchable"
		// and let the privileged read behind the seam decide. One wasted
		// claim beats a class of run that never starts.
		req.Status = runStatusRunning
		return req, true
	}
	req.Status, _ = payload["status"].(string)
	req.AutomationName, _ = payload["automationName"].(string)
	req.OwnerUserId, _ = payload["ownerUserId"].(string)
	req.GoalId, _ = payload["goalId"].(string)
	req.Variables, _ = payload["variables"].(map[string]any)
	if rerun, ok := payload["rerun"].(map[string]any); ok {
		req.RerunRequestId, _ = rerun["requestId"].(string)
	}
	req.TriggeredBy, _ = payload["triggeredBy"].(string)
	req.HumanResumeId, _ = payload["humanResumeId"].(string)
	req.AppRouteHint = appOwnedRun(payload)
	return req, true
}

// remedyWaitOf reads a replan or repair wait off a run event's payload: its
// kind and the `since` that identifies it. ok is false for every other wait,
// and for an event that carried no payload to read one out of.
func remedyWaitOf(ev events.Event) (kind, since string, ok bool) {
	payload, _ := ev.Payload["payload"].(map[string]any)
	if payload == nil {
		return "", "", false
	}
	kind, _, _, _, ok = failureWait(payload)
	if !ok || (kind != waitKindReplan && kind != waitKindRepair) {
		return "", "", false
	}
	return kind, rowString(rowMap(payload, "waitingOn"), "since"), true
}

// retryWaitOf reads a `retry` wait off a run event's payload: the `since` that
// identifies it and the moment its backoff ends. ok is false for every other
// wait, for an event that carried no payload to read one out of, and for a
// retry whose time nobody can read, which is never due (failureRetryDue).
func retryWaitOf(ev events.Event) (since string, resumeAt time.Time, ok bool) {
	payload, _ := ev.Payload["payload"].(map[string]any)
	if payload == nil {
		return "", time.Time{}, false
	}
	kind, _, _, at, isWait := failureWait(payload)
	if !isWait || kind != waitKindRetry {
		return "", time.Time{}, false
	}
	since = strings.TrimSpace(rowString(rowMap(payload, "waitingOn"), "since"))
	resumeAt, parsed := parseTime(at)
	if !parsed || since == "" {
		return "", time.Time{}, false
	}
	return since, resumeAt, true
}

// ErrRunAlreadyClosed is FailRun's answer for a run that reached a terminal
// status before the failure could be written. The run's own close stands, and
// the caller says so rather than reporting a failure it did not record.
var ErrRunAlreadyClosed = errors.New("work: the run had already finished; its own close stands")

// FailRun closes a run the dispatcher could not execute.
//
// It exists because the two failures a dispatcher has -- an automation that
// will not resolve, and a run refused on its arguments -- both happen BEFORE
// the executor opens its journal, so nothing else would ever write a terminal
// status. Left alone, such a run sits at `running` with no heartbeat and the
// abandoned sweep closes it about a minute later saying the node running it
// stopped answering. That sentence is true of a node loss and false here, and
// it sends whoever reads it at the infrastructure.
//
// IT NEVER OVERWRITES A FINISHED RUN. The dispatcher decides from a read made
// about a second earlier -- loading the template happens in between -- and
// the run's own driver can close it in that window. The write was
// unconditional, so a driver's real failure (an app session's, with the
// machine's reason) was replaced by automation_not_runnable. So the run is
// re-read immediately before the write and failed only from a status it can
// still be failed from: running, compiling or waiting -- waiting included,
// because a waiting inference-retry run whose template cannot load would
// otherwise stay parked and be redispatched every lease. A read-then-write is
// the strongest guard updateWorkRun allows (a mutation has no conditional
// form); it narrows the window from a template load to one round trip.
//
// A run the owner's actor cannot see -- the deployment's own, whose owner is
// present-and-empty -- is failed as before: there is nothing to judge it by,
// and refusing would leave it for the abandoned sweep's node-loss sentence.
//
// The write borrows the owner's authority, as every write in this package
// does; a blank owner is the deployment's own run and stays blank.
func (i *Integration) FailRun(ctx context.Context, ownerUserId, runId, code, message string) error {
	current, err := i.store().runForOwner(ownerActor(ctx, ownerUserId), runId)
	if err != nil {
		return fmt.Errorf("work: re-read run %s before failing it: %w", runId, err)
	}
	if current != nil {
		switch status := rowString(current, "status"); status {
		case runStatusRunning, runStatusCompiling, runStatusWaiting:
		default:
			return fmt.Errorf("%w (run %s is %s)", ErrRunAlreadyClosed, runId, status)
		}
	}
	return i.store().updateRun(ownerActor(ctx, ownerUserId), runId, map[string]any{
		"status":       "failed",
		"errorCode":    code,
		"errorMessage": message,
		"finishedAt":   rfc(i.now()),
		// A failed run carries no live re-run request (epic memql#5414): a
		// refusal at dispatch -- a nested step, a branch whose source moved on
		// -- ends the request as surely as a close does, and leaving it on the
		// row would draw a re-run in flight on a run that has stopped.
		// staleSteps stays: a refused head-move re-run leaves those steps as
		// stale as it found them, and that is the true state.
		"rerun": map[string]any{},
	})
}

// DirectGoal is a goal whose template is already known.
type DirectGoal struct {
	ParentRunID string
	// AccountIds and Ceilings apply the same scope and limits as a compiled goal.
	AccountIds []string
	Ceilings   map[string]any
	// BeforeRun binds a caller-owned record to these identities before the run's
	// running event makes it eligible for execution on another replica.
	BeforeRun func(context.Context, string, string) error

	OwnerUserId string
	// Statement is the goal in the requester's words -- the prompt, or what
	// the deliverable is. It is what a person sees in Nexus.
	Statement string
	// AutomationName is the template to run. It must name a @template
	// automation; the run dispatcher refuses anything it cannot resolve.
	AutomationName string
	// Input binds into that template's declared args at fire time.
	Input map[string]any
	// RequestedVia records the surface it arrived through.
	RequestedVia string
	// TriggeredBy is recorded on the run.
	TriggeredBy string
}

// OpenDirectGoal opens a goal whose template the caller already knows, and
// starts its run immediately.
//
// # Why this exists rather than going through compile
//
// Compile's job is to DECIDE which template a goal needs, cheapest tier first:
// exact catalog match, near match, then one triage call. Here there is nothing
// to decide -- `agent()` means "run this agent" and `produceArtifact` means
// "produce this deliverable", and each already names its template.
//
// Routing them through compile anyway would cost a model call PER INVOCATION,
// and always the most expensive tier: the catalog matches on a normalized
// goal STATEMENT, the statement here IS the user's prompt, and no two prompts
// are alike -- so the exact and near tiers could never hit and every call
// would reach triage. That is exactly the "no EXTRA model call versus today"
// line in memql#5048's acceptance, and it is why the Plan path these replace
// did not decompose either (`startPlanDirect`, memql#816).
//
// # The run opens at `running`, not `compiling`
//
// `compiling` means "a template has not been chosen yet", and one has. Opening
// there and immediately updating would emit two run events and leave a window
// in which the abandoned sweep sees a run in `compiling` -- which it
// deliberately does not touch, so a crash in that window strands the run
// forever.
func (i *Integration) OpenDirectGoal(ctx context.Context, g DirectGoal) (goalId, runId string, err error) {
	if i == nil {
		return "", "", fmt.Errorf("work: no integration")
	}
	owner := strings.TrimSpace(g.OwnerUserId)
	statement := strings.TrimSpace(g.Statement)
	automation := strings.TrimSpace(g.AutomationName)
	if owner == "" || statement == "" || automation == "" {
		return "", "", fmt.Errorf("work: a direct goal needs an owner, a statement and an automation name")
	}
	if g.TriggeredBy == "" {
		g.TriggeredBy = "direct"
	}

	spine, err := goalSpine(ctx, owner)
	if err != nil {
		return "", "", err
	}
	st := i.store()
	now := i.clock().UTC()
	goalId = newRowId(goalConcept)
	runId = newRowId(runConcept)
	scoped := ownerActor(ctx, owner)
	var authority map[string]any
	if access, ok := auth.AccessFromContext(ctx); ok && access != nil && access.UserId == owner && !access.Synthetic && !access.Unranked {
		var err error
		authority, err = auth.CaptureExecutionAuthority(ctx)
		if err != nil {
			return "", "", err
		}
	}

	// A direct goal a run's step opened -- a compose, an agent() -- carries
	// that run's routing choice when the run is the same person's.
	routing, err := goalRouting(ctx, owner)
	if err != nil {
		return "", "", err
	}
	if err := i.enrollHumanGoal(ctx, goalId, owner); err != nil {
		return "", "", err
	}
	parent := delegatingRun(ctx, g.ParentRunID)
	if err := st.createGoalRow(scoped, goalSeed{
		ParentRunID:  parent,
		GoalId:       goalId,
		Statement:    statement,
		Origin:       "user",
		Input:        g.Input,
		RequestedVia: g.RequestedVia,
		AccountIds:   g.AccountIds,
		Ceilings:     g.Ceilings,
		Routing:      routing,
	}); err != nil {
		return "", "", err
	}
	leaveUnstarted := func(cause error) (string, string, error) {
		// Admission failure is not a human closure. Preserve the accepted goal
		// and diagnostic for recovery; never report its results as accepted.
		i.log().Error("work: direct goal could not start", "goal", goalId, "error", cause)
		return goalId, runId, cause
	}
	if g.BeforeRun != nil {
		if err := g.BeforeRun(scoped, goalId, runId); err != nil {
			return leaveUnstarted(err)
		}
	}

	if err := st.createRunRow(scoped, runSeed{
		ParentRunID:        parent,
		Spine:              spine,
		ExecutionAuthority: authority,
		RunId:              runId,
		GoalId:             goalId,
		AutomationName:     automation,
		Input:              g.Input,
		Variables:          g.Input,
		TriggeredBy:        g.TriggeredBy,
		Mode:               modeLive,
		Status:             runStatusRunning,
		NodeId:             selfNodeId(),
		StartedAt:          now,
		OwnerUserId:        owner,
		Routing:            routing,
	}); err != nil {
		return leaveUnstarted(err)
	}

	// NOTHING IS DISPATCHED FROM HERE, and that is the design rather than an
	// omission. The run row's own `running` event is what reaches the agent
	// replicas, exactly one of which claims it -- see HandleRunEvent. Calling
	// the dispatcher directly would run the work on whichever node happened to
	// serve the builtin, which for `produceArtifact` is a bff.
	i.log().Info("work: opened a direct goal",
		"component", "work.direct", "goal", goalId, "run", runId,
		"automation", automation, "owner", owner)
	return goalId, runId, nil
}
