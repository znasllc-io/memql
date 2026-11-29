package memql

// THE CLIENT BOUNDARY'S ONE-TIME PASS (client approval design,
// docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md,
// step 1).
//
// Primary staff will reach a client account only when that account admitted
// them. An installation that is already running has to be made ready for that
// boundary once, before it exists:
//
//   - the primary account names its owner, so namedPrimaryOwner answers and
//     the store stands that person in for every client account primary staff
//     create (account_stand_in.go);
//   - no client account is owned by primary staff below the owner: its Owner
//     is the person who admits primary staff, so such an owner would admit
//     themselves (design D15);
//   - the primary people who already work in a client account are in it
//     (design D12): a membership they hold there counts as it stands, and
//     somebody who built something there and has no membership row at all is
//     placed as a Developer.
//
// It reads nobody's access and takes nobody's away: it only writes the places
// that keep today's reach. The one owner it moves is a client account's own
// (rule 1 below). It changes the owner of nothing anybody built
// (account_built_kinds.go says why nothing does).
//
// NOTHING STARTS IT YET. The second half of this work gives the cluster owner
// an action that previews the pass and runs it; until then nothing calls
// RunClientBoundaryPass outside tests.
//
// WHO IS PLACED, AND WHO IS NOT. For every active client account:
//
//  1. An owner who is primary staff below the owner gives the account to the
//     primary owner and keeps a Developer place of origin boundary.
//  2. EXISTING PLACES COUNT AS THEY STAND. An active membership of a primary
//     person in the account's own group that does not count (nobody in the
//     account approved it and no counted origin wrote it: it was written from
//     outside the account, or before approvals were recorded) is appended
//     again with origin boundary and nothing else changed. Its role is NOT
//     raised, even for somebody who built something there: the pass records
//     the place a person has, it does not choose one. A row that carries no
//     role is left without one and counts as Viewer, as role() reads it.
//  3. A BUILDER WITH NO ROW IS PLACED AS A DEVELOPER. A primary person with no
//     membership row at all in the account's own group who owns a newest row
//     of a built kind recorded under the account gets a Developer membership
//     of origin boundary: they worked there through the standing staff rule
//     alone, and Developer is what that rule let them act as.
//  4. SOMEBODY THE ACCOUNT REMOVED IS LEFT OUT. A row whose status is removed
//     is the account's own decision. The person is not put back and nothing
//     else is done about them: what they built there keeps them as its owner
//     and keeps running.
//
// THE NOTICE. A client account's owner is told who from the primary side the
// pass placed or made count in it (client_boundary_notice; the design's step 2
// sends it). Only an owner who is an active person and not primary staff: the
// primary owner needs no notice of their own staff, and an account whose
// owner is missing or inactive has nobody to tell.
//
// THE WALK FIRST, THEN THE LOCKS. Finding who built something in each account
// walks the account index kind by kind and needs no lock, so it is done first,
// in a read-only transaction (clientBoundaryBuilders). The writing transaction
// then takes the pass's own try-lock and the account authority lock, reads the
// completion record and every account, person and membership AGAIN, and
// writes. The authority lock, which every identity write in the cluster waits
// on, is therefore held for one identity load and the writes, never for the
// walk. The price, by construction and pinned by no test: a built row written
// between the walk and the lock is not seen, and its owner is not placed by
// this pass. A person the walk found who has a membership row by the time the
// lock is held is judged by that row (rules 2 and 4) and never placed over it
// (TestThePassReadsRowsBeforeItLocks).
//
// ONE TRANSACTION WRITES. Every write and the completion record commit
// together, so a pass that was stopped half way left nothing and runs again
// from the start, deciding afresh from rows
// (TestAPassThatFailsHalfWayLeavesNothing). One thing stops it every time: a
// membership row the concept's own schema refuses, such as one a direct insert
// left with a role the concept does not declare. Appending it "as it stands"
// is refused like any other write of it, the pass fails naming the account,
// and it stays not done until that row is repaired. A row written through the
// engine carries a role the concept declares, or none.
//
// TWO NODES. The try-lock makes one caller do the work while another answers
// "not done" at once, instead of queueing behind it on accountAuthorityLock.
// The completion record is read again under both locks, because a node that
// finished between this node's first look and its lock has already done
// everything.
//
// WHAT IS HELD UNDER THE LOCK. One identity load (every user, group,
// membership, invitation and grant), the account rows and the writes. That is
// the part to measure on data the size of a large installation before its
// owner runs the pass there: while it lasts, every identity write waits.
//
// WAITING FOR AN OWNER. A cluster whose primary account names nobody and has
// no single active owner, or names somebody who is not an active user holding
// the owner role, has nobody to give a client account to. The pass then writes
// nothing and answers clientBoundaryNoOwner.
//
// Regression tests: client_boundary_pass_db_test.go.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"time"

	"github.com/uptrace/bun"
	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/core/id"
)

