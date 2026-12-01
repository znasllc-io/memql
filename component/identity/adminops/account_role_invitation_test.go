package adminops

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/identity"
	memqlengine "github.com/znasllc-io/memql/component/memql"
)

// account_role_invitation_test.go -- an invitation that names an account and a
// role in it, Owner included (client approval design, steps 2 and 4; D3, D8,
// D10). The rules are account_role_invitation.go's; what the engine answers
// about the account is the roster (builtin accountAccess), which rosterEngine
// returns as a case sets it, so each case is decided by the rule under test
// and not by the rows behind the answer. The roster's own answers are held by
// component/memql's account_owner_invitation_roster_db_test.go.

// rosterEngine answers what issuing or withdrawing an invitation asks the
// engine: the roster as a case sets it (or its refusal), groups by id, whether
// an address already belongs to a person, and an invitation by id. Every write
// is recorded and accepted. Its client-account answers are clientAnswers', so
// B12's manager check passes unless a case says otherwise.
type rosterEngine struct {
	clientAnswers
	roster     map[string]any
	rosterErr  error
	groups     []map[string]any
	existing   map[string]bool
	lookupErr  error
	invitation map[string]any
	readErr    error

	asked   []rosterAsk
	queries []string
	origins []auth.CallOrigin
	actors  []*auth.AccessContext
}

// rosterAsk is one roster read: which account, as whom, and with what origin.
type rosterAsk struct {
	account string
	actor   *auth.AccessContext
	origin  auth.CallOrigin
}

var callArgRe = regexp.MustCompile(`(\w+): "([^"]*)"`)

// callArg is one quoted argument of a call the service built.
func callArg(q, name string) string {
	for _, m := range callArgRe.FindAllStringSubmatch(q, -1) {
		if m[1] == name {
			return m[2]
		}
	}
	return ""
}

func (e *rosterEngine) Execute(ctx context.Context, q string) (*memqlengine.ExecuteResult, error) {
	e.queries = append(e.queries, q)
	e.origins = append(e.origins, auth.OriginFromContext(ctx))
	ac, _ := auth.AccessFromContext(ctx)
	e.actors = append(e.actors, ac)
	switch {
	case strings.HasPrefix(q, "builtin accountAccess("):
		ac, _ := auth.AccessFromContext(ctx)
		e.asked = append(e.asked, rosterAsk{account: callArg(q, "accountId"), actor: ac, origin: auth.OriginFromContext(ctx)})
		if e.rosterErr != nil {
			return nil, e.rosterErr
		}
		return shapedRows(e.roster), nil
	case strings.HasPrefix(q, "query groupById("):
		for _, g := range e.groups {
			if callArg(q, "groupId") == g["id"] {
				return shapedRows(g), nil
			}
		}
		return shapedRows(), nil
	case strings.HasPrefix(q, "query userByEmail("):
		if e.lookupErr != nil {
			return nil, e.lookupErr
		}
		if address := callArg(q, "primaryEmail"); e.existing[address] {
			return shapedRows(map[string]any{"id": "somebody", "primaryEmail": address, "active": true}), nil
		}
		return shapedRows(), nil
	case strings.HasPrefix(q, "query invitationById("):
		if e.readErr != nil {
			return nil, e.readErr
		}
		if e.invitation == nil {
			return shapedRows(), nil
		}
		return shapedRows(e.invitation), nil
	}
	return nil, nil
}

// minted is the createUserInvitation the service ran, "" when it ran none.
func (e *rosterEngine) minted() string {
	for _, q := range e.queries {
		if strings.HasPrefix(q, "mutation createUserInvitation(") {
			return q
		}
	}
	return ""
}

// ran reports whether any call started with prefix.
func (e *rosterEngine) ran(prefix string) bool {
	for _, q := range e.queries {
		if strings.HasPrefix(q, prefix) {
			return true
		}
	}
	return false
}

// actorOf is the actor of the first call that started with prefix.
func (e *rosterEngine) actorOf(t *testing.T, prefix string) *auth.AccessContext {
	t.Helper()
	for i, q := range e.queries {
		if strings.HasPrefix(q, prefix) {
			require.NotNil(t, e.actors[i], "%s ran with no actor", prefix)
			return e.actors[i]
		}
	}
	t.Fatalf("no call started with %q; calls: %v", prefix, e.queries)
	return nil
}

// requireTheDeployment: the call ran as the deployment (auth.SystemActor),
// on internal origin.
func requireTheDeployment(t *testing.T, e *rosterEngine, prefix string) {
	t.Helper()
	ac := e.actorOf(t, prefix)
	require.True(t, auth.IsSystemActorId(ac.UserId) && ac.Synthetic, "%s ran as %q, not as the deployment", prefix, ac.UserId)
	require.True(t, e.originOf(t, prefix).IsInternal(), "%s is @serverOnly", prefix)
}

// requireTheCaller: the call ran as the caller of ctxAs, on internal origin.
func requireTheCaller(t *testing.T, e *rosterEngine, prefix string) {
	t.Helper()
	require.Equal(t, "v1:identity:user:caller", e.actorOf(t, prefix).UserId, "%s did not run as its caller", prefix)
	require.True(t, e.originOf(t, prefix).IsInternal(), "%s is @serverOnly", prefix)
}

