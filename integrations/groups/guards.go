package groups

// guards.go -- who may do what to a group (epic memql#5165, D7).
//
// Every guard here is checked against the CALLER's own AccessContext, before
// store.go writes anything under the engine's identity. That split is the
// whole security argument of this package: the caller's authority decides, the
// engine's identity writes, and nothing in between can widen the first.
//
// # Where a builtin's caller gate lives, and it is TWO PLACES
//
// A builtin's annotation set carries no `@requiresRank`, so an actor-RANK
// floor has to live in the handler -- the conclusion component/logstore and
// integrations/work reached. It DOES carry `@requiresCapability` (epic
// memql#5288): the builtin executor asks that question itself, before the
// handler runs, because a top-level builtin call returns from the engine's own
// branch before the plan-level refusal does.
//
// So the five person-facing verbs check their capability HERE, where the same
// pass also reads the rank rule and the target's row; and the two
// account-lifecycle builtins -- groupEnsureForAccount, groupArchiveForAccount
// -- declare theirs in dsl/identity/builtins.memql, because the engine's gate
// passes INTERNAL ORIGIN and their only callers are the engine itself. Nothing
// in this package is gated by the absence of `@sdk`, which is a generator
// marker with no engine effect.
//
// The codes below are constants rather than sentences because they are the
// contract the OS keys its copy on: a refusal that reworded would still be
// recognised and one that renamed would not.
//
// # The rank rule, and its one asymmetry
//
// A caller may place or remove somebody who ranks STRICTLY BELOW them. Nobody
// adds themselves -- which is not politeness, it is the escalation guard:
// self-add plus `update` on group would let any admin walk into every client's
// group. But a caller may always REMOVE themselves, because the alternative is
// a person who cannot leave a group they were placed in, and leaving grants
// nobody anything.

import (
	"context"
	"fmt"
	"strings"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/memql"
)

// The typed refusal codes.
const (
	CodeNoCaller                = "group_no_caller"
	CodeCapabilityMissing       = "group_capability_missing"
	CodeSelfAddRefused          = "group_self_add_refused"
	CodeRankNotBelowCaller      = "group_member_rank_not_below_caller"
	CodeGroupAccountActive      = "group_account_active"
	CodeGroupNotActive          = "group_not_active"
	CodeGroupNotFound           = "group_not_found"
	CodeAccountNotFound         = "group_account_not_found"
	CodeAccountNotActive        = "group_account_not_active"
	CodeTargetUserNotFound      = "group_target_user_not_found"
	CodeAccountKindNotCreatable = "group_account_kind_not_creatable"
)

// Lifecycle values, written out because the store, the capabilities and the
// tests all compare against them.
const (
	StatusActive   = "active"
	StatusArchived = "archived"
	StatusRemoved  = "removed"

	KindAccount = "account"
	KindCustom  = "custom"

	OriginAdded      = "added"
	OriginInvitation = "invitation"
	OriginDomain     = "domain"
)

// caller is the acting principal, resolved once per call.
type caller struct {
	userID  string
	role    auth.Role
	rank    int
	isOwner bool
	// subject is the caller as the capability resolver sees them: the same
	// role and id, plus their groups (epic memql#5296). Built from the
	// VERIFIED caller by auth.SubjectFromContext and nothing else.
	subject auth.Subject
}

