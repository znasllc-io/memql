package memql

// Being in a client account (client approval design, "Being in a client
// account"). Primary staff used to reach every client account by rule; client
// approval makes them reach one only when that account admitted them. This
// file holds the rule's pieces that do not need the loaded account state:
// which membership rows place a person, which row speaks for a person in a
// group (membershipPlace), and the per-request answer for every client
// account at once. accountAccessState.inAccount is the same answer over one
// loaded account. The two go through membershipPlace and accountOwnGroup, so
// they cannot disagree about a row they both see;
// TestTheResolverAgreesWithTheAccountState and
// TestBothSpellingsOfAnIdAreOnePlace hold them together.

import (
	"context"
	"strings"

	"github.com/uptrace/bun"

	"github.com/znasllc-io/memql/component/auth"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
)

// The membership origins that place a primary person in a client account
// without an approval. Only account access management may write them: the
// store refuses any other writer that would create one
// (validateAccountAuthorityAppend), so a lifecycle writer cannot mint a place.
const (
	membershipOriginTransfer = "transfer" // the previous owner's place after a transfer
	membershipOriginBoundary = "boundary" // placed, or made to count as it stood, by the one-time pass
	membershipOriginCreator  = "creator"  // the primary person who created the account
)

// membershipPlaces: one active membership row of an account's own group
// places a primary person in that account only when the account gave it.
//
// Anyone who is not an operator is placed by the row itself: their rows are
// written by the account's own managers or by an invitation they accepted,
// and nothing about them changes in this step. An operator is placed by one
// of the counted origins, or by an approval from someone else. The approver
// being the person themselves never counts -- placesNewMembers refuses a
// self-placement, but a row from before that refusal must not let a person
// approve their own way in.
func membershipPlaces(payload map[string]any, userID string, operator bool) bool {
	if !operator {
		return true
	}
	switch stringFromAny(payload["origin"]) {
	case membershipOriginTransfer, membershipOriginBoundary, membershipOriginCreator:
		return true
	}
	approver := BareShortId(stringFromAny(payload["clientApprovedBy"]))
	return approver != "" && approver != BareShortId(userID)
}

// membershipAccountRole is the role an account's own membership row gives: its
// organizationRole when that is a valid role other than Owner (the single
// Owner is derived from account.ownerUserId), else Viewer, role()'s rule for a
// client account.
func membershipAccountRole(payload map[string]any) auth.AccountRole {
	role := auth.AccountRole(stringFromAny(payload["organizationRole"]))
	if auth.ValidAccountRole(role) && role != auth.AccountOwner {
		return role
	}
	return auth.AccountViewer
}

// clientAccountRoles is every CLIENT account one person is in, keyed by bare
// account id, with the role that account gave them. It never contains "self":
// the primary account keeps its cluster-role meaning and is answered by role().
//
// It is read from rows on every request, never from memory one node holds,
// because a place given on one replica must be seen on the next request to
// another (TestAPlaceGivenOnOneReplicaIsSeenByTheOther). It is memoised for
// the request when the account scope memo is installed and correct without
// it: the memo is a cost measure, never a correctness input (membershipsFor's
// rule).
//
// It deliberately does not call loadAccountAccess, which reads every user,
// group, membership, invitation and grant: this runs on authorization paths,
// so it reads only the person's own row, the account rows, the person's own
// membership rows and the groups those place them by
// (readClientAccountRoles).
//
// A FAILED READ ANSWERS NOTHING (nobody is in anything) and is noted with
// auth.NoteReadFailure, activeGroupIdsForUser's rule: the tolerant answer for
// a gate that widens, and a caller that would rather refuse can see the note.
func (e *MemQLEngine) clientAccountRoles(ctx context.Context, userID string) map[string]auth.AccountRole {
	userID = BareShortId(strings.TrimSpace(userID))
	if userID == "" || e == nil {
		return map[string]auth.AccountRole{}
	}
	memo, _ := ctx.Value(accountScopeMemoKey{}).(*accountScopeMemo)
	if memo == nil {
		return e.resolveClientAccountRoles(ctx, userID)
	}
	entry := memo.clientRolesEntry(userID)
	entry.once.Do(func() { entry.roles = e.resolveClientAccountRoles(ctx, userID) })
	out := make(map[string]auth.AccountRole, len(entry.roles))
	for account, role := range entry.roles {
		out[account] = role
	}
	return out
}

// resolveClientAccountRoles is the tolerant form every gate asks through
// clientAccountRoles: a failed read answers nothing and is noted.
func (e *MemQLEngine) resolveClientAccountRoles(ctx context.Context, userID string) map[string]auth.AccountRole {
	roles, err := e.readClientAccountRoles(ctx, userID)
	if err != nil {
		auth.NoteReadFailure(ctx, err)
		return map[string]auth.AccountRole{}
	}
	return roles
}

