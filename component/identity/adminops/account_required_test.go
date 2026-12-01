package adminops

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
)

// account_required_test.go -- every invitation names its account (client
// approval design, step 4, D3; Task E1). An invitation names the account it
// is for, or carries that account's own group, from which the account is
// read; the role in it defaults to Viewer on a client account and to the role
// the cluster role means on the primary account; its groups belong to that
// account or to none. The rules are account_role_invitation.go's and
// invitation_groups.go's; the engine's answers are rosterEngine's.

// THE ACCOUNT IS NAMED, OR READ FROM ITS OWN GROUP. An invitation that says
// neither which account nor carries an account's own group places its
// recipient nowhere, and is refused before anything about an account is
// asked. The People tab's invite, which carries only the account's own group
// (acct-<id>), keeps working as it was: the account is read from the group,
// and the role is Viewer.
func TestAnInvitationMustNameItsAccount(t *testing.T) {
	t.Run("refused", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			in   UserInvitation
		}{
			{"nothing", UserInvitation{Email: "kit@example.test"}},
			{"a cluster role alone", UserInvitation{Email: "kit@example.test", Role: "admin"}},
			{"a role in an account but no account", UserInvitation{Email: "kit@example.test", AccountRole: "member"}},
			{"a group of no account", UserInvitation{Email: "kit@example.test", GroupIds: []string{"loose"}}},
			{"a custom group of an account, not its own group", UserInvitation{Email: "kit@example.test", GroupIds: []string{"acme-reviewers"}}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				eng := &rosterEngine{roster: acmeRoster("admin", false, false), groups: accountRoleGroups()}
				svc, audit, _ := newAccountRoleService(t, eng)

				res := svc.IssueUserInvitation(ctxAs(auth.RoleOwner), tc.in)

				requireRefused(t, res, eng, audit, CodeInvalidArgument, "account_required",
					"identity admin: choose the account this person joins")
				require.Empty(t, eng.asked, "an invitation that names no account asks nothing about one")
			})
		}
	})
	t.Run("the account's own group alone", func(t *testing.T) {
		eng := &rosterEngine{roster: acmeRoster("admin", false, false), groups: accountRoleGroups()}
		svc, audit, sent := newAccountRoleService(t, eng)

		res := svc.IssueUserInvitation(ctxAs("viewer"), UserInvitation{Email: "kit@example.test", GroupIds: []string{"acct-acme"}})

		requireMinted(t, res, eng, `role: "viewer"`, `groupIds: ["acct-acme"]`, `accountId: "acme"`, `accountRole: "viewer"`)
		require.Len(t, eng.asked, 1)
		require.Equal(t, "acme", eng.asked[0].account, "the account is read from its own group")
		require.Equal(t, "viewer", sent.in.AccountRole)
		// ONE AUDIT RULE (the Viewer path it replaced recorded the inviter's
		// role as accountRole): accountRole is the invitee's role, and the
		// inviter's is inviterAccountRole.
		ev := lastInvitationEvent(t, audit)
		require.Equal(t, "viewer", ev.Detail["accountRole"])
		require.Equal(t, "admin", ev.Detail["inviterAccountRole"])
	})
	t.Run("the account's own group in either spelling, behind another", func(t *testing.T) {
		eng := &rosterEngine{roster: acmeRoster("admin", false, false), groups: accountRoleGroups()}
		svc, _, _ := newAccountRoleService(t, eng)

		res := svc.IssueUserInvitation(ctxAs(auth.RoleOwner), UserInvitation{Email: "kit@example.test", GroupIds: []string{"loose", "v1:identity:group:acct-acme"}})

		requireMinted(t, res, eng, `accountId: "acme"`, `accountRole: "viewer"`, `groupIds: ["loose", "acct-acme"]`)
	})
	t.Run("a client account named with no role", func(t *testing.T) {
		for _, named := range []string{"", "  "} {
			eng := &rosterEngine{roster: acmeRoster("admin", false, false), groups: accountRoleGroups()}
			svc, _, _ := newAccountRoleService(t, eng)

			res := svc.IssueUserInvitation(ctxAs("viewer"), UserInvitation{Email: "kit@example.test", AccountId: "acme", AccountRole: named})

			requireMinted(t, res, eng, `role: "viewer"`, `groupIds: ["acct-acme"]`, `accountId: "acme"`, `accountRole: "viewer"`)
		}
	})
	t.Run("the primary account named with no role", func(t *testing.T) {
		eng := &rosterEngine{roster: selfRoster("owner"), groups: accountRoleGroups()}
		svc, _, _ := newAccountRoleService(t, eng)

		res := svc.IssueUserInvitation(ctxAs(auth.RoleOwner), UserInvitation{Email: "kit@example.test", Role: "writer", AccountId: "self"})

		requireMinted(t, res, eng, `role: "writer"`, `accountId: "self"`, `accountRole: "member"`)
	})
	t.Run("the primary account read from its own group", func(t *testing.T) {
		eng := &rosterEngine{roster: selfRoster("owner"), groups: accountRoleGroups()}
		svc, _, _ := newAccountRoleService(t, eng)

		res := svc.IssueUserInvitation(ctxAs(auth.RoleOwner), UserInvitation{Email: "kit@example.test", Role: "reader", GroupIds: []string{"acct-self"}})

		requireMinted(t, res, eng, `role: "reader"`, `groupIds: ["acct-self"]`, `accountId: "self"`, `accountRole: "viewer"`)
	})
	t.Run("the primary account with no cluster role", func(t *testing.T) {
		// The cluster's default for a new user is not known here, so no role
		// on the primary account is known either.
		eng := &rosterEngine{roster: selfRoster("owner"), groups: accountRoleGroups()}
		svc, audit, _ := newAccountRoleService(t, eng)

		res := svc.IssueUserInvitation(ctxAs(auth.RoleOwner), UserInvitation{Email: "kit@example.test", AccountId: "self"})

		requireRefused(t, res, eng, audit, CodeInvalidArgument, "account_invitation_role_mismatch", "")
	})
}

