package memql

// session_account.go -- THE ACCOUNT A SIGN-IN SESSION ACTS IN: the accounts a
// person is in, the account a session acts in, and the switch between them
// (account switching, Task 1.3; design record
// docs/superpowers/specs/2026-12-01-account-switching-design.md, sections 1,
// 2, 4, 10 and 12).
//
// A person in several accounts acts in one of them at a time, chosen per
// sign-in session. This file answers three questions and writes the two tables
// of migration 20261201100000_session_account (session_account, one row per
// sign-in session keyed by the token's sid, and account_last_used, one row per
// person):
//
//   - PersonAccounts: the accounts a person is in, with the role each gives
//     them. It is the list the shell shows at sign-in and in Profile, and the
//     one test every other function here asks.
//   - SessionAccountFor: the account a session acts in, read from its row, or
//     chosen by section 2's rules and written at the session's first request.
//   - SwitchSessionAccount: the person's own choice, at sign-in or from
//     Profile. LastAccount reads what the last choice left.
//
// STATE TODAY (Push 1): nothing reads these answers to decide what a person may
// reach. The stream and HTTP binding (Task 1.5) puts the session's account on
// a request's context, the call's account follows it for new rows (Task 1.7),
// and only Push 4 narrows reads and writes to it.
//
// # Nothing here lives in one node's memory
//
// Both tables are in Postgres and every answer is read from rows when it is
// asked, never from a cache a node holds, so a switch made through one replica
// is the answer on the next request to another (record section 12). Nothing is
// memoised for longer than one call: the reads below use fresh request memos
// (OrganizationReadContext) and go straight to the database through the
// authority readers (authorityRow, authorityRows, readClientAccountRoles,
// membershipsFor), never through the query path, so the engine's result cache
// is never asked either. A stream's context carries a memo that lives as long
// as the stream; a membership answer taken from it would let a session start,
// or a switch pass, in an account the person was removed from minutes ago.
//
// # "In an account" is client approval's answer
//
// The client approval design decides who is in a client account
// (readClientAccountRoles: its owner, or a membership of its own group that
// counts, which for primary staff means one the account itself approved or the
// engine placed for a recorded reason). The primary account is primary staff's
// by rule (auth.IsClusterOperator of the stored role), and anybody else's
// through a membership of its own group or by being the person its row names
// as its owner, as accountAccessState.rowRole answers for it. Only active
// accounts count: an archived account places nobody, and the shell offers
// nothing that a switch would then refuse.
//
// # A failed read writes nothing
//
// Each function here answers an error when a read behind it failed, never "in
// no account". A session's row outlives the request that wrote it, so a
// default chosen from a partial picture (the last account unreadable, the
// memberships unreadable) would put the session in the wrong account for good,
// and a switch judged on a failed read would refuse, or allow, a choice the
// rows do not support. The caller binds no account for that one request and
// asks again on the next (Task 1.5).
//
// # Retained data
//
// SessionAccountPruner (session_account_retention.go, Task 1.9) removes a
// session's row once the latest authSession version proves the session has been
// ended for at least 24 hours: revoked, expired, idle too long, or past the
// absolute maximum. A latest-version fence in the DELETE protects a refresh
// that commits during the sweep. Unknown or malformed session data is kept
// rather than guessed away. A person's last
// account is kept until their next choice overwrites it. Neither table is
// exported or backed up (record section 1), so a restored cluster starts every
// session again by section 2's rules.
//
// Regression tests: session_account_db_test.go (the list, the defaults, the
// reset, the switch, two replicas racing on one session, the invitation's last
// account) and session_account_retention_db_test.go (the ended-session sweep).

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
)

// PersonAccount is one account a person is in, as the list at sign-in and in
// Profile shows it.
type PersonAccount struct {
	AccountID string `json:"accountId"` // bare
	Name      string `json:"name"`
	Primary   bool   `json:"primary"` // the primary account, `self`
	Role      string `json:"role"`    // in a client account the role it gave (owner, developer, admin, member, viewer); in the primary account the person's cluster role
}

// ErrAccountSwitchRefused is the answer to a switch into an account the person
// is not in, or one that is no longer active. An exported value so the stream's
// switch (Task 1.4) can tell it, with errors.Is, from a read that failed: the
// first is audited as a refused switch and answered by reading the list again,
// the second is a failure to try again.
var ErrAccountSwitchRefused = errors.New("account_switch_refused: you are not in that account, or it is no longer active")

