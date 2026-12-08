// embed_domain.go
//
// The real chunk-embedding path (#645 -- lazy embedding for semantic
// retrieval of chunks). Two DSL-callable capabilities live here:
//
//	integration.knowledge.embedChunk       -- embed ONE chunk by id.
//	integration.knowledge.embedDomainItems -- embed every unembedded
//	                                          validated chunk for a
//	                                          domain (optionally scoped
//	                                          to one Document).
//
// Both materialize embeddings into the SAME node_vectors table the
// seed / ingest / training paths use (vector_field='content', keyed by
// the chunk id), so retrieval through the generic similarTo() operator
// (integrations/similarity) picks them up with no per-source special
// casing. The embed loop is idempotent: a chunk that already has a
// vector is skipped (cheap point-lookup), so re-running embedDomainItems
// after adding chunks only embeds the new ones.
//
// embedChunk is the Trainer Agent's tool-loop sentinel (it writes a
// chunk via writeKnowledgeChunk, then calls embedChunk to make it
// retrievable). embedDomainItems is the bulk path: it warms a whole
// domain's index in one pass by running the knowledgeEmbedDomainWorkflow
// recipe over the domain's chunks. Nothing in the tree calls it on an event
// or a schedule: dsl/knowledge/automations.memql records why the dispatcher
// that waited for its Plans, which nothing ever minted, was deleted rather
// than ported.
//
// Neither records anything on a Document. embedDomainItems used to finish
// by rolling each parent Document's embeddingStatus up through
// mutationUpdateDocumentEmbeddingStatus, which no .memql file declares, so
// no rollup ever wrote anything (the statement is refused at parse; the
// failure was logged and dropped). Nothing read the status or the
// documentsRolledUp count either: the Training app reads v1:library:file's
// own embeddingStatus. Whether a chunk is retrievable is
// answered by node_vectors, which is what similarTo() reads.
// dsl_statements_test.go fails the build on a statement this package composes
// against a construct the DSL does not declare.
package knowledge

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/znasllc-io/memql/component/automations/workflowhost"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/memql"
)

// The two concepts this file's statements scan, named so the staged-DATA gate
// (epic memql#3974) asks about the same string the SQL matches on. Written as
// constants rather than repeated literals because the gate and the WHERE
// clause disagreeing about a concept id is a silent no-op, not a failure.
const (
	conceptKnowledgeDocumentChunk = "v1:knowledge:documentChunk"
	conceptKnowledgeDocument      = "v1:knowledge:document"
)

// embedChunkHandler resolves one chunk's text, embeds it, and writes the
// vector to node_vectors keyed by the chunk id. Idempotent: a chunk that
// already carries a 'content' vector is acknowledged without re-embedding
// (the Trainer can call embedChunk redundantly without burning tokens).
// Rejected chunks are refused so the Trainer's tool loop can't push
// soft-deleted content into the retrievable index.
func (i *Integration) embedChunkHandler(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	chunkId, _ := args["chunkId"].(string)
	chunkId = strings.TrimSpace(chunkId)
	if chunkId == "" {
		return nil, fmt.Errorf("knowledge.embedChunk: chunkId is required")
	}
	providerName, _ := args["provider"].(string)
	if providerName == "" {
		// The cluster's embedder binding, not a package const (epic
		// memql#5137, D6). No fallback: an embedder chosen for the caller
		// writes into a search space nobody picked.
		bound, bindErr := memql.ResolveEmbedderProvider(ctx)
		if bindErr != nil {
			return nil, bindErr
		}
		providerName = bound
	}

	if i.db() == nil {
		return nil, fmt.Errorf("knowledge.embedChunk: database not configured")
	}
	if i.embeddingProvider == nil {
		return nil, fmt.Errorf("knowledge.embedChunk: embedding provider not configured")
	}

	chunk, err := i.loadChunk(ctx, chunkId)
	if err != nil {
		return nil, fmt.Errorf("knowledge.embedChunk: load chunk %q: %w", chunkId, err)
	}
	if chunk == nil {
		return nil, fmt.Errorf("knowledge.embedChunk: chunk %q not found", chunkId)
	}
	if chunk.validationStatus == "rejected" {
		return nil, fmt.Errorf("knowledge.embedChunk: chunk %q is rejected; refusing to index", chunkId)
	}
	if strings.TrimSpace(chunk.text) == "" {
		return nil, fmt.Errorf("knowledge.embedChunk: chunk %q has empty text", chunkId)
	}

	provider, err := i.embeddingProvider(ctx, providerName)
	if err != nil {
		return nil, fmt.Errorf("knowledge.embedChunk: resolve provider %q: %w", providerName, err)
	}
	if has, herr := i.hasVector(ctx, chunkId, providerName, provider.Dimensions()); herr == nil && has {
		return embedChunkResult(chunkId, false, true), nil
	}
	vec, err := provider.Embed(ctx, chunk.text)
	if err != nil {
		return nil, fmt.Errorf("knowledge.embedChunk: embed chunk %q: %w", chunkId, err)
	}
	if err := i.storeVector(ctx, providerName, chunkId, "v1:knowledge:documentChunk", vec); err != nil {
		return nil, fmt.Errorf("knowledge.embedChunk: store vector for %q: %w", chunkId, err)
	}

	if i.Logger != nil {
		i.Logger.Info("knowledge.embedChunk: embedded",
			"chunkId", chunkId, "documentId", chunk.documentId,
			"provider", providerName, "dimensions", len(vec))
	}
	return embedChunkResult(chunkId, true, false), nil
}

