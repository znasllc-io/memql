package memql

// account_placement.go -- THE OWNER PLACES EACH PERSON WHO IS IN NO ACCOUNT
// (client approval design,
// docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md,
// step 4 "Required accounts", D13).
//
// Step 4 makes every person belong to an account, and D13 gives the people who
// are in no account to the cluster's owner, who places each one: in the
// primary account at a role, in a client account at a role, or not at all
// (deactivating them is the Users app's existing act, which takes them off the
// list by itself). Nothing places them automatically, because a place opens an
// account's shared rows to the person. accountlessFrom (account_required.go)
// is who they are; this file is the act.
//
// # Who
//
// The primary owner (primaryOwnerOf, the client boundary pass's rule), in his
// own signed-in session (auth.RequirePersonSession), and nobody else:
// account_placement_refused. The part the builtins declare
// (app:accounts/placement) is a grant a cluster can give a role it authored,
// and a context's role or id says nothing about who is at the keyboard: a
// borrowed context names the owner without being him. So the engine asks both
// itself, whoever calls, and the handlers in integrations/accounts ask the
// session again before anything is read. The primary owner is read inside the
// placement's locked transaction, so a change of who the primary account names
// cannot slip between the check and the writes.
//
// # One transaction
//
// Under accountAuthorityLock, through accountAccessWriter, as every change of
// an account's people is: the store's invariants hold for these writes as for
// any other. In it the person must still be in no account (accountlessFrom over
// the state just loaded), because the list the owner chose from was read
// before: a person placed since, by him on another replica or by an account
// they joined, is not placed twice.
//
// # Where, and at which role
//
//   - The primary account: Developer, Admin, Member or Viewer. The two writes
//     account access management's members operation makes on the primary
//     account: the person's cluster role becomes developer, admin, user or
//     viewer (whatever role they held before, a role an operator authored
//     included, is replaced, as that operation replaces it), and an acct-self
//     membership at the role.
//   - A client account that is active (loadAccountAccess refuses any other):
//     Admin, Member or Viewer, and Developer only in an account the primary
//     owner owns, because only an account's owner makes somebody a Developer of
//     it (D8). The membership is written by the primary owner (origin "added",
//     addedBy him). He places from outside the account, so its owner is told
//     (D10's "deliberate and visible"): one person-placed notice, written in
//     this transaction (writeAccountNotice), to the account's owner when that
//     owner is not primary staff. The primary side needs no notice of its own
//     act, and a person placed in an account they own is not told about
//     themselves. Whether the owner can be reached (active, with an address) is
//     the outbox's question when it sends (account_notices.go).
//   - Never Owner: ownership is changed by its own operation, and a place is
//     not one (account_role_invalid).
//
// An account that names no owner is refused (account_owner_required), as
// account access management refuses every change of such an account's people
// (changeAccountAccess). The placement writes the account row for its new
// revision, and the store fills an active account row that names nobody with
// the one active owner-role person (and refuses the row when there is not
// exactly one): placing somebody would then make the primary owner the
// account's owner on the side, unannounced and with no audit row of its own. Who owns an account is changed by its own operations
// (the transfer, client approval's pass, the replacement of step 2), never by
// a place. (Builder's call, not in the plan.)
//
// Two more refusals keep a placement from reporting a place that gives nothing
// (builder's calls, not in the plan):
//
//   - A person whose stored role is scoped to another account is refused a
//     client account: the account scope narrows such a person's memberships to
//     the account their role names (resolveAccountScope), so the place would
//     reach none of the account's rows while taking them off the list. The
//     primary account replaces the role, so there they can be placed.
//   - A place that would not count writes nothing: the person must be in the
//     account afterwards by the boundary's answer (inAccount) and out of no
//     account by a call's (accountlessFrom). The engine's own writes leave one
//     cause, an account whose own group has not been written yet
//     (ensureAccountGroup writes it after the account). The two answers read
//     the group differently, and a write around the engine can leave a row at
//     the group's id that only one of them counts, so both are asked.
//
// It waits for the role catalog, for AccountlessPeople's reason: without one a
// role scoped to an account reads as unscoped, so who is in no account cannot
// be read yet.
//
// # What else the transaction writes
//
//   - The audit row account_person_placed (category admin, target the account,
//     targetEmail the person, detail {userId, role}), so the act and its record
//     commit together or not at all.
//   - A new accessRevision on the account: its people changed, and an Accounts
//     screen opened before the placement must refresh before it saves, as the
//     client boundary pass makes it for the accounts it changes.
//
// The writes are announced after the commit (announceAccountAccessWrites),
// never before. Nothing here is held in memory: every replica reads the place
// from rows on its next request (clientAccountRoles, membershipsFor).
//
// Regression tests: account_placement_db_test.go; the builtins in
// integrations/accounts/placement_db_test.go.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/core/id"
)

