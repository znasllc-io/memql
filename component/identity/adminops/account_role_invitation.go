package adminops

// account_role_invitation.go -- every invitation names an account and a role
// in it, Owner included (client approval design,
// docs/superpowers/specs/2026-11-28-client-approval-and-required-accounts-design.md,
// step 2 for Owner and step 4; D3, D8, D10; Tasks C3 and E1).
//
// # Every invitation names its account
//
// Accepting an invitation places its recipient in an account (D2: nobody is
// in no account), so the account is part of what an invitation says. It is
// named (AccountId), or read from the account's own group among the groups the
// invitation carries (acct-<id>, the id integrations/groups' AccountGroupID
// gives every account's group), which keeps the People tab's invite, one
// account's own group and no account named, working unchanged. An invitation that does
// neither is refused (account_required) before anything about an account is
// asked. Why the own group and not any group: a custom group is an arrangement
// somebody made inside an account, and the first of several custom groups is
// no statement of which account a person joins; validateInvitationGroups then
// holds every group to the account read here.
//
// The role in it, when none is named, is the least the account rule gives:
// Viewer on a client account (what an invitation into a client's group has
// always given), and on the primary account the role the cluster role means
// (primaryAccountRole), since there a person's role IS their cluster role.
//
// # Who decides
//
// The engine, asked as the caller: builtin accountAccess, the roster an
// account's People tab reads (accountRoster). It answers the role the account
// gave the inviter (actorRole) and whether they are the primary owner on a
// client account (canReplaceOwner), from the rows, per request. The identity
// node holds no account state of its own, and a second reading of the rows here
// would be a second answer that could drift from the one every account-access
// change is decided by. It is the ONE answer: the Viewer invitation a client's
// manager sent through the account's own group used to be decided by a second
// reading of the same roster (accountInvitationAuthority, folded in by Task
// E1), which recorded the inviter's role as the audit event's accountRole
// where this path records the invitee's. One rule now: accountRole is the role
// the invitee takes, inviterAccountRole the inviter's own.
//
// # The rules, by the account and the role named
//
//   - Owner, on a client account: the primary owner alone (canReplaceOwner),
//     at any time and from outside the account (D10), so the account's own
//     managers can neither send one nor stop one. The invitee is somebody new:
//     a person already here is added to the account and then made its owner by
//     the owner change, which writes, records and announces it in one step
//     (component/memql account_owner_change.go). They land as a viewer of the
//     cluster, in the account's own group and no other, and an account has at
//     most one pending owner invitation. That group needs no manager's say
//     (B12's check, validateInvitationGroups): canReplaceOwner is the
//     authority, and asking him to manage an account he is not in would refuse
//     the one invitation D10 exists for. He still needs the cluster's say on
//     admitting a person (authorizeAdmission), so a session that may not admit
//     anybody, a badge, cannot send one whoever the rows say is behind it. The
//     deployment reads that group and files, stamps and withdraws the row
//     (ownerInvitationContext): the client boundary would refuse him each of
//     them under an account that has removed him.
//   - Developer, Admin, Member or Viewer, on a client account: strictly below
//     the inviter's role there (auth.MayManageAccountMember), so only its Owner
//     makes a Developer (D8). The cluster role is viewer, or a role scoped to
//     that account, which keeps today's scoped-role path (authorizeAdmission and
//     MayAssignRole). The account's own group is added when absent, because the
//     account's roster lists an invitation by its groups (invitationBelongs)
//     and a scoped role's acceptance asks for one of them (JoinsOrganization);
//     the engine, not the groups placer, places the person in it at the role.
//     Every group keeps B12's manager check. An inviter whose authority is the
//     role the account gave them reaches the account's own groups only, as a
//     client manager's Viewer invitation always has; a group outside the
//     account needs the cluster's say.
//   - The primary account: the account role the cluster role means
//     (primaryAccountRole), because on the primary account a person's role IS
//     their cluster role and an invitation naming another would promise a role
//     they never get. Today's MayAssignRole and MayManageAccountMember both
//     apply. THE CLUSTER'S RULES ARE ASKED FIRST there (who may admit anybody,
//     a role the cluster has, one this inviter may name), because the cluster
//     role is what such an invitation gives and the account role is derived
//     from it: a role the cluster refuses has no account role to compare, and
//     the cluster's sentence ("transfer ownership", "not a cluster role") is
//     the one that names the mistake. It also means a caller who may not admit
//     anybody is refused before the engine is asked about the account.
//
// # What is not decided here
//
// What acceptance asks again is the engine's (component/memql
// account_invitation_accept.go): before anything is written, that the account
// is still active and an Owner invitation's inviter still the primary owner;
// when it places the person, that the issuer may still place people there
// (issuerMayPlace). Withdrawing an owner invitation is the primary owner's alone
// (ownerInvitationWithdrawal here; the roster's revokeInvitation in
// component/memql account_access.go).
//
// # A known limit
//
// "One pending owner invitation" is read from the roster before the row is
// written, with no lock between the two, so two issues racing for one account
// can both pass. Only the primary owner can send one, so it takes him sending
// twice at once. Each is then accepted as the primary owner's replacement of
// the owner: the second replaces the owner the first made, and both changes
// are recorded and announced (component/memql account_invitation_accept.go).
//
// Regression tests: account_role_invitation_test.go; the roster's answers and
// the boundary's two halves in component/memql
// account_owner_invitation_roster_db_test.go; the owner path against a real
// engine in component/identity/invitation owner_invitation_issue_db_test.go.

