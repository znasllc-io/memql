package agent

// A citation names the knowledge domain a retrieved chunk came from, read
// through knowledgeDomainById (lookupDomainCached). No .memql file declared
// that query until 2026-12-08, so every lookup was refused at parse and every
// trained-domain citation fell back to "your knowledge". This drives the real
// lookup and resolves the statement it sends against the shipped DSL, so a
// query renamed or removed fails the build. The read itself, against a
// database, is integrations/knowledge's
// TestKnowledgeDomainByIdGivesAnyReaderTheLabelDB.

import (
	"context"
	"io"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/require"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/memql"
)

type domainLookupRecorder struct {
	MemQLEngine
	statements *[]string
}

func (e domainLookupRecorder) Execute(_ context.Context, q string) (any, error) {
	*e.statements = append(*e.statements, q)
	return &memql.ExecuteResult{}, nil
}

func TestTheCitationDomainLookupNamesADeclaredQuery(t *testing.T) {
	var statements []string
	r := &Replier{
		engine: domainLookupRecorder{statements: &statements},
		logger: slog.New(slog.NewTextHandler(io.Discard, nil)),
	}
	r.enrichChunksForRender(context.Background(), []map[string]any{
		{"domainId": "customer-relations", "sourceRef": "seed:v1:llm-generated:0", "text": "Answer within a day."},
	})
	require.Len(t, statements, 1, "one lookup for the chunk's domain")

	_, err := memql.LoadUnifiedConcepts(nil)
	require.NoError(t, err)
	eng, err := memql.New(nil)
	require.NoError(t, err)
	eng.Logger = slog.New(slog.NewTextHandler(io.Discard, &slog.HandlerOptions{Level: slog.LevelError}))
	require.NoError(t, eng.Init(memorynodes.DefaultRegistry()))

	_, err = eng.Parse(statements[0])
	require.NoError(t, err, "the shipped DSL must resolve the lookup the replier sends:\n  %s", statements[0])
	fn, err := eng.Functions().Get("knowledgeDomainById")
	require.NoError(t, err)
	require.Equal(t, "query", fn.FunctionKind)
	require.Equal(t, "v1:knowledge:knowledgeDomain", fn.BoundConcept)
	declared := map[string]bool{}
	for _, f := range fn.ArgsSchema.Fields {
		declared[f.Name] = true
	}
	require.True(t, declared["domainId"], "the replier passes domainId")
}
