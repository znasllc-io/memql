package memql

// ROWS WITH NO ACCOUNT, ON THE WRITE PATH (client approval design,
// docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md,
// step 3; Task D3 of the plan for steps 2 to 4).
//
// A leftover (unplaced_rows.go) is admitted only for the person the row names
// as its owner, for the primary owner and for the cluster acting for itself. A
// cut read is half of that. Somebody a read does not show the row to must not
// change it either, and a write is also the one way to TAKE a leftover (name
// yourself its owner) or to PLACE it (name an account), which the rule leaves
// to its owner and the primary owner until the Accounts app places it.
//
// THE ONE ANSWER. A write onto an existing row asks the read's own row half
// (unplacedRowAllowed) of the row as stored: its payload and the time its
// newest version was written, both from the one read the write already makes
// (loadPriorRow). The row half decides on the request's one snapshot of the
// job's progress (unplacedRequest), the snapshot a read in the same request
// decides on, so a read and a write answer one row alike
// (TestTheWriteAndTheReadAgree). A refusal is ErrUnplacedRowRefused.
//
// BEFORE THE MERGE, for the row-authz guard's reason (guardRowAuthzWrite):
// after the read-merge the caller's delta is the row. A delta that names the
// caller as its owner or names an account would make the row one the rule
// admits, and the write would pass the rule it is changing. It is asked
// directly after the guard, so a caller the kind's own tier refuses is given
// the tier's answer.
//
// NO ESCAPE FOR A PERSON. Internal origin says trusted Go is writing, not for
// whom: the actor is still the person, and work the server does in a person's
// name is that person's. The cluster owner's escape is about the kind's tier.
// So neither lifts the rule for anybody it binds, as neither lifts the client
// boundary (contentWriteAllowed). Who it does not bind is unplacedReaderExempt's
// answer alone: the cluster acting for itself (no actor, synthetic and system
// actors, connectors, the operator credential) and the primary owner in any
// context.
//
// A CREATE IS NOT JUDGED. A row that does not exist yet has no version the job
// could have judged: a new row with no account is fresh by definition.
//
// AN EDIT RE-OPENS A LEFTOVER UNTIL THE NEXT PASS. A write its owner, the
// primary owner or the cluster makes gives the row a version newer than the
// job's last look, so the row reads and writes as an unjudged row until the
// job's next pass judges it again. That is what judging each row by its own
// newest version costs, and it is the read's behaviour too, not a second rule.
//
// A CALLER THAT MUST KNOW BEFORE IT WRITES asks UnplacedRowWriteRefusal. A
// transfer of a leaver's rows (integrations/identity, transferRowOwnership)
// writes each row in the name of the cluster owner who runs it, under internal
// origin, so run by an owner-role person who is not the primary owner it meets
// this rule at every leftover of the leaver's. It asks before each write and
// leaves such a row where it is, listed with its reason (unplaced_row), as it
// leaves a row the client boundary refuses. It used to stop at the first one,
// with the rows before it moved and no audit entry.
//
// KNOWN LIMITS, stated rather than built:
//
//   - MayWriteRow answers the row-authz guard alone, and so does not ask this
//     rule. Its one caller (Connect Shopify) asks it about a site, a stated
//     kind the rule does not cover.
//
// Regression tests: unplaced_rows_writes_db_test.go,
// unplaced_rows_write_refusal_db_test.go.

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

// ErrUnplacedRowRefused refuses a change to a leftover by somebody the rule
// binds who is not its owner (unplacedWriteAllowed).
var ErrUnplacedRowRefused = errors.New("unplaced_row_refused: this record belongs to no account yet, so only its owner and the cluster's owner can change it until it is placed in one")

// unplacedWriteAllowed is the rule's write half: may this caller change the
// stored row? executeWrite asks it of every write onto an existing row, after
// the row-authz guard and before the read-merge. prior is the row as stored
// and priorCreatedAt the time its newest version was written (loadPriorRow).
//
// It is the read's row half asked of that row (file header), and nothing else:
// no rule of its own about roles, accounts or origins, which would let a write
// and a read of one row come to different answers.
//
// A kind the rule is not in force for returns before the row is rendered. The
// row half would answer true for it all the same (unplacedPredicate is then the
// constant true), so this only spares the rendering on every write while
// recording is off and on every kind the rule does not cover.
func (e *MemQLEngine) unplacedWriteAllowed(ctx context.Context, concept, id string, prior map[string]any, priorCreatedAt time.Time) error {
	// The request's memo, installed when the caller has none (a direct call):
	// the row half reaches the engine through it (contentEngine) and takes the
	// request's one snapshot from it.
	ctx = contextWithAccountScopeMemo(ctx, e)
	if _, inForce := e.unplacedRuleApplies(ctx, concept); !inForce {
		return nil
	}
	payload, err := json.Marshal(prior)
	if err != nil {
		// Unreachable for a row that came out of the store as JSON. A row that
		// cannot be rendered is judged as one that records nothing: its age
		// alone decides, so a leftover is refused and a fresh row is not.
		payload = []byte("{}")
	}
	if !unplacedRowAllowed(ctx, memorynodes.MemoryNode{ID: id, Concept: concept, CreatedAt: priorCreatedAt, Payload: payload}) {
		return ErrUnplacedRowRefused
	}
	return nil
}

// UnplacedRowWriteRefusal is the rule's write half for a caller that must know
// before it writes: a transfer of a leaver's rows leaves a leftover the rule
// refuses the person running it, and lists it, rather than stopping there
// (file header). It answers ErrUnplacedRowRefused exactly when a write onto
// the stored row would be refused by this rule, and nil otherwise; nil says
// only that this rule does not refuse it, and the rest of executeWrite still
// decides the write (TestUnplacedRowWriteRefusalIsWhatTheWriteReturns).
//
// IT READS THE ROW AS THE WRITE DOES, rather than taking the caller's copy as
// ClientBoundaryWriteRefusal does: this rule judges a row by the time its
// newest version was written, and the write's own read (loadPriorRow) counts
// an observation stored outside the versioned table (a pipeline run's lease
// renewal), which a caller reading the versioned table alone would not see.
// It then asks unplacedWriteAllowed, the function executeWrite asks, on one
// snapshot of the rule's state. The read happens only where the rule is in
// force, so a node that does not record accounts pays nothing.
//
// A row that is not stored, and a read that fails, answer nil: the write makes
// the same read, so its failure, or this rule's refusal on a row stored since,
// still stops that write, and an answer of nil can never let through a write
// the rule refuses.
func (e *MemQLEngine) UnplacedRowWriteRefusal(ctx context.Context, concept, id string) error {
	if e == nil {
		return nil
	}
	concept, id = strings.TrimSpace(concept), strings.TrimSpace(id)
	ctx = contextWithAccountScopeMemo(ctx, e)
	if _, inForce := e.unplacedRuleApplies(ctx, concept); !inForce {
		return nil
	}
	conceptMeta, err := memorynodes.Get(concept)
	if err != nil || conceptMeta == nil {
		return nil
	}
	prior, priorCreatedAt, exists, err := e.loadPriorRow(ctx, conceptMeta, id)
	if err != nil || !exists {
		return nil
	}
	return e.unplacedWriteAllowed(ctx, concept, id, prior, priorCreatedAt)
}
