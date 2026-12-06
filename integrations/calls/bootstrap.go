package calls

import (
	"bytes"
	"context"
	"crypto/hmac"
	"encoding/hex"
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"time"
	"unicode"

	callrules "github.com/znasllc-io/memql/component/calls"
	"github.com/znasllc-io/memql/component/memql"
)

const bootstrapInventoryLimit = 100
const bootstrapPollMs = 2000

func bootstrapID(site callrules.SiteRef, operation string) string {
	return callrules.HistoryDigest(nil, "agent-bootstrap", site.SiteID, operation)[:32]
}

func (s *Service) bootstrapCredential(ctx context.Context, site callrules.SiteRef, id string) (string, string, error) {
	pepper, err := s.pepperOr(ctx, callrules.ErrNoSession)
	if err != nil {
		return "", "", err
	}
	raw, _ := hex.DecodeString(callrules.HistoryDigest(pepper, "agent-bootstrap-credential", site.SiteID, id))
	secret, err := callrules.NewToken(bytes.NewReader(raw), callrules.TokenBytes)
	if err != nil {
		return "", "", err
	}
	credential := id + "." + secret
	return credential, callrules.Digest(pepper, []byte(credential)), nil
}

func validBootstrapRequest(req callrules.AgentRequest) bool {
	if !reflect.DeepEqual(req, callrules.AgentRequest{Action: req.Action, Name: req.Name, IdempotencyKey: req.IdempotencyKey, Proposal: req.Proposal, PortraitData: req.PortraitData}) || req.Proposal == nil || !fundingOperationID.MatchString(req.IdempotencyKey) || len(req.IdempotencyKey) < 16 || len(req.IdempotencyKey) > 80 {
		return false
	}
	if req.Name == "" || strings.TrimSpace(req.Name) != req.Name || len([]rune(req.Name)) > 64 || strings.IndexFunc(req.Name, unicode.IsControl) >= 0 {
		return false
	}
	grant := req.Proposal.Grant
	return grant.PortraitID == "" && grant.PortraitDigest == "" && grant.PortraitData == ""
}

func bootstrapRequestDigest(req callrules.AgentRequest) string {
	raw, _ := json.Marshal(req.Proposal)
	return callrules.HistoryDigest(nil, "agent-bootstrap-request", req.Name, string(raw), req.PortraitData)
}

func bootstrapResult(ctx context.Context, s *Service, site callrules.SiteRef, b *bootstrapRow) (callrules.AgentBootstrapResult, error) {
	credential, _, err := s.bootstrapCredential(ctx, site, b.ID)
	return callrules.AgentBootstrapResult{Proposal: proposalView(b.State.Proposal, s.now()), Credential: credential, PollAfterMs: bootstrapPollMs}, err
}