// A GROUP BELONGS TO THE INVITATION'S ACCOUNT, OR TO NONE. Accepting places the
// person in the invitation's account and in every group it carries; a group of
// another account would put them in that account too, on an invitation that
// named this one. A group of no account is joined as before. No manager of the
// other account could send it either, so its manager is not asked.
func TestAnInvitationsGroupsBelongToItsAccount(t *testing.T) {
	groups := append(accountRoleGroups(), group("orga-reviewers", "org-a", "custom", "active"))
	for _, tc := range []struct {
		name    string
		account string
		roster  map[string]any
		carries []string
		// refused is the group refused, and other the account it belongs to.
		refused, other string
	}{
		{"another account's custom group", "acme", acmeRoster("admin", false, false), []string{"orga-reviewers"}, "orga-reviewers", "org-a"},
		{"another account's own group", "acme", acmeRoster("admin", false, false), []string{"acct-org-a"}, "acct-org-a", "org-a"},
		{"the primary account's own group", "acme", acmeRoster("admin", false, false), []string{"acme-reviewers", "acct-self"}, "acct-self", "self"},
		{"a client's group on the primary account", "self", selfRoster("owner"), []string{"acme-reviewers"}, "acme-reviewers", "acme"},
		{"a group of no account", "acme", acmeRoster("admin", false, false), []string{"loose"}, "", ""},
		{"a custom group of the account", "acme", acmeRoster("admin", false, false), []string{"acme-reviewers"}, "", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := &rosterEngine{roster: tc.roster, groups: groups}
			svc, audit, _ := newAccountRoleService(t, eng)
			in := UserInvitation{Email: "kit@example.test", AccountId: tc.account, AccountRole: "member", GroupIds: tc.carries}
			if tc.account == "self" {
				in.Role = "user"
			}

			res := svc.IssueUserInvitation(ctxAs(auth.RoleOwner), in)

			if tc.refused != "" {
				requireRefused(t, res, eng, audit, CodeInvalidArgument, "invitation_group_other_account",
					"identity admin: "+tc.refused+" belongs to another account")
				require.NotContains(t, eng.askedAccount, tc.other, "no manager of the other account is asked about its group")
				return
			}
			requireMinted(t, res, eng, `accountId: "`+tc.account+`"`)
		})
	}
}

