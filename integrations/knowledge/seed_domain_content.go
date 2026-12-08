package knowledge

// LLM-driven knowledge seeder. Generates baseline retrievable content
// for empty domain shells via the seedDomainContent prompt + embeds
// each chunk + writes idempotent rows.
//
// Safety tiers (StandardDomain.Tier in seed.go). What a wrong answer
// costs decides how much generated text a domain may hold, so each
// domain carries a tier. Tier A (general knowledge) ships generated
// text. Tier B (personal finance, basic legal and health questions,
// parenting) ships it behind a disclaimer that it is general
// information, not professional advice. Tier C (clinical medicine,
// surgical technique, securities advice, legal practice) never gets
// generated text, even with a disclaimer, because confident wrong
// guidance there can cause real harm. A Tier C domain exists so people
// can attach their own authoritative sources. Until they do, it holds
// Wikipedia excerpts where an article is mapped (seed_wikipedia.go), or
// one chunk asking for sources. The steps for each tier are
// knowledgeSeedDomainWorkflow in dsl/knowledge/automations.memql.
//
// Two capabilities exposed:
//
//   seedDomainContent({domainId, recipeVersion?})
//     Single-domain run. Useful for iterating on the recipe before
//     spending API tokens on the full catalog.
//
//   seedAllDomainContent({recipeVersion?, tierFilter?, domainIdPrefix?})
//     Full-catalog run over every shipped and pack-registered seed
//     domain, one domain at a time. Tier C domains get no generated
//     text.
//
// A person calls either only holding `execute app:training/seed` (the
// owner role; owner decision 2026-12-08). Both builtins declare it with
// @requiresCapability (dsl/common/builtins.memql), so the engine refuses
// everybody else before these handlers run; internal origin passes.
//
// Chunk ids are seedChunkId(recipeVersion, domainId, index): the recipe,
// not the text. A re-run at the same recipeVersion is NOT a no-op: the
// workflow generates the chunks again and writes every one over the same
// ids (MemQL latest-wins), and the generated text may differ, so memory
// search treats these rows as versioned and embeds a rewritten one again
// (knowledgeChunkHashesItsText). Bumping recipeVersion writes a new set
// of ids; the old chunks stay as they were.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/znasllc-io/memql/component/auth"
	"github.com/znasllc-io/memql/component/automations/workflowhost"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/id"
)

// seedDomainContentSchemaJSON is the structured-output schema the LLM
// is constrained to. Returns an array of chunks; each chunk carries
// kind / title / body / keyTerms.
//
// Schema description embeds the version "v1" so a schema bump is a
// natural cache-invalidation trigger via the AI cache (the cached LLM
// response keys on the rendered prompt + provider; the prompt embeds
// the schema description which embeds the version).
const seedDomainContentSchemaJSON = `{
  "type": "object",
  "additionalProperties": false,
  "description": "seedDomainContent.v1",
  "properties": {
    "chunks": {
      "type": "array",
      "minItems": 1,
      "maxItems": 50,
      "items": {
        "type": "object",
        "additionalProperties": false,
        "properties": {
          "kind": {
            "type": "string",
            "enum": ["principle", "decisionRule", "factExample"],
            "description": "principle = core concept / definition; decisionRule = when-X-do-Y heuristic; factExample = specific named fact or example."
          },
          "title": {
            "type": "string",
            "description": "Short noun-phrase title, 3-10 words. Used as the chunk's retrieval anchor."
          },
          "body": {
            "type": "string",
            "description": "100-300 words, declarative, dense, self-contained. The actual chunk content that gets embedded + retrieved."
          },
          "keyTerms": {
            "type": "array",
            "items": {"type": "string"},
            "description": "3-8 short terms agents can use to recognise relevance. Surfaced in the chunk's retrieval metadata."
          }
        },
        "required": ["kind", "title", "body", "keyTerms"]
      }
    }
  },
  "required": ["chunks"]
}`

// seedChunkPayload mirrors the JSON shape the prompt returns.
type seedChunkPayload struct {
	Chunks []seedChunk `json:"chunks"`
}

type seedChunk struct {
	Kind     string   `json:"kind"`
	Title    string   `json:"title"`
	Body     string   `json:"body"`
	KeyTerms []string `json:"keyTerms"`
}