// ErrSessionAccountMismatch is the answer for a session whose row names another
// person. A session is one person's: its sid comes from a token identity
// issued to them, so a row naming somebody else is never read, rewritten or
// taken over, whichever replica asks.
var ErrSessionAccountMismatch = errors.New("session_account_mismatch: this sign-in session belongs to another person")

var (
	errSessionAccountUnavailable = errors.New("session_account_unavailable: this node has no database")
	errSessionAccountInvalid     = errors.New("session_account_invalid: a session id and a person are both required")
	errPersonAccountsInvalid     = errors.New("person_accounts_invalid: no person named")
	errSessionAccountBusy        = errors.New("session_account_busy: the session's account kept changing while it was read; try again")
)

// sessionAccountAttempts bounds SessionAccountFor's loop. Another attempt is
// taken only when the row changed between the read that judged it and the
// write that replaced it (a switch or another replica's reset landing in
// between); three is more than two writers racing on one sign-in can need.
const sessionAccountAttempts = 3

// upsertLastAccountSQL makes an account a person's last account, overwriting
// the one before. One statement for the switch and the invitation's acceptance.
const upsertLastAccountSQL = `INSERT INTO account_last_used (user_id, account_id, set_at) VALUES (?, ?, now())
	ON CONFLICT (user_id) DO UPDATE SET account_id = EXCLUDED.account_id, set_at = EXCLUDED.set_at`

// sessionAccountRow is one stored row of session_account.
type sessionAccountRow struct {
	SessionID string    `bun:"session_id"`
	UserID    string    `bun:"user_id"`
	AccountID string    `bun:"account_id"`
	SetBy     string    `bun:"set_by"`
	SetAt     time.Time `bun:"set_at"`
}

func (r sessionAccountRow) answer() auth.SessionAccount {
	return auth.SessionAccount{Account: r.AccountID, SetBy: r.SetBy}
}

// PersonAccounts is every account the person userID is in, the primary account
// first, then by name, then by id (the file header says what "in" means and
// why every read is fresh). A missing or inactive person is in no account, an
// empty list and no error. A read that failed is an error, never an empty list:
// the list decides which switches are refused, and "in nothing" from a blink
// of the database would refuse them all, and through SessionAccountFor start
// sessions in no account.
func (e *MemQLEngine) PersonAccounts(ctx context.Context, userID string) ([]PersonAccount, error) {
	accounts, _, err := e.personAccounts(ctx, userID)
	return accounts, err
}

