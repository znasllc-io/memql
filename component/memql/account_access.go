package memql

// Account access is a transaction boundary, not an orchestration workflow.
// Every decision and append uses the same connection and lock as ordinary
// identity writes. A stale screen cannot overwrite a newer access decision.
import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/uptrace/bun"
	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/core/id"
)

const conceptAccount = "v1:accounts:account"

type accountAccessState struct {
	account                memorynodes.MemoryNode
	users, groups, members map[string]memorynodes.MemoryNode
	grants                 []memorynodes.MemoryNode
	invitations            map[string]memorynodes.MemoryNode
}

// errAccountUnavailable is loadAccountAccess's answer for an account that is
// missing or not active. A sentinel so a caller decides with errors.Is rather
// than by the text (the client boundary pass waits when the primary account's
// row is not there yet, and fails on any other error).
var errAccountUnavailable = errors.New("account_unavailable: this account is not active")

// Only the reduced, authorized roster is returned by accountAccessBuiltin.
func loadAccountAccess(ctx context.Context, db bun.IDB, accountID string) (*accountAccessState, error) {
	account, found, err := authorityRow(ctx, db, conceptAccount, accountID)
	if err != nil {
		return nil, err
	}
	if !found || stringFromAny(accountRowPayload(account)["status"]) != "active" {
		return nil, errAccountUnavailable
	}
	s := &accountAccessState{account: account, users: map[string]memorynodes.MemoryNode{}, groups: map[string]memorynodes.MemoryNode{}, members: map[string]memorynodes.MemoryNode{}, invitations: map[string]memorynodes.MemoryNode{}}
	for _, entry := range []struct {
		concept string
		into    map[string]memorynodes.MemoryNode
	}{
		{conceptIdentityUser, s.users}, {conceptIdentityGroup, s.groups}, {conceptIdentityGroupMembership, s.members}, {"v1:identity:invitation", s.invitations},
	} {
		rows, err := authorityRows(ctx, db, entry.concept)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			entry.into[BareShortId(row.ID)] = row
		}
	}
	s.grants, err = authorityRows(ctx, db, "v1:rbac:grant")
	return s, err
}

func (s *accountAccessState) owner() string {
	owner := BareShortId(stringFromAny(accountRowPayload(s.account)["ownerUserId"]))
	if owner != "" || BareShortId(s.account.ID) != "self" {
		return owner
	}
	// Pre-hierarchy self rows had no owner attribution. Resolve only one
	// unambiguous active owner; never guess from an email/contact/name.
	for uid, user := range s.users {
		p := accountRowPayload(user)
		if activeAuthorityUser(p) && stringFromAny(p["role"]) == "owner" {
			if owner != "" {
				return ""
			}
			owner = uid
		}
	}
	return owner
}

func (s *accountAccessState) member(userID string) (memorynodes.MemoryNode, bool) {
	userID = BareShortId(userID)
	group := accountRowPayload(s.groups["acct-"+BareShortId(s.account.ID)])
	if group["status"] != "active" || group["kind"] != "account" || BareShortId(stringFromAny(group["accountId"])) != BareShortId(s.account.ID) {
		return memorynodes.MemoryNode{}, false
	}
	for _, row := range s.members {
		p := accountRowPayload(row)
		if BareShortId(stringFromAny(p["groupId"])) == "acct-"+BareShortId(s.account.ID) && BareShortId(stringFromAny(p["userId"])) == userID && p["status"] == "active" {
			return row, true
		}
	}
	return memorynodes.MemoryNode{}, false
}

func accountRoleForClusterRole(role string) auth.AccountRole {
	switch role {
	case "owner":
		return auth.AccountOwner
	case "developer":
		return auth.AccountDeveloper
	case "admin":
		return auth.AccountAdmin
	case "user", "writer", "member":
		return auth.AccountMember
	default:
		return auth.AccountViewer
	}
}

// role is the role this account gives a person, "" for none: the one answer
// every decision about the account's people asks (the gate, the roster, the
// members rule, the app decisions).
//
// ON A CLIENT ACCOUNT IT IS inAccount, the role the account itself gave (client
// approval design, step 1, "Being in a client account"; Task B4). It used to be
// rowRole, which counts any active membership of the account's group whoever
// wrote it; for a primary person that made a row written from outside the
// account a role inside it, which is exactly what the account never consented
// to. For a client's own person the two answer alike
// (TestAnOrdinaryMembersRoleIsUnchanged).
//
// On the primary account cluster roles keep their meaning, and the answer is
// rowRole, unchanged.
func (s *accountAccessState) role(userID string) auth.AccountRole {
	if BareShortId(s.account.ID) != "self" {
		return s.inAccount(userID)
	}
	return s.rowRole(userID)
}

