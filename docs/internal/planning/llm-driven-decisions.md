---
title: LLM-driven decisions, cached intelligently
audience: internal
status: draft
area: planning
sinceVersion: 0.9.0
owner: znas
---

# LLM-driven decisions, cached intelligently

**Status (2026-12-08):** The cache work shipped. Both AI caches report hits,
misses and evictions, and the semantic (vector) cache shipped with its
false-positive eval (a589e4453).
[LLM cost control](../../public/ai/llm-cost-control.md#ai-call-caching-cost-reduction-not-just-bounding)
describes the shipped cache. Still open: the sweep of the codebase (Phase 3)
and the tuning that turns the semantic cache on (Phase 4). No classification
namespace is enabled, and no call opts into one.

## The rule

A decision that infers something (what a person meant, what kind of work a
request is, whether a reply is wanted) is made by a model that returns
structured output. It is not made by a list of phrases. Keep two halves apart:

- A **classification** is a stable fact about an input. It can be cached, and
  matched by similarity when the same input arrives in many spellings.
- A **decision** combines classifications with live state. It is computed
  fresh on every call and never cached.

Mechanical checks stay in code: exact parsing, slash commands, `@mention`
syntax and structural shape checks. `looksLikeHTML`
(`cmd/memql-verify/probes.go`), `looksLikePath`
(`component/procedure/canonicalize.go`) and `looksLikeCanonicalUserId`
(`integrations/agent/replier.go`) are mechanical and stay.

The work spine's symptom classifier already follows the rule. Deterministic
rules run first (`component/work/symptom.go`). One structured model call, the
`classifySymptom` prompt, runs only when the rules have no opinion
(`component/automations/failure_path.go`).

## Phase 3: sweep the codebase

1. **Inventory.** List every remaining inferential decision made by string
   matching: file and line, what it decides, how it misfires, and a priority.
   The two candidates this plan first named have changed:
   - Knowledge domains attach to a reply by declaration: the agent's own
     domains, plus the domain a capability requires
     (`integrations/agent/replier.go`). Retrieval inside them is vector
     search. Neither is a phrase list.
   - The planner's plan-kind decision was deleted with `v1:planner:plan`
     (f8b0126d6). Goal complexity is classified by a model through the
     `goalComplexityTriage` prompt (`integrations/planner/agent_loop_sectionable.go`).
     Its reply is parsed leniently, not through structured output, so it
     belongs on the inventory.

   Build the inventory from today's tree, not from this list.
2. **Prioritize.** Misfires a person can see come first. Decisions that work
   but are brittle come next. Leave mechanical checks alone.
3. **Migrate in batches** of three to five decisions in one area. Give each
   classification its own cache namespace. Check each batch's hit rate before
   starting the next.
4. **Write the rule down.** Add the rule above to the root `CLAUDE.md`, with a
   review check: a new phrase-list heuristic for an inferential decision is
   refused unless it is mechanical.

## Phase 4: tune

1. **Enable the first namespace.** Nothing reaches the semantic cache today.
   The registry is empty (`defaultSemanticNamespaces` in
   `component/memql/ai_semantic_cache_registry.go`). Only `aiRuntime.Invoke`
   consults the cache, and only for a call that sets
   `AIInvocation.SemanticNamespace`; no call site sets it. The strongest
   candidate is the work spine's symptom classifier, the `classifySymptom`
   prompt (`app/work_symptom_classifier.go`), proposed as the
   `work.classify_symptom` namespace. It calls `InvokeAIStructured`, which
   consults only the exact-match cache. To enable it:
   - Make the structured path consult the semantic cache, and have the
     classifier name its namespace.
   - Run the false-positive eval
     (`component/memql/ai_semantic_cache_eval_test.go`) over a corpus for
     that namespace.
   - Get the owner's sign-off, because it changes a live healing decision.
   - Enable it in the registry or through
     `MEMQL_SI_SEMANTIC_CACHE_NAMESPACES`, starting above the threshold the
     eval chose.
2. **Read the hit rates.** `memql_ai_cache_hits_total` and
   `memql_ai_cache_misses_total` carry `cache="response"` (exact match) or
   `cache="semantic"`. `SemanticCacheStats.BelowThreshold` counts neighbours
   the guard rejected. A low hit rate means the wrong key, the wrong
   threshold, or inputs too unique to cache. Retune per namespace.
3. **Measure cost.** Every `v1:router:call` row carries tokens and cost, and
   its `cacheKind` names the cache that answered. Compare spend on
   classifications with spend on generation. Move each classification to the
   cheapest level that stays reliable.
4. **Not built yet:** a background refresh for long-lived entries, and
   per-decision dashboards that alert on unusual classification patterns.

## Out of scope

New product features, frontend changes, and user-facing strings. Strings are
translation work, not decisions.