// originOf is the origin of the first call that started with prefix.
func (e *rosterEngine) originOf(t *testing.T, prefix string) auth.CallOrigin {
	t.Helper()
	for i, q := range e.queries {
		if strings.HasPrefix(q, prefix) {
			return e.origins[i]
		}
	}
	t.Fatalf("no call started with %q; calls: %v", prefix, e.queries)
	return auth.OriginClient
}

// acmeRoster is the roster of the client account acme as its reader stands
// there: the role acme gave them ("" for somebody outside it), whether they are
// the primary owner (canReplaceOwner), and whether an owner invitation is
// pending.
func acmeRoster(actorRole string, replacesOwner, ownerPending bool) map[string]any {
	return map[string]any{
		"accountId": "acme", "accountName": "Acme", "actorRole": actorRole,
		"canReplaceOwner": replacesOwner, "ownerInvitationPending": ownerPending,
		"groups": []any{map[string]any{"id": "acct-acme"}, map[string]any{"id": "acme-reviewers"}},
	}
}

// selfRoster is the primary account's roster for a reader at actorRole.
func selfRoster(actorRole string) map[string]any {
	return map[string]any{
		"accountId": "self", "accountName": "Primary", "actorRole": actorRole,
		"canReplaceOwner": false, "ownerInvitationPending": false,
		"groups": []any{map[string]any{"id": "acct-self"}},
	}
}

func accountRoleGroups() []map[string]any {
	return []map[string]any{
		group("acct-acme", "acme", "account", "active"),
		group("acme-reviewers", "acme", "custom", "active"),
		group("loose", "", "custom", "active"),
		group("acct-self", "self", "account", "active"),
		group("acct-org-a", "org-a", "account", "active"),
	}
}

// ladderCatalog is the seeded ladder as a cluster's rows give it: the five
// predefined roles under their own slugs (viewer and user among them) beside
// the aliases reader and writer, and owner, developer and admin holding the
// principal verbs and admission. Without a catalog the compiled fallback knows
// only the aliases, and the viewer of the cluster an account-role invitation
// lands its invitee as reads as no cluster role at all.
type ladderCatalog struct{}

var ladderRanks = map[string]int{
	"owner": 400, "developer": 300, "admin": 200,
	"user": 100, "writer": 100, "viewer": 50, "reader": 50,
}

func (ladderCatalog) Rank(slug string) (int, bool) { r, ok := ladderRanks[slug]; return r, ok }
func (ladderCatalog) Name(slug string) string      { return slug }
func (ladderCatalog) Holds(slug, verb, resource string) bool {
	if slug != "owner" && slug != "developer" && slug != "admin" {
		return false
	}
	return resource == auth.ResourcePrincipal || (resource == auth.ResourceAdmission && verb == auth.VerbCreate)
}
func (c ladderCatalog) Grants(slug string) []auth.VerbResource {
	var out []auth.VerbResource
	for _, verb := range []string{auth.VerbRead, auth.VerbCreate, auth.VerbUpdate, auth.VerbDelete} {
		if c.Holds(slug, verb, auth.ResourcePrincipal) {
			out = append(out, auth.VerbResource{Verb: verb, Resource: auth.ResourcePrincipal})
		}
	}
	return out
}
func (ladderCatalog) Scope(string) string     { return "" }
func (ladderCatalog) Active(slug string) bool { _, ok := ladderRanks[slug]; return ok }

