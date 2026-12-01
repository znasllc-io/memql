package app

// groups_placement.go -- placing an arriving person in their groups (epic
// memql#5165, section G).
//
// The two ARRIVAL SEAMS -- an invitation accepted, a first sign-in -- both end
// with a user row and an address. This is what turns that into memberships:
// the groups the invitation named, or at a first sign-in the client account
// the person's role names, and then the account whose verified domain matches
// a verified address.
//
// # It lives in app/ because it is WIRING
//
// component/identity must not depend on integrations/, and integrations/groups
// must not know what an invitation is. Both halves are right, so the node --
// which already holds every store it is assembling -- is where they meet. The
// seams take a function; this builds it.
//
// # It never fails an arrival
//
// Every path logs and returns. By the time it runs the user row exists and the
// invitation is spent, so there is no failure it could report that the caller
// could act on: an error would render "your invitation could not be accepted"
// to somebody whose account was just created, and leave them unable to retry
// because the invitation is single-use. A missing membership is one click for
// an admin; a lost arrival is a support ticket.
//
// # Except the questions asked BEFORE an arrival
//
// arrivalPlaced runs before any user row exists, to decide whether a stranger
// the registration mode admits may arrive at all (client approval design,
// step 4). It may fail, because nothing has been written yet: the seam refuses
// and mints nothing, and the person can simply try again.
//
// accountInvitationAcceptable is the same kind of question for an invitation
// that names a role in an account (steps 2 and 4): asked before the user row,
// it may refuse, and the invitation stays pending.
//
// # The account an invitation names is the engine's to place
//
// An invitation may name an account and a role in it, Owner included. The
// engine places the person there (placeInAccount, before the groups), at the
// role or as the account's new owner, so placeInvitedUser leaves that
// account's own group alone.

import (
	"context"
	"errors"
	"log/slog"
	"strings"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/integrations/groups"
)

// placerEngine narrows the engine to the one method integrations/groups needs.
//
// It exists because the two Execute signatures differ: the engine returns a
// typed *ExecuteResult and the groups package -- which must not import
// component/memql's result type to stay a narrow seam -- takes `any`. The
// plug-in factory has the same adapter for the same reason; this is the one
// caller that builds the integration directly rather than through the
// registry, and it needs its own.
//
// GO DOES NOT COERCE THE SIGNATURE, so leaving this out compiles everywhere
// except under the `identity` build tag, which is the only build that reaches
// the wiring below. That failure is invisible to `go build ./...` and to
// `make test`.
type placerEngine struct{ engine *memql.MemQLEngine }

func (p placerEngine) Execute(ctx context.Context, query string) (any, error) {
	return p.engine.Execute(ctx, query)
}

// groupPlacer places arrivals. Nil-safe throughout: a node with no groups
// integration wired places nobody by domain or invitation and says nothing,
// one with no roles places nobody by role, and one with no accounts refuses
// an invitation that names a role in an account.
type groupPlacer struct {
	groups *groups.Integration
	// roles is the engine's half of placing an arrival whose role names a
	// client account (component/memql/account_arrival_role.go). Nil places
	// nobody by role, so such an arrival waits, as it did before.
	roles  arrivalRoles
	logger *slog.Logger
	// accounts is the engine's half of an invitation that names a role in an
	// account. Nil on a node with no engine to ask, where such an invitation
	// is refused (accountInvitationAcceptable).
	accounts accountInvitations
}

// accountInvitations is what the placer asks the engine about an invitation
// that names a role in an account (client approval design, steps 2 and 4;
// component/memql, account_invitation_accept.go). The engine reads the
// invitation row itself and decides; the placer only hands it the ids.
type accountInvitations interface {
	AccountInvitationAcceptable(ctx context.Context, invitationID string) error
	AcceptAccountInvitation(ctx context.Context, invitationID, userID string) error
	AccountInvitationAccountName(ctx context.Context, invitationID string) (string, error)
}

// errNoAccountPlacement refuses an invitation that names a role in an account
// on a node with no engine to place the person.
var errNoAccountPlacement = errors.New("account_invitation_unavailable: this node cannot place the person in the account their invitation names")

