package knowledge

// seed_bridge_db_test.go -- a bridge's existence and the domain label read,
// against a real database (MEMQL_REQUIRE_DB=1 makes a missing one a failure).
// The no-database halves are seed_bridge_test.go (what bridgeExists asks) and
// dsl_statements_test.go (that every statement names a declared construct).

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/id"
)

// A bridge is its chunks (seed_bridge.go), so whether it exists is a read of
// them, made on whichever replica runs the bridge goal. Replica B asks first
// and is told no. Replica A then writes the first chunk. The two engines share
// a database and no mesh, so nothing evicts B's cached answer: an ordinary
// read on B goes on saying no, and bridgeExists must read past it, or a second
// goal for the same pair generates the bridge again.
func TestABridgeExistsOnAnotherReplicaOnceItsFirstChunkIsWrittenDB(t *testing.T) {
	f := newSeedReplicas(t)
	bridgeId := fmt.Sprintf("bridge-exists-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = f.db.ExecContext(context.Background(), `DELETE FROM "MemoryNodes" WHERE concept=$1 AND payload->>'domainId'=$2`, conceptKnowledgeDocumentChunk, bridgeId)
	})
	ctx := auth.ContextWithUserActor(context.Background(), bridgeId)
	chunks := fmt.Sprintf(`query documentChunksForDomain(domainId: %s)`, quoteString(bridgeId))

	exists, err := f.b.bridgeExists(ctx, bridgeId)
	require.NoError(t, err)
	require.False(t, exists, "no chunk carries the bridge id yet")
	cached, err := f.eb.Execute(ctx, chunks)
	require.NoError(t, err)
	require.Empty(t, memql.MaterializeRows(cached))

	_, err = f.ea.Execute(ctx, fmt.Sprintf(`mutation createDocumentChunk(chunkId: %s, domainId: %s, text: %s, source: %s, sourceRef: %s, seq: 0)`,
		quoteString(bridgeId+"-0"), quoteString(bridgeId), quoteString("A cross-domain insight."), quoteString("crossDomainBridge"), quoteString("seed:test:llm-bridge:0")))
	require.NoError(t, err)

	stale, err := f.eb.Execute(ctx, chunks)
	require.NoError(t, err)
	require.Empty(t, memql.MaterializeRows(stale),
		"control: replica B's ordinary read still answers from its cache, which is what bridgeExists must not do")
	exists, err = f.b.bridgeExists(ctx, bridgeId)
	require.NoError(t, err)
	require.True(t, exists, "replica B must see the chunk replica A wrote")
}

// knowledgeDomainById serves the agent's citations
// (integrations/agent/replier.go, lookupDomainCached) and the bridge recipe's
// domain names (resolveBridgeInputs). Both pass the BARE slug a chunk carries
// and both run for whoever the agent answers, so an ordinary reader gets the
// row; the shape gives the label and not the account the row belongs to.
func TestKnowledgeDomainByIdGivesAnyReaderTheLabelDB(t *testing.T) {
	f := newSeedReplicas(t)
	prefix := fmt.Sprintf("domain-label-%d", time.Now().UnixNano())
	t.Cleanup(func() {
		_, _ = f.db.ExecContext(context.Background(), `DELETE FROM "MemoryNodes" WHERE concept=$1 AND id LIKE $2`, conceptKnowledgeDomain, "%"+prefix+"%")
	})
	insertCatalogDomain(t, f, prefix, map[string]any{
		"name": "Customer Relations", "description": "Keeping a customer.", "source": "llmSeeded",
		"tier": "A", "accountId": "acct-" + prefix,
	})
	reader := auth.ContextWithAccess(context.Background(), &auth.AccessContext{UserId: prefix + "-reader", Role: auth.RoleReader})

	res, err := f.eb.Execute(reader, fmt.Sprintf(`query knowledgeDomainById(domainId: %s)`, quoteString(prefix)))
	require.NoError(t, err)
	rows := memql.MaterializeRows(res)
	require.Len(t, rows, 1, "the bare slug resolves to the catalog row")
	require.Equal(t, map[string]any{
		"id": id.BuildNodeId(conceptKnowledgeDomain, prefix), "name": "Customer Relations",
		"description": "Keeping a customer.", "source": "llmSeeded",
	}, rows[0], "the label fields and nothing else: not the tier, not the account")
}
