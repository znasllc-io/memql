package memql

// account_required.go -- THE DAY-ONE LIST, AND PLACING THE PEOPLE WHOSE ROLE
// NAMES THEIR ACCOUNT (client approval design,
// docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md,
// step 4 "Required accounts", D13).
//
// Step 4 makes every person belong to an account. Most people already do: an
// active membership of an account's group places them, and primary staff are
// in the primary account by rule. The people who are in no account when this
// release first runs were not left there by anybody's choice, so nothing
// places them for them: the design gives them to the cluster's owner, who
// places each in the primary account or a client account, or deactivates
// them. Nobody is put in the primary account by rule, because its membership
// opens its shared rows. Until a person is placed nothing about them changes,
// and that is why the people of that day are written down: the record is
// what tells a person who was in no account on that day from one who arrived
// in no account later.
//
// # In no account
//
// accountlessFrom is the one definition, over rows already loaded. An active
// person is in no account when they are:
//   - not a role test's persona, which is not a person;
//   - not primary staff by their stored role, who are in the primary account
//     by rule;
//   - not holding a role scoped to an account whose own group stands (their
//     role names their account, below);
//   - and in no active group tied to an account through an active membership:
//     the answer the membership read a call makes gives (membershipsFor,
//     len(accountIds) == 0). TestTheListAgreesWithWhatACallReads holds the two
//     together, for every shape a membership and its group take.
//
// An account's owner is in that account by the owner reference (inAccount),
// but that reference reaches none of the account's rows: the account scope a
// read resolves is built from memberships. So an owner with no membership row
// is in no account here, as membershipsFor says, and is listed.
//
// # A role that names an account
//
// A role scoped to one account (v1:rbac:role.accountId) is that account's
// role, and the design places its holder there. The account counts while its
// own group stands (accountOwnGroup): the group is made with the account and
// archived with it (dsl/accounts/automations.memql), and it is the test
// inAccount and the resolver use for whether an account places anybody. A
// role scoped to an archived account, to one that does not exist, or to one
// whose group has not been made yet therefore names no account, and its
// holder is listed.
//
// The pass places the holder of a role scoped to an active client account who
// has no membership row of that account's own group. Without the place the
// person's reads reach nothing of their account: the account scope reads
// memberships, and a scoped role only narrows them to its account. The place
// is a Viewer's, written by the engine (writeMember with no role and no
// acting person): the place an invitation into a client's group gives, and
// the least an account gives anybody. Their capabilities still come from their
// role, and the account raises the place when it wants to. The account's
// access revision advances with it, as for every change of an account's
// people, except where the account has no active owner
// (advancePlacedAccountRevision says why). The pass places the people of its
// day; a person who arrives later holding such a role is placed by the same
// rule and writes at their first sign-in (PlaceArrivalByRole,
// account_arrival_role.go). It places nobody:
//   - in the primary account. A role scoped to it is that person's account by
//     rule, as primary staff are in it by rule, and D13 puts nobody there by
//     itself;
//   - in an account that is not active, whatever its group row says;
//   - who has a membership row of that group in any status. A removed row is
//     the account's decision, which placeAccountCreator and the client
//     boundary pass leave alone too, and an active one is a place already.
//
// # The pass
//
// RunAccountRequiredPass, run by AccountRequiredRunner on every node until it
// has answered done once (account_required_runner.go). It needs nobody's
// go-ahead, unlike the client boundary pass, because it takes nobody's access
// away: the record changes nothing by itself, and the only places it writes
// are the ones a person's own role names.
//
//   - Done is listed_at set (account_required_state); it then writes nothing.
//   - It waits for the role catalog. Without one a role scoped to an account
//     reads as unscoped and a custom role's rank as zero (component/auth's
//     roleScope and roleRank), so who is primary staff, whose role names an
//     account and who is in no account cannot be read yet.
//   - One transaction. The pass's own try-lock first, so that while another
//     node runs the pass this one answers "not done" at once instead of
//     queueing behind accountAuthorityLock; then accountAuthorityLock, which
//     every identity write waits on; then listed_at read again, because a node
//     that finished between this node's first look and its lock has already
//     done everything; then the directory (loadAccountAccess of the primary
//     account, whose row not existing yet is a wait, not a failure), the
//     places, the list and listed_at. A pass stopped half way left nothing and
//     runs again, deciding afresh from rows.
//   - One thing stops it every time: a write the store refuses. The one such
//     write a stored row can cause is a place at a person's derived id
//     (acct-<account>-<person>) whose stored row names another person or
//     group (account_membership_immutable), which only a write around the
//     engine leaves. The pass then fails naming the account and stays not done
//     until that row is repaired, as the client boundary pass does over a
//     membership its schema refuses.
//   - The writes are announced after the commit, never before
//     (announceAccountAccessWrites), and one Info line says how many people
//     were listed and how many placed, never who.
//
// WHAT IS HELD UNDER THE LOCK: one identity load (every user, group,
// membership, invitation and grant), the account rows and the writes. That is
// what an account access screen holds on every load, and the runner bounds a
// tick by the same deadline.
//
// # The reads
//
// dayOneListed answers, for one person, whether the list is recorded and
// whether they are on it, read from rows and memoised for the request.
// AccountlessPeople is the people in no account as they are now, each with
// whether they are on the day-one list. Neither writes.
//
// Regression tests: account_required_db_test.go,
// account_required_runner_test.go.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/lib/pq"
	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/core/id"
)

