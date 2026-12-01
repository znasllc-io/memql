package memql

// THE CLIENT BOUNDARY'S ONE-TIME PASS (client approval design,
// docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md,
// step 1).
//
// Primary staff reach a client account only when that account admitted them.
// An installation that is already running has to be made ready for that
// boundary once:
//
//   - the primary account names its owner, so namedPrimaryOwner answers and
//     the store stands that person in for every client account primary staff
//     create (account_stand_in.go);
//   - no client account is owned by primary staff below the owner, and none
//     by nobody: its Owner is the person who admits primary staff, so such an
//     owner would admit themselves (design D15), and an account nobody owns
//     has nobody to admit anyone (D1, where the primary owner stands in);
//   - the primary people who already work in a client account are in it
//     (design D12): a membership they hold there counts as it stands, and
//     somebody who built something there and has no membership row at all is
//     placed as a Developer.
//
// It reads nobody's access and takes nobody's away: it only writes the places
// that keep today's reach. The owners it moves are client accounts' own
// (rules 1 and 2 below). It changes the owner of nothing anybody built
// (account_built_kinds.go says why nothing does).
//
// THE CLUSTER OWNER STARTS IT, AND NOTHING ELSE DOES. It changes account owners
// and memberships, so it is not a side effect of whichever release is cut
// next: the cluster owner reads what it will do in Accounts > Client approval
// and runs it from there (the builtins clientApprovalPreview and
// clientApprovalRun, integrations/accounts/approval.go). No runner, automation
// or boot step calls it, and TestNothingStartsThePass fails the build on a
// second caller of RunClientBoundaryPass or a caller of its unexported halves
// outside this file. Until it is run, the boundary is on all the same: a
// primary person reads only the client accounts they own or were admitted to.
//
// ONE DECISION, TWO CALLERS. decideClientBoundaryPass is the pass's whole
// decision, over what was read and with no write in it. The preview
// (PreviewClientBoundaryPass) asks it in one read-only transaction and answers
// its plan. The run asks it again inside its writing transaction, under the
// locks and over the rows read again there, and writes exactly what it
// answered (writeClientBoundaryDecision). So a run does what the preview
// showed unless rows changed in between, and its answer is the plan it wrote,
// which is what the panel shows afterwards
// (TestThePreviewWritesNothingAndTheRunDoesWhatItShowed,
// TestTheRunSeesAChangeMadeAfterThePreview).
//
// WHO IS PLACED, AND WHO IS NOT. For every active client account, in id order:
//
//  1. An owner who is primary staff below the owner gives the account to the
//     primary owner and keeps a Developer place of origin boundary.
//  2. An account whose row names no owner is given to the primary owner. Its
//     owner reference is the one place a client account's owner lives, and
//     before this a primary person reached such an account only through the
//     standing staff rule, which the boundary ends. Nobody owned it, so
//     nobody keeps a place for owning it.
//  3. EXISTING PLACES COUNT AS THEY STAND. A primary person whose newest
//     membership row in the account's own group is active and does not count
//     (nobody in the account approved it and no counted origin wrote it: it
//     was written from outside the account, or before approvals were recorded)
//     has that row appended again with origin boundary and nothing else
//     changed. Its role is NOT raised, even for somebody who built something
//     there: the pass records the place a person has, it does not choose one.
//     A row that carries no role is left without one and counts as Viewer, as
//     role() reads it. The NEWEST row speaks for the person, as it does for
//     inAccount (membershipPlace): an older active row behind a newer removal
//     is the account's history, and appending it would undo the removal.
//  4. A BUILDER WITH NO ROW IS PLACED AS A DEVELOPER. A primary person with no
//     membership row at all in the account's own group who owns a newest row
//     of a built kind recorded under the account gets a Developer membership
//     of origin boundary: they worked there through the standing staff rule
//     alone, and Developer is what that rule let them act as.
//  5. SOMEBODY THE ACCOUNT REMOVED IS LEFT OUT. A newest row whose status is
//     removed is the account's own decision. The person is not put back and
//     nothing else is done about them: what they built there keeps them as its
//     owner and keeps running.
//
// THE NOTICE. A client account's owner is told who from the primary side the
// pass placed or made count in it (client_boundary_notice; the design's step 2
// sends it). Only an owner who is an active person and not primary staff: the
// primary owner needs no notice of their own staff, and an account whose
// owner is missing or inactive has nobody to tell.
//
// WHO IS LEFT WITH THE PRIMARY ACCOUNT ALONE. The plan also names every active
// primary person who, once it is written, is in no client account
// (InNoAccount): the people the boundary leaves reading the primary account
// only, until a client admits them. A preview after the run names them as the
// rows stand then.
//
// THE WALK FIRST, THEN THE LOCKS. Finding who built something in each account
// walks the account index kind by kind and needs no lock, so the run does it
// first, in a read-only transaction (clientBoundaryBuilders). The writing
// transaction then takes the pass's own try-lock and the account authority
// lock, reads the completion record and every account, person and membership
// AGAIN, decides and writes. The authority lock, which every identity write in
// the cluster waits on, is therefore held for one identity load, the decision
// and the writes, never for the walk. The price, by construction and pinned by
// no test: a built row written between the walk and the lock is not seen, and
// its owner is not placed by this run. A person the walk found who has a
// membership row by the time the lock is held is judged by that row (rules 3
// and 5) and never placed over it (TestThePassReadsRowsBeforeItLocks). The
// preview takes no lock: it walks and reads in one read-only transaction at
// one snapshot, so what it shows is one instant of the installation.
//
// ONE TRANSACTION WRITES. Every write, the run's audit event (who ran it, and
// what it changed in counts: writeClientBoundaryAudit) and the completion
// record commit together, so a run that was stopped half way left nothing and
// runs again from the start, deciding afresh from rows
// (TestAPassThatFailsHalfWayLeavesNothing). One thing stops it every time: a
// membership row the concept's own schema refuses, such as one a direct insert
// left with a role the concept does not declare. Appending it "as it stands"
// is refused like any other write of it, the run fails naming the account, and
// it stays not done until that row is repaired. The preview cannot see this
// coming: it shows the place as one that starts to count. A row written
// through the engine carries a role the concept declares, or none.
//
// TWO NODES. The try-lock makes one caller do the work while another answers
// "not done" at once, instead of queueing behind it on accountAuthorityLock.
// The completion record is read again under both locks, because a node that
// finished between this node's first look and its lock has already done
// everything (TestTwoReplicasRunItOnce).
//
// WHAT IS HELD UNDER THE LOCK. One identity load (every user, group,
// membership, invitation and grant), the account rows, the decision and the
// writes. That is the part to measure on data the size of a large
// installation before its owner runs the pass there: while it lasts, every
// identity write waits.
//
// WAITING FOR AN OWNER. A cluster whose primary account names nobody and has
// no single active owner, or names somebody who is not an active user holding
// the owner role, has nobody to give a client account to. The plan is then
// Blocked with one sentence, and a run writes nothing and answers it.
//
// Regression tests: client_boundary_pass_db_test.go; the builtins', who may
// call them and the answer's shape, integrations/accounts/approval_db_test.go.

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