// defaultRecipeVersion bumps when the prompt template or schema
// changes in a way we want to invalidate prior cached generations
// for. Re-runs at the same version are no-ops; bumping forces fresh
// LLM calls + new chunk ids.
//
// v2 (2026-05-03): tightened seedDomainContent prompt to require
// named-anchor coverage on factExample chunks (NAMED event /
// person / work / place + specific date or threshold) and bumped
// targetCount to 60 for BroadSurvey domains (history, world
// civilizations) so multi-millennium scopes get real per-era depth
// instead of one generic chunk per civilization. Bump invalidates
// prior generations -- next training touch on a domain re-seeds
// against the new prompt.
const defaultRecipeVersion = "v2"

// seedDomainContentHandler runs the seeder for a single domain. Looks
// up the domain (so it knows the name + tier), branches on tier, and
// either generates + stores chunks (A/B) or writes the Tier-C
// placeholder.
func (i *Integration) seedDomainContentHandler(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	domainId, _ := args["domainId"].(string)
	if strings.TrimSpace(domainId) == "" {
		return nil, fmt.Errorf("knowledge.seedDomainContent: domainId is required")
	}
	recipeVersion, _ := args["recipeVersion"].(string)
	if recipeVersion == "" {
		recipeVersion = defaultRecipeVersion
	}

	domain, err := i.lookupSeededDomain(ctx, domainId)
	if err != nil {
		return nil, err
	}

	chunks, err := i.runSeederForDomain(ctx, domain, recipeVersion)
	if err != nil {
		return nil, err
	}

	i.Logger.Info("knowledge.seedDomainContent: completed",
		"domainId", domainId,
		"tier", domain.Tier,
		"recipeVersion", recipeVersion,
		"chunksWritten", chunks,
	)
	return nil, nil
}

// seedAllDomainContentHandler loops every standardDomain and runs the
// seeder per domain. Best-effort -- one domain failing doesn't abort
// the rest. Logs a summary at the end.
//
// Optional args:
//   - recipeVersion: as above
//   - tierFilter: "A" / "B" / "C" -- only seed domains matching this
//     tier (lets us run an A-only pass first to validate quality
//     before paying for B + C). Empty means all tiers.
//   - domainIdPrefix: only seed domains whose id starts with this
//     prefix (e.g. "physics_" to test the physics block in isolation).
func (i *Integration) seedAllDomainContentHandler(ctx context.Context, args map[string]any, _ int) ([]memorynodes.MemoryNode, error) {
	recipeVersion, _ := args["recipeVersion"].(string)
	if recipeVersion == "" {
		recipeVersion = defaultRecipeVersion
	}
	tierFilter, _ := args["tierFilter"].(string)
	domainIdPrefix, _ := args["domainIdPrefix"].(string)

	domains := map[string]StandardDomain{}
	facts := []any{}
	for _, d := range allSeedDomains() {
		d.Tier = effectiveTier(d)
		domains[d.ID] = d
		facts = append(facts, map[string]any{"id": d.ID, "tier": d.Tier})
	}
	totalDomains, totalChunks := 0, 0
	_, err := workflowhost.Run(ctx, "knowledgeSeedAllWorkflow", map[string]any{"domains": facts, "tierFilter": strings.ToUpper(strings.TrimSpace(tierFilter)), "domainIdPrefix": domainIdPrefix}, workflowhost.Options{Logger: i.Logger, Operations: map[string]workflowhost.Operation{
		"knowledgeSeedSelectedDomain": func(ctx context.Context, a map[string]any) (any, error) {
			d, ok := domains[stringArg(a, "domainId")]
			if !ok {
				return nil, fmt.Errorf("domain is outside the seed catalog")
			}
			written, err := i.runSeederForDomain(ctx, d, recipeVersion)
			if err == nil {
				totalDomains++
				totalChunks += written
			}
			return nil, err
		},
	}})
	i.Logger.Info("knowledge.seedAllDomainContent: complete", "recipeVersion", recipeVersion, "domainsSeeded", totalDomains, "chunksWritten", totalChunks, "error", err)
	return nil, err
}