import (
	"context"
	"fmt"
	"strings"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/memql"
)

// primaryAccountID is the primary account's own id, `self` (client approval
// design: the one account created with the cluster).
const primaryAccountID = "self"

// accountInvitation is what an invitation naming an account decided before
// anything is written: who the inviter is, what they are inviting to, and the
// cluster role and groups the invitation carries.
type accountInvitation struct {
	act         actor
	accountID   string // bare
	accountName string
	// accountRole is the role the invitee takes in the account.
	accountRole auth.AccountRole
	// actorRole is the inviter's role in the account, from the roster.
	actorRole auth.AccountRole
	// byAccountRole: the inviter's authority is the role the account gave them
	// and no cluster capability, as a client manager's Viewer invitation has
	// always been decided. It is what ranks the invitee's groups.
	byAccountRole bool
	// role is the cluster role the invitee lands with.
	role string
	// clusterRoleAsked: the cluster's own rules about role (a role the catalog
	// knows, one MayAssignRole lets this inviter name) were asked already, as
	// the primary account asks them before the roster; IssueUserInvitation
	// does not ask them twice.
	clusterRoleAsked bool
	// floorRole: role is the viewer of the cluster this rule set itself (an
	// Owner invitation, and a client account's invitation naming no cluster
	// role but viewer), not a cluster role the inviter chose. IssueUserInvitation
	// then skips MayAssignRole, as it does for the scoped path's viewer: naming
	// the lowest rung adds nothing to the gate already asked, and the authority
	// is the account rule's. Where the inviter chose the cluster role (the
	// primary account, a role scoped to the account) MayAssignRole still asks.
	floorRole bool
	// groupIDs are the groups the invitee joins, the account's own included.
	groupIDs []string
	// ownerOf names the client account whose own group an Owner invitation
	// joins on canReplaceOwner's authority, so B12's manager check is not
	// asked of that one group; "" for every other invitation.
	ownerOf string
}

// The audit failure reasons of an invitation naming an account, each one
// rule above.
const (
	reasonAccountRequired               = "account_required"
	reasonAccountRoleInvalid            = "account_role_invalid"
	reasonAccountRoleRefused            = "account_invitation_role_refused"
	reasonAccountRoleMismatch           = "account_invitation_role_mismatch"
	reasonOwnerInvitationRefused        = "account_owner_invitation_refused"
	reasonOwnerInvitationRole           = "account_owner_invitation_role"
	reasonOwnerInvitationExistingPerson = "account_owner_invitation_existing_person"
	reasonOwnerInvitationPending        = "account_owner_invitation_pending"
	reasonOwnerInvitationGroups         = "account_owner_invitation_groups"
)