// A RESEND KEEPS THE INVITATION'S ACCOUNT. MemQL OS re-sends by issuing a fresh
// invitation with what the stored one says, then withdrawing the stale one
// (clients/os/src/apps/users/actions.ts). What it reads back is the row as it
// was written: the account in the identity domain's canonical spelling, the
// account's own group already among the groups, the role in the account as
// named. Re-issued from those, the fresh invitation names the same account
// and role and joins the same groups, the own group once. An owner invitation
// is one at a time, so its stale invitation is withdrawn first.
func TestAResendKeepsTheInvitationsAccount(t *testing.T) {
	t.Run("a client account", func(t *testing.T) {
		eng := &rosterEngine{roster: acmeRoster("admin", false, false), groups: accountRoleGroups()}
		svc, _, _ := newAccountRoleService(t, eng)

		first := requireMinted(t, svc.IssueUserInvitation(ctxAs("viewer"), UserInvitation{
			Email: "kit@example.test", AccountId: "acme", AccountRole: "member", GroupIds: []string{"acme-reviewers"},
		}), eng)
		eng.queries = nil

		// As the stored row reads back (rows.ts, invitationFromRow): the
		// account in the canonical spelling of the identity domain's own
		// relationship (dsl/identity/concepts.memql).
		res := svc.IssueUserInvitation(ctxAs("viewer"), UserInvitation{
			Email:       callArg(first, "email"),
			Role:        callArg(first, "role"),
			GroupIds:    []string{"acme-reviewers", "acct-acme"},
			AccountId:   "v1:identity:account:" + callArg(first, "accountId"),
			AccountRole: callArg(first, "accountRole"),
		})

		requireMinted(t, res, eng, `role: "viewer"`, `groupIds: ["acme-reviewers", "acct-acme"]`, `accountId: "acme"`, `accountRole: "member"`)
	})
	t.Run("the primary account", func(t *testing.T) {
		eng := &rosterEngine{roster: selfRoster("owner"), groups: accountRoleGroups()}
		svc, _, _ := newAccountRoleService(t, eng)

		first := requireMinted(t, svc.IssueUserInvitation(ctxAs(auth.RoleOwner), UserInvitation{
			Email: "kit@example.test", Role: "admin", AccountId: "self",
		}), eng)
		eng.queries = nil

		res := svc.IssueUserInvitation(ctxAs(auth.RoleOwner), UserInvitation{
			Email: callArg(first, "email"), Role: callArg(first, "role"),
			AccountId: callArg(first, "accountId"), AccountRole: callArg(first, "accountRole"),
		})

		requireMinted(t, res, eng, `role: "admin"`, `accountId: "self"`, `accountRole: "admin"`)
	})
	t.Run("an owner invitation waits for its stale one to be withdrawn", func(t *testing.T) {
		resend := UserInvitation{Email: "kit@example.test", Role: "viewer", GroupIds: []string{"acct-acme"}, AccountId: "v1:identity:account:acme", AccountRole: "owner"}
		eng := &rosterEngine{roster: acmeRoster("", true, true), groups: accountRoleGroups()}
		svc, audit, _ := newAccountRoleService(t, eng)

		requireRefused(t, svc.IssueUserInvitation(ctxAs(auth.RoleOwner), resend), eng, audit, CodeFailedPrecondition, "account_owner_invitation_pending", "")

		withdrawn := &rosterEngine{roster: acmeRoster("", true, false), groups: accountRoleGroups()}
		svc, _, _ = newAccountRoleService(t, withdrawn)
		requireMinted(t, svc.IssueUserInvitation(ctxAs(auth.RoleOwner), resend), withdrawn, `accountId: "acme"`, `accountRole: "owner"`, `groupIds: ["acct-acme"]`)
	})
}

