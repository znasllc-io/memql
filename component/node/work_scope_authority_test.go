package node_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/node"
	nodev1 "github.com/znasllc-io/memql/component/node/gen"
	"google.golang.org/protobuf/proto"
)

// A person signed in to an installed deployable has their Work kept apart from
// MemQL OS and from every other deployable. Which journal a call belongs to is
// known only to the replica that holds their session, so on a mesh hop the
// wire message is everything the receiving replica knows about it.
//
// receiveOnAnotherReplica serializes the assertion and reads it back as a
// replica with none of the sender's session state would.
func receiveOnAnotherReplica(t *testing.T, authority auth.ForwardedAuthority) *nodev1.ForwardedAuthority {
	t.Helper()
	wire, err := proto.Marshal(node.ForwardedAuthorityToProto(authority, "replica-one", "bff"))
	require.NoError(t, err)
	received := new(nodev1.ForwardedAuthority)
	require.NoError(t, proto.Unmarshal(wire, received))
	return received
}

func scopedSession(t *testing.T, scope string, now time.Time) auth.ForwardedAuthority {
	t.Helper()
	authority, err := auth.ForwardedAuthorityForUser(
		&auth.AccessContext{UserId: "v1:identity:user:alice", Role: auth.RoleWriter, WorkScope: scope},
		auth.ForwardedClassUser, "", time.Time{}, now)
	require.NoError(t, err)
	return authority
}

func TestWorkScopeSurvivesWireHop(t *testing.T) {
	const scope = "site:6a1f0c:sandbox"
	now := time.Now().Truncate(time.Second)
	received := receiveOnAnotherReplica(t, scopedSession(t, scope, now))

	forwarded := node.ForwardedAuthorityFromProto(received)
	resolved, err := auth.VerifyForwardedAuthority(forwarded, now)
	require.NoError(t, err)
	require.Equal(t, scope, resolved.WorkScope, "the receiving replica must act in the sender's Work destination")

	// What the receiving replica records for work it starts must name the same
	// destination, or a third replica that later restores the run from its row
	// would restore it into the OS journal.
	ctx := auth.BindForwardedContext(context.Background(), forwarded.Principal().Claims, resolved, forwarded)
	grant, err := auth.CaptureExecutionAuthority(ctx)
	require.NoError(t, err)
	require.Equal(t, scope, grant["workScope"])
}

func TestWorkScopeLostOnTheWireFailsClosed(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	received := receiveOnAnotherReplica(t, scopedSession(t, "site:6a1f0c:production", now))

	// A mapping that drops the field must not turn a deployable's call into a
	// call on the OS journal, which is what an empty destination means.
	received.WorkScope = ""
	_, err := auth.VerifyForwardedAuthority(node.ForwardedAuthorityFromProto(received), now)
	require.ErrorIs(t, err, auth.ErrForwardUnsupportedContract)
}

func TestWorkScopeHopIsRefusedByAnEngineThatPredatesIt(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	received := receiveOnAnotherReplica(t, scopedSession(t, "site:6a1f0c:production", now))

	// An engine released before the destination existed reads this message
	// without the field and accepts exactly one contract version. A scoped hop
	// must carry a different one, so that engine refuses it instead of serving
	// the caller the OS journal.
	require.NotEqual(t, auth.ForwardedAuthorityVersion, received.GetContractVersion())

	// And relabelling a scoped hop with the earlier version is not a way in.
	received.ContractVersion = auth.ForwardedAuthorityVersion
	_, err := auth.VerifyForwardedAuthority(node.ForwardedAuthorityFromProto(received), now)
	require.ErrorIs(t, err, auth.ErrForwardUnsupportedContract)
}

func TestUnscopedHopKeepsTheEarlierContract(t *testing.T) {
	now := time.Now().Truncate(time.Second)
	received := receiveOnAnotherReplica(t, scopedSession(t, "", now))

	// MemQL OS calls carry no destination. They must keep the version every
	// engine already accepts: during a rolling update an earlier engine still
	// receives them, and a new version on every hop would refuse them all.
	require.Equal(t, auth.ForwardedAuthorityVersion, received.GetContractVersion())
	resolved, err := auth.VerifyForwardedAuthority(node.ForwardedAuthorityFromProto(received), now)
	require.NoError(t, err)
	require.Empty(t, resolved.WorkScope)

	// A destination cannot be added to it on the way.
	received.WorkScope = "site:6a1f0c:production"
	_, err = auth.VerifyForwardedAuthority(node.ForwardedAuthorityFromProto(received), now)
	require.ErrorIs(t, err, auth.ErrForwardUnsupportedContract)
}