// readClientAccountRoles is the resolution itself, with a failed read told
// apart from "in no account" for a caller that must refuse on one and not
// answer as if the person were in nothing (MayManageClientPerson). userID is
// the bare id.
//
// IT READS THE PERSON'S OWN MEMBERSHIPS AND THE GROUPS THEY NAME, never the
// two concepts whole: this runs on every request of a person the client
// boundary judges. The account read stays whole, because it is one row per
// account and every active account must be asked whether it names the person
// as its owner.
//
// Under accountAuthorityLock it reads on the lock holder's transaction
// (authorityReader, authority_tx.go says why).
func (e *MemQLEngine) readClientAccountRoles(ctx context.Context, userID string) (map[string]auth.AccountRole, error) {
	out := map[string]auth.AccountRole{}
	if e == nil {
		return out, nil
	}
	db := e.authorityReader(ctx)
	if db == nil {
		return out, nil
	}
	// Authorization evidence, read ungated for staged rows (authorityRow
	// records that verdict): the person's stored role decides whether they
	// are an operator, whose membership rows place them only when the account
	// gave them.
	//
	// This reads the newest user row and judges it with activeAuthorityUser
	// and the stored role string, the very evidence inAccount judges, rather
	// than through organizationUserRole: that one also drops a person whose
	// role slug the catalog does not know and treats a row with no `active`
	// key as active, and either difference would let the two answers disagree.
	user, found, err := authorityRow(ctx, db, conceptIdentityUser, userID)
	if err != nil {
		return nil, err
	}
	userPayload := accountRowPayload(user)
	if !found || !activeAuthorityUser(userPayload) {
		return out, nil
	}
	operator := auth.IsClusterOperator(auth.Role(stringFromAny(userPayload["role"])))

	// Authorization evidence, read ungated for staged rows (authorityRows
	// records that verdict): an account's status decides whether it places
	// anybody, and its owner reference is the Owner's place. Hiding a staged
	// account would remove a place the operator believes exists.
	accounts, err := authorityRows(ctx, db, conceptAccount)
	if err != nil {
		return nil, err
	}
	active := map[string]bool{}
	for _, row := range accounts {
		id := BareShortId(row.ID)
		p := accountRowPayload(row)
		if id == "" || id == "self" || stringFromAny(p["status"]) != "active" {
			continue
		}
		active[id] = true
		if BareShortId(stringFromAny(p["ownerUserId"])) == userID {
			out[id] = auth.AccountOwner
		}
	}

	members, err := authorityMembershipsForUser(ctx, db, userID)
	if err != nil {
		return nil, err
	}
	placed := map[string]auth.AccountRole{}
	asked := map[string]bool{}
	for _, row := range members {
		groupID := BareShortId(stringFromAny(accountRowPayload(row)["groupId"]))
		accountID := strings.TrimPrefix(groupID, "acct-")
		if !strings.HasPrefix(groupID, "acct-") || !active[accountID] || asked[accountID] {
			continue
		}
		asked[accountID] = true
		if _, owner := out[accountID]; owner {
			continue
		}
		if role := membershipPlace(members, groupID, userID, operator); role != "" {
			placed[accountID] = role
		}
	}
	if len(placed) == 0 {
		return out, nil
	}

	// staged-data: MUST-NOT-GATE -- the second half of the same membership
	// read, for the reason activeGroupsAndAccounts records: hiding a staged
	// group drops every place that points at it.
	//
	// Only the groups the person is placed by, under both spellings of each
	// id.
	groupIDs := make([]string, 0, 2*len(placed))
	for accountID := range placed {
		groupIDs = append(groupIDs, "acct-"+accountID, conceptIdentityGroup+":acct-"+accountID)
	}
	var groupRows []memorynodes.MemoryNode
	if err := db.NewSelect().Model(&groupRows).DistinctOn("id").
		Where("concept = ?", conceptIdentityGroup).
		Where("id IN (?)", bun.In(groupIDs)).
		OrderExpr(`id ASC, "createdAt" DESC`).Scan(ctx); err != nil {
		return nil, err
	}
	groups := authorityRowsByBareID(groupRows)
	for accountID, role := range placed {
		if accountOwnGroup(accountRowPayload(groups["acct-"+accountID]), accountID) {
			out[accountID] = role
		}
	}
	return out, nil
}