// embedDomainItemsHandler embeds every retrievable chunk attached to a
// domain that doesn't already have a vector, running
// knowledgeEmbedDomainWorkflow (dsl/knowledge/automations.memql) over the
// selected chunks. Optional documentId scopes the run to a single
// Document's chunks (so a run for one upload touches only its own items).
//
// The result counts the chunks it embedded, found already embedded and
// failed on. It writes nothing to a Document: see the file header for the
// rollup this used to attempt. Test: workflow_test.go,
// TestEmbedRecipeReportsChunkReceiptsWithNoDocumentRollup.
func (i *Integration) embedDomainItemsHandler(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	handlerStart := time.Now()

	domainId, _ := args["domainId"].(string)
	domainId = strings.TrimSpace(domainId)
	if domainId == "" {
		return nil, fmt.Errorf("knowledge.embedDomainItems: domainId is required")
	}
	documentId, _ := args["documentId"].(string)
	documentId = strings.TrimSpace(documentId)
	providerName, _ := args["provider"].(string)
	if providerName == "" {
		// The cluster's embedder binding, not a package const (epic
		// memql#5137, D6). No fallback: an embedder chosen for the caller
		// writes into a search space nobody picked.
		bound, bindErr := memql.ResolveEmbedderProvider(ctx)
		if bindErr != nil {
			return nil, bindErr
		}
		providerName = bound
	}

	if i.db() == nil {
		return nil, fmt.Errorf("knowledge.embedDomainItems: database not configured")
	}
	if i.embeddingProvider == nil {
		return nil, fmt.Errorf("knowledge.embedDomainItems: embedding provider not configured")
	}

	chunks, err := i.queryChunksForDomain(ctx, domainId, documentId)
	if err != nil {
		return nil, fmt.Errorf("knowledge.embedDomainItems: list chunks for domain %q: %w", domainId, err)
	}

	provider, err := i.embeddingProvider(ctx, providerName)
	if err != nil {
		return nil, fmt.Errorf("knowledge.embedDomainItems: resolve provider %q: %w", providerName, err)
	}

	dimensions := memql.EmbeddingDimensions(ctx, providerName, provider.Dimensions())

	items := make([]any, 0, len(chunks))
	byID := make(map[string]chunkRow, len(chunks))
	for _, c := range chunks {
		items = append(items, map[string]any{"id": c.id, "documentId": c.documentId})
		byID[c.id] = c
	}
	results := []any{}
	result, err := workflowhost.Run(ctx, "knowledgeEmbedDomainWorkflow", map[string]any{
		"domainId": domainId, "documentId": documentId, "chunks": items,
	}, workflowhost.Options{Logger: i.Logger, Operations: map[string]workflowhost.Operation{
		"knowledgeEmbedSelectedChunk": func(ctx context.Context, a map[string]any) (any, error) {
			c, ok := byID[stringArg(a, "chunkId")]
			if !ok {
				return nil, fmt.Errorf("chunk is outside this domain's selected input")
			}
			has, err := i.hasVector(ctx, c.id, providerName, dimensions)
			status := "already"
			if err == nil && !has {
				var vec []float32
				vec, err = provider.Embed(ctx, c.text)
				if err == nil {
					err = i.storeVector(ctx, providerName, c.id, "v1:knowledge:documentChunk", vec)
					if err == nil {
						dimensions = len(vec)
					}
				}
				status = "embedded"
			}
			if err != nil {
				status = "failed"
				i.Logger.Warn("knowledge.embedDomainItems: chunk failed", "chunkId", c.id, "err", err)
			}
			results = append(results, map[string]any{"status": status})
			return nil, nil
		},
		"knowledgeEmbeddingReceipts": func(context.Context, map[string]any) (any, error) {
			return map[string]any{"chunks": results}, nil
		},
	}})
	if err != nil {
		return nil, err
	}
	i.Logger.Info("knowledge.embedDomainItems: completed", "elapsed_ms", time.Since(handlerStart).Milliseconds(), "domainId", domainId, "provider", providerName)
	body, err := json.Marshal(result)
	if err != nil {
		return nil, err
	}

	return []memorynodes.MemoryNode{{
		ID:        "knowledge-embed-domain-result",
		Concept:   "integration:knowledge:embedDomainItems",
		Type:      memorynodes.NodeTypeObject,
		CreatedAt: time.Now().UTC(),
		Payload:   body,
	}}, nil
}