// accountRequiredPassLock is the pass's own lock: the account authority lock's
// class (1297173610) with a key of its own, so it is never the same lock as
// accountAuthorityLock (key 0) or the client boundary pass's (key 1).
const accountRequiredPassLock = `SELECT pg_try_advisory_xact_lock(1297173610, 2)`

// AccountlessPerson is one person in no account, as the cluster's owner reads
// them: their bare id, display name, address and stored cluster role, and
// whether they were in no account on the day the list was recorded. The json
// names are the row a builtin answers with, so it can encode one as it is.
type AccountlessPerson struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Email  string `json:"email"`
	Role   string `json:"role"`
	Listed bool   `json:"listed"`
}

// accountlessFrom is the one definition of "in no account" (the file header),
// over rows already loaded: a state built by loadAccountAccess, or one over the
// directory, which keys rows the same way. It answers bare user ids, sorted.
//
// It reads only the state's users, groups and memberships, so which account
// the state was loaded for does not matter. Each membership and group payload
// is decoded once: asked person by person, the state would decode every
// membership of the cluster for each person, and the pass asks while it holds
// the authority lock.
//
// THE MEMBERSHIP HALF IS membershipsFor's, kept literally: the newest version
// of each membership row, active once its status is trimmed, naming the person
// in either spelling of their id, in a group whose newest version is active
// and names an account, compared bare. It is not inAccount's, which also asks
// for the account's own group and, for primary staff, an approval: a call's
// account is read through membershipsFor, and this list exists for that
// answer. One difference cannot be closed from a state: a row stored under
// BOTH spellings of its id is one entry here (the one authorityRowsByBareID
// keeps) and two rows to membershipsFor. The engine writes only the canonical
// spelling.
func accountlessFrom(s *accountAccessState) []string {
	if s == nil {
		return nil
	}
	groups := decodedGroups(s)
	placed := map[string]bool{}
	for _, row := range s.members {
		p := accountRowPayload(row)
		if p == nil || strings.TrimSpace(stringFromAny(p["status"])) != "active" {
			continue
		}
		user, group := BareShortId(stringFromAny(p["userId"])), BareShortId(stringFromAny(p["groupId"]))
		if user == "" || group == "" {
			continue
		}
		if g := groups[group]; g != nil && strings.TrimSpace(stringFromAny(g["status"])) == "active" && strings.TrimSpace(stringFromAny(g["accountId"])) != "" {
			placed[user] = true
		}
	}
	out := []string{}
	for uid, row := range s.users {
		p := accountRowPayload(row)
		if !activeAuthorityUser(p) || auth.IsRoleTestUser(uid) || placed[uid] {
			continue
		}
		role := auth.Role(stringFromAny(p["role"]))
		if auth.IsClusterOperator(role) || standingAccountOfRole(groups, role) != "" {
			continue
		}
		out = append(out, uid)
	}
	sort.Strings(out)
	return out
}

