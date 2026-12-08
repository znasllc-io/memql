package pipelines

import (
	"fmt"
	"sort"
)

// Refusal is a typed refusal in Deployables' vocabulary (D9): a code from the
// catalogue below, the sentence a person reads, and the scope it is about --
// "stage/step", a stage name, or "" for the whole pipeline.
//
// Every code is ALSO spelled as a literal in component/packages/refusal.go,
// the one catalogue MemQL OS reads its copy from; a parity test there holds
// the two lists together, and the OS copy test fails on a code with no copy.
type Refusal struct {
	Code   string `json:"code"`
	Detail string `json:"detail"`
	Scope  string `json:"scope,omitempty"`
}

// Refuse builds a refusal with a formatted detail.
func Refuse(code, scope, format string, args ...any) *Refusal {
	return &Refusal{Code: code, Detail: fmt.Sprintf(format, args...), Scope: scope}
}

// Error makes a refusal usable as an error.
func (r *Refusal) Error() string {
	if r == nil {
		return ""
	}
	if r.Scope != "" {
		return r.Code + " (" + r.Scope + "): " + r.Detail
	}
	return r.Code + ": " + r.Detail
}

// Class says what a code means for a run.
type Class string

const (
	// ClassRefusal ends the run as failed before any step executes: a
	// manifest that cannot compile, a fork, a secret the owner did not allow.
	ClassRefusal Class = "refusal"
	// ClassFailure is a step that ran, or tried to, and did not succeed.
	ClassFailure Class = "failure"
	// ClassSkip is a step the plan or the run decided not to execute.
	ClassSkip Class = "skip"
	// ClassNote is informational and changes no outcome.
	ClassNote Class = "note"
)

// The engine's codes (epic memql#5477).
const (
	// The manifest and the plan.
	CodeNotDeclared       = "pipeline_not_declared"
	CodeStageInvalid      = "pipeline_stage_invalid"
	CodeStepInvalid       = "pipeline_step_invalid"
	CodeSelectInvalid     = "pipeline_select_invalid"
	CodeSelectMissing     = "pipeline_select_missing"
	CodeEventUnknown      = "pipeline_event_unknown"
	CodeBucketUnknown     = "pipeline_bucket_unknown"
	CodeServiceUnknown    = "pipeline_service_unknown"
	CodeNeedUnknown       = "pipeline_need_unknown"
	CodeSecretInvalid     = "pipeline_secret_invalid"
	CodeSecretNotAllowed  = "pipeline_secret_not_allowed"
	CodeFleetNotConsented = "pipeline_fleet_not_consented"

	// The trigger (D6).
	CodeForkRefused = "pipeline_fork_refused"

	// The run.
	CodeRunnerUnavailable = "pipeline_runner_unavailable"
	CodeExecutorError     = "pipeline_executor_error"
	CodeSecretMissing     = "pipeline_secret_missing"
	CodeDisconnected      = "pipeline_disconnected"
	// CodeBranchInvalid: a manual run named a branch GitHub would not accept
	// (ValidBranchName). Refused before any request leaves the cluster.
	CodeBranchInvalid = "pipeline_branch_invalid"
	// One pipeline per repository: a second source connecting a repository
	// another source already runs would write a second, same-named check
	// run on every commit.
	CodeAlreadyConnected = "pipeline_already_connected"
	CodeCheckPermission  = "pipeline_check_permission_missing"

	// Skips.
	CodeStageBlocked = "pipeline_stage_blocked"
	CodeNotAffected  = "pipeline_not_affected"
)

// Re-running only what failed (epic memql#5479, D13's "Re-run failed").
const (
	// CodePassedEarlier is a step this attempt did not run because it already
	// passed: a failed-only re-run carries it from the attempt it re-runs, or the
	// installed policy reuses another run's receipt, at this commit or for a
	// release on this git tree. A skip, because it fails nothing -- and not a
	// pass, because this attempt executed nothing and the journal does not say
	// otherwise.
	CodePassedEarlier = "pipeline_passed_earlier"
	// CodeNothingToRerun refuses a failed-only re-run of a run that has no
	// failed or cancelled step to run again: one that passed, or one refused
	// before any step began.
	CodeNothingToRerun = "pipeline_nothing_to_rerun"
)

