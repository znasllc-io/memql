package memql

// THE CLIENT BOUNDARY'S ONE-TIME PASS (client approval design,
// docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md,
// step 1, Task A5).
//
// Primary staff will reach a client account only when that account admitted
// them. Before that boundary is switched on, three things must hold on a
// running installation:
//
//   - the primary account names its owner, so namedPrimaryOwner answers and
//     the store stands that person in for every client account primary staff
//     create (account_stand_in.go);
//   - no client account is owned by primary staff below the owner: its Owner
//     is the person who admits primary staff, so such an owner would admit
//     themselves (design D15);
//   - every primary person who owns something the account's people BUILT in a
//     client account is in that account: the server's own work on such a row
//     borrows its owner's authority and would stop the moment the boundary
//     ended their reach (design D12).
//
// Tasks A1 to A4 keep these true going forward. This pass makes them true for
// what already exists, once per installation. It reads nobody's access and
// changes nobody's: it only writes the places that keep today's reach.
//
// ONE TRANSACTION. Every write and the completion record commit together, so
// a pass killed half way (a deploy, a deadline, a lost node) left nothing and
// runs again from the start. The places it gives are decided afresh from rows
// each time, so a rerun never places a person twice.
//
// TWO NODES. Every node runs the pass (ClientBoundaryRunner). A try-lock of
// its own makes one node do the work while the others answer "not done" and
// ask again later, instead of queueing behind it on accountAuthorityLock,
// which would then hold every identity write in the cluster for the length of
// the queue. The completion record is read again under both locks, because a
// node that finished between this node's first look and its lock has already
// done everything.
//
// THE BOUND. The pass does one identity load (every user, group, membership,
// invitation and grant) and, per active client account, the account index
// reads for the kinds that pass, all inside one transaction that holds the
// account authority lock, under the runner's two-minute deadline. An
// installation where that does not fit would roll back and retry for ever and
// never finish; that is the limit to measure before a large installation takes
// this release.
//
// WAITING FOR AN OWNER. A cluster whose primary account names nobody, and has
// no single active owner-role user, has nobody to give a client account to.
// The pass then writes nothing and answers clientBoundaryNoOwner, and the
// runner logs why at each ask (every five minutes), so an operator reading the
// logs can tell why the pass has not run.
//
// Regression tests: client_boundary_pass_db_test.go.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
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
// The runner waits the same for both "not done" answers but says why only for
// the one an operator can act on.
type clientBoundaryOutcome string

const (
	clientBoundaryDone    clientBoundaryOutcome = "done"
	clientBoundaryBusy    clientBoundaryOutcome = "busy"     // another node holds the pass's lock
	clientBoundaryNoOwner clientBoundaryOutcome = "no-owner" // nobody to give a client account to
)

// RunClientBoundaryPass runs the one-time pass and answers whether it is
// done on this installation.
//
//   - true, nil: done, now or by an earlier call on any node; nothing written.
//   - false, nil: not done and not failed. Another node holds the pass's lock,
//     or the cluster has no owner yet (no self row, or one that names nobody
//     and no single active owner-role user): there is nobody for a client
//     account to pass to, so nothing is written and the caller asks again.
//   - false, err: failed, nothing written. A missing table is an error too: a
//     node of this release can serve before the migration job has created
//     client_boundary_state, and the runner waits a minute.
func (e *MemQLEngine) RunClientBoundaryPass(ctx context.Context) (done bool, err error) {
	outcome, err := e.runClientBoundaryPass(ctx)
	return outcome == clientBoundaryDone, err
}

// runClientBoundaryPass is RunClientBoundaryPass with the reason for a "not
// done" answer, for the runner's log.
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
	outcome := clientBoundaryBusy
	var written []memorynodes.Node
	err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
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
		written, did, err = e.clientBoundaryPassInTx(ctx, tx)
		if err != nil || !did {
			written = nil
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
	return outcome, nil
}

// clientBoundaryPassInTx is the pass's body, inside the transaction that holds
// both locks. It answers everything written and whether the pass did its
// work; false with no error is a cluster with no owner yet, and the caller
// discards the (empty) transaction.
func (e *MemQLEngine) clientBoundaryPassInTx(ctx context.Context, tx bun.Tx) ([]memorynodes.Node, bool, error) {
	self, err := loadAccountAccess(ctx, tx, "self")
	if err != nil {
		if errors.Is(err, errAccountUnavailable) {
			// No primary account row yet (the seed materializer has not run):
			// there is no owner to name, which is the no-owner wait.
			return nil, false, nil
		}
		return nil, false, err
	}
	primary := self.owner()
	if primary == "" || !activeAuthorityUser(accountRowPayload(self.users[primary])) {
		// Nobody to pass a client account to. owner() answers a name the self
		// row stores even when that person is no longer active; the store
		// would refuse them as a client account's owner, so this waits too.
		return nil, false, nil
	}
	var written []memorynodes.Node

	// Step 0: the primary account names its owner, so namedPrimaryOwner (the
	// store's stand-in, Task A2) answers from now on. Only ownerUserId moves:
	// nobody's open screen of the primary account changed, so no revision.
	if BareShortId(stringFromAny(accountRowPayload(self.account)["ownerUserId"])) != primary {
		ctx, w := e.newAccountAccessWriter(ctx, tx, self, "", accountAuthorityMutation{}, "clientBoundaryPass")
		p := accountRowPayload(self.account)
		p["ownerUserId"] = conceptIdentityUser + ":" + primary
		if err := w.appendRow(ctx, conceptAccount, "self", p); err != nil {
			return nil, false, fmt.Errorf("client_boundary: naming the primary owner: %w", err)
		}
		written = append(written, w.written...)
	}

	accounts, err := authorityRows(ctx, tx, conceptAccount)
	if err != nil {
		return nil, false, err
	}
	sort.Slice(accounts, func(i, j int) bool { return BareShortId(accounts[i].ID) < BareShortId(accounts[j].ID) })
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
		out, err := e.clientBoundaryAccount(ctx, tx, s, primary)
		if err != nil {
			return nil, false, fmt.Errorf("client_boundary: account %s: %w", accountID, err)
		}
		written = append(written, out...)
	}
	return written, true, nil
}