// authorityRowsByBareID keys the newest versions authorityRows (or a read
// ordered like it) answers by bare id, the way loadAccountAccess keys them.
//
// A row whose id was stored in BOTH spellings comes back twice, once per
// stored id, and becomes one entry here: the one that sorts last. That is the
// row a loaded account state keeps, and the resolver must keep the same one
// or the two would answer differently about a person. For an account's own
// group and its memberships the ids start "acct-", so the row kept is the
// canonical spelling; the engine stores only that spelling, so it is the
// newer of the two unless a bare row was inserted around the engine after it.
func authorityMembershipsForUser(ctx context.Context, db bun.IDB, userID string) (map[string]memorynodes.MemoryNode, error) {
	// staged-data: MUST-NOT-GATE -- membership is authorization evidence, for
	// the reason activeGroupIdsForUserChecked records: hiding a staged
	// membership removes a place the account gave, which presents as "I
	// cannot see my client's work" and reads as a membership problem.
	//
	// ONLY THIS PERSON'S ROWS, in either spelling of their id. The filter
	// runs before the newest-version collapse, which is safe because the
	// store refuses a change of userId on an existing membership
	// (account_membership_immutable, account_authority_store.go): every
	// version of a row names the same person, so a row is kept or dropped
	// whole.
	var memberRows []memorynodes.MemoryNode
	if err := db.NewSelect().Model(&memberRows).DistinctOn("id").
		Where("concept = ?", conceptIdentityGroupMembership).
		Where("payload->>'userId' IN (?)", bun.In([]string{userID, conceptIdentityUser + ":" + userID})).
		OrderExpr(`id ASC, "createdAt" DESC`).Scan(ctx); err != nil {
		return nil, err
	}
	return authorityRowsByBareID(memberRows), nil
}

func authorityRowsByBareID(rows []memorynodes.MemoryNode) map[string]memorynodes.MemoryNode {
	byID := make(map[string]memorynodes.MemoryNode, len(rows))
	for _, row := range rows {
		byID[BareShortId(row.ID)] = row
	}
	return byID
}

// accountOwnGroup reports whether a group row is an account's own group:
// active, account-kind and tied to the account its id names. A group whose id
// merely starts with acct- places nobody. One test for inAccount and for the
// resolver.
func accountOwnGroup(group map[string]any, accountID string) bool {
	return stringFromAny(group["status"]) == "active" && stringFromAny(group["kind"]) == "account" &&
		BareShortId(stringFromAny(group["accountId"])) == accountID
}

// membershipPlace is the role a group's membership gives a person, "" for
// none. It is the ONE answer inAccount (over a loaded account state) and the
// resolver (from rows) both give, so the two cannot drift.
//
// BOTH SPELLINGS OF AN ID ARE ONE PERSON AND ONE GROUP. A membership's userId
// and groupId are compared bare, so a row that stores them canonical (the
// engine's own writes) and one that stores them bare (a direct insert, a row
// from before the references were canonical) are rows of the same person in
// the same group.
//
// THE NEWEST ROW IS THE PLACE. A person has one membership of a group, at a
// derived id, and a second row for the same person and group is a second
// answer to "are they a member". The row written last decides, as the newest
// version decides for one id: a removal written after an older row ends the
// place that row gave, and an older approval does not survive a newer row
// nobody in the account gave. Rows written at the same instant are told
// apart by id, so the answer never follows map order.
//
// rows is keyed by bare row id (accountAccessState.members,
// authorityRowsByBareID); groupID and userID are bare.
func membershipPlace(rows map[string]memorynodes.MemoryNode, groupID, userID string, operator bool) auth.AccountRole {
	place := newestMembership(rows, groupID, userID)
	if place == nil || stringFromAny(place["status"]) != "active" || !membershipPlaces(place, userID, operator) {
		return ""
	}
	return membershipAccountRole(place)
}

// newestMembership is the payload of the row that speaks for a person in a
// group, membershipPlace's choice (the newest of the rows naming them in it,
// in either spelling, ties by id), or nil when no row names them. It is its
// own function so the account access roster says how a person came in from
// the very row that places them (accountAccessState.placedBy).
func newestMembership(rows map[string]memorynodes.MemoryNode, groupID, userID string) map[string]any {
	var newest memorynodes.MemoryNode
	var place map[string]any
	for _, row := range rows {
		p := accountRowPayload(row)
		if p == nil || BareShortId(stringFromAny(p["groupId"])) != groupID || BareShortId(stringFromAny(p["userId"])) != userID {
			continue
		}
		if place == nil || row.CreatedAt.After(newest.CreatedAt) || (row.CreatedAt.Equal(newest.CreatedAt) && row.ID > newest.ID) {
			newest, place = row, p
		}
	}
	return place
}