// accountInvitationAcceptable is the accept seam's question BEFORE anything is
// written (invitation.AcceptDeps.AccountAcceptable): may this invitation still
// be accepted for the account role it names? Like arrivalPlaced it may fail,
// because nothing has been written yet: the accept is refused and the
// invitation stays pending.
//
// THE ENGINE IS ASKED ABOUT EVERY INVITATION, not only one whose row says it
// names an account role, because the engine reads the invitation row itself
// and answers nil for one that names none: what the identity node lifted is
// not what decides. Without an engine, an invitation that names a role in an
// account is refused, for the reason a scoped role is refused without its
// membership answer: accepted, its invitee would land in no account, because
// placeInvitedUser leaves the account's own group to the engine.
func (p *groupPlacer) accountInvitationAcceptable(ctx context.Context, row *identity.InvitationRow) error {
	if row == nil {
		return nil
	}
	if p == nil || p.accounts == nil {
		if strings.TrimSpace(row.AccountRole) != "" {
			return errNoAccountPlacement
		}
		return nil
	}
	return p.accounts.AccountInvitationAcceptable(ctx, row.ID)
}

// placeInAccount places the person, after the user row and the accepted stamp
// and before placeInvitedUser, in the account their invitation names, at the
// role it names (invitation.AcceptDeps.PlaceInAccount). The engine writes the
// place, or the change of owner, and writes nothing for an invitation that
// names no account role. It never fails the arrival (the file header): a
// failure is logged, and the person is in no account until somebody places
// them.
func (p *groupPlacer) placeInAccount(ctx context.Context, userId string, row *identity.InvitationRow) {
	if p == nil || p.accounts == nil || row == nil {
		return
	}
	if err := p.accounts.AcceptAccountInvitation(ctx, row.ID, userId); err != nil && p.logger != nil {
		p.logger.Warn("accounts: could not place an invited person in the account their invitation names",
			"user", userId, "invitation", row.ID, "account", row.AccountId, "role", row.AccountRole, "error", err.Error())
	}
}

// invitationAccountLabel is what the invitation page says an invitation that
// names a role in an account is for: that role and the account's name, as the
// invitation's email says it (review R4, finding 4; web's
// invitationAccountSentence). The role is the row's; the name is the engine's
// to read (memql.AccountInvitationAccountName), because the account's row is
// not readable by the anonymous visitor the page serves.
//
// A LABEL NEVER FAILS THE PAGE. A name that cannot be read is logged and left
// empty, and the page says "an account": whether the invitation may still be
// accepted is asked when it is (accountInvitationAcceptable), not here.
func (p *groupPlacer) invitationAccountLabel(ctx context.Context, row *identity.InvitationRow) (name, role string) {
	if row == nil {
		return "", ""
	}
	role = strings.TrimSpace(row.AccountRole)
	if role == "" || p == nil || p.accounts == nil {
		return "", role
	}
	name, err := p.accounts.AccountInvitationAccountName(ctx, row.ID)
	if err != nil {
		p.warn("could not read the name of the account an invitation names, so its page says \"an account\"",
			"invitation", row.ID, "error", err.Error())
		return "", role
	}
	return name, role
}

// arrivalRoles is what the placer asks the engine about an arrival's role,
// named so the placer can be tested against a fake. *memql.MemQLEngine
// implements it.
type arrivalRoles interface {
	AccountOfArrivalRole(ctx context.Context, role string) (string, error)
	PlaceArrivalByRole(ctx context.Context, userID string) (string, error)
}

