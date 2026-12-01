package adminops

// invitation_groups.go -- the groups an invitation carries (epic memql#5165,
// section G).
//
// An invitation may name the groups its recipient JOINS on acceptance, and
// every one of them is validated HERE, at issue, rather than at acceptance.
//
// # Why at issue
//
// Two reasons, and the second is the one that matters. The obvious one is that
// a refusal at issue reaches the person who can act on it -- the inviter, who
// chose the groups -- while a refusal at acceptance reaches the invitee, who
// cannot. The load-bearing one is the RANK rule: an invitation must not place
// somebody where the inviter could not have placed them by hand, and the
// inviter is only present at issue. Checked at acceptance it would be checked
// against the invitee, which is a different question with a different answer.
//
// # The rank rule is the same one groupMemberAdd applies
//
// The invitee's role must rank strictly below the inviter's. That is not a
// second policy: an invitation carrying a group is a deferred groupMemberAdd,
// and letting it skip the rule would make "invite them into the group" the way
// round a guard that refuses "add them to the group".
//
// # A group belongs to the invitation's account, or to none
//
// Every invitation names the account its recipient joins (Task E1,
// account_role_invitation.go), and accepting it places them in every group it
// carries. So a group tied to another account than the invitation's is
// refused (invitation_group_other_account): it would put the person in that
// account too, on an invitation that named this one, and an invitation into
// two accounts is two invitations. A group of no account is joined as before.
// It is asked before the manager's check below, because no manager of the
// other account could send it either, and the sentence that names the fix is
// this one.
//
// # A client account's groups need its manager, at issue and once more
//
// Accepting an invitation into a client account's group puts the recipient
// in that account, so only a manager of the account may send one (client
// approval; the engine decides, MayManageClientAccount). An invitation sent
// before that rule, or by a primary person the account has removed since, is
// still redeemable, so the store asks one question again when the acceptance
// writes the membership: is the recorded issuer, when they are primary staff,
// still in the account at Admin or above (validateAccountAuthorityAppend,
// component/memql/account_authority_store.go). Like the rank rule, it is a
// question about the issuer, never the invitee.

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/znasllc-io/memql/component/auth"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
)

// invitationGroups is the validated result: the ids to store.
type invitationGroups struct {
	ids []string
}

// validateInvitationGroups checks every named group.
//
// Refuses on the FIRST problem rather than collecting them, because the
// caller is a picker in a UI: it offered these groups, so a refusal means its
// list is stale, and naming one stale entry is as actionable as naming five.
//
// accountID is the account the invitation names (bare), which every group must
// belong to unless it belongs to none. ownerOf names the client account an
// Owner invitation is for, "" otherwise: that account's own group is the one
// group the manager's check below is not asked of
// (account_role_invitation.go says why).
func (s *Service) validateInvitationGroups(
	ctx context.Context,
	groupIDs []string,
	inviterRank int,
	inviteeRole string,
	accountID string,
	ownerOf string,
) (invitationGroups, string, error) {
	var out invitationGroups
	if len(groupIDs) == 0 {
		return out, "", nil
	}

	// THE RANK RULE, checked ONCE for the whole list rather than per group:
	// it is a fact about the two people, not about any group.
	inviteeSlug := strings.ToLower(strings.TrimSpace(inviteeRole))
	if auth.RoleRank(auth.Role(inviteeSlug)) >= inviterRank {
		return out, "invitee_rank_not_below_inviter", fmt.Errorf(
			"identity admin: an invitation cannot place somebody into a group unless they rank "+
				"strictly below you -- %q does not rank below your own role. This is the same rule "+
				"groupMemberAdd applies, and an invitation carrying a group is a deferred one",
			inviteeSlug)
	}

	seen := make(map[string]struct{}, len(groupIDs))
	for _, raw := range groupIDs {
		id := memql.BareShortId(strings.TrimSpace(raw))
		if id == "" {
			continue
		}
		if _, dup := seen[id]; dup {
			// A duplicate is DROPPED rather than refused. The membership id
			// is derived from (group, user), so joining twice writes one row
			// either way -- refusing would be a rule with no consequence
			// behind it.
			continue
		}
		seen[id] = struct{}{}

		// AN OWNER INVITATION'S OWN GROUP IS READ BY THE DEPLOYMENT, for the
		// reason its row is written by it (ownerInvitationContext): a group
		// records its account, so the client boundary hides a client account's
		// groups from a primary person it has not added, and the primary owner
		// sends this invitation from outside the account. He sees the group on
		// the account's roster already; read as him here it would be "no
		// group".
		readCtx := ctx
		if ownerOf != "" && id == "acct-"+ownerOf {
			readCtx = ownerInvitationContext(ctx)
		}
		group, err := s.groupByID(readCtx, id)
		if err != nil {
			return out, "", err
		}
		if group == nil {
			return out, "group_not_found", fmt.Errorf(
				"identity admin: %s names no group", id)
		}
		// A GROUP OF ANOTHER ACCOUNT IS NOT THIS INVITATION'S (Task E1; the
		// file header says why). Asked before the manager's check, since no
		// manager of that account could carry it on an invitation into this
		// one either. It reports only that the group is not this account's:
		// neither which account it is, nor its state, which the manager's
		// check below keeps from somebody who does not manage the account.
		account := memql.BareShortId(rowString(group, "accountId"))
		if account != "" && account != accountID {
			return out, "invitation_group_other_account", fmt.Errorf(
				"identity admin: %s belongs to another account", id)
		}
		// A CLIENT ACCOUNT'S GROUP IS ITS MANAGERS' TO INVITE INTO (client
		// approval): accepting puts the recipient in that account, its own
		// group or a custom group tied to it alike. Asked before the group's
		// state is reported, so somebody who does not manage the account learns
		// nothing more about its groups. A group of no account and the primary
		// account's group are judged as before.
		//
		// SINCE EVERY INVITATION IS DECIDED BY THE ROSTER FIRST (Task E1,
		// decideAccountInvitation), a primary person the account does not hold
		// at Admin or above is refused by the role rule before this; for a
		// caller the boundary does not judge the engine answers true. So this
		// refuses only when the account's rows answer differently from the
		// roster just read, or an engine cannot answer at all (review R4,
		// finding 9). Known limit: MayManageClientAccount answers a read that
		// failed as "no", so such a failure is reported here as
		// client_invitation_refused rather than group_read_failed.
		//
		// AN OWNER INVITATION'S OWN GROUP IS THE EXCEPTION (client approval
		// design, step 2, D10): the primary owner sends it from outside the
		// account, on canReplaceOwner's authority, so asking whether he manages
		// the account would refuse the one invitation D10 exists for. Only
		// that group, by its id, its account and its kind: a custom group of
		// the account still needs a manager's say, and an Owner invitation
		// carries no other group (decideAccountInvitation).
		ownersGroup := ownerOf != "" && id == "acct-"+ownerOf && account == ownerOf && rowString(group, "kind") == "account"
		if account != "" && account != "self" && !ownersGroup && !s.managesClientAccount(ctx, account) {
			return out, "client_invitation_refused", errors.New(
				"identity admin: only a manager of that client account can invite into its groups")
		}
		if strings.TrimSpace(rowString(group, "status")) != "active" {
			return out, "group_not_active", fmt.Errorf(
				"identity admin: %s is archived, and an archived group grants nothing", id)
		}
		out.ids = append(out.ids, id)
	}
	return out, "", nil
}

