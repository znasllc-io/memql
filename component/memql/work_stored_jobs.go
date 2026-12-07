package memql

import (
	"context"
	"errors"
)

// work_stored_jobs.go -- a stored job is managed from MemQL OS.
//
// Work is kept apart by destination: MemQL OS, and each installed deployable
// (work_scope.go). A person acts in the one they signed in to, and that is
// carried on their actor. A STORED JOB has no sign-in to go by. It is written
// once and fires later, from an event or a schedule, as its owner, on a
// context the engine builds from scratch:
//
//   - an authored automation runs as its author
//     (component/automations authored_scheduler.go, AuthorContext). An email
//     rule is one: its generated automation fires on rows of any kind the
//     rule names, a goal among them, and reads the rule's row each time;
//   - a responsibility is swept by the planner and its goals are opened as its
//     owner (integrations/planner reactive_loop_helpers.go, ownerActorContext).
//
// Neither context names a destination, which is MemQL OS. So a job set up from
// a deployable's page would run later in the person's MemQL OS work: it would
// read and write work the page that armed it cannot see, and nothing it did
// would appear where the person set it up (review finding I5).
//
// THE RULE: a call acting in a deployable sets up, changes and stops no stored
// job, and is told where to go. It is asked at the seams every such act
// passes:
//
//   - ActivateApprovedBundleWithStore, before the store is read, which is how
//     an authored automation becomes live, and retireActiveBundleWithStore,
//     which is how one is turned off;
//   - executeWrite, for the kinds storedJobConcepts names, before the stored
//     row is read, which covers the named mutations and a raw write alike;
//   - component/emailrules asks StoredJobRefusal itself before it arms or
//     retires a rule, so a refused call writes no version of the rule's bundle
//     and leaves the rule's row saying what it said.
//
// EVERY write to such a kind is refused, a change or a pause as well as a
// create, and so is turning an automation off. The kinds are not kept by
// destination, so a deployable's session can read the person's MemQL OS rows;
// letting it change one would switch MemQL OS work on or off from outside it,
// and a rule that told a pause from a resume by its payload would be a rule
// about payloads. The person manages their standing work where it runs.
//
// WHAT THIS IS NOT. The alternative is to record where a job was set up and
// stand its later runs there. That makes the sweep and the scheduler
// destination-aware and gives these kinds a stamp of their own; it is a design
// of its own and is not built. KNOWN LIMITATION, on purpose: a deployable has
// no standing work and no automations of its own, and a person cannot stop one
// from a deployable's page.
//
// NOT A STORED JOB: a row the engine does work for on its own schedule, with
// words the engine chose (a knowledge domain's refresh, the Library's reading
// of a file, a pipeline's run). Nothing a person wrote there is carried out as
// an instruction, those kinds are not kept by destination, and the work is
// opened where the engine's sweep stands, which is MemQL OS.
//
// The cluster's own writes are untouched: the sweep recording an evaluation,
// a rule recording that it fired and the intake's writes run on contexts that
// stand in no deployable.
//
// Tests: work_stored_jobs_test.go (arming an automation),
// work_stored_jobs_retire_test.go (turning one off),
// work_stored_jobs_db_test.go (a responsibility and an email rule, against
// stored rows), component/emailrules deployable_session_test.go.

// ErrStoredJobInMemQLOS is the refusal a call acting in a deployable gets when
// it sets up, changes or stops a stored job.
var ErrStoredJobInMemQLOS = errors.New("Standing work and automations are set up from MemQL OS, and this session is for a deployable. Open MemQL OS to do this.")

// storedJobConcepts are the kinds whose rows ARE stored jobs: written by a
// person, read later by the engine when it fires them as their owner. An
// authored bundle is not here because writing its rows arms nothing; its
// activation is the act, and is asked there.
var storedJobConcepts = map[string]bool{
	"v1:planner:responsibility": true,
	"v1:campaigns:emailRule":    true,
}

// StoredJobRefusal answers ErrStoredJobInMemQLOS for a call acting in a
// deployable, and nil for MemQL OS and for a context with no actor. Exported
// for a component that manages a stored job through more than one write, so it
// can refuse before the first of them.
func StoredJobRefusal(ctx context.Context) error {
	if currentWorkScope(ctx) != "" {
		return ErrStoredJobInMemQLOS
	}
	return nil
}

// guardStoredJobWrite is executeWrite's half of the rule: a write to a kind
// whose rows are stored jobs, from a call acting in a deployable, is refused.
func guardStoredJobWrite(ctx context.Context, concept string) error {
	if !storedJobConcepts[concept] {
		return nil
	}
	return StoredJobRefusal(ctx)
}
