package adminops

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/identity"
)

// access_request_account_test.go -- approving an access request names the
// account and the role in it (client approval, Task E3). The access rules are
// C3's, in IssueUserInvitation; these cases hold only that the two choices
// reach it, and that its refusal leaves the request pending.

// pendingRequests is the access-request store of one pending request. The gate
// only runs the review, as the database's advisory lock does in production.
type pendingRequests struct{ row identity.AccessRequestRow }

func (p *pendingRequests) WithAccessRequestGate(ctx context.Context, _ string, run func(context.Context) error) error {
	return run(ctx)
}

func (p *pendingRequests) ReadAccessRequest(context.Context, string) (*identity.AccessRequestRow, error) {
	return &p.row, nil
}

func reviewService(t *testing.T, eng *rosterEngine) (*Service, *capturingAudit) {
	t.Helper()
	svc, audit, _ := newAccountRoleService(t, eng)
	svc.AccessRequests = &pendingRequests{row: identity.AccessRequestRow{ID: "req-1", Email: "kit@example.test", Name: "Kit", Status: "pending"}}
	return svc, audit
}

func TestAnApprovalIssuesAnInvitationIntoTheChosenAccount(t *testing.T) {
	eng := &rosterEngine{roster: acmeRoster("owner", false, false), groups: accountRoleGroups()}
	svc, _ := reviewService(t, eng)

	res := svc.ReviewAccessRequest(ctxAs(auth.RoleOwner), AccessRequestReview{RequestID: "req-1", Decision: "approve", AccountId: "acme", AccountRole: "admin"})

	requireMinted(t, res, eng, `accountId: "acme"`, `accountRole: "admin"`, `groupIds: ["acct-acme"]`)
	require.True(t, eng.ran("mutation approveAccessRequest("), "the request was marked approved")
}

// An approval names the account the person joins, as every invitation does
// (Task E1): one that names none is refused, and the request stays pending for
// a review that names one.
func TestAnApprovalNamingNoAccountIsRefused(t *testing.T) {
	eng := &rosterEngine{roster: acmeRoster("owner", false, false), groups: accountRoleGroups()}
	svc, audit := reviewService(t, eng)

	res := svc.ReviewAccessRequest(ctxAs(auth.RoleOwner), AccessRequestReview{RequestID: "req-1", Decision: "approve", Role: "admin"})

	require.False(t, res.OK)
	require.Equal(t, int32(CodeInvalidArgument), res.Code, res.ErrorMessage)
	require.Equal(t, "identity admin: choose the account this person joins", res.ErrorMessage)
	require.Empty(t, eng.minted())
	require.False(t, eng.ran("builtin accountAccess("), "nothing is asked about an account nobody named")
	require.False(t, eng.ran("mutation approveAccessRequest("), "the request stays pending")
	require.Equal(t, "account_required", lastInvitationEvent(t, audit).FailureReason)
	for _, ev := range audit.events {
		require.NotEqual(t, "access_request_approved", ev.Action)
	}
}

func TestAnApprovalAboveTheReviewersRoleThereIsRefused(t *testing.T) {
	eng := &rosterEngine{roster: acmeRoster("admin", false, false), groups: accountRoleGroups()}
	svc, audit := reviewService(t, eng)

	res := svc.ReviewAccessRequest(ctxAs(auth.RoleOwner), AccessRequestReview{RequestID: "req-1", Decision: "approve", AccountId: "acme", AccountRole: "admin"})

	require.False(t, res.OK)
	require.Equal(t, int32(CodePermissionDenied), res.Code, res.ErrorMessage)
	require.Empty(t, eng.minted())
	require.False(t, eng.ran("mutation approveAccessRequest("), "a refused approval leaves the request pending")
	require.False(t, eng.ran("mutation rejectAccessRequest("))
	for _, ev := range audit.events {
		require.NotEqual(t, "access_request_approved", ev.Action)
	}
}
