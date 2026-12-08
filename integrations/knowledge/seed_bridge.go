package knowledge

// Cross-domain "bridge" content, a supplement to the per-domain seeder.
//
// Per-domain chunks (seed_domain_content.go) cover what's INSIDE each domain.
// Bridge chunks cover the INTERSECTION between an agent's domains
// for a given role. They're a small supplementary corpus generated
// once per (role, sortedDomainIds) pair across the whole tenant --
// hash-keyed so identical combinations across many agents pay for
// the LLM call once and reuse the chunks forever.
//
// Architecture:
//
//   - Bridge id = "bridge-" + the content id of (recipe version, role,
//     sorted domain ids); see BridgeId.
//   - A bridge IS its chunks: v1:knowledge:documentChunk rows whose
//     domainId is the bridge id. Same retrieval path as regular
//     per-domain chunks; no special retrieval logic needed. There is no
//     bridge row and no knowledgeBridge concept. The completion stamp
//     that once wrote one named a mutation no .memql file declared, so
//     it failed on every run; its existence read failed the same way,
//     and every call generated the bridge again (dsl_statements_test.go).
//   - Agents whose (role, domains) match a bridge get the bridge id
//     auto-attached to their capabilities.domains so retrieval picks
//     up bridge content alongside their per-domain chunks.
//
// EnsureBridgeForAgent, behind the ensureKnowledgeBridge builtin:
//   1. Computes the deterministic bridge id from the agent's
//      (role, sortedDomains).
//   2. Reads whether any chunk carries that id (bridgeExists).
//   3. If none does, generates ~10 chunks via the seedDomainBridge
//      prompt and stores them (knowledgeBridgeWorkflow).
//   4. Returns the bridge id so the caller can attach it to the
//      agent's capabilities.

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/znasllc-io/memql/component/automations/workflowhost"
	memorynodes "github.com/znasllc-io/memql/component/database/memory-nodes"
	"github.com/znasllc-io/memql/component/memql"
	"github.com/znasllc-io/memql/core/id"
)

// memorynodesMemoryNodeAlias makes memorynodes.MemoryNode reachable
// inside this file without forcing every callsite to spell the long
// import path. The alias is unexported because it's an internal
// convenience.
type memorynodesMemoryNodeAlias = memorynodes.MemoryNode

const bridgeRecipeVersion = "v1"

// bridgeChunkSchemaJSON mirrors seedDomainContentSchemaJSON. We
// re-declare it (rather than reusing) because the bridge-prompt
// instructions encourage shorter chunks and a smaller mix; keeping
// the schema separate lets us tighten constraints later without
// affecting the per-domain seeder.
const bridgeChunkSchemaJSON = `{
  "type": "object",
  "additionalProperties": false,
  "description": "seedDomainBridge.v1",
  "properties": {
    "chunks": {
      "type": "array",
      "minItems": 0,
      "maxItems": 20,
      "items": {
        "type": "object",
        "additionalProperties": false,
        "properties": {
          "kind": {
            "type": "string",
            "enum": ["principle", "decisionRule", "factExample"]
          },
          "title": {
            "type": "string",
            "description": "Short noun-phrase title naming the cross-domain insight."
          },
          "body": {
            "type": "string",
            "description": "80-200 words. MUST explicitly name two or more of the input domains in the body. If it could have been written from inside ONE domain it's not a bridge."
          },
          "keyTerms": {
            "type": "array",
            "items": {"type": "string"}
          }
        },
        "required": ["kind", "title", "body", "keyTerms"]
      }
    }
  },
  "required": ["chunks"]
}`

// BridgeId derives the deterministic bridge id from an agent's
// roleSlug + the SORTED list of domain ids the agent has attached.
// Same (role, domainSet) produces the same id; same id produces the
// same bridge content (cached forever at the recipe version).
//
// Returns "" when there's nothing to bridge (less than 2 domains,
// or roleSlug missing). Caller should treat empty as "no bridge
// needed for this agent."
func BridgeId(roleSlug string, domainIds []string) string {
	role := strings.TrimSpace(roleSlug)
	if role == "" {
		return ""
	}
	cleaned := make([]string, 0, len(domainIds))
	seen := make(map[string]bool, len(domainIds))
	for _, d := range domainIds {
		d = strings.TrimSpace(d)
		if d == "" || strings.HasPrefix(d, "bridge-") || seen[d] {
			continue
		}
		seen[d] = true
		cleaned = append(cleaned, d)
	}
	if len(cleaned) < 2 {
		return ""
	}
	sort.Strings(cleaned)
	combinationKey := strings.Join(cleaned, ",")
	return "bridge-" + string(id.New().MustFromMap(map[string]any{
		"kind":           "bridge",
		"recipeVersion":  bridgeRecipeVersion,
		"role":           role,
		"combinationKey": combinationKey,
	}))
}

