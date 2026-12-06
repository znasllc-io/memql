package memql

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/netip"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/peer"
	"google.golang.org/protobuf/types/known/structpb"

	"github.com/znasllc-io/memql/component/auth"
	memqlv1 "github.com/znasllc-io/memql/component/grpc/gen"
	"github.com/znasllc-io/memql/component/identity"
	"github.com/znasllc-io/memql/component/identity/adminops"
	memqlengine "github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/clientaddr"
)

// AN ADMIN ACTION NAMES THE ADDRESS IT CAME FROM (2026-12-06).
//
// MemQL OS takes admin actions on a stream the bff's WebSocket bridge opens to
// its own process, so the stream's peer is loopback for every browser. The
// enrolment link's row recorded 127.0.0.1 and the admin audit events recorded
// no address at all, while the privacy notice says records of administrative
// actions carry the request's network address. The bridge now vouches for the
// address its request came from (TestTheBridgeVouchesForTheAddressItsRequestCameFrom),
// and this is the stream's half: the address it hands adminops, and through
// it every admin audit event and the enrolment row.
//
// The stream's own geo.ip, which lands on every row a person writes, stays
// what it was: recording a person's address on their content is a decision
// the privacy notice does not describe.

// enrolmentEngine answers the reads issuing an enrolment link makes: the
// caller's standing as the owner, and a viewer named target. Every other
// call, the token's row among them, is recorded and accepted.
type enrolmentEngine struct{ queries []string }

func (e *enrolmentEngine) Execute(_ context.Context, q string) (*memqlengine.ExecuteResult, error) {
	e.queries = append(e.queries, q)
	switch {
	case strings.HasPrefix(q, "builtin accountAccess("):
		return memqlengine.NewResultWithOutput([]any{map[string]any{
			"accountId": "self", "accountName": "self", "actorRole": "owner",
			"groups": []any{map[string]any{"id": "acct-self"}},
		}}), nil
	case strings.Contains(q, "userByIdSystem("):
		return &memqlengine.ExecuteResult{Bundle: &memqlv1.GraphBundle{Nodes: []*memqlv1.MemoryNode{{
			Id: "v1:identity:user:target",
			Payload: &structpb.Struct{Fields: map[string]*structpb.Value{
				"primaryEmail": structpb.NewStringValue("target@example.test"),
				"role":         structpb.NewStringValue("viewer"),
				"active":       structpb.NewBoolValue(true),
			}},
		}}}}, nil
	}
	return nil, nil
}

func (e *enrolmentEngine) MayManageClientPerson(context.Context, string) (bool, error) {
	return true, nil
}

func (e *enrolmentEngine) tokenRow() string {
	for _, q := range e.queries {
		if strings.HasPrefix(q, "mutation createEnrolmentToken(") {
			return q
		}
	}
	return ""
}

type recordingIdentityAudit struct{ events []identity.AuditEvent }

func (a *recordingIdentityAudit) Log(_ context.Context, ev identity.AuditEvent) {
	a.events = append(a.events, ev)
}

func TestAnAdminActionNamesTheAddressItCameFrom(t *testing.T) {
	const (
		visitor = "203.0.113.7"
		podAddr = "10.244.3.17"
	)
	bridgePeer := &peer.Peer{Addr: &net.TCPAddr{IP: net.ParseIP("127.0.0.1"), Port: 50123}}
	directPeer := &peer.Peer{Addr: &net.TCPAddr{IP: net.ParseIP(podAddr), Port: 50123}}
	vouch := clientaddr.Vouch(netip.MustParseAddr(visitor))

	for _, tc := range []struct {
		name string
		peer *peer.Peer
		md   metadata.MD
		want string
	}{
		{"a stream the bridge opened, vouched for", bridgePeer,
			metadata.Pairs(clientaddr.VouchKey, vouch), visitor},
		{"a stream opened through the ingress: the entry it wrote", directPeer,
			metadata.Pairs("x-forwarded-for", "192.0.2.1, "+visitor), visitor},
		{"a vouch from outside this process is nobody's", directPeer,
			metadata.Pairs(clientaddr.VouchKey, "forged 192.0.2.66", "x-forwarded-for", visitor), visitor},
		{"nothing but the peer", directPeer, metadata.MD{}, podAddr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			eng := &enrolmentEngine{}
			audit := &recordingIdentityAudit{}
			svc, err := adminops.New(&adminops.Service{
				Engine:          eng,
				Audit:           audit,
				IdentityBaseURL: func(context.Context) string { return "https://identity.example.test" },
			})
			require.NoError(t, err)
			logger := slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
			stream := newCaptureStream(t)
			stream.ctx = peer.NewContext(metadata.NewIncomingContext(context.Background(), tc.md), tc.peer)
			session := &streamSession{
				service:      &service{identityAdminHandler: svc, logger: logger},
				stream:       stream,
				logger:       logger,
				access:       &auth.AccessContext{UserId: "v1:identity:user:owner", Role: auth.RoleOwner, PrimaryEmail: "owner@example.test"},
				accessLoaded: true,
			}
			msg := &memqlv1.IdentityAdminMsg{RequestId: "link-1", Request: &memqlv1.IdentityAdminMsg_IssueEnrolmentLink{
				IssueEnrolmentLink: &memqlv1.IssueEnrolmentLinkRequest{UserId: "v1:identity:user:target"},
			}}
			envelope := &memqlv1.MemqlClientMessage{MessageId: "link-1", Payload: &memqlv1.MemqlClientMessage_IdentityAdmin{IdentityAdmin: msg}}

			require.NoError(t, session.handleIdentityAdmin(envelope, msg))
			reply := stream.lastSent().GetIdentityAdminResult()
			require.NotNil(t, reply, "no IdentityAdminResult was sent")
			require.True(t, reply.GetOk(), "code=%d %s", reply.GetErrorCode(), reply.GetErrorMessage())

			require.NotEmpty(t, audit.events)
			for _, ev := range audit.events {
				require.Equal(t, tc.want, ev.SourceIP, "the audit event %q", ev.Action)
			}
			require.Contains(t, eng.tokenRow(), `sourceIP:"`+tc.want+`"`, "the enrolment row")
		})
	}

	t.Run("the stream's geo.ip is untouched", func(t *testing.T) {
		// What every row written on a bridged stream records stays the
		// bridge's own address: the vouch reaches the security records only.
		ctx := peer.NewContext(metadata.NewIncomingContext(context.Background(),
			metadata.Pairs(clientaddr.VouchKey, vouch)), bridgePeer)
		require.Equal(t, "127.0.0.1", extractRequestMeta(ctx).ClientIP)
	})
}
