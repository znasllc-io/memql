package work

import (
	"errors"
	"sync"

	"github.com/znasllc-io/memql/component/auth"
)

// authority_notes.go -- how loudly a failure that stops the sweep acting on
// one run (restoring its authority, deciding its Apps recovery) is reported.
//
// ONCE PER RUN, NOT ONCE PER PASS (2026-11-29). The sweep, and the retry and
// remedy paths it serves, restore each in-flight run's owner before touching
// it, and a run whose owner cannot be restored is skipped. For a role-test
// persona whose test has ended that is PERMANENT: the run's recorded grant
// expired with the session (auth.ErrPersistedWorkAuthorityExpired), nothing
// may act as a persona without its live session, so no pass can resume or
// close the run. It was a WARN on every pass, every two minutes, for as long
// as the run stayed in flight -- 80 of them for four runs in the 40 minutes
// after the 2026-11-29 rollout. The first failure of each run (and of each
// path) on this process now WARNs, saying why when the cause is an expired
// grant; the same failure again is DEBUG; a different failure WARNs again; a
// run whose authority is restored is forgotten, so a later failure is news.
// A process restart reports each stranded run once more, which is the right
// frequency for a state an operator has to clear by hand.
//
// KNOWN LIMIT, NOT FIXED HERE: the stranded runs themselves. Closing a
// persona's work when its session ends would need a path that may write the
// persona's rows without its session, which the role-test gate exists to
// refuse; that is a decision for the owner, not a logging change.
//
// Test: TestSweepReportsAStrandedRunsAuthorityOncePerRun.

// authorityNotesMax bounds how many (path, run) failures a process
// remembers; past it the memory starts over and some are reported again.
const authorityNotesMax = 1024

type authorityNotes struct {
	mu   sync.Mutex
	last map[string]string // path + run -> the failure last reported
}

// noteRunFailure reports that msg's path failed for runId, at WARN the first
// time and at DEBUG while the failure is the same.
func (i *Integration) noteRunFailure(msg, runId string, err error) {
	key, text := msg+"\x1f"+runId, err.Error()
	i.authNotes.mu.Lock()
	if i.authNotes.last == nil || len(i.authNotes.last) >= authorityNotesMax {
		if _, known := i.authNotes.last[key]; !known {
			i.authNotes.last = map[string]string{}
		}
	}
	same := i.authNotes.last[key] == text
	i.authNotes.last[key] = text
	i.authNotes.mu.Unlock()

	args := []any{"run", runId, "error", err}
	if errors.Is(err, auth.ErrPersistedWorkAuthorityExpired) {
		args = append(args, "reason", "the grant this run was started under has expired; for a test persona nothing may act as it again, so no pass can resume or close the run")
	}
	if same {
		i.log().Debug(msg, args...)
		return
	}
	i.log().Warn(msg, append(args, "reported", "once per run on this node; again only if the failure changes")...)
}

// forgetRunFailure drops what noteRunFailure remembered for runId on msg's
// path, once that path succeeds for it.
func (i *Integration) forgetRunFailure(msg, runId string) {
	key := msg + "\x1f" + runId
	i.authNotes.mu.Lock()
	if _, known := i.authNotes.last[key]; known {
		delete(i.authNotes.last, key)
	}
	i.authNotes.mu.Unlock()
}
