package pipelines

import "context"

// admission.go -- the drive's word that it admits no new work, carried to the
// executor on the context of every step it hands over.
//
// WHY THE EXECUTOR NEEDS IT. A drive whose cleanup of a step's resources went
// unconfirmed stops admitting work, and keeps renewing its lease until every
// step it already handed over has answered, because a Fleet command's outcome
// can be recorded only by the drive that sent it (pipelinerun's steer and
// failCleanup). But a step it handed over has not always started anything: a
// fleet step's first attempt waits for one of the owner's machines until its
// run's ceiling, and a pool step's first attempt may go on to the cluster when
// the fleet stays full. Waiting for such a step held the push run of 2026-12-08
// for about five hours after its cleanup went unconfirmed (a busy Mac,
// attempt 1 of cockpit.computeruse): the drive admitted nothing, recovery could
// not take the run over while the lease was renewed, the cleanup was not asked
// again, and main's push lane stayed held. Had the machine freed, the wait would
// have started its command during the drain.
//
// So the executor reads the drive's admission at each point where it would hand
// an attempt to a machine or create a Job for it, and answers
// CodeAdmissionClosed, nothing ran, instead. The driver takes such an attempt
// back: it records no outcome and no receipt, the step's row says the attempt
// was taken back (the records of the attempts before it, and a nextAttemptAt),
// and the drive that carries the run on sends it again as the same attempt, as
// a new effect, never as a recovery
// (TestCleanupFailureTakesBackAFleetStepStillWaitingForAMachine).
//
// The drive's admission also closes when it stops: a cancel, a lost lease, or a
// journal write that failed (which loses the lease). A drive that stopped no
// longer waits for its steps, so nothing is taken back then; closing admission
// keeps a step the stopped drive still had waiting from starting on a machine
// later, beside the drive that took the run over.
//
// IT NEVER CROSSES THE MESH, and need not. Every point that reads it runs on
// the node driving the run -- the executor's routing, the fleet capacity loop,
// a pool step's turn to the cluster -- before a dispatch is forwarded to the
// replica holding a machine's stream, or a cluster step to the workbench
// replica. It lives and dies with one drive: the drive that takes the run over
// starts with an admission of its own, open.
//
// WHAT IT NEVER DOES is stop a command that has started, or a recovery
// (StepRequest.RecoverOnly): a started command is bounded by its own timeout and
// the drive waits for its result, and a recovery asks after an attempt a
// previous driver may have started, which only its answer can say.
//
// KNOWN LIMITS. A dispatch already in flight when admission stops runs to its
// answer: a machine that refuses it before start ends the wait at the next
// check, and one that starts it runs it. The dispatcher's wait for a machine's
// own slot inside one dispatch (Worker.Acquire) is bounded by that dispatch's
// timeout, the step's timeout and the clone slack, and does not read this. A
// cluster step waiting for a free slot under the pipelines ceiling waits on the
// workbench replica, across the mesh, and does not read it either: that wait is
// bounded by other Jobs finishing and by the run's ceiling, and a cluster
// attempt is one recovery can re-attach to.

type admissionKey struct{}

// WithAdmission returns ctx carrying stopped, a channel the drive closes once it
// admits no new work. The driver sets it once per drive on the context every
// step's Execute is handed (pipelinerun's drive), from the drive's lease.
func WithAdmission(ctx context.Context, stopped <-chan struct{}) context.Context {
	return context.WithValue(ctx, admissionKey{}, stopped)
}

// AdmissionStopped is the channel ctx carries, closed once the drive running the
// step admits no new work. It is nil when ctx carries none -- a channel that
// never fires in a select -- so a caller that is not a drive waits as before.
func AdmissionStopped(ctx context.Context) <-chan struct{} {
	stopped, _ := ctx.Value(admissionKey{}).(<-chan struct{})
	return stopped
}

// AdmissionClosed reports whether the drive running the step has stopped
// admitting new work.
func AdmissionClosed(ctx context.Context) bool {
	stopped := AdmissionStopped(ctx)
	if stopped == nil {
		return false
	}
	select {
	case <-stopped:
		return true
	default:
		return false
	}
}
