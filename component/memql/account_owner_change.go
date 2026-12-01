package memql

// CHANGING A CLIENT ACCOUNT'S OWNER (client approval design,
// docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md,
// step 2, D10 and D12).
//
// A client account's owner changes in two ways, and both are this file:
//
//   - its own owner hands it to one of its people (the transfer a client
//     always had);
//   - the primary owner replaces its owner, at any time and from outside the
//     account (D10). Before this step the cluster owner could already do it,
//     silently and with any member; the design keeps the power and makes it
//     deliberate and visible.
//
// WHO, AND TO WHOM, is ownerChangeRefusal, the one rule, which the change and
// its preview both ask. The account's owner or the primary owner may make the
// change, and nobody else. The new owner must already be in the account by the
// account's own say (inAccount), must not be primary staff, and must not hold a
// role scoped to another account. "Not primary staff" binds the account's own
// owner too, a default built while the owner could not be asked and his to
// overrule (its cost: a client cannot hand its account back). A client account
// whose owner is primary staff below the owner must not exist, whoever writes
// it (the stand-in, account_stand_in.go), because its Owner is the one who
// admits primary staff to it, and the primary owner naming himself would make
// D10's remedy a way for the cluster to take any client's account. What
// protects the client from an owner the cluster controls is not this rule but
// the record and the emails: whoever runs the cluster could still appoint a
// person they control.
//
// THE PRIMARY OWNER is primaryOwnerOf's person (unplaced_rows.go), read from
// rows inside the transaction that decides (primaryOwnerInTx): the person the
// primary account names, held to an active user whose stored role is owner.
// Never the role a request carries: a second owner-role user (an older install,
// a test database) is not the primary owner, and nor is anybody on a cluster
// whose primary account names nobody while several people hold the owner role,
// which is the client boundary pass's answer too
// (TestThePrimaryOwnerIsWhomThePrimaryAccountNames).
//
// ONE TRANSACTION (applyOwnerChange): the previous owner's Developer place when
// they are still active (D12; an inactive previous owner is left out), the new
// owner's membership, the owner reference and the access revision, one audit
// row and the notices, all through accountAccessWriter under
// accountAuthorityLock, which the caller holds. A failure anywhere rolls all of
// it back, so nobody is told of a change that did not happen and no change goes
// untold (TestTheReplacementIsOneTransaction). Nothing here changes the owner of
// an organization row: the account's own row moves its owner reference, and
// what is recorded under the account keeps its owner (organizationRestore).
//
// ANNOUNCED, every time, also a default built in the owner's absence (its
// cost: one more email per handover). A replacement tells the previous owner
// and the new one; a client's own handover tells the new owner, because the
// previous owner made it. The new owner's notice lists every primary person in
// the account after the change, which is D12's list: the new owner decides who
// stays. The notices go through the outbox (account_notices.go) and carry no
// link.
//
// THE PREVIEW (PreviewAccountOwnerChange) is the screen's look before it
// confirms: the same state, the same rule and the same notices, in a read-only
// transaction under no lock, writing nothing
// (TestThePreviewWritesNothingAndShowsWhatTheChangeWrites).
//
// Regression tests: account_owner_change_db_test.go; the preview builtin in
// integrations/accounts/owner_change_preview_db_test.go.

import (
	"context"
	"database/sql"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/core/id"
)

// conceptIdentityAuditEvent is the security log an owner change writes its
// record to, through accountAccessWriter (appendRow's closed list).
const conceptIdentityAuditEvent = "v1:identity:auditEvent"

// The audit actions of an owner change (v1:identity:auditEvent.action).
const (
	// The primary owner made the change (D10), from inside the account or out.
	auditAccountOwnerReplaced = "account_owner_replaced"
	// The account's own owner handed it on.
	auditAccountOwnerTransferred = "account_owner_transferred"
)