// The substrate's codes (epic memql#5478), declared here so the catalogue,
// its parity test and the OS copy land once.
const (
	CodeStepTimeout      = "pipeline_step_timeout"
	CodeRunCeiling       = "pipeline_run_ceiling"
	CodeNoMachineForNeed = "pipeline_no_machine_for_need"
	CodeFleetDisabled    = "pipeline_fleet_disabled"
	CodeJobRejected      = "pipeline_job_rejected"
	CodeJobUnschedulable = "pipeline_job_unschedulable"
	CodeImagePullFailed  = "pipeline_image_pull_failed"
	CodeCloneFailed      = "pipeline_clone_failed"
	CodeServiceFailed    = "pipeline_service_failed"
	CodeStepCancelled    = "pipeline_step_cancelled"
	CodeNodeLost         = "pipeline_node_lost"
	// Prior execution lacks a recoverable receipt; repeating may duplicate effects.
	CodeExecutionUncertain = "pipeline_execution_uncertain"
	// The drive running the step stopped admitting new work while the attempt
	// waited to be handed to a machine or a Job, so nothing of it was handed over
	// and nothing ran (admission.go). Never a step's receipt: the driver takes the
	// attempt back, and the drive that carries the run on sends it again.
	CodeAdmissionClosed     = "pipeline_admission_closed"
	CodeArtifactTooLarge    = "pipeline_artifact_too_large"
	CodeArtifactUnavailable = "pipeline_artifact_unavailable"
	CodeArtifactMissing     = "pipeline_artifact_missing"
	CodeLogCapped           = "pipeline_log_capped"
	// A step's Go test timings could not be read from its log: its packages
	// keep their earlier weights.
	CodeTimingsUnreadable = "pipeline_timings_unreadable"
	// A step's outcome was cut to fit where it is recorded (a Job
	// annotation): some artifact file ids or Go timings were left out of it,
	// never the files themselves.
	CodeOutcomeTrimmed = "pipeline_outcome_trimmed"
	// The runner proves the step network is isolated before its first step
	// on a replica; a cluster whose policy engine does not enforce the
	// pipelines namespace's NetworkPolicy starts no step at all.
	CodeIsolationUnenforced = "pipeline_isolation_unenforced"
	// The kubelet stopped a step for the disk its pod wrote: past its
	// workspace's size limit, or past the namespace's ephemeral-storage limit
	// on its containers. The step's doing, as a timeout is, not the cluster's.
	CodeStepDiskExceeded = "pipeline_step_disk_exceeded"
	// The kernel's out-of-memory killer stopped a process of the step's
	// command (the kubelet's OOMKilled): the step container past its memory
	// limit, its own memoryMiB or the namespace's default. The step's doing,
	// as its disk is; its exit code stays. Only the pod says OOMKilled, and the
	// pod goes with its Job, so without this code the step reads as a bare 137.
	CodeStepMemoryExceeded = "pipeline_step_memory_exceeded"
)

// The notify stage's (epic memql#5480, D16). Each fails the notify step: a
// channel the stage may not deliver to, and a delivery that failed or had not
// arrived when the stage stopped waiting. Nothing announced is not a pass.
const (
	// CodeChannelMissing: no channel of the name the stage gives belongs to
	// the pipeline's owner.
	CodeChannelMissing = "pipeline_channel_missing"
	// CodeChannelArchived: the channel is archived, and delivers nothing.
	CodeChannelArchived = "pipeline_channel_archived"
	// CodeChannelNotAllowed: the channel does not accept deliveries from this
	// pipeline (the pipeline's channelIds).
	CodeChannelNotAllowed = "pipeline_channel_not_allowed"
	// CodeChannelInvalid: the channel cannot deliver as it is set up -- a
	// Discord secret that is no webhook's URL, an address that is no address.
	CodeChannelInvalid = "pipeline_channel_invalid"
	// CodeNotifyFailed: the outbound worker gave the delivery up, or it could
	// not be handed over at all.
	CodeNotifyFailed = "pipeline_notify_failed"
	// SARIF delivery fails when publication cannot be established, or when
	// GitHub has not confirmed ingestion within the report step's deadline.
	CodeSARIFDeliveryFailed = "pipeline_sarif_delivery_failed"
	CodeSARIFUndelivered    = "pipeline_sarif_undelivered"
	// CodeNotifyUndelivered: the delivery had not arrived when the step's
	// time ran out. It may still: the sentence says where it stood.
	CodeNotifyUndelivered = "pipeline_notify_undelivered"
)