// runSeederForDomain is the per-domain pipeline body. Branches on tier:
//   - A: generate via prompt -> validate -> store
//   - B: prepend disclaimer chunk -> generate -> validate -> store
//   - C: fetch authoritative Wikipedia content if WikipediaArticles
//     is set on the StandardDomain; otherwise store the
//     placeholder chunk only.
//
// The workflow's last step asks stampDomainSeeded to record the seed on
// the domain's catalog row (lastSeededAt, and staleSignalCount zeroed)
// through markKnowledgeDomainSeeded. The planner's refresh cron
// (integrations/planner/refresh_cron.go) reads lastSeededAt to decide
// when a domain is due for a refresh; it opens a trainSpecialist goal
// and does not call this seeder. A domain with no catalog row (every
// domain on an engine-only build, which declares no createKnowledgeDomain)
// is refused by the stamp, and the workflow goes on past it
// (`on error continue`).
//
// Returns the number of chunks written (so the caller can summarise).
func (i *Integration) runSeederForDomain(ctx context.Context, d StandardDomain, recipeVersion string) (int, error) {
	if i.engine == nil || i.embeddingProvider == nil {
		return 0, fmt.Errorf("knowledge.runSeederForDomain: integration not fully wired")
	}
	tier := strings.TrimSpace(d.Tier)
	if tier == "" {
		tier = effectiveTier(d)
	}

	scope := &seedScope{i: i, domain: d, recipe: recipeVersion}
	result, err := workflowhost.Run(ctx, "knowledgeSeedDomainWorkflow", map[string]any{
		"domainId": d.ID, "domainName": d.Name, "domainDescription": d.Description, "category": coalesceCategory(d.Category),
		"tier": strings.ToUpper(tier), "broadSurvey": d.BroadSurvey, "articles": wikipediaArticlesFor(d.ID),
	}, workflowhost.Options{Logger: i.Logger, Operations: scope.operations()})
	if err != nil {
		return scope.written, err
	}
	_ = result
	return scope.written, nil

}

// stampDomainSeeded records on the domain's catalog row that its corpus was
// just rewritten, by a seed (runSeederForDomain) or a refresh
// (resetStaleAfterRefresh): markKnowledgeDomainSeeded stamps lastSeededAt with
// the engine's time and zeroes staleSignalCount.
//
// The recipe version is not stamped: every chunk carries it in its id and its
// seed header, and nothing reads a domain-level copy, so the concept declares
// no field for it.
//
// Internal origin, for this one write: the mutation is @serverOnly so a client
// cannot move a catalog row's refresh clock (v1:knowledge:knowledgeDomain is on
// the public tier). The callers are bounded operations inside the seed and
// train workflows, whose own entry points admitted the caller. The update
// contract refuses a domain with no catalog row, so the stamp never creates
// one. Tests: domain_stamp_test.go, domain_stamp_db_test.go.
func (i *Integration) stampDomainSeeded(ctx context.Context, domainId string) error {
	q := fmt.Sprintf(`mutation markKnowledgeDomainSeeded(domainId: %s)`, quoteString(domainId))
	_, err := i.engine.Execute(auth.ContextWithInternalOrigin(ctx), q)
	return err
}