// invitationAccount is the account an invitation names: AccountId when it is
// given, else the account whose own group (acct-<id>) comes first among the
// groups it carries, in either spelling of the group's id; "" when it names
// neither. Read from the id alone: an account's own group is written at that
// id and no other (integrations/groups AccountGroupID), a custom group's id is
// a minted short id that never takes the prefix, and validateInvitationGroups
// reads every group afterwards and refuses one whose row ties it to another
// account.
func (in UserInvitation) invitationAccount() string {
	if account := memql.BareShortId(strings.TrimSpace(in.AccountId)); account != "" {
		return account
	}
	for _, raw := range in.GroupIds {
		gid := memql.BareShortId(strings.TrimSpace(raw))
		if account := strings.TrimPrefix(gid, "acct-"); account != gid && account != "" {
			return account
		}
	}
	return ""
}

// decideAccountInvitation applies the rules in the file header, the first
// refusal winning: the account, then the engine's answer about the inviter,
// then the role and the groups (on the primary account the cluster's rules
// about the role come before the engine's answer, as the header says). It
// answers a refusal to return verbatim, audited, or what was decided.
func (s *Service) decideAccountInvitation(ctx context.Context, in UserInvitation, email, role string, detail map[string]any) (accountInvitation, Result, bool) {
	act, resolved := resolveActor(ctx)
	if !resolved {
		// The gate's own refusal and its audit event, unchanged: an
		// unauthenticated caller is told that before anything about accounts.
		_, refusal, _ := s.authorizeAdmission(ctx, "issuing a user invitation", detail)
		return accountInvitation{}, refusal, false
	}

	accountID := in.invitationAccount()
	accountRole := auth.AccountRole(strings.ToLower(strings.TrimSpace(in.AccountRole)))
	detail["accountId"], detail["accountRole"] = accountID, string(accountRole)
	if accountID == "" {
		return s.refuseAccountInvitation(ctx, act, email, detail, CodeInvalidArgument, identity.AuditOutcomeFailure, reasonAccountRequired,
			"identity admin: choose the account this person joins")
	}
	if accountRole != "" && !auth.ValidAccountRole(accountRole) {
		return s.refuseAccountInvitation(ctx, act, email, detail, CodeInvalidArgument, identity.AuditOutcomeFailure, reasonAccountRoleInvalid,
			"identity admin: "+string(accountRole)+" is not a role in an account; choose owner, developer, admin, member or viewer")
	}

	out := accountInvitation{act: act, accountID: accountID, role: role, groupIDs: in.GroupIds}
	// THE PRIMARY ACCOUNT ASKS THE CLUSTER FIRST (the header says why): the
	// admission gate, which every primary-account invitation needs whatever
	// the roster says, then the cluster's rules about the role it gives. An
	// Owner invitation names a client account; one naming the primary account
	// is refused below by its own rule, which says what is wrong with it.
	primary := accountID == primaryAccountID && accountRole != auth.AccountOwner
	if primary {
		if refusal, refused := s.admitPeople(ctx, &out, detail); refused {
			return accountInvitation{}, refusal, false
		}
		if role != "" {
			if refusal, refused := s.refuseClusterRole(ctx, out.act, email, role, in.GroupIds, detail); refused {
				return accountInvitation{}, refusal, false
			}
			out.clusterRoleAsked = true
		}
	}

	roster, err := s.accountRoster(ctx, accountID)
	if err != nil {
		return s.refuseAccountInvitation(ctx, out.act, email, detail, CodePermissionDenied, identity.AuditOutcomeBlocked, reasonAccountRoleRefused, "identity admin: "+err.Error())
	}
	detail["inviterAccountRole"] = string(roster.actorRole)
	out.accountName, out.actorRole = roster.accountName, roster.actorRole
	ownGroup := "acct-" + accountID

	switch {
	case accountRole == auth.AccountOwner:
		if !roster.canReplaceOwner {
			return s.refuseAccountInvitation(ctx, act, email, detail, CodePermissionDenied, identity.AuditOutcomeBlocked, reasonOwnerInvitationRefused,
				"identity admin: only the cluster's owner invites a new owner for a client account")
		}
		if refusal, refused := s.admitPeople(ctx, &out, detail); refused {
			return accountInvitation{}, refusal, false
		}
		if role != "" && role != "viewer" && role != "reader" {
			return s.refuseAccountInvitation(ctx, act, email, detail, CodeInvalidArgument, identity.AuditOutcomeBlocked, reasonOwnerInvitationRole,
				"identity admin: a new owner is invited as a viewer of the cluster; their role is the account's, not the cluster's")
		}
		for _, gid := range in.GroupIds {
			if memql.BareShortId(strings.TrimSpace(gid)) != ownGroup {
				return s.refuseAccountInvitation(ctx, act, email, detail, CodeInvalidArgument, identity.AuditOutcomeBlocked, reasonOwnerInvitationGroups,
					"identity admin: an owner invitation joins the account's own group and no other")
			}
		}
		if roster.ownerInvitationPending {
			return s.refuseAccountInvitation(ctx, act, email, detail, CodeFailedPrecondition, identity.AuditOutcomeBlocked, reasonOwnerInvitationPending,
				"identity admin: this account already has a pending owner invitation; withdraw it first")
		}
		out.role, out.floorRole, out.groupIDs, out.ownerOf = "viewer", true, []string{ownGroup}, accountID

	case primary:
		// The admission gate and the cluster's rules were asked above. The
		// role named, or derived when none is, must be the one the cluster
		// role means; a cluster role that means none (no role, owner) has
		// none to give.
		meant := primaryAccountRole(role)
		if accountRole == "" {
			accountRole = meant
			detail["accountRole"] = string(accountRole)
		}
		if meant == "" || meant != accountRole {
			return s.refuseAccountInvitation(ctx, act, email, detail, CodeInvalidArgument, identity.AuditOutcomeBlocked, reasonAccountRoleMismatch,
				"identity admin: on the primary account the role is the one the cluster role means: developer, admin, member for the user role, viewer for the viewer role")
		}
		if !auth.MayManageAccountMember(roster.actorRole, "", accountRole) {
			return s.refuseAccountInvitation(ctx, act, email, detail, CodePermissionDenied, identity.AuditOutcomeBlocked, reasonAccountRoleRefused,
				"identity admin: you can invite only into a role below your own in that account")
		}

	default:
		// A client account's role, when none is named, is Viewer: the least
		// it gives anybody, and what its own group's invitation always gave.
		if accountRole == "" {
			accountRole = auth.AccountViewer
			detail["accountRole"] = string(accountRole)
		}
		if !auth.MayManageAccountMember(roster.actorRole, "", accountRole) {
			return s.refuseAccountInvitation(ctx, act, email, detail, CodePermissionDenied, identity.AuditOutcomeBlocked, reasonAccountRoleRefused,
				"identity admin: you can invite only into a role below your own in that account")
		}
		switch {
		case role == "" || role == "viewer" || role == "reader":
			out.role, out.floorRole = "viewer", true
		case memql.BareShortId(auth.RoleAccountScope(auth.Role(role))) == accountID:
			// Today's scoped-role path: MayAssignRole asks, after the gate,
			// that the invitation joins the role's account, which the
			// account's own group added below makes it.
		default:
			return s.refuseAccountInvitation(ctx, act, email, detail, CodeInvalidArgument, identity.AuditOutcomeBlocked, reasonAccountRoleMismatch,
				"identity admin: an invitation into a client account gives the cluster role viewer, or a role of that account")
		}
		out.groupIDs = withGroup(in.GroupIds, ownGroup)
		if out.role == "viewer" && len(out.groupIDs) <= 100 && roster.confines(out.groupIDs) {
			out.byAccountRole = true
		} else if refusal, refused := s.admitPeople(ctx, &out, detail); refused {
			return accountInvitation{}, refusal, false
		}
	}
	out.accountRole = accountRole
	return out, Result{}, true
}