// clientApprovalAuditAction is the audit event a run of the pass writes
// (v1:identity:auditEvent.action; writeClientBoundaryAudit).
const clientApprovalAuditAction = "client_approval_run"

// clientBoundaryNoOwnerSentence is a Blocked plan's sentence: the one thing
// that stops a run, said so the cluster owner reading the panel knows what is
// missing. It names no person, because the person it would name is the very
// one who is not there.
const clientBoundaryNoOwnerSentence = "The primary account names no active cluster owner, so nobody can be given a client account and nothing can be run."

// ClientBoundaryPerson is a person as a plan names them: their bare user id,
// display name and email, read off their user row. A person with no user row
// is named by id alone.
type ClientBoundaryPerson struct{ ID, Name, Email string }

// ClientBoundaryPlace is a membership that starts to count, at the role it
// holds.
type ClientBoundaryPlace struct {
	Person ClientBoundaryPerson
	Role   auth.AccountRole
}

// ClientBoundaryAccountPlan is what a run does, or did, in one account.
type ClientBoundaryAccountPlan struct {
	AccountID, Name string
	// The owner change, both nil when the owner stays. OwnerTo is the primary
	// owner. OwnerFrom is the primary staff member the account moves from, who
	// keeps a Developer place in it (rule 1). OwnerTo alone is an account whose
	// row named nobody (rule 2), or the primary account recording its owner.
	OwnerFrom, OwnerTo *ClientBoundaryPerson
	Counted            []ClientBoundaryPlace  // places that exist today and start to count, at the role they hold (rule 3)
	Placed             []ClientBoundaryPerson // builders with no membership row, placed as Developer (rule 4)
	Told               *ClientBoundaryPerson  // the account's owner, when a notice is written for them
}

// ClientBoundaryPlan is what a run of the pass does now, or did.
type ClientBoundaryPlan struct {
	Done        bool      // the run was made earlier
	CompletedAt time.Time // when, if Done
	Blocked     string    // one sentence when the pass cannot run (the primary account names no owner); else ""
	// Only accounts where something changes: the primary account first when
	// its row is to record its owner (the first thing a run writes), then the
	// client accounts in id order.
	Accounts []ClientBoundaryAccountPlan
	// Active primary people who are in no client account afterwards, by id.
	InNoAccount []ClientBoundaryPerson
}

// clientBoundaryPassCompletion reads the completion record: when the pass was
// completed on this installation, if it was. No row is "not yet": the
// migration inserts one, and the completion upserts it anyway.
func clientBoundaryPassCompletion(ctx context.Context, db bun.IDB) (time.Time, bool, error) {
	var completed []time.Time
	if err := db.NewRaw(`SELECT pass_completed_at FROM client_boundary_state WHERE id AND pass_completed_at IS NOT NULL`).Scan(ctx, &completed); err != nil {
		return time.Time{}, false, err
	}
	if len(completed) == 0 {
		return time.Time{}, false, nil
	}
	return completed[0].UTC(), true, nil
}