// newAccountRoleService builds the service over eng with the seeded ladder
// installed. A case that needs a scoped role installs its own catalog after.
func newAccountRoleService(t *testing.T, eng *rosterEngine) (*Service, *capturingAudit, *capturedInvite) {
	t.Helper()
	auth.SetCapabilityCatalog(ladderCatalog{})
	t.Cleanup(func() { auth.SetCapabilityCatalog(nil) })
	audit := &capturingAudit{}
	sent := &capturedInvite{}
	svc, err := New(&Service{
		Engine: eng,
		Audit:  audit,
		IdentityBaseURL: func(context.Context) string {
			return "https://identity.example.test"
		},
		SendInvitationEmail: func(_ context.Context, in InvitationEmail) error {
			sent.calls++
			sent.in = in
			return nil
		},
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return svc, audit, sent
}

// requireRefused: the invitation was refused with code and reason, the
// sentence when one is given, one audit event and no credential minted.
func requireRefused(t *testing.T, res Result, eng *rosterEngine, audit *capturingAudit, code int32, reason, sentence string) {
	t.Helper()
	require.False(t, res.OK, "the invitation was issued")
	require.Equal(t, code, res.Code, res.ErrorMessage)
	if sentence != "" {
		require.Equal(t, sentence, res.ErrorMessage)
	}
	require.Empty(t, res.InvitationURL, "a refused invitation handed back a link")
	require.Empty(t, eng.minted(), "a refused invitation was minted")
	require.Len(t, audit.events, 1)
	require.Equal(t, reason, audit.events[0].FailureReason)
}

// requireMinted: the invitation was issued, and its createUserInvitation
// carried each argument as rendered.
func requireMinted(t *testing.T, res Result, eng *rosterEngine, args ...string) string {
	t.Helper()
	require.True(t, res.OK, "code=%d %s", res.Code, res.ErrorMessage)
	q := eng.minted()
	require.NotEmpty(t, q, "no invitation was minted")
	for _, arg := range args {
		require.Contains(t, q, arg)
	}
	return q
}

// THE ORDINARY INVITATION IS UNCHANGED. With no account and no account role
// named, the mutation is the one IssueUserInvitation built before the fields
// existed, byte for byte, and the email names no account: an older shell, and
// every caller that names neither, issues exactly what it issued before.
func TestAnInvitationWithoutAnAccountIsIssuedAsBefore(t *testing.T) {
	random := regexp.MustCompile(`invitationId: ("[^"]*"), email: "[^"]*", tokenHash: ("[^"]*"), expiresAt: ("[^"]*")`)
	for _, tc := range []struct {
		name string
		in   UserInvitation
		tail string
	}{
		{"a cluster role and no groups", UserInvitation{Email: "Kit@Example.test", Role: "admin"}, `role: "admin")`},
		{"a client's group", UserInvitation{Email: "kit@example.test", GroupIds: []string{"acct-acme"}},
			`role: "", groupIds: ["acct-acme"], accountId: "acme")`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := &rosterEngine{roster: acmeRoster("", true, false), groups: accountRoleGroups()}
			svc, _, sent := newAccountRoleService(t, eng)

			res := svc.IssueUserInvitation(ctxAs(auth.RoleOwner), tc.in)

			q := requireMinted(t, res, eng)
			m := random.FindStringSubmatch(q)
			require.NotNil(t, m, q)
			want := fmt.Sprintf(`mutation createUserInvitation(invitationId: %s, email: "kit@example.test", tokenHash: %s, expiresAt: %s, inviterId: "v1:identity:user:caller", inviterName: "caller@example.test", %s`,
				m[1], m[2], m[3], tc.tail)
			require.Equal(t, want, q)
			require.False(t, eng.ran("query userByEmail("), "an ordinary invitation asks nobody's address")
			require.Empty(t, sent.in.AccountName)
			require.Empty(t, sent.in.AccountRole)
		})
	}
}

// AN ACCOUNT AND A ROLE IN IT, OR NEITHER. An invitation that names one without
// the other says nothing a person can accept: which role in which account.
func TestAnAccountWithoutARoleIsRefused(t *testing.T) {
	for _, in := range []UserInvitation{
		{Email: "kit@example.test", AccountId: "acme"},
		{Email: "kit@example.test", AccountId: "acme", AccountRole: "  "},
		{Email: "kit@example.test", AccountRole: "member"},
	} {
		t.Run(in.AccountId+"/"+in.AccountRole, func(t *testing.T) {
			eng := &rosterEngine{roster: acmeRoster("owner", true, false), groups: accountRoleGroups()}
			svc, audit, _ := newAccountRoleService(t, eng)

			res := svc.IssueUserInvitation(ctxAs(auth.RoleOwner), in)

			requireRefused(t, res, eng, audit, CodeInvalidArgument, "account_role_required",
				"identity admin: an invitation that names an account names a role in it too")
			require.Empty(t, eng.asked, "a malformed request asks nothing about the account")
		})
	}
}

// A role no account has is refused by name, before the engine is asked: the
// concept would refuse it at the write anyway, after the roster was read.
func TestAnUnknownAccountRoleIsRefusedByName(t *testing.T) {
	eng := &rosterEngine{roster: acmeRoster("owner", true, false), groups: accountRoleGroups()}
	svc, audit, _ := newAccountRoleService(t, eng)

	res := svc.IssueUserInvitation(ctxAs(auth.RoleOwner), UserInvitation{Email: "kit@example.test", AccountId: "acme", AccountRole: "superuser"})

	requireRefused(t, res, eng, audit, CodeInvalidArgument, "account_role_invalid", "")
	require.Contains(t, res.ErrorMessage, "superuser")
	require.Empty(t, eng.asked)
}

// ONLY THE PRIMARY OWNER INVITES A NEW OWNER (D10, Review Focus 1). The roster's
// canReplaceOwner is his alone, on a client account: the account's own owner,
// a second owner-role person and every manager are refused, and nothing is
// minted. His invitation needs no manager's say on the account's own group
// (B12's check is not asked for it), lands its recipient as a viewer of the
// cluster in that group alone, and is asked as the caller: the engine decides
// who he is, from the rows.
func TestOnlyThePrimaryOwnerInvitesANewOwner(t *testing.T) {
	t.Run("not the primary owner", func(t *testing.T) {
		for _, actorRole := range []string{"owner", "developer", "admin", ""} {
			eng := &rosterEngine{roster: acmeRoster(actorRole, false, false), groups: accountRoleGroups()}
			svc, audit, _ := newAccountRoleService(t, eng)

			res := svc.IssueUserInvitation(ctxAs(auth.RoleOwner), UserInvitation{Email: "kit@example.test", AccountId: "acme", AccountRole: "owner"})

			requireRefused(t, res, eng, audit, CodePermissionDenied, "account_owner_invitation_refused",
				"identity admin: only the cluster's owner invites a new owner for a client account")
			require.False(t, eng.ran("query userByEmail("), "a refused caller learns nothing about the address")
		}
	})
	t.Run("the primary owner", func(t *testing.T) {
		eng := &rosterEngine{
			roster: acmeRoster("", true, false), groups: accountRoleGroups(),
			// A manager's check would refuse him: he is not in acme.
			clientAnswers: clientAnswers{accountsNotManaged: map[string]bool{"acme": true}},
		}
		svc, audit, sent := newAccountRoleService(t, eng)

		res := svc.IssueUserInvitation(ctxAs(auth.RoleOwner), UserInvitation{Email: "kit@example.test", AccountId: "v1:accounts:account:acme", AccountRole: "Owner"})

		requireMinted(t, res, eng, `role: "viewer"`, `groupIds: ["acct-acme"]`, `accountId: "acme"`, `accountRole: "owner"`)
		require.Empty(t, eng.askedAccount, "canReplaceOwner is the owner invitation's authority, not a manager's say")
		require.Len(t, eng.asked, 1)
		require.Equal(t, "acme", eng.asked[0].account)
		require.Equal(t, "v1:identity:user:caller", eng.asked[0].actor.UserId, "the roster is asked as the caller")
		require.False(t, eng.asked[0].actor.Synthetic)
		require.False(t, eng.asked[0].origin.IsInternal(), "the roster is asked with no elevation")
		require.Equal(t, "owner", sent.in.AccountRole)
		require.Equal(t, "Acme", sent.in.AccountName)
		ev := lastInvitationEvent(t, audit)
		require.Equal(t, "acme", ev.Detail["accountId"])
		require.Equal(t, "owner", ev.Detail["accountRole"])
	})
	t.Run("the primary owner in a session that may not admit people", func(t *testing.T) {
		// A badge bounds the session to the role on it, whoever the rows say
		// is behind it: inviting a new owner is admitting a person.
		eng := &rosterEngine{roster: acmeRoster("", true, false), groups: accountRoleGroups()}
		svc, audit, _ := newAccountRoleService(t, eng)

		res := svc.IssueUserInvitation(ctxAs("reader"), UserInvitation{Email: "kit@example.test", AccountId: "acme", AccountRole: "owner"})

		requireRefused(t, res, eng, audit, CodePermissionDenied, "role_cannot_admit", "")
	})
}

// A NEW OWNER IS SOMEBODY NEW. A person already here is added to the account and
// then made its owner (the owner change, which keeps the people the account
// has); an owner invitation for their address is refused, and an address that
// could not be looked up is not guessed about.
func TestAnOwnerInvitationIsForSomebodyNew(t *testing.T) {
	invite := UserInvitation{Email: "Kit@Example.test", AccountId: "acme", AccountRole: "owner"}
	t.Run("the address belongs to a person", func(t *testing.T) {
		eng := &rosterEngine{roster: acmeRoster("", true, false), groups: accountRoleGroups(), existing: map[string]bool{"kit@example.test": true}}
		svc, audit, _ := newAccountRoleService(t, eng)

		res := svc.IssueUserInvitation(ctxAs(auth.RoleOwner), invite)

		requireRefused(t, res, eng, audit, CodeFailedPrecondition, "account_owner_invitation_existing_person",
			"identity admin: kit@example.test is already here; add them to the account, then make them its owner")
		require.True(t, eng.originOf(t, "query userByEmail(").IsInternal(), "userByEmail is @serverOnly")
	})
	t.Run("the address could not be looked up", func(t *testing.T) {
		eng := &rosterEngine{roster: acmeRoster("", true, false), groups: accountRoleGroups(), lookupErr: errors.New("database unavailable")}
		svc, audit, _ := newAccountRoleService(t, eng)

		res := svc.IssueUserInvitation(ctxAs(auth.RoleOwner), invite)

		requireRefused(t, res, eng, audit, CodeInternal, "user_lookup_failed", "")
	})
	t.Run("nobody has the address", func(t *testing.T) {
		eng := &rosterEngine{roster: acmeRoster("", true, false), groups: accountRoleGroups(), existing: map[string]bool{"other@example.test": true}}
		svc, _, _ := newAccountRoleService(t, eng)

		res := svc.IssueUserInvitation(ctxAs(auth.RoleOwner), invite)

		requireMinted(t, res, eng, `email: "kit@example.test"`, `accountRole: "owner"`)
	})
}

// A NEW OWNER LANDS AS A VIEWER OF THE CLUSTER, IN THE ACCOUNT'S OWN GROUP. The
// account gives them its ownership; the cluster gives them nothing, and no other
// group rides on the primary owner's authority over this one account.
func TestAnOwnerInvitationIsAViewerInTheAccountsOwnGroup(t *testing.T) {
	for _, tc := range []struct {
		name   string
		role   string
		groups []string
		reason string
	}{
		{"no role named", "", nil, ""},
		{"the reader alias", "reader", nil, ""},
		{"the account's own group named", "viewer", []string{"acct-acme", "v1:identity:group:acct-acme"}, ""},
		{"a cluster role above viewer", "admin", nil, "account_owner_invitation_role"},
		{"a member's cluster role", "user", nil, "account_owner_invitation_role"},
		{"another group of the account", "viewer", []string{"acme-reviewers"}, "account_owner_invitation_groups"},
		{"a group of no account beside its own", "viewer", []string{"acct-acme", "loose"}, "account_owner_invitation_groups"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := &rosterEngine{roster: acmeRoster("", true, false), groups: accountRoleGroups()}
			svc, audit, _ := newAccountRoleService(t, eng)

			res := svc.IssueUserInvitation(ctxAs(auth.RoleOwner), UserInvitation{Email: "kit@example.test", Role: tc.role, GroupIds: tc.groups, AccountId: "acme", AccountRole: "owner"})

			if tc.reason != "" {
				requireRefused(t, res, eng, audit, CodeInvalidArgument, tc.reason, "")
				return
			}
			requireMinted(t, res, eng, `role: "viewer"`, `groupIds: ["acct-acme"]`, `accountRole: "owner"`)
		})
	}
}