// refuseAccountInvitation writes a refusal's one audit event and builds what
// decideAccountInvitation returns for it. A method rather than a closure so
// the audit enum contract (test/dslconformance, identity_audit_enum_contract)
// resolves each outcome through its call sites, every one a constant.
func (s *Service) refuseAccountInvitation(ctx context.Context, act actor, email string, detail map[string]any,
	code int32, outcome identity.AuditOutcome, reason, message string) (accountInvitation, Result, bool) {
	return accountInvitation{}, fail(code, s.emit(ctx, identity.AuditCategoryAdmin, "user_invitation_issued",
		act, "", email, detail, outcome, reason), message), false
}

// admitPeople asks the cluster's say on admitting a person (authorizeAdmission)
// for an invitation naming an account that the inviter's role in that account
// does not authorize alone, and records the actor it resolved. The refusal is
// the gate's own, audited there.
func (s *Service) admitPeople(ctx context.Context, out *accountInvitation, detail map[string]any) (Result, bool) {
	act, refusal, allowed := s.authorizeAdmission(ctx, "issuing a user invitation", detail)
	if !allowed {
		return refusal, true
	}
	out.act = act
	return Result{}, false
}

// primaryAccountRole is the role on the primary account a cluster role means,
// the table account_access.go's accountRoleForClusterRole draws for the people
// already there: developer, admin, member for user or writer, viewer for
// viewer or reader. The owner's means none (an owner is never invited:
// ownership is transferred), and so does an empty one (the cluster's default
// for a new user is not known here), so no account role matches either.
//
// A ROLE THE CLUSTER MADE FOR ITSELF (roleCreate), unscoped, means Viewer: the
// place that same table gives a person who holds one, its default. Task E1
// decided it, for the owner to overrule. Before every invitation named an
// account such a role was invited with none; reading it as no role at all
// would have left a cluster's own roles impossible to give by invitation. Its
// capabilities still come from the role, as every primary person's do. A role
// scoped to a client account is that account's, and means none here: such a
// person is invited into the account the role names.
func primaryAccountRole(role string) auth.AccountRole {
	switch role {
	case "developer":
		return auth.AccountDeveloper
	case "admin":
		return auth.AccountAdmin
	case "user", "writer":
		return auth.AccountMember
	case "viewer", "reader":
		return auth.AccountViewer
	case "", "owner":
		return ""
	}
	if auth.IsValidRole(auth.Role(role)) && auth.RoleAccountScope(auth.Role(role)) == "" {
		return auth.AccountViewer
	}
	return ""
}

