package memql

// account_invitation_accept.go -- ACCEPTING AN INVITATION THAT NAMES A ROLE IN
// AN ACCOUNT (client approval design,
// docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md,
// steps 2 and 4, D3, D8, D10 and D12).
//
// An invitation may name an account and the role its invitee takes there
// (accountId, accountRole), checked at issue by component/identity/adminops
// (account_role_invitation.go): below the inviter's own role in that account
// (D8), and Owner only from the primary owner, for a client account (D10).
// The identity node spends it (component/identity/invitation: Accept on the
// invitation's page, and the confirmed accept the magic-link verifier uses
// when a link issued under it completes, an owner or admin invitation's
// step-up among them) and asks the engine twice, through the two seams the
// node wires in (app/groups_placement.go):
//
//   - BEFORE it writes anything, AccountInvitationAcceptable. An error refuses
//     the accept: no user row, nothing placed, and the invitation stays
//     pending, so there is nothing to undo.
//   - AFTER the user row and the accepted stamp, AcceptAccountInvitation, which
//     places the person. It cannot fail the accept (the person's account and
//     the spent invitation already exist); the seam logs its error.
//
// An invitation that names no account role is answered nil by both, and its
// groups are placed by the groups placer as they always were.
//
// # The engine decides, from its own rows
//
// Both read the invitation row themselves (authorityRow), never the identity
// node's struct: account authority is decided here, and the identity node
// only asks. Every answer is read from rows per call, never from memory a node
// holds, so a change made on another replica is seen on the next call
// (TestAnAcceptedOwnerInvitationIsSeenOnAnotherReplica).
//
// # Acceptable
//
// The account must still be active, and for Owner its inviter must still be
// the primary owner (primaryOwnerOf) and the account still a client account.
// Otherwise ErrAccountInvitationLapsed: an owner invitation whose inviter is
// no longer the primary owner is refused with nothing written, and stays
// pending until it is withdrawn (default 7 of the steps 2 to 4 plan, built in
// the owner's absence; its cost: the person must be invited again).
//
// The issuer's authority to place anybody is NOT asked here for the other
// roles. The design checks D8 at issue (step 4, "Invitations"); at redemption
// only B12's question is asked again, below, and an invitation it refuses is
// still accepted, its invitee left in no account for the owner to place (step
// 4's list), as an older invitation's place refused by the store always left
// them.
//
// # Placing
//
// One transaction under accountAuthorityLock, through accountAccessWriter,
// whose actor is the inviter: the place is recorded as theirs (addedBy), and
// an owner change made by them (applyOwnerChange requires it). The invitation
// must be stamped accepted and name this person as its invitee; otherwise
// nothing is written.
//
//   - A role other than Owner: a membership of the account's own group at that
//     role, of origin invitation. On the primary account the user row already
//     carries the cluster role the invitation named (Accept wrote it), so the
//     place only records the account role that role means.
//   - B12's redemption rule, asked again (issuerMayPlace): the store asks it of
//     a lifecycle writer's invitation membership, and this writer carries
//     accountAuthorityMutationKey, which the store reads as account access
//     management having decided, so it would not. When the rule says no,
//     nothing is placed and account_invitation_lapsed is audited.
//   - Owner, while the inviter is still the primary owner of an active client
//     account: a Developer place of origin invitation, then applyOwnerChange,
//     which asks ownerChangeRefusal itself, writes the previous owner's
//     Developer place (D12), the owner reference, the access revision, the
//     audit row naming the invitation and the notices. The invitee is not one
//     of the account's people until that first place is written, and the rule
//     asks for one, which is why the place comes first. The rule is asked here
//     too, before applyOwnerChange: a refusal (a person the rule does not
//     accept, which only rows written around the engine produce) rolls the
//     whole transaction back, and the lapsed path below runs in a fresh one,
//     so no version records a Developer place that never stood.
//   - Owner otherwise (the inviter stopped being the primary owner between the
//     identity node's question and this transaction, or the rule refused): no
//     owner change. The invitee gets the Viewer place an invitation into a
//     client's group gives when the inviter may still place people there
//     (issuerMayPlace: D10's authority was to replace the owner, not to add
//     people, so a Viewer place rests on the inviter being one of the
//     account's managers), and nothing otherwise; account_owner_invitation_lapsed
//     is audited either way.
//
// A place advances the account's access revision, because its people changed
// (applyOwnerChange advances it itself); a lapse that placed nobody does not.
// The writes are announced after the commit (announceAccountAccessWrites).
//
// A place also makes the account the person's last account (account
// switching, design record
// docs/superpowers/specs/2026-12-01-account-switching-design.md, section 2),
// so their first sign-in afterwards preselects the account they were just
// invited into. It is written in the same transaction under a savepoint, and a
// failure to write it is logged and never fails or undoes the acceptance
// (rememberInvitedAccount, session_account.go). A lapse that placed nobody
// writes none.
//
// An account that is no longer active (archived after the identity node
// asked) places nobody and records nothing: the error says so, the seam logs
// it, and the person is in no account. An account that names no owner is
// refused, as account access management refuses every change of such an
// account's people: appending its row for the new revision would let the
// store fill the owner with the one owner-role person, on the side.
//
// # Settled once
//
// A place this invitation made, or a lapse it recorded, ends what it can do:
// a later call writes nothing, whatever the account has done with the person
// since (removed them, changed their role, made them its owner and moved on).
// The evidence is in rows. A version of the person's membership of the
// account's own group written at or after the accepted stamp says a place was
// made: no place of theirs can come earlier, because the user row was made by
// this acceptance. A lapse's audit row takes an id derived from the
// invitation, so it is found again by id.
//
// # Limits
//
//   - D8 is not re-checked at redemption (above). A client's own person who
//     invited somebody and was lowered, removed or deactivated since is not
//     judged again, as B12 judges only primary staff. A primary-staff issuer
//     deactivated or deleted since is judged as a removed one and places
//     nobody (issuerMayPlace; TestADeactivatedPrimaryStaffInviterPlacesNobody).
//   - The invitee who opens a lapsed invitation is told it can no longer be
//     accepted (component/identity/web, identity.ErrInvitationLapsed re-exports
//     ErrAccountInvitationLapsed so the page tells it from a failed read); the
//     invitation stays pending on the inviter's screen.
//
// Regression tests: account_invitation_accept_db_test.go; the last account in
// session_account_db_test.go (TestAcceptingAnInvitationMakesItsAccountTheLastAccount);
// the seam's order in component/identity/invitation
// (accept_account_db_test.go); the wiring in app/groups_placement_test.go.

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/core/id"
)