// ONE OWNER INVITATION AT A TIME. A second one would race the first at
// acceptance for the same account; the primary owner withdraws the pending one
// first.
func TestOneOwnerInvitationAtATime(t *testing.T) {
	t.Run("one is pending", func(t *testing.T) {
		eng := &rosterEngine{roster: acmeRoster("", true, true), groups: accountRoleGroups()}
		svc, audit, _ := newAccountRoleService(t, eng)

		res := svc.IssueUserInvitation(ctxAs(auth.RoleOwner), UserInvitation{Email: "kit@example.test", AccountId: "acme", AccountRole: "owner"})

		requireRefused(t, res, eng, audit, CodeFailedPrecondition, "account_owner_invitation_pending",
			"identity admin: this account already has a pending owner invitation; withdraw it first")
	})
	t.Run("none is pending", func(t *testing.T) {
		eng := &rosterEngine{roster: acmeRoster("", true, false), groups: accountRoleGroups()}
		svc, _, _ := newAccountRoleService(t, eng)

		res := svc.IssueUserInvitation(ctxAs(auth.RoleOwner), UserInvitation{Email: "kit@example.test", AccountId: "acme", AccountRole: "owner"})

		requireMinted(t, res, eng, `accountRole: "owner"`)
	})
}

// NOBODY GIVES A ROLE AT OR ABOVE THEIR OWN (D8, Review Focus 4). The inviter's
// role in the account is the roster's, and the role invited must rank strictly
// below it, so only the account's Owner makes a Developer. The inviter here is a
// client's own person, a viewer of the cluster: the role the account gave them
// is their whole authority, and their invitation lands as a viewer of the
// cluster in the account's own group, which is added when the request leaves it
// out.
func TestAnInvitationCannotGiveARoleAtOrAboveTheInvitersOwn(t *testing.T) {
	for _, tc := range []struct {
		inviter, invited string
		issued           bool
	}{
		{"admin", "member", true},
		{"admin", "viewer", true},
		{"admin", "admin", false},
		{"admin", "developer", false},
		{"developer", "admin", true},
		{"developer", "developer", false},
		{"owner", "developer", true},
		{"member", "viewer", false},
		{"", "viewer", false},
	} {
		t.Run(tc.inviter+" invites "+tc.invited, func(t *testing.T) {
			eng := &rosterEngine{roster: acmeRoster(tc.inviter, false, false), groups: accountRoleGroups()}
			svc, audit, sent := newAccountRoleService(t, eng)

			res := svc.IssueUserInvitation(ctxAs("viewer"), UserInvitation{Email: "kit@example.test", AccountId: "acme", AccountRole: tc.invited})

			if !tc.issued {
				requireRefused(t, res, eng, audit, CodePermissionDenied, "account_invitation_role_refused",
					"identity admin: you can invite only into a role below your own in that account")
				return
			}
			requireMinted(t, res, eng, `role: "viewer"`, `groupIds: ["acct-acme"]`, `accountId: "acme"`, `accountRole: "`+tc.invited+`"`)
			require.Equal(t, tc.invited, sent.in.AccountRole)
			require.Equal(t, "Acme", sent.in.AccountName)
			require.Equal(t, tc.inviter, lastInvitationEvent(t, audit).Detail["inviterAccountRole"])
		})
	}
}

