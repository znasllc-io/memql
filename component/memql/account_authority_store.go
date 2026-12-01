package memql

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"time"

	"github.com/uptrace/bun"
	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

// Authority changes serialize on the same transaction connection as the graph
// append. A process dying loses both the lock and its uncommitted changes.
// This is shared by ordinary identity writes and atomic account management;
// guarding only the UI or the role-assignment builtin would leave other writers.
const accountAuthorityLock = `SELECT pg_advisory_xact_lock(1297173610, 0)`

type accountAuthorityMutationKey struct{}
type accountAuthorityMutation struct{ primaryOwner string }

func accountAuthorityConcept(concept string) bool {
	return concept == conceptIdentityUser || concept == "v1:accounts:account" || concept == conceptIdentityGroupMembership || concept == conceptIdentityGroup
}

// staged-data: MUST-NOT-GATE -- authorization evidence is never a public read.
func authorityRows(ctx context.Context, db bun.IDB, concept string) ([]memorynodes.MemoryNode, error) {
	var rows []memorynodes.MemoryNode
	err := db.NewSelect().Model(&rows).DistinctOn("id").Where("concept = ?", concept).
		OrderExpr(`id ASC, "createdAt" DESC`).Scan(ctx)
	return rows, err
}

// staged-data: MUST-NOT-GATE -- this is the latest authorization evidence used
// to validate an authority append. Hiding a staged restriction would let a write
// ignore that restriction or treat an existing authority record as absent.
func authorityRow(ctx context.Context, db bun.IDB, concept, id string) (memorynodes.MemoryNode, bool, error) {
	var rows []memorynodes.MemoryNode
	bare := BareShortId(id)
	err := db.NewSelect().Model(&rows).Where("concept = ?", concept).
		Where("id IN (?)", bun.In([]string{bare, concept + ":" + bare})).
		OrderExpr(`"createdAt" DESC`).Limit(1).Scan(ctx)
	if err != nil || len(rows) == 0 {
		return memorynodes.MemoryNode{}, false, err
	}
	return rows[0], true, nil
}

func activeAuthorityUser(payload map[string]any) bool {
	return boolFromAny(payload["active"]) && !boolFromAny(payload["deleted"])
}

func activePrimaryOwners(ctx context.Context, db bun.IDB) ([]string, error) {
	rows, err := authorityRows(ctx, db, conceptIdentityUser)
	if err != nil {
		return nil, err
	}
	var owners []string
	for _, row := range rows {
		p := accountRowPayload(row)
		if activeAuthorityUser(p) && stringFromAny(p["role"]) == "owner" {
			owners = append(owners, BareShortId(row.ID))
		}
	}
	return owners, nil
}

func (s *bunStore) insertAuthorityNode(ctx context.Context, node *memorynodes.MemoryNode) error {
	if db, ok := s.db.(*bun.DB); ok {
		bounded, cancel := context.WithTimeout(ctx, 15*time.Second)
		defer cancel()
		return db.RunInTx(bounded, nil, func(ctx context.Context, tx bun.Tx) error {
			return (&bunStore{db: tx, onInsert: s.onInsert}).insertAuthorityNode(ctx, node)
		})
	}
	if _, err := s.db.ExecContext(ctx, accountAuthorityLock); err != nil {
		return err
	}
	if err := validateAccountAuthorityAppend(ctx, s.db, node); err != nil {
		return err
	}
	return s.insertMemoryNodeRow(ctx, node)
}