// personAccounts is PersonAccounts with the person's stored role beside it,
// which SessionAccountFor's call-account rule asks for without a second read.
func (e *MemQLEngine) personAccounts(ctx context.Context, userID string) ([]PersonAccount, auth.Role, error) {
	userID = BareShortId(strings.TrimSpace(userID))
	if userID == "" {
		return nil, "", errPersonAccountsInvalid
	}
	if e == nil {
		return nil, "", errSessionAccountUnavailable
	}
	db := e.authorityReader(ctx)
	if db == nil {
		return nil, "", errSessionAccountUnavailable
	}

	// THE PERSON IS JUDGED AS CLIENT APPROVAL JUDGES THEM: the newest user row,
	// activeAuthorityUser and the stored role string, the evidence
	// readClientAccountRoles and inAccount read. organizationUserRole would also
	// drop a role the catalog does not know and read a row with no `active` key
	// as active, and either would let this list disagree with the client
	// accounts it is merged with below.
	user, found, err := authorityRow(ctx, db, conceptIdentityUser, userID)
	if err != nil {
		return nil, "", fmt.Errorf("person_accounts_unreadable: reading the person: %w", err)
	}
	person := accountRowPayload(user)
	if !found || !activeAuthorityUser(person) {
		return []PersonAccount{}, "", nil
	}
	role := auth.Role(strings.TrimSpace(stringFromAny(person["role"])))
	operator := auth.IsClusterOperator(role)
	// A role scoped to one account bounds its holder to that account, the way
	// resolveAccountScope drops their memberships anywhere else: the list may
	// not offer an account the person's role cannot act in.
	scoped := BareShortId(auth.RoleAccountScope(role))
	primary := primaryAccountBareId()

	accountRows, err := authorityRows(ctx, db, conceptAccount)
	if err != nil {
		return nil, "", fmt.Errorf("person_accounts_unreadable: reading the accounts: %w", err)
	}
	accounts := authorityRowsByBareID(accountRows)

	// The error form, never clientAccountRoles: that one answers "in nothing"
	// for a failed read, the tolerant answer for a gate and the wrong one here
	// (the doc above).
	clientRoles, err := e.readClientAccountRoles(ctx, userID)
	if err != nil {
		return nil, "", fmt.Errorf("person_accounts_unreadable: reading the client accounts: %w", err)
	}

	// THE PRIMARY ACCOUNT, as rowRole answers it: primary staff by rule, the
	// person its row names as its owner (normally the primary owner, an
	// operator anyway), and anybody else through an active membership of its
	// own group. The memberships are read only when nothing else has answered
	// and the person's role could act there at all.
	inPrimary := operator || BareShortId(stringFromAny(accountRowPayload(accounts[primary])["ownerUserId"])) == userID
	// A role scoped to the primary account places its holder there by rule, as
	// client approval's accountlessFrom counts them (they are never "in no
	// account"), so no acct-self membership is asked of them (Task 1.4).
	if scoped != "" && scoped == primary {
		inPrimary = true
	}
	if !inPrimary && (scoped == "" || scoped == primary) {
		held, err := e.freshMemberships(ctx, userID)
		if err != nil {
			return nil, "", fmt.Errorf("person_accounts_unreadable: reading the memberships: %w", err)
		}
		// groupAccounts holds only the ACTIVE groups an active membership
		// places the person in, so this is "an active membership of the
		// primary account's own group, which stands" (acct-self is only ever
		// that group: it is written with the account and named for it).
		inPrimary = held.groupAccounts["acct-"+primary] == primary
	}

	out := make([]PersonAccount, 0, len(clientRoles)+1)
	add := func(account, accountRole string) {
		row, ok := accounts[account]
		payload := accountRowPayload(row)
		if !ok || stringFromAny(payload["status"]) != "active" {
			return
		}
		if scoped != "" && scoped != account {
			return
		}
		out = append(out, PersonAccount{
			AccountID: account,
			Name:      strings.TrimSpace(stringFromAny(payload["name"])),
			Primary:   account == primary,
			Role:      accountRole,
		})
	}
	if inPrimary {
		// In the primary account cluster roles keep their meaning (P29), so the
		// role shown there is the cluster role.
		add(primary, string(role))
	}
	for account, accountRole := range clientRoles {
		add(account, string(accountRole))
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Primary != out[j].Primary {
			return out[i].Primary
		}
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].AccountID < out[j].AccountID
	})
	return out, role, nil
}

// freshMemberships is the person's memberships read anew, with a failed read
// told apart from "in no group". On a fresh memo, because the memo on ctx can
// be a stream's and as old as the stream (the file header), and under a holder
// that hears a failure the membership reader would otherwise swallow.
func (e *MemQLEngine) freshMemberships(ctx context.Context, userID string) (memberships, error) {
	rctx, failures := e.OrganizationReadContext(ctx)
	held := e.membershipsFor(rctx, userID)
	if err := failures.Err(); err != nil {
		return memberships{}, err
	}
	return held, nil
}

