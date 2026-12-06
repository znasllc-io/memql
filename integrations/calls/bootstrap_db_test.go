package calls

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	callrules "github.com/znasllc-io/memql/component/calls"
)

func bootstrapTestRequest(cw *callWorld, key string) callrules.AgentRequest {
	grant := delegationTestRequest(cw)
	grant.Label = "Junior developer interviewer"
	grant.Scopes = []string{"read", "host", "schedule", "skills_read", "skills_control", "message", "invite"}
	grant.InvitationRecipients = []string{"candidate@example.test"}
	grant.SkillVersions = []callrules.SkillVersionAuthority{{SkillID: "structured-interview", Version: 1}}
	return callrules.AgentRequest{
		Action: "bootstrap", Name: "Kimi Code", IdempotencyKey: key,
		Proposal: &callrules.AgentProposalRequest{
			Label: "Junior developer interview", Grant: grant,
			SkillID: "structured-interview", SkillVersion: 1,
			Participants: []callrules.ProposalParticipant{{Label: "Candidate", RoleID: "candidate", Email: "candidate@example.test"}},
		},
	}
}

func bootstrapStatus(t *testing.T, svc *Service, cw *callWorld, credential string) callrules.AgentProposal {
	t.Helper()
	result, err := svc.Agent(context.Background(), cw.ref, credential, callrules.AgentRequest{Action: "bootstrap_status"})
	require.NoError(t, err)
	return result.(callrules.AgentProposal)
}

func TestBootstrapDatabaseOwnerApprovalActivatesPendingCredential(t *testing.T) {
	cw, owner, _ := commerceFixture(t, "bootstrap-approval")
	if cw == nil {
		return
	}
	cleanupDelegationTestRows(t, cw)
	commerceVerified(t, cw, owner)
	ctx := context.Background()
	req := bootstrapTestRequest(cw, "bootstrap-interview-0001")
	result, err := cw.svc.Agent(ctx, cw.ref, "", req)
	require.NoError(t, err)
	created := result.(callrules.AgentBootstrapResult)
	require.Equal(t, "pending", created.Proposal.Status)
	require.True(t, created.Proposal.Bootstrap)
	require.Equal(t, "Kimi Code", created.Proposal.RequestingAgent)
	require.Contains(t, created.Proposal.ApprovalPath, created.Proposal.ID)
	require.NotEmpty(t, created.Credential)
	require.Equal(t, 2000, created.PollAfterMs)

	_, err = cw.svc.Agent(ctx, cw.ref, created.Credential, callrules.AgentRequest{Action: "authority"})
	require.ErrorIs(t, err, callrules.ErrNoSession)
	require.Equal(t, "pending", bootstrapStatus(t, cw.svc, cw, created.Credential).Status)

	reviewed, err := cw.svc.Delegation(ctx, cw.ref, owner.result.Session.Token, &callrules.DelegationRequest{Action: "proposal_review", ProposalID: created.Proposal.ID})
	require.NoError(t, err)
	require.Equal(t, created.Proposal.ID, reviewed.Proposal.ID)
	other := accountRegister(t, cw, newSoftwareAuthenticator(t))
	commerceVerified(t, cw, other)

	approved, err := cw.svc.Delegation(ctx, cw.ref, owner.result.Session.Token, &callrules.DelegationRequest{Action: "proposal_approve", ProposalID: created.Proposal.ID, ReviewDigest: created.Proposal.ReviewDigest})
	require.NoError(t, err)
	require.Equal(t, "approved", approved.Proposal.Status)
	require.Len(t, approved.Grants, 1)
	require.Equal(t, "approved", bootstrapStatus(t, cw.svc, cw, created.Credential).Status)

	authority, err := cw.svc.Agent(ctx, cw.ref, created.Credential, callrules.AgentRequest{Action: "authority"})
	require.NoError(t, err)
	grant := authority.(callrules.AgentAuthority).Grant
	require.Equal(t, "Junior developer interviewer", grant.Label)
	require.Equal(t, 1, grant.ApprovalRevision)
	stored, err := cw.svc.store.delegation(ctx, cw.owner, "", grant.ID)
	require.NoError(t, err)
	require.Equal(t, owner.result.Account.KeyID, stored.KeyID)
	require.Contains(t, grant.Scopes, "skills_control")

	_, err = cw.svc.Delegation(ctx, cw.ref, other.result.Session.Token, &callrules.DelegationRequest{Action: "proposal_review", ProposalID: created.Proposal.ID})
	require.ErrorIs(t, err, callrules.ErrNotFound)
	_, err = cw.svc.Delegation(ctx, cw.ref, owner.result.Session.Token, &callrules.DelegationRequest{Action: "proposal_approve", ProposalID: created.Proposal.ID, ReviewDigest: created.Proposal.ReviewDigest})
	require.ErrorContains(t, err, "proposal_not_pending")

	replayed, err := cw.svc.Agent(ctx, cw.ref, "", req)
	require.NoError(t, err)
	require.Equal(t, created.Credential, replayed.(callrules.AgentBootstrapResult).Credential)
	require.Equal(t, created.Proposal.ID, replayed.(callrules.AgentBootstrapResult).Proposal.ID)
	changed := req
	changed.Name = "Another client"
	_, err = cw.svc.Agent(ctx, cw.ref, "", changed)
	require.ErrorContains(t, err, "idempotency_conflict")
}