// resolveCaller reads the acting principal and refuses anything that is not a
// signed-in person.
//
// An anonymous or connector actor is refused BY NAME rather than falling
// through to a capability check that would refuse it anyway: a connector holds
// no role, so `Capable` would answer false and the message would say the
// caller lacks a permission rather than that they are not a person.
func resolveCaller(ctx context.Context) (caller, error) {
	ac, ok := auth.AccessFromContext(ctx)
	if !ok || ac == nil {
		return caller{}, refusal(CodeNoCaller, "no authenticated caller on this connection")
	}
	if ac.IsAnonymousActor() || ac.IsConnector() || strings.TrimSpace(ac.UserId) == "" {
		return caller{}, refusal(CodeNoCaller, "an anonymous or connector actor may not act on groups")
	}
	// LOWERCASED, the principalOf discipline: AccessContext.Role is stamped
	// straight off the user row without folding case, and an unfolded value
	// ranks 0 and matches no capability set. For a CALLER that fails closed;
	// the same slip on a TARGET would fail open, which is why both sides of
	// the rank rule fold.
	slug := strings.ToLower(strings.TrimSpace(string(ac.Role)))
	subject, _ := auth.SubjectFromContext(ctx)
	return caller{
		userID:  strings.TrimSpace(ac.UserId),
		role:    auth.Role(slug),
		rank:    auth.RoleRank(auth.Role(slug)),
		isOwner: slug == string(auth.RoleOwner),
		subject: subject,
	}, nil
}

// requireCapability refuses a caller who does not hold (verb, group) -- by
// role, or by a group or user grant overlaying it (epic memql#5296).
func (c caller) requireCapability(ctx context.Context, verb string) error {
	if auth.CapableFor(ctx, c.subject, verb, auth.ResourceGroup) {
		return nil
	}
	return refusal(CodeCapabilityMissing,
		fmt.Sprintf("role %q holds no %s capability on groups", c.role, verb))
}

// requireTargetBelow refuses unless `targetRole` ranks strictly below the
// caller.
//
// STRICTLY below, so a peer cannot move a peer. Placing somebody into a
// client's group is granting them reach into that client's work, and letting
// two admins place each other makes the grant self-service between anyone at
// one rung.
//
// An OWNER target is refused for anyone but an owner, the carve-out
// canManagePrincipal makes for the same reason: rank alone would admit a
// custom role authored above owner.
func (c caller) requireTargetBelow(targetUserID, targetRole string) error {
	slug := strings.ToLower(strings.TrimSpace(targetRole))
	targetIsOwner := slug == string(auth.RoleOwner)
	if targetIsOwner && !c.isOwner {
		return refusal(CodeRankNotBelowCaller,
			fmt.Sprintf("%s holds the owner role, and only an owner may place or remove an owner", targetUserID))
	}
	if auth.RoleRank(auth.Role(slug)) < c.rank {
		return nil
	}
	return refusal(CodeRankNotBelowCaller,
		fmt.Sprintf("%s holds %q, which does not rank below your %q -- a person may only be placed in or "+
			"removed from a group by somebody who outranks them",
			targetUserID, slug, c.role))
}

// refusal builds a typed error: the code first, then the sentence.
//
// The code leads because that is what a caller matches on, and putting it
// after the prose would make every match a substring search over a message
// somebody will eventually improve.
func refusal(code, message string) error {
	return fmt.Errorf("%s: %s", code, message)
}

// RefusalCode reads the typed code back out of an error this package built,
// so a caller -- or a test -- matches on the contract rather than the prose.
func RefusalCode(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	// The code may be wrapped by the store's own "groups: <verb>: %w", so
	// find the first token that looks like one of ours rather than assuming
	// it leads the string.
	for _, code := range []string{
		CodeNoCaller, CodeCapabilityMissing, CodeSelfAddRefused, CodeRankNotBelowCaller,
		CodeGroupAccountActive, CodeGroupNotActive, CodeGroupNotFound, CodeAccountNotFound,
		CodeAccountNotActive, CodeTargetUserNotFound, CodeAccountKindNotCreatable,
	} {
		if strings.Contains(msg, code) {
			return code
		}
	}
	return ""
}

// requireOrganizationAuthority is independent of the capability and rank
// guards. Those answer which operation; this one answers which organization.
func (i *Integration) requireOrganizationAuthority(ctx context.Context, c caller, accountID string) error {
	if auth.IsClusterOperator(c.role) {
		return nil
	}
	accountID = memql.BareShortId(strings.TrimSpace(accountID))
	if accountID == "" {
		return refusal(CodeCapabilityMissing, "only a cluster operator may manage a group without an organization")
	}
	if scope := auth.RoleAccountScope(c.role); scope != "" && memql.BareShortId(scope) != accountID {
		return refusal(CodeCapabilityMissing, "your role is scoped to a different organization")
	}
	for _, groupID := range c.subject.GroupIds {
		group, err := i.store.GroupByID(ctx, groupID)
		if err != nil {
			return err
		}
		if group != nil && group.Status == StatusActive && memql.BareShortId(group.AccountID) == accountID {
			return nil
		}
	}
	return refusal(CodeCapabilityMissing, "you must be an active member of the group's organization")
}