// clientBoundaryPassLock is the pass's own lock: the account authority
// lock's class (1297173610) with its own key, so it can never be the same
// lock as accountAuthorityLock (key 0).
const clientBoundaryPassLock = `SELECT pg_try_advisory_xact_lock(1297173610, 1)`

// clientBoundaryPassDone reports whether the pass has completed on this
// installation. No row is "not yet": the migration inserts one, and the
// completion upserts it anyway.
func clientBoundaryPassDone(ctx context.Context, db bun.IDB) (bool, error) {
	var completed []time.Time
	if err := db.NewRaw(`SELECT pass_completed_at FROM client_boundary_state WHERE id AND pass_completed_at IS NOT NULL`).Scan(ctx, &completed); err != nil {
		return false, err
	}
	return len(completed) > 0, nil
}

// clientBoundaryOutcome is why a pass that did not fail answered as it did.
// Both "not done" answers mean "ask again", but only one is something a person
// can act on, so a caller that has to say why the pass has not run tells them
// apart.
type clientBoundaryOutcome string

const (
	clientBoundaryDone    clientBoundaryOutcome = "done"
	clientBoundaryBusy    clientBoundaryOutcome = "busy"     // another node holds the pass's lock
	clientBoundaryNoOwner clientBoundaryOutcome = "no-owner" // nobody to give a client account to
)

// clientBoundaryTally is what one run changed, in counts. It is what the run's
// log line says: enough for an operator to see how much moved, and no names,
// because who is in which client's account does not belong in a log.
type clientBoundaryTally struct {
	ownerNamed bool // the primary account's row was given its owner
	moved      int  // client accounts that passed to the primary owner
	counted    int  // memberships made to count as they stand
	placed     int  // builders with no row placed as Developer
	notices    int  // notices written for a client account's owner
}

func (t clientBoundaryTally) changedAnything() bool {
	return t.ownerNamed || t.moved+t.counted+t.placed+t.notices > 0
}

// RunClientBoundaryPass runs the one-time pass and answers whether it is
// done on this installation.
//
//   - true, nil: done, now or by an earlier call on any node; nothing written.
//   - false, nil: not done and not failed. Another node holds the pass's lock,
//     or the cluster has no owner to give a client account to (the file
//     header says which clusters those are): nothing is written and the
//     caller asks again.
//   - false, err: failed, nothing written. A missing table is an error too: a
//     node of this release can serve before the migration job has created
//     client_boundary_state.
//
// Nothing calls it outside tests yet (the file header).
func (e *MemQLEngine) RunClientBoundaryPass(ctx context.Context) (done bool, err error) {
	outcome, err := e.runClientBoundaryPass(ctx)
	return outcome == clientBoundaryDone, err
}

