package memql

import (
	"context"
	"errors"
	"fmt"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

// WorkRunRecoveryScope resolves only a destination for the detached dispatcher.
// The event supplies hints. The latest durable version must name this exact
// run and owner before any worker can use its scope to reload the journal.
// staged-data: GATE -- this lookup grants no row access. The dispatcher's next
// read uses the ordinary owner and staged-data rules in the resolved scope.
func (e *MemQLEngine) WorkRunRecoveryScope(ctx context.Context, runID, owner string) (string, error) {
	if ac, ok := auth.AccessFromContext(ctx); ok && !auth.IsMaintenancePrincipal(ac) {
		return "", errors.New("work scope recovery requires a detached worker")
	}
	return e.storedWorkDestination(ctx, conceptWorkRun, runID, owner)
}

// conceptAskConversation is a person's conversation with Ask, one of the kinds
// kept by Work destination (workScopedConcepts).
const conceptAskConversation = "v1:os:askConversation"

// WorkRowDestination answers the Work destination a stored run or conversation
// is kept in ("" is MemQL OS), for the cluster's own work on that one row.
//
// WHY IT EXISTS. Work is kept apart by destination, and a person acts in the
// one they signed in to. The cluster's own work on a row has no sign-in to go
// by. The engine's completion triggers (the answer check of a finished run,
// the indexing of a conversation's memory) and the computer-use kill switch
// start from an event, on a context with no destination, which is MemQL OS; a
// row kept in a deployable is unreadable from there. So each of them did
// nothing for a deployable's row, or failed, on every such row. They ask here
// where the row is, then act there as its owner.
//
// WHO MAY ASK: the cluster acting for itself -- a context with no actor (a
// detached worker), or a synthetic one (an automation's actor, the maintenance
// principal). A person is refused, borrowed for a piece of work or not: where
// a person acts was decided at sign-in, and an answer here would be a way to
// act somewhere else.
//
// WHAT IT GRANTS: nothing. The answer is one string, about a row whose id and
// owner the caller already named, and the read that follows runs under the
// ordinary owner rules in that destination.
// staged-data: GATE -- as for WorkRunRecoveryScope above.
//
// A ROW THAT IS NOT FOUND IS AN ERROR, never "". The empty destination is an
// answer (MemQL OS), and a caller handed it for a row that is not the named
// owner's would go on to read that person's MemQL OS work.
//
// Only a run or a conversation is resolved: both name their owner in
// ownerUserId, and they are the rows this work starts from. Add a kind with
// the handler that needs it.
//
// Regression tests: work_row_destination_db_test.go.
func (e *MemQLEngine) WorkRowDestination(ctx context.Context, concept, id, owner string) (string, error) {
	if ac, ok := auth.AccessFromContext(ctx); ok && ac != nil && !ac.Synthetic {
		return "", errors.New("a stored Work row's destination is resolved only for the cluster's own work; a person acts where they signed in")
	}
	if concept != conceptWorkRun && concept != conceptAskConversation {
		return "", fmt.Errorf("the Work destination of a %q row is not resolved here: only a run or a conversation is", concept)
	}
	return e.storedWorkDestination(ctx, concept, id, owner)
}

// storedWorkDestination reads the destination stamp of one row's newest
// version, held to the kind and the owner the caller named. No row is
// sql.ErrNoRows.
//
// staged-data: GATE -- the read releases one string, the destination, of a row
// whose id and owner the caller already named, and nothing else of the row.
// Its two callers above say who may ask. What they read next runs under the
// ordinary owner and staged-data rules in that destination.
//
// Spelled as a model read so the read-site sweep finds it; validateWorkParents
// (work_scope.go) says why.
func (e *MemQLEngine) storedWorkDestination(ctx context.Context, concept, rowID, owner string) (string, error) {
	if BareShortId(owner) == "" {
		return "", errors.New("a stored Work row's destination is resolved for a named owner")
	}
	id, err := resolveFullId(rowID, concept)
	if err != nil {
		return "", err
	}
	var scope string
	err = e.database().NewSelect().Model((*memorynodes.MemoryNode)(nil)).
		ModelTableExpr("public.memql_latest_node(?::text, NULL::timestamptz) AS mn", id).
		ColumnExpr("COALESCE(mn.payload->>'workScope','')").
		// A second lock: the id already carries its kind (resolveFullId
		// refuses another kind's id), and the stored kind is asked as well.
		Where("mn.concept=?", concept).
		Where("mn.payload->>'ownerUserId' IN (?,?)", BareShortId(owner), "v1:identity:user:"+BareShortId(owner)).
		Scan(ctx, &scope)
	return scope, err
}