// --- helpers --------------------------------------------------------------

type chunkRow struct {
	id               string
	text             string
	documentId       string
	validationStatus string
}

// loadChunk reads the latest version of one documentChunk by id.
//
// staged-data: MUST-NOT-GATE -- this feeds the WRITE side of embedding, not a
// reader (epic memql#3974, task memql#3984).
//
// Its only caller is embedChunk, which turns a nil chunk into
// `chunk %q not found` and stops. So gating it never returns chunk text to
// anyone; it refuses to EMBED a chunk that exists, and an unembedded chunk is
// one that stays unretrievable after its concept goes live -- with nothing
// scheduled to come back for it. The retrieval side, where chunk text actually
// reaches an agent, is queryChunksForDomain, and that one IS gated.
//
// The inventory filed this INDIFFERENT on the ground that it fails loudly
// rather than silently. Loud is better than silent and still not a reason to
// gate a write-path read whose only effect would be to strand data.
func (i *Integration) loadChunk(ctx context.Context, chunkId string) (*chunkRow, error) {
	row := i.db().QueryRowContext(
		ctx,
		`SELECT chunk.id,
		        chunk.payload->>'text',
		        COALESCE(chunk.payload->>'documentId', ''),
		        COALESCE(chunk.payload->>'validationStatus', '')
		 FROM "MemoryNodes" chunk
		 WHERE chunk.concept = 'v1:knowledge:documentChunk'
		   AND chunk.id = $1
		 ORDER BY chunk."createdAt" DESC
		 LIMIT 1`,
		chunkId,
	)
	var c chunkRow
	err := row.Scan(&c.id, &c.text, &c.documentId, &c.validationStatus)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &c, nil
}

