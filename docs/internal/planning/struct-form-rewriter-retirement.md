---
title: Struct-form rewriter retirement -- planning doc
audience: internal
status: draft
area: planning
sinceVersion: 0.9.0
owner: znas
---

# Struct-form rewriter retirement -- planning doc

**Status:** deferred. No decision has been made yet on whether a query and a
mutation should ever leave the rewriter. This page lists what retiring it would
take, checked against the code on 2026-12-08.

**Already shipped:** a `logic` and an `automation` are parsed natively, as
statements ([`v1_body.go`](../../../component/language/parser/v1_body.go),
epic memql#5370). The file-top `args` stage is a no-op, because the parser reads
`args.X` itself.

The five per-construct rewriter files that the 0.9.0 audit counted were already
one file, [`rewriter.go`](../../../component/language/parser/rewriter.go), at
this repository's first commit. This page covers removing what remains of it.
[component/language/CLAUDE.md](../../../component/language/CLAUDE.md)
describes how the rewriter behaves today.

## What remains

### 1. `structFormSteps`: a query and a mutation are rewritten, not parsed

`parser.NormaliseAll` runs the stages of `structFormSteps` in order:

- `query` (`LooksLikeStructQuery`, `NormaliseQuerySource`) lowers
  `query <Concept> <name> { ... }` to the internal receiver form. Its clauses
  become one expression (`buildStructQueryExpr`), and an edition-2026 filter
  lambda is emitted as `concept==<id> && (<lambda>)`.
- `mutation` (`LooksLikeStructMutation`, `NormaliseMutationSource`) lowers
  `mutation <Concept> <name> { args, insert | update }` the same way.
- `file-top args` (`LooksLikeFileTopArgs`, `NormaliseFileTopArgs`) changes
  nothing. It stays in the chain so that callers did not have to change.

Both live stages are line-oriented text passes. To retire them, the parser
must build the query and mutation definitions itself, as `parseV1Definition`
does for a logic and an automation, and register the same constructs.

Other pieces change with the stages:

- `StructFormKeywords` is derived from `structFormSteps` and
  `statementConstructKeywords`. `component/language/dslspec/drift_test.go`
  and `test/dslconformance/naming_conventions_test.go` read it.
- `RewriteError` and `PositionRewriteError` (`rewrite_errors.go`) and
  `PositionLowering` (`position_markers.go`) exist so that a refusal or a
  token in rewritten text can name the author's line and column.
- `component/memql/concepts_only_extractor.go` cuts concept blocks out of a
  file so that the rewriter never sees them. It may no longer be needed once
  the rewriter is gone (section 3.2 of `docs/internal/design/dsl-engine-audit.md`);
  this has not been checked.
- The expression the query stage emits is also the internal query form a
  client sends to `Execute`. That grammar (`ParseExpression`) stays, whatever
  happens to the rewriter.

### 2. The `NormaliseAll` callers

Every site that lexes a query or a mutation calls `NormaliseAll` first:

| Package | Functions |
|---|---|
| `component/language/compiler` (`api.go`) | `CompileSource`, `applyFullRewriteChain`, `ParseMemQL`, `ValidateMemQL` |
| `component/language/parser` | `parseVocabularySource` (`allowed_roles.go`), `resolvedConstructDescs` (`rewrite_doc_comments.go`) |
| `component/memql` | `sliceTextFactsOf` (`function_slice_text_memo.go`), `rewrittenForKind` (`authoring_diagnostic_position.go`) |
| `component/memql/sense` | `applyRewriteChain` (`diagnose.go`) |

47 test files also call it. Most are in `component/language/parser` and
`component/memql`. The others are in `cmd/`, `component/automations`,
`component/language/compiler`, `component/campaigns`, `component/emailrules`,
`examples/`, `integrations/` and `packs/`. Each of these callers has to move
to the native parse.

### 3. `translateSignatureConceptPathsToPayload`

In [`function_loader.go`](../../../component/memql/function_loader.go),
`tryParseFunctionSliceInNamespace` rewrites every `<Concept>.` in a
construct's rewritten source to `payload.` before the parser sees it. That
way the evaluator keeps reading `payload.X`. The rewrite is a plain
regular-expression replacement. It is skipped for a query whose filter is an
edition-2026 lambda (memql#5366). A native parse would resolve these
references in the AST instead.

Until it is replaced, it reads the lowering, so it must run before
`PositionLowering` marks that lowering for positions.

## Order

1. Resolve `<Concept>.X` references in the AST and delete
   `translateSignatureConceptPathsToPayload`. Check that the registered
   functions do not change.
2. Add native query and mutation productions to the parser. Check that they
   register the same constructs as the rewriter's output, across the whole
   `dsl/` tree and the conformance corpus.
3. Delete `structFormSteps`, `NormaliseAll` and the calls listed above. Then
   delete any position machinery that only rewritten text needs.

Each step should leave the tree green on its own.

## When to do this

- A new construct kind would otherwise need a rewriter stage.
- A bug is traced to a text pass over the lowering.
- The owner decides that a query and a mutation should leave the rewriter.
  That decision has not been made.