func validateAccountAuthorityAppend(ctx context.Context, db bun.IDB, node *memorynodes.MemoryNode) error {
	var next map[string]any
	if err := json.Unmarshal(node.Payload, &next); err != nil {
		return err
	}
	prior, found, err := authorityRow(ctx, db, node.Concept, node.ID)
	if err != nil {
		return err
	}
	if found && !node.CreatedAt.After(prior.CreatedAt) {
		return errors.New("account_access_changed: read the current record before changing access")
	}
	before := accountRowPayload(prior)
	change, authorized := ctx.Value(accountAuthorityMutationKey{}).(accountAuthorityMutation)
	// Raw insert/update can bypass a named mutation's @serverOnly gate.
	// Group administration must reach its governed action even for operators;
	// trusted invitation/domain/role-test lifecycle writers retain their path.
	if (node.Concept == conceptIdentityGroup || node.Concept == conceptIdentityGroupMembership) && !authorized && !auth.OriginFromContext(ctx).IsInternal() {
		return errors.New("account_access_managed: change groups and membership through their management actions")
	}
	switch node.Concept {
	case conceptIdentityUser:
		// Role changes retire previously minted JWT authority, including an
		// owner's open streams. Refresh resolves the new role and epoch.
		if found && stringFromAny(before["role"]) != stringFromAny(next["role"]) {
			priorEpoch, _ := intWithOkFromAny(before["revocationEpoch"])
			nextEpoch, _ := intWithOkFromAny(next["revocationEpoch"])
			if nextEpoch <= priorEpoch {
				next["revocationEpoch"] = priorEpoch + 1
			}
			node.Payload, err = json.Marshal(next)
			if err != nil {
				return err
			}
		}
		isOwner := activeAuthorityUser(next) && stringFromAny(next["role"]) == "owner"
		wasOwner := found && activeAuthorityUser(before) && stringFromAny(before["role"]) == "owner"
		if isOwner && !(authorized && change.primaryOwner == BareShortId(node.ID)) {
			// Ordinary user writes cannot introduce an owner. Avoid scanning
			// the directory on login/profile updates and batched user imports.
			owners, err := activePrimaryOwners(ctx, db)
			if err != nil {
				return err
			}
			for _, owner := range owners {
				if owner != BareShortId(node.ID) {
					return errors.New("account_single_owner: transfer ownership instead of adding another owner")
				}
			}
		}
		if wasOwner && !isOwner && !(authorized && change.primaryOwner != "") {
			return errors.New("account_owner_required: transfer ownership before changing the owner's role or status")
		}
		if found && activeAuthorityUser(before) && !activeAuthorityUser(next) {
			accounts, err := authorityRows(ctx, db, "v1:accounts:account")
			if err != nil {
				return err
			}
			for _, account := range accounts {
				p := accountRowPayload(account)
				if stringFromAny(p["status"]) == "active" && sameRowAuthzOwner(stringFromAny(p["ownerUserId"]), BareShortId(node.ID)) {
					return errors.New("account_owner_required: transfer the person's active accounts before deactivating them")
				}
			}
		}
	case "v1:accounts:account":
		owner := BareShortId(stringFromAny(next["ownerUserId"]))
		oldOwner := BareShortId(stringFromAny(before["ownerUserId"]))
		if oldOwner != "" && owner != oldOwner && !authorized {
			return errors.New("account_owner_transfer_required: use the account ownership transfer")
		}
		if !authorized {
			for _, field := range []string{"allowedApps", "accessRevision"} {
				if !reflect.DeepEqual(next[field], before[field]) {
					return fmt.Errorf("account_access_managed: change %s through account access management", field)
				}
			}
		}
		// OPENING A DOOR BY DOMAIN IS ADDING PEOPLE (client approval, Task B4).
		// With joinOnDomain on, everybody who arrives with a verified address
		// on the domain joins the account's group (integrations/groups,
		// domainjoin.go), so turning it on, or pointing a door that stays open
		// at another domain, admits people as surely as adding them one by
		// one, and adding a client account's people is for its managers (D7,
		// D14). A primary person is refused it unless the role the account
		// gave them is Admin or above, here as account access management
		// refuses them a members change. Editing the name, contact and domain
		// with joining off stays open to primary staff outside the account
		// (D14). The domain is compared normalized, as resetAccountDomainOnChange
		// compares it. Through updateClientAccount a changed domain turns
		// joining off, so the domain half of this test is for a writer that
		// keeps the flag on while it changes the domain.
		//
		// Only a person whose stored role is primary staff is judged: the
		// cluster acting, the operator credential and the server's own actors
		// have no such row, and a client's own people write an account row
		// only through its governed actions (validateOrganizationOwnership),
		// whose edit of the domain needs a cluster rank they do not hold.
		// Internal origin does not lift it: the stamp says trusted Go wrote,
		// and the actor is still that person. An account that is not active
		// places nobody (clientAccountRoles counts active accounts only), so
		// there a primary person is refused whatever row they hold.
		// TestJoiningByDomainNeedsAManagerOfTheAccount.
		if found && BareShortId(node.ID) != "self" && boolFromAny(next["joinOnDomain"]) &&
			(!boolFromAny(before["joinOnDomain"]) || normalizeDomainValue(stringFromAny(next["domain"])) != normalizeDomainValue(stringFromAny(before["domain"]))) {
			if ac, _ := auth.AccessFromContext(ctx); actorIsAPerson(ac) && !auth.ActsForNoPerson(ctx, ac.UserId) {
				actor := BareShortId(ac.UserId)
				state, err := loadAccountAccess(ctx, db, BareShortId(node.ID))
				if err != nil && !errors.Is(err, errAccountUnavailable) {
					return err
				}
				operator, place := false, auth.AccountRole("")
				if err == nil {
					operator, place = state.operator(actor), state.inAccount(actor)
				} else {
					user, known, err := authorityRow(ctx, db, conceptIdentityUser, actor)
					if err != nil {
						return err
					}
					p := accountRowPayload(user)
					operator = known && activeAuthorityUser(p) && auth.IsClusterOperator(auth.Role(stringFromAny(p["role"])))
				}
				if operator && auth.AccountRoleRank(place) < auth.AccountRoleRank(auth.AccountAdmin) {
					return errors.New("account_domain_join_refused: a manager of this client account must turn on joining by domain")
				}
			}
		}
		// THE PRIMARY OWNER STANDS IN on the create of a client account that
		// primary staff below the owner make (account_stand_in.go). Here, under
		// the authority lock, so the decision reads the same self row the pass
		// naming the primary owner writes and cannot race it. Only with no
		// stored row: an update never moves an owner.
		//
		// Deliberately for EVERY writer, an authorized account-access write and
		// internal origin included: a client account whose owner is primary
		// staff below the owner must not exist, whoever wrote it, because its
		// Owner is the one who admits primary staff to it. A later importer
		// that means to name such an owner has to be decided as a rule here,
		// not slipped past it by the origin it writes under.
		if !found && owner != "" && stringFromAny(next["status"]) == "active" {
			stood, err := standInAccountOwner(ctx, db, node.ID, owner)
			if err != nil {
				return err
			}
			if stood != owner {
				if err := standInPayload(node, next, stood); err != nil {
					return err
				}
				owner = stood
			}
		}
		if owner == "" && stringFromAny(next["status"]) == "active" {
			// The self seed precedes the first ownership ceremony. Existing
			// unowned rows are repaired only from one unambiguous cluster owner.
			owners, err := activePrimaryOwners(ctx, db)
			if err != nil {
				return err
			}
			if len(owners) == 1 {
				next["ownerUserId"] = conceptIdentityUser + ":" + owners[0]
				owner = owners[0]
				node.Payload, err = json.Marshal(next)
				if err != nil {
					return err
				}
			}
			if owner == "" && (BareShortId(node.ID) != "self" || len(owners) > 0) {
				return errors.New("account_owner_required: name one active owner for this account")
			}
		}
		if owner != "" && stringFromAny(next["status"]) == "active" {
			user, exists, err := authorityRow(ctx, db, conceptIdentityUser, owner)
			if err != nil {
				return err
			}
			if !exists || !activeAuthorityUser(accountRowPayload(user)) {
				return errors.New("account_owner_required: choose an active person as the account owner")
			}
			if BareShortId(node.ID) == "self" && stringFromAny(accountRowPayload(user)["role"]) != "owner" {
				return errors.New("account_owner_required: the primary account belongs to the cluster owner")
			}
		}
	case conceptIdentityGroup:
		if !authorized && !reflect.DeepEqual(next["allowedApps"], before["allowedApps"]) {
			return errors.New("account_access_managed: use account access management to assign group apps")
		}
	case conceptIdentityGroupMembership:
		if found {
			for _, field := range []string{"groupId", "userId"} {
				if BareShortId(stringFromAny(next[field])) != BareShortId(stringFromAny(before[field])) {
					return errors.New("account_membership_immutable: remove the membership before adding a different person or group")
				}
			}
		}
		groupID := BareShortId(stringFromAny(next["groupId"]))
		if strings.HasPrefix(groupID, "acct-") {
			account, exists, err := authorityRow(ctx, db, "v1:accounts:account", strings.TrimPrefix(groupID, "acct-"))
			if err != nil {
				return err
			}
			if exists && stringFromAny(next["status"]) != "active" {
				p := accountRowPayload(account)
				if stringFromAny(p["status"]) == "active" && sameRowAuthzOwner(stringFromAny(p["ownerUserId"]), stringFromAny(next["userId"])) {
					return errors.New("account_owner_required: transfer ownership before removing the owner")
				}
			}
		}
		if role := auth.AccountRole(stringFromAny(next["organizationRole"])); role != "" && (!auth.ValidAccountRole(role) || role == auth.AccountOwner) {
			return errors.New("account_role_invalid: ownership is derived from the account's single owner")
		}
		if !authorized {
			for _, field := range []string{"organizationRole", "allowedApps"} {
				if !reflect.DeepEqual(next[field], before[field]) {
					return errors.New("account_access_managed: use account membership management to change roles or apps")
				}
			}
		}
		if err := holdMembershipApproval(node, next, before, authorized); err != nil {
			return err
		}
		if !authorized && stringFromAny(next["status"]) == "active" && stringFromAny(next["origin"]) == "invitation" {
			if err := refuseInvitationFromOutside(ctx, db, groupID, BareShortId(stringFromAny(next["addedBy"]))); err != nil {
				return err
			}
		}
	}
	return nil
}