// ErrAccountInvitationLapsed is the answer for an invitation that names a role
// in an account and can no longer be accepted.
var ErrAccountInvitationLapsed = errors.New("account_invitation_lapsed: this invitation can no longer be accepted; ask for a new one")

var (
	errAccountInvitationUnavailable = errors.New("account_invitation_unavailable: this node has no database")
	errAccountInvitationUnknown     = errors.New("account_invitation_unknown: the engine holds no such invitation")
	errAccountInvitationNotAccepted = errors.New("account_invitation_not_accepted: the invitation is not accepted by this person, so it places nobody")
	errAccountInvitationNoOwner     = errors.New("account_owner_required: this account has no unambiguous owner")
)

const conceptIdentityInvitation = "v1:identity:invitation"

// membershipOriginInvitation is the origin of an accepted invitation's place
// (v1:identity:groupMembership.origin), the value the groups placer writes too.
const membershipOriginInvitation = "invitation"

// The audit actions of an accepted invitation that placed nobody at its role.
const (
	auditAccountInvitationLapsed      = "account_invitation_lapsed"
	auditAccountOwnerInvitationLapsed = "account_owner_invitation_lapsed"
)

// ownerInvitationRefused carries ownerChangeRefusal's answer out of the
// transaction it rolls back (the file header, Placing).
type ownerInvitationRefused struct{ refusal error }

func (r ownerInvitationRefused) Error() string { return r.refusal.Error() }

// AccountInvitationAcceptable answers, before anything is written, whether an
// invitation may still be accepted for the account role it names: nil for one
// that names none, ErrAccountInvitationLapsed for one that can no longer be
// accepted (the file header, Acceptable), and any other error for a read that
// failed, which refuses too: the invitee can try again, while an accept made
// on a guess cannot be taken back.
func (e *MemQLEngine) AccountInvitationAcceptable(ctx context.Context, invitationID string) error {
	if e == nil || e.database() == nil {
		return errAccountInvitationUnavailable
	}
	db := e.database()
	row, found, err := authorityRow(ctx, db, conceptIdentityInvitation, invitationID)
	if err != nil {
		return fmt.Errorf("account_invitation_unreadable: %w", err)
	}
	if !found {
		return errAccountInvitationUnknown
	}
	inv := accountRowPayload(row)
	role := auth.AccountRole(stringFromAny(inv["accountRole"]))
	if role == "" {
		return nil
	}
	accountID := BareShortId(stringFromAny(inv["accountId"]))
	account, found, err := authorityRow(ctx, db, conceptAccount, accountID)
	if err != nil {
		return fmt.Errorf("account_invitation_unreadable: %w", err)
	}
	if accountID == "" || !found || stringFromAny(accountRowPayload(account)["status"]) != "active" {
		return ErrAccountInvitationLapsed
	}
	if role != auth.AccountOwner {
		return nil
	}
	if accountID == primaryAccountBareId() {
		return ErrAccountInvitationLapsed
	}
	primary, err := primaryOwnerOf(ctx, db)
	if err != nil {
		return fmt.Errorf("account_invitation_unreadable: %w", err)
	}
	if primary == "" || BareShortId(stringFromAny(inv["inviterId"])) != primary {
		return ErrAccountInvitationLapsed
	}
	return nil
}