// placeInvitedUser writes one membership per group the invitation carried,
// then applies domain join.
//
// The address is treated as VERIFIED: the link was delivered to it and the
// person holding it just followed it, which is the same evidence a magic-link
// sign-in rests on (design D9).
//
// THE GROUPS ARE NOT RE-JUDGED. Each was validated at ISSUE against an active
// group and against the rank rule, and the inviter -- whose authority the rank
// rule is about -- is gone by now. Re-checking here would check the invitee's
// rank instead, which is a different question with a different answer. The
// store asks one thing again, about the inviter: an invitation that a primary
// person sent into a client account they no longer manage places nobody
// (validateAccountAuthorityAppend, component/memql/account_authority_store.go),
// and that refusal is warned about below like any other.
//
// THE ACCOUNT'S OWN GROUP OF AN INVITATION THAT NAMES A ROLE IN IT IS THE
// ENGINE'S. placeInAccount has already placed the person in acct-<accountId>
// at that role, or made them the account's owner, and asked the inviter's
// question itself. Placed here too, the groups store would append a version of
// that membership without its role (writeGroupMembership writes the whole
// row), which the store refuses because only account access management changes
// a membership's role: a warning about a place the engine made. Every other
// group is placed as before, and so is every group of an invitation that names
// no account role, even one that carries an account as its label.
// TestTheGroupsPlacerLeavesTheAccountsOwnGroupToTheEngine.
func (p *groupPlacer) placeInvitedUser(ctx context.Context, userId string, row *identity.InvitationRow) {
	if p == nil || p.groups == nil || row == nil {
		return
	}
	email, groupIds, issuedBy := row.Email, row.GroupIds, row.InviterId
	enginesGroup := ""
	if strings.TrimSpace(row.AccountRole) != "" && memql.BareShortId(row.AccountId) != "" {
		enginesGroup = "acct-" + memql.BareShortId(row.AccountId)
	}
	// Internal origin plus a cluster-owner actor: the writes below are the
	// deployment placing a row on the strength of a decision an admin
	// already made, and the arriving person has no authority of their own
	// yet -- they are being provisioned.
	writeCtx := auth.ContextWithInternalOrigin(groups.SystemActorContext(ctx))
	for _, groupId := range groupIds {
		if enginesGroup != "" && memql.BareShortId(strings.TrimSpace(groupId)) == enginesGroup {
			continue
		}
		if err := p.groups.PlaceInvitedMember(writeCtx, groupId, userId, issuedBy); err != nil {
			p.warn("could not place an invited person in a group",
				"user", userId, "group", groupId, "error", err.Error())
		}
	}
	p.applyDomainJoin(ctx, userId, email, true)
}

// invitationJoinsOrganization answers D10 again when an invitation whose role
// is scoped to `accountId` is accepted: is one of the groups it carries still
// an active group of that organization? It runs BEFORE the account is
// written, so a "no" leaves nothing behind.
//
// UNLIKE PLACEMENT, THIS IS A JUDGEMENT, and that is why it may fail the
// arrival where placement may not: placing somebody in a dead group is a
// membership an admin adds in one click, while a role held outside its
// organization is the state D10 exists to prevent. An unreadable group is a
// "no" for the same reason.
func (p *groupPlacer) invitationJoinsOrganization(ctx context.Context, groupIds []string, accountId string) bool {
	if p == nil || p.groups == nil {
		return false
	}
	readCtx := auth.ContextWithInternalOrigin(groups.SystemActorContext(ctx))
	for _, groupId := range groupIds {
		joins, err := p.groups.GroupJoinsOrganization(readCtx, groupId, accountId)
		if err != nil {
			p.warn("could not read an invitation's group, so its scoped role was refused",
				"group", groupId, "organization", accountId, "error", err.Error())
			return false
		}
		if joins {
			return true
		}
	}
	return false
}

// placeFirstSignIn places somebody arriving without an invitation: in the
// client account their role names, then by domain join.
//
// `emailVerified` is passed by the seam that KNOWS -- the OIDC path has the
// provider's claim, the magic-link path proved the address by delivering to
// it, and the bootstrap owner has proven nothing yet. There is deliberately no
// default: a guessed one would either join people on unverified claims or
// silently join nobody. The role's account needs no verified address: the
// role was given by the registration policy or the directory, not claimed.
func (p *groupPlacer) placeFirstSignIn(ctx context.Context, userId, email string, emailVerified bool) {
	if p == nil {
		return
	}
	p.placeByRole(ctx, userId)
	if p.groups == nil {
		return
	}
	p.applyDomainJoin(ctx, userId, email, emailVerified)
}