// A delegated organization administrator manages its existing people. Only a
// cluster operator may admit a previously unrelated principal into an account.
func (i *Integration) requireOrganizationTarget(ctx context.Context, c caller, accountID, userID string) error {
	if auth.IsClusterOperator(c.role) {
		return nil
	}
	groups, err := i.store.GroupsForAccount(ctx, accountID)
	if err != nil {
		return err
	}
	for _, g := range groups {
		if g.Status != StatusActive {
			continue
		}
		members, err := i.store.MembersOfGroup(ctx, g.ID)
		if err != nil {
			return err
		}
		for _, m := range members {
			if m.Status == StatusActive && memql.BareShortId(m.UserID) == memql.BareShortId(userID) {
				return nil
			}
		}
	}
	return refusal(CodeCapabilityMissing, "a cluster operator must first admit that person into this organization")
}

// requireOrganizationCapability decides one group-management verb ABOUT ONE
// ACCOUNT, the way the engine decides every question about one organization
// (component/memql's organizationCapabilityDecision): the caller's groups are
// those whose account is that account or none, and the subject names the
// account. So that account's groups bind every member, primary staff
// included: a client's deny on managing its groups stops a primary developer
// in its group as it stops the client's own member. And no other client
// account's group takes part: membership of Beta lends no Acme-only grant to
// Beta, and Beta's deny does not reach Acme.
//
// A CLUSTER OPERATOR IS ASKED THE SAME QUESTION. Asked with their whole subject
// as a question about the cluster, another client's group would decide here,
// and this client's group would not: a question about the cluster leaves a
// client's groups out for primary staff (auth.GroupBindingSource), so the
// client's own deny would not bind them inside its own account. For a group of
// no account, which only an operator manages (requireOrganizationAuthority),
// the groups of no account alone take part, the primary account's group not
// among them, as in the engine's decision that names no organization.
// Regression: TestManagingAClientsGroupsIsDecidedAboutThatClient
// (organization_capability_db_test.go).
func (i *Integration) requireOrganizationCapability(ctx context.Context, c caller, accountID, verb string) error {
	if err := i.requireOrganizationAuthority(ctx, c, accountID); err != nil {
		return err
	}
	subject, err := i.subjectAboutAccount(ctx, c, accountID)
	if err != nil {
		return err
	}
	if auth.IsClusterOperator(c.role) {
		// The same decision, refused in the words an operator has always
		// read.
		c.subject = subject
		return c.requireCapability(ctx, verb)
	}
	if !auth.CapableFor(ctx, subject, verb, auth.ResourceGroup) {
		return refusal(CodeCapabilityMissing, "you do not hold this group-management permission in this organization")
	}
	return nil
}

// subjectAboutAccount is the caller's subject for a decision about one
// account: their active groups tied to that account or to none, with the
// account named on it (auth.Subject.Account), so the resolver binds every
// group it carries.
func (i *Integration) subjectAboutAccount(ctx context.Context, c caller, accountID string) (auth.Subject, error) {
	subject := c.subject
	subject.Account = memql.BareShortId(accountID)
	subject.GroupIds = nil
	for _, id := range c.subject.GroupIds {
		group, err := i.store.GroupByID(ctx, id)
		if err != nil {
			return auth.Subject{}, err
		}
		if group != nil && group.Status == StatusActive && (group.AccountID == "" || memql.BareShortId(group.AccountID) == subject.Account) {
			subject.GroupIds = append(subject.GroupIds, id)
		}
	}
	return subject, nil
}