// runClientBoundaryPass is RunClientBoundaryPass with the reason for a "not
// done" answer.
func (e *MemQLEngine) runClientBoundaryPass(ctx context.Context) (clientBoundaryOutcome, error) {
	if e == nil || e.database() == nil {
		return "", errors.New("client_boundary_unavailable: no database")
	}
	db := e.database()
	if done, err := clientBoundaryPassDone(ctx, db); err != nil || done {
		if done {
			return clientBoundaryDone, nil
		}
		return "", err
	}
	// The walk that needs no lock, before any lock is taken (file header).
	builders, err := clientBoundaryBuilders(ctx, db)
	if err != nil {
		return "", err
	}
	outcome := clientBoundaryBusy
	var written []memorynodes.Node
	var tally clientBoundaryTally
	err = db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var locked bool
		if err := tx.QueryRowContext(ctx, clientBoundaryPassLock).Scan(&locked); err != nil {
			return err
		}
		if !locked {
			return nil
		}
		if _, err := tx.ExecContext(ctx, accountAuthorityLock); err != nil {
			return err
		}
		finished, err := clientBoundaryPassDone(ctx, tx)
		if err != nil {
			return err
		}
		if finished {
			outcome = clientBoundaryDone
			return nil
		}
		var did bool
		written, tally, did, err = e.clientBoundaryPassInTx(ctx, tx, builders)
		if err != nil || !did {
			written, tally = nil, clientBoundaryTally{}
			outcome = clientBoundaryNoOwner
			return err
		}
		outcome = clientBoundaryDone
		_, err = tx.ExecContext(ctx, `INSERT INTO client_boundary_state (id, pass_completed_at) VALUES (true, clock_timestamp())
			ON CONFLICT (id) DO UPDATE SET pass_completed_at = EXCLUDED.pass_completed_at`)
		return err
	})
	if err != nil {
		return "", err
	}
	// After the commit, never before: a reader woken by the eviction or the
	// event would otherwise cache rows the transaction had not made visible
	// (announceAccountAccessWrites).
	e.announceAccountAccessWrites(ctx, "", written)
	// One line for a run that changed something, in counts only. The pass runs
	// once and nobody watches it happen, so without this line nothing says
	// afterwards how much it moved; a run that found nothing to do says
	// nothing.
	if tally.changedAnything() && e.Component != nil && e.Logger != nil {
		e.Logger.Info("client boundary pass ran",
			slog.Bool("primaryOwnerNamed", tally.ownerNamed),
			slog.Int("accountsMovedToThePrimaryOwner", tally.moved),
			slog.Int("membershipsMadeToCount", tally.counted),
			slog.Int("peoplePlaced", tally.placed),
			slog.Int("noticesWritten", tally.notices))
	}
	return outcome, nil
}