// placeByRole places an arriving person in the client account their stored
// role names (client approval design, step 4; Task FX1): the place
// arrivalPlaced admitted them on, written by the engine with the day-one
// pass's rule and writes (memql.PlaceArrivalByRole). A role that names no
// account writes nothing. Like every placement here it never fails the
// arrival: the user row exists by now, and a missing place is the owner's to
// make, as for anybody in no account.
func (p *groupPlacer) placeByRole(ctx context.Context, userId string) {
	if p.roles == nil {
		return
	}
	account, err := p.roles.PlaceArrivalByRole(ctx, userId)
	if err != nil {
		p.warn("could not place an arriving person in the client account their role names",
			"user", userId, "error", err.Error())
		return
	}
	if account != "" && p.logger != nil {
		p.logger.Info("an arriving person was placed in the client account their role names",
			"user", userId, "account", account)
	}
}

// arrivalPlaced is the arrival check both sign-in seams ask before they write
// anything for a person who arrives with no invitation: the magic-link issuer
// before it mints a link, the directory sign-in before it writes a user row
// (client approval design, step 4, "Arrivals with no invitation"). True means
// arriving places them in an account; false means they wait in the
// access-request queue with no account and no session. Nobody lands in the
// primary account by default.
//
// THREE WAYS IN, AND ONLY THREE:
//
//   - their role is primary staff by rule (auth.IsClusterOperator: unscoped,
//     admin rank or above). That role IS membership of the primary account,
//     with no row to write, so no read is made. The role is the one their
//     first sign-in will write: a directory group's mapping, or for the
//     cluster's own domains the internal default -- writer unless an operator
//     chose otherwise, so those domains wait like any other (open
//     question 2).
//   - their role is scoped to a client account that places its holders
//     (memql.AccountOfArrivalRole: the day-one pass's rule, an active account
//     whose own group stands, never the primary account). The design places
//     such a person in the account their role names; the day-one pass does it
//     for the people of its day, and placeFirstSignIn does it for an arrival,
//     with the same writes (Task FX1, E2's concern 4). Before this arm, such
//     an arrival waited, and nothing would ever place it.
//   - domain join names an account (JoinsOnArrival). placeFirstSignIn makes
//     that placement at the first sign-in, from the same reader.
//
// THE READS ARE FRESH. The domain join is switched on and off in Accounts, on a
// bff; this runs on the identity node, whose result cache a sibling's eviction
// reaches only asynchronously. A cached "joins" could admit somebody the
// account stopped taking, so these reads skip this node's cache
// (memql.ContextWithFreshRead). Sign-ins are rare; the round trip is not. The
// role's account is read from rows by the engine directly, which no cache
// answers.
//
// A read that fails is returned, never folded into an answer: an unreadable
// join is not a yes, and a "no" would queue somebody the domain places.
func (p *groupPlacer) arrivalPlaced(ctx context.Context, email, role string) (bool, error) {
	if auth.IsClusterOperator(auth.Role(role)) {
		return true, nil
	}
	if p != nil && p.roles != nil {
		account, err := p.roles.AccountOfArrivalRole(ctx, role)
		if err != nil {
			return false, err
		}
		if account != "" {
			return true, nil
		}
	}
	if p == nil || p.groups == nil {
		// No groups integration on this node: no domain join can place them.
		return false, nil
	}
	readCtx := memql.ContextWithFreshRead(auth.ContextWithInternalOrigin(groups.SystemActorContext(ctx)))
	account, err := p.groups.JoinsOnArrival(readCtx, email)
	if err != nil {
		return false, err
	}
	return account != "", nil
}

func (p *groupPlacer) applyDomainJoin(ctx context.Context, userId, email string, emailVerified bool) {
	writeCtx := auth.ContextWithInternalOrigin(groups.SystemActorContext(ctx))
	groupId, err := p.groups.ApplyDomainJoin(writeCtx, userId, email, emailVerified)
	if err != nil {
		p.warn("domain join failed", "user", userId, "error", err.Error())
		return
	}
	if groupId != "" && p.logger != nil {
		p.logger.Info("domain join placed an arriving person in a client's group",
			"user", userId, "group", groupId)
	}
}

func (p *groupPlacer) warn(msg string, args ...any) {
	if p == nil || p.logger == nil {
		return
	}
	p.logger.Warn("groups: "+msg, args...)
}