// clientBoundaryAccount is the pass's steps 1 to 3 for one active client
// account.
func (e *MemQLEngine) clientBoundaryAccount(ctx context.Context, tx bun.Tx, s *accountAccessState, primary string) ([]memorynodes.Node, error) {
	accountID := BareShortId(s.account.ID)
	ctx, w := e.newAccountAccessWriter(ctx, tx, s, "", accountAuthorityMutation{}, "clientBoundaryPass")
	revised := false

	// Step 1 (D15): an owner who is primary staff below the owner gives the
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
		if err := w.writeMember(ctx, "acct-"+accountID, previous, auth.AccountDeveloper, false, nil, membershipOriginBoundary); err != nil {
			return nil, err
		}
	}

	// Step 2 (D12): every primary person who owns a newest row of a kind that
	// passes under this account and is not in it, judged on the state as step
	// 1 left it, gets a Developer place of origin boundary. Once per person,
	// however many rows they own. Never a record kind: accountPassRows
	// (account_row_pass.go) reads only the kinds that pass.
	rows, err := accountPassRows(ctx, tx.Tx, accountID)
	if err != nil {
		return nil, err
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
	var placed []map[string]string
	var removed []string
	for _, person := range people {
		if !s.operator(person) || s.inAccount(person) != "" {
			continue
		}
		// A person the account REMOVED from its own group is not put back:
		// that would reverse a decision the account made. They are what a
		// removal made today leaves, so the pass leaves what such a removal
		// leaves: an intent that hands the built things they still own here
		// to the account's owner (account_hand_on.go), recorded below in this
		// same transaction.
		if row, exists := s.members["acct-"+accountID+"-"+person]; exists && stringFromAny(accountRowPayload(row)["status"]) == "removed" {
			removed = append(removed, person)
			continue
		}
		// An ACTIVE row that does not count (somebody outside the account
		// wrote it, with no approval from within) is rewritten to Developer
		// with origin boundary, as for everybody the pass places (D12). That
		// can change the stored role, down from Admin or up from Viewer, and
		// it is deliberate: a role below Developer would stop the person's own
		// built things once the role binds, and the pass gives one place, not
		// a choice. The row's previous version keeps who added them.
		//
		// The account's own group row may not exist yet (an account whose
		// group automation never ran). The membership is written anyway, and
		// inAccount answers for it once the group exists; creating groups is
		// not this pass's to do.
		if err := w.writeMember(ctx, "acct-"+accountID, person, auth.AccountDeveloper, false, nil, membershipOriginBoundary); err != nil {
			return nil, err
		}
		u := accountRowPayload(s.users[person])
		placed = append(placed, map[string]string{"id": person, "name": stringFromAny(u["displayName"]), "email": stringFromAny(u["primaryEmail"])})
	}
	if len(removed) > 0 {
		// A missing intent table fails the pass, as its own table does: both
		// come from migrations of this release, and a pass that completed
		// without the intents would never write them. (recordAccountHandOns
		// tolerates the missing table for a removal, which must go on; its
		// warning names that path, not this one.)
		recorded, err := e.recordAccountHandOns(ctx, tx, accountID, removed)
		if err != nil {
			return nil, err
		}
		if !recorded {
			return nil, errors.New("client_boundary: the account owner hand-on table is not there yet (migration pending)")
		}
	}
	if len(placed) > 0 && !revised {
		p := accountRowPayload(s.account)
		p["accessRevision"] = id.NewShortId()
		if err := w.appendRow(ctx, conceptAccount, accountID, p); err != nil {
			return nil, err
		}
	}

	// Step 3: a client person who owns the account is told who the pass put in
	// it (the design's step 2 sends the notice). An owner who is a cluster
	// operator (the primary owner after step 1) needs no notice of their own
	// staff, and an account whose owner is missing or inactive gets none:
	// nobody can be told. The pass runs once, so a second row cannot arise
	// except from a pass that did not commit, which left none.
	owner := s.owner()
	ownerRow, ownerKnown := s.users[owner]
	if len(placed) > 0 && owner != "" && ownerKnown && activeAuthorityUser(accountRowPayload(ownerRow)) && !s.operator(owner) {
		encoded, err := json.Marshal(placed)
		if err != nil {
			return nil, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO client_boundary_notice (account_id, owner_user_id, people) VALUES (?, ?, ?::jsonb)
			ON CONFLICT (account_id) DO NOTHING`, accountID, owner, string(encoded)); err != nil {
			return nil, err
		}
	}
	return w.written, nil
}