// decodedGroups is every group payload of a state, by bare id, decoded once.
func decodedGroups(s *accountAccessState) map[string]map[string]any {
	groups := make(map[string]map[string]any, len(s.groups))
	for id, row := range s.groups {
		groups[id] = accountRowPayload(row)
	}
	return groups
}

// standingAccountOfRole is the bare account a role is scoped to while that
// account's own group stands, else "" (the file header, "A role that names an
// account"). The scope is the catalog's (auth.RoleAccountScope), configuration
// a person cannot supply.
func standingAccountOfRole(groups map[string]map[string]any, role auth.Role) string {
	account := BareShortId(auth.RoleAccountScope(role))
	if account == "" || !accountOwnGroup(groups["acct-"+account], account) {
		return ""
	}
	return account
}

// RunAccountRequiredPass records the day-one list once per installation and
// places the people whose role names their account (the file header), then
// answers whether the list is recorded.
//
//   - true, nil: recorded, now or by an earlier call on any node. A call that
//     finds it recorded writes nothing.
//   - false, nil: not yet, and nothing written. Another node holds the pass's
//     lock, the role catalog is not installed, or the primary account's row
//     does not exist yet. The caller asks again.
//   - false, err: failed, and nothing written. A missing table is an error
//     here: a node of this release can serve before the migration job has
//     created the list's tables, and the pass must write them.
func (e *MemQLEngine) RunAccountRequiredPass(ctx context.Context) (done bool, err error) {
	if e == nil || e.database() == nil {
		return false, errors.New("required_accounts_unavailable: no database")
	}
	db := e.database()
	if recorded, err := accountRequiredListRecorded(ctx, db); err != nil || recorded {
		return recorded, err
	}
	// The engine installs the catalog from the role rows when it starts and
	// never withdraws it, so this waits out the first moments of a first boot.
	if auth.InstalledCapabilityCatalog() == nil {
		return false, nil
	}
	return e.recordAccountRequiredList(ctx, db)
}

