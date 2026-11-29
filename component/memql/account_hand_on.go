package memql

// THE ACCOUNT OWNER HAND-ON'S INTENT QUEUE (client approval design, step 1,
// Task A3). What passes, and the write that passes it, are in
// account_row_pass.go; this file is what makes a hand-on survive a crash, a
// timeout or a replica change: an intent row written with the removal, and
// the runs that work it until it is done.
//
// A FAILING INTENT BACKS OFF. An intent that cannot finish (an account with no
// owner to receive, a row that keeps refusing its write) records the attempt
// and is not taken again until 30 seconds doubled per failure have passed, at
// most an hour. Runs select only due intents, ordered by when they fall due,
// so a stuck intent neither blocks the ones behind it nor runs again inside
// every later removal.
//
// Regression tests (account_row_pass_db_test.go):
// TestTheHandOnIntentIsWrittenWithTheRemovalAndDone,
// TestAFailingHandOnBacksOffAndBlocksNothing,
// TestALongFailingHandOnStillBacksOffAnHour,
// TestAnOpenHandOnIsFinishedOnTheOtherEngine,
// TestAPersonAddedBackBeforeTheRunKeepsTheirRows,
// TestAnArchivedAccountsHandOnCompletesWithNothingMoved,
// TestTwoEnginesHandOnEachRowOnce,
// TestTheRequestPathLeavesAnotherAccountsIntent,
// TestARemovalWithTheTableMissingStillHandsTheRowsOn.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/uptrace/bun"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

// accountHandOnRunTimeout bounds the run right after a removal commits. The
// access operation's own deadline (15 seconds) covers its transaction and is
// nearly spent by then; an intent this run does not finish stays open.
const accountHandOnRunTimeout = 30 * time.Second

// accountHandOnBatch is the most intents one run takes.
const accountHandOnBatch = 20

// accountHandOnErrorLimit is how much of a failure last_error keeps.
const accountHandOnErrorLimit = 500

// isUndefinedTable reports Postgres' undefined_table (42P01): the hand-on
// table not created yet. Read from the error's SQLSTATE, never its message, so
// another "does not exist" (a column, a function) is not mistaken for it.
func isUndefinedTable(err error) bool { return sqlState(err) == "42P01" }

// removedFromAccount is the people an access change took out of a client
// account's own group, by removal or by leaving, bare and once each.
//
// Only the account's own group (acct-<account>) counts: a removal from a
// custom group is not a removal from the account, since the person still
// belongs to it. The primary account answers nobody: primary staff are in it
// by their cluster role, and what they own there is the cluster's to keep.
func removedFromAccount(accountID string, written []memorynodes.Node) []string {
	accountID = BareShortId(accountID)
	if accountID == "" || accountID == "self" {
		return nil
	}
	removed := []string{}
	seen := map[string]bool{}
	for _, node := range written {
		if node.Concept != conceptIdentityGroupMembership {
			continue
		}
		var p map[string]any
		if json.Unmarshal(node.Payload, &p) != nil {
			continue
		}
		person := BareShortId(stringFromAny(p["userId"]))
		if BareShortId(stringFromAny(p["groupId"])) != "acct-"+accountID || stringFromAny(p["status"]) != "removed" || person == "" || seen[person] {
			continue
		}
		seen[person] = true
		removed = append(removed, person)
	}
	return removed
}

// recordAccountHandOns writes one open intent per removed person inside the
// access transaction, so the intent commits with the removal or not at all,
// and reports whether it recorded them.
//
// A node of this release can serve before the migration job has created the
// table. The insert therefore sits in a savepoint: a missing table rolls back
// to it, is logged once for the call, and answers false, and the caller hands
// the rows on directly after its commit (the removal is the authority
// decision; refusing it for want of bookkeeping would be the worse failure).
// Any other error fails the change, because a removal whose intent was meant
// to be written and was not is exactly the silent loss this table exists to
// prevent.
func (e *MemQLEngine) recordAccountHandOns(ctx context.Context, tx bun.Tx, accountID string, people []string) (bool, error) {
	if len(people) == 0 {
		return true, nil
	}
	if _, err := tx.ExecContext(ctx, "SAVEPOINT account_hand_on"); err != nil {
		return false, err
	}
	for _, person := range people {
		_, err := tx.ExecContext(ctx, `INSERT INTO account_owner_hand_on (account_id, from_user_id, requested_at) VALUES (?, ?, clock_timestamp())`, BareShortId(accountID), person)
		if err == nil {
			continue
		}
		if !isUndefinedTable(err) {
			return false, fmt.Errorf("account_hand_on: recording the hand-on for %s: %w", person, err)
		}
		if _, rbErr := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT account_hand_on"); rbErr != nil {
			return false, rbErr
		}
		e.accountRowPassLogger().Warn("the account owner hand-on table is not there yet (migration pending); the rows are handed on directly after the removal commits",
			slog.String("account", BareShortId(accountID)), slog.Any("people", people))
		return false, nil
	}
	_, err := tx.ExecContext(ctx, "RELEASE SAVEPOINT account_hand_on")
	return err == nil, err
}

