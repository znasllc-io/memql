package invitation

// Spending an invitation whose invitee has just proved, by following a magic
// link, that they read the invited mailbox (review R4, finding 3).
//
// # Which sign-ins these are
//
// Three doors issue a magic link that carries an invitation: the invitation
// page's step-up for an owner or admin role (stepup.go, web acceptViaStepUp),
// the sign-in page's invitation form, and POST /auth/magic-link with an
// invitationId. The issuer resolves the token, refuses a mismatched address,
// and writes the invitation's ROW ID on the link's row (magiclink.Issue). The
// verifier spends it when the link completes (magiclink.Verifier.Finish).
//
// Before this, the verifier never read that id: it created the user as a
// reader, never stamped the invitation accepted and asked neither of the
// account's questions. Every primary-account Admin invitation takes the
// step-up (its cluster role is admin since every invitation names its
// account), so its invitee landed as a reader in no account, and the
// invitation stayed pending to be pressed again.
//
// # The same checks and writes as Accept
//
// prepare and spend are Accept's own, so the role, D10, the account the
// invitation names, the accepted stamp, the account's place and the groups are
// asked and written alike on both doors. What differs is only what Accept adds
// for a person who has no session yet: the enrolment token. A confirmed
// sign-in ends in a session, so no enrolment credential is minted for it.
//
// # Why two calls
//
// The verifier consumes its link exactly once, under a lock, and only then
// creates anybody. The checks must come before that consume, so a refusal or a
// read that failed writes nothing and leaves the link to retry, as the
// verifier's other reads before its consume do; the writes must come after it,
// so two finishers racing for one link cannot both create a user.
// PrepareConfirmed is the first half and Confirmed.Spend the second.
//
// # What stays the step-up's
//
// Every property the step-up exists for is kept by the doors around this
// file, not given up here: the link went only to the invited address (the
// issuer's address check), only the browser that asked for it can complete
// it (the magic link's device binding, and for the step-up the invitation's
// own Continue binding before that), and the role is written only after the
// mailbox has been proved. PrepareConfirmed reads the invitation again by id
// and refuses one that was revoked, spent or expired since, or whose address
// is not the link's.
//
// Regression tests: component/identity/magiclink stepup_invitation_db_test.go
// (the step-up against a real engine) and confirmed_db_test.go here.

import (
	"context"
	"errors"
	"strings"
)

// Confirmed is an invitation PrepareConfirmed found spendable: its row, the
// role its user row takes, and the seams that place the person.
type Confirmed struct {
	deps AcceptDeps
	p    prepared
}

// PrepareConfirmed reads the invitation a magic link was issued under, by its
// row id, and asks everything Accept asks before it writes (prepare), WRITING
// NOTHING. ErrNotRedeemable answers an invitation that is gone, revoked,
// spent, expired or not a user invitation, and one whose address is not
// email, the address the link was mailed to and followed from. Any other
// error is a read that failed or the account's or D10's refusal, as Accept
// returns them.
//
// deps needs Store; Enrolments is not read, because a confirmed sign-in mints
// no enrolment token.
func PrepareConfirmed(ctx context.Context, deps AcceptDeps, invitationId, email string) (*Confirmed, error) {
	if deps.Store == nil {
		return nil, errors.New("invitation.PrepareConfirmed: Store is required")
	}
	row, err := deps.Store.LookupInvitationById(ctx, strings.TrimSpace(invitationId))
	if err != nil {
		return nil, err
	}
	// THE ADDRESS AGAIN, where the invitation is spent. The issuer refused a
	// mismatch before it minted the link, and an invitation's address never
	// changes, so this never differs from what the issuer saw; it is asked
	// here so that "an invitation is a credential for one person" holds at
	// the one place an account is made from it, whatever door issued the link.
	if !redeemable(row) || !strings.EqualFold(strings.TrimSpace(row.Email), strings.TrimSpace(email)) {
		return nil, ErrNotRedeemable
	}
	p, err := prepare(ctx, deps, row)
	if err != nil {
		return nil, err
	}
	return &Confirmed{deps: deps, p: p}, nil
}

// Role is the cluster role the invitee's user row takes: the invitation's, or
// for an internal address an invitation that names none takes the cluster's
// internal default, as Accept gives it.
func (c *Confirmed) Role() string { return c.p.role }

// Internal reports whether the address is one of the cluster's own domains.
func (c *Confirmed) Internal() bool { return c.p.internal }

// InvitationId is the row id of the invitation being spent.
func (c *Confirmed) InvitationId() string { return c.p.row.ID }

// Spend writes the accepted invitation, as Accept writes it: the user row for
// userId at Role, the accepted stamp naming them, then the account the
// invitation names and its groups. Called once the link is consumed.
func (c *Confirmed) Spend(ctx context.Context, userId, displayName string) error {
	return spend(ctx, c.deps, c.p, userId, displayName)
}