// writeTierABChunks runs the generation prompt + writes chunks for
// Tier-A and Tier-B domains. Prepends the disclaimer chunk for B.
// storeSeedChunk persists one chunk: idempotent id, embed, write the
// chunk row + node_vectors row. Carries seedSource / seedTier /
// recipeVersion / kind / title / keyTerms in payload metadata so we
// can later filter (e.g. "show me only LLM-generated chunks for
// re-validation").
func (i *Integration) storeSeedChunk(
	ctx context.Context,
	d StandardDomain,
	recipeVersion string,
	chunkIndex int,
	c seedChunk,
	seedSource string,
	chunkSource string, // chunk-level provenance class (llmSeeded / crossDomainBridge / ...). Required by the chunk concept.
	providerName string,
	provider interface {
		Embed(ctx context.Context, text string) ([]float32, error)
	},
) error {
	chunkId := seedChunkId(recipeVersion, d.ID, chunkIndex)
	sourceRef := fmt.Sprintf("seed:%s:%s:%d", recipeVersion, seedSource, chunkIndex)

	// The createDocumentChunk mutation only takes the core
	// fields. To carry our seedSource / seedTier / recipeVersion /
	// kind / title / keyTerms we encode them into sourceRef + a
	// separate metadata stamp via a follow-up mutation? Or stuff
	// them into the body? The lightest path: prepend a small JSON
	// header to the body so retrieval still works on the body text
	// AND a future filter / display path can parse the metadata
	// out. We keep the body text human-readable by putting the
	// metadata behind a marker the chunker / displayer can strip.
	//
	// Format:
	//   <!--seed:{json}-->\n\n{title}\n\n{body}
	// Marker is HTML-comment-shaped so most retrieval paths pass it
	// through cleanly; downstream displays can strip it via regex.
	// Sanitize the title before indexing so role markers / markdown
	// headers in seed content don't ride into the retrieval pool.
	// Defense-in-depth on top of the prompt-render-time framing
	// (pack PR #25); see SanitizeChunkTitle's doc-comment
	// for the full rule set and pack#29 for the rationale.
	cleanTitle := SanitizeChunkTitle(c.Title)
	enrichedBody := seedChunkRowText(seedMetadata(seedSource, d.Tier, recipeVersion, c.Kind, cleanTitle, c.KeyTerms), cleanTitle, c.Body)

	// Body is the retrievable text. We embed body alone (title is
	// retrieval metadata, not part of the chunk content the agent
	// reads). The text comes back out of the row text through
	// KnowledgeChunkEmbedText, the same function a memory-search rebuild
	// uses, so a rebuilt index embeds exactly what this wrote.
	vec, err := provider.Embed(ctx, KnowledgeChunkEmbedText(enrichedBody))
	if err != nil {
		return fmt.Errorf("embed: %w", err)
	}

	insertQuery := fmt.Sprintf(
		`mutation createDocumentChunk(chunkId: %s, domainId: %s, text: %s, source: %s, sourceRef: %s, seq: %d, tokenCount: %d)`,
		quoteString(chunkId),
		quoteString(d.ID),
		quoteString(enrichedBody),
		quoteString(chunkSource),
		quoteString(sourceRef),
		chunkIndex,
		approxTokens(enrichedBody),
	)
	if _, err := i.engine.Execute(ctx, insertQuery); err != nil {
		return fmt.Errorf("insert chunk: %w", err)
	}
	if err := i.storeVector(ctx, providerName, chunkId, "v1:knowledge:documentChunk", vec); err != nil {
		return fmt.Errorf("persist vector: %w", err)
	}
	return nil
}

// seedChunkId derives a deterministic chunk id from
// (recipeVersion, domainId, chunkIndex), so a re-run at the same recipe
// version writes over the same rows (with whatever text it generated)
// and bumping the version writes a new set. The id does not hash the
// text, which is why memory search versions these rows
// (knowledgeChunkHashesItsText). The seed-vs-augment origin is captured
// in row provenance, not in the id string.
func seedChunkId(recipeVersion, domainId string, chunkIndex int) string {
	return string(id.New().MustFromMap(map[string]any{
		"kind":          "seed-chunk",
		"recipeVersion": recipeVersion,
		"domainId":      domainId,
		"chunkIndex":    chunkIndex,
	}))
}

// lookupSeededDomain resolves a StandardDomain from the standardDomains
// slice by id. Used by seedDomainContentHandler so we know the tier
// + name + description without querying the DB.
//
// Returns an error if the id isn't in the catalog (user-created
// domains aren't in standardDomains; the seeder only supports the
// shipped catalog -- user-uploaded content goes through the existing
// `ingest` capability).
func (i *Integration) lookupSeededDomain(_ context.Context, domainId string) (StandardDomain, error) {
	domainId = strings.TrimSpace(domainId)
	for _, d := range allSeedDomains() {
		if d.ID == domainId {
			d.Tier = effectiveTier(d)
			return d, nil
		}
	}
	return StandardDomain{}, fmt.Errorf("domain %q is not in the shipped catalog (user-created domains use the `ingest` capability instead)", domainId)
}

// seedScope binds a recipe to one domain. Index assignment and receipts stay
// with the writer; content selection, prompts, iteration and continuation are DSL.
type seedScope struct {
	i                  *Integration
	domain             StandardDomain
	recipe             string
	nextIndex, written int
	providerName       string
	provider           memql.EmbeddingAIProvider
}