// clientBoundaryOutcome is why a run that did not fail answered as it did.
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
	moved      int  // client accounts that passed to the primary owner (rules 1 and 2)
	counted    int  // memberships made to count as they stand
	placed     int  // builders with no row placed as Developer
	notices    int  // notices written for a client account's owner
}

func (t clientBoundaryTally) changedAnything() bool {
	return t.ownerNamed || t.moved+t.counted+t.placed+t.notices > 0
}

// PreviewClientBoundaryPass answers what a run made now would do: one
// read-only transaction at one snapshot, no lock and no write. After the run
// it answers Done, when, and the primary people in no client account as the
// rows stand now.
func (e *MemQLEngine) PreviewClientBoundaryPass(ctx context.Context) (ClientBoundaryPlan, error) {
	if e == nil || e.database() == nil {
		return ClientBoundaryPlan{}, errors.New("client_boundary_unavailable: no database")
	}
	var plan ClientBoundaryPlan
	// REPEATABLE READ, so the walk, the people and the accounts are one instant:
	// a plan read across instants could place somebody in an account the same
	// read says nobody built anything in.
	err := e.database().RunInTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead}, func(ctx context.Context, tx bun.Tx) error {
		at, done, err := clientBoundaryPassCompletion(ctx, tx)
		if err != nil {
			return err
		}
		if done {
			read, err := readClientBoundary(ctx, tx)
			if err != nil {
				return err
			}
			plan = ClientBoundaryPlan{Done: true, CompletedAt: at, InNoAccount: clientBoundaryInNoAccountNow(read)}
			return nil
		}
		builders, err := clientBoundaryBuildersIn(ctx, tx)
		if err != nil {
			return err
		}
		read, err := readClientBoundary(ctx, tx)
		if err != nil {
			return err
		}
		plan = decideClientBoundaryPass(read, builders).plan
		return nil
	})
	if err != nil {
		return ClientBoundaryPlan{}, err
	}
	return plan, nil
}

// RunClientBoundaryPass runs the one-time pass and answers the plan it wrote
// and whether the pass is done on this installation.
//
//   - plan, true, nil: done now. The plan is what this run wrote, with Done
//     false (the run was not made earlier) and no account when nothing needed
//     to change: the run still records that the installation was looked at.
//   - {Done, CompletedAt}, true, nil: done by an earlier run, on any node;
//     nothing written.
//   - {Blocked}, false, nil: nobody to give a client account to (the file
//     header says which clusters those are); nothing written.
//   - {}, false, nil: another node holds the pass's lock; nothing written, and
//     the caller asks again. A plan that is not done and not Blocked is this
//     case and no other.
//   - {}, false, err: failed, nothing written. A missing table is an error
//     too: a node of this release can serve before the migration job has
//     created client_boundary_state.
//
// The cluster owner's clientApprovalRun is its one caller outside tests
// (integrations/accounts/approval.go; TestNothingStartsThePass).
func (e *MemQLEngine) RunClientBoundaryPass(ctx context.Context) (ClientBoundaryPlan, bool, error) {
	plan, outcome, err := e.runClientBoundaryPass(ctx)
	return plan, outcome == clientBoundaryDone, err
}

// runClientBoundaryPass is RunClientBoundaryPass with the reason for a "not
// done" answer.
func (e *MemQLEngine) runClientBoundaryPass(ctx context.Context) (ClientBoundaryPlan, clientBoundaryOutcome, error) {
	if e == nil || e.database() == nil {
		return ClientBoundaryPlan{}, "", errors.New("client_boundary_unavailable: no database")
	}
	db := e.database()
	if at, done, err := clientBoundaryPassCompletion(ctx, db); err != nil || done {
		if err != nil {
			return ClientBoundaryPlan{}, "", err
		}
		return ClientBoundaryPlan{Done: true, CompletedAt: at}, clientBoundaryDone, nil
	}
	// The walk that needs no lock, before any lock is taken (file header).
	builders, err := clientBoundaryBuilders(ctx, db)
	if err != nil {
		return ClientBoundaryPlan{}, "", err
	}
	outcome := clientBoundaryBusy
	var plan ClientBoundaryPlan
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
		at, finished, err := clientBoundaryPassCompletion(ctx, tx)
		if err != nil {
			return err
		}
		if finished {
			plan, outcome = ClientBoundaryPlan{Done: true, CompletedAt: at}, clientBoundaryDone
			return nil
		}
		read, err := readClientBoundary(ctx, tx)
		if err != nil {
			return err
		}
		decision := decideClientBoundaryPass(read, builders)
		if decision.plan.Blocked != "" {
			plan, outcome = decision.plan, clientBoundaryNoOwner
			return nil
		}
		if written, tally, err = e.writeClientBoundaryDecision(ctx, tx, &decision); err != nil {
			return err
		}
		audit, err := e.writeClientBoundaryAudit(ctx, tx, read.self, tally)
		if err != nil {
			return err
		}
		written = append(written, audit...)
		plan, outcome = decision.plan, clientBoundaryDone
		_, err = tx.ExecContext(ctx, `INSERT INTO client_boundary_state (id, pass_completed_at) VALUES (true, clock_timestamp())
			ON CONFLICT (id) DO UPDATE SET pass_completed_at = EXCLUDED.pass_completed_at`)
		return err
	})
	if err != nil {
		return ClientBoundaryPlan{}, "", err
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
	return plan, outcome, nil
}