var (
	errOwnerChangeOwnerOnly    = errors.New("account_transfer_refused: only an owner can transfer ownership")
	errOwnerChangeChooseMember = errors.New("account_transfer_refused: choose an active member of this account")
	errOwnerChangePrimaryStaff = errors.New("account_transfer_refused: a client account's owner cannot be on the cluster's own staff")
	errOwnerChangeScopedRole   = errors.New("account_transfer_refused: this person's role belongs to another account")
	// The primary account's owner moves by the cluster's own transfer
	// (changeAccountAccess), which rewrites cluster roles and sends no notice,
	// so there is nothing for this preview to show.
	errOwnerChangePreviewPrimary = errors.New("account_owner_change_preview_refused: the primary account's owner moves by the cluster's own transfer, which sends no account notice")
)

// ownerChange is one change of a client account's owner. Every id is bare.
type ownerChange struct {
	accountID, previous, next, by string // bare ids; by is the account's owner or the primary owner
	invitation                    string // the owner invitation this completes, or ""
}

// AccountOwnerChangePreview is what changing a client account's owner to one
// person would do, answered without doing it.
type AccountOwnerChangePreview struct {
	Allowed bool
	Refusal string          // the error text the change would return; "" when allowed
	Notices []AccountNotice // the rows the change would write, recipients resolved
}

// primaryOwnerInTx is THE PRIMARY OWNER (primaryOwnerOf) as the caller's
// transaction sees it: from the users s already holds and one read of the
// primary account's row (none when s is that account). It is read in the
// transaction that decides, never from memory a node holds, so a replica that
// has not yet seen the primary account name its next owner cannot let the
// previous one act. "" when nobody qualifies.
func primaryOwnerInTx(ctx context.Context, db bun.IDB, s *accountAccessState) (string, error) {
	self := s.account
	if BareShortId(s.account.ID) != primaryAccountBareId() {
		row, _, err := authorityRow(ctx, db, conceptAccount, primaryAccountBareId())
		if err != nil {
			return "", err
		}
		self = row
	}
	return primaryOwnerFrom(self, s.users), nil
}

// ownerChangeRefusal is the one rule on who may change a client account's
// owner, and to whom; nil when allowed. The first refusal wins, so a person who
// may not make the change learns nothing about the person they named.
//
//  1. The account's owner or the primary owner, nobody else (the transfer's
//     refusal as it stood).
//  2. The new owner is in the account by its own say, inAccount, and is not
//     its owner already. A membership written from outside the account, which
//     does not count for a primary person, does not make them a candidate; the
//     primary account's transfer, which this rule is not, keeps main's rowRole.
//  3. The new owner is not primary staff (operator: stored role unscoped at
//     admin rank or above). This is what keeps the primary owner from naming
//     himself or another primary person, and it binds the account's own owner
//     too (see the file header).
//  4. The new owner's stored role is not scoped to another account: that role
//     bounds them to that account, so as this one's owner they could not reach
//     its rows. A role scoped to this account is fine.
func (s *accountAccessState) ownerChangeRefusal(primary, actor, target string) error {
	primary, actor, target = BareShortId(primary), BareShortId(actor), BareShortId(target)
	owner := s.owner()
	if actor == "" || (actor != owner && actor != primary) {
		return errOwnerChangeOwnerOnly
	}
	if target == "" || target == owner || s.inAccount(target) == "" {
		return errOwnerChangeChooseMember
	}
	if s.operator(target) {
		return errOwnerChangePrimaryStaff
	}
	role := auth.Role(stringFromAny(accountRowPayload(s.users[target])["role"]))
	if scope := BareShortId(auth.RoleAccountScope(role)); scope != "" && scope != BareShortId(s.account.ID) {
		return errOwnerChangeScopedRole
	}
	return nil
}