// SessionAccountFor is the account the sign-in session sessionID (the bare id
// of the person's v1:identity:authSession row, the access token's sid) acts in,
// for the person userID. door is the bare account of the live front door the
// request came through, or "" (Task 1.5 resolves it; nothing here trusts a
// host).
//
// A session that has a row answers it, while it still stands
// (sessionRowStands). One that has none is given one, by the record's section
// 2 (firstSessionAccount). A row that no longer stands is reset to the
// defaults and written `default` (the comment at the reset says why, and
// resetSessionAccount how it avoids overwriting a newer choice).
func (e *MemQLEngine) SessionAccountFor(ctx context.Context, sessionID, userID, door string) (auth.SessionAccount, error) {
	sessionID = BareShortId(strings.TrimSpace(sessionID))
	userID = BareShortId(strings.TrimSpace(userID))
	door = BareShortId(strings.TrimSpace(door))
	if sessionID == "" || userID == "" {
		return auth.SessionAccount{}, errSessionAccountInvalid
	}
	if e == nil || e.database() == nil {
		return auth.SessionAccount{}, errSessionAccountUnavailable
	}
	db := e.database()
	for attempt := 0; attempt < sessionAccountAttempts; attempt++ {
		row, found, err := readSessionAccount(ctx, db, sessionID)
		if err != nil {
			return auth.SessionAccount{}, err
		}
		if found && BareShortId(row.UserID) != userID {
			return auth.SessionAccount{}, ErrSessionAccountMismatch
		}
		accounts, role, err := e.personAccounts(ctx, userID)
		if err != nil {
			return auth.SessionAccount{}, err
		}

		if found {
			if sessionRowStands(row, accounts) {
				return row.answer(), nil
			}
			// THE PERSON LEFT THE SESSION'S ACCOUNT, or it was archived (record
			// section 10). The row is reset to the defaults, rules 2 to 5 of
			// section 2, and written `default` whatever set it before, so the
			// shell offers the list again instead of acting in an account the
			// person is no longer in. The door rule is not asked: switching on
			// a front door is not in this work (record, "Not in this work"),
			// and a front-door session whose person is not in the door's
			// account is told so by the shell (section 3), never moved into
			// the door's account by a reset.
			next, err := e.defaultSessionAccount(ctx, userID, role, accounts)
			if err != nil {
				return auth.SessionAccount{}, err
			}
			if next == row.AccountID && row.SetBy == auth.SessionAccountDefault {
				// The defaults answer what the row already holds: no account,
				// for a person in several accounts none of rules 2 to 4 picks.
				// The shell asks them to choose; writing the same row again on
				// every request until they do would change nothing.
				return row.answer(), nil
			}
			replaced, err := resetSessionAccount(ctx, db, row, next, e.sessionAccountNodeID())
			if err != nil {
				return auth.SessionAccount{}, err
			}
			if replaced {
				return auth.SessionAccount{Account: next, SetBy: auth.SessionAccountDefault}, nil
			}
			// The row changed between the read and the write: judge what is
			// there now instead of overwriting it.
			continue
		}

		chosen, err := e.firstSessionAccount(ctx, userID, door, role, accounts)
		if err != nil {
			return auth.SessionAccount{}, err
		}
		// INSERT IF ABSENT, THEN READ BACK. Two replicas can serve a session's
		// first requests at once (a stream and an HTTP route, or two tabs), and
		// each may choose differently (a door, a last account written in
		// between). The first insert wins, the second does nothing, and both
		// answer the row that was written, so the session acts in one account
		// on every node (TestTwoReplicasStartingOneSessionWriteOneRow).
		if _, err := db.ExecContext(ctx, `INSERT INTO session_account (session_id, user_id, account_id, set_by, set_at, node_id)
			VALUES (?, ?, ?, ?, now(), ?) ON CONFLICT (session_id) DO NOTHING`,
			sessionID, userID, chosen.Account, chosen.SetBy, e.sessionAccountNodeID()); err != nil {
			return auth.SessionAccount{}, fmt.Errorf("session_account: writing the session's account: %w", err)
		}
		stored, found, err := readSessionAccount(ctx, db, sessionID)
		if err != nil {
			return auth.SessionAccount{}, err
		}
		if !found {
			// Nothing removes a row today; a row gone between the insert and
			// the read is somebody's cleanup, and the next attempt starts over.
			continue
		}
		if BareShortId(stored.UserID) != userID {
			return auth.SessionAccount{}, ErrSessionAccountMismatch
		}
		return stored.answer(), nil
	}
	return auth.SessionAccount{}, errSessionAccountBusy
}

// sessionRowStands reports whether a stored row still holds for the person
// whose accounts are accounts. An account holds while the person is in it and
// it is active. An empty account is "no account", which holds only while the
// person is in no account: once they are placed somewhere the session starts
// again by the defaults, rather than acting in nothing while it could act in
// their account.
func sessionRowStands(row sessionAccountRow, accounts []PersonAccount) bool {
	if row.AccountID == "" {
		return len(accounts) == 0
	}
	return listedAccount(accounts, row.AccountID)
}

// listedAccount reports whether account (bare) is one of accounts.
func listedAccount(accounts []PersonAccount, account string) bool {
	account = BareShortId(account)
	if account == "" {
		return false
	}
	for _, a := range accounts {
		if a.AccountID == account {
			return true
		}
	}
	return false
}