// rowRole is what the account's rows say about a person without asking who
// wrote them: the Owner by the account's owner reference, on the primary
// account an operator's cluster role, and otherwise the role of any active
// membership of the account's own group. It is role() as it stood before
// client approval. It answers for the primary account only: role() there, and
// the primary account's own transfer, which client approval leaves as it was.
// A client account's new owner is chosen by inAccount (ownerChangeRefusal).
func (s *accountAccessState) rowRole(userID string) auth.AccountRole {
	userID = BareShortId(userID)
	user, exists := s.users[userID]
	if !exists || !activeAuthorityUser(accountRowPayload(user)) {
		return ""
	}
	if userID == s.owner() {
		return auth.AccountOwner
	}
	if BareShortId(s.account.ID) == "self" {
		// Primary roles keep their existing cluster meaning. Client roles
		// never change identity:user.role or acquire cluster capabilities.
		if role := stringFromAny(accountRowPayload(user)["role"]); auth.IsClusterOperator(auth.Role(role)) {
			return accountRoleForClusterRole(role)
		}
	}
	if row, ok := s.member(userID); ok {
		role := auth.AccountRole(stringFromAny(accountRowPayload(row)["organizationRole"]))
		if auth.ValidAccountRole(role) && role != auth.AccountOwner {
			return role
		}
		if BareShortId(s.account.ID) == "self" {
			return accountRoleForClusterRole(stringFromAny(accountRowPayload(user)["role"]))
		}
		return auth.AccountViewer
	}
	return ""
}

func (s *accountAccessState) clusterOwner(userID string) bool {
	u, ok := s.users[BareShortId(userID)]
	p := accountRowPayload(u)
	return ok && activeAuthorityUser(p) && p["role"] == "owner"
}

// staff is cluster developer rank and above, cluster-wide (not a role scoped to
// one account). It was the standing staff rule (groups-and-grants design, D6),
// under which such a person stood in every account-kind group without a
// membership row. Client approval ended that: nobody manages a client
// account's people from outside it (Task B4). What staff still decides is
// what D14 keeps: setting a client account's app list (assignsApps), bringing
// a person who is not cluster staff into a client account they manage from
// inside it (placesNewMembers), and the peer rule on the primary account.
func (s *accountAccessState) staff(userID string) bool {
	u, ok := s.users[BareShortId(userID)]
	p := accountRowPayload(u)
	role := auth.Role(stringFromAny(p["role"]))
	// The zero-rank guard mirrors IsClusterOperator: a catalog without an active
	// developer role must not make every unranked person staff (0 >= 0).
	return ok && activeAuthorityUser(p) && auth.RoleAccountScope(role) == "" && auth.RoleRank(auth.RoleDeveloper) > 0 && auth.RoleRank(role) >= auth.RoleRank(auth.RoleDeveloper)
}

// operator is "primary staff": an active person whose STORED role is unscoped
// and at admin rank or above (auth.IsClusterOperator). It is wider than
// staff(), which starts at developer. The cluster acting for itself is never
// a row here, so it is never an operator.
func (s *accountAccessState) operator(userID string) bool {
	u, ok := s.users[BareShortId(userID)]
	p := accountRowPayload(u)
	return ok && activeAuthorityUser(p) && auth.IsClusterOperator(auth.Role(stringFromAny(p["role"])))
}

// inAccount is the one answer to "is this person in this account", with the
// role the account gave them, "" for not in it (client approval design,
// "Being in a client account"). clientAccountRoles answers the same from rows
// per request, and TestTheResolverAgreesWithTheAccountState holds the two
// together. On a client account it IS role() (Task B4). It differs from
// rowRole() for a primary person only: a membership row in a client account
// places them only when the account itself gave it (membershipPlaces),
// because a row written by the cluster owner or a standing staff role from
// outside records authority over the account, not the account's consent. On
// the primary account cluster roles keep their meaning, so the answer is
// role(), which there is rowRole().
//
// The place itself is decided by accountOwnGroup and membershipPlace
// (client_accounts.go), the two tests the resolver uses, so the answers
// cannot drift: the account's own group must stand, and of the rows that
// name this person in it, in either spelling of an id, the newest decides.
func (s *accountAccessState) inAccount(userID string) auth.AccountRole {
	userID = BareShortId(userID)
	user, exists := s.users[userID]
	if !exists || !activeAuthorityUser(accountRowPayload(user)) {
		return ""
	}
	if userID == s.owner() {
		return auth.AccountOwner
	}
	accountID := BareShortId(s.account.ID)
	if accountID == "self" {
		return s.role(userID)
	}
	if !accountOwnGroup(accountRowPayload(s.groups["acct-"+accountID]), accountID) {
		return ""
	}
	return membershipPlace(s.members, "acct-"+accountID, userID, s.operator(userID))
}

// placesNewMembers: who may put somebody not yet in this account into it.
//
// On the primary account, the cluster owner alone: there a membership change
// rewrites the person's cluster role, and that stays the owner's.
//
// On a client account, only one of its own managers (Admin and above by the
// role the account gave them, inAccount): adding a client account's people is
// the account's decision (design D7, D14), so being the cluster owner or
// cluster staff gives nobody a way in from outside (Task B4). Such a manager
// places primary staff (D7, D8): without this a client's owner had no way to
// admit a primary person, and admission is what puts one in the account. A
// manager who is also the cluster owner or cluster staff still brings in a
// person from outside the cluster's staff, as they could before, but only from
// inside the account; a client's own manager does not, because a person from
// outside the cluster's staff arrives through an invitation. A fellow primary
// developer is placed like any primary person, at a role below the actor's
// (MayManageAccountMember), where the standing staff rule used to refuse it.
func (s *accountAccessState) placesNewMembers(actor, target string) bool {
	if BareShortId(s.account.ID) == "self" {
		return s.clusterOwner(actor)
	}
	if auth.AccountRoleRank(s.inAccount(actor)) < auth.AccountRoleRank(auth.AccountAdmin) {
		return false
	}
	return s.operator(target) || s.clusterOwner(actor) || s.staff(actor)
}

