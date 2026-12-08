package knowledge

import (
	"context"
	"errors"
	"fmt"
	"github.com/znasllc-io/memql/component/automations/workflowhost"
	"reflect"
	"testing"
)

func TestSeedRecipeSeparatesProviderFailureFromOptionalChunkFailure(t *testing.T) {
	for _, providerFails := range []bool{false, true} {
		calls := []string{}
		probe := func(name string, value any, err error) workflowhost.Operation {
			return func(context.Context, map[string]any) (any, error) { calls = append(calls, name); return value, err }
		}
		providerErr := error(nil)
		if providerFails {
			providerErr = errors.New("no embedder")
		}
		chunk := map[string]any{"kind": "principle", "title": "example", "body": "body", "keyTerms": []any{"example"}}
		_, err := workflowhost.Run(context.Background(), "knowledgeSeedDomainWorkflow", map[string]any{
			"domainId": "domain", "domainName": "Example", "domainDescription": "Example corpus", "category": "general", "tier": "B", "broadSurvey": false, "articles": []any{},
		}, workflowhost.Options{Operations: map[string]workflowhost.Operation{
			"knowledgeGenerateSeedChunks":  probe("generate", []any{chunk}, nil),
			"knowledgeResolveSeedEmbedder": probe("provider", nil, providerErr),
			"knowledgeStoreSeedChunk":      probe("write", nil, errors.New("write refused")),
			"knowledgeStampSeed":           probe("stamp", nil, nil),
			"knowledgeFetchSeedArticle":    probe("fetch", nil, nil), "knowledgeSplitSeedText": probe("split", nil, nil),
		}})
		want := []string{"generate", "provider", "write", "write", "stamp"}
		if providerFails {
			want = []string{"generate", "provider"}
			if !errors.Is(err, providerErr) {
				t.Fatalf("provider error lost: %v", err)
			}
		} else if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(calls, want) {
			t.Fatalf("providerFails=%v calls=%v want=%v", providerFails, calls, want)
		}
	}
}

func TestTierCRecipeDoesNotGenerateModelContent(t *testing.T) {
	generated, stored := 0, 0
	noop := func(context.Context, map[string]any) (any, error) { return nil, nil }
	_, err := workflowhost.Run(context.Background(), "knowledgeSeedDomainWorkflow", map[string]any{
		"domainId": "domain", "domainName": "Example", "domainDescription": "Example corpus", "category": "general", "tier": "C", "broadSurvey": false, "articles": []any{},
	}, workflowhost.Options{Operations: map[string]workflowhost.Operation{
		"knowledgeGenerateSeedChunks": func(context.Context, map[string]any) (any, error) { generated++; return nil, nil },
		"knowledgeStoreSeedChunk": func(_ context.Context, a map[string]any) (any, error) {
			stored++
			if a["seedSource"] != "tier-c-placeholder" {
				t.Fatalf("unexpected content: %v", a)
			}
			return nil, nil
		},
		"knowledgeResolveSeedEmbedder": noop, "knowledgeStampSeed": noop, "knowledgeFetchSeedArticle": noop, "knowledgeSplitSeedText": noop,
	}})
	if err != nil || generated != 0 || stored != 1 {
		t.Fatalf("err=%v generated=%d stored=%d", err, generated, stored)
	}
}