// clientBoundaryBuilders is the run's walk, in a read-only transaction of its
// own and under no lock (the file header says why it comes first).
func clientBoundaryBuilders(ctx context.Context, db *bun.DB) (map[string][]string, error) {
	var builders map[string][]string
	err := db.RunInTx(ctx, &sql.TxOptions{ReadOnly: true}, func(ctx context.Context, tx bun.Tx) error {
		var err error
		builders, err = clientBoundaryBuildersIn(ctx, tx)
		return err
	})
	if err != nil {
		return nil, err
	}
	return builders, nil
}

// clientBoundaryBuildersIn is the walk inside a caller's transaction: for
// every active client account, the people who own a newest row of a built kind
// recorded under it, bare and sorted. It answers people, not primary people:
// who is primary staff is decided by the decision, from the people it reads.
func clientBoundaryBuildersIn(ctx context.Context, tx bun.Tx) (map[string][]string, error) {
	accounts, err := authorityRows(ctx, tx, conceptAccount)
	if err != nil {
		return nil, err
	}
	builders := map[string][]string{}
	for _, account := range clientBoundaryAccounts(accounts) {
		accountID := BareShortId(account.ID)
		rows, err := accountBuiltRows(ctx, tx.Tx, accountID)
		if err != nil {
			return nil, fmt.Errorf("client_boundary: reading what was built in account %s: %w", accountID, err)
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
	return builders, nil
}

// clientBoundaryAccounts is every active client account among account rows,
// one row per account in id order. A row stored under both spellings of its id
// comes back from authorityRows once per spelling, and the newer speaks for
// the account, as authorityRow answers for one id: deciding twice for one
// account would write its places twice.
func clientBoundaryAccounts(rows []memorynodes.MemoryNode) []memorynodes.MemoryNode {
	newest := map[string]memorynodes.MemoryNode{}
	for _, row := range rows {
		bare := BareShortId(row.ID)
		if held, seen := newest[bare]; !seen || row.CreatedAt.After(held.CreatedAt) {
			newest[bare] = row
		}
	}
	out := make([]memorynodes.MemoryNode, 0, len(newest))
	for bare, row := range newest {
		if bare != "self" && stringFromAny(accountRowPayload(row)["status"]) == "active" {
			out = append(out, row)
		}
	}
	sort.Slice(out, func(i, j int) bool { return BareShortId(out[i].ID) < BareShortId(out[j].ID) })
	return out
}

// clientBoundaryReading is what the decision is made over, read in one
// transaction: the primary account's state, which carries every user, group,
// membership, invitation and grant of the installation, and every account
// row. self is nil while the primary account has no row (the seed
// materializer has not run).
type clientBoundaryReading struct {
	self     *accountAccessState
	accounts []memorynodes.MemoryNode
}

func readClientBoundary(ctx context.Context, db bun.IDB) (clientBoundaryReading, error) {
	self, err := loadAccountAccess(ctx, db, "self")
	if errors.Is(err, errAccountUnavailable) {
		return clientBoundaryReading{}, nil
	}
	if err != nil {
		return clientBoundaryReading{}, err
	}
	accounts, err := authorityRows(ctx, db, conceptAccount)
	if err != nil {
		return clientBoundaryReading{}, err
	}
	return clientBoundaryReading{self: self, accounts: clientBoundaryAccounts(accounts)}, nil
}

// clientBoundaryGroupRows is the membership rows of every account's own group
// (acct-<account>), keyed by group and then by bare row id, found in one walk
// over the memberships. Asking the loaded state per person instead (member(),
// inAccount()) decodes every membership of the cluster on each ask, and the
// pass asks about every primary person in every client account, under the
// authority lock when it runs.
func clientBoundaryGroupRows(members map[string]memorynodes.MemoryNode) map[string]map[string]memorynodes.MemoryNode {
	out := map[string]map[string]memorynodes.MemoryNode{}
	for rowID, row := range members {
		group := BareShortId(stringFromAny(accountRowPayload(row)["groupId"]))
		if !strings.HasPrefix(group, "acct-") {
			continue
		}
		if out[group] == nil {
			out[group] = map[string]memorynodes.MemoryNode{}
		}
		out[group][rowID] = row
	}
	return out
}

// clientBoundaryPersonOf names one person off their user row.
func clientBoundaryPersonOf(users map[string]memorynodes.MemoryNode, personID string) ClientBoundaryPerson {
	p := accountRowPayload(users[personID])
	return ClientBoundaryPerson{ID: personID, Name: stringFromAny(p["displayName"]), Email: stringFromAny(p["primaryEmail"])}
}

// clientBoundaryStep is what writing one entry of a plan takes. The plan says
// what happens in a person's words; the step says which rows.
type clientBoundaryStep struct {
	state  *accountAccessState
	giveTo bool     // the account row is appended naming the primary owner (the primary account recording its owner, rules 1 and 2)
	keep   string   // rule 1: the previous owner, given a Developer place
	count  []string // rule 3: membership rows (bare ids) appended as they stand
	place  []string // rule 4: people given a Developer place
	// The notice (rule 6): the owner told and the people they are told of,
	// both empty when no notice is written.
	tellOwner string
	tell      []ClientBoundaryPerson
}

// clientBoundaryAccountDecision is the decision about one active client
// account.
type clientBoundaryAccountDecision struct {
	entry ClientBoundaryAccountPlan
	step  clientBoundaryStep
	// owner is the account's owner once the step is written, and placed the
	// people the step gives a place that counts: what InNoAccount is read off.
	owner  string
	placed map[string]bool
}

func (a clientBoundaryAccountDecision) changes() bool {
	return a.step.giveTo || len(a.step.count) > 0 || len(a.step.place) > 0
}

// clientBoundaryDecision is decideClientBoundaryPass's answer: the plan, and
// one step per entry of plan.Accounts, in the same order.
type clientBoundaryDecision struct {
	plan    ClientBoundaryPlan
	primary string
	steps   []clientBoundaryStep
}

// decideClientBoundaryPass is the pass's whole decision (the file header
// states its rules), over one reading of the rows and the walk's builders. It
// writes nothing and changes nothing it was handed, so the preview and the run
// ask it alike.
func decideClientBoundaryPass(read clientBoundaryReading, builders map[string][]string) clientBoundaryDecision {
	self := read.self
	if self == nil {
		// No primary account row: there is no owner to name.
		return clientBoundaryDecision{plan: ClientBoundaryPlan{Blocked: clientBoundaryNoOwnerSentence}}
	}
	primary := self.owner()
	if primary == "" || !self.clusterOwner(primary) {
		// Nobody to pass a client account to. owner() answers a name the self
		// row stores even when that person is no longer active or no longer
		// holds the owner role. The first the store would refuse as a client
		// account's owner; the second is primary staff below the owner, the
		// very people rule 1 takes client accounts from. So this waits too.
		return clientBoundaryDecision{plan: ClientBoundaryPlan{Blocked: clientBoundaryNoOwnerSentence}}
	}
	d := clientBoundaryDecision{primary: primary}

	// The primary account records its owner, so namedPrimaryOwner (the store's
	// stand-in) answers from now on. owner() found that person because the
	// row names them or because they are the one active owner; only the
	// second needs a write.
	if BareShortId(stringFromAny(accountRowPayload(self.account)["ownerUserId"])) != primary {
		to := clientBoundaryPersonOf(self.users, primary)
		d.plan.Accounts = append(d.plan.Accounts, ClientBoundaryAccountPlan{AccountID: "self", Name: stringFromAny(accountRowPayload(self.account)["name"]), OwnerTo: &to})
		d.steps = append(d.steps, clientBoundaryStep{state: self, giveTo: true})
	}

	memberRows := clientBoundaryGroupRows(self.members)
	decided := make([]clientBoundaryAccountDecision, 0, len(read.accounts))
	for _, account := range read.accounts {
		accountID := BareShortId(account.ID)
		// One account's state over the people, groups and memberships read for
		// self. Each account's own group holds its own memberships, so no
		// decision here reads anything another account's step would write.
		s := &accountAccessState{account: account, users: self.users, groups: self.groups, members: self.members, grants: self.grants, invitations: self.invitations}
		a := decideClientBoundaryAccount(s, primary, memberRows["acct-"+accountID], builders[accountID])
		decided = append(decided, a)
		if a.changes() {
			d.plan.Accounts = append(d.plan.Accounts, a.entry)
			d.steps = append(d.steps, a.step)
		}
	}
	d.plan.InNoAccount = clientBoundaryInNoAccount(self, memberRows, decided)
	return d
}

// decideClientBoundaryAccount is rules 1 to 6 for one active client account.
// rows is the membership rows of the account's own group; builders is who the
// walk found owning something built there, bare and sorted.
func decideClientBoundaryAccount(s *accountAccessState, primary string, rows map[string]memorynodes.MemoryNode, builders []string) clientBoundaryAccountDecision {
	accountID := BareShortId(s.account.ID)
	groupID := "acct-" + accountID
	a := clientBoundaryAccountDecision{
		entry:  ClientBoundaryAccountPlan{AccountID: accountID, Name: stringFromAny(accountRowPayload(s.account)["name"])},
		step:   clientBoundaryStep{state: s},
		owner:  s.owner(),
		placed: map[string]bool{},
	}

	// Rules 1 (D15) and 2 (D1). An owner who is the cluster owner but not the
	// one the primary account names (a test database holding several) is
	// left as it is: the rule is about primary staff below the owner.
	switch previous := a.owner; {
	case previous == "":
		a.step.giveTo = true
	case previous != primary && s.operator(previous) && !s.clusterOwner(previous):
		a.step.giveTo, a.step.keep = true, previous
		from := clientBoundaryPersonOf(s.users, previous)
		a.entry.OwnerFrom = &from
		a.placed[previous] = true
	}
	if a.step.giveTo {
		to := clientBoundaryPersonOf(s.users, primary)
		a.entry.OwnerTo = &to
		a.owner = primary
	}

	// Rules 3 and 5, person by person, each judged by their newest row, chosen
	// the way membershipPlace chooses it so the two cannot disagree about which
	// row speaks for somebody.
	//
	// "Does not count" is asked of that row's own evidence (membershipPlaces),
	// not of inAccount: the two agree wherever the account's group row is
	// there, and where it is missing (an account whose group automation never
	// ran) inAccount answers nobody, which would overwrite a row the account
	// itself approved and erase who approved it
	// (TestThePassLeavesAnApprovalAloneWhereTheAccountsGroupIsMissing).
	newest := map[string]string{} // person -> the bare id of their newest row
	for rowID, row := range rows {
		person := BareShortId(stringFromAny(accountRowPayload(row)["userId"]))
		if person == "" {
			continue
		}
		held, seen := newest[person]
		if !seen || row.CreatedAt.After(rows[held].CreatedAt) || (row.CreatedAt.Equal(rows[held].CreatedAt) && row.ID > rows[held].ID) {
			newest[person] = rowID
		}
	}
	people := make([]string, 0, len(newest))
	for person := range newest {
		people = append(people, person)
	}
	sort.Strings(people)
	var touched []string
	for _, person := range people {
		p := accountRowPayload(rows[newest[person]])
		if stringFromAny(p["status"]) != "active" || !s.operator(person) || person == a.owner || person == a.step.keep || membershipPlaces(p, person, true) {
			continue
		}
		a.step.count = append(a.step.count, newest[person])
		a.entry.Counted = append(a.entry.Counted, ClientBoundaryPlace{Person: clientBoundaryPersonOf(s.users, person), Role: membershipAccountRole(p)})
		a.placed[person] = true
		touched = append(touched, person)
	}

	// Rule 4: a builder with no row. The walk found them; whether they are
	// primary staff, and whether they have a row, is asked of the rows this
	// decision was handed. Once per person, however many rows they own.
	//
	// The account's own group row may not exist yet (an account whose group
	// automation never ran). The membership is written anyway, and inAccount
	// answers for it once the group exists; creating groups is not this
	// pass's to do.
	for _, person := range builders {
		if !s.operator(person) || person == a.owner || person == a.step.keep {
			continue
		}
		if _, has := newest[person]; has {
			continue
		}
		if _, taken := s.members[groupID+"-"+person]; taken {
			// The id a place of theirs would be written under holds a row
			// naming another group or nobody: never written over, because the
			// store refuses a membership that changes its group or person.
			continue
		}
		a.step.place = append(a.step.place, person)
		a.entry.Placed = append(a.entry.Placed, clientBoundaryPersonOf(s.users, person))
		a.placed[person] = true
		touched = append(touched, person)
	}

	// Rule 6: the notice. The previous owner rule 1 kept is never listed: the
	// account then belongs to the primary owner, who needs no notice of their
	// own staff, and an account whose owner is missing or inactive gets none
	// because nobody can be told.
	ownerRow, known := s.users[a.owner]
	if len(touched) > 0 && a.owner != "" && known && activeAuthorityUser(accountRowPayload(ownerRow)) && !s.operator(a.owner) {
		sort.Strings(touched)
		for _, person := range touched {
			a.step.tell = append(a.step.tell, clientBoundaryPersonOf(s.users, person))
		}
		a.step.tellOwner = a.owner
		told := clientBoundaryPersonOf(s.users, a.owner)
		a.entry.Told = &told
	}
	return a
}

// clientBoundaryInNoAccount is every active primary person who is in no
// active client account once the decisions are written, by id.
//
// It is inAccount's answer over the state the writes leave, asked through
// inAccount's own two tests (accountOwnGroup and membershipPlace) rather than
// by writing that state in memory: a person is the account's owner then, or
// the account's own group stands and they hold a place there, either one a
// decision gives (a row of origin boundary, written now and so their newest)
// or one their rows already give. Nobody's rows but the placed people's
// change. TestThePreviewWritesNothingAndTheRunDoesWhatItShowed holds the
// answer equal to inAccount over the stored rows after the run.
func clientBoundaryInNoAccount(self *accountAccessState, memberRows map[string]map[string]memorynodes.MemoryNode, accounts []clientBoundaryAccountDecision) []ClientBoundaryPerson {
	ids := make([]string, 0, len(self.users))
	for userID := range self.users {
		if self.operator(userID) {
			ids = append(ids, userID)
		}
	}
	sort.Strings(ids)
	var out []ClientBoundaryPerson
	for _, userID := range ids {
		in := false
		for _, a := range accounts {
			accountID := BareShortId(a.step.state.account.ID)
			groupID := "acct-" + accountID
			if userID == a.owner || (accountOwnGroup(accountRowPayload(self.groups[groupID]), accountID) &&
				(a.placed[userID] || membershipPlace(memberRows[groupID], groupID, userID, true) != "")) {
				in = true
				break
			}
		}
		if !in {
			out = append(out, clientBoundaryPersonOf(self.users, userID))
		}
	}
	return out
}

// clientBoundaryInNoAccountNow is the same answer over the rows as they stand,
// for a preview after the run: each account with no decision about it.
func clientBoundaryInNoAccountNow(read clientBoundaryReading) []ClientBoundaryPerson {
	self := read.self
	if self == nil {
		return nil
	}
	accounts := make([]clientBoundaryAccountDecision, 0, len(read.accounts))
	for _, account := range read.accounts {
		s := &accountAccessState{account: account, users: self.users, groups: self.groups, members: self.members, grants: self.grants, invitations: self.invitations}
		accounts = append(accounts, clientBoundaryAccountDecision{step: clientBoundaryStep{state: s}, owner: s.owner()})
	}
	return clientBoundaryInNoAccount(self, clientBoundaryGroupRows(self.members), accounts)
}

// writeClientBoundaryDecision writes exactly what the decision answered,
// inside the transaction that holds both locks, and answers every node
// written and the counts of the run's log line. It changes the plan in one
// place only: an entry whose notice row already existed answers no Told,
// because the answer is what was written.
func (e *MemQLEngine) writeClientBoundaryDecision(ctx context.Context, tx bun.Tx, d *clientBoundaryDecision) ([]memorynodes.Node, clientBoundaryTally, error) {
	var tally clientBoundaryTally
	var written []memorynodes.Node
	for i, step := range d.steps {
		accountID := BareShortId(step.state.account.ID)
		if accountID == "self" {
			// Only ownerUserId moves: nobody's open screen of the primary
			// account changed, so no revision.
			ctx, w := e.newAccountAccessWriter(ctx, tx, step.state, "", accountAuthorityMutation{}, "clientBoundaryPass")
			p := accountRowPayload(step.state.account)
			p["ownerUserId"] = conceptIdentityUser + ":" + d.primary
			if err := w.appendRow(ctx, conceptAccount, "self", p); err != nil {
				return nil, tally, fmt.Errorf("client_boundary: naming the primary owner: %w", err)
			}
			written = append(written, w.written...)
			tally.ownerNamed = true
			continue
		}
		out, told, err := e.writeClientBoundaryAccount(ctx, tx, step, d.primary, &tally)
		if err != nil {
			return nil, tally, fmt.Errorf("client_boundary: account %s: %w", accountID, err)
		}
		written = append(written, out...)
		if !told {
			d.plan.Accounts[i].Told = nil
		}
	}
	return written, tally, nil
}

// writeClientBoundaryAccount writes one client account's step and answers what
// it wrote and whether a notice row was written.
func (e *MemQLEngine) writeClientBoundaryAccount(ctx context.Context, tx bun.Tx, step clientBoundaryStep, primary string, tally *clientBoundaryTally) ([]memorynodes.Node, bool, error) {
	s := step.state
	accountID := BareShortId(s.account.ID)
	groupID := "acct-" + accountID
	ctx, w := e.newAccountAccessWriter(ctx, tx, s, "", accountAuthorityMutation{}, "clientBoundaryPass")

	// The account row first: the owner change of rules 1 and 2, and a new
	// revision whenever the account's people change, so an Accounts screen
	// opened before the pass cannot save over it. The writer's context carries
	// the authority mutation key, which is what lets the store accept the
	// owner change and the revision.
	p := accountRowPayload(s.account)
	if step.giveTo {
		p["ownerUserId"] = conceptIdentityUser + ":" + primary
		tally.moved++
	}
	p["accessRevision"] = id.NewShortId()
	if err := w.appendRow(ctx, conceptAccount, accountID, p); err != nil {
		return nil, false, err
	}
	// Rule 1's previous owner keeps a Developer place of origin boundary, so
	// their reach through the account is what it was.
	if step.keep != "" {
		if err := w.writeMember(ctx, groupID, step.keep, auth.AccountDeveloper, false, nil, membershipOriginBoundary); err != nil {
			return nil, false, err
		}
	}
	// Rule 3. appendRow, not writeMember: writeMember stamps the writer as
	// addedBy and decides the role and the approval, and this rule keeps all
	// three as they stand.
	for _, rowID := range step.count {
		p := accountRowPayload(s.members[rowID])
		p["origin"] = membershipOriginBoundary
		// A row that does not count carries no approval the account gave: at
		// most the person's own name, which approves nothing.
		delete(p, "clientApprovedBy")
		if err := w.appendRow(ctx, conceptIdentityGroupMembership, rowID, p); err != nil {
			return nil, false, err
		}
		tally.counted++
	}
	// Rule 4.
	for _, person := range step.place {
		if err := w.writeMember(ctx, groupID, person, auth.AccountDeveloper, false, nil, membershipOriginBoundary); err != nil {
			return nil, false, err
		}
		tally.placed++
	}
	if step.tellOwner == "" {
		return w.written, false, nil
	}
	// The notice. The pass runs once, so a row can already be there only from
	// an earlier completion this installation's record has lost; that row
	// stands and this run reports no notice of its own.
	people := make([]map[string]string, 0, len(step.tell))
	for _, person := range step.tell {
		people = append(people, map[string]string{"id": person.ID, "name": person.Name, "email": person.Email})
	}
	encoded, err := json.Marshal(people)
	if err != nil {
		return nil, false, err
	}
	res, err := tx.ExecContext(ctx, `INSERT INTO client_boundary_notice (account_id, owner_user_id, people) VALUES (?, ?, ?::jsonb)
		ON CONFLICT (account_id) DO NOTHING`, accountID, step.tellOwner, string(encoded))
	if err != nil {
		return nil, false, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, false, err
	}
	if n > 0 {
		tally.notices++
	}
	return w.written, n > 0, nil
}

// writeClientBoundaryAudit records the run in the security log, inside the
// transaction that holds both locks, after every step was written: one
// v1:identity:auditEvent of the decision kind (category admin, target the
// primary account), naming who ran it and carrying in counts what it changed,
// the counts of the run's log line (clientBoundaryTally). It is written for
// every run that completes the pass, one that changed nothing included, because
// running it is the cluster owner's decision either way: the pass is done
// afterwards on this installation, for good. A preview, a run another node
// made, a run that found the pass done and a blocked run decide nothing and
// write none. In this transaction, through accountAccessWriter as the change of
// a client account's owner records itself (account_owner_change.go), so the
// run and its record commit together or not at all; written after the commit,
// a run could stand unrecorded (TestARunRecordsWhoRanItAndWhatItChanged).
//
// The target is the primary account because the pass is the primary side's act
// over every client account at once, and which accounts changed is in their
// rows and in the run's answer. No person is named but the one who ran it: who
// was placed in which client's account does not belong in a log read across
// the installation, as it does not belong in the log line.
//
// The person is the one on the context, read off their user row in this
// transaction: the cluster owner in their own session, which the builtin
// requires (integrations/accounts/approval.go). A context that names no known
// person, as a test's does, records no actor rather than a guess.
func (e *MemQLEngine) writeClientBoundaryAudit(ctx context.Context, tx bun.Tx, self *accountAccessState, tally clientBoundaryTally) ([]memorynodes.Node, error) {
	payload := map[string]any{
		"occurredAt": time.Now().UTC().Format(time.RFC3339Nano),
		"category":   "admin",
		"action":     clientApprovalAuditAction,
		"targetType": "account",
		"targetId":   primaryAccountBareId(),
		"outcome":    "success",
		"detail": map[string]any{
			"primaryOwnerNamed":              tally.ownerNamed,
			"accountsMovedToThePrimaryOwner": tally.moved,
			"membershipsMadeToCount":         tally.counted,
			"peoplePlaced":                   tally.placed,
			"noticesWritten":                 tally.notices,
		},
	}
	if ac, ok := auth.AccessFromContext(ctx); ok && ac != nil {
		actor := BareShortId(ac.UserId)
		if row, known := self.users[actor]; actor != "" && known {
			p := accountRowPayload(row)
			// Canonical, as createAuditEvent stores it: the field is a
			// relationship to the user, and readers compare it in that
			// spelling.
			payload["actorUserId"] = conceptIdentityUser + ":" + actor
			payload["actorEmail"] = strings.TrimSpace(stringFromAny(p["primaryEmail"]))
			payload["actorRole"] = stringFromAny(p["role"])
		}
	}
	ctx, w := e.newAccountAccessWriter(ctx, tx, self, "", accountAuthorityMutation{}, "clientBoundaryPass")
	if err := w.appendRow(ctx, conceptIdentityAuditEvent, id.NewShortId(), payload); err != nil {
		return nil, fmt.Errorf("client_boundary: recording the run in the audit log: %w", err)
	}
	return w.written, nil
}

// StoredRoleIsOwner reports whether userID names an active person whose STORED
// role is owner: the question the client approval builtins ask of their
// caller (integrations/accounts/approval.go). The role on a context is what a
// stream or a token said, and the part those builtins require is a grant a
// cluster can give a role it authored; a change of client accounts' owners is
// the cluster owner's alone, so the row answers. A read that failed is an
// error, never "not an owner".
func (e *MemQLEngine) StoredRoleIsOwner(ctx context.Context, userID string) (bool, error) {
	role, found, err := e.storedUserRole(ctx, userID)
	if err != nil {
		return false, err
	}
	return found && role == auth.RoleOwner, nil
}
