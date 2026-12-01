package invitation

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/enrolment"
	"github.com/znasllc-io/memql/component/identity/registration"
	"github.com/znasllc-io/memql/core/id"
)

// AcceptDeps is what spending an invitation needs from the identity node.
type AcceptDeps struct {
	// Store owns the invitation and user rows.
	Store *identity.Store
	// Enrolments owns the enrolment-token rows the /enroll page redeems.
	Enrolments *enrolment.Store
	// InternalEmail reports whether an address belongs to one of the
	// cluster's own domains (MEMQL_IDENTITY_INTERNAL_DOMAINS). Nil means no
	// address does.
	InternalEmail func(email string) bool
	// InternalDefaultRole is the role an internal address lands with when
	// the invitation named none.
	InternalDefaultRole string

	// PlaceInGroups writes one membership per group the invitation carried,
	// and then applies domain join (epic memql#5165, section G). Nil on a
	// node with no groups plug-in wired, which is not an error: the user row
	// is written either way, and an arrival that lands in no group is a
	// person who signs in and sees their own work.
	//
	// It is handed the invitation's row, not only its groups, because an
	// invitation that names a role in an account (row.AccountRole) has the
	// account's own group placed by PlaceInAccount, at that role, and the
	// node's implementation leaves that one group to it (app/groups_placement.go).
	//
	// A FUNCTION rather than a store handle, because this package must not
	// depend on integrations/: the seam is what the node wires in.
	// IT RETURNS NOTHING, and that is the contract rather than an omission.
	// By the time it runs the user row exists and the invitation is spent,
	// so there is no failure it could report that the accept could act on --
	// returning an error would render "your invitation could not be
	// accepted" to somebody whose account was just created, and leave them
	// unable to retry because the invitation is single-use. The
	// implementation logs; an admin fixes a missing membership in one click.
	PlaceInGroups func(ctx context.Context, userId string, row *identity.InvitationRow)

	// AccountAcceptable asks, BEFORE anything is written, whether an
	// invitation that names a role in an account may still be accepted
	// (client approval design, steps 2 and 4): the account must still be
	// active, and an owner invitation's inviter must still be the cluster's
	// primary owner. An error refuses the accept with nothing written, so the
	// invitation stays pending, as ErrOrganizationNotJoined leaves it; a
	// lapsed owner invitation then waits until it is withdrawn.
	//
	// The engine decides, from its own read of the invitation row
	// (component/memql, AccountInvitationAcceptable), so the node asks about
	// every invitation and the engine answers nil for one that names no
	// account role. A FUNCTION for PlaceInGroups' reason. Nil asks nothing,
	// which is the accept as it was before invitations named an account
	// role.
	AccountAcceptable func(ctx context.Context, row *identity.InvitationRow) error

	// PlaceInAccount places the person, AFTER the user row and the accepted
	// stamp and BEFORE PlaceInGroups, in the account the invitation names, at
	// the role it names: the engine writes the membership of the account's
	// own group, and an owner invitation makes them the account's owner,
	// recorded and announced (component/memql, AcceptAccountInvitation). It
	// runs first because PlaceInGroups leaves that group to it.
	//
	// IT RETURNS NOTHING, for PlaceInGroups' reason: the account exists and
	// the invitation is spent, so its failure can only be logged. The engine
	// writes nothing for an invitation that names no account role, and
	// nothing on a second call. Nil places nobody in the account, which is
	// the accept as it was before.
	PlaceInAccount func(ctx context.Context, userId string, row *identity.InvitationRow)

	// JoinsOrganization asks D10 again for an invitation whose role is scoped
	// to an organization: does one of the groups it carries -- `groupIds` --
	// still make its holder a member of `accountId`? Issue checked that, but
	// a group can be archived or re-tied before the invitee arrives, and
	// PlaceInGroups re-reads every group and places nobody in a dead one, so
	// the person would hold the organization's role outside it.
	//
	// A FUNCTION for the reason PlaceInGroups is one: the groups live in
	// integrations/, which this package must not import. NIL REFUSES every
	// scoped role, exactly as a nil membership answer refuses one at issue.
	JoinsOrganization func(ctx context.Context, groupIds []string, accountId string) bool
}