// clientBoundaryBuilders is the walk: for every active client account, the
// people who own a newest row of a built kind recorded under it, bare and
// sorted. Read-only and under no lock (the file header says why it comes
// first). It answers people, not primary people: who is primary staff is
// decided later, from the people read under the lock.
func clientBoundaryBuilders(ctx context.Context, db *bun.DB) (map[string][]string, error) {
	builders := map[string][]string{}
	err := db.RunInTx(ctx, &sql.TxOptions{ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		accounts, err := authorityRows(ctx, tx, conceptAccount)
		if err != nil {
			return err
		}
		for _, account := range accounts {
			accountID := BareShortId(account.ID)
			if accountID == "self" || stringFromAny(accountRowPayload(account)["status"]) != "active" {
				continue
			}
			rows, err := accountBuiltRows(ctx, tx.Tx, accountID)
			if err != nil {
				return fmt.Errorf("client_boundary: reading what was built in account %s: %w", accountID, err)
			}
			owners := map[string]bool{}
			for _, row := range rows {
				owners[row.owner] = true
			}
			people := make([]string, 0, len(owners))
			for person := range owners {
				people = append(people, person)
			}
			sort.Strings(people)
			builders[accountID] = people
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return builders, nil
}

// clientBoundaryPassInTx is the pass's writing half, inside the transaction
// that holds both locks. builders is the walk's answer, made before the locks.
// It answers everything written, what that amounted to, and whether the pass
// did its work; false with no error is a cluster with no owner yet, and the
// caller discards the (empty) transaction.
func (e *MemQLEngine) clientBoundaryPassInTx(ctx context.Context, tx bun.Tx, builders map[string][]string) ([]memorynodes.Node, clientBoundaryTally, bool, error) {
	var tally clientBoundaryTally
	self, err := loadAccountAccess(ctx, tx, "self")
	if err != nil {
		if errors.Is(err, errAccountUnavailable) {
			// No primary account row yet (the seed materializer has not run):
			// there is no owner to name, which is the no-owner wait.
			return nil, tally, false, nil
		}
		return nil, tally, false, err
	}
	primary := self.owner()
	if primary == "" || !self.clusterOwner(primary) {
		// Nobody to pass a client account to. owner() answers a name the self
		// row stores even when that person is no longer active or no longer
		// holds the owner role. The first the store would refuse as a client
		// account's owner; the second is primary staff below the owner, the
		// very people rule 1 takes client accounts from. So this waits too.
		return nil, tally, false, nil
	}
	var written []memorynodes.Node

	// Step 0: the primary account names its owner, so namedPrimaryOwner (the
	// store's stand-in) answers from now on. Only ownerUserId moves: nobody's
	// open screen of the primary account changed, so no revision.
	if BareShortId(stringFromAny(accountRowPayload(self.account)["ownerUserId"])) != primary {
		ctx, w := e.newAccountAccessWriter(ctx, tx, self, "", accountAuthorityMutation{}, "clientBoundaryPass")
		p := accountRowPayload(self.account)
		p["ownerUserId"] = conceptIdentityUser + ":" + primary
		if err := w.appendRow(ctx, conceptAccount, "self", p); err != nil {
			return nil, tally, false, fmt.Errorf("client_boundary: naming the primary owner: %w", err)
		}
		written = append(written, w.written...)
		tally.ownerNamed = true
	}

	accounts, err := authorityRows(ctx, tx, conceptAccount)
	if err != nil {
		return nil, tally, false, err
	}
	sort.Slice(accounts, func(i, j int) bool { return BareShortId(accounts[i].ID) < BareShortId(accounts[j].ID) })

	// The membership rows of each account's own group, found in one walk over
	// the memberships. Asking the loaded state per person instead (member(),
	// inAccount()) decodes every membership of the cluster on each ask, and
	// the pass asks about every primary person in every client account while
	// it holds the authority lock.
	groupRows := map[string][]string{}
	for rowID, row := range self.members {
		p := accountRowPayload(row)
		if group := BareShortId(stringFromAny(p["groupId"])); strings.HasPrefix(group, "acct-") {
			groupRows[group] = append(groupRows[group], rowID)
		}
	}
	for _, rowIDs := range groupRows {
		sort.Strings(rowIDs)
	}

	for _, account := range accounts {
		accountID := BareShortId(account.ID)
		if accountID == "self" || stringFromAny(accountRowPayload(account)["status"]) != "active" {
			continue
		}
		// One account's state over the people, groups and memberships already
		// loaded for self. They are the transaction's current rows, and the
		// writer updates the shared maps as it appends, so an account sees what
		// the pass wrote before it. Loading each account afresh would read every
		// user, group, membership, invitation and grant once per account while
		// this transaction holds the authority lock, which every identity write
		// in the cluster waits on.
		s := &accountAccessState{account: account, users: self.users, groups: self.groups, members: self.members, grants: self.grants, invitations: self.invitations}
		out, err := e.clientBoundaryAccount(ctx, tx, s, primary, groupRows["acct-"+accountID], builders[accountID], &tally)
		if err != nil {
			return nil, tally, false, fmt.Errorf("client_boundary: account %s: %w", accountID, err)
		}
		written = append(written, out...)
	}
	return written, tally, true, nil
}

// clientBoundaryAccount is the pass's rules 1 to 4 and the notice for one
// active client account (the file header states them). memberRows is the ids
// of the membership rows of the account's own group, sorted; builders is who
// the walk found owning something built there.
func (e *MemQLEngine) clientBoundaryAccount(ctx context.Context, tx bun.Tx, s *accountAccessState, primary string, memberRows, builders []string, tally *clientBoundaryTally) ([]memorynodes.Node, error) {
	accountID := BareShortId(s.account.ID)
	groupID := "acct-" + accountID
	ctx, w := e.newAccountAccessWriter(ctx, tx, s, "", accountAuthorityMutation{}, "clientBoundaryPass")
	revised := false

	// Rule 1 (D15): an owner who is primary staff below the owner gives the
	// account to the primary owner and keeps a Developer place of origin
	// boundary, so their reach through the account is what it was. The
	// writer's context carries the authority mutation key, which is what lets
	// the store accept the owner change. The revision moves with it so an
	// Accounts screen opened before the pass cannot save over it.
	if previous := s.owner(); previous != "" && previous != primary && s.operator(previous) && !s.clusterOwner(previous) {
		p := accountRowPayload(s.account)
		p["ownerUserId"] = conceptIdentityUser + ":" + primary
		p["accessRevision"] = id.NewShortId()
		if err := w.appendRow(ctx, conceptAccount, accountID, p); err != nil {
			return nil, err
		}
		revised = true
		if err := w.writeMember(ctx, groupID, previous, auth.AccountDeveloper, false, nil, membershipOriginBoundary); err != nil {
			return nil, err
		}
		tally.moved++
	}

	// Rules 2 and 4, row by row. Each row is read from the state as the writer
	// left it, so the row rule 1 wrote for the previous owner is seen to count.
	//
	// "Does not count" is asked of the row's own evidence (membershipPlaces),
	// not of inAccount: the two agree wherever the account's group row is
	// there, and where it is missing (an account whose group automation never
	// ran) inAccount answers nobody, which would overwrite a row the account
	// itself approved and erase who approved it
	// (TestThePassLeavesAnApprovalAloneWhereTheAccountsGroupIsMissing).
	//
	// appendRow, not writeMember: writeMember stamps the writer as addedBy and
	// decides the role and the approval, and this rule keeps all three as they
	// stand.
	told := map[string]bool{}
	hasRow := map[string]bool{}
	for _, rowID := range memberRows {
		p := accountRowPayload(s.members[rowID])
		person := BareShortId(stringFromAny(p["userId"]))
		if person == "" {
			continue
		}
		hasRow[person] = true
		if stringFromAny(p["status"]) != "active" || !s.operator(person) || person == s.owner() || membershipPlaces(p, person, true) {
			continue
		}
		p["origin"] = membershipOriginBoundary
		// A row that does not count carries no approval the account gave: at
		// most the person's own name, which approves nothing.
		delete(p, "clientApprovedBy")
		if err := w.appendRow(ctx, conceptIdentityGroupMembership, rowID, p); err != nil {
			return nil, err
		}
		told[person] = true
		tally.counted++
	}

	// Rule 3: a builder with no row. The walk found them before the locks;
	// whether they are primary staff, and whether they have a row by now, is
	// asked of the rows read under the lock. Once per person, however many
	// rows they own.
	//
	// The account's own group row may not exist yet (an account whose group
	// automation never ran). The membership is written anyway, and inAccount
	// answers for it once the group exists; creating groups is not this pass's
	// to do.
	for _, person := range builders {
		if !s.operator(person) || person == s.owner() || hasRow[person] {
			continue
		}
		if _, written := s.members[groupID+"-"+person]; written {
			// The previous owner, whose row rule 1 wrote a moment ago.
			continue
		}
		if err := w.writeMember(ctx, groupID, person, auth.AccountDeveloper, false, nil, membershipOriginBoundary); err != nil {
			return nil, err
		}
		told[person] = true
		tally.placed++
	}

	if len(told) > 0 && !revised {
		p := accountRowPayload(s.account)
		p["accessRevision"] = id.NewShortId()
		if err := w.appendRow(ctx, conceptAccount, accountID, p); err != nil {
			return nil, err
		}
	}

	// The notice: a client person who owns the account is told who the pass
	// placed or made count in it (the design's step 2 sends it). The previous
	// owner rule 1 kept is never listed: the account then belongs to the
	// primary owner, who needs no notice of their own staff, and an account
	// whose owner is missing or inactive gets none because nobody can be told.
	// The pass runs once, so a second row cannot arise except from a pass that
	// did not commit, which left none.
	owner := s.owner()
	ownerRow, ownerKnown := s.users[owner]
	if len(told) > 0 && owner != "" && ownerKnown && activeAuthorityUser(accountRowPayload(ownerRow)) && !s.operator(owner) {
		ids := make([]string, 0, len(told))
		for person := range told {
			ids = append(ids, person)
		}
		sort.Strings(ids)
		people := make([]map[string]string, 0, len(ids))
		for _, person := range ids {
			u := accountRowPayload(s.users[person])
			people = append(people, map[string]string{"id": person, "name": stringFromAny(u["displayName"]), "email": stringFromAny(u["primaryEmail"])})
		}
		encoded, err := json.Marshal(people)
		if err != nil {
			return nil, err
		}
		res, err := tx.ExecContext(ctx, `INSERT INTO client_boundary_notice (account_id, owner_user_id, people) VALUES (?, ?, ?::jsonb)
			ON CONFLICT (account_id) DO NOTHING`, accountID, owner, string(encoded))
		if err != nil {
			return nil, err
		}
		if n, err := res.RowsAffected(); err == nil && n > 0 {
			tally.notices++
		}
	}
	return w.written, nil
}