// ON THE PRIMARY ACCOUNT THE CLUSTER ROLE IS WHAT IS GIVEN, so the cluster's own
// rules about it are asked first: may this session admit anybody, is the role
// one the cluster has, may this inviter name it. Only then is the account
// asked what role the inviter holds in it, and the role there derived from the
// cluster role. A refusal here costs no read of the account.
func TestAPrimaryAccountInvitationAsksTheClustersRulesFirst(t *testing.T) {
	for _, tc := range []struct {
		name   string
		caller auth.Role
		role   string
		reason string
	}{
		{"a session that may not admit people", "reader", "reader", "role_cannot_admit"},
		{"a role the cluster does not have", auth.RoleOwner, "superuser", "unknown_role"},
		{"an owner", auth.RoleOwner, "owner", string(auth.AssignOwnershipTransfer)},
		{"a role above the inviter's own", auth.RoleAdmin, "developer", "role_above_inviter"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := &rosterEngine{roster: selfRoster("owner"), groups: accountRoleGroups()}
			svc, audit, _ := newAccountRoleService(t, eng)

			res := svc.IssueUserInvitation(ctxAs(tc.caller), UserInvitation{Email: "kit@example.test", Role: tc.role, AccountId: "self"})

			require.False(t, res.OK)
			require.Empty(t, eng.minted())
			require.Len(t, audit.events, 1)
			require.Equal(t, tc.reason, audit.events[0].FailureReason, res.ErrorMessage)
			require.Empty(t, eng.asked, "the cluster's refusal reads nothing about the account")
		})
	}
}

// customRoleCatalog is the seeded ladder plus two roles a cluster made for
// itself: `support`, unscoped, and `org-moderator`, scoped to org-a.
type customRoleCatalog struct{ ladderCatalog }

func (c customRoleCatalog) Rank(slug string) (int, bool) {
	switch slug {
	case "support":
		return 150, true
	case "org-moderator":
		return 20, true
	}
	return c.ladderCatalog.Rank(slug)
}

func (c customRoleCatalog) Scope(slug string) string {
	if slug == "org-moderator" {
		return "org-a"
	}
	return ""
}

func (c customRoleCatalog) Active(slug string) bool {
	_, ok := c.Rank(slug)
	return ok
}

// A ROLE OF THE CLUSTER'S OWN MAKING IS A VIEWER OF THE PRIMARY ACCOUNT, the
// place the engine already gives a person holding one there
// (component/memql account_access.go, accountRoleForClusterRole). Without it a
// role the cluster authored could no longer be given by invitation at all,
// since every invitation names an account. A role scoped to a client is that
// client's, so it means nothing on the primary account.
func TestAPrimaryAccountInvitationOfTheClustersOwnRoleIsAViewerThere(t *testing.T) {
	for _, tc := range []struct {
		name, role, accountRole string
		groups                  []string
		minted                  string
		reason                  string
	}{
		{"no role in the account named", "support", "", nil, `accountRole: "viewer"`, ""},
		{"viewer named", "support", "viewer", nil, `accountRole: "viewer"`, ""},
		{"another role named", "support", "member", nil, "", "account_invitation_role_mismatch"},
		{"a client's role", "org-moderator", "", []string{"acct-org-a"}, "", "account_invitation_role_mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := &rosterEngine{roster: selfRoster("owner"), groups: accountRoleGroups()}
			svc, audit, _ := newAccountRoleService(t, eng)
			auth.SetCapabilityCatalog(customRoleCatalog{})

			res := svc.IssueUserInvitation(ctxAs(auth.RoleOwner), UserInvitation{
				Email: "kit@example.test", Role: tc.role, AccountId: "self", AccountRole: tc.accountRole, GroupIds: tc.groups,
			})

			if tc.reason != "" {
				requireRefused(t, res, eng, audit, CodeInvalidArgument, tc.reason, "")
				return
			}
			requireMinted(t, res, eng, `role: "`+tc.role+`"`, `accountId: "self"`, tc.minted)
		})
	}
}