// assignsApps: a client account's app list (its ceiling) is cluster staff's
// to set -- the cluster owner's and, under D6, a cluster developer's. The
// primary account has no list; a client's own managers only distribute it.
func (s *accountAccessState) assignsApps(userID string) bool {
	return BareShortId(s.account.ID) != "self" && s.staff(userID)
}

// manager is the role a person manages this account's people with: on a client
// account the role the account gave them and nothing more (role, which there
// is inAccount), so a primary rank adds nothing inside a client account (client
// approval design, "How much and how long"; Task B4). The two standing arms are
// gone: the cluster owner no longer manages every client account as its Owner,
// nor cluster staff as its Developer. On the primary account the cluster owner
// is its Owner, as before.
func (s *accountAccessState) manager(userID string) auth.AccountRole {
	if BareShortId(s.account.ID) == "self" && s.clusterOwner(userID) {
		return auth.AccountOwner
	}
	return s.role(userID)
}

func accessStrings(value any) []string {
	out := []string{}
	switch list := value.(type) {
	case []string:
		out = append(out, list...)
	case []any:
		for _, v := range list {
			if s, ok := v.(string); ok {
				out = append(out, s)
			}
		}
	}
	return out
}

func accessAppMatches(apps []string, resource string) bool {
	for _, app := range apps {
		if resource == app || strings.HasPrefix(resource, app+"/") {
			return true
		}
	}
	return false
}

func normalizeAccessApps(value any) ([]string, error) {
	apps := accessStrings(value)
	if len(apps) > 100 {
		return nil, errors.New("account_apps_invalid: select at most 100 apps")
	}
	set := map[string]bool{}
	for _, app := range apps {
		if !strings.HasPrefix(app, "app:") || strings.ContainsAny(app, "* \t\r\n") || len(app) < 5 {
			return nil, errors.New("account_apps_invalid: name an app explicitly")
		}
		for _, barred := range []string{"app:cluster", "app:concepts", "app:logs", "app:setup", "app:fleet", "app:settings"} {
			if app == barred || strings.HasPrefix(app, barred+"/") {
				return nil, errors.New("account_apps_invalid: cluster administration cannot be delegated to a client")
			}
		}
		set[app] = true
	}
	apps = apps[:0]
	for app := range set {
		apps = append(apps, app)
	}
	sort.Strings(apps)
	return apps, nil
}

func (s *accountAccessState) ceiling() []string {
	p := accountRowPayload(s.account)
	if apps, present := p["allowedApps"]; present {
		return accessStrings(apps)
	}
	// Existing accounts retain only their explicit canonical-group grants
	// until the primary owner configures a ceiling. Absence grants nothing.
	apps := []string{}
	for _, row := range s.grants {
		p := accountRowPayload(row)
		if p["subjectKind"] == "group" && BareShortId(stringFromAny(p["subjectId"])) == "acct-"+BareShortId(s.account.ID) && p["effect"] == "allow" && boolFromAny(p["active"]) {
			resource := stringFromAny(p["resourceType"])
			if strings.HasPrefix(resource, "app:") {
				apps = append(apps, resource)
			}
		}
	}
	return apps
}

func (s *accountAccessState) assignedApps(userID string) ([]string, bool) {
	if auth.AccountRoleRank(s.role(userID)) >= auth.AccountRoleRank(auth.AccountAdmin) {
		return s.ceiling(), true
	}
	member, found := s.member(userID)
	if !found {
		return nil, false
	}
	p := accountRowPayload(member)
	apps, explicit := p["allowedApps"]
	out := accessStrings(apps)
	for _, row := range s.members {
		m := accountRowPayload(row)
		if m["status"] != "active" || BareShortId(stringFromAny(m["userId"])) != BareShortId(userID) {
			continue
		}
		group := accountRowPayload(s.groups[BareShortId(stringFromAny(m["groupId"]))])
		if group["status"] == "active" && BareShortId(stringFromAny(group["accountId"])) == BareShortId(s.account.ID) {
			if list, present := group["allowedApps"]; present {
				out = append(out, accessStrings(list)...)
				explicit = true
			}
		}
	}
	return out, explicit
}

// The builtin returns a scoped roster, never raw identity/security records.
func (e *MemQLEngine) accountAccessBuiltin(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	return e.accountAccessOperation(ctx, args, false)
}
func (e *MemQLEngine) accountAccessUpdateBuiltin(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	return e.accountAccessOperation(ctx, args, true)
}

