package memql

// Being in a client account (client approval design, "Being in a client
// account"). Primary staff used to reach every client account by rule; client
// approval makes them reach one only when that account admitted them. This
// file holds the rule's two pieces that do not need the loaded account state:
// which membership rows place a person, and the per-request answer for every
// client account at once. accountAccessState.inAccount is the same answer over
// one loaded account; the two must agree, and
// TestTheResolverAgreesWithTheAccountState holds them together.

import (
	"context"
	"strings"

	"github.com/znasllc-io/memql/component/auth"
)

// The membership origins that place a primary person in a client account
// without an approval. Only account access management may write them: the
// store refuses any other writer that would create one
// (validateAccountAuthorityAppend), so a lifecycle writer cannot mint a place.
const (
	membershipOriginTransfer = "transfer" // the previous owner's place after a transfer
	membershipOriginBoundary = "boundary" // placed by the one-time pass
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
// self-placement, but a row from before that refusal, or one the boundary
// pass carried over, must not let a person approve their own way in.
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
// so it reads only the person's own row, the membership rows, the group rows
// and the account rows.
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

func (e *MemQLEngine) resolveClientAccountRoles(ctx context.Context, userID string) map[string]auth.AccountRole {
	out := map[string]auth.AccountRole{}
	db := e.database()
	if db == nil {
		return out
	}
	fail := func(err error) map[string]auth.AccountRole {
		auth.NoteReadFailure(ctx, err)
		return map[string]auth.AccountRole{}
	}
	// Authorization evidence, read ungated for staged rows (authorityRow
	// records that verdict): the person's stored role it decides whether they are an operator, whose membership rows
	// place them only when the account gave them.
	//
	// This reads the newest user row and judges it with activeAuthorityUser
	// and the stored role string, the very evidence inAccount judges, rather
	// than through organizationUserRole: that one also drops a person whose
	// role slug the catalog does not know and treats a row with no `active`
	// key as active, and either difference would let the two answers disagree.
	user, found, err := authorityRow(ctx, db, conceptIdentityUser, userID)
	if err != nil {
		return fail(err)
	}
	userPayload := accountRowPayload(user)
	if !found || !activeAuthorityUser(userPayload) {
		return out
	}
	operator := auth.IsClusterOperator(auth.Role(stringFromAny(userPayload["role"])))

	// Authorization evidence, read ungated for staged rows (authorityRows
	// records that verdict): an account's status decides whether it places anybody, and its owner
	// reference is the Owner's place. Hiding a staged account would remove a
	// place the operator believes exists.
	accounts, err := authorityRows(ctx, db, conceptAccount)
	if err != nil {
		return fail(err)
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

	// Authorization evidence, read ungated for staged rows for the reason
	// activeGroupIdsForUserChecked records: hiding a staged
	// membership removes a place the account gave.
	members, err := authorityRows(ctx, db, conceptIdentityGroupMembership)
	if err != nil {
		return fail(err)
	}
	placed := map[string]map[string]any{}
	for _, row := range members {
		p := accountRowPayload(row)
		if p == nil || stringFromAny(p["status"]) != "active" || BareShortId(stringFromAny(p["userId"])) != userID {
			continue
		}
		groupID := BareShortId(stringFromAny(p["groupId"]))
		accountID := strings.TrimPrefix(groupID, "acct-")
		if !strings.HasPrefix(groupID, "acct-") || !active[accountID] {
			continue
		}
		if _, owner := out[accountID]; owner {
			continue
		}
		if membershipPlaces(p, userID, operator) {
			placed[groupID] = p
		}
	}
	if len(placed) == 0 {
		return out
	}

	// The second half of the same membership read, ungated for staged rows for
	// the reason activeGroupsAndAccounts records: hiding a staged group drops
	// every place that points at it.
	groups, err := authorityRows(ctx, db, conceptIdentityGroup)
	if err != nil {
		return fail(err)
	}
	for _, row := range groups {
		groupID := BareShortId(row.ID)
		p, wanted := placed[groupID]
		if !wanted {
			continue
		}
		g := accountRowPayload(row)
		accountID := strings.TrimPrefix(groupID, "acct-")
		// The account's own group: active, account-kind and tied to the
		// account its id names, accountAccessState.member's test. A group
		// whose id merely starts with acct- places nobody.
		if stringFromAny(g["status"]) != "active" || stringFromAny(g["kind"]) != "account" || BareShortId(stringFromAny(g["accountId"])) != accountID {
			continue
		}
		out[accountID] = membershipAccountRole(p)
	}
	return out
}