// THE ENGINE'S REFUSAL IS THE INVITATION'S. Somebody the account has not added,
// or who is not active, is refused by the roster; that refusal refuses the
// invitation, in the engine's own words.
func TestTheEnginesRefusalRefusesAnAccountInvitation(t *testing.T) {
	refusal := errors.New("account_access_refused: this client account has not added you; its owner or one of its managers can")
	eng := &rosterEngine{rosterErr: refusal, groups: accountRoleGroups()}
	svc, audit, _ := newAccountRoleService(t, eng)

	res := svc.IssueUserInvitation(ctxAs(auth.RoleDeveloper), UserInvitation{Email: "kit@example.test", AccountId: "acme", AccountRole: "viewer"})

	requireRefused(t, res, eng, audit, CodePermissionDenied, "account_invitation_role_refused", "identity admin: "+refusal.Error())
}

// An answer about another account than the one asked is not an answer.
func TestARosterOfAnotherAccountIsNotTrusted(t *testing.T) {
	roster := acmeRoster("owner", true, false)
	roster["accountId"] = "other"
	eng := &rosterEngine{roster: roster, groups: accountRoleGroups()}
	svc, audit, _ := newAccountRoleService(t, eng)

	res := svc.IssueUserInvitation(ctxAs("viewer"), UserInvitation{Email: "kit@example.test", AccountId: "acme", AccountRole: "member"})

	requireRefused(t, res, eng, audit, CodePermissionDenied, "account_invitation_role_refused", "")
}