var codeClasses = map[string]Class{
	CodeNotDeclared:       ClassRefusal,
	CodeStageInvalid:      ClassRefusal,
	CodeStepInvalid:       ClassRefusal,
	CodeSelectInvalid:     ClassRefusal,
	CodeSelectMissing:     ClassRefusal,
	CodeEventUnknown:      ClassRefusal,
	CodeBucketUnknown:     ClassRefusal,
	CodeServiceUnknown:    ClassRefusal,
	CodeNeedUnknown:       ClassRefusal,
	CodeSecretInvalid:     ClassRefusal,
	CodeSecretNotAllowed:  ClassRefusal,
	CodeFleetNotConsented: ClassRefusal,
	CodeForkRefused:       ClassRefusal,
	CodeDisconnected:      ClassRefusal,
	CodeBranchInvalid:     ClassRefusal,
	CodeAlreadyConnected:  ClassRefusal,
	CodeNothingToRerun:    ClassRefusal,

	CodeRunnerUnavailable:   ClassFailure,
	CodeExecutorError:       ClassFailure,
	CodeSecretMissing:       ClassFailure,
	CodeStepTimeout:         ClassFailure,
	CodeRunCeiling:          ClassFailure,
	CodeNoMachineForNeed:    ClassFailure,
	CodeFleetDisabled:       ClassFailure,
	CodeJobRejected:         ClassFailure,
	CodeJobUnschedulable:    ClassFailure,
	CodeImagePullFailed:     ClassFailure,
	CodeCloneFailed:         ClassFailure,
	CodeServiceFailed:       ClassFailure,
	CodeStepCancelled:       ClassFailure,
	CodeNodeLost:            ClassFailure,
	CodeExecutionUncertain:  ClassFailure,
	CodeAdmissionClosed:     ClassFailure,
	CodeArtifactTooLarge:    ClassFailure,
	CodeArtifactUnavailable: ClassFailure,
	CodeIsolationUnenforced: ClassFailure,
	CodeChannelMissing:      ClassFailure,
	CodeChannelArchived:     ClassFailure,
	CodeChannelNotAllowed:   ClassFailure,
	CodeChannelInvalid:      ClassFailure,
	CodeNotifyFailed:        ClassFailure,
	CodeSARIFDeliveryFailed: ClassFailure,
	CodeSARIFUndelivered:    ClassFailure,
	CodeNotifyUndelivered:   ClassFailure,
	CodeStepDiskExceeded:    ClassFailure,
	CodeStepMemoryExceeded:  ClassFailure,

	CodeStageBlocked:  ClassSkip,
	CodeNotAffected:   ClassSkip,
	CodePassedEarlier: ClassSkip,

	CodeCheckPermission:   ClassNote,
	CodeArtifactMissing:   ClassNote,
	CodeLogCapped:         ClassNote,
	CodeTimingsUnreadable: ClassNote,
	CodeOutcomeTrimmed:    ClassNote,
}

// Codes is every code this package can produce, sorted.
func Codes() []string {
	out := make([]string, 0, len(codeClasses))
	for code := range codeClasses {
		out = append(out, code)
	}
	sort.Strings(out)
	return out
}

// ClassOf is a code's class, and false for a code this package does not own.
func ClassOf(code string) (Class, bool) {
	c, ok := codeClasses[code]
	return c, ok
}