// recordAccountRequiredList is the pass's writing half: one transaction under
// the pass's try-lock and the authority lock, which reads listed_at again
// before it writes anything (the file header says why). It answers as
// RunAccountRequiredPass does.
func (e *MemQLEngine) recordAccountRequiredList(ctx context.Context, db *bun.DB) (bool, error) {
	recorded, recordedNow := false, false
	var written []memorynodes.Node
	var listed, placed int
	err := db.RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var locked bool
		if err := tx.QueryRowContext(ctx, accountRequiredPassLock).Scan(&locked); err != nil {
			return err
		}
		if !locked {
			return nil
		}
		if _, err := tx.ExecContext(ctx, accountAuthorityLock); err != nil {
			return err
		}
		finished, err := accountRequiredListRecorded(ctx, tx)
		if err != nil {
			return err
		}
		if finished {
			recorded = true
			return nil
		}
		self, err := loadAccountAccess(ctx, tx, "self")
		if errors.Is(err, errAccountUnavailable) {
			// No primary account row yet: the seed that writes it has not run.
			return nil
		}
		if err != nil {
			return err
		}
		out, people, err := e.placeByRole(ctx, tx, self, "")
		if err != nil {
			return err
		}
		// Over the state as the writer left it. Nobody the places were written
		// for is listed either way: their role names an account whose own
		// group stands, which keeps them off the list before they are placed.
		accountless := accountlessFrom(self)
		if len(accountless) > 0 {
			if _, err := tx.ExecContext(ctx, `INSERT INTO account_required_list (user_id) SELECT unnest(?::text[])
				ON CONFLICT (user_id) DO NOTHING`, pq.Array(accountless)); err != nil {
				return fmt.Errorf("required_accounts: recording the day-one list: %w", err)
			}
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO account_required_state (id, listed_at) VALUES (true, clock_timestamp())
			ON CONFLICT (id) DO UPDATE SET listed_at = EXCLUDED.listed_at`); err != nil {
			return fmt.Errorf("required_accounts: recording that the list is recorded: %w", err)
		}
		written, listed, placed = out, len(accountless), people
		recorded, recordedNow = true, true
		return nil
	})
	if err != nil {
		return false, err
	}
	e.announceAccountAccessWrites(ctx, "", written)
	// Once per installation, and nobody watches it happen: without this line
	// nothing says afterwards how many people the owner has to place. Counts
	// only, because who is in no account does not belong in a log.
	if recordedNow && e.Component != nil && e.Logger != nil {
		e.Logger.Info("required accounts: the day-one list is recorded",
			slog.Int("peopleInNoAccount", listed),
			slog.Int("peoplePlacedByTheirRole", placed))
	}
	return recorded, nil
}

// placeByRole gives each person whose stored role is scoped to an active
// client account, and who has no membership row of that account's own group,
// a Viewer place there (the file header, "A role that names an account"), and
// advances the access revision of every account it placed somebody in
// (advancePlacedAccountRevision). It answers the rows written and how many
// people were placed. only, a bare user id, narrows it to that one person: a
// person who has just arrived is placed by the same rule and the same writes
// (PlaceArrivalByRole, account_arrival_role.go); "" is everybody, the pass.
//
// The writes go through the account access writer, in this transaction and
// with no acting person (w.actor ""): the store accepts a membership change
// from account access management, and the empty addedBy says the engine placed
// them. Each account's state shares self's people, groups and memberships, and
// the writer keeps those maps current as it appends, so accountlessFrom(self)
// afterwards sees every place written here. Loading each account afresh would
// read the whole directory once per account under the authority lock.
func (e *MemQLEngine) placeByRole(ctx context.Context, tx bun.Tx, self *accountAccessState, only string) ([]memorynodes.Node, int, error) {
	accountRows, err := authorityRows(ctx, tx, conceptAccount)
	if err != nil {
		return nil, 0, err
	}
	accounts := authorityRowsByBareID(accountRows)
	groups := decodedGroups(self)
	// Who has a row of which group, in any status, read once.
	hasRow := map[[2]string]bool{}
	for _, row := range self.members {
		p := accountRowPayload(row)
		hasRow[[2]string{BareShortId(stringFromAny(p["groupId"])), BareShortId(stringFromAny(p["userId"]))}] = true
	}
	byAccount := map[string][]string{}
	for uid, row := range self.users {
		if only != "" && uid != only {
			continue
		}
		p := accountRowPayload(row)
		if !activeAuthorityUser(p) || auth.IsRoleTestUser(uid) {
			continue
		}
		account := standingAccountOfRole(groups, auth.Role(stringFromAny(p["role"])))
		if account == "" || account == "self" || hasRow[[2]string{"acct-" + account, uid}] {
			continue
		}
		if stringFromAny(accountRowPayload(accounts[account])["status"]) != "active" {
			continue
		}
		byAccount[account] = append(byAccount[account], uid)
	}
	order := make([]string, 0, len(byAccount))
	for account := range byAccount {
		order = append(order, account)
	}
	sort.Strings(order)
	var written []memorynodes.Node
	placed := 0
	for _, account := range order {
		people := byAccount[account]
		sort.Strings(people)
		s := &accountAccessState{account: accounts[account], users: self.users, groups: self.groups, members: self.members, grants: self.grants, invitations: self.invitations}
		wctx, w := e.newAccountAccessWriter(ctx, tx, s, "", accountAuthorityMutation{}, "accountRequiredPass")
		for _, person := range people {
			if err := w.writeMember(wctx, "acct-"+account, person, "", false, nil, "added"); err != nil {
				return nil, 0, fmt.Errorf("required_accounts: placing a person in account %s: %w", account, err)
			}
			placed++
		}
		if err := advancePlacedAccountRevision(wctx, w, s); err != nil {
			return nil, 0, fmt.Errorf("required_accounts: advancing the access revision of account %s: %w", account, err)
		}
		written = append(written, w.written...)
	}
	return written, placed, nil
}

// advancePlacedAccountRevision appends the account's row with a new
// accessRevision once a place has been written in it, through the writer that
// wrote the place and in its transaction: the account's people changed, so an
// Accounts screen opened before must read it again before it saves, or its
// save would write over the place (Task FX1, E4's concern 6). It is what the
// client boundary pass (client_boundary_pass.go) and the owner's placement
// (account_placement.go) write for an account whose people they change, and
// only the revision moves.
//
// AN ACCOUNT WITH NO ACTIVE OWNER KEEPS ITS ROW. The store judges an account
// row as a whole when it is appended (validateAccountAuthorityAppend): one
// that names no owner is given the one active owner-role person as its owner,
// or refused when there is not exactly one, and one whose owner is not an
// active person is refused. So appending the row there would either change the
// account's owner on the side, unannounced and unaudited, which no place does
// (the owner's placement refuses such an account for that reason), or stop
// this pass every time until somebody repaired the account. Nothing is lost by
// leaving it: account access management refuses every change of such an
// account's people whatever revision a screen sends (changeAccountAccess,
// account_owner_required for no owner; the store's refusal of its own account
// row for an inactive one), so no save can land over the place. The place is
// written all the same, so the person is in their account
// (TestAPlaceByRoleInAnAccountWithNoActiveOwnerLeavesItsRowAlone).
func advancePlacedAccountRevision(ctx context.Context, w *accountAccessWriter, s *accountAccessState) error {
	owner := s.owner()
	if owner == "" || !activeAuthorityUser(accountRowPayload(s.users[owner])) {
		return nil
	}
	p := accountRowPayload(s.account)
	p["accessRevision"] = id.NewShortId()
	return w.appendRow(ctx, conceptAccount, BareShortId(s.account.ID), p)
}

// accountRequiredListRecorded reports whether the day-one list is recorded on
// this installation. No row is "not yet": the migration inserts one, and the
// pass upserts it anyway.
func accountRequiredListRecorded(ctx context.Context, db bun.IDB) (bool, error) {
	var at []time.Time
	if err := db.NewRaw(`SELECT listed_at FROM account_required_state WHERE id AND listed_at IS NOT NULL`).Scan(ctx, &at); err != nil {
		return false, err
	}
	return len(at) > 0, nil
}

// AccountlessPeople is every person in no account as they are now, each with
// whether they are on the day-one list, sorted by name and then by id. It
// writes nothing and decides nobody's access; it is the cluster's owner's to
// read, and whatever hands it out is gated where it is declared.
//
// One read-only snapshot, so a person's places and their day-one row are read
// as of one moment: read apart, a pass committing between the two reads could
// show a person who is neither placed nor listed.
//
// It refuses rather than answer without the role catalog, for the reason the
// pass waits for it: a person whose role names their account would be shown
// as somebody to place.
func (e *MemQLEngine) AccountlessPeople(ctx context.Context) ([]AccountlessPerson, error) {
	if e == nil || e.database() == nil {
		return nil, errors.New("required_accounts_unavailable: no database")
	}
	if auth.InstalledCapabilityCatalog() == nil {
		return nil, errors.New("required_accounts_unavailable: the cluster's roles are not loaded yet")
	}
	people := []AccountlessPerson{}
	err := e.database().RunInTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead}, func(ctx context.Context, tx bun.Tx) error {
		dir, err := loadAccountDirectory(ctx, tx)
		if err != nil {
			return err
		}
		s := &accountAccessState{users: dir.users, groups: dir.groups, members: dir.members, invitations: dir.invitations, grants: dir.grants}
		ids := accountlessFrom(s)
		if len(ids) == 0 {
			return nil
		}
		var listedIDs []string
		if err := tx.NewRaw(`SELECT user_id FROM account_required_list WHERE user_id = ANY(?::text[])`, pq.Array(ids)).Scan(ctx, &listedIDs); err != nil {
			return err
		}
		listed := make(map[string]bool, len(listedIDs))
		for _, id := range listedIDs {
			listed[id] = true
		}
		for _, id := range ids {
			p := accountRowPayload(s.users[id])
			people = append(people, AccountlessPerson{
				ID: id, Name: stringFromAny(p["displayName"]), Email: stringFromAny(p["primaryEmail"]),
				Role: stringFromAny(p["role"]), Listed: listed[id],
			})
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("required_accounts: reading the people in no account: %w", err)
	}
	sort.SliceStable(people, func(i, j int) bool {
		if people[i].Name != people[j].Name {
			return people[i].Name < people[j].Name
		}
		return people[i].ID < people[j].ID
	})
	return people, nil
}

// dayOneListKey is the request memo's key for one person's day-one answer. A
// named type, because the memo's other entries are keyed by ids a person may
// choose (accountAccessStateKey says why that matters).
type dayOneListKey string

type dayOneListEntry struct {
	once             sync.Once
	listed, recorded bool
	err              error
}

// dayOneListed answers whether the day-one list is recorded on this
// installation (recorded) and whether userID, in either spelling, is on it
// (listed).
//
// READ FROM ROWS ON EVERY REQUEST, never from memory one node holds: the list
// is recorded on whichever node runs the pass first, and every node must read
// it on its next request. Memoised for the request when the account scope memo
// is installed, the error with the rest, so one request gives one answer
// (contentIdentityRole's rule); the memo is a cost measure, never a
// correctness input.
//
// A FAILED READ IS AN ERROR, never "not listed": a caller deciding something
// about a person must not read a blink of the database as "this person was not
// in no account on that day". One case is not a failure: on a database the
// migration has not reached there are no list tables, and the list has never
// been recorded there. That answers not recorded, as the pass not having run
// does, which is what a node of this release serving before the migration job
// has run must answer.
func (e *MemQLEngine) dayOneListed(ctx context.Context, userID string) (listed, recorded bool, err error) {
	userID = BareShortId(userID)
	memo, _ := ctx.Value(accountScopeMemoKey{}).(*accountScopeMemo)
	if memo == nil {
		return e.readDayOneListed(ctx, userID)
	}
	entry := &dayOneListEntry{}
	cached, _ := memo.access.LoadOrStore(dayOneListKey(userID), entry)
	entry = cached.(*dayOneListEntry)
	entry.once.Do(func() { entry.listed, entry.recorded, entry.err = e.readDayOneListed(ctx, userID) })
	return entry.listed, entry.recorded, entry.err
}

// readDayOneListed is dayOneListed's read, one statement, for a bare user id.
func (e *MemQLEngine) readDayOneListed(ctx context.Context, userID string) (listed, recorded bool, err error) {
	if e == nil || e.database() == nil {
		return false, false, errors.New("required_accounts_unavailable: no database")
	}
	err = e.database().QueryRowContext(ctx, `SELECT
		COALESCE((SELECT listed_at IS NOT NULL FROM account_required_state WHERE id), false),
		EXISTS (SELECT 1 FROM account_required_list WHERE user_id = ?)`, userID).Scan(&recorded, &listed)
	if sqlState(err) == "42P01" {
		return false, false, nil
	}
	if err != nil {
		return false, false, fmt.Errorf("required_accounts: reading the day-one list: %w", err)
	}
	return listed, recorded, nil
}