// CombinationKeyFor exposes the canonical, sorted-and-deduped
// domain-id list as a comma-joined string -- same format used inside
// BridgeId. Useful for logs / DB inspection.
func CombinationKeyFor(domainIds []string) string {
	cleaned := make([]string, 0, len(domainIds))
	seen := make(map[string]bool, len(domainIds))
	for _, d := range domainIds {
		d = strings.TrimSpace(d)
		if d == "" || strings.HasPrefix(d, "bridge-") || seen[d] {
			continue
		}
		seen[d] = true
		cleaned = append(cleaned, d)
	}
	sort.Strings(cleaned)
	return strings.Join(cleaned, ",")
}

// EnsureBridgeForAgent computes the bridge id for an agent's
// (roleSlug, domainIds) combination, generates the bridge corpus if
// it doesn't already exist, and returns the bridge id. Idempotent:
// repeated calls for the same combination across agents are
// existence-check-only after the first.
//
// Returns ("", nil) when no bridge is needed (< 2 domains or no role).
// Returns (bridgeId, nil) on success (whether the bridge was newly
// generated or already existed).
func (i *Integration) EnsureBridgeForAgent(
	ctx context.Context,
	roleSlug string,
	domainIds []string,
) (string, error) {
	bridgeId := BridgeId(roleSlug, domainIds)
	if bridgeId == "" {
		return "", nil
	}
	combinationKey := CombinationKeyFor(domainIds)

	scope := &seedScope{i: i, domain: StandardDomain{ID: bridgeId, Name: "Bridge: " + combinationKey, Tier: "A"}, recipe: bridgeRecipeVersion}
	operations := scope.operations()
	operations["knowledgeBridgeExists"] = func(ctx context.Context, _ map[string]any) (any, error) { return i.bridgeExists(ctx, bridgeId) }
	operations["knowledgeBridgeInputs"] = func(ctx context.Context, _ map[string]any) (any, error) {
		domains, label := i.resolveBridgeInputs(ctx, roleSlug, domainIds)
		return map[string]any{"domains": domains, "roleLabel": label}, nil
	}
	result, err := workflowhost.Run(ctx, "knowledgeBridgeWorkflow", map[string]any{"bridgeId": bridgeId, "roleSlug": roleSlug}, workflowhost.Options{Logger: i.Logger, Operations: operations})
	if err != nil {
		return "", err
	}
	value, _ := result.(string)
	return value, nil
}

// bridgeExists reports whether any chunk carries the bridge's id as its
// domainId. The chunks are the bridge's only record, so this is the whole
// question: a bridge with a chunk is reused, not generated again.
//
// Any chunk counts, a rejected or superseded one included. Generating again
// writes new versions under the same chunk ids (seedChunkId: recipe version,
// bridge id, index), over whatever a reviewer decided about them. A bridge
// cut short by a failure after its first chunk is reused as it stands; a new
// bridgeRecipeVersion gives every combination a new id and a new corpus.
//
// The read skips this node's result cache: another replica may have written
// the bridge a moment ago, and a cached empty answer would generate it again.
// Tests: seed_bridge_test.go, seed_bridge_db_test.go.
func (i *Integration) bridgeExists(ctx context.Context, bridgeId string) (bool, error) {
	q := fmt.Sprintf(`query documentChunksForDomain(domainId: %s)`, quoteString(bridgeId))
	res, err := i.engine.Execute(memql.ContextWithFreshRead(ctx), q)
	if err != nil {
		return false, err
	}
	return len(memql.MaterializeRows(res)) > 0, nil
}

