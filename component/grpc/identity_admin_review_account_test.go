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
)

// identity_admin_review_account_test.go -- the stream hands the account and
// role an approval names to adminops unchanged (client approval, Task E3). A
// field dropped here would approve into no account with no error anywhere.

type pendingRequest struct{}

func (pendingRequest) WithAccessRequestGate(ctx context.Context, _ string, run func(context.Context) error) error {
	return run(ctx)
}

func (pendingRequest) ReadAccessRequest(context.Context, string) (*identity.AccessRequestRow, error) {
	return &identity.AccessRequestRow{ID: "req-1", Email: "kit@example.test", Status: "pending"}, nil
}

func TestTheReviewRequestCarriesTheAccountAndItsRole(t *testing.T) {
	eng := &invitationAccountEngine{}
	svc, err := adminops.New(&adminops.Service{
		Engine: eng, Audit: discardIdentityAudit{}, AccessRequests: pendingRequest{},
		IdentityBaseURL: func(context.Context) string { return "https://identity.example.test" },
	})
	require.NoError(t, err)
	logger := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
	stream := newCaptureStream(t)
	session := &streamSession{
		service: &service{identityAdminHandler: svc, logger: logger}, stream: stream, logger: logger,
		access:       &auth.AccessContext{UserId: "v1:identity:user:acme-owner", Role: auth.Role("owner"), PrimaryEmail: "owner@acme.test"},
		accessLoaded: true,
	}
	msg := &memqlv1.IdentityAdminMsg{RequestId: "r-1", Request: &memqlv1.IdentityAdminMsg_ReviewAccessRequest{
		ReviewAccessRequest: &memqlv1.ReviewAccessRequestRequest{RequestId: "req-1", Decision: "approve", AccountId: "acme", AccountRole: "admin"}}}
	envelope := &memqlv1.MemqlClientMessage{MessageId: "r-1", Payload: &memqlv1.MemqlClientMessage_IdentityAdmin{IdentityAdmin: msg}}
	require.NoError(t, session.handleIdentityAdmin(envelope, msg))

	reply := stream.lastSent().GetIdentityAdminResult()
	require.NotNil(t, reply)
	require.True(t, reply.GetOk(), "code=%d %s", reply.GetErrorCode(), reply.GetErrorMessage())
	minted := eng.minted()
	require.Contains(t, minted, `accountId: "acme"`)
	require.Contains(t, minted, `accountRole: "admin"`)
	approved := false
	for _, q := range eng.queries {
		approved = approved || strings.HasPrefix(q, "mutation approveAccessRequest(")
	}
	require.True(t, approved)
}