// A CLIENT'S INVITATION GIVES THE CLUSTER ROLE VIEWER, OR A ROLE OF THAT
// ACCOUNT. Any other cluster role would hand the person a cluster-wide authority
// on the say of an account's manager; a role scoped to the account keeps the
// scoped-role path it had (MayAssignRole and the account's membership).
func TestAClientAccountInvitationGivesViewerOrARoleOfThatAccount(t *testing.T) {
	t.Run("a cluster role", func(t *testing.T) {
		eng := &rosterEngine{roster: acmeRoster("owner", false, false), groups: accountRoleGroups()}
		svc, audit, _ := newAccountRoleService(t, eng)

		res := svc.IssueUserInvitation(ctxAs(auth.RoleOwner), UserInvitation{Email: "kit@example.test", Role: "admin", AccountId: "acme", AccountRole: "member"})

		requireRefused(t, res, eng, audit, CodeInvalidArgument, "account_invitation_role_mismatch", "")
	})
	t.Run("a role of that account", func(t *testing.T) {
		roster := acmeRoster("admin", false, false)
		roster["accountId"], roster["groups"] = "org-a", []any{map[string]any{"id": "acct-org-a"}}
		eng := &rosterEngine{roster: roster, groups: accountRoleGroups()}
		svc, _, _ := newAccountRoleService(t, eng)
		installScopedCatalog(t)

		res := svc.IssueUserInvitation(ctxAs(auth.RoleOwner), UserInvitation{Email: "kit@example.test", Role: "org-moderator", AccountId: "org-a", AccountRole: "member"})

		requireMinted(t, res, eng, `role: "org-moderator"`, `groupIds: ["acct-org-a"]`, `accountId: "org-a"`, `accountRole: "member"`)
	})
	t.Run("a role of another account", func(t *testing.T) {
		eng := &rosterEngine{roster: acmeRoster("owner", false, false), groups: accountRoleGroups()}
		svc, audit, _ := newAccountRoleService(t, eng)
		installScopedCatalog(t)

		res := svc.IssueUserInvitation(ctxAs(auth.RoleOwner), UserInvitation{Email: "kit@example.test", Role: "org-moderator", AccountId: "acme", AccountRole: "member"})

		requireRefused(t, res, eng, audit, CodeInvalidArgument, "account_invitation_role_mismatch", "")
	})
}

// THE ACCOUNT'S OWN GROUP IS ADDED, AND EVERY GROUP KEEPS ITS MANAGER'S CHECK.
// The account's roster lists an invitation by its groups, and accepting places
// the person in that group at the role (component/memql
// account_invitation_accept.go); B12's question about a client's groups is
// still asked of the inviter, on this path as on every other.
func TestAClientAccountInvitationJoinsItsOwnGroupAndKeepsTheManagersCheck(t *testing.T) {
	t.Run("added when absent", func(t *testing.T) {
		eng := &rosterEngine{roster: acmeRoster("admin", false, false), groups: accountRoleGroups()}
		svc, _, _ := newAccountRoleService(t, eng)

		res := svc.IssueUserInvitation(ctxAs("viewer"), UserInvitation{Email: "kit@example.test", GroupIds: []string{"acme-reviewers"}, AccountId: "acme", AccountRole: "member"})

		requireMinted(t, res, eng, `groupIds: ["acme-reviewers", "acct-acme"]`)
	})
	t.Run("not its manager", func(t *testing.T) {
		eng := &rosterEngine{
			roster: acmeRoster("admin", false, false), groups: accountRoleGroups(),
			clientAnswers: clientAnswers{accountsNotManaged: map[string]bool{"acme": true}},
		}
		svc, audit, _ := newAccountRoleService(t, eng)

		res := svc.IssueUserInvitation(ctxAs(auth.RoleDeveloper), UserInvitation{Email: "kit@example.test", AccountId: "acme", AccountRole: "member"})

		requireRefused(t, res, eng, audit, CodePermissionDenied, "client_invitation_refused", "")
		require.Equal(t, []string{"acme"}, eng.askedAccount)
	})
	t.Run("a group outside the account needs the cluster's say", func(t *testing.T) {
		// The role the account gave them reaches the account's own groups
		// only, as the Viewer invitation of a client's manager always has.
		eng := &rosterEngine{roster: acmeRoster("admin", false, false), groups: accountRoleGroups()}
		svc, audit, _ := newAccountRoleService(t, eng)

		res := svc.IssueUserInvitation(ctxAs("viewer"), UserInvitation{Email: "kit@example.test", GroupIds: []string{"loose"}, AccountId: "acme", AccountRole: "member"})

		requireRefused(t, res, eng, audit, CodePermissionDenied, "role_cannot_admit", "")
	})
}