func (s *Service) agentBootstrap(ctx context.Context, site callrules.SiteRef, req callrules.AgentRequest) (any, error) {
	if !validBootstrapRequest(req) {
		return nil, callrules.ErrInvalid
	}
	release, err := s.gates(ctx, delegationGate("bootstrap-"+site.SiteID))
	if err != nil {
		return nil, err
	}
	defer release()
	fresh := memql.ContextWithFreshRead(ctx)
	operationDigest := bootstrapRequestDigest(req)
	id := bootstrapID(site, req.IdempotencyKey)
	if existing, e := s.store.bootstrap(fresh, site.OwnerUserID, site.AccountID, id); e != nil {
		return nil, e
	} else if existing != nil {
		if existing.State.OperationID != req.IdempotencyKey || existing.State.Digest != operationDigest {
			return nil, fundingConflict("idempotency_conflict")
		}
		return bootstrapResult(ctx, s, site, existing)
	}
	inventory, err := s.store.bootstraps(fresh, site.OwnerUserID, site.AccountID, site.SiteID)
	if err != nil {
		return nil, err
	}
	for _, existing := range inventory {
		if existing.State.OperationID == req.IdempotencyKey {
			if existing.State.Digest != operationDigest {
				return nil, fundingConflict("idempotency_conflict")
			}
			return bootstrapResult(ctx, s, site, existing)
		}
	}
	var previous *bootstrapRow
	if len(inventory) >= bootstrapInventoryLimit {
		for _, candidate := range inventory {
			view := proposalView(candidate.State.Proposal, s.now())
			if view.Status != "pending" && !s.now().Before(candidate.State.Proposal.ExpiresAt) {
				previous = candidate
				break
			}
		}
		if previous == nil {
			return nil, accountRefusal("bootstrap_limit")
		}
		id = previous.ID
	}
	var image *callrules.PortraitImage
	if req.PortraitData != "" {
		canonical, e := callrules.CanonicalPortrait(req.PortraitData)
		if e != nil {
			return nil, e
		}
		canonical.Portrait.ID = id
		image = &canonical
	}
	proposal := *req.Proposal
	if image != nil {
		proposal.Grant.PortraitID = image.Portrait.ID
		proposal.Grant.PortraitDigest = image.Portrait.Digest
	}
	if !validProposal(proposal, s.now()) {
		return nil, callrules.ErrInvalid
	}
	p := callrules.AgentProposal{AgentProposalRequest: proposal, ID: id + "." + callrules.HistoryDigest(nil, "agent-bootstrap-proposal", id, operationDigest)[:32], RequestingAgent: req.Name, Status: "pending", ExpiresAt: s.now().Add(30 * time.Minute), ApprovalPath: "/?approval=", ReviewDigest: operationDigest, Bootstrap: true, Portrait: image}
	p.ApprovalPath += p.ID
	credential, tokenDigest, err := s.bootstrapCredential(fresh, site, id)
	if err != nil {
		return nil, err
	}
	state := bootstrapState{Proposal: p, OperationID: req.IdempotencyKey, Digest: operationDigest}
	b := &bootstrapRow{ID: id, SiteID: site.SiteID, TokenDigest: tokenDigest, State: state}
	if previous != nil {
		b.Version = previous.Version
	}
	if err = s.store.saveBootstrap(fresh, site.OwnerUserID, site.AccountID, b, s.now()); err != nil {
		return nil, err
	}
	return callrules.AgentBootstrapResult{Proposal: p, Credential: credential, PollAfterMs: bootstrapPollMs}, nil
}

func (s *Service) storeBootstrapPortrait(ctx context.Context, site callrules.SiteRef, keyID string, b *bootstrapRow) error {
	image := b.State.Proposal.Portrait
	if image == nil {
		return nil
	}
	if s.portraitStorage == nil {
		return accountRefusal("portrait_storage_unavailable")
	}
	p := image.Portrait
	if p.ID != b.ID || p.ID != b.State.Proposal.Grant.PortraitID || p.Digest != b.State.Proposal.Grant.PortraitDigest || len(image.Data) == 0 || len(image.Data) > callrules.PortraitCanonicalBytes || callrules.PortraitContentDigest(image.Data) != p.Digest {
		return callrules.ErrInvalid
	}
	fresh := memql.ContextWithFreshRead(ctx)
	row, err := s.store.portrait(fresh, site.OwnerUserID, site.AccountID, p.ID)
	if err != nil {
		return err
	}
	if row != nil && (row.SiteID != site.SiteID || row.KeyID != keyID || row.Digest != p.Digest) {
		return accountRefusal("portrait_unavailable")
	}
	if row == nil {
		items, e := s.store.portraits(fresh, site.OwnerUserID, site.AccountID, site.SiteID, keyID)
		if e != nil {
			return e
		}
		if len(items) >= 32 {
			return accountRefusal("portrait_limit")
		}
		recent := 0
		for _, item := range items {
			if s.now().Sub(item.IssuedAt) < time.Hour {
				recent++
			}
		}
		if recent >= 8 {
			return accountRefusal("portrait_rate_limit")
		}
		row = &portraitRow{PortraitInfo: p, SiteID: site.SiteID, KeyID: keyID, IssuedAt: s.now(), Status: "active", Size: int64(len(image.Data))}
	}
	if row.BlobRef == "" {
		row.UnusedSince = s.now()
		if err = s.store.savePortrait(fresh, site.OwnerUserID, site.AccountID, row, s.now()); err != nil {
			return err
		}
		bounded, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		ref, err := s.portraitStorage.Put(bounded, site.OwnerUserID, portraitObject(site.OwnerUserID, row), image.Data, row.MimeType)
		if err != nil || ref == "" {
			return accountRefusal("portrait_upload_failed")
		}
		row.BlobRef = ref
	}
	return s.store.savePortrait(fresh, site.OwnerUserID, site.AccountID, row, s.now())
}