// withGroup is groupIDs with group added at the end when it is absent, in
// either spelling of its id. The caller's slice is never written.
func withGroup(groupIDs []string, group string) []string {
	for _, gid := range groupIDs {
		if memql.BareShortId(strings.TrimSpace(gid)) == group {
			return groupIDs
		}
	}
	return append(append([]string{}, groupIDs...), group)
}

// refuseExistingOwnerInvitee answers the refusal to return when the address an
// Owner invitation is for already belongs to a person, and false when nobody
// has it.
//
// userByEmail is @serverOnly and runs under internal origin, as groupByID
// reads a group: the caller has passed the gate and canReplaceOwner already. A
// lookup that failed refuses rather than guesses, because issuing on a failed
// read is how a person already here would be invited around the owner change.
func (s *Service) refuseExistingOwnerInvitee(ctx context.Context, act actor, email string, detail map[string]any) (Result, bool) {
	res, err := s.Engine.Execute(auth.ContextWithInternalOrigin(memql.ContextWithFreshRead(ctx)),
		fmt.Sprintf(`query userByEmail(primaryEmail: %s)`, quote(email)))
	if err != nil {
		return fail(CodeInternal, s.emit(ctx, identity.AuditCategoryAdmin, "user_invitation_issued",
			act, "", email, detail, identity.AuditOutcomeFailure, "user_lookup_failed"),
			"identity admin: whether "+email+" is already here could not be read, so no owner invitation was sent: "+err.Error()), true
	}
	if len(memql.MaterializeRows(res)) == 0 {
		return Result{}, false
	}
	return fail(CodeFailedPrecondition, s.emit(ctx, identity.AuditCategoryAdmin, "user_invitation_issued",
		act, "", email, detail, identity.AuditOutcomeBlocked, reasonOwnerInvitationExistingPerson),
		"identity admin: "+email+" is already here; add them to the account, then make them its owner"), true
}

// ownerInvitationActor names the part of the deployment that files and
// withdraws an owner invitation (auth.SystemActor), so the row's createdBy
// says so.
const ownerInvitationActor = "account-owner-invitation"