// ownerChangePlan is what an owner change records besides the rows it moves:
// whether the previous owner keeps a place, D12's list, the notices and the
// audit row.
//
// IT IS DECIDED FROM THE STATE BEFORE THE CHANGE, for the change and for its
// preview alike, so the preview cannot show other notices than the change
// writes. It describes the state after the change, which differs from the one
// before in two people only: the previous owner, who becomes a Developer when
// still active, and the new owner, who becomes the Owner. Everybody else's
// place is untouched by the change.
// TestThePrimaryOwnerReplacesAClientAccountsOwnerWithAMember holds the list
// against the stored rows read back afterwards.
type ownerChangePlan struct {
	kept    bool            // the previous owner is active and keeps a Developer place
	people  []NoticePerson  // the primary people in the account after the change
	notices []AccountNotice // ID "", recipients resolved from the state
	audit   map[string]any  // the audit row's payload
}

func (s *accountAccessState) planOwnerChange(primary string, c ownerChange, at time.Time) ownerChangePlan {
	plan := ownerChangePlan{kept: activeAuthorityUser(accountRowPayload(s.users[c.previous]))}
	after := func(userID string) auth.AccountRole {
		switch userID {
		case c.next:
			return auth.AccountOwner
		case c.previous:
			if plan.kept {
				return auth.AccountDeveloper
			}
			return ""
		}
		return s.inAccount(userID)
	}
	for uid := range s.users {
		if !s.operator(uid) {
			continue
		}
		if role := after(uid); role != "" {
			plan.people = append(plan.people, s.ownerChangePerson(uid, role))
		}
	}
	sort.Slice(plan.people, func(a, b int) bool {
		if plan.people[a].Name != plan.people[b].Name {
			return plan.people[a].Name < plan.people[b].Name
		}
		return plan.people[a].ID < plan.people[b].ID
	})

	named := func(userID string) *NoticePerson {
		p := s.ownerChangePerson(userID, after(userID))
		return &p
	}
	facts := func(people []NoticePerson) AccountNoticeFacts {
		return AccountNoticeFacts{
			AccountName:     strings.TrimSpace(stringFromAny(accountRowPayload(s.account)["name"])),
			By:              named(c.by),
			Previous:        named(c.previous),
			New:             named(c.next),
			KeptAsDeveloper: plan.kept,
			PrimaryPeople:   people,
			At:              at,
		}
	}
	notice := func(kind, recipient string, facts AccountNoticeFacts) AccountNotice {
		p := accountRowPayload(s.users[recipient])
		return AccountNotice{AccountID: c.accountID, Kind: kind, Facts: facts, Recipient: NoticePerson{
			ID:    recipient,
			Name:  strings.TrimSpace(stringFromAny(p["displayName"])),
			Email: strings.TrimSpace(stringFromAny(p["primaryEmail"])),
		}}
	}
	action := auditAccountOwnerTransferred
	if c.by == primary {
		// The primary owner's change, D10's: the previous owner is told, unless
		// he is the one who made it (an account he stood in for), and the new
		// owner is told who is in the account.
		action = auditAccountOwnerReplaced
		if plan.kept && c.previous != c.by {
			plan.notices = append(plan.notices, notice(AccountNoticeOwnerReplacedPrevious, c.previous, facts(nil)))
		}
		plan.notices = append(plan.notices, notice(AccountNoticeOwnerReplacedNew, c.next, facts(plan.people)))
	} else {
		// The account's own owner handed it on and needs no word of it.
		plan.notices = append(plan.notices, notice(AccountNoticeOwnerTransferredNew, c.next, facts(plan.people)))
	}

	kept := "left out"
	if plan.kept {
		kept = "developer"
	}
	ids := make([]string, 0, len(plan.people))
	for _, p := range plan.people {
		ids = append(ids, p.ID)
	}
	detail := map[string]any{"previousOwnerUserId": c.previous, "newOwnerUserId": c.next, "previousOwnerKept": kept, "primaryPeople": ids}
	if c.invitation != "" {
		detail["invitationId"] = c.invitation
	}
	by := accountRowPayload(s.users[c.by])
	plan.audit = map[string]any{
		"occurredAt": at.Format(time.RFC3339Nano),
		"category":   "admin",
		"action":     action,
		// Canonical, as createAuditEvent stores it: the field is a relationship
		// to the user, and readers compare it in that spelling.
		"actorUserId": conceptIdentityUser + ":" + c.by,
		"actorEmail":  strings.TrimSpace(stringFromAny(by["primaryEmail"])),
		"actorRole":   stringFromAny(by["role"]),
		"targetType":  "account",
		"targetId":    c.accountID,
		"targetEmail": strings.TrimSpace(stringFromAny(accountRowPayload(s.users[c.next])["primaryEmail"])),
		"outcome":     "success",
		"detail":      detail,
	}
	return plan
}