func (s *seedScope) operations() map[string]workflowhost.Operation {
	return map[string]workflowhost.Operation{
		"knowledgeGenerateSeedChunks": func(ctx context.Context, a map[string]any) (any, error) {
			data, _ := a["data"].(map[string]any)
			schemaName := stringArg(a, "schema")
			var schema string
			switch schemaName {
			case "seedDomainContent":
				schema = seedDomainContentSchemaJSON
			case "seedDomainBridge":
				schema = bridgeChunkSchemaJSON
			default:
				return nil, fmt.Errorf("unknown seed response contract %q", schemaName)
			}
			raw, err := s.i.engine.InvokeAIStructured(ctx, stringArg(a, "prompt"), data, schemaName, json.RawMessage(schema), true)
			if err != nil {
				return nil, err
			}
			var payload seedChunkPayload
			if err := json.Unmarshal([]byte(raw), &payload); err != nil {
				return nil, fmt.Errorf("seed response: %w", err)
			}
			out := []any{}
			for idx, c := range payload.Chunks {
				out = append(out, map[string]any{"index": idx, "kind": c.Kind, "title": strings.TrimSpace(c.Title), "body": strings.TrimSpace(c.Body), "keyTerms": c.KeyTerms})
			}
			return out, nil
		},
		"knowledgeResolveSeedEmbedder": func(ctx context.Context, _ map[string]any) (any, error) { return nil, s.resolveEmbedder(ctx) },
		"knowledgeStoreSeedChunk":      s.store,
		"knowledgeStampSeed": func(ctx context.Context, _ map[string]any) (any, error) {
			return nil, s.i.stampDomainSeeded(ctx, s.domain.ID)
		},
		"knowledgeFetchSeedArticle": func(ctx context.Context, a map[string]any) (any, error) {
			title, body, url, err := fetchWikipediaArticle(ctx, stringArg(a, "article"))
			if err != nil {
				return nil, err
			}
			return map[string]any{"title": title, "body": body, "url": url}, nil
		},
		"knowledgeSplitSeedText": func(_ context.Context, a map[string]any) (any, error) {
			return Chunk(stringArg(a, "text"), defaultChunkSize, defaultOverlap), nil
		},
	}
}

func (s *seedScope) store(ctx context.Context, a map[string]any) (any, error) {
	if s.provider == nil {
		return nil, fmt.Errorf("seed embedder must be resolved before storing a chunk")
	}
	index := s.nextIndex
	if _, explicit := a["index"]; explicit {
		index = intArg(a, "index", index)
	}
	s.nextIndex++
	err := s.i.storeSeedChunk(ctx, s.domain, s.recipe, index, seedChunk{Kind: stringArg(a, "kind"), Title: stringArg(a, "title"), Body: stringArg(a, "body"), KeyTerms: toStringSlice(a["keyTerms"])}, stringArg(a, "seedSource"), stringArg(a, "source"), s.providerName, s.provider)
	if err != nil {
		s.i.Logger.Warn("knowledge: seed chunk write failed", "domainId", s.domain.ID, "index", index, "error", err)
		return nil, err
	}
	s.written++
	return nil, nil
}

func (s *seedScope) resolveEmbedder(ctx context.Context) error {
	if s.provider == nil {
		bound, err := memql.ResolveEmbedderProvider(ctx)
		if err != nil {
			return err
		}
		provider, err := s.i.embeddingProvider(ctx, bound)
		if err != nil {
			return err
		}
		s.providerName, s.provider = bound, provider
	}
	return nil
}

// seedMetadata is the header a seed chunk's row text carries.
func seedMetadata(seedSource string, tier any, recipeVersion, kind, title string, keyTerms []string) map[string]any {
	return map[string]any{
		"seedSource":    seedSource,
		"seedTier":      tier,
		"recipeVersion": recipeVersion,
		"chunkKind":     kind,
		"chunkTitle":    title,
		"keyTerms":      keyTerms,
	}
}

// seedChunkRowText is `<!--seed:{json}-->\n\n## title\n\nbody`.
func seedChunkRowText(metadata map[string]any, title, body string) string {
	metadataJSON, _ := json.Marshal(metadata)
	return fmt.Sprintf("<!--seed:%s-->\n\n## %s\n\n%s", string(metadataJSON), title, body)
}
