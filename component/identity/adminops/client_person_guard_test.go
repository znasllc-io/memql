package adminops

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/identity"
	memqlengine "github.com/znasllc-io/memql/component/memql"
)

// A CLIENT ACCOUNT'S PEOPLE ARE ITS MANAGERS' TO LET IN (client approval
// design, step 1, "The other ways in are closed in this step too").
//
// An enrolment link registers a passkey as the person it names, a recovery
// key signs in as them, and resetting their sign-in policy turns sign-in
// links back on for their mailbox: each hands whoever holds it a way in as
// that person, and so into every client account they are in. And an
// invitation into a client's group is a way of putting somebody into that
// account. So for a client account's person, or a client account's group, the
// caller must be a manager of that account. The engine decides who manages
// what (component/memql/client_boundary.go); these tests hold its answers
// fixed (clientAnswers) and pin what the service does with each one.

// credentialOperations is every write that hands somebody a way to sign in as
// a named person, with the action its audit event is written under.
var credentialOperations = []struct {
	name   string
	action string
	call   func(*Service, context.Context) Result
}{
	{"issue_enrolment_link", "enrolment_link_issued", func(s *Service, ctx context.Context) Result {
		return s.IssueEnrolmentLink(ctx, EnrolmentLink{UserId: "v1:identity:user:target"})
	}},
	{"rotate_recovery_key", "recovery_key_rotated", func(s *Service, ctx context.Context) Result {
		return s.RotateRecoveryKey(ctx, "v1:identity:user:target")
	}},
	{"reset_sign_in_policy", "sign_in_policy_reset_by_admin", func(s *Service, ctx context.Context) Result {
		return s.ResetSignInPolicy(ctx, "v1:identity:user:target")
	}},
}

// clientGuardService is a service whose engine answers the target read with a
// Member (below every caller here, so the rank checks pass) and answers about
// client accounts as the case says.
func clientGuardService(t *testing.T, answers clientAnswers) (*Service, *rankGuardEngine, *capturingAudit) {
	t.Helper()
	eng := &rankGuardEngine{targetRole: "writer", clientAnswers: answers}
	audit := &capturingAudit{}
	svc, err := New(&Service{
		Engine:          eng,
		Audit:           audit,
		IdentityBaseURL: func(context.Context) string { return "https://identity.example.test" },
	})
	require.NoError(t, err)
	return svc, eng, audit
}

// noClientAnswers is an engine that cannot say anything about client
// accounts: it runs statements and nothing else.
type noClientAnswers struct{ inner identity.EngineExecutor }

func (e noClientAnswers) Execute(ctx context.Context, q string) (*memqlengine.ExecuteResult, error) {
	return e.inner.Execute(ctx, q)
}

// requireNothingIssued: a refused call wrote nothing, returned no credential
// and wrote exactly one audit event, the refusal, for the named person.
func requireNothingIssued(t *testing.T, res Result, writes []string, audit *capturingAudit, action, reason string, outcome identity.AuditOutcome) {
	t.Helper()
	require.False(t, res.OK)
	require.Empty(t, res.EnrolmentURL, "a refused call handed back an enrolment link")
	require.Empty(t, res.RecoveryKey, "a refused call handed back a recovery key")
	require.Empty(t, writes, "a refused call still wrote")
	require.Len(t, audit.events, 1)
	ev := audit.events[0]
	require.Equal(t, action, ev.Action)
	require.Equal(t, reason, ev.FailureReason)
	require.Equal(t, outcome, ev.Outcome)
	require.Equal(t, "v1:identity:user:target", ev.TargetId)
	require.Equal(t, ev.CorrelationId, res.AuditEventId)
}

func TestMintingForAClientsPersonNeedsTheirAccountsManager(t *testing.T) {
	for _, caller := range []auth.Role{auth.RoleOwner, auth.RoleAdmin, auth.RoleDeveloper} {
		for _, op := range credentialOperations {
			t.Run(string(caller)+"/"+op.name+"/not their manager", func(t *testing.T) {
				svc, eng, audit := clientGuardService(t, clientAnswers{personNotManaged: true})

				res := op.call(svc, ctxAs(caller))

				require.Equal(t, int32(CodePermissionDenied), res.Code, res.ErrorMessage)
				require.Equal(t, "identity admin: that person belongs to a client account, and only that account's managers can do this for them", res.ErrorMessage)
				requireNothingIssued(t, res, eng.writes, audit, op.action, "client_account_not_managed", identity.AuditOutcomeBlocked)
				require.Equal(t, []string{"v1:identity:user:target"}, eng.askedPerson, "the engine was asked about the person the call names")
			})
			t.Run(string(caller)+"/"+op.name+"/their manager", func(t *testing.T) {
				svc, eng, audit := clientGuardService(t, clientAnswers{})

				res := op.call(svc, ctxAs(caller))

				require.True(t, res.OK, "code=%d %s", res.Code, res.ErrorMessage)
				require.NotEmpty(t, eng.writes, "a manager's call reaches the write")
				require.Len(t, audit.events, 1)
				require.Equal(t, identity.AuditOutcomeSuccess, audit.events[0].Outcome)
				require.Equal(t, []string{"v1:identity:user:target"}, eng.askedPerson)
			})
		}
	}
}