// The bridge recipe ends at its chunk writes. It used to end with a stamp that
// wrote a bridge row through a mutation no .memql file declares, which failed
// under `on error continue` on every run. The chunks are the bridge's only
// record, and knowledgeBridgeExists reads them.
func TestBridgeRecipeEndsAtItsChunkWrites(t *testing.T) {
	calls := []string{}
	probe := func(name string, value any) workflowhost.Operation {
		return func(context.Context, map[string]any) (any, error) { calls = append(calls, name); return value, nil }
	}
	chunk := map[string]any{"index": 0, "kind": "principle", "title": "Where the two meet", "body": "Names both domains.", "keyTerms": []any{"bridge"}}
	result, err := workflowhost.Run(context.Background(), "knowledgeBridgeWorkflow", map[string]any{"bridgeId": "bridge-example", "roleSlug": "operator"}, workflowhost.Options{Operations: map[string]workflowhost.Operation{
		"knowledgeBridgeExists":        probe("exists", false),
		"knowledgeBridgeInputs":        probe("inputs", map[string]any{"domains": []any{map[string]any{"id": "a"}, map[string]any{"id": "b"}}, "roleLabel": "Operator"}),
		"knowledgeGenerateSeedChunks":  probe("generate", []any{chunk}),
		"knowledgeResolveSeedEmbedder": probe("embedder", nil),
		"knowledgeStoreSeedChunk":      probe("write", nil),
	}})
	if err != nil {
		t.Fatal(err)
	}
	if result != "bridge-example" {
		t.Fatalf("result = %#v, want the bridge id", result)
	}
	if want := []string{"exists", "inputs", "generate", "embedder", "write"}; !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls = %v, want %v", calls, want)
	}
}

// A bridge whose corpus exists is reused: nothing is generated or written.
func TestBridgeRecipeReusesABridgeWhoseCorpusExists(t *testing.T) {
	calls := []string{}
	probe := func(name string, value any) workflowhost.Operation {
		return func(context.Context, map[string]any) (any, error) { calls = append(calls, name); return value, nil }
	}
	result, err := workflowhost.Run(context.Background(), "knowledgeBridgeWorkflow", map[string]any{"bridgeId": "bridge-example", "roleSlug": "operator"}, workflowhost.Options{Operations: map[string]workflowhost.Operation{
		"knowledgeBridgeExists":        probe("exists", true),
		"knowledgeBridgeInputs":        probe("inputs", nil),
		"knowledgeGenerateSeedChunks":  probe("generate", nil),
		"knowledgeResolveSeedEmbedder": probe("embedder", nil),
		"knowledgeStoreSeedChunk":      probe("write", nil),
	}})
	if err != nil || result != "bridge-example" {
		t.Fatalf("result = %#v, err = %v; want the bridge id", result, err)
	}
	if want := []string{"exists"}; !reflect.DeepEqual(calls, want) {
		t.Fatalf("calls = %v, want %v", calls, want)
	}
}

// The embed recipe embeds the selected chunks and reports their receipts. It
// used to go on to roll each touched document's embeddingStatus up into
// v1:knowledge:document, a concept no .memql file declares, through a mutation
// none declares; nothing reads that status (the Training app reads
// v1:library:file's).
func TestEmbedRecipeReportsChunkReceiptsWithNoDocumentRollup(t *testing.T) {
	embedded := []string{}
	result, err := workflowhost.Run(context.Background(), "knowledgeEmbedDomainWorkflow", map[string]any{
		"domainId": "domain", "documentId": "", "chunks": []any{map[string]any{"id": "c1"}, map[string]any{"id": "c2"}},
	}, workflowhost.Options{Operations: map[string]workflowhost.Operation{
		"knowledgeEmbedSelectedChunk": func(_ context.Context, a map[string]any) (any, error) {
			embedded = append(embedded, stringArg(a, "chunkId"))
			return nil, nil
		},
		"knowledgeEmbeddingReceipts": func(context.Context, map[string]any) (any, error) {
			return map[string]any{"chunks": []any{map[string]any{"status": "embedded"}, map[string]any{"status": "already"}}}, nil
		},
	}})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"c1", "c2"}; !reflect.DeepEqual(embedded, want) {
		t.Fatalf("embedded = %v, want %v", embedded, want)
	}
	got, _ := result.(map[string]any)
	want := map[string]string{"domainId": "domain", "documentId": "", "total": "2", "embedded": "1", "already": "1", "failed": "0"}
	if len(got) != len(want) {
		t.Fatalf("result = %#v, want exactly the keys %v", got, want)
	}
	for key, value := range want {
		if fmt.Sprint(got[key]) != value {
			t.Errorf("result[%s] = %#v, want %s", key, got[key], value)
		}
	}
}