// ownerInvitationContext is what an owner invitation's row is read and written
// under: the deployment acting (auth.ContextWithSystemActor), on internal
// origin. Four things use it: the read of the account's own group
// (validateInvitationGroups), the create, its delivery verdict, and its
// withdrawal (with the read of the row that decides it).
//
// WHY NOT THE PRIMARY OWNER'S OWN ACTOR. The invitation records the client
// account it is for, which makes it a boundary kind's row (component/memql
// client_boundary.go, accountContentConcept), and the boundary keeps a primary
// person from filing, changing or reading a row under a client account that has
// not added them, internal origin or not. D10 is the exception the owner
// decided: he replaces a client account's owner at any time, from outside it,
// which is exactly when a client's owner has removed him. The owner change
// itself writes through the account access writer (account_owner_change.go);
// an owner invitation is written here, so the deployment files it, as role
// testing's deployment places a persona's membership (roletest.deployment).
//
// It is reached only after the gate (authorizeAdmission) and the engine's
// canReplaceOwner, read as the caller, have decided it, and it writes nothing
// the caller chose but what decideAccountInvitation checked. The row's
// inviterId and the audit event still name him. Every other invitation,
// account-role or not, is read and written as its inviter, so the boundary
// keeps judging them. Pinned against a real engine by component/identity/
// invitation's TestThePrimaryOwnerInvitesANewOwnerFromOutsideTheAccount, and
// in the engine by component/memql's
// TestOnlyTheDeploymentFilesAnOwnerInvitationUnderAnAccountThatRemovedItsInviter.
func ownerInvitationContext(ctx context.Context) context.Context {
	return auth.ContextWithInternalOrigin(auth.ContextWithSystemActor(ctx, ownerInvitationActor))
}

// ownerInvitationWithdrawal decides a withdrawal before it is written: it
// answers the context the revoke runs under, or the refusal to return.
//
// D10 lets the primary owner replace a client account's owner at any time, so
// nobody else may stop it by withdrawing his invitation: not the account's own
// managers, and not primary staff the account never asked (open question 6,
// built default). So an owner invitation is withdrawn only when the roster,
// read as the caller, answers canReplaceOwner for its account, and then by the
// deployment, which the boundary does not keep from a client's row
// (ownerInvitationContext). Every other invitation is withdrawn as before: as
// the caller, on internal origin, where the boundary judges them.
//
// The row is read by the deployment too, fresh: read as the caller, an owner
// invitation under a client account the caller is not in would come back as
// no row, and would be withdrawn as an ordinary one. A row that cannot be read
// refuses rather than guesses, since withdrawing an owner invitation on a
// failed read is the bypass this closes. A row that is not there is left to
// the revoke as before.
func (s *Service) ownerInvitationWithdrawal(ctx context.Context, act actor, invitationID string, detail map[string]any) (context.Context, Result, bool) {
	const action = "user_invitation_revoked"
	res, err := s.Engine.Execute(memql.ContextWithFreshRead(ownerInvitationContext(ctx)),
		fmt.Sprintf(`query invitationById(invitationId: %s)`, quote(invitationID)))
	if err != nil {
		return nil, fail(CodeInternal, s.emit(ctx, identity.AuditCategoryAdmin, action,
			act, "", "", detail, identity.AuditOutcomeFailure, "invitation_read_failed"),
			"identity admin: the invitation could not be read, so it was not withdrawn: "+err.Error()), true
	}
	rows := memql.MaterializeRows(res)
	if len(rows) == 0 || auth.AccountRole(rowString(rows[0], "accountRole")) != auth.AccountOwner {
		return auth.ContextWithInternalOrigin(ctx), Result{}, false
	}
	account := memql.BareShortId(rowString(rows[0], "accountId"))
	detail["accountId"], detail["accountRole"] = account, string(auth.AccountOwner)
	if roster, err := s.accountRoster(ctx, account); err == nil && roster.canReplaceOwner {
		return ownerInvitationContext(ctx), Result{}, false
	}
	return nil, fail(CodePermissionDenied, s.emit(ctx, identity.AuditCategoryAdmin, action,
		act, "", "", detail, identity.AuditOutcomeBlocked, reasonOwnerInvitationRefused),
		"identity admin: only the cluster's owner can withdraw an owner invitation"), true
}