// refuseInvitationFromOutside is the redemption half of who may invite into a
// client account (client approval, Task B12). An invitation into a client
// account's group is issued only by a manager of that account
// (component/identity/adminops, validateInvitationGroups), but one issued
// before that check, or by somebody the account has removed since, is still
// redeemable, and its acceptance (the groups integration's PlaceInvitedMember)
// writes the membership without the account access key. So when a primary
// person recorded as its issuer (addedBy) is not in the account at Admin or
// above as it stands now, under this lock, it places nobody. The account is
// the group's own, so a custom group tied to the account counts and the
// account the row names is not trusted.
//
// An issuer who is not primary staff is judged as before: the rule closes a
// way into a client account for primary staff and changes nothing for a
// client's own people. So are a row that records no issuer and an account
// that is not active or not there: such an account places nobody, and
// archiving one removes its groups' memberships (archiveAccountGroup). A
// refusal leaves whatever row is stored as it was: removing an issuer removes
// nobody their invitations already placed, as approval lasts until somebody
// removes the person.
//
// It loads the account's state, the read every account access change makes
// under this lock, once per accepted invitation into a client's group. The
// rule itself, over that state, is issuerMayPlace.
// Regression tests: client_boundary_invitation_db_test.go.
func refuseInvitationFromOutside(ctx context.Context, db bun.IDB, groupID, issuer string) error {
	if issuer == "" {
		return nil
	}
	group, found, err := authorityRow(ctx, db, conceptIdentityGroup, groupID)
	if err != nil || !found {
		return err
	}
	account := BareShortId(stringFromAny(accountRowPayload(group)["accountId"]))
	if account == "" || account == primaryAccountBareId() {
		return nil
	}
	state, err := loadAccountAccess(ctx, db, account)
	if errors.Is(err, errAccountUnavailable) {
		return nil
	}
	if err != nil {
		return err
	}
	if !issuerMayPlace(state, issuer) {
		return errors.New("account_invitation_refused: the person who sent this invitation is not a manager of this account")
	}
	return nil
}