func TestBootstrapDatabaseInventoryIsBoundedAndReclaimsExpired(t *testing.T) {
	cw, _, _ := commerceFixture(t, "bootstrap-inventory")
	if cw == nil {
		return
	}
	cleanupDelegationTestRows(t, cw)
	ctx := context.Background()
	for index := 0; index < bootstrapInventoryLimit; index++ {
		_, err := cw.svc.Agent(ctx, cw.ref, "", bootstrapTestRequest(cw, fmt.Sprintf("bootstrap-inventory-%04d", index)))
		require.NoError(t, err)
	}
	_, err := cw.svc.Agent(ctx, cw.ref, "", bootstrapTestRequest(cw, "bootstrap-overflow-0001"))
	require.ErrorContains(t, err, "bootstrap_limit")
	cw.clock.Advance(31 * time.Minute)
	_, err = cw.svc.Agent(ctx, cw.ref, "", bootstrapTestRequest(cw, "bootstrap-reclaim-0001"))
	require.NoError(t, err)
	inventory, err := cw.svc.store.bootstraps(ctx, cw.owner, "", cw.site)
	require.NoError(t, err)
	require.Len(t, inventory, bootstrapInventoryLimit)
}

func TestBootstrapDatabaseRejectionAndPortraitApproval(t *testing.T) {
	cw, owner, _ := commerceFixture(t, "bootstrap-portrait")
	if cw == nil {
		return
	}
	cleanupDelegationTestRows(t, cw)
	portraitCleanup(t, cw)
	storage := &portraitTestStorage{}
	cw.svc = cw.svc.WithPortraitStorage(storage)
	commerceVerified(t, cw, owner)
	ctx := context.Background()
	req := bootstrapTestRequest(cw, "bootstrap-with-portrait-0001")
	req.PortraitData = portraitSource(t, 42)
	result, err := cw.svc.Agent(ctx, cw.ref, "", req)
	require.NoError(t, err)
	created := result.(callrules.AgentBootstrapResult)
	require.NotNil(t, created.Proposal.Portrait)
	require.NotEmpty(t, created.Proposal.Grant.PortraitDigest)
	reviewed, err := cw.svc.Delegation(ctx, cw.ref, owner.result.Session.Token, &callrules.DelegationRequest{Action: "proposal_review", ProposalID: created.Proposal.ID})
	require.NoError(t, err)
	require.NotNil(t, reviewed.Proposal.Portrait)
	require.NotEmpty(t, reviewed.Proposal.Portrait.Data)

	approved, err := cw.svc.Delegation(ctx, cw.ref, owner.result.Session.Token, &callrules.DelegationRequest{Action: "proposal_approve", ProposalID: created.Proposal.ID, ReviewDigest: created.Proposal.ReviewDigest})
	require.NoError(t, err)
	require.NotEmpty(t, approved.Grants[0].PortraitID)
	require.NotZero(t, storage.puts)
	image, err := cw.svc.Portrait(ctx, callrules.Session{Site: cw.ref, Token: owner.result.Session.Token}, approved.Grants[0].PortraitID)
	require.NoError(t, err)
	require.Equal(t, approved.Grants[0].PortraitDigest, callrules.PortraitContentDigest(image.Data))

	rejectedRequest := bootstrapTestRequest(cw, "bootstrap-rejected-0001")
	rejectedResult, err := cw.svc.Agent(ctx, cw.ref, "", rejectedRequest)
	require.NoError(t, err)
	rejected := rejectedResult.(callrules.AgentBootstrapResult)
	_, err = cw.svc.Delegation(ctx, cw.ref, owner.result.Session.Token, &callrules.DelegationRequest{Action: "proposal_reject", ProposalID: rejected.Proposal.ID, ReviewDigest: rejected.Proposal.ReviewDigest})
	require.NoError(t, err)
	require.Equal(t, "rejected", bootstrapStatus(t, cw.svc, cw, rejected.Credential).Status)
	_, err = cw.svc.Agent(ctx, cw.ref, rejected.Credential, callrules.AgentRequest{Action: "authority"})
	require.ErrorIs(t, err, callrules.ErrNoSession)
}