var (
	errPlacementOwnerOnly       = errors.New("account_placement_refused: only the cluster's owner places people who are in no account")
	errPlacementNotWaiting      = errors.New("account_placement_refused: this person is no longer waiting for an account")
	errPlacementDeveloper       = errors.New("account_placement_refused: only this account's owner can make somebody a Developer of it")
	errPlacementRoleElsewhere   = errors.New("account_placement_refused: this person's role belongs to another account; place them in the primary account, or give them another role first")
	errPlacementWouldNotCount   = errors.New("account_placement_refused: this account's own group is not there yet, so a place in it would count for nothing; nothing was written, try again in a moment")
	errPlacementNoOwner         = errors.New("account_owner_required: this account has no unambiguous owner")
	errPlacementRoleInvalid     = errors.New("account_role_invalid: choose Developer, Admin, Member or Viewer")
	errPlacementAccountRequired = errors.New("account_required: choose the account to place this person in")
	errPlacementUnavailable     = errors.New("account_placement_unavailable: this node has no database")
)

// placementAuditAction is the audit row's action.
const placementAuditAction = "account_person_placed"

// AccountlessPeopleToPlace is AccountlessPeople for the one person who places
// them: the primary owner in his own session (the file header, "Who"). Anybody
// else is refused before the list is read.
func (e *MemQLEngine) AccountlessPeopleToPlace(ctx context.Context) ([]AccountlessPerson, error) {
	actor, err := placementActor(ctx)
	if err != nil {
		return nil, err
	}
	if e == nil || e.database() == nil {
		return nil, errPlacementUnavailable
	}
	if err := refuseAnyoneButThePrimaryOwner(ctx, e.database(), actor); err != nil {
		return nil, err
	}
	return e.AccountlessPeople(ctx)
}

// PlaceAccountlessPerson places one person who is in no account in accountID
// (the primary account, "self", or a client account) at role, for the primary
// owner in his own session, in one transaction (the file header). A refusal
// writes nothing.
func (e *MemQLEngine) PlaceAccountlessPerson(ctx context.Context, userID, accountID string, role auth.AccountRole) error {
	actor, err := placementActor(ctx)
	if err != nil {
		return err
	}
	if !auth.ValidAccountRole(role) || role == auth.AccountOwner {
		return errPlacementRoleInvalid
	}
	userID, accountID = BareShortId(strings.TrimSpace(userID)), BareShortId(strings.TrimSpace(accountID))
	if accountID == "" {
		return errPlacementAccountRequired
	}
	if e == nil || e.database() == nil {
		return errPlacementUnavailable
	}
	if auth.InstalledCapabilityCatalog() == nil {
		return errors.New("required_accounts_unavailable: the cluster's roles are not loaded yet")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var written []memorynodes.Node
	err = e.database().RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, accountAuthorityLock); err != nil {
			return err
		}
		if err := refuseAnyoneButThePrimaryOwner(ctx, tx, actor); err != nil {
			return err
		}
		s, err := loadAccountAccess(ctx, tx, accountID)
		if err != nil {
			return err
		}
		out, err := e.writePlacement(ctx, tx, s, actor, userID, role)
		written = out
		return err
	})
	if err != nil {
		return err
	}
	e.announceAccountAccessWrites(ctx, actor, written)
	return nil
}