// AcceptResult is what the accept hands back to the page.
type AcceptResult struct {
	// UserId is the canonical id of the account that now exists.
	UserId string
	// EnrolmentCode is the freshly-minted enrolment token plaintext. It is
	// returned exactly once and held nowhere else.
	EnrolmentCode string
	// Email is the address the account was provisioned for.
	Email string
	// InvitationId is the canonical id of the row that was spent.
	InvitationId string
}

// ErrNotRedeemable is returned when the presented token resolves to nothing
// that can be spent: unknown, not a user invitation, revoked, already used
// or expired.
var ErrNotRedeemable = errors.New("identity: invitation is not redeemable")

// ErrOrganizationNotJoined is returned when the invitation names a role scoped
// to an organization and none of the groups it carries is still an active
// group of that organization. Nothing has been written: the invitation stays
// pending, and whoever invited them can fix the group or issue a new one.
var ErrOrganizationNotJoined = errors.New("identity: the invitation's role belongs to an organization none of its groups still joins")

const conceptUser = "v1:identity:user"

// Accept spends a user invitation: it provisions the user row for the invited
// address and role, marks the invitation accepted, and mints the enrolment
// token that the /enroll page will consume.
//
// One function rather than three seams because the three steps have to agree
// about ordering and failure, and that argument belongs in one place next to
// the stores rather than being reassembled by every caller from parts.
func Accept(ctx context.Context, deps AcceptDeps, plainToken, sourceIP string) (AcceptResult, error) {
	if deps.Store == nil || deps.Enrolments == nil {
		return AcceptResult{}, errors.New("invitation.Accept: Store and Enrolments are required")
	}

	// RE-RESOLVED HERE, NOT TRUSTED FROM THE PAGE. This function spends a
	// credential; it does its own lookup so the decision to spend is made
	// against the row as it is now, not as some earlier request reported it.
	row, err := deps.Store.LookupInvitationByTokenHash(ctx, Hash(plainToken))
	if err != nil {
		return AcceptResult{}, err
	}
	if row == nil || !strings.EqualFold(strings.TrimSpace(row.Kind), "user") ||
		!row.Active || !strings.EqualFold(strings.TrimSpace(row.Status), "pending") ||
		(!row.ExpiresAt.IsZero() && !row.ExpiresAt.After(time.Now().UTC())) {
		return AcceptResult{}, ErrNotRedeemable
	}

	// THE ORDER OF THE NEXT THREE WRITES IS THE WHOLE FAILURE STORY, and it
	// is chosen the way IssueUserInvitation chooses its own.
	//
	// User first. It is the durable thing the invitee actually needs, and
	// creating it twice is what we must avoid -- so it happens once, before
	// anything that could make us retry.
	//
	// Mark accepted second. This is what makes the invitation single-use, and
	// it must land BEFORE a usable credential exists: if the process died
	// between minting the enrolment token and stamping the row, the
	// invitation would still read as pending and a forwarded copy could be
	// redeemed again for a second account. Marking first can only fail the
	// other way -- a spent invitation and no enrolment link -- which strands
	// the invitee with a clear message and a row an admin can see, instead
	// of quietly leaving a live credential behind.
	//
	// Enrolment token last, because it is the only one of the three the
	// caller can be handed again by simply issuing a fresh invitation.
	userId, err := identity.NewRandomId("")
	if err != nil {
		return AcceptResult{}, err
	}
	internal := deps.InternalEmail != nil && deps.InternalEmail(row.Email)
	role := strings.TrimSpace(row.Role)
	if role == "" && internal {
		role = deps.InternalDefaultRole
	}

	// D10, AGAIN, BEFORE ANYTHING IS WRITTEN. A scoped role is holdable only
	// by a member of its organization, and the membership comes from the
	// groups this invitation carries. Refusing here writes nothing, so the
	// invitation is still pending and nobody holds a role outside its
	// organization; refusing after the user write would strand a half-made
	// account behind a spent invitation.
	if scope := auth.RoleAccountScope(auth.Role(role)); scope != "" {
		if deps.JoinsOrganization == nil || !deps.JoinsOrganization(ctx, row.GroupIds, scope) {
			return AcceptResult{}, ErrOrganizationNotJoined
		}
	}
	// THE ACCOUNT THE INVITATION NAMES, ASKED BEFORE ANYTHING IS WRITTEN, for
	// D10's reason above: an owner invitation whose inviter is no longer the
	// primary owner, or an invitation into an account that is no longer
	// active, is refused while refusing still leaves nothing behind.
	if deps.AccountAcceptable != nil {
		if err := deps.AccountAcceptable(ctx, row); err != nil {
			return AcceptResult{}, err
		}
	}
	seed := identity.UserProfileSeed{
		// Stamped at creation for the reason memql#4304 gives: the flag
		// should be right from the first sign-in rather than appearing
		// later, and the heuristic never runs again.
		SharedMailbox: registration.LooksLikeSharedMailbox(row.Email),
	}
	if err := deps.Store.CreateUserOnFirstLogin(ctx, userId, row.Email, row.Email, role, internal, seed); err != nil {
		return AcceptResult{}, err
	}
	if err := deps.Store.MarkUserInvitationAccepted(ctx, row.ID, userId); err != nil {
		return AcceptResult{}, err
	}

	// The groups this invitation carried, plus domain join (epic memql#5165,
	// section G).
	//
	// AFTER the accepted stamp, not before, and the ordering argument above
	// carries straight over: the single-use mark must land before anything
	// that could fail leaves the invitation spendable again. A membership
	// that fails to write is a person in the cluster but not in their
	// client's group -- recoverable by an admin in one click. A second
	// redemption is not recoverable at all.
	//
	// It cannot fail the accept, and that is the seam's contract rather than
	// an omission here -- see PlaceInGroups' own doc.
	//
	// The account the invitation names comes first, at its role, because the
	// groups placer leaves the account's own group to it.
	if deps.PlaceInAccount != nil {
		deps.PlaceInAccount(ctx, userId, row)
	}
	if deps.PlaceInGroups != nil {
		// The address is treated as VERIFIED: the link was delivered to it
		// and the person holding it just followed it, which is the same
		// evidence a magic-link sign-in rests on.
		deps.PlaceInGroups(ctx, userId, row)
	}

	plain, hash, err := enrolment.Mint()
	if err != nil {
		return AcceptResult{}, err
	}
	enrolmentId, err := enrolment.NewId()
	if err != nil {
		return AcceptResult{}, err
	}
	// ATTRIBUTED TO THE INVITER, AND THE INVITATION RIDES ITS OWN FIELD
	// (memql#4880). The first version of this wrote issuedBy as
	// "invitation:<id>", on the reasoning that no person issued this token --
	// the invitee's own click did. The engine refused it on every accept ever
	// attempted: enrolmentToken declares issuedBy a parent edge onto
	// v1:identity:user, and canonicalization rejects an id under any other
	// concept at write time. The user row and the accepted stamp had already
	// landed by then, so the invitee got "we could not finish setting up your
	// account" with an account that existed and a link that now read as used.
	//
	// The inviter IS the authority here -- the invitation carried theirs and
	// nobody else's -- which is what the field's own description says it
	// holds. What the first version wanted an operator to be able to see,
	// that the credential came from an invitation, is now a fact the row
	// states in a field declared for it.
	issuedBy := strings.TrimSpace(row.InviterId)
	if issuedBy == "" {
		return AcceptResult{}, errors.New("invitation.Accept: invitation names no inviter, so the enrolment token has nobody to attribute to")
	}
	expiresAt := time.Now().UTC().Add(enrolment.DefaultTTL)
	if err := deps.Enrolments.CreateForInvitation(ctx, enrolmentId, userId, hash, issuedBy, row.ID, expiresAt, sourceIP); err != nil {
		return AcceptResult{}, err
	}

	return AcceptResult{
		UserId:        id.BuildNodeId(conceptUser, userId),
		EnrolmentCode: plain,
		Email:         row.Email,
		InvitationId:  row.ID,
	}, nil
}
