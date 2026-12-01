package memql

// authority_tx.go -- who a person is and which client accounts they are in,
// read on the transaction that holds accountAuthorityLock when the caller asks
// under it (final fix wave FW-B item 2; review R2 minor 5).
//
// # Why
//
// A transaction holding accountAuthorityLock keeps one connection of the
// engine's request pool for as long as it holds the lock, and every writer of a
// user, account, group or membership row waits for that lock holding a
// connection of its own (changeAccountAccess, insertAuthorityNode, a placement,
// an acceptance). A read the lock holder then makes on ANOTHER connection of the
// same pool can find none free: with the shipped pool of four
// (MEMORY_NODES_DATABASE_MAX_OPEN_CONNS), three writers waiting on the lock
// leave nothing for it, and the holder waits for a connection while they wait
// for its lock, until their statement timeout (8 s) fails them, stalling every
// other request of that replica meanwhile. memql#6022 measured the same shape
// with write gates and gave them a pool of their own
// (component/database/gate_pool.go).
//
// So a lock holder that must ask who a person is under the lock puts its
// transaction on the context (contextWithAuthorityTx), and the two reads behind
// that question read through it: the person's stored role (storedUserRole) and
// the client accounts they are in (readClientAccountRoles). On the transaction
// they also see exactly what the lock protects: no change of a place commits
// while it is held, and every change committed before it was granted is
// visible to the transaction's next statement (READ COMMITTED).
//
// # Who sets it
//
// Only the row move (moveAccountRows), whose second ask of AccountBulkAccess
// and whose ask of each row's own account (judgeMoveRoot) run under the lock.
// Everything else that holds the lock reads the loaded account state through
// its own transaction already (loadAccountAccess). The context lives inside
// RunInTx's function and is dropped with it, so no read reaches a transaction
// that has ended.
//
// Tests: TestAMoveUnderTheAuthorityLockAsksOnItsOwnTransaction
// (account_move_pool_db_test.go), and TestAMoveSeesARemovalMadeWhileItWaited
// for the removal the reads must still see.

import (
	"context"

	"github.com/uptrace/bun"
)

// authorityTxKey carries the transaction that holds accountAuthorityLock.
type authorityTxKey struct{}

// contextWithAuthorityTx makes the authority reads on ctx read through tx (the
// file header says why). tx must hold accountAuthorityLock, and ctx must not
// outlive it.
func contextWithAuthorityTx(ctx context.Context, tx bun.Tx) context.Context {
	return context.WithValue(ctx, authorityTxKey{}, tx)
}

// authorityReader is the handle the authority reads use: the lock holder's
// transaction when ctx carries one, else the engine's pool, nil when there is
// neither.
func (e *MemQLEngine) authorityReader(ctx context.Context) bun.IDB {
	if tx, ok := ctx.Value(authorityTxKey{}).(bun.Tx); ok {
		return tx
	}
	if e == nil {
		return nil
	}
	if db := e.database(); db != nil {
		return db
	}
	return nil
}