// firstSessionAccount is the account a session with no row starts in (record,
// section 2): the front door the request came through, when the person is in
// its account, written `door`, which counts as chosen (P24: "a URL that belongs
// to an account skips the chooser"); otherwise the defaults, written `default`.
// A door the person is not in is passed over rather than refused: the shell
// tells such a person they are not in the door's account (section 3), and the
// session must still answer something for the request in hand.
func (e *MemQLEngine) firstSessionAccount(ctx context.Context, userID, door string, role auth.Role, accounts []PersonAccount) (auth.SessionAccount, error) {
	if door != "" && listedAccount(accounts, door) {
		return auth.SessionAccount{Account: door, SetBy: auth.SessionAccountDoor}, nil
	}
	account, err := e.defaultSessionAccount(ctx, userID, role, accounts)
	if err != nil {
		return auth.SessionAccount{}, err
	}
	return auth.SessionAccount{Account: account, SetBy: auth.SessionAccountDefault}, nil
}

// defaultSessionAccount is rules 2 to 5 of the record's section 2, in order:
//
//  2. the person's last account, while they are still in it and it is active:
//     what they chose last time is what they most likely want again, and the
//     shell preselects it in the list;
//  3. the only account they are in, which a person in one account never sees
//     a list for (P24);
//  4. the call's account (CallAccount), the rule that decided where their rows
//     went before account switching, taken only when it names one of their
//     accounts: it can answer the primary account for a person the day-one
//     list names, or an account they reach only through a custom group, and a
//     session acting in an account the person is not in would be a choice
//     nobody made;
//  5. none, for a person in no account.
func (e *MemQLEngine) defaultSessionAccount(ctx context.Context, userID string, role auth.Role, accounts []PersonAccount) (string, error) {
	last, err := e.LastAccount(ctx, userID)
	if err != nil {
		return "", err
	}
	if listedAccount(accounts, last) {
		return BareShortId(last), nil
	}
	if len(accounts) == 1 {
		return accounts[0].AccountID, nil
	}
	if len(accounts) == 0 {
		// Rule 4 is taken only when it names one of the person's accounts, and
		// they have none: no read can change that.
		return "", nil
	}
	call, err := e.callAccountOfPerson(ctx, userID, role)
	if err != nil {
		return "", err
	}
	if listedAccount(accounts, call) {
		return BareShortId(call), nil
	}
	return "", nil
}

// callAccountOfPerson is CallAccount asked for a context whose actor is the
// person, with the role their user row stores.
//
// THE SESSION'S OWN BINDING IS SET ASIDE. CallAccount answers a bound session
// account first (account switching, Task 1.7), and a caller's context may
// already carry one for this person (a stream re-reading its row at a token
// rotation); asked as it stands, the rule would answer the session's account
// from the session's account. A binding with no account states nothing and
// falls through to the rules below it, so binding one here asks exactly the
// rule as it stood before account switching. An entry point's stated account
// (auth.ContextWithCallAccount) is kept: it is part of that rule, and its
// answer is still taken only when the person is in that account.
//
// On fresh memos, and under a holder that hears a failed read: CallAccount
// answers "" for a read that failed, which here would read as "none" and be
// written into the session's row for good.
func (e *MemQLEngine) callAccountOfPerson(ctx context.Context, userID string, role auth.Role) (string, error) {
	person := auth.ContextWithAccess(ctx, &auth.AccessContext{UserId: userID, Role: role})
	person = auth.ContextWithSessionAccount(person, userID, auth.SessionAccount{SetBy: auth.SessionAccountDefault})
	rctx, failures := e.OrganizationReadContext(person)
	account := BareShortId(e.CallAccount(rctx))
	if err := failures.Err(); err != nil {
		return "", fmt.Errorf("session_account: reading the call's account: %w", err)
	}
	return account, nil
}