// AcceptAccountInvitation places the person userID an accepted invitation
// made, in the account it names, at the role it names (the file header,
// Placing). Called after the user row and the accepted stamp; a second call
// writes nothing. An invitation that names no account role is answered nil
// from one read, before the lock every authority change serializes on is
// taken: that is every ordinary invitation, and its groups are not the
// engine's to place. An invitation's account role never changes after issue,
// so the transaction's own read cannot disagree.
func (e *MemQLEngine) AcceptAccountInvitation(ctx context.Context, invitationID, userID string) error {
	if e == nil || e.database() == nil {
		return errAccountInvitationUnavailable
	}
	row, found, err := authorityRow(ctx, e.database(), conceptIdentityInvitation, invitationID)
	if err != nil {
		return err
	}
	if !found {
		return errAccountInvitationUnknown
	}
	if stringFromAny(accountRowPayload(row)["accountRole"]) == "" {
		return nil
	}
	err = e.placeAcceptedInvitation(ctx, invitationID, userID, nil)
	var refused ownerInvitationRefused
	if errors.As(err, &refused) {
		err = e.placeAcceptedInvitation(ctx, invitationID, userID, refused.refusal)
	}
	return err
}

// placeAcceptedInvitation is one transaction of AcceptAccountInvitation.
// ownerRefusal is nil on the first attempt; when the rule refused an owner
// change in that attempt, it is the refusal, and the owner path is closed.
func (e *MemQLEngine) placeAcceptedInvitation(ctx context.Context, invitationID, userID string, ownerRefusal error) error {
	invitationID, userID = BareShortId(strings.TrimSpace(invitationID)), BareShortId(strings.TrimSpace(userID))
	txCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var written []memorynodes.Node
	var writer string
	err := e.database().RunInTx(txCtx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, accountAuthorityLock); err != nil {
			return err
		}
		row, found, err := authorityRow(ctx, tx, conceptIdentityInvitation, invitationID)
		if err != nil {
			return err
		}
		if !found {
			return errAccountInvitationUnknown
		}
		inv := accountRowPayload(row)
		role := auth.AccountRole(stringFromAny(inv["accountRole"]))
		if role == "" {
			return nil
		}
		if userID == "" || stringFromAny(inv["status"]) != "accepted" || BareShortId(stringFromAny(inv["inviteeId"])) != userID {
			return errAccountInvitationNotAccepted
		}
		accountID := BareShortId(stringFromAny(inv["accountId"]))
		s, err := loadAccountAccess(ctx, tx, accountID)
		if errors.Is(err, errAccountUnavailable) {
			return fmt.Errorf("%w (the account is not active)", ErrAccountInvitationLapsed)
		}
		if err != nil {
			return err
		}
		if settled, err := invitationSettled(ctx, tx, s, row, invitationID, userID); err != nil || settled {
			return err
		}
		if s.owner() == "" {
			return errAccountInvitationNoOwner
		}
		inviter := BareShortId(stringFromAny(inv["inviterId"]))
		client := accountID != primaryAccountBareId()
		primary := ""
		if role == auth.AccountOwner && client {
			if primary, err = primaryOwnerInTx(ctx, tx, s); err != nil {
				return err
			}
		}
		writer = inviter
		wctx, w := e.newAccountAccessWriter(ctx, tx, s, inviter, accountAuthorityMutation{}, "invitationAccept")
		group := "acct-" + accountID
		lapse := func(action, reason string, placed auth.AccountRole) error {
			return w.appendRow(wctx, conceptIdentityAuditEvent, invitationLapseAuditID(invitationID),
				s.invitationLapseAudit(action, reason, ownerRefusal, inv, invitationID, userID, placed))
		}
		switch {
		case role == auth.AccountOwner && ownerRefusal == nil && client && primary != "" && inviter == primary:
			if err := w.writeMember(wctx, group, userID, auth.AccountDeveloper, false, nil, membershipOriginInvitation); err != nil {
				return err
			}
			if refusal := s.ownerChangeRefusal(primary, inviter, userID); refusal != nil {
				return ownerInvitationRefused{refusal}
			}
			if err := e.applyOwnerChange(wctx, tx, w, s, primary, ownerChange{accountID: accountID, previous: s.owner(), next: userID, by: inviter, invitation: invitationID}); err != nil {
				return err
			}
			// applyOwnerChange appended the account's row, with the owner
			// moved and the revision advanced, so it is not appended again.
			written = w.written
			return e.rememberInvitedAccount(ctx, tx, userID, accountID)
		case role == auth.AccountOwner:
			reason := "inviter_not_primary_owner"
			switch {
			case ownerRefusal != nil:
				reason = "owner_change_refused"
			case !client:
				reason = "not_a_client_account"
			}
			placed := auth.AccountRole("")
			if issuerMayPlace(s, inviter) {
				if err := w.writeMember(wctx, group, userID, auth.AccountViewer, false, nil, membershipOriginInvitation); err != nil {
					return err
				}
				placed = auth.AccountViewer
			}
			if err := lapse(auditAccountOwnerInvitationLapsed, reason, placed); err != nil {
				return err
			}
			if placed == "" {
				written = w.written
				return nil
			}
		case !issuerMayPlace(s, inviter):
			if err := lapse(auditAccountInvitationLapsed, "inviter_not_a_manager", ""); err != nil {
				return err
			}
			written = w.written
			return nil
		default:
			if err := w.writeMember(wctx, group, userID, role, false, nil, membershipOriginInvitation); err != nil {
				return err
			}
		}
		account := accountRowPayload(s.account)
		account["accessRevision"] = id.NewShortId()
		if err := w.appendRow(wctx, conceptAccount, accountID, account); err != nil {
			return err
		}
		written = w.written
		// Every branch that placed nobody returned above, so the person is in
		// the account now.
		return e.rememberInvitedAccount(ctx, tx, userID, accountID)
	})
	if err != nil {
		return err
	}
	e.announceAccountAccessWrites(ctx, writer, written)
	return nil
}

