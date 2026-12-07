package calls

import (
	"context"
	"encoding/json"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/znasllc-io/memql/component/auth"
	callrules "github.com/znasllc-io/memql/component/calls"
	langparser "github.com/znasllc-io/memql/component/language/parser"
	"github.com/znasllc-io/memql/component/memql"
)

const bootstrapConcept = "v1:calls:delegationBootstrap"

var bootstrapDigestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

type bootstrapState struct {
	Proposal            callrules.AgentProposal
	OperationID, Digest string
}

type bootstrapRow struct {
	ID, SiteID, TokenDigest string
	Version                 time.Time
	State                   bootstrapState
}

func bootstrapFromRow(row map[string]any) (*bootstrapRow, error) {
	b := &bootstrapRow{ID: memql.BareShortId(rowString(row, "id")), SiteID: memql.BareShortId(rowString(row, "siteId")), TokenDigest: rowString(row, "tokenDigest"), Version: rowTime(row, "createdAt")}
	data := rowString(row, "stateData")
	if len(data) > 1<<20 || json.Unmarshal([]byte(data), &b.State) != nil || !callrules.ValidWorkflowID(b.ID) || b.SiteID == "" || len(b.TokenDigest) != 64 || !fundingOperationID.MatchString(b.State.OperationID) || !bootstrapDigestPattern.MatchString(b.State.Digest) {
		return nil, accountRefusal("bootstrap_state_unavailable")
	}
	p := b.State.Proposal
	parts := strings.Split(p.ID, ".")
	if !p.Bootstrap || len(parts) != 2 || parts[0] != b.ID || !callrules.ValidWorkflowID(parts[1]) || p.ApprovalPath != "/?approval="+p.ID || !validProposal(p.AgentProposalRequest, b.Version) || p.RequestingAgent == "" || len(p.RequestingAgent) > 64 || !bootstrapDigestPattern.MatchString(p.ReviewDigest) || p.ReviewDigest != b.State.Digest || !slices.Contains([]string{"pending", "approved", "rejected", "expired"}, p.Status) || !p.ExpiresAt.After(b.Version) || p.ExpiresAt.After(b.Version.Add(30*time.Minute)) {
		return nil, accountRefusal("bootstrap_state_unavailable")
	}
	if p.Portrait != nil && (len(p.Portrait.Data) == 0 || len(p.Portrait.Data) > callrules.PortraitCanonicalBytes || callrules.PortraitContentDigest(p.Portrait.Data) != p.Portrait.Portrait.Digest || p.Portrait.Portrait.ID != b.ID || p.Grant.PortraitID != p.Portrait.Portrait.ID || p.Grant.PortraitDigest != p.Portrait.Portrait.Digest) {
		return nil, accountRefusal("bootstrap_state_unavailable")
	}
	return b, nil
}

func (s *Store) bootstrap(ctx context.Context, owner, siteAccount, id string) (*bootstrapRow, error) {
	call, err := langparser.RenderCall("callsBootstrapById", map[string]any{"id": id})
	rows, err := s.readAs(auth.ContextWithInternalOrigin(ctx), owner, siteAccount, "the agent bootstrap", call, err)
	if err != nil || len(rows) == 0 {
		return nil, err
	}
	return bootstrapFromRow(rows[0])
}

func (s *Store) bootstraps(ctx context.Context, owner, siteAccount, site string) ([]*bootstrapRow, error) {
	call, err := langparser.RenderCall("callsBootstrapsForSite", map[string]any{"siteId": site})
	rows, err := s.readCompleteOwnerPage(auth.ContextWithInternalOrigin(ctx), owner, siteAccount, "agent bootstrap inventory", call, err)
	if err != nil {
		return nil, err
	}
	out := make([]*bootstrapRow, 0, len(rows))
	for _, row := range rows {
		b, e := bootstrapFromRow(row)
		if e != nil {
			return nil, e
		}
		out = append(out, b)
	}
	return out, nil
}

func (s *Store) saveBootstrap(ctx context.Context, owner, siteAccount string, b *bootstrapRow, now time.Time) error {
	data, err := json.Marshal(b.State)
	if err != nil || len(data) > 1<<20 {
		return accountRefusal("bootstrap_limit")
	}
	version := memql.VersionTimeAfter(b.Version, now)
	call, err := langparser.RenderCall("saveCallsBootstrap", map[string]any{"bootstrapId": b.ID, "versionTime": versionStamp(version), "siteId": b.SiteID, "tokenDigest": b.TokenDigest, "stateData": string(data)})
	fence := absent(bootstrapConcept, b.ID)
	if !b.Version.IsZero() {
		fence = at(bootstrapConcept, b.ID, b.Version)
	}
	err = s.writeAs(auth.ContextWithInternalOrigin(ctx), owner, siteAccount, fence, "the agent bootstrap", call, err)
	if err == nil {
		b.Version = version
	}
	return err
}