// resetSessionAccount replaces a row that no longer stands with next, written
// `default`, only while the row is still exactly what was read. It reports
// whether it replaced it.
//
// COMPARE AND SET, NOT A PLAIN UPDATE. The row was judged from reads made
// before this write, and in between the person may have switched (a `chosen`
// row naming an account they are in) or another replica may have reset it
// already. A plain update would write the stale default over that choice; this
// one matches nothing then, and the caller reads the row again.
func resetSessionAccount(ctx context.Context, db bun.IDB, row sessionAccountRow, next, nodeID string) (bool, error) {
	res, err := db.ExecContext(ctx, `UPDATE session_account
		   SET account_id = ?, set_by = ?, set_at = now(), node_id = ?
		 WHERE session_id = ? AND user_id = ? AND account_id = ? AND set_by = ? AND set_at = ?`,
		next, auth.SessionAccountDefault, nodeID,
		row.SessionID, row.UserID, row.AccountID, row.SetBy, row.SetAt)
	if err != nil {
		return false, fmt.Errorf("session_account: resetting the session's account: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, fmt.Errorf("session_account: resetting the session's account: %w", err)
	}
	return n == 1, nil
}

// readSessionAccount reads one session's row by its key.
func readSessionAccount(ctx context.Context, db bun.IDB, sessionID string) (sessionAccountRow, bool, error) {
	var rows []sessionAccountRow
	if err := db.NewRaw(`SELECT session_id, user_id, account_id, set_by, set_at
		  FROM session_account WHERE session_id = ?`, sessionID).Scan(ctx, &rows); err != nil {
		return sessionAccountRow{}, false, fmt.Errorf("session_account: reading the session's account: %w", err)
	}
	if len(rows) == 0 {
		return sessionAccountRow{}, false, nil
	}
	return rows[0], true, nil
}

// sessionAccountNodeID is this node's id for the node_id column, as app/run.go
// names the node (SetReadinessIdentity), or "" on an engine nothing named. The
// column says which replica last wrote a row, for a person reading the table
// while diagnosing; nothing decides anything by it.
func (e *MemQLEngine) sessionAccountNodeID() string {
	if e == nil {
		return ""
	}
	return e.readinessNodeId
}

// SwitchSessionAccount makes account (bare) the account the session sessionID
// acts in, as the person userID's own choice, and their last account. It
// answers the session's account before the switch (the zero value when the
// session had no row yet) and after it.
//
// Refused with ErrAccountSwitchRefused when the person is not in the account or
// it is not active, judged on a fresh read of PersonAccounts; with
// ErrSessionAccountMismatch when the session's row is another person's.
//
// ONE TRANSACTION: the session's row and the person's last account change
// together or not at all, so a person who switched is never offered their old
// account first at their next sign-in, nor a last account their session never
// acted in. The session's row is read FOR UPDATE first, so the account it
// answers as "before" is the one this switch replaced. A choice of the account
// the session already acts in is still written: the sign-in list's Continue on
// the preselected account is a choice (record section 3), and it turns a
// `default` row into a `chosen` one, which is what keeps the list from showing
// again on a reload.
//
// The check and the write are not one serialized step: a person removed from
// the account between the two keeps a row naming it, and the next
// SessionAccountFor finds that it no longer stands and resets it (record
// section 10). Serializing them would mean the account authority lock, which
// every identity write in the cluster waits on, for a choice that is corrected
// on the next read anyway.
func (e *MemQLEngine) SwitchSessionAccount(ctx context.Context, sessionID, userID, account string) (from, to auth.SessionAccount, err error) {
	sessionID = BareShortId(strings.TrimSpace(sessionID))
	userID = BareShortId(strings.TrimSpace(userID))
	account = BareShortId(strings.TrimSpace(account))
	if sessionID == "" || userID == "" {
		return auth.SessionAccount{}, auth.SessionAccount{}, errSessionAccountInvalid
	}
	if e == nil || e.database() == nil {
		return auth.SessionAccount{}, auth.SessionAccount{}, errSessionAccountUnavailable
	}
	accounts, _, err := e.personAccounts(ctx, userID)
	if err != nil {
		return auth.SessionAccount{}, auth.SessionAccount{}, err
	}
	if !listedAccount(accounts, account) {
		return auth.SessionAccount{}, auth.SessionAccount{}, ErrAccountSwitchRefused
	}
	nodeID := e.sessionAccountNodeID()
	err = e.database().RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		var rows []sessionAccountRow
		if err := tx.NewRaw(`SELECT session_id, user_id, account_id, set_by, set_at
			  FROM session_account WHERE session_id = ? FOR UPDATE`, sessionID).Scan(ctx, &rows); err != nil {
			return err
		}
		if len(rows) == 1 {
			if BareShortId(rows[0].UserID) != userID {
				return ErrSessionAccountMismatch
			}
			from = rows[0].answer()
		}
		// The WHERE on the update refuses a row of another person that was
		// inserted after the read above found none: nothing is updated, and the
		// switch is refused rather than taking the row over.
		res, err := tx.ExecContext(ctx, `INSERT INTO session_account (session_id, user_id, account_id, set_by, set_at, node_id)
			VALUES (?, ?, ?, ?, now(), ?)
			ON CONFLICT (session_id) DO UPDATE
			   SET account_id = EXCLUDED.account_id, set_by = EXCLUDED.set_by,
			       set_at = EXCLUDED.set_at, node_id = EXCLUDED.node_id
			 WHERE session_account.user_id = EXCLUDED.user_id`,
			sessionID, userID, account, auth.SessionAccountChosen, nodeID)
		if err != nil {
			return err
		}
		if n, err := res.RowsAffected(); err != nil {
			return err
		} else if n == 0 {
			return ErrSessionAccountMismatch
		}
		_, err = tx.ExecContext(ctx, upsertLastAccountSQL, userID, account)
		return err
	})
	if err != nil {
		if errors.Is(err, ErrSessionAccountMismatch) {
			return auth.SessionAccount{}, auth.SessionAccount{}, err
		}
		return auth.SessionAccount{}, auth.SessionAccount{}, fmt.Errorf("session_account: switching the session's account: %w", err)
	}
	return from, auth.SessionAccount{Account: account, SetBy: auth.SessionAccountChosen}, nil
}