func (e *MemQLEngine) accountAccessOperation(ctx context.Context, args map[string]any, write bool) ([]memorynodes.MemoryNode, error) {
	ac, ok := auth.AccessFromContext(ctx)
	if !ok || ac == nil || ac.Synthetic || ac.Unranked || ac.UserId == "" {
		return nil, errors.New("account_access_refused: sign in as an account manager")
	}
	if e == nil || e.database() == nil {
		return nil, errors.New("account_access_unavailable")
	}
	accountID := BareShortId(strings.TrimSpace(stringFromAny(args["accountId"])))
	if accountID == "" {
		return nil, errors.New("account_required")
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	var answer map[string]any
	var written []memorynodes.Node
	err := e.database().RunInTx(ctx, nil, func(ctx context.Context, tx bun.Tx) error {
		if _, err := tx.ExecContext(ctx, accountAuthorityLock); err != nil {
			return err
		}
		s, err := loadAccountAccess(ctx, tx, accountID)
		if err != nil {
			return err
		}
		actor := BareShortId(ac.UserId)
		if !activeAuthorityUser(accountRowPayload(s.users[actor])) {
			return errors.New("account_access_refused: this person is not active")
		}
		// The primary owner, from the rows this transaction holds (step 2,
		// account_owner_change.go): the one person outside a client account
		// who sees its people and replaces its owner. Never the role on the
		// context, which a second owner-role person carries too.
		primary, err := primaryOwnerInTx(ctx, tx, s)
		if err != nil {
			return err
		}
		// WHO MAY DO WHAT HERE (client approval design, step 1, "Administering
		// a client account from outside it", D14; Task B4). An account's
		// managers (Admin and above by the role the account gave them) do
		// everything; anybody may leave a group they are in. On the primary
		// account that is all. A client account also answers primary staff who
		// are not its managers, for the powers D14 keeps outside it and
		// nothing else: the primary owner sees its people and replaces its
		// owner (step 2, D10; who may become the owner is
		// ownerChangeRefusal's), and a cluster developer reads and sets its app
		// list (decision 6). Every other change (its people, groups, apps
		// given to people, invitations) is its managers'. The roster below
		// gives each of the kept readers only what their power needs
		// (seesPeople).
		role := s.manager(actor)
		op := stringFromAny(args["operation"])
		leaving := write && op == "leave"
		manages := auth.AccountRoleRank(role) >= auth.AccountRoleRank(auth.AccountAdmin)
		switch {
		case leaving, manages:
		case accountID == "self":
			return errors.New("account_access_refused: this account requires an owner, developer or admin")
		case !write && (actor == primary || s.assignsApps(actor)):
			// Seeing its people (the primary owner, who may replace its
			// owner); reading its app list. Every owner-role person is staff
			// and so reads the app list anyway; what each reader sees is the
			// roster's to decide (seesPeople), and only the primary owner
			// sees the people from outside.
		case write && op == "apps" && s.assignsApps(actor):
			// Decision 6: the app list is primary staff's to set.
		case write && op == "transfer" && actor == primary:
			// D10: the primary owner replaces a client account's owner at any
			// time, from outside it.
		case role != "":
			// In the account, below Admin: the refusal it had before.
			return errors.New("account_access_refused: this account requires an owner, developer or admin")
		default:
			return errors.New("account_access_refused: this client account has not added you; its owner or one of its managers can")
		}
		if write {
			if _, present := args["revision"]; !leaving && (!present || stringFromAny(args["revision"]) != stringFromAny(accountRowPayload(s.account)["accessRevision"])) {
				return errors.New("account_access_changed: refresh before saving this change")
			}
			written, err = e.changeAccountAccess(ctx, tx, s, primary, actor, role, args)
			if err != nil {
				return err
			}
		}
		answer = s.roster(actor, primary)
		if leaving {
			answer = map[string]any{"accountId": accountID, "left": true}
		}
		for _, node := range written {
			if node.Concept == conceptIdentityGroup {
				answer["groupId"] = BareShortId(node.ID)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	e.announceAccountAccessWrites(ctx, ac.UserId, written)
	encoded, err := json.Marshal(answer)
	if err != nil {
		return nil, err
	}
	return []memorynodes.MemoryNode{{ID: "account-access:" + accountID, Concept: "account:access", Type: memorynodes.NodeTypeObject, CreatedAt: time.Now().UTC(), Payload: encoded}}, nil
}

// roster is the reduced answer accountAccess returns, for the actor the gate
// let through.
//
// WHAT EACH READER SEES (Task B4). The account's managers see everything. A
// reader the gate admits for a kept power only (D14) sees what that power
// needs: the primary owner (primary, primaryOwnerInTx) sees its people, groups
// and invitations, which replacing its owner needs; a cluster developer
// outside it sees its app list and no person. The lists are then present and
// empty, never absent, because the screen's parser requires people to be an
// array.
//
// actorRole is the role the account gave the actor, "" for somebody outside
// it, and five flags say where the actor stands and what the engine accepts
// from them, so the screen offers exactly those controls: inAccount,
// canManageMembers (Admin and above), seesPeople, canTransfer and
// canReplaceOwner. On a client account canTransfer is the account's owner or
// the primary owner, the two ownerChangeRefusal accepts, and canReplaceOwner
// the primary owner alone (D10). On the primary account canTransfer keeps its
// own transfer's rule (its owner, or a cluster owner) and nobody replaces its
// owner.
//
// INVITATIONS NAMING A ROLE IN THE ACCOUNT (client approval design, steps 2
// and 4; Task C3). Each invitation listed carries accountRole, "" for one that
// names none, and ownerInvitationPending says whether a pending owner
// invitation is among them: the identity node refuses a second one
// (component/identity/adminops, account_role_invitation.go) and the People tab
// offers none (Task C5). Both are false and empty for a reader who sees no
// people, who has no use for them. accountName is the account's own name, which
// an invitation's email repeats, read here so it comes from the rows the
// inviter's authority was read from.
//
// A person listed who is primary staff carries primaryStaff and, on a client
// account, how they came to be in it (placedBy), which the three counted
// origins Push A added tell apart. The candidates of a client account's
// manager include primary staff, so a candidate who is primary staff says so
// too. The people list is built from role(), which on a client account is
// inAccount: a primary person whose membership row does not count is not one
// of the account's people, and is offered as a candidate instead.
func (s *accountAccessState) roster(actor, primary string) map[string]any {
	role := s.manager(actor)
	manages := auth.AccountRoleRank(role) >= auth.AccountRoleRank(auth.AccountAdmin)
	client := BareShortId(s.account.ID) != "self"
	replacesOwner := client && actor == primary
	seesPeople := manages || replacesOwner
	canTransfer := actor == s.owner() || s.clusterOwner(actor)
	if client {
		canTransfer = actor == s.owner() || replacesOwner
	}
	invitations := []map[string]any{}
	groups := []map[string]any{}
	people := []map[string]any{}
	candidates := []map[string]any{}
	ownerInvitationPending := false
	if seesPeople {
		for iid, row := range s.invitations {
			if s.invitationBelongs(row) {
				p := accountRowPayload(row)
				// accountRole is the role the invitee takes here on
				// acceptance, "" for an invitation that names none (client
				// approval design, steps 2 and 4). An owner one is how the
				// account's managers see who is invited to replace its owner,
				// and what keeps the primary owner to one at a time
				// (ownerInvitationPending below).
				accountRole := stringFromAny(p["accountRole"])
				if accountRole == string(auth.AccountOwner) {
					ownerInvitationPending = true
				}
				invitations = append(invitations, map[string]any{"id": iid, "email": p["inviteeEmail"], "expiresAt": p["expiresAt"], "groupIds": p["groupIds"], "accountRole": accountRole})
			}
		}
		for gid, row := range s.groups {
			p := accountRowPayload(row)
			if p["status"] == "active" && BareShortId(stringFromAny(p["accountId"])) == BareShortId(s.account.ID) {
				ids := []string{}
				for _, m := range s.members {
					mp := accountRowPayload(m)
					if mp["status"] == "active" && BareShortId(stringFromAny(mp["groupId"])) == gid {
						ids = append(ids, BareShortId(stringFromAny(mp["userId"])))
					}
				}
				groups = append(groups, map[string]any{"id": gid, "name": p["name"], "kind": p["kind"], "apps": accessStrings(p["allowedApps"]), "userIds": ids})
			}
		}
		for uid, row := range s.users {
			p := accountRowPayload(row)
			if !activeAuthorityUser(p) {
				continue
			}
			personRole := s.role(uid)
			person := map[string]any{"id": uid, "name": p["displayName"], "email": p["primaryEmail"], "role": personRole}
			if s.operator(uid) {
				person["primaryStaff"] = true
			}
			if personRole != "" {
				apps, _ := s.assignedApps(uid)
				person["apps"] = apps
				if client && s.operator(uid) {
					placedBy, approver := s.placedBy(uid)
					person["placedBy"] = placedBy
					if placedBy == "added" {
						person["placedByName"] = s.displayName(approver)
					}
				}
				people = append(people, person)
			} else if s.placesNewMembers(actor, uid) {
				candidates = append(candidates, person)
			}
		}
	}
	sort.Slice(invitations, func(i, j int) bool { return fmt.Sprint(invitations[i]["email"]) < fmt.Sprint(invitations[j]["email"]) })
	sort.Slice(people, func(i, j int) bool {
		return fmt.Sprint(people[i]["name"], people[i]["id"]) < fmt.Sprint(people[j]["name"], people[j]["id"])
	})
	sort.Slice(candidates, func(i, j int) bool {
		return fmt.Sprint(candidates[i]["name"], candidates[i]["id"]) < fmt.Sprint(candidates[j]["name"], candidates[j]["id"])
	})
	sort.Slice(groups, func(i, j int) bool {
		return fmt.Sprint(groups[i]["name"], groups[i]["id"]) < fmt.Sprint(groups[j]["name"], groups[j]["id"])
	})
	return map[string]any{
		"accountId": BareShortId(s.account.ID), "accountName": stringFromAny(accountRowPayload(s.account)["name"]), "ownerUserId": s.owner(), "primary": !client,
		"actorRole": role, "inAccount": role != "", "canManageMembers": manages, "seesPeople": seesPeople,
		"canTransfer": canTransfer, "canReplaceOwner": replacesOwner, "clusterOwner": s.clusterOwner(actor), "assignsApps": s.assignsApps(actor),
		"revision": stringFromAny(accountRowPayload(s.account)["accessRevision"]), "apps": s.ceiling(),
		"people": people, "candidates": candidates, "groups": groups, "invitations": invitations,
		"ownerInvitationPending": ownerInvitationPending,
	}
}

// placedBy says how a primary person in a client account came to be in it:
// "owner" for its owner, the counted origin of the membership row that places
// them ("transfer", "creator" or "boundary", membershipPlaces), and otherwise
// "added", with the person whose approval placed them. It reads the row
// inAccount decided by (newestMembership), so the roster cannot name a place
// other than the one that counts.
func (s *accountAccessState) placedBy(userID string) (origin, approver string) {
	userID = BareShortId(userID)
	if userID == s.owner() {
		return "owner", ""
	}
	place := newestMembership(s.members, "acct-"+BareShortId(s.account.ID), userID)
	switch origin := stringFromAny(place["origin"]); origin {
	case membershipOriginTransfer, membershipOriginCreator, membershipOriginBoundary:
		return origin, ""
	}
	return "added", BareShortId(stringFromAny(place["clientApprovedBy"]))
}

// displayName is a person's display name for the roster, falling back to
// their id when the row names none, so a placement is never shown as made by
// nobody.
func (s *accountAccessState) displayName(userID string) string {
	userID = BareShortId(userID)
	if name := strings.TrimSpace(stringFromAny(accountRowPayload(s.users[userID])["displayName"])); name != "" {
		return name
	}
	return userID
}

// Only active Viewer invitations wholly confined to this account can be
// delegated. The roster never returns token hashes or unrelated invitations.
//
// "Viewer" is the CLUSTER role the invitation lands its invitee with, not the
// role in the account, so an invitation naming any account role passes as long
// as it is a viewer of the cluster in this account's groups alone. An owner
// invitation always is (adminops issues it as a viewer in the account's own
// group and no other), so it is listed and counts as pending; an invitation
// whose cluster role is scoped to the account is not, as before.
func (s *accountAccessState) invitationBelongs(row memorynodes.MemoryNode) bool {
	p := accountRowPayload(row)
	if !boolFromAny(p["active"]) || p["kind"] != "user" || p["status"] != "pending" {
		return false
	}
	if role := stringFromAny(p["inviteeRole"]); role != "viewer" && role != "reader" {
		return false
	}
	if expiry, err := time.Parse(time.RFC3339Nano, stringFromAny(p["expiresAt"])); err != nil || !expiry.After(time.Now()) {
		return false
	}
	groups := accessStrings(p["groupIds"])
	if len(groups) == 0 {
		return false
	}
	for _, gid := range groups {
		g := accountRowPayload(s.groups[BareShortId(gid)])
		if BareShortId(stringFromAny(g["accountId"])) != BareShortId(s.account.ID) {
			return false
		}
	}
	return true
}

func (e *MemQLEngine) changeAccountAccess(ctx context.Context, tx bun.Tx, s *accountAccessState, primary, actor string, role auth.AccountRole, args map[string]any) ([]memorynodes.Node, error) {
	op := stringFromAny(args["operation"])
	accountID := BareShortId(s.account.ID)
	change := accountAuthorityMutation{}
	if op == "transfer" && accountID == "self" {
		change.primaryOwner = BareShortId(stringFromAny(args["userId"]))
	}
	ctx, w := e.newAccountAccessWriter(ctx, tx, s, actor, change, "accountAccessUpdate")
	account := accountRowPayload(s.account)
	// Repair legacy attribution on the first authorized access change.
	if s.owner() == "" {
		return nil, errors.New("account_owner_required: this account has no unambiguous owner")
	}
	account["ownerUserId"] = conceptIdentityUser + ":" + s.owner()
	switch op {
	case "revokeInvitation":
		iid := BareShortId(stringFromAny(args["invitationId"]))
		row, exists := s.invitations[iid]
		if !exists || !s.invitationBelongs(row) {
			return nil, errors.New("account_invitation_refused")
		}
		p := accountRowPayload(row)
		// AN OWNER INVITATION IS THE PRIMARY OWNER'S TO WITHDRAW (client
		// approval design, step 2; default 6 of its plan). It is his
		// replacement of the account's owner, which D10 lets him make at any
		// time, so the account's own managers, who withdraw its other
		// invitations here, must not be able to block it; nor may a second
		// owner-role person the account made one of its managers. From outside
		// the account the gate above refuses him this operation, and he
		// withdraws it through identity admin (component/identity/adminops,
		// RevokeUserInvitation), which asks the same rule.
		// TestOnlyThePrimaryOwnerWithdrawsAnOwnerInvitationFromTheRoster.
		if stringFromAny(p["accountRole"]) == string(auth.AccountOwner) && actor != primary {
			return nil, errors.New("account_invitation_refused: only the cluster's owner can withdraw an owner invitation")
		}
		p["active"], p["status"], p["respondedAt"] = false, "dismissed", time.Now().UTC().Format(time.RFC3339Nano)
		if err := w.appendRow(ctx, "v1:identity:invitation", iid, p); err != nil {
			return nil, err
		}
	case "leave":
		groupID := BareShortId(stringFromAny(args["groupId"]))
		g := accountRowPayload(s.groups[groupID])
		if g["status"] != "active" || BareShortId(stringFromAny(g["accountId"])) != accountID {
			return nil, errors.New("account_group_refused")
		}
		if groupID == "acct-"+accountID && s.owner() == actor {
			return nil, errors.New("account_owner_required: transfer ownership before leaving the account")
		}
		member := accountRowPayload(s.members[groupID+"-"+actor])
		if member["status"] != "active" || !sameRowAuthzOwner(stringFromAny(member["userId"]), actor) {
			return nil, errors.New("account_membership_required: this person does not belong to the group")
		}
		for _, row := range s.members {
			p := accountRowPayload(row)
			gid := BareShortId(stringFromAny(p["groupId"]))
			group := accountRowPayload(s.groups[gid])
			if p["status"] == "active" && sameRowAuthzOwner(stringFromAny(p["userId"]), actor) && (gid == groupID || (groupID == "acct-"+accountID && BareShortId(stringFromAny(group["accountId"])) == accountID)) {
				if err := w.writeMember(ctx, gid, actor, "", true, nil, "added"); err != nil {
					return nil, err
				}
			}
		}
	case "createGroup":
		name := strings.TrimSpace(stringFromAny(args["name"]))
		if name == "" {
			return nil, errors.New("account_group_name_required")
		}
		groupID := id.NewShortId()
		if err := w.appendRow(ctx, conceptIdentityGroup, groupID, map[string]any{"ownerUserId": "", "accountId": conceptAccount + ":" + accountID, "name": name, "description": stringFromAny(args["description"]), "kind": "custom", "status": "active"}); err != nil {
			return nil, err
		}
	case "updateGroup", "archiveGroup":
		groupID := BareShortId(stringFromAny(args["groupId"]))
		g := accountRowPayload(s.groups[groupID])
		if g["status"] != "active" || g["kind"] != "custom" || BareShortId(stringFromAny(g["accountId"])) != accountID {
			return nil, errors.New("account_group_refused")
		}
		if op == "archiveGroup" {
			g["status"] = "archived"
			for _, row := range s.members {
				p := accountRowPayload(row)
				if p["status"] == "active" && BareShortId(stringFromAny(p["groupId"])) == groupID {
					if err := w.writeMember(ctx, groupID, BareShortId(stringFromAny(p["userId"])), "", true, nil, "added"); err != nil {
						return nil, err
					}
				}
			}
		} else {
			if name, present := args["name"]; present && strings.TrimSpace(stringFromAny(name)) != "" {
				g["name"] = strings.TrimSpace(stringFromAny(name))
			}
			if desc, present := args["description"]; present {
				g["description"] = stringFromAny(desc)
			}
		}
		if err := w.appendRow(ctx, conceptIdentityGroup, groupID, g); err != nil {
			return nil, err
		}
	case "apps":
		if !s.assignsApps(actor) {
			return nil, errors.New("account_apps_refused: only the primary owner or a primary developer assigns client apps")
		}
		apps, err := normalizeAccessApps(args["apps"])
		if err != nil {
			return nil, err
		}
		account["allowedApps"] = apps
	case "transfer":
		target := BareShortId(stringFromAny(args["userId"]))
		if accountID != "self" {
			// A CLIENT ACCOUNT'S OWNER (client approval design, step 2):
			// handed on by its owner or replaced by the primary owner, to a
			// person ownerChangeRefusal accepts (applyOwnerChange asks it), in
			// one change that is recorded and announced
			// (account_owner_change.go).
			if err := e.applyOwnerChange(ctx, tx, w, s, primary, ownerChange{accountID: accountID, previous: s.owner(), next: target, by: actor}); err != nil {
				return nil, err
			}
			// applyOwnerChange appended the account's row, with the owner
			// moved and the revision advanced, so it is not appended again.
			return w.written, nil
		}
		// THE PRIMARY ACCOUNT'S OWNER, the cluster's own owner moving, which
		// client approval leaves as it was: its owner's or a cluster owner's
		// to make, to anybody rowRole places, rewriting both cluster roles.
		// It writes no account notice: the notices protect a client from a
		// change made over its head (D10), and here the cluster's own owner
		// hands the cluster on.
		if actor != s.owner() && !s.clusterOwner(actor) {
			return nil, errors.New("account_transfer_refused: only an owner can transfer ownership")
		}
		if target == s.owner() || s.rowRole(target) == "" {
			return nil, errors.New("account_transfer_refused: choose an active member of this account")
		}
		oldOwner := s.owner()
		if accountID == "self" {
			for uid, newRole := range map[string]string{oldOwner: "developer", target: "owner"} {
				p := accountRowPayload(s.users[uid])
				p["role"] = newRole
				if err := w.appendRow(ctx, conceptIdentityUser, uid, p); err != nil {
					return nil, err
				}
			}
		}
		if err := w.writeMember(ctx, "acct-"+accountID, oldOwner, auth.AccountDeveloper, false, nil, membershipOriginTransfer); err != nil {
			return nil, err
		}
		if err := w.writeMember(ctx, "acct-"+accountID, target, auth.AccountDeveloper, false, nil, "added"); err != nil {
			return nil, err
		}
		account["ownerUserId"] = conceptIdentityUser + ":" + target
	case "members", "groupMembers":
		users := accessStrings(args["userIds"])
		if len(users) == 0 || len(users) > 100 {
			return nil, errors.New("account_members_invalid: select between 1 and 100 people")
		}
		next := auth.AccountRole(stringFromAny(args["role"]))
		if next == "" {
			next = auth.AccountViewer
		}
		remove := boolFromAny(args["remove"])
		if remove {
			next = ""
		} else if !auth.ValidAccountRole(next) || next == auth.AccountOwner {
			return nil, errors.New("account_role_invalid: choose Developer, Admin, Member or Viewer")
		}
		groupID := "acct-" + accountID
		if op == "groupMembers" {
			groupID = BareShortId(stringFromAny(args["groupId"]))
			g := accountRowPayload(s.groups[groupID])
			if g["status"] != "active" || BareShortId(stringFromAny(g["accountId"])) != accountID || g["kind"] != "custom" {
				return nil, errors.New("account_group_refused: choose a custom group in this account")
			}
		}
		var apps any
		if list, present := args["apps"]; present {
			selected, err := normalizeAccessApps(list)
			if err != nil {
				return nil, err
			}
			for _, app := range selected {
				if accountID != "self" && !accessAppMatches(s.ceiling(), app) {
					return nil, errors.New("account_apps_refused: an app exceeds this account's access")
				}
			}
			apps = selected
		}
		seen := map[string]bool{}
		for _, uid := range users {
			uid = BareShortId(uid)
			if seen[uid] {
				continue
			}
			seen[uid] = true
			u, exists := s.users[uid]
			if !exists || !activeAuthorityUser(accountRowPayload(u)) {
				return nil, errors.New("account_member_unavailable: select an active person")
			}
			current := s.role(uid)
			memberNext := next
			if op == "groupMembers" || (!remove && stringFromAny(args["role"]) == "" && current != "") {
				memberNext = current
			}
			// ON THE PRIMARY ACCOUNT a member's role there is their cluster
			// role, so a membership change rewrites it: one staff developer
			// must not change a fellow staff member's, whatever an older
			// membership row says. The cluster owner still may.
			//
			// INSIDE A CLIENT ACCOUNT the role the account gave each of them
			// is the whole rule (MayManageAccountMember), and a primary rank
			// adds nothing on either side (Task B4): a primary developer the
			// account made its Developer gives a fellow primary developer a
			// place below their own, as for anybody else.
			staffPeer := accountID == "self" && s.staff(actor) && !s.clusterOwner(actor) && s.staff(uid)
			if uid == actor || staffPeer || !auth.MayManageAccountMember(role, current, memberNext) {
				return nil, errors.New("account_member_refused: you can manage only roles below your own; transfer ownership separately")
			}
			if current == "" && !s.placesNewMembers(actor, uid) {
				return nil, errors.New("account_member_refused: add people through an account invitation first")
			}
			if op == "groupMembers" && current == "" {
				return nil, errors.New("account_member_refused: the person must belong to this account")
			}
			if accountID == "self" && op == "members" {
				p := accountRowPayload(u)
				global := string(memberNext)
				if memberNext == auth.AccountMember {
					global = "user"
				}
				if remove {
					global = "viewer"
				}
				p["role"] = global
				if err := w.appendRow(ctx, conceptIdentityUser, uid, p); err != nil {
					return nil, err
				}
			}
			if err := w.writeMember(ctx, groupID, uid, memberNext, remove, apps, "added"); err != nil {
				return nil, err
			}
			if remove && op == "members" {
				// Removing the canonical membership revokes custom groups too,
				// otherwise an old group would silently keep admitting the person.
				for _, m := range s.members {
					p := accountRowPayload(m)
					gid := BareShortId(stringFromAny(p["groupId"]))
					g := accountRowPayload(s.groups[gid])
					if gid != groupID && p["status"] == "active" && BareShortId(stringFromAny(p["userId"])) == uid && BareShortId(stringFromAny(g["accountId"])) == accountID {
						if err := w.writeMember(ctx, gid, uid, "", true, nil, "added"); err != nil {
							return nil, err
						}
					}
				}
			}
		}
	case "groupApps":
		groupID := BareShortId(stringFromAny(args["groupId"]))
		g := accountRowPayload(s.groups[groupID])
		if g["status"] != "active" || g["kind"] != "custom" || BareShortId(stringFromAny(g["accountId"])) != accountID {
			return nil, errors.New("account_group_refused")
		}
		apps, err := normalizeAccessApps(args["apps"])
		if err != nil {
			return nil, err
		}
		for _, app := range apps {
			if !accessAppMatches(s.ceiling(), app) {
				return nil, errors.New("account_apps_refused: an app exceeds this account's access")
			}
		}
		g["allowedApps"] = apps
		if err := w.appendRow(ctx, conceptIdentityGroup, groupID, g); err != nil {
			return nil, err
		}
	default:
		return nil, errors.New("account_operation_invalid")
	}
	account["accessRevision"] = id.NewShortId()
	if err := w.appendRow(ctx, conceptAccount, accountID, account); err != nil {
		return nil, err
	}
	return w.written, nil
}