// RunPendingAccountHandOns works the due hand-on intents of every account and
// answers how many it completed. A later task's background runner calls it on
// every tick; nothing in this package starts one.
func (e *MemQLEngine) RunPendingAccountHandOns(ctx context.Context) (done int, err error) {
	return e.runPendingAccountHandOns(ctx, "")
}

// runPendingAccountHandOns works up to accountHandOnBatch due intents, of one
// account or of every account when accountID is empty (the request path asks
// for its own account only: a person's removal should not pay for other
// accounts' backlog). The batch is taken FOR UPDATE SKIP LOCKED in one
// transaction, so two replicas never work the same intent. For each it loads
// the account's state afresh: an account no longer active, or a person back
// in it, completes the intent with nothing moved; otherwise the person's rows
// pass to the account's CURRENT owner. An intent whose work failed, or whose
// account has no owner to receive, stays open and backs off (the file
// header), and the loop goes on. A missing table answers 0, nil.
//
// WHAT IS DURABLE. Every intent is worked inside a savepoint of its own, so a
// SQL error while working ONE (a failed read of its account's state, a failed
// bookkeeping update) rolls back only that intent's bookkeeping and the batch
// goes on: the done_at and rows_moved of intents finished earlier in it, and
// the backoff recorded for intents that failed, commit with the batch. An
// intent whose own bookkeeping failed stays as it was (open, due) and is
// counted in the joined error. The row writes themselves are NOT in this
// transaction: passAccountRows writes through e.Execute on its own
// connections, so a row it handed on stays handed on whatever happens to the
// intent's bookkeeping, and a later run of the same intent finds nothing left
// to move (rows_moved then reads 0). A context that has expired ends the run:
// its statements fail, nothing of the batch commits, and every intent of it
// stays as it was for the next run.
func (e *MemQLEngine) runPendingAccountHandOns(ctx context.Context, accountID string) (done int, err error) {
	if e == nil || e.database() == nil {
		return 0, nil
	}
	accountID = BareShortId(accountID)
	var failures []error
	err = e.database().RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		type intent struct {
			Account string    `bun:"account_id"`
			Person  string    `bun:"from_user_id"`
			At      time.Time `bun:"requested_at"`
		}
		var intents []intent
		if err := tx.NewRaw(`SELECT account_id, from_user_id, requested_at FROM account_owner_hand_on
			WHERE done_at IS NULL AND next_attempt_at <= now() AND (? = '' OR account_id = ?)
			ORDER BY next_attempt_at, requested_at LIMIT ? FOR UPDATE SKIP LOCKED`, accountID, accountID, accountHandOnBatch).Scan(ctx, &intents); err != nil {
			if isUndefinedTable(err) {
				return nil
			}
			return err
		}
		for _, in := range intents {
			finished, err := e.workAccountHandOnInSavepoint(ctx, tx, in.Account, in.Person, in.At)
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if err != nil {
				failures = append(failures, fmt.Errorf("%s/%s: %w", in.Account, in.Person, err))
			}
			if finished {
				done++
			}
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return done, errors.Join(failures...)
}

// workAccountHandOnInSavepoint works one intent inside a savepoint and
// records the outcome: done (finished true) or a backoff with last_error. A
// SQL error rolls back to the savepoint, so the run's transaction stays
// usable; the backoff is then recorded on the clean savepoint, and if even
// that fails the intent is left as it was. The answer's error is the work's
// failure (or the bookkeeping's), for the run's joined error.
func (e *MemQLEngine) workAccountHandOnInSavepoint(ctx context.Context, tx bun.Tx, account, person string, at time.Time) (finished bool, err error) {
	if _, err := tx.ExecContext(ctx, "SAVEPOINT account_hand_on_intent"); err != nil {
		return false, err
	}
	rollback := func() error {
		_, err := tx.ExecContext(ctx, "ROLLBACK TO SAVEPOINT account_hand_on_intent")
		return err
	}
	moved, workErr := e.workAccountHandOn(ctx, tx, account, person)
	if workErr == nil {
		_, workErr = tx.ExecContext(ctx, `UPDATE account_owner_hand_on SET done_at = clock_timestamp(), rows_moved = ?
			WHERE account_id = ? AND from_user_id = ? AND requested_at = ?`, moved, account, person, at)
		if workErr == nil {
			_, err := tx.ExecContext(ctx, "RELEASE SAVEPOINT account_hand_on_intent")
			return err == nil, err
		}
	}
	// The work or its completion failed. Roll back to the savepoint, which
	// clears an aborted transaction, and record the backoff there.
	if err := rollback(); err != nil {
		return false, errors.Join(workErr, err)
	}
	text := workErr.Error()
	if len(text) > accountHandOnErrorLimit {
		text = text[:accountHandOnErrorLimit]
	}
	// The exponent is capped at 7 (30 s * 2^7 = 64 min, so the hour cap
	// decides): least() evaluates both arguments, and 30 s * 2^39 is out of
	// interval range, which would fail this update for every intent that has
	// failed for about 33 hours.
	if _, err := tx.ExecContext(ctx, `UPDATE account_owner_hand_on SET attempts = attempts + 1,
		next_attempt_at = now() + least(interval '30 seconds' * power(2, least(attempts, 7)), interval '1 hour'), last_error = ?
		WHERE account_id = ? AND from_user_id = ? AND requested_at = ?`, text, account, person, at); err != nil {
		if rbErr := rollback(); rbErr != nil {
			return false, errors.Join(workErr, err, rbErr)
		}
		return false, errors.Join(workErr, err)
	}
	if _, err := tx.ExecContext(ctx, "RELEASE SAVEPOINT account_hand_on_intent"); err != nil {
		return false, errors.Join(workErr, err)
	}
	return false, workErr
}

// workAccountHandOn decides and carries out one intent, answering the rows
// moved, or an error that leaves the intent open.
func (e *MemQLEngine) workAccountHandOn(ctx context.Context, tx bun.Tx, accountID, person string) (int, error) {
	s, err := loadAccountAccess(ctx, tx, accountID)
	switch {
	case errors.Is(err, errAccountUnavailable):
		// The account is gone or archived: nobody is left to receive, and
		// nothing will be.
		return 0, nil
	case err != nil:
		return 0, err
	case s.inAccount(person) != "":
		// Back in the account before the hand-on ran: their things are
		// theirs again.
		return 0, nil
	case s.owner() == "":
		return 0, errors.New("account_owner_required: the account has no owner to receive")
	}
	return e.passAccountRows(ctx, accountID, person, s.owner())
}

// passRemovedRowsDirectly hands the removed people's rows on without an
// intent, for a removal made while the hand-on table is missing
// (recordAccountHandOns answered false). It runs after the commit, so only a
// crash between the commit and these writes loses the hand-on; a failure is
// logged with the account and the person. The owner is read afresh, as a run
// would.
func (e *MemQLEngine) passRemovedRowsDirectly(ctx context.Context, accountID string, people []string) {
	s, err := loadAccountAccess(ctx, e.database(), accountID)
	switch {
	case errors.Is(err, errAccountUnavailable):
		// Archived or gone between the commit and here: nothing to do, as
		// the queue treats it.
		e.accountRowPassLogger().Info("a removed member's rows were not handed on: the account is no longer active",
			slog.String("account", accountID), slog.Any("people", people))
		return
	case err != nil:
		e.accountRowPassLogger().Error("a removed member's rows were not handed on: the account's state could not be read",
			slog.String("account", accountID), slog.Any("people", people), slog.Any("error", err))
		return
	case s.owner() == "":
		e.accountRowPassLogger().Error("a removed member's rows were not handed on: the account has no owner to receive",
			slog.String("account", accountID), slog.Any("people", people))
		return
	}
	for _, person := range people {
		if s.inAccount(person) != "" {
			continue
		}
		if moved, err := e.passAccountRows(ctx, accountID, person, s.owner()); err != nil {
			e.accountRowPassLogger().Error("a removed member's rows did not all pass to the account's owner",
				slog.String("account", accountID), slog.String("person", person), slog.Int("moved", moved), slog.Any("error", err))
		}
	}
}