// issuerMayPlace is the redemption rule refuseInvitationFromOutside states,
// over the state of the account an invitation places somebody in, loaded
// under accountAuthorityLock: false when the invitation's recorded issuer is
// primary staff whom the account does not hold at Admin or above (inAccount),
// true for everybody else, including an issuer who is not primary staff and an
// empty issuer.
//
// PRIMARY STAFF ARE KNOWN BY THEIR STORED ROLE, ACTIVE OR NOT (final fix wave
// FW-B item 4; review R2 minor 8). operator() needs an active person, so an
// issuer the account removed was refused while the same issuer, once also
// deactivated or deleted, was no longer "primary staff" and their pending
// invitations placed people again: the stronger removal gave the weaker check.
// An inactive person is in no account (inAccount), so such an issuer is judged
// as a removed one and places nobody
// (TestADeactivatedPrimaryStaffInviterPlacesNobody). An issuer who is not
// primary staff is judged as before, active or not.
//
// The primary account is not judged, as the store does not judge a group of
// no account or of the primary account: the rule closes a way into a CLIENT
// account. It is stated here for a caller that has the state already, because
// the store's own call returns before it for that account. Only primary staff
// on an authored role differ: the primary account maps that role below Admin
// (accountRoleForClusterRole), so without this their invitations into it
// would place nobody.
//
// Asked from two places. The store asks it of a lifecycle writer's invitation
// membership (refuseInvitationFromOutside). An accepted invitation that names
// a role in an account is placed by the engine itself, with
// accountAuthorityMutationKey, which the store reads as account access
// management having decided, so its writer asks it here
// (account_invitation_accept.go). Regression tests:
// client_boundary_invitation_db_test.go and
// account_invitation_accept_db_test.go (TestAnIssuerRemovedFromTheAccountPlacesNobody,
// TestThePrimaryAccountDoesNotJudgeTheInvitationsIssuer).
func issuerMayPlace(s *accountAccessState, issuer string) bool {
	if BareShortId(s.account.ID) == primaryAccountBareId() {
		return true
	}
	user, stored := s.users[BareShortId(issuer)]
	primaryStaff := stored && auth.IsClusterOperator(auth.Role(stringFromAny(accountRowPayload(user)["role"])))
	return !primaryStaff || auth.AccountRoleRank(s.inAccount(issuer)) >= auth.AccountRoleRank(auth.AccountAdmin)
}