// invitationSettled reports whether this invitation already made its place or
// recorded its lapse (the file header, Settled once). invitation is the
// invitation's newest row, its accepted stamp.
func invitationSettled(ctx context.Context, tx bun.IDB, s *accountAccessState, invitation memorynodes.MemoryNode, invitationID, userID string) (bool, error) {
	if place, ok := s.members["acct-"+BareShortId(s.account.ID)+"-"+userID]; ok && !place.CreatedAt.Before(invitation.CreatedAt) {
		return true, nil
	}
	_, found, err := authorityRow(ctx, tx, conceptIdentityAuditEvent, invitationLapseAuditID(invitationID))
	return found, err
}

// invitationLapseAuditID is the id of the one audit row an invitation's lapse
// writes, derived from the invitation so that a later call finds it by id.
func invitationLapseAuditID(invitationID string) string {
	return BareShortId(invitationID) + "-lapsed"
}

// invitationLapseAudit is the audit row of an accepted invitation that placed
// nobody at its role: the account is its target, as for every change of an
// account's people, and the inviter its actor, whose authority the place
// would have rested on (the membership's addedBy). detail says which
// invitation, who, what was placed instead ("viewer", or "" for nothing) and
// why.
func (s *accountAccessState) invitationLapseAudit(action, reason string, ownerRefusal error, inv map[string]any, invitationID, userID string, placed auth.AccountRole) map[string]any {
	inviter := BareShortId(stringFromAny(inv["inviterId"]))
	by := accountRowPayload(s.users[inviter])
	detail := map[string]any{
		"invitationId": invitationID, "userId": userID, "accountRole": stringFromAny(inv["accountRole"]),
		"placedAs": string(placed), "reason": reason,
	}
	if ownerRefusal != nil {
		detail["refusal"] = ownerRefusal.Error()
	}
	return map[string]any{
		"occurredAt": time.Now().UTC().Format(time.RFC3339Nano), "category": "admin", "action": action,
		"actorUserId": conceptIdentityUser + ":" + inviter, "actorEmail": stringFromAny(by["primaryEmail"]), "actorRole": stringFromAny(by["role"]),
		"actorIdentityId": "", "targetType": "account", "targetId": BareShortId(s.account.ID),
		"targetEmail": strings.TrimSpace(stringFromAny(inv["inviteeEmail"])), "detail": detail,
		"sourceIP": "", "userAgent": "", "correlationId": "", "outcome": "success", "failureReason": "", "prevEventHash": "",
	}
}