// invitationJoinsAccount answers D10 for an invitation: does accepting it make
// the recipient a member of `accountID`? It does when one of the groups it
// carries is an ACTIVE group of that organization -- an account group or a
// custom group tied to it, the same groups a person's membership is read from
// once they exist (targetIsAccountMember).
//
// A group that cannot be read answers "no" for the whole invitation: a scoped
// role issued on an unchecked group is the failure D10 exists to prevent, and
// validateInvitationGroups refuses the unreadable group a moment later anyway.
func (s *Service) invitationJoinsAccount(ctx context.Context, groupIDs []string, accountID string) bool {
	accountID = memql.BareShortId(strings.TrimSpace(accountID))
	if accountID == "" {
		return false
	}
	joins := false
	for _, raw := range groupIDs {
		id := memql.BareShortId(strings.TrimSpace(raw))
		if id == "" {
			continue
		}
		group, err := s.groupByID(ctx, id)
		if err != nil {
			return false
		}
		if group != nil && rowString(group, "status") == "active" &&
			memql.BareShortId(rowString(group, "accountId")) == accountID {
			joins = true
		}
	}
	return joins
}

// clientAccountAuthority is the engine's answer to whether the caller manages
// a client account's people and groups (component/memql's
// MayManageClientAccount). It answers true for a caller the client boundary
// does not judge, so a client's own manager is judged by the rules above it.
type clientAccountAuthority interface {
	MayManageClientAccount(ctx context.Context, accountID string) bool
}

// managesClientAccount asks the engine whether the caller manages a client
// account. An engine that cannot answer manages it for nobody: a missing
// answer opens nothing.
func (s *Service) managesClientAccount(ctx context.Context, accountID string) bool {
	authority, answers := s.Engine.(clientAccountAuthority)
	return answers && authority.MayManageClientAccount(ctx, accountID)
}

// groupByID reads one group under internal origin.
//
// groupById is @requiresRank("admin") and this path has already refused
// anybody below that (authorizeAdmission runs first), so the floor is
// satisfied by the caller rather than bypassed here.
func (s *Service) groupByID(ctx context.Context, groupID string) (map[string]any, error) {
	res, err := s.Engine.Execute(auth.ContextWithInternalOrigin(ctx),
		fmt.Sprintf(`query groupById(groupId: %s)`, langparser.QuoteString(groupID)))
	if err != nil {
		return nil, fmt.Errorf("identity admin: reading group %s: %w", groupID, err)
	}
	rows := memql.MaterializeRows(res)
	if len(rows) == 0 {
		return nil, nil
	}
	return rows[0], nil
}

func rowString(m map[string]any, key string) string {
	if m == nil {
		return ""
	}
	s, _ := m[key].(string)
	return strings.TrimSpace(s)
}

// inviterRankOf resolves the acting inviter's rung, case-folded.
//
// FOLDED for the reason principalOf folds: AccessContext.Role is stamped
// straight off the user row, and an unfolded value ranks 0 -- which for the
// INVITER is the fail-closed direction, and the same slip on the invitee side
// fails open, so both sides fold.
func inviterRankOf(act actor) int {
	return auth.RoleRank(auth.Role(strings.ToLower(strings.TrimSpace(string(act.role)))))
}

// renderStringList renders a MemQL list literal of quoted strings.
//
// Hand-built rather than JSON-marshalled so every element goes through
// langparser.QuoteString: Go's own quoting and MemQL's lexer diverge on four
// control bytes, and a group id is an engine-minted short id today but a
// renderer must not depend on that staying true.
func renderStringList(values []string) string {
	parts := make([]string, 0, len(values))
	for _, v := range values {
		parts = append(parts, quote(v))
	}
	return "[" + strings.Join(parts, ", ") + "]"
}