// holdMembershipApproval keeps the evidence that places a primary person in a
// client account (clientApprovedBy and the counted origins, client approval
// design) in account access management's hands, whoever the writer is.
//
//  1. A membership that is not active never carries clientApprovedBy, for
//     every writer including the authorized one: the key is removed from the
//     payload stored. A removal by any path therefore ends the approval, and a
//     later re-activation has to be approved again.
//  2. A writer without accountAuthorityMutationKey (invitation, domain join,
//     role test, the group integration: internal-origin lifecycle writers) may
//     not change an active row's clientApprovedBy from the stored value, and
//     may store a counted origin only over a stored row that is active with
//     that same origin. Such a writer can carry a place forward unchanged but
//     can never create or revive one. The comparison is against the stored
//     value as rule 1 leaves it -- a stored row that is not active has none --
//     and a removal is not judged by it, because dropping the key on a removal
//     is rule 1's doing, not the writer's.
func holdMembershipApproval(node *memorynodes.MemoryNode, next, before map[string]any, authorized bool) error {
	nextActive := stringFromAny(next["status"]) == "active"
	if _, carries := next["clientApprovedBy"]; carries && !nextActive {
		delete(next, "clientApprovedBy")
		encoded, err := json.Marshal(next)
		if err != nil {
			return err
		}
		node.Payload = encoded
	}
	if authorized {
		return nil
	}
	beforeActive := stringFromAny(before["status"]) == "active"
	var stored any
	if beforeActive {
		stored = before["clientApprovedBy"]
	}
	refused := errors.New("account_access_managed: use account membership management to change who approved a membership")
	if nextActive && !reflect.DeepEqual(next["clientApprovedBy"], stored) {
		return refused
	}
	switch origin := stringFromAny(next["origin"]); origin {
	case membershipOriginTransfer, membershipOriginBoundary, membershipOriginCreator:
		if !beforeActive || stringFromAny(before["origin"]) != origin {
			return refused
		}
	}
	return nil
}