// queryChunksForDomain returns the live, retrievable chunks attached to a
// domain (optionally scoped to one Document). Mirrors the training
// integration's domain-content query: chunks are pulled DIRECTLY by
// domainId (seeded chunks have no parent Document, so a Document-mediated
// query would miss them), and a chunk is excluded only when its parent
// Document is validationStatus='rejected' or its own validationStatus is
// 'rejected'. DISTINCT ON keeps the latest version of each chunk id.
//
// staged-data: GATE -- and this statement is the only one in the tree that
// scans TWO concepts, so it takes two decisions rather than one.
//
//	documentChunk staged -> return nothing. These are the chunks an agent
//	  grounds and CITES from; they reach a prompt verbatim.
//	document staged      -> the correlated NOT EXISTS must find nothing, so
//	  the suppression it drives becomes vacuously true and the chunk passes.
//
// The second half is the interesting one and it was decided rather than
// defaulted. The subquery returns no document ROWS -- it consumes them -- so
// leaving it ungated leaks only one bit per chunk, whether a hidden rejected
// parent exists. That is the smaller leak. It is still the wrong rule, and the
// reason is sharper than "smaller leak versus larger":
//
// The chunks at stake are LIVE ROWS OF A CONCEPT THAT IS NOT STAGED. Leaving
// the suppression ungated means their absence from the result is caused by a
// row nobody can observe. A staged row that still suppresses live results is
// not invisible -- it is UNOBSERVABLE BUT LOAD-BEARING, which is strictly
// harder to reason about than either "visible" or "absent", and it leaves the
// author of the next seam with two incompatible readings of what staged means.
// One rule survives the choice: a staged concept's rows are visible to nobody,
// including to a suppression.
//
// The price is returning chunks whose hidden parent had rejected them. Bounded:
// those chunks are gated by the first half whenever documentChunk is staged, so
// the pair is only reachable when exactly one of the two concepts is.
//
// Implemented as a `$3::boolean` guard INSIDE the subquery rather than by
// building two statement strings: the guard makes the scan empty exactly where
// a concept conjunct would, keeps one statement to read, and cannot drift from
// the outer query the way a second string could.
func (i *Integration) queryChunksForDomain(
	ctx context.Context,
	domainId string,
	documentId string,
) ([]chunkRow, error) {
	if i.stagedConcept == nil {
		return nil, fmt.Errorf("knowledge.queryChunksForDomain: staged-concept predicate not wired; " +
			"refusing to read rather than answer as if nothing were staged")
	}
	if i.stagedConcept(conceptKnowledgeDocumentChunk) {
		return nil, nil
	}
	documentsReadable := !i.stagedConcept(conceptKnowledgeDocument)

	// chunk.payload.domainId is the BARE domain slug by contract (see
	// docs/public/concepts/identifiers.md); documentId is a canonical
	// v1:knowledge:document id (relationship fields canonicalize at
	// insert). Parameters: $1 domainId, $2 documentId ("" = no scope),
	// $3 whether v1:knowledge:document rows may be read at all.
	rows, err := i.db().QueryContext(
		ctx,
		`SELECT DISTINCT ON (chunk.id)
		        chunk.id,
		        chunk.payload->>'text' AS text,
		        COALESCE(chunk.payload->>'documentId', '') AS document_id,
		        COALESCE(chunk.payload->>'validationStatus', '') AS validation_status
		 FROM "MemoryNodes" chunk
		 WHERE chunk.concept = 'v1:knowledge:documentChunk'
		   AND chunk.payload->>'domainId' = $1
		   AND ($2 = '' OR chunk.payload->>'documentId' = $2)
		   AND COALESCE(chunk.payload->>'validationStatus', '') <> 'rejected'
		   AND COALESCE((chunk.payload->>'superseded')::boolean, false) = false
		   AND (
		     chunk.payload->>'documentId' IS NULL
		     OR chunk.payload->>'documentId' = ''
		     OR NOT EXISTS (
		       SELECT 1 FROM "MemoryNodes" doc
		       WHERE $3::boolean
		         AND doc.concept = 'v1:knowledge:document'
		         AND doc.id = chunk.payload->>'documentId'
		         AND doc.payload->>'validationStatus' = 'rejected'
		     )
		   )
		 ORDER BY chunk.id, chunk."createdAt" DESC`,
		domainId, documentId, documentsReadable,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []chunkRow
	for rows.Next() {
		var c chunkRow
		if err := rows.Scan(&c.id, &c.text, &c.documentId, &c.validationStatus); err != nil {
			return nil, err
		}
		if strings.TrimSpace(c.text) == "" {
			continue
		}
		out = append(out, c)
	}
	return out, rows.Err()
}

// hasVector reports whether a node already has a 'content' embedding.
// Cheap point-lookup against the (id, vector_field) PK.
func (i *Integration) hasVector(ctx context.Context, nodeId, provider string, dimensions int) (bool, error) {
	dimensions = memql.EmbeddingDimensions(ctx, provider, dimensions)
	if dimensions == 0 {
		return false, nil
	}
	table, err := memql.EnsureEmbeddingVectorTable(ctx, i.db(), provider, dimensions)
	if err != nil {
		return false, err
	}
	row := i.db().QueryRowContext(
		ctx,
		`SELECT 1 FROM `+table+` WHERE id = $1 AND vector_field = 'content' LIMIT 1`,
		nodeId,
	)
	var marker int
	err = row.Scan(&marker)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// embedChunkResult builds the single-node return payload for embedChunk.
func embedChunkResult(chunkId string, embedded, alreadyEmbedded bool) []memorynodes.MemoryNode {
	body, _ := json.Marshal(map[string]any{
		"chunkId":         chunkId,
		"embedded":        embedded,
		"alreadyEmbedded": alreadyEmbedded,
	})
	return []memorynodes.MemoryNode{{
		ID:        "knowledge-embedchunk-result",
		Concept:   "integration:knowledge:embedChunk",
		Type:      memorynodes.NodeTypeObject,
		CreatedAt: time.Now().UTC(),
		Payload:   body,
	}}
}
