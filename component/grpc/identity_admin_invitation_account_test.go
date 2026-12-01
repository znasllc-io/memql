package memql

import (
	"context"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/adminops"
	memqlengine "github.com/znasllc-io/memql/component/memql"
)

// identity_admin_invitation_account_test.go -- the stream hands the account
// and the role an invitation names to adminops unchanged (client approval
// design, steps 2 and 4; Task C3). The rules are adminops'; this is the seam a
// shell crosses, and a field dropped here would issue an ordinary invitation
// where the inviter asked for an owner one, with no error anywhere.

// invitationAccountEngine answers the reads issuing an invitation into acme
// makes: the roster of acme (its reader is acme's own owner), acme's own group,
// and no person at any address. Every write is recorded and accepted.
type invitationAccountEngine struct{ queries []string }

func (e *invitationAccountEngine) Execute(_ context.Context, q string) (*memqlengine.ExecuteResult, error) {
	e.queries = append(e.queries, q)
	switch {
	case strings.HasPrefix(q, "builtin accountAccess("):
		return memqlengine.NewResultWithOutput([]any{map[string]any{
			"accountId": "acme", "accountName": "Acme", "actorRole": "owner", "canReplaceOwner": false,
			"groups": []any{map[string]any{"id": "acct-acme"}},
		}}), nil
	case strings.HasPrefix(q, "query groupById("):
		return memqlengine.NewResultWithOutput([]any{map[string]any{
			"id": "acct-acme", "name": "Acme", "accountId": "acme", "kind": "account", "status": "active",
		}}), nil
	case strings.HasPrefix(q, "query userByEmail("):
		return memqlengine.NewResultWithOutput([]any{}), nil
	}
	return nil, nil
}

// MayManageClientAccount is the engine's answer to B12's manager check
// (validateInvitationGroups): acme's owner manages acme. A double without it is
// an engine that cannot tell, and the service refuses rather than guess.
func (e *invitationAccountEngine) MayManageClientAccount(context.Context, string) bool { return true }

func (e *invitationAccountEngine) minted() string {
	for _, q := range e.queries {
		if strings.HasPrefix(q, "mutation createUserInvitation(") {
			return q
		}
	}
	return ""
}

type discardIdentityAudit struct{}

func (discardIdentityAudit) Log(context.Context, identity.AuditEvent) {}

// issueInvitationOverTheStream sends one IssueUserInvitationRequest through
// handleIdentityAdmin, as the session of acme's owner, a client's own person
// (a viewer of the cluster, whose authority is the role acme gave them), and
// returns the reply.
func issueInvitationOverTheStream(t *testing.T, eng *invitationAccountEngine, request *memqlv1.IssueUserInvitationRequest) *memqlv1.IdentityAdminResult {
	t.Helper()
	svc, err := adminops.New(&adminops.Service{
		Engine: eng,
		Audit:  discardIdentityAudit{},
		IdentityBaseURL: func(context.Context) string {
			return "https://identity.example.test"
		},
	})
	require.NoError(t, err)
	logger := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
	stream := newCaptureStream(t)
	session := &streamSession{
		service:      &service{identityAdminHandler: svc, logger: logger},
		stream:       stream,
		logger:       logger,
		access:       &auth.AccessContext{UserId: "v1:identity:user:acme-owner", Role: auth.Role("viewer"), PrimaryEmail: "owner@acme.test"},
		accessLoaded: true,
	}
	msg := &memqlv1.IdentityAdminMsg{RequestId: "issue-1", Request: &memqlv1.IdentityAdminMsg_IssueUserInvitation{IssueUserInvitation: request}}
	envelope := &memqlv1.MemqlClientMessage{MessageId: "issue-1", Payload: &memqlv1.MemqlClientMessage_IdentityAdmin{IdentityAdmin: msg}}
	require.NoError(t, session.handleIdentityAdmin(envelope, msg))
	reply := stream.lastSent().GetIdentityAdminResult()
	require.NotNil(t, reply, "no IdentityAdminResult was sent")
	return reply
}

func TestTheIssueRequestCarriesTheAccountAndItsRole(t *testing.T) {
	t.Run("named", func(t *testing.T) {
		eng := &invitationAccountEngine{}

		reply := issueInvitationOverTheStream(t, eng, &memqlv1.IssueUserInvitationRequest{
			Email: "kit@example.test", AccountId: "acme", AccountRole: "admin",
		})

		require.True(t, reply.GetOk(), "code=%d %s", reply.GetErrorCode(), reply.GetErrorMessage())
		require.NotEmpty(t, reply.GetInvitationUrl())
		minted := eng.minted()
		require.Contains(t, minted, `accountId: "acme"`)
		require.Contains(t, minted, `accountRole: "admin"`)
		require.Contains(t, minted, `groupIds: ["acct-acme"]`)
	})
	t.Run("named by the account's own group", func(t *testing.T) {
		// The People tab's invitation: the account's own group and nothing
		// else, from which the account is read, at Viewer (Task E1).
		eng := &invitationAccountEngine{}

		reply := issueInvitationOverTheStream(t, eng, &memqlv1.IssueUserInvitationRequest{Email: "kit@example.test", GroupIds: []string{"acct-acme"}})

		require.True(t, reply.GetOk(), "code=%d %s", reply.GetErrorCode(), reply.GetErrorMessage())
		require.Contains(t, eng.minted(), `accountId: "acme"`, "the account its own group names")
		require.Contains(t, eng.minted(), `accountRole: "viewer"`)
	})
	t.Run("a role and no account", func(t *testing.T) {
		// Every invitation names its account (Task E1); a role in one names
		// none, and the reply says which choice is missing.
		eng := &invitationAccountEngine{}

		reply := issueInvitationOverTheStream(t, eng, &memqlv1.IssueUserInvitationRequest{Email: "kit@example.test", AccountRole: "admin"})

		require.False(t, reply.GetOk())
		require.Equal(t, int32(adminops.CodeInvalidArgument), reply.GetErrorCode(), reply.GetErrorMessage())
		require.Equal(t, "identity admin: choose the account this person joins", reply.GetErrorMessage())
		require.Empty(t, eng.minted())
	})
}