func (s *Service) reviewBootstrapProposal(ctx context.Context, site callrules.SiteRef, token string, req callrules.DelegationRequest, b *bootstrapRow) (callrules.DelegationResult, error) {
	out := callrules.DelegationResult{Grants: []callrules.DelegationInfo{}, Policy: callrules.CurrentAgentPolicy()}
	if b.SiteID != site.SiteID || !b.State.Proposal.Bootstrap || b.State.Proposal.ID != req.ProposalID {
		return out, callrules.ErrNotFound
	}
	view := proposalView(b.State.Proposal, s.now())
	out.Proposal = &view
	if req.Action == "proposal_review" {
		return out, nil
	}
	if view.Status != "pending" || req.ReviewDigest == "" || req.ReviewDigest != b.State.Digest {
		return out, accountRefusal("proposal_review_changed")
	}
	release, err := s.gates(ctx, delegationGate("bootstrap-"+site.SiteID))
	if err != nil {
		return out, err
	}
	defer release()
	fresh := memql.ContextWithFreshRead(ctx)
	current, err := s.store.bootstrap(fresh, site.OwnerUserID, site.AccountID, b.ID)
	if err != nil {
		return out, err
	}
	if current == nil || current.Version != b.Version || current.State.Digest != b.State.Digest || proposalView(current.State.Proposal, s.now()).Status != "pending" {
		return out, accountRefusal("proposal_review_changed")
	}
	b = current
	recent, key, _, err := s.recentlyVerified(fresh, site, token)
	if err != nil {
		return out, err
	}
	if !keyActive(key.Status) {
		return out, accountRefusal("key_unavailable")
	}
	if req.Action == "proposal_reject" {
		b.State.Proposal.Status = "rejected"
		if err = s.store.saveBootstrap(fresh, site.OwnerUserID, site.AccountID, b, s.now()); err != nil {
			return out, err
		}
		view = b.State.Proposal
		out.Proposal = &view
		return out, nil
	}
	if !s.commerceConfig(site.SiteID).enabled() {
		return out, accountRefusal("commerce_disabled")
	}
	if err = s.commerceAdultAllowed(fresh, site, key.ID); err != nil {
		return out, err
	}
	grant := b.State.Proposal.Grant
	if !validProposal(b.State.Proposal.AgentProposalRequest, s.now()) {
		return out, accountRefusal("proposal_expired")
	}
	if slices.Contains(grant.Scopes, "frames") {
		library, e := s.store.resourceState(fresh, site.OwnerUserID, site.AccountID, site.SiteID, key.ID)
		if e != nil {
			return out, e
		}
		for _, resourceID := range grant.ResourceIDs {
			source := resourceSource(library, resourceID)
			if source == nil || source.Kind != "camera" {
				return out, accountRefusal("frames_camera_required")
			}
		}
	}
	for _, roomID := range grant.PrivateRoomIDs {
		room, e := s.store.privateRoom(fresh, site.OwnerUserID, site.AccountID, site.SiteID, roomID)
		if e != nil || !room.active() || room.KeyID != key.ID {
			return out, callrules.ErrNotFound
		}
	}
	rows, err := s.store.delegations(fresh, site.OwnerUserID, site.AccountID, site.SiteID, key.ID)
	if err != nil {
		return out, err
	}
	if len(rows) >= 100 {
		return out, accountRefusal("delegation_limit")
	}
	var customerID, paymentMethodID string
	if grant.Topup.Enabled {
		funds, e := s.store.commerceState(fresh, site.OwnerUserID, site.AccountID, site.SiteID, key.ID)
		if e != nil {
			return out, e
		}
		if funds == nil || funds.CustomerID == "" || funds.PaymentMethodID == "" {
			return out, accountRefusal("saved_payment_method_required")
		}
		customerID, paymentMethodID = funds.CustomerID, funds.PaymentMethodID
	}
	if err = s.storeBootstrapPortrait(fresh, site, key.ID, b); err != nil {
		return out, err
	}
	grant.TranscriptNotice = req.TranscriptNotice
	recorded := b.State.Proposal
	recorded.Status = "approved"
	recorded.Portrait = nil
	d := &delegationRow{ID: b.ID, SiteID: site.SiteID, KeyID: key.ID, TokenDigest: b.TokenDigest, State: delegationState{Request: grant, ApprovalRevision: 1, ApprovalPolicyDigest: callrules.AgentConductDigest, CreatedAt: s.now(), ApprovedAt: s.now(), CredentialID: recent.row.CredentialID, CustomerID: customerID, PaymentMethodID: paymentMethodID, Operations: []delegatedOperation{}, Proposals: []delegationProposal{{Proposal: recorded, OperationID: b.State.OperationID, Digest: b.State.Digest}}}}
	if err = s.store.saveDelegation(fresh, site.OwnerUserID, site.AccountID, d, s.now()); err != nil {
		return out, err
	}
	if err = s.approvedPortrait(fresh, site, key.ID, grant); err != nil {
		return out, err
	}
	b.State.Proposal.Status = "approved"
	if err = s.store.saveBootstrap(fresh, site.OwnerUserID, site.AccountID, b, s.now()); err != nil {
		return out, err
	}
	view = b.State.Proposal
	out.Proposal = &view
	out.Grants = append(out.Grants, delegationInfo(d, s.now()))
	return out, nil
}