// writePlacement decides and writes one placement over s, the state of the
// account loaded inside the locked transaction, and answers the rows written.
// owner is the primary owner, already checked.
func (e *MemQLEngine) writePlacement(ctx context.Context, tx bun.Tx, s *accountAccessState, owner, userID string, role auth.AccountRole) ([]memorynodes.Node, error) {
	accountID := BareShortId(s.account.ID)
	client := accountID != primaryAccountBareId()
	if userID == "" || !slices.Contains(accountlessFrom(s), userID) {
		return nil, errPlacementNotWaiting
	}
	// Before the role checks, so the Developer refusal below never answers for
	// an account whose real trouble is that it names nobody.
	accountOwner := s.owner()
	if accountOwner == "" {
		return nil, errPlacementNoOwner
	}
	person := accountRowPayload(s.users[userID])
	if client {
		if role == auth.AccountDeveloper && accountOwner != owner {
			return nil, errPlacementDeveloper
		}
		if scope := BareShortId(auth.RoleAccountScope(auth.Role(stringFromAny(person["role"])))); scope != "" && scope != accountID {
			return nil, errPlacementRoleElsewhere
		}
	}

	wctx, w := e.newAccountAccessWriter(ctx, tx, s, owner, accountAuthorityMutation{}, "accountlessPlace")
	if !client {
		// The members operation's own mapping of an account role to the
		// cluster role it means on the primary account (account_access.go).
		p := accountRowPayload(s.users[userID])
		p["role"] = string(role)
		if role == auth.AccountMember {
			p["role"] = "user"
		}
		if err := w.appendRow(wctx, conceptIdentityUser, userID, p); err != nil {
			return nil, err
		}
	}
	if err := w.writeMember(wctx, "acct-"+accountID, userID, role, false, nil, "added"); err != nil {
		return nil, err
	}
	// Asked over the state the writer left, by both answers to "where is this
	// person": the boundary's (inAccount) and a call's (accountlessFrom).
	if s.inAccount(userID) == "" || slices.Contains(accountlessFrom(s), userID) {
		return nil, errPlacementWouldNotCount
	}

	now := time.Now().UTC()
	by := accountRowPayload(s.users[owner])
	placed := NoticePerson{ID: userID, Name: strings.TrimSpace(stringFromAny(person["displayName"])), Email: strings.TrimSpace(stringFromAny(person["primaryEmail"])), Role: string(role)}
	// The store keeps an active account's owner an active person (it refuses
	// the account row below otherwise), so who is told is a question of staff.
	if client && accountOwner != userID && !s.operator(accountOwner) {
		if err := writeAccountNotice(ctx, tx, accountID, AccountNoticePersonPlaced, accountOwner, AccountNoticeFacts{
			AccountName: strings.TrimSpace(stringFromAny(accountRowPayload(s.account)["name"])),
			By:          &NoticePerson{ID: owner, Name: strings.TrimSpace(stringFromAny(by["displayName"])), Email: strings.TrimSpace(stringFromAny(by["primaryEmail"]))},
			Person:      &placed,
			At:          now,
		}); err != nil {
			return nil, fmt.Errorf("account_placement: telling the account's owner: %w", err)
		}
	}
	if err := w.appendRow(wctx, "v1:identity:auditEvent", id.NewShortId(), map[string]any{
		"occurredAt": now.Format(time.RFC3339Nano), "category": "admin", "action": placementAuditAction,
		"actorUserId": conceptIdentityUser + ":" + owner, "actorEmail": stringFromAny(by["primaryEmail"]), "actorRole": stringFromAny(by["role"]),
		"actorIdentityId": "", "targetType": "account", "targetId": accountID, "targetEmail": placed.Email,
		"detail": map[string]any{"userId": userID, "role": string(role)}, "sourceIP": "", "userAgent": "", "correlationId": "",
		"outcome": "success", "failureReason": "", "prevEventHash": "",
	}); err != nil {
		return nil, fmt.Errorf("account_placement: recording the audit event: %w", err)
	}
	account := accountRowPayload(s.account)
	account["accessRevision"] = id.NewShortId()
	if err := w.appendRow(wctx, conceptAccount, accountID, account); err != nil {
		return nil, err
	}
	return w.written, nil
}

// placementActor is the person asking, when they ask in their own signed-in
// session, as a bare id.
func placementActor(ctx context.Context) (string, error) {
	userID, err := auth.RequirePersonSession(ctx)
	if err != nil {
		return "", err
	}
	return BareShortId(userID), nil
}

// refuseAnyoneButThePrimaryOwner refuses actor unless db's rows name them the
// primary owner. A read that failed is said as that, never as "not the owner":
// the cluster's owner must not read that he is not the owner because the
// database blinked.
func refuseAnyoneButThePrimaryOwner(ctx context.Context, db bun.IDB, actor string) error {
	primary, err := primaryOwnerOf(ctx, db)
	if err != nil {
		return fmt.Errorf("account_placement_unavailable: whether you are the cluster's owner could not be read: %w", err)
	}
	if primary == "" || actor != primary {
		return errPlacementOwnerOnly
	}
	return nil
}
