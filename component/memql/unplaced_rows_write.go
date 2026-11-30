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
// KNOWN LIMITS, stated rather than built:
//
//   - MayWriteRow answers the row-authz guard alone, and so does not ask this
//     rule. Its one caller (Connect Shopify) asks it about a site, a stated
//     kind the rule does not cover.
//   - A transfer of a leaver's rows (integrations/identity,
//     transferRowOwnership) writes each row in the name of the cluster owner
//     who runs it, under internal origin. Run by an owner-role person who is
//     not the primary owner, it is refused at the first leftover of the
//     leaver's, and the rows it moved before that stay moved.
//
// Regression tests: unplaced_rows_writes_db_test.go.

import (
	"context"
	"encoding/json"
	"errors"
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