func (s *Service) agentBootstrapStatus(ctx context.Context, site callrules.SiteRef, token string, req callrules.AgentRequest) (any, error) {
	if !reflect.DeepEqual(req, callrules.AgentRequest{Action: req.Action}) {
		return nil, callrules.ErrInvalid
	}
	parts := strings.Split(token, ".")
	if len(parts) != 2 || !callrules.ValidWorkflowID(parts[0]) || !callrules.TokenWellFormed(parts[1]) {
		return nil, callrules.ErrNoSession
	}
	_, digest, err := s.bootstrapCredential(ctx, site, parts[0])
	if err != nil {
		return nil, err
	}
	b, err := s.store.bootstrap(memql.ContextWithFreshRead(ctx), site.OwnerUserID, site.AccountID, parts[0])
	if err != nil {
		return nil, err
	}
	if b == nil || !hmac.Equal([]byte(b.TokenDigest), []byte(digest)) {
		return nil, callrules.ErrNoSession
	}
	view := proposalView(b.State.Proposal, s.now())
	if view.Status == "pending" {
		d, e := s.store.delegation(memql.ContextWithFreshRead(ctx), site.OwnerUserID, site.AccountID, b.ID)
		if e != nil {
			return nil, e
		}
		if d != nil && d.SiteID == site.SiteID && d.TokenDigest == b.TokenDigest {
			for _, entry := range d.State.Proposals {
				if entry.Proposal.Bootstrap && entry.Proposal.ID == view.ID && entry.Proposal.Status == "approved" {
					return entry.Proposal, nil
				}
			}
		}
	}
	return view, nil
}