// LastAccount is the account the person userID last chose, by a switch or the
// sign-in list, or was last invited into; "" when nothing has been written for
// them. It says nothing about whether they are still in it: a reader asks
// PersonAccounts for that, as defaultSessionAccount does.
func (e *MemQLEngine) LastAccount(ctx context.Context, userID string) (string, error) {
	userID = BareShortId(strings.TrimSpace(userID))
	if userID == "" {
		return "", errPersonAccountsInvalid
	}
	if e == nil || e.database() == nil {
		return "", errSessionAccountUnavailable
	}
	var accounts []string
	if err := e.database().NewRaw(`SELECT account_id FROM account_last_used WHERE user_id = ?`, userID).Scan(ctx, &accounts); err != nil {
		return "", fmt.Errorf("session_account: reading the person's last account: %w", err)
	}
	if len(accounts) == 0 {
		return "", nil
	}
	return accounts[0], nil
}

// rememberInvitedAccount makes the account an accepted invitation just placed a
// person in their last account, inside the acceptance's own transaction
// (account switching, Task 1.7b; record section 2), so the first sign-in
// afterwards preselects the account they were invited into rather than one an
// older choice or the call's rule names. In the same transaction, so the last
// account is written exactly when the place commits.
//
// THE ACCEPTANCE MUST NOT DEPEND ON IT. A failed statement aborts a Postgres
// transaction, and this one also holds the person's place and the spent
// invitation's account change, so the write runs under a savepoint: a failure
// (the table not there yet on a database the migration has not reached, a
// constraint) is rolled back to the savepoint and logged, and the place
// commits without it. The person then starts in whichever account section 2's
// other rules choose, which is what happened before account switching. Only a
// transaction that can no longer commit (the savepoint, or the rollback to it,
// failing) is an error, so the acceptance fails as a whole instead of a commit
// of an aborted transaction quietly writing nothing.
func (e *MemQLEngine) rememberInvitedAccount(ctx context.Context, tx bun.Tx, userID, accountID string) error {
	if _, err := tx.ExecContext(ctx, `SAVEPOINT invitation_last_account`); err != nil {
		return fmt.Errorf("account_invitation: recording the last account: %w", err)
	}
	if _, err := tx.ExecContext(ctx, upsertLastAccountSQL, BareShortId(userID), BareShortId(accountID)); err != nil {
		if _, rbErr := tx.ExecContext(ctx, `ROLLBACK TO SAVEPOINT invitation_last_account`); rbErr != nil {
			return fmt.Errorf("account_invitation: recording the last account: %w (and the rollback to the savepoint failed: %v)", err, rbErr)
		}
		if e.Component != nil && e.Logger != nil && ctx.Err() == nil {
			e.Logger.Warn("invitation accepted, but its account could not be recorded as the person's last account; their next sign-in starts by the other rules",
				"component", ComponentName, "user", BareShortId(userID), "account", BareShortId(accountID), "error", err)
		}
		return nil
	}
	if _, err := tx.ExecContext(ctx, `RELEASE SAVEPOINT invitation_last_account`); err != nil {
		return fmt.Errorf("account_invitation: recording the last account: %w", err)
	}
	return nil
}