// THE PRIMARY ACCOUNT: THE ROLE THE CLUSTER ROLE MEANS. On the primary account a
// person's role is their cluster role (developer, admin, member for user or
// writer, viewer for viewer or reader), so an invitation that names another
// would promise a role the person never gets. Today's MayAssignRole and the
// account's rank rule both apply.
func TestAPrimaryAccountInvitationNamesTheRoleItsClusterRoleMeans(t *testing.T) {
	for _, tc := range []struct {
		name, caller, actorRole, role, accountRole, reason string
	}{
		{"user as member", "owner", "owner", "user", "member", ""},
		{"writer as member", "owner", "owner", "writer", "member", ""},
		{"reader as viewer", "owner", "owner", "reader", "viewer", ""},
		{"developer as developer", "owner", "owner", "developer", "developer", ""},
		{"admin as admin", "owner", "owner", "admin", "admin", ""},
		{"user as admin", "owner", "owner", "user", "admin", "account_invitation_role_mismatch"},
		{"no cluster role", "owner", "owner", "", "viewer", "account_invitation_role_mismatch"},
		{"an owner on the primary account", "owner", "owner", "viewer", "owner", "account_owner_invitation_refused"},
		// The account's rank rule, where the cluster's would let it through.
		{"at the inviter's own role there", "owner", "admin", "admin", "admin", "account_invitation_role_refused"},
		// The cluster's rule, where the account's would let it through.
		{"above the inviter's cluster role", "admin", "owner", "developer", "developer", "role_above_inviter"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := &rosterEngine{roster: selfRoster(tc.actorRole), groups: accountRoleGroups()}
			svc, audit, _ := newAccountRoleService(t, eng)

			res := svc.IssueUserInvitation(ctxAs(auth.Role(tc.caller)), UserInvitation{Email: "kit@example.test", Role: tc.role, AccountId: "self", AccountRole: tc.accountRole})

			if tc.reason != "" {
				require.False(t, res.OK)
				require.Empty(t, eng.minted(), "a refused invitation was minted")
				require.Len(t, audit.events, 1)
				require.Equal(t, tc.reason, audit.events[0].FailureReason, res.ErrorMessage)
				return
			}
			q := requireMinted(t, res, eng, `role: "`+tc.role+`"`, `accountId: "self"`, `accountRole: "`+tc.accountRole+`"`)
			require.NotContains(t, q, "groupIds", "the primary account's place is written at acceptance, not through its group")
		})
	}
}

// ONLY THE PRIMARY OWNER WITHDRAWS AN OWNER INVITATION (D10; open question 6).
// Anybody else able to withdraw it could stop a replacement D10 lets him make at
// any time: the account's own managers, or primary staff the account never
// asked. An ordinary invitation is withdrawn as before, and an invitation that
// cannot be read is not withdrawn on a guess.
func TestOnlyThePrimaryOwnerWithdrawsAnOwnerInvitation(t *testing.T) {
	ownerInvite := map[string]any{"id": "inv-owner", "accountRole": "owner", "accountId": "v1:accounts:account:acme", "status": "pending"}
	revoked := func(eng *rosterEngine) bool { return eng.ran("mutation revokeUserInvitation(") }
	t.Run("not the primary owner", func(t *testing.T) {
		eng := &rosterEngine{roster: acmeRoster("owner", false, false), invitation: ownerInvite}
		svc, audit, _ := newAccountRoleService(t, eng)

		res := svc.RevokeUserInvitation(ctxAs(auth.RoleDeveloper), "inv-owner")

		require.Equal(t, int32(CodePermissionDenied), res.Code, res.ErrorMessage)
		require.Equal(t, "identity admin: only the cluster's owner can withdraw an owner invitation", res.ErrorMessage)
		require.False(t, revoked(eng), "the owner invitation was withdrawn")
		require.Len(t, audit.events, 1)
		require.Equal(t, "account_owner_invitation_refused", audit.events[0].FailureReason)
		require.Len(t, eng.asked, 1)
		require.Equal(t, "acme", eng.asked[0].account)
		require.Equal(t, "v1:identity:user:caller", eng.asked[0].actor.UserId, "the roster is asked as the caller")
	})
	t.Run("the roster refuses", func(t *testing.T) {
		eng := &rosterEngine{rosterErr: errors.New("account_access_refused: this account requires an owner, developer or admin"), invitation: ownerInvite}
		svc, audit, _ := newAccountRoleService(t, eng)

		res := svc.RevokeUserInvitation(ctxAs(auth.RoleAdmin), "inv-owner")

		require.Equal(t, int32(CodePermissionDenied), res.Code, res.ErrorMessage)
		require.False(t, revoked(eng))
		require.Equal(t, "account_owner_invitation_refused", audit.events[0].FailureReason)
	})
	t.Run("the primary owner", func(t *testing.T) {
		eng := &rosterEngine{roster: acmeRoster("", true, true), invitation: ownerInvite}
		svc, _, _ := newAccountRoleService(t, eng)

		res := svc.RevokeUserInvitation(ctxAs(auth.RoleOwner), "inv-owner")

		require.True(t, res.OK, "code=%d %s", res.Code, res.ErrorMessage)
		require.True(t, revoked(eng))
	})
	t.Run("an ordinary invitation", func(t *testing.T) {
		eng := &rosterEngine{invitation: map[string]any{"id": "inv-plain", "accountId": "v1:accounts:account:acme", "status": "pending"}}
		svc, _, _ := newAccountRoleService(t, eng)

		res := svc.RevokeUserInvitation(ctxAs(auth.RoleDeveloper), "inv-plain")

		require.True(t, res.OK, "code=%d %s", res.Code, res.ErrorMessage)
		require.True(t, revoked(eng))
		require.Empty(t, eng.asked, "an ordinary invitation asks nothing about its account")
		require.True(t, eng.originOf(t, "query invitationById(").IsInternal())
	})
	t.Run("the invitation could not be read", func(t *testing.T) {
		eng := &rosterEngine{readErr: errors.New("database unavailable")}
		svc, audit, _ := newAccountRoleService(t, eng)

		res := svc.RevokeUserInvitation(ctxAs(auth.RoleOwner), "inv-owner")

		require.False(t, res.OK)
		require.Equal(t, int32(CodeInternal), res.Code)
		require.False(t, revoked(eng))
		require.Equal(t, identity.AuditOutcomeFailure, audit.events[0].Outcome)
		require.Equal(t, "invitation_read_failed", audit.events[0].FailureReason)
	})
}