// resolveBridgeInputs reads each domain's name + description from
// the catalog (via standardDomains and the DB fallback). Also
// resolves the human-readable role label.
//
// Drops domain ids it can't resolve -- bridges need domain metadata
// to be useful.
func (i *Integration) resolveBridgeInputs(
	ctx context.Context,
	roleSlug string,
	domainIds []string,
) (entries []map[string]any, roleLabel string) {
	roleLabel = humanRoleLabel(roleSlug)
	cleaned := make([]string, 0, len(domainIds))
	seen := make(map[string]bool, len(domainIds))
	for _, d := range domainIds {
		d = strings.TrimSpace(d)
		if d == "" || strings.HasPrefix(d, "bridge-") || seen[d] {
			continue
		}
		seen[d] = true
		cleaned = append(cleaned, d)
	}
	sort.Strings(cleaned)
	catalog := allSeedDomains()
	for _, did := range cleaned {
		// Fast path: the shipped catalog + pack-registered domains (in-memory).
		var found *StandardDomain
		for j := range catalog {
			if catalog[j].ID == did {
				found = &catalog[j]
				break
			}
		}
		if found != nil {
			entries = append(entries, map[string]any{
				"id":          found.ID,
				"name":        found.Name,
				"description": found.Description,
			})
			continue
		}
		// Fallback: query DB (user-created domain).
		q := fmt.Sprintf(`query knowledgeDomainById(domainId: %s)`, quoteString(did))
		res, err := i.engine.Execute(ctx, q)
		if err != nil || res == nil || res.Bundle == nil || len(res.Bundle.Nodes) == 0 {
			continue
		}
		node := res.Bundle.Nodes[0]
		if node == nil || node.Payload == nil {
			continue
		}
		payloadJSON, err := node.Payload.MarshalJSON()
		if err != nil {
			continue
		}
		var dp struct {
			Name        string `json:"name"`
			Description string `json:"description"`
		}
		if err := json.Unmarshal(payloadJSON, &dp); err != nil {
			continue
		}
		entries = append(entries, map[string]any{
			"id":          did,
			"name":        dp.Name,
			"description": dp.Description,
		})
	}
	return entries, roleLabel
}

// humanRoleLabel converts a role slug like "customer-service" to
// "Customer Service" for the prompt body. Pure string transform;
// no external lookup needed for the role catalog.
func humanRoleLabel(slug string) string {
	parts := strings.Split(slug, "_")
	for i, p := range parts {
		if p == "" {
			continue
		}
		parts[i] = strings.ToUpper(p[:1]) + p[1:]
	}
	return strings.Join(parts, " ")
}

// ensureKnowledgeBridgeHandler is the DSL-callable wrapper around
// EnsureBridgeForAgent. Returns a synthetic memory node carrying
// the bridge id so callers (notably the training pipeline) can
// auto-attach the id to the agent's capabilities. The node's concept
// labels this result only: it names no stored row and no declared
// concept.
func (i *Integration) ensureKnowledgeBridgeHandler(
	ctx context.Context,
	args map[string]any,
	_ int,
) ([]memorynodesNode, error) {
	roleSlug, _ := args["roleSlug"].(string)
	domainIds := stringSliceFromAny(args["domainIds"])

	bridgeId, err := i.EnsureBridgeForAgent(ctx, roleSlug, domainIds)
	if err != nil {
		return nil, fmt.Errorf("knowledge.ensureKnowledgeBridge: %w", err)
	}

	payload, _ := json.Marshal(map[string]any{
		"bridgeId":       bridgeId,
		"roleSlug":       roleSlug,
		"combinationKey": CombinationKeyFor(domainIds),
	})
	return []memorynodesNode{
		{
			ID:        fmt.Sprintf("knowledgeBridge-result:%d", time.Now().UnixNano()),
			Concept:   "v1:knowledge:knowledgeBridge",
			Payload:   payload,
			CreatedAt: time.Now(),
		},
	}, nil
}

// memorynodesNode is a tiny re-alias to the existing MemoryNode type
// from the memory-nodes database package. We use this alias to keep
// import statements local to this file's responsibilities.
type memorynodesNode = memorynodesMemoryNodeAlias

// stringSliceFromAny is a defensive helper for DSL args -- the
// engine sometimes hands us []any instead of []string.
func stringSliceFromAny(v any) []string {
	switch x := v.(type) {
	case []string:
		return x
	case []any:
		out := make([]string, 0, len(x))
		for _, e := range x {
			if s, ok := e.(string); ok && s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}