// ownerChangePerson is a person as an owner change's notices name them, with
// the role the account gives them after the change ("" for none).
func (s *accountAccessState) ownerChangePerson(userID string, role auth.AccountRole) NoticePerson {
	p := accountRowPayload(s.users[userID])
	return NoticePerson{
		ID:    userID,
		Name:  strings.TrimSpace(stringFromAny(p["displayName"])),
		Email: strings.TrimSpace(stringFromAny(p["primaryEmail"])),
		Role:  string(role),
	}
}

// applyOwnerChange makes one change of a client account's owner inside the
// caller's transaction, which holds accountAuthorityLock: the memberships, the
// owner reference, the audit row and the notices. ctx is the writer's context
// (newAccountAccessWriter), which carries accountAuthorityMutationKey.
//
// IT ASKS THE RULE ITSELF (ownerChangeRefusal), of the state this transaction
// holds, before it writes anything. Every path that changes a client account's
// owner comes through here (the transfer in changeAccountAccess, an accepted
// owner invitation in account_invitation_accept.go), and the store takes a
// writer carrying that key at
// its word for the account's next owner (validateAccountAuthorityAppend asks
// who the owner is only when an account is created), so a caller that forgot
// to ask could otherwise hand a client account to primary staff. A change
// that does not describe the account as the state
// holds it (another account, a previous owner who is not the owner, a writer
// recorded as somebody other than the person making it) is refused rather
// than repaired: it would record a falsehood
// (TestAnOwnerChangeIsCheckedWhereItIsWritten).
//
// IT APPENDS THE ACCOUNT'S ROW ITSELF, with the owner moved and the access
// revision advanced, so an owner change is whole whichever caller makes it, and
// a caller appends no account row after it: one version of the account per
// change, as for every other operation.
//
// The rows, in this order:
//   - the previous owner, when active, gets a Developer place of origin
//     transfer (D12: nobody from either side is removed by the change); an
//     inactive one gets no row and is told nothing;
//   - the new owner gets a Developer membership written by the person who made
//     the change, as the transfer always wrote it: they are the Owner by the
//     owner reference, and a place to fall back to if it moves on;
//   - the account's row; the audit row; the notices, last, so an outbox that
//     refuses them rolls everything back.
func (e *MemQLEngine) applyOwnerChange(ctx context.Context, tx bun.Tx, w *accountAccessWriter, s *accountAccessState, primary string, c ownerChange) error {
	c.accountID, c.previous, c.next, c.by = BareShortId(c.accountID), BareShortId(c.previous), BareShortId(c.next), BareShortId(c.by)
	primary = BareShortId(primary)
	accountID := BareShortId(s.account.ID)
	if accountID == primaryAccountBareId() || c.accountID != accountID || c.previous == "" || c.previous != s.owner() || BareShortId(w.actor) != c.by {
		return errors.New("account_owner_change_invalid: the change does not match the account it is made on")
	}
	if err := s.ownerChangeRefusal(primary, c.by, c.next); err != nil {
		return err
	}
	plan := s.planOwnerChange(primary, c, time.Now().UTC())
	group := "acct-" + accountID
	if plan.kept {
		if err := w.writeMember(ctx, group, c.previous, auth.AccountDeveloper, false, nil, membershipOriginTransfer); err != nil {
			return err
		}
	}
	if err := w.writeMember(ctx, group, c.next, auth.AccountDeveloper, false, nil, "added"); err != nil {
		return err
	}
	account := accountRowPayload(s.account)
	account["ownerUserId"] = conceptIdentityUser + ":" + c.next
	account["accessRevision"] = id.NewShortId()
	if err := w.appendRow(ctx, conceptAccount, accountID, account); err != nil {
		return err
	}
	if err := w.appendRow(ctx, conceptIdentityAuditEvent, id.NewShortId(), plan.audit); err != nil {
		return err
	}
	for _, n := range plan.notices {
		if err := writeAccountNotice(ctx, tx, accountID, n.Kind, n.Recipient.ID, n.Facts); err != nil {
			return err
		}
	}
	return nil
}