// A read that failed is not "in no client account": the answer the guard
// needs is missing, so nothing is minted, and an engine that cannot answer at
// all is refused the same way. Never opened by a missing answer.
func TestAnUnreadableAccountMintsNothing(t *testing.T) {
	for _, op := range credentialOperations {
		t.Run(op.name+"/the read failed", func(t *testing.T) {
			svc, eng, audit := clientGuardService(t, clientAnswers{personErr: errors.New("database unavailable")})

			res := op.call(svc, ctxAs(auth.RoleOwner))

			require.Equal(t, int32(CodeFailedPrecondition), res.Code, res.ErrorMessage)
			requireNothingIssued(t, res, eng.writes, audit, op.action, "client_account_unreadable", identity.AuditOutcomeFailure)
		})
		t.Run(op.name+"/the engine cannot say", func(t *testing.T) {
			svc, eng, audit := clientGuardService(t, clientAnswers{})
			svc.Engine = noClientAnswers{inner: eng}

			res := op.call(svc, ctxAs(auth.RoleOwner))

			require.Equal(t, int32(CodeFailedPrecondition), res.Code, res.ErrorMessage)
			requireNothingIssued(t, res, eng.writes, audit, op.action, "client_account_unreadable", identity.AuditOutcomeFailure)
		})
	}
}

// An invitation carrying a client account's group puts its recipient in that
// account when they accept, so it is the account's managers' to send: the
// account's own group and a custom group tied to it alike. A group of no
// account and the primary account's group are judged as before, without the
// question. Every invitation names its account (client approval, Task E1): an
// invitation carrying the account's own group names it by that group, and the
// others name it, the client for its custom group and the primary account for
// a group of none.
//
// WHAT THE REFUSED CASES PIN (review R4, finding 9). Since every invitation is
// decided by the roster first (decideAccountInvitation), a primary person the
// account does not hold at Admin or above is refused by the role rule before
// any group is read (account_invitation_role_refused;
// TestAnInvitationCannotGiveARoleAtOrAboveTheInvitersOwn). The roster here
// answers the caller's cluster role, an owner's, so these cases reach the group
// check with the engine's account answer saying the opposite: the state a read
// that fails between the roster and this check produces, or an engine that
// cannot answer. They pin that the second question still refuses then, rather
// than a refusal a person outside the account meets first.
func TestAnInvitationIntoAClientsGroupNeedsItsManager(t *testing.T) {
	groups := []map[string]any{
		group("acct-client", "client", "account", "active"),
		group("client-reviewers", "client", "custom", "active"),
		group("loose", "", "custom", "active"),
		group("acct-self", "self", "account", "active"),
	}
	refusesClient := clientAnswers{accountsNotManaged: map[string]bool{"client": true}}
	for _, tc := range []struct {
		name    string
		account string
		carries []string
		answers clientAnswers
		hooked  bool
		refused bool
		asked   []string
	}{
		{name: "the client's own group, not its manager", carries: []string{"acct-client"}, answers: refusesClient, hooked: true, refused: true, asked: []string{"client"}},
		{name: "a custom group of the client, not its manager", account: "client", carries: []string{"client-reviewers"}, answers: refusesClient, hooked: true, refused: true, asked: []string{"client"}},
		{name: "behind a group that needs no manager", carries: []string{"loose", "acct-client"}, answers: refusesClient, hooked: true, refused: true, asked: []string{"client"}},
		{name: "the client's own group, its manager", carries: []string{"acct-client", "client-reviewers"}, hooked: true, asked: []string{"client", "client"}},
		{name: "a group of no account", account: "self", carries: []string{"loose"}, answers: refusesClient, hooked: true},
		{name: "the primary account's group", carries: []string{"acct-self"}, answers: refusesClient, hooked: true},
		{name: "the client's group, an engine that cannot say", carries: []string{"acct-client"}, refused: true},
		{name: "a group of no account, an engine that cannot say", account: "self", carries: []string{"loose"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := &membershipEngine{groups: groups, clientAnswers: tc.answers}
			svc, audit := newMembershipService(t, eng)
			if !tc.hooked {
				svc.Engine = noClientAnswers{inner: eng}
			}

			res := svc.IssueUserInvitation(ctxAs(auth.RoleOwner), UserInvitation{
				Email: "invitee@example.test", Role: "reader", GroupIds: tc.carries, AccountId: tc.account,
			})

			require.Equal(t, tc.asked, eng.askedAccount, "the engine is asked about a client account's groups only")
			if tc.refused {
				require.Equal(t, int32(CodePermissionDenied), res.Code, res.ErrorMessage)
				require.Equal(t, "identity admin: only a manager of that client account can invite into its groups", res.ErrorMessage)
				require.Len(t, audit.events, 1)
				require.Equal(t, "client_invitation_refused", audit.events[0].FailureReason)
				require.Equal(t, identity.AuditOutcomeBlocked, audit.events[0].Outcome)
				require.False(t, eng.wrote("mutation createUserInvitation"), "a refused invitation was minted")
				return
			}
			require.NotEqual(t, int32(CodePermissionDenied), res.Code, res.ErrorMessage)
			require.True(t, eng.wrote("mutation createUserInvitation"), "the invitation is minted as before; queries=%v", eng.queries)
		})
	}
}