// AN OWNER INVITATION IS THE DEPLOYMENT'S TO FILE AND WITHDRAW. It records a
// client account, so the client boundary would refuse the primary owner every
// write of it under an account that has removed him, and the read of that
// account's own group, which is when D10 matters most; the deployment does
// them once the gate and canReplaceOwner have decided it
// (ownerInvitationContext), with the primary owner still its inviter. Every
// other invitation is read and written as its inviter, so the boundary keeps
// judging them, and a withdrawal reads the row as the deployment so an owner
// invitation the caller cannot see is never withdrawn as an ordinary one. The
// real engine's half is component/identity/invitation's
// TestThePrimaryOwnerInvitesANewOwnerFromOutsideTheAccount.
func TestAnOwnerInvitationIsFiledAndWithdrawnByTheDeployment(t *testing.T) {
	t.Run("an owner invitation", func(t *testing.T) {
		eng := &rosterEngine{roster: acmeRoster("", true, false), groups: accountRoleGroups()}
		svc, _, _ := newAccountRoleService(t, eng)

		res := svc.IssueUserInvitation(ctxAs(auth.RoleOwner), UserInvitation{Email: "kit@example.test", AccountId: "acme", AccountRole: "owner"})

		requireMinted(t, res, eng, `inviterId: "v1:identity:user:caller"`, `accountRole: "owner"`)
		requireTheDeployment(t, eng, "query groupById(")
		requireTheDeployment(t, eng, "mutation createUserInvitation(")
		requireTheDeployment(t, eng, "mutation recordUserInvitationDelivery(")
		require.Equal(t, "v1:identity:user:caller", eng.asked[0].actor.UserId, "the roster is still asked as the caller")
	})
	t.Run("any other account-role invitation", func(t *testing.T) {
		eng := &rosterEngine{roster: acmeRoster("admin", false, false), groups: accountRoleGroups()}
		svc, _, _ := newAccountRoleService(t, eng)

		res := svc.IssueUserInvitation(ctxAs("viewer"), UserInvitation{Email: "kit@example.test", AccountId: "acme", AccountRole: "member"})

		requireMinted(t, res, eng, `accountRole: "member"`)
		requireTheCaller(t, eng, "query groupById(")
		requireTheCaller(t, eng, "mutation createUserInvitation(")
		requireTheCaller(t, eng, "mutation recordUserInvitationDelivery(")
	})
	t.Run("withdrawing an owner invitation", func(t *testing.T) {
		eng := &rosterEngine{roster: acmeRoster("", true, true), invitation: map[string]any{"id": "inv-owner", "accountRole": "owner", "accountId": "acme"}}
		svc, _, _ := newAccountRoleService(t, eng)

		res := svc.RevokeUserInvitation(ctxAs(auth.RoleOwner), "inv-owner")

		require.True(t, res.OK, "code=%d %s", res.Code, res.ErrorMessage)
		requireTheDeployment(t, eng, "query invitationById(")
		requireTheDeployment(t, eng, "mutation revokeUserInvitation(")
	})
	t.Run("withdrawing any other invitation", func(t *testing.T) {
		eng := &rosterEngine{invitation: map[string]any{"id": "inv-plain", "accountRole": "member", "accountId": "acme"}}
		svc, _, _ := newAccountRoleService(t, eng)

		res := svc.RevokeUserInvitation(ctxAs(auth.RoleOwner), "inv-plain")

		require.True(t, res.OK, "code=%d %s", res.Code, res.ErrorMessage)
		requireTheDeployment(t, eng, "query invitationById(")
		requireTheCaller(t, eng, "mutation revokeUserInvitation(")
	})
}

// AN OWNER INVITATION'S SKIP IS ITS OWN GROUP ALONE. validateInvitationGroups
// spares the manager's check one group: the account's own group of the account
// an Owner invitation is for, by its id, its account and its kind. An Owner
// invitation carries no other group (decideAccountInvitation), so the issue
// path cannot reach the narrowness; this holds it where it is written: a custom
// group of the same account, and a group at that id that is not the account's
// own, are still asked about.
func TestOnlyAnOwnerInvitationsOwnGroupSkipsTheManagersCheck(t *testing.T) {
	refuses := clientAnswers{accountsNotManaged: map[string]bool{"acme": true}}
	for _, tc := range []struct {
		name    string
		groups  []map[string]any
		carries []string
		refused bool
	}{
		{"the account's own group", accountRoleGroups(), []string{"acct-acme"}, false},
		{"a custom group of the account", accountRoleGroups(), []string{"acme-reviewers"}, true},
		{"a group at that id that is not its own", []map[string]any{group("acct-acme", "acme", "custom", "active")}, []string{"acct-acme"}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := &rosterEngine{groups: tc.groups, clientAnswers: refuses}
			svc, _, _ := newAccountRoleService(t, eng)

			_, reason, err := svc.validateInvitationGroups(ctxAs(auth.RoleOwner), tc.carries, auth.RoleRank(auth.RoleOwner), "viewer", "acme")

			if tc.refused {
				require.Error(t, err)
				require.Equal(t, "client_invitation_refused", reason)
				require.Equal(t, []string{"acme"}, eng.askedAccount)
				return
			}
			require.NoError(t, err)
			require.Empty(t, eng.askedAccount)
		})
	}
}