// PreviewAccountOwnerChange answers what changing a client account's owner to
// userID would do, for the person asking, without doing it: one read-only
// transaction at one snapshot, no lock and no write.
//
// It asks what the change asks, of the same rows: a signed-in, active person,
// an account with an owner, the primary owner from the rows, and
// ownerChangeRefusal. A refusal about the person named is answered (Allowed
// false, Refusal the change's own words, no notice). Somebody who may not
// change the owner at all is not answered, as the change refuses them: the
// notices name the account's people, and only its owner and the primary owner
// may read them. The primary account has no preview (errOwnerChangePreviewPrimary).
func (e *MemQLEngine) PreviewAccountOwnerChange(ctx context.Context, accountID, userID string) (AccountOwnerChangePreview, error) {
	ac, ok := auth.AccessFromContext(ctx)
	if !ok || ac == nil || ac.Synthetic || ac.Unranked || ac.UserId == "" {
		return AccountOwnerChangePreview{}, errors.New("account_access_refused: sign in as an account manager")
	}
	if e == nil || e.database() == nil {
		return AccountOwnerChangePreview{}, errors.New("account_access_unavailable")
	}
	accountID = BareShortId(strings.TrimSpace(accountID))
	if accountID == "" {
		return AccountOwnerChangePreview{}, errors.New("account_required")
	}
	if accountID == primaryAccountBareId() {
		return AccountOwnerChangePreview{}, errOwnerChangePreviewPrimary
	}
	target := BareShortId(strings.TrimSpace(userID))
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var out AccountOwnerChangePreview
	// REPEATABLE READ, so the state and the primary account are one instant.
	err := e.database().RunInTx(ctx, &sql.TxOptions{ReadOnly: true, Isolation: sql.LevelRepeatableRead}, func(ctx context.Context, tx bun.Tx) error {
		s, err := loadAccountAccess(ctx, tx, accountID)
		if err != nil {
			return err
		}
		actor := BareShortId(ac.UserId)
		if !activeAuthorityUser(accountRowPayload(s.users[actor])) {
			return errors.New("account_access_refused: this person is not active")
		}
		if s.owner() == "" {
			return errors.New("account_owner_required: this account has no unambiguous owner")
		}
		primary, err := primaryOwnerInTx(ctx, tx, s)
		if err != nil {
			return err
		}
		if actor != s.owner() && actor != primary {
			return errOwnerChangeOwnerOnly
		}
		if refusal := s.ownerChangeRefusal(primary, actor, target); refusal != nil {
			out.Refusal = refusal.Error()
			return nil
		}
		plan := s.planOwnerChange(primary, ownerChange{accountID: accountID, previous: s.owner(), next: target, by: actor}, time.Now().UTC())
		out.Allowed, out.Notices = true, plan.notices
		return nil
	})
	if err != nil {
		return AccountOwnerChangePreview{}, err
	}
	return out, nil
}
